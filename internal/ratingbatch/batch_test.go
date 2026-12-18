package ratingbatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

type testEnv struct {
	t      *testing.T
	socket string
	now    time.Time
	store  Store
	dev    todo.Store
	mgr    todo.Store
	hs     inbox.Handoffs
}

// testBot is a fictional bot signature; any well-formed one works the same.
const testBot = "Rater One"

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	for _, k := range append([]string{agent.MarkerEnv, "CLAUDECODE", agent.CodexManagerEnv, agent.VersionEnv, agent.BotMarkerEnv, agent.OpenBotMarkerEnv, "TMUX", "TMUX_PANE"}, agent.ToolMarkers...) {
		t.Setenv(k, "")
	}
	cfgDir := filepath.Join(tmp, "config", "dev")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	toml := "[[project]]\nname = \"dev\"\npath = \"" + filepath.Join(tmp, "dev-repo") + "\"\nbot = false\nbot_decision_ratings = true\n[[project]]\nname = \"vitay\"\npath = \"" + filepath.Join(tmp, "vitay-repo") + "\"\nbot = false\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "projects.toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	sock := "/tmp/dev-rb-test-" + strings.ReplaceAll(t.Name(), "/", "_")
	st, err := Open(sock)
	if err != nil {
		t.Fatal(err)
	}
	devStore, err := todo.DecisionStore("dev", sock)
	if err != nil {
		t.Fatal(err)
	}
	mgrStore, err := todo.DecisionStore(sidebar.Manager, sock)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{t: t, socket: sock, now: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC), store: st, dev: devStore, mgr: mgrStore, hs: hs}
}

func (e *testEnv) reason(why string) todo.DecisionReason {
	return todo.DecisionReason{Knew: "context known from repo", Why: why, Basis: "project dev convention", Unless: "unless user asks otherwise"}
}

func (e *testEnv) findSeq(q string, at time.Time) uint64 {
	e.t.Helper()
	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, at)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.Question == q {
			return r.Seq
		}
	}
	e.t.Fatalf("decision %q not found", q)
	return 0
}

func (e *testEnv) addBossDecision(q string, at time.Time) uint64 {
	e.t.Helper()
	if _, err := e.dev.WithJournalActor("boss:boss-dev", "cli").Decide(todo.Item{
		Text: q, Options: []string{"--format (Recommended)", "--fmt"}, Type: "local_check",
	}, e.reason("matches CLI convention"), at); err != nil {
		e.t.Fatalf("Decide(%q): %v", q, err)
	}
	return e.findSeq(q, at.Add(time.Second))
}

func (e *testEnv) addManagerDecision(q string, at time.Time) uint64 {
	e.t.Helper()
	id, err := e.dev.WithJournalActor("boss:boss-dev", "cli").Add(todo.Item{
		Text: q, Options: []string{"Close dup (Recommended)", "Keep open"}, Type: "local_check", Obvious: "obvious duplicate",
	}, at)
	if err != nil {
		e.t.Fatalf("Add(%q): %v", q, err)
	}
	if _, err := e.dev.WithJournalActor(sidebar.Manager, "cli").Settle(id, q, "Close dup", e.reason("duplicate already merged"), func(todo.Item) bool { return false }, at.Add(time.Second)); err != nil {
		e.t.Fatalf("Settle(%q): %v", q, err)
	}
	return e.findSeq(q, at.Add(2*time.Second))
}

