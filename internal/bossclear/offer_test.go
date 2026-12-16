package bossclear

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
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

// channelRow is a boss dev channels poll made: its mark is its own session's, never attached.
func channelRow() offerRow {
	return offerRow{Session: "boss-vitay", ChannelBoss: "$4-1700", SessionID: "$4", Created: "1700", Attached: "0", Transcript: "/t.jsonl"}
}

// A boss a channel made is made the manager's while the manager runs; any other boss is left alone, and one a
// client attached to, if only for a while, is the user's.
func TestChannelBossAdoptedByLiveManager(t *testing.T) {
	clk := control.Clock{Now: time.Now}
	row := channelRow()
	for _, tt := range []struct {
		name  string
		row   offerRow
		adopt bool
	}{
		{"channel boss", row, true},
		{"not a channel's", offerRow{Session: "boss-vitay", Attached: "0"}, false},
		{"started by a session since", func() offerRow { r := row; r.StartedBy = "boss-x"; return r }(), false},
		{"attached and detached since", func() offerRow { r := row; r.LastAttached = "1800"; return r }(), false},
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

// With no manager, a channel's boss isn't closed before IdleLimit or when not idle; one a client is or ever was
// attached to, or whose mark is another session's (a restored one), is the user's: its mark goes.
func TestChannelBossNotClosedTooEarly(t *testing.T) {
	clk := control.Clock{Now: time.Now}
	base := channelRow()
	with := func(edit func(r *offerRow)) offerRow { r := base; edit(&r); return r }
	for _, tt := range []struct {
		name   string
		row    offerRow
		st     string
		idle   time.Duration
		unmark bool
	}{
		{"rested too little", base, "idle", IdleLimit - time.Minute, false},
		{"waiting on a question", base, "waiting", IdleLimit, false},
		{"user attached", with(func(r *offerRow) { r.Attached, r.LastAttached = "1", "1800" }), "idle", IdleLimit, true},
		{"attached and detached before the rest ended", with(func(r *offerRow) { r.LastAttached = "1800" }), "idle", IdleLimit, true},
		{"another session's mark", with(func(r *offerRow) { r.SessionID = "$9" }), "idle", IdleLimit, true},
		{"an older dev's mark", with(func(r *offerRow) { r.ChannelBoss = "1" }), "idle", IdleLimit, true},
	} {
		var sets [][]string
		c := channelFake(false, &sets)
		if err := channelBoss(c, clk, tt.row, tt.st, tt.idle); err != nil {
			t.Errorf("%s: %v", tt.name, err)
		}
		unmarked := slices.EqualFunc(sets, [][]string{{"set-option", "-u", "-t", tmux.SessionTarget("boss-vitay"), control.OptChannelBoss}}, slices.Equal)
		if unmarked != tt.unmark || !tt.unmark && len(sets) != 0 {
			t.Errorf("%s: set %v", tt.name, sets)
		}
	}
}

func TestOfferClearWordingForCodexVsClaudeManager(t *testing.T) {
	since := time.Unix(1_700_000_000, 0)
	now := since.Add(QuietFor + time.Minute) // < IdleLimit so mayClose=false, >= QuietFor with BigContext so mayClear=true

	for _, tc := range []struct {
		name     string
		mgrAgent string
		want     string
		forbid   string
	}{
		{"Codex manager", agent.Codex, "pass to the user to run dev agent clear boss-a", "(dev agent clear boss-a, in the background)"},
		{"Claude manager", agent.Claude, "(dev agent clear boss-a, in the background)", "pass to the user"},
		{"agy manager", agent.Agy, "(dev agent clear boss-a, in the background)", "pass to the user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_STATE_HOME", state)
			var home string
			if tc.mgrAgent == agent.Codex {
				home, err = managerhome.Prepare()
				if err != nil {
					t.Fatal(err)
				}
			}
			sock := filepath.Join(t.TempDir(), "s")
			mgrBox, err := inbox.Open(sock, "$1-100")
			if err != nil {
				t.Fatal(err)
			}
			opts := map[string]string{
				"pane_id":              "%2",
				"session_name":         "boss-a",
				"session_id":           "$2",
				"session_created":      "200",
				"session_attached":     "0",
				"window_index":         "1",
				"window_name":          "claude",
				"pane_current_path":    t.TempDir(),
				"pane_title":           "boss-a",
				"pane_current_command": "claude",
				"pane_dead":            "0",
				"socket_path":          sock,
				"@dev_herd":            "1",
				"@dev_boss_inbox":      "1",
				"@dev_boss_pane":       "coordinator",
				"@dev_started_by":      "manager",
				"@agent_state":         "idle",
				"@agent_cmd":           "claude",
				"@agent_since":         strconv.FormatInt(since.Unix(), 10),
				"@agent_prompts":       "5",
				"@agent_session":       "conv-1",
				"@agent_transcript":    "/tmp/boss-a.jsonl",
				"@agent_context":       strconv.Itoa(BigContext),
			}
			mgrOpts := map[string]string{
				"pane_id":              "%1",
				"session_name":         "manager",
				"session_id":           "$1",
				"session_created":      "100",
				"window_index":         "1",
				"window_name":          tc.mgrAgent,
				"pane_current_path":    t.TempDir(),
				"pane_title":           "manager",
				"pane_current_command": tc.mgrAgent,
				"pane_dead":            "0",
				"socket_path":          sock,
				"@dev_herd":            "1",
				"@dev_boss_inbox":      "1",
				"@dev_boss_pane":       "coordinator",
				"@dev_boss_agent":      tc.mgrAgent,
				"@agent_state":         "working",
				"@agent_cmd":           tc.mgrAgent,
				"@agent_since":         strconv.FormatInt(since.Unix(), 10),
			}
			formatVals := func(m map[string]string, format string) string {
				format = strings.TrimRight(format, "\n\x1e"+tmux.Sep)
				var values []string
				for _, f := range strings.Split(format, tmux.Sep) {
					values = append(values, m[strings.TrimSuffix(strings.TrimPrefix(f, "#{"), "}")])
				}
				return tmux.FormatRow(values...)
			}
			c := tmux.NewFake(func(args []string) (string, error) {
				if len(args) == 0 {
					return "", nil
				}
				joined := strings.Join(args, " ")
				switch args[0] {
				case "set-option":
					return "", nil
				case "capture-pane":
					return "────────────────────\n❯ \n────────────────────\n", nil
				case "display-message":
					if strings.Contains(joined, inbox.OptCodexThread) && strings.Contains(joined, inbox.OptCodexHome) {
						return "\t\t" + home + "\n", nil
					}
					format := args[len(args)-1]
					if strings.Contains(joined, "=manager:") || strings.Contains(joined, "-t %1") {
						if !strings.Contains(format, tmux.Sep) {
							return mgrOpts[strings.TrimSuffix(strings.TrimPrefix(format, "#{"), "}")] + "\n", nil
						}
						return formatVals(mgrOpts, format), nil
					}
					if !strings.Contains(format, tmux.Sep) {
						return opts[strings.TrimSuffix(strings.TrimPrefix(format, "#{"), "}")] + "\n", nil
					}
					return formatVals(opts, format), nil
				case "list-panes":
					format := args[len(args)-1]
					if i := slices.Index(args, "-F"); i >= 0 {
						format = args[i+1]
					}
					if slices.Contains(args, "-a") {
						return formatVals(mgrOpts, format) + formatVals(opts, format), nil
					}
					if strings.Contains(joined, "=manager:") || strings.Contains(joined, "-t %1") {
						return formatVals(mgrOpts, format), nil
					}
					return formatVals(opts, format), nil
				}
				return "", nil
			})

			// Give boss-a an open ask so closeFree=false (not closable), forcing offerClear=true.
			bossTodo, err := todo.ForPane(c, "%2")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bossTodo.Add(todo.Item{Text: "Proceed?", On: "you", Options: []string{"Yes (Recommended)", "No"}}, now); err != nil {
				t.Fatal(err)
			}
			if err := Offer(c, control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}, "%2"); err != nil {
				t.Fatalf("Offer: %v", err)
			}
			bt, err := mgrBox.Take()
			if err != nil || len(bt.Notes) != 1 {
				t.Fatalf("manager inbox after Offer = (%+v, %v), want 1 ClearIt note", bt.Notes, err)
			}
			got := bt.Notes[0].Text
			if !strings.Contains(got, tc.want) {
				t.Fatalf("%s clear offer = %q, want %q", tc.name, got, tc.want)
			}
			if strings.Contains(got, tc.forbid) {
				t.Fatalf("%s clear offer = %q, must NOT contain %q", tc.name, got, tc.forbid)
			}
		})
	}
}
