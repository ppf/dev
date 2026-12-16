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

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.CodexManagerEnv, "")
	t.Setenv(agent.VersionEnv, "")
	t.Setenv(agent.BotMarkerEnv, "")
	t.Setenv(agent.OpenBotMarkerEnv, "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	cfgDir := filepath.Join(tmp, "config", "dev")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	projectsToml := `bot_decision_rating_agents = ["Audytor Decyzji"]

[[project]]
name = "dev"
path = "` + filepath.Join(tmp, "dev-repo") + `"
bot = false
bot_decision_ratings = true

[[project]]
name = "vitay"
path = "` + filepath.Join(tmp, "vitay-repo") + `"
bot = false
`
	if err := os.WriteFile(filepath.Join(cfgDir, "projects.toml"), []byte(projectsToml), 0o600); err != nil {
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

	return &testEnv{
		t:      t,
		socket: sock,
		now:    time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC),
		store:  st,
		dev:    devStore,
		mgr:    mgrStore,
		hs:     hs,
	}
}

func (e *testEnv) reason(why string) todo.DecisionReason {
	return todo.DecisionReason{
		Knew:   "context known from repo",
		Why:    why,
		Basis:  "project dev convention",
		Unless: "unless user asks otherwise",
	}
}

func (e *testEnv) addBossDecision(q string, at time.Time) uint64 {
	e.t.Helper()
	own := e.dev.WithJournalActor("boss:boss-dev", "cli")
	if _, err := own.Decide(todo.Item{
		Text:    q,
		Options: []string{"--format (Recommended)", "--fmt"},
		Type:    "local_check",
	}, e.reason("matches CLI convention"), at); err != nil {
		e.t.Fatalf("Decide(%q): %v", q, err)
	}
	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{}, at.Add(time.Second))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.Question == q {
			return r.Seq
		}
	}
	e.t.Fatalf("boss decision %q not found", q)
	return 0
}

func (e *testEnv) addManagerDecision(q string, at time.Time) uint64 {
	e.t.Helper()
	own := e.dev.WithJournalActor("boss:boss-dev", "cli")
	id, err := own.Add(todo.Item{
		Text:    q,
		Options: []string{"Close dup (Recommended)", "Keep open"},
		Type:    "local_check",
		Obvious: "obvious duplicate",
	}, at)
	if err != nil {
		e.t.Fatalf("Add(%q): %v", q, err)
	}
	mgr := e.dev.WithJournalActor(sidebar.Manager, "cli")
	if _, err := mgr.Settle(id, q, "Close dup", e.reason("duplicate already merged"), func(todo.Item) bool { return false }, at.Add(time.Second)); err != nil {
		e.t.Fatalf("Settle(%q): %v", q, err)
	}
	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{}, at.Add(2*time.Second))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.Question == q {
			return r.Seq
		}
	}
	e.t.Fatalf("manager decision %q not found", q)
	return 0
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
	sha := rules.SHA256Hex([]byte(content))
	if _, err := rs.Approve("dev", 1, sha, "test-cli"); err != nil {
		e.t.Fatal(err)
	}

	own := e.dev.WithJournalActor("boss:boss-dev", "cli").WithRulesStore(rs)
	mgr := e.dev.WithJournalActor(sidebar.Manager, "cli").WithRulesStore(rs)
	id, err := own.Add(todo.Item{
		Text:    q,
		Options: []string{"Save draft (Recommended)", "Ask user"},
		Type:    "draft",
	}, at)
	if err != nil {
		e.t.Fatalf("Add draft: %v", err)
	}
	if _, err := mgr.SettleWithRule(id, q, "Save draft", e.reason("fits draft rule"), 1, func(todo.Item) bool { return false }, at.Add(time.Second)); err != nil {
		e.t.Fatalf("SettleWithRule: %v", err)
	}
	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{}, at.Add(2*time.Second))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.Question == q {
			return r.Seq
		}
	}
	e.t.Fatalf("rule decision %q not found", q)
	return 0
}

func (e *testEnv) addManagerRelayedAnswer(q, quote string, at time.Time) (int, uint64) {
	e.t.Helper()
	own := e.dev.WithJournalActor("boss:boss-dev", "cli")
	id, err := own.Add(todo.Item{
		Text:    q,
		Options: []string{"Ship it (Recommended)", "Wait"},
		Type:    "work_order",
	}, at)
	if err != nil {
		e.t.Fatal(err)
	}
	mgr := e.dev.WithJournalActor(sidebar.Manager, todo.ViaManager).WithReason("user confirmed: " + quote)
	if _, err := mgr.AnswerPick(id, q, "Ship it", "Ship it", todo.ViaManager, 0, at.Add(time.Second)); err != nil {
		e.t.Fatalf("AnswerPick: %v", err)
	}
	recs, err := e.dev.ReadDecisions(todo.DecisionReadOptions{}, at.Add(2*time.Second))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, r := range recs {
		if r.Question == q {
			return id, r.Seq
		}
	}
	e.t.Fatalf("relayed answer %q not found", q)
	return 0, 0
}

func (e *testEnv) addHandoff(boss, kind, line, brief, goWords string, at time.Time) string {
	e.t.Helper()
	h, err := e.hs.AddRecord(inbox.Handoff{
		Kind:     kind,
		Boss:     boss,
		At:       at.Unix(),
		Line:     line,
		Brief:    brief,
		Go:       goWords,
		Why:      "clear user instruction",
		Source:   "page",
		Delivery: "message",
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

	// Excluded noise: manager's own journal + vitay handoff MUST NOT appear in dev pending!
	mgrOwn := env.mgr.WithJournalActor(sidebar.Manager, "cli")
	if _, err := mgrOwn.Decide(todo.Item{
		Text:    "Client Vitay confidential decision?",
		Options: []string{"A (Recommended)", "B"},
		Type:    "local_check",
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

	refBoss := fmt.Sprintf("dev:%d", seqBoss)
	refMgr := fmt.Sprintf("dev:%d", seqMgr)
	refRule := fmt.Sprintf("dev:%d", seqRule)
	refRelay := fmt.Sprintf("dev:%d", seqRelay)

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-prop-1",
		Items: []ProposeItemInput{
			{Ref: refBoss, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Matches CLI flag convention."},
			{Ref: refMgr, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Clean duplicate close."},
			{Ref: refRule, Group: GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "Should have waited for user.", ProposedPick: "Ask user", Rationale: "Draft needed review."},
			{Ref: refRelay, Group: GroupYellow, Rationale: "Short quote, check context manually."},
			{Ref: hTyped, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Explicit go words."},
			{Ref: hCmd, Group: GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "Scope too broad for no-card.", Rationale: "Broader than command."},
		},
	}, env.now)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if prop.BatchID != "rb1" || prop.Counts.Green != 3 || prop.Counts.Yellow != 1 || prop.Counts.Red != 2 || !prop.Committed {
		t.Fatalf("unexpected propose output: %+v", prop)
	}

	app, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-apply-1",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ApproveRed:    []string{refRule, hCmd},
			ConfirmedRefs: []string{refBoss, refMgr, hTyped, refRule, hCmd},
			UserReply:     "zielone + czerwone " + refRule + " i " + hCmd,
			ConfirmReply:  "tak",
		},
	}, env.now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if app.Summary.Applied != 5 || app.Summary.RemainingUnrated != 1 || !slices.Equal(app.RemainingRefs, []string{refRelay}) {
		t.Fatalf("unexpected apply summary/remaining: %+v %v", app.Summary, app.RemainingRefs)
	}

	// Verify provenance on both journal and handoffs.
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
		if r.Rating == nil || !r.Rating.Unverified || r.Rating.SourceLabel != todo.ChatUnverifiedLabelPL || r.Rating.Via != todo.ViaOpenBotChat || r.Rating.BatchID != "rb1" {
			t.Errorf("journal rating %d missing chat provenance: %+v", r.Seq, r.Rating)
		}
		if r.Rating.ConfirmQuote != "tak" || !strings.Contains(r.Rating.UserQuote, "zielone") {
			t.Errorf("journal rating %d missing quotes: %+v", r.Seq, r.Rating)
		}
	}
	hsList, _, err := env.hs.RecentNoCardPage(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hsList {
		if h.Boss != "boss-dev" {
			continue
		}
		if h.Rating == nil || !h.Rating.Unverified || h.Rating.SourceLabel != inbox.ChatUnverifiedLabelPL || h.Rating.Via != inbox.RatingViaOpenBotChat || h.Rating.BatchID != "rb1" {
			t.Errorf("handoff %s missing chat provenance: %+v", h.ID, h.Rating)
		}
	}
}

func TestPendingIncludesBacklogOlderThan7Days(t *testing.T) {
	env := newTestEnv(t)

	seqOld := env.addBossDecision("Old decision from 15 days ago?", env.now.Add(-15*24*time.Hour))
	hOld := env.addHandoff("boss-dev", inbox.TypedGo, "Old handoff 30d ago", "Old brief", "rób", env.now.Add(-30*24*time.Hour))
	seqNew := env.addBossDecision("Fresh decision today?", env.now.Add(-2*time.Hour))

	pend, err := env.store.Pending("dev", env.now)
	if err != nil {
		t.Fatal(err)
	}
	if pend.Counts.Total != 3 || pend.Counts.OlderThan7d != 2 {
		t.Fatalf("counts = %+v, want total=3 older_than_7d=2", pend.Counts)
	}
	byRef := map[string]PendingItem{}
	for _, it := range pend.Items {
		byRef[it.Ref] = it
	}
	refOld := fmt.Sprintf("dev:%d", seqOld)
	refNew := fmt.Sprintf("dev:%d", seqNew)
	if !byRef[refOld].OlderThan7d || !byRef[hOld].OlderThan7d || byRef[refNew].OlderThan7d {
		t.Fatalf("older_than_7d flags wrong: old=%v hOld=%v new=%v", byRef[refOld].OlderThan7d, byRef[hOld].OlderThan7d, byRef[refNew].OlderThan7d)
	}

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-old-prop",
		Items: []ProposeItemInput{
			{Ref: refOld, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Still valid."},
			{Ref: hOld, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "Old handoff ok."},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}
	app, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-old-apply",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{refOld, hOld},
			UserReply:     "zielone",
			ConfirmReply:  "tak",
		},
	}, env.now.Add(time.Minute))
	if err != nil || app.Summary.Applied != 2 {
		t.Fatalf("apply backlog: %+v, %v", app, err)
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
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-grp-prop",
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

	mustRefuse := func(name string, payload ApplyPayload, wantErrSubstr string) {
		t.Helper()
		_, err := env.store.Apply(ApplyRequest{
			BatchID:   prop.BatchID,
			BatchHash: prop.BatchHash,
			By:        "Audytor Decyzji",
			RequestID: "req-bad-" + name,
			Payload:   payload,
		}, env.now.Add(time.Minute))
		if err == nil || !strings.Contains(err.Error(), wantErrSubstr) {
			t.Fatalf("%s: got err=%v, want substring %q", name, err, wantErrSubstr)
		}
	}

	// Typo in exclude (unknown ref) refused.
	mustRefuse("typo-exclude", ApplyPayload{
		ApproveGreen: true, Exclude: []string{"H999"}, ConfirmedRefs: []string{g1, g2, g3},
		UserReply: "zielone poza H999", ConfirmReply: "tak",
	}, "not in frozen batch")

	// Yellow item in approve_red or confirmed_refs refused.
	mustRefuse("yellow-in-red", ApplyPayload{
		ApproveRed: []string{y1}, ConfirmedRefs: []string{y1},
		UserReply: "żółte", ConfirmReply: "tak",
	}, "not red")
	mustRefuse("yellow-in-confirmed", ApplyPayload{
		ApproveGreen: true, ConfirmedRefs: []string{g1, g2, g3, y1},
		UserReply: "wszystko", ConfirmReply: "tak",
	}, "yellow")

	// Confirmed refs mismatch (missing g2 or adding unrequested r2) refused.
	mustRefuse("confirmed-mismatch", ApplyPayload{
		ApproveGreen: true, Exclude: []string{g2}, ApproveRed: []string{r1},
		ConfirmedRefs: []string{g1, g3, r1, r2},
		UserReply:     "zielone poza g2 + r1", ConfirmReply: "tak",
	}, "does not match")

	// Both approve_green and approve_green_refs -> invalid input.
	mustRefuse("both-green-modes", ApplyPayload{
		ApproveGreen: true, ApproveGreenRefs: []string{g1}, ConfirmedRefs: []string{g1},
		UserReply: "zielone", ConfirmReply: "tak",
	}, "cannot both be set")

	// Non-green in exclude, green in approve_red, exclude with approve_green=false, empty replies -> refused/invalid.
	mustRefuse("non-green-exclude", ApplyPayload{
		ApproveGreen: true, Exclude: []string{r1}, ConfirmedRefs: []string{g1, g2, g3},
		UserReply: "zielone poza r1", ConfirmReply: "tak",
	}, "not green")
	mustRefuse("green-in-red", ApplyPayload{
		ApproveRed: []string{g1}, ConfirmedRefs: []string{g1},
		UserReply: "czerwone g1", ConfirmReply: "tak",
	}, "not red")
	mustRefuse("exclude-without-approve-green", ApplyPayload{
		ApproveGreen: false, Exclude: []string{g2}, ApproveGreenRefs: []string{g1}, ConfirmedRefs: []string{g1},
		UserReply: "zielone g1", ConfirmReply: "tak",
	}, "exclude is only allowed")
	mustRefuse("empty-user-reply", ApplyPayload{
		ApproveGreen: true, ConfirmedRefs: []string{g1, g2, g3},
		UserReply: "   ", ConfirmReply: "tak",
	}, "user_reply is required")
	mustRefuse("empty-confirm-reply", ApplyPayload{
		ApproveGreen: true, ConfirmedRefs: []string{g1, g2, g3},
		UserReply: "zielone", ConfirmReply: "",
	}, "confirm_reply is required")
	if _, err := ParseApplyPayload([]byte(`{"confirmed_refs":["H1"],"user_reply":"ok","confirm_reply":"tak"}}`)); err == nil {
		t.Fatal("ParseApplyPayload accepted trailing closing brace")
	}

	// Valid apply: approve_green minus g2,g3 + explicit red r1.
	app, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-grp-ok",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			Exclude:       []string{g2, g3},
			ApproveRed:    []string{r1},
			ConfirmedRefs: []string{g1, r1},
			UserReply:     "zielone poza " + g2 + " i " + g3 + " / czerwone " + r1,
			ConfirmReply:  "tak",
		},
	}, env.now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("valid apply: %v", err)
	}
	if app.Summary.Applied != 2 || app.Summary.RemainingUnrated != 4 {
		t.Fatalf("summary = %+v, want applied=2 remaining=4", app.Summary)
	}
	modeByRef := map[string]string{}
	for _, r := range app.Results {
		modeByRef[r.Ref] = r.Mode
	}
	// Verify approve_green_refs individual mode on a fresh batch (including manager_relayed_answer apply + undo).
	_, seqRelay2 := env.addManagerRelayedAnswer("Relayed apply test?", "potwierdzam", env.now.Add(-15*time.Minute))
	refRelay2 := fmt.Sprintf("dev:%d", seqRelay2)
	prop2, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-grp-prop-2",
		Items: []ProposeItemInput{
			{Ref: g2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: refRelay2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "clear relay"},
		},
	}, env.now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	app2, err := env.store.Apply(ApplyRequest{
		BatchID:   prop2.BatchID,
		BatchHash: prop2.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-grp-ok-2",
		Payload: ApplyPayload{
			ApproveGreenRefs: []string{g2, refRelay2},
			ConfirmedRefs:    []string{g2, refRelay2},
			UserReply:        "tylko " + g2 + " i " + refRelay2,
			ConfirmReply:     "tak",
		},
	}, env.now.Add(4*time.Minute))
	if err != nil || app2.Summary.Applied != 2 {
		t.Fatalf("approve_green_refs apply: %+v, %v", app2, err)
	}
	for _, r := range app2.Results {
		if r.Mode != ModeIndividual {
			t.Errorf("approve_green_refs item %s mode = %q, want individual", r.Ref, r.Mode)
		}
	}
	undoRelay, err := env.store.Undo(prop2.BatchID, "undo relay", env.now.Add(5*time.Minute))
	if err != nil || undoRelay.UndoneCount != 2 {
		t.Fatalf("undo relay batch: %+v, %v", undoRelay, err)
	}
}

func TestApplyRefusesTamperedOrSubstitutedBatch(t *testing.T) {
	env := newTestEnv(t)

	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Tamper test?", env.now.Add(-time.Hour)))
	g2 := fmt.Sprintf("dev:%d", env.addBossDecision("Extra item?", env.now.Add(-30*time.Minute)))

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-tamp-prop",
		Items: []ProposeItemInput{
			{Ref: g1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Wrong --batch-hash refused and MUST NOT leak expected batch_hash in error text.
	if _, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		By:        "Audytor Decyzji",
		RequestID: "req-tamp-1",
		Payload:   ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "hash mismatch") || strings.Contains(err.Error(), prop.BatchHash) {
		t.Fatalf("wrong hash: got %v, want Refused hash mismatch without leaking expected hash", err)
	}

	// 2. Adding a ref not in frozen batch refused.
	if _, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-tamp-2",
		Payload:   ApplyPayload{ApproveGreen: true, ApproveRed: []string{g2}, ConfirmedRefs: []string{g1, g2}, UserReply: "x", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "not in frozen batch") {
		t.Fatalf("foreign ref: got %v, want Refused", err)
	}

	// 3. On-disk tampering of frozen JSON item refused by both Apply and Status.
	raw, err := os.ReadFile(env.store.path)
	if err != nil {
		t.Fatal(err)
	}
	var bf batchFile
	if err := json.Unmarshal(raw, &bf); err != nil {
		t.Fatal(err)
	}
	bf.Batches[0].Items[0].ProposedVerdict = "disagree"
	tampered, _ := json.Marshal(bf)
	if err := os.WriteFile(env.store.path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-tamp-3",
		Payload:   ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "integrity check") {
		t.Fatalf("tampered apply: got %v, want Refused integrity check", err)
	}
	if _, err := env.store.Status(prop.BatchID, "Audytor Decyzji", true, nil, env.now.Add(time.Minute)); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "integrity check") {
		t.Fatalf("tampered status: got %v, want Refused integrity check", err)
	}
}

func TestApplyRefusesExpiredBatch_UndoStillWorks(t *testing.T) {
	env := newTestEnv(t)

	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Expiring item?", env.now.Add(-time.Hour)))
	g2 := fmt.Sprintf("dev:%d", env.addBossDecision("Applied then aged?", env.now.Add(-30*time.Minute)))

	// Batch 1: expires without being applied.
	p1, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-exp-1",
		Items:     []ProposeItemInput{{Ref: g1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}
	after24h := env.now.Add(24*time.Hour + time.Second)
	if _, err := env.store.Apply(ApplyRequest{
		BatchID:   p1.BatchID,
		BatchHash: p1.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-exp-apply",
		Payload:   ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, after24h); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired apply: got %v, want Refused expired", err)
	}
	st1, err := env.store.Status(p1.BatchID, "Audytor Decyzji", true, nil, after24h)
	if err != nil || st1.Status != StatusExpired {
		t.Fatalf("expired status: %+v, %v", st1, err)
	}

	// Batch 2: applied within 24h, then undone AFTER 48h -> MUST succeed!
	p2, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-exp-2",
		Items:     []ProposeItemInput{{Ref: g2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Apply(ApplyRequest{
		BatchID:   p2.BatchID,
		BatchHash: p2.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-exp-2-apply",
		Payload:   ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{g2}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	undoOut, err := env.store.Undo(p2.BatchID, "late undo after 48h", env.now.Add(48*time.Hour))
	if err != nil || undoOut.UndoneCount != 1 || undoOut.Status != StatusUndone {
		t.Fatalf("late undo failed: %+v, %v", undoOut, err)
	}
}

func TestProposeAndApplyIdempotentRetry(t *testing.T) {
	env := newTestEnv(t)

	g1 := fmt.Sprintf("dev:%d", env.addBossDecision("Idem item 1?", env.now.Add(-time.Hour)))
	h1 := env.addHandoff("boss-dev", inbox.TypedGo, "Idem handoff", "Brief", "go", env.now.Add(-30*time.Minute))

	propReq := ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-idem-prop",
		Items: []ProposeItemInput{
			{Ref: g1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: h1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		},
	}
	p1, err := env.store.Propose(propReq, env.now)
	if err != nil || p1.Again {
		t.Fatalf("first propose: %+v, %v", p1, err)
	}
	p2, err := env.store.Propose(propReq, env.now.Add(10*time.Second))
	if err != nil || !p2.Again || p2.BatchID != p1.BatchID || p2.BatchHash != p1.BatchHash {
		t.Fatalf("retry propose: %+v, %v", p2, err)
	}
	// Same request-id with different payload -> request_id_conflict.
	badProp := propReq
	badProp.Items = propReq.Items[:1]
	var refErr Refused
	if _, err := env.store.Propose(badProp, env.now.Add(20*time.Second)); !errors.As(err, &refErr) || refErr.Code != CodeRequestIDConflict {
		t.Fatalf("conflicting propose: got %v, want Refused(request_id_conflict)", err)
	}

	applyReq := ApplyRequest{
		BatchID:   p1.BatchID,
		BatchHash: p1.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-idem-apply",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{g1, h1},
			UserReply:     "zielone",
			ConfirmReply:  "tak",
		},
	}
	a1, err := env.store.Apply(applyReq, env.now.Add(time.Minute))
	if err != nil || a1.Again || a1.Summary.Applied != 2 {
		t.Fatalf("first apply: %+v, %v", a1, err)
	}
	a2, err := env.store.Apply(applyReq, env.now.Add(2*time.Minute))
	if err != nil || !a2.Again || a2.Summary.Applied != 2 || a2.RemainingRefs == nil {
		t.Fatalf("retry apply: %+v, %v", a2, err)
	}
	// Same apply request_id with altered payload -> request_id_conflict.
	badApply := applyReq
	badApply.Payload.UserReply = "changed reply"
	if _, err := env.store.Apply(badApply, env.now.Add(2*time.Minute)); !errors.As(err, &refErr) || refErr.Code != CodeRequestIDConflict {
		t.Fatalf("conflicting apply: got %v, want Refused(request_id_conflict)", err)
	}
	// Verify zero duplicate rows on disk.
	events, err := env.dev.ReadJournalReadOnly(env.now.Add(3 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	ratingRows := 0
	for _, ev := range events {
		if ev.Type == "rating" {
			ratingRows++
		}
	}
	if ratingRows != 1 {
		t.Fatalf("journal rating rows = %d, want 1 (no duplicates)", ratingRows)
	}
	hsList, _, err := env.hs.RecentNoCardPage(0)
	if err != nil || len(hsList) != 1 || len(hsList[0].Ratings) != 1 {
		t.Fatalf("handoff Ratings len = %+v, want 1", hsList)
	}

	// Second apply with a NEW request_id on an already-applied batch -> refused.
	newApply := applyReq
	newApply.RequestID = "req-idem-apply-2"
	if _, err := env.store.Apply(newApply, env.now.Add(3*time.Minute)); !errors.As(err, new(Refused)) {
		t.Fatalf("re-apply with new request_id: got %v, want Refused", err)
	}
}

func TestApplyCrashMidBatchResumeNoDuplicates(t *testing.T) {
	env := newTestEnv(t)

	r1 := fmt.Sprintf("dev:%d", env.addBossDecision("Crash item 1?", env.now.Add(-4*time.Hour)))
	r2 := fmt.Sprintf("dev:%d", env.addBossDecision("Crash item 2?", env.now.Add(-3*time.Hour)))
	r3 := env.addHandoff("boss-dev", inbox.TypedGo, "Crash handoff 3", "Brief 3", "go", env.now.Add(-2*time.Hour))
	r4 := env.addHandoff("boss-dev", inbox.TypedGo, "Crash handoff 4", "Brief 4", "go", env.now.Add(-1*time.Hour))

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-crash-prop",
		Items: []ProposeItemInput{
			{Ref: r1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: r2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: r3, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: r4, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}

	// Inject failure after 2 items have been written.
	written := 0
	crashStore := env.store
	crashStore.OnBeforeWriteItem = func(ref string) error {
		if written >= 2 {
			return errors.New("simulated I/O failure mid-batch")
		}
		written++
		return nil
	}

	applyReq := ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-crash-apply",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{r1, r2, r3, r4},
			UserReply:     "zielone",
			ConfirmReply:  "tak",
		},
	}
	var unc UncertainApply
	if _, err := crashStore.Apply(applyReq, env.now.Add(time.Minute)); !errors.As(err, &unc) {
		t.Fatalf("expected UncertainApply on mid-batch fault, got %v", err)
	}
	if unc.Output.Status != StatusApplying || unc.Output.Summary.Applied != 2 || unc.Output.Summary.Unknown != 2 {
		t.Fatalf("mid-batch output = %+v, want applying with 2 applied / 2 unknown", unc.Output)
	}

	// Status reflects live disk truth (2 in history, 2 not yet in history).
	stMid, err := env.store.Status(prop.BatchID, "Audytor Decyzji", true, nil, env.now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	inHist := 0
	for _, it := range stMid.Items {
		if it.InHistory {
			inHist++
		}
	}
	if stMid.Status != StatusApplying || inHist != 2 {
		t.Fatalf("mid-batch status: status=%s inHistory=%d, want applying/2", stMid.Status, inHist)
	}

	// Retry apply with the SAME request-id (even past 24h TTL!) -> finishes remaining 2 with ZERO duplicates!
	resumed, err := env.store.Apply(applyReq, env.now.Add(25*time.Hour))
	if err != nil {
		t.Fatalf("resume apply: %v", err)
	}
	if resumed.Status != StatusApplied || resumed.Summary.Applied != 4 || resumed.Summary.Unknown != 0 {
		t.Fatalf("resumed output = %+v, want applied 4/0", resumed)
	}
	alreadyPresentCount := 0
	for _, r := range resumed.Results {
		if r.AlreadyPresent {
			alreadyPresentCount++
		}
	}
	if alreadyPresentCount != 2 {
		t.Fatalf("alreadyPresentCount = %d, want 2", alreadyPresentCount)
	}

	// Verify exact 1 rating row per item on disk.
	events, err := env.dev.ReadJournalReadOnly(env.now.Add(26 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ratingCount := 0
	for _, ev := range events {
		if ev.Type == "rating" {
			ratingCount++
		}
	}
	if ratingCount != 2 {
		t.Fatalf("journal rating rows = %d, want 2", ratingCount)
	}
	hsList, _, err := env.hs.RecentNoCardPage(0)
	if err != nil || len(hsList) != 2 {
		t.Fatalf("handoffs = %+v, err=%v", hsList, err)
	}
	for _, h := range hsList {
		if len(h.Ratings) != 1 {
			t.Fatalf("handoff %s has %d ratings, want 1", h.ID, len(h.Ratings))
		}
	}
}

func TestConcurrentPersonalRatingWinsBothOrders(t *testing.T) {
	env := newTestEnv(t)

	seqBefore := env.addBossDecision("Rated before apply?", env.now.Add(-3*time.Hour))
	seqAfter := env.addBossDecision("Rated after apply?", env.now.Add(-2*time.Hour))
	seqRace := env.addBossDecision("Concurrent race item?", env.now.Add(-90*time.Minute))
	hAfter := env.addHandoff("boss-dev", inbox.TypedGo, "Handoff upgraded after", "Brief", "go", env.now.Add(-60*time.Minute))

	refBefore := fmt.Sprintf("dev:%d", seqBefore)
	refAfter := fmt.Sprintf("dev:%d", seqAfter)
	refRace := fmt.Sprintf("dev:%d", seqRace)

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-conc-prop",
		Items: []ProposeItemInput{
			{Ref: refBefore, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: refAfter, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: refRace, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: hAfter, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}

	// (a) Personal rating arrives BEFORE apply on seqBefore.
	if _, err := env.dev.Rate(seqBefore, "disagree", "changed my mind", "", "cli", nil, env.now.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}

	// (b) Concurrent personal rating on seqRace races with Apply.
	var wg sync.WaitGroup
	var applyOut ApplyOutput
	var applyErr, rateErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		applyOut, applyErr = env.store.Apply(ApplyRequest{
			BatchID:   prop.BatchID,
			BatchHash: prop.BatchHash,
			By:        "Audytor Decyzji",
			RequestID: "req-conc-apply",
			Payload: ApplyPayload{
				ApproveGreen:  true,
				ConfirmedRefs: []string{refBefore, refAfter, refRace, hAfter},
				UserReply:     "zielone",
				ConfirmReply:  "tak",
			},
		}, env.now.Add(time.Minute))
	}()
	go func() {
		defer wg.Done()
		_, rateErr = env.dev.Rate(seqRace, "disagree", "personal race winner", "", "cli", nil, env.now.Add(time.Minute+time.Second))
	}()
	wg.Wait()
	if applyErr != nil || rateErr != nil {
		t.Fatalf("race errors: apply=%v rate=%v", applyErr, rateErr)
	}
	if applyOut.Summary.SkippedPersonalRating < 1 {
		t.Fatalf("expected seqBefore skipped_personal_rating, got %+v", applyOut.Summary)
	}

	// (c) Personal SAME-VERDICT rating arrives AFTER apply on both journal (seqAfter) and handoff (hAfter).
	if _, err := env.dev.Rate(seqAfter, "agree", "", "", "web", &openbot.Device{ID: "d1", Label: "Phone"}, env.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.hs.RateNoCard(hAfter, inbox.RatingAgree, "", "user", "page", "Phone", env.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Verify personal rating wins on ALL 4 items regardless of race order!
	recs, err := env.dev.ReadDecisions(todo.DecisionReadOptions{}, env.now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if !r.Rating.IsPersonal() {
			t.Errorf("decision %d did not keep personal rating: %+v", r.Seq, r.Rating)
		}
		if r.Seq == seqRace && r.Rating.Verdict != "disagree" {
			t.Errorf("seqRace personal disagree did not win: %+v", r.Rating)
		}
	}
	hsList, _, err := env.hs.RecentNoCardPage(0)
	if err != nil || len(hsList) != 1 || !hsList[0].Rating.IsPersonal() || len(hsList[0].Ratings) != 2 {
		t.Fatalf("handoff personal upgrade failed: %+v, err=%v", hsList, err)
	}
}

func TestUndoBatchPreservesHistoryAndPersonalRatings(t *testing.T) {
	env := newTestEnv(t)

	seq1 := env.addBossDecision("Undo journal 1?", env.now.Add(-2*time.Hour))
	seq2 := env.addBossDecision("Undo journal 2 (upgraded)?", env.now.Add(-90*time.Minute))
	h1 := env.addHandoff("boss-dev", inbox.TypedGo, "Undo handoff 1", "Brief", "go", env.now.Add(-60*time.Minute))

	ref1 := fmt.Sprintf("dev:%d", seq1)
	ref2 := fmt.Sprintf("dev:%d", seq2)

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-undo-prop",
		Items: []ProposeItemInput{
			{Ref: ref1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: ref2, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: h1, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-undo-apply",
		Payload:   ApplyPayload{ApproveGreen: true, ConfirmedRefs: []string{ref1, ref2, h1}, UserReply: "zielone", ConfirmReply: "tak"},
	}, env.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// User personally confirms ref2 before undo.
	if _, err := env.dev.Rate(seq2, "agree", "", "", "cli", nil, env.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	out, err := env.store.Undo(prop.BatchID, "review manually", env.now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("Undo: %v", err)
	}
	if out.UndoneCount != 2 || out.KeptPersonalCount != 1 || out.AlreadyUndoneCount != 0 {
		t.Fatalf("undo counts = %+v, want 2/1/0", out)
	}

	// Repeat undo -> idempotent.
	out2, err := env.store.Undo(prop.BatchID, "repeat", env.now.Add(4*time.Minute))
	if err != nil || out2.UndoneCount != 0 || out2.KeptPersonalCount != 1 || out2.AlreadyUndoneCount != 2 {
		t.Fatalf("repeat undo = %+v, %v", out2, err)
	}

	// ref1 and h1 are back in pending; ref2 stays personally rated.
	pend, err := env.store.Pending("dev", env.now.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if pend.Counts.Total != 2 {
		t.Fatalf("pending after undo = %+v, want 2", pend.Counts)
	}
}

func TestPendingAndProposeSkipSecrets(t *testing.T) {
	env := newTestEnv(t)

	// 1. Clean item.
	seqClean := env.addBossDecision("Clean CLI flag?", env.now.Add(-3*time.Hour))
	// 2. Journal item with internal/secrets pattern (sk-... API key).
	seqSK := env.addBossDecision("Use key sk-live-secret1234567890abcdef?", env.now.Add(-2*time.Hour))
	// 3. Journal item with Polish password pattern (hasło: ...).
	seqPwd := env.addBossDecision("Keep hasło: SuperSecret99 in note?", env.now.Add(-90*time.Minute))
	// 4. Handoff with openbot_redact pattern (Atlassian ATATT token in Brief).
	hATATT := env.addHandoff("boss-dev", inbox.TypedGo, "Sync docs", "Use token ATATT3xFfGF0123456789abcdefXYZ in script", "rób", env.now.Add(-60*time.Minute))
	// 5. Handoff with URL query token (?token=...) in Brief.
	hURLTok := env.addHandoff("boss-dev", inbox.Command, "Fetch link", "See https://example.test/hook?token=abc123SecretValue999", "sprawdź", env.now.Add(-30*time.Minute))

	pend, err := env.store.Pending("dev", env.now)
	if err != nil {
		t.Fatal(err)
	}
	if pend.Counts.Total != 1 || pend.Counts.SkippedSecrets != 4 {
		t.Fatalf("counts = %+v, want total=1 skipped_secrets=4", pend.Counts)
	}
	rawJSON, _ := json.Marshal(pend)
	body := string(rawJSON)
	for _, secret := range []string{"sk-live-secret1234567890abcdef", "SuperSecret99", "ATATT3xFfGF0123456789abcdefXYZ", "abc123SecretValue999"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %q leaked into pending JSON: %s", secret, body)
		}
	}

	// Propose MUST refuse any secret-flagged ref without echoing its text.
	for _, ref := range []string{fmt.Sprintf("dev:%d", seqSK), fmt.Sprintf("dev:%d", seqPwd), hATATT, hURLTok} {
		_, err := env.store.Propose(ProposeRequest{
			Project:   "dev",
			By:        "Audytor Decyzji",
			RequestID: "req-sec-" + strings.ReplaceAll(ref, ":", "-"),
			Items:     []ProposeItemInput{{Ref: ref, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"}},
		}, env.now)
		if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "secret filter") {
			t.Fatalf("propose secret ref %s: got %v, want Refused(secret filter)", ref, err)
		}
	}

	// Clean ref proposes fine.
	if _, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-sec-clean",
		Items:     []ProposeItemInput{{Ref: fmt.Sprintf("dev:%d", seqClean), Group: GroupGreen, ProposedVerdict: "agree", Rationale: "clean"}},
	}, env.now); err != nil {
		t.Fatalf("propose clean ref: %v", err)
	}
}

func TestApplySkipsChangedItems(t *testing.T) {
	env := newTestEnv(t)

	// 1. Decision that gets overruled between propose and apply.
	own := env.dev.WithJournalActor("boss:boss-dev", "cli")
	ovItemID, err := own.Decide(todo.Item{
		Text:    "Overruled item?",
		Options: []string{"Alpha (Recommended)", "Beta"},
		Type:    "local_check",
	}, env.reason("initial"), env.now.Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	recs, err := env.dev.ReadDecisions(todo.DecisionReadOptions{}, env.now.Add(-time.Hour))
	if err != nil || len(recs) != 1 {
		t.Fatal(err)
	}
	refOverruled := fmt.Sprintf("dev:%d", recs[0].Seq)

	// 2. Manager-relayed answer that gets taken back (reopened) between propose and apply.
	relayItemID, relaySeq := env.addManagerRelayedAnswer("Taken back ask?", "tak", env.now.Add(-90*time.Minute))
	refTakenBack := fmt.Sprintf("dev:%d", relaySeq)

	// 3. Handoff that gets stopped (FalseStart) between propose and apply.
	hStopped := env.addHandoff("boss-dev", inbox.TypedGo, "Stopped handoff", "Brief", "go", env.now.Add(-60*time.Minute))

	// 4. Clean decision that should still apply cleanly!
	seqClean := env.addBossDecision("Clean survivor?", env.now.Add(-30*time.Minute))
	refClean := fmt.Sprintf("dev:%d", seqClean)

	prop, err := env.store.Propose(ProposeRequest{
		Project:   "dev",
		By:        "Audytor Decyzji",
		RequestID: "req-chg-prop",
		Items: []ProposeItemInput{
			{Ref: refOverruled, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: refTakenBack, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: hStopped, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
			{Ref: refClean, Group: GroupGreen, ProposedVerdict: "agree", Rationale: "ok"},
		},
	}, env.now)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate all 3 items between propose and apply!
	if _, _, err := env.dev.Overrule(ovItemID, "Overruled item?", "Beta", "cli", env.now.Add(10*time.Second)); err != nil {
		t.Fatalf("Overrule: %v", err)
	}
	if _, err := env.dev.Reopen(relayItemID, "Taken back ask?", env.now.Add(20*time.Second)); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	if _, _, _, _, err := env.hs.MarkFalseStart(hStopped, "user", env.now.Add(30*time.Second)); err != nil {
		t.Fatalf("MarkFalseStart: %v", err)
	}

	app, err := env.store.Apply(ApplyRequest{
		BatchID:   prop.BatchID,
		BatchHash: prop.BatchHash,
		By:        "Audytor Decyzji",
		RequestID: "req-chg-apply",
		Payload: ApplyPayload{
			ApproveGreen:  true,
			ConfirmedRefs: []string{refOverruled, refTakenBack, hStopped, refClean},
			UserReply:     "zielone",
			ConfirmReply:  "tak",
		},
	}, env.now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if app.Summary.Applied != 1 || app.Summary.SkippedOverruled != 1 || app.Summary.SkippedChanged != 2 {
		t.Fatalf("summary = %+v, want applied=1 skipped_overruled=1 skipped_changed=2", app.Summary)
	}
	statusByRef := map[string]string{}
	for _, r := range app.Results {
		statusByRef[r.Ref] = r.Status
	}
	if statusByRef[refOverruled] != todo.ChatRatingSkippedOverrule ||
		statusByRef[refTakenBack] != todo.ChatRatingSkippedChanged ||
		statusByRef[hStopped] != inbox.HandoffChatSkippedChanged ||
		statusByRef[refClean] != todo.ChatRatingApplied {
		t.Fatalf("unexpected per-item statuses: %+v", statusByRef)
	}
}
