package inbox

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestLastSessionText(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("02.01.2006 15:04", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	f := todo.SessionFacts{
		Start: at("26.11.2026 09:23").Unix(), End: at("26.11.2026 20:38").Unix(),
		Ticked: []todo.Item{
			{ID: 345, Text: "Build fixes Q2-Q6?", Done: at("26.11.2026 17:03").Unix(), DoneBy: "you", Answer: "All"},
			{ID: 352, Text: "Q4 time stamps, then release v0.98.0", Done: at("26.11.2026 18:32").Unix(), DoneBy: "boss-dev",
				Result: "PR #335 merged; pin terminal#158"},
		},
		Added: []todo.Item{{ID: 357, Text: "Manager: closing a boss needs no advisor call"}},
		Notes: []todo.Note{{ID: 104, Kind: todo.NoteDecided, Text: "one release v0.98.0", Added: at("26.11.2026 17:08").Unix()}},
		State: &todo.Note{ID: 105, Kind: todo.NoteState, Text: "v0.98.0 live; next: restart #356", Why: "release done", Added: at("26.11.2026 18:32").Unix()},
		Left:  []todo.Item{{ID: 314, Text: "Finding: the board asks to pair"}},
	}
	workers := []Worker{
		{Name: "dev-fix-q4", Started: at("26.11.2026 17:07"), Closed: at("26.11.2026 18:32")},
		{Name: "dev-other", Started: at("26.11.2026 18:00")},
	}
	msgs := []Msg{{ID: "m845", From: "boss-dev", To: "manager", Text: "Analysis done\nmore", At: at("26.11.2026 17:08").Unix()}}
	open := []Thread{{ID: "m840", State: ThreadOpen, Messages: []Msg{{ID: "m840", From: "manager", To: "boss-dev", Text: "Release when?\nmore",
		At: at("26.11.2026 10:00").Unix()}}},
		{ID: "m700", State: ThreadOpen, Messages: []Msg{{ID: "m700", From: "manager", To: "boss-dev", Text: "Long idle", At: at("25.11.2026 20:37").Unix()}}}}
	want := `# boss-dev: last session

Session 26.11 09:23 → 26.11 20:38, closed. Written by dev at 26.11 20:38, over the session before; your list: dev todo.

## From the boss (state note)
n105, 26.11 18:32: v0.98.0 live; next: restart #356
Why: release done

## Done this session
- #345 Build fixes Q2-Q6? (26.11 17:03, you): answered All
- #352 Q4 time stamps, then release v0.98.0 (26.11 18:32, boss-dev): PR #335 merged; pin terminal#158

## Added this session, still open
- #357 Manager: closing a boss needs no advisor call

## Open asks to the user
None.

## Notes added
- n104 decided (26.11 17:08): one release v0.98.0

## Workers
| worker | started | closed |
|---|---|---|
| dev-fix-q4 | 26.11 17:07 | 26.11 18:32 |
| dev-other | 26.11 18:00 | still open |

## PRs and links named
PR #335 · terminal#158

## Messages
- m845 to manager (26.11 17:08): Analysis done

## Open threads
Answer or close each on your turn: dev agent reply <id> "<text>" closes it (--more keeps it open); one waiting on the other boss: ask again or close it.
- m840 with manager, your turn: Release when?
1 open question(s) quiet over 24 h left out: dev agent messages lists them.

## Left from the session before, still open
- #314 Finding: the board asks to pair
`
	if got := LastSessionText("boss-dev", EndedClosed, f, workers, nil, msgs, open); got != want {
		t.Errorf("text =\n%s\nwant\n%s", got, want)
	}
}

// startContext is a SessionStart hook output's added context.
func startContext(t *testing.T, out string) string {
	t.Helper()
	var got struct {
		Out struct {
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if out != "" {
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("out %q: %v", out, err)
		}
	}
	return got.Out.Context
}

// A boss's start writes the file of a session gone without one, a /clear overwrites it with the next, and the
// start's context names it.
func TestOpenBotLastSessionShowsProposalAndReply(t *testing.T) {
	msg := Msg{ID: "m1", Thread: "m1", From: OpenBotPeer, To: "boss-a", At: 100, Text: "Proposed work for approval", UserQuote: "Draft the note.\nUse the new figures."}
	open := []Thread{{ID: msg.Thread, State: ThreadOpen, Messages: []Msg{msg}}}
	got := LastSessionText("boss-a", "closed", todo.SessionFacts{End: 101}, nil, nil, []Msg{msg}, open)
	if strings.Count(got, `"Draft the note.\nUse the new figures."`) != 2 ||
		!strings.Contains(got, `dev agent reply m1 "<text>" --json --request-id <id>`) || strings.Contains(got, answerOpenThreads) {
		t.Fatalf("OpenBot last session:\n%s", got)
	}
}

func TestBossStartLastSession(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, "boss-x", "1")
	s, err := todo.ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	path, err := LastSessionPath("", "boss-x")
	if err != nil {
		t.Fatal(err)
	}
	start := func(source string) string {
		out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"`+source+`"}`), noHint)
		if err != nil {
			t.Fatal(err)
		}
		return startContext(t, out)
	}
	if ctx := start("startup"); strings.Contains(ctx, "last session") {
		t.Errorf("first start names a file: %q", ctx)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("first start wrote %s: %v", path, err)
	}
	if _, err := s.Add(todo.Item{Text: "first session's", On: "boss"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Gone without a close: the next start writes it
	// Session starts are in seconds: the next one in a later second
	time.Sleep(1100 * time.Millisecond)
	ctx := start("startup")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, EndedGoneStart) || !strings.Contains(text, "first session's") {
		t.Errorf("file =\n%s", text)
	}
	if !strings.Contains(ctx, "Your last session's file: "+path) {
		t.Errorf("context = %q, want the file named", ctx)
	}
	if ctx := start("resume"); strings.Contains(ctx, "last session") {
		t.Errorf("a resume names the file: %q", ctx)
	}
	if _, err := s.Add(todo.Item{Text: "second session's", On: "boss"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	start("clear")
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Count(text, "# boss-x: last session") != 1 || !strings.Contains(text, EndedCleared) ||
		!strings.Contains(text, "second session's") || !strings.Contains(text, "Left from the session before, still open\n- #1 first session's") {
		t.Errorf("after /clear, file =\n%s\nwant it overwritten, #1 left from before", text)
	}
}

// The manager's start writes the files of bosses gone without one and names the files there are, and its open threads;
// no file for itself.
func TestManagerStartLastSession(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := t.TempDir()
	boss := namedTmux(t, "boss-gone", "1")
	t.Setenv("XDG_STATE_HOME", state)
	s, err := todo.ForPane(boss, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EndSession(time.Now().Add(-time.Hour), 0, 0, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "left half-way", On: "boss"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// A live boss's unwritten session is its own
	live := namedTmux(t, "boss-live", "1")
	t.Setenv("XDG_STATE_HOME", state)
	ls, err := todo.ForPane(live, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ls.EndSession(time.Now().Add(-time.Hour), 0, 0, true, nil); err != nil {
		t.Fatal(err)
	}
	// Only the manager's and boss-live's sessions are open now
	inner := namedTmux(t, Manager, "1")
	t.Setenv("XDG_STATE_HOME", state)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-sessions" {
			// The manager's name, then empty fields
			row := make([]string, strings.Count(args[len(args)-1], tmux.Sep))
			row[0] = Manager
			rows := tmux.FormatRow(row...)
			row[0] = "boss-live"
			return rows + tmux.FormatRow(row...), nil
		}
		return inner.Run(args...)
	})
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Post("boss-live", Manager, "Need a pick", false, time.Now()); err != nil {
		t.Fatal(err)
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"startup"}`), noHint)
	if err != nil {
		t.Fatal(err)
	}
	path, err := LastSessionPath("", "boss-gone")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, EndedGoneManager) || !strings.Contains(text, "left half-way") {
		t.Errorf("file =\n%s", text)
	}
	dir, _ := LastSessionDir()
	if ctx := startContext(t, out); !strings.Contains(ctx, "Bosses' last-session files in "+dir+" (boss-gone)") {
		t.Errorf("context = %q, want the files named", ctx)
	} else if !strings.Contains(ctx, "Your open threads: m1 with boss-live, your turn: Need a pick. Answer or close each") {
		t.Errorf("context = %q, want its open thread", ctx)
	}
	if _, err := os.Stat(strings.Replace(path, "boss-gone", Manager, 1)); !os.IsNotExist(err) {
		t.Errorf("the manager got a file: %v", err)
	}
	if _, un, err := s.SessionStart(); err != nil || un {
		t.Errorf("unwritten = %v, %v after the sweep", un, err)
	}
	if _, un, err := ls.SessionStart(); err != nil || !un {
		t.Errorf("boss-live unwritten = %v, %v: want its live session left to it", un, err)
	}
	if _, err := os.Stat(strings.Replace(path, "boss-gone", "boss-live", 1)); !os.IsNotExist(err) {
		t.Errorf("a live boss got a file: %v", err)
	}
}

