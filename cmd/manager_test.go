package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
)

func TestNeutralWakeEnvStripsAgentMarkers(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"TMUX=/tmp/tmux-501/default,123,0",
		"TMUX_PANE=%4",
		"CLAUDECODE=1",
		agent.MarkerEnv + "=claude",
		agent.OpenBotMarkerEnv + "=1",
		"XDG_STATE_HOME=/tmp/state",
	}
	got := neutralWakeEnv(base, "/tmp/custom-sock")
	joined := strings.Join(got, "\n")
	for _, banned := range []string{"TMUX_PANE=", "CLAUDECODE=", agent.MarkerEnv + "=", agent.OpenBotMarkerEnv + "="} {
		if strings.Contains(joined, banned) {
			t.Errorf("neutralWakeEnv kept %s:\n%s", banned, joined)
		}
	}
	if !strings.Contains(joined, "TMUX=/tmp/custom-sock,0,-1") {
		t.Errorf("neutralWakeEnv missing target socket:\n%s", joined)
	}
	if strings.Contains(joined, "/tmp/tmux-501/default") {
		t.Errorf("neutralWakeEnv kept old TMUX when socket override given:\n%s", joined)
	}
	// Without socket override, existing TMUX is preserved.
	kept := strings.Join(neutralWakeEnv(base, ""), "\n")
	if !strings.Contains(kept, "TMUX=/tmp/tmux-501/default,123,0") {
		t.Errorf("neutralWakeEnv dropped TMUX when socket empty:\n%s", kept)
	}
}

func TestManagerWakeDisabledViaConfigAndEnv(t *testing.T) {
	cfgDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv(managerAutoStartEnv, "")
	if err := os.MkdirAll(filepath.Join(cfgDir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "dev", "projects.toml"), []byte("manager_auto_start = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := execute(t, "", "manager", "wake", "--json", "--force")
	if err != nil {
		t.Fatalf("dev manager wake --json: %v %q", err, out)
	}
	var res managerwake.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if res.Outcome != managerwake.OutcomeDisabled {
		t.Fatalf("outcome = %q, want %q", res.Outcome, managerwake.OutcomeDisabled)
	}

	// Env opt-out overrides enabled projects.toml.
	if err := os.WriteFile(filepath.Join(cfgDir, "dev", "projects.toml"), []byte("manager_auto_start = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(managerAutoStartEnv, "0")
	out, _, err = execute(t, "", "manager", "wake", "--json", "--force")
	if err != nil {
		t.Fatalf("dev manager wake (env off): %v %q", err, out)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if res.Outcome != managerwake.OutcomeDisabled {
		t.Fatalf("outcome with env=0 = %q, want %q", res.Outcome, managerwake.OutcomeDisabled)
	}
}

func TestPageManagerSendOfflineTriggersWake(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(managerAutoStartEnv, "")

	var triggered bool
	var gotForce bool
	var gotReason string
	prev := managerWakeTrigger
	managerWakeTrigger = func(_ string, force bool, reason string) {
		triggered, gotForce, gotReason = true, force, reason
	}
	t.Cleanup(func() { managerWakeTrigger = prev })

	c := tmux.NewFake(func(args []string) (string, error) { return "", nil })
	clk := control.Clock{Now: func() time.Time { return time.Unix(1_700_000_000, 0) }}
	offline := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{}, errors.New("not running")
	}
	prompt := func(*tmux.Client, control.Clock, string, string) (bool, error) { return false, nil }
	dev := &openbot.Device{ID: "dev-1", Label: "Phone"}

	res, err := pageManagerSendWith(c, clk, offline, prompt, "msg-wake-1", "hello", nil, dev)
	if err != nil || res.State != inbox.UserSendQueued {
		t.Fatalf("offline send = (%+v, %v), want queued", res, err)
	}
	if !triggered || !gotForce || gotReason != "page-send" {
		t.Fatalf("wake trigger = (triggered=%v force=%v reason=%q), want (true, true, page-send)", triggered, gotForce, gotReason)
	}
}
