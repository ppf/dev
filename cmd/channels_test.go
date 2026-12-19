package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/channels"
)

func setupChannelsEnv(t *testing.T, toml string) (cfgPath, stateDir string) {
	t.Helper()
	cfgRoot := t.TempDir()
	stateRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	t.Setenv("XDG_STATE_HOME", stateRoot)
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv("OPENBOT_AGENT_PROCESS", "")
	t.Setenv("DEV_BOT_PROCESS", "")
	cfgDir := filepath.Join(cfgRoot, "dev")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath = filepath.Join(cfgDir, "projects.toml")
	if err := os.WriteFile(cfgPath, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath, filepath.Join(stateRoot, "dev")
}

func TestChannelsCLILifecycle(t *testing.T) {
	v1 := `
[[project]]
name = "vitay"
path = "/vitay"
drafts = "własna skrzynka"
check_minutes = 30

[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sources = ["INBOX"]
sender_domains = ["orlen.pl"]
never_accounts = ["ORLEN"]
check = "maile z orlen.pl"
never = "skrzynka ORLEN"

[[project]]
name = "other"
path = "/other"

[[project.channel]]
name = "mock"
type = "fake"
check = "synthetic feed"
`
	cfgPath, stateDir := setupChannelsEnv(t, v1)
	withTerminal(t, true)

	// 1. List shows both channels waiting; --project filters to one project.
	out, _, err := execute(t, "", "channels")
	if err != nil {
		t.Fatalf("dev channels: %v", err)
	}
	for _, want := range []string{"vitay", "orlen-mail", "mail", "waiting", "30m", "other", "mock", "fake"} {
		if !strings.Contains(out, want) {
			t.Errorf("dev channels missing %q:\n%s", want, out)
		}
	}

	out, _, err = execute(t, "", "channels", "--project", "vitay")
	if err != nil {
		t.Fatalf("dev channels --project vitay: %v", err)
	}
	if !strings.Contains(out, "orlen-mail") || strings.Contains(out, "mock") {
		t.Errorf("--project vitay filter wrong:\n%s", out)
	}
	if _, _, err := execute(t, "", "channels", "--project", "nonexistent"); err == nil {
		t.Error("unknown --project should fail")
	}

	// 2. Approve rejects "", "y", "no"; accepts "yes" (testing both approve and enable alias).
	for _, bad := range []string{"", "y\n", "no\n"} {
		if _, _, err := execute(t, bad, "channels", "approve", "vitay", "orlen-mail"); err == nil {
			t.Fatalf("approve with %q should fail", bad)
		}
	}
	out, _, err = execute(t, "yes\n", "channels", "enable", "vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("dev channels enable: %v", err)
	}
	if !strings.Contains(out, "orlen.pl") || !strings.Contains(out, "Approved channel vitay/orlen-mail.") {
		t.Errorf("enable output:\n%s", out)
	}

	// 3. Changing check_minutes does NOT invalidate approval.
	v1Tuned := strings.Replace(v1, "check_minutes = 30", "check_minutes = 15", 1)
	if err := os.WriteFile(cfgPath, []byte(v1Tuned), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = execute(t, "", "channels", "--project", "vitay")
	if err != nil {
		t.Fatalf("dev channels after check_minutes tune: %v", err)
	}
	if !strings.Contains(out, "active") || !strings.Contains(out, "15m") {
		t.Errorf("check_minutes tune should keep active and show 15m:\n%s", out)
	}

	// 4. Write runtime state (last check, result, warning) and verify CLI + JSON display.
	stateStore := channels.NewStateStore(filepath.Join(stateDir, "channels", "state.json"))
	now := time.Now().UTC().Truncate(time.Minute)
	if err := stateStore.Update(func(sf *channels.StateFile) error {
		cs := sf.Ensure("vitay", "orlen-mail")
		cs.RecordFailure(channels.StatusMailClosed, 1, now)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	out, _, err = execute(t, "", "channels", "--project", "vitay")
	if err != nil {
		t.Fatalf("dev channels with state: %v", err)
	}
	if !strings.Contains(out, "mail_closed") {
		t.Errorf("expected mail_closed in output:\n%s", out)
	}

	jsonOut, _, err := execute(t, "", "channels", "--project", "vitay", "--json")
	if err != nil {
		t.Fatalf("dev channels --json: %v", err)
	}
	var items []struct {
		Project      string         `json:"project"`
		Channel      string         `json:"channel"`
		State        channels.State `json:"state"`
		CheckMinutes int            `json:"check_minutes"`
		LastStatus   string         `json:"last_status"`
		WarnedStatus string         `json:"warned_status"`
		DailyLimit   int            `json:"daily_limit"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &items); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, jsonOut)
	}
	if len(items) != 1 || items[0].State != channels.StateActive || items[0].CheckMinutes != 15 ||
		items[0].LastStatus != channels.StatusMailClosed || items[0].WarnedStatus != channels.StatusMailClosed || items[0].DailyLimit != channels.DailyLimit {
		t.Fatalf("unexpected json items: %+v", items)
	}

	// 5. Changing channel scope invalidates approval -> changed; show & approve show diff.
	v2 := strings.Replace(v1Tuned, `sender_domains = ["orlen.pl"]`, `sender_domains = ["orlen.pl", "sii.pl"]`, 1)
	if err := os.WriteFile(cfgPath, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, err = execute(t, "", "channels", "show", "vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("show changed: %v", err)
	}
	if !strings.Contains(out, "State: changed") || !strings.Contains(out, `"sii.pl"`) {
		t.Errorf("show changed missing diff:\n%s", out)
	}

	out, _, err = execute(t, "yes\n", "channels", "approve", "vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("re-approve changed: %v", err)
	}
	if !strings.Contains(out, `"sii.pl"`) || !strings.Contains(out, "Approved channel vitay/orlen-mail.") {
		t.Errorf("re-approve output:\n%s", out)
	}

	// 6. Disable (withdraw alias) works without terminal or prompt.
	withTerminal(t, false)
	out, _, err = execute(t, "", "channels", "disable", "vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if !strings.Contains(out, "Withdrew approval for channel vitay/orlen-mail.") {
		t.Errorf("disable output = %q", out)
	}
	out, _, err = execute(t, "", "channels", "show", "vitay", "orlen-mail")
	if err != nil || !strings.Contains(out, "State: withdrawn") {
		t.Fatalf("show after disable = %q, %v", out, err)
	}
}

func TestChannelsAgentAndTerminalGuards(t *testing.T) {
	setupChannelsEnv(t, `
[[project]]
name = "alpha"
path = "/a"
[[project.channel]]
name = "feed"
type = "fake"
`)

	// Approve requires terminal even outside agents.
	withTerminal(t, false)
	if _, _, err := execute(t, "yes\n", "channels", "approve", "alpha", "feed"); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("approve without terminal err = %v, want terminal refusal", err)
	}

	// Agents may read list and show, but cannot approve/enable or withdraw/disable.
	withTerminal(t, true)
	for _, env := range []struct{ key, val string }{
		{"CLAUDECODE", "1"},
		{agent.MarkerEnv, agent.Codex},
		{agent.MarkerEnv, agent.Agy},
	} {
		t.Run(env.key+"="+env.val, func(t *testing.T) {
			t.Setenv("CLAUDECODE", "")
			t.Setenv(agent.MarkerEnv, "")
			t.Setenv(env.key, env.val)

			if _, _, err := execute(t, "", "channels"); err != nil {
				t.Errorf("agent should read dev channels: %v", err)
			}
			if _, _, err := execute(t, "", "channels", "show", "alpha", "feed"); err != nil {
				t.Errorf("agent should read dev channels show: %v", err)
			}
			for _, sub := range []string{"approve", "enable", "withdraw", "disable"} {
				if _, _, err := execute(t, "yes\n", "channels", sub, "alpha", "feed"); err == nil || !strings.Contains(err.Error(), "agent's session") {
					t.Errorf("agent %s err = %v, want agent refusal", sub, err)
				}
			}
		})
	}
}

func TestChannelsApproveRefusesConfigChangedDuringPrompt(t *testing.T) {
	v1 := `
[[project]]
name = "vitay"
path = "/vitay"
[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sender_domains = ["orlen.pl"]
`
	v2 := strings.Replace(v1, `sender_domains = ["orlen.pl"]`, `sender_domains = ["orlen.pl", "evil.example"]`, 1)
	cfgPath, _ := setupChannelsEnv(t, v1)
	withTerminal(t, true)

	var out, errOut bytes.Buffer
	root := newRootCmd()
	root.SetArgs([]string{"channels", "approve", "vitay", "orlen-mail"})
	root.SetIn(&mutatingReader{
		onRead: func() {
			_ = os.WriteFile(cfgPath, []byte(v2), 0o644)
		},
		r: strings.NewReader("yes\n"),
	})
	root.SetOut(&out)
	root.SetErr(&errOut)
	t.Setenv("TMUX", "")
	t.Setenv("DEV_NO_SERVE", "1")

	err := root.Execute()
	if !errors.Is(err, channels.ErrChanged) {
		t.Fatalf("approve after mid-prompt edit err = %v, want ErrChanged", err)
	}
	showOut, _, serr := execute(t, "", "channels", "show", "vitay", "orlen-mail")
	if serr != nil || !strings.Contains(showOut, "State: waiting") {
		t.Fatalf("channel should remain waiting after refused approve: %q, %v", showOut, serr)
	}
}

func TestChannelsFailClosedOnDamagedApprovalsCLI(t *testing.T) {
	_, stateDir := setupChannelsEnv(t, `
[[project]]
name = "alpha"
path = "/a"
[[project.channel]]
name = "feed"
type = "fake"
`)
	withTerminal(t, true)

	approvals := filepath.Join(stateDir, "channels", "approvals.jsonl")
	if err := os.MkdirAll(filepath.Dir(approvals), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(approvals, []byte("corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"channels"},
		{"channels", "--json"},
		{"channels", "show", "alpha", "feed"},
		{"channels", "approve", "alpha", "feed"},
		{"channels", "withdraw", "alpha", "feed"},
	} {
		_, _, err := execute(t, "yes\n", args...)
		if !errors.Is(err, channels.ErrApprovals) {
			t.Errorf("dev %v: err = %v, want ErrApprovals", args, err)
		}
	}
}

func TestChannelsHelpAndReservedName(t *testing.T) {
	out, _, err := execute(t, "", "channels", "--help")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "one user account") || !strings.Contains(out, "approvals file") {
		t.Errorf("help text missing account limit:\n%s", out)
	}

	// Verify `channels` is reserved as a subcommand name.
	withConfig(t, "[[project]]\nname = \"channels\"\npath = \"/x\"\n")
	if _, _, err := execute(t, "", "list"); err == nil || !strings.Contains(err.Error(), "clashes with a subcommand") {
		t.Errorf("project named channels: err = %v, want subcommand clash", err)
	}
}

func TestChannelsWithdrawSucceedsWithBrokenConfig(t *testing.T) {
	valid := `
[[project]]
name = "vitay"
path = "/vitay"
[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sender_domains = ["orlen.pl"]
`
	cfgPath, _ := setupChannelsEnv(t, valid)
	withTerminal(t, true)

	if _, _, err := execute(t, "yes\n", "channels", "approve", "vitay", "orlen-mail"); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// Introduce a TOML syntax error in projects.toml.
	if err := os.WriteFile(cfgPath, []byte("[[project]\nbroken toml\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Withdraw must still succeed independently of config parsing.
	withTerminal(t, false)
	out, _, err := execute(t, "", "channels", "withdraw", "vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("withdraw with broken config failed: %v", err)
	}
	if !strings.Contains(out, "Withdrew approval for channel vitay/orlen-mail.") {
		t.Errorf("withdraw output = %q", out)
	}

	// Repairing projects.toml must show the channel as withdrawn, NOT active.
	if err := os.WriteFile(cfgPath, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	showOut, _, err := execute(t, "", "channels", "show", "vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("show after repair: %v", err)
	}
	if !strings.Contains(showOut, "State: withdrawn") {
		t.Fatalf("channel should be withdrawn after config repair, got:\n%s", showOut)
	}
}

func TestChannelsRecoverCLIAndAgentGuard(t *testing.T) {
	_, stateDir := setupChannelsEnv(t, `
[[project]]
name = "vitay"
path = "/vitay"
[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sender_domains = ["orlen.pl"]
`)
	withTerminal(t, true)

	if _, _, err := execute(t, "yes\n", "channels", "approve", "vitay", "orlen-mail"); err != nil {
		t.Fatal(err)
	}
	headPath := filepath.Join(stateDir, "channels", "approvals.jsonl.head")
	headBefore, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "", "channels", "withdraw", "vitay", "orlen-mail"); err != nil {
		t.Fatal(err)
	}
	// Simulate crash before head update.
	if err := os.WriteFile(headPath, headBefore, 0o600); err != nil {
		t.Fatal(err)
	}

	// Agent cannot run recover.
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, "", "channels", "recover"); err == nil || !strings.Contains(err.Error(), "agent's session") {
		t.Fatalf("agent recover err = %v, want agent refusal", err)
	}
	t.Setenv("CLAUDECODE", "")

	// User runs recover -> seals interrupted withdrawal, preserving withdrawn state.
	out, _, err := execute(t, "", "channels", "recover")
	if err != nil {
		t.Fatalf("dev channels recover: %v", err)
	}
	if !strings.Contains(out, "withdrawals preserved") {
		t.Errorf("recover output = %q", out)
	}
	showOut, _, err := execute(t, "", "channels", "show", "vitay", "orlen-mail")
	if err != nil || !strings.Contains(showOut, "State: withdrawn") {
		t.Fatalf("after recover show = %q, %v; want withdrawn", showOut, err)
	}
}

// Only an empty Claude pool holds a channel's delivery back: a low or unknown one doesn't.
func TestClaudeOut(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	withConfig(t, "")
	for week, want := range map[string]bool{"0": true, "1": false, "9": false, "10": false, "": false} {
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		if week != "" {
			now := time.Now()
			if err := os.MkdirAll(filepath.Join(state, "dev"), 0o700); err != nil {
				t.Fatal(err)
			}
			limits := fmt.Sprintf(`{"":{"week":{"remaining_pct":%s,"reset_at":%q,"at":%q,"source":"claude-statusline"}}}`,
				week, now.Add(time.Hour).Format(time.RFC3339), now.Format(time.RFC3339))
			if err := os.WriteFile(filepath.Join(state, "dev", "claude-limits.json"), []byte(limits), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := claudeOut(context.Background()); got != want {
			t.Errorf("week %q: out = %v, want %v", week, got, want)
		}
	}
}
