package inbox

import (
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

func TestCallNotification(t *testing.T) {
	for _, test := range []struct{ event, want string }{{"Stop", "private call update"}, {"StopFailure", "rate_limit"}, {"PermissionRequest", "PermissionRequest"}, {"Notification", "Notification"}} {
		input := []byte(`{"hook_event_name":"` + test.event + `","last_assistant_message":"private-marker","error":"quota exceeded private-marker","message":"private-marker","tool_input":{"description":"private-marker"}}`)
		for _, mark := range []string{"", "1"} {
			c := tmux.NewFake(func([]string) (string, error) { return mark, nil })
			got, err := CallNotification(c, "%1", agent.ParseHook(input), input)
			if err != nil || mark == "" && string(got) != string(input) || mark == "1" && (!strings.Contains(string(got), test.want) || strings.Contains(string(got), "private-marker")) {
				t.Errorf("%s mark %q: %s %v", test.event, mark, got, err)
			}
		}
	}
}

func TestCallNotificationKind(t *testing.T) {
	c := tmux.NewFake(func([]string) (string, error) { return "1", nil })
	for _, tc := range []struct{ input, kind, text string }{
		{`{"hook_event_name":"Stop","last_assistant_message":"private-marker?"}`, Asks, "?"},
		{`{"hook_event_name":"StopFailure","error":"overloaded"}`, Failed, "overloaded"},
		{`{"hook_event_name":"StopFailure","error":"server_error"}`, Failed, "server_error"},
	} {
		raw := []byte(tc.input)
		got, err := CallNotification(c, "%1", agent.ParseHook(raw), raw)
		n, ok := FromHook("worker", got)
		if err != nil || !ok || n.Kind != tc.kind || !strings.Contains(n.Text, tc.text) || strings.Contains(string(got), "private-marker") {
			t.Errorf("call notification %s: %v", got, err)
		}
	}
}
