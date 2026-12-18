package routines

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

func TestApproval(t *testing.T) {
	for _, key := range []string{"CLAUDECODE", agent.MarkerEnv, agent.CodexManagerEnv, "OPENBOT_AGENT_PROCESS", agent.BotMarkerEnv} {
		t.Setenv(key, "")
	}
	s := Store{filepath.Join(t.TempDir(), "routines.toml"), t.TempDir()}
	data, err := os.ReadFile("testdata/thursday.toml")
	if err != nil {
		t.Fatal(err)
	}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(s.ConfigPath, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	get := func(state string) Entry {
		t.Helper()
		e, err := s.Find("thursday")
		if err != nil || e.State != state {
			t.Fatalf("expected %s, got %s: %v", state, e.State, err)
		}
		return e
	}
	original := string(data)
	write(original)
	shown := get("waiting")
	write(strings.Replace(original, "500", "501", 1))
	if s.Approve(shown) == nil {
		t.Fatal("approved stale prompt")
	}
	write(original)
	if err := s.Approve(shown); err != nil {
		t.Fatal(err)
	}
	write(original + "\n# comment\n" + strings.Replace(original, "thursday", "another", 1))
	get("approved")
	write(original + "effort = \"high\"\n")
	get("changed")
	for field, changed := range map[string]string{
		"Thu": "Fri", "09:00": "09:01", "opus": "sonnet", "500": "501",
		"Report": "List", "Ask": "Tell", "claude": "agy",
	} {
		write(strings.ReplaceAll(original, field, changed))
		get("changed")
	}
	edited := strings.ReplaceAll(original, "claude", "agy")
	write(edited)
	pending := get("changed")
	write("[broken")
	if err := s.Withdraw("thursday"); err != nil {
		t.Fatal(err)
	}
	write(edited)
	if s.Approve(pending) == nil {
		t.Fatal("stale prompt undid withdrawal")
	}
	write(original)
	if err := s.Approve(get("withdrawn")); err != nil {
		t.Fatal(err)
	}
	get("approved")
	path := filepath.Join(s.StateDir, approvals)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "false", "true", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if entries, err := s.List(); err == nil || len(entries) != 0 {
		t.Fatal("trusted damaged state")
	}
}

func TestApprovalGolden(t *testing.T) {
	s := Store{ConfigPath: "testdata/thursday.toml", StateDir: "testdata"}
	if e, err := s.Find("thursday"); err != nil || e.State != "approved" {
		t.Fatalf("stored approval: %s, %v", e.State, err)
	}
}
