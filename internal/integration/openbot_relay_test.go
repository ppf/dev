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

func TestOpenBotPrivateRelay(t *testing.T) {
	tmp := t.TempDir()
	state, config := filepath.Join(tmp, "state"), filepath.Join(tmp, "config")
	setBot := func(on bool) {
		t.Helper()
		var projects strings.Builder
		for _, name := range []string{"trial", "other"} {
			fmt.Fprintf(&projects, "[[project]]\nname = %q\npath = %q\nbot = %t\n", name, filepath.Join(tmp, name), on)
		}
		writeFile(t, filepath.Join(config, "dev", "projects.toml"), projects.String())
	}
	setBot(true)
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+shellQuote(filepath.Join(tmp, "resurrect"))+"\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+config)
	call := func(pane, claude, bot, input string, code int, args ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE="+claude, "DEV_AGENT=", "OPENBOT_AGENT_PROCESS="+bot)
		cmd.Stdin = strings.NewReader(input)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Fatalf("dev %v: want exit %d, got %v\n%s\n%s", args, code, err, out, stderr.String())
		}
		return string(out)
	}
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	start := func(name string) string {
		t.Helper()
		s.T("new-session", "-d", "-s", name, "bash", script, "", filepath.Join(tmp, name+".log"))
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane := s.T("display", "-p", "-t", "="+name+":", "#{pane_id}")
		s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
		waitFor(t, name+"'s input", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", pane), "Try") })
		return pane
	}
	told := func(name, text string) int {
		data, err := os.ReadFile(filepath.Join(tmp, name+".log"))
		if err != nil {
			return 0
		}
		return strings.Count(string(data), text)
	}
	trial, other, manager := start("boss-trial"), start("boss-other"), start("manager")
	for _, pane := range []string{trial, other, manager} {
		call(pane, "1", "", `{"hook_event_name":"SessionStart"}`, 0, "state", "idle")
	}
	ask := func(pane, project, question string) openbot.Event {
		t.Helper()
		call(pane, "1", "", "", 0, "todo", "ask", question, "--type", "local_check", "--option", "Run (Recommended)", "--option", "Wait")
		var page struct {
			Events []openbot.Event `json:"events"`
		}
		if err := json.Unmarshal([]byte(call("", "", "1", "", 0, "bot", "events", project, "--after", "0")), &page); err != nil {
			t.Fatal(err)
		}
		return page.Events[len(page.Events)-1]
	}
	relay := func(project string, e openbot.Event, quote string) []string {
		return []string{"bot", "relay", project, "--ask", e.AskKey, "--rev", fmt.Sprint(e.Rev), "--pick", "Run", "--quote", quote}
	}

	one, two := ask(trial, "trial", "Run checks?"), ask(other, "other", "Run checks?")
	call(manager, "1", "", "", 1, "todo", "answer", "boss-trial", "1", "Run", "--via", "manager", "--recommended", "--question", "Run checks?", "--why", "cheap")
	check(t, "a stale revision", call("", "", "1", "", 3, "bot", "relay", "trial", "--ask", one.AskKey, "--rev", "9", "--pick", "Run", "--quote", "Yes"),
		"{\"error\":\"stale ask\",\"committed\":false}\n")
	const queued = "{\"seq\":2,\"delivery\":\"queued\"}\n"
	for range 2 {
		check(t, "relay", call("", "", "1", "", 0, relay("trial", one, "Yes, run it")...), queued)
		check(t, "the other project's relay", call("", "", "1", "Go\n", 0, relay("other", two, "-")...), queued)
	}
	const note = `you answered #1 "Run checks?" via OpenBot ("Yes, run it"): Run`
	waitFor(t, "the boss's note", func() bool { return told("boss-trial", note) != 0 })
	waitFor(t, "the other boss's note", func() bool { return told("boss-other", `via OpenBot ("Go"): Run`) != 0 })
	if told("boss-trial", "via OpenBot") != 1 || told("boss-other", "via OpenBot") != 1 {
		t.Fatal("a retried relay reached its boss twice")
	}

	again := ask(trial, "trial", "Run again?")
	call("", "", "", "", 0, "todo", "answer", "boss-trial", "2", "Wait", "--question", "Run again?")
	check(t, "the user was first", call("", "", "1", "", 3, relay("trial", again, "Yes")...), "{\"error\":\"stale ask\",\"committed\":false}\n")

	closed := ask(trial, "trial", "While closed?")
	s.T("kill-session", "-t", "=boss-trial:")
	for range 2 {
		check(t, "relay to a closed boss", call("", "", "1", "", 0, relay("trial", closed, "Run it later")...), "{\"seq\":6,\"delivery\":\"queued\"}\n")
	}
	setBot(false)
	if out := call("", "", "1", "", 3, relay("trial", closed, "Run it later")...); !strings.Contains(out, "OpenBot is off") {
		t.Fatalf("relay with the bot off: %s", out)
	}
	trial = start("boss-trial")
	call(trial, "1", "", `{"hook_event_name":"SessionStart","source":"startup"}`, 0, "state", "idle")
	out := call(trial, "1", "", `{"hook_event_name":"UserPromptSubmit","prompt":"hello"}`, 0, "state", "working")
	if strings.Count(out, "Run it later")+told("boss-trial", "Run it later") != 1 {
		t.Fatalf("the reopened boss's note, with the bot off since: %s", out)
	}
	if out := call(trial, "1", "", `{"hook_event_name":"UserPromptSubmit","prompt":"more"}`, 0, "state", "working"); strings.Contains(out, "Run it later") {
		t.Fatalf("the note came twice: %s", out)
	}
	t.Log("private tmux: two projects' relays, retries, stale asks, a closed boss told once after the switch-off")
}
