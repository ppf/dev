package inbox

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	sysunix "golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// How a boss's session ended, as its last-session file says.
const (
	EndedClosed      = "closed"
	EndedCleared     = "cleared (/clear)"
	EndedGoneStart   = "not written at its end (a crash, a kill, a failed write or an older dev's close), found at its next start"
	EndedGoneManager = "not written at its end (a crash, a kill, a failed write or an older dev's close), found at the manager's start"
)

// LastSessionDir is the manager folder's directory of the bosses' last-session files.
func LastSessionDir() (string, error) {
	dir, err := config.ManagerDir()
	return filepath.Join(dir, "bosses"), err
}

// LastSessionPath is the last-session file of boss on the tmux server at socket: <manager folder>/bosses/<boss>.md,
// <boss>@<server>.md on any but the default server; a / or @ in the name is _ there.
func LastSessionPath(socket, boss string) (string, error) {
	dir, err := LastSessionDir()
	return filepath.Join(dir, strings.NewReplacer("/", "_", "@", "_").Replace(boss)+serverSuffix(socket)+".md"), err
}

const maxLastSessionBytes = 256 << 10

func validLastSessionBoss(boss string) error {
	if !strings.HasPrefix(boss, "boss-") || len(boss) <= len("boss-") {
		return fmt.Errorf("invalid boss name %q: expected boss-<project>", boss)
	}
	if strings.Contains(boss, "..") || strings.ContainsAny(boss, `/\@`) ||
		strings.ContainsFunc(boss, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return fmt.Errorf("invalid boss name %q", boss)
	}
	return nil
}

func openLastSessionDirFD() (int, error) {
	dir, err := LastSessionDir()
	if err != nil {
		return -1, err
	}
	fd, err := sysunix.Open(dir, sysunix.O_RDONLY|sysunix.O_DIRECTORY|sysunix.O_NOFOLLOW|sysunix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, sysunix.ELOOP) || errors.Is(err, sysunix.ENOTDIR) {
			return -1, fmt.Errorf("last-session directory must be a real directory, not a symlink: %w", err)
		}
		return -1, err
	}
	return fd, nil
}

// ListLastSessions returns sorted boss names that have a regular non-symlink last-session file for socket.
func ListLastSessions(socket string) ([]string, error) {
	dirfd, err := openLastSessionDirFD()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	df := os.NewFile(uintptr(dirfd), "last-session-dir")
	defer func() { _ = df.Close() }()
	entries, err := df.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	suffix := serverSuffix(socket) + ".md"
	var bosses []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, suffix) || e.Type()&os.ModeSymlink != 0 || !e.Type().IsRegular() {
			continue
		}
		boss := strings.TrimSuffix(name, suffix)
		if suffix == ".md" && strings.Contains(boss, "@") {
			continue
		}
		if validLastSessionBoss(boss) != nil {
			continue
		}
		var st sysunix.Stat_t
		if err := sysunix.Fstatat(dirfd, name, &st, sysunix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		if st.Mode&sysunix.S_IFMT != sysunix.S_IFREG || st.Nlink != 1 {
			continue
		}
		bosses = append(bosses, boss)
	}
	slices.Sort(bosses)
	return bosses, nil
}

// ReadLastSession safely reads boss's regular non-symlink last-session file for socket inside LastSessionDir.
func ReadLastSession(socket, boss string) (string, error) {
	if err := validLastSessionBoss(boss); err != nil {
		return "", err
	}
	dirfd, err := openLastSessionDirFD()
	if err != nil {
		return "", err
	}
	defer func() { _ = sysunix.Close(dirfd) }()
	file := boss + serverSuffix(socket) + ".md"
	fd, err := sysunix.Openat(dirfd, file, sysunix.O_RDONLY|sysunix.O_NOFOLLOW|sysunix.O_NONBLOCK|sysunix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, sysunix.ELOOP) {
			return "", fmt.Errorf("last-session file for %s must not be a symlink", boss)
		}
		return "", err
	}
	f := os.NewFile(uintptr(fd), file)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("last-session file for %s is not a regular file", boss)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return "", fmt.Errorf("last-session file for %s must not be hard-linked", boss)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLastSessionBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxLastSessionBytes {
		return "", fmt.Errorf("last-session file for %s exceeds %d bytes", boss, maxLastSessionBytes)
	}
	return string(data), nil
}

// serverSuffix tells the files of the tmux server at socket apart: "" for the default server, and for no server.
func serverSuffix(socket string) string {
	if socket == "" || filepath.Base(socket) == "default" {
		return ""
	}
	return "@" + config.ServerKey(socket)
}

