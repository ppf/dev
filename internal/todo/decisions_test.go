package todo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
)

func TestCheckDecisionReasonValidationAndRunes(t *testing.T) {
	// Missing all fields + --type produces one combined error naming every missing flag.
	_, err := CheckDecisionReason(DecisionReason{}, "--decided", 0, true, "")
	if err == nil {
		t.Fatal("expected error for empty reason")
	}
	for _, want := range []string{"--knew", "--decided", "--basis", "--unless", "--type"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}

	// Exact rune limits with multi-byte Polish characters pass; +1 rune fails.
	knewOK := strings.Repeat("ą", MaxKnew)
	whyOK := strings.Repeat("ę", MaxResult)
	basisOK := strings.Repeat("ś", MaxBasis)
	unlessOK := strings.Repeat("ź", MaxUnless)
	cleaned, err := CheckDecisionReason(DecisionReason{
		Knew:   " " + knewOK + "\n",
		Why:    whyOK,
		Basis:  basisOK,
		Unless: unlessOK,
	}, "--why", 0, false, "")
	if err != nil {
		t.Fatalf("exact rune limits failed: %v", err)
	}
	if cleaned.Knew != knewOK {
		t.Errorf("cleaned.Knew not trimmed/cleaned properly")
	}

	_, err = CheckDecisionReason(DecisionReason{
		Knew:   knewOK + "ą",
		Why:    whyOK + "ę",
		Basis:  basisOK + "ś",
		Unless: unlessOK + "ź",
	}, "--why", 0, false, "")
	if err == nil {
		t.Fatal("expected error when over rune limits")
	}
	for _, want := range []string{"--knew is 201", "--why is 301", "--basis is 151", "--unless is 201"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}

	// rule: prefix refused without --rule, allowed when matching --rule, refused when mismatching.
	r := DecisionReason{Knew: "k", Why: "w", Basis: "rule:3", Unless: "u"}
	if _, err := CheckDecisionReason(r, "--why", 0, false, ""); err == nil || !strings.Contains(err.Error(), `refused without an active approved --rule`) {
		t.Errorf("rule: without --rule: %v", err)
	}
	if _, err := CheckDecisionReason(r, "--why", 3, false, ""); err != nil {
		t.Errorf("rule:3 with --rule 3: %v", err)
	}
	if _, err := CheckDecisionReason(r, "--why", 4, false, ""); err == nil || !strings.Contains(err.Error(), "must match --rule 4") {
		t.Errorf("rule:3 with --rule 4: %v", err)
	}

	// ParseBasisRef
	ref, err := ParseBasisRef("alpha:42")
	if err != nil || ref == nil || ref.Project != "alpha" || ref.Seq != 42 {
		t.Fatalf("ParseBasisRef(alpha:42) = %+v, %v", ref, err)
	}
	if ref, err := ParseBasisRef(""); err != nil || ref != nil {
		t.Fatalf("ParseBasisRef empty = %+v, %v", ref, err)
	}
	for _, bad := range []string{"alpha", ":1", "alpha:", "alpha:0", "alpha:-1", "../x:1", "alpha:abc"} {
		if _, err := ParseBasisRef(bad); err == nil {
			t.Errorf("ParseBasisRef(%q) unexpectedly passed", bad)
		}
	}
}

