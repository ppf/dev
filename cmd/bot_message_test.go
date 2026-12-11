package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

func TestOpenBotMessageCLIValidation(t *testing.T) {
	for _, tt := range []struct {
		mark string
		code int
		want string
		args []string
	}{
		{"", 3, "require OPENBOT_AGENT_PROCESS", []string{"bot", "message", "trial", "--text", "hi", "--request-id", "one"}},
		{"", 3, "require OPENBOT_AGENT_PROCESS", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", "yes"}},
		{"1", 2, "relay requires --ask", []string{"bot", "relay", "trial", "--pick", "Yes", "--quote", "yes"}},
		{"1", 2, "--quote: empty", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", " \n"}},
		{"1", 2, "--quote: empty", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", "-"}},
		{"1", 2, "--pick: empty", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--quote", "yes"}},
		{"1", 2, "--why: empty", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", "yes", "--why", ""}},
		{"1", 2, "control characters", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", "\x1b[2J"}},
		{"1", 2, "invalid argument", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "-1", "--pick", "Yes", "--quote", "yes"}},
		{"1", 2, "new non-FYI proposal", []string{"bot", "message", "trial", "--quote", "hi", "--fyi", "--request-id", "one"}},
		{"1", 2, "--request-id is required", []string{"bot", "reply", "trial", "m1", "--text", "hi"}},
		{"", 2, "require --json and --request-id", []string{"agent", "message", "bot:openbot-manager", "hi", "--json"}},
		{"", 2, "flag needs an argument: --request-id", []string{"agent", "reply", "m1", "hi", "--json", "--request-id"}},
		{"", 2, "--done is unavailable", []string{"agent", "reply", "m1", "hi", "--more", "--done", "--json", "--request-id", "one"}},
		{"1", 3, "bot callers may only use dev bot", []string{"agent", "message", "bot:openbot-manager", "hi", "--json", "--request-id", "one"}},
	} {
		t.Setenv(agent.OpenBotMarkerEnv, tt.mark)
		out, _, err := execute(t, "", tt.args...)
		if err == nil || exitCode(err) != tt.code || !json.Valid([]byte(out)) || strings.Count(out, "\n") != 1 ||
			!strings.Contains(out, `"committed":false`) || !strings.Contains(out, tt.want) {
			t.Errorf("%v: stdout %q, error %v, want exit %d with a JSON error containing %q", tt.args, out, err, tt.code, tt.want)
		}
	}
}

// The neutral bot marker opens no message, reply or relay: those stay OpenBot's, and agent message stays limited.
func TestBotMarkerOpensNoMessageOrRelay(t *testing.T) {
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv(agent.OpenBotMarkerEnv, "")
	t.Setenv(agent.BotMarkerEnv, "1")
	for _, tt := range []struct {
		want string
		args []string
	}{
		{"require OPENBOT_AGENT_PROCESS", []string{"bot", "message", "trial", "--text", "hi", "--request-id", "one"}},
		{"require OPENBOT_AGENT_PROCESS", []string{"bot", "reply", "trial", "m1", "--text", "hi", "--request-id", "one"}},
		{"require OPENBOT_AGENT_PROCESS", []string{"bot", "relay", "trial", "--ask", "k", "--rev", "1", "--pick", "Yes", "--quote", "yes"}},
		{"bot callers may only use dev bot", []string{"agent", "message", "bot:openbot-manager", "hi", "--json", "--request-id", "one"}},
	} {
		out, _, err := execute(t, "", tt.args...)
		if err == nil || exitCode(err) != 3 || !json.Valid([]byte(out)) || !strings.Contains(out, `"committed":false`) || !strings.Contains(out, tt.want) {
			t.Errorf("%v: stdout %q, error %v, want exit 3 with a JSON error containing %q", tt.args, out, err, tt.want)
		}
	}
}
