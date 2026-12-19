package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/rules"
)

func sampleRule(ruleType, name, summary, extra string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("type: " + ruleType + "\n")
	b.WriteString("pick: recommended\n")
	b.WriteString("---\n")
	b.WriteString("# " + name + "\n")
	b.WriteString(summary + "\n")
	for i, sec := range rules.Sections {
		b.WriteString("\n## " + sec + "\n")
		if i == 0 && extra != "" {
			b.WriteString(extra + "\n")
		} else {
			b.WriteString("Opis: " + sec + ".\n")
		}
	}
	return b.String()
}

func setupRulesEnv(t *testing.T) (rulesDir, stateDir string) {
	t.Helper()
	cfg := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	t.Setenv("OPENBOT_AGENT_PROCESS", "")
	t.Setenv("DEV_BOT_PROCESS", "")
	return filepath.Join(cfg, "dev", "decisions"), filepath.Join(state, "dev")
}

func writeTestRule(t *testing.T, rulesDir, scope, name, body string) string {
	t.Helper()
	dir := filepath.Join(rulesDir, scope)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func withTerminal(t *testing.T, on bool) {
	t.Helper()
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	hasTerminal = func() bool { return on }
	origWidth := routineWidth
	t.Cleanup(func() { routineWidth = origWidth })
	routineWidth = func(out io.Writer) (int, bool) {
		width, known := origWidth(out)
		return width, known || on
	}
}

func TestRulesCLILifecycle(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	withTerminal(t, true)

	v1 := sampleRule("work_order", "Kolejność prac", "Rozstrzyga kolejność.", "Warunek pierwszy.")
	v2 := sampleRule("work_order", "Kolejność prac", "Rozstrzyga kolejność.", "Warunek zmieniony.")
	p1 := writeTestRule(t, rulesDir, "_all", "1.md", v1)
	writeTestRule(t, rulesDir, "alpha", "2.md", sampleRule("local_check", "Testy", "Powtórzenie testów.", ""))
	writeTestRule(t, rulesDir, "beta", "3.md", sampleRule("draft", "Drafty", "Zatwierdzanie draftów.", ""))

	// 1. List shows waiting rules; --project filters to project + _all.
	out, _, err := execute(t, "", "rules")
	if err != nil {
		t.Fatalf("dev rules: %v", err)
	}
	for _, want := range []string{"_all", "alpha", "beta", "waiting", "work_order", "local_check", "draft"} {
		if !strings.Contains(out, want) {
			t.Errorf("dev rules output missing %q:\n%s", want, out)
		}
	}

	out, _, err = execute(t, "", "rules", "--project", "alpha")
	if err != nil {
		t.Fatalf("dev rules --project alpha: %v", err)
	}
	if !strings.Contains(out, "alpha") || !strings.Contains(out, "_all") || strings.Contains(out, "beta") {
		t.Errorf("--project alpha filter wrong:\n%s", out)
	}

	// JSON list output.
	jsonOut, _, err := execute(t, "", "rules", "--project", "alpha", "--json")
	if err != nil {
		t.Fatalf("dev rules --json: %v", err)
	}
	var items []struct {
		Number int         `json:"number"`
		Scope  string      `json:"scope"`
		Name   string      `json:"name"`
		Type   string      `json:"type"`
		State  rules.State `json:"state"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &items); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, jsonOut)
	}
	if len(items) != 2 || items[0].Number != 1 || items[0].State != rules.StateWaiting || items[1].Number != 2 {
		t.Fatalf("unexpected json items: %+v", items)
	}

	// 2. Approve rejects "y" / "no" / empty, accepts "yes".
	for _, bad := range []string{"", "y\n", "no\n"} {
		if _, _, err := execute(t, bad, "rules", "approve", "1"); err == nil {
			t.Fatalf("approve with %q should fail", bad)
		}
	}
	out, _, err = execute(t, "yes\n", "rules", "approve", "1")
	if err != nil {
		t.Fatalf("approve 1: %v", err)
	}
	if !strings.Contains(out, "Warunek pierwszy.") || !strings.Contains(out, "Approved rule #1 (_all).") {
		t.Errorf("approve output:\n%s", out)
	}

	// State is now active.
	out, _, err = execute(t, "", "rules", "show", "1")
	if err != nil {
		t.Fatalf("show 1: %v", err)
	}
	if !strings.Contains(out, "State: active") || !strings.Contains(out, "Approved:") {
		t.Errorf("show active:\n%s", out)
	}

	// 3. Edit file -> changed; show prints diff; approve prints diff.
	if err := os.WriteFile(p1, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = execute(t, "", "rules", "show", "1")
	if err != nil {
		t.Fatalf("show changed 1: %v", err)
	}
	if !strings.Contains(out, "State: changed") || !strings.Contains(out, "-Warunek pierwszy.") || !strings.Contains(out, "+Warunek zmieniony.") {
		t.Errorf("show changed missing diff:\n%s", out)
	}

	// Approve on changed shows diff (not full text only); cancel with "no" leaves it changed.
	out, _, err = execute(t, "no\n", "rules", "approve", "1")
	if err == nil {
		t.Fatal("approve with no should error")
	}
	if !strings.Contains(out, "-Warunek pierwszy.") || !strings.Contains(out, "+Warunek zmieniony.") {
		t.Errorf("approve changed should show diff:\n%s", out)
	}

	// 4. Approve v2 from changed -> active with v2 stored; restoring v1 then becomes changed.
	out, _, err = execute(t, "yes\n", "rules", "approve", "1")
	if err != nil {
		t.Fatalf("approve changed v2: %v", err)
	}
	if !strings.Contains(out, "+Warunek zmieniony.") || !strings.Contains(out, "Approved rule #1 (_all).") {
		t.Errorf("approve v2 output:\n%s", out)
	}
	jsonShow, _, err := execute(t, "", "rules", "show", "1", "--json")
	if err != nil {
		t.Fatalf("show --json after v2 approve: %v", err)
	}
	var detail struct {
		State          rules.State `json:"state"`
		ApprovedSHA256 string      `json:"approved_sha256"`
		ApprovedText   string      `json:"approved_text"`
	}
	if err := json.Unmarshal([]byte(jsonShow), &detail); err != nil {
		t.Fatalf("unmarshal show --json: %v", err)
	}
	if detail.State != rules.StateActive || detail.ApprovedSHA256 != rules.SHA256Hex([]byte(v2)) || detail.ApprovedText != v2 {
		t.Fatalf("stored v2 mismatch: %+v", detail)
	}
	if err := os.WriteFile(p1, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = execute(t, "", "rules", "show", "1")
	if err != nil || !strings.Contains(out, "State: changed") {
		t.Fatalf("restoring v1 after v2 approval should be changed: %q, %v", out, err)
	}

	// Putting exact approved bytes (v2) back makes it active again.
	if err := os.WriteFile(p1, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = execute(t, "", "rules", "show", "1")
	if err != nil || !strings.Contains(out, "State: active") {
		t.Fatalf("reverted rule should be active: %q, %v", out, err)
	}

	// 5. Withdraw needs no terminal and no question.
	withTerminal(t, false)
	out, _, err = execute(t, "", "rules", "withdraw", "1")
	if err != nil {
		t.Fatalf("withdraw 1: %v", err)
	}
	if !strings.Contains(out, "Withdrew approval for rule #1 (_all).") {
		t.Errorf("withdraw output = %q", out)
	}
	out, _, err = execute(t, "", "rules", "show", "1")
	if err != nil || !strings.Contains(out, "State: withdrawn") {
		t.Fatalf("withdrawn show = %q, %v", out, err)
	}
}

func TestRulesAgentAndTerminalGuards(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	v1 := sampleRule("local_check", "Test", "Zdanie.", "")
	writeTestRule(t, rulesDir, "_all", "1.md", v1)

	// Approve requires terminal even when not in agent.
	withTerminal(t, false)
	if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("approve without terminal: err = %v, want terminal refusal", err)
	}

	// Agents may read list and show, but cannot approve or withdraw.
	withTerminal(t, true)
	for _, env := range []struct{ key, val string }{
		{"CLAUDECODE", "1"},
		{agent.MarkerEnv, agent.Codex},
		{agent.MarkerEnv, agent.Agy},
		{"CODEX_THREAD_ID", "01a2880b"},
		{"CODEX_SANDBOX", "seatbelt"},
		{"ANTIGRAVITY_AGENT", "1"},
	} {
		t.Run(env.key+"="+env.val, func(t *testing.T) {
			t.Setenv("CLAUDECODE", "")
			t.Setenv(agent.MarkerEnv, "")
			t.Setenv(env.key, env.val)

			if _, _, err := execute(t, "", "rules"); err != nil {
				t.Errorf("agent should read dev rules: %v", err)
			}
			if _, _, err := execute(t, "", "rules", "show", "1"); err != nil {
				t.Errorf("agent should read dev rules show: %v", err)
			}
			if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err == nil || !strings.Contains(err.Error(), "agent's session") {
				t.Errorf("agent approve err = %v, want agent refusal", err)
			}
			if _, _, err := execute(t, "", "rules", "withdraw", "1"); err == nil || !strings.Contains(err.Error(), "agent's session") {
				t.Errorf("agent withdraw err = %v, want agent refusal", err)
			}
		})
	}
}

// mutatingReader runs onRead right before delivering data, simulating a file edit while awaiting confirmation.
type mutatingReader struct {
	onRead func()
	r      io.Reader
	done   bool
}

func (m *mutatingReader) Read(p []byte) (int, error) {
	if !m.done {
		m.done = true
		m.onRead()
	}
	return m.r.Read(p)
}

func TestRulesApproveRefusesFileChangedDuringPrompt(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	withTerminal(t, true)

	v1 := sampleRule("work_order", "Reguła", "Zdanie.", "Oryginał.")
	v2 := sampleRule("work_order", "Reguła", "Zdanie.", "Podmienione w trakcie.")
	p := writeTestRule(t, rulesDir, "_all", "1.md", v1)

	var out, errOut bytes.Buffer
	root := newRootCmd()
	root.SetArgs([]string{"rules", "approve", "1"})
	root.SetIn(&mutatingReader{
		onRead: func() {
			_ = os.WriteFile(p, []byte(v2), 0o644)
		},
		r: strings.NewReader("yes\n"),
	})
	root.SetOut(&out)
	root.SetErr(&errOut)
	t.Setenv("TMUX", "")
	t.Setenv("DEV_NO_SERVE", "1")

	err := root.Execute()
	if !errors.Is(err, rules.ErrChanged) {
		t.Fatalf("approve after mid-prompt edit: err = %v, want ErrChanged", err)
	}
	// Rule must remain waiting.
	showOut, _, serr := execute(t, "", "rules", "show", "1")
	if serr != nil || !strings.Contains(showOut, "State: waiting") {
		t.Fatalf("rule should stay waiting after refused approve: %q, %v", showOut, serr)
	}
}

func TestRulesFailClosedOnDamagedApprovalsCLI(t *testing.T) {
	rulesDir, stateDir := setupRulesEnv(t)
	withTerminal(t, true)
	writeTestRule(t, rulesDir, "_all", "1.md", sampleRule("local_check", "Test", "Zdanie.", ""))

	approvals := filepath.Join(stateDir, "rules", "approvals.jsonl")
	if err := os.MkdirAll(filepath.Dir(approvals), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(approvals, []byte("corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"rules"},
		{"rules", "--json"},
		{"rules", "show", "1"},
		{"rules", "approve", "1"},
		{"rules", "withdraw", "1"},
	} {
		_, _, err := execute(t, "yes\n", args...)
		if !errors.Is(err, rules.ErrApprovals) {
			t.Errorf("dev %v: err = %v, want ErrApprovals", args, err)
		}
	}
}

func TestRulesHelpStatesLimitAndReservedName(t *testing.T) {
	out, _, err := execute(t, "", "rules", "--help")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "one user account") || !strings.Contains(out, "approvals file") {
		t.Errorf("help text missing account limit:\n%s", out)
	}

	// Verify `rules` is reserved as a subcommand name.
	withConfig(t, "[[project]]\nname = \"rules\"\npath = \"/x\"\n")
	if _, _, err := execute(t, "", "list"); err == nil || !strings.Contains(err.Error(), "clashes with a subcommand") {
		t.Errorf("project named rules: err = %v, want subcommand clash", err)
	}
}

func TestRulesShowWithholdsSecret(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	token := "ghp_0123456789abcde" + "fghij0123456789abcd"
	writeTestRule(t, rulesDir, "_all", "1.md", sampleRule("work_order", "Sekret", "Zdanie.", "Hasło "+token))

	for _, args := range [][]string{{"rules", "show", "1"}, {"rules", "show", "1", "--json"}} {
		out, errOut, err := execute(t, "", args...)
		if err != nil {
			t.Fatalf("dev %v: %v", args, err)
		}
		if !strings.Contains(out, "invalid") || !strings.Contains(out, "rule contains a GitHub token") {
			t.Errorf("dev %v missing secret error:\n%s", args, out)
		}
		if strings.Contains(out, token) || strings.Contains(errOut, token) {
			t.Errorf("dev %v leaked secret token in output", args)
		}
	}
}

func TestRulesTerminalControlCharsRejectedAndEscaped(t *testing.T) {
	rulesDir, _ := setupRulesEnv(t)
	withTerminal(t, true)
	writeTestRule(t, rulesDir, "_all", "1.md", sampleRule("work_order", "Nazwa\x1b[2K", "Zdanie.", "ukryty\rwidoczny"))

	if _, _, err := execute(t, "yes\n", "rules", "approve", "1"); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("approve control-char rule: err = %v, want invalid", err)
	}
	out, _, err := execute(t, "", "rules", "show", "1")
	if err != nil {
		t.Fatalf("show control-char rule: %v", err)
	}
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\r') {
		t.Fatalf("show emitted raw control characters:\n%q", out)
	}
	if !strings.Contains(out, `\x1b`) || !strings.Contains(out, `\r`) {
		t.Fatalf("show did not render control characters visibly:\n%s", out)
	}
}
