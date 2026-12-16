package ratingbatch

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
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

// Store manages rating batches for one tmux server under $XDG_STATE_HOME/dev/rating-batches/<serverKey>.json.
type Store struct {
	path   string
	socket string
	// TTL overrides DefaultTTL when > 0 (for tests).
	TTL time.Duration
	// Scrub optionally scrubs home directory paths from text fields returned by Pending.
	Scrub func(string) string
	// OnBeforeWriteItem is an optional test hook invoked right before each item write in Apply.
	OnBeforeWriteItem func(ref string) error
}

// Open returns the rating batch store for socket.
func Open(socket string) (Store, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Store{}, err
	}
	return Store{
		path:   filepath.Join(dir, "rating-batches", config.ServerKey(socket)+".json"),
		socket: socket,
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

func (s Store) stateLockPath() string {
	return filepath.Join(filepath.Dir(s.path), "state")
}

func (s Store) read() (batchFile, bool, error) {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return batchFile{}, false, nil
	}
	if err != nil {
		return batchFile{}, false, err
	}
	f, err := validateBatchFileData(s.path, data)
	return f, true, err
}

// checkRequestIDAcrossOtherServers scans every sibling <serverKey>.json in rating-batches/
// under the state-wide lock so a single request_id can never be used across two tmux servers.
func (s Store) checkRequestIDAcrossOtherServers(requestID string) error {
	dir := filepath.Dir(s.path)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	selfBase := filepath.Base(s.path)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == selfBase || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(dir, name)
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		other, err := validateBatchFileData(p, data)
		if err != nil {
			return err
		}
		for _, b := range other.Batches {
			if b.ProposeRequestID == requestID || (b.Apply != nil && b.Apply.RequestID == requestID) {
				return Refused{
					Code: CodeRequestIDConflict,
					Err:  fmt.Errorf("request id %q was already used on another tmux server (batch %s)", requestID, b.ID),
				}
			}
		}
	}
	return nil
}

