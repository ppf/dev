package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

func TestBotNotePendingOnce(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	withConfig(t, "bot_manager_agents = [\"manager\"]\n")
	withFakeTodoTmux(t, func(args []string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running on /tmp/tmux-test", Err: errors.New("exit status 1")}
	})
	args := []string{"bot", "note", "--by", "manager", "--request-id", "n1", "--text", "Skrót poranka."}
	out, _, err := execute(t, "", args...)
	if err != nil {
		t.Fatalf("send: %v %s", err, out)
	}
	type delivery struct {
		Delivery  string `json:"delivery"`
		Again     bool   `json:"again"`
		Committed bool   `json:"committed"`
	}
	var first delivery
	if err := json.Unmarshal([]byte(out), &first); err != nil {
		t.Fatal(err)
	}
	if first.Delivery != "pending" || first.Again || !first.Committed {
		t.Fatalf("first = %+v", first)
	}
	out, _, err = execute(t, "", args...)
	if err != nil {
		t.Fatalf("retry: %v %s", err, out)
	}
	var second delivery
	if err := json.Unmarshal([]byte(out), &second); err != nil {
		t.Fatal(err)
	}
	if second.Delivery != "pending" || !second.Again {
		t.Fatalf("retry = %+v", second)
	}
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	path, err := inbox.PendingPath(socket, inbox.Manager)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var notes []inbox.Note
	if err := json.Unmarshal(data, &notes); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Kind != inbox.BotNote || !strings.Contains(notes[0].Text, "Skrót poranka.") || !strings.Contains(notes[0].Text, "Not the user's order") {
		t.Fatalf("notes = %+v", notes)
	}
}

func TestBotNoteRefusesOthers(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	withConfig(t, "bot_manager_agents = [\"manager\"]\n")
	out, _, err := execute(t, "", "bot", "note", "--by", "Planista", "--request-id", "n1", "--text", "Nie.")
	if got := botErr(t, out, err, 3); !strings.Contains(got, "bot_manager_agents") {
		t.Fatalf("error %q", got)
	}
	out, _, err = execute(t, "", "bot", "note", "--by", "manager", "--request-id", "n1", "--text", "linia\n")
	if got := botErr(t, out, err, 2); !strings.Contains(got, "control") {
		t.Fatalf("error %q", got)
	}
}

func TestOpenBotManagerStartGate(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	withConfig(t, "bot_manager_agents = [\"manager\"]\n")
	out, _, err := execute(t, "", "boss")
	if err == nil || exitCode(err) != 3 || !strings.Contains(err.Error(), "only use dev bot") || out != "" {
		t.Fatalf("bare boss: stdout %q, %v", out, err)
	}
	out, _, err = execute(t, "", "boss", "app")
	if err == nil || exitCode(err) != 3 || !strings.Contains(err.Error(), "only use dev bot") {
		t.Fatalf("project boss: stdout %q, %v", out, err)
	}
	t.Setenv(botByEnv, "manager")
	out, _, err = execute(t, "", "boss", "app")
	if err == nil || exitCode(err) != 3 || !strings.Contains(err.Error(), "only use dev bot") {
		t.Fatalf("named project: stdout %q, %v", out, err)
	}
	out, _, err = execute(t, "", "boss")
	if err == nil || !strings.Contains(err.Error(), "not started from a test") || strings.Contains(err.Error(), "only use dev bot") || out != "" {
		t.Fatalf("allowed start: stdout %q, %v", out, err)
	}
	out, _, err = execute(t, "", "boss", "manager")
	if err == nil || !strings.Contains(err.Error(), "not started from a test") {
		t.Fatalf("boss manager: stdout %q, %v", out, err)
	}
}
