package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// The pending notes of a boss (its answers and messages, Boss.Place) wait in a file of their own until its inbox got
// them to the coordinator, so its next session gets the rest (Boss.keep). Locks go pending file first, then inbox.

// pendingPath is the file of boss's pending notes on the tmux server at socket.
func pendingPath(socket, boss string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return pendingIn(filepath.Join(dir, "inbox"), socket, boss), nil
}

// pendingIn keys both as their own: two names or sockets that read alike in a file name stay two.
func pendingIn(dir, socket, boss string) string {
	return filepath.Join(dir, "pending-"+todo.SessionKey(boss)+"-"+config.ServerKey(socket)+".json")
}

// pendingMark comes before the time in a pending note's key, which makes it the note's own; an older dev's has none.
const pendingMark = "\x00pending "

func pendingKey(key string) string {
	return key + pendingMark + strconv.FormatInt(time.Now().UnixNano(), 10)
}

// sure reports a pending note: dev tells whether the coordinator got it.
func sure(n Note) bool { return strings.Contains(n.Key, pendingMark) }

// AddPendingNote queues n for boss, closed, to get at its next start.
func AddPendingNote(socket, boss string, n Note) error {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return err
	}
	n.Key = pendingKey(n.Key)
	return changePending(p, func(all []Note) []Note { return append(all, n) }, nil)
}

