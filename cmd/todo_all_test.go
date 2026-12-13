package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func todoChecksums(t *testing.T, dir string) map[string][sha256.Size]byte {
	t.Helper()
	sums := make(map[string][sha256.Size]byte)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		sums[path] = sha256.Sum256(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sums
}

func TestTodoDiskReads(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX_PANE", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo")
	if err := os.MkdirAll(filepath.Join(dir, "checks"), 0o700); err != nil {
		t.Fatal(err)
	}
	prefix := config.ServerKey(socket) + "-"
	for file, data := range map[string]string{
		prefix + "boss-x.json":             `{"boss":"boss-x","items":[{"id":1,"text":"Saved","on":"worker"},{"id":2,"text":"Expired","on":"boss","until":1}]}`,
		prefix + "boss-empty.json":         `{"items":[]}`,
		prefix + "manager.json":            `{"items":[{"id":1,"text":"Manager task"}]}`,
		"checks/" + prefix + "boss-x.json": "{",
		prefix + "boss-other-boss-y.json":  `{"boss":"boss-y","items":[{"id":1,"text":"Other server"}]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := todoChecksums(t, dir)
	const warning = "⚠ dev todo: tmux not running: lists read from files, bosses shown as closed\n"
	for _, force := range []bool{false, true} {
		withFakeTodoTmux(t, func(args []string) (string, error) {
			if force || (args[0] != "has-session" && args[0] != "list-sessions") {
				t.Fatalf("unexpected tmux call: %v", args)
			}
			return "", &tmux.Error{Stderr: "error connecting to /tmp/test (No such file or directory)", Err: errors.New("exit 1")}
		})
		command, want := "todo", warning
		if force {
			command, want = "todo list --disk", ""
		}
		read := func(args string) (string, string, error) {
			return execute(t, "", strings.Fields(command+" "+args)...)
		}
		out, warn, err := read("--all --json")
		var rows []bossList
		if err != nil || warn != want || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 ||
			rows[0].Boss != "boss-x" || !rows[0].Closed || rows[0].Source != "disk" || rows[1].Boss != "manager" ||
			len(rows[0].Items) != 1 || rows[0].Items[0].Status != todo.StatusBossClosed {
			t.Fatalf("%s --all: %q, %q, %v", command, out, warn, err)
		}
		if out, warn, err := read("--boss boss-x"); err != nil || !strings.Contains(out, "Saved") || !strings.Contains(warn, "boss-x is closed") {
			t.Errorf("%s text: %q, %q, %v", command, out, warn, err)
		}
		if out, _, err := read("--boss boss-x --json"); err != nil || !strings.Contains(out, `"status": "boss closed"`) || !strings.Contains(out, `"source": "disk"`) {
			t.Errorf("%s JSON: %q, %v", command, out, err)
		}
		if out, _, err := read("--boss boss-empty --json"); err != nil || !strings.Contains(out, `"items": []`) {
			t.Errorf("%s empty: %q, %v", command, out, err)
		}
		if _, _, err := read("--boss boss-missing"); err == nil || err.Error() != "no list file for boss-missing" {
			t.Errorf("%s missing: %v", command, err)
		}
	}
	if !maps.Equal(before, todoChecksums(t, dir)) {
		t.Error("disk reads changed the todo files")
	}
}

func TestTodoDiskFiltersManagerAsks(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv(agent.OpenBotMarkerEnv, "")
	t.Setenv("TMUX_PANE", "%4")
	withConfig(t, "[[project]]\nname = 'x'\npath = '/tmp/x'\nbot = true\n")
	s, err := todo.BotStore("x", socket)
	if err != nil {
		t.Fatal(err)
	}
	id := addItem(t, s, todo.Item{Text: "Keep me"})
	addItem(t, s, todo.Item{Text: "Hidden ask?", Options: []string{"Yes", "No"}, For: id, Type: "draft"})
	if got := run(t, "", "todo", "--all", "--json"); !strings.Contains(got, "Hidden ask?") || !strings.Contains(got, "waits_on") {
		t.Fatalf("shell should see the ask and its link: %s", got)
	}
	t.Setenv(agent.MarkerEnv, agent.Codex)
	for _, args := range []string{"todo --all --json", "todo --all --disk --json"} {
		got := run(t, "", strings.Fields(args)...)
		if !strings.Contains(got, "Keep me") || strings.Contains(got, "Hidden ask?") || strings.Contains(got, "waits_on") {
			t.Errorf("agent pane with no coordinator lookup: %s", got)
		}
	}
}

func TestTodoDiskOnlyOnNoServer(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	t.Setenv(agent.OpenBotMarkerEnv, "")
	if out, warn, err := execute(t, "", "todo", "--all", "--json"); err != nil || out != "[]\n" || !strings.Contains(warn, "tmux not running") {
		t.Errorf("no lists: %q, %q, %v", out, warn, err)
	}
	s, err := todo.BotStore("x", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, s, todo.Item{Text: "Saved"})
	for _, args := range []string{"todo add --boss boss-x --no-details test", "todo done --boss boss-x 1", "todo --disk done --boss boss-x 1"} {
		if _, _, err := execute(t, "", strings.Fields(args)...); err == nil {
			t.Errorf("accepted %s without tmux", args)
		}
	}
	withFakeTodoTmux(t, func([]string) (string, error) {
		return "", &tmux.Error{Stderr: "error connecting to /tmp/test (Permission denied)", Err: errors.New("exit 1")}
	})
	for _, args := range []string{"todo --all", "todo --boss boss-x"} {
		if out, _, err := execute(t, "", strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), "Permission denied") || out != "" {
			t.Errorf("%s: %q, %v", args, out, err)
		}
	}
}

func TestTodoLiveGolden(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX_PANE", "")
	const socket = "/tmp/tmux-1/default"
	withFakeTodoTmux(t, func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-live", "1"), nil
		case "display-message":
			return tmux.FormatRow(socket, "boss-live", "1", "$1", "1700000000"), nil
		}
		return "", nil
	})
	for _, name := range []string{"live", "shut"} {
		s, err := todo.BotStore(name, socket)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set([]string{name}, time.Unix(1700000000, 0)); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/todo-all-v0.138.0.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := run(t, "", "todo", "--all", "--json"); got != string(want) {
		t.Errorf("live output changed from v0.138.0:\n%s", got)
	}
}

// dev todo --all --json prints each boss's list by name, a list not read as a stale row with its error and no
// items; the text lists each item after its boss.
func TestPrintAll(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-b", "1") + tmux.FormatRow("boss-a", "1"), nil
		case "display-message":
			return tmux.FormatRow("/tmp/tmux-1/default", strings.Trim(args[3], "=:"), "1", "$1", "1700000000"), nil
		}
		return "", nil
	})
	now := time.Unix(1700000000, 0)
	for _, boss := range []string{"boss-a", "boss-b"} {
		s, err := todo.ForPane(c, tmux.SessionTarget(boss))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(todo.Item{Text: boss + "'s"}, now); err != nil {
			t.Fatal(err)
		}
	}
	bad, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*boss-b.json"))
	if err := os.WriteFile(bad[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printAll(&out, io.Discard, c, true); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{`"boss":"boss-a"`, `"text":"boss-a's"`, `"boss":"boss-b","error":"list not read: `, `"items":[],"updated":0,"stale":true`} {
		if !strings.Contains(strings.Join(strings.Fields(got), ""), strings.Join(strings.Fields(want), "")) {
			t.Errorf("JSON lacks %s:\n%s", want, got)
		}
	}
	if strings.Index(got, "boss-a") > strings.Index(got, "boss-b") {
		t.Errorf("JSON not by name:\n%s", got)
	}
	out.Reset()
	if err := printAll(&out, io.Discard, c, false); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, "boss-b\t⚠ list not read: ") || !strings.Contains(text, "boss-a\t") {
		t.Errorf("text:\n%s", text)
	}
}

// --all says who is on an item, but not that a closed boss is on its own: no one is.
func TestPrintBossListDoing(t *testing.T) {
	now := time.Unix(1700000000, 0)
	items := []todo.Shown{{ID: 1, Text: "mine", Doing: &todo.Doing{}}, {ID: 2, Text: "its", On: todo.Boss, Doing: &todo.Doing{}}}
	for _, tt := range []struct {
		closed bool
		want   string
	}{
		{false, "boss-a\t1\t☐\tmine\tthe user is on it\nboss-a\t2\t☐\tits\tboss's own\tthe boss is on it\n"},
		{true, "boss-a\t1\t☐\tmine\tthe user is on it\nboss-a\t2\t☐\tits\tboss's own\n"},
	} {
		var out bytes.Buffer
		printBossList(&out, bossList{Boss: "boss-a", Closed: tt.closed, List: todo.List{Items: items}}, now)
		if out.String() != tt.want {
			t.Errorf("closed %v: %q, want %q", tt.closed, out.String(), tt.want)
		}
	}
}
