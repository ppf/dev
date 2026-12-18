package inbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/agent"
)

// Outcomes returned by Handoffs.RateNoCardFromChatBatch.
const (
	HandoffChatApplied         = "applied"
	HandoffChatSkippedPersonal = "skipped_personal_rating"
	HandoffChatSkippedRated    = "skipped_already_rated"
	HandoffChatSkippedChanged  = "skipped_changed"
)

// Outcomes returned by Handoffs.UndoChatBatch.
const (
	HandoffUndoUndone        = "undone"
	HandoffUndoKeptPersonal  = "kept_personal"
	HandoffUndoAlreadyUndone = "already_undone"
	HandoffUndoKeptNewer     = "kept_newer"
)

// HandoffChatRatingInput holds one unverified chat-batch rating for a delivered no-card handoff.
type HandoffChatRatingInput struct {
	ID                string
	ExpectedBoss      string
	Verdict           string
	WhyNot            string
	BatchID           string
	BatchHash         string
	Mode              string // "batch" | "individual"
	Bot               string // the applying bot's signature
	ProposedBy        string // the proposing bot's signature
	Proposed          string
	UserQuote         string
	ConfirmQuote      string
	ExpectedStateHash string
	// RecheckPolicy, when non-nil, is called under the handoffs lock right before writing.
	RecheckPolicy func() error
	// CheckSecret, when non-nil, screens the live Handoff under lock right before writing.
	CheckSecret func(Handoff) bool
}

// HandoffChatRatingResult reports the outcome of applying one chat-batch rating to a no-card handoff.
type HandoffChatRatingResult struct {
	Status         string
	AlreadyPresent bool
	Reason         string
}

// HandoffUndoItem reports the outcome of undoing one handoff chat-batch rating.
type HandoffUndoItem struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// HandoffBatchHistoryEntry summarizes the live handoff state relative to a rating batch.
type HandoffBatchHistoryEntry struct {
	ID                   string
	InHistory            bool
	BatchHash            string
	Verdict              string
	Undone               bool
	CurrentRating        *HandoffRating
	SupersededByPersonal bool
	FalseStart           bool
}

// HandoffLiveBatchRef records one batch rating or undo entry observed in a live handoffs file.
type HandoffLiveBatchRef struct {
	BatchID   string
	BatchHash string
	Ref       string
	Boss      string
	Cleared   bool
}

