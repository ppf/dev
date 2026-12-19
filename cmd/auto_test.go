package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
)

func TestAutoCLIOnOffStatus(t *testing.T) {
	setupBotDecisionsCLI(t, `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["todo_answer"]
`)
	origTerm := hasTerminal
	hasTerminal = func() bool { return true }
	t.Cleanup(func() { hasTerminal = origTerm })

	// Refused in agent session.
	t.Setenv(agent.MarkerEnv, agent.Claude)
	if _, _, err := runRootCLI("", "auto", "on", "--for", "30m"); err == nil || !strings.Contains(err.Error(), "agent") {
		t.Fatalf("auto on in agent session = %v, want refusal", err)
	}
	t.Setenv(agent.MarkerEnv, "")

	// Refused outside terminal.
	hasTerminal = func() bool { return false }
	if _, _, err := runRootCLI("", "auto", "on", "--for", "30m"); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("auto on outside terminal = %v, want refusal", err)
	}
	hasTerminal = func() bool { return true }

	// Enable from terminal.
	out, _, err := runRootCLI("", "auto", "on", "--for", "45m", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("auto on: %v", err)
	}
	if !strings.Contains(out, "Auto Mode ON") || !strings.Contains(out, "bot-1") {
		t.Fatalf("auto on output = %q", out)
	}

	// Status --json reports active.
	out, _, err = runRootCLI("", "auto", "status", "--json")
	if err != nil {
		t.Fatalf("auto status --json: %v", err)
	}
	var st auto.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("unmarshal status: %v (%s)", err, out)
	}
	if !st.Enabled || !st.Active || st.BotID != "bot-1" || st.EnabledBy != "terminal" {
		t.Fatalf("status = %+v", st)
	}

	// Off disables and resets.
	out, _, err = runRootCLI("", "auto", "off")
	if err != nil {
		t.Fatalf("auto off: %v", err)
	}
	if !strings.Contains(out, "Auto Mode OFF") {
		t.Fatalf("auto off output = %q", out)
	}

	out, _, err = runRootCLI("", "auto", "status", "--json")
	if err != nil {
		t.Fatalf("auto status after off: %v", err)
	}
	st = auto.Status{}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatal(err)
	}
	if st.Enabled || st.Active || st.Consecutive != 0 {
		t.Fatalf("status after off = %+v", st)
	}

	// Expired state reports inactive.
	store, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enable(time.Millisecond, "bot-1", "terminal", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	out, _, err = runRootCLI("", "auto", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	st = auto.Status{}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatal(err)
	}
	if st.Active {
		t.Fatalf("expired status should have active=false: %+v", st)
	}
}

func TestResetAutoModeOnUserInterventionReportsErrors(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(os.Getenv("XDG_STATE_HOME")+"/dev", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.StatePath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	resetAutoModeOnUserIntervention(&warn, "boss-alpha", 1)
	if !strings.Contains(warn.String(), "fuse reset failed") {
		t.Fatalf("expected warning on fuse reset error, got %q", warn.String())
	}
}
