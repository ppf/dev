package resurrect

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/ptywrap"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// fakeServer answers tmux commands from replies, keyed by the space-joined argv without a Query's
// trailing -F format; an error value fails the command. Warnings always succeed; anything else
// unknown fails, so a missed step shows up in the call log.
type fakeServer struct {
	replies map[string]any // string output or error
	calls   []string
}

func (f *fakeServer) client() *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		if n := len(args); n >= 2 && args[n-2] == "-F" && strings.Contains(args[n-1], tmux.Sep) {
			args = args[:n-2]
		}
		key := strings.Join(args, " ")
		f.calls = append(f.calls, key)
		switch reply := f.replies[key].(type) {
		case string:
			return reply, nil
		case error:
			return "", reply
		}
		if args[0] == "display-message" && len(args) == 2 || args[0] == "set-option" && args[1] == "-ga" {
			return "", nil
		}
		return "", errors.New("unexpected command")
	})
}

// warned is the call log of warn(msg).
func warned(msg string) []string {
	return []string{"display-message ⚠ dev resurrect: " + msg, "set-option -ga @dev_resurrect_warnings " + msg + "; "}
}

func stubHelper(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	helper = fn
	t.Cleanup(func() { helper = runHelper })
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSave(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	// boss-p's workers: w-name names it, w-old holds its id as older versions wrote, w-out a coordinator outside
	// tmux started for it; w-gone's starter is gone
	// Started with a model or effort: the worker w-name with both, boss-p's coordinator and plain (no worker) with one
	sessions := tmux.FormatRow("devt", "devt", "%1", "$1", "", "", "", "", "", "") + tmux.FormatRow("plain", "", "", "$2", "", "", "", "", "low", "") +
		tmux.FormatRow("hidden", "proj", "", "$3", "", "", "", "", "", "") + tmux.FormatRow("stale", "p", "%99", "$4", "", "", "", "", "", "") +
		tmux.FormatRow("boss-p", "", "", "$9", "", "1", "", "opus", "", "codex") + tmux.FormatRow("w-name", "p", "", "$10", "boss-p", "", "", "sonnet", "medium", "") +
		tmux.FormatRow("w-old", "", "", "$11", "$9", "", "", "", "", "") + tmux.FormatRow("w-gone", "", "", "$12", "$50", "", "", "", "", "") +
		tmux.FormatRow("boss-old", "", "", "$13", "", "1", "", "", "", "") + tmux.FormatRow("w-out", "", "", "$14", "boss-p", "", "1", "", "", "") +
		tmux.FormatRow("boss-q", "", "", "$15", "", "1", "", "", "", "codex") + tmux.FormatRow("boss-r", "", "", "$16", "", "1", "", "", "", "codex")
	// devt's window 1 is also linked into linked as window 5, listed after devt. %2 runs Claude with a
	// recorded session, %3 holds a crashed one's leftover, %4 a Claude without a session yet. boss-p's
	// panes carry their roles (its window 1 also linked into linked as window 6, listed first), plain's
	// previews-marked pane doesn't make it a boss, and boss-old (made before the roles) has none. hidden's %5 runs
	// agy with its conversation recorded (%5) is saved alongside Claude panes (%2, %7).
	// boss-p's coordinator holds a planned wait. Codex reported in neither boss-q, restored with a thread, nor boss-r.
	pane := func(session, id, window, index, command, agentCmd, agentID, role string) string {
		until, reason := "", ""
		if id == "%7" {
			until, reason = "1700000000", "Codex limit resets"
		}
		thread, rollout, home, bin := "", "", "", ""
		if id == "%7" {
			thread, rollout, home, bin = "thread-7", "/t/r7.jsonl", "/home/codex data", "/bin/codex"
		}
		saved := ""
		if id == "%20" {
			saved = strconv.Quote(codexFields("thread-9", "/t/r9.jsonl", "/repo", ""))
		}
		started := ""
		if id == "%5" {
			started = "a1 2"
		}
		return tmux.FormatRow(session, id, window, index, command, "/repo", agentCmd, agentID, "/t/"+agentID+".jsonl", started, role, until, reason, thread, rollout, home, bin, saved)
	}
	panes := pane("devt", "%1", "1", "1", "dev", "", "", "") + pane("devt", "%2", "1", "2", "2.1.3", "2.1.3", "s1", "") +
		pane("devt", "%3", "1", "3", "zsh", "2.1.3", "s0", "") + pane("plain", "%4", "1", "1", "2.1.3", "2.1.3", "", "previews") +
		pane("linked", "%1", "5", "1", "dev", "", "", "") + pane("linked", "%2", "5", "2", "2.1.3", "2.1.3", "s1", "") +
		pane("linked", "%7", "6", "1", "2.1.3", "2.1.3", "b1", "coordinator") +
		pane("boss-p", "%7", "1", "2", "2.1.3", "2.1.3", "b1", "coordinator") + pane("boss-p", "%8", "1", "3", "dev", "", "", "previews") +
		pane("boss-old", "%9", "1", "1", "2.1.3", "2.1.3", "", "") + pane("hidden", "%5", "1", "2", "agy", "agy", "a1", "") +
		pane("boss-q", "%20", "1", "1", "codex", "", "", "coordinator") + pane("boss-q", "%21", "1", "2", "dev", "", "", "previews") +
		pane("boss-r", "%22", "1", "1", "codex", "", "", "coordinator") + pane("boss-r", "%23", "1", "2", "dev", "", "", "previews")
	tests := []struct {
		name      string
		replies   map[string]any
		blockTemp bool // a directory where the temp file goes, so writing fails
		want      string
		wantWarn  string
	}{
		{
			name:    "one line per session with a project or a boss",
			replies: map[string]any{"list-sessions": sessions, "list-panes -a": panes},
			want: "devt\tdevt\t1.1\nhidden\tproj\t\nstale\tp\t\nboss-p\t\t\nw-name\tp\t\nboss-old\t\t\nboss-q\t\t\nboss-r\t\t\n" +
				":started_by\tw-name\tboss-p\n:started_by\tw-old\tboss-p\n:started_by\tw-out\tboss-p\toutside\n" +
				":started_with\tplain\t\tlow\n:started_with\tboss-p\topus\t\n:started_with\tw-name\tsonnet\tmedium\n:boss\tboss-p\t1.2\t1.3\tcodex\tthread-7\t/t/r7.jsonl\t/repo\t\"/home/codex data\"\n" +
				":boss\tboss-q\t1.1\t1.2\tcodex\tthread-9\t/t/r9.jsonl\t/repo\t\"\"\n:boss\tboss-r\t1.1\t1.2\tcodex\n" +
				":agent\tdevt\t1.2\tclaude\ts1\t/t/s1.jsonl\t/repo\n:agent\tboss-p\t1.2\tclaude\tb1\t/t/b1.jsonl\t/repo\n" +
				":wait\tboss-p\t1.2\t1700000000\tCodex limit resets\n:agent\thidden\t1.2\tagy\ta1\t/t/a1.jsonl\t/repo\ta1 2\n",
		},
		{
			name:     "list-sessions failure keeps the old file",
			replies:  map[string]any{"list-sessions": errors.New("boom")},
			want:     "old\n",
			wantWarn: "list-sessions failed, dev state not saved",
		},
		{
			name:     "list-panes failure keeps the old file",
			replies:  map[string]any{"list-sessions": sessions, "list-panes -a": errors.New("boom")},
			want:     "old\n",
			wantWarn: "list-panes failed, dev state not saved",
		},
		{
			name:    "no sessions: list-panes fails, an empty state",
			replies: map[string]any{"list-sessions": "", "list-panes -a": errors.New("no current target")},
			want:    "",
		},
		{
			name:      "write failure keeps the old file",
			replies:   map[string]any{"list-sessions": sessions, "list-panes -a": panes},
			blockTemp: true,
			want:      "old\n",
			wantWarn:  "writing <snap>.dev failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := filepath.Join(t.TempDir(), "snap.txt")
			writeFile(t, snap, "pane\n")
			writeFile(t, snap+".dev", "old\n")
			if tt.blockTemp {
				writeFile(t, snap+".dev.tmp/x", "")
			}
			f := &fakeServer{replies: tt.replies}
			err := Save(f.client(), snap)
			if (err != nil) != (tt.wantWarn != "") {
				t.Fatalf("Save error = %v", err)
			}
			if got := readFile(t, snap+".dev"); got != tt.want {
				t.Errorf("state = %q, want %q", got, tt.want)
			}
			var gotWarn []string
			for _, call := range f.calls {
				if strings.HasPrefix(call, "display-message") || strings.HasPrefix(call, "set-option") {
					gotWarn = append(gotWarn, call)
				}
			}
			var wantWarn []string
			if tt.wantWarn != "" {
				wantWarn = warned(strings.ReplaceAll(tt.wantWarn, "<snap>", snap))
			}
			if !slices.Equal(gotWarn, wantWarn) {
				t.Errorf("warnings = %q, want %q", gotWarn, wantWarn)
			}
		})
	}
}

