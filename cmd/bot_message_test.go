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
		args []string
	}{
		{"", 3, []string{"bot", "message", "trial", "--text", "hi", "--request-id", "one"}},
		{"1", 2, []string{"bot", "message", "trial", "--quote", "hi", "--fyi", "--request-id", "one"}},
		{"1", 2, []string{"bot", "reply", "trial", "m1", "--text", "hi"}},
		{"", 2, []string{"agent", "message", "bot:openbot-manager", "hi", "--json"}},
		{"", 2, []string{"agent", "reply", "m1", "hi", "--json", "--request-id"}},
		{"", 2, []string{"agent", "reply", "m1", "hi", "--more", "--done", "--json", "--request-id", "one"}},
		{"1", 3, []string{"agent", "message", "bot:openbot-manager", "hi", "--json", "--request-id", "one"}},
	} {
		t.Setenv(agent.OpenBotMarkerEnv, tt.mark)
		out, _, err := execute(t, "", tt.args...)
		if err == nil || exitCode(err) != tt.code || !json.Valid([]byte(out)) || strings.Count(out, "\n") != 1 ||
			!strings.Contains(out, `"committed":false`) {
			t.Errorf("%v: stdout %q, error %v, want exit %d with one JSON object", tt.args, out, err, tt.code)
		}
	}
}