func TestBasisRefValidationOnWrite(t *testing.T) {
	alpha, enable := botProjectFixture(t, "alpha")
	enable(false)
	beta, err := BotStore("beta", "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	opts := []string{"Yes (Recommended)", "No"}

	// Create an ask (seq 1) and a settle (seq 2) on alpha, plus an answer on beta.
	askID, err := alpha.Add(Item{Text: "Open ask?", Options: opts, Type: "work_order"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alpha.Decide(Item{Text: "First decision?", Options: opts, Type: "work_order"}, testReason("first"), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	bAskID, err := beta.Add(Item{Text: "Beta question?", Options: opts, Type: "work_order"}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := beta.WithJournalActor("user", "cli").AnswerPick(bAskID, "Beta question?", "Yes", "", "cli", 0, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Boss on alpha cannot reference an open ask row (seq 1 is "ask", not "settle" or "answer").
	rAsk := testReason("bad ref")
	rAsk.BasisRef = &DecisionRef{Project: "alpha", Seq: 1}
	if _, err := alpha.Decide(Item{Text: "Bad ref?", Options: opts, Type: "work_order"}, rAsk, now.Add(4*time.Second)); err == nil || !strings.Contains(err.Error(), "not a settle or answer") {
		t.Fatalf("Decide referencing ask row: %v", err)
	}

	// Boss on alpha cannot reference beta's journal.
	rOther := testReason("cross project")
	rOther.BasisRef = &DecisionRef{Project: "beta", Seq: 2}
	if _, err := alpha.Decide(Item{Text: "Cross ref?", Options: opts, Type: "work_order"}, rOther, now.Add(5*time.Second)); err == nil || !strings.Contains(err.Error(), "only its own project") {
		t.Fatalf("boss Decide referencing other project: %v", err)
	}

	// Boss on alpha CAN reference its own settle row (seq 2).
	rOwn := testReason("follows first")
	rOwn.BasisRef = &DecisionRef{Project: "alpha", Seq: 2}
	if _, err := alpha.Decide(Item{Text: "Follow-up?", Options: opts, Type: "work_order"}, rOwn, now.Add(6*time.Second)); err != nil {
		t.Fatalf("boss Decide referencing own settle: %v", err)
	}

	// Manager settling alpha's open ask CAN reference beta's answer row (seq 2).
	rMgr := testReason("follows beta user answer")
	rMgr.BasisRef = &DecisionRef{Project: "beta", Seq: 2}
	settled, err := alpha.Settle(askID, "Open ask?", "Yes", rMgr, noHandOn, now.Add(7*time.Second))
	if err != nil {
		t.Fatalf("manager Settle referencing beta answer: %v", err)
	}
	if settled.Decided == nil || settled.Decided.BasisRef == nil || settled.Decided.BasisRef.Project != "beta" || settled.Decided.BasisRef.Seq != 2 {
		t.Fatalf("Decided.BasisRef = %+v", settled.Decided)
	}

	// Non-existent seq refused.
	rMissing := testReason("missing")
	rMissing.BasisRef = &DecisionRef{Project: "alpha", Seq: 999}
	if _, err := alpha.Decide(Item{Text: "Missing?", Options: opts, Type: "work_order"}, rMissing, now.Add(8*time.Second)); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Decide referencing missing seq: %v", err)
	}
}

func TestRateAndReadDecisionsLifecycle(t *testing.T) {
	s, enable := botProjectFixture(t, "alpha")
	enable(false)
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	opts := []string{"Re-run | fast (Recommended)", "Debug | slow"}

	// 1. Open ask (seq 1), manager settles (seq 2) on an --obvious ask.
	askID, err := s.Add(Item{Text: "Re-run CI?", Options: opts, Type: "local_check", Obvious: "known flake"}, now)
	if err != nil {
		t.Fatal(err)
	}
	r1 := DecisionReason{Knew: "1 timeout in CI", Why: "re-run before debugging", Basis: "agreed CI retry", Unless: "fails twice"}
	if _, err := s.WithJournalDecider("claude", "opus").Settle(askID, "Re-run CI?", "Re-run", r1, noHandOn, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// 2. Boss decides (seq 3) and user overrules (seq 4).
	decID, err := s.WithJournalDecider("codex", "gpt-5").Decide(
		Item{Text: "Run lint?", Options: []string{"Lint (Recommended)", "Skip"}, Type: "work_order"},
		DecisionReason{Knew: "2 files edited", Why: "fast local check", Basis: "dev rules", Unless: "lint broken"},
		now.Add(2*time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.WithReason("skip while prototyping").Overrule(decID, "Run lint?", "Skip", "cli", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// 3. User's own answer (ask seq 5, answer seq 6).
	ansID, err := s.Add(Item{Text: "Pick color?", Options: []string{"Blue", "Green"}, Type: "taste"}, now.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WithJournalActor("user", "cli").WithReason("matches brand").AnswerPick(ansID, "Pick color?", "Blue", "", "cli", 0, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Rating refusals: non-settle rows (seq 1 = ask, seq 4 = overrule, seq 6 = answer), agree with why_not/pick, long why_not.
	for _, tc := range []struct {
		seq     uint64
		verdict string
		whyNot  string
		pick    string
		want    string
	}{
		{1, "agree", "", "", "not a settled decision"},
		{4, "agree", "", "", "not a settled decision"},
		{6, "agree", "", "", "not a settled decision"},
		{99, "agree", "", "", "not found"},
		{2, "maybe", "", "", "agree or disagree"},
		{2, "agree", "reason", "", "only allowed with disagree"},
		{2, "agree", "", "Debug", "only allowed with disagree"},
		{2, "disagree", strings.Repeat("ą", MaxWhyNot+1), "", "--why-not is 501"},
	} {
		if _, err := s.Rate(tc.seq, tc.verdict, tc.whyNot, tc.pick, "cli", nil, now.Add(6*time.Minute)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Rate(%d, %q, %q, %q) = %v, want %q", tc.seq, tc.verdict, tc.whyNot, tc.pick, err, tc.want)
		}
	}

	// Before explicit rating: seq 2 is unrated, seq 3 has derived disagree rating from overrule.
	recs, err := s.ReadDecisions(DecisionReadOptions{
		BossRunning: func(string) bool { return true },
	}, now.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 {
		t.Fatalf("got %d decisions, want 2: %+v", len(recs), recs)
	}
	// Newest first: seq 3 then seq 2.
	if recs[0].Seq != 3 || recs[1].Seq != 2 {
		t.Fatalf("order: got seqs %d, %d; want 3, 2", recs[0].Seq, recs[1].Seq)
	}
	if recs[0].Overrulable || recs[0].NotOverrulable != "already overruled" {
		t.Errorf("seq 3 overrulable = %v (%q), want false (already overruled)", recs[0].Overrulable, recs[0].NotOverrulable)
	}
	if recs[0].Rating == nil || recs[0].Rating.Verdict != "disagree" || !recs[0].Rating.Derived || recs[0].Rating.WhyNot != "skip while prototyping" || recs[0].Rating.Pick != "Skip" {
		t.Errorf("seq 3 derived rating = %+v", recs[0].Rating)
	}
	if !recs[1].Overrulable || recs[1].NotOverrulable != "" {
		t.Errorf("seq 2 overrulable = %v (%q), want true", recs[1].Overrulable, recs[1].NotOverrulable)
	}
	if recs[1].Obvious != "known flake" || recs[1].Knew != r1.Knew || recs[1].Why != r1.Why || recs[1].Basis != r1.Basis || recs[1].Unless != r1.Unless {
		t.Errorf("seq 2 fields = %+v", recs[1])
	}

	// --unrated returns only seq 2.
	unrated, err := s.ReadDecisions(DecisionReadOptions{Unrated: true}, now.Add(10*time.Minute))
	if err != nil || len(unrated) != 1 || unrated[0].Seq != 2 {
		t.Fatalf("unrated = %+v, %v", unrated, err)
	}

	// --answers includes user answer (seq 6) too.
	withAnswers, err := s.ReadDecisions(DecisionReadOptions{IncludeAnswers: true}, now.Add(10*time.Minute))
	if err != nil || len(withAnswers) != 3 || withAnswers[0].Kind != "answer" || withAnswers[0].Seq != 6 {
		t.Fatalf("withAnswers = %+v, %v", withAnswers, err)
	}

	// Overrulable when boss closed vs >24h.
	closedRecs, err := s.ReadDecisions(DecisionReadOptions{BossRunning: func(string) bool { return false }}, now.Add(10*time.Minute))
	if err != nil || closedRecs[1].Overrulable || closedRecs[1].NotOverrulable != "boss closed" {
		t.Fatalf("boss closed overrulable = %+v, %v", closedRecs[1], err)
	}
	oldRecs, err := s.ReadDecisions(DecisionReadOptions{BossRunning: func(string) bool { return true }}, now.Add(25*time.Hour))
	if err != nil || oldRecs[1].Overrulable || oldRecs[1].NotOverrulable != "older than 24 hours" {
		t.Fatalf(">24h overrulable = %+v, %v", oldRecs[1], err)
	}

	// Rate seq 2 after >24h (item left the list too): first disagree with pick/why_not, then agree -> last rating counts.
	later := now.Add(30 * time.Hour)
	dev := &openbot.Device{ID: "dev-1", Label: "Phone"}
	ev1, err := s.Rate(2, "disagree", "should have checked logs", "debug", ViaPage, dev, later)
	if err != nil {
		t.Fatalf("Rate disagree after 30h: %v", err)
	}
	if ev1.Type != "rating" || ev1.Actor != "user" || ev1.Via != ViaPage || ev1.Device == nil || ev1.Device.ID != "dev-1" {
		t.Fatalf("rating event = %+v", ev1)
	}
	ev2, err := s.Rate(2, "agree", "", "", "cli", nil, later.Add(time.Minute))
	if err != nil {
		t.Fatalf("Rate agree: %v", err)
	}
	if ev2.Seq != ev1.Seq+1 {
		t.Fatalf("second rating seq = %d, want %d", ev2.Seq, ev1.Seq+1)
	}

	afterRate, err := s.ReadDecisions(DecisionReadOptions{}, later.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if afterRate[1].Rating == nil || afterRate[1].Rating.Verdict != "agree" || afterRate[1].Rating.Derived || afterRate[1].Rating.Seq != ev2.Seq {
		t.Fatalf("last rating = %+v, want agree at seq %d", afterRate[1].Rating, ev2.Seq)
	}

	// Earlier rating row stayed in the journal (append-only).
	rawEvents, err := s.ReadJournalReadOnly(later.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	ratingCount := 0
	for _, ev := range rawEvents {
		if ev.Type == "rating" {
			ratingCount++
		}
	}
	if ratingCount != 2 {
		t.Fatalf("rating rows in journal = %d, want 2", ratingCount)
	}

	// Simulate older dev rewriting the list without openbot/new Decided fields: journal keeps all four reason fields.
	if err := os.WriteFile(s.path, []byte(`{"items":[],"updated":1,"next":10}`), 0o600); err != nil {
		t.Fatal(err)
	}
	afterLegacy, err := s.ReadDecisions(DecisionReadOptions{}, later.Add(3*time.Minute))
	if err != nil || len(afterLegacy) != 2 || afterLegacy[1].Knew != r1.Knew || afterLegacy[1].Unless != r1.Unless {
		t.Fatalf("after legacy list rewrite: %+v, %v", afterLegacy, err)
	}

	// Rating still works even if list file is completely removed (journal-only).
	if err := os.Remove(s.path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rate(2, "disagree", "changed mind", "Debug", "cli", nil, later.Add(4*time.Minute)); err != nil {
		t.Fatalf("Rate with list removed: %v", err)
	}

	// Rating fails with an error when journal is read-only (unlike list changes).
	eventsPath := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", "alpha", "events.jsonl")
	if err := os.Chmod(eventsPath, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(eventsPath, 0o600) })
	if _, err := s.Rate(2, "agree", "", "", "cli", nil, later.Add(5*time.Minute)); err == nil {
		t.Fatal("expected error rating read-only journal")
	}
}

func TestReadDecisionsCreatesNoJournalAndAcceptsUnknownTypes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s, err := DecisionStore("fresh", "/tmp/test-socket")
	if err != nil {
		t.Fatal(err)
	}
	recs, err := s.ReadDecisions(DecisionReadOptions{}, time.Now())
	if err != nil || len(recs) != 0 {
		t.Fatalf("ReadDecisions on fresh project = %+v, %v", recs, err)
	}
	journalDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "openbot", "fresh")
	if _, err := os.Stat(journalDir); !os.IsNotExist(err) {
		t.Fatalf("ReadDecisions created journal dir %s (err=%v)", journalDir, err)
	}

	// Manager store resolves cleanly.
	ms, err := DecisionStore(sidebar.Manager, "/tmp/test-socket")
	if err != nil || ms.Boss() != sidebar.Manager {
		t.Fatalf("DecisionStore(manager) = %+v, %v", ms, err)
	}

	// BuildDecisionRecords accepts unknown decision_type and skips unknown row types, leaves missing 4 fields empty.
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	customType := "future_kind"
	oldWhy := "legacy one-liner"
	settleRaw, _ := json.Marshal(decisionData{
		Pick:   "Yes",
		Reason: &oldWhy,
		Kind:   "decide",
		Snapshot: askSnapshot{
			Question:     "Legacy?",
			DecisionType: &customType,
		},
	})
	events := []openbot.Event{
		{Seq: 1, At: now, Type: "settle", Project: "alpha", Actor: "boss:boss-alpha", Data: settleRaw},
		{Seq: 2, At: now.Add(time.Second), Type: "future_rule_outcome", Project: "alpha", Actor: "manager", Data: json.RawMessage(`{"rating_seq":1}`)},
	}
	got := BuildDecisionRecords(events, DecisionReadOptions{}, now.Add(time.Minute))
	if len(got) != 1 || got[0].Type != "future_kind" || got[0].Why != "legacy one-liner" || got[0].Knew != "" || got[0].Basis != "" || got[0].Unless != "" {
		t.Fatalf("BuildDecisionRecords = %+v", got)
	}
}

func TestRateAndReadRecoverMessageOutbox(t *testing.T) {
	writePendingMessage := func(t *testing.T, s Store, project string, seq uint64, at time.Time) {
		t.Helper()
		msgData, err := json.Marshal(openbot.MessageData{
			ID:        "m1",
			Thread:    "m1",
			From:      "boss-" + project,
			To:        openbot.MessagePeer,
			Text:      "status update",
			RequestID: "req-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(struct {
			OpenBot map[string]*openbot.Outbox `json:"openbot"`
		}{
			OpenBot: map[string]*openbot.Outbox{
				project: {
					Enabled: true,
					Pending: []openbot.Event{{
						Seq:     seq,
						At:      at.UTC(),
						Type:    "message",
						Project: project,
						Actor:   "boss:boss-" + project,
						Via:     "cli",
						Data:    msgData,
					}},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		msgPath := openbot.MessagePath(filepath.Dir(filepath.Dir(s.path)), "tmp_test-socket")
		if err := os.MkdirAll(filepath.Dir(msgPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(msgPath, payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name       string
		removeList bool
	}{
		{name: "stripped openbot list", removeList: false},
		{name: "no list file", removeList: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "alpha")
			enable(false)
			now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
			if _, err := s.Decide(
				Item{Text: "Run tests?", Options: []string{"Yes (Recommended)", "No"}, Type: "work_order"},
				testReason("safe check"),
				now,
			); err != nil {
				t.Fatal(err)
			}
			const tail uint64 = 1

			if tc.removeList {
				if err := os.Remove(s.path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(s.path, []byte(`{"items":[],"updated":1,"next":10}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writePendingMessage(t, s, "alpha", tail+1, now.Add(time.Second))

			rating, err := s.Rate(tail, "agree", "", "", "cli", nil, now.Add(2*time.Second))
			if err != nil {
				t.Fatalf("Rate with pending message outbox: %v", err)
			}
			if rating.Seq != tail+2 {
				t.Fatalf("rating seq = %d, want %d", rating.Seq, tail+2)
			}

			events, err := s.ReadJournalReadOnly(now.Add(3 * time.Second))
			if err != nil {
				t.Fatalf("ReadJournalReadOnly: %v", err)
			}
			if len(events) != int(tail+2) {
				t.Fatalf("events len = %d, want %d: %+v", len(events), tail+2, events)
			}
			if events[tail].Seq != tail+1 || events[tail].Type != "message" {
				t.Fatalf("event[%d] = %+v, want message at seq %d", tail, events[tail], tail+1)
			}
			if events[tail+1].Seq != tail+2 || events[tail+1].Type != "rating" {
				t.Fatalf("event[%d] = %+v, want rating at seq %d", tail+1, events[tail+1], tail+2)
			}

			// A later recoverJournal stays clean.
			var recovered []openbot.Event
			if err := s.locked(func() error {
				f, err := s.read()
				if err != nil {
					return err
				}
				return s.withJournal("alpha", f, false, func(j *openbot.Journal) error {
					if err := s.recoverJournal(j, &f, false); err != nil {
						return err
					}
					recovered = j.Events(0, int(j.Tail()))
					return nil
				})
			}); err != nil {
				t.Fatalf("subsequent recoverJournal failed: %v", err)
			}
			if len(recovered) != int(tail+2) {
				t.Fatalf("recovered len = %d, want %d", len(recovered), tail+2)
			}
		})
	}
}