// save.sh deletes a new snapshot identical to the last one, so its state replaces the last one's.
func TestSaveIdenticalSnapshot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	replies := map[string]any{"list-sessions": tmux.FormatRow("devt", "devt", "", "$1", "", "", "", "", "", ""), "list-panes -a": ""}
	tests := []struct {
		name, last, link string
		wantDev          string // the file that gets the state
		unlinked         bool   // last removed, so save.sh links it to the snapshot again
	}{
		{"identical to last", "pane\n", "t_0100.txt", "t_0100.txt.dev", false},
		{"identical to last, absolute link", "pane\n", "<dir>/t_0100.txt", "t_0100.txt.dev", false},
		{"differs from last", "other\n", "t_0100.txt", "t_0101.txt.dev", false},
		{"last is the snapshot: a second save in its second", "", "t_0101.txt", "t_0101.txt.dev", true},
		{"last is the snapshot, absolute link", "", "<dir>/t_0101.txt", "t_0101.txt.dev", true},
		{"last is the snapshot, uncleaned link", "", "./t_0101.txt", "t_0101.txt.dev", true},
		{"last link dangling", "", "t_0059.txt", "t_0101.txt.dev", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			snap := filepath.Join(dir, "t_0101.txt")
			writeFile(t, snap, "pane\n")
			if tt.last != "" {
				writeFile(t, filepath.Join(dir, "t_0100.txt"), tt.last)
			}
			if err := os.Symlink(strings.ReplaceAll(tt.link, "<dir>", dir), filepath.Join(dir, "last")); err != nil {
				t.Fatal(err)
			}
			f := &fakeServer{replies: replies}
			if err := Save(f.client(), snap); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"t_0100.txt.dev", "t_0101.txt.dev"} {
				_, err := os.Stat(filepath.Join(dir, name))
				if got := err == nil; got != (name == tt.wantDev) {
					t.Errorf("%s written = %v", name, got)
				}
			}
			if got := readFile(t, filepath.Join(dir, tt.wantDev)); got != "devt\tdevt\t\n" {
				t.Errorf("state = %q", got)
			}
			_, err := os.Lstat(filepath.Join(dir, "last"))
			if got := errors.Is(err, os.ErrNotExist); got != tt.unlinked {
				t.Errorf("last unlinked = %v (%v), want %v", got, err, tt.unlinked)
			}
		})
	}
}

// A save that isn't dev's waits in its hook for a dev snapshot's lock, then sees the last link the snapshot made.
func TestSaveWaitsForSnapshotLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	lock, err := lockSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	snap := filepath.Join(t.TempDir(), "snap.txt")
	writeFile(t, snap, "pane\n")
	done := make(chan error, 1)
	go func() { done <- Save((&fakeServer{replies: emptyServer}).client(), snap) }()
	select {
	case err := <-done:
		t.Fatalf("Save finished while the lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// The snapshot's save.sh links last to the file both saves write
	last := filepath.Join(filepath.Dir(snap), "last")
	if err := os.Symlink("snap.txt", last); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Save after the lock: %v", err)
	}
	if _, err := os.Lstat(last); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("last the snapshot linked not unlinked: %v", err)
	}
}

// The save.sh a dev snapshot runs saves under the snapshot's lock.
func TestSaveInsideSnapshot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(snapshotGuard, "1")
	lock, err := lockSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	snap := filepath.Join(t.TempDir(), "snap.txt")
	writeFile(t, snap, "pane\n")
	if err := Save((&fakeServer{replies: emptyServer}).client(), snap); err != nil {
		t.Fatalf("Save inside a snapshot: %v", err)
	}
}

// A save that waited for a dev snapshot leaves last on it: its file becomes a hard link of the snapshot's, which
// save.sh deletes as identical, and the snapshot's .dev stands.
func TestSettleSuperseded(t *testing.T) {
	tests := []struct {
		name, link string
		gone       bool // the snapshot's save.sh deleted this save's file as identical to last
		superseded bool
	}{
		{"last on a later snapshot", "t_0102.txt", false, true},
		{"this second's file deleted", "t_0100.txt", true, true},
		{"last on an earlier snapshot", "t_0100.txt", false, false},
		{"last on a later snapshot that is gone", "t_0103.txt", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			snap := filepath.Join(dir, "t_0101.txt")
			if !tt.gone {
				writeFile(t, snap, "older\n")
			}
			writeFile(t, filepath.Join(dir, "t_0100.txt"), "earlier\n")
			writeFile(t, filepath.Join(dir, "t_0102.txt"), "later\n")
			if err := os.Symlink(tt.link, filepath.Join(dir, "last")); err != nil {
				t.Fatal(err)
			}
			superseded, err := settle(snap)
			if err != nil || superseded != tt.superseded {
				t.Fatalf("settle = %v, %v; want %v", superseded, err, tt.superseded)
			}
			if target, _ := os.Readlink(filepath.Join(dir, "last")); target != tt.link {
				t.Errorf("last = %q, want %q", target, tt.link)
			}
			a, errA := os.Stat(snap)
			b, errB := os.Stat(filepath.Join(dir, tt.link))
			if linked := errA == nil && errB == nil && os.SameFile(a, b); linked != tt.superseded {
				t.Errorf("snapshot a link of last's file = %v, want %v", linked, tt.superseded)
			}
		})
	}
}

// Superseded, Save leaves the dev state to the later snapshot's .dev.
func TestSaveSuperseded(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	snap := filepath.Join(dir, "t_0101.txt")
	writeFile(t, snap, "older\n")
	writeFile(t, filepath.Join(dir, "t_0102.txt"), "later\n")
	writeFile(t, filepath.Join(dir, "t_0102.txt.dev"), "later state\n")
	if err := os.Symlink("t_0102.txt", filepath.Join(dir, "last")); err != nil {
		t.Fatal(err)
	}
	if err := Save((&fakeServer{replies: emptyServer}).client(), snap); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "t_0102.txt.dev")); got != "later state\n" {
		t.Errorf("later .dev = %q", got)
	}
	if _, err := os.Stat(snap + ".dev"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s.dev written: %v", snap, err)
	}
}

// emptyServer is a server with no sessions left, whose Save state is empty.
var emptyServer = map[string]any{"list-sessions": "", "list-panes -a": errors.New("no current target")}

func TestSaveMissingSnapshot(t *testing.T) {
	snap := filepath.Join(t.TempDir(), "gone.txt")
	f := &fakeServer{}
	if err := Save(f.client(), snap); err == nil {
		t.Fatal("Save succeeded without a snapshot")
	}
	want := []string{
		"display-message ⚠ dev resurrect: snapshot '" + snap + "' missing, dev state not saved",
		"set-option -ga @dev_resurrect_warnings snapshot '" + snap + "' missing, dev state not saved; ",
	}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
	if _, err := os.Stat(snap + ".dev"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s.dev written: %v", snap, err)
	}
}

func TestPrune(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"kept.txt", "kept.txt.dev", "orphan.txt.dev", "other.txt"} {
		writeFile(t, filepath.Join(dir, name), "")
	}
	stubHelper(t, func(fn string) (string, error) {
		if fn != "resurrect_dir" {
			t.Fatalf("helper(%q)", fn)
		}
		return dir, nil
	})
	f := &fakeServer{}
	if err := Prune(f.client()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"kept.txt", "kept.txt.dev", "other.txt"}; !slices.Equal(names, want) {
		t.Errorf("files = %q, want %q", names, want)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %q, want none", f.calls)
	}
}

func TestPruneHelperFailure(t *testing.T) {
	stubHelper(t, func(string) (string, error) { return "", errors.New("no plugin") })
	f := &fakeServer{}
	if err := Prune(f.client()); err == nil {
		t.Fatal("Prune succeeded")
	}
	if want := warned("prune: no plugin"); !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
}

func TestPreRestore(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	live := filepath.Join(state, "dev/live-before-restore")

	f := &fakeServer{replies: map[string]any{"list-sessions -F #{session_name}": "boot\nplain\n"}}
	if err := PreRestore(f.client()); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, live); got != "boot\nplain\n" {
		t.Errorf("live list = %q", got)
	}

	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	f = &fakeServer{replies: map[string]any{"list-sessions -F #{session_name}": errors.New("boom")}}
	if err := PreRestore(f.client()); err == nil {
		t.Fatal("PreRestore succeeded")
	}
	if _, err := os.Stat(live); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("live list written after a failed query: %v", err)
	}
	if want := append([]string{"list-sessions -F #{session_name}"}, warned("list-sessions failed, sidebars will not be rebuilt")...); !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
}

