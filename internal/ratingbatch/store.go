package ratingbatch

import (
	"bytes"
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

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

// Store manages the single state-wide append-only rating-batches log for a tmux server.
type Store struct {
	logPath   string
	stateDir  string
	serverKey string
	socket    string
	// TTL overrides DefaultTTL when positive (for tests).
	TTL time.Duration
	// Scrub optionally scrubs home directory paths from text fields returned to bots.
	Scrub func(string) string
	// OnBeforeWriteItem is an optional test hook invoked right before each item write in Apply.
	OnBeforeWriteItem func(ref string) error
	// OnBeforeUndoHandoffs is an optional test hook invoked after journal undo and before handoff undo (for crash tests).
	OnBeforeUndoHandoffs func() error
	// OnBeforeUndoDone is an optional test hook invoked after store undos and before appending undo_done (for crash tests).
	OnBeforeUndoDone func() error
}

// Open returns the rating batch store for socket backed by <StateDir>/rating-batches/log.jsonl.
func Open(socket string) (Store, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Store{}, err
	}
	return Store{
		logPath:   filepath.Join(dir, "rating-batches", "log.jsonl"),
		stateDir:  dir,
		serverKey: config.ServerKey(socket),
		socket:    socket,
	}, nil
}

func (s Store) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return DefaultTTL
}

func (s Store) scrub(v string) string {
	if s.Scrub == nil {
		return v
	}
	return s.Scrub(v)
}

func (s Store) lockPath() string {
	return filepath.Join(filepath.Dir(s.logPath), "log")
}

// Append-only log entry kinds.
const (
	kindPropose      = "propose"
	kindApplyBegin   = "apply_begin"
	kindApplyAborted = "apply_aborted"
	kindApplyDone    = "apply_done"
	kindUndoBegin    = "undo_begin"
	kindUndoDone     = "undo_done"
)

type logEntry struct {
	Seq        uint64           `json:"seq"`
	PrevHash   string           `json:"prev_hash"`
	Hash       string           `json:"hash"`
	At         int64            `json:"at"`
	ServerKey  string           `json:"server_key"`
	Kind       string           `json:"kind"`
	BatchID    string           `json:"batch_id"`
	RequestID  string           `json:"request_id,omitempty"`
	Propose    *proposeEvent    `json:"propose,omitempty"`
	ApplyBegin *applyBeginEvent `json:"apply_begin,omitempty"`
	ApplyDone  *applyDoneEvent  `json:"apply_done,omitempty"`
	UndoBegin  *undoBeginEvent  `json:"undo_begin,omitempty"`
}

type proposeEvent struct {
	BatchHash   string      `json:"batch_hash"`
	Project     string      `json:"project"`
	By          string      `json:"by"`
	PayloadHash string      `json:"payload_hash"`
	ExpiresAt   int64       `json:"expires_at"`
	Items       []BatchItem `json:"items"`
}

type applyBeginEvent struct {
	BatchHash    string                   `json:"batch_hash"`
	By           string                   `json:"by"`
	PayloadHash  string                   `json:"payload_hash"`
	Selection    normalizedApplySelection `json:"selection"`
	UserReply    string                   `json:"user_reply"`
	ConfirmReply string                   `json:"confirm_reply"`
	Targets      []ApplyTarget            `json:"targets"`
}

type applyDoneEvent struct {
	Summary       ApplySummary      `json:"summary"`
	Results       []ApplyItemResult `json:"results"`
	RemainingRefs []string          `json:"remaining_refs"`
}

type undoBeginEvent struct {
	Reason string `json:"reason"`
}

type reqUsage struct {
	Kind      string
	BatchID   string
	ServerKey string
}

type logState struct {
	existed     bool
	raw         []byte
	tailSeq     uint64
	tailHash    string
	nextBatchID int
	batches     map[string]*Batch
	usedReq     map[string]reqUsage
}

func hashLogEntry(e logEntry) string {
	e.Hash = ""
	data, _ := json.Marshal(e)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s Store) lookupOwnedBatch(st *logState, batchID string) (*Batch, error) {
	b := st.batches[batchID]
	if b == nil {
		return nil, Refused{Err: fmt.Errorf("rating batch %q not found", batchID)}
	}
	if b.ServerKey != s.serverKey {
		return nil, Refused{Err: fmt.Errorf("batch %s belongs to another tmux server", b.ID)}
	}
	if err := ValidProjectForBatch(b.Project); err != nil {
		return nil, err
	}
	return b, nil
}

func newApplyOutput(batch Batch, status string, again bool, sum ApplySummary, results []ApplyItemResult, remRefs []string, errMsg string) ApplyOutput {
	if remRefs == nil {
		remRefs = []string{}
	}
	return ApplyOutput{
		BatchID:       batch.ID,
		BatchHash:     batch.BatchHash,
		Project:       batch.Project,
		Status:        status,
		Again:         again,
		Summary:       sum,
		Results:       results,
		RemainingRefs: remRefs,
		UndoCommand:   fmt.Sprintf("dev todo decisions undo %s", batch.ID),
		Error:         errMsg,
	}
}

func (s Store) loadLog() (*logState, error) {
	st := &logState{
		nextBatchID: 1,
		batches:     make(map[string]*Batch),
		usedReq:     make(map[string]reqUsage),
	}
	data, err := os.ReadFile(s.logPath)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.existed = true
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, fmt.Errorf("rating-batches log %s is empty or truncated", s.logPath)
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	for i, line := range lines {
		var e logEntry
		if err := decodeStrictJSON(line, &e); err != nil {
			return nil, fmt.Errorf("rating-batches log %s line %d: %w", s.logPath, i+1, err)
		}
		if e.Seq != uint64(i+1) {
			return nil, fmt.Errorf("rating-batches log %s line %d: got seq %d, want %d", s.logPath, i+1, e.Seq, i+1)
		}
		if e.PrevHash != st.tailHash {
			return nil, Refused{Err: fmt.Errorf("rating-batches log %s line %d: prev_hash mismatch", s.logPath, i+1)}
		}
		if e.Hash == "" || hashLogEntry(e) != e.Hash {
			return nil, Refused{Err: fmt.Errorf("rating-batches log %s line %d: failed integrity check", s.logPath, i+1)}
		}
		if e.At <= 0 || strings.TrimSpace(e.ServerKey) == "" {
			return nil, fmt.Errorf("rating-batches log %s line %d: missing timestamp or server_key", s.logPath, i+1)
		}
		normID, err := ParseBatchID(e.BatchID)
		if err != nil || normID != e.BatchID {
			return nil, fmt.Errorf("rating-batches log %s line %d: invalid batch_id %q", s.logPath, i+1, e.BatchID)
		}
		if err := st.applyEntry(e, s.logPath, i+1); err != nil {
			return nil, err
		}
		st.tailSeq = e.Seq
		st.tailHash = e.Hash
	}
	st.raw = data
	return st, nil
}