// HandoffStateHash computes the canonical SHA-256 fingerprint of a no-card handoff.
func HandoffStateHash(h Handoff) string {
	var effVerdict string
	var effUnverified bool
	if h.Rating != nil {
		effVerdict = h.Rating.Verdict
		effUnverified = h.Rating.Unverified
	}
	var lastAt int64
	var lastVerdict, lastBatchID, lastUndoesBatchID string
	if n := len(h.Ratings); n > 0 {
		last := h.Ratings[n-1]
		lastAt = last.At
		lastVerdict = last.Verdict
		lastBatchID = last.BatchID
		lastUndoesBatchID = last.UndoesBatchID
	}
	payload := struct {
		ID                  string `json:"id"`
		Kind                string `json:"kind"`
		Boss                string `json:"boss"`
		Session             string `json:"session"`
		Source              string `json:"source"`
		Delivery            string `json:"delivery"`
		At                  int64  `json:"at"`
		Line                string `json:"line"`
		Brief               string `json:"brief"`
		Go                  string `json:"go"`
		Why                 string `json:"why"`
		Pending             bool   `json:"pending"`
		FalseStart          bool   `json:"false_start"`
		CancelState         string `json:"cancel_state"`
		RatingsCount        int    `json:"ratings_count"`
		EffectiveVerdict    string `json:"effective_verdict"`
		EffectiveUnverified bool   `json:"effective_unverified"`
		LastRatingAt        int64  `json:"last_rating_at"`
		LastRatingVerdict   string `json:"last_rating_verdict"`
		LastRatingBatchID   string `json:"last_rating_batch_id"`
		LastRatingUndoesID  string `json:"last_rating_undoes_id"`
	}{
		ID:                  NormalizeHandoffID(h.ID),
		Kind:                h.Kind,
		Boss:                h.Boss,
		Session:             h.Session,
		Source:              h.Source,
		Delivery:            h.Delivery,
		At:                  h.At,
		Line:                h.Line,
		Brief:               h.Brief,
		Go:                  h.Go,
		Why:                 h.Why,
		Pending:             h.Pending,
		FalseStart:          h.FalseStart,
		CancelState:         h.CancelState,
		RatingsCount:        len(h.Ratings),
		EffectiveVerdict:    effVerdict,
		EffectiveUnverified: effUnverified,
		LastRatingAt:        lastAt,
		LastRatingVerdict:   lastVerdict,
		LastRatingBatchID:   lastBatchID,
		LastRatingUndoesID:  lastUndoesBatchID,
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// RateNoCardFromChatBatch records an unverified bot chat-batch rating on a delivered no-card handoff.
// Deduplicates by (BatchID, BatchHash) under lock across Ratings history, enforces ExpectedBoss and ExpectedStateHash,
// never overwrites personal ratings or stopped/cancelling handoffs, and never alters work or card policy.
func (s Handoffs) RateNoCardFromChatBatch(in HandoffChatRatingInput, now time.Time) (HandoffChatRatingResult, error) {
	wantID := NormalizeHandoffID(in.ID)
	if wantID == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: invalid handoff id %q (expected H<n>)", ErrRatingInvalid, in.ID)
	}
	if strings.TrimSpace(in.ExpectedBoss) == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: expected boss is required", ErrRatingInvalid)
	}
	if strings.TrimSpace(in.BatchID) == "" || strings.TrimSpace(in.BatchHash) == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: batch_id and batch_hash are required", ErrRatingInvalid)
	}
	if strings.TrimSpace(in.Bot) == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: bot name is required", ErrRatingInvalid)
	}
	verdict := strings.ToLower(strings.TrimSpace(in.Verdict))
	if verdict != RatingAgree && verdict != RatingDisagree {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: verdict %q (want %q or %q)", ErrRatingInvalid, in.Verdict, RatingAgree, RatingDisagree)
	}
	whyNot := strings.TrimSpace(in.WhyNot)
	if verdict == RatingAgree && whyNot != "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: why_not is only allowed with %q", ErrRatingInvalid, RatingDisagree)
	}
	if n := utf8.RuneCountInString(whyNot); n > MaxRatingWhyNot {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: why_not is %d characters, at most %d", ErrRatingInvalid, n, MaxRatingWhyNot)
	}
	if now.IsZero() {
		now = time.Now()
	}

	hLock, err := lockPath(s.path)
	if err != nil {
		return HandoffChatRatingResult{}, err
	}
	defer func() { _ = hLock.Close() }()
	all, err := s.read()
	if err != nil {
		return HandoffChatRatingResult{}, err
	}
	if len(all) == 0 {
		return HandoffChatRatingResult{}, fmt.Errorf("handoffs store %s is missing or empty", s.path)
	}
	if err := validateNoCardHandoffs(all); err != nil {
		return HandoffChatRatingResult{}, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if !all[i].IsNoCardWork() || all[i].Pending || NormalizeHandoffID(all[i].ID) != wantID {
			continue
		}
		if all[i].Boss != in.ExpectedBoss {
			return HandoffChatRatingResult{}, fmt.Errorf("%w: handoff %s belongs to %q, not %q", ErrRatingInvalid, wantID, all[i].Boss, in.ExpectedBoss)
		}
		for _, prev := range all[i].Ratings {
			if prev.BatchID == in.BatchID && prev.Verdict != RatingCleared {
				if prev.BatchHash != in.BatchHash {
					return HandoffChatRatingResult{}, fmt.Errorf("handoff %s has batch %s hash %q, want %q", wantID, in.BatchID, prev.BatchHash, in.BatchHash)
				}
				return HandoffChatRatingResult{Status: HandoffChatApplied, AlreadyPresent: true}, nil
			}
		}
		if in.RecheckPolicy != nil {
			if err := in.RecheckPolicy(); err != nil {
				return HandoffChatRatingResult{}, err
			}
		}
		if all[i].FalseStart || all[i].CancelState != "" {
			return HandoffChatRatingResult{Status: HandoffChatSkippedChanged, Reason: "handoff stopped or cancelled after batch proposal"}, nil
		}
		if all[i].Rating.IsPersonal() {
			return HandoffChatRatingResult{Status: HandoffChatSkippedPersonal, Reason: "personal rating recorded after batch proposal"}, nil
		}
		if all[i].Rating != nil {
			return HandoffChatRatingResult{Status: HandoffChatSkippedRated, Reason: "already rated after batch proposal"}, nil
		}
		if in.ExpectedStateHash != "" && HandoffStateHash(all[i]) != in.ExpectedStateHash {
			return HandoffChatRatingResult{Status: HandoffChatSkippedChanged, Reason: "handoff state changed after batch proposal"}, nil
		}
		if in.CheckSecret != nil && in.CheckSecret(all[i]) {
			return HandoffChatRatingResult{Status: HandoffChatSkippedChanged, Reason: "handoff contains secret text"}, nil
		}
		r := HandoffRating{
			Verdict:      verdict,
			WhyNot:       whyNot,
			Actor:        "bot:" + in.Bot,
			Via:          RatingViaOpenBotChat,
			At:           now.Unix(),
			Unverified:   true,
			SourceLabel:  ChatUnverifiedLabelPL,
			BatchID:      in.BatchID,
			BatchHash:    in.BatchHash,
			Mode:         in.Mode,
			Bot:          in.Bot,
			ProposedBy:   in.ProposedBy,
			Proposed:     cmp.Or(in.Proposed, verdict),
			UserQuote:    in.UserQuote,
			ConfirmQuote: in.ConfirmQuote,
		}
		all[i].Rating = &r
		all[i].Ratings = append(all[i].Ratings, r)
		if err := writeJSON(s.path, all); err != nil {
			return HandoffChatRatingResult{}, err
		}
		return HandoffChatRatingResult{Status: HandoffChatApplied}, nil
	}
	return HandoffChatRatingResult{Status: HandoffChatSkippedChanged, Reason: "handoff not found"}, nil
}

