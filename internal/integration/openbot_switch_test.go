//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/openbot"
)

func TestOpenBotPrivateSwitch(t *testing.T) {
	dir := t.TempDir()
	state, config := filepath.Join(dir, "state"), filepath.Join(dir, "config")
	path := filepath.Join(config, "dev", "projects.toml")
	entry := func(name string) string {
		return fmt.Sprintf("[[project]]\nname = %q\npath = %q\n", name, filepath.Join(dir, name))
	}
	good := "bot_all = true\n" + entry("active") + entry("closed") + entry("fresh") + entry("off") + "bot = false\n"
	writeFile(t, path, good)
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+shellQuote(filepath.Join(dir, "resurrect"))+"\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+config)
	claudeBin := sleeper(t, "claude")
	start := func(name string) string {
		t.Helper()
		s.T("new-session", "-d", "-s", name, claudeBin, "600")
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane := s.T("display", "-p", "-t", "="+name+":", "#{pane_id}")
		s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
		return pane
	}
	active, closed, manager := start("boss-active"), start("boss-closed"), start("manager")
	call := func(pane, bot string, want int, args ...string) string {
		t.Helper()
		claude := ""
		if pane != "" {
			claude = "1"
		}
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE="+claude, "DEV_AGENT=", "OPENBOT_AGENT_PROCESS="+bot)
		if args[0] == "state" {
			cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart","source":"startup"}`)
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("dev %v: want exit %d, got %v\nstdout %s\nstderr %s", args, want, err, out, stderr.String())
		}
		return string(out)
	}
	bot := func(want int, args ...string) string {
		t.Helper()
		return call("", "1", want, append([]string{"bot"}, args...)...)
	}
	check(t, "unopened status", bot(0, "status", "fresh"), "{\"bot\":true,\"boss\":\"boss-fresh\",\"tail\":0}\n")
	check(t, "unopened events", bot(0, "events", "fresh", "--after", "9"), "{\"events\":[],\"next_after\":9}\n")
	check(t, "opt-out status", bot(0, "status", "off"), "{\"bot\":false}\n")
	bot(3, "events", "off", "--after", "0")
	if _, err := os.Stat(filepath.Join(state, "dev")); !os.IsNotExist(err) {
		t.Fatalf("reads of unopened and off projects created state: %v", err)
	}

	for _, pane := range []string{active, closed, manager} {
		call(pane, "", 0, "state", "idle")
	}
	ask := func(pane, question string) {
		t.Helper()
		call(pane, "", 0, "todo", "ask", question, "--type", "taste", "--option", "Keep (Recommended)", "--option", "Drop")
	}
	const question = "Keep this?"
	ask(active, question)
	ask(closed, question)
	s.T("kill-session", "-t", "=boss-closed:")
	for _, name := range []string{"active", "closed"} {
		check(t, name+" status", bot(0, "status", name), fmt.Sprintf("{\"bot\":true,\"boss\":\"boss-%s\",\"tail\":1}\n", name))
	}
	bot(3, "status", "later")
	writeFile(t, path, good+entry("later"))
	check(t, "new config entry without restarting", bot(0, "status", "later"), "{\"bot\":true,\"boss\":\"boss-later\",\"tail\":0}\n")
	later := start("boss-later")
	call(later, "", 0, "state", "idle")
	ask(later, "Added later?")
	check(t, "new project's first event", bot(0, "status", "later"), "{\"bot\":true,\"boss\":\"boss-later\",\"tail\":1}\n")
	t.Log("private tmux: running and closed bosses report tail 1, unopened project reports tail 0 without writes, opt-out stays off, and a new project enrols without restart")

	for _, broken := range []string{
		"",
		strings.Replace(good, entry("active"), entry("active")+"bot = false\n", 1) + "[[project]]\nname = 'invalid'\n",
	} {
		if broken == "" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		} else {
			writeFile(t, path, broken)
		}
		for _, name := range []string{"active", "closed"} {
			for _, args := range [][]string{
				{"status", name},
				{"events", name, "--after", "0"},
				{"relay", name, "--ask", "example", "--rev", "1", "--pick", "Keep", "--quote", "Keep it"},
				{"message", name, "--text", "Hello", "--request-id", "message"},
				{"reply", name, "m1", "--text", "Hello", "--request-id", "reply"},
			} {
				out := bot(1, args...)
				if !strings.Contains(out, `"committed":null`) || !strings.Contains(out, "projects.toml") {
					t.Fatalf("bot %v: expected config error, got %s", args, out)
				}
			}
		}
	}
	if out := call(manager, "", 0, "todo", "--all", "--json"); strings.Contains(out, question) {
		t.Fatalf("manager still sees OpenBot asks during config failure: %s", out)
	}
	if out := call("", "", 0, "todo", "--all", "--json"); strings.Count(out, question) != 2 {
		t.Fatalf("user cannot see both asks: %s", out)
	}
	for _, name := range []string{"active", "closed"} {
		call("", "", 0, "todo", "answer", "boss-"+name, "1", "Keep", "--question", question)
	}
	ask(active, "Keep working during an outage?")
	writeFile(t, path, good)
	for _, name := range []string{"active", "closed"} {
		out := bot(0, "events", name, "--after", "1")
		var page struct {
			Events []openbot.Event `json:"events"`
		}
		want := 1
		if name == "active" {
			want = 2
		}
		if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Events) != want ||
			page.Events[0].Project != name || page.Events[0].Type != "answer" || page.Events[0].Seq != 2 ||
			!strings.Contains(string(page.Events[0].Data), "Keep") {
			t.Fatalf("%s's recovered answer: %s (%v)", name, out, err)
		}
		if name == "active" && page.Events[1].Type != "ask" {
			t.Fatalf("boss's continued list write: %s", out)
		}
		check(t, name+" post-repair page", bot(0, "events", name, "--after", fmt.Sprint(want+1)),
			fmt.Sprintf("{\"events\":[],\"next_after\":%d}\n", want+1))
	}
	t.Log("private tmux: five bot commands exit 1 for both enrolled projects with missing or invalid config, the user answers both asks, the running boss writes another ask, and both answer rows publish once")
}