func (st *logState) applyEntry(e logEntry, path string, lineNum int) error {
	switch e.Kind {
	case kindPropose:
		if e.Propose == nil || e.ApplyBegin != nil || e.ApplyDone != nil || e.UndoBegin != nil {
			return fmt.Errorf("rating-batches log %s line %d: malformed propose entry", path, lineNum)
		}
		wantID := fmt.Sprintf("rb%d", st.nextBatchID)
		if e.BatchID != wantID {
			return fmt.Errorf("rating-batches log %s line %d: got batch_id %s, want %s", path, lineNum, e.BatchID, wantID)
		}
		if strings.TrimSpace(e.RequestID) == "" {
			return fmt.Errorf("rating-batches log %s line %d: missing request_id", path, lineNum)
		}
		if _, dup := st.usedReq[e.RequestID]; dup {
			return fmt.Errorf("rating-batches log %s line %d: duplicate request_id %q", path, lineNum, e.RequestID)
		}
		p := e.Propose
		if p.Project != AllowedProject || checkSignature(p.By) != nil || len(p.Items) == 0 || p.ExpiresAt <= e.At || p.PayloadHash == "" {
			return fmt.Errorf("rating-batches log %s line %d: invalid propose metadata", path, lineNum)
		}
		b := &Batch{
			ID:                 e.BatchID,
			ServerKey:          e.ServerKey,
			BatchHash:          p.BatchHash,
			Project:            p.Project,
			By:                 p.By,
			ProposeRequestID:   e.RequestID,
			ProposePayloadHash: p.PayloadHash,
			Status:             StatusProposed,
			CreatedAt:          e.At,
			ExpiresAt:          p.ExpiresAt,
			Items:              slices.Clone(p.Items),
		}
		if ComputeBatchHash(*b) != b.BatchHash {
			return Refused{Err: fmt.Errorf("rating-batches log %s line %d: batch %s failed integrity check", path, lineNum, b.ID)}
		}
		st.batches[b.ID] = b
		st.usedReq[e.RequestID] = reqUsage{Kind: kindPropose, BatchID: b.ID, ServerKey: e.ServerKey}
		st.nextBatchID++
		return nil

	case kindApplyBegin:
		if e.ApplyBegin == nil || e.Propose != nil || e.ApplyDone != nil || e.UndoBegin != nil {
			return fmt.Errorf("rating-batches log %s line %d: malformed apply_begin entry", path, lineNum)
		}
		b := st.batches[e.BatchID]
		if b == nil || b.ServerKey != e.ServerKey || b.Status != StatusProposed {
			return fmt.Errorf("rating-batches log %s line %d: invalid apply_begin transition for %s", path, lineNum, e.BatchID)
		}
		if strings.TrimSpace(e.RequestID) == "" {
			return fmt.Errorf("rating-batches log %s line %d: missing request_id", path, lineNum)
		}
		if _, dup := st.usedReq[e.RequestID]; dup {
			return fmt.Errorf("rating-batches log %s line %d: duplicate request_id %q", path, lineNum, e.RequestID)
		}
		ab := e.ApplyBegin
		if ab.BatchHash != b.BatchHash || checkSignature(ab.By) != nil || len(ab.Targets) == 0 {
			return fmt.Errorf("rating-batches log %s line %d: apply_begin mismatch for %s", path, lineNum, e.BatchID)
		}
		if hashApplyPayload(b.ID, b.BatchHash, ab.By, ab.Selection, ab.UserReply, ab.ConfirmReply) != ab.PayloadHash {
			return Refused{Err: fmt.Errorf("rating-batches log %s line %d: apply_begin payload hash mismatch", path, lineNum)}
		}
		b.Status = StatusApplying
		b.Apply = &ApplyRecord{
			By:           ab.By,
			RequestID:    e.RequestID,
			PayloadHash:  ab.PayloadHash,
			Selection:    ab.Selection,
			StartedAt:    e.At,
			UserReply:    ab.UserReply,
			ConfirmReply: ab.ConfirmReply,
			Targets:      slices.Clone(ab.Targets),
		}
		st.usedReq[e.RequestID] = reqUsage{Kind: kindApplyBegin, BatchID: b.ID, ServerKey: e.ServerKey}
		return nil

	case kindApplyAborted:
		if e.Propose != nil || e.ApplyBegin != nil || e.ApplyDone != nil || e.UndoBegin != nil {
			return fmt.Errorf("rating-batches log %s line %d: malformed apply_aborted entry", path, lineNum)
		}
		b := st.batches[e.BatchID]
		if b == nil || b.ServerKey != e.ServerKey || b.Status != StatusApplying || b.Apply == nil || e.RequestID != b.Apply.RequestID {
			return fmt.Errorf("rating-batches log %s line %d: invalid apply_aborted transition for %s", path, lineNum, e.BatchID)
		}
		// Keep e.RequestID permanently burned in st.usedReq while returning batch to StatusProposed.
		st.usedReq[e.RequestID] = reqUsage{Kind: kindApplyAborted, BatchID: b.ID, ServerKey: e.ServerKey}
		b.Status = StatusProposed
		b.Apply = nil
		return nil

	case kindApplyDone:
		if e.ApplyDone == nil || e.Propose != nil || e.ApplyBegin != nil || e.UndoBegin != nil {
			return fmt.Errorf("rating-batches log %s line %d: malformed apply_done entry", path, lineNum)
		}
		b := st.batches[e.BatchID]
		if b == nil || b.ServerKey != e.ServerKey || b.Status != StatusApplying || b.Apply == nil || e.RequestID != b.Apply.RequestID {
			return fmt.Errorf("rating-batches log %s line %d: invalid apply_done transition for %s", path, lineNum, e.BatchID)
		}
		ad := e.ApplyDone
		if err := validateApplyDone(b.Apply.Targets, ad); err != nil {
			return fmt.Errorf("rating-batches log %s line %d: %w", path, lineNum, err)
		}
		b.Status = StatusApplied
		b.Apply.CompletedAt = e.At
		b.Apply.Summary = ad.Summary
		b.Apply.Results = slices.Clone(ad.Results)
		b.Apply.RemainingRefs = slices.Clone(ad.RemainingRefs)
		return nil

	case kindUndoBegin:
		if e.UndoBegin == nil || e.Propose != nil || e.ApplyBegin != nil || e.ApplyDone != nil {
			return fmt.Errorf("rating-batches log %s line %d: malformed undo_begin entry", path, lineNum)
		}
		b := st.batches[e.BatchID]
		if b == nil || b.ServerKey != e.ServerKey || b.Status == StatusUndoing || b.Status == StatusUndone {
			return fmt.Errorf("rating-batches log %s line %d: invalid undo_begin transition for %s", path, lineNum, e.BatchID)
		}
		if strings.ContainsFunc(e.UndoBegin.Reason, isUnsafeDisplayRune) {
			return fmt.Errorf("rating-batches log %s line %d: unsafe undo_reason", path, lineNum)
		}
		b.Status = StatusUndoing
		b.UndoReason = e.UndoBegin.Reason
		return nil

	case kindUndoDone:
		if e.Propose != nil || e.ApplyBegin != nil || e.ApplyDone != nil || e.UndoBegin != nil {
			return fmt.Errorf("rating-batches log %s line %d: malformed undo_done entry", path, lineNum)
		}
		b := st.batches[e.BatchID]
		if b == nil || b.ServerKey != e.ServerKey || b.Status != StatusUndoing {
			return fmt.Errorf("rating-batches log %s line %d: invalid undo_done transition for %s", path, lineNum, e.BatchID)
		}
		b.Status = StatusUndone
		b.UndoneAt = e.At
		return nil

	default:
		return fmt.Errorf("rating-batches log %s line %d: unknown kind %q", path, lineNum, e.Kind)
	}
}

func validateApplyDone(targets []ApplyTarget, ad *applyDoneEvent) error {
	if len(ad.Results) != len(targets) || ad.Summary.Requested != len(targets) {
		return fmt.Errorf("apply_done results (%d) or requested (%d) disagrees with targets (%d)", len(ad.Results), ad.Summary.Requested, len(targets))
	}
	var check ApplySummary
	check.Requested = len(targets)
	for i, t := range targets {
		if ad.Results[i].Ref != t.Ref || ad.Results[i].Mode != t.Mode {
			return fmt.Errorf("apply_done result[%d] (%s/%s) disagrees with target (%s/%s)", i, ad.Results[i].Ref, ad.Results[i].Mode, t.Ref, t.Mode)
		}
		tallyApplyStatus(&check, ad.Results[i].Status)
	}
	if check.Applied != ad.Summary.Applied ||
		check.SkippedPersonalRating != ad.Summary.SkippedPersonalRating ||
		check.SkippedOverruled != ad.Summary.SkippedOverruled ||
		check.SkippedAlreadyRated != ad.Summary.SkippedAlreadyRated ||
		check.SkippedChanged != ad.Summary.SkippedChanged ||
		check.Errors != ad.Summary.Errors ||
		check.Unknown != ad.Summary.Unknown {
		return errors.New("apply_done summary counts disagree with item results")
	}
	return nil
}

func (s Store) appendEntry(st *logState, e logEntry) error {
	if err := os.MkdirAll(filepath.Dir(s.logPath), 0o700); err != nil {
		return err
	}
	e.Seq = st.tailSeq + 1
	e.PrevHash = st.tailHash
	e.ServerKey = s.serverKey
	e.Hash = hashLogEntry(e)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	nextRaw := make([]byte, 0, len(st.raw)+len(line)+1)
	nextRaw = append(nextRaw, st.raw...)
	nextRaw = append(nextRaw, line...)
	nextRaw = append(nextRaw, '\n')
	if err := openbot.WriteSnapshot(s.logPath, nextRaw, nil); err != nil {
		return err
	}
	if err := st.applyEntry(e, s.logPath, int(e.Seq)); err != nil {
		return err
	}
	st.existed = true
	st.raw = nextRaw
	st.tailSeq = e.Seq
	st.tailHash = e.Hash
	return nil
}

type liveHistoryRefs struct {
	journal  []todo.LiveBatchRef
	handoffs []inbox.HandoffLiveBatchRef
}

