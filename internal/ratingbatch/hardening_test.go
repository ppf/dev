package ratingbatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

func isRefusedCode(err error, wantCode string) bool {
	var r Refused
	return errors.As(err, &r) && r.Code == wantCode
}

func (e *testEnv) addNoCardHandoff(line string, at time.Time) string {
	e.t.Helper()
	return e.addHandoff("boss-dev", inbox.TypedGo, line, line+" brief", "go ahead", at)
}

// Probe 1: Switch/policy is rechecked under the store locks right before writing ratings,
// and only Audytor Decyzji is ever accepted regardless of config.
func TestHardening_SwitchRecheckedUnderLockBeforeWrite(t *testing.T) {
	t.Run("only Audytor Decyzji passes Propose Apply Status", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Use --format?", e.now)
		ref := fmt.Sprintf("dev:%d", seq)

		if _, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        "Planista",
			RequestID: "req-h1-wrong-bot-propose",
			Items: []ProposeItemInput{{
				Ref:             ref,
				Group:           GroupGreen,
				ProposedVerdict: "agree",
				Rationale:       "Routine match.",
			}},
		}, e.now); !isRefusedCode(err, CodeForbiddenBot) {
			t.Fatalf("Propose by Planista: got %v, want Refused(forbidden_bot)", err)
		}

		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h1-ok-propose",
			Items: []ProposeItemInput{{
				Ref:             ref,
				Group:           GroupGreen,
				ProposedVerdict: "agree",
				Rationale:       "Routine match.",
			}},
		}, e.now)
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}
		if _, err := e.store.Apply(ApplyRequest{
			BatchID:   prop.BatchID,
			BatchHash: prop.BatchHash,
			By:        "Planista",
			RequestID: "req-h1-wrong-bot-apply",
			Payload: ApplyPayload{
				ApproveGreen:  true,
				ConfirmedRefs: []string{ref},
				UserReply:     "zielone ok",
				ConfirmReply:  "tak",
			},
		}, e.now.Add(time.Minute)); !isRefusedCode(err, CodeForbiddenBot) {
			t.Fatalf("Apply by Planista: got %v, want Refused(forbidden_bot)", err)
		}
		if _, err := e.store.Status(prop.BatchID, "Planista", true, nil, e.now.Add(time.Minute)); !isRefusedCode(err, CodeForbiddenBot) {
			t.Fatalf("Status by Planista: got %v, want Refused(forbidden_bot)", err)
		}
	})

	t.Run("switch disabled while waiting on todo list lock refuses and writes zero ratings", func(t *testing.T) {
		e := newTestEnv(t)
		d1 := e.addBossDecision("Decision under lock probe?", e.now)
		dRef := fmt.Sprintf("dev:%d", d1)

		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h1-lock-propose",
			Items: []ProposeItemInput{
				{Ref: dRef, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."},
			},
		}, e.now.Add(2*time.Second))
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}

		// Hold the real todo list lock so RateFromChatBatch blocks until we disable the switch and release it.
		var policyMu sync.Mutex
		enabled := true
		checkPolicy := func(project string) error {
			policyMu.Lock()
			ok := enabled
			policyMu.Unlock()
			if !ok {
				return Refused{Code: "disabled", Err: errors.New("bot_decision_ratings disabled mid-flight")}
			}
			return nil
		}

		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		listPath := filepath.Join(stateDir, "todo", config.ServerKey(e.socket)+"-boss-dev.json")
		if _, err := os.Stat(listPath); err != nil {
			t.Fatalf("expected todo list at %s: %v", listPath, err)
		}
		listLock, err := openbot.LockSnapshot(listPath)
		if err != nil {
			t.Fatalf("LockSnapshot(%s): %v", listPath, err)
		}
		entered := make(chan struct{})
		e.store.OnBeforeWriteItem = func(ref string) error {
			if ref == dRef {
				close(entered)
			}
			return nil
		}

		errCh := make(chan error, 1)
		go func() {
			_, aerr := e.store.Apply(ApplyRequest{
				BatchID:             prop.BatchID,
				BatchHash:           prop.BatchHash,
				By:                  AllowedBot,
				RequestID:           "req-h1-lock-apply",
				CheckProjectAllowed: checkPolicy,
				Payload: ApplyPayload{
					ApproveGreen:  true,
					ConfirmedRefs: []string{dRef},
					UserReply:     "zielone ok",
					ConfirmReply:  "tak",
				},
			}, e.now.Add(time.Minute))
			errCh <- aerr
		}()

		<-entered
		time.Sleep(40 * time.Millisecond)
		policyMu.Lock()
		enabled = false
		policyMu.Unlock()
		_ = listLock.Close()

		aerr := <-errCh
		if !isRefusedCode(aerr, "disabled") {
			t.Fatalf("Apply after mid-lock disable: got %v, want Refused(disabled)", aerr)
		}
		// Batch must roll back to StatusProposed (not stay wedged in StatusApplying).
		stAfter, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(2*time.Minute))
		if err != nil {
			t.Fatalf("Status after mid-lock disable: %v", err)
		}
		if stAfter.Status != StatusProposed || stAfter.ApplyRequestID != "" {
			t.Fatalf("batch wedged after item-0 refusal: status=%s apply_req=%q, want proposed and empty", stAfter.Status, stAfter.ApplyRequestID)
		}

		// Zero ratings written to journal.
		recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{}, e.now.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Rating != nil {
				t.Fatalf("journal decision %d unexpectedly rated: %+v", r.Seq, r.Rating)
			}
		}
	})

	t.Run("switch disabled between item 1 and item 2 stops immediately before item 2", func(t *testing.T) {
		e := newTestEnv(t)
		d1 := e.addBossDecision("Item 2 after disable?", e.now)
		h1 := e.addNoCardHandoff("Item 1 before disable", e.now.Add(time.Second))
		dRef := fmt.Sprintf("dev:%d", d1)

		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h1-mid-propose",
			Items: []ProposeItemInput{
				{Ref: dRef, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."},
				{Ref: h1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."},
			},
		}, e.now.Add(2*time.Second))
		if err != nil {
			t.Fatalf("Propose: %v", err)
		}

		// Items are sorted by Ref ("H1" before "dev:1"), so disable policy right before the second item (dRef).
		enabled := true
		e.store.OnBeforeWriteItem = func(ref string) error {
			if ref == dRef {
				enabled = false
			}
			return nil
		}
		out, err := e.store.Apply(ApplyRequest{
			BatchID:   prop.BatchID,
			BatchHash: prop.BatchHash,
			By:        AllowedBot,
			RequestID: "req-h1-mid-apply",
			CheckProjectAllowed: func(project string) error {
				if !enabled {
					return Refused{Code: "disabled", Err: errors.New("disabled mid-batch")}
				}
				return nil
			},
			Payload: ApplyPayload{
				ApproveGreen:  true,
				ConfirmedRefs: []string{dRef, h1},
				UserReply:     "zielone ok",
				ConfirmReply:  "tak",
			},
		}, e.now.Add(time.Minute))
		if !errors.As(err, new(UncertainApply)) {
			t.Fatalf("mid-batch disable: got err=%v out=%+v, want UncertainApply", err, out)
		}
		// Item 2 (journal decision) MUST NOT be written.
		recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{}, e.now.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Rating != nil {
				t.Fatalf("journal decision %d should not have been rated after mid-batch disable: %+v", r.Seq, r.Rating)
			}
		}
	})
}