// UndoChatBatch reverts every unverified chat-batch rating written by (batchID, batchHash) within allowedIDs,
// appending a user "cleared" entry to Ratings and setting Rating to nil while preserving history and personal ratings.
// Refuses foreign-boss handoffs, conflicting batch hashes, out-of-batch refs, and agent/bot sessions.
func (s Handoffs) UndoChatBatch(batchID, batchHash, expectedBoss string, allowedIDs []string, reason string, now time.Time) ([]HandoffUndoItem, error) {
	if agent.InAgent() {
		return nil, ErrRatingUserOnly
	}
	if strings.TrimSpace(batchID) == "" || strings.TrimSpace(batchHash) == "" {
		return nil, errors.New("batch_id and batch_hash are required")
	}
	cleanReason := strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(cleanReason); n > MaxRatingWhyNot {
		return nil, fmt.Errorf("%w: reason is %d characters, at most %d", ErrRatingInvalid, n, MaxRatingWhyNot)
	}
	if now.IsZero() {
		now = time.Now()
	}

	allowed := make(map[string]bool, len(allowedIDs))
	for _, id := range allowedIDs {
		if norm := NormalizeHandoffID(id); norm != "" {
			allowed[norm] = true
		}
	}

	hLock, err := lockPath(s.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = hLock.Close() }()
	all, err := s.read()
	if err != nil {
		return nil, err
	}
	if len(allowed) > 0 && len(all) == 0 {
		return nil, fmt.Errorf("handoffs store %s is missing or empty", s.path)
	}
	if err := validateNoCardHandoffs(all); err != nil {
		return nil, err
	}

	var items []HandoffUndoItem
	dirty := false
	for i := len(all) - 1; i >= 0; i-- {
		normID := NormalizeHandoffID(all[i].ID)
		if !all[i].IsNoCardWork() || all[i].Pending || normID == "" {
			continue
		}
		var hadBatch, alreadyCleared bool
		for _, r := range all[i].Ratings {
			if r.BatchID == batchID && r.Verdict != RatingCleared {
				if expectedBoss != "" && all[i].Boss != expectedBoss {
					return nil, fmt.Errorf("handoff %s carries batch %s but belongs to %q, not %q", normID, batchID, all[i].Boss, expectedBoss)
				}
				if r.BatchHash != batchHash {
					return nil, fmt.Errorf("handoff %s has batch %s hash %q, want %q", normID, batchID, r.BatchHash, batchHash)
				}
				if len(allowed) > 0 && !allowed[normID] {
					return nil, fmt.Errorf("handoff %s carries batch %s outside frozen batch refs", normID, batchID)
				}
				hadBatch = true
			}
			if r.Verdict == RatingCleared && r.Actor == "user" && r.UndoesBatchID == batchID {
				alreadyCleared = true
			}
		}
		if !hadBatch {
			continue
		}
		it := HandoffUndoItem{ID: normID}
		if all[i].Rating.IsPersonal() {
			it.Status = HandoffUndoKeptPersonal
			it.Reason = "personal rating supersedes chat rating"
			items = append(items, it)
			continue
		}
		if alreadyCleared && (all[i].Rating == nil || all[i].Rating.BatchID != batchID) {
			it.Status = HandoffUndoAlreadyUndone
			items = append(items, it)
			continue
		}
		if all[i].Rating == nil {
			it.Status = HandoffUndoAlreadyUndone
			items = append(items, it)
			continue
		}
		if all[i].Rating.BatchID != batchID {
			it.Status = HandoffUndoKeptNewer
			it.Reason = fmt.Sprintf("superseded by newer chat batch %s", all[i].Rating.BatchID)
			items = append(items, it)
			continue
		}

		all[i].Rating = nil
		all[i].Ratings = append(all[i].Ratings, HandoffRating{
			Verdict:       RatingCleared,
			Actor:         "user",
			Via:           "cli",
			At:            now.Unix(),
			UndoesBatchID: batchID,
			UndoReason:    cleanReason,
		})
		dirty = true
		it.Status = HandoffUndoUndone
		items = append(items, it)
	}
	if dirty {
		if err := writeJSON(s.path, all); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(items, func(a, b HandoffUndoItem) int {
		return strings.Compare(a.ID, b.ID)
	})
	return items, nil
}

// ReadNoCardChecked reads all handoffs strictly (refusing null, {}, corrupt entries, duplicate delivered IDs,
// or any current-rating vs history mismatch) and returns delivered no-card handoffs newest-first alongside
// every batch rating / undo ref observed across all handoffs.
func (s Handoffs) ReadNoCardChecked() ([]Handoff, []HandoffLiveBatchRef, error) {
	all, err := s.read()
	if err != nil {
		return nil, nil, err
	}
	if err := validateNoCardHandoffs(all); err != nil {
		return nil, nil, err
	}
	var refs []HandoffLiveBatchRef
	var noCard []Handoff
	for i := len(all) - 1; i >= 0; i-- {
		h := all[i]
		normID := NormalizeHandoffID(h.ID)
		for _, r := range h.Ratings {
			if r.Verdict == RatingCleared && r.UndoesBatchID != "" {
				refs = append(refs, HandoffLiveBatchRef{BatchID: r.UndoesBatchID, Ref: normID, Boss: h.Boss, Cleared: true})
			} else if r.BatchID != "" {
				refs = append(refs, HandoffLiveBatchRef{BatchID: r.BatchID, BatchHash: r.BatchHash, Ref: normID, Boss: h.Boss})
			}
		}
		if h.IsNoCardWork() && !h.Pending {
			noCard = append(noCard, h)
		}
	}
	return noCard, refs, nil
}

// AnyBatchRatingsInDir scans every *.json file in handoffsDir for any persisted chat-batch rating or undo entry,
// preventing a fresh-install reset when log.jsonl is deleted after a handoffs-only apply on another tmux server.
func AnyBatchRatingsInDir(handoffsDir string) ([]string, error) {
	entries, err := os.ReadDir(handoffsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []string
	seen := make(map[string]bool)
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".json") ||
			strings.HasSuffix(name, ".policy.json") || strings.HasSuffix(name, ".approvals.json") {
			continue
		}
		s := Handoffs{path: filepath.Join(handoffsDir, name)}
		_, refs, err := s.ReadNoCardChecked()
		if err != nil {
			return nil, err
		}
		for _, r := range refs {
			if r.BatchID != "" && !seen[r.BatchID] {
				seen[r.BatchID] = true
				found = append(found, r.BatchID)
			}
		}
	}
	slices.Sort(found)
	return found, nil
}