// loadLivePending reads dev's unrated items; botFacing refuses rows whose text could be another project's (see
// todo.ReadJournalChecked), which only the user's undo and batch view may pass over.
func (s Store) loadLivePending(project string, now time.Time, botFacing bool) (
	items []PendingItem,
	byRef map[string]PendingItem,
	skippedSecrets []string,
	counts PendingCounts,
	refs liveHistoryRefs,
	err error,
) {
	if err := ValidProjectForBatch(project); err != nil {
		return nil, nil, nil, PendingCounts{}, liveHistoryRefs{}, err
	}
	ds, err := todo.DecisionStore(project, s.socket)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, liveHistoryRefs{}, err
	}
	events, err := ds.ReadJournalChecked(now, botFacing)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, liveHistoryRefs{}, err
	}
	jRefs, err := todo.LiveBatchRefs(events, project)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, liveHistoryRefs{}, err
	}
	refs.journal = jRefs

	recs := todo.BuildDecisionRecords(events, todo.DecisionReadOptions{IncludeAnswers: true}, now)
	stateHashes := todo.DecisionStateHashes(events, project)

	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, liveHistoryRefs{}, err
	}
	noCard, hRefs, err := hs.ReadNoCardChecked()
	if err != nil {
		return nil, nil, nil, PendingCounts{}, liveHistoryRefs{}, err
	}
	refs.handoffs = hRefs

	byRef = make(map[string]PendingItem)
	for _, rec := range recs {
		if rec.Project != project || !rec.Rateable() || rec.Superseded || rec.Overrule != nil || rec.Rating != nil {
			continue
		}
		ref := fmt.Sprintf("%s:%d", project, rec.Seq)
		if DecisionContainsSecret(rec) {
			skippedSecrets = append(skippedSecrets, ref)
			continue
		}
		kind := classifyDecisionSourceKind(rec)
		older := now.Sub(rec.At) >= backlogAge
		opts := make([]todo.DecisionOption, len(rec.Options))
		for i, o := range rec.Options {
			opts[i] = todo.DecisionOption{Label: s.scrub(o.Label), Detail: s.scrub(o.Detail)}
		}
		it := PendingItem{
			Ref:         ref,
			SourceKind:  kind,
			Project:     project,
			At:          rec.At.UTC(),
			OlderThan7d: older,
			StateHash:   stateHashes[rec.Seq],
			Who:         s.scrub(rec.Who),
			Item:        rec.Item,
			Type:        s.scrub(rec.Type),
			Question:    s.scrub(rec.Question),
			Options:     opts,
			Pick:        s.scrub(rec.Pick),
			Knew:        s.scrub(rec.Knew),
			Why:         s.scrub(rec.Why),
			Quote:       s.scrub(rec.Quote),
			Basis:       s.scrub(rec.Basis),
			Unless:      s.scrub(rec.Unless),
			Rule:        rec.Rule,
		}
		items = append(items, it)
		byRef[ref] = it
		tallyPending(&counts, kind, older)
	}

	wantBoss := "boss-" + project
	for _, h := range noCard {
		if h.Boss != wantBoss || h.FalseStart || h.CancelState != "" || h.Rating != nil {
			continue
		}
		ref := inbox.NormalizeHandoffID(h.ID)
		if ref == "" {
			continue
		}
		if HandoffContainsSecret(h) {
			skippedSecrets = append(skippedSecrets, ref)
			continue
		}
		at := time.Unix(h.At, 0).UTC()
		older := now.Sub(at) >= backlogAge
		it := PendingItem{
			Ref:         ref,
			SourceKind:  SourceHandoff,
			HandoffKind: h.Kind,
			Project:     project,
			Boss:        h.Boss,
			At:          at,
			OlderThan7d: older,
			StateHash:   inbox.HandoffStateHash(h),
			Line:        s.scrub(h.Line),
			Brief:       s.scrub(h.Brief),
			Go:          s.scrub(h.Go),
			Why:         s.scrub(h.Why),
			Source:      s.scrub(h.Source),
			Delivery:    s.scrub(h.Delivery),
		}
		items = append(items, it)
		byRef[ref] = it
		tallyPending(&counts, SourceHandoff, older)
	}

	slices.SortFunc(items, func(a, b PendingItem) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return strings.Compare(a.Ref, b.Ref)
	})
	slices.Sort(skippedSecrets)
	counts.Total = len(items)
	counts.SkippedSecrets = len(skippedSecrets)
	return items, byRef, skippedSecrets, counts, refs, nil
}

func tallyPending(c *PendingCounts, kind string, older bool) {
	if older {
		c.OlderThan7d++
	}
	switch kind {
	case SourceBossDecision:
		c.BossDecision++
	case SourceManagerDecision:
		c.ManagerDecision++
	case SourceManagerRelayedAnswer:
		c.ManagerRelayedAnswer++
	case SourceHandoff:
		c.Handoff++
	}
}

// verifyHistoryAgainstLog ensures live journal and handoff batch ratings agree with log.jsonl:
// catches deleted/shortened/rolled-back logs, foreign-boss handoffs, conflicting hashes, and out-of-target refs.
func (s Store) verifyHistoryAgainstLog(st *logState, refs liveHistoryRefs) error {
	wantBoss := "boss-" + AllowedProject
	for _, r := range refs.handoffs {
		if r.Boss != wantBoss {
			return fmt.Errorf("handoff %s carries batch %s but belongs to %q, not %q", r.Ref, r.BatchID, r.Boss, wantBoss)
		}
	}
	if !st.existed {
		if len(refs.journal) > 0 {
			return fmt.Errorf("rating-batches log %s is missing while journal already contains batch %s", s.logPath, refs.journal[0].BatchID)
		}
		if len(refs.handoffs) > 0 {
			return fmt.Errorf("rating-batches log %s is missing while handoffs already contain batch %s", s.logPath, refs.handoffs[0].BatchID)
		}
		otherBatches, err := inbox.AnyBatchRatingsInDir(filepath.Join(s.stateDir, "handoffs"))
		if err != nil {
			return err
		}
		if len(otherBatches) > 0 {
			return fmt.Errorf("rating-batches log %s is missing while handoff history already contains batch %s", s.logPath, otherBatches[0])
		}
		return nil
	}

	checkOne := func(batchID, batchHash, ref string, cleared bool) error {
		b := st.batches[batchID]
		if b == nil {
			return fmt.Errorf("live history references batch %s missing from rating-batches log", batchID)
		}
		if b.ServerKey != s.serverKey {
			return fmt.Errorf("live history references batch %s owned by another tmux server", batchID)
		}
		if cleared {
			if b.Status != StatusUndoing && b.Status != StatusUndone {
				return fmt.Errorf("live history has undo for batch %s whose log status is %q", batchID, b.Status)
			}
			return nil
		}
		if batchHash != b.BatchHash {
			return fmt.Errorf("live history for %s has batch %s hash %q, log has %q", ref, batchID, batchHash, b.BatchHash)
		}
		if b.Status == StatusProposed || b.Apply == nil {
			return fmt.Errorf("live history has rating for %s from batch %s whose log status is %q", ref, batchID, b.Status)
		}
		if !slices.ContainsFunc(b.Apply.Targets, func(t ApplyTarget) bool { return t.Ref == ref }) {
			return fmt.Errorf("live history has rating for %s from batch %s outside applied targets", ref, batchID)
		}
		return nil
	}
	for _, r := range refs.journal {
		if err := checkOne(r.BatchID, r.BatchHash, r.Ref, r.Cleared); err != nil {
			return err
		}
	}
	for _, r := range refs.handoffs {
		if err := checkOne(r.BatchID, r.BatchHash, r.Ref, r.Cleared); err != nil {
			return err
		}
	}
	return nil
}

// Pending returns every rateable unrated decision and no-card handoff for project (must be "dev"),
// including backlog items older than 7 days, screening secrets out to SkippedSecretRefs.
func (s Store) Pending(project string, now time.Time) (PendingOutput, error) {
	if now.IsZero() {
		now = time.Now()
	}
	items, _, skipped, counts, _, err := s.loadLivePending(project, now, true)
	if err != nil {
		return PendingOutput{}, err
	}
	if items == nil {
		items = []PendingItem{}
	}
	if skipped == nil {
		skipped = []string{}
	}
	return PendingOutput{
		Project:           project,
		GeneratedAt:       now.UTC(),
		Counts:            counts,
		SkippedSecretRefs: skipped,
		Items:             items,
	}, nil
}

