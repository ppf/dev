package inbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// HandoffChatRatingInput holds one unverified OpenBot chat-batch rating for a no-card handoff.
type HandoffChatRatingInput struct {
	ID                string
	ExpectedBoss      string
	Verdict           string
	WhyNot            string
	BatchID           string
	BatchHash         string
	Mode              string // "batch" | "individual"
	Bot               string
	Proposed          string
	UserQuote         string
	ConfirmQuote      string
	ExpectedStateHash string
	// RecheckPolicy, when non-nil, is called under the handoffs lock right before writing.
	RecheckPolicy func() error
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
	Verdict              string
	Undone               bool
	CurrentRating        *HandoffRating
	SupersededByPersonal bool
	FalseStart           bool
}

// HandoffStateHash computes the canonical SHA-256 fingerprint of a no-card handoff.
func HandoffStateHash(h Handoff) string {
	var effVerdict string
	var effUnverified bool
	if h.Rating != nil {
		effVerdict = h.Rating.Verdict
		effUnverified = h.Rating.Unverified
	}
	payload := struct {
		ID                  string `json:"id"`
		Kind                string `json:"kind"`
		Boss                string `json:"boss"`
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
	}{
		ID:                  NormalizeHandoffID(h.ID),
		Kind:                h.Kind,
		Boss:                h.Boss,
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
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// RateNoCardFromChatBatch records an unverified OpenBot chat-batch rating on a delivered no-card handoff.
// Deduplicates by BatchID under lock across Ratings history, enforces ExpectedBoss and ExpectedStateHash,
// never overwrites personal ratings or stopped/cancelling handoffs, and never alters work or card policy.
func (s Handoffs) RateNoCardFromChatBatch(in HandoffChatRatingInput, now time.Time) (HandoffChatRatingResult, error) {
	wantID := NormalizeHandoffID(in.ID)
	if wantID == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: invalid handoff id %q (expected H<n>)", ErrRatingInvalid, in.ID)
	}
	if strings.TrimSpace(in.ExpectedBoss) == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: expected boss is required", ErrRatingInvalid)
	}
	if strings.TrimSpace(in.BatchID) == "" {
		return HandoffChatRatingResult{}, fmt.Errorf("%w: batch_id is required", ErrRatingInvalid)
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

// UndoChatBatch reverts every unverified chat-batch rating written by batchID on delivered no-card handoffs,
// appending a user "cleared" entry to Ratings and setting Rating to nil while preserving history and personal ratings.
// Refused in agent or bot sessions.
func (s Handoffs) UndoChatBatch(batchID, expectedBoss, reason string, now time.Time) ([]HandoffUndoItem, error) {
	if agent.InAgent() {
		return nil, ErrRatingUserOnly
	}
	if strings.TrimSpace(batchID) == "" {
		return nil, errors.New("batch_id is required")
	}
	cleanReason := strings.TrimSpace(reason)
	if n := utf8.RuneCountInString(cleanReason); n > MaxRatingWhyNot {
		return nil, fmt.Errorf("%w: reason is %d characters, at most %d", ErrRatingInvalid, n, MaxRatingWhyNot)
	}
	if now.IsZero() {
		now = time.Now()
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
	if err := validateNoCardHandoffs(all); err != nil {
		return nil, err
	}

	seen := make(map[string]bool)
	var items []HandoffUndoItem
	dirty := false
	for i := len(all) - 1; i >= 0; i-- {
		normID := NormalizeHandoffID(all[i].ID)
		if !all[i].IsNoCardWork() || all[i].Pending || normID == "" || seen[normID] {
			continue
		}
		seen[normID] = true
		if expectedBoss != "" && all[i].Boss != expectedBoss {
			continue
		}
		hasBatch := false
		alreadyUndone := false
		for _, r := range all[i].Ratings {
			if r.BatchID == batchID && r.Verdict != RatingCleared {
				hasBatch = true
			}
			if r.Verdict == RatingCleared && r.Actor == "user" && r.UndoesBatchID == batchID {
				alreadyUndone = true
			}
		}
		if !hasBatch {
			continue
		}
		if alreadyUndone {
			items = append(items, HandoffUndoItem{ID: normID, Status: HandoffUndoAlreadyUndone})
			continue
		}
		if all[i].Rating.IsPersonal() {
			items = append(items, HandoffUndoItem{ID: normID, Status: HandoffUndoKeptPersonal, Reason: "personal rating is effective"})
			continue
		}
		if all[i].Rating == nil {
			items = append(items, HandoffUndoItem{ID: normID, Status: HandoffUndoAlreadyUndone})
			continue
		}
		if all[i].Rating.BatchID != batchID {
			items = append(items, HandoffUndoItem{
				ID:     normID,
				Status: HandoffUndoKeptNewer,
				Reason: fmt.Sprintf("superseded by newer batch %s", all[i].Rating.BatchID),
			})
			continue
		}
		undoEntry := HandoffRating{
			Verdict:       RatingCleared,
			Actor:         "user",
			Via:           "cli",
			At:            now.Unix(),
			UndoesBatchID: batchID,
			UndoReason:    cleanReason,
		}
		all[i].Ratings = append(all[i].Ratings, undoEntry)
		all[i].Rating = nil
		dirty = true
		items = append(items, HandoffUndoItem{ID: normID, Status: HandoffUndoUndone})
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

// ReadNoCardChecked reads all handoffs strictly (refusing null, {}, corrupt entries, or duplicate delivered IDs)
// and returns them newest-first alongside any batch IDs already recorded in handoff Ratings.
func (s Handoffs) ReadNoCardChecked() ([]Handoff, []string, error) {
	all, err := s.read()
	if err != nil {
		return nil, nil, err
	}
	if err := validateNoCardHandoffs(all); err != nil {
		return nil, nil, err
	}
	seenBatch := make(map[string]bool)
	var batchIDs []string
	var noCard []Handoff
	for i := len(all) - 1; i >= 0; i-- {
		h := all[i]
		for _, r := range h.Ratings {
			for _, id := range []string{r.BatchID, r.UndoesBatchID} {
				if id != "" && !seenBatch[id] {
					seenBatch[id] = true
					batchIDs = append(batchIDs, id)
				}
			}
		}
		if h.IsNoCardWork() && !h.Pending {
			noCard = append(noCard, h)
		}
	}
	slices.Sort(batchIDs)
	return noCard, batchIDs, nil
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
		if normID == "" {
			continue
		}
		if seenID[normID] {
			return fmt.Errorf("handoffs has duplicate delivered id %s", normID)
		}
		seenID[normID] = true
	}
	return nil
}

// BatchHistory reads handoffs strictly and reports live rating history for batchID and the requested IDs.
func (s Handoffs) BatchHistory(batchID, expectedBoss string, ids []string) (map[string]HandoffBatchHistoryEntry, error) {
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
	seen := make(map[string]bool)
	for i := len(all) - 1; i >= 0; i-- {
		normID := NormalizeHandoffID(all[i].ID)
		if !all[i].IsNoCardWork() || all[i].Pending || normID == "" || seen[normID] {
			continue
		}
		seen[normID] = true
		if expectedBoss != "" && all[i].Boss != expectedBoss {
			continue
		}
		inHistory := false
		verdict := ""
		undone := false
		for _, r := range all[i].Ratings {
			if r.BatchID == batchID && r.Verdict != RatingCleared {
				inHistory = true
				verdict = r.Verdict
			}
			if r.Verdict == RatingCleared && r.Actor == "user" && r.UndoesBatchID == batchID {
				undone = true
			}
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
			Verdict:              verdict,
			Undone:               undone,
			CurrentRating:        curCopy,
			SupersededByPersonal: inHistory && all[i].Rating.IsPersonal(),
			FalseStart:           all[i].FalseStart,
		}
	}
	return out, nil
}