// Probe 2 (store/journal level): Journal bound to another project or missing source binding,
// or todo list owned by a differently-cased boss, is refused.
func TestHardening_ForeignJournalOrCaseMismatchedOwnerRefused(t *testing.T) {
	t.Run("journal source bound to another project on same server", func(t *testing.T) {
		e := newTestEnv(t)
		_ = e.addBossDecision("Owned by dev?", e.now)
		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		srcPath := filepath.Join(stateDir, "openbot", "dev", "source")
		foreignSource := config.ServerKey(e.socket) + "-boss-vitay.json"
		if err := os.WriteFile(srcPath, []byte(foreignSource), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); err == nil || !errors.Is(err, openbot.ErrAlias) {
			t.Fatalf("Pending with foreign source: got %v, want ErrAlias", err)
		}
	})

	t.Run("nonempty journal missing source binding refused", func(t *testing.T) {
		e := newTestEnv(t)
		_ = e.addBossDecision("Unbound journal?", e.now)
		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		srcPath := filepath.Join(stateDir, "openbot", "dev", "source")
		if err := os.Remove(srcPath); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); err == nil || !errors.Is(err, openbot.ErrNoSource) {
			t.Fatalf("Pending with missing source binding: got %v, want ErrNoSource", err)
		}
	})

	t.Run("todo list persisted boss differs only in case", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Case owner?", e.now)
		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		listPath := filepath.Join(stateDir, "todo", config.ServerKey(e.socket)+"-boss-dev.json")
		raw, err := os.ReadFile(listPath)
		if err != nil {
			t.Fatal(err)
		}
		mutated := strings.Replace(string(raw), `"boss": "boss-dev"`, `"boss": "boss-DEV"`, 1)
		if mutated == string(raw) {
			mutated = strings.Replace(string(raw), `"boss":"boss-dev"`, `"boss":"boss-DEV"`, 1)
		}
		if mutated == string(raw) {
			t.Fatalf("could not find boss-dev in list file:\n%s", string(raw))
		}
		if err := os.WriteFile(listPath, []byte(mutated), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Pending("dev", e.now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "belongs to") {
			t.Fatalf("Pending with boss-DEV list owner: got %v, want owner mismatch error", err)
		}
		if _, err := e.dev.RateFromChatBatch(todo.ChatRatingInput{
			DecisionSeq: seq,
			Verdict:     "agree",
			BatchID:     "rb1",
			Bot:         AllowedBot,
		}, e.now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "belongs to") {
			t.Fatalf("RateFromChatBatch with boss-DEV list owner: got %v, want owner mismatch error", err)
		}
	})
}

