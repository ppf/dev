package cmd

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// A Claude may not send keys to a deciding agent whose question the user answers themselves, on the page or in the
// terminal; the user in a shell may.
func TestGateSendKeysUserAnswers(t *testing.T) {
	const ask = `{"tool":"AskUserQuestion","nonce":"c1","questions":[{"question":"Which?","header":"H","options":[{"label":"a","description":""}]}]}`
	own := "c1 " + fmt.Sprint(os.Getpid())
	tests := []struct {
		name, claude, answers, errPart string
	}{
		{"page, from a Claude", "1", own, "the user answers app's question themselves (page)"},
		{"terminal, from a Claude", "1", "c1 terminal", "the user answers app's question themselves (terminal)"},
		{"another call's mark", "1", "c0 terminal", ""},
		{"hook gone", "1", "c1 999999999", ""},
		{"no mark", "1", "", ""},
		{"page, the user in a shell", "", own, ""},
		{"terminal, the user in a shell", "", "c1 terminal", ""},
	}
	token := regexp.MustCompile(`#\{([^}]+)\}`)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, k := range append([]string{agent.MarkerEnv, agent.CodexManagerEnv, agent.BotMarkerEnv, agent.OpenBotMarkerEnv}, agent.ToolMarkers...) {
				t.Setenv(k, "")
			}
			t.Setenv("CLAUDECODE", tt.claude)
			values := map[string]string{
				"pane_current_command": "claude", "@agent_state": agent.Waiting, "@agent_cmd": "claude", "@agent_waiting_for": agent.PermissionPrompt,
				"@agent_since": fmt.Sprint(9_999_999_999), "@agent_question": ask, "@dev_user_answers": tt.answers,
			}
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] != "display-message" {
					t.Errorf("tmux ran %q", args)
					return "", nil
				}
				var row []string
				for _, m := range token.FindAllStringSubmatch(args[len(args)-1], -1) {
					row = append(row, values[m[1]])
				}
				return tmux.FormatRow(row...), nil
			})
			err := gateSendKeys(c, control.Agent{Session: "app", Pane: "%1", State: agent.Waiting})
			switch {
			case tt.errPart == "" && err != nil, tt.errPart != "" && (err == nil || !strings.Contains(err.Error(), tt.errPart)):
				t.Errorf("gateSendKeys = %v, want %q", err, tt.errPart)
			}
		})
	}
}