// lastSessionBosses are the bosses with a last-session file for the tmux server at socket in dir, by their files'
// headings, the file named too where it differs; a file it can't read goes by its name, err saying why.
func lastSessionBosses(dir, socket string) (bosses []string, err error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.md"))
	if err != nil {
		return nil, err
	}
	for _, p := range paths {
		name, server := strings.TrimSuffix(filepath.Base(p), ".md"), ""
		if i := strings.Index(name, "@"); i >= 0 {
			name, server = name[:i], name[i:]
		}
		if server != serverSuffix(socket) {
			continue
		}
		data, rerr := os.ReadFile(p)
		err = errors.Join(err, rerr)
		first, _, _ := strings.Cut(string(data), "\n")
		if rest, ok := strings.CutPrefix(first, "# "); ok {
			if boss, ok := strings.CutSuffix(rest, ": last session"); ok && boss != name {
				name = boss + " (file " + filepath.Base(p) + ")"
			}
		}
		bosses = append(bosses, name)
	}
	return bosses, err
}

// serverSocket is Socket, "" without a server.
func serverSocket(c *tmux.Client) (string, error) {
	socket, err := Socket(c)
	if tmux.IsNoServer(err) {
		return "", nil
	}
	return socket, err
}

// EndBossSession writes boss's last-session file from list s's session (todo.EndSession: from, only and next as
// there), ended as how says; the manager has none.
func EndBossSession(c *tmux.Client, s todo.Store, boss, how string, from, only int64, next bool, now time.Time) (wrote bool, err error) {
	if boss == Manager {
		return false, nil
	}
	return s.EndSession(now, from, only, next, func(f todo.SessionFacts) error {
		workers, unread, err := sessionWorkers(c, boss, f)
		if err != nil {
			return err
		}
		msgs, err := sessionMessages(c, boss, f)
		if err != nil {
			return err
		}
		open, err := OpenThreads(c, boss, now)
		if err != nil {
			return err
		}
		socket, err := serverSocket(c)
		if err != nil {
			return err
		}
		path, err := LastSessionPath(socket, boss)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(LastSessionText(boss, how, f, workers, unread, msgs, open)), 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	})
}

// BossClosing writes the last-session file of boss session, made at created (unix seconds), before the kill closing
// it (sidebar.BossEnding); undo, for a kill that fails, marks its session not written again. For the manager (which
// has no last-session file), it moves any undelivered inbox notes into the name-keyed pending queue so the
// replacement manager receives them on start.
func BossClosing(c *tmux.Client, session string, created int64) (undo func() error, err error) {
	if session == Manager {
		return carryManagerClosing(c)
	}
	s, err := todo.ForPane(c, tmux.SessionTarget(session))
	if err != nil {
		return nil, err
	}
	wrote, err := EndBossSession(c, s, session, EndedClosed, created, 0, false, time.Now())
	if !wrote || err != nil {
		return nil, err
	}
	start, _, err := s.SessionStart()
	return func() error { return s.Unend(start) }, err
}

// WriteGone writes the last-session file of each boss closed on c's server without one (todo.GoneUnwritten), as the
// manager starts; it returns the bosses written.
func WriteGone(c *tmux.Client, now time.Time) ([]string, error) {
	gone, err := todo.GoneUnwritten(c)
	var wrote []string
	for _, g := range gone {
		// Only the session found gone: one its boss started since is its own
		ok, werr := EndBossSession(c, g.Store, g.Store.Boss(), EndedGoneManager, 0, g.Start, false, now)
		if ok {
			wrote = append(wrote, g.Store.Boss())
		}
		err = errors.Join(err, werr)
	}
	return wrote, err
}

// Worker is a session a boss started, as its last-session file lists it: Closed zero while still open.
type Worker struct {
	Name            string
	Started, Closed time.Time
	Note            string
}