// A boss's close writes its file as closed, with no mark before from its session's creation; undo, for a kill that
// failed, leaves its session to its later close.
func TestBossClosing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, "boss-x", "1")
	s, err := todo.ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().Add(-time.Hour).Unix()
	if _, err := s.Add(todo.Item{Text: "made before the upgrade", On: "boss"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	post(t, c, "manager", "boss-x", "Which release?")
	undo, err := BossClosing(c, "boss-x", created)
	if err != nil || undo == nil {
		t.Fatalf("BossClosing: undo %t, %v", undo != nil, err)
	}
	path, _ := LastSessionPath("", "boss-x")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, ", closed.") || !strings.Contains(text, "- #1 made before the upgrade") ||
		!strings.Contains(text, "## Open threads\nAnswer or close each") || !strings.Contains(text, "- m1 with manager, your turn: Which release?") {
		t.Errorf("file =\n%s", text)
	}
	if again, err := BossClosing(c, "boss-x", created); err != nil || again != nil {
		t.Errorf("a second close: undo %t, %v: want nothing written", again != nil, err)
	}
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	if _, un, err := s.SessionStart(); err != nil || !un {
		t.Errorf("after undo unwritten = %v, %v", un, err)
	}
}

// A boss's file lists the workers it started that closed in its session and those still open, last; and the
// messages to or from it in its session.
func TestSessionWorkersAndMessages(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	start := time.Unix(1700000000, 0)
	f := todo.SessionFacts{Start: start.Unix(), End: start.Add(time.Hour).Unix()}
	for name, e := range map[string]sidebar.Ended{
		"w-in":      {Session: "w-in", StartedBy: "boss-x", StartedAt: start.Add(time.Minute), At: start.Add(2 * time.Minute)},
		"w-other":   {Session: "w-other", StartedBy: "boss-y", At: start.Add(2 * time.Minute)},
		"w-earlier": {Session: "w-earlier", StartedBy: "boss-x", At: start.Add(-time.Minute)},
		// A same-named boss's on another server
		"w-elsewhere": {Session: "w-elsewhere", StartedBy: "boss-x", At: start.Add(2 * time.Minute), Socket: "/tmp/tmux-1/other"},
	} {
		dir := filepath.Join(state, "dev", "archive", name)
		data, _ := json.Marshal(e)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "session.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			// session_name, session_id, session_created, @dev_started_by
			return tmux.FormatRow("boss-x", "$1", "1700000000", "") + tmux.FormatRow("w-open", "$2", "1700000600", "boss-x") +
				tmux.FormatRow("w-else", "$3", "1700000600", "boss-y"), nil
		case "display-message":
			return "/tmp/tmux-1/default\n", nil
		}
		return "", nil
	})
	// One record unreadable: named, the others still read
	bad := filepath.Join(state, "dev", "archive", "w-bad")
	if err := os.MkdirAll(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "session.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, unread, err := sessionWorkers(c, "boss-x", f)
	if err != nil {
		t.Fatal(err)
	}
	if unread == nil || !strings.Contains(unread.Error(), "w-bad") {
		t.Errorf("unread = %v, want w-bad named", unread)
	}
	if text := LastSessionText("boss-x", EndedClosed, f, ws, unread, nil, nil); !strings.Contains(text, "⚠ archive records not read") {
		t.Errorf("text without the unread line:\n%s", text)
	}
	var names []string
	for _, w := range ws {
		names = append(names, w.Name)
	}
	if strings.Join(names, " ") != "w-in w-open" || !ws[1].Closed.IsZero() {
		t.Errorf("workers = %+v, want w-in then w-open still open", ws)
	}
	store, err := OpenMessages("/tmp/tmux-1/default")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		from, to string
		at       time.Time
	}{{"manager", "boss-x", start.Add(time.Minute)}, {"boss-y", "manager", start.Add(time.Minute)}, {"boss-x", "manager", start.Add(-time.Minute)}} {
		if _, err := store.Post(m.from, m.to, "hi "+m.from, false, m.at); err != nil {
			t.Fatal(err)
		}
	}
	msgs, err := sessionMessages(c, "boss-x", f)
	if err != nil || len(msgs) != 1 || msgs[0].From != "manager" {
		t.Errorf("messages = %+v, %v: want only the manager's in the session", msgs, err)
	}
}