func (s Store) writeFile(f batchFile) error {
	if f.Batches == nil {
		f.Batches = []Batch{}
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return openbot.WriteSnapshot(s.path, data, nil)
}

// liveCandidate holds the un-scrubbed live state of one pending item for propose validation and state_hash computation.
type liveCandidate struct {
	ref         string
	sourceKind  string
	handoffKind string
	at          time.Time
	stateHash   string
	decision    *todo.DecisionRecord
	handoff     *inbox.Handoff
}

func (s Store) loadLivePending(project string, now time.Time) (items []PendingItem, byRef map[string]liveCandidate, skippedRefs []string, counts PendingCounts, existingBatchIDs []string, err error) {
	if err := validProjectForBatch(project); err != nil {
		return nil, nil, nil, PendingCounts{}, nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	byRef = make(map[string]liveCandidate)
	items = make([]PendingItem, 0)
	skippedRefs = make([]string, 0)

	// 1. Journal decisions & manager-relayed answers for project (never openbot/manager/events.jsonl).
	ds, err := todo.DecisionStore(project, s.socket)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, nil, err
	}
	events, err := ds.ReadJournalChecked(now)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, nil, err
	}
	existingBatchIDs = append(existingBatchIDs, todo.ExistingBatchIDs(events)...)
	hashes := todo.DecisionStateHashes(events, project)
	recs := todo.BuildDecisionRecords(events, todo.DecisionReadOptions{Days: 0, Unrated: true}, now)
	for _, rec := range recs {
		if rec.Project != project || !rec.Rateable() || rec.Superseded || rec.Rating != nil || rec.Overrule != nil {
			continue
		}
		ref := fmt.Sprintf("%s:%d", project, rec.Seq)
		if decisionContainsSecret(rec) {
			counts.SkippedSecrets++
			skippedRefs = append(skippedRefs, ref)
			continue
		}
		srcKind := classifyDecisionSourceKind(rec)
		older := now.Sub(rec.At) > backlogAge
		sh := hashes[rec.Seq]
		recCopy := rec
		byRef[ref] = liveCandidate{
			ref:        ref,
			sourceKind: srcKind,
			at:         rec.At,
			stateHash:  sh,
			decision:   &recCopy,
		}
		opts := make([]todo.DecisionOption, len(rec.Options))
		for i, o := range rec.Options {
			opts[i] = todo.DecisionOption{
				Label:       s.scrub(o.Label),
				Detail:      s.scrub(o.Detail),
				Recommended: o.Recommended,
			}
		}
		items = append(items, PendingItem{
			Ref:         ref,
			SourceKind:  srcKind,
			Project:     project,
			At:          rec.At.UTC(),
			OlderThan7d: older,
			StateHash:   sh,
			Who:         rec.Who,
			Item:        rec.Item,
			Type:        rec.Type,
			Question:    s.scrub(rec.Question),
			Options:     opts,
			Pick:        s.scrub(rec.Pick),
			Knew:        s.scrub(rec.Knew),
			Why:         s.scrub(rec.Why),
			Quote:       s.scrub(rec.Quote),
			Basis:       s.scrub(rec.Basis),
			Unless:      s.scrub(rec.Unless),
			Rule:        rec.Rule,
		})
		counts.Total++
		switch srcKind {
		case SourceBossDecision:
			counts.BossDecision++
		case SourceManagerDecision:
			counts.ManagerDecision++
		case SourceManagerRelayedAnswer:
			counts.ManagerRelayedAnswer++
		}
		if older {
			counts.OlderThan7d++
		}
	}

	// 2. Delivered no-card handoffs strictly for "boss-" + project (all ages).
	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return nil, nil, nil, PendingCounts{}, nil, err
	}
	recent, hBatchIDs, err := hs.ReadNoCardChecked()
	if err != nil {
		return nil, nil, nil, PendingCounts{}, nil, err
	}
	existingBatchIDs = append(existingBatchIDs, hBatchIDs...)
	wantBoss := "boss-" + project
	seenHandoff := make(map[string]bool)
	for _, h := range recent {
		normID := inbox.NormalizeHandoffID(h.ID)
		if normID == "" || seenHandoff[normID] {
			continue
		}
		seenHandoff[normID] = true
		if h.Boss != wantBoss || !h.IsNoCardWork() || h.Pending || h.FalseStart || h.CancelState != "" || h.Rating != nil {
			continue
		}
		if handoffContainsSecret(h) {
			counts.SkippedSecrets++
			skippedRefs = append(skippedRefs, normID)
			continue
		}
		at := time.Unix(h.At, 0).UTC()
		older := now.Sub(at) > backlogAge
		sh := inbox.HandoffStateHash(h)
		hCopy := h
		byRef[normID] = liveCandidate{
			ref:         normID,
			sourceKind:  SourceHandoff,
			handoffKind: h.Kind,
			at:          at,
			stateHash:   sh,
			handoff:     &hCopy,
		}
		items = append(items, PendingItem{
			Ref:         normID,
			SourceKind:  SourceHandoff,
			HandoffKind: h.Kind,
			Project:     project,
			Boss:        h.Boss,
			At:          at,
			OlderThan7d: older,
			StateHash:   sh,
			Line:        s.scrub(h.Line),
			Brief:       s.scrub(h.Brief),
			Go:          s.scrub(h.Go),
			Why:         s.scrub(h.Why),
			Source:      h.Source,
			Delivery:    h.Delivery,
		})
		counts.Total++
		counts.Handoff++
		if older {
			counts.OlderThan7d++
		}
	}

	slices.SortFunc(items, func(a, b PendingItem) int {
		return cmp.Or(b.At.Compare(a.At), strings.Compare(a.Ref, b.Ref))
	})
	slices.Sort(skippedRefs)
	slices.Sort(existingBatchIDs)
	existingBatchIDs = slices.Compact(existingBatchIDs)
	return items, byRef, skippedRefs, counts, existingBatchIDs, nil
}

// Pending returns every unrated rateable decision and no-card handoff for project (all ages),
// excluding secret-flagged items (which appear only as opaque refs in skipped_secret_refs).
func (s Store) Pending(project string, now time.Time) (PendingOutput, error) {
	if now.IsZero() {
		now = time.Now()
	}
	items, _, skippedRefs, counts, _, err := s.loadLivePending(project, now)
	if err != nil {
		return PendingOutput{}, err
	}
	return PendingOutput{
		Project:           project,
		GeneratedAt:       now.UTC(),
		Counts:            counts,
		SkippedSecretRefs: skippedRefs,
		Items:             items,
	}, nil
}

