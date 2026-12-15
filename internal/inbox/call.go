package inbox

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

const CallReady = "Gotowe, wklejaj"

func CallPane(c *tmux.Client, pane string) (bool, error) {
	mark, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_call}")
	return strings.TrimSpace(mark) == "1", err
}

// CallNotification keeps private replies out of worker previews and notifier arguments.
func CallNotification(c *tmux.Client, pane string, hook agent.Hook, input []byte) ([]byte, error) {
	switch hook.Event {
	case "Stop", "StopFailure", "PermissionRequest", "Notification":
	default:
		return input, nil
	}
	call, err := CallPane(c, pane)
	if err != nil || !call {
		return input, err
	}
	var raw struct {
		Last  string          `json:"last_assistant_message"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, errors.New("invalid call notification")
	}
	event := map[string]string{"hook_event_name": hook.Event, "notification_type": hook.NotificationType, "dev_call": "1"}
	switch hook.Event {
	case "Stop":
		event["last_assistant_message"] = "private call update"
		if strings.TrimSpace(raw.Last) == CallReady {
			event["last_assistant_message"] = CallReady
		} else if ask, _ := question(raw.Last); ask != "" {
			event["last_assistant_message"] = "Private call question?"
		}
	case "StopFailure":
		if code := strings.Trim(string(raw.Error), `"`); outageError(code) {
			event["error"] = code
		} else if isRateLimitError(raw.Error) {
			event["error"] = "rate_limit"
		}
	}
	return json.Marshal(event)
}
