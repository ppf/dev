package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/ratingbatch"
	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func setupBotDecisionsCLI(t *testing.T, projectsToml string) (socket string, cfgPath string) {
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
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_TMPDIR", tmp)
	sock, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(tmp, "config", "dev")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(cfgDir, "projects.toml")
	if err := os.WriteFile(cfgPath, []byte(projectsToml), 0o600); err != nil {
		t.Fatal(err)
	}
	return sock, cfgPath
}

func runRootCLI(stdin string, args ...string) (stdout, stderr string, err error) {
	root := newRootCmd()
	var outBuf, errBuf bytes.Buffer
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	if stdin != "" {
		root.SetIn(strings.NewReader(stdin))
	}
	root.SetArgs(args)
	err = root.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestBotDecisionsRefusals(t *testing.T) {
	enabledToml := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
bot_decision_ratings = true

[[project]]
name = "vitay"
path = "/tmp/vitay"
bot = false

[[project]]
name = "client-x"
path = "/tmp/client-x"
bot = false
`
	disabledToml := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
`

	// 1. Off by default, whatever bot names the file lists.
	for name, body := range map[string]string{
		"off by default":        disabledToml,
		"names opening nothing": "bot_decision_rating_agents = [\"Rater One\"]\n" + disabledToml,
	} {
		t.Run(name, func(t *testing.T) {
			setupBotDecisionsCLI(t, body)
			t.Setenv(agent.OpenBotMarkerEnv, "1")
			stdout, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev", "--by", "Rater One")
			if exitCode(err) != 3 || !strings.Contains(stdout, `"code":"forbidden_project"`) || !strings.Contains(stdout, "bot_decision_ratings") {
				t.Fatalf("got code=%d err=%v stdout=%s, want exit 3 forbidden_project naming the switch", exitCode(err), err, stdout)
			}
		})
	}

	// 2. Any signature gets the same answer: --by opens nothing.
	for _, botName := range []string{"Planista", "Rater Two", "Rater One"} {
		t.Run("any bot "+botName, func(t *testing.T) {
			setupBotDecisionsCLI(t, enabledToml)
			t.Setenv(agent.OpenBotMarkerEnv, "1")
			stdout, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev", "--by", botName)
			if err != nil || !strings.Contains(stdout, `"project":"dev"`) {
				t.Fatalf("bot %s: code=%d err=%v stdout=%s", botName, exitCode(err), err, stdout)
			}
		})
	}

	// 3. Empty --by -> exit 2.
	t.Run("empty --by", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		_, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev")
		if exitCode(err) != 2 {
			t.Fatalf("empty --by: exitCode=%d err=%v, want 2", exitCode(err), err)
		}
	})

	// 4. Dev agent sessions & plain user refused (including OPENBOT_AGENT_PROCESS + DEV_AGENT).
	callerCases := []struct {
		name string
		env  map[string]string
	}{
		{"plain user", map[string]string{}},
		{"CLAUDECODE", map[string]string{"CLAUDECODE": "1"}},
		{"DEV_BOT_PROCESS+CLAUDECODE", map[string]string{agent.BotMarkerEnv: "1", "CLAUDECODE": "1"}},
		{"DEV_AGENT=codex", map[string]string{agent.MarkerEnv: agent.Codex}},
		{"OPENBOT+DEV_AGENT=claude", map[string]string{agent.OpenBotMarkerEnv: "1", agent.MarkerEnv: agent.Claude}},
	}
	for _, tc := range callerCases {
		t.Run("caller "+tc.name, func(t *testing.T) {
			setupBotDecisionsCLI(t, enabledToml)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			stdout, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev", "--by", "Rater One")
			if exitCode(err) != 3 {
				t.Fatalf("%s: exitCode=%d err=%v stdout=%s, want 3", tc.name, exitCode(err), err, stdout)
			}
		})
	}
	t.Run("caller DEV_CODEX_MANAGER", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.CodexManagerEnv, "1")
		// Root command refuses before reaching subcommand, and botWriteCallerErr directly returns exit 3.
		if _, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev", "--by", "Rater One"); err == nil {
			t.Fatal("root CLI accepted DEV_CODEX_MANAGER=1")
		}
		cmd := newBotDecisionsCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs([]string{"pending", "--project", "dev", "--by", "Rater One"})
		err := cmd.Execute()
		if exitCode(err) != 3 || !strings.Contains(buf.String(), `"code":"forbidden_caller"`) {
			t.Fatalf("DEV_CODEX_MANAGER direct gate: code=%d err=%v out=%s, want 3 forbidden_caller", exitCode(err), err, buf.String())
		}
	})

	// 5. Other projects (vitay, client-x, manager, unknown) refused.
	for _, proj := range []string{"vitay", "client-x", "manager", "unknown"} {
		t.Run("project "+proj, func(t *testing.T) {
			setupBotDecisionsCLI(t, enabledToml)
			t.Setenv(agent.OpenBotMarkerEnv, "1")
			stdout, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", proj, "--by", "Rater One")
			if exitCode(err) != 3 || !strings.Contains(stdout, `"code":"forbidden_project"`) {
				t.Fatalf("project %s: exitCode=%d err=%v stdout=%s", proj, exitCode(err), err, stdout)
			}
		})
	}

	// 6. dev todo rate stays refused for bots and dev agents.
	t.Run("dev todo rate refused for bot", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		_, _, err := runRootCLI("", "todo", "rate", "dev", "1", "agree")
		if err == nil || exitCode(err) != 3 {
			t.Fatalf("dev todo rate in OpenBot: exitCode=%d err=%v, want exit 3", exitCode(err), err)
		}
	})
	t.Run("dev todo rate refused for dev agent", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.MarkerEnv, agent.Claude)
		_, _, err := runRootCLI("", "todo", "rate", "dev", "1", "agree")
		if err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
			t.Fatalf("dev todo rate in agent: err=%v, want refusal", err)
		}
	})

	// 7. dev todo decisions undo refused for bot and dev agent.
	t.Run("undo refused for bot", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		_, _, err := runRootCLI("", "todo", "decisions", "undo", "rb1")
		if err == nil || exitCode(err) != 3 {
			t.Fatalf("undo in OpenBot: exitCode=%d err=%v, want exit 3", exitCode(err), err)
		}
	})
	t.Run("undo refused for dev agent", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.MarkerEnv, agent.Codex)
		_, _, err := runRootCLI("", "todo", "decisions", "undo", "rb1")
		if err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
			t.Fatalf("undo in dev agent: err=%v, want refusal", err)
		}
	})
	t.Run("batch inspect refused for bot and dev agent", func(t *testing.T) {
		setupBotDecisionsCLI(t, enabledToml)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		if _, _, err := runRootCLI("", "todo", "decisions", "batch", "rb1"); exitCode(err) != 3 {
			t.Fatalf("batch in OpenBot: exitCode=%d err=%v, want 3", exitCode(err), err)
		}
		t.Setenv(agent.OpenBotMarkerEnv, "")
		t.Setenv(agent.MarkerEnv, agent.Claude)
		if _, _, err := runRootCLI("", "todo", "decisions", "batch", "rb1"); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
			t.Fatalf("batch in dev agent: err=%v, want refusal", err)
		}
	})
}

