package inbox

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
)

func TestHasActiveLongCommand(t *testing.T) {
	ps := strings.Join([]string{
		"  100    1 S+   claude --model opus",
		"  101  100 S+   /bin/zsh -c gh run watch 12345",
		"  102  101 S+   /opt/homebrew/bin/gh run watch 12345 --exit-status",
		"  200    1 S+   claude",
		"  201  200 S+   gh pr checks 42 --watch",
		"  300    1 S+   claude",
		"  301  300 S+   /bin/sh -c go test -race ./...",
		"  302  301 R+   /usr/local/go/bin/go test -race -count=1 ./internal/inbox/...",
		"  400    1 S+   claude --prompt gh run watch",
		"  401  400 S+   sleep 600",
		"  402  400 S+   go build ./...",
		"  403  400 S+   gh pr view 42",
		"  500    1 S+   claude",
		"  501  500 Z+   go test ./...",
		"  600    1 S+   claude",
		"  601  600 S+   sh",
		"  600  601 S+   sh",
		"  602  601 S+   sh",
		"  601  602 S+   sh",
	}, "\n") + "\n"

	tree := parseProcTree(ps)
	tests := []struct {
		name    string
		panePID string
		want    bool
	}{
		{"nested gh run watch", "100", true},
		{"direct gh pr checks --watch", "200", true},
		{"nested go test with full path", "300", true},
		{"unrelated children and matching args on pane root itself", "400", false},
		{"zombie go test child ignored", "500", false},
		{"non-matching subtree with reachable cycle", "600", false},
		{"empty pane PID", "", false},
		{"unknown pane PID", "9999", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasActiveLongCommand(tree, tt.panePID); got != tt.want {
				t.Errorf("hasActiveLongCommand(tree, %q) = %v, want %v", tt.panePID, got, tt.want)
			}
		})
	}
}

func TestObserveActiveCmdSuppression(t *testing.T) {
	o := newObserver(t)
	w := worker(agent.Working, "", o.ago(0))
	w.screen = "s1"
	w.activeCmd = true

	if got, _ := o.round(0, w); got != "" {
		t.Fatalf("initial sight: %q", got)
	}
	if got, _ := o.round(18*time.Minute, w); got != "" {
		t.Errorf("18m with activeCmd = %q, want empty", got)
	}
	if got, _ := o.round(7*time.Minute, w); got != "" {
		t.Errorf("25m with activeCmd = %q, want empty", got)
	}
	if got, _ := o.round(5*time.Minute, w); got != "" {
		t.Errorf("30m with activeCmd = %q, want empty", got)
	}

	// Once the active command ends without further progress, stuck fires.
	w.activeCmd = false
	if got, _ := o.round(0, w); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 30m" {
		t.Errorf("after activeCmd ended = %q, want stuck at 30m", got)
	}
}

func TestWatchActiveCmdSuppressesStuck(t *testing.T) {
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) control.Clock {
		return control.Clock{Now: func() time.Time { return base.Add(d) }, Sleep: func(time.Duration) {}}
	}
	ts := func(d time.Duration) string { return strconv.FormatInt(base.Add(d).Unix(), 10) }

	tests := []struct {
		name    string
		psOut   string
		psErr   error
		want25m bool
	}{
		{
			name:    "gh run watch suppresses stuck at 18m and 25m",
			psOut:   "100 1 S+ claude\n101 100 S+ /bin/zsh -c gh run watch 999\n102 101 S+ gh run watch 999\n",
			want25m: false,
		},
		{
			name:    "gh pr checks --watch suppresses stuck at 25m",
			psOut:   "100 1 S+ claude\n101 100 S+ gh pr checks --watch\n",
			want25m: false,
		},
		{
			name:    "go test suppresses stuck at 18m and 25m",
			psOut:   "100 1 S+ claude\n101 100 R+ go test -race -count=1 ./internal/inbox/...\n",
			want25m: false,
		},
		{
			name:    "genuine stall without matching process fires at 25m",
			psOut:   "100 1 S+ claude\n101 100 S+ sleep 600\n",
			want25m: true,
		},
		{
			name:    "ps failure fails open and still fires at 25m",
			psErr:   errors.New("ps unavailable"),
			want25m: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := paneProcesses
			paneProcesses = func() ([]byte, error) { return []byte(tt.psOut), tt.psErr }
			t.Cleanup(func() { paneProcesses = orig })

			bossPane := makeWatchPane("boss", "$0", "%1", "1", "", agent.Working, "", ts(0), "")
			workerPane := makeWatchPane("w", "$1", "%2", "", "boss", agent.Working, "", ts(0), "")
			workerPane["pane_pid"] = "100"
			workerPane["@agent_active"] = ts(0)

			r := newWatchRig(t, []watchPane{bossPane, workerPane})
			r.captures["%2"] = "working screen"

			takeNotes := func(d time.Duration) string {
				t.Helper()
				if err := Watch(r.client, at(d), "%1"); err != nil {
					t.Fatalf("Watch(%v): %v", d, err)
				}
				b, ok, err := Here(r.client, "%1")
				if !ok || err != nil {
					t.Fatalf("Here: ok=%v err=%v", ok, err)
				}
				bt, err := b.Box.Take()
				if err != nil {
					t.Fatalf("Take: %v", err)
				}
				return bt.String()
			}

			if got := takeNotes(0); got != "" {
				t.Fatalf("initial round = %q, want empty", got)
			}
			for _, step := range []struct {
				after time.Duration
				want  bool
			}{
				{18 * time.Minute, false},
				{25*time.Minute - time.Second, false},
				{25 * time.Minute, tt.want25m},
			} {
				got := takeNotes(step.after)
				if step.want {
					if !strings.Contains(got, "w stuck: no progress for 25m") {
						t.Errorf("at %v: got %q, want stuck at 25m", step.after, got)
					}
				} else if got != "" {
					t.Errorf("at %v: got %q, want empty", step.after, got)
				}
			}
		})
	}
}

// Watch marks a stuck worker's pane with its last progress (what dev serve's page shows), and clears it once it moves on.
func TestWatchStuckSince(t *testing.T) {
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return strconv.FormatInt(base.Add(d).Unix(), 10) }
	orig := paneProcesses
	paneProcesses = func() ([]byte, error) { return nil, nil }
	t.Cleanup(func() { paneProcesses = orig })

	w := makeWatchPane("w", "$1", "%2", "", "boss", agent.Working, "", ts(0), "")
	w["@agent_active"] = ts(0)
	r := newWatchRig(t, []watchPane{makeWatchPane("boss", "$0", "%1", "1", "", agent.Working, "", ts(0), ""), w})
	r.captures["%2"] = "one"
	for _, step := range []struct {
		name   string
		after  time.Duration
		screen string
		want   string
	}{
		{"first seen", 0, "one", ""},
		{"just before", StuckWorking - time.Second, "one", ""},
		{"stuck", StuckWorking, "one", ts(0)},
		{"still stuck, the moment unchanged", StuckWorking + time.Hour, "one", ts(0)},
		{"its screen moved", StuckWorking + time.Hour + time.Minute, "two", ""},
	} {
		r.captures["%2"] = step.screen
		clk := control.Clock{Now: func() time.Time { return base.Add(step.after) }, Sleep: func(time.Duration) {}}
		if err := Watch(r.client, clk, "%1"); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := r.byID["%2"][control.OptStuckSince]; got != step.want {
			t.Errorf("%s: %s = %q, want %q", step.name, control.OptStuckSince, got, step.want)
		}
	}
}
