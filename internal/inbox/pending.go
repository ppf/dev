package inbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// The pending notes of a boss (its answers and messages, Boss.Place) wait in a file of their own until its inbox got
// them to the coordinator, so its next session gets the rest (Boss.keep). Locks go deliveries -> legacy -> pending -> inbox.

// ErrSuperseded is returned when an answer or settlement was reopened or overruled before it could be queued.
var ErrSuperseded = errors.New("answer was reopened or overruled before it was queued")

var errNeedDeliveriesLock = errors.New("need deliveries lock")

// PendingPath is the file of boss's pending notes on the tmux server at socket.
func PendingPath(socket, boss string) (string, error) {
	return pendingPath(socket, boss)
}

// pendingPath is the file of boss's pending notes on the tmux server at socket.
func pendingPath(socket, boss string) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return pendingIn(filepath.Join(dir, "inbox"), socket, boss), nil
}

// pendingIn keys the (socket, boss) pair unambiguously so two pairs whose human-readable names join identically
// (e.g. boss-app on /tmp/deploy-tmp/sock vs boss-app-tmp_deploy on /tmp/sock) never share a pending file.
func pendingIn(dir, socket, boss string) string {
	return filepath.Join(dir, "pending-"+todo.SessionKey(boss)+"-"+config.ServerKey(socket)+"-"+pendingPairHash(socket, boss)+".json")
}

// legacyPendingIn is the pre-hash pending filename written by older builds (v0.123.0–v0.126.0).
func legacyPendingIn(dir, socket, boss string) string {
	return filepath.Join(dir, "pending-"+todo.SessionKey(boss)+"-"+config.ServerKey(socket)+".json")
}