// restoreFixture writes a snapshot with .dev content state behind a relative `last` link and a live
// list holding session "live", stubs the helper, and returns the live list's path.
func restoreFixture(t *testing.T, state string) string {
	t.Helper()
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "resurrect")
	writeFile(t, filepath.Join(dir, "snap.txt"), "")
	if state != "" {
		writeFile(t, filepath.Join(dir, "snap.txt.dev"), state)
	}
	if err := os.Symlink("snap.txt", filepath.Join(dir, "last")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	live := filepath.Join(tmp, "state/dev/live-before-restore")
	writeFile(t, live, "live\n")
	stubHelper(t, func(fn string) (string, error) {
		if fn != "last_resurrect_file" {
			t.Fatalf("helper(%q)", fn)
		}
		return filepath.Join(dir, "last"), nil
	})
	return live
}

// stubEnsure records ensure calls in f's log and resolves every origin to boot's pane %0.
func stubEnsure(t *testing.T, f *fakeServer, ensureErr error) {
	t.Helper()
	ensureSidebar = func(_ *tmux.Client, target string, from sidebar.Origin) error {
		f.calls = append(f.calls, "ensure "+target+" from "+from.Session+" "+from.Pane)
		return ensureErr
	}
	resolveOrigin = func(*tmux.Client, string) (sidebar.Origin, error) {
		return sidebar.Origin{Session: "boot", Pane: "%0"}, nil
	}
	t.Cleanup(func() { ensureSidebar, resolveOrigin = sidebar.Ensure, sidebar.ResolveOrigin })
}

func TestRestore(t *testing.T) {
	slotQuery := "display-message -t =devt:1.1 -p #{pane_current_command}" + tmux.Sep + "#{pane_id}"
	// devt restored with its sidebar slot at 1.1, window 2 zoomed and window 2 active, pane %3 focused in 1
	devt := map[string]any{
		"has-session -t =devt":                         "",
		"set-option -t =devt: @project p":              "",
		"list-windows -t =devt:":                       tmux.FormatRow("1", "0") + tmux.FormatRow("2", "1"),
		"resize-pane -Z -t =devt:2":                    "",
		slotQuery:                                      "zsh" + tmux.Sep + "%1\n",
		"display-message -t =devt: -p #{window_index}": "2\n",
		"display-message -t =devt:1 -p #{pane_id}":     "%3\n",
		"kill-pane -t =devt:1.1":                       "",
		"select-window -t =devt:1":                     "",
		"select-pane -t %3":                            "",
		"select-window -t =devt:2":                     "",
	}
	with := func(overrides map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range devt {
			m[k] = v
		}
		for k, v := range overrides {
			m[k] = v
		}
		return m
	}
	setup := []string{"has-session -t =devt", "set-option -t =devt: @project p", "list-windows -t =devt:", "resize-pane -Z -t =devt:2"}
	rebuild := []string{slotQuery, "display-message -t =devt: -p #{window_index}", "display-message -t =devt:1 -p #{pane_id}",
		"kill-pane -t =devt:1.1", "select-window -t =devt:1", "ensure devt from boot %0"}
	focus := []string{"select-pane -t %3", "select-window -t =devt:2"}
	concat := func(parts ...[]string) []string { return slices.Concat(parts...) }

	tests := []struct {
		name      string
		state     string
		replies   map[string]any
		ensureErr error
		want      []string // after the default-shell query
		wantErr   bool
	}{
		{
			name:    "rebuilds the sidebar, keeping active window and focus",
			state:   "devt\tp\t1.1\n",
			replies: devt,
			want:    concat(setup, rebuild, focus),
		},
		{
			name:  "sets the boss that started a restored worker",
			state: "devt\tp\t\n:started_by\tdevt\tboss-p\n:started_by\tlive\tboss-p\n:started_by\tgone\tboss-p\n",
			replies: with(map[string]any{"set-option -t =devt: @dev_started_by boss-p": "",
				"has-session -t =gone": errors.New("no session")}),
			want: concat([]string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p", "has-session -t =gone"}, setup),
		},
		{
			name:    "marks a restored worker a coordinator outside tmux started",
			state:   "devt\tp\t\n:started_by\tdevt\tboss-p\toutside\n",
			replies: with(map[string]any{"set-option -t =devt: @dev_started_by boss-p ; set-option -t =devt: @dev_started_outside 1": ""}),
			want:    concat([]string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p ; set-option -t =devt: @dev_started_outside 1"}, setup),
		},
		{
			name:  "skips sessions live before the restore",
			state: "live\tp\t1.1\n",
			want:  nil,
		},
		{
			name:    "skips sessions resurrect didn't create",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{"has-session -t =devt": errors.New("no session")}),
			want:    []string{"has-session -t =devt"},
		},
		{
			name:    "warns when @project can't be set",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{"set-option -t =devt: @project p": errors.New("boom")}),
			want:    concat(setup[:2], warned("devt: @project not set")),
		},
		{
			name:    "hidden sidebar: zooms undone only",
			state:   "devt\tp\t\n",
			replies: devt,
			want:    setup,
		},
		{
			name:    "slot not running the default shell",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{slotQuery: "nvim" + tmux.Sep + "%1\n"}),
			want:    concat(setup, []string{slotQuery}, warned("devt:1.1 is not the old sidebar's bare shell, sidebar not rebuilt")),
		},
		{
			name:    "slot query failure",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{slotQuery: errors.New("can't find pane")}),
			want:    concat(setup, []string{slotQuery}, warned("devt:1.1 is not the old sidebar's bare shell, sidebar not rebuilt")),
		},
		{
			name:      "ensure failure still restores focus",
			state:     "devt\tp\t1.1\n",
			replies:   devt,
			ensureErr: errors.New("boom"),
			want:      concat(setup, rebuild, warned("devt: sidebar not created"), focus),
		},
		{
			name:    "kill-pane failure is warned with tmux's stderr",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{"kill-pane -t =devt:1.1": &tmux.Error{Stderr: "can't find pane: =devt:1.1", Err: errors.New("exit status 1")}}),
			want:    concat(setup, rebuild[:4], warned("devt: kill-pane =devt:1.1 failed: can't find pane: =devt:1.1")),
			wantErr: true,
		},
		{
			name:    "a failure without stderr gives the exit status",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{"select-window -t =devt:2": &tmux.Error{Err: errors.New("exit status 1")}}),
			want:    concat(setup, rebuild, focus, warned("devt: select-window =devt:2 failed: exit status 1")),
			wantErr: true,
		},
		{
			name:    "focus on the slot isn't restored",
			state:   "devt\tp\t1.1\n",
			replies: with(map[string]any{"display-message -t =devt:1 -p #{pane_id}": "%1\n"}),
			want:    concat(setup, rebuild, focus[1:]),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			live := restoreFixture(t, tt.state)
			replies := map[string]any{"show-option -gv default-shell": "/bin/zsh\n"}
			for k, v := range tt.replies {
				replies[k] = v
			}
			f := &fakeServer{replies: replies}
			stubEnsure(t, f, tt.ensureErr)
			if err := Restore(f.client()); (err != nil) != tt.wantErr {
				t.Fatalf("Restore error = %v", err)
			}
			want := append([]string{"show-option -gv default-shell"}, tt.want...)
			if !slices.Equal(f.calls, want) {
				t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
			}
			if _, err := os.Stat(live); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("live list not removed: %v", err)
			}
		})
	}
}