// sessionWorkers are the sessions boss started that closed in session f (archive records) or are open now; unread
// names the archive records it couldn't read, left out.
func sessionWorkers(c *tmux.Client, boss string, f todo.SessionFacts) (ws []Worker, unread error, err error) {
	records, unread, err := sidebar.Records()
	if err != nil {
		return nil, nil, err
	}
	socket, err := serverSocket(c)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range records {
		// A record from before dev kept its server counts on any
		elsewhere := r.Socket != "" && socket != "" && r.Socket != socket
		if r.StartedBy == boss && !elsewhere && r.At.Unix() >= f.Start && r.At.Unix() <= f.End {
			ws = append(ws, Worker{Name: r.Session, Started: r.StartedAt, Closed: r.At, Note: r.Note})
		}
	}
	type session struct {
		Name      string `tmux:"session_name"`
		ID        string `tmux:"session_id"`
		Created   string `tmux:"session_created"`
		StartedBy string `tmux:"@dev_started_by"`
	}
	sessions, err := tmux.Query[session](c, "list-sessions")
	if err != nil && !tmux.IsNoServer(err) {
		return nil, nil, err
	}
	var id string
	if i := slices.IndexFunc(sessions, func(s session) bool { return s.Name == boss }); i >= 0 {
		id = sessions[i].ID
	}
	for _, s := range sessions {
		if !sidebar.Names(s.StartedBy, id, boss, true) {
			continue
		}
		created, err := strconv.ParseInt(s.Created, 10, 64)
		if err != nil {
			return nil, nil, fmt.Errorf("%s's creation time %q: %w", s.Name, s.Created, err)
		}
		ws = append(ws, Worker{Name: s.Name, Started: time.Unix(created, 0)})
	}
	// By close, the still open ones last
	slices.SortFunc(ws, func(a, b Worker) int {
		ca, cb := a.Closed, b.Closed
		if ca.IsZero() {
			ca = time.Unix(1<<40, 0)
		}
		if cb.IsZero() {
			cb = time.Unix(1<<40, 0)
		}
		return cmp.Or(ca.Compare(cb), strings.Compare(a.Name, b.Name))
	})
	return ws, unread, nil
}

// sessionMessages are the messages to or from boss in session f, oldest first.
func sessionMessages(c *tmux.Client, boss string, f todo.SessionFacts) ([]Msg, error) {
	m, err := serverMessages(c)
	if err != nil {
		return nil, err
	}
	var out []Msg
	for _, msg := range m.Messages {
		if (msg.From == boss || msg.To == boss) && msg.At >= f.Start && msg.At <= f.End {
			out = append(out, msg)
		}
	}
	return out, nil
}

// OpenThreads are the open threads session started or was sent, the most recently active first.
func OpenThreads(c *tmux.Client, session string, now time.Time) ([]Thread, error) {
	m, err := serverMessages(c)
	if err != nil {
		return nil, err
	}
	return m.openThreads(session, now), nil
}

// openThreads is OpenThreads of the messages read; m stays as it is.
func (m msgFile) openThreads(session string, now time.Time) []Thread {
	m.Messages = slices.Clone(m.Messages)
	m.prune(now)
	var out []Thread
	for _, t := range m.threads() {
		if first := t.Messages[0]; t.State == ThreadOpen && (first.From == session || first.To == session) {
			out = append(out, t)
		}
	}
	return out
}

// serverMessages is the stored messages of the tmux server c reaches; none without a server.
func serverMessages(c *tmux.Client) (msgFile, error) {
	socket, err := Socket(c)
	if err != nil {
		if tmux.IsNoServer(err) {
			return msgFile{}, nil
		}
		return msgFile{}, err
	}
	store, err := OpenMessages(socket)
	if err != nil {
		return msgFile{}, err
	}
	return store.read()
}

// Brief is t as session sees it: "m9 with boss-b, your turn: <its first message's first line>", "waits on boss-b"
// when session wrote last.
func (t Thread) Brief(session string) string { return t.brief(session, "") }

// peer is the other side of t than session.
func (t Thread) peer(session string) string {
	first := t.Messages[0]
	if first.To == session {
		return first.From
	}
	return first.To
}

// brief is Brief with mark after the other side's name.
func (t Thread) brief(session, mark string) string {
	peer := t.peer(session)
	turn := "your turn"
	if t.Last().From == session {
		turn = "waits on " + peer
	}
	line, _, _ := strings.Cut(t.Messages[0].DisplayText(), "\n")
	brief := t.ID + " with " + peer + mark + ", " + turn + ": " + short(line)
	if command := t.BotReplyCommand(); command != "" && turn == "your turn" {
		brief += " (" + command + ")"
	}
	return brief
}

// Briefs are open's Brief lines as session sees them.
func Briefs(open []Thread, session string) []string {
	out := make([]string, len(open))
	for i, t := range open {
		out[i] = t.Brief(session)
	}
	return out
}

// FreshThreads are open's threads active within staleThread of now; left is a sentence counting the others, "" for none.
func FreshThreads(open []Thread, now time.Time) (fresh []Thread, left string) {
	for _, t := range open {
		if !t.idle(now) {
			fresh = append(fresh, t)
		}
	}
	if n := len(open) - len(fresh); n > 0 {
		left = fmt.Sprintf(idleLeft, n)
	}
	return fresh, left
}