// Propose freezes a rating batch in rating-batches/log.jsonl under log.lock.
func (s Store) Propose(req ProposeRequest, now time.Time) (ProposeOutput, error) {
	if err := ValidProjectForBatch(req.Project); err != nil {
		return ProposeOutput{}, err
	}
	if err := checkSignature(req.By); err != nil {
		return ProposeOutput{}, err
	}
	if err := openbot.CheckRequestID(req.RequestID); err != nil {
		return ProposeOutput{}, InvalidInput{err}
	}
	if len(req.Items) == 0 {
		return ProposeOutput{}, InvalidInput{errors.New("items cannot be empty")}
	}
	if len(req.Items) > MaxItems {
		return ProposeOutput{}, InvalidInput{fmt.Errorf("batch has %d items, at most %d allowed", len(req.Items), MaxItems)}
	}
	if now.IsZero() {
		now = time.Now()
	}

	seenRefs := make(map[string]bool, len(req.Items))
	normInputs := make([]ProposeItemInput, 0, len(req.Items))
	for i, raw := range req.Items {
		ref, isHandoff, _, _, err := parseRef(req.Project, raw.Ref)
		if err != nil {
			return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d]: %w", i, err)}
		}
		if seenRefs[ref] {
			return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d]: duplicate ref %s", i, ref)}
		}
		seenRefs[ref] = true

		rationale, err := checkSingleLineText(fmt.Sprintf("items[%d].rationale", i), raw.Rationale, MaxRationaleRunes, true)
		if err != nil {
			return ProposeOutput{}, InvalidInput{err}
		}
		verdict := strings.ToLower(strings.TrimSpace(raw.ProposedVerdict))
		whyNot, err := checkSingleLineText(fmt.Sprintf("items[%d].proposed_why_not", i), raw.ProposedWhyNot, MaxWhyNotRunes, false)
		if err != nil {
			return ProposeOutput{}, InvalidInput{err}
		}
		pick, err := checkSingleLineText(fmt.Sprintf("items[%d].proposed_pick", i), raw.ProposedPick, MaxPickRunes, false)
		if err != nil {
			return ProposeOutput{}, InvalidInput{err}
		}

		switch raw.Group {
		case GroupGreen:
			if verdict != "agree" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): green item must have proposed_verdict \"agree\"", i, ref)}
			}
			if whyNot != "" || pick != "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): green item cannot set proposed_why_not or proposed_pick", i, ref)}
			}
		case GroupRed:
			if verdict != "disagree" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): red item must have proposed_verdict \"disagree\"", i, ref)}
			}
			if whyNot == "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): red item requires proposed_why_not", i, ref)}
			}
			if isHandoff && pick != "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): handoff cannot set proposed_pick", i, ref)}
			}
		case GroupYellow:
			if verdict != "" || whyNot != "" || pick != "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): yellow item cannot carry proposed_verdict, proposed_why_not, or proposed_pick", i, ref)}
			}
		default:
			return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): invalid group %q (want green, yellow, or red)", i, ref, raw.Group)}
		}
		normInputs = append(normInputs, ProposeItemInput{
			Ref:             ref,
			Group:           raw.Group,
			ProposedVerdict: verdict,
			ProposedWhyNot:  whyNot,
			ProposedPick:    pick,
			Rationale:       rationale,
		})
	}
	slices.SortFunc(normInputs, func(a, b ProposeItemInput) int {
		return strings.Compare(a.Ref, b.Ref)
	})
	payloadHash := hashProposePayload(req.Project, req.By, normInputs)

	lock, err := openbot.LockSnapshot(s.lockPath())
	if err != nil {
		return ProposeOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	recheckPolicy := func() error {
		if req.CheckProjectAllowed != nil {
			return req.CheckProjectAllowed(req.Project)
		}
		return nil
	}
	if err := recheckPolicy(); err != nil {
		return ProposeOutput{}, err
	}
	st, err := s.loadLog()
	if err != nil {
		return ProposeOutput{}, err
	}
	_, liveByRef, skippedSecrets, _, liveRefs, err := s.loadLivePending(req.Project, now, true)
	if err != nil {
		return ProposeOutput{}, err
	}
	if err := s.verifyHistoryAgainstLog(st, liveRefs); err != nil {
		return ProposeOutput{}, err
	}

	if usage, used := st.usedReq[req.RequestID]; used {
		b := st.batches[usage.BatchID]
		if usage.Kind == kindPropose && usage.ServerKey == s.serverKey && b != nil &&
			b.Project == req.Project && b.By == req.By && b.ProposePayloadHash == payloadHash {
			if err := recheckPolicy(); err != nil {
				return ProposeOutput{}, err
			}
			return ProposeOutput{
				BatchID:   b.ID,
				BatchHash: b.BatchHash,
				Project:   b.Project,
				By:        b.By,
				Status:    effectiveBatchStatus(*b, now),
				CreatedAt: time.Unix(b.CreatedAt, 0).UTC(),
				ExpiresAt: time.Unix(b.ExpiresAt, 0).UTC(),
				Counts:    batchCounts(b.Items),
				Again:     true,
				Committed: true,
			}, nil
		}
		return ProposeOutput{}, Refused{
			Code: CodeRequestIDConflict,
			Err:  fmt.Errorf("request id %q was already used (batch %s)", req.RequestID, usage.BatchID),
		}
	}

	skippedSet := make(map[string]bool, len(skippedSecrets))
	for _, sr := range skippedSecrets {
		skippedSet[sr] = true
	}

	frozen := make([]BatchItem, 0, len(normInputs))
	for _, in := range normInputs {
		if skippedSet[in.Ref] {
			return ProposeOutput{}, Refused{Err: fmt.Errorf("ref %s was skipped by the secret filter and cannot be proposed", in.Ref)}
		}
		live, ok := liveByRef[in.Ref]
		if !ok {
			return ProposeOutput{}, Refused{Err: fmt.Errorf("ref %s is not in the live unrated pending queue for %s", in.Ref, req.Project)}
		}
		frozen = append(frozen, BatchItem{
			Ref:             in.Ref,
			SourceKind:      live.SourceKind,
			StateHash:       live.StateHash,
			Group:           in.Group,
			ProposedVerdict: in.ProposedVerdict,
			ProposedWhyNot:  in.ProposedWhyNot,
			ProposedPick:    in.ProposedPick,
			Rationale:       in.Rationale,
		})
	}

	createdAt := now.UTC().Unix()
	expiresAt := now.UTC().Add(s.ttl()).Unix()
	batchID := fmt.Sprintf("rb%d", st.nextBatchID)
	batch := Batch{
		ID:        batchID,
		Project:   req.Project,
		By:        req.By,
		CreatedAt: createdAt,
		ExpiresAt: expiresAt,
		Items:     frozen,
	}
	batch.BatchHash = ComputeBatchHash(batch)

	if err := recheckPolicy(); err != nil {
		return ProposeOutput{}, err
	}
	if err := s.appendEntry(st, logEntry{
		At:        createdAt,
		Kind:      kindPropose,
		BatchID:   batchID,
		RequestID: req.RequestID,
		Propose: &proposeEvent{
			BatchHash:   batch.BatchHash,
			Project:     req.Project,
			By:          req.By,
			PayloadHash: payloadHash,
			ExpiresAt:   expiresAt,
			Items:       frozen,
		},
	}); err != nil {
		return ProposeOutput{}, err
	}

	return ProposeOutput{
		BatchID:   batchID,
		BatchHash: batch.BatchHash,
		Project:   req.Project,
		By:        req.By,
		Status:    StatusProposed,
		CreatedAt: time.Unix(createdAt, 0).UTC(),
		ExpiresAt: time.Unix(expiresAt, 0).UTC(),
		Counts:    batchCounts(frozen),
		Again:     false,
		Committed: true,
	}, nil
}