// Probe 3: Batch store, handoffs, or journal missing, emptied, shortened, {}, null, or duplicate line -> refuse loudly.
func TestHardening_CorruptMissingOrTruncatedFilesRefused(t *testing.T) {
	t.Run("corrupt or malformed batch store refused", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Valid decision?", e.now)
		ref := fmt.Sprintf("dev:%d", seq)
		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h3-init",
			Items:     []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}},
		}, e.now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		origBytes, err := os.ReadFile(e.store.path)
		if err != nil {
			t.Fatal(err)
		}
		var validFile batchFile
		if err := json.Unmarshal(origBytes, &validFile); err != nil {
			t.Fatal(err)
		}

		dupBatch := validFile
		dupBatch.Batches = append(dupBatch.Batches, dupBatch.Batches[0])
		dupBytes, _ := json.Marshal(dupBatch)

		badNext := validFile
		badNext.Next = 0
		badNextBytes, _ := json.Marshal(badNext)

		missingApply := validFile
		bCopy := validFile.Batches[0]
		bCopy.Status = StatusApplied
		bCopy.Apply = nil
		missingApply.Batches = []Batch{bCopy}
		missingApplyBytes, _ := json.Marshal(missingApply)

		cases := []struct {
			name string
			data []byte
		}{
			{"empty", []byte("")},
			{"null", []byte("null")},
			{"empty_object", []byte("{}")},
			{"truncated", origBytes[:len(origBytes)/2]},
			{"duplicate_batch_id", dupBytes},
			{"next_too_small", badNextBytes},
			{"applied_missing_apply_record", missingApplyBytes},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := os.WriteFile(e.store.path, tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(2*time.Second)); err == nil {
					t.Fatalf("Status(%s): expected error, got nil", tc.name)
				}
				if _, err := e.store.Apply(ApplyRequest{
					BatchID:   prop.BatchID,
					BatchHash: prop.BatchHash,
					By:        AllowedBot,
					RequestID: "req-h3-apply-" + tc.name,
					Payload: ApplyPayload{
						ApproveGreen:  true,
						ConfirmedRefs: []string{ref},
						UserReply:     "ok",
						ConfirmReply:  "tak",
					},
				}, e.now.Add(2*time.Second)); err == nil {
					t.Fatalf("Apply(%s): expected error, got nil", tc.name)
				}
			})
		}
	})

	t.Run("missing batch store while history already has batch_id refuses Propose", func(t *testing.T) {
		e := newTestEnv(t)
		d1 := e.addBossDecision("First decision?", e.now)
		d2 := e.addBossDecision("Second decision?", e.now.Add(time.Second))
		r1 := fmt.Sprintf("dev:%d", d1)
		r2 := fmt.Sprintf("dev:%d", d2)

		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h3-miss-p1",
			Items:     []ProposeItemInput{{Ref: r1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}},
		}, e.now.Add(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Apply(ApplyRequest{
			BatchID:   prop.BatchID,
			BatchHash: prop.BatchHash,
			By:        AllowedBot,
			RequestID: "req-h3-miss-a1",
			Payload: ApplyPayload{
				ApproveGreen:  true,
				ConfirmedRefs: []string{r1},
				UserReply:     "ok",
				ConfirmReply:  "tak",
			},
		}, e.now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}

		if err := os.Remove(e.store.path); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h3-miss-p2",
			Items:     []ProposeItemInput{{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}},
		}, e.now.Add(4*time.Second)); err == nil || !strings.Contains(err.Error(), "missing while history already contains") {
			t.Fatalf("Propose with deleted batch store: got %v, want missing-store refusal", err)
		}
	})

	t.Run("corrupt missing emptied or duplicate handoffs file refused", func(t *testing.T) {
		e := newTestEnv(t)
		h1 := e.addNoCardHandoff("Handoff 1", e.now)
		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h3-hf-prop",
			Items:     []ProposeItemInput{{Ref: h1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}},
		}, e.now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		hPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "handoffs", config.ServerKey(e.socket)+".json")
		origH, err := os.ReadFile(hPath)
		if err != nil {
			t.Fatal(err)
		}
		var hsList []inbox.Handoff
		if err := json.Unmarshal(origH, &hsList); err != nil {
			t.Fatal(err)
		}
		dupH, _ := json.Marshal(append(hsList, hsList[0]))

		cases := []struct {
			name   string
			remove bool
			data   []byte
		}{
			{"empty", false, []byte("")},
			{"null", false, []byte("null")},
			{"empty_object", false, []byte("{}")},
			{"empty_entry", false, []byte("[{}]")},
			{"truncated", false, origH[:len(origH)/2]},
			{"duplicate_id", false, dupH},
			{"emptied_array", false, []byte("[]")},
			{"missing_file", true, nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.remove {
					_ = os.Remove(hPath)
				} else if err := os.WriteFile(hPath, tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(2*time.Second)); err == nil {
					t.Fatalf("Status(handoffs=%s): expected error, got nil", tc.name)
				}
				if tc.name != "emptied_array" && tc.name != "missing_file" {
					if _, err := e.store.Pending("dev", e.now.Add(2*time.Second)); err == nil {
						t.Fatalf("Pending(handoffs=%s): expected error, got nil", tc.name)
					}
				}
			})
		}
		_ = os.Remove(hPath)
		if _, err := e.store.Undo(prop.BatchID, "missing handoffs", e.now.Add(3*time.Second)); err == nil {
			t.Fatalf("Undo with missing handoffs file: expected error, got nil")
		}
		if _, err := e.store.Apply(ApplyRequest{
			BatchID:   prop.BatchID,
			BatchHash: prop.BatchHash,
			By:        AllowedBot,
			RequestID: "req-h3-hf-apply-missing",
			Payload: ApplyPayload{
				ApproveGreen:  true,
				ConfirmedRefs: []string{h1},
				UserReply:     "ok",
				ConfirmReply:  "tak",
			},
		}, e.now.Add(3*time.Second)); !errors.As(err, new(UncertainApply)) {
			t.Fatalf("Apply with missing handoffs file: got %v, want UncertainApply", err)
		}
	})

	t.Run("corrupt emptied truncated or duplicate journal refused", func(t *testing.T) {
		e := newTestEnv(t)
		seq := e.addBossDecision("Journal integrity?", e.now)
		ref := fmt.Sprintf("dev:%d", seq)
		prop, err := e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-h3-j-prop",
			Items:     []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}},
		}, e.now.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		jPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "openbot", "dev", "events.jsonl")
		origJ, err := os.ReadFile(jPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(string(origJ), "\n"), "\n")
		dupLine := string(origJ) + lines[len(lines)-1] + "\n"
		corruptRatingLine := fmt.Sprintf(`{"seq":%d,"at":"2026-12-16T10:00:05Z","type":"rating","project":"dev","actor":"user","via":"cli","data":{}}`+"\n", len(lines)+1)

		cases := []struct {
			name   string
			remove bool
			data   []byte
		}{
			{"emptied", false, []byte("")},
			{"empty_object_line", false, []byte("{}\n")},
			{"null_line", false, []byte("null\n")},
			{"truncated_trailing", false, origJ[:len(origJ)-5]},
			{"duplicate_line", false, []byte(dupLine)},
			{"corrupt_rating_row", false, append(append([]byte{}, origJ...), []byte(corruptRatingLine)...)},
			{"missing_events_file", true, nil},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.remove {
					_ = os.Remove(jPath)
				} else if err := os.WriteFile(jPath, tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.Status(prop.BatchID, "", false, nil, e.now.Add(2*time.Second)); err == nil {
					t.Fatalf("Status(journal=%s): expected error, got nil", tc.name)
				}
				if _, err := e.store.Pending("dev", e.now.Add(2*time.Second)); err == nil {
					t.Fatalf("Pending(journal=%s): expected error, got nil", tc.name)
				}
			})
		}
		// Removing the entire openbot/dev directory while todo list still expects an initialized journal must fail Pending and Undo loudly.
		if err := os.RemoveAll(filepath.Dir(jPath)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.Pending("dev", e.now.Add(3*time.Second)); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("Pending after removing openbot/dev dir: got %v, want missing journal error", err)
		}
		if _, err := e.store.Undo(prop.BatchID, "missing journal dir", e.now.Add(3*time.Second)); err == nil {
			t.Fatalf("Undo after removing openbot/dev dir: expected error, got nil")
		}
	})
}