func readPending(path string) ([]Note, error) {
	all := []Note{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(data) == 0 {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("pending notes %s: %w", path, err)
	}
	return all, nil
}

// changePending writes what change leaves of the pending notes at path, none left removing the file, then runs then, all
// under their lock.
func changePending(path string, change func([]Note) []Note, then func() error) error {
	lock, err := lockPath(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(path)
	if err != nil {
		return err
	}
	left := change(slices.Clone(all))
	switch {
	case len(left) == 0:
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	case !slices.Equal(all, left):
		if err := writeJSON(path, left); err != nil {
			return err
		}
	}
	if then == nil {
		return nil
	}
	return then()
}

// havePending reports a pending file at path: most looks find none, and leave no lock file.
func havePending(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// WithdrawPending drops the newest answer to item id, text, boss's coordinator hasn't got, if any: from its pending notes
// and from the inbox it went to.
func WithdrawPending(socket, boss string, id int, text string) error {
	p, err := pendingPath(socket, boss)
	if err != nil || !havePending(p) {
		return err
	}
	var gone Note
	return changePending(p, func(all []Note) []Note {
		i := newestAnswer(all, answerPrefix(id, text))
		if i < 0 {
			return all
		}
		gone = all[i]
		return slices.Delete(all, i, i+1)
	}, func() error {
		if gone.Box == "" {
			return nil
		}
		return Box{path: filepath.Join(filepath.Dir(p), filepath.Base(gone.Box))}.update(func(s *state) error {
			s.drop(gone.Key)
			return nil
		})
	})
}

// pull brings b's pending notes into its inbox (keep).
func (b Boss) pull(now time.Time) error {
	if !havePending(b.pendingPath()) {
		return nil
	}
	_, unread, err := b.keep(now, nil, nil)
	return errors.Join(unread, err)
}

func (b Boss) pendingPath() string { return pendingIn(filepath.Dir(b.Box.path), b.socket, b.Name) }

// keep changes b's pending notes with edit (nil: none), then puts those its inbox hasn't had into it, in their order,
// running after (nil: none) in the same write. The received ones leave the file: those an inbox had (Drained) and holds no
// more. One an earlier session's inbox still holds goes to b's; one whose inbox can't be read (unread) goes again. The
// file names a note's inbox before that has it. kept reports edit written, also when the inbox took nothing (err): a
// later pull does.
func (b Boss) keep(now time.Time, edit func([]Note) []Note, after func(*state)) (kept bool, unread, err error) {
	dir, here := filepath.Split(b.Box.path)
	var fresh []Note
	var keys []string
	var curErr error
	record := false
	err = changePending(b.pendingPath(), func(all []Note) []Note {
		if edit != nil {
			all = edit(all)
		}
		var cur state
		if cur, curErr = b.Box.locked(); curErr != nil {
			return all
		}
		boxes := map[string]state{here: cur, "": cur}
		var left []Note
		for _, n := range all {
			if !sure(n) {
				n.Key = pendingKey(n.Key)
			}
			waits, received := cur.had(n.Key)
			if !waits && !received {
				was, ok := boxes[n.Box]
				if !ok {
					var err error
					if was, err = (Box{path: filepath.Join(dir, filepath.Base(n.Box))}).locked(); err != nil {
						was, unread = state{}, errors.Join(unread, fmt.Errorf("an earlier session's notes may come again: %w", err))
					}
					boxes[n.Box] = was
				}
				_, received = was.had(n.Key)
			}
			if received {
				continue
			}
			if !waits {
				q := n
				q.Box = ""
				fresh = append(fresh, q)
			}
			n.Box = here
			left, keys = append(left, n), append(keys, n.Key)
			record = record || !slices.Contains(cur.Drained, n.Key)
		}
		return left
	}, func() error {
		kept = true
		if curErr != nil || !record {
			return curErr
		}
		return b.Box.update(func(s *state) error {
			for _, n := range fresh {
				s.add(n, now)
			}
			s.Drained = keys
			if after != nil {
				after(s)
			}
			return nil
		})
	})
	if kept && err != nil {
		err = fmt.Errorf("%s, its inbox took nothing: %w", keptForNext, err)
	}
	return kept, unread, err
}

// keptForNext is where a note is that its boss's inbox didn't take.
const keptForNext = "kept for its next session"

// had reports the pending note with key still on its way through s, or received: s had it and holds it no more.
func (s *state) had(key string) (waits, received bool) {
	waits = s.holdsNote(func(n Note) bool { return n.Key == key })
	return waits, !waits && slices.Contains(s.Drained, key)
}

// drop takes the pending note with key back: one in flight may still be shown, but doesn't go again.
func (s *state) drop(key string) {
	is := func(n Note) bool { return n.Key == key }
	s.Notes = slices.DeleteFunc(s.Notes, is)
	if s.Held != nil {
		s.Held.Notes = slices.DeleteFunc(s.Held.Notes, is)
	}
	if s.InFlight != nil {
		for i, n := range s.InFlight.Notes {
			if is(n) {
				s.InFlight.Notes[i].Gone = true
			}
		}
	}
	s.withdrawFlight(is)
}

// hold is take for a hook: a batch with a pending note stays in Held until HookPrinted, and waits while another hook
// holds one.
func (s *state) hold(now time.Time) Batch {
	if !slices.ContainsFunc(s.Notes, sure) {
		return s.take()
	}
	if s.Held != nil {
		return Batch{}
	}
	bt := s.take()
	bt.id = batchID("h")
	s.Held = bt.flight(now)
	s.Held.PID = os.Getpid()
	return bt
}

// batchID is a held ("h") or pasted ("p") batch's own: Seq counts only those queued to Codex, which it shows.
func batchID(kind string) string { return kind + strconv.FormatInt(time.Now().UnixNano(), 10) }

func (bt Batch) flight(now time.Time) *flight {
	return &flight{Notes: bt.Notes, Dropped: bt.Dropped, DroppedIn: bt.DroppedIn, At: now.Unix(), ID: bt.id}
}

// release takes the held or pasted batch id out of s, nil when it left already.
func (s *state) release(id string) *flight {
	for _, f := range []**flight{&s.Held, &s.InFlight} {
		if was := *f; was != nil && was.ID == id {
			*f = nil
			return was
		}
	}
	return nil
}

// got records batch id as received.
func (b Box) got(id string) error {
	return b.update(func(s *state) error {
		s.release(id)
		return nil
	})
}

// unhold puts back the batch a hook held and never printed, once that hook's process is gone.
func (b Box) unhold() (back bool, err error) {
	return b.unholdIf(func(f *flight) bool { return f.PID == os.Getpid() || !alive(f.PID) })
}

// backAndCheck is unhold, then withdrawStale, for a hook about to take b's notes.
func (b Boss) backAndCheck(c *tmux.Client, now time.Time) error {
	_, err := b.Box.unhold()
	return errors.Join(err, b.withdrawStale(c, now))
}

// expireHeld is unhold once the coordinator, resting since rest (zero: it doesn't), had no hook to take it for
// flightTimeout; back reports it.
func (b Box) expireHeld(now, rest time.Time) (back bool, err error) {
	return b.unholdIf(func(f *flight) bool {
		return !rest.IsZero() && now.Unix()-max(rest.Unix(), f.At) >= int64(flightTimeout.Seconds())
	})
}

func (b Box) unholdIf(match func(*flight) bool) (back bool, err error) {
	if s, err := b.locked(); err != nil || s.Held == nil || !match(s.Held) {
		return false, err
	}
	err = b.update(func(s *state) error {
		if back = s.Held != nil && match(s.Held); back {
			s.restore(s.Held.batch())
			s.Held = nil
		}
		return nil
	})
	return back, err
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// pasting reports a batch in flight that went as a paste.
func (b Box) pasting() (bool, error) {
	s, err := b.locked()
	return s.InFlight != nil && strings.HasPrefix(s.InFlight.ID, "p"), err
}

// HookPrinted records the batch this process's hook took for the coordinator in pane as received: dev printed it, and
// its agent takes the output.
func HookPrinted(c *tmux.Client, pane string) error {
	v, err := view(c, pane)
	if err != nil {
		return err
	}
	// Its inbox switched off meanwhile still keeps the batch
	v.Off = ""
	b, ok, err := v.boss()
	if !ok || err != nil {
		return err
	}
	s, err := b.Box.locked()
	if err != nil || s.Held == nil || s.Held.PID != os.Getpid() {
		return err
	}
	return b.Box.got(s.Held.ID)
}
