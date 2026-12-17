package cmd

import (
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

// useBotMarker makes the caller a bot by marker alone, outside any dev agent's session.
func useBotMarker(t *testing.T, marker string) {
	t.Helper()
	for _, k := range []string{"CLAUDECODE", agent.MarkerEnv, agent.OpenBotMarkerEnv, agent.BotMarkerEnv} {
		t.Setenv(k, "")
	}
	t.Setenv(marker, "1")
}

// Every bot-only command: DEV_BOT_PROCESS opens it outside a dev agent's session, projects.toml deciding the rest; no
// marker, or DEV_BOT_PROCESS in a dev agent's session, is refused; OPENBOT_AGENT_PROCESS opens it, also there.
func TestBotCallerGate(t *testing.T) {
	botDoneEnv(t, nil, nil)
	withConfig(t, botDoneConfig+`
[[project]]
name = "scoped"
path = "/tmp/scoped"
bot_todo = true
bot_todo_agents = ["Planner"]
`)
	commands := []struct {
		args []string
		past string // the refusal after the gate, "" for none with exit 3
	}{
		{[]string{"bot", "todo", "add", "dev", "Title", "--by", "Planista", "--details", "d"}, `bot_todo is off for project "dev"`},
		{[]string{"bot", "todo", "add", "scoped", "Title", "--by", "Planner", "--details", "d"}, "old key bot_todo_agents"},
		{[]string{"bot", "todo", "add", "manager", "Title", "--by", "Planista", "--details", "d"}, "manager list is not open"},
		{[]string{"bot", "todo", "done", "1", "--list", "boss-dev", "--by", "Nikt", "--text", "x", "--reason", "stale now"}, "no list boss-dev"},
		{[]string{"bot", "todo", "done", "1", "--list", "Manager", "--by", "Czyściciel", "--text", "x", "--reason", "stale now"}, "manager's list"},
		{[]string{"bot", "todo", "cards", "--by", "Nikt"}, "old key bot_todo_agents"},
		{[]string{"bot", "todo", "lists", "--by", "Nikt"}, ""},
		{[]string{"bot", "triage", "send", "--by", "Nikt", "--request-id", "r", "--input", "-"}, ""},
		{[]string{"bot", "triage", "list", "--by", "Nikt"}, ""},
		{[]string{"bot", "triage", "get", "tb1", "--by", "Nikt"}, "no triage batch"},
	}
	for _, env := range []struct {
		name               string
		openBot, bot       string
		claudeCode, marker string
		want               string // "" for past
	}{
		{"no marker", "", "", "", "", "requires a bot caller (DEV_BOT_PROCESS set)"},
		{"bot marker", "", "1", "", "", ""},
		{"bot marker in Claude Code", "", "1", "1", "", "is not for dev agents"},
		{"bot marker in a dev agent", "", "1", "", agent.Codex, "is not for dev agents"},
		{"OpenBot marker", "1", "", "", "", ""},
		{"OpenBot marker in Claude Code", "1", "", "1", "", ""},
		{"OpenBot marker in a dev agent", "1", "", "", agent.Codex, ""},
	} {
		for _, c := range commands {
			t.Run(env.name+"/"+strings.Join(c.args[:3], " "), func(t *testing.T) {
				t.Setenv(agent.OpenBotMarkerEnv, env.openBot)
				t.Setenv(agent.BotMarkerEnv, env.bot)
				t.Setenv("CLAUDECODE", env.claudeCode)
				t.Setenv(agent.MarkerEnv, env.marker)
				want := env.want
				if want == "" {
					want = c.past
				}
				out, _, err := execute(t, "", c.args...)
				if want == "" {
					if exitCode(err) == 3 {
						t.Errorf("%v: refused past the gate: %v", c.args, err)
					}
					return
				}
				if got := botErr(t, out, err, 3); !strings.Contains(got, want) {
					t.Errorf("%v: error %q, want %q", c.args, got, want)
				}
			})
		}
	}
}

// DEV_BOT_PROCESS counts as an agent, and limits its caller to dev bot and the reads OpenBot's marker allows.
func TestBotMarkerLimitsRoot(t *testing.T) {
	withConfig(t, projectsTOML)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	useBotMarker(t, agent.BotMarkerEnv)
	if !agent.InAgent() || !agent.InBot() {
		t.Fatal("DEV_BOT_PROCESS must count as an agent and a bot")
	}
	for _, args := range [][]string{{"todo", "done", "1"}, {"todo", "add", "x"}, {"list"}, {"todo", "--bad"}} {
		out, stderr, err := execute(t, "", args...)
		if err == nil || exitCode(err) != 3 || !strings.Contains(err.Error(), errOpenBotAccess.Error()) || out != "" || stderr != "" {
			t.Errorf("%v: stdout %q, stderr %q, error %v, want exit 3 with the bot access error", args, out, stderr, err)
		}
	}
	// A dev agent carrying the marker gets the same limit: fail closed.
	t.Setenv("CLAUDECODE", "1")
	if out, _, err := execute(t, "", "list"); err == nil || exitCode(err) != 3 || !strings.Contains(err.Error(), errOpenBotAccess.Error()) || out != "" {
		t.Errorf("list in Claude Code with the marker: stdout %q, error %v, want exit 3 with the bot access error", out, err)
	}
	t.Setenv("CLAUDECODE", "")
	t.Setenv("TMUX_PANE", "%999999")
	for _, args := range [][]string{{"state", "working"}, {"statusline"}, {"--version"}} {
		if out, stderr, err := execute(t, "ignored", args...); err != nil || stderr != "" || (args[0] != "--version" && out != "") {
			t.Errorf("%v: stdout %q, stderr %q, error %v, want a quiet exit 0", args, out, stderr, err)
		}
	}
}