// Propose freezes an immutable batch of Auditor proposals against live disk state.
func (s Store) Propose(req ProposeRequest, now time.Time) (ProposeOutput, error) {
	if err := validProjectForBatch(req.Project); err != nil {
		return ProposeOutput{}, err
	}
	if err := openbot.CheckRequestID(req.RequestID); err != nil {
		return ProposeOutput{}, InvalidInput{err}
	}
	if strings.TrimSpace(req.By) == "" {
		return ProposeOutput{}, InvalidInput{errors.New("--by is required")}
	}
	if req.By != AllowedBot {
		return ProposeOutput{}, Refused{
			Code: CodeForbiddenBot,
			Err:  fmt.Errorf("only %q may propose decision rating batches, not %q", AllowedBot, req.By),
		}
	}
	if len(req.Items) == 0 {
		return ProposeOutput{}, InvalidInput{errors.New("items must contain at least 1 entry")}
	}
	if len(req.Items) > MaxItems {
		return ProposeOutput{}, InvalidInput{fmt.Errorf("items has %d entries, at most %d", len(req.Items), MaxItems)}
	}
	if now.IsZero() {
		now = time.Now()
	}

	// Validate & normalize proposal input items before touching disk.
	type normalizedProp struct {
		ref             string
		isHandoff       bool
		group           string
		proposedVerdict string
		proposedWhyNot  string
		proposedPick    string
		rationale       string
	}
	seenRef := make(map[string]bool, len(req.Items))
	normProps := make([]normalizedProp, 0, len(req.Items))
	for i, raw := range req.Items {
		ref, isHandoff, _, _, err := parseRef(req.Project, raw.Ref)
		if err != nil {
			return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d]: %w", i, err)}
		}
		if seenRef[ref] {
			return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d]: duplicate ref %q", i, ref)}
		}
		seenRef[ref] = true

		rationale, err := checkSingleLineText(fmt.Sprintf("items[%d].rationale", i), raw.Rationale, MaxRationaleRunes, true)
		if err != nil {
			return ProposeOutput{}, InvalidInput{err}
		}
		whyNot, err := checkSingleLineText(fmt.Sprintf("items[%d].proposed_why_not", i), raw.ProposedWhyNot, MaxWhyNotRunes, false)
		if err != nil {
			return ProposeOutput{}, InvalidInput{err}
		}
		pick, err := checkSingleLineText(fmt.Sprintf("items[%d].proposed_pick", i), raw.ProposedPick, MaxPickRunes, false)
		if err != nil {
			return ProposeOutput{}, InvalidInput{err}
		}

		group := strings.TrimSpace(raw.Group)
		verdict := strings.TrimSpace(raw.ProposedVerdict)
		switch group {
		case GroupGreen:
			if verdict != "agree" || whyNot != "" || pick != "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): green item must have proposed_verdict=\"agree\" and empty proposed_why_not/proposed_pick", i, ref)}
			}
		case GroupYellow:
			if verdict != "" || whyNot != "" || pick != "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): yellow item must leave proposed_verdict, proposed_why_not and proposed_pick empty", i, ref)}
			}
		case GroupRed:
			if verdict != "disagree" || whyNot == "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): red item must have proposed_verdict=\"disagree\" and non-empty proposed_why_not", i, ref)}
			}
			if isHandoff && pick != "" {
				return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): proposed_pick is not allowed on handoff items", i, ref)}
			}
		default:
			return ProposeOutput{}, InvalidInput{fmt.Errorf("items[%d] (%s): unknown group %q (want green, yellow or red)", i, ref, raw.Group)}
		}
		normProps = append(normProps, normalizedProp{
			ref:             ref,
			isHandoff:       isHandoff,
			group:           group,
			proposedVerdict: verdict,
			proposedWhyNot:  whyNot,
			proposedPick:    pick,
			rationale:       rationale,
		})
	}
	slices.SortFunc(normProps, func(a, b normalizedProp) int {
		return strings.Compare(a.ref, b.ref)
	})

	payloadHash := hashProposePayload(req.Project, req.By, func() []ProposeItemInput {
		out := make([]ProposeItemInput, len(normProps))
		for i, p := range normProps {
			out[i] = ProposeItemInput{
				Ref:             p.ref,
				Group:           p.group,
				ProposedVerdict: p.proposedVerdict,
				ProposedWhyNot:  p.proposedWhyNot,
				ProposedPick:    p.proposedPick,
				Rationale:       p.rationale,
			}
		}
		return out
	}())

	lock, err := openbot.LockSnapshot(s.stateLockPath())
	if err != nil {
		return ProposeOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	if err := s.checkRequestIDAcrossOtherServers(req.RequestID); err != nil {
		return ProposeOutput{}, err
	}

	f, existed, err := s.read()
	if err != nil {
		return ProposeOutput{}, err
	}

	// Idempotency & conflict check across all stored batches BEFORE checking live eligibility,
	// so retrying the exact same propose request after items were rated still returns again: true.
	for _, existing := range f.Batches {
		if existing.ProposeRequestID == req.RequestID {
			if existing.Project == req.Project && existing.By == req.By && existing.ProposePayloadHash == payloadHash {
				return ProposeOutput{
					BatchID:   existing.ID,
					BatchHash: existing.BatchHash,
					Project:   existing.Project,
					By:        existing.By,
					Status:    effectiveBatchStatus(existing, now),
					CreatedAt: time.Unix(existing.CreatedAt, 0).UTC(),
					ExpiresAt: time.Unix(existing.ExpiresAt, 0).UTC(),
					Counts:    batchCounts(existing.Items),
					Again:     true,
					Committed: true,
				}, nil
			}
			return ProposeOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q was already used for batch %s with a different payload", req.RequestID, existing.ID),
			}
		}
		if existing.Apply != nil && existing.Apply.RequestID == req.RequestID {
			return ProposeOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q was already used to apply batch %s", req.RequestID, existing.ID),
			}
		}
	}

	// Re-check live state & secret filter for every proposed ref.
	_, liveByRef, skippedSecretRefs, _, existingBatchIDs, err := s.loadLivePending(req.Project, now)
	if err != nil {
		return ProposeOutput{}, err
	}
	if !existed && len(existingBatchIDs) > 0 {
		return ProposeOutput{}, Refused{
			Err: fmt.Errorf("rating batch store %s is missing while history already contains batch %s", filepath.Base(s.path), existingBatchIDs[0]),
		}
	}
	secretSet := make(map[string]bool, len(skippedSecretRefs))
	for _, sr := range skippedSecretRefs {
		secretSet[sr] = true
	}

	frozenItems := make([]BatchItem, 0, len(normProps))
	for _, p := range normProps {
		if secretSet[p.ref] {
			return ProposeOutput{}, Refused{
				Err: fmt.Errorf("ref %s is excluded by the secret filter and cannot be proposed", p.ref),
			}
		}
		cand, ok := liveByRef[p.ref]
		if !ok {
			return ProposeOutput{}, Refused{
				Err: fmt.Errorf("ref %s is not currently unrated and rateable in project %q", p.ref, req.Project),
			}
		}
		pick := p.proposedPick
		if pick != "" && cand.decision != nil {
			for _, opt := range cand.decision.Options {
				if strings.EqualFold(opt.Label, pick) {
					pick = opt.Label
					break
				}
			}
		}
		frozenItems = append(frozenItems, BatchItem{
			Ref:             p.ref,
			SourceKind:      cand.sourceKind,
			Group:           p.group,
			ProposedVerdict: p.proposedVerdict,
			ProposedWhyNot:  p.proposedWhyNot,
			ProposedPick:    pick,
			Rationale:       p.rationale,
			StateHash:       cand.stateHash,
			ItemAt:          cand.at.UTC().Unix(),
		})
	}

	// Prune expired unapplied batches older than ExpiredRetention; applied/undone batches are kept indefinitely.
	pruneCutoff := now.Add(-ExpiredRetention).Unix()
	f.Batches = slices.DeleteFunc(f.Batches, func(b Batch) bool {
		return b.Status == StatusProposed && b.ExpiresAt <= pruneCutoff
	})

	f.Next++
	createdAt := now.UTC().Unix()
	expiresAt := now.UTC().Add(s.ttl()).Unix()
	batch := Batch{
		ID:                 fmt.Sprintf("rb%d", f.Next),
		Project:            req.Project,
		By:                 req.By,
		ProposeRequestID:   req.RequestID,
		ProposePayloadHash: payloadHash,
		Status:             StatusProposed,
		CreatedAt:          createdAt,
		ExpiresAt:          expiresAt,
		Items:              frozenItems,
	}
	batch.BatchHash = ComputeBatchHash(batch)
	f.Batches = append(f.Batches, batch)
	if err := s.writeFile(f); err != nil {
		return ProposeOutput{}, err
	}

	return ProposeOutput{
		BatchID:   batch.ID,
		BatchHash: batch.BatchHash,
		Project:   batch.Project,
		By:        batch.By,
		Status:    batch.Status,
		CreatedAt: time.Unix(batch.CreatedAt, 0).UTC(),
		ExpiresAt: time.Unix(batch.ExpiresAt, 0).UTC(),
		Counts:    batchCounts(batch.Items),
		Again:     false,
		Committed: true,
	}, nil
}