func validateNoCardHandoffs(all []Handoff) error {
	seenID := make(map[string]bool)
	for i, h := range all {
		if h.Kind == "" {
			return fmt.Errorf("handoffs entry #%d is empty or missing kind", i)
		}
		if !h.IsNoCardWork() || h.Pending {
			continue
		}
		normID := NormalizeHandoffID(h.ID)
		if normID != "" {
			if seenID[normID] {
				return fmt.Errorf("handoffs has duplicate delivered id %s", normID)
			}
			seenID[normID] = true
		}
		if err := validateHandoffRatingHistory(h, normID); err != nil {
			return err
		}
	}
	return nil
}

// validateHandoffRatingHistory replays h.Ratings with personal-beats-chat precedence and requires
// exact full-struct agreement with h.Rating.
func validateHandoffRatingHistory(h Handoff, normID string) error {
	var expected *HandoffRating
	for j, r := range h.Ratings {
		switch r.Verdict {
		case RatingCleared:
			if r.Actor != "user" || r.UndoesBatchID == "" {
				return fmt.Errorf("handoff %s ratings[%d]: invalid cleared entry", normID, j)
			}
			if expected != nil && !expected.IsPersonal() && expected.BatchID == r.UndoesBatchID {
				expected = nil
			}
		case RatingAgree, RatingDisagree:
			if r.IsPersonal() {
				cp := r
				expected = &cp
			} else {
				if !r.Unverified || r.Via != RatingViaOpenBotChat || r.BatchID == "" || r.BatchHash == "" {
					return fmt.Errorf("handoff %s ratings[%d]: invalid chat rating metadata", normID, j)
				}
				if expected == nil || !expected.IsPersonal() {
					cp := r
					expected = &cp
				}
			}
		default:
			return fmt.Errorf("handoff %s ratings[%d]: invalid verdict %q", normID, j, r.Verdict)
		}
	}
	if (h.Rating == nil) != (expected == nil) || (h.Rating != nil && *h.Rating != *expected) {
		return fmt.Errorf("handoff %s current rating disagrees with ratings history", normID)
	}
	return nil
}