func (e *testEnv) addManagerRuleDecision(q string, at time.Time) uint64 {
	e.t.Helper()
	rulesRoot := e.t.TempDir()
	rs := rules.NewStore(filepath.Join(rulesRoot, "decisions"), filepath.Join(rulesRoot, "rules", "approvals.jsonl"))
	ruleDir := filepath.Join(rulesRoot, "decisions", "dev")
	if err := os.MkdirAll(ruleDir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	content := "---\ntype: draft\npick: recommended\n---\n# Draft rule\nSummary.\n\n## Kiedy działa\nAlways.\n\n## Kiedy nie działa\nNever.\n\n## Co wybieramy i dlaczego\nRec.\n\n## Przykład, który pasuje\nA.\n\n## Podobny, który nie pasuje\nB.\n\n## Co zawsze trafia do Ciebie\nSend.\n\n## Z jakich decyzji powstała\nUser.\n\n## Co zmieniono i dlaczego\nInit.\n"
	if err := os.WriteFile(filepath.Join(ruleDir, "1.md"), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if _, err := rs.Approve("dev", 1, rules.SHA256Hex([]byte(content)), "test-cli"); err != nil {
		e.t.Fatal(err)
	}
	own := e.dev.WithJournalActor("boss:boss-dev", "cli").WithRulesStore(rs)
	mgr := e.dev.WithJournalActor(sidebar.Manager, "cli").WithRulesStore(rs)
	id, err := own.Add(todo.Item{Text: q, Options: []string{"Save draft (Recommended)", "Ask user"}, Type: "draft"}, at)
	if err != nil {
		e.t.Fatalf("Add draft: %v", err)
	}
	if _, err := mgr.SettleWithRule(id, q, "Save draft", e.reason("fits draft rule"), 1, func(todo.Item) bool { return false }, at.Add(time.Second)); err != nil {
		e.t.Fatalf("SettleWithRule: %v", err)
	}
	return e.findSeq(q, at.Add(2*time.Second))
}

func (e *testEnv) addManagerRelayedAnswer(q, quote string, at time.Time) (int, uint64) {
	e.t.Helper()
	id, err := e.dev.WithJournalActor("boss:boss-dev", "cli").Add(todo.Item{
		Text: q, Options: []string{"Ship it (Recommended)", "Wait"}, Type: "work_order",
	}, at)
	if err != nil {
		e.t.Fatalf("Add(%q): %v", q, err)
	}
	if _, err := e.dev.WithJournalActor(sidebar.Manager, todo.ViaManager).WithReason("user confirmed: "+quote).AnswerPick(id, q, "Ship it", "Ship it", todo.ViaManager, 0, at.Add(time.Second)); err != nil {
		e.t.Fatalf("AnswerPick: %v", err)
	}
	return id, e.findSeq(q, at.Add(2*time.Second))
}

func (e *testEnv) addHandoff(boss, kind, line, brief, goWords string, at time.Time) string {
	e.t.Helper()
	h, err := e.hs.AddRecord(inbox.Handoff{
		Kind: kind, Boss: boss, At: at.Unix(), Line: line, Brief: brief, Go: goWords,
		Why: "clear user instruction", Source: "page", Delivery: "message",
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return h.ID
}

func TestPendingAndApplyAllThreeKinds(t *testing.T) {
	env := newTestEnv(t)
	seqBoss := env.addBossDecision("Flag name for export?", env.now.Add(-2*time.Hour))
	seqMgr := env.addManagerDecision("Close duplicate question?", env.now.Add(-90*time.Minute))
	seqRule := env.addManagerRuleDecision("Save draft note?", env.now.Add(-80*time.Minute))
	_, seqRelay := env.addManagerRelayedAnswer("Deploy synthetic build?", "tak, wdrażaj", env.now.Add(-60*time.Minute))
	hTyped := env.addHandoff("boss-dev", inbox.TypedGo, "Refactor parser tests", "Refactor parser unit tests only.", "rób refaktor", env.now.Add(-30*time.Minute))
	hCmd := env.addHandoff("boss-dev", inbox.Command, "Fix error wording", "Adjust CLI error wording.", "popraw komunikat", env.now.Add(-20*time.Minute))

	// Excluded noise: manager's own journal + vitay handoff MUST NOT appear in dev pending.
	if _, err := env.mgr.WithJournalActor(sidebar.Manager, "cli").Decide(todo.Item{
		Text: "Client Vitay confidential decision?", Options: []string{"A (Recommended)", "B"}, Type: "local_check",
	}, env.reason("cross-project"), env.now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	hVitay := env.addHandoff("boss-vitay", inbox.TypedGo, "Vitay handoff", "Secret vitay task", "rób", env.now.Add(-10*time.Minute))

	pend, err := env.store.Pending("dev", env.now)
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	if pend.Counts.Total != 6 || pend.Counts.BossDecision != 1 || pend.Counts.ManagerDecision != 2 || pend.Counts.ManagerRelayedAnswer != 1 || pend.Counts.Handoff != 2 {
		t.Fatalf("unexpected counts: %+v", pend.Counts)
	}
	for _, it := range pend.Items {
		if it.Ref == hVitay || strings.Contains(it.Question, "Vitay") || it.Project != "dev" {
			t.Fatalf("foreign item leaked into dev pending: %+v", it)
		}
	}

	refBoss, refMgr, refRule, refRelay := fmt.Sprintf("dev:%d", seqBoss), fmt.Sprintf("dev:%d", seqMgr), fmt.Sprintf("dev:%d", seqRule), fmt.Sprintf("dev:%d", seqRelay)
	prop, err := env.store.Propose(ProposeRequest{
		Project: "dev", By: testBot, RequestID: "req-prop-1",
		Items: []ProposeItemInput{
			{Ref: refBoss, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Matches CLI flag convention."},
			{Ref: refMgr, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Clean duplicate close."},
			{Ref: refRule, Group: GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "Should have waited for user.", ProposedPick: "Ask user", Rationale: "Draft needed review."},
			{Ref: refRelay, Group: GroupYellow, Rationale: "Short quote, check context manually."},
			{Ref: hTyped, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Explicit go words."},
			{Ref: hCmd, Group: GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "Scope too broad for no-card.", Rationale: "Broader than command."},
		},
	}, env.now)
	if err != nil || prop.BatchID != "rb1" || prop.Counts.Green != 3 || prop.Counts.Yellow != 1 || prop.Counts.Red != 2 || !prop.Committed {
		t.Fatalf("Propose: %+v, %v", prop, err)
	}

	app, err := env.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-apply-1",
		Payload: ApplyPayload{
			ApproveGreen: true, ApproveRed: []string{refRule, hCmd},
			ConfirmedRefs: []string{refBoss, refMgr, hTyped, refRule, hCmd},
			UserReply:     "zielone + czerwone " + refRule + " i " + hCmd, ConfirmReply: "tak",
		},
	}, env.now.Add(time.Minute))
	if err != nil || app.Summary.Applied != 5 || app.Summary.RemainingUnrated != 1 || !slices.Equal(app.RemainingRefs, []string{refRelay}) {
		t.Fatalf("Apply: %+v, %v", app, err)
	}

	recs, err := env.dev.ReadDecisions(todo.DecisionReadOptions{}, env.now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Seq == seqRelay {
			if r.Rating != nil {
				t.Errorf("yellow item %s unexpectedly rated: %+v", refRelay, r.Rating)
			}
			continue
		}
		if r.Rating == nil || !r.Rating.Unverified || r.Rating.SourceLabel != todo.ChatUnverifiedLabelPL || r.Rating.Via != todo.ViaOpenBotChat || r.Rating.BatchID != "rb1" || r.Rating.ConfirmQuote != "tak" {
			t.Errorf("journal rating %d missing chat provenance: %+v", r.Seq, r.Rating)
		}
	}
	hsList, _, err := env.hs.RecentNoCardPage(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hsList {
		if h.Boss == "boss-dev" && (h.Rating == nil || !h.Rating.Unverified || h.Rating.SourceLabel != inbox.ChatUnverifiedLabelPL || h.Rating.BatchID != "rb1") {
			t.Errorf("handoff %s missing chat provenance: %+v", h.ID, h.Rating)
		}
	}
}

func TestPendingIncludesBacklogOlderThan7Days(t *testing.T) {
	env := newTestEnv(t)
	refOld := fmt.Sprintf("dev:%d", env.addBossDecision("Old decision from 15 days ago?", env.now.Add(-15*24*time.Hour)))
	hOld := env.addHandoff("boss-dev", inbox.TypedGo, "Old handoff 30d ago", "Old brief", "rób", env.now.Add(-30*24*time.Hour))
	refNew := fmt.Sprintf("dev:%d", env.addBossDecision("Fresh decision today?", env.now.Add(-2*time.Hour)))

	pend, err := env.store.Pending("dev", env.now)
	if err != nil || pend.Counts.Total != 3 || pend.Counts.OlderThan7d != 2 {
		t.Fatalf("Pending backlog: %+v, %v", pend.Counts, err)
	}
	byRef := map[string]PendingItem{}
	for _, it := range pend.Items {
		byRef[it.Ref] = it
	}
	if !byRef[refOld].OlderThan7d || !byRef[hOld].OlderThan7d || byRef[refNew].OlderThan7d {
		t.Fatalf("older_than_7d flags wrong: %v %v %v", byRef[refOld].OlderThan7d, byRef[hOld].OlderThan7d, byRef[refNew].OlderThan7d)
	}
	prop := env.proposeGreen("req-old-prop", refOld, hOld)
	if app := env.applyGreen(prop, "req-old-apply", refOld, hOld); app.Summary.Applied != 2 {
		t.Fatalf("apply backlog: %+v", app)
	}
}

func TestApplyExclusionsAndGroupRules(t *testing.T) {
	env := newTestEnv(t)
	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Green 1?", env.now.Add(-3*time.Hour)))
	g2 := env.addHandoff("boss-dev", inbox.TypedGo, "Green 2", "Brief 2", "go", env.now.Add(-2*time.Hour))
	g3 := env.addHandoff("boss-dev", inbox.TypedGo, "Green 3", "Brief 3", "go", env.now.Add(-90*time.Minute))
	y1 := fmt.Sprintf("dev:%d", env.addManagerDecision("Yellow 1?", env.now.Add(-60*time.Minute)))
	r1 := fmt.Sprintf("dev:%d", env.addBossDecision("Red 1?", env.now.Add(-30*time.Minute)))
	r2 := fmt.Sprintf("dev:%d", env.addBossDecision("Red 2?", env.now.Add(-20*time.Minute)))

	prop, err := env.store.Propose(ProposeRequest{
		Project: "dev", By: testBot, RequestID: "req-grp-prop",
		Items: []ProposeItemInput{
			{Ref: g1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: g2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: g3, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: y1, Group: GroupYellow, Rationale: "manual"},
			{Ref: r1, Group: GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "too risky", Rationale: "risky"},
			{Ref: r2, Group: GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "wrong option", Rationale: "wrong"},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}

	mustRefuse := func(name string, payload ApplyPayload, want string) {
		t.Helper()
		_, err := env.store.Apply(ApplyRequest{BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-bad-" + name, Payload: payload}, env.now.Add(time.Minute))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v, want %q", name, err, want)
		}
	}
	mustRefuse("typo-exclude", ApplyPayload{ApproveGreen: true, Exclude: []string{"H999"}, ConfirmedRefs: []string{g1, g2, g3}, UserReply: "x", ConfirmReply: "tak"}, "not in frozen batch")
	mustRefuse("yellow-in-red", ApplyPayload{ApproveRed: []string{y1}, ConfirmedRefs: []string{y1}, UserReply: "x", ConfirmReply: "tak"}, "not red")
	mustRefuse("yellow-in-confirmed", ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1, g2, g3, y1}, UserReply: "x", ConfirmReply: "tak"}, "yellow")
	mustRefuse("confirmed-mismatch", ApplyPayload{ApproveGreen: true, Exclude: []string{g2}, ApproveRed: []string{r1}, ConfirmedRefs: []string{g1, g3, r1, r2}, UserReply: "x", ConfirmReply: "tak"}, "does not match")
	mustRefuse("both-green-modes", ApplyPayload{ApproveGreen: true, ApproveGreenRefs: []string{g1}, ConfirmedRefs: []string{g1}, UserReply: "x", ConfirmReply: "tak"}, "cannot both be set")
	mustRefuse("non-green-exclude", ApplyPayload{ApproveGreen: true, Exclude: []string{r1}, ConfirmedRefs: []string{g1, g2, g3}, UserReply: "x", ConfirmReply: "tak"}, "not green")
	mustRefuse("green-in-red", ApplyPayload{ApproveRed: []string{g1}, ConfirmedRefs: []string{g1}, UserReply: "x", ConfirmReply: "tak"}, "not red")
	mustRefuse("exclude-no-green", ApplyPayload{ApproveGreen: false, Exclude: []string{g2}, ApproveGreenRefs: []string{g1}, ConfirmedRefs: []string{g1}, UserReply: "x", ConfirmReply: "tak"}, "exclude is only allowed")
	mustRefuse("empty-user-reply", ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1, g2, g3}, UserReply: "   ", ConfirmReply: "tak"}, "user_reply is required")
	mustRefuse("empty-confirm-reply", ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1, g2, g3}, UserReply: "x", ConfirmReply: ""}, "confirm_reply is required")
	if _, err := ParseApplyPayload([]byte(`{"confirmed_refs":["H1"],"user_reply":"ok","confirm_reply":"tak"}}`)); err == nil {
		t.Fatal("ParseApplyPayload accepted trailing brace")
	}

	app, err := env.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-grp-ok",
		Payload: ApplyPayload{ApproveGreen: true, Exclude: []string{g2, g3}, ApproveRed: []string{r1}, ConfirmedRefs: []string{g1, r1}, UserReply: "zielone poza g2/g3 + r1", ConfirmReply: "tak"},
	}, env.now.Add(2*time.Minute))
	if err != nil || app.Summary.Applied != 2 || app.Summary.RemainingUnrated != 4 {
		t.Fatalf("valid apply: %+v, %v", app, err)
	}

	// approve_green_refs individual mode + manager_relayed_answer apply & undo.
	_, seqRelay2 := env.addManagerRelayedAnswer("Relayed apply test?", "potwierdzam", env.now.Add(-15*time.Minute))
	refRelay2 := fmt.Sprintf("dev:%d", seqRelay2)
	prop2 := env.proposeGreen("req-grp-prop-2", g2, refRelay2)
	app2, err := env.store.Apply(ApplyRequest{
		BatchID: prop2.BatchID, BatchHash: prop2.BatchHash, By: testBot, RequestID: "req-grp-ok-2",
		Payload: ApplyPayload{ApproveGreenRefs: []string{g2, refRelay2}, ConfirmedRefs: []string{g2, refRelay2}, UserReply: "tylko 2", ConfirmReply: "tak"},
	}, env.now.Add(4*time.Minute))
	if err != nil || app2.Summary.Applied != 2 {
		t.Fatalf("approve_green_refs apply: %+v, %v", app2, err)
	}
	for _, r := range app2.Results {
		if r.Mode != ModeIndividual {
			t.Errorf("%s mode=%q, want individual", r.Ref, r.Mode)
		}
	}
	if undoRelay, err := env.store.Undo(prop2.BatchID, "undo relay", env.now.Add(5*time.Minute)); err != nil || undoRelay.UndoneCount != 2 {
		t.Fatalf("undo relay batch: %+v, %v", undoRelay, err)
	}
}

func TestApplyRefusesTamperedOrSubstitutedBatch(t *testing.T) {
	env := newTestEnv(t)
	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Tamper test?", env.now.Add(-time.Hour)))
	g2 := fmt.Sprintf("dev:%d", env.addBossDecision("Extra item?", env.now.Add(-30*time.Minute)))
	prop := env.proposeGreen("req-tamp-prop", g1)

	// 1. Wrong --batch-hash refused without leaking expected hash.
	if _, err := env.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		By: testBot, RequestID: "req-tamp-1",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "hash mismatch") || strings.Contains(err.Error(), prop.BatchHash) {
		t.Fatalf("wrong hash: got %v", err)
	}
	// 2. Foreign ref refused.
	if _, err := env.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-tamp-2",
		Payload: ApplyPayload{ApproveGreen: true, ApproveRed: []string{g2}, ConfirmedRefs: []string{g1, g2}, UserReply: "x", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "not in frozen batch") {
		t.Fatalf("foreign ref: got %v", err)
	}
	// 3. On-disk tampering of frozen log entry refused by Apply and Status.
	raw, err := os.ReadFile(env.store.logPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), `"proposed_verdict":"agree"`, `"proposed_verdict":"disagree"`, 1)
	if err := os.WriteFile(env.store.logPath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Apply(ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-tamp-3",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "integrity check") {
		t.Fatalf("tampered apply: got %v", err)
	}
	if _, err := env.store.Status(prop.BatchID, testBot, true, nil, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "integrity check") {
		t.Fatalf("tampered status: got %v", err)
	}
}

