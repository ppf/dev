package bossclear

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// A boss with no manager over it is looked up once per CheckEvery, not in every watch round.
func TestOfferNoManager(t *testing.T) {
	since := time.Unix(1_700_000_000, 0)
	opts := map[string]string{"pane_id": "%1", "@dev_boss_pane": "coordinator", "session_name": "boss-a", "@agent_state": "idle",
		"@agent_cmd": "claude", "pane_current_command": "claude", "@agent_since": strconv.FormatInt(since.Unix(), 10), "@agent_transcript": "/t.jsonl"}
	lookups := 0
	var fail error
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "set-option":
			opts[args[4]] = args[5]
			return "", nil
		case "display-message":
			lookups++
			if fail != nil {
				return "", fail
			}
		}
		format := args[len(args)-1]
		if i := slices.Index(args, "-F"); i >= 0 {
			format = args[i+1]
		}
		var values []string
		for _, f := range strings.Split(strings.TrimSuffix(format, tmux.Sep), tmux.Sep) {
			values = append(values, opts[strings.TrimSuffix(strings.TrimPrefix(f, "#{"), "}")])
		}
		return tmux.FormatRow(values...), nil
	})
	round := func(after time.Duration) error {
		return Offer(c, control.Clock{Now: func() time.Time { return since.Add(IdleLimit + after) }}, "%1")
	}
	for _, tt := range []struct {
		after time.Duration
		want  int
	}{{0, 1}, {CheckEvery / 2, 1}, {CheckEvery, 2}} {
		if err := round(tt.after); err != nil || lookups != tt.want {
			t.Errorf("%s into the limit: %d lookups, %v; want %d", tt.after, lookups, err, tt.want)
		}
	}
	fail = errors.New("boom")
	if err := round(2 * CheckEvery); err == nil || !strings.HasPrefix(err.Error(), "clear or close offer: ") {
		t.Errorf("a failed lookup = %v, want it labelled as a clear or close offer", err)
	}
}
