package inbox

import (
	"cmp"
	"crypto/rand"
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
	"sync/atomic"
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

var (
	tmuxBoxSuffix          = regexp.MustCompile(`^_[0-9]+-[0-9]+\.json$`)
	tmuxBoxSessionRe       = regexp.MustCompile(`^_([0-9]+)-([0-9]+)\.json$`)
	settledRuleSuffixRe    = regexp.MustCompile(` \(rule #\d+\)$`)
	autoSettledBotSuffixRe = regexp.MustCompile(` \(bot: [^)]+\)$`)
)

func boxSessionInstance(boxName, socket string) (created, id int64, ok bool) {
	if socket == "" {
		return 0, 0, false
	}
	base := filepath.Base(boxName)
	rest, found := strings.CutPrefix(base, config.ServerKey(socket)+"-")
	if !found {
		return 0, 0, false
	}
	m := tmuxBoxSessionRe.FindStringSubmatch(rest)
	if len(m) != 3 {
		return 0, 0, false
	}
	id, err1 := strconv.ParseInt(m[1], 10, 64)
	created, err2 := strconv.ParseInt(m[2], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return created, id, true
}

// boxSessionOlder reports whether session box a is strictly older than session box b on socket.
func boxSessionOlder(a, b, socket string) bool {
	ca, ia, okA := boxSessionInstance(a, socket)
	cb, ib, okB := boxSessionInstance(b, socket)
	if !okA || !okB {
		return false
	}
	return ca < cb || (ca == cb && ia < ib)
}

// AnswerRev returns a stable revision identifier for a ticked todo item's answer,
// uniquely identifying its (ID, Added, Done, Decided, Text, Answer) revision.
func AnswerRev(it todo.Item) string {
	if it.Done == 0 || it.Answer == "" {
		return ""
	}
	decided := ""
	if it.Decided != nil {
		decided = it.Decided.By + "\x00" + it.Decided.Pick
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%d\x00%d\x00%s\x00%s\x00%s", it.ID, it.Added, it.Done, decided, it.Text, it.Answer)
	return fmt.Sprintf("%d:%d:%s", it.Added, it.Done, hex.EncodeToString(h.Sum(nil)[:8]))
}

func parseAnswerRev(rev string) (added, done int64, ok bool) {
	parts := strings.SplitN(rev, ":", 3)
	if len(parts) != 3 || parts[2] == "" {
		return 0, 0, false
	}
	a, err1 := strconv.ParseInt(parts[0], 10, 64)
	d, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return a, d, true
}

// noteTailForItem returns the suffix of noteText after `#<id> "<question>"` (or any `#<digits> "<question>"` when id == 0),
// validating that the suffix begins with a known Answered separator.
func noteTailForItem(noteText string, id int, question string) (string, bool) {
	var rest string
	if id > 0 {
		var ok bool
		if rest, ok = strings.CutPrefix(noteText, answerPrefix(id, question)); !ok {
			return "", false
		}
	} else {
		if !strings.HasPrefix(noteText, "#") {
			return "", false
		}
		i := 1
		for i < len(noteText) && noteText[i] >= '0' && noteText[i] <= '9' {
			i++
		}
		if i == 1 || !strings.HasPrefix(noteText[i:], ` "`) {
			return "", false
		}
		var ok bool
		if rest, ok = strings.CutPrefix(noteText[i+2:], question+`"`); !ok {
			return "", false
		}
	}
	if strings.HasPrefix(rest, ": ") ||
		strings.HasPrefix(rest, " on the web page: ") ||
		strings.HasPrefix(rest, " via "+Manager+" (") ||
		strings.HasPrefix(rest, " via OpenBot (") ||
		strings.HasPrefix(rest, " settled by the "+Manager+" with your recommended option: ") ||
		strings.HasPrefix(rest, " settled by Auto Mode with your recommended option: ") ||
		strings.HasPrefix(rest, " overruled by the user (") {
		return rest, true
	}
	return "", false
}

func handOnApprovalSuffix(it todo.Item) string {
	if it.HandOn == nil || it.HandOn.ApprovalID == "" {
		return ""
	}
	sha := it.HandOn.BriefSHA256
	if len(sha) > 12 {
		sha = sha[:12]
	}
	return fmt.Sprintf(" [approval:%s target:%s sha:%s]", it.HandOn.ApprovalID, it.HandOn.TargetBoss, sha)
}

// noteMatchesItem reports whether an Answered note's text matches ticked todo item it on id, question, and recorded answer.
func noteMatchesItem(noteText string, it todo.Item) bool {
	if it.Done == 0 || it.Answer == "" {
		return false
	}
	rest, ok := noteTailForItem(noteText, it.ID, it.Text)
	if !ok {
		return false
	}
	if suffix := handOnApprovalSuffix(it); suffix != "" {
		rest = strings.TrimSuffix(rest, suffix)
	}
	switch {
	case strings.HasPrefix(rest, ": "):
		return rest[len(": "):] == it.Answer
	case strings.HasPrefix(rest, " on the web page: "):
		return rest[len(" on the web page: "):] == it.Answer
	case strings.HasPrefix(rest, " settled by the "+Manager+" with your recommended option: "):
		ans := rest[len(" settled by the "+Manager+" with your recommended option: "):]
		ans = settledRuleSuffixRe.ReplaceAllString(ans, "")
		return ans == it.Answer
	case strings.HasPrefix(rest, " settled by Auto Mode with your recommended option: "):
		ans := rest[len(" settled by Auto Mode with your recommended option: "):]
		ans, _, _ = strings.Cut(ans, autoSettledCommit)
		ans = autoSettledBotSuffixRe.ReplaceAllString(ans, "")
		return ans == it.Answer
	case strings.HasPrefix(rest, " via "+Manager+" ("):
		return strings.HasSuffix(rest, `"): `+it.Answer)
	case strings.HasPrefix(rest, " via OpenBot ("):
		return strings.HasSuffix(rest, fmt.Sprintf(`"): "%s"`, noteEscapes.Replace(it.Answer)))
	case strings.HasPrefix(rest, " overruled by the user ("):
		return strings.HasSuffix(rest, `): `+it.Answer)
	}
	return false
}

type legacySplit struct {
	bossKey   string
	serverKey string
}

func otherLegacySplits(myBossKey, myServerKey string) []legacySplit {
	stem := myBossKey + "-" + myServerKey
	var splits []legacySplit
	for i := 1; i < len(stem)-1; i++ {
		if stem[i] != '-' {
			continue
		}
		candBoss, candServer := stem[:i], stem[i+1:]
		if (candBoss == myBossKey && candServer == myServerKey) || candBoss == "" || candServer == "" {
			continue
		}
		splits = append(splits, legacySplit{bossKey: candBoss, serverKey: candServer})
	}
	return splits
}

type todoSnapshot struct {
	hasStore   bool
	unreadable bool
	list       []todo.Item
	done       []todo.Item
}

func readTodoSnapshot(stateDir, serverKey, bossKey string) todoSnapshot {
	if stateDir == "" || serverKey == "" || bossKey == "" {
		return todoSnapshot{}
	}
	todoName := serverKey + "-" + bossKey + ".json"
	listPath := filepath.Join(stateDir, "todo", todoName)
	donePath := filepath.Join(stateDir, "todo", "done", todoName)
	var snap todoSnapshot
	if data, err := os.ReadFile(listPath); err == nil {
		snap.hasStore = true
		var f struct {
			Items []todo.Item `json:"items"`
		}
		if json.Unmarshal(data, &f) != nil {
			snap.unreadable = true
		} else {
			snap.list = f.Items
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		snap.hasStore = true
		snap.unreadable = true
	}
	if data, err := os.ReadFile(donePath); err == nil {
		snap.hasStore = true
		var items []todo.Item
		if json.Unmarshal(data, &items) != nil {
			snap.unreadable = true
		} else {
			snap.done = items
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		snap.hasStore = true
		snap.unreadable = true
	}
	return snap
}

func supersededInList(list []todo.Item, it todo.Item) bool {
	origCreated := cmp.Or(it.Created, it.Added)
	return slices.ContainsFunc(list, func(y todo.Item) bool {
		return y.Text == it.Text && y.Added > it.Added && (y.ID == it.ID || cmp.Or(y.Created, y.Added) == origCreated)
	})
}

func (snap todoSnapshot) matchesAnswerNote(n Note) bool {
	if !snap.hasStore || snap.unreadable {
		return false
	}
	matches := func(it todo.Item) bool {
		if it.Done == 0 || it.Answer == "" {
			return false
		}
		if n.AnswerRev != "" {
			return AnswerRev(it) == n.AnswerRev
		}
		return noteMatchesItem(n.Text, it)
	}
	if slices.ContainsFunc(snap.list, matches) {
		return true
	}
	for _, it := range snap.done {
		if !matches(it) {
			continue
		}
		if !supersededInList(snap.list, it) {
			return true
		}
	}
	return false
}

// pendingObsolete reports a note of all, pending for boss, that no longer holds: an answer taken back or an ask no longer open.
func pendingObsolete(stateDir, socket, boss string, n Note, all []Note, now time.Time) bool {
	return pendingAnswerWithdrawn(stateDir, socket, boss, n, now) || pendingAskGone(stateDir, socket, n, all)
}

// askList is a list's file as pendingAskGone reads it.
type askList struct {
	Items     []todo.Item `json:"items"`
	MovedTo   string      `json:"moved_to"`
	TakenFrom string      `json:"taken_from"`
}

// readAskList is the list key's file, ok=false when it is missing or unreadable.
func readAskList(stateDir, key string) (l askList, ok bool) {
	data, err := os.ReadFile(filepath.Join(stateDir, "todo", key+".json"))
	ok = err == nil && json.Unmarshal(data, &l) == nil
	return l, ok
}

// askID is the number of the item a WaitsOnYou note is of, 0 when it names none.
func (n Note) askID() (id int) {
	_, _ = fmt.Sscanf(n.Text, "#%d ", &id)
	return id
}

// pendingAskGone reports an ask no list has open: answered, ticked, or reworded with the new question's note in all. On
// doubt (a list missing or unreadable, a new question nobody told the manager of) the ask stays.
func pendingAskGone(stateDir, socket string, n Note, all []Note) bool {
	id := n.askID()
	if socket == "" || n.Worker == "" || !n.ofAsk() || id == 0 {
		return false
	}
	key := config.ServerKey(socket) + "-" + todo.SessionKey(n.Worker)
	l, ok := readAskList(stateDir, key)
	if !ok {
		return false
	}
	isOpen := func(it todo.Item) bool { return it.Done == 0 && len(it.Options) > 0 }
	if i := slices.IndexFunc(l.Items, func(it todo.Item) bool { return it.ID == id && isOpen(it) }); i >= 0 {
		text := l.Items[i].Text
		reworded := n.AskText != "" && !todo.SameAsk(n.AskText, text) && slices.ContainsFunc(all, func(q Note) bool {
			return q.Worker == n.Worker && q.ofAsk() && q.askID() == id && q.AskText != "" && todo.SameAsk(q.AskText, text)
		})
		if !reworded {
			return false
		}
	}
	// A take-over tells the manager nothing, and may renumber: the taker's list has the ask by its text
	paths, err := filepath.Glob(filepath.Join(stateDir, "todo", "*.json"))
	if err != nil {
		return false
	}
	followed := l.MovedTo == ""
	for _, p := range paths {
		k := strings.TrimSuffix(filepath.Base(p), ".json")
		if k == key {
			continue
		}
		t, ok := readAskList(stateDir, k)
		if k != l.MovedTo && t.TakenFrom != key {
			continue
		}
		if !ok || t.MovedTo != "" || n.AskText == "" ||
			slices.ContainsFunc(t.Items, func(it todo.Item) bool { return isOpen(it) && todo.SameAsk(n.AskText, it.Text) }) {
			return false
		}
		followed = followed || k == l.MovedTo
	}
	return followed
}

// pendingAnswerWithdrawn reports whether a pending Answered note n is obsolete according to (socket, boss)'s
// current todo store (e.g. reopened by an older v0.123.0 binary that only checked the legacy pending filename,
// or superseded by a newer answer revision). Returns false when no todo store exists or cannot be read.
func pendingAnswerWithdrawn(stateDir, socket, boss string, n Note, now time.Time) bool {
	if n.Kind != Answered || socket == "" || boss == "" {
		return false
	}
	snap := readTodoSnapshot(stateDir, config.ServerKey(socket), todo.SessionKey(boss))
	if !snap.hasStore || snap.unreadable {
		return false
	}
	if n.AnswerRev != "" {
		if snap.matchesAnswerNote(n) {
			return false
		}
		revAdded, revDone, ok := parseAnswerRev(n.AnswerRev)
		for _, it := range snap.list {
			if it.Done == 0 {
				if _, matched := noteTailForItem(n.Text, it.ID, it.Text); matched {
					return true
				}
			}
			if ok && it.Added > revAdded {
				if _, matched := noteTailForItem(n.Text, 0, it.Text); matched {
					return true
				}
			}
		}
		for _, it := range snap.done {
			if ok && it.Added > revAdded {
				if _, matched := noteTailForItem(n.Text, 0, it.Text); matched {
					return true
				}
			}
		}
		if ok && len(snap.done) < 50 && now.Unix()-revDone < int64(todo.KeptFor/time.Second) {
			return true
		}
		return false
	}
	if snap.matchesAnswerNote(n) {
		return false
	}
	for _, it := range snap.list {
		if _, matched := noteTailForItem(n.Text, it.ID, it.Text); matched {
			return true
		}
	}
	for _, it := range snap.done {
		if _, matched := noteTailForItem(n.Text, it.ID, it.Text); matched {
			return true
		}
	}
	return false
}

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
		msgID := stripPendingMark(n.Key)
		if !messageOwnedBy(stateDir, socket, boss, msgID) {
			return false
		}
		for _, split := range otherLegacySplits(todo.SessionKey(boss), config.ServerKey(socket)) {
			if messageOwnedByKeys(stateDir, split.serverKey, split.bossKey, msgID) {
				return false
			}
		}
		return true
	case Answered:
		return legacyAnswerOwned(dir, stateDir, socket, boss, n)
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

func messageOwnedByKeys(stateDir, serverKey, bossKey, msgID string) bool {
	if msgID == "" || serverKey == "" || bossKey == "" {
		return false
	}
	s := Messages{path: openbot.MessagePath(stateDir, serverKey)}
	m, err := s.read()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(m.Messages, func(msg Msg) bool {
		return msg.ID == msgID && todo.SessionKey(msg.To) == bossKey
	})
}

func legacyAnswerOwned(inboxDir, stateDir, socket, boss string, n Note) bool {
	if socket == "" || boss == "" {
		return false
	}
	myBossKey := todo.SessionKey(boss)
	myServerKey := config.ServerKey(socket)
	mySnap := readTodoSnapshot(stateDir, myServerKey, myBossKey)
	if mySnap.unreadable {
		return false
	}
	if mySnap.hasStore {
		if !mySnap.matchesAnswerNote(n) {
			return false
		}
		for _, split := range otherLegacySplits(myBossKey, myServerKey) {
			otherSnap := readTodoSnapshot(stateDir, split.serverKey, split.bossKey)
			if otherSnap.unreadable || otherSnap.matchesAnswerNote(n) {
				return false
			}
		}
		return true
	}
	return !otherLegacyOwnerExists(inboxDir, stateDir, socket, boss)
}

// otherLegacyOwnerExists reports whether any other (bossKey, serverKey) split of the legacy stem has
// state files (todo list, messages store, or session inbox) in the shared state directory.
func otherLegacyOwnerExists(inboxDir, stateDir, socket, boss string) bool {
	for _, split := range otherLegacySplits(todo.SessionKey(boss), config.ServerKey(socket)) {
		candBoss, candServer := split.bossKey, split.serverKey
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

// OnManagerPendingWake is called by wakeClosed whenever a wake-urgent note is added to the closed
// manager's pending queue. Set by cmd at process startup to trigger a non-blocking `dev manager wake`.
var OnManagerPendingWake func(socket string, n Note)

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
	if n.At == 0 {
		n.At = time.Now().Unix()
	}
	n.Key = pendingKey(n.Key)
	n.Socket, n.Boss = socket, boss
	writePending := func() error {
		return changePendingChecked(p, check, func(all []Note) []Note { return append(all, n) }, nil)
	}
	if err := (Boss{Name: boss, socket: socket}).underActivity(writePending); err != nil {
		return err
	}
	wakeClosed(socket, boss, n)
	return nil
}

// wakeClosed wakes boss, closed, for n added to its pending queue when boss is the manager and n is urgent. Not for a
// routine's task: dev routines alone starts its target, on what was approved and while it is.
func wakeClosed(socket, boss string, n Note) {
	if boss == Manager && n.Kind != Routine && WakeUrgent(n) && OnManagerPendingWake != nil {
		OnManagerPendingWake(socket, n)
	}
}

// ManagerPendingSummary summarizes non-quiet, non-withdrawn notes waiting in the manager's pending queue.
type ManagerPendingSummary struct {
	Total  int
	Urgent int
	Mature int
}

// ManagerPending inspects the manager's pending queue (and any legacy pending file) plus its queued web sends on
// socket at now without mutating them, counting total wakeable notes, immediately urgent notes, and non-urgent notes that
// have waited at least managerCollectWindow.
func ManagerPending(socket string, now time.Time) (ManagerPendingSummary, error) {
	if socket == "" {
		return ManagerPendingSummary{}, nil
	}
	p, err := pendingPath(socket, Manager)
	if err != nil {
		return ManagerPendingSummary{}, err
	}
	dir := filepath.Dir(p)
	stateDir := filepath.Dir(dir)
	var notes []Note
	if havePending(p) {
		lock, err := lockPath(p)
		if err != nil {
			return ManagerPendingSummary{}, err
		}
		all, rerr := readPending(p)
		_ = lock.Close()
		if rerr != nil {
			return ManagerPendingSummary{}, rerr
		}
		notes = append(notes, all...)
	}
	legacy := legacyPendingIn(dir, socket, Manager)
	if havePending(legacy) {
		lock, err := lockPath(legacy)
		if err != nil {
			return ManagerPendingSummary{}, err
		}
		all, rerr := readPending(legacy)
		_ = lock.Close()
		if rerr != nil {
			return ManagerPendingSummary{}, rerr
		}
		for _, n := range all {
			if legacyNoteOwned(dir, socket, Manager, "", n) {
				notes = append(notes, n)
			}
		}
	}
	var sum ManagerPendingSummary
	for _, n := range notes {
		if n.quiet() || n.Kind == Routine || pendingObsolete(stateDir, socket, Manager, n, notes, now) {
			continue
		}
		sum.Total++
		if WakeUrgent(n) {
			sum.Urgent++
		} else if n.At == 0 || now.Sub(time.Unix(n.At, 0)) >= managerCollectWindow {
			sum.Mature++
		}
	}
	// Queued /manager web sends wait on the manager: each wakes it and keeps auto-close off.
	q, err := OpenManagerQueue(socket)
	if err != nil {
		return ManagerPendingSummary{}, err
	}
	queued, err := q.List()
	if err != nil {
		return ManagerPendingSummary{}, err
	}
	sum.Total += len(queued)
	sum.Urgent += len(queued)
	return sum, nil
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

// answerMatcher returns a predicate matching an Answered note for the given reopened todo item.
// When it carries a concrete AnswerRev (reopen of a ticked item), tagged notes match ONLY by exact AnswerRev
// and legacy untagged notes match by (ID, Text, Answer) so a delayed reopen never removes a newer replacement answer.
// When it has no Done/Answer (legacy id+text withdrawal), it falls back to answerPrefix(it.ID, it.Text).
func answerMatcher(it todo.Item) func(Note) bool {
	rev := AnswerRev(it)
	if rev != "" {
		return func(n Note) bool {
			if n.Kind != Answered {
				return false
			}
			if n.AnswerRev != "" {
				return n.AnswerRev == rev
			}
			return noteMatchesItem(n.Text, it)
		}
	}
	prefix := answerPrefix(it.ID, it.Text)
	return func(n Note) bool {
		return n.Kind == Answered && strings.HasPrefix(n.Text, prefix)
	}
}

func newestMatchingAnswer(notes []Note, match func(Note) bool) int {
	for i, n := range slices.Backward(notes) {
		if match(n) {
			return i
		}
	}
	return -1
}

// withdrawLegacyAnswer removes a matching answer for reopened item it from a legacy unhashed pending file
// when adoptLegacyPending left it behind (because ReopenWith already reopened the item in the todo store),
// refusing removal if another colliding (boss, server) split also owns the note.
// Lock order: legacy -> box.
func withdrawLegacyAnswer(dir, socket, boss string, it todo.Item, match func(Note) bool) (Note, error) {
	legacy := legacyPendingIn(dir, socket, boss)
	if !havePending(legacy) {
		return Note{}, nil
	}
	lock, err := lockPath(legacy)
	if err != nil {
		return Note{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := readPending(legacy)
	if err != nil || len(all) == 0 {
		return Note{}, err
	}
	stateDir := filepath.Dir(dir)
	splits := otherLegacySplits(todo.SessionKey(boss), config.ServerKey(socket))
	var gone Note
	idx := -1
	for i, n := range slices.Backward(all) {
		if !match(n) {
			continue
		}
		if (n.Socket != "" && n.Socket != socket) || (n.Boss != "" && n.Boss != boss) {
			continue
		}
		if n.Box != "" && !boxMatchesSocket(n.Box, socket, "") {
			continue
		}
		if n.Socket == "" && n.Boss == "" && n.Box == "" {
			ambiguous := false
			for _, split := range splits {
				otherSnap := readTodoSnapshot(stateDir, split.serverKey, split.bossKey)
				if otherSnap.unreadable || otherSnap.matchesAnswerNote(n) {
					ambiguous = true
					break
				}
			}
			if ambiguous {
				continue
			}
		}
		gone, idx = n, i
		break
	}
	if idx < 0 {
		return Note{}, nil
	}
	left := slices.Delete(all, idx, idx+1)
	if len(left) == 0 {
		if err := os.Remove(legacy); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Note{}, err
		}
	} else if err := writeJSON(legacy, left); err != nil {
		return Note{}, err
	}
	if gone.Box != "" && boxMatchesSocket(gone.Box, socket, "") {
		if err := (Box{path: filepath.Join(dir, filepath.Base(gone.Box))}).update(func(s *state) error {
			s.drop(gone.Key)
			return nil
		}); err != nil {
			return gone, err
		}
	}
	return gone, nil
}

// dropPending drops boss's pending notes that is reports, from the inbox they went to too; dropped: there were some, and
// its coordinator has none of them. One onWay (nil: none) reports on its way to the coordinator stays where it is.
func dropPending(socket, boss string, is func(Note) bool, onWay func(*state, Note) bool) (dropped bool, err error) {
	p, err := pendingPath(socket, boss)
	if err != nil || !havePending(p) {
		return false, err
	}
	some, unread := false, true
	var boxErr error
	err = changePending(p, func(all []Note) []Note {
		return slices.DeleteFunc(all, func(n Note) bool {
			if !is(n) {
				return false
			}
			if n.Box != "" && boxMatchesSocket(n.Box, socket, "") {
				// Its inbox first: one that can't be changed keeps the note pending too, for the next try
				stays := false
				err := Box{path: filepath.Join(filepath.Dir(p), filepath.Base(n.Box))}.update(func(s *state) error {
					if stays = onWay != nil && onWay(s, n); stays {
						return nil
					}
					unread = unread && slices.ContainsFunc(s.Notes, func(q Note) bool { return q.Key == n.Key })
					s.drop(n.Key)
					return nil
				})
				if err != nil {
					boxErr = errors.Join(boxErr, err)
					return false
				}
				if stays {
					unread = false
					return false
				}
			}
			some = true
			return true
		})
	}, nil)
	err = errors.Join(err, boxErr)
	return some && unread && err == nil, err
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
	return WithdrawPendingItem(socket, boss, todo.Item{ID: id, Text: text})
}

// WithdrawPendingItem is WithdrawPendingBox, matching the exact reopened revision of it when it carries Done and Answer
// so a delayed reopen never removes a newer replacement answer.
func WithdrawPendingItem(socket, boss string, it todo.Item) (box string, withdrawn bool, err error) {
	p, err := pendingPath(socket, boss)
	if err != nil {
		return "", false, err
	}
	dir := filepath.Dir(p)
	if err := adoptLegacyPending(dir, socket, boss, ""); err != nil {
		return "", false, err
	}
	match := answerMatcher(it)
	var gone Note
	err = changePending(p, func(all []Note) []Note {
		i := newestMatchingAnswer(all, match)
		if i < 0 {
			return all
		}
		gone = all[i]
		return slices.Delete(all, i, i+1)
	}, func() error {
		if gone.Box == "" || !boxMatchesSocket(gone.Box, socket, "") {
			return nil
		}
		return Box{path: filepath.Join(dir, filepath.Base(gone.Box))}.update(func(s *state) error {
			s.drop(gone.Key)
			return nil
		})
	})
	if err == nil && gone.Kind == "" {
		gone, err = withdrawLegacyAnswer(dir, socket, boss, it, match)
	}
	if gone.Kind != "" {
		withdrawn = true
		if gone.Box != "" {
			box = filepath.Base(gone.Box)
		}
	}
	return box, withdrawn, err
}

// A restart can leave a copy in the original inbox. Only the pending record names the owner.
func pendingHandoff(all []Note, path, socket string, h Handoff) (Box, int) {
	for i, n := range all {
		if n.Kind == Message && strings.EqualFold(n.HandoffID, h.ID) && n.Key != "" &&
			n.Socket == socket && n.Boss == h.Boss && boxMatchesSocket(n.Box, socket, "") {
			return Box{path: filepath.Join(filepath.Dir(path), filepath.Base(n.Box))}, i
		}
	}
	return Box{}, -1
}

// waitingHandoff reports whether h is still queued in s.Notes (queued) or already taken into s.InFlight/s.Held
// without being marked Gone (taken) in its owning session's inbox.
func waitingHandoff(socket, session string, h Handoff) (queued, taken bool) {
	path, err := pendingPath(socket, h.Boss)
	if err == nil {
		if all, rerr := readPending(path); rerr == nil {
			if box, i := pendingHandoff(all, path, socket, h); i >= 0 {
				if session != "" && box.Base() != boxFileName(socket, session) {
					return false, false
				}
				if q, qerr := box.HasPendingNote(all[i].Key); qerr == nil && q {
					return true, false
				}
				if tk, terr := box.hasTakenHandoff(all[i].Key, h.ID); terr == nil && tk {
					return false, true
				}
				return false, false
			}
		}
	}
	if h.Session != "" && (session == "" || session == h.Session) {
		if box, oerr := Open(socket, h.Session); oerr == nil {
			if tk, terr := box.hasTakenHandoff(h.MessageID, h.ID); terr == nil && tk {
				return false, true
			}
		}
	}
	return false, false
}

func withdrawQueuedHandoff(socket string, h Handoff) (bool, error) {
	path, err := pendingPath(socket, h.Boss)
	if err != nil {
		return false, err
	}
	var removed bool
	var boxErr error
	err = changePending(path, func(all []Note) []Note {
		box, i := pendingHandoff(all, path, socket, h)
		if i < 0 {
			return all
		}
		// Hold the pending lock across removal so a pull cannot transfer the note mid-stop.
		removed, boxErr = box.RemoveNote(all[i].Key)
		if boxErr != nil || !removed {
			return all
		}
		return slices.Delete(all, i, i+1)
	}, nil)
	return removed, errors.Join(err, boxErr)
}

// withdrawTakenHandoff marks an already-taken handoff note (in s.Held or s.InFlight) as Gone in its owning box
// and removes it from pending.json so expire/restore/restart cannot redeliver it.
func withdrawTakenHandoff(socket string, h Handoff) (taken bool, owner Box, err error) {
	if h.Boss != "" {
		path, perr := pendingPath(socket, h.Boss)
		if perr != nil {
			return false, Box{}, perr
		}
		var boxErr error
		err = changePending(path, func(all []Note) []Note {
			box, i := pendingHandoff(all, path, socket, h)
			if i < 0 {
				return all
			}
			taken, boxErr = box.markHandoffGone(all[i].Key, h.ID)
			if boxErr != nil || !taken {
				return all
			}
			owner = box
			return slices.Delete(all, i, i+1)
		}, nil)
		if err != nil || boxErr != nil || taken {
			return taken, owner, errors.Join(err, boxErr)
		}
	}
	if h.Session != "" {
		box, oerr := Open(socket, h.Session)
		if oerr != nil {
			return false, Box{}, oerr
		}
		taken, boxErr := box.markHandoffGone(h.MessageID, h.ID)
		if taken {
			owner = box
		}
		return taken, owner, boxErr
	}
	return false, Box{}, nil
}

// WithdrawApproval removes a queued note carrying approvalID from targetBoss's pending.json and owning inbox
// (cancelledQueued=true), or marks an already-taken Held/InFlight note Gone and removes it from pending.json
// (taken=true, owner set) so expire/restore/restart cannot redeliver it.
func WithdrawApproval(socket, targetBoss, approvalID string) (cancelledQueued, taken bool, owner Box, err error) {
	approvalID = strings.TrimSpace(approvalID)
	if socket == "" || targetBoss == "" || approvalID == "" {
		return false, false, Box{}, nil
	}
	path, err := pendingPath(socket, targetBoss)
	if err != nil {
		return false, false, Box{}, err
	}
	if !havePending(path) {
		return false, false, Box{}, nil
	}
	var boxErr error
	err = changePending(path, func(all []Note) []Note {
		for i := len(all) - 1; i >= 0; i-- {
			n := all[i]
			if n.ApprovalID != approvalID || n.Socket != socket || !strings.EqualFold(n.Boss, targetBoss) {
				continue
			}
			if n.Box != "" && boxMatchesSocket(n.Box, socket, "") {
				box := Box{path: filepath.Join(filepath.Dir(path), filepath.Base(n.Box))}
				rem, tk, berr := box.WithdrawApprovalNote(approvalID)
				if berr != nil {
					boxErr = errors.Join(boxErr, berr)
					continue
				}
				if rem {
					cancelledQueued = true
				}
				if tk {
					taken = true
					owner = box
				}
				if rem || tk {
					all = slices.Delete(all, i, i+1)
				}
			} else {
				// Queued in pending for a closed boss's next session (not yet in any box): removing from pending cancels it.
				cancelledQueued = true
				all = slices.Delete(all, i, i+1)
			}
		}
		return all
	}, nil)
	return cancelledQueued, taken, owner, errors.Join(err, boxErr)
}

// pendingHasApproval reports whether targetBoss's pending.json still holds an unacknowledged note for approvalID.
// Uses a lock-free atomic snapshot read (preserving lock order); unexpected read errors return true (fail safe).
func pendingHasApproval(socket, targetBoss, approvalID string) bool {
	if socket == "" || targetBoss == "" || approvalID == "" {
		return false
	}
	path, err := pendingPath(socket, targetBoss)
	if err != nil {
		return true
	}
	all, err := readPending(path)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return slices.ContainsFunc(all, func(n Note) bool {
		return n.ApprovalID == approvalID && n.Socket == socket && strings.EqualFold(n.Boss, targetBoss)
	})
}

func (b Boss) dropPendingKeys(keys []string) error {
	if len(keys) == 0 || b.socket == "" || b.Name == "" {
		return nil
	}
	path := b.pendingPath()
	if !havePending(path) {
		return nil
	}
	return changePending(path, func(all []Note) []Note {
		return slices.DeleteFunc(all, func(n Note) bool {
			return slices.Contains(keys, n.Key)
		})
	}, nil)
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
	stateDir := filepath.Dir(filepath.Clean(dir))
	var fresh []Note
	var keys []string
	var withdrawnKeys []string
	var curErr error
	var promoteErr error
	var needLock bool
	record := false
	err = changePendingChecked(b.pendingPath(), check, func(all []Note) []Note {
		orig := all
		staleHere := slices.ContainsFunc(orig, func(q Note) bool {
			return q.Box != "" && q.Box != here && boxMatchesSocket(q.Box, b.socket, here) && boxSessionOlder(here, q.Box, b.socket)
		})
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
		withdrawnIdx := make([]bool, len(all))
		for i, n := range all {
			if n.SkipSession != "" && b.Box.session != "" && n.SkipSession == b.Box.session {
				continue
			}
			if pendingObsolete(stateDir, b.socket, b.Name, n, all, now) {
				withdrawnIdx[i] = true
			}
		}
		if fromPull || edit == nil {
			var deliveryIDs []string
			for i, n := range all {
				if withdrawnIdx[i] {
					continue
				}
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
		for i, n := range all {
			if n.SkipSession != "" && b.Box.session != "" && n.SkipSession == b.Box.session {
				left = append(left, n)
				continue
			}
			if withdrawnIdx[i] {
				if n.Key != "" {
					withdrawnKeys = append(withdrawnKeys, n.Key)
				}
				continue
			}
			if !sure(n) && n.TransferID == "" {
				n.Key = pendingKey(n.Key)
			}
			trackID := pendingTrackID(n)
			waits, received := cur.hadNote(n, trackID)
			otherBox := n.Box != "" && n.Box != here && boxMatchesSocket(n.Box, b.socket, here)
			otherReceived := false
			if otherBox {
				was, ok := boxes[n.Box]
				if !ok {
					var err error
					if was, err = (Box{path: filepath.Join(dir, filepath.Base(n.Box))}).locked(); err != nil {
						was, unread = state{}, errors.Join(unread, fmt.Errorf("an earlier session's notes may come again: %w", err))
					}
					boxes[n.Box] = was
				}
				_, otherReceived = was.hadNote(n, trackID)
			}
			if received || otherReceived {
				continue
			}
			if staleHere || (otherBox && boxSessionOlder(here, n.Box, b.socket)) {
				// Never regress a pending record from a newer session instance back to an older session's box,
				// and never claim brand-new pending notes into a proven-stale session's box.
				if n.Socket == "" {
					n.Socket = b.socket
				}
				if n.Boss == "" {
					n.Boss = b.Name
				}
				left = append(left, n)
				continue
			}
			if !waits {
				q := n
				q.Box, q.Socket, q.Boss, q.SkipSession = "", "", "", ""
				q.OnPage = false // the inbox that would have it asked later (pageFirst) isn't this one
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
		kept = curErr == nil || keepOnBoxErr
		if curErr != nil || (!record && len(withdrawnKeys) == 0) {
			return curErr
		}
		return b.Box.update(func(s *state) error {
			for _, k := range withdrawnKeys {
				s.drop(k)
			}
			if record {
				for _, n := range fresh {
					s.add(n, now)
				}
				s.Drained = keys
				if after != nil {
					after(s)
				}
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
	s.Held.Token = procToken
	return bt
}

var procToken = newProcToken()

func newProcToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

func heldBySelf(f *flight) bool {
	return f != nil && f.PID == os.Getpid() && f.Token == procToken
}

var batchSeq atomic.Uint64

// batchID is a held ("h"), pasted ("p") or socket-sent ("s") batch's own: Seq counts only those queued to Codex, which it shows.
func batchID(kind string) string {
	return kind + strconv.FormatInt(time.Now().UnixNano(), 10) + "-" + strconv.FormatUint(batchSeq.Add(1), 10)
}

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

// backAndCheck puts back any held batch whose hook process is gone or expired, then withdraws stale notes.
func (b Boss) backAndCheck(c *tmux.Client, now time.Time) error {
	_, err := b.Box.unholdIf(func(f *flight) bool {
		return f.PID == os.Getpid() || !alive(f.PID) || now.Unix()-f.At >= int64(flightTimeout.Seconds())
	})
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
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// pasting reports a batch in flight that went as a paste.
func (b Box) pasting() (bool, error) {
	s, err := b.locked()
	return s.InFlight != nil && strings.HasPrefix(s.InFlight.ID, "p"), err
}

// releaseHeld clears s.Held under one lock when this process holds it (matching PID and token).
func (b Box) releaseHeld() error {
	return b.update(func(s *state) error {
		if heldBySelf(s.Held) {
			s.Held = nil
		}
		return nil
	})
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
	return b.Box.releaseHeld()
}