// Apply executes user-confirmed ratings from a frozen batch with write-ahead persistence,
// holding the batch store snapshot lock across the apply to prevent apply-vs-undo and concurrent-retry races.
func (s Store) Apply(req ApplyRequest, now time.Time) (ApplyOutput, error) {
	if strings.TrimSpace(req.BatchID) == "" {
		return ApplyOutput{}, InvalidInput{errors.New("--batch is required")}
	}
	if strings.TrimSpace(req.BatchHash) == "" {
		return ApplyOutput{}, InvalidInput{errors.New("--batch-hash is required")}
	}
	if strings.TrimSpace(req.By) == "" {
		return ApplyOutput{}, InvalidInput{errors.New("--by is required")}
	}
	if req.By != AllowedBot {
		return ApplyOutput{}, Refused{
			Code: CodeForbiddenBot,
			Err:  fmt.Errorf("only %q may apply decision rating batches, not %q", AllowedBot, req.By),
		}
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

	lock, err := openbot.LockSnapshot(s.stateLockPath())
	if err != nil {
		return ApplyOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	f, _, err := s.read()
	if err != nil {
		return ApplyOutput{}, err
	}

	idx := slices.IndexFunc(f.Batches, func(b Batch) bool { return b.ID == req.BatchID })
	if idx < 0 {
		return ApplyOutput{}, Refused{Err: fmt.Errorf("rating batch %q not found", req.BatchID)}
	}
	batch := f.Batches[idx]

	if batch.By != req.By {
		return ApplyOutput{}, Refused{
			Code: CodeForbiddenBot,
			Err:  fmt.Errorf("batch %s belongs to %q, not %q", batch.ID, batch.By, req.By),
		}
	}
	if err := validProjectForBatch(batch.Project); err != nil {
		return ApplyOutput{}, err
	}
	recheckPolicy := func() error {
		if req.CheckProjectAllowed != nil {
			return req.CheckProjectAllowed(batch.Project)
		}
		return nil
	}
	if err := recheckPolicy(); err != nil {
		return ApplyOutput{}, err
	}

	if err := s.checkRequestIDAcrossOtherServers(req.RequestID); err != nil {
		return ApplyOutput{}, err
	}

	// Check request_id collision against OTHER batches or propose requests.
	for i, other := range f.Batches {
		if other.ProposeRequestID == req.RequestID {
			return ApplyOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q was already used to propose batch %s", req.RequestID, other.ID),
			}
		}
		if i != idx && other.Apply != nil && other.Apply.RequestID == req.RequestID {
			return ApplyOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q was already used to apply batch %s", req.RequestID, other.ID),
			}
		}
	}

	// Substitution check (stored integrity was already verified by s.read()).
	if req.BatchHash != batch.BatchHash {
		return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s hash mismatch (does not match frozen proposal)", batch.ID)}
	}
	if batch.Status == StatusUndone {
		return ApplyOutput{}, Refused{Err: fmt.Errorf("batch %s has been undone and cannot be applied", batch.ID)}
	}

	// Validate selection rules against frozen items.
	targets, normSelection, err := resolveApplyTargets(batch, req.Payload)
	if err != nil {
		return ApplyOutput{}, err
	}
	payloadHash := hashApplyPayload(batch.ID, batch.BatchHash, req.By, normSelection, userReply, confirmReply)
	wasProposed := batch.Status == StatusProposed

	switch batch.Status {
	case StatusApplied:
		if batch.Apply != nil && batch.Apply.RequestID == req.RequestID {
			if batch.Apply.PayloadHash == payloadHash {
				committed := true
				remRefs := slices.Clone(batch.Apply.RemainingRefs)
				if remRefs == nil {
					remRefs = []string{}
				}
				return ApplyOutput{
					BatchID:       batch.ID,
					BatchHash:     batch.BatchHash,
					Project:       batch.Project,
					Status:        StatusApplied,
					Again:         true,
					Committed:     &committed,
					Summary:       batch.Apply.Summary,
					Results:       slices.Clone(batch.Apply.Results),
					RemainingRefs: remRefs,
					UndoCommand:   fmt.Sprintf("dev todo decisions undo %s", batch.ID),
				}, nil
			}
			return ApplyOutput{}, Refused{
				Code: CodeRequestIDConflict,
				Err:  fmt.Errorf("request id %q was already used to apply batch %s with a different payload", req.RequestID, batch.ID),
			}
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
		// Resume interrupted apply even if clock crossed ExpiresAt.

	case StatusProposed:
		if !now.Before(time.Unix(batch.ExpiresAt, 0)) {
			return ApplyOutput{}, Refused{
				Err: fmt.Errorf("batch %s expired at %s", batch.ID, time.Unix(batch.ExpiresAt, 0).UTC().Format(time.RFC3339)),
			}
		}
		batch.Status = StatusApplying
		batch.Apply = &ApplyRecord{
			RequestID:    req.RequestID,
			PayloadHash:  payloadHash,
			StartedAt:    now.UTC().Unix(),
			UserReply:    userReply,
			ConfirmReply: confirmReply,
			Targets:      targets,
		}
		f.Batches[idx] = batch
		if err := s.writeFile(f); err != nil {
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
				Bot:               batch.By,
				Proposed:          it.ProposedVerdict,
				UserQuote:         userReply,
				ConfirmQuote:      confirmReply,
				ExpectedStateHash: it.StateHash,
				RecheckPolicy:     recheckPolicy,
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
				Bot:               batch.By,
				Proposed:          it.ProposedVerdict,
				UserQuote:         userReply,
				ConfirmQuote:      confirmReply,
				ExpectedStateHash: it.StateHash,
				RecheckPolicy:     recheckPolicy,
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
				if summary.Applied == 0 && len(results) == 0 {
					if wasProposed {
						batch.Status = StatusProposed
						batch.Apply = nil
						f.Batches[idx] = batch
						if werr := s.writeFile(f); werr != nil {
							return ApplyOutput{}, UncertainApply{
								Output: ApplyOutput{
									BatchID:   batch.ID,
									BatchHash: batch.BatchHash,
									Project:   batch.Project,
									Status:    StatusApplying,
									Summary:   summary,
									Results:   results,
									Error:     werr.Error(),
								},
								Err: fmt.Errorf("%w (also failed to roll back applying status: %v)", itemErr, werr),
							}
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

	remItems, _, remSecrets, _, _, remErr := s.loadLivePending(batch.Project, now)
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

	batch.Apply.Summary = summary
	batch.Apply.Results = results
	batch.Apply.RemainingRefs = remRefs

	var committed *bool
	if firstUnknownErr == nil && summary.Unknown == 0 && summary.Errors == 0 {
		batch.Status = StatusApplied
		batch.Apply.CompletedAt = now.UTC().Unix()
		v := true
		committed = &v
	}
	out := ApplyOutput{
		BatchID:       batch.ID,
		BatchHash:     batch.BatchHash,
		Project:       batch.Project,
		Status:        batch.Status,
		Again:         false,
		Committed:     committed,
		Summary:       summary,
		Results:       results,
		RemainingRefs: remRefs,
		UndoCommand:   fmt.Sprintf("dev todo decisions undo %s", batch.ID),
	}
	f.Batches[idx] = batch
	if werr := s.writeFile(f); werr != nil {
		out.Status = StatusApplying
		out.Committed = nil
		out.Error = werr.Error()
		return out, UncertainApply{Output: out, Err: werr}
	}
	if firstUnknownErr != nil || summary.Errors > 0 || summary.Unknown > 0 {
		if firstUnknownErr == nil {
			firstUnknownErr = errors.New("one or more batch items failed or had unknown status")
		}
		out.Error = firstUnknownErr.Error()
		return out, UncertainApply{Output: out, Err: firstUnknownErr}
	}
	return out, nil
}

// Status reconciles batchID against live journal and handoff history (read-only, zero decision/handoff text leaked).
func (s Store) Status(batchID, by string, checkBy bool, checkProject func(string) error, now time.Time) (StatusOutput, error) {
	if strings.TrimSpace(batchID) == "" {
		return StatusOutput{}, InvalidInput{errors.New("--batch is required")}
	}
	if now.IsZero() {
		now = time.Now()
	}
	if checkBy && by != AllowedBot {
		return StatusOutput{}, Refused{
			Code: CodeForbiddenBot,
			Err:  fmt.Errorf("only %q may inspect decision rating batches, not %q", AllowedBot, by),
		}
	}
	f, _, err := s.read()
	if err != nil {
		return StatusOutput{}, err
	}
	idx := slices.IndexFunc(f.Batches, func(b Batch) bool { return b.ID == batchID })
	if idx < 0 {
		return StatusOutput{}, Refused{Err: fmt.Errorf("rating batch %q not found", batchID)}
	}
	batch := f.Batches[idx]
	if checkBy && batch.By != by {
		return StatusOutput{}, Refused{
			Code: CodeForbiddenBot,
			Err:  fmt.Errorf("batch %s belongs to %q, not %q", batch.ID, batch.By, by),
		}
	}
	if err := validProjectForBatch(batch.Project); err != nil {
		return StatusOutput{}, err
	}
	if checkProject != nil {
		if err := checkProject(batch.Project); err != nil {
			return StatusOutput{}, err
		}
	}

	var decisionSeqs []uint64
	var handoffIDs []string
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

	ds, err := todo.DecisionStore(batch.Project, s.socket)
	if err != nil {
		return StatusOutput{}, err
	}
	dHist, err := ds.BatchHistory(batch.ID, decisionSeqs, now)
	if err != nil {
		return StatusOutput{}, err
	}
	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return StatusOutput{}, err
	}
	hHist, err := hs.BatchHistory(batch.ID, "boss-"+batch.Project, handoffIDs)
	if err != nil {
		return StatusOutput{}, err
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

	remItems, _, _, _, _, err := s.loadLivePending(batch.Project, now)
	if err != nil {
		return StatusOutput{}, err
	}

	out := StatusOutput{
		BatchID:          batch.ID,
		BatchHash:        batch.BatchHash,
		Project:          batch.Project,
		By:               batch.By,
		Status:           effectiveBatchStatus(batch, now),
		CreatedAt:        time.Unix(batch.CreatedAt, 0).UTC(),
		ExpiresAt:        time.Unix(batch.ExpiresAt, 0).UTC(),
		Counts:           batchCounts(batch.Items),
		Items:            itemViews,
		RemainingUnrated: len(remItems),
	}
	if batch.Apply != nil {
		out.ApplyRequestID = batch.Apply.RequestID
		out.UserReply = batch.Apply.UserReply
		out.ConfirmReply = batch.Apply.ConfirmReply
	}
	if batch.UndoneAt > 0 {
		t := time.Unix(batch.UndoneAt, 0).UTC()
		out.UndoneAt = &t
		if checkBy {
			if !ContainsSecret(batch.UndoReason) {
				out.UndoReason = s.scrub(batch.UndoReason)
			}
		} else {
			out.UndoReason = batch.UndoReason
		}
	}
	return out, nil
}

// Undo reverts every chat-batch rating written by batchID across journal and handoffs.
// Strictly user-only (refuses agent/bot sessions), never blocked by TTL, preserves full history,
// never clobbers personal ratings, and holds the batch store snapshot lock across the operation.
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

	lock, err := openbot.LockSnapshot(s.stateLockPath())
	if err != nil {
		return UndoOutput{}, err
	}
	defer func() { _ = lock.Close() }()

	f, _, err := s.read()
	if err != nil {
		return UndoOutput{}, err
	}
	idx := slices.IndexFunc(f.Batches, func(b Batch) bool { return b.ID == batchID })
	if idx < 0 {
		return UndoOutput{}, Refused{Err: fmt.Errorf("rating batch %q not found", batchID)}
	}
	batch := f.Batches[idx]
	if err := validProjectForBatch(batch.Project); err != nil {
		return UndoOutput{}, err
	}

	var hasDecisionRefs, hasHandoffRefs bool
	for _, it := range batch.Items {
		if _, isH, _, _, perr := parseRef(batch.Project, it.Ref); perr == nil {
			if isH {
				hasHandoffRefs = true
			} else {
				hasDecisionRefs = true
			}
		}
	}
	ds, err := todo.DecisionStore(batch.Project, s.socket)
	if err != nil {
		return UndoOutput{}, err
	}
	hs, err := inbox.OpenHandoffs(s.socket)
	if err != nil {
		return UndoOutput{}, err
	}
	if hasDecisionRefs {
		events, err := ds.ReadJournalChecked(now)
		if err != nil {
			return UndoOutput{}, err
		}
		if len(events) == 0 {
			return UndoOutput{}, fmt.Errorf("decision journal for project %q is missing or empty", batch.Project)
		}
	}
	if hasHandoffRefs {
		noCard, _, err := hs.ReadNoCardChecked()
		if err != nil {
			return UndoOutput{}, err
		}
		if len(noCard) == 0 {
			return UndoOutput{}, fmt.Errorf("handoffs store for project %q is missing or empty", batch.Project)
		}
	}

	// Write-ahead StatusUndone before mutating downstream stores so an interrupted undo on a
	// StatusApplying batch can never be resumed by a retrying Apply (Undo itself is idempotent on StatusUndone).
	if batch.Status != StatusUndone {
		batch.Status = StatusUndone
		if batch.UndoneAt == 0 {
			batch.UndoneAt = now.UTC().Unix()
			batch.UndoReason = cleanReason
		}
		f.Batches[idx] = batch
		if err := s.writeFile(f); err != nil {
			return UndoOutput{}, err
		}
	}

	effectiveReason := cmp.Or(cleanReason, batch.UndoReason)
	dItems, err := ds.UndoChatBatch(batch.ID, effectiveReason, now)
	if err != nil {
		return UndoOutput{}, err
	}
	hItems, err := hs.UndoChatBatch(batch.ID, "boss-"+batch.Project, effectiveReason, now)
	if err != nil {
		return UndoOutput{}, err
	}

	results := make([]UndoItemResult, 0, len(dItems)+len(hItems))
	var undoneCount, keptPersonalCount, alreadyUndoneCount int
	for _, d := range dItems {
		r := UndoItemResult{
			Ref:     fmt.Sprintf("%s:%d", d.Project, d.DecisionSeq),
			Status:  d.Status,
			UndoSeq: d.UndoSeq,
			Reason:  d.Reason,
		}
		results = append(results, r)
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
		r := UndoItemResult{
			Ref:    h.ID,
			Status: h.Status,
			Reason: h.Reason,
		}
		results = append(results, r)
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

	resolved := make(map[string]string) // ref -> mode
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

	// Preserve frozen batch item order for deterministic execution.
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

// ParseBatchID validates a rating batch id (rb<n>).
func ParseBatchID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if !strings.HasPrefix(id, "rb") {
		return "", fmt.Errorf("invalid batch id %q (want rb<n>)", raw)
	}
	n, err := strconv.Atoi(id[2:])
	if err != nil || n < 1 || strconv.Itoa(n) != id[2:] {
		return "", fmt.Errorf("invalid batch id %q (want rb<n>)", raw)
	}
	return id, nil
}