func TestApplyRefusesExpiredBatch_UndoStillWorks(t *testing.T) {
	env := newTestEnv(t)
	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Expiring item?", env.now.Add(-time.Hour)))
	g2 := fmt.Sprintf("dev:%d", env.addBossDecision("Applied then aged?", env.now.Add(-30*time.Minute)))
	g3 := fmt.Sprintf("dev:%d", env.addBossDecision("Boundary item?", env.now.Add(-20*time.Minute)))

	p1, err := env.store.Propose(ProposeRequest{Project: "dev", By: testBot, RequestID: "req-exp-1", Items: []ProposeItemInput{{Ref: g1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}}}, env.now)
	if err != nil {
		t.Fatal(err)
	}
	// Exact ExpiresAt boundary (now == ExpiresAt) is expired!
	if _, err := env.store.Apply(ApplyRequest{
		BatchID: p1.BatchID, BatchHash: p1.BatchHash, By: testBot, RequestID: "req-exp-exact",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(24*time.Hour)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("exact expiry boundary apply: got %v, want Refused expired", err)
	}
	if st1, err := env.store.Status(p1.BatchID, testBot, true, nil, env.now.Add(24*time.Hour+time.Second)); err != nil || st1.Status != StatusExpired {
		t.Fatalf("expired status: %+v, %v", st1, err)
	}
	// One second before ExpiresAt succeeds!
	p3, _ := env.store.Propose(ProposeRequest{Project: "dev", By: testBot, RequestID: "req-exp-3", Items: []ProposeItemInput{{Ref: g3, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}}}, env.now)
	if _, err := env.store.Apply(ApplyRequest{
		BatchID: p3.BatchID, BatchHash: p3.BatchHash, By: testBot, RequestID: "req-exp-3-ok",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g3}, UserReply: "ok", ConfirmReply: "tak"},
	}, env.now.Add(24*time.Hour-time.Second)); err != nil {
		t.Fatalf("1s before expiry failed: %v", err)
	}

	// Applied batch undone AFTER 48h MUST succeed.
	p2 := env.proposeGreen("req-exp-2", g2)
	env.applyGreen(p2, "req-exp-2-apply", g2)
	if undoOut, err := env.store.Undo(p2.BatchID, "late undo after 48h", env.now.Add(48*time.Hour)); err != nil || undoOut.UndoneCount != 1 || undoOut.Status != StatusUndone {
		t.Fatalf("late undo: %+v, %v", undoOut, err)
	}
}

