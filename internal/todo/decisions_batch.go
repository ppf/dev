package todo

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
)

// Outcomes returned by Store.RateFromChatBatch.
const (
	ChatRatingApplied         = "applied"
	ChatRatingSkippedPersonal = "skipped_personal_rating"
	ChatRatingSkippedOverrule = "skipped_overruled"
	ChatRatingSkippedRated    = "skipped_already_rated"
	ChatRatingSkippedChanged  = "skipped_changed"
)

// Outcomes returned by Store.UndoChatBatch.
const (
	ChatUndoUndone        = "undone"
	ChatUndoKeptPersonal  = "kept_personal"
	ChatUndoAlreadyUndone = "already_undone"
	ChatUndoKeptNewer     = "kept_newer"
)

// ChatRatingInput holds one unverified rating from an OpenBot chat batch.
type ChatRatingInput struct {
	DecisionSeq       uint64
	Verdict           string
	WhyNot            string
	Pick              string
	BatchID           string
	BatchHash         string
	Mode              string // "batch" | "individual"
	Bot               string
	Proposed          string
	UserQuote         string
	ConfirmQuote      string
	ExpectedStateHash string
	// RecheckPolicy, when non-nil, is called under the list and journal locks right before committing a write.
	RecheckPolicy func() error
}

// ChatRatingResult reports the outcome of applying one unverified chat-batch rating to a journal decision.
type ChatRatingResult struct {
	Status         string
	RatingSeq      uint64
	AlreadyPresent bool
	Reason         string
}