// Apply executes user-confirmed ratings from a frozen batch under the state-wide log lock,
// rechecking policy, state hash, and secret screening under each store's write lock.
func (s Store) Apply(req ApplyRequest, now time.Time) (ApplyOutput, error) {
	if strings.TrimSpace(req.BatchID) == "" {
		return ApplyOutput{}, InvalidInput{errors.New("--batch is required")}
	}
	if strings.TrimSpace(req.BatchHash) == "" {
		return ApplyOutput{}, InvalidInput{errors.New("--batch-hash is required")}
	}
	if err := checkSignature(req.By); err != nil {
		return ApplyOutput{}, err
	}
	if err := openbot.CheckRequestID(req.RequestID); err != nil {
		return ApplyOutput{}, InvalidInput{err}
	}
	if req.Payload.ApproveGreen && len(req.Payload.ApproveGreenRefs) > 0 {
		return ApplyOutput{}, InvalidInput{errors.New("approve_green and approve_green_refs cannot both be set")}
	}
	if !req.Payload.ApproveGreen && len(req.Payload.Exclude) > 0 {
		return ApplyOutput{}, InvalidInput{errors.New("exclude is only allowed when approve_green is true")}
	}
	userReply, err := checkReplyText("user_reply", req.Payload.UserReply, MaxUserReplyRunes)
	if err != nil {
		return ApplyOutput{}, InvalidInput{err}
	}
	confirmReply, err := checkReplyText("confirm_reply", req.Payload.ConfirmReply, MaxConfirmReplyRunes)
	if err != nil {
		return ApplyOutput{}, InvalidInput{err}
	}
	if now.IsZero() {
		now = time.Now()
	}

	lock, err := openbot.LockSnapshot(s.lockPath())
	if err != nil {
		return ApplyOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	// Batches are only ever AllowedProject's: checked before the log is read, so a revoked switch shows no batch.
	recheckPolicy := func() error {
		if req.CheckProjectAllowed != nil {
			return req.CheckProjectAllowed(AllowedProject)
		}
		return nil
	}
	if err := recheckPolicy(); err != nil {
		return ApplyOutput{}, err
	}
	st, err := s.loadLog()
	if err != nil {
		return ApplyOutput{}, err
	}
	batch, err := s.lookupOwnedBatch(st, req.BatchID)
	if err != nil {
		return ApplyOutput{}, err
	}
	if _, _, _, _, liveRefs, err := s.loadLivePending(batch.Project, now, true); err != nil {
		return ApplyOutput{}, err
	} else if err := s.verifyHistoryAgainstLog(st, liveRefs); err != nil {
		return ApplyOutput{}, err
	}

	if usage, used := st.usedReq[req.RequestID]; used {
		if usage.Kind != kindApplyBegin || usage.BatchID != batch.ID || usage.ServerKey != s.serverKey {
			return ApplyOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q was already used (batch %s)", req.RequestID, usage.BatchID),
			}
		}
	}

	if req.BatchHash != batch.BatchHash {
		return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s hash mismatch (does not match frozen proposal)", batch.ID)}
	}
	if batch.Status == StatusUndoing || batch.Status == StatusUndone {
		return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s is %s and cannot be applied", batch.ID, batch.Status)}
	}

	targets, normSelection, err := resolveApplyTargets(*batch, req.Payload)
	if err != nil {
		return ApplyOutput{}, err
	}
	payloadHash := hashApplyPayload(batch.ID, batch.BatchHash, req.By, normSelection, userReply, confirmReply)
	resumed := batch.Status == StatusApplying

	switch batch.Status {
	case StatusApplied:
		if batch.Apply != nil && batch.Apply.RequestID == req.RequestID {
			if batch.Apply.PayloadHash != payloadHash {
				return ApplyOutput{}, Refused{
					Code: CodeRequestIDConflict,
					Err:  fmt.Errorf("request id %q was already used to apply batch %s with a different payload", req.RequestID, batch.ID),
				}
			}
			out, rerr := s.replayApplied(*batch, now)
			if perr := recheckPolicy(); perr != nil {
				return ApplyOutput{}, perr
			}
			return out, rerr
		}
		return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s was already applied", batch.ID)}

	case StatusApplying:
		if batch.Apply == nil || batch.Apply.RequestID != req.RequestID {
			return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s is already being applied under another request id", batch.ID)}
		}
		if batch.Apply.PayloadHash != payloadHash {
			return ApplyOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q conflicts with in-progress apply of batch %s", req.RequestID, batch.ID),
			}
		}

	case StatusProposed:
		if !now.Before(time.Unix(batch.ExpiresAt, 0)) {
			return ApplyOutput{}, Refused{
				Err: fmt.Errorf("batch %s expired at %s", batch.ID, time.Unix(batch.ExpiresAt, 0).UTC().Format(time.RFC3339)),
			}
		}
		if err := recheckPolicy(); err != nil {
			return ApplyOutput{}, err
		}
		if err := s.appendEntry(st, logEntry{
			At:        now.UTC().Unix(),
			Kind:      kindApplyBegin,
			BatchID:   batch.ID,
			RequestID: req.RequestID,
			ApplyBegin: &applyBeginEvent{
				BatchHash:    batch.BatchHash,
				By:           req.By,
				PayloadHash:  payloadHash,
				Selection:    normSelection,
				UserReply:    userReply,
				ConfirmReply: confirmReply,
				Targets:      targets,
			},
		}); err != nil {
			return ApplyOutput{}, err
		}

	default:
		return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s has unexpected status %q", batch.ID, batch.Status)}
	}

	itemByRef := make(map[string]BatchItem, len(batch.Items))
	for _, it := range batch.Items {
		itemByRef[it.Ref] = it
	}
	ds, err := todo.DecisionStore(batch.Project, s.socket)
	if err != nil {
		return ApplyOutput{}, err
	}
	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return ApplyOutput{}, err
	}

	summary := ApplySummary{Requested: len(targets)}
	results := make([]ApplyItemResult, 0, len(targets))
	var firstUnknownErr error

	for _, target := range targets {
		it := itemByRef[target.Ref]
		itemRes := ApplyItemResult{
			Ref:     it.Ref,
			Verdict: it.ProposedVerdict,
			Mode:    target.Mode,
		}
		if s.OnBeforeWriteItem != nil {
			if hookErr := s.OnBeforeWriteItem(it.Ref); hookErr != nil {
				itemRes.Status = "unknown"
				itemRes.Reason = hookErr.Error()
				summary.Unknown++
				if firstUnknownErr == nil {
					firstUnknownErr = hookErr
				}
				results = append(results, itemRes)
				continue
			}
		}

		_, isHandoff, seq, handoffID, perr := parseRef(batch.Project, it.Ref)
		if perr != nil {
			itemRes.Status = "error"
			itemRes.Reason = perr.Error()
			summary.Errors++
			if firstUnknownErr == nil {
				firstUnknownErr = perr
			}
			results = append(results, itemRes)
			continue
		}

		var itemErr error
		if isHandoff {
			hRes, herr := hs.RateNoCardFromChatBatch(inbox.HandoffChatRatingInput{
				ID:                handoffID,
				ExpectedBoss:      "boss-" + batch.Project,
				Verdict:           it.ProposedVerdict,
				WhyNot:            it.ProposedWhyNot,
				BatchID:           batch.ID,
				BatchHash:         batch.BatchHash,
				Mode:              target.Mode,
				Bot:               req.By,
				ProposedBy:        batch.By,
				Proposed:          it.ProposedVerdict,
				UserQuote:         userReply,
				ConfirmQuote:      confirmReply,
				ExpectedStateHash: it.StateHash,
				RecheckPolicy:     recheckPolicy,
				CheckSecret:       HandoffContainsSecret,
			}, now)
			itemErr = herr
			if herr == nil {
				itemRes.Status = hRes.Status
				itemRes.AlreadyPresent = hRes.AlreadyPresent
				itemRes.Reason = hRes.Reason
				tallyApplyStatus(&summary, hRes.Status)
			}
		} else {
			dRes, derr := ds.RateFromChatBatch(todo.ChatRatingInput{
				DecisionSeq:       seq,
				Verdict:           it.ProposedVerdict,
				WhyNot:            it.ProposedWhyNot,
				Pick:              it.ProposedPick,
				BatchID:           batch.ID,
				BatchHash:         batch.BatchHash,
				Mode:              target.Mode,
				Bot:               req.By,
				ProposedBy:        batch.By,
				Proposed:          it.ProposedVerdict,
				UserQuote:         userReply,
				ConfirmQuote:      confirmReply,
				ExpectedStateHash: it.StateHash,
				RecheckPolicy:     recheckPolicy,
				CheckSecret:       DecisionContainsSecret,
			}, now)
			itemErr = derr
			if derr == nil {
				itemRes.Status = dRes.Status
				itemRes.RatingSeq = dRes.RatingSeq
				itemRes.AlreadyPresent = dRes.AlreadyPresent
				itemRes.Reason = dRes.Reason
				tallyApplyStatus(&summary, dRes.Status)
			}
		}
		if itemErr != nil {
			if errors.As(itemErr, new(Refused)) {
				if !resumed && summary.Applied == 0 && summary.Unknown == 0 && summary.Errors == 0 {
					// Zero ratings were written: append apply_aborted so request_id stays burned while batch returns to proposed.
					if aerr := s.appendEntry(st, logEntry{
						At:        now.UTC().Unix(),
						Kind:      kindApplyAborted,
						BatchID:   batch.ID,
						RequestID: req.RequestID,
					}); aerr != nil {
						return ApplyOutput{}, UncertainApply{
							Output: newApplyOutput(*batch, StatusApplying, false, summary, results, nil, aerr.Error()),
							Err:    fmt.Errorf("%w (also failed to record apply_aborted: %v)", itemErr, aerr),
						}
					}
					return ApplyOutput{}, itemErr
				}
				itemRes.Status = "error"
				itemRes.Reason = itemErr.Error()
				summary.Errors++
				if firstUnknownErr == nil {
					firstUnknownErr = itemErr
				}
				results = append(results, itemRes)
				break
			}
			itemRes.Status = "unknown"
			itemRes.Reason = itemErr.Error()
			summary.Unknown++
			if firstUnknownErr == nil {
				firstUnknownErr = itemErr
			}
		}
		results = append(results, itemRes)
	}

	// A switch revoked mid-apply keeps the partial-write report but shows nothing of the live queue.
	revoked := func(perr error) (ApplyOutput, error) {
		out := newApplyOutput(*batch, StatusApplying, false, summary, results, nil, "")
		out.Error = fmt.Sprintf("switched off during apply; results show which ratings are in history: %v", perr)
		return out, UncertainApply{Output: out, Err: errors.New(out.Error)}
	}
	if perr := recheckPolicy(); perr != nil {
		return revoked(perr)
	}
	remItems, _, remSecrets, _, _, remErr := s.loadLivePending(batch.Project, now, true)
	if perr := recheckPolicy(); perr != nil {
		return revoked(perr)
	}
	remRefs := make([]string, 0, len(remItems))
	if remErr != nil {
		if firstUnknownErr == nil {
			firstUnknownErr = fmt.Errorf("reconcile remaining pending items: %w", remErr)
		}
	} else {
		for _, ri := range remItems {
			remRefs = append(remRefs, ri.Ref)
		}
		summary.RemainingUnrated = len(remItems)
		summary.RemainingSkippedSecrets = len(remSecrets)
	}

	out := newApplyOutput(*batch, batch.Status, false, summary, results, remRefs, "")

	if firstUnknownErr == nil && summary.Unknown == 0 && summary.Errors == 0 {
		if err := s.appendEntry(st, logEntry{
			At:        now.UTC().Unix(),
			Kind:      kindApplyDone,
			BatchID:   batch.ID,
			RequestID: req.RequestID,
			ApplyDone: &applyDoneEvent{Summary: summary, Results: results, RemainingRefs: remRefs},
		}); err != nil {
			out.Error = err.Error()
			return out, UncertainApply{Output: out, Err: err}
		}
		v := true
		out.Status = StatusApplied
		out.Committed = &v
		return out, nil
	}
	out.Error = firstUnknownErr.Error()
	return out, UncertainApply{Output: out, Err: firstUnknownErr}
}