func TestApplyReportMatchesLiveHistoryAndStatus(t *testing.T) {
	enabledToml := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
bot_decision_ratings = true
`
	sock, cfgPath := setupBotDecisionsCLI(t, enabledToml)
	now := time.Now().Add(-time.Hour)

	ds, err := todo.DecisionStore("dev", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}

	own := ds.WithJournalActor("boss:boss-dev", "cli")
	reason := todo.DecisionReason{Knew: "known", Why: "convention", Basis: "dev", Unless: "override"}
	if _, err := own.Decide(todo.Item{Text: "Export flag?", Options: []string{"--format (Recommended)", "--fmt"}, Type: "local_check"}, reason, now); err != nil {
		t.Fatal(err)
	}
	if _, err := own.Decide(todo.Item{Text: "Timeout change?", Options: []string{"15s (Recommended)", "30s"}, Type: "local_check"}, reason, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := own.Decide(todo.Item{Text: "Personally rated mid-flight?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"}, reason, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	h1, err := hs.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", At: now.Add(3 * time.Minute).Unix(), Line: "Fix test", Brief: "Fix test brief", Go: "rób", Source: "page", Delivery: "message"})
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: dev bot decisions pending
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	pendOut, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev", "--by", "Rater One")
	if err != nil {
		t.Fatalf("pending: %v\n%s", err, pendOut)
	}
	var pend ratingbatch.PendingOutput
	if err := json.Unmarshal([]byte(pendOut), &pend); err != nil {
		t.Fatalf("parse pending: %v", err)
	}
	if pend.Counts.Total != 4 {
		t.Fatalf("pending total = %d, want 4", pend.Counts.Total)
	}
	refByQ := map[string]string{}
	seqByQ := map[string]uint64{}
	recs, _ := ds.ReadDecisions(todo.DecisionReadOptions{}, time.Now())
	for _, r := range recs {
		refByQ[r.Question] = fmt.Sprintf("dev:%d", r.Seq)
		seqByQ[r.Question] = r.Seq
	}
	refFlag := refByQ["Export flag?"]
	refTimeout := refByQ["Timeout change?"]
	refPersonal := refByQ["Personally rated mid-flight?"]

	// Step 2: dev bot decisions propose
	propBody, _ := json.Marshal(ratingbatch.ProposePayload{
		Items: []ratingbatch.ProposeItemInput{
			{Ref: refFlag, Group: ratingbatch.GroupGreen, ProposedVerdict: "agree", Rationale: "CLI convention"},
			{Ref: refPersonal, Group: ratingbatch.GroupGreen, ProposedVerdict: "agree", Rationale: "Safe"},
			{Ref: h1.ID, Group: ratingbatch.GroupGreen, ProposedVerdict: "agree", Rationale: "Explicit go"},
			{Ref: refTimeout, Group: ratingbatch.GroupRed, ProposedVerdict: "disagree", ProposedWhyNot: "Keep 30s timeout", ProposedPick: "30s", Rationale: "Risky timeout change"},
		},
	})
	propOut, _, err := runRootCLI(string(propBody), "bot", "decisions", "propose", "--project", "dev", "--by", "Rater One", "--request-id", "e2e-prop-1", "--input", "-")
	if err != nil {
		t.Fatalf("propose: %v\n%s", err, propOut)
	}
	var prop ratingbatch.ProposeOutput
	if err := json.Unmarshal([]byte(propOut), &prop); err != nil {
		t.Fatal(err)
	}

	// Between propose and apply: user rates refPersonal personally AND a new unrated decision arrives.
	t.Setenv(agent.OpenBotMarkerEnv, "")
	if _, _, err := runRootCLI("", "todo", "rate", "dev", fmt.Sprintf("%d", seqByQ["Personally rated mid-flight?"]), "agree"); err != nil {
		t.Fatalf("user rate: %v", err)
	}
	if _, err := own.Decide(todo.Item{Text: "New arrival after propose?", Options: []string{"A (Recommended)", "B"}, Type: "local_check"}, reason, time.Now()); err != nil {
		t.Fatal(err)
	}

	// Step 3: dev bot decisions apply
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	applyBody, _ := json.Marshal(ratingbatch.ApplyPayload{
		ApproveGreen:  true,
		ApproveRed:    []string{refTimeout},
		ConfirmedRefs: []string{refFlag, refPersonal, h1.ID, refTimeout},
		UserReply:     "zielone + czerwone " + refTimeout,
		ConfirmReply:  "tak",
	})
	applyOut, _, err := runRootCLI(string(applyBody), "bot", "decisions", "apply",
		"--batch", prop.BatchID, "--batch-hash", prop.BatchHash, "--by", "Rater One", "--request-id", "e2e-apply-1", "--input", "-")
	if err != nil {
		t.Fatalf("apply: %v\n%s", err, applyOut)
	}
	var app ratingbatch.ApplyOutput
	if err := json.Unmarshal([]byte(applyOut), &app); err != nil {
		t.Fatal(err)
	}
	if app.Summary.Applied != 3 || app.Summary.SkippedPersonalRating != 1 || app.Summary.RemainingUnrated != 1 {
		t.Fatalf("apply summary = %+v, want applied=3 skipped_personal=1 remaining=1", app.Summary)
	}

	// Step 4: Reconcile apply report against `dev bot decisions status` AND `dev todo decisions --json` AND text output.
	statusOut, _, err := runRootCLI("", "bot", "decisions", "status", "--batch", prop.BatchID, "--by", "Rater One")
	if err != nil {
		t.Fatalf("status: %v\n%s", err, statusOut)
	}
	var st ratingbatch.StatusOutput
	if err := json.Unmarshal([]byte(statusOut), &st); err != nil {
		t.Fatal(err)
	}
	if st.Status != ratingbatch.StatusApplied || st.RemainingUnrated != app.Summary.RemainingUnrated || st.ConfirmReply != "tak" {
		t.Fatalf("status mismatch: %+v", st)
	}
	stByRef := map[string]ratingbatch.StatusItemView{}
	for _, it := range st.Items {
		stByRef[it.Ref] = it
	}
	if !stByRef[refFlag].InHistory || stByRef[refFlag].CurrentEffectiveRating != "agree" || !stByRef[refFlag].CurrentUnverified || stByRef[refFlag].ApplyMode != ratingbatch.ModeBatch {
		t.Fatalf("status item refFlag unexpected: %+v", stByRef[refFlag])
	}
	if !stByRef[refTimeout].InHistory || stByRef[refTimeout].CurrentEffectiveRating != "disagree" || stByRef[refTimeout].ApplyMode != ratingbatch.ModeIndividual {
		t.Fatalf("status item refTimeout unexpected: %+v", stByRef[refTimeout])
	}
	if stByRef[refPersonal].InHistory || stByRef[refPersonal].ApplyStatus != todo.ChatRatingSkippedPersonal || stByRef[refPersonal].CurrentUnverified {
		t.Fatalf("status item refPersonal unexpected: %+v", stByRef[refPersonal])
	}
	if !stByRef[h1.ID].InHistory || stByRef[h1.ID].CurrentEffectiveRating != inbox.RatingAgree || !stByRef[h1.ID].CurrentUnverified {
		t.Fatalf("status item handoff %s unexpected: %+v", h1.ID, stByRef[h1.ID])
	}

	// Another signature reads the batch; a second apply is refused because it is applied, not by signature.
	if out, _, err := runRootCLI("", "bot", "decisions", "status", "--batch", prop.BatchID, "--by", "OtherBot"); err != nil {
		t.Fatalf("cross-bot status: code=%d err=%v out=%s", exitCode(err), err, out)
	}
	if out, _, err := runRootCLI(string(applyBody), "bot", "decisions", "apply",
		"--batch", prop.BatchID, "--batch-hash", prop.BatchHash, "--by", "OtherBot", "--request-id", "e2e-apply-other", "--input", "-"); exitCode(err) != 3 || !strings.Contains(out, "already applied") {
		t.Fatalf("cross-bot apply: code=%d err=%v out=%s", exitCode(err), err, out)
	}

	// Reconcile live handoffs on disk against apply report too.
	liveHandoffs, _, err := hs.RecentNoCardPage(0)
	if err != nil || len(liveHandoffs) != 1 || liveHandoffs[0].Rating == nil || !liveHandoffs[0].Rating.Unverified || liveHandoffs[0].Rating.BatchID != prop.BatchID {
		t.Fatalf("live handoff reconciliation failed: %+v, err=%v", liveHandoffs, err)
	}

	t.Setenv(agent.OpenBotMarkerEnv, "")
	decJSON, _, err := runRootCLI("", "todo", "decisions", "dev", "--json")
	if err != nil {
		t.Fatalf("todo decisions --json: %v", err)
	}
	var liveRecs []todo.DecisionRecord
	if err := json.Unmarshal([]byte(decJSON), &liveRecs); err != nil {
		t.Fatal(err)
	}
	liveByRef := map[string]todo.DecisionRecord{}
	for _, r := range liveRecs {
		liveByRef[fmt.Sprintf("dev:%d", r.Seq)] = r
	}
	for _, res := range app.Results {
		if !strings.HasPrefix(res.Ref, "dev:") || res.Status != todo.ChatRatingApplied {
			continue
		}
		rec := liveByRef[res.Ref]
		if rec.Rating == nil || rec.Rating.Seq != res.RatingSeq || !rec.Rating.Unverified || rec.Rating.SourceLabel != todo.ChatUnverifiedLabelPL || rec.Rating.ConfirmQuote != "tak" {
			t.Fatalf("live decision %s does not match apply result %+v: rec.Rating=%+v", res.Ref, res, rec.Rating)
		}
	}

	// Verify human text output marks unverified chat ratings clearly.
	decText, _, err := runRootCLI("", "todo", "decisions", "dev")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decText, todo.ChatUnverifiedLabelPL) || !strings.Contains(decText, "batch: rb1") {
		t.Fatalf("text output missing unverified chat label:\n%s", decText)
	}

	// Step 5: User-only `dev todo decisions batch rb1` and `dev todo decisions undo rb1`.
	batchText, _, err := runRootCLI("", "todo", "decisions", "batch", prop.BatchID)
	if err != nil || !strings.Contains(batchText, "Batch rb1") {
		t.Fatalf("todo decisions batch: err=%v out=%s", err, batchText)
	}
	undoText, _, err := runRootCLI("", "todo", "decisions", "undo", prop.BatchID, "--reason", "sprawdzę ręcznie")
	if err != nil {
		t.Fatalf("todo decisions undo: %v\n%s", err, undoText)
	}
	if !strings.Contains(undoText, "Cofnięto paczkę rb1") || !strings.Contains(undoText, refFlag) || !strings.Contains(undoText, h1.ID) {
		t.Fatalf("unexpected undo text output:\n%s", undoText)
	}

	// Post-propose project opt-out: disabling bot_decision_ratings on dev blocks status/apply on existing batches.
	optOutToml := strings.Replace(enabledToml, "bot_decision_ratings = true", "bot_decision_ratings = false", 1)
	if err := os.WriteFile(cfgPath, []byte(optOutToml), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	if out, _, err := runRootCLI("", "bot", "decisions", "status", "--batch", prop.BatchID, "--by", "Rater One"); exitCode(err) != 3 || !strings.Contains(out, `"code":"forbidden_project"`) {
		t.Fatalf("post-opt-out status: code=%d err=%v out=%s", exitCode(err), err, out)
	}
}

func TestRulesProposeNarrowRefusesChatDisagree(t *testing.T) {
	enabledToml := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
bot_decision_ratings = true
`
	sock, _ := setupBotDecisionsCLI(t, enabledToml)
	rulesDir, err := rules.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	rs, err := rules.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	ruleDir := filepath.Join(rulesDir, "dev")
	if err := os.MkdirAll(ruleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ruleText := "---\ntype: draft\npick: recommended\n---\n# Draft rule\nSummary.\n\n## Kiedy działa\nAlways.\n\n## Kiedy nie działa\nNever.\n\n## Co wybieramy i dlaczego\nRec.\n\n## Przykład, który pasuje\nA.\n\n## Podobny, który nie pasuje\nB.\n\n## Co zawsze trafia do Ciebie\nSend.\n\n## Z jakich decyzji powstała\nUser.\n\n## Co zmieniono i dlaczego\nInit.\n"
	if err := os.WriteFile(filepath.Join(ruleDir, "1.md"), []byte(ruleText), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.Approve("dev", 1, rules.SHA256Hex([]byte(ruleText)), "test-cli"); err != nil {
		t.Fatal(err)
	}

	ds, err := todo.DecisionStore("dev", sock)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Hour)
	own := ds.WithJournalActor("boss:boss-dev", "cli").WithRulesStore(rs)
	mgr := ds.WithJournalActor(sidebar.Manager, "cli").WithRulesStore(rs)
	id, err := own.Add(todo.Item{Text: "Draft email?", Options: []string{"Save draft (Recommended)", "Ask user"}, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.SettleWithRule(id, "Draft email?", "Save draft", todo.DecisionReason{Knew: "k", Why: "w", Basis: "b", Unless: "u"}, 1, func(todo.Item) bool { return false }, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	recs, err := ds.ReadDecisions(todo.DecisionReadOptions{}, now.Add(2*time.Second))
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadDecisions: %+v, %v", recs, err)
	}
	dseq := recs[0].Seq

	// Apply chat disagree rating on the rule-settled decision.
	if _, err := ds.RateFromChatBatch(todo.ChatRatingInput{
		DecisionSeq: dseq,
		Verdict:     "disagree",
		WhyNot:      "chat says narrow rule",
		BatchID:     "rb1",
		BatchHash:   "sha256:narrow1",
		Mode:        "individual",
		Bot:         "Rater One",
	}, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Narrowing proposal citing the chat-disagree decision MUST be refused!
	draftFile := filepath.Join(t.TempDir(), "narrow.md")
	if err := os.WriteFile(draftFile, []byte(strings.Replace(ruleText, "Always.", "Only short drafts.", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = runRootCLI("", "rules", "propose", "1",
		"--direction", "narrow",
		"--decision", fmt.Sprintf("dev:%d", dseq),
		"--file", draftFile)
	if err == nil || !strings.Contains(err.Error(), "is not a disagree rating or overrule") {
		t.Fatalf("rules propose narrow on chat disagree: got err=%v, want refusal", err)
	}

	// Contrast: after a personal disagree rating, narrowing succeeds.
	if _, err := own.Rate(dseq, "disagree", "user wants narrower scope", "", "cli", nil, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runRootCLI("", "rules", "propose", "1",
		"--direction", "narrow",
		"--decision", fmt.Sprintf("dev:%d", dseq),
		"--file", draftFile); err != nil {
		t.Fatalf("rules propose narrow on personal disagree failed: %v", err)
	}
}

func TestServeRatingScrubAndStreamVersionUpgrade(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	sr := toServeRating(&inbox.HandoffRating{
		Verdict:      inbox.RatingAgree,
		Actor:        "bot:Rater One",
		Via:          inbox.RatingViaOpenBotChat,
		At:           1765880100,
		Unverified:   true,
		SourceLabel:  inbox.ChatUnverifiedLabelPL,
		BatchID:      "rb1",
		Bot:          "Rater One",
		UserQuote:    "ok for " + home + "/secret/path",
		ConfirmQuote: "tak " + home + "/x",
	})
	if sr == nil || !sr.Unverified || sr.BatchID != "rb1" || strings.Contains(sr.UserQuote, home) || strings.Contains(sr.ConfirmQuote, home) {
		t.Fatalf("toServeRating did not scrub or preserve fields: %+v", sr)
	}

	rec := todo.DecisionRecord{
		Rating: &todo.DecisionRating{
			Verdict:      "agree",
			Unverified:   true,
			BatchID:      "rb1",
			UserQuote:    "ok " + home + "/foo",
			ConfirmQuote: "tak " + home + "/bar",
		},
	}
	scrubDecisionRecord(&rec, homeScrubber())
	if strings.Contains(rec.Rating.UserQuote, home) || strings.Contains(rec.Rating.ConfirmQuote, home) {
		t.Fatalf("scrubDecisionRecord missed quote home path: %+v", rec.Rating)
	}

	// Same-second upgrade from unverified chat "agree" to personal "agree" MUST change StreamVersion!
	vChat := serve.StreamVersionWithHandoffs("base", []serve.ManagerHandoff{{
		ID:     "H104",
		Rating: sr,
	}}, nil)
	vPersonal := serve.StreamVersionWithHandoffs("base", []serve.ManagerHandoff{{
		ID: "H104",
		Rating: &serve.ManagerHandoffRating{
			Verdict: inbox.RatingAgree,
			Actor:   "user",
			Via:     todo.ViaPage,
			At:      1765880100,
		},
	}}, nil)
	if vChat == vPersonal {
		t.Fatalf("StreamVersionWithHandoffs did not change on same-second personal upgrade: %s", vChat)
	}
}

func TestBotDecisionsAnySignatureAppliesOthersBatch(t *testing.T) {
	// The signature opens nothing: a batch proposed under one signature is read and applied under another,
	// and history keeps the proposer and the applier apart.
	toml := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
bot_decision_ratings = true
`
	sock, _ := setupBotDecisionsCLI(t, toml)
	now := time.Now().UTC().Truncate(time.Second)

	ds, err := todo.DecisionStore("dev", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.WithJournalActor("boss:boss-dev", "cli").Decide(todo.Item{
		Text:    "Any signature test?",
		Options: []string{"A (Recommended)", "B"},
		Type:    "local_check",
	}, todo.DecisionReason{Knew: "k", Why: "w", Basis: "b", Unless: "u"}, now); err != nil {
		t.Fatal(err)
	}
	recs, err := ds.ReadDecisions(todo.DecisionReadOptions{}, now.Add(time.Second))
	if err != nil || len(recs) == 0 {
		t.Fatalf("ReadDecisions: recs=%d err=%v", len(recs), err)
	}
	ref := fmt.Sprintf("dev:%d", recs[0].Seq)

	t.Setenv(agent.OpenBotMarkerEnv, "1")
	propIn := fmt.Sprintf(`{"items":[{"ref":%q,"group":"green","proposed_verdict":"agree","rationale":"Routine."}]}`, ref)
	stdout, _, err := runRootCLI(propIn, "bot", "decisions", "propose", "--project", "dev", "--by", "Planista", "--request-id", "req-cli-planista-p", "--input", "-")
	if err != nil {
		t.Fatalf("propose by Planista: %v stdout=%s", err, stdout)
	}
	var prop ratingbatch.ProposeOutput
	if err := json.Unmarshal([]byte(stdout), &prop); err != nil {
		t.Fatalf("parse propose: %v", err)
	}
	applyIn := fmt.Sprintf(`{"approve_green":true,"confirmed_refs":[%q],"user_reply":"ok","confirm_reply":"tak"}`, ref)
	stdout, _, err = runRootCLI(applyIn, "bot", "decisions", "apply", "--batch", prop.BatchID, "--batch-hash", prop.BatchHash, "--by", "Rater One", "--request-id", "req-cli-other-a", "--input", "-")
	if err != nil {
		t.Fatalf("apply by Rater One: exit=%d err=%v stdout=%s", exitCode(err), err, stdout)
	}
	var app ratingbatch.ApplyOutput
	if err := json.Unmarshal([]byte(stdout), &app); err != nil || app.Summary.Applied != 1 {
		t.Fatalf("apply by Rater One: %+v, %v", app, err)
	}
	for _, by := range []string{"Rater One", "Planista"} {
		stdout, _, err = runRootCLI("", "bot", "decisions", "status", "--batch", prop.BatchID, "--by", by)
		var st ratingbatch.StatusOutput
		if err != nil || json.Unmarshal([]byte(stdout), &st) != nil || st.Status != ratingbatch.StatusApplied || st.By != "Planista" || st.AppliedBy != "Rater One" {
			t.Fatalf("status by %s: err=%v stdout=%s, want applied, by Planista, applied_by Rater One", by, err, stdout)
		}
	}
	recs, err = ds.ReadDecisions(todo.DecisionReadOptions{}, time.Now().Add(time.Minute))
	if err != nil || len(recs) != 1 || recs[0].Rating == nil {
		t.Fatalf("rating after apply: %+v, %v", recs, err)
	}
	if r := recs[0].Rating; r.Bot != "Rater One" || r.Actor != "bot:Rater One" || r.ProposedBy != "Planista" {
		t.Fatalf("rating attribution: bot=%q actor=%q proposed_by=%q, want applier Rater One, proposer Planista", r.Bot, r.Actor, r.ProposedBy)
	}
}

func TestHardening_CLICaseCollidingProjectsRefused(t *testing.T) {
	toml := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
bot_decision_ratings = true

[[project]]
name = "DEV"
path = "/tmp/dev-upper"
bot = false
`
	setupBotDecisionsCLI(t, toml)
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	_, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", "dev", "--by", "Rater One")
	if err == nil || !strings.Contains(err.Error(), "differ only by case") {
		t.Fatalf("case-colliding projects.toml: got err=%v, want differ only by case error", err)
	}
}

func TestHardening_CLIDisplaySanitizesForgedDiskTextAndServeLabel(t *testing.T) {
	// 1. toServeRating ignores spoofed SourceLabel and tampered Unverified on disk.
	sr := toServeRating(&inbox.HandoffRating{
		Verdict:     inbox.RatingDisagree,
		WhyNot:      "ok\u2028forged",
		Actor:       "bot:Rater One",
		Via:         inbox.RatingViaOpenBotChat,
		At:          1765880100,
		Unverified:  false, // tampered on disk
		SourceLabel: "zweryfikowane (FAKE)",
		BatchID:     "rb1",
		Bot:         "Rater One",
	})
	if sr == nil || !sr.Unverified || sr.SourceLabel != inbox.ChatUnverifiedLabelPL {
		t.Fatalf("toServeRating allowed tampered Unverified/SourceLabel: %+v", sr)
	}
	srPers := toServeRating(&inbox.HandoffRating{
		Verdict:     inbox.RatingAgree,
		Actor:       "user",
		Via:         "cli",
		At:          1765880200,
		SourceLabel: "spoofed label on personal rating",
	})
	if srPers == nil || srPers.Unverified || srPers.SourceLabel != "" {
		t.Fatalf("toServeRating leaked SourceLabel on personal rating: %+v", srPers)
	}

	// 2. printDecisionRecord forces fixed ChatUnverifiedLabelPL and strips line/bidi breaks from WhyNot/Pick/BatchID.
	var buf bytes.Buffer
	rec := todo.DecisionRecord{
		Project:  "dev",
		Seq:      7,
		At:       time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC),
		Kind:     "decision",
		Question: "Test question?",
		Pick:     "Option A",
		Who:      "boss:boss-dev",
		Rating: &todo.DecisionRating{
			Seq:         8,
			At:          time.Date(2026, 12, 16, 10, 5, 0, 0, time.UTC),
			Verdict:     "disagree",
			WhyNot:      "bad pick\u2028forged line\u202e\nnext line",
			Pick:        "Option B\r\nforged",
			Actor:       "bot:Rater One",
			Via:         inbox.RatingViaOpenBotChat,
			Unverified:  true,
			SourceLabel: "ocena osobista (FAKE)",
			BatchID:     "rb1\nfake",
		},
	}
	printDecisionRecord(&buf, rec)
	out := buf.String()
	if !strings.Contains(out, todo.ChatUnverifiedLabelPL) {
		t.Fatalf("printDecisionRecord missing fixed unverified label:\n%s", out)
	}
	if strings.Contains(out, "ocena osobista (FAKE)") {
		t.Fatalf("printDecisionRecord leaked spoofed SourceLabel:\n%s", out)
	}
	if strings.ContainsAny(out, "\u2028\u2029\u202e\r") {
		t.Fatalf("printDecisionRecord leaked unsafe display runes:\n%q", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "forged line") || strings.HasPrefix(strings.TrimSpace(line), "next line") || strings.HasPrefix(strings.TrimSpace(line), "fake") {
			t.Fatalf("printDecisionRecord allowed forged standalone line %q in:\n%s", line, out)
		}
	}
}

func TestHardening_CLIFindings1_5_6_AndDisableKind(t *testing.T) {
	// Finding 6: UncertainApply wrapping Refused MUST return exit 1, committed=null, and full partial item report.
	t.Run("UncertainApply wrapping Refused exits 1 with committed=null and results", func(t *testing.T) {
		cmd := newRootCmd()
		var outBuf bytes.Buffer
		cmd.SetOut(&outBuf)
		ua := ratingbatch.UncertainApply{
			Output: ratingbatch.ApplyOutput{
				BatchID:   "rb1",
				BatchHash: "sha256:abc",
				Project:   "dev",
				Status:    ratingbatch.StatusApplying,
				Committed: nil,
				Summary:   ratingbatch.ApplySummary{Requested: 2, Applied: 1, Errors: 1},
				Results: []ratingbatch.ApplyItemResult{
					{Ref: "H1", Verdict: "agree", Status: "applied"},
					{Ref: "dev:1", Verdict: "agree", Status: "error", Reason: "disabled"},
				},
				Error: "disabled",
			},
			Err: ratingbatch.Refused{Code: botErrDisabled, Err: fmt.Errorf("bot_decision_ratings disabled")},
		}
		err := botDecisionError(cmd, ua)
		if exitCode(err) != 1 {
			t.Fatalf("UncertainApply(Refused) exitCode=%d, want 1", exitCode(err))
		}
		var got ratingbatch.ApplyOutput
		if jerr := json.Unmarshal(outBuf.Bytes(), &got); jerr != nil {
			t.Fatalf("parse UncertainApply stdout: %v (%s)", jerr, outBuf.String())
		}
		if got.Committed != nil || got.Summary.Applied != 1 || len(got.Results) != 2 {
			t.Fatalf("unexpected UncertainApply output: %+v", got)
		}
	})

	// Finding 1: bot_decision_ratings = true on non-dev projects rejected at config load.
	for _, bad := range []string{"vitay", "client-x", "DEV", "alias"} {
		t.Run("config rejects "+bad, func(t *testing.T) {
			toml := fmt.Sprintf("[[project]]\nname = %q\npath = \"/tmp/%s\"\nbot = false\nbot_decision_ratings = true\n", bad, bad)
			setupBotDecisionsCLI(t, toml)
			t.Setenv(agent.OpenBotMarkerEnv, "1")
			_, _, err := runRootCLI("", "bot", "decisions", "pending", "--project", bad, "--by", "Rater One")
			if err == nil {
				t.Fatalf("expected refusal for project %q", bad)
			}
		})
	}

	// Finding 5 (bot events feed) + Incomplete #1 (dev rules disable-kind tags unverified chat rating).
	t.Run("bot events strips undo_reason and disable-kind marks unverified chat rating", func(t *testing.T) {
		tok := "ghp_1234567890abcdefghij1234567890ab"
		tomlOff := `[[project]]
name = "dev"
path = "/tmp/dev"
bot = false
bot_decision_ratings = true
`
		tomlOn := strings.Replace(tomlOff, "bot = false", "bot = true", 1)
		sock, cfgPath := setupBotDecisionsCLI(t, tomlOff)
		now := time.Now().UTC().Truncate(time.Second)

		// Approve one custom kind "ci_retry" so dev rules disable-kind lists our rated decision.
		cfgRoot := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev")
		stateRoot := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		rs := rules.NewStore(filepath.Join(cfgRoot, "decisions"), filepath.Join(stateRoot, "rules", "approvals.jsonl"))
		kindText := sampleKindDoc("ci_retry", "dev", "Ponowienie CI", "Tylko timeouty.")
		if err := os.MkdirAll(rs.KindsDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rs.KindsDir(), "ci_retry.md"), []byte(kindText), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(rs.KindApprovalsPath()), 0o700); err != nil {
			t.Fatal(err)
		}
		kRec, _ := json.Marshal(rules.KindRecord{At: now, Action: rules.ActionApprove, Kind: "ci_retry", SHA256: rules.SHA256Hex([]byte(kindText)), Text: kindText, Via: "cli"})
		if err := os.WriteFile(rs.KindApprovalsPath(), append(kRec, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}

		ruleText := sampleRule("ci_retry", "Retry CI", "Ponawia CI po timeout.", "")
		writeTestRule(t, filepath.Join(cfgRoot, "decisions"), "dev", "12.md", ruleText)
		if _, err := rs.Approve("dev", 12, rules.SHA256Hex([]byte(ruleText)), "cli"); err != nil {
			t.Fatalf("Approve rule 12: %v", err)
		}

		ds, err := todo.DecisionStore("dev", sock)
		if err != nil {
			t.Fatal(err)
		}
		own := ds.WithJournalActor("boss:boss-dev", "cli").WithRulesStore(rs)
		mgr := ds.WithJournalActor(sidebar.Manager, "cli").WithRulesStore(rs)
		aid, err := own.Add(todo.Item{
			Text:    "Disable-kind check?",
			Options: []string{"A (Recommended)", "B"},
			Type:    "ci_retry",
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.SettleWithRule(aid, "Disable-kind check?", "A", todo.DecisionReason{Knew: "k", Why: "w", Basis: "rule:12", Unless: "u"}, 12, func(todo.Item) bool { return false }, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		recs, err := ds.ReadDecisions(todo.DecisionReadOptions{}, now.Add(time.Second))
		if err != nil || len(recs) == 0 {
			t.Fatalf("ReadDecisions: %d %v", len(recs), err)
		}
		dseq := recs[0].Seq
		if _, err := ds.RateFromChatBatch(todo.ChatRatingInput{
			DecisionSeq:  dseq,
			Verdict:      "agree",
			BatchID:      "rb1",
			BatchHash:    "sha256:h1",
			Mode:         "batch",
			Bot:          "Rater One",
			UserQuote:    "ok " + tok,
			ConfirmQuote: "tak " + tok,
		}, now.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}

		// Incomplete #1: dev rules disable-kind MUST tag unverified chat rating (never bare [agree]).
		dkOut, _, err := runRootCLI("", "rules", "disable-kind", "ci_retry")
		if err != nil {
			t.Fatalf("rules disable-kind: %v", err)
		}
		if !strings.Contains(dkOut, "[agree, "+todo.ChatUnverifiedLabelPL+"]") {
			t.Fatalf("disable-kind did not mark unverified chat rating:\n%s", dkOut)
		}

		// Undo with token in reason -> enable ordinary bot events and verify feed strips it.
		if _, err := ds.UndoChatBatch("rb1", "sha256:h1", []uint64{dseq}, "undo "+tok, now.Add(3*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte(tomlOn), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		evOut, _, err := runRootCLI("", "bot", "events", "dev", "--after", "0")
		if err != nil {
			t.Fatalf("bot events: %v (stdout=%s)", err, evOut)
		}
		if strings.Contains(evOut, tok) {
			t.Fatalf("bot events leaked secret token from rating/undo row:\n%s", evOut)
		}
	})
}

func TestIncomplete_BroadenIgnoresChatAndPageButtonsPersist(t *testing.T) {
	// Incomplete #1: 5 chat agrees CANNOT satisfy `dev rules propose --direction broaden`.
	t.Run("broaden rejects 5 chat agrees", func(t *testing.T) {
		toml := "[[project]]\nname = \"dev\"\npath = \"/tmp/dev\"\nbot = false\nbot_decision_ratings = true\n"
		sock, _ := setupBotDecisionsCLI(t, toml)
		now := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)

		cfgRoot := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev")
		stateRoot := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev")
		ruleText := sampleRule("draft", "Draft rule", "Always.", "")
		writeTestRule(t, filepath.Join(cfgRoot, "decisions"), "dev", "1.md", ruleText)
		rs := rules.NewStore(filepath.Join(cfgRoot, "decisions"), filepath.Join(stateRoot, "rules", "approvals.jsonl"))
		if _, err := rs.Approve("dev", 1, rules.SHA256Hex([]byte(ruleText)), "cli"); err != nil {
			t.Fatal(err)
		}

		ds, _ := todo.DecisionStore("dev", sock)
		own := ds.WithJournalActor("boss:boss-dev", "cli").WithRulesStore(rs)
		mgr := ds.WithJournalActor(sidebar.Manager, "cli").WithRulesStore(rs)
		for i := 1; i <= 5; i++ {
			q := fmt.Sprintf("Draft broaden #%d?", i)
			aid, err := own.Add(todo.Item{Text: q, Options: []string{"Save draft (Recommended)", "Ask"}, Type: "draft"}, now.Add(time.Duration(i*2)*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mgr.SettleWithRule(aid, q, "Save draft", todo.DecisionReason{Knew: "k", Why: "w", Basis: "rule:1", Unless: "u"}, 1, func(todo.Item) bool { return false }, now.Add(time.Duration(i*2+1)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		recs, _ := ds.ReadDecisions(todo.DecisionReadOptions{}, now.Add(time.Minute))
		for _, r := range recs {
			if _, err := ds.RateFromChatBatch(todo.ChatRatingInput{
				DecisionSeq: r.Seq, Verdict: "agree", BatchID: "rb1", BatchHash: "sha256:b1", Mode: "batch", Bot: "Rater One",
			}, now.Add(2*time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		broadFile := filepath.Join(t.TempDir(), "broad.md")
		_ = os.WriteFile(broadFile, []byte(strings.Replace(ruleText, "Always.", "Always and more.", 1)), 0o600)
		if _, _, err := runRootCLI("", "rules", "propose", "1", "--direction", "broaden", "--file", broadFile); err == nil || !strings.Contains(err.Error(), "have 0/5") {
			t.Fatalf("broaden with 5 chat agrees: got err=%v, want have 0/5 refusal", err)
		}
	})

	// Incomplete #8: Both page buttons (agree + disagree with why_not) persist personal upgrades on decisions & handoffs.
	t.Run("page agree and disagree handlers persist personal upgrades on decisions and handoffs", func(t *testing.T) {
		toml := "[[project]]\nname = \"dev\"\npath = \"/tmp/dev\"\nbot = false\nbot_decision_ratings = true\n"
		sock, _ := setupBotDecisionsCLI(t, toml)
		now := time.Now().UTC().Truncate(time.Second)

		ds, _ := todo.DecisionStore("dev", sock)
		own := ds.WithJournalActor("boss:boss-dev", "cli")
		_, _ = own.Decide(todo.Item{Text: "Page agree decision?", Options: []string{"A (Recommended)", "B"}, Type: "local_check"}, todo.DecisionReason{Knew: "k", Why: "w", Basis: "b", Unless: "u"}, now)
		_, _ = own.Decide(todo.Item{Text: "Page disagree decision?", Options: []string{"A (Recommended)", "B"}, Type: "local_check"}, todo.DecisionReason{Knew: "k", Why: "w", Basis: "b", Unless: "u"}, now.Add(time.Second))
		recs, _ := ds.ReadDecisions(todo.DecisionReadOptions{}, now.Add(2*time.Second))
		d1, d2 := recs[0].Seq, recs[1].Seq
		for _, seq := range []uint64{d1, d2} {
			if _, err := ds.RateFromChatBatch(todo.ChatRatingInput{
				DecisionSeq: seq, Verdict: "agree", BatchID: "rb1", BatchHash: "sha256:p1", Mode: "batch", Bot: "Rater One",
			}, now.Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
		}

		hs, _ := inbox.OpenHandoffs(sock)
		h1, _ := hs.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", At: now.Unix(), Line: "H1", Brief: "B1", Go: "go", Source: "page", Delivery: "message"})
		h2, _ := hs.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", At: now.Unix(), Line: "H2", Brief: "B2", Go: "go", Source: "page", Delivery: "message"})
		for _, id := range []string{h1.ID, h2.ID} {
			if _, err := hs.RateNoCardFromChatBatch(inbox.HandoffChatRatingInput{
				ID: id, ExpectedBoss: "boss-dev", Verdict: inbox.RatingAgree, BatchID: "rb1", BatchHash: "sha256:p1", Mode: "batch", Bot: "Rater One",
			}, now.Add(3*time.Second)); err != nil {
				t.Fatal(err)
			}
		}

		// Exercise BOTH page handlers with agree AND disagree + why_not.
		tc := tmux.NewFake(func([]string) (string, error) { return sock, nil })
		dev := &openbot.Device{ID: "phone1", Label: "Phone"}
		nowFn := func() time.Time { return now.Add(4 * time.Second) }
		if _, err := pageManagerRateDecisionWith(tc, nowFn, "dev", d1, "agree", "", "", dev); err != nil {
			t.Fatalf("pageManagerRateDecision agree: %v", err)
		}
		if _, err := pageManagerRateDecisionWith(tc, nowFn, "dev", d2, "disagree", "prefer B", "B", dev); err != nil {
			t.Fatalf("pageManagerRateDecision disagree: %v", err)
		}
		if res, err := pageManagerRateHandoffWith(tc, nowFn, h1.ID, inbox.RatingAgree, "", dev); err != nil || res.Rating == nil || res.Rating.Unverified || res.Rating.SourceLabel != "" {
			t.Fatalf("pageManagerRateHandoff agree: res=%+v err=%v", res, err)
		}
		if res, err := pageManagerRateHandoffWith(tc, nowFn, h2.ID, inbox.RatingDisagree, "too wide", dev); err != nil || res.Rating == nil || res.Rating.Unverified || res.Rating.WhyNot != "too wide" {
			t.Fatalf("pageManagerRateHandoff disagree: res=%+v err=%v", res, err)
		}

		afterRecs, _ := ds.ReadDecisions(todo.DecisionReadOptions{}, now.Add(5*time.Second))
		for _, r := range afterRecs {
			if !r.Rating.IsPersonal() || r.Rating.Unverified || r.Rating.SourceLabel != "" {
				t.Fatalf("decision %d did not persist personal upgrade: %+v", r.Seq, r.Rating)
			}
			if r.Seq == d2 && (r.Rating.Verdict != "disagree" || r.Rating.WhyNot != "prefer B") {
				t.Fatalf("decision %d disagree mismatch: %+v", r.Seq, r.Rating)
			}
		}
	})
}

// With the switch off every subcommand answers the same refusal: no batch, owner or rating shows or is written.
func TestBotDecisionsSwitchOffHidesBatches(t *testing.T) {
	onToml := "[[project]]\nname = \"dev\"\npath = \"/tmp/dev\"\nbot = false\nbot_decision_ratings = true\n"
	sock, cfgPath := setupBotDecisionsCLI(t, onToml)
	ds, err := todo.DecisionStore("dev", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.WithJournalActor("boss:boss-dev", "cli").Decide(todo.Item{Text: "Flag name?", Options: []string{"A (Recommended)", "B"}, Type: "local_check"},
		todo.DecisionReason{Knew: "k", Why: "w", Basis: "b", Unless: "u"}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	recs, err := ds.ReadDecisions(todo.DecisionReadOptions{}, time.Now())
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadDecisions: %d, %v", len(recs), err)
	}
	ref := fmt.Sprintf("dev:%d", recs[0].Seq)
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	propIn := fmt.Sprintf(`{"items":[{"ref":%q,"group":"green","proposed_verdict":"agree","rationale":"Routine."}]}`, ref)
	out, _, err := runRootCLI(propIn, "bot", "decisions", "propose", "--project", "dev", "--by", "Rater One", "--request-id", "req-off-p", "--input", "-")
	if err != nil {
		t.Fatalf("propose: %v %s", err, out)
	}
	var prop ratingbatch.ProposeOutput
	if err := json.Unmarshal([]byte(out), &prop); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(strings.Replace(onToml, "bot_decision_ratings = true\n", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	applyIn := fmt.Sprintf(`{"approve_green":true,"confirmed_refs":[%q],"user_reply":"ok","confirm_reply":"tak"}`, ref)
	for _, by := range []string{"Rater One", "Other Bot"} {
		for name, call := range map[string][]string{
			"pending": {"bot", "decisions", "pending", "--project", "dev", "--by", by},
			"propose": {"bot", "decisions", "propose", "--project", "dev", "--by", by, "--request-id", "req-off-p2", "--input", "-"},
			"apply":   {"bot", "decisions", "apply", "--batch", prop.BatchID, "--batch-hash", prop.BatchHash, "--by", by, "--request-id", "req-off-a", "--input", "-"},
			"status":  {"bot", "decisions", "status", "--batch", prop.BatchID, "--by", by},
			"unknown": {"bot", "decisions", "status", "--batch", "rb99", "--by", by},
		} {
			stdin := map[string]string{"propose": propIn, "apply": applyIn}[name]
			out, _, err := runRootCLI(stdin, call...)
			if exitCode(err) != 3 || !strings.Contains(out, `"code":"forbidden_project"`) || !strings.Contains(out, `bot_decision_ratings is off for project \"dev\"`) ||
				strings.Contains(out, "Rater One") || strings.Contains(out, "belongs") || strings.Contains(out, "not found") {
				t.Errorf("%s by %s: code=%d out=%s, want the same off refusal", name, by, exitCode(err), out)
			}
		}
	}
	recs, err = ds.ReadDecisions(todo.DecisionReadOptions{}, time.Now())
	if err != nil || len(recs) != 1 || recs[0].Rating != nil {
		t.Fatalf("decision after refused apply: %+v, %v", recs, err)
	}
}
