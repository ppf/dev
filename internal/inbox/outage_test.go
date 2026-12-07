package inbox

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// Codex's and agy's hooks don't tell a model outage apart: no retry, no tmux call.
func TestOutageHookOnlyClaude(t *testing.T) {
	c := tmux.NewFake(func(args []string) (string, error) {
		t.Errorf("tmux %q", args)
		return "", nil
	})
	for _, command := range []string{"codex", "agy"} {
		e := bossEvent{Name: "StopFailure", Error: json.RawMessage(`"server_error"`)}
		if note, err := outageHook(c, time.Unix(1700000000, 0), paneRow{Pane: "%1", Command: command}, e, true, true); note != "" || err != nil {
			t.Errorf("%s: %q, %v; want nothing", command, note, err)
		}
	}
}
