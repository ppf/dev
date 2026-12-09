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

// channelFake answers tmux as a server with the manager open or not, the manager's coordinator its only agent pane,
// and records set-option calls.
func channelFake(managerOpen bool, sets *[][]string) *tmux.Client {
	manager := map[string]string{"pane_id": "%9", "session_name": "manager", "@dev_herd": "1", "@agent_state": "idle",
		"@agent_cmd": "claude", "pane_current_command": "claude", "window_name": "claude", "window_index": "1"}
	return tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			if !managerOpen {
				return "", errors.New("can't find session: manager")
			}
			return "", nil
		case "set-option":
			*sets = append(*sets, args)
			return "", nil
		case "display-message":
			return "0\n", nil
		case "list-panes":
			if !managerOpen {
				return "", nil
			}
			format := args[len(args)-1]
			if i := slices.Index(args, "-F"); i >= 0 {
				format = args[i+1]
			}
			var values []string
			for _, f := range strings.Split(strings.TrimSuffix(format, tmux.Sep), tmux.Sep) {
				values = append(values, manager[strings.TrimSuffix(strings.TrimPrefix(f, "#{"), "}")])
			}
			return tmux.FormatRow(values...), nil
		}
		return "", nil
	})
}

// A boss a channel started is made the manager's while the manager runs; any other boss is left alone.
func TestChannelBossAdoptedByLiveManager(t *testing.T) {
	clk := control.Clock{Now: time.Now}
	row := offerRow{Session: "boss-vitay", ChannelBoss: "1", Attached: "0", Transcript: "/t.jsonl"}
	for _, tt := range []struct {
		name  string
		row   offerRow
		adopt bool
	}{
		{"channel boss", row, true},
		{"not a channel's", offerRow{Session: "boss-vitay", Attached: "0"}, false},
		{"started by a session since", func() offerRow { r := row; r.StartedBy = "boss-x"; return r }(), false},
	} {
		var sets [][]string
		if err := channelBoss(channelFake(true, &sets), clk, tt.row, "idle", IdleLimit); err != nil {
			t.Errorf("%s: %v", tt.name, err)
		}
		adopted := slices.ContainsFunc(sets, func(a []string) bool {
			return slices.Equal(a, []string{"set-option", "-t", tmux.SessionTarget("boss-vitay"), "@dev_started_by", "manager"})
		})
		if adopted != tt.adopt {
			t.Errorf("%s: adopted %v, want %v (%v)", tt.name, adopted, tt.adopt, sets)
		}
	}
}

// With no manager, a channel's boss isn't closed before IdleLimit, while the user is attached, or when not idle.
func TestChannelBossNotClosedTooEarly(t *testing.T) {
	clk := control.Clock{Now: time.Now}
	base := offerRow{Session: "boss-vitay", ChannelBoss: "1", Attached: "0", Transcript: "/t.jsonl"}
	attached := base
	attached.Attached = "1"
	for _, tt := range []struct {
		name string
		row  offerRow
		st   string
		idle time.Duration
	}{
		{"rested too little", base, "idle", IdleLimit - time.Minute},
		{"user attached", attached, "idle", IdleLimit},
		{"waiting on a question", base, "waiting", IdleLimit},
	} {
		var sets [][]string
		c := channelFake(false, &sets)
		if err := channelBoss(c, clk, tt.row, tt.st, tt.idle); err != nil {
			t.Errorf("%s: %v", tt.name, err)
		}
		// Attached: the user's now, no longer a channel's
		unmarked := slices.EqualFunc(sets, [][]string{{"set-option", "-u", "-t", tmux.SessionTarget("boss-vitay"), control.OptChannelBoss}}, slices.Equal)
		if want := tt.row.Attached == "1"; unmarked != want || !want && len(sets) != 0 {
			t.Errorf("%s: set %v", tt.name, sets)
		}
	}
}
