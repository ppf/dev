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
			event := `{"hook_event_name":"SessionStart","source":"startup"}`
			if args[1] == "working" {
				event = `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"boss-active #1: Keep this?"}],"answers":{"boss-active #1: Keep this?":"Keep"}}}`
			}
			cmd.Stdin = strings.NewReader(event)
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
	off := start("boss-off")
	call(off, "", 0, "state", "idle")
	for _, name := range []string{"boss-active", "boss-off"} {
		s.T("set-option", "-t", "="+name+":", "@dev_started_by", "manager")
	}
	// The user's pick on the manager's question, which only the switch keeps from being relayed
	call(manager, "", 0, "state", "working")
	refused := func(pane, want string, args ...string) {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=1", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("dev %v: %v, want %q\n%s", args, err, want, out)
		}
	}
	told := func(text string) bool {
		t.Helper()
		out, err := exec.Command("grep", "-rlF", text, filepath.Join(state, "dev", "inbox")).Output()
		return err == nil && len(out) != 0
	}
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
		if out := bot(1, "projects"); !strings.Contains(out, "projects.toml") {
			t.Fatalf("bot projects: expected config error, got %s", out)
		}
		const toBot = "asks go to OpenBot"
		refused(manager, toBot, "todo", "asking", "boss-active", "1", "--question", question)
		relay := toBot
		if broken != "" {
			// The pick's question names a project, so an invalid file refuses it first
			relay = "alias lookup"
		}
		refused(manager, relay, "todo", "answer", "boss-active", "1", "Keep", "--via", "manager", "--question", question)
		refused(manager, toBot, "todo", "answer", "boss-active", "1", "Keep", "--via", "manager", "--recommended", "--question", question, "--knew", "facts", "--why", "obvious", "--basis", "plan", "--unless", "changed")
		refused(active, "give it --type", "todo", "ask", "Untyped?", "--option", "Yes", "--option", "No")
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
	call(off, "", 0, "todo", "ask", "Still the manager's?", "--option", "Yes", "--option", "No")
	call("", "", 0, "todo", "answer", "boss-off", "1", "Yes", "--question", "Still the manager's?")
	if !told("Still the manager's? (options: ") || told("Keep working during an outage? (options: ") {
		t.Fatal("during the outage the manager was told of an ask that goes to OpenBot, or not of another project's")
	}
	if !told(`#1 ☑ answered: \"Still the manager's?\"`) || told(`#1 ☑ answered: \"`+question+`\"`) {
		t.Fatal("during the outage the manager was told of the answer to an ask that goes to OpenBot, or not of another project's")
	}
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
