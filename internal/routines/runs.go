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
	// keepRuns is how many runs of a routine stay in the history.
	keepRuns = 200
)

// Run is one routine's run of one local date. It is open until Finished or Failed.
type Run struct {
	Routine string `json:"routine"`
	Date    string `json:"date"`
	// Due is the scheduled local date and time.
	Due    string `json:"due"`
	SHA256 string `json:"sha256"`
	Target string `json:"target"`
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

func (s Store) read(name string, v any) error {
	path := filepath.Join(s.StateDir, name)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func (s Store) mkdir() error { return os.MkdirAll(s.StateDir, 0700) }

func (s Store) write(name string, v any) error {
	data, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	if err := s.mkdir(); err != nil {
		return err
	}
	dir, err := unix.Open(s.StateDir, dirFlags, 0)
	if err != nil {
		return err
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
	if err := s.read(runsFile, &runs); err != nil {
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

func (s Store) Switch() (Switch, error) {
	var sw Switch
	if err := s.read(switchFile, &sw); err != nil {
		return Switch{Off: true}, fmt.Errorf("routine switch unreadable, all routines are off: %w", err)
	}
	return sw, nil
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