func TestProposeAndApplyIdempotentRetry(t *testing.T) {
	env := newTestEnv(t)
	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Idem item 1?", env.now.Add(-time.Hour)))
	h1 := env.addNoCardHandoff("Idem handoff", env.now.Add(-30*time.Minute))

	propReq := ProposeRequest{Project: "dev", By: testBot, RequestID: "req-idem-prop", Items: []ProposeItemInput{
		{Ref: g1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		{Ref: h1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
	}}
	p1, err := env.store.Propose(propReq, env.now)
	if err != nil || p1.Again {
		t.Fatalf("first propose: %+v, %v", p1, err)
	}
	if p2, err := env.store.Propose(propReq, env.now.Add(10*time.Second)); err != nil || !p2.Again || p2.BatchID != p1.BatchID {
		t.Fatalf("retry propose: %+v, %v", p2, err)
	}
	badProp := propReq
	badProp.Items = propReq.Items[:1]
	if _, err := env.store.Propose(badProp, env.now.Add(20*time.Second)); !isRefusedCode(err, CodeRequestIDConflict) {
		t.Fatalf("conflicting propose: got %v", err)
	}

	applyReq := ApplyRequest{
		BatchID: p1.BatchID, BatchHash: p1.BatchHash, By: testBot, RequestID: "req-idem-apply",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1, h1}, UserReply: "zielone", ConfirmReply: "tak"},
	}
	if a1, err := env.store.Apply(applyReq, env.now.Add(time.Minute)); err != nil || a1.Again || a1.Summary.Applied != 2 {
		t.Fatalf("first apply: %+v, %v", a1, err)
	}
	if a2, err := env.store.Apply(applyReq, env.now.Add(2*time.Minute)); err != nil || !a2.Again || a2.Summary.Applied != 2 || a2.RemainingRefs == nil {
		t.Fatalf("retry apply: %+v, %v", a2, err)
	}
	badApply := applyReq
	badApply.Payload.UserReply = "changed reply"
	if _, err := env.store.Apply(badApply, env.now.Add(2*time.Minute)); !isRefusedCode(err, CodeRequestIDConflict) {
		t.Fatalf("conflicting apply: got %v", err)
	}
	// Verify zero duplicate rows on disk.
	events, _ := env.dev.ReadJournalReadOnly(env.now.Add(3 * time.Minute))
	ratingRows := 0
	for _, ev := range events {
		if ev.Type == "rating" {
			ratingRows++
		}
	}
	if ratingRows != 1 {
		t.Fatalf("journal rating rows = %d, want 1", ratingRows)
	}
	if hsList, _, err := env.hs.RecentNoCardPage(0); err != nil || len(hsList) != 1 || len(hsList[0].Ratings) != 1 {
		t.Fatalf("handoff Ratings = %+v, %v", hsList, err)
	}
	newApply := applyReq
	newApply.RequestID = "req-idem-apply-2"
	if _, err := env.store.Apply(newApply, env.now.Add(3*time.Minute)); !errors.As(err, new(Refused)) {
		t.Fatalf("re-apply with new request_id: got %v", err)
	}
}