// ChatUndoItem reports the outcome of undoing one journal decision rating from a batch.
type ChatUndoItem struct {
	Project     string `json:"project"`
	DecisionSeq uint64 `json:"decision_seq"`
	RatingSeq   uint64 `json:"rating_seq"`
	UndoSeq     uint64 `json:"undo_seq,omitempty"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
}

// BatchHistoryEntry summarizes the live journal state of one decisionSeq relative to a rating batch.
type BatchHistoryEntry struct {
	DecisionSeq          uint64
	InHistory            bool
	RatingSeq            uint64
	Verdict              string
	Undone               bool
	UndoSeq              uint64
	CurrentRating        *DecisionRating
	SupersededByPersonal bool
	Overruled            bool
}

// DecisionStateHash computes the canonical SHA-256 fingerprint of decisionSeq in events.
// It detects any change to the decision snapshot, overrule state, taken-back status, or effective rating.
func DecisionStateHash(events []openbot.Event, project string, decisionSeq uint64) (string, bool) {
	h, ok := DecisionStateHashes(events, project)[decisionSeq]
	return h, ok
}

// DecisionStateHashes computes canonical state hashes for every projected record in events, keyed by seq.
func DecisionStateHashes(events []openbot.Event, project string) map[uint64]string {
	meta := make(map[uint64]struct {
		askKey string
		rev    uint64
	})
	latestAskSeq := make(map[string]uint64)
	for _, ev := range events {
		if ev.Project != project {
			continue
		}
		if ev.Type == "settle" || ev.Type == "answer" {
			meta[ev.Seq] = struct {
				askKey string
				rev    uint64
			}{askKey: ev.AskKey, rev: ev.Rev}
		}
		if ev.AskKey != "" && (ev.Type == "ask" || ev.Type == "ask_changed") && ev.Seq > latestAskSeq[ev.AskKey] {
			latestAskSeq[ev.AskKey] = ev.Seq
		}
	}
	recs := BuildDecisionRecords(events, DecisionReadOptions{IncludeAnswers: true}, time.Time{})
	out := make(map[uint64]string, len(recs))
	for _, rec := range recs {
		if rec.Project != project {
			continue
		}
		m := meta[rec.Seq]
		var latestAsk uint64
		if m.askKey != "" && latestAskSeq[m.askKey] > rec.Seq {
			latestAsk = latestAskSeq[m.askKey]
		}
		out[rec.Seq] = hashDecisionRecord(rec, m.askKey, m.rev, latestAsk)
	}
	return out
}

func hashDecisionRecord(rec DecisionRecord, askKey string, rev uint64, latestAskSeq uint64) string {
	var overruleSeq, lastRatingSeq uint64
	var lastVerdict string
	var lastUnverified bool
	if rec.Overrule != nil {
		overruleSeq = rec.Overrule.Seq
	}
	if rec.Rating != nil {
		lastRatingSeq = rec.Rating.Seq
		lastVerdict = rec.Rating.Verdict
		lastUnverified = rec.Rating.Unverified
	}
	payload := struct {
		Project              string           `json:"project"`
		Seq                  uint64           `json:"seq"`
		AskKey               string           `json:"ask_key"`
		Rev                  uint64           `json:"rev"`
		Kind                 string           `json:"kind"`
		Item                 int              `json:"item"`
		Type                 string           `json:"type"`
		Question             string           `json:"question"`
		Options              []DecisionOption `json:"options,omitempty"`
		Pick                 string           `json:"pick"`
		Who                  string           `json:"who"`
		Knew                 string           `json:"knew"`
		Why                  string           `json:"why"`
		Quote                string           `json:"quote"`
		Basis                string           `json:"basis"`
		Unless               string           `json:"unless"`
		TakenBack            bool             `json:"taken_back"`
		LatestAskSeq         uint64           `json:"latest_ask_seq"`
		Superseded           bool             `json:"superseded"`
		OverruleSeq          uint64           `json:"overrule_seq"`
		LastRatingSeq        uint64           `json:"last_rating_seq"`
		LastRatingVerdict    string           `json:"last_rating_verdict"`
		LastRatingUnverified bool             `json:"last_rating_unverified"`
	}{
		Project:              rec.Project,
		Seq:                  rec.Seq,
		AskKey:               askKey,
		Rev:                  rev,
		Kind:                 rec.Kind,
		Item:                 rec.Item,
		Type:                 rec.Type,
		Question:             rec.Question,
		Options:              rec.Options,
		Pick:                 rec.Pick,
		Who:                  rec.Who,
		Knew:                 rec.Knew,
		Why:                  rec.Why,
		Quote:                rec.Quote,
		Basis:                rec.Basis,
		Unless:               rec.Unless,
		TakenBack:            rec.TakenBack,
		LatestAskSeq:         latestAskSeq,
		Superseded:           rec.Superseded,
		OverruleSeq:          overruleSeq,
		LastRatingSeq:        lastRatingSeq,
		LastRatingVerdict:    lastVerdict,
		LastRatingUnverified: lastUnverified,
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// RateFromChatBatch appends an unverified OpenBot chat-batch rating row to s's project journal.
// It never pauses active rules or acquires draft-rule.lock, deduplicates by BatchID under lock after
// recovering pending outbox rows, skips items whose state changed or that already have an overrule or rating,
// and refuses the manager journal.
func (s Store) RateFromChatBatch(in ChatRatingInput, now time.Time) (ChatRatingResult, error) {
	if in.DecisionSeq == 0 {
		return ChatRatingResult{}, errors.New("decision seq must be 1 or more")
	}
	if strings.TrimSpace(in.BatchID) == "" {
		return ChatRatingResult{}, errors.New("batch_id is required")
	}
	if strings.TrimSpace(in.Bot) == "" {
		return ChatRatingResult{}, errors.New("bot name is required")
	}
	cleanWhyNot, cleanPick, err := CheckRating(in.Verdict, in.WhyNot, in.Pick)
	if err != nil {
		return ChatRatingResult{}, err
	}
	project, ok := s.recordProject()
	if !ok {
		return ChatRatingResult{}, errors.New("this list has no decision journal")
	}
	if !openbot.ValidProjectName(project) || openbot.SameProjectDir(project, sidebar.Manager) {
		return ChatRatingResult{}, fmt.Errorf("project %q is not allowed for chat batch ratings", project)
	}
	if now.IsZero() {
		now = time.Now()
	}

	var res ChatRatingResult
	err = s.locked(func() error {
		stateDir := filepath.Dir(filepath.Dir(s.path))
		hasJournal, err := openbot.HasJournal(stateDir, project)
		if err != nil {
			return err
		}
		if !hasJournal {
			return fmt.Errorf("decision journal for project %q is missing", project)
		}
		hasList, err := s.hasListFiles()
		if err != nil {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		if hasList && f.Boss != "" && f.Boss != s.boss {
			return fmt.Errorf("todo list belongs to %q, not %q", f.Boss, s.boss)
		}
		return s.withJournal(project, f, false, func(j *openbot.Journal) error {
			if err := s.recoverJournal(j, &f, false); err != nil {
				return err
			}
			events := j.Events(0, int(j.Tail()))
			if len(events) == 0 {
				return fmt.Errorf("decision journal for project %q is empty", project)
			}

			// Per-item dedup across all raw journal rows so retries after a crash or later personal upgrade
			// never append a duplicate row for the same batch. Fail loud on corrupt rating rows.
			for _, ev := range events {
				if ev.Type != "rating" {
					continue
				}
				var rt ratingData
				if err := json.Unmarshal(ev.Data, &rt); err != nil || rt.DecisionSeq == 0 || rt.Verdict == "" {
					return fmt.Errorf("corrupt rating row %s:%d in journal", project, ev.Seq)
				}
				if rt.DecisionSeq == in.DecisionSeq && rt.BatchID == in.BatchID && rt.Verdict != "cleared" {
					res = ChatRatingResult{
						Status:         ChatRatingApplied,
						RatingSeq:      ev.Seq,
						AlreadyPresent: true,
					}
					return nil
				}
			}

			if in.RecheckPolicy != nil {
				if err := in.RecheckPolicy(); err != nil {
					return err
				}
			}

			var target *openbot.Event
			for _, ev := range events {
				if ev.Seq == in.DecisionSeq {
					e := ev
					target = &e
					break
				}
			}
			if target == nil || !rateableEvent(*target) {
				res = ChatRatingResult{Status: ChatRatingSkippedChanged, Reason: "decision not found or not rateable"}
				return nil
			}

			recs := BuildDecisionRecords(events, DecisionReadOptions{IncludeAnswers: true}, now)
			var rec DecisionRecord
			foundRec := false
			for _, r := range recs {
				if r.Project == project && r.Seq == in.DecisionSeq {
					rec = r
					foundRec = true
					break
				}
			}
			if !foundRec {
				res = ChatRatingResult{Status: ChatRatingSkippedChanged, Reason: "decision record not found"}
				return nil
			}
			if rec.Overrule != nil {
				res = ChatRatingResult{Status: ChatRatingSkippedOverrule, Reason: "decision was overruled after batch proposal"}
				return nil
			}
			if rec.Rating.IsPersonal() {
				res = ChatRatingResult{Status: ChatRatingSkippedPersonal, Reason: "personal rating recorded after batch proposal"}
				return nil
			}
			if rec.Rating != nil {
				res = ChatRatingResult{Status: ChatRatingSkippedRated, Reason: "already rated after batch proposal"}
				return nil
			}
			if !rec.Rateable() || rec.Superseded {
				res = ChatRatingResult{Status: ChatRatingSkippedChanged, Reason: "decision is no longer rateable"}
				return nil
			}
			var latestAsk uint64
			if target.AskKey != "" {
				for _, ev := range events {
					if ev.Project == project && ev.AskKey == target.AskKey && (ev.Type == "ask" || ev.Type == "ask_changed") && ev.Seq > rec.Seq && ev.Seq > latestAsk {
						latestAsk = ev.Seq
					}
				}
			}
			liveHash := hashDecisionRecord(rec, target.AskKey, target.Rev, latestAsk)
			if in.ExpectedStateHash != "" && liveHash != in.ExpectedStateHash {
				res = ChatRatingResult{Status: ChatRatingSkippedChanged, Reason: "decision state changed after batch proposal"}
				return nil
			}

			if cleanPick != "" {
				var dec decisionData
				if json.Unmarshal(target.Data, &dec) == nil {
					for _, opt := range dec.Snapshot.Options {
						if strings.EqualFold(opt.Label, cleanPick) {
							cleanPick = opt.Label
							break
						}
					}
				}
			}

			raw, err := json.Marshal(ratingData{
				DecisionSeq:  target.Seq,
				Verdict:      in.Verdict,
				WhyNot:       cleanWhyNot,
				Pick:         cleanPick,
				Unverified:   true,
				SourceLabel:  ChatUnverifiedLabelPL,
				BatchID:      in.BatchID,
				BatchHash:    in.BatchHash,
				Mode:         in.Mode,
				Bot:          in.Bot,
				Proposed:     cmp.Or(in.Proposed, in.Verdict),
				UserQuote:    in.UserQuote,
				ConfirmQuote: in.ConfirmQuote,
			})
			if err != nil {
				return err
			}
			ev := openbot.Event{
				At:      now.UTC(),
				Type:    "rating",
				Project: project,
				Actor:   "bot:" + in.Bot,
				Via:     ViaOpenBotChat,
				AskKey:  target.AskKey,
				Rev:     target.Rev,
				Item:    target.Item,
				Data:    raw,
			}

			var written openbot.Event
			if hasList {
				if f.OpenBot == nil {
					f.OpenBot = &journalState{}
					j.Acknowledge(&f.OpenBot.Outbox)
				}
				f.OpenBot.stage(project, j.Tail(), []openbot.Event{ev})
				staged := f.OpenBot.Pending[len(f.OpenBot.Pending)-1]
				if err := s.writeList(f, true); err != nil {
					return err
				}
				if err := s.recoverJournal(j, &f, false); err != nil {
					return err
				}
				written = staged
			} else {
				written, err = j.Append(ev)
				if err != nil {
					return err
				}
			}
			res = ChatRatingResult{
				Status:    ChatRatingApplied,
				RatingSeq: written.Seq,
			}
			return nil
		})
	})
	return res, err
}

// UndoChatBatch appends user "cleared" rating rows reverting every unverified chat rating in s's project journal
// written by batchID. Preserves history, never overwrites a personal rating or overrule, and is idempotent on repeat.
// Refused in agent or bot sessions.
func (s Store) UndoChatBatch(batchID, reason string, now time.Time) ([]ChatUndoItem, error) {
	if agent.InAgent() {
		return nil, errors.New("refused in an agent's session: only the user may undo a rating batch")
	}
	if strings.TrimSpace(batchID) == "" {
		return nil, errors.New("batch_id is required")
	}
	cleanReason := Clean(reason)
	if n := utf8.RuneCountInString(cleanReason); n > MaxWhyNot {
		return nil, fmt.Errorf("--reason is %d characters, at most %d", n, MaxWhyNot)
	}
	project, ok := s.recordProject()
	if !ok {
		return nil, errors.New("this list has no decision journal")
	}
	if !openbot.ValidProjectName(project) || openbot.SameProjectDir(project, sidebar.Manager) {
		return nil, fmt.Errorf("project %q is not allowed for chat batch undo", project)
	}
	if now.IsZero() {
		now = time.Now()
	}

	var items []ChatUndoItem
	err := s.locked(func() error {
		stateDir := filepath.Dir(filepath.Dir(s.path))
		hasJournal, err := openbot.HasJournal(stateDir, project)
		if err != nil || !hasJournal {
			return err
		}
		hasList, err := s.hasListFiles()
		if err != nil {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		if hasList && f.Boss != "" && f.Boss != s.boss {
			return fmt.Errorf("todo list belongs to %q, not %q", f.Boss, s.boss)
		}
		return s.withJournal(project, f, false, func(j *openbot.Journal) error {
			if err := s.recoverJournal(j, &f, false); err != nil {
				return err
			}
			events := j.Events(0, int(j.Tail()))

			type batchRow struct {
				decisionSeq uint64
				ratingSeq   uint64
				askKey      string
				rev         uint64
				item        int
			}
			batchRows := make(map[uint64]batchRow)
			undoneSeqs := make(map[uint64]uint64)
			var order []uint64

			for _, ev := range events {
				if ev.Type != "rating" {
					continue
				}
				var rt ratingData
				if err := json.Unmarshal(ev.Data, &rt); err != nil || rt.DecisionSeq == 0 || rt.Verdict == "" {
					return fmt.Errorf("corrupt rating row %s:%d in journal", project, ev.Seq)
				}
				if rt.Verdict == "cleared" && ev.Actor == "user" && rt.UndoesBatchID == batchID {
					undoneSeqs[rt.DecisionSeq] = ev.Seq
					continue
				}
				if rt.BatchID == batchID && rt.Verdict != "cleared" {
					if _, exists := batchRows[rt.DecisionSeq]; !exists {
						order = append(order, rt.DecisionSeq)
					}
					batchRows[rt.DecisionSeq] = batchRow{
						decisionSeq: rt.DecisionSeq,
						ratingSeq:   ev.Seq,
						askKey:      ev.AskKey,
						rev:         ev.Rev,
						item:        ev.Item,
					}
				}
			}
			if len(order) == 0 {
				return nil
			}
			slices.Sort(order)

			recs := BuildDecisionRecords(events, DecisionReadOptions{IncludeAnswers: true}, now)
			recBySeq := make(map[uint64]DecisionRecord, len(recs))
			for _, r := range recs {
				if r.Project == project {
					recBySeq[r.Seq] = r
				}
			}

			var toAppend []openbot.Event
			appendIdx := make([]int, 0, len(order))
			items = make([]ChatUndoItem, 0, len(order))

			for _, dseq := range order {
				br := batchRows[dseq]
				it := ChatUndoItem{
					Project:     project,
					DecisionSeq: dseq,
					RatingSeq:   br.ratingSeq,
				}
				if uSeq := undoneSeqs[dseq]; uSeq != 0 {
					it.Status = ChatUndoAlreadyUndone
					it.UndoSeq = uSeq
					items = append(items, it)
					continue
				}
				rec := recBySeq[dseq]
				if rec.Overrule != nil || rec.Rating.IsPersonal() {
					it.Status = ChatUndoKeptPersonal
					it.Reason = "personal rating or overrule is effective"
					items = append(items, it)
					continue
				}
				if rec.Rating == nil {
					it.Status = ChatUndoAlreadyUndone
					items = append(items, it)
					continue
				}
				if rec.Rating.BatchID != batchID {
					it.Status = ChatUndoKeptNewer
					it.Reason = fmt.Sprintf("superseded by newer batch %s", rec.Rating.BatchID)
					items = append(items, it)
					continue
				}

				raw, err := json.Marshal(ratingData{
					DecisionSeq:   dseq,
					Verdict:       "cleared",
					UndoesBatchID: batchID,
					UndoesSeq:     br.ratingSeq,
					UndoReason:    cleanReason,
				})
				if err != nil {
					return err
				}
				toAppend = append(toAppend, openbot.Event{
					At:      now.UTC(),
					Type:    "rating",
					Project: project,
					Actor:   "user",
					Via:     "cli",
					AskKey:  br.askKey,
					Rev:     br.rev,
					Item:    br.item,
					Data:    raw,
				})
				it.Status = ChatUndoUndone
				appendIdx = append(appendIdx, len(items))
				items = append(items, it)
			}

			if len(toAppend) == 0 {
				return nil
			}
			if hasList {
				if f.OpenBot == nil {
					f.OpenBot = &journalState{}
					j.Acknowledge(&f.OpenBot.Outbox)
				}
				startIdx := len(f.OpenBot.Pending)
				f.OpenBot.stage(project, j.Tail(), toAppend)
				staged := slices.Clone(f.OpenBot.Pending[startIdx:])
				if err := s.writeList(f, true); err != nil {
					return err
				}
				if err := s.recoverJournal(j, &f, false); err != nil {
					return err
				}
				for i, idx := range appendIdx {
					items[idx].UndoSeq = staged[i].Seq
				}
				return nil
			}
			written, err := j.AppendAll(toAppend)
			if err != nil {
				return err
			}
			for i, idx := range appendIdx {
				items[idx].UndoSeq = written[i].Seq
			}
			return nil
		})
	})
	return items, err
}

// ReadJournalChecked reads events from s's project journal strictly: unlike ReadJournalReadOnly,
// it refuses a nonempty journal whose source binding is missing (openbot.ErrNoSource), a mismatched
// persisted list owner (f.Boss != s.boss), or any corrupt rating row.
func (s Store) ReadJournalChecked(now time.Time) ([]openbot.Event, error) {
	project, ok := s.recordProject()
	if !ok {
		return nil, errors.New("this list has no decision journal")
	}
	if !openbot.ValidProjectName(project) || openbot.SameProjectDir(project, sidebar.Manager) {
		return nil, fmt.Errorf("project %q is not allowed for chat batch ratings", project)
	}
	stateDir := filepath.Dir(filepath.Dir(s.path))
	var events []openbot.Event
	err := s.locked(func() error {
		hasJournal, err := openbot.HasJournal(stateDir, project)
		if err != nil {
			return err
		}
		hasList, err := s.hasListFiles()
		if err != nil {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		if hasList && f.Boss != "" && f.Boss != s.boss {
			return fmt.Errorf("todo list belongs to %q, not %q", f.Boss, s.boss)
		}
		if !hasJournal {
			if hasList && f.OpenBot != nil && (f.OpenBot.Enabled || f.OpenBot.Ack > 0 || len(f.OpenBot.Pending) > 0) {
				return fmt.Errorf("decision journal for project %q is missing (todo list expects ack=%d)", project, f.OpenBot.Ack)
			}
			return nil
		}
		return s.withJournal(project, f, false, func(j *openbot.Journal) error {
			if err := s.recoverJournal(j, &f, false); err != nil {
				return err
			}
			events = j.Events(0, int(j.Tail()))
			for _, ev := range events {
				if ev.Type != "rating" {
					continue
				}
				var rt ratingData
				if err := json.Unmarshal(ev.Data, &rt); err != nil || rt.DecisionSeq == 0 || rt.Verdict == "" {
					return fmt.Errorf("corrupt rating row %s:%d in journal", project, ev.Seq)
				}
			}
			return nil
		})
	})
	if errors.Is(err, openbot.ErrNoSource) {
		return nil, fmt.Errorf("journal for project %q has rows but no source binding: %w", project, err)
	}
	return events, err
}

// ExistingBatchIDs scans journal events and returns any distinct batch_id / undoes_batch_id values present.
func ExistingBatchIDs(events []openbot.Event) []string {
	seen := make(map[string]bool)
	var out []string
	for _, ev := range events {
		if ev.Type != "rating" {
			continue
		}
		var rt ratingData
		if json.Unmarshal(ev.Data, &rt) != nil {
			continue
		}
		for _, id := range []string{rt.BatchID, rt.UndoesBatchID} {
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	return out
}

// BatchHistory reads s's project journal strictly and reports the live state of every decisionSeq
// referenced by batchID or listed in decisionSeqs.
func (s Store) BatchHistory(batchID string, decisionSeqs []uint64, now time.Time) (map[uint64]BatchHistoryEntry, error) {
	project, ok := s.recordProject()
	if !ok {
		return nil, errors.New("this list has no decision journal")
	}
	events, err := s.ReadJournalChecked(now)
	if err != nil {
		return nil, err
	}
	if len(decisionSeqs) > 0 && len(events) == 0 {
		return nil, fmt.Errorf("decision journal for project %q is missing or empty", project)
	}
	recs := BuildDecisionRecords(events, DecisionReadOptions{IncludeAnswers: true}, now)
	recBySeq := make(map[uint64]DecisionRecord, len(recs))
	for _, r := range recs {
		if r.Project == project {
			recBySeq[r.Seq] = r
		}
	}

	out := make(map[uint64]BatchHistoryEntry, len(decisionSeqs))
	for _, seq := range decisionSeqs {
		rec := recBySeq[seq]
		out[seq] = BatchHistoryEntry{
			DecisionSeq:   seq,
			CurrentRating: rec.Rating,
			Overruled:     rec.Overrule != nil,
		}
	}
	for _, ev := range events {
		if ev.Type != "rating" {
			continue
		}
		var rt ratingData
		if err := json.Unmarshal(ev.Data, &rt); err != nil || rt.DecisionSeq == 0 || rt.Verdict == "" {
			return nil, fmt.Errorf("corrupt rating row %s:%d in journal", project, ev.Seq)
		}
		if rt.BatchID == batchID && rt.Verdict != "cleared" {
			e := out[rt.DecisionSeq]
			e.DecisionSeq = rt.DecisionSeq
			e.InHistory = true
			e.RatingSeq = ev.Seq
			e.Verdict = rt.Verdict
			rec := recBySeq[rt.DecisionSeq]
			e.CurrentRating = rec.Rating
			e.Overruled = rec.Overrule != nil
			e.SupersededByPersonal = rec.Overrule != nil || rec.Rating.IsPersonal()
			out[rt.DecisionSeq] = e
		}
		if rt.Verdict == "cleared" && ev.Actor == "user" && rt.UndoesBatchID == batchID {
			e := out[rt.DecisionSeq]
			e.DecisionSeq = rt.DecisionSeq
			e.Undone = true
			e.UndoSeq = ev.Seq
			rec := recBySeq[rt.DecisionSeq]
			e.CurrentRating = rec.Rating
			e.Overruled = rec.Overrule != nil
			e.SupersededByPersonal = rec.Overrule != nil || rec.Rating.IsPersonal()
			out[rt.DecisionSeq] = e
		}
	}
	for seq, e := range out {
		if e.InHistory && !e.SupersededByPersonal {
			e.SupersededByPersonal = e.Overruled || e.CurrentRating.IsPersonal()
			out[seq] = e
		}
	}
	return out, nil
}