// replayApplied reconciles a completed Apply receipt against live journal/handoff history before
// reporting Committed=true. Missing or mismatched historical ratings return UncertainApply without reapplying.
func (s Store) replayApplied(batch Batch, now time.Time) (ApplyOutput, error) {
	remRefs := slices.Clone(batch.Apply.RemainingRefs)
	dHist, hHist, err := s.loadBatchStoreHistories(batch, now)
	if err != nil {
		out := newApplyOutput(batch, batch.Status, true, batch.Apply.Summary, slices.Clone(batch.Apply.Results), remRefs, err.Error())
		return out, UncertainApply{Output: out, Err: err}
	}
	if missing := checkAppliedInHistory(batch, dHist, hHist); len(missing) > 0 {
		missSet := make(map[string]string, len(missing))
		for _, m := range missing {
			missSet[m.ref] = m.reason
		}
		results := slices.Clone(batch.Apply.Results)
		sum := batch.Apply.Summary
		for i := range results {
			if reason, ok := missSet[results[i].Ref]; ok {
				if results[i].Status == todo.ChatRatingApplied && sum.Applied > 0 {
					sum.Applied--
				}
				results[i].Status = "unknown"
				results[i].Reason = reason
				sum.Unknown++
			}
		}
		merr := fmt.Errorf("live history missing applied rating(s) for batch %s: %s", batch.ID, missing[0].reason)
		out := newApplyOutput(batch, batch.Status, true, sum, results, remRefs, merr.Error())
		return out, UncertainApply{Output: out, Err: merr}
	}
	committed := true
	out := newApplyOutput(batch, StatusApplied, true, batch.Apply.Summary, slices.Clone(batch.Apply.Results), remRefs, "")
	out.Committed = &committed
	return out, nil
}

type historyMismatch struct {
	ref    string
	reason string
}

func batchRefLists(batch Batch) (decisionSeqs []uint64, handoffIDs []string) {
	for _, it := range batch.Items {
		_, isH, seq, hid, perr := parseRef(batch.Project, it.Ref)
		if perr != nil {
			continue
		}
		if isH {
			handoffIDs = append(handoffIDs, hid)
		} else {
			decisionSeqs = append(decisionSeqs, seq)
		}
	}
	return decisionSeqs, handoffIDs
}

func (s Store) loadBatchStoreHistories(batch Batch, now time.Time) (map[uint64]todo.BatchHistoryEntry, map[string]inbox.HandoffBatchHistoryEntry, error) {
	decisionSeqs, handoffIDs := batchRefLists(batch)
	ds, err := todo.DecisionStore(batch.Project, s.socket)
	if err != nil {
		return nil, nil, err
	}
	dHist, err := ds.BatchHistory(batch.ID, batch.BatchHash, decisionSeqs, now)
	if err != nil {
		return nil, nil, err
	}
	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return nil, nil, err
	}
	hHist, err := hs.BatchHistory(batch.ID, batch.BatchHash, "boss-"+batch.Project, handoffIDs)
	if err != nil {
		return nil, nil, err
	}
	return dHist, hHist, nil
}

func checkAppliedInHistory(batch Batch, dHist map[uint64]todo.BatchHistoryEntry, hHist map[string]inbox.HandoffBatchHistoryEntry) []historyMismatch {
	if batch.Apply == nil {
		return nil
	}
	var out []historyMismatch
	for _, r := range batch.Apply.Results {
		if r.Status != todo.ChatRatingApplied {
			continue
		}
		_, isH, seq, hid, perr := parseRef(batch.Project, r.Ref)
		if perr != nil {
			out = append(out, historyMismatch{ref: r.Ref, reason: perr.Error()})
			continue
		}
		if isH {
			h, ok := hHist[hid]
			if !ok || !h.InHistory || h.BatchHash != batch.BatchHash || h.Verdict != r.Verdict {
				out = append(out, historyMismatch{ref: r.Ref, reason: fmt.Sprintf("handoff %s rating from batch %s missing or mismatched in live history", hid, batch.ID)})
			}
		} else {
			d, ok := dHist[seq]
			if !ok || !d.InHistory || d.BatchHash != batch.BatchHash || d.Verdict != r.Verdict || (r.RatingSeq > 0 && d.RatingSeq != r.RatingSeq) {
				out = append(out, historyMismatch{ref: r.Ref, reason: fmt.Sprintf("decision %s rating from batch %s missing or mismatched in live history", r.Ref, batch.ID)})
			}
		}
	}
	return out
}