// The open threads are those a session is in, from before its session too, none closed, fyi or of other sessions;
// the manager's own only.
func TestOpenThreads(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) { return "/tmp/tmux-1/default\n", nil })
	store, err := OpenMessages("/tmp/tmux-1/default")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	post := func(from, to, text string, fyi bool, at time.Time) {
		t.Helper()
		if _, err := store.Post(from, to, text, fyi, at); err != nil {
			t.Fatal(err)
		}
	}
	post("manager", "boss-x", "Old question\nstill open?", false, now.Add(-48*time.Hour)) // m1: open, a question from an earlier session
	post("boss-x", "boss-y", "Closed one", false, now)                                    // m2: closed by m3
	if _, err := store.Reply("boss-y", "m2", "Done", true, now, nil); err != nil {
		t.Fatal(err)
	}
	post("boss-x", "manager", "fyi only", true, now)        // m4: fyi
	post("boss-y", "manager", "Other's thread", false, now) // m5: not boss-x's
	post("boss-x", "boss-y", "Still asking", false, now)    // m6: open
	if _, err := store.Reply("boss-y", "m6", "Partial", false, now, nil); err != nil {
		t.Fatal(err)
	}
	post("boss-x", "boss-z", "Full one", false, now) // m8: full after 5 replies
	for i := 9; i <= 13; i++ {
		from := "boss-z"
		if i%2 == 0 {
			from = "boss-x"
		}
		if _, err := store.Reply(from, "m"+strconv.Itoa(i-1), "more", false, now, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Posted last: any later write would drop it from the store before OpenThreads does
	post("boss-x", "boss-y", "Eight days old", false, now.Add(-8*24*time.Hour))
	brief := func(session string) string {
		t.Helper()
		ts, err := OpenThreads(c, session, now)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, th := range ts {
			out = append(out, th.Brief(session))
		}
		return strings.Join(out, "; ")
	}
	if got, want := brief("boss-x"), "m6 with boss-y, your turn: Still asking; m1 with manager, your turn: Old question"; got != want {
		t.Errorf("boss-x open threads = %q, want %q", got, want)
	}
	if got, want := brief(Manager), "m5 with boss-y, your turn: Other's thread; m1 with boss-x, waits on boss-x: Old question"; got != want {
		t.Errorf("manager open threads = %q, want %q", got, want)
	}
}

// post stores a message from from to to on the tmux server c reaches.
func post(t *testing.T, c *tmux.Client, from, to, text string) {
	t.Helper()
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Post(from, to, text, false, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// The manager's start line names its open threads with no last-session file, and is empty with neither.
func TestManagerLastLineThreads(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, Manager, "1")
	if line, err := managerLastLine(c, time.Now()); err != nil || line != "" {
		t.Errorf("nothing open: %q, %v; want none", line, err)
	}
	post(t, c, "boss-a", Manager, "Need a pick")
	line, err := managerLastLine(c, time.Now())
	if want := "Your open threads: m1 with boss-a (closed), your turn: Need a pick. " + answerOpenThreads +
		" Yours carry --kind; one with a closed boss waits for its next start."; err != nil || line != want {
		t.Errorf("line = %q, %v; want %q", line, err, want)
	}
}

// The manager's start line names the bosses it closed in the last 24 h and not running again (no worker, no boss
// closed by another, nor since), the fyi sent it in the last 12 h, newest first, at most fyiMax, and leaves out open
// threads idle past 24 h by their last message, counting them.
func TestManagerLastLineHandoff(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	inner := namedTmux(t, Manager, "1")
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-sessions" {
			row := make([]string, strings.Count(args[len(args)-1], tmux.Sep))
			row[0] = "boss-again"
			return tmux.FormatRow(row...), nil
		}
		return inner.Run(args...)
	})
	now := time.Now()
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []sidebar.Ended{
		{Session: "boss-dev", ClosedBy: Manager, At: now.Add(-11 * time.Hour)},
		{Session: "boss-dev", ClosedBy: Manager, At: now.Add(-2 * time.Hour)},
		{Session: "boss-old", ClosedBy: Manager, At: now.Add(-25 * time.Hour)},
		{Session: "boss-again", ClosedBy: Manager, At: now.Add(-time.Hour)},
		{Session: "boss-other", ClosedBy: "boss-x", At: now.Add(-time.Hour)},
		{Session: "boss-handed", ClosedBy: Manager, At: now.Add(-10 * time.Hour)},
		{Session: "boss-handed", ClosedBy: "boss-x", At: now.Add(-time.Hour)},
		{Session: "boss-elsewhere", ClosedBy: Manager, At: now.Add(-time.Hour), Socket: "/tmp/tmux-1/private"},
		{Session: "worker", StartedBy: Manager, At: now.Add(-time.Hour)},
	} {
		dir, err := config.NewDir(filepath.Join(state, "archive"), r.Session)
		if err != nil {
			t.Fatal(err)
		}
		if r.Socket == "" {
			r.Socket = socket
		}
		data, _ := json.Marshal(r)
		if err := os.WriteFile(filepath.Join(dir, "session.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	send := func(from, to, text string, fyi bool, ago time.Duration) {
		t.Helper()
		if _, err := store.Post(from, to, text, fyi, now.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	send("boss-dev", Manager, "Old news", true, 13*time.Hour)
	send("boss-dev", Manager, "Stale ask?", false, 25*time.Hour)
	send("boss-dev", Manager, "v0.116.0 live\nmore", true, 11*time.Hour)
	send("boss-a", "boss-b", "Not yours", true, time.Hour)
	send("boss-a", Manager, "Fresh ask", false, 23*time.Hour)
	send(Manager, "boss-c", "Old start", false, 20*time.Hour)
	if _, err := store.Reply("boss-c", "m6", "Fresh reply", false, now.Add(-time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	send("boss-again", Manager, "Still here", false, time.Minute)
	line, err := managerLastLine(c, now)
	if err != nil {
		t.Fatal(err)
	}
	at := func(ago time.Duration) string { return now.Add(-ago).Format("02.01 15:04") }
	want := "Bosses you closed in the last 24 h, not running now: boss-dev (" + at(2*time.Hour) +
		"): start one again before handing it work.\n" +
		"Fyi sent you in the last 12 h, newest first (sent to an earlier session, maybe not to this one):\n- m3 from boss-dev (" +
		at(11*time.Hour) + "): v0.116.0 live more\n" +
		"Your open threads: m8 with boss-again, your turn: Still here; m6 with boss-c (closed), your turn: Old start; " +
		"m5 with boss-a (closed), your turn: Fresh ask. Open questions quiet over 24 h, on your turn: m2 with boss-dev (closed), your turn: Stale ask?. " +
		answerOpenThreads + " Yours carry --kind; one with a closed boss waits for its next start."
	if line != want {
		t.Errorf("line =\n%s\nwant\n%s", line, want)
	}

	for i := range fyiMax + 1 {
		send("boss-dev", Manager, "fyi "+strconv.Itoa(i)+"; same entry", true, time.Minute)
	}
	// Stored last but sent before them: past the cap
	send("boss-dev", Manager, "fyi late", true, 2*time.Minute)
	line, err = managerLastLine(c, now)
	if err != nil {
		t.Fatal(err)
	}
	var fyis []string
	for _, l := range strings.Split(line, "\n") {
		if entry, ok := strings.CutPrefix(l, "- "); ok {
			_, text, _ := strings.Cut(entry, "): ")
			fyis = append(fyis, cmp.Or(text, entry))
		}
	}
	var wantFYIs []string
	for i := fyiMax; i > 0; i-- {
		wantFYIs = append(wantFYIs, "fyi "+strconv.Itoa(i)+"; same entry")
	}
	if wantFYIs = append(wantFYIs, "older ones: dev agent messages"); !slices.Equal(fyis, wantFYIs) {
		t.Errorf("fyi entries = %q, want the newest %d and a pointer to the rest", fyis, fyiMax)
	}
}

// An idle thread waiting on the manager is still named on its start line.
func TestManagerLastLineStaleOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, Manager, "1")
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Post("boss-a", Manager, "Old?", false, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	line, err := managerLastLine(c, time.Now())
	if want := "Open questions quiet over 24 h, on your turn: m1 with boss-a (closed), your turn: Old?. " + answerOpenThreads +
		" Yours carry --kind; one with a closed boss waits for its next start."; err != nil || line != want {
		t.Errorf("line = %q, %v; want %q", line, err, want)
	}
}

// An unreadable archive record gives the manager's start a warning counting them and the hook an error.
func TestManagerLastLineUnread(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, Manager, "1")
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := config.NewDir(filepath.Join(state, "archive"), "boss-bad")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	line, err := managerLastLine(c, time.Now())
	if err == nil || !strings.HasPrefix(line, "⚠ 1 archive record not read, so a boss you closed may be left out here (first: "+dir) {
		t.Errorf("line = %q, %v; want the warning and an error", line, err)
	}
}

// With every open thread an open question quiet past 24 h, the last-session file only counts them.
func TestLastSessionTextStaleThreads(t *testing.T) {
	open := []Thread{{ID: "m1", State: ThreadOpen, Messages: []Msg{{ID: "m1", From: Manager, To: "boss-x", Text: "Old", At: 1000}}}}
	text := LastSessionText("boss-x", EndedClosed, todo.SessionFacts{Start: 1000, End: 1000 + 25*3600}, nil, nil, nil, open)
	if want := "## Open threads\n1 open question(s) quiet over 24 h left out: dev agent messages lists them.\n\n## Left"; !strings.Contains(text, want) {
		t.Errorf("text =\n%s\nwant %q", text, want)
	}
}

// archiveFile writes an archive record's file for session, as data, returning its path.
func archiveFile(t *testing.T, session string, data []byte) string {
	t.Helper()
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := config.NewDir(filepath.Join(state, "archive"), session)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "session.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Same-named bosses on two servers have a file each, the default server's keeping its path; each server lists its own,
// by the files' headings.
func TestLastSessionPerServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := LastSessionDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	def, other := "/private/tmp/tmux-1/default", "/private/tmp/tmux-1/work"
	for socket, bosses := range map[string][]string{def: {"boss-x", "a/b"}, other: {"boss-x", "boss-y"}} {
		for _, boss := range bosses {
			path, err := LastSessionPath(socket, boss)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(LastSessionText(boss, EndedClosed, todo.SessionFacts{}, nil, nil, nil, nil)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if path, _ := LastSessionPath(def, "boss-x"); path != filepath.Join(dir, "boss-x.md") {
		t.Errorf("default server's file = %s", path)
	}
	for socket, want := range map[string]string{def: "a/b (file a_b.md) boss-x", other: "boss-x boss-y"} {
		got, err := lastSessionBosses(dir, socket)
		slices.Sort(got)
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("bosses on %s = %q, %v; want %q", socket, got, err, want)
		}
	}
}

// A close record from before the boss's latest start says nothing; a 24 h old one and a 12 h old fyi still count, a
// thread 24 h idle is still active, a second later none is; of the idle ones on the manager's turn three are named.
func TestManagerLastLineLimits(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, Manager, "1")
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	for name, ago := range map[string]time.Duration{"boss-edge": recentClosed, "boss-past": recentClosed + time.Second, "boss-crashed": time.Hour} {
		data, _ := json.Marshal(sidebar.Ended{Session: name, ClosedBy: Manager, At: now.Add(-ago), Socket: socket})
		archiveFile(t, name, data)
	}
	if err := sidebar.MarkBossStart(c, "boss-crashed"); err != nil {
		t.Fatal(err)
	}
	store, err := OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	send := func(from, to, text string, fyi bool, ago time.Duration) {
		t.Helper()
		if _, err := store.Post(from, to, text, fyi, now.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range idleNamed + 1 {
		send("boss-a", Manager, "idle "+strconv.Itoa(i)+"?", false, idleThreads+time.Duration(10-i)*time.Hour)
	}
	send(Manager, "boss-a", "idle on theirs?", false, idleThreads+time.Second)
	send("boss-a", Manager, "just active", false, idleThreads)
	send("boss-a", Manager, "fyi past", true, recentFYIs+time.Second)
	send("boss-a", Manager, "fyi edge", true, recentFYIs)
	line, err := managerLastLine(c, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"not running now: boss-edge (", "): fyi edge\n", "Your open threads: m6 with boss-a (closed), your turn: just active. Open questions quiet",
		"your turn: idle 3?; ", "your turn: idle 1?. ", "2 open question(s) quiet over 24 h left out",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %q:\n%s", want, line)
		}
	}
	for _, not := range []string{"boss-past", "boss-crashed", "fyi past", "idle 0", "idle on theirs"} {
		if strings.Contains(line, not) {
			t.Errorf("line has %q:\n%s", not, line)
		}
	}
}

// A session list that fails keeps the closed bosses read, marks no peer closed, and an unreadable message store gives
// one line.
func TestManagerLastLineFailures(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		inner := namedTmux(t, Manager, "1")
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "list-sessions" {
				return "", errors.New("list boom")
			}
			return inner.Run(args...)
		})
		socket, err := Socket(c)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(sidebar.Ended{Session: "boss-dev", ClosedBy: Manager, At: time.Now().Add(-time.Hour), Socket: socket})
		archiveFile(t, "boss-dev", data)
		post(t, c, "boss-a", Manager, "Need a pick")
		if broken {
			store, err := OpenMessages(socket)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store.path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		line, err := managerLastLine(c, time.Now())
		if err == nil || !strings.Contains(line, "list boom): boss-dev (") {
			t.Errorf("line = %q, %v; want the closed boss named", line, err)
		}
		if got, want := strings.Count(line, "dev couldn't read your messages"), map[bool]int{true: 1}[broken]; got != want {
			t.Errorf("broken %v: %d message warnings, want %d:\n%s", broken, got, want, line)
		}
		if !broken && !strings.Contains(line, "m1 with boss-a, your turn") {
			t.Errorf("line = %q, want the thread unmarked", line)
		}
	}
}

// An unreadable record too old to name a boss is passed over, a newer one still warned of.
func TestManagerLastLineOldUnread(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := namedTmux(t, Manager, "1")
	old := archiveFile(t, "boss-old", []byte("{"))
	then := time.Now().Add(-recentClosed - time.Hour)
	if err := os.Chtimes(old, then, then); err != nil {
		t.Fatal(err)
	}
	if line, err := managerLastLine(c, time.Now()); err != nil || line != "" {
		t.Errorf("only an old one: %q, %v; want none", line, err)
	}
	fresh := archiveFile(t, "boss-new", []byte("{"))
	line, err := managerLastLine(c, time.Now())
	if err == nil || strings.Contains(err.Error(), old) || !strings.HasPrefix(line, "⚠ 1 archive record not read") || !strings.Contains(line, fresh) {
		t.Errorf("line = %q, %v; want only the new one", line, err)
	}
}

// A boss whose last start can't be read stays named, with the error.
func TestClosedBossesStartUnread(t *testing.T) {
	c := namedTmux(t, Manager, "1")
	socket, err := Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	data, _ := json.Marshal(sidebar.Ended{Session: "boss-dev", ClosedBy: Manager, At: now.Add(-time.Hour), Socket: socket})
	archiveFile(t, "boss-dev", data)
	if err := sidebar.MarkBossStart(c, "boss-dev"); err != nil {
		t.Fatal(err)
	}
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	marks, err := filepath.Glob(filepath.Join(state, "boss-starts", "*"))
	if err != nil || len(marks) != 1 {
		t.Fatalf("start marks = %v, %v", marks, err)
	}
	if err := os.WriteFile(marks[0], []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	closed, _, err := closedBosses(socket, map[string]bool{}, now)
	if err == nil || len(closed) != 1 {
		t.Errorf("closed = %q, %v; want boss-dev and the error", closed, err)
	}
}

func TestListAndReadLastSessionGuards(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, err := LastSessionDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := "/private/tmp/tmux-1/s1"
	pOK, err := LastSessionPath(sock, "boss-app")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pOK, []byte("# boss-app: last session\nOK-DATA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another server's file must not show up for sock.
	pOther, _ := LastSessionPath("/private/tmp/tmux-1/s2", "boss-other")
	if err := os.WriteFile(pOther, []byte("OTHER"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink file and hard-linked file must be skipped on list and refused on read.
	outside := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(outside, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	pSym, _ := LastSessionPath(sock, "boss-sym")
	if err := os.Symlink(outside, pSym); err != nil {
		t.Fatal(err)
	}
	pHard, _ := LastSessionPath(sock, "boss-hard")
	if err := os.Link(outside, pHard); err != nil {
		t.Fatal(err)
	}

	// Intra-directory symlink pointing to another server's file must also be refused.
	pIntraSym, _ := LastSessionPath(sock, "boss-intrasym")
	if err := os.Symlink(filepath.Base(pOther), pIntraSym); err != nil {
		t.Fatal(err)
	}
	// File exceeding 256 KiB cap must be refused on read.
	pBig, _ := LastSessionPath(sock, "boss-big")
	if err := os.WriteFile(pBig, make([]byte, maxLastSessionBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	// Subdirectory named like a last-session file (non-regular) must be refused on read.
	pSubDir, _ := LastSessionPath(sock, "boss-dir")
	if err := os.Mkdir(pSubDir, 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := ListLastSessions(sock)
	if err != nil || !slices.Equal(got, []string{"boss-app", "boss-big"}) {
		t.Fatalf("ListLastSessions = %v, %v; want [boss-app boss-big]", got, err)
	}
	text, err := ReadLastSession(sock, "boss-app")
	if err != nil || !strings.Contains(text, "OK-DATA") {
		t.Fatalf("ReadLastSession(boss-app) = %q, %v", text, err)
	}
	badCases := []struct {
		boss string
		want string
	}{
		{"", "invalid boss name"},
		{"manager", "invalid boss name"},
		{"app", "invalid boss name"},
		{"boss-", "invalid boss name"},
		{"../CLAUDE", "invalid boss name"},
		{"boss-..", "invalid boss name"},
		{"boss-a/b", "invalid boss name"},
		{"boss-a\\b", "invalid boss name"},
		{"boss-a\nb", "invalid boss name"},
		{"boss-a@x", "invalid boss name"},
		{"boss-a b", "invalid boss name"},
		{"boss-sym", "symlink"},
		{"boss-intrasym", "symlink"},
		{"boss-hard", "hard-linked"},
		{"boss-big", "exceeds"},
		{"boss-dir", "not a regular file"},
	}
	for _, tc := range badCases {
		if gotText, err := ReadLastSession(sock, tc.boss); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ReadLastSession(%q) = (%q, %v), want error containing %q", tc.boss, gotText, err, tc.want)
		}
	}

	// Symlinked bosses/ directory must be refused by both ListLastSessions and ReadLastSession.
	symCfg := t.TempDir()
	realBosses := filepath.Join(t.TempDir(), "real-bosses")
	if err := os.MkdirAll(realBosses, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(symCfg, "dev", "manager"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBosses, filepath.Join(symCfg, "dev", "manager", "bosses")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", symCfg)
	if _, err := ListLastSessions(sock); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("ListLastSessions with symlinked bosses dir = %v, want symlink error", err)
	}
	if _, err := ReadLastSession(sock, "boss-app"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("ReadLastSession with symlinked bosses dir = %v, want symlink error", err)
	}
}