// idleLeft counts the open threads left out as idle.
const idleLeft = "%d idle over 24 h left out: dev agent messages lists them."

// idle reports t without a message for staleThread at now.
func (t Thread) idle(now time.Time) bool {
	newest := slices.MaxFunc(t.Messages, func(a, b Msg) int { return cmp.Compare(a.At, b.At) })
	return now.Sub(time.Unix(newest.At, 0)) > staleThread
}

// answerOpenThreads heads a list of open threads.
const answerOpenThreads = `Answer or close each on your turn: dev agent reply <id> "<text>" closes it (--more keeps it open); ` +
	`one waiting on the other boss: ask again or close it.`

var prRef = regexp.MustCompile(`\bPR #\d+|\b[a-z][\w.-]*#\d+`)

// LastSessionText is boss's last-session file: what its session f did, how it ended, its workers (unread: the archive
// records not read), messages and the threads it left open (FreshThreads).
func LastSessionText(boss, how string, f todo.SessionFacts, workers []Worker, unread error, msgs []Msg, open []Thread) string {
	at := func(t int64) string { return time.Unix(t, 0).Format("02.01 15:04") }
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	section := func(title string) { line("\n## %s", title) }
	none := func(n int) {
		if n == 0 {
			line("None.")
		}
	}
	line("# %s: last session", boss)
	line("")
	if strings.HasPrefix(how, "not written") {
		line("Session from %s, %s at %s; its end time isn't known. Written by dev then, over the session before; your list: dev todo.",
			at(f.Start), how, at(f.End))
	} else {
		line("Session %s → %s, %s. Written by dev at %s, over the session before; your list: dev todo.", at(f.Start), at(f.End), how, at(f.End))
	}

	section("From the boss (state note)")
	if n := f.State; n != nil {
		line("n%d, %s: %s", n.ID, at(n.Added), n.Text)
		if n.Why != "" {
			line("Why: %s", n.Why)
		}
	} else {
		line("None: the boss kept no state note (dev todo note state).")
	}

	section("Done this session")
	for _, it := range f.Ticked {
		text := fmt.Sprintf("- #%d %s (%s", it.ID, short(it.Text), at(it.Done))
		if it.DoneBy != "" {
			text += ", " + it.DoneBy
		}
		text += ")"
		if it.Answer != "" {
			text += ": answered " + short(it.Answer)
		}
		if it.Result != "" {
			text += ": " + oneLine(it.Result)
		}
		line("%s", text)
	}
	none(len(f.Ticked))

	section("Added this session, still open")
	for _, it := range f.Added {
		line("- #%d %s", it.ID, short(it.Text))
	}
	none(len(f.Added))

	section("Open asks to the user")
	for _, it := range f.Asks {
		line("- #%d %s", it.ID, short(it.Text))
	}
	none(len(f.Asks))

	section("Notes added")
	for _, n := range f.Notes {
		line("- n%d %s (%s): %s", n.ID, n.Kind, at(n.Added), short(n.Text))
	}
	none(len(f.Notes))

	section("Workers")
	if unread != nil {
		line("⚠ archive records not read, their workers left out: %s", oneLine(unread.Error()))
	}
	if len(workers) > 0 {
		line("| worker | started | closed |")
		line("|---|---|---|")
	}
	for _, w := range workers {
		started, closed := "-", "still open"
		if !w.Started.IsZero() {
			started = at(w.Started.Unix())
		}
		if !w.Closed.IsZero() {
			closed = at(w.Closed.Unix())
			if w.Note != "" {
				closed += " (" + strings.ReplaceAll(oneLine(w.Note), "|", "\\|") + ")"
			}
		}
		line("| %s | %s | %s |", w.Name, started, closed)
	}
	none(len(workers))

	section("PRs and links named")
	var prs []string
	for _, it := range slices.Concat(f.Ticked, f.Added) {
		for _, ref := range append(prRef.FindAllString(it.Result, -1), it.Link) {
			if ref != "" && !slices.Contains(prs, ref) {
				prs = append(prs, ref)
			}
		}
	}
	if len(prs) > 0 {
		line("%s", strings.Join(prs, " · "))
	}
	none(len(prs))

	section("Messages")
	for _, m := range msgs {
		who := "to " + m.To
		if m.To == boss {
			who = "from " + m.From
		}
		first, _, _ := strings.Cut(m.DisplayText(), "\n")
		line("- %s %s (%s): %s", m.ID, who, at(m.At), short(first))
	}
	none(len(msgs))

	section("Open threads")
	fresh, left := FreshThreads(open, time.Unix(f.End, 0))
	if slices.ContainsFunc(fresh, func(t Thread) bool { return t.BotReplyCommand() == "" }) {
		line(answerOpenThreads)
	}
	for _, brief := range Briefs(fresh, boss) {
		line("- %s", brief)
	}
	if left != "" {
		line("%s", left)
	}
	none(len(open))

	section("Left from the session before, still open")
	for _, it := range f.Left {
		line("- #%d %s", it.ID, short(it.Text))
	}
	none(len(f.Left))
	return b.String()
}