// Status returns the frozen batch state reconciled with live journal and handoff history.
func (s Store) Status(batchID, by string, checkBy bool, checkProject func(string) error, now time.Time) (StatusOutput, error) {
	if strings.TrimSpace(batchID) == "" {
		return StatusOutput{}, InvalidInput{errors.New("batch id is required")}
	}
	if checkBy {
		if err := checkSignature(by); err != nil {
			return StatusOutput{}, err
		}
	}
	if now.IsZero() {
		now = time.Now()
	}

	lock, err := openbot.LockSnapshot(s.lockPath())
	if err != nil {
		return StatusOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	recheckPolicy := func() error {
		if checkProject != nil {
			return checkProject(AllowedProject)
		}
		return nil
	}
	if err := recheckPolicy(); err != nil {
		return StatusOutput{}, err
	}
	st, err := s.loadLog()
	if err != nil {
		return StatusOutput{}, err
	}
	batch, err := s.lookupOwnedBatch(st, batchID)
	if err != nil {
		return StatusOutput{}, err
	}

	remItems, _, _, _, liveRefs, err := s.loadLivePending(batch.Project, now, checkBy)
	if err != nil {
		return StatusOutput{}, err
	}
	if err := s.verifyHistoryAgainstLog(st, liveRefs); err != nil {
		return StatusOutput{}, err
	}
	dHist, hHist, err := s.loadBatchStoreHistories(*batch, now)
	if err != nil {
		return StatusOutput{}, err
	}
	if batch.Apply != nil && (batch.Status == StatusApplied || batch.Status == StatusUndoing || batch.Status == StatusUndone) {
		if missing := checkAppliedInHistory(*batch, dHist, hHist); len(missing) > 0 {
			return StatusOutput{}, fmt.Errorf("batch %s history inconsistent: %s", batch.ID, missing[0].reason)
		}
	}
	if batch.Status == StatusUndone {
		if err := ensureBatchClearedInHistory(*batch, dHist, hHist); err != nil {
			return StatusOutput{}, err
		}
	}

	targetMode := make(map[string]string)
	applyStatus := make(map[string]string)
	if batch.Apply != nil {
		for _, t := range batch.Apply.Targets {
			targetMode[t.Ref] = t.Mode
		}
		for _, r := range batch.Apply.Results {
			applyStatus[r.Ref] = r.Status
		}
	}

	itemViews := make([]StatusItemView, 0, len(batch.Items))
	for _, it := range batch.Items {
		mode, selected := targetMode[it.Ref]
		v := StatusItemView{
			Ref:              it.Ref,
			SourceKind:       it.SourceKind,
			Group:            it.Group,
			ProposedVerdict:  it.ProposedVerdict,
			SelectedForApply: selected,
			ApplyMode:        mode,
			ApplyStatus:      applyStatus[it.Ref],
		}
		_, isH, seq, hid, perr := parseRef(batch.Project, it.Ref)
		if perr == nil {
			if isH {
				if h, ok := hHist[hid]; ok {
					v.InHistory = h.InHistory
					v.Undone = h.Undone
					v.SupersededByPersonal = h.SupersededByPersonal
					if h.CurrentRating != nil {
						v.CurrentEffectiveRating = h.CurrentRating.Verdict
						v.CurrentUnverified = !h.CurrentRating.IsPersonal()
					}
				}
			} else {
				if d, ok := dHist[seq]; ok {
					v.InHistory = d.InHistory
					v.RatingSeq = d.RatingSeq
					v.Undone = d.Undone
					v.SupersededByPersonal = d.SupersededByPersonal
					if d.CurrentRating != nil {
						v.CurrentEffectiveRating = d.CurrentRating.Verdict
						v.CurrentUnverified = !d.CurrentRating.IsPersonal()
					}
				}
			}
		}
		itemViews = append(itemViews, v)
	}

	out := StatusOutput{
		BatchID:          batch.ID,
		BatchHash:        batch.BatchHash,
		Project:          batch.Project,
		By:               batch.By,
		Status:           effectiveBatchStatus(*batch, now),
		CreatedAt:        time.Unix(batch.CreatedAt, 0).UTC(),
		ExpiresAt:        time.Unix(batch.ExpiresAt, 0).UTC(),
		Counts:           batchCounts(batch.Items),
		Items:            itemViews,
		RemainingUnrated: len(remItems),
	}
	if batch.Apply != nil {
		out.ApplyRequestID = batch.Apply.RequestID
		out.AppliedBy = batch.Apply.By
		if checkBy {
			if !ContainsSecret(batch.Apply.UserReply) {
				out.UserReply = s.scrub(batch.Apply.UserReply)
			}
			if !ContainsSecret(batch.Apply.ConfirmReply) {
				out.ConfirmReply = s.scrub(batch.Apply.ConfirmReply)
			}
		} else {
			out.UserReply = batch.Apply.UserReply
			out.ConfirmReply = batch.Apply.ConfirmReply
		}
	}
	if batch.Status == StatusUndone && batch.UndoneAt > 0 {
		t := time.Unix(batch.UndoneAt, 0).UTC()
		out.UndoneAt = &t
	}
	if batch.Status == StatusUndoing || batch.Status == StatusUndone {
		if checkBy {
			if !ContainsSecret(batch.UndoReason) {
				out.UndoReason = s.scrub(batch.UndoReason)
			}
		} else {
			out.UndoReason = batch.UndoReason
		}
	}
	if err := recheckPolicy(); err != nil {
		return StatusOutput{}, err
	}
	return out, nil
}

func ensureBatchClearedInHistory(batch Batch, dHist map[uint64]todo.BatchHistoryEntry, hHist map[string]inbox.HandoffBatchHistoryEntry) error {
	for _, d := range dHist {
		if d.CurrentRating != nil && !d.CurrentRating.IsPersonal() && d.CurrentRating.BatchID == batch.ID {
			return fmt.Errorf("batch %s is marked undone but %s:%d still has active chat rating", batch.ID, batch.Project, d.DecisionSeq)
		}
	}
	for _, h := range hHist {
		if h.CurrentRating != nil && !h.CurrentRating.IsPersonal() && h.CurrentRating.BatchID == batch.ID {
			return fmt.Errorf("batch %s is marked undone but handoff %s still has active chat rating", batch.ID, h.ID)
		}
	}
	return nil
}

// Undo reverts every chat-batch rating written by batchID across journal and handoffs using two-phase
// undo_begin ("undoing") -> store reconciliation -> undo_done ("undone"). Strictly user-only.
func (s Store) Undo(batchID, reason string, now time.Time) (UndoOutput, error) {
	if agent.InAgent() {
		return UndoOutput{}, Refused{Err: errors.New("refused in an agent's session: only the user may undo a rating batch")}
	}
	if strings.TrimSpace(batchID) == "" {
		return UndoOutput{}, InvalidInput{errors.New("batch id is required")}
	}
	cleanReason, err := checkSingleLineText("--reason", reason, MaxWhyNotRunes, false)
	if err != nil {
		return UndoOutput{}, InvalidInput{err}
	}
	if now.IsZero() {
		now = time.Now()
	}

	lock, err := openbot.LockSnapshot(s.lockPath())
	if err != nil {
		return UndoOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	st, err := s.loadLog()
	if err != nil {
		return UndoOutput{}, err
	}
	batch, err := s.lookupOwnedBatch(st, batchID)
	if err != nil {
		return UndoOutput{}, err
	}

	_, _, _, _, liveRefs, err := s.loadLivePending(batch.Project, now, false)
	if err != nil {
		return UndoOutput{}, err
	}
	if err := s.verifyHistoryAgainstLog(st, liveRefs); err != nil {
		return UndoOutput{}, err
	}
	dHistBefore, hHistBefore, err := s.loadBatchStoreHistories(*batch, now)
	if err != nil {
		return UndoOutput{}, err
	}
	if batch.Apply != nil && (batch.Status == StatusApplied || batch.Status == StatusUndoing || batch.Status == StatusUndone) {
		if missing := checkAppliedInHistory(*batch, dHistBefore, hHistBefore); len(missing) > 0 {
			return UndoOutput{}, fmt.Errorf("cannot undo batch %s: %s", batch.ID, missing[0].reason)
		}
	}

	// Phase 1: record undo_begin ("undoing") locking in the first undo reason and blocking any Apply.
	if batch.Status != StatusUndoing && batch.Status != StatusUndone {
		if err := s.appendEntry(st, logEntry{
			At:        now.UTC().Unix(),
			Kind:      kindUndoBegin,
			BatchID:   batch.ID,
			UndoBegin: &undoBeginEvent{Reason: cleanReason},
		}); err != nil {
			return UndoOutput{}, err
		}
	}
	// After undo_begin, a failure may leave some ratings cleared: say so, and how to finish.
	unfinished := func(err error) error {
		return fmt.Errorf("undo of %s is unfinished (apply stays blocked; some ratings may be cleared already), run dev todo decisions undo %s again: %w", batch.ID, batch.ID, err)
	}
	// Always use the first recorded undo reason on retry so journal, handoffs, and report agree.
	effectiveReason := batch.UndoReason
	decisionSeqs, handoffIDs := batchRefLists(*batch)

	ds, err := todo.DecisionStore(batch.Project, s.socket)
	if err != nil {
		return UndoOutput{}, unfinished(err)
	}
	dItems, err := ds.UndoChatBatch(batch.ID, batch.BatchHash, decisionSeqs, effectiveReason, now)
	if err != nil {
		return UndoOutput{}, unfinished(err)
	}
	if s.OnBeforeUndoHandoffs != nil {
		if err := s.OnBeforeUndoHandoffs(); err != nil {
			return UndoOutput{}, unfinished(err)
		}
	}
	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return UndoOutput{}, unfinished(err)
	}
	hItems, err := hs.UndoChatBatch(batch.ID, batch.BatchHash, "boss-"+batch.Project, handoffIDs, effectiveReason, now)
	if err != nil {
		return UndoOutput{}, unfinished(err)
	}

	// Reconcile both stores to confirm zero active chat ratings remain for batch before publishing undo_done.
	dHistAfter, hHistAfter, err := s.loadBatchStoreHistories(*batch, now)
	if err != nil {
		return UndoOutput{}, unfinished(err)
	}
	if err := ensureBatchClearedInHistory(*batch, dHistAfter, hHistAfter); err != nil {
		return UndoOutput{}, unfinished(err)
	}

	if batch.Status == StatusUndoing {
		if s.OnBeforeUndoDone != nil {
			if err := s.OnBeforeUndoDone(); err != nil {
				return UndoOutput{}, unfinished(err)
			}
		}
		if err := s.appendEntry(st, logEntry{
			At:      now.UTC().Unix(),
			Kind:    kindUndoDone,
			BatchID: batch.ID,
		}); err != nil {
			return UndoOutput{}, unfinished(err)
		}
	}

	results := make([]UndoItemResult, 0, len(dItems)+len(hItems))
	var undoneCount, keptPersonalCount, alreadyUndoneCount int
	for _, d := range dItems {
		results = append(results, UndoItemResult{
			Ref:     fmt.Sprintf("%s:%d", d.Project, d.DecisionSeq),
			Status:  d.Status,
			UndoSeq: d.UndoSeq,
			Reason:  d.Reason,
		})
		switch d.Status {
		case todo.ChatUndoUndone:
			undoneCount++
		case todo.ChatUndoKeptPersonal:
			keptPersonalCount++
		case todo.ChatUndoAlreadyUndone:
			alreadyUndoneCount++
		}
	}
	for _, h := range hItems {
		results = append(results, UndoItemResult{
			Ref:    h.ID,
			Status: h.Status,
			Reason: h.Reason,
		})
		switch h.Status {
		case inbox.HandoffUndoUndone:
			undoneCount++
		case inbox.HandoffUndoKeptPersonal:
			keptPersonalCount++
		case inbox.HandoffUndoAlreadyUndone:
			alreadyUndoneCount++
		}
	}
	slices.SortFunc(results, func(a, b UndoItemResult) int {
		return strings.Compare(a.Ref, b.Ref)
	})

	return UndoOutput{
		BatchID:            batch.ID,
		Project:            batch.Project,
		Status:             StatusUndone,
		UndoneAt:           time.Unix(batch.UndoneAt, 0).UTC(),
		UndoReason:         batch.UndoReason,
		UndoneCount:        undoneCount,
		KeptPersonalCount:  keptPersonalCount,
		AlreadyUndoneCount: alreadyUndoneCount,
		Items:              results,
	}, nil
}

type normalizedApplySelection struct {
	ApproveGreen     bool     `json:"approve_green"`
	ApproveGreenRefs []string `json:"approve_green_refs,omitempty"`
	Exclude          []string `json:"exclude,omitempty"`
	ApproveRed       []string `json:"approve_red,omitempty"`
	ConfirmedRefs    []string `json:"confirmed_refs"`
}

func resolveApplyTargets(batch Batch, p ApplyPayload) ([]ApplyTarget, normalizedApplySelection, error) {
	itemByRef := make(map[string]BatchItem, len(batch.Items))
	for _, it := range batch.Items {
		itemByRef[it.Ref] = it
	}
	parseList := func(field string, raw []string) ([]string, error) {
		seen := make(map[string]bool, len(raw))
		out := make([]string, 0, len(raw))
		for _, r := range raw {
			ref, _, _, _, err := parseRef(batch.Project, r)
			if err != nil {
				return nil, Refused{Err: fmt.Errorf("%s: %w", field, err)}
			}
			if _, ok := itemByRef[ref]; !ok {
				return nil, Refused{Err: fmt.Errorf("%s: ref %s is not in frozen batch %s", field, ref, batch.ID)}
			}
			if seen[ref] {
				return nil, Refused{Err: fmt.Errorf("%s: duplicate ref %s", field, ref)}
			}
			seen[ref] = true
			out = append(out, ref)
		}
		slices.Sort(out)
		return out, nil
	}

	exclude, err := parseList("exclude", p.Exclude)
	if err != nil {
		return nil, normalizedApplySelection{}, err
	}
	approveGreenRefs, err := parseList("approve_green_refs", p.ApproveGreenRefs)
	if err != nil {
		return nil, normalizedApplySelection{}, err
	}
	approveRed, err := parseList("approve_red", p.ApproveRed)
	if err != nil {
		return nil, normalizedApplySelection{}, err
	}
	confirmed, err := parseList("confirmed_refs", p.ConfirmedRefs)
	if err != nil {
		return nil, normalizedApplySelection{}, err
	}

	for _, ref := range exclude {
		if itemByRef[ref].Group != GroupGreen {
			return nil, normalizedApplySelection{}, Refused{Err: fmt.Errorf("exclude: ref %s is in group %q, not green", ref, itemByRef[ref].Group)}
		}
	}
	for _, ref := range approveGreenRefs {
		if itemByRef[ref].Group != GroupGreen {
			return nil, normalizedApplySelection{}, Refused{Err: fmt.Errorf("approve_green_refs: ref %s is in group %q, not green", ref, itemByRef[ref].Group)}
		}
	}
	for _, ref := range approveRed {
		if itemByRef[ref].Group != GroupRed {
			return nil, normalizedApplySelection{}, Refused{Err: fmt.Errorf("approve_red: ref %s is in group %q, not red", ref, itemByRef[ref].Group)}
		}
	}
	for _, ref := range confirmed {
		if itemByRef[ref].Group == GroupYellow {
			return nil, normalizedApplySelection{}, Refused{Err: fmt.Errorf("confirmed_refs: yellow item %s cannot be rated from chat", ref)}
		}
	}

	excludeSet := make(map[string]bool, len(exclude))
	for _, ref := range exclude {
		excludeSet[ref] = true
	}

	resolved := make(map[string]string)
	if p.ApproveGreen {
		for _, it := range batch.Items {
			if it.Group == GroupGreen && !excludeSet[it.Ref] {
				resolved[it.Ref] = ModeBatch
			}
		}
	} else {
		for _, ref := range approveGreenRefs {
			resolved[ref] = ModeIndividual
		}
	}
	for _, ref := range approveRed {
		resolved[ref] = ModeIndividual
	}
	if len(resolved) == 0 {
		return nil, normalizedApplySelection{}, Refused{Err: errors.New("no items selected to apply")}
	}

	resolvedRefs := make([]string, 0, len(resolved))
	for ref := range resolved {
		resolvedRefs = append(resolvedRefs, ref)
	}
	slices.Sort(resolvedRefs)
	if !slices.Equal(confirmed, resolvedRefs) {
		return nil, normalizedApplySelection{}, Refused{
			Err: fmt.Errorf("confirmed_refs %v does not match resolved target set %v", confirmed, resolvedRefs),
		}
	}

	targets := make([]ApplyTarget, 0, len(resolved))
	for _, it := range batch.Items {
		if mode, ok := resolved[it.Ref]; ok {
			targets = append(targets, ApplyTarget{Ref: it.Ref, Mode: mode})
		}
	}
	return targets, normalizedApplySelection{
		ApproveGreen:     p.ApproveGreen,
		ApproveGreenRefs: approveGreenRefs,
		Exclude:          exclude,
		ApproveRed:       approveRed,
		ConfirmedRefs:    confirmed,
	}, nil
}

func effectiveBatchStatus(b Batch, now time.Time) string {
	if b.Status == StatusProposed && !now.Before(time.Unix(b.ExpiresAt, 0)) {
		return StatusExpired
	}
	return b.Status
}

func tallyApplyStatus(sum *ApplySummary, status string) {
	switch status {
	case todo.ChatRatingApplied:
		sum.Applied++
	case todo.ChatRatingSkippedPersonal:
		sum.SkippedPersonalRating++
	case todo.ChatRatingSkippedOverrule:
		sum.SkippedOverruled++
	case todo.ChatRatingSkippedRated:
		sum.SkippedAlreadyRated++
	case todo.ChatRatingSkippedChanged:
		sum.SkippedChanged++
	default:
		sum.Errors++
	}
}

func hashProposePayload(project, by string, items []ProposeItemInput) string {
	data, _ := json.Marshal(struct {
		Project string             `json:"project"`
		By      string             `json:"by"`
		Items   []ProposeItemInput `json:"items"`
	}{project, by, items})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hashApplyPayload(batchID, batchHash, by string, sel normalizedApplySelection, userReply, confirmReply string) string {
	data, _ := json.Marshal(struct {
		BatchID      string                   `json:"batch_id"`
		BatchHash    string                   `json:"batch_hash"`
		By           string                   `json:"by"`
		Selection    normalizedApplySelection `json:"selection"`
		UserReply    string                   `json:"user_reply"`
		ConfirmReply string                   `json:"confirm_reply"`
	}{batchID, batchHash, by, sel, userReply, confirmReply})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
