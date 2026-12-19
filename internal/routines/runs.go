package routines

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"golang.org/x/sys/unix"
)

const (
	runsFile   = "runs.json"
	saidFile   = "said.json"
	switchFile = "switch.json"
	tickLock   = "tick.lock"
	logFile    = "tick.log"
	// keepRuns is how many runs of a routine stay in the history.
	keepRuns = 200
)

// Run is one routine's run of one local date. It is open until Finished or Failed.
type Run struct {
	Routine string `json:"routine"`
	Date    string `json:"date"`
	// Due is the scheduled local date and time, DueAt its instant in the zone the Mac was in.
	Due    string    `json:"due"`
	DueAt  time.Time `json:"due_at"`
	SHA256 string    `json:"sha256"`
	Target string    `json:"target"`
	// Socket is the tmux server of the latest try.
	Socket   string     `json:"socket,omitempty"`
	Tries    int        `json:"tries,omitempty"`
	TriedAt  *time.Time `json:"tried_at,omitempty"`
	RetryAt  *time.Time `json:"retry_at,omitempty"`
	Started  time.Time  `json:"started"`
	Deliver  *time.Time `json:"delivered,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
	Failed   *time.Time `json:"failed,omitempty"`
	// Reason is why it failed, or the last try's error while it is open.
	Reason string `json:"reason,omitempty"`
	// Agent, Model and Effort are what the session that got the task runs on, which an open one may have chosen before.
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Session is the exact tmux session that got the task.
	Session string `json:"session,omitempty"`
	// BaseCents is the session's cost before the task, CostCents what the run added; nil: unknown, which 0 never stands for.
	BaseCents *int64 `json:"base_cents,omitempty"`
	CostCents *int64 `json:"cost_cents,omitempty"`
	// CostUnknown marks a run with work whose cost no agent tells.
	CostUnknown bool `json:"cost_unknown,omitempty"`
	OverCap     bool `json:"over_cap,omitempty"`
	// CapCents is the cost cap approved with the run's definition: a later edit of the file doesn't move it.
	CapCents int64 `json:"cap_cents,omitempty"`
}

// DeliveryID is the same for every try of the run, for the inbox to take its task once.
func (r Run) DeliveryID() string { return DeliveryPrefix + strings.ToLower(r.Routine) + " " + r.Date }

// DeliveryPrefix starts a run's delivery ID.
const DeliveryPrefix = "routine "

func (r Run) open() bool { return r.Finished == nil && r.Failed == nil }

// Cost is the run's cost for people.
func (r Run) Cost() string {
	if r.CostCents == nil {
		return "unknown"
	}
	return fmt.Sprintf("USD %d.%02d", *r.CostCents/100, *r.CostCents%100)
}

// Outcome is the run's state for people.
func (r Run) Outcome() string {
	switch {
	case r.Failed != nil:
		return "failed: " + r.Reason
	case r.Finished != nil:
		return "finished"
	case r.Deliver != nil:
		return "delivered"
	case r.Reason != "":
		return "starting, last try: " + r.Reason
	}
	return "starting"
}

// userID is this process's user, for tests to change.
var userID = os.Geteuid

// own refuses an open file of another type than kind, or of another user.
func own(fd int, kind uint32) error {
	var st unix.Stat_t
	switch err := unix.Fstat(fd, &st); {
	case err != nil:
		return err
	case uint32(st.Mode)&unix.S_IFMT != kind:
		return errors.New("must be a regular file")
	case int(st.Uid) != userID():
		return errors.New("belongs to another user")
	}
	return nil
}

// openDir opens the state folder, the user's own and no link.
func (s Store) openDir() (int, error) {
	dir, err := unix.Open(s.StateDir, dirFlags, 0)
	if err != nil {
		return -1, err
	}
	if err := own(dir, unix.S_IFDIR); err != nil {
		_ = unix.Close(dir)
		return -1, err
	}
	return dir, nil
}

// openOwn opens name in dir, the user's own regular file and no link; it waits for no FIFO.
func openOwn(dir int, name string, flags int) (*os.File, error) {
	fd, err := unix.Openat(dir, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if err := own(fd, unix.S_IFREG); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// read decodes the state file name into v; found is false when there is none.
func (s Store) read(name string, v any) (found bool, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s: %w", filepath.Join(s.StateDir, name), err)
		}
	}()
	dir, err := s.openDir()
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(dir) }()
	f, err := openOwn(dir, name, unix.O_RDONLY)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return true, err
	}
	return true, json.Unmarshal(data, v)
}

func (s Store) mkdir() error { return os.MkdirAll(s.StateDir, 0700) }

// OpenLog opens the ticks' log to append to, emptied once it is over 1 MiB.
func (s Store) OpenLog() (*os.File, error) {
	if err := s.mkdir(); err != nil {
		return nil, err
	}
	dir, err := s.openDir()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.StateDir, err)
	}
	defer func() { _ = unix.Close(dir) }()
	f, err := openOwn(dir, logFile, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(s.StateDir, logFile), err)
	}
	fi, err := f.Stat()
	if err == nil && fi.Size() > 1<<20 {
		err = f.Truncate(0)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func (s Store) write(name string, v any) error {
	data, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	if err := s.mkdir(); err != nil {
		return err
	}
	dir, err := s.openDir()
	if err != nil {
		return fmt.Errorf("%s: %w", s.StateDir, err)
	}
	defer func() { _ = unix.Close(dir) }()
	return replaceFile(dir, name, data)
}

// replaceFile atomically replaces name in dir, synced to disk.
func replaceFile(dir int, name string, data []byte) error {
	tmp := "." + name + "-" + rand.Text()
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Unlinkat(dir, tmp, 0) }()
	f := os.NewFile(uintptr(fd), tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := unix.Renameat(dir, tmp, dir, name); err != nil {
		return err
	}
	if err := unix.Fsync(dir); err != nil {
		return fmt.Errorf("%s saved, not confirmed on disk: %w", name, err)
	}
	return nil
}

// Runs are the recorded runs, oldest first.
func (s Store) Runs() ([]Run, error) {
	var runs []Run
	found, err := s.read(runsFile, &runs)
	if err == nil && found && runs == nil {
		err = fmt.Errorf("%s holds no list", filepath.Join(s.StateDir, runsFile))
	}
	if err != nil {
		return nil, fmt.Errorf("routine runs unavailable, no routine runs: %w", err)
	}
	return runs, nil
}

// trimRuns keeps the latest keepRuns of each routine.
func trimRuns(runs []Run) []Run {
	seen := map[string]int{}
	kept := make([]bool, len(runs))
	for i, r := range slices.Backward(runs) {
		id := strings.ToLower(r.Routine)
		seen[id]++
		kept[i] = seen[id] <= keepRuns
	}
	i := -1
	return slices.DeleteFunc(runs, func(Run) bool { i++; return !kept[i] })
}

// Switch is the switch of all routines: none runs while Off, At is when it was last turned.
type Switch struct {
	Off bool      `json:"off"`
	At  time.Time `json:"at"`
}

// Switch reads the switch: never turned is on, a file that doesn't say clearly what was turned when is off.
func (s Store) Switch() (Switch, error) {
	var file struct {
		Off *bool
		At  time.Time
	}
	found, err := s.read(switchFile, &file)
	switch {
	case err == nil && !found:
		return Switch{}, nil
	case err == nil && (file.Off == nil || file.At.IsZero()):
		err = fmt.Errorf("%s: no clear state and time", filepath.Join(s.StateDir, switchFile))
	}
	if err != nil {
		return Switch{Off: true}, fmt.Errorf("routine switch unreadable, all routines are off: %w", err)
	}
	return Switch{Off: *file.Off, At: file.At}, nil
}

// TurnOff stops every routine: an agent may do it too.
func (s Store) TurnOff() error { return s.write(switchFile, Switch{Off: true, At: s.now()}) }

func (s Store) TurnOn() error {
	if agent.InAgent() {
		return errors.New("switching routines on is refused in an agent session")
	}
	return s.write(switchFile, Switch{At: s.now()})
}

// Idle reports that no routine was ever approved and none has run: a tick has nothing to do, and makes no state folder.
func (s Store) Idle() bool {
	for _, name := range []string{approvals, runsFile} {
		if _, err := os.Lstat(filepath.Join(s.StateDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}
