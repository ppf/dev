package sidebar

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ppf/dev/internal/tmux"
)

// SleepInterval is how often a pane no client shows refreshes: the wake hook refreshes it at once when one does, this
// poll only covers a hook that is gone (a tmux.conf reload drops it) or failed.
const SleepInterval = 2 * time.Second

// OptWake marks a pane whose process the wake hook signals ("1").
const OptWake = "@dev_wake"

// wakeHookIndex is the hooks' array index: a tmux.conf's own unindexed set-hook takes 0.
const wakeHookIndex = "[83]"

// wakeSignal is SIGWINCH: ignored by default, so a hook firing while the pane's shell starts or its process execs a
// reload kills nothing; tmux sends it on a resize too, which only refreshes once more.
var wakeSignal = syscall.SIGWINCH

// wakeHooks are the events after which a client may show another session or window.
var wakeHooks = []string{"client-session-changed", "client-attached", "session-window-changed"}

// wakeCommand signals the live OptWake panes of the hook's session.
const wakeCommand = `run-shell -b 'p="#{W:#{P:#{?#{&&:#{` + OptWake + `},#{!:#{pane_dead}}},#{pane_pid} ,}}}"; [ -z "$p" ] || kill -WINCH $p 2>/dev/null; true'`

// ArmWake marks pane for the wake hook and (re)installs the hooks: a pane arms again each time it goes to sleep, as a
// tmux.conf reload drops them.
func ArmWake(c *tmux.Client, pane string) error {
	args := []string{"set-option", "-p", "-t", pane, OptWake, "1"}
	for _, h := range wakeHooks {
		args = append(args, ";", "set-hook", "-g", h+wakeHookIndex, wakeCommand)
	}
	_, err := c.Run(args...)
	return err
}

// WakeMsg is the wake hook's signal: a client may show this pane now.
type WakeMsg struct{}

var (
	wakes      = make(chan os.Signal, 1)
	notifyOnce sync.Once
)

// ListenWake waits for the next wake signal; the model listens again after each WakeMsg. It registers before
// returning, so a signal before the command runs is kept.
func ListenWake() tea.Cmd {
	notifyOnce.Do(func() { signal.Notify(wakes, wakeSignal) })
	return func() tea.Msg {
		<-wakes
		return WakeMsg{}
	}
}

// Chain is a pane's refresh chain: one refresh at a time, the next a tick later, and a wake refreshing at once in place
// of the pending tick.
type Chain struct {
	seq     int  // the pending tick's: a wake bumps it, so that tick refreshes nothing
	running bool // a refresh is in flight
	woken   bool // a wake came during it: it may have read before the switch
}

// NewChain is the chain of a pane whose Init starts the first refresh.
func NewChain() Chain { return Chain{running: true} }

// Due reports whether the tick of seq starts a refresh: false for one a wake replaced.
func (c *Chain) Due(seq int) bool {
	if seq != c.seq || c.running {
		return false
	}
	c.running = true
	return true
}

// Wake reports whether to refresh now; during a refresh it queues another for its end.
func (c *Chain) Wake() bool {
	if c.running {
		c.woken = true
		return false
	}
	c.seq++
	c.running = true
	return true
}

// Done ends a refresh: again to refresh at once (a wake came during it), else seq is the next tick's.
func (c *Chain) Done() (again bool, seq int) {
	c.running = false
	if c.woken {
		c.woken, c.running = false, true
		return true, c.seq
	}
	return false, c.seq
}