func TestApplyCrashMidBatchResumeNoDuplicates(t *testing.T) {
	env := newTestEnv(t)
	r1 := fmt.Sprintf("dev:%d", env.addBossDecision("Crash item 1?", env.now.Add(-4*time.Hour)))
	r2 := fmt.Sprintf("dev:%d", env.addBossDecision("Crash item 2?", env.now.Add(-3*time.Hour)))
	r3 := env.addNoCardHandoff("Crash handoff 3", env.now.Add(-2*time.Hour))
	r4 := env.addNoCardHandoff("Crash handoff 4", env.now.Add(-1*time.Hour))
	prop := env.proposeGreen("req-crash-prop", r1, r2, r3, r4)

	written := 0
	crashStore := env.store
	crashStore.OnBeforeWriteItem = func(string) error {
		if written >= 2 {
			return errors.New("simulated I/O failure mid-batch")
		}
		written++
		return nil
	}
	applyReq := ApplyRequest{
		BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-crash-apply",
		Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{r1, r2, r3, r4}, UserReply: "zielone", ConfirmReply: "tak"},
	}
	var unc UncertainApply
	if _, err := crashStore.Apply(applyReq, env.now.Add(time.Minute)); !errors.As(err, &unc) || unc.Output.Status != StatusApplying || unc.Output.Summary.Applied != 2 || unc.Output.Summary.Unknown != 2 {
		t.Fatalf("mid-batch fault: err=%v out=%+v", err, unc.Output)
	}
	stMid, err := env.store.Status(prop.BatchID, testBot, true, nil, env.now.Add(2*time.Minute))
	if err != nil || stMid.Status != StatusApplying {
		t.Fatalf("mid-batch status: %+v, %v", stMid, err)
	}
	inHist := 0
	for _, it := range stMid.Items {
		if it.InHistory {
			inHist++
		}
	}
	if inHist != 2 {
		t.Fatalf("inHistory=%d, want 2", inHist)
	}
	// Retry apply with SAME request-id past 24h TTL -> finishes remaining 2 with ZERO duplicates.
	resumed, err := env.store.Apply(applyReq, env.now.Add(25*time.Hour))
	if err != nil || resumed.Status != StatusApplied || resumed.Summary.Applied != 4 || resumed.Summary.Unknown != 0 {
		t.Fatalf("resumed: %+v, %v", resumed, err)
	}
	already := 0
	for _, r := range resumed.Results {
		if r.AlreadyPresent {
			already++
		}
	}
	if already != 2 {
		t.Fatalf("alreadyPresent=%d, want 2", already)
	}
}