func TestWorkerFableSubagentRestore(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	// A restore asks claude nothing
	t.Setenv("PATH", t.TempDir())
	project := "[[project]]\nname='app'\npath='/repo'\n"
	for _, tt := range []struct {
		name, config, model string
		used                int
		want                string
	}{
		{"setting on, a Fable worker", "[selector]\nclaude_on_fable = true\n", "fable", 24, "CLAUDE_CODE_SUBAGENT_MODEL=fable "},
		{"setting on, a worker on another model", "[selector]\nclaude_on_fable = true\n", "opus", 24, "CLAUDE_CODE_SUBAGENT_MODEL=sonnet "},
		{"setting on, Fable's week used up", "[selector]\nclaude_on_fable = true\n", "fable", 100, "CLAUDE_CODE_SUBAGENT_MODEL=sonnet "},
		{"setting off", "", "fable", 24, "CLAUDE_CODE_SUBAGENT_MODEL=sonnet "},
	} {
		writeFile(t, filepath.Join(cfg, "dev/projects.toml"), tt.config+project)
		writeFile(t, filepath.Join(state, "dev/claude-fable.json"), fmt.Sprintf(`{"":{"used_pct":%d,"at":%q}}`, tt.used, time.Now().Add(-10*time.Minute).Format(time.RFC3339)))
		var line string
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				return "sh" + tmux.Sep + "%1" + tmux.Sep + "/repo", nil
			case "send-keys":
				line = args[4]
			}
			return "", nil
		})
		a := agentEntry{Session: "app-w", Pos: "1.2", Kind: agent.Claude, Path: "/repo"}
		err := resumeAgents(c, []agentEntry{a}, []entry{{Session: "app-w", Project: "app"}},
			[]startedByEntry{{Session: "app-w", Boss: "boss-app"}}, map[string]agent.Start{"app-w": {Model: tt.model}}, nil, "sh")
		if err != nil || !strings.Contains(line, tt.want) {
			t.Errorf("%s: %q, %v; want %q", tt.name, line, err, tt.want)
		}
	}
}

// A resume command too long to type goes to a start file, removed when the typing fails.
func TestRestoreLongCommand(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	model := strings.Repeat("m", agent.TypedMax)
	for _, fail := range []bool{true, false} {
		var line string
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				return "sh" + tmux.Sep + "%1" + tmux.Sep + "/repo", nil
			case "send-keys":
				line = args[4]
				if fail {
					return "", errors.New("no pane")
				}
			}
			return "", nil
		})
		a := agentEntry{Session: "app", Pos: "1.2", Kind: agent.Claude, Path: "/repo"}
		err := resumeAgents(c, []agentEntry{a}, nil, nil, map[string]agent.Start{"app": {Model: model}}, nil, "sh")
		files, globErr := filepath.Glob(filepath.Join(state, "dev", "starts", "*"))
		if globErr != nil || (err != nil) != fail || (len(files) == 0) != fail {
			t.Fatalf("typing failing %t: %v, start files %q, %v", fail, err, files, globErr)
		}
		if fail {
			continue
		}
		text, err := os.ReadFile(files[0])
		if line != `eval "$(command cat '`+files[0]+`')"` || err != nil || !strings.Contains(string(text), "\nexport DEV_AGENT= && ") || !strings.Contains(string(text), model) {
			t.Errorf("typed %q for %s holding %.80q, %v", line, files[0], text, err)
		}
	}
}

func TestWorkerTrimpathRestore(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	writeFile(t, filepath.Join(dir, "dev/projects.toml"), "[[project]]\nname='app'\npath='/repo'\nworker_go_trimpath=true\n")
	for _, tt := range []struct {
		session, path string
		want          bool
	}{
		{"app-w", "/repo/.claude/worktrees/w", true},
		{"app-w", "/repo-other", false},
		{"boss-app", "/repo", false}, // manager-started boss falling back to a plain agent
	} {
		var line string
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				return "sh" + tmux.Sep + "%1" + tmux.Sep + tt.path, nil
			case "send-keys":
				line = args[4]
			}
			return "", nil
		})
		a := agentEntry{Session: tt.session, Pos: "1.2", Kind: agent.Claude, Path: "/repo"}
		err := resumeAgents(c, []agentEntry{a}, []entry{{Session: tt.session, Project: "app"}},
			[]startedByEntry{{Session: tt.session, Boss: "manager"}}, nil, nil, "sh")
		if err != nil || line == "" || strings.Contains(line, "GOFLAGS") != tt.want {
			t.Errorf("%s at %s: %q, %v", tt.session, tt.path, line, err)
		}
	}
}

