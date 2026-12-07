package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// clearShown is how long the page shows how a clear ended.
const clearShown = 24 * time.Hour

// managerClear clears the manager for the web page; spawn is a test seam.
type managerClear struct {
	c     *tmux.Client
	now   func() time.Time
	spawn func(lock *os.File) error
}

func newManagerClear(c *tmux.Client) managerClear {
	return managerClear{c: c, now: time.Now, spawn: spawnClear}
}

// check is why the manager can't be cleared now, every reason, none when it can.
func (m managerClear) check() (serve.ClearCheck, error) {
	a, err := m.manager()
	if err != nil {
		return serve.ClearCheck{}, err
	}
	reasons, context, err := bossclear.Blocked(m.c, a, m.now())
	if err != nil {
		return serve.ClearCheck{}, err
	}
	return serve.ClearCheck{Reasons: append([]string{}, reasons...), Context: context}, nil
}

func (m managerClear) manager() (control.Agent, error) {
	a, err := control.Resolve(m.c, sidebar.Manager)
	if err != nil {
		return a, serve.Refused{Code: http.StatusNotFound, Err: errors.New("the manager isn't running")}
	}
	return a, nil
}

// start starts dev agent clear manager on its own, for the pick of ask offer (0: the button), once nothing is in its
// way. Locked: 409 would read as an answer given elsewhere on the board page.
func (m managerClear) start(offer int) error {
	managerSendMu.Lock() // a message on its way to the manager would fail the clear
	defer managerSendMu.Unlock()
	lock, err := bossclear.Lock(sidebar.Manager)
	if errors.Is(err, bossclear.ErrRunning) {
		return serve.Refused{Code: http.StatusLocked, Err: errors.New("The manager is being cleared already.")}
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }() // the clear holds it on
	check, err := m.check()
	if err != nil {
		return err
	}
	if len(check.Reasons) > 0 {
		return serve.Refused{Code: http.StatusLocked, Err: errors.New("Not cleared: " + strings.Join(check.Reasons, " ") + " Nothing was sent to the manager.")}
	}
	if err := bossclear.Begin(sidebar.Manager, offer, m.now()); err != nil {
		return err
	}
	return m.spawn(lock)
}

// pick starts the clear when answer to ask id of boss's list picks it on dev's own offer (bossclear.PicksClear);
// started false: an answer like any other. The offer stays open until the clear ends.
func (m managerClear) pick(boss string, id int, question, answer string) (started bool, err error) {
	if boss != sidebar.Manager || !running(m.c, boss) {
		return false, nil
	}
	a, err := answerStore(m.c, boss)
	if err != nil {
		return false, err
	}
	l, err := a.store.Read(m.now())
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(l.Items, func(it todo.Shown) bool {
		return it.ID == id && it.Text == question && bossclear.PicksClear(it, answer)
	}) {
		return false, nil
	}
	return true, m.start(id)
}

// clearRuns refuses with what while the manager is being cleared; until is the first step that takes it again, "" for none.
func clearRuns(what string, until bossclear.Step) error {
	s, err := bossclear.ReadStatus(sidebar.Manager)
	if err != nil {
		return err
	}
	if s == nil || s.State != bossclear.Running || until != "" && s.Step == until {
		return nil
	}
	return serve.Refused{Code: http.StatusLocked, Err: errors.New(what)}
}

// clearStatus is the manager's latest clear for the page, its paths with the home folder as ~; nil for none, or one
// that ended over clearShown ago.
func clearStatus(now time.Time) (*bossclear.Status, error) {
	s, err := bossclear.ReadStatus(sidebar.Manager)
	if err != nil || s == nil || s.State != bossclear.Running && now.Sub(time.Unix(s.Ended, 0)) > clearShown {
		return nil, err
	}
	scrub := homeScrubber()
	for _, p := range []*string{&s.Reason, &s.Miss, &s.Handoff, &s.Proof, &s.Transcript, &s.Prompt} {
		*p = scrub(*p)
	}
	return s, nil
}

// spawnClear starts dev agent clear manager holding lock, in its own session, so a reload or stop of this server
// doesn't end it, and through a shell that ends at once: nobody would wait for it after a reload. The paired request
// stands in for the user's shell: the marks of an agent's session this server may have been started in go.
func spawnClear(lock *os.File) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := bossclear.Dir(sidebar.Manager)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(filepath.Join(dir, "clear.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	c := exec.Command("/bin/sh", "-c", `"$0" agent clear `+sidebar.Manager+` &`, exe)
	c.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"CLAUDECODE", agent.MarkerEnv, "TMUX_PANE"}, k)
	}), envClearLockFd+"=3")
	c.Stdout, c.Stderr, c.Dir = out, out, "/"
	c.ExtraFiles = []*os.File{lock} // fd 3
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Run(); err != nil {
		return fmt.Errorf("start dev agent clear manager: %w", err)
	}
	return nil
}
