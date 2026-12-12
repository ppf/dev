package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func withRulesCallerScope(t *testing.T, canReadAll bool, ownProject string) {
	t.Helper()
	old := rulesCallerScope
	rulesCallerScope = func(*tmux.Client) (bool, string, error) {
		return canReadAll, ownProject, nil
	}
	t.Cleanup(func() { rulesCallerScope = old })
}

func sampleKindDoc(kindName, projects, name, extra string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("kind: " + kindName + "\n")
	b.WriteString("projects: " + projects + "\n")
	b.WriteString("---\n")
	b.WriteString("# " + name + "\n")
	b.WriteString("Nowy rodzaj pytań do rozstrzygania z reguły.\n")
	for i, sec := range rules.KindSections {
		b.WriteString("\n## " + sec + "\n")
		if i == 0 && extra != "" {
			b.WriteString(extra + "\n")
		} else {
			b.WriteString("Opis: " + sec + ".\n")
		}
	}
	return b.String()
}

func writeTestKind(t *testing.T, rulesDir, filename, body string) string {
	t.Helper()
	dir := filepath.Join(rulesDir, rules.KindsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func setupLearningEnv(t *testing.T) (rulesDir, stateDir, socket string) {
	t.Helper()
	rulesDir, stateDir = setupRulesEnv(t)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CODEX_THREAD_ID", "")
	sock, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	return rulesDir, stateDir, sock
}

func TestRulesEvidenceCLI(t *testing.T) {
	_, _, socket := setupLearningEnv(t)
	alpha, err := todo.DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	own := alpha.WithJournalActor("boss:boss-alpha", "cli")
	userStore := alpha.WithJournalActor("user", "cli")
	now := time.Now().Add(-30 * time.Minute)
	opts := []string{"Retry (Recommended)", "Debug"}
	reason := todo.DecisionReason{Knew: "CI timeout", Why: "retry first", Basis: "agreed", Unless: "second fail"}

	// Case 1: decision rated disagree -> will reset before the streak.
	if _, err := own.Decide(todo.Item{Text: "Reset case?", Options: opts, Type: "local_check"}, reason, now); err != nil {
		t.Fatal(err)
	}
	recs, err := alpha.ReadDecisions(todo.DecisionReadOptions{}, now.Add(time.Minute))
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadDecisions: %+v, %v", recs, err)
	}
	if _, err := alpha.Rate(recs[0].Seq, "disagree", "bad call", "", "cli", nil, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Build 5-in-a-row streak: 3 user answers + 2 agree ratings + 1 unrated skipped.
	for i := 1; i <= 3; i++ {
		ts := now.Add(time.Duration(3+i) * time.Minute)
		q := fmt.Sprintf("User answer #%d?", i)
		id, err := own.Add(todo.Item{Text: q, Options: opts, Type: "local_check"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := userStore.AnswerPick(id, q, "Retry", "", "cli", 0, ts.Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	// Unrated decision (skipped).
	if _, err := own.Decide(todo.Item{Text: "Unrated?", Options: opts, Type: "local_check"}, reason, now.Add(8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Two decisions rated agree.
	for i := 1; i <= 2; i++ {
		ts := now.Add(time.Duration(9+i) * time.Minute)
		if _, err := own.Decide(todo.Item{Text: fmt.Sprintf("Agree #%d?", i), Options: opts, Type: "local_check"}, reason, ts); err != nil {
			t.Fatal(err)
		}
		all, err := alpha.ReadDecisions(todo.DecisionReadOptions{}, ts.Add(5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := alpha.Rate(all[0].Seq, "agree", "", "", "cli", nil, ts.Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	out, _, err := execute(t, "", "rules", "evidence", "--project", "alpha", "--type", "local_check")
	if err != nil {
		t.Fatalf("dev rules evidence: %v", err)
	}
	for _, want := range []string{"5/5 (3 user answers + 2 agree ratings)", "[MET]", "Skipped unrated decisions: 1", "Last reset:", "disagree"} {
		if !strings.Contains(out, want) {
			t.Errorf("evidence output missing %q:\n%s", want, out)
		}
	}

	jsonOut, _, err := execute(t, "", "rules", "evidence", "--project", "alpha", "--type", "local_check", "--json")
	if err != nil {
		t.Fatalf("dev rules evidence --json: %v", err)
	}
	var rep todo.StreakReport
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("unmarshal evidence JSON: %v\n%s", err, jsonOut)
	}
	if !rep.Met || rep.UserAnswers != 3 || rep.AgreeRatings != 2 || rep.SkippedUnrated != 1 {
		t.Fatalf("evidence JSON = %+v", rep)
	}
}

func TestRulesProposeAndApproveRevisionCLI(t *testing.T) {
	rulesDir, _, socket := setupLearningEnv(t)
	withTerminal(t, true)

	v1 := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek pierwotny.")
	vNarrow := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek zawężony: bez pilnych klientów.")
	vBroad := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek poszerzony po 5 przypadkach.")
	writeTestRule(t, rulesDir, "alpha", "1.md", v1)

	// Approve v1 first.
	if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err != nil {
		t.Fatalf("approve v1: %v", err)
	}

	// Settle a draft ask under rule #1, then rate disagree via CLI -> rule #1 pauses immediately.
	alpha, err := todo.DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	own := alpha.WithJournalActor("boss:boss-alpha", "cli")
	now := time.Now().Add(-20 * time.Minute)
	opts := []string{"Save draft (Recommended)", "Ask user"}
	id, err := own.Add(todo.Item{Text: "Draft to VIP?", Options: opts, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	reason := todo.DecisionReason{Knew: "reply ready", Why: "fits rule 1", Basis: "rule:1", Unless: "VIP client"}
	if _, err := alpha.SettleWithRule(id, "Draft to VIP?", "Save draft", reason, 1, func(todo.Item) bool { return false }, now.Add(time.Minute)); err != nil {
		t.Fatalf("SettleWithRule: %v", err)
	}
	recs, err := alpha.ReadDecisions(todo.DecisionReadOptions{}, now.Add(2*time.Minute))
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadDecisions: %+v, %v", recs, err)
	}
	if _, _, err := execute(t, "", "todo", "rate", "alpha", fmt.Sprintf("%d", recs[0].Seq), "disagree", "--why-not", "VIP clients need my review"); err != nil {
		t.Fatalf("dev todo rate disagree: %v", err)
	}

	// dev rules now shows rule #1 paused with the disagree reason.
	listOut, _, err := execute(t, "", "rules")
	if err != nil {
		t.Fatalf("dev rules: %v", err)
	}
	if !strings.Contains(listOut, "paused") || !strings.Contains(listOut, "VIP clients need my review") {
		t.Fatalf("dev rules should show paused + reason:\n%s", listOut)
	}

	// Unidentified agent (no tmux pane) and project boss cannot propose revisions.
	narrowFile := filepath.Join(t.TempDir(), "narrow.md")
	if err := os.WriteFile(narrowFile, []byte(vNarrow), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, "", "rules", "propose", "1", "--direction", "narrow", "--file", narrowFile); err == nil {
		t.Fatal("unidentified agent propose narrow should fail")
	}
	oldScope := rulesCallerScope
	rulesCallerScope = func(*tmux.Client) (bool, string, error) { return false, "alpha", nil }
	if _, _, err := execute(t, "", "rules", "propose", "1", "--direction", "narrow", "--file", narrowFile); err == nil || !strings.Contains(err.Error(), "only the user or the manager") {
		t.Fatalf("boss-alpha propose narrow: got %v, want manager/user refusal", err)
	}

	// Manager (agent) proposes narrowing revision -> allowed, stays inactive!
	rulesCallerScope = func(*tmux.Client) (bool, string, error) { return true, "", nil }
	propOut, _, err := execute(t, "", "rules", "propose", "1", "--direction", "narrow", "--file", narrowFile)
	rulesCallerScope = oldScope
	if err != nil {
		t.Fatalf("agent propose narrow: %v", err)
	}
	for _, want := range []string{"Staged narrow revision proposal", "VIP clients need my review", "-Warunek pierwotny.", "+Warunek zawężony: bez pilnych klientów.", "Inactive until approved"} {
		if !strings.Contains(propOut, want) {
			t.Errorf("propose output missing %q:\n%s", want, propOut)
		}
	}

	// Agent cannot approve the proposal!
	if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
		t.Fatalf("agent approve proposal: got %v, want agent refusal", err)
	}
	t.Setenv("CLAUDECODE", "")

	// dev rules show 1 displays paused state, disagree reason, and proposal diff.
	showOut, _, err := execute(t, "", "rules", "show", "1")
	if err != nil {
		t.Fatalf("show 1: %v", err)
	}
	for _, want := range []string{"State: paused", "VIP clients need my review", "Proposed revision (narrow", "-Warunek pierwotny.", "+Warunek zawężony: bez pilnych klientów."} {
		if !strings.Contains(showOut, want) {
			t.Errorf("show 1 missing %q:\n%s", want, showOut)
		}
	}

	// Without terminal or answering "no": refused and rule stays paused.
	withTerminal(t, false)
	if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err == nil || !strings.Contains(err.Error(), "without a terminal") {
		t.Fatalf("approve proposal without terminal: got %v", err)
	}
	withTerminal(t, true)
	if _, _, err := execute(t, "no\n", "rules", "approve", "1"); err == nil {
		t.Fatal("approve proposal with no should fail")
	}

	// User types "yes" in terminal -> proposal applied & rule becomes active!
	approveOut, _, err := execute(t, "yes\n", "rules", "approve", "1")
	if err != nil {
		t.Fatalf("approve proposal: %v", err)
	}
	if !strings.Contains(approveOut, "Approved proposed narrow revision for rule #1 (alpha).") {
		t.Errorf("approve output:\n%s", approveOut)
	}
	showOut, _, err = execute(t, "", "rules", "show", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(showOut, "State: active") || !strings.Contains(showOut, "Warunek zawężony: bez pilnych klientów.") {
		t.Errorf("show after approve:\n%s", showOut)
	}

	// Broadening with < 5 cases MUST be refused.
	broadFile := filepath.Join(t.TempDir(), "broad.md")
	if err := os.WriteFile(broadFile, []byte(vBroad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "", "rules", "propose", "1", "--direction", "broaden", "--file", broadFile); err == nil || !strings.Contains(err.Error(), "requires 5 qualifying cases") {
		t.Fatalf("broaden with <5 cases: got %v, want 5-case refusal", err)
	}

	// Add 5 consecutive user answers of type draft after the disagree rating -> broadening proposal succeeds!
	userStore := alpha.WithJournalActor("user", "cli")
	afterRate := time.Now().Add(time.Second)
	for i := 1; i <= 5; i++ {
		ts := afterRate.Add(time.Duration(i) * time.Second)
		q := fmt.Sprintf("Draft case #%d?", i)
		aid, err := own.Add(todo.Item{Text: q, Options: opts, Type: "draft"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := userStore.AnswerPick(aid, q, "Save draft", "", "cli", 0, ts.Add(500*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	bOut, _, err := execute(t, "", "rules", "propose", "1", "--direction", "broaden", "--file", broadFile)
	if err != nil {
		t.Fatalf("broaden with 5 cases: %v", err)
	}
	if !strings.Contains(bOut, "5/5 (5 user answers + 0 agree ratings)") {
		t.Errorf("broaden output missing breakdown:\n%s", bOut)
	}
}

func TestRulesCustomKindsCLI(t *testing.T) {
	rulesDir, _, socket := setupLearningEnv(t)
	withTerminal(t, true)

	// Write a forbidden kind "money" on disk and an unproposed kind "ci_retry" on disk.
	kindDoc := sampleKindDoc("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty.")
	ruleDoc := sampleRule("ci_retry", "Retry CI", "Ponawia CI po timeout.", "")
	writeTestKind(t, rulesDir, "ci_retry.md", kindDoc)
	writeTestKind(t, rulesDir, "money.md", sampleKindDoc("money", "alpha", "Zakupy", "Nie wolno."))
	writeTestRule(t, rulesDir, "alpha", "12.md", ruleDoc)

	// Hard refusal of approving a brand-new kind with zero journal cases / no staged proposal.
	if _, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry"); err == nil || !strings.Contains(err.Error(), "propose-kind ci_retry") {
		t.Fatalf("approve-kind without proposal: got %v, want propose-kind error", err)
	}

	// Hard refusal of forbidden kinds on approve-kind and propose-kind.
	for _, bad := range []string{"people", "money", "access_secrets", "irreversible", "new_scope", "taste", "permission", "other"} {
		if _, _, err := execute(t, "yes\n", "rules", "approve-kind", bad); err == nil {
			t.Errorf("approve-kind %q succeeded, want refusal", bad)
		}
	}

	// Build 5 qualifying cases outside existing kinds (untyped / "other") in alpha's journal,
	// plus 1 existing-kind ("local_check") case to verify propose-kind rejects existing-kind refs.
	alpha, err := todo.DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	own := alpha.WithJournalActor("boss:boss-alpha", "cli")
	userStore := alpha.WithJournalActor("user", "cli")
	baseNow := time.Now().Add(-30 * time.Minute)
	opts := []string{"Retry (Recommended)", "Debug"}

	// Existing built-in kind case (must be rejected as new-kind evidence).
	bid, err := own.Add(todo.Item{Text: "Builtin local check?", Options: opts, Type: "local_check"}, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := userStore.AnswerPick(bid, "Builtin local check?", "Retry", "", "cli", 0, baseNow.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	// 5 qualifying user answers outside existing kinds (Type: "other").
	for i := 1; i <= 5; i++ {
		ts := baseNow.Add(time.Duration(i) * time.Minute)
		q := fmt.Sprintf("CI timeout #%d?", i)
		aid, err := own.Add(todo.Item{Text: q, Options: opts, Type: "other"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := userStore.AnswerPick(aid, q, "Retry", "", "cli", 0, ts.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	allRecs, err := alpha.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, baseNow.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var otherRefs []string
	var builtinRef string
	for _, rec := range allRecs {
		ref := fmt.Sprintf("%s:%d", rec.Project, rec.Seq)
		switch rec.Type {
		case "local_check":
			builtinRef = ref
		case "other":
			otherRefs = append(otherRefs, ref)
		}
	}
	if len(otherRefs) != 5 || builtinRef == "" {
		t.Fatalf("expected 5 other refs and 1 builtin ref, got other=%v builtin=%q", otherRefs, builtinRef)
	}

	tmpDir := t.TempDir()
	kindFile := filepath.Join(tmpDir, "ci_retry.md")
	ruleFile := filepath.Join(tmpDir, "12.md")
	if err := os.WriteFile(kindFile, []byte(kindDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ruleFile, []byte(ruleDoc), 0o600); err != nil {
		t.Fatal(err)
	}

	// propose-kind rejects existing-kind ref and <5 refs.
	if _, _, err := execute(t, "", "rules", "propose-kind", "ci_retry", "--kind-file", kindFile, "--rule-file", ruleFile, "--rule-number", "12", "--refs", builtinRef+","+strings.Join(otherRefs[:4], ",")); err == nil || !strings.Contains(err.Error(), "outside existing kinds") {
		t.Fatalf("propose-kind with builtin ref: got %v, want outside existing kinds error", err)
	}
	if _, _, err := execute(t, "", "rules", "propose-kind", "ci_retry", "--kind-file", kindFile, "--rule-file", ruleFile, "--rule-number", "12", "--refs", strings.Join(otherRefs[:4], ",")); err == nil || !strings.Contains(err.Error(), "requires 5 qualifying cases") {
		t.Fatalf("propose-kind with 4 refs: got %v, want 5-case refusal", err)
	}

	// Manager proposes new kind + first rule #12 backed by 5 qualifying cases outside existing kinds.
	t.Setenv("CLAUDECODE", "1")
	oldScope := rulesCallerScope
	rulesCallerScope = func(*tmux.Client) (bool, string, error) { return true, "", nil }
	propOut, _, err := execute(t, "", "rules", "propose-kind", "ci_retry", "--kind-file", kindFile, "--rule-file", ruleFile, "--rule-number", "12", "--refs", strings.Join(otherRefs, ","))
	rulesCallerScope = oldScope
	t.Setenv("CLAUDECODE", "")
	if err != nil {
		t.Fatalf("propose-kind ci_retry: %v", err)
	}
	for _, want := range []string{"Staged custom kind proposal", "5/5 (5 user answers + 0 agree ratings)", "First rule (requires separate approval): #12 (alpha)", "dev rules approve-kind ci_retry", "dev rules approve 12"} {
		if !strings.Contains(propOut, want) {
			t.Errorf("propose-kind output missing %q:\n%s", want, propOut)
		}
	}

	// dev rules kinds lists ci_retry (waiting + proposed evidence) and money (invalid/forbidden).
	kindsOut, _, err := execute(t, "", "rules", "kinds")
	if err != nil {
		t.Fatalf("dev rules kinds: %v", err)
	}
	for _, want := range []string{"ci_retry", "waiting", "5/day", "proposed: 5/5", "rule #12", "money", "invalid"} {
		if !strings.Contains(kindsOut, want) {
			t.Errorf("dev rules kinds missing %q:\n%s", want, kindsOut)
		}
	}

	// Approving rule #12 BEFORE custom kind ci_retry is approved MUST fail.
	if _, _, err := execute(t, "yes\n", "rules", "approve", "12"); err == nil || !strings.Contains(err.Error(), "approve-kind ci_retry") {
		t.Fatalf("approve rule before kind approved: got %v, want kind approval error", err)
	}

	// Agent and non-terminal cannot approve-kind.
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry"); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
		t.Fatalf("agent approve-kind: got %v", err)
	}
	t.Setenv("CLAUDECODE", "")
	withTerminal(t, false)
	if _, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry"); err == nil || !strings.Contains(err.Error(), "without a terminal") {
		t.Fatalf("no-terminal approve-kind: got %v", err)
	}
	withTerminal(t, true)

	// User approves custom kind ci_retry -> surfaces evidence + first rule before prompt, approves ONLY the kind!
	approveKindOut, _, err := execute(t, "yes\n", "rules", "approve-kind", "ci_retry")
	if err != nil {
		t.Fatalf("approve-kind ci_retry: %v", err)
	}
	for _, want := range []string{"Evidence: 5/5 (5 user answers + 0 agree ratings)", "First rule (requires separate approval): #12 (alpha)", `Approved custom kind "ci_retry".`, "First rule #12 (alpha) is waiting for separate approval: dev rules approve 12"} {
		if !strings.Contains(approveKindOut, want) {
			t.Errorf("approve-kind output missing %q:\n%s", want, approveKindOut)
		}
	}
	// Rule #12 must still be waiting until separately approved.
	showBefore, _, err := execute(t, "", "rules", "show", "12")
	if err != nil || !strings.Contains(showBefore, "State: waiting") {
		t.Fatalf("rule #12 before separate approve = (%q, %v), want waiting", showBefore, err)
	}
	if _, _, err := execute(t, "yes\n", "rules", "approve", "12"); err != nil {
		t.Fatalf("approve rule #12: %v", err)
	}

	// Record a rule-settled decision under ci_retry so disable-kind lists it for review.
	now := time.Now().Add(-5 * time.Minute)
	id, err := own.Add(todo.Item{Text: "Retry timed-out build?", Options: opts, Type: "ci_retry"}, now)
	if err != nil {
		t.Fatal(err)
	}
	reason := todo.DecisionReason{Knew: "build timed out", Why: "fits rule 12", Basis: "rule:12", Unless: "compile error"}
	if _, err := alpha.SettleWithRule(id, "Retry timed-out build?", "Retry", reason, 12, func(todo.Item) bool { return false }, now.Add(time.Minute)); err != nil {
		t.Fatalf("SettleWithRule ci_retry: %v", err)
	}

	// The user's own answer, passed on by the manager, is no decision to review.
	relayed, err := own.Add(todo.Item{Text: "Retry flaky lint?", Options: opts, Type: "ci_retry"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := own.AnswerPick(relayed, "Retry flaky lint?", "Retry", "Retry", todo.ViaManager, 0, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	// Agent cannot disable-kind.
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, "", "rules", "disable-kind", "ci_retry"); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
		t.Fatalf("agent disable-kind: got %v", err)
	}
	t.Setenv("CLAUDECODE", "")

	// User runs disable-kind -> disables kind, stops rule #12, lists recent decision for review!
	disOut, _, err := execute(t, "", "rules", "disable-kind", "ci_retry")
	if err != nil {
		t.Fatalf("disable-kind ci_retry: %v", err)
	}
	for _, want := range []string{
		`Disabled custom kind "ci_retry"`,
		"approve-kind ci_retry",
		"Stopped rules (1): #12 (alpha)",
		"Recent decisions to review (1):",
		"Retry timed-out build?",
		"(rule #12)",
	} {
		if !strings.Contains(disOut, want) {
			t.Errorf("disable-kind output missing %q:\n%s", want, disOut)
		}
	}

	// Verify kind is disabled and rule #12 is paused; re-enabling requires fresh user approval.
	showKindOut, _, err := execute(t, "", "rules", "show-kind", "ci_retry")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(showKindOut, "State: disabled") {
		t.Errorf("show-kind after disable:\n%s", showKindOut)
	}
	showRuleOut, _, err := execute(t, "", "rules", "show", "12")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(showRuleOut, "State: paused") {
		t.Errorf("show rule #12 after disable-kind:\n%s", showRuleOut)
	}
}

func TestRulesProposeCallerScopeIsolation(t *testing.T) {
	rulesDir, _, socket := setupLearningEnv(t)
	withTerminal(t, true)

	v1 := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek 1.")
	vNarrow := sampleRule("draft", "Drafty", "Rozstrzyga drafty.", "Warunek 2.")
	writeTestRule(t, rulesDir, "alpha", "1.md", v1)
	writeTestRule(t, rulesDir, "_all", "2.md", v1)
	if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "yes\n", "rules", "approve", "2"); err != nil {
		t.Fatal(err)
	}

	// Record a decision in beta (with NO rule) rated disagree with a confidential reason.
	beta, err := todo.DecisionStore("beta", socket)
	if err != nil {
		t.Fatal(err)
	}
	ownBeta := beta.WithJournalActor("boss:boss-beta", "cli")
	now := time.Now().Add(-15 * time.Minute)
	if _, err := ownBeta.Decide(
		todo.Item{Text: "Beta internal?", Options: []string{"Go (Recommended)", "Stop"}, Type: "local_check"},
		todo.DecisionReason{Knew: "beta ctx", Why: "ok", Basis: "beta plan", Unless: "blocked"},
		now,
	); err != nil {
		t.Fatal(err)
	}
	betaRecs, err := beta.ReadDecisions(todo.DecisionReadOptions{}, now.Add(time.Minute))
	if err != nil || len(betaRecs) != 1 {
		t.Fatalf("beta ReadDecisions: %+v, %v", betaRecs, err)
	}
	if _, err := beta.Rate(betaRecs[0].Seq, "disagree", "beta-secret-reason", "", "cli", nil, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	betaRef := fmt.Sprintf("beta:%d", betaRecs[0].Seq)

	narrowFile := filepath.Join(t.TempDir(), "narrow.md")
	if err := os.WriteFile(narrowFile, []byte(vNarrow), 0o600); err != nil {
		t.Fatal(err)
	}

	// boss-alpha MUST NOT be able to propose or disclose beta's disagree reason via rule #1 or _all rule #2.
	t.Setenv("CLAUDECODE", "1")
	withRulesCallerScope(t, false, "alpha")
	for _, ruleNum := range []string{"1", "2"} {
		out, _, err := execute(t, "", "rules", "propose", ruleNum, "--direction", "narrow", "--decision", betaRef, "--file", narrowFile)
		if err == nil {
			t.Fatalf("boss-alpha propose rule #%s with beta decision succeeded; output:\n%s", ruleNum, out)
		}
		if strings.Contains(out, "beta-secret-reason") || strings.Contains(err.Error(), "beta-secret-reason") {
			t.Fatalf("boss-alpha propose disclosed beta's disagree reason!")
		}
	}

	// Even manager cannot use a beta decision to narrow an alpha-scoped rule #1.
	withRulesCallerScope(t, true, "")
	if _, _, err := execute(t, "", "rules", "propose", "1", "--direction", "narrow", "--decision", betaRef, "--file", narrowFile); err == nil || !strings.Contains(err.Error(), "outside rule #1 scope") {
		t.Fatalf("manager narrow alpha rule with beta decision: got %v, want scope mismatch error", err)
	}
	// A disagree on a decision settled without the rule is no evidence against it.
	if _, _, err := execute(t, "", "rules", "propose", "2", "--direction", "narrow", "--decision", betaRef, "--file", narrowFile); err == nil || !strings.Contains(err.Error(), "not settled under rule #2") {
		t.Fatalf("manager narrow _all rule with rule-less decision: got %v, want not-settled-under-rule error", err)
	}
}

func TestRulesProposeBroadenRefsCannotSkipResetCLI(t *testing.T) {
	rulesDir, _, socket := setupLearningEnv(t)
	withTerminal(t, true)

	v1 := sampleRule("local_check", "Checks", "Sprawdzenia.", "Warunek 1.")
	vBroad := sampleRule("local_check", "Checks", "Sprawdzenia.", "Warunek poszerzony.")
	writeTestRule(t, rulesDir, "_all", "20.md", v1)
	if _, _, err := execute(t, "yes\n", "rules", "approve", "20"); err != nil {
		t.Fatal(err)
	}

	alpha, err := todo.DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	beta, err := todo.DecisionStore("beta", socket)
	if err != nil {
		t.Fatal(err)
	}
	ownAlpha := alpha.WithJournalActor("boss:boss-alpha", "cli")
	userAlpha := alpha.WithJournalActor("user", "cli")
	ownBeta := beta.WithJournalActor("boss:boss-beta", "cli")
	userBeta := beta.WithJournalActor("user", "cli")
	opts := []string{"Run (Recommended)", "Skip"}
	base := time.Now().Add(-20 * time.Minute)

	// 2 matching answers in alpha (t+1m, t+2m), then a different_pick reset in beta (t+3m), then 3 matching answers in alpha (t+4m..t+6m).
	for i := 1; i <= 2; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		q := fmt.Sprintf("Alpha #%d?", i)
		id, err := ownAlpha.Add(todo.Item{Text: q, Options: opts, Type: "local_check"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := userAlpha.AnswerPick(id, q, "Run", "", "cli", 0, ts.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	{
		ts := base.Add(3 * time.Minute)
		q := "Beta reset?"
		id, err := ownBeta.Add(todo.Item{Text: q, Options: opts, Type: "local_check"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := userBeta.AnswerPick(id, q, "Skip", "", "cli", 0, ts.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 3; i <= 5; i++ {
		ts := base.Add(time.Duration(i+1) * time.Minute)
		q := fmt.Sprintf("Alpha #%d?", i)
		id, err := ownAlpha.Add(todo.Item{Text: q, Options: opts, Type: "local_check"}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := userAlpha.AnswerPick(id, q, "Run", "", "cli", 0, ts.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	alphaRecs, err := alpha.ReadDecisions(todo.DecisionReadOptions{IncludeAnswers: true}, base.Add(10*time.Minute))
	if err != nil || len(alphaRecs) != 5 {
		t.Fatalf("alphaRecs = (%d, %v), want 5", len(alphaRecs), err)
	}
	var refs []string
	for _, r := range alphaRecs {
		refs = append(refs, fmt.Sprintf("%s:%d", r.Project, r.Seq))
	}

	broadFile := filepath.Join(t.TempDir(), "broad.md")
	if err := os.WriteFile(broadFile, []byte(vBroad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "", "rules", "propose", "20", "--direction", "broaden", "--refs", strings.Join(refs, ","), "--file", broadFile); err == nil || !strings.Contains(err.Error(), "reset by beta:") {
		t.Fatalf("broaden _all rule with refs skipping beta reset: got %v, want reset by beta error", err)
	}
}