func TestConcurrentPersonalRatingWinsBothOrders(t *testing.T) {
	env := newTestEnv(t)
	seqBefore := env.addBossDecision("Rated before apply?", env.now.Add(-3*time.Hour))
	seqAfter := env.addBossDecision("Rated after apply?", env.now.Add(-2*time.Hour))
	seqRace := env.addBossDecision("Concurrent race item?", env.now.Add(-90*time.Minute))
	hAfter := env.addNoCardHandoff("Handoff upgraded after", env.now.Add(-60*time.Minute))
	hRace := env.addNoCardHandoff("Handoff concurrent race", env.now.Add(-50*time.Minute))
	refBefore, refAfter, refRace := fmt.Sprintf("dev:%d", seqBefore), fmt.Sprintf("dev:%d", seqAfter), fmt.Sprintf("dev:%d", seqRace)

	prop := env.proposeGreen("req-conc-prop", refBefore, refAfter, refRace, hAfter, hRace)
	if _, err := env.dev.Rate(seqBefore, "disagree", "changed my mind", "", "cli", nil, env.now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var applyOut ApplyOutput
	var applyErr, rateErr, hRateErr error
	wg.Add(3)
	go func() {
		defer wg.Done()
		applyOut, applyErr = env.store.Apply(ApplyRequest{
			BatchID: prop.BatchID, BatchHash: prop.BatchHash, By: testBot, RequestID: "req-conc-apply",
			Payload: ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{refBefore, refAfter, refRace, hAfter, hRace}, UserReply: "zielone", ConfirmReply: "tak"},
		}, env.now.Add(time.Minute))
	}()
	go func() {
		defer wg.Done()
		_, rateErr = env.dev.Rate(seqRace, "disagree", "personal race winner", "", "cli", nil, env.now.Add(time.Minute+time.Second))
	}()
	go func() {
		defer wg.Done()
		_, hRateErr = env.hs.RateNoCard(hRace, inbox.RatingDisagree, "handoff race winner", "user", "cli", "", env.now.Add(time.Minute+time.Second))
	}()
	wg.Wait()
	if applyErr != nil || rateErr != nil || hRateErr != nil || applyOut.Summary.SkippedPersonalRating < 1 {
		t.Fatalf("race: apply=%v rate=%v hRate=%v summary=%+v", applyErr, rateErr, hRateErr, applyOut.Summary)
	}

	if _, err := env.dev.Rate(seqAfter, "agree", "", "", "web", &openbot.Device{ID: "d1", Label: "Phone"}, env.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.hs.RateNoCard(hAfter, inbox.RatingAgree, "", "user", "page", "Phone", env.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	recs, _ := env.dev.ReadDecisions(todo.DecisionReadOptions{}, env.now.Add(3*time.Minute))
	for _, r := range recs {
		if !r.Rating.IsPersonal() || (r.Seq == seqRace && r.Rating.Verdict != "disagree") {
			t.Errorf("decision %d personal rating did not win: %+v", r.Seq, r.Rating)
		}
	}
	hsList, _, err := env.hs.RecentNoCardPage(0)
	if err != nil || len(hsList) != 2 {
		t.Fatalf("handoffs: %+v, %v", hsList, err)
	}
	for _, h := range hsList {
		if !h.Rating.IsPersonal() || (h.ID == hRace && h.Rating.Verdict != inbox.RatingDisagree) {
			t.Errorf("handoff %s personal rating did not win: %+v", h.ID, h.Rating)
		}
	}
}

func TestUndoBatchPreservesHistoryAndPersonalRatings(t *testing.T) {
	env := newTestEnv(t)
	seq1 := env.addBossDecision("Undo journal 1?", env.now.Add(-2*time.Hour))
	seq2 := env.addBossDecision("Undo journal 2 (upgraded)?", env.now.Add(-90*time.Minute))
	h1 := env.addNoCardHandoff("Undo handoff 1", env.now.Add(-60*time.Minute))
	ref1, ref2 := fmt.Sprintf("dev:%d", seq1), fmt.Sprintf("dev:%d", seq2)

	prop := env.proposeGreen("req-undo-prop", ref1, ref2, h1)
	env.applyGreen(prop, "req-undo-apply", ref1, ref2, h1)
	if _, err := env.dev.Rate(seq2, "agree", "", "", "cli", nil, env.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if out, err := env.store.Undo(prop.BatchID, "review manually", env.now.Add(3*time.Minute)); err != nil || out.UndoneCount != 2 || out.KeptPersonalCount != 1 {
		t.Fatalf("Undo: %+v, %v", out, err)
	}
	if out2, err := env.store.Undo(prop.BatchID, "repeat", env.now.Add(4*time.Minute)); err != nil || out2.UndoneCount != 0 || out2.KeptPersonalCount != 1 || out2.AlreadyUndoneCount != 2 {
		t.Fatalf("repeat undo: %+v, %v", out2, err)
	}
	if pend, err := env.store.Pending("dev", env.now.Add(5*time.Minute)); err != nil || pend.Counts.Total != 2 {
		t.Fatalf("pending after undo: %+v, %v", pend.Counts, err)
	}
}

func TestPendingAndProposeSkipSecrets(t *testing.T) {
	env := newTestEnv(t)
	seqClean := env.addBossDecision("Clean CLI flag?", env.now.Add(-3*time.Hour))
	seqSK := env.addBossDecision("Use key sk-live-secret1234567890abcdef?", env.now.Add(-2*time.Hour))
	seqPwd := env.addBossDecision("Keep hasło: SuperSecret99 in note?", env.now.Add(-90*time.Minute))
	hATATT := env.addHandoff("boss-dev", inbox.TypedGo, "Sync docs", "Use token ATATT3xFfGF0123456789abcdefXYZ in script", "rób", env.now.Add(-60*time.Minute))
	hURLTok := env.addHandoff("boss-dev", inbox.Command, "Fetch link", "See https://example.test/hook?token=abc123SecretValue999", "sprawdź", env.now.Add(-30*time.Minute))

	pend, err := env.store.Pending("dev", env.now)
	if err != nil || pend.Counts.Total != 1 || pend.Counts.SkippedSecrets != 4 {
		t.Fatalf("Pending secrets: %+v, %v", pend.Counts, err)
	}
	rawJSON, _ := json.Marshal(pend)
	for _, secret := range []string{"sk-live-secret1234567890abcdef", "SuperSecret99", "ATATT3xFfGF0123456789abcdefXYZ", "abc123SecretValue999"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("secret %q leaked into pending JSON", secret)
		}
	}
	for _, ref := range []string{fmt.Sprintf("dev:%d", seqSK), fmt.Sprintf("dev:%d", seqPwd), hATATT, hURLTok} {
		if _, err := env.store.Propose(ProposeRequest{
			Project: "dev", By: testBot, RequestID: "req-sec-" + strings.ReplaceAll(ref, ":", "-"),
			Items: []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
		}, env.now); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "secret filter") {
			t.Fatalf("propose secret ref %s: got %v", ref, err)
		}
	}
	env.proposeGreen("req-sec-clean", fmt.Sprintf("dev:%d", seqClean))
}

func TestApplySkipsChangedItems(t *testing.T) {
	env := newTestEnv(t)
	ovItemID, err := env.dev.WithJournalActor("boss:boss-dev", "cli").Decide(todo.Item{
		Text: "Overruled item?", Options: []string{"Alpha (Recommended)", "Beta"}, Type: "local_check",
	}, env.reason("initial"), env.now.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	refOverruled := fmt.Sprintf("dev:%d", env.findSeq("Overruled item?", env.now.Add(-time.Hour)))
	relayItemID, relaySeq := env.addManagerRelayedAnswer("Taken back ask?", "tak", env.now.Add(-90*time.Minute))
	refTakenBack := fmt.Sprintf("dev:%d", relaySeq)
	hStopped := env.addNoCardHandoff("Stopped handoff", env.now.Add(-60*time.Minute))
	refClean := fmt.Sprintf("dev:%d", env.addBossDecision("Clean survivor?", env.now.Add(-30*time.Minute)))

	prop := env.proposeGreen("req-chg-prop", refOverruled, refTakenBack, hStopped, refClean)
	if _, _, err := env.dev.Overrule(ovItemID, "Overruled item?", "Beta", "cli", env.now.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.dev.Reopen(relayItemID, "Taken back ask?", env.now.Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := env.hs.MarkFalseStart(hStopped, "user", env.now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}

	app := env.applyGreen(prop, "req-chg-apply", refOverruled, refTakenBack, hStopped, refClean)
	if app.Summary.Applied != 1 || app.Summary.SkippedOverruled != 1 || app.Summary.SkippedChanged != 2 {
		t.Fatalf("summary=%+v", app.Summary)
	}
	statusByRef := map[string]string{}
	for _, r := range app.Results {
		statusByRef[r.Ref] = r.Status
	}
	if statusByRef[refOverruled] != todo.ChatRatingSkippedOverrule || statusByRef[refTakenBack] != todo.ChatRatingSkippedChanged ||
		statusByRef[hStopped] != inbox.HandoffChatSkippedChanged || statusByRef[refClean] != todo.ChatRatingApplied {
		t.Fatalf("unexpected statuses: %+v", statusByRef)
	}
}