// BatchHistory reads handoffs strictly and reports live rating history for (batchID, batchHash) and requested IDs.
func (s Handoffs) BatchHistory(batchID, batchHash, expectedBoss string, ids []string) (map[string]HandoffBatchHistoryEntry, error) {
	all, err := s.read()
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 && len(all) == 0 {
		return nil, fmt.Errorf("handoffs store %s is missing or empty", s.path)
	}
	if err := validateNoCardHandoffs(all); err != nil {
		return nil, err
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		if norm := NormalizeHandoffID(id); norm != "" {
			want[norm] = true
		}
	}
	out := make(map[string]HandoffBatchHistoryEntry, len(want))
	for i := len(all) - 1; i >= 0; i-- {
		normID := NormalizeHandoffID(all[i].ID)
		if !all[i].IsNoCardWork() || all[i].Pending || normID == "" {
			continue
		}
		var inHistory, undone bool
		var verdict, gotHash string
		for _, r := range all[i].Ratings {
			if r.BatchID == batchID && r.Verdict != RatingCleared {
				if expectedBoss != "" && all[i].Boss != expectedBoss {
					return nil, fmt.Errorf("handoff %s carries batch %s but belongs to %q, not %q", normID, batchID, all[i].Boss, expectedBoss)
				}
				if batchHash != "" && r.BatchHash != batchHash {
					return nil, fmt.Errorf("handoff %s has batch %s hash %q, want %q", normID, batchID, r.BatchHash, batchHash)
				}
				inHistory = true
				verdict = r.Verdict
				gotHash = r.BatchHash
			}
			if r.Verdict == RatingCleared && r.Actor == "user" && r.UndoesBatchID == batchID {
				undone = true
			}
		}
		if expectedBoss != "" && all[i].Boss != expectedBoss {
			continue
		}
		if !inHistory && !want[normID] {
			continue
		}
		var curCopy *HandoffRating
		if all[i].Rating != nil {
			cp := *all[i].Rating
			curCopy = &cp
		}
		out[normID] = HandoffBatchHistoryEntry{
			ID:                   normID,
			InHistory:            inHistory,
			BatchHash:            gotHash,
			Verdict:              verdict,
			Undone:               undone,
			CurrentRating:        curCopy,
			SupersededByPersonal: inHistory && all[i].Rating.IsPersonal(),
			FalseStart:           all[i].FalseStart,
		}
	}
	return out, nil
}