// shortMax is the most runes of an item's or note's text a last-session file keeps: the list holds the rest.
const shortMax = 100

func short(s string) string {
	s = oneLine(s)
	if utf8.RuneCountInString(s) <= shortMax {
		return s
	}
	return string([]rune(s)[:shortMax-1]) + "…"
}

// oneLine is s with its line breaks as spaces, so it stays on its line of the file.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

const (
	// staleThread is how long an open thread goes without a message before it counts as idle.
	staleThread = 24 * time.Hour
	// idleNamed is how many idle threads on the manager's turn its start still names.
	idleNamed = 3
	// recentClosed is how far back the manager's start names the bosses it closed.
	recentClosed = 24 * time.Hour
	// recentFYIs is how far back the manager's start shows the fyi messages sent it, the newest fyiMax.
	recentFYIs = 12 * time.Hour
	fyiMax     = 10
)

// runningSessions are the names of the sessions open on c's server.
func runningSessions(c *tmux.Client) (map[string]bool, error) {
	sessions, err := tmux.Query[struct {
		Name string `tmux:"session_name"`
	}](c, "list-sessions")
	if err != nil && !tmux.IsNoServer(err) {
		return nil, err
	}
	running := map[string]bool{}
	for _, s := range sessions {
		running[s.Name] = true
	}
	return running, nil
}

// closedBosses are the bosses the manager closed (dev agent close) on the tmux server at socket in the last
// recentClosed, not in running (nil: unknown) nor started since, newest first: "boss-a (03.12 22:06)"; unread names the
// archive records of that time it couldn't read, left out. A boss whose start it can't tell is kept, with err.
func closedBosses(socket string, running map[string]bool, now time.Time) (out []string, unread, err error) {
	records, bad, err := sidebar.Records()
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(records, func(a, b sidebar.Ended) int { return b.At.Compare(a.At) })
	// Each boss once, by its latest close: one someone else closed since isn't the manager's
	seen := map[string]bool{}
	for _, r := range records {
		if r.Socket != socket || seen[r.Session] {
			continue
		}
		seen[r.Session] = true
		if running[r.Session] || r.ClosedBy != Manager || now.Sub(r.At) > recentClosed {
			continue
		}
		// One started again since may be gone without a close, as a crash leaves it
		started, serr := sidebar.BossStart(socket, r.Session)
		err = errors.Join(err, serr)
		if started.After(r.At) {
			continue
		}
		out = append(out, r.Session+" ("+r.At.Format("02.01 15:04")+")")
	}
	return out, recentBad(bad, now), err
}

// recentBad is bad (sidebar.Records) without the records written over recentClosed before now: too old to name a boss.
func recentBad(bad error, now time.Time) error {
	all, ok := bad.(interface{ Unwrap() []error })
	if !ok {
		return bad
	}
	return errors.Join(slices.DeleteFunc(slices.Clone(all.Unwrap()), func(err error) bool {
		var r *sidebar.BadRecord
		return errors.As(err, &r) && !r.At.IsZero() && now.Sub(r.At) > recentClosed
	})...)
}

// recentFYI are the fyi messages of m sent the manager in the last recentFYIs, newest first, at most fyiMax, then a
// pointer to dev agent messages for the rest: "m9 from boss-a (03.12 22:03): <its text, shortened>".
func recentFYI(m msgFile, now time.Time) []string {
	fyis := slices.DeleteFunc(slices.Clone(m.Messages), func(msg Msg) bool {
		return !msg.FYI || msg.To != Manager || now.Sub(time.Unix(msg.At, 0)) > recentFYIs
	})
	// By time: a send stamps it before taking the store's lock, so the stored order may differ
	slices.SortStableFunc(fyis, func(a, b Msg) int { return cmp.Compare(a.At, b.At) })
	var out []string
	for _, msg := range slices.Backward(fyis) {
		if len(out) == fyiMax {
			out = append(out, "older ones: dev agent messages")
			break
		}
		out = append(out, fmt.Sprintf("%s from %s (%s): %s", msg.ID, msg.From, time.Unix(msg.At, 0).Format("02.01 15:04"), short(msg.Text)))
	}
	return out
}
