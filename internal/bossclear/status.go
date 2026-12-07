package bossclear

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

// Step is how far a clear came.
type Step string

// The steps of a clear, in order. A clear that failed at StepCheck or StepSave cleared nothing, at StepClear dev can't
// tell, at StepProof the boss runs its new conversation.
const (
	StepCheck Step = "check"
	StepSave  Step = "save"
	StepClear Step = "clear" // from right before the /clear is sent
	StepProof Step = "proof"
)

// State is where a clear stands.
type State string

// A clear's states.
const (
	Running State = "running"
	Passed  State = "passed"
	Failed  State = "failed"
)

// Status is a boss's latest clear, kept beside its handoffs: where it is, or how it ended. Times are unix seconds.
type Status struct {
	State   State `json:"state"`
	Step    Step  `json:"step"`
	Started int64 `json:"started"`
	StepAt  int64 `json:"step_at"`
	Ended   int64 `json:"ended,omitempty"`
	// Miss is what the boss was sent back to fix in this step
	Miss   string `json:"miss,omitempty"`
	Reason string `json:"reason,omitempty"` // why it failed
	// Offer is the manager's ask whose pick started it, 0 for none
	Offer      int    `json:"offer,omitempty"`
	Handoff    string `json:"handoff,omitempty"`
	Proof      string `json:"proof,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	Facts      int    `json:"facts,omitempty"`
	// Prompt is the proof prompt to send by hand when it failed from StepClear on
	Prompt string `json:"prompt,omitempty"`
	// Conversation is the boss's before the /clear
	Conversation string `json:"conversation,omitempty"`
}

// Kept reports a failed clear that left the boss its conversation, for all dev knows.
func (s Status) Kept() bool { return s.State == Failed && s.Step != StepProof }

// Dir is boss session's handoff folder: its handoffs, proofs, and latest clear's status, lock and log.
func Dir(session string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "handoff", session), nil
}

// ErrRunning is Lock's while a clear of the boss runs.
var ErrRunning = errors.New("another dev agent clear runs for it")

// Lock takes boss session's clear lock, held until the file, in every process that inherited it, is closed.
func Lock(session string) (*os.File, error) {
	// A reader (ReadStatus) may hold it for a moment
	for range 10 {
		f, err := tryLock(session)
		if !errors.Is(err, ErrRunning) {
			return f, err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return tryLock(session)
}

func tryLock(session string) (*os.File, error) {
	dir, err := Dir(session)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "clear.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrRunning
		}
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return f, nil
}

// Inherited is boss session's clear lock handed down as descriptor fd by the process that took it.
func Inherited(session string, fd uintptr) (*os.File, error) {
	dir, err := Dir(session)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(int(fd))
	f := os.NewFile(fd, filepath.Join(dir, "clear.lock"))
	got, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("the clear's lock: %w", err)
	}
	want, err := os.Stat(f.Name())
	if err != nil {
		return nil, err
	}
	if !os.SameFile(got, want) {
		return nil, fmt.Errorf("descriptor %d isn't %s", fd, f.Name())
	}
	// Held already through the same open file: taken again at once
	if err := syscall.Flock(int(fd), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return f, nil
}

// ReadStatus is boss session's latest clear, nil for none. One whose process is gone without an end is Failed.
func ReadStatus(session string) (*Status, error) {
	dir, err := Dir(session)
	if err != nil {
		return nil, err
	}
	read := func() (*Status, error) {
		data, err := os.ReadFile(filepath.Join(dir, "status.json"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var s Status
		if err := json.Unmarshal(data, &s); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(dir, "status.json"), err)
		}
		return &s, nil
	}
	s, err := read()
	if err != nil || s == nil || s.State != Running {
		return s, err
	}
	f, err := tryLock(session)
	if errors.Is(err, ErrRunning) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// It may have ended between the read and the lock
	if s, err = read(); err != nil || s == nil || s.State != Running {
		return s, err
	}
	s.State, s.Ended, s.Reason = Failed, s.StepAt, "the clear stopped before its end: its process is gone"
	return s, nil
}

// write keeps s as boss session's latest clear; the caller holds its Lock.
func (s Status) write(session string) error {
	dir, err := Dir(session)
	if err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "status.json")
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// Begin keeps a clear of boss session about to start, by the pick of ask offer (0: none); the caller holds its Lock
// and hands it to the clear (Options.Lock).
func Begin(session string, offer int, now time.Time) error {
	return Status{State: Running, Step: StepCheck, Started: now.Unix(), StepAt: now.Unix(), Offer: offer}.write(session)
}

// Blocked is every reason boss a can't be cleared now, in the web page's words, and its context share (nil: unknown).
func Blocked(c *tmux.Client, a control.Agent, now time.Time) (reasons []string, context *int, err error) {
	b, workers, err := readAll(c, a, now)
	if err != nil {
		return nil, nil, err
	}
	transcript, err := c.Run("display-message", "-p", "-t", a.Pane, "#{@agent_transcript}")
	if err != nil {
		return nil, nil, err
	}
	held, err := inbox.ClearHeld(c, a.Pane)
	if err != nil {
		return nil, nil, err
	}
	if held {
		reasons = append(reasons, "A clear runs already.")
	}
	if !b.IsBoss || b.Conversation == "" || strings.TrimSpace(transcript) == "" {
		reasons = append(reasons, "dev can't check a clear of this agent.")
	}
	for _, r := range append(blocks(b, workers), contextBlocks(b)...) {
		reasons = append(reasons, r.page)
	}
	return reasons, b.Context, nil
}