func pendingPairHash(socket, boss string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s\x00%d:%s", len(boss), boss, len(socket), socket)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

var tmuxBoxSuffix = regexp.MustCompile(`^_[0-9]+-[0-9]+\.json$`)

func boxFileName(socket, session string) string {
	return strings.Trim(config.ServerKey(socket)+"-"+unsafe.ReplaceAllString(session, "_"), "_") + ".json"
}

// boxMatchesSocket reports whether boxName (an inbox file name) belongs to the tmux server at socket.
func boxMatchesSocket(boxName, socket, myBox string) bool {
	base := filepath.Base(boxName)
	if base == "" || base == "." || base == "/" {
		return false
	}
	if myBox != "" && base == filepath.Base(myBox) {
		return true
	}
	if socket == "" {
		return false
	}
	rest, ok := strings.CutPrefix(base, config.ServerKey(socket)+"-")
	if !ok {
		return false
	}
	return tmuxBoxSuffix.MatchString(rest) || (!strings.Contains(rest, "-") && strings.HasSuffix(rest, ".json"))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// legacyNoteOwned validates whether note n in a legacy (unhashed) pending file belongs to (socket, boss).
func legacyNoteOwned(dir, socket, boss, myBox string, n Note) bool {
	if n.Socket != "" || n.Boss != "" {
		return (n.Socket == "" || n.Socket == socket) && (n.Boss == "" || n.Boss == boss)
	}
	if n.Box != "" {
		return boxMatchesSocket(n.Box, socket, myBox)
	}
	if n.SkipSession != "" {
		return boss == Manager && fileExists(filepath.Join(dir, boxFileName(socket, n.SkipSession)))
	}
	stateDir := filepath.Dir(dir)
	switch n.Kind {
	case Message:
		return messageOwnedBy(stateDir, socket, boss, stripPendingMark(n.Key))
	case Answered:
		hasStore, matched := todoOwnedBy(stateDir, socket, boss, n.Text)
		if hasStore {
			return matched
		}
		return !otherLegacyOwnerExists(dir, stateDir, socket, boss)
	default:
		return !otherLegacyOwnerExists(dir, stateDir, socket, boss)
	}
}

func messageOwnedBy(stateDir, socket, boss, msgID string) bool {
	if msgID == "" || socket == "" {
		return false
	}
	s := Messages{path: openbot.MessagePath(stateDir, config.ServerKey(socket))}
	m, err := s.read()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(m.Messages, func(msg Msg) bool {
		return msg.ID == msgID && msg.To == boss
	})
}

var answerTextRe = regexp.MustCompile(`^#(\d+) "([^"]*)"`)

func todoOwnedBy(stateDir, socket, boss, noteText string) (hasStore, matched bool) {
	if socket == "" || boss == "" {
		return false, false
	}
	m := answerTextRe.FindStringSubmatch(noteText)
	if len(m) != 3 {
		return false, false
	}
	id, err := strconv.Atoi(m[1])
	if err != nil {
		return false, false
	}
	question := m[2]
	todoName := config.ServerKey(socket) + "-" + todo.SessionKey(boss) + ".json"
	listPath := filepath.Join(stateDir, "todo", todoName)
	donePath := filepath.Join(stateDir, "todo", "done", todoName)
	checkFile := func(path string, wrapped bool) (exists, found bool) {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, false
		}
		if wrapped {
			var f struct {
				Items []todo.Item `json:"items"`
			}
			if json.Unmarshal(data, &f) != nil {
				return true, false
			}
			return true, slices.ContainsFunc(f.Items, func(it todo.Item) bool {
				return it.ID == id && it.Text == question
			})
		}
		var items []todo.Item
		if json.Unmarshal(data, &items) != nil {
			return true, false
		}
		return true, slices.ContainsFunc(items, func(it todo.Item) bool {
			return it.ID == id && it.Text == question
		})
	}
	e1, m1 := checkFile(listPath, true)
	e2, m2 := checkFile(donePath, false)
	return e1 || e2, m1 || m2
}

// otherLegacyOwnerExists reports whether any other (bossKey, serverKey) split of the legacy stem has
// state files (todo list, messages store, or session inbox) in the shared state directory.
func otherLegacyOwnerExists(inboxDir, stateDir, socket, boss string) bool {
	myBossKey := todo.SessionKey(boss)
	myServerKey := config.ServerKey(socket)
	stem := myBossKey + "-" + myServerKey
	for i := 1; i < len(stem)-1; i++ {
		if stem[i] != '-' {
			continue
		}
		candBoss, candServer := stem[:i], stem[i+1:]
		if candBoss == myBossKey && candServer == myServerKey {
			continue
		}
		if candBoss == "" || candServer == "" {
			continue
		}
		todoName := candServer + "-" + candBoss + ".json"
		if fileExists(filepath.Join(stateDir, "todo", todoName)) ||
			fileExists(filepath.Join(stateDir, "todo", "done", todoName)) ||
			fileExists(openbot.MessagePath(stateDir, candServer)) {
			return true
		}
		if matches, _ := filepath.Glob(filepath.Join(inboxDir, candServer+"-*.json")); len(matches) > 0 {
			for _, match := range matches {
				base := filepath.Base(match)
				if rest, ok := strings.CutPrefix(base, candServer+"-"); ok && (tmuxBoxSuffix.MatchString(rest) || !strings.Contains(rest, "-")) {
					return true
				}
			}
		}
	}
	return false
}

// adoptLegacyPending moves any notes owned by (socket, boss) from the legacy unhashed pending file into
// the new unambiguous pending file, leaving notes belonging to any other server/boss untouched.
// Lock order: legacy -> pending.
func adoptLegacyPending(dir, socket, boss, myBox string) error {
	legacy := legacyPendingIn(dir, socket, boss)
	if !havePending(legacy) {
		return nil
	}
	lock, err := lockPath(legacy)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(legacy)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return nil
	}
	var owned, other []Note
	for _, n := range all {
		if legacyNoteOwned(dir, socket, boss, myBox, n) {
			n.Socket, n.Boss = socket, boss
			owned = append(owned, n)
		} else {
			other = append(other, n)
		}
	}
	if len(owned) == 0 {
		return nil
	}
	dest := pendingIn(dir, socket, boss)
	if err := changePending(dest, func(cur []Note) []Note {
		for _, n := range owned {
			if sure(n) && slices.ContainsFunc(cur, func(q Note) bool { return q.Key == n.Key }) {
				continue
			}
			if n.TransferID != "" && slices.ContainsFunc(cur, func(q Note) bool { return q.TransferID == n.TransferID }) {
				continue
			}
			if n.DeliveryID != "" && slices.ContainsFunc(cur, func(q Note) bool { return q.DeliveryID == n.DeliveryID }) {
				continue
			}
			cur = append(cur, n)
		}
		return cur
	}, nil); err != nil {
		return err
	}
	if len(other) == 0 {
		if err := os.Remove(legacy); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeJSON(legacy, other)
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
	return AddPendingNoteIf(socket, boss, n, nil)
}

// AddPendingNoteIf is AddPendingNote, verifying check under the pending file lock before writing.
// When check returns false without error, nothing is queued and ErrSuperseded is returned.
func AddPendingNoteIf(socket, boss string, n Note, check func() (bool, error)) error {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return err
	}
	n.Key = pendingKey(n.Key)
	n.Socket, n.Boss = socket, boss
	return changePendingChecked(p, check, func(all []Note) []Note { return append(all, n) }, nil)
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
	return changePendingChecked(path, nil, change, then)
}

