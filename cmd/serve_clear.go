package cmd

import (
	"errors"
	"fmt"
	"log"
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
	b, reasons, err := m.blocked()
	if err != nil {
		return serve.ClearCheck{}, err
	}
	return serve.ClearCheck{Reasons: append([]string{}, reasons...), Context: b.Context}, nil
}

func (m managerClear) blocked() (bossclear.Boss, []string, error) {
	if !running(m.c, sidebar.Manager) {
		return bossclear.Boss{}, nil, serve.Refused{Code: http.StatusNotFound, Err: errors.New("the manager isn't running")}
	}
	a, err := control.Resolve(m.c, sidebar.Manager)
	if err != nil {
		return bossclear.Boss{}, nil, err
	}
	return bossclear.Blocked(m.c, a, m.now())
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
	b, reasons, err := m.blocked()
	if err != nil {
		return err
	}
	if len(reasons) > 0 {
		return serve.Refused{Code: http.StatusLocked, Err: errors.New("Not cleared: " + strings.Join(reasons, " ") + " Nothing was sent to the manager.")}
	}
	if err := bossclear.Begin(b, offer, m.now()); err != nil {
		return err
	}
	if err := m.spawn(lock); err != nil {
		return errors.Join(err, bossclear.Fail(sidebar.Manager, err, m.now()))
	}
	return nil
}

// pick starts the clear when answer to ask id of boss's list picks it on dev's own offer (bossclear.PicksClear);
// started false: an answer like any other. The offer stays open until the clear ends, and on a page that may not clear
// the manager: ticked there, it would read as cleared. While a clear runs any other answer to it is refused too.
func (m managerClear) pick(boss string, id int, question, answer string, may bool) (started bool, err error) {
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
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && it.Text == question && !it.Done && it.ClearOffer })
	if i < 0 {
		return false, nil
	}
	if !bossclear.PicksClear(l.Items[i], answer) {
		return false, clearRuns("Not sent: the manager is being cleared, which settles this ask when it ends.", "")
	}
	if !may {
		return false, serve.Refused{Code: http.StatusForbidden, Err: errors.New("Not cleared: this page can't clear the manager. Pick it on one paired for the manager (not over a plain LAN address), or run dev agent clear manager in a shell.")}
	}
	return true, m.start(id)
}

// clearRuns refuses with what while the manager is being cleared; until is the first step that takes it again, "" for
// none. An unreadable status refuses nothing: at worst what it lets through fails a running clear or misses its handoff.
func clearRuns(what string, until bossclear.Step) error {
	s, err := bossclear.ReadStatus(sidebar.Manager)
	if err != nil {
		log.Printf("dev serve: the manager's clear: %v", err)
		return nil
	}
	if s == nil || s.State != bossclear.Running || until != "" && s.Step == until {
		return nil
	}
	return serve.Refused{Code: http.StatusLocked, Err: errors.New(what)}
}

// clearTold refuses a change of boss's list while the manager is being cleared: of the manager's own until the end, as
// the proof is checked against it, and of a closed boss's, told to the manager, while the handoff would miss it. A
// desktop boss (local_) is told nothing.
func clearTold(c *tmux.Client, boss string) error {
	if strings.HasPrefix(boss, "local_") || boss != sidebar.Manager && running(c, boss) {
		return nil
	}
	if boss == sidebar.Manager {
		return clearRuns("Not done: the manager is being cleared. Try again when that ended.", "")
	}
	return clearRuns("Not done: the manager is being cleared. Try again once its new conversation started.", bossclear.StepProof)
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
		return slices.Contains([]string{"CLAUDECODE", agent.MarkerEnv, "TMUX_PANE"}, k) || agent.IsToolMarker(kv)
	}), envClearLockFd+"=3")
	c.Stdout, c.Stderr, c.Dir = out, out, "/"
	c.ExtraFiles = []*os.File{lock} // fd 3
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Run(); err != nil {
		return fmt.Errorf("start dev agent clear manager: %w", err)
	}
	return nil
}
