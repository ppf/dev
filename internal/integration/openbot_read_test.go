//go:build integration

package integration

import (
	"crypto/sha256"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestOpenBotPrivateReads(t *testing.T) {
	dir := t.TempDir()
	state, config := filepath.Join(dir, "state"), filepath.Join(dir, "config")
	writeFile(t, filepath.Join(config, "dev", "projects.toml"), `[[project]]
name = "alpha"
path = "/tmp/example-alpha"
bot = false
`)
	t.Setenv("XDG_STATE_HOME", state)
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+
		shellQuote(filepath.Join(dir, "resurrect"))+"\n", "DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+config)
	target := tmux.SessionTarget("boss-alpha")
	script := filepath.Join(dir, "boss.sh")
	writeFile(t, script, stubBoss)
	s.T("new-session", "-d", "-s", "boss-alpha", "-c", dir, "bash", script, "Example pane text", filepath.Join(dir, "input.log"))
	s.T("set-option", "-t", target, "@dev_herd", "1")
	pane := s.T("display", "-p", "-t", target, "#{pane_id}")
	s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
	waitFor(t, "synthetic boss screen", func() bool {
		return strings.Contains(s.T("capture-pane", "-p", "-t", pane), "Example pane text")
	})
	s.T("set-option", "-p", "-t", pane, "@agent_cmd", s.T("display", "-p", "-t", pane, "#{pane_current_command}"))
	plainPane := s.T("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "plain", "-c", dir, "bash", script, "Non-agent pane text", filepath.Join(dir, "plain-input.log"))

	markerKey := "OPENBOT_AGENT_PROCESS" // the bot marker call sets
	call := func(t *testing.T, mark, from string, code int, want string, args ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		env := []string{"TMUX_PANE=" + from, "OPENBOT_AGENT_PROCESS=", "DEV_BOT_PROCESS=", markerKey + "=" + mark, "CLAUDECODE=", "DEV_AGENT=", "CODEX_HOME=" + filepath.Join(dir, "codex")}
		if args[0] == "limits" {
			env = append(env, "PATH=/usr/bin:/bin") // no real accounts or quota probes in this fixture
		}
		cmd.Env = s.scriptEnv(env...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Fatalf("dev %v: want exit %d, got %v\nstdout %s\nstderr %s", args, code, err, out, stderr.String())
		}
		got := string(out)
		if !strings.Contains(got+stderr.String(), want) || code == 3 && got != "" {
			t.Fatalf("dev %v: stdout %q, stderr %q, want %q", args, got, stderr.String(), want)
		}
		return got
	}
	call(t, "", "", 0, "added 1", "todo", "add", "--boss", "boss-alpha", "--no-details", "Example task")
	socket := s.socketPath()
	store, err := inbox.OpenMessages(socket)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	desktop, err := todo.Desktop("local_alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := desktop.Set([]string{"Desktop example"}, now); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		from, to, text string
		days           int
	}{
		{"boss-beta", "boss-gamma", "Expired example", -8},
		{"boss-beta", "boss-alpha", "Boss thread", -6},
		{"boss-beta", "boss-gamma", "Other thread", -6},
	} {
		if _, err := store.Post(row.from, row.to, row.text, false, now.AddDate(0, 0, row.days)); err != nil {
			t.Fatal(err)
		}
	}
	boss, err := inbox.Recipient(s.tmux, "boss-alpha")
	if err != nil {
		t.Fatal(err)
	}
	if added, err := boss.Box.Add(inbox.Note{Kind: inbox.Message, Worker: "boss-beta", Text: "Boss thread", Key: "m2"}, now); err != nil || !added {
		t.Fatalf("seed unread message: added %v, error %v", added, err)
	}
	before := botReadState(t, state)
	messages := call(t, "", pane, 0, "Boss thread", "agent", "messages", "--json")
	if strings.Contains(messages, "Other thread") {
		t.Fatalf("unmarked boss sees unrelated messages: %s", messages)
	}
	assertState := func(t *testing.T) {
		t.Helper()
		if after := botReadState(t, state); !maps.Equal(before, after) {
			t.Errorf("state files changed:\nbefore %x\nafter  %x", before, after)
		}
	}
	assertState(t)
	for _, row := range []struct {
		from string
		args []string
	}{
		{"", []string{"agent", "messages", "--json"}},
		{pane, []string{"agent", "messages", "--json"}},
		{"%999999", []string{"agent", "messages", "--json"}},
		{pane, []string{"agent", "messages"}},
	} {
		for _, markerKey = range []string{"OPENBOT_AGENT_PROCESS", "DEV_BOT_PROCESS"} {
			messages := call(t, "1", row.from, 0, "Other thread", row.args...)
			if !strings.Contains(messages, "Boss thread") || strings.Contains(messages, "Expired example") {
				t.Fatalf("%s: dev %v from pane %q: %s", markerKey, row.args, row.from, messages)
			}
			assertState(t)
		}
	}
	markerKey = "OPENBOT_AGENT_PROCESS"
	for _, row := range []struct {
		args []string
		want string
	}{
		{[]string{"agent", "list", "--json"}, "boss-alpha"},
		{[]string{"agent", "get", "boss-alpha", "--json"}, pane},
		{[]string{"agent", "read", "boss-alpha", "--lines=8"}, "Example pane text"},
		{[]string{"todo", "--all", "--json"}, "Example task"},
		{[]string{"todo", "--boss=boss-alpha", "--json"}, "Example task"},
		{[]string{"todo", "list", "--all", "--json"}, "Example task"},
		{[]string{"todo", "--boss=boss-alpha", "list", "--json"}, "Example task"},
		{[]string{"todo", "--all"}, "Example task"},
		{[]string{"todo", "--boss=boss-alpha"}, "Example task"},
		{[]string{"todo", "list", "--all"}, "Example task"},
		{[]string{"todo", "list", "--boss=boss-alpha"}, "Example task"},
		{[]string{"todo", "show", "boss-alpha", "1", "--print", "--question=Example task"}, "Example task"},
	} {
		t.Run(strings.Join(row.args, " "), func(t *testing.T) {
			call(t, "1", pane, 0, row.want, row.args...)
			assertState(t)
		})
	}
	for _, row := range []struct {
		args []string
		want string
	}{
		{[]string{"todo", "show", "local_alpha", "1", "--print"}, "local_alpha has no to do list"},
		{[]string{"agent", "get", plainPane, "--json"}, "is not an agent pane"},
		{[]string{"agent", "read", plainPane, "--lines=8"}, "is not an agent pane"},
	} {
		t.Run(strings.Join(row.args, " "), func(t *testing.T) {
			if out := call(t, "1", pane, 1, row.want, row.args...); out != "" {
				t.Errorf("unexpected stdout: %q", out)
			}
			assertState(t)
		})
	}
	for _, args := range [][]string{
		{"agent", "prompt", "boss-alpha", "Example"},
		{"agent", "send-keys", "boss-alpha", "Enter"},
		{"todo", "add", "--boss=boss-alpha", "Another task"},
		{"todo", "answer", "boss-alpha", "1", "Yes"},
		{"boss", "alpha", "--background"},
	} {
		call(t, "1", pane, 3, "bot callers may only use dev bot", args...)
		assertState(t)
	}

	call(t, "", "", 0, "Example task", "todo", "show", "boss-alpha", "1")
	call(t, "", "", 0, "[]", "agent", "list", "--mine", "--boss=boss-alpha", "--json")
	call(t, "", "", 0, "alpha", "list")
	assertState(t)
	// Limits can write its quota cache, so run it after the read-only assertions.
	call(t, "1", pane, 0, "\"name\"", "limits", "--json")
}

func botReadState(t *testing.T, dir string) map[string][sha256.Size]byte {
	t.Helper()
	hashes := map[string][sha256.Size]byte{}
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".lock") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		hashes[strings.TrimPrefix(path, dir+string(os.PathSeparator))] = sha256.Sum256(data)
		return nil
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return hashes
}