// changePendingChecked is changePending, running check (when non-nil) under path's lock before mutating anything.
func changePendingChecked(path string, check func() (bool, error), change func([]Note) []Note, then func() error) error {
	lock, err := lockPath(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if check != nil {
		ok, err := check()
		if err != nil {
			return err
		}
		if !ok {
			return ErrSuperseded
		}
	}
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
	_, _, err := WithdrawPendingBox(socket, boss, id, text)
	return err
}

// WithdrawPendingBox is WithdrawPending, also returning the inbox file basename (if any) it cleaned and whether a pending
// note was found. It always locks the pending file so concurrent answer/settle queue checks serialize against withdrawal.
func WithdrawPendingBox(socket, boss string, id int, text string) (box string, withdrawn bool, err error) {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return "", false, err
	}
	if err := adoptLegacyPending(filepath.Dir(p), socket, boss, ""); err != nil {
		return "", false, err
	}
	var gone Note
	err = changePending(p, func(all []Note) []Note {
		i := newestAnswer(all, answerPrefix(id, text))
		if i < 0 {
			return all
		}
		gone = all[i]
		return slices.Delete(all, i, i+1)
	}, func() error {
		if gone.Box == "" || !boxMatchesSocket(gone.Box, socket, "") {
			return nil
		}
		return Box{path: filepath.Join(filepath.Dir(p), filepath.Base(gone.Box))}.update(func(s *state) error {
			s.drop(gone.Key)
			return nil
		})
	})
	if gone.Kind != "" {
		withdrawn = true
		if gone.Box != "" {
			box = filepath.Base(gone.Box)
		}
	}
	return box, withdrawn, err
}

// pull brings b's pending notes into its inbox (keep).
func (b Boss) pull(now time.Time) error {
	dir := filepath.Dir(b.Box.path)
	p := b.pendingPath()
	legacy := legacyPendingIn(dir, b.socket, b.Name)
	if !havePending(p) && !havePending(legacy) {
		return nil
	}
	if err := adoptLegacyPending(dir, b.socket, b.Name, filepath.Base(b.Box.path)); err != nil {
		return err
	}
	if !havePending(p) {
		return nil
	}
	_, unread, err := b.keepWith(now, nil, nil, nil, false, true, nil)
	if errors.Is(err, errNeedDeliveriesLock) {
		// Promote any DeliveryIDs under strict lock order: deliveries -> pending -> box.
		dp, derr := deliveriesPath(b.socket, b.Name)
		if derr != nil {
			return derr
		}
		dLock, lerr := lockPath(dp)
		if lerr != nil {
			return lerr
		}
		defer func() { _ = dLock.Close() }()
		promote := func(ids []string) error {
			recs, rerr := readDeliveries(dp)
			if rerr != nil {
				return rerr
			}
			return markDeliveriesDoneLocked(dp, recs, ids)
		}
		_, unread, err = b.keepWith(now, nil, nil, nil, true, true, promote)
	}
	return errors.Join(unread, err)
}

func (b Boss) pendingPath() string { return pendingIn(filepath.Dir(b.Box.path), b.socket, b.Name) }

// keep changes b's pending notes with edit (nil: none), then puts those its inbox hasn't had into it, in their order,
// running after (nil: none) in the same write. The received ones leave the file: those an inbox had (Drained) and holds no
// more. One an earlier session's inbox still holds goes to b's; one whose inbox can't be read (unread) goes again. The
// file names a note's inbox before that has it. kept reports edit written, also when the inbox took nothing (err): a
// later pull does.
func (b Boss) keep(now time.Time, edit func([]Note) []Note, after func(*state)) (kept bool, unread, err error) {
	return b.keepChecked(now, nil, edit, after, true)
}