// Probe 4: Same request_id used twice on one server OR across two tmux servers sharing XDG_STATE_HOME.
func TestHardening_RequestIDUniqueAcrossReuseAndTwoTmuxServers(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Server A decision 1?", e.now)
	d2 := e.addBossDecision("Server A decision 2?", e.now.Add(time.Second))
	r1 := fmt.Sprintf("dev:%d", d1)
	r2 := fmt.Sprintf("dev:%d", d2)

	sockB := e.socket + "-serverB"
	storeB, err := Open(sockB)
	if err != nil {
		t.Fatal(err)
	}
	hsB, err := inbox.OpenHandoffs(sockB)
	if err != nil {
		t.Fatal(err)
	}
	hB, err := hsB.AddRecord(inbox.Handoff{
		Kind:     inbox.TypedGo,
		Boss:     "boss-dev2",
		Line:     "Server B handoff",
		Brief:    "Server B handoff brief",
		Go:       "run test",
		Why:      "routine",
		Source:   "page",
		Delivery: "message",
		At:       e.now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	hBRef := inbox.NormalizeHandoffID(hB.ID)

	propA, err := e.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        AllowedBot,
		RequestID: "req-shared-1",
		Items:     []ProposeItemInput{{Ref: r1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Routine."}},
	}, e.now.Add(2*time.Second))
	if err != nil {
		t.Fatalf("Propose A: %v", err)
	}

	if _, err := e.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        AllowedBot,
		RequestID: "req-shared-1",
		Items:     []ProposeItemInput{{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Different."}},
	}, e.now.Add(3*time.Second)); !isRefusedCode(err, CodeRequestIDConflict) {
		t.Fatalf("same-server propose conflict: got %v, want request_id_conflict", err)
	}

	if _, err := e.store.Apply(ApplyRequest{
		BatchID:   propA.BatchID,
		BatchHash: propA.BatchHash,
		By:        AllowedBot,
		RequestID: "req-shared-1",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{r1},
			UserReply:     "ok",
			ConfirmReply:  "tak",
		},
	}, e.now.Add(4*time.Second)); !isRefusedCode(err, CodeRequestIDConflict) {
		t.Fatalf("propose->apply same request_id: got %v, want request_id_conflict", err)
	}

	if _, err := storeB.Propose(ProposeRequest{
		Project:   "dev2",
		By:        AllowedBot,
		RequestID: "req-shared-1",
		Items:     []ProposeItemInput{{Ref: hBRef, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Server B."}},
	}, e.now.Add(5*time.Second)); !isRefusedCode(err, CodeRequestIDConflict) {
		t.Fatalf("cross-server propose reuse: got %v, want request_id_conflict", err)
	}

	if _, err := e.store.Apply(ApplyRequest{
		BatchID:   propA.BatchID,
		BatchHash: propA.BatchHash,
		By:        AllowedBot,
		RequestID: "req-apply-shared",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{r1},
			UserReply:     "ok",
			ConfirmReply:  "tak",
		},
	}, e.now.Add(6*time.Second)); err != nil {
		t.Fatalf("Apply A: %v", err)
	}
	if _, err := storeB.Propose(ProposeRequest{
		Project:   "dev2",
		By:        AllowedBot,
		RequestID: "req-apply-shared",
		Items:     []ProposeItemInput{{Ref: hBRef, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Server B."}},
	}, e.now.Add(7*time.Second)); !isRefusedCode(err, CodeRequestIDConflict) {
		t.Fatalf("cross-server apply->propose reuse: got %v, want request_id_conflict", err)
	}

	// Concurrent race across server A and server B with identical new request_id -> 1 wins, 1 conflicts.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = e.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        AllowedBot,
			RequestID: "req-concurrent-race",
			Items:     []ProposeItemInput{{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Race A."}},
		}, e.now.Add(8*time.Second))
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = storeB.Propose(ProposeRequest{
			Project:   "dev2",
			By:        AllowedBot,
			RequestID: "req-concurrent-race",
			Items:     []ProposeItemInput{{Ref: hBRef, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Race B."}},
		}, e.now.Add(8*time.Second))
	}()
	wg.Wait()
	okCount, conflictCount := 0, 0
	for _, err := range errs {
		if err == nil {
			okCount++
		} else if isRefusedCode(err, CodeRequestIDConflict) {
			conflictCount++
		} else {
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("concurrent cross-server race: ok=%d conflict=%d errs=%v, want 1 ok and 1 conflict", okCount, conflictCount, errs)
	}
}

// Probe 5: Crash at every step followed by retry with the same request_id:
// nothing lost, doubled, or reported for another batch or decision.
func TestHardening_CrashAtEveryStepAndSameRequestRetry(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Crash D1?", e.now)
	d2 := e.addBossDecision("Crash D2?", e.now.Add(time.Second))
	h1 := e.addNoCardHandoff("Crash H1", e.now.Add(2*time.Second))
	h2 := e.addNoCardHandoff("Crash H2", e.now.Add(3*time.Second))
	dOther := e.addBossDecision("Other batch decision?", e.now.Add(4*time.Second))
	r1 := fmt.Sprintf("dev:%d", d1)
	r2 := fmt.Sprintf("dev:%d", d2)
	rOther := fmt.Sprintf("dev:%d", dOther)

	// Cut (a): Propose succeeds on disk, reply lost -> retry same request_id returns Again:true.
	pReq := ProposeRequest{
		Project:   "dev",
		By:        AllowedBot,
		RequestID: "req-crash-propose",
		Items: []ProposeItemInput{
			{Ref: r1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "R1."},
			{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "R2."},
			{Ref: h1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "H1."},
			{Ref: h2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "H2."},
		},
	}
	prop1, err := e.store.Propose(pReq, e.now.Add(5*time.Second))
	if err != nil {
		t.Fatalf("Propose1: %v", err)
	}
	propRetry, err := e.store.Propose(pReq, e.now.Add(6*time.Second))
	if err != nil || !propRetry.Again || propRetry.BatchID != prop1.BatchID || propRetry.BatchHash != prop1.BatchHash {
		t.Fatalf("Propose retry: out=%+v err=%v", propRetry, err)
	}

	prop2, err := e.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        AllowedBot,
		RequestID: "req-crash-propose-2",
		Items:     []ProposeItemInput{{Ref: rOther, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Other."}},
	}, e.now.Add(7*time.Second))
	if err != nil {
		t.Fatalf("Propose2: %v", err)
	}

	applyReq := ApplyRequest{
		BatchID:   prop1.BatchID,
		BatchHash: prop1.BatchHash,
		By:        AllowedBot,
		RequestID: "req-crash-apply-1",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{r1, r2, h1, h2},
			UserReply:     "zielone ok",
			ConfirmReply:  "tak",
		},
	}

	// Cut (b): Crash right after write-ahead StatusApplying BEFORE item 1 writes.
	e.store.OnBeforeWriteItem = func(ref string) error {
		return errors.New("simulated crash before item 1")
	}
	if _, err := e.store.Apply(applyReq, e.now.Add(8*time.Second)); !errors.As(err, new(UncertainApply)) {
		t.Fatalf("Cut (b): got %v, want UncertainApply", err)
	}

	// Cut (c): Retry same request_id, crash halfway after r1 and r2 wrote.
	e.store.OnBeforeWriteItem = func(ref string) error {
		if ref == h1 || ref == h2 {
			return errors.New("simulated crash halfway")
		}
		return nil
	}
	var ua UncertainApply
	_, err = e.store.Apply(applyReq, e.now.Add(9*time.Second))
	if !errors.As(err, &ua) {
		t.Fatalf("Cut (c): got %v, want UncertainApply", err)
	}
	seqByRef := map[string]uint64{}
	for _, r := range ua.Output.Results {
		if r.Status == todo.ChatRatingApplied && r.RatingSeq > 0 {
			seqByRef[r.Ref] = r.RatingSeq
		}
	}
	if len(seqByRef) != 2 {
		t.Fatalf("Cut (c): want 2 journal RatingSeqs, got %v (results=%+v)", seqByRef, ua.Output.Results)
	}

	// Cut (d): Complete all 4 items, then revert batch back to StatusApplying to simulate crash right before Phase 4 save.
	e.store.OnBeforeWriteItem = nil
	if _, err := e.store.Apply(applyReq, e.now.Add(10*time.Second)); err != nil {
		t.Fatalf("Cut (d) finish: %v", err)
	}
	f, _, err := e.store.read()
	if err != nil {
		t.Fatal(err)
	}
	f.Batches[0].Status = StatusApplying
	f.Batches[0].Apply.CompletedAt = 0
	if err := e.store.writeFile(f); err != nil {
		t.Fatal(err)
	}

	reconciled, err := e.store.Apply(applyReq, e.now.Add(11*time.Second))
	if err != nil {
		t.Fatalf("Cut (d) retry: %v", err)
	}
	if reconciled.Status != StatusApplied || reconciled.Summary.Applied != 4 {
		t.Fatalf("Cut (d) retry: got status=%s summary=%+v", reconciled.Status, reconciled.Summary)
	}
	for _, r := range reconciled.Results {
		if !r.AlreadyPresent {
			t.Fatalf("Cut (d) retry: %s should be AlreadyPresent", r.Ref)
		}
		if wantSeq, ok := seqByRef[r.Ref]; ok && r.RatingSeq != wantSeq {
			t.Fatalf("Cut (d) retry: %s RatingSeq=%d, want original %d", r.Ref, r.RatingSeq, wantSeq)
		}
	}

	// Cut (e): Reply lost after Phase 4 StatusApplied -> retry returns Again:true.
	againOut, err := e.store.Apply(applyReq, e.now.Add(12*time.Second))
	if err != nil || !againOut.Again || againOut.Summary.Applied != 4 {
		t.Fatalf("Cut (e) retry: out=%+v err=%v", againOut, err)
	}

	// Verify ZERO duplicates and ZERO cross-batch/cross-decision contamination.
	events, err := e.dev.ReadJournalChecked(e.now.Add(13 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	ratingCount := map[uint64]int{}
	for _, ev := range events {
		if ev.Type == "rating" {
			var rd struct {
				DecisionSeq uint64 `json:"decision_seq"`
				BatchID     string `json:"batch_id"`
			}
			_ = json.Unmarshal(ev.Data, &rd)
			if rd.BatchID != prop1.BatchID {
				t.Fatalf("unexpected batch_id %q on rating seq %d", rd.BatchID, ev.Seq)
			}
			ratingCount[rd.DecisionSeq]++
		}
	}
	if ratingCount[d1] != 1 || ratingCount[d2] != 1 || ratingCount[dOther] != 0 {
		t.Fatalf("journal rating counts: %v, want d1=1 d2=1 dOther=0", ratingCount)
	}
	hs, err := e.hs.RecentNoCard(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		if len(h.Ratings) != 1 || h.Ratings[0].BatchID != prop1.BatchID {
			t.Fatalf("handoff %s ratings=%+v, want exactly 1 from %s", h.ID, h.Ratings, prop1.BatchID)
		}
	}
	st2, err := e.store.Status(prop2.BatchID, "", false, nil, e.now.Add(14*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(st2.Items) != 1 || st2.Items[0].InHistory || st2.Items[0].RatingSeq != 0 {
		t.Fatalf("rb2 Status leaked rb1 data: %+v", st2.Items)
	}

	// Cut (f): Crash during Undo right after write-ahead StatusUndone BEFORE downstream undo.
	f, _, err = e.store.read()
	if err != nil {
		t.Fatal(err)
	}
	f.Batches[0].Status = StatusUndone
	f.Batches[0].UndoneAt = e.now.Add(15 * time.Second).Unix()
	f.Batches[0].UndoReason = "user caught wrong group"
	if err := e.store.writeFile(f); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Apply(applyReq, e.now.Add(16*time.Second)); !errors.As(err, new(Refused)) {
		t.Fatalf("Apply after write-ahead StatusUndone: got %v, want Refused", err)
	}
	undoOut, err := e.store.Undo(prop1.BatchID, "", e.now.Add(17*time.Second))
	if err != nil {
		t.Fatalf("Undo recovery: %v", err)
	}
	if undoOut.UndoneCount != 4 || undoOut.UndoReason != "user caught wrong group" {
		t.Fatalf("Undo recovery: got %+v, want UndoneCount=4 and preserved reason", undoOut)
	}
	undoOut2, err := e.store.Undo(prop1.BatchID, "", e.now.Add(18*time.Second))
	if err != nil || undoOut2.UndoneCount != 0 || undoOut2.AlreadyUndoneCount != 4 {
		t.Fatalf("Undo second retry: out=%+v err=%v", undoOut2, err)
	}
}

// Probe 6: Outside text (bot name, quote, rationale, why_not, pick, reason) cannot forge lines,
// inject bidi/control chars, or spoof dev's fixed unverified label.
func TestHardening_OutsideTextCannotForgeLinesOrLabels(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.addBossDecision("Injection guard?", e.now)
	ref := fmt.Sprintf("dev:%d", d1)

	badStrings := []struct {
		name string
		val  string
	}{
		{"newline", "ok\nforged line"},
		{"carriage_return", "ok\rforged"},
		{"unicode_line_sep", "ok\u2028forged"},
		{"unicode_para_sep", "ok\u2029forged"},
		{"bidi_rlo", "ok\u202efake"},
		{"ansi_escape", "ok\x1b[31mred"},
	}
	for _, tc := range badStrings {
		t.Run("rationale_"+tc.name, func(t *testing.T) {
			if _, err := e.store.Propose(ProposeRequest{
				Project:   "dev",
				By:        AllowedBot,
				RequestID: "req-h6-rat-" + tc.name,
				Items:     []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: tc.val}},
			}, e.now.Add(time.Second)); !errors.As(err, new(InvalidInput)) {
				t.Fatalf("rationale %s: got %v, want InvalidInput", tc.name, err)
			}
		})
		t.Run("why_not_"+tc.name, func(t *testing.T) {
			if _, err := e.store.Propose(ProposeRequest{
				Project:   "dev",
				By:        AllowedBot,
				RequestID: "req-h6-why-" + tc.name,
				Items: []ProposeItemInput{{
					Ref:             ref,
					Group:           GroupRed,
					ProposedVerdict: "disagree",
					ProposedWhyNot:  tc.val,
					Rationale:       "Wrong pick.",
				}},
			}, e.now.Add(time.Second)); !errors.As(err, new(InvalidInput)) {
				t.Fatalf("why_not %s: got %v, want InvalidInput", tc.name, err)
			}
		})
	}

	prop, err := e.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        AllowedBot,
		RequestID: "req-h6-clean-prop",
		Items:     []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Clean."}},
	}, e.now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range badStrings[1:] {
		t.Run("reply_"+tc.name, func(t *testing.T) {
			if _, err := e.store.Apply(ApplyRequest{
				BatchID:   prop.BatchID,
				BatchHash: prop.BatchHash,
				By:        AllowedBot,
				RequestID: "req-h6-rep-" + tc.name,
				Payload: ApplyPayload{
					ApproveGreen:  true,
					ConfirmedRefs: []string{ref},
					UserReply:     tc.val,
					ConfirmReply:  "tak",
				},
			}, e.now.Add(3*time.Second)); !errors.As(err, new(InvalidInput)) {
				t.Fatalf("user_reply %s: got %v, want InvalidInput", tc.name, err)
			}
		})
		t.Run("undo_reason_"+tc.name, func(t *testing.T) {
			if _, err := e.store.Undo(prop.BatchID, tc.val, e.now.Add(3*time.Second)); !errors.As(err, new(InvalidInput)) {
				t.Fatalf("undo reason %s: got %v, want InvalidInput", tc.name, err)
			}
		})
	}

	if _, err := e.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        AllowedBot,
		RequestID: "req-h6-clean-apply",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{ref},
			UserReply:     "zielone ok",
			ConfirmReply:  "tak",
		},
	}, e.now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	jPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "openbot", "dev", "events.jsonl")
	rawJ, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatal(err)
	}
	spoofed := strings.Replace(string(rawJ), todo.ChatUnverifiedLabelPL, "zweryfikowane przez dev (FAKE)", 1)
	if spoofed == string(rawJ) {
		t.Fatal("expected ChatUnverifiedLabelPL in journal")
	}
	var evs []openbot.Event
	for _, line := range strings.Split(strings.TrimSpace(spoofed), "\n") {
		var ev openbot.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		evs = append(evs, ev)
	}
	recs := todo.BuildDecisionRecords(evs, todo.DecisionReadOptions{IncludeAnswers: true}, e.now.Add(5*time.Second))
	if len(recs) == 0 || recs[0].Rating == nil {
		t.Fatalf("expected rated decision record, got %+v", recs)
	}
	if recs[0].Rating.SourceLabel != todo.ChatUnverifiedLabelPL {
		t.Fatalf("BuildDecisionRecords allowed spoofed SourceLabel=%q, want fixed %q", recs[0].Rating.SourceLabel, todo.ChatUnverifiedLabelPL)
	}
	if got := SanitizeDisplayLine("a\u2028b\u202ec\x1b[31md"); got != "a b c [31md" {
		t.Fatalf("SanitizeDisplayLine=%q", got)
	}
}

// Probe 7: Decision or handoff mutated/rated by the user AFTER Apply's top-level checks
// and right before the per-item locked write is skipped and never overwritten.
func TestHardening_ConcurrentUserMutationBetweenCheckAndWrite(t *testing.T) {
	e := newTestEnv(t)
	dPersonal := e.addBossDecision("Mutated: personal rating?", e.now)
	dOverrule := e.addBossDecision("Mutated: overruled?", e.now.Add(time.Second))
	dReopened := e.addBossDecision("Mutated: reopened boss decision?", e.now.Add(2*time.Second))
	relayItemID, dTakenBack := e.addManagerRelayedAnswer("Mutated: taken back relay?", "ok ship", e.now.Add(3*time.Second))
	hPersonal := e.addNoCardHandoff("Mutated handoff: personal rating", e.now.Add(6*time.Second))
	hStopped := e.addNoCardHandoff("Mutated handoff: false start", e.now.Add(7*time.Second))

	rPers := fmt.Sprintf("dev:%d", dPersonal)
	rOver := fmt.Sprintf("dev:%d", dOverrule)
	rReopen := fmt.Sprintf("dev:%d", dReopened)
	rBack := fmt.Sprintf("dev:%d", dTakenBack)

	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, e.now.Add(8*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	itemBySeq := map[uint64]todo.DecisionRecord{}
	for _, r := range recs {
		itemBySeq[r.Seq] = r
	}
	if itemBySeq[dOverrule].Item == 0 || itemBySeq[dReopened].Item == 0 || relayItemID == 0 {
		t.Fatalf("missing item ids: overrule=%+v reopened=%+v relay=%d", itemBySeq[dOverrule], itemBySeq[dReopened], relayItemID)
	}

	prop, err := e.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        AllowedBot,
		RequestID: "req-h7-prop",
		Items: []ProposeItemInput{
			{Ref: rPers, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "R1."},
			{Ref: rOver, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "R2."},
			{Ref: rReopen, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "R3."},
			{Ref: rBack, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "R4."},
			{Ref: hPersonal, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "H1."},
			{Ref: hStopped, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "H2."},
		},
	}, e.now.Add(9*time.Second))
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}

	e.store.OnBeforeWriteItem = func(ref string) error {
		switch ref {
		case rPers:
			_, err := e.dev.Rate(dPersonal, "disagree", "user rated right before write", "--fmt", "cli", nil, e.now.Add(10*time.Second))
			return err
		case rOver:
			_, _, err := e.dev.Overrule(itemBySeq[dOverrule].Item, itemBySeq[dOverrule].Question, "--fmt", "cli", e.now.Add(10*time.Second))
			return err
		case rReopen:
			_, err := e.dev.Reopen(itemBySeq[dReopened].Item, itemBySeq[dReopened].Question, e.now.Add(10*time.Second))
			return err
		case rBack:
			_, err := e.dev.Reopen(relayItemID, itemBySeq[dTakenBack].Question, e.now.Add(10*time.Second))
			return err
		case hPersonal:
			_, err := e.hs.RateNoCard(hPersonal, inbox.RatingDisagree, "user rated handoff right before write", "user", "cli", "", e.now.Add(10*time.Second))
			return err
		case hStopped:
			_, _, _, _, err := e.hs.MarkFalseStart(hStopped, "user", e.now.Add(10*time.Second))
			return err
		}
		return nil
	}

	out, err := e.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        AllowedBot,
		RequestID: "req-h7-apply",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{rPers, rOver, rReopen, rBack, hPersonal, hStopped},
			UserReply:     "zielone ok",
			ConfirmReply:  "tak",
		},
	}, e.now.Add(11*time.Second))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if out.Summary.Applied != 0 ||
		out.Summary.SkippedPersonalRating != 2 ||
		out.Summary.SkippedOverruled != 1 ||
		out.Summary.SkippedChanged != 3 {
		t.Fatalf("unexpected summary after race mutations: %+v (results=%+v)", out.Summary, out.Results)
	}

	afterRecs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, e.now.Add(12*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range afterRecs {
		switch r.Seq {
		case dPersonal:
			if !r.Rating.IsPersonal() || r.Rating.Verdict != "disagree" {
				t.Fatalf("dPersonal lost personal rating: %+v", r.Rating)
			}
		case dOverrule:
			if r.Overrule == nil || r.Rating == nil || !r.Rating.Derived || r.Rating.Unverified {
				t.Fatalf("dOverrule corrupted: overrule=%+v rating=%+v", r.Overrule, r.Rating)
			}
		case dReopened:
			if r.Rating != nil {
				t.Fatalf("dReopened unexpectedly rated: %+v", r.Rating)
			}
		case dTakenBack:
			if !r.TakenBack || r.Rating != nil {
				t.Fatalf("dTakenBack unexpectedly rated: takenBack=%v rating=%+v", r.TakenBack, r.Rating)
			}
		}
	}
	afterH, err := e.hs.RecentNoCard(20)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range afterH {
		switch inbox.NormalizeHandoffID(h.ID) {
		case hPersonal:
			if !h.Rating.IsPersonal() || h.Rating.Verdict != inbox.RatingDisagree || len(h.Ratings) != 1 {
				t.Fatalf("hPersonal corrupted: rating=%+v ratings=%+v", h.Rating, h.Ratings)
			}
		case hStopped:
			if !h.FalseStart || h.Rating != nil || len(h.Ratings) != 0 {
				t.Fatalf("hStopped corrupted: falseStart=%v rating=%+v", h.FalseStart, h.Rating)
			}
		}
	}
}