func TestRestoreAgents(t *testing.T) {
	stagger = 0
	t.Cleanup(func() { stagger = 100 * time.Millisecond })
	transcript := filepath.Join(t.TempDir(), "s1.jsonl")
	writeFile(t, transcript, "{}\n")
	line := func(session, kind, id, transcript, path string) string {
		return strings.Join([]string{agentPrefix, session, "1.2", kind, id, transcript, path}, "\t") + "\n"
	}
	slotQuery := func(session string) string {
		return "display-message -t =" + session + ":1.2 -p #{pane_current_command}" + tmux.Sep + "#{pane_id}" + tmux.Sep + "#{pane_current_path}"
	}
	procs := "show-option -gqv @resurrect-default-processes ; show-option -gqv @resurrect-processes"
	fresh := func(session, id string) []string {
		return warned(session + ":1.2: conversation " + id + " not resumed (directory changed or transcript gone), fresh agent")
	}
	// An agy worker's linked worktree, and one whose git directory is gone
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt, broken := filepath.Join(repo, "wt"), filepath.Join(repo, "broken")
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", wt}, {"worktree", "add", "-q", broken}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.RemoveAll(filepath.Join(repo, ".git/worktrees/broken")); err != nil {
		t.Fatal(err)
	}
	_, brokenErr := agent.AgyWorktreeSettings(broken)
	if brokenErr == nil {
		t.Fatal("no error for a worktree whose git directory is gone")
	}
	agySettings := tmux.ShellJoin("--settings", `{"permissions":{"allow":["read_file(`+repo+`/.git)","read_file(`+wt+`/.git)"]}}`)
	agyLine := func(path string) string {
		return strings.TrimSuffix(line("devt", "agy", "a1", transcript, path), "\n") + "\ta1 2\n:started_by\tdevt\tboss-p\n"
	}
	agySend := func(cmd string) string {
		return "send-keys -t %2 -l export DEV_AGENT= && DEV_AGENT=agy " + cmd + " ; send-keys -t %2 Enter"
	}
	argv, err := ptywrap.ClosingArgv()
	if err != nil {
		t.Fatal(err)
	}
	wrap := tmux.ShellJoin(argv...)
	noRC := strings.TrimPrefix(tmux.ShellJoin(agent.ClaudeArgv("", argv[0])...), "'claude' ")
	send := func(pane, cmd string) string {
		return "send-keys -t " + pane + " -l export DEV_AGENT= && DEV_AGENT=claude " + wrap + " " + cmd + " ; send-keys -t " + pane + " Enter"
	}
	resumeT, resumeU := `'claude' '--resume' 's1' '--remote-control=devt'`, `'claude' '--resume' 's1' '--remote-control=devu'`
	freshT, freshU := `'claude' '--remote-control=devt'`, `'claude' '--remote-control=devu'`
	resumeWorkerT := `CLAUDE_CODE_SUBAGENT_MODEL=sonnet ` + `'claude' '--resume' 's1' ` + noRC
	resumeWorkerTEffort := `CLAUDE_CODE_SUBAGENT_MODEL=sonnet ` + `'claude' '--resume' 's1' '--effort' 'medium' ` + noRC
	slots := map[string]any{
		procs:               "\"~^([^ ]*/)?lazygit( |$)\"\n",
		slotQuery("devt"):   "zsh" + tmux.Sep + "%2" + tmux.Sep + "/repo\n",
		slotQuery("devu"):   "zsh" + tmux.Sep + "%5" + tmux.Sep + "/repo\n",
		send("%2", resumeT): "",
		send("%2", freshT):  "",
		send("%5", freshU):  "",
	}
	with := func(overrides map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range slots {
			m[k] = v
		}
		for k, v := range overrides {
			m[k] = v
		}
		return m
	}
	tests := []struct {
		name    string
		state   string
		replies map[string]any
		want    []string // after the default-shell query
		wantErr bool
	}{
		{
			name:    "resumes each agent's conversation, else starts a fresh one",
			state:   line("devt", "claude", "s1", transcript, "/repo") + line("devu", "claude", "s9", transcript+".gone", "/repo"),
			replies: slots,
			want: slices.Concat([]string{procs, slotQuery("devt"), send("%2", resumeT), slotQuery("devu")},
				fresh("devu", "s9"), []string{send("%5", freshU)}),
		},
		{
			name: "a worker resumes without Remote Control, another session with it",
			state: line("devt", "claude", "s1", transcript, "/repo") + line("devu", "claude", "s1", transcript, "/repo") +
				":started_by\tdevt\tboss-p\n",
			replies: with(map[string]any{send("%2", resumeWorkerT): "",
				send("%5", resumeU): "", "has-session -t =devt": "", "set-option -t =devt: @dev_started_by boss-p": ""}),
			want: []string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p", procs, slotQuery("devt"),
				send("%2", resumeWorkerT), slotQuery("devu"), send("%5", resumeU)},
		},
		{
			name: "each keeps the model and effort it started with: a resume the effort (it keeps its model itself), a fresh one both",
			state: line("devt", "claude", "s1", transcript, "/repo") + line("devu", "claude", "s9", transcript+".gone", "/repo") +
				":started_by\tdevt\tboss-p\n:started_with\tdevt\tsonnet\tmedium\n:started_with\tdevu\topus\thigh\n:started_with\tlive\topus\thigh\n" +
				":started_with\tgone\topus\t\n",
			replies: with(map[string]any{send("%2", resumeWorkerTEffort): "",
				send("%5", `'claude' '--model' 'opus' '--effort' 'high' '--remote-control=devu'`): "",
				"has-session -t =devt": "", "set-option -t =devt: @dev_started_by boss-p": "",
				"has-session -t =devu": "", "has-session -t =gone": errors.New("no session"),
				"set-option -t =devt: @dev_model sonnet ; set-option -t =devt: @dev_effort medium": "",
				"set-option -t =devu: @dev_model opus ; set-option -t =devu: @dev_effort high":     ""}),
			want: slices.Concat([]string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p", procs, slotQuery("devt"),
				send("%2", resumeWorkerTEffort), slotQuery("devu")}, fresh("devu", "s9"), []string{send("%5", `'claude' '--model' 'opus' '--effort' 'high' '--remote-control=devu'`),
				"has-session -t =devt", "set-option -t =devt: @dev_model sonnet ; set-option -t =devt: @dev_effort medium",
				"has-session -t =devu", "set-option -t =devu: @dev_model opus ; set-option -t =devu: @dev_effort high", "has-session -t =gone"}),
		},
		{
			name:  "a model and effort that can't be set again are warned and returned",
			state: ":started_with\tdevt\t\tlow\n",
			replies: with(map[string]any{"has-session -t =devt": "",
				"set-option -t =devt: @dev_effort low": &tmux.Error{Stderr: "no such session", Err: errors.New("exit status 1")}}),
			want: slices.Concat([]string{"has-session -t =devt", "set-option -t =devt: @dev_effort low"},
				warned("devt: @dev_model and @dev_effort not set")),
			wantErr: true,
		},
		{
			name:  "a planned wait goes back on its agent's pane, a live session's left alone",
			state: line("devt", "claude", "s1", transcript, "/repo") + ":wait\tdevt\t1.2\t1700000000\tCodex limit resets\n:wait\tlive\t1.2\t1\tx\n",
			replies: with(map[string]any{
				"set-option -p -t =devt:1.2 @dev_wait_until 1700000000 ; set-option -p -t =devt:1.2 @dev_wait_reason Codex limit resets": ""}),
			want: []string{procs, slotQuery("devt"), send("%2", resumeT),
				"set-option -p -t =devt:1.2 @dev_wait_until 1700000000 ; set-option -p -t =devt:1.2 @dev_wait_reason Codex limit resets"},
		},
		{
			name:    "a pane back in another directory gets a fresh agent",
			state:   line("devt", "claude", "s1", transcript, "/elsewhere"),
			replies: slots,
			want:    slices.Concat([]string{procs, slotQuery("devt")}, fresh("devt", "s1"), []string{send("%2", freshT)}),
		},
		{
			name:    "agents of sessions live before the restore are left alone",
			state:   line("live", "claude", "s1", transcript, "/repo"),
			replies: slots,
			want:    []string{procs},
		},
		{
			name:    "agents restart before the sidebar is rebuilt",
			state:   "devt\tp\t\n" + line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{"has-session -t =devt": "", "set-option -t =devt: @project p": "", "list-windows -t =devt:": ""}),
			want: []string{procs, slotQuery("devt"), send("%2", resumeT),
				"has-session -t =devt", "set-option -t =devt: @project p", "list-windows -t =devt:"},
		},
		{
			name:    "resurrect restarting claude itself",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{procs: "\"~^([^ ]*/)?claude( |$)->claude --continue\"\n"}),
			want:    slices.Concat([]string{procs}, warned("@resurrect-processes restarts claude, agents not resumed: remove its claude entry")),
		},
		{
			name:  "agy worker resumes with DEV_AGENT=agy and model",
			state: strings.TrimSuffix(line("devt", "agy", "a1", transcript, "/repo"), "\n") + "\ta1 2\n:started_with\tdevt\tgemini-4-neon-medium\t\n",
			replies: with(map[string]any{
				"set-option -p -t %2 @dev_agy_mem_init a1 2": "",
				"send-keys -t %2 -l export DEV_AGENT= && DEV_AGENT=agy 'agy' '--resume' 'a1' '--model' 'gemini-4-neon-medium' ; send-keys -t %2 Enter": "",
				"has-session -t =devt":                                 "",
				"set-option -t =devt: @dev_model gemini-4-neon-medium": "",
			}),
			want: []string{procs, slotQuery("devt"), "set-option -p -t %2 @dev_agy_mem_init a1 2", "send-keys -t %2 -l export DEV_AGENT= && DEV_AGENT=agy 'agy' '--resume' 'a1' '--model' 'gemini-4-neon-medium' ; send-keys -t %2 Enter", "has-session -t =devt", "set-option -t =devt: @dev_model gemini-4-neon-medium"},
		},
		{
			name:  "an agy worker in a linked worktree gets its --settings again",
			state: agyLine(wt),
			replies: with(map[string]any{
				slotQuery("devt"):      "zsh" + tmux.Sep + "%2" + tmux.Sep + wt + "\n",
				"has-session -t =devt": "", "set-option -t =devt: @dev_started_by boss-p": "",
				"set-option -p -t %2 @dev_agy_mem_init a1 2":    "",
				agySend("'agy' '--resume' 'a1' " + agySettings): "",
			}),
			want: []string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p", procs, slotQuery("devt"),
				"set-option -p -t %2 @dev_agy_mem_init a1 2", agySend("'agy' '--resume' 'a1' " + agySettings)},
		},
		{
			name:  "an agy in a linked worktree that isn't a worker gets no --settings, as at a start",
			state: line("devt", "agy", "a1", transcript, wt),
			replies: with(map[string]any{
				slotQuery("devt"):                "zsh" + tmux.Sep + "%2" + tmux.Sep + wt + "\n",
				agySend("'agy' '--resume' 'a1'"): "",
			}),
			want: []string{procs, slotQuery("devt"), agySend("'agy' '--resume' 'a1'")},
		},
		{
			name:  "an agy worker whose worktree is gone, its pane back outside a repository, starts fresh without --settings",
			state: agyLine(wt),
			replies: with(map[string]any{
				slotQuery("devt"):      "zsh" + tmux.Sep + "%2" + tmux.Sep + os.Getenv("HOME") + "\n",
				"has-session -t =devt": "", "set-option -t =devt: @dev_started_by boss-p": "",
				agySend("'agy'"): "",
			}),
			want: slices.Concat([]string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p", procs, slotQuery("devt")},
				fresh("devt", "a1"), []string{agySend("'agy'")}),
		},
		{
			name:  "an agy worker whose --settings can't be built is warned, not started, as at a start",
			state: agyLine(broken),
			replies: with(map[string]any{
				slotQuery("devt"):      "zsh" + tmux.Sep + "%2" + tmux.Sep + broken + "\n",
				"has-session -t =devt": "", "set-option -t =devt: @dev_started_by boss-p": "",
			}),
			want: slices.Concat([]string{"has-session -t =devt", "set-option -t =devt: @dev_started_by boss-p", procs, slotQuery("devt")},
				warned("devt:1.2: "+brokenErr.Error()+", conversation a1 not restarted")),
		},
		{
			name:    "resurrect restarting every process",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{procs: ":all:\n"}),
			want:    slices.Concat([]string{procs}, warned("@resurrect-processes restarts claude, agents not resumed: remove its claude entry")),
		},
		{
			name:    "another claude-named process doesn't count",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{procs: "\"~claude-monitor\"\n"}),
			want:    []string{procs, slotQuery("devt"), send("%2", resumeT)},
		},
		{
			name:    "claude in another process's restore command doesn't count",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{procs: "\n\"~^([^ ]*/)?nvim( |$)->nvim ~/.claude/settings.json\" 'claude-monitor'\n"}),
			want:    []string{procs, slotQuery("devt"), send("%2", resumeT)},
		},
		{
			name:    "claude in the default process list",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{procs: "vi claude\n\n"}),
			want:    slices.Concat([]string{procs}, warned("@resurrect-processes restarts claude, agents not resumed: remove its claude entry")),
		},
		{
			name:    "@resurrect-processes unknown",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{procs: errors.New("server exited")}),
			want:    slices.Concat([]string{procs}, warned("@resurrect-processes unknown, agents not restarted")),
			wantErr: true,
		},
		{
			name:    "slot not running the default shell",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{slotQuery("devt"): "2.1.3" + tmux.Sep + "%2" + tmux.Sep + "/repo\n"}),
			want:    slices.Concat([]string{procs, slotQuery("devt")}, warned("devt:1.2 is not the agent's bare shell, agent not restarted")),
		},
		{
			name:    "slot gone",
			state:   line("devt", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{slotQuery("devt"): errors.New("can't find pane")}),
			want:    slices.Concat([]string{procs, slotQuery("devt")}, warned("devt:1.2 is not the agent's bare shell, agent not restarted")),
		},
		{
			name:    "unknown agent kind",
			state:   line("devt", "codex", "s1", transcript, "/repo"),
			replies: slots,
			want:    slices.Concat([]string{procs, slotQuery("devt")}, warned("devt:1.2: unknown agent codex, conversation s1 not restarted")),
		},
		{
			name:    "send-keys failure is warned and returned, the next agent still starts",
			state:   line("devt", "claude", "s1", transcript, "/repo") + line("devu", "claude", "s1", transcript, "/repo"),
			replies: with(map[string]any{send("%2", resumeT): &tmux.Error{Stderr: "can't find pane: %2", Err: errors.New("exit status 1")}, send("%5", resumeU): ""}),
			want: slices.Concat([]string{procs, slotQuery("devt"), send("%2", resumeT)},
				warned("send-keys devt:1.2 failed: can't find pane: %2"), []string{slotQuery("devu"), send("%5", resumeU)}),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restoreFixture(t, tt.state)
			replies := map[string]any{"show-option -gv default-shell": "/bin/zsh\n"}
			for k, v := range tt.replies {
				replies[k] = v
			}
			f := &fakeServer{replies: replies}
			stubEnsure(t, f, nil)
			if err := Restore(f.client()); (err != nil) != tt.wantErr {
				t.Fatalf("Restore error = %v", err)
			}
			want := append([]string{"show-option -gv default-shell"}, tt.want...)
			if !slices.Equal(f.calls, want) {
				t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestRestoreBoss(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "b1.jsonl")
	writeFile(t, transcript, "{}\n")
	boss := ":boss\tboss-p\t1.2\t1.3\n"
	coordinator := func(transcript, path string) string {
		return strings.Join([]string{agentPrefix, "boss-p", "1.2", "claude", "b1", transcript, path}, "\t") + "\n"
	}
	codexBoss := func(rollout, path string) string {
		return strings.Join([]string{bossPrefix, "boss-p", "1.2", "1.3", "codex", "thread-7", rollout, path, `"/home/codex data"`}, "\t") + "\n"
	}
	keep := func(thread, rollout, home string) string {
		return "set-option -p -t %7 @dev_codex_saved " + strconv.Quote(codexFields(thread, rollout, "/repo", home))
	}
	codexFresh := warned("boss-p:1.2: conversation thread-7 not resumed (directory changed or transcript gone), fresh coordinator")
	slotQuery := func(pos string) string {
		return "display-message -t =boss-p:" + pos + " -p #{pane_current_command}" + tmux.Sep + "#{pane_id}" + tmux.Sep + "#{pane_current_path}"
	}
	slots := map[string]any{
		"has-session -t =boss-p": "",
		slotQuery("1.2"):         "zsh" + tmux.Sep + "%7" + tmux.Sep + "/repo\n",
		slotQuery("1.3"):         "zsh" + tmux.Sep + "%8" + tmux.Sep + "/repo\n",
	}
	for _, set := range []string{keep("", "", ""), keep("", "", "/home/codex data"), keep("thread-7", transcript, "/home/codex data")} {
		slots[set] = ""
	}
	with := func(overrides map[string]any) map[string]any {
		m := maps.Clone(slots)
		maps.Copy(m, overrides)
		return m
	}
	queried := []string{"has-session -t =boss-p", slotQuery("1.2"), slotQuery("1.3")}
	procs := "show-option -gqv @resurrect-default-processes ; show-option -gqv @resurrect-processes"
	devtSlot := "display-message -t =devt:1.2 -p #{pane_current_command}" + tmux.Sep + "#{pane_id}" + tmux.Sep + "#{pane_current_path}"
	argv, err := ptywrap.ClosingArgv()
	if err != nil {
		t.Fatal(err)
	}
	send := func(pane, cmd string) string {
		return "send-keys -t " + pane + " -l export DEV_AGENT= && DEV_AGENT=claude " + tmux.ShellJoin(argv...) + " " + cmd + " ; send-keys -t " + pane + " Enter"
	}
	devtResume := `'claude' '--resume' 'b1' '--remote-control=devt'`
	fresh := warned("boss-p:1.2: conversation b1 not resumed (directory changed or transcript gone), fresh coordinator")
	tests := []struct {
		name     string
		state    string
		replies  map[string]any
		adoptErr error
		want     []string // after the default-shell query
		wantErr  bool
	}{
		{
			name:  "the coordinator resumes its conversation with the boss, not as a plain agent; an agent at its position elsewhere does",
			state: boss + coordinator(transcript, "/repo") + strings.Replace(coordinator(transcript, "/repo"), "boss-p", "devt", 1),
			replies: with(map[string]any{
				procs:                  "\n",
				devtSlot:               "zsh" + tmux.Sep + "%2" + tmux.Sep + "/repo\n",
				send("%2", devtResume): "",
			}),
			want: append(queried, "adopt boss-p %7 %8 claude [--resume b1]", procs, devtSlot, send("%2", devtResume)),
		},
		{
			name:    "an old Codex snapshot starts a fresh Codex boss",
			state:   ":boss\tboss-p\t1.2\t1.3\tcodex\n",
			replies: slots,
			want:    append(queried, "adopt boss-p %7 %8 codex []"),
		},
		{
			name:    "a Codex boss with no thread still keeps its recorded home",
			state:   ":boss\tboss-p\t1.2\t1.3\tcodex\t\t\t/repo\t\"\"\n",
			replies: slots,
			want:    append(queried, `adopt boss-p %7 %8 codex [] home=""`, keep("", "", "")),
		},
		{
			name:    "a Codex boss resumes with its model, effort and recorded home",
			state:   codexBoss(transcript, "/repo") + ":started_with\tboss-p\tgpt-a\thigh\n",
			replies: with(map[string]any{"set-option -t =boss-p: @dev_model gpt-a ; set-option -t =boss-p: @dev_effort high": ""}),
			want: append(queried, `adopt boss-p %7 %8 codex [resume thread-7 -m gpt-a -c model_reasoning_effort=high] home="/home/codex data"`,
				keep("thread-7", transcript, "/home/codex data"),
				"has-session -t =boss-p", "set-option -t =boss-p: @dev_model gpt-a ; set-option -t =boss-p: @dev_effort high"),
		},
		{
			name:    "a Codex boss whose rollout is gone starts fresh",
			state:   codexBoss(transcript+".gone", "/repo"),
			replies: slots,
			want:    slices.Concat(queried, codexFresh, []string{`adopt boss-p %7 %8 codex [] home="/home/codex data"`, keep("", "", "/home/codex data")}),
		},
		{
			name:    "a Codex boss restored into another directory starts fresh",
			state:   codexBoss(transcript, "/gone"),
			replies: slots,
			want:    slices.Concat(queried, codexFresh, []string{`adopt boss-p %7 %8 codex [] home="/home/codex data"`, keep("", "", "/home/codex data")}),
		},
		{
			name:    "a Codex boss that cannot be adopted leaves its coordinator shell",
			state:   ":boss\tboss-p\t1.2\t1.3\tcodex\n" + coordinator(transcript, "/repo"),
			replies: with(map[string]any{slotQuery("1.3"): "dev" + tmux.Sep + "%8" + tmux.Sep + "/repo\n"}),
			want:    slices.Concat(queried, warned("boss-p:1.3 is not the boss's bare shell, boss not restored")),
		},
		{
			name:    "an agy boss resumes its conversation and model",
			state:   ":boss\tboss-p\t1.2\t1.3\tagy\n:agent\tboss-p\t1.2\tagy\ta1\t" + transcript + "\t/repo\n:started_with\tboss-p\tgemini-4-hydrogen-medium\t\n",
			replies: with(map[string]any{"set-option -p -t %7 @dev_agy_init resumed:a1": "", "set-option -t =boss-p: @dev_model gemini-4-hydrogen-medium": ""}),
			want:    append(queried, "adopt boss-p %7 %8 agy [--resume a1 --model gemini-4-hydrogen-medium]", "set-option -p -t %7 @dev_agy_init resumed:a1", "has-session -t =boss-p", "set-option -t =boss-p: @dev_model gemini-4-hydrogen-medium"),
		},
		{
			name:    "a coordinator without a recorded conversation starts fresh",
			state:   boss,
			replies: slots,
			want:    append(queried, "adopt boss-p %7 %8 claude []"),
		},
		{
			name:    "a coordinator started with a model and effort resumes with the effort, which a resume doesn't keep",
			state:   boss + coordinator(transcript, "/repo") + ":started_with\tboss-p\topus\tmedium\n",
			replies: with(map[string]any{"set-option -t =boss-p: @dev_model opus ; set-option -t =boss-p: @dev_effort medium": ""}),
			want: append(queried, "adopt boss-p %7 %8 claude [--resume b1 --effort medium]", "has-session -t =boss-p",
				"set-option -t =boss-p: @dev_model opus ; set-option -t =boss-p: @dev_effort medium"),
		},
		{
			name:    "a fresh one starts with both again",
			state:   boss + ":started_with\tboss-p\topus\tmedium\n",
			replies: with(map[string]any{"set-option -t =boss-p: @dev_model opus ; set-option -t =boss-p: @dev_effort medium": ""}),
			want: append(queried, "adopt boss-p %7 %8 claude [--model opus --effort medium]", "has-session -t =boss-p",
				"set-option -t =boss-p: @dev_model opus ; set-option -t =boss-p: @dev_effort medium"),
		},
		{
			name:  "the previews slot not a bare shell: the coordinator resumes as a plain agent, with its effort",
			state: boss + coordinator(transcript, "/repo") + ":started_with\tboss-p\topus\tmedium\n",
			replies: with(map[string]any{slotQuery("1.3"): "dev" + tmux.Sep + "%8" + tmux.Sep + "/repo\n", procs: "\n",
				send("%7", `'claude' '--resume' 'b1' '--effort' 'medium' '--remote-control=boss-p'`): "",
				"set-option -t =boss-p: @dev_model opus ; set-option -t =boss-p: @dev_effort medium": ""}),
			want: slices.Concat(queried, warned("boss-p:1.3 is not the boss's bare shell, boss not restored"),
				[]string{procs, slotQuery("1.2"), send("%7", `'claude' '--resume' 'b1' '--effort' 'medium' '--remote-control=boss-p'`),
					"has-session -t =boss-p", "set-option -t =boss-p: @dev_model opus ; set-option -t =boss-p: @dev_effort medium"}),
		},
		{
			name:    "its transcript gone",
			state:   boss + coordinator(transcript+".gone", "/repo"),
			replies: slots,
			want:    slices.Concat(queried, fresh, []string{"adopt boss-p %7 %8 claude []"}),
		},
		{
			name:    "its pane back in another directory",
			state:   boss + coordinator(transcript, "/elsewhere"),
			replies: slots,
			want:    slices.Concat(queried, fresh, []string{"adopt boss-p %7 %8 claude []"}),
		},
		{
			name:  "the previews slot not a bare shell: the coordinator resumes as a plain agent",
			state: boss + coordinator(transcript, "/repo"),
			replies: with(map[string]any{slotQuery("1.3"): "dev" + tmux.Sep + "%8" + tmux.Sep + "/repo\n", procs: "\n",
				send("%7", `'claude' '--resume' 'b1' '--remote-control=boss-p'`): ""}),
			want: slices.Concat(queried, warned("boss-p:1.3 is not the boss's bare shell, boss not restored"),
				[]string{procs, slotQuery("1.2"), send("%7", `'claude' '--resume' 'b1' '--remote-control=boss-p'`)}),
		},
		{
			name:    "a boss live before the restore is left alone",
			state:   ":boss\tlive\t1.2\t1.3\n",
			replies: slots,
		},
		{
			name:    "a boss resurrect didn't bring back",
			state:   boss,
			replies: with(map[string]any{"has-session -t =boss-p": errors.New("no session")}),
			want:    []string{"has-session -t =boss-p"},
		},
		{
			name:     "a failure is warned and returned, the sessions are still restored",
			state:    "devt\tp\t\n" + boss,
			replies:  with(map[string]any{"has-session -t =devt": "", "set-option -t =devt: @project p": "", "list-windows -t =devt:": ""}),
			adoptErr: &tmux.Error{Stderr: "can't find pane: %7", Err: errors.New("exit status 1")},
			want: slices.Concat(queried, []string{"adopt boss-p %7 %8 claude []"}, warned("boss-p: boss failed: can't find pane: %7"),
				[]string{"has-session -t =devt", "set-option -t =devt: @project p", "list-windows -t =devt:"}),
			wantErr: true,
		},
		{
			name:    "a boss with no project keeps none",
			state:   "boss-p\t\t\n" + boss,
			replies: with(map[string]any{"list-windows -t =boss-p:": ""}),
			want:    append(queried, "adopt boss-p %7 %8 claude []", "has-session -t =boss-p", "list-windows -t =boss-p:"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			restoreFixture(t, tt.state)
			replies := map[string]any{"show-option -gv default-shell": "/bin/zsh\n"}
			maps.Copy(replies, tt.replies)
			f := &fakeServer{replies: replies}
			stubEnsure(t, f, nil)
			adoptBoss = func(_ *tmux.Client, session, claude, previews, kind string, args []string, codexHome *string) error {
				call := fmt.Sprintf("adopt %s %s %s %s %v", session, claude, previews, kind, args)
				if codexHome != nil {
					call += fmt.Sprintf(" home=%q", *codexHome)
				}
				f.calls = append(f.calls, call)
				return tt.adoptErr
			}
			t.Cleanup(func() { adoptBoss = herd.Adopt })
			if err := Restore(f.client()); (err != nil) != tt.wantErr {
				t.Fatalf("Restore error = %v", err)
			}
			want := append([]string{"show-option -gv default-shell"}, tt.want...)
			if !slices.Equal(f.calls, want) {
				t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// A tmux failure bash didn't check is warned and returned, and the next session is still restored.
func TestRestoreUncheckedFailure(t *testing.T) {
	live := restoreFixture(t, "devt\tp\t\nother\tq\t\n")
	f := &fakeServer{replies: map[string]any{
		"show-option -gv default-shell":    "/bin/zsh\n",
		"has-session -t =devt":             "",
		"set-option -t =devt: @project p":  "",
		"list-windows -t =devt:":           &tmux.Error{Stderr: "can't find session: devt", Err: errors.New("exit status 1")},
		"has-session -t =other":            "",
		"set-option -t =other: @project q": "",
		"list-windows -t =other:":          tmux.FormatRow("1", "0"),
	}}
	stubEnsure(t, f, nil)
	if err := Restore(f.client()); err == nil {
		t.Fatal("Restore succeeded")
	}
	// tmux's stderr, not the argv with Query's \x1f-separated format
	if want := warned("devt: list-windows failed: can't find session: devt"); !slices.Contains(f.calls, want[0]) ||
		!slices.Contains(f.calls, want[1]) {
		t.Errorf("no warning %q for the failed list-windows: %q", want, f.calls)
	}
	if !slices.Contains(f.calls, "list-windows -t =other:") {
		t.Errorf("other session not restored: %q", f.calls)
	}
	if _, err := os.Stat(live); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("live list not removed: %v", err)
	}
}

func TestRestoreMissingLiveList(t *testing.T) {
	live := restoreFixture(t, "devt\tp\t1.1\n")
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{}
	if err := Restore(f.client()); err == nil {
		t.Fatal("Restore succeeded")
	}
	if want := warned("pre-restore hook did not run, sidebars not rebuilt"); !slices.Equal(f.calls, want) {
		t.Errorf("calls = %q, want %q", f.calls, want)
	}
}

func TestRestoreWithoutDevState(t *testing.T) {
	t.Run("no .dev file", func(t *testing.T) {
		live := restoreFixture(t, "")
		f := &fakeServer{}
		if err := Restore(f.client()); err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != 0 {
			t.Errorf("calls = %q, want none", f.calls)
		}
		if _, err := os.Stat(live); err != nil {
			t.Errorf("live list touched: %v", err)
		}
	})
	t.Run("no last link", func(t *testing.T) {
		stubHelper(t, func(string) (string, error) { return filepath.Join(t.TempDir(), "last"), nil })
		f := &fakeServer{}
		if err := Restore(f.client()); err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != 0 {
			t.Errorf("calls = %q, want none", f.calls)
		}
	})
}

func TestParseState(t *testing.T) {
	devtAgent := agentEntry{Session: "devt", Pos: "1.2", Kind: "claude", ID: "s1", Transcript: "/t/s1.jsonl", Path: "/repo"}
	tests := []struct {
		name       string
		data       string
		want       []entry
		wantAgents []agentEntry
		wantBy     []startedByEntry
		wantBosses []bossEntry
		wantStarts map[string]agent.Start
		wantWaits  []waitEntry
	}{
		{"empty", "", nil, nil, nil, nil, nil, nil},
		{"lines", "devt\tdevt\t1.1\nhidden\tproj\t\n", []entry{{"devt", "devt", "1.1"}, {"hidden", "proj", ""}}, nil, nil, nil, nil, nil},
		{"blank lines skipped", "\ndevt\tp\t2.1\n\n", []entry{{"devt", "p", "2.1"}}, nil, nil, nil, nil, nil},
		{"no trailing newline", "devt\tp\t1.1", []entry{{"devt", "p", "1.1"}}, nil, nil, nil, nil, nil},
		{"missing fields", "devt\n", []entry{{"devt", "", ""}}, nil, nil, nil, nil, nil},
		{"agent lines", "devt\tp\t1.1\n:agent\tdevt\t1.2\tclaude\ts1\t/t/s1.jsonl\t/repo\n", []entry{{"devt", "p", "1.1"}},
			[]agentEntry{devtAgent}, nil, nil, nil, nil},
		{"agent line with missing fields skipped", ":agent\tdevt\t1.2\tclaude\n", nil, nil, nil, nil, nil, nil},
		{"started-by lines", ":started_by\tw\tboss-p\n:started_by\tbad\n:started_by\to\tboss-p\toutside\n", nil, nil,
			[]startedByEntry{{"w", "boss-p", false}, {"o", "boss-p", true}}, nil, nil, nil},
		{"boss lines", ":boss\tboss-p\t1.2\t1.3\n:boss\tboss-c\t1.2\t1.3\tcodex\n:boss\tbad\t1.2\n:boss\tbad\t\t1.3\n:boss\tbad\t1.2\t1.3\tcodex\tt\t/r\t/p\tunquoted\n", nil, nil, nil,
			[]bossEntry{{Session: "boss-p", Coordinator: "1.2", Previews: "1.3"}, {Session: "boss-c", Coordinator: "1.2", Previews: "1.3", Agent: "codex"}}, nil, nil},
		{"started-with lines, one of the two maybe empty",
			":started_with\tw\tsonnet\tmedium\n:started_with\tm\topus\t\n:started_with\te\t\tlow\n:started_with\tbad\t\t\n:started_with\tbad\topus\n:started_with\t\topus\tlow\n",
			nil, nil, nil, nil, map[string]agent.Start{"w": {Model: "sonnet", Effort: "medium"}, "m": {Model: "opus"}, "e": {Effort: "low"}}, nil},
		{"wait lines", ":wait\tw\t1.2\t1700000000\tCodex limit resets\n:wait\tw\t1.2\t1700000000\n:wait\t\t1.2\t1\tx\n:wait\tw\t1.2\t\tx\n", nil, nil, nil, nil, nil,
			[]waitEntry{{"w", "1.2", "1700000000", "Codex limit resets"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, agents, by, bosses, starts, waits := parseState(tt.data)
			if !reflect.DeepEqual(got, tt.want) || !reflect.DeepEqual(agents, tt.wantAgents) || !reflect.DeepEqual(by, tt.wantBy) ||
				!reflect.DeepEqual(bosses, tt.wantBosses) || !maps.Equal(starts, tt.wantStarts) || !reflect.DeepEqual(waits, tt.wantWaits) {
				t.Errorf("parseState(%q) = %v, %v, %v, %v, %v; want %v, %v, %v, %v, %v", tt.data, got, agents, by, bosses, starts,
					tt.want, tt.wantAgents, tt.wantBy, tt.wantBosses, tt.wantStarts)
			}
		})
	}
}

func TestLivePath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	if got, err := livePath(); err != nil || got != "/state/dev/live-before-restore" {
		t.Errorf("livePath() = %q, %v", got, err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/u")
	if got, err := livePath(); err != nil || got != "/home/u/.local/state/dev/live-before-restore" {
		t.Errorf("livePath() = %q, %v", got, err)
	}
}

func TestRunHelperRefusedUnderTest(t *testing.T) {
	if _, err := runHelper("resurrect_dir"); err == nil {
		t.Fatal("runHelper ran bash under test")
	}
}

func TestSnapshotWithoutResurrect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	f := &fakeServer{}
	if err := Snapshot(f.client()); err != nil || len(f.calls) > 0 {
		t.Errorf("Snapshot = %v, calls %q; want nothing done", err, f.calls)
	}
}

// A save.sh past snapshotTimeout says so, and dies with what it started: a pane dump left behind would keep writing
// a cut snapshot.
func TestSnapshotTimeout(t *testing.T) {
	home := t.TempDir()
	pidFile := filepath.Join(home, "child.pid")
	saveScript(t, home, "sleep 30 &\necho $! > '"+pidFile+".tmp'\nmv '"+pidFile+".tmp' '"+pidFile+"'\necho dumping\nsleep 30\n")
	old := snapshotTimeout
	snapshotTimeout = time.Second
	t.Cleanup(func() { snapshotTimeout = old })
	f := &fakeServer{}
	start := time.Now()
	err := Snapshot(f.client())
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("Snapshot took %v: it waited for save.sh's child", took)
	}
	if err == nil || !strings.Contains(strings.Join(f.calls, "\n"), "save.sh timed out after 1s (no pane count: tmux list-panes -a -F #{pane_id}: unexpected command): dumping") {
		t.Errorf("Snapshot = %v, calls %q; want a timed out warning", err, f.calls)
	}
	waitGone(t, childPid(t, pidFile))
}

// A SIGTERM (the server's exit ends its run-shell job) kills save.sh's group with it, warning in no tmux: left behind,
// save.sh would outlive the lock.
func TestSnapshotSignal(t *testing.T) {
	home := t.TempDir()
	pidFile := filepath.Join(home, "child.pid")
	// exec avoids forking a second sleep after pidFile appears, which would race with SIGKILL on the group
	saveScript(t, home, "sleep 30 &\necho $! > '"+pidFile+".tmp'\nmv '"+pidFile+".tmp' '"+pidFile+"'\nexec sleep 30\n")
	f := &fakeServer{}
	done := make(chan error, 1)
	go func() { done <- Snapshot(f.client()) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("save.sh never started")
		}
	}
	child := childPid(t, pidFile)
	// Without Snapshot's handler the SIGTERM lands here, not on the test binary
	backstop := make(chan os.Signal, 1)
	signal.Notify(backstop, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(backstop) })
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "save.sh stopped by SIGTERM") || len(f.calls) != 1 {
			t.Errorf("Snapshot = %v, calls %q; want a stopped error and no warning, only the pane count", err, f.calls)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Snapshot kept waiting for save.sh after SIGTERM")
	}
	waitGone(t, child)
}

// save.sh takes about 0.6-0.9 s per pane (a ps per pane), so a save past snapshotTimeout with many panes isn't hung.
func TestSnapshotTimeoutPerPane(t *testing.T) {
	saveScript(t, t.TempDir(), "sleep 2\n")
	old := snapshotTimeout
	snapshotTimeout = time.Second
	t.Cleanup(func() { snapshotTimeout = old })
	f := &fakeServer{replies: map[string]any{"list-panes -a -F #{pane_id}": "%1\n"}}
	if err := Snapshot(f.client()); err != nil {
		t.Errorf("Snapshot = %v, calls %q; want save.sh given time for its pane", err, f.calls)
	}
}

// childPid reads the pid save.sh's child wrote to file, killed at the test's end.
func childPid(t *testing.T, file string) int {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("child pid %q", data)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// waitGone waits up to 2 s for process pid to stop running: a zombie left unreaped counts as stopped.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		_, gone := err.(*exec.ExitError)
		switch {
		case gone || err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "Z"):
			return
		case err != nil:
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("save.sh's child %d outlived it", pid)
		}
	}
}

// A failing save.sh's warning says how it ended and what it printed; a child it left holding the output dies too.
func TestSnapshotFailed(t *testing.T) {
	home := t.TempDir()
	pidFile := filepath.Join(home, "child.pid")
	saveScript(t, home, "sleep 30 &\necho $! > '"+pidFile+"'\necho boom\nexit 3\n")
	f := &fakeServer{}
	if err := Snapshot(f.client()); err == nil || !strings.Contains(strings.Join(f.calls, "\n"), "save.sh failed (exit status 3): boom") {
		t.Errorf("Snapshot = %v, calls %q; want the exit and the output", err, f.calls)
	}
	waitGone(t, childPid(t, pidFile))
}

// saveScript makes home the user's home, its tmux-resurrect save.sh running body.
func saveScript(t *testing.T, home, body string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	scripts := filepath.Join(home, ".tmux", "plugins", "tmux-resurrect", "scripts")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "save.sh"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}