func (b Boss) keepChecked(now time.Time, check func() (bool, error), edit func([]Note) []Note, after func(*state), keepOnBoxErr bool) (kept bool, unread, err error) {
	if err := adoptLegacyPending(filepath.Dir(b.Box.path), b.socket, b.Name, filepath.Base(b.Box.path)); err != nil {
		return false, nil, err
	}
	return b.keepWith(now, check, edit, after, false, keepOnBoxErr, nil)
}

func (b Boss) keepWith(now time.Time, check func() (bool, error), edit func([]Note) []Note, after func(*state), fromPull, keepOnBoxErr bool, promote func([]string) error) (kept bool, unread, err error) {
	dir, here := filepath.Split(b.Box.path)
	var fresh []Note
	var keys []string
	var curErr error
	var promoteErr error
	var needLock bool
	record := false
	err = changePendingChecked(b.pendingPath(), check, func(all []Note) []Note {
		orig := all
		if edit != nil {
			all = edit(all)
		}
		var cur state
		if cur, curErr = b.Box.locked(); curErr != nil {
			if !keepOnBoxErr {
				return orig
			}
			return all
		}
		if fromPull || edit == nil {
			var deliveryIDs []string
			for _, n := range all {
				if n.DeliveryID != "" && (b.Box.session == "" || n.SkipSession != b.Box.session) {
					deliveryIDs = append(deliveryIDs, n.DeliveryID)
				}
			}
			if len(deliveryIDs) > 0 {
				if promote == nil {
					needLock = true
					return all
				}
				if promoteErr = promote(deliveryIDs); promoteErr != nil {
					return all
				}
			}
		}
		boxes := map[string]state{here: cur, "": cur}
		var left []Note
		for _, n := range all {
			if n.SkipSession != "" && b.Box.session != "" && n.SkipSession == b.Box.session {
				left = append(left, n)
				continue
			}
			if !sure(n) && n.TransferID == "" {
				n.Key = pendingKey(n.Key)
			}
			trackID := pendingTrackID(n)
			waits, received := cur.hadNote(n, trackID)
			if !waits && !received && n.Box != "" && boxMatchesSocket(n.Box, b.socket, here) {
				was, ok := boxes[n.Box]
				if !ok {
					var err error
					if was, err = (Box{path: filepath.Join(dir, filepath.Base(n.Box))}).locked(); err != nil {
						was, unread = state{}, errors.Join(unread, fmt.Errorf("an earlier session's notes may come again: %w", err))
					}
					boxes[n.Box] = was
				}
				_, received = was.hadNote(n, trackID)
			}
			if received {
				continue
			}
			if !waits {
				q := n
				q.Box, q.Socket, q.Boss, q.SkipSession = "", "", "", ""
				fresh = append(fresh, q)
			}
			n.Box = here
			n.Socket, n.Boss = b.socket, b.Name
			n.SkipSession = ""
			left, keys = append(left, n), append(keys, trackID)
			record = record || !slices.Contains(cur.Drained, trackID)
		}
		return left
	}, func() error {
		if needLock {
			return errNeedDeliveriesLock
		}
		if promoteErr != nil {
			return promoteErr
		}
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

func pendingTrackID(n Note) string {
	if !sure(n) && n.TransferID != "" {
		return n.TransferID
	}
	return n.Key
}

// keptForNext is where a note is that its boss's inbox didn't take.
const keptForNext = "kept for its next session"

// had reports the pending note with key still on its way through s, or received: s had it and holds it no more.
func (s *state) had(key string) (waits, received bool) {
	waits = s.holdsNote(func(n Note) bool { return n.Key == key })
	return waits, !waits && slices.Contains(s.Drained, key)
}

func (s *state) hadNote(n Note, trackID string) (waits, received bool) {
	if !sure(n) && n.TransferID != "" {
		waits = s.holdsNote(func(q Note) bool { return q.TransferID == trackID })
		return waits, !waits && slices.Contains(s.Drained, trackID)
	}
	return s.had(trackID)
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

// hold is take for a hook: waits while another hook holds a batch, and a batch with a pending note stays in Held until HookPrinted.
func (s *state) hold(now time.Time) Batch {
	if s.Held != nil {
		return Batch{}
	}
	if !slices.ContainsFunc(s.Notes, sure) {
		return s.take()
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
