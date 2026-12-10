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
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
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
	call(manager, "1", "", "", 1, "todo", "answer", "boss-trial", "1", "Run", "--via", "manager", "--recommended", "--question", "Run checks?", "--knew", "facts", "--why", "cheap", "--basis", "plan", "--unless", "changed")
	check(t, "a stale revision", call("", "", "1", "", 3, "bot", "relay", "trial", "--ask", one.AskKey, "--rev", "9", "--pick", "Run", "--quote", "Yes"),
		"{\"error\":\"stale ask\",\"committed\":false}\n")
	const queued = "{\"seq\":2,\"delivery\":\"queued\"}\n"
	for range 2 {
		check(t, "relay", call("", "", "1", "", 0, relay("trial", one, "Yes, run it")...), queued)
		check(t, "the other project's relay", call("", "", "1", "Go\n", 0, relay("other", two, "-")...), queued)
	}
	const note = `you answered #1 "Run checks?" via OpenBot ("Yes, run it"): "Run"`
	waitFor(t, "the boss's note", func() bool { return told("boss-trial", note) != 0 })
	waitFor(t, "the other boss's note", func() bool { return told("boss-other", `via OpenBot ("Go\n"): "Run"`) != 0 })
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

	setBot(true)
	off := ask(other, "other", "Inbox off?")
	s.T("set-option", "-t", "=boss-other:", "@dev_boss_inbox", "off")
	if out := call("", "", "1", "", 3, relay("other", off, "Inbox words")...); !strings.Contains(out, "its inbox off") || !strings.Contains(out, `"committed":false`) {
		t.Fatalf("relay to a boss with its inbox off: %s", out)
	}
	s.T("set-option", "-u", "-t", "=boss-other:", "@dev_boss_inbox")
	receipt := call("", "", "1", "", 0, relay("other", off, "Inbox words")...)
	if !strings.Contains(receipt, `"delivery":"queued"`) {
		t.Fatalf("relay with the inbox on again: %s", receipt)
	}
	heard := func() int {
		t.Helper()
		out := call(other, "1", "", `{"hook_event_name":"UserPromptSubmit","prompt":"more"}`, 0, "state", "working")
		return strings.Count(out, "Inbox words") + told("boss-other", "Inbox words")
	}
	if n := heard(); n != 1 {
		t.Fatalf("the boss heard the relay %d times with its inbox on again", n)
	}

	// An old dev's write drops what it doesn't know, first from the list, then from the inbox too
	forget := func(files, key string) {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(state, "dev", files))
		if err != nil {
			t.Fatal(err)
		}
		dropped := false
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var file map[string]json.RawMessage
			if err := json.Unmarshal(data, &file); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if file[key] == nil {
				continue
			}
			delete(file, key)
			if data, err = json.Marshal(file); err != nil {
				t.Fatal(err)
			}
			writeFile(t, path, string(data))
			dropped = true
		}
		if !dropped {
			t.Fatalf("no %s in %v", key, paths)
		}
	}
	forget("todo/*boss-other.json", "openbot")
	check(t, "the inbox still knows the relay", call("", "", "1", "", 0, relay("other", off, "Inbox words")...), receipt)
	forget("inbox/*.json", "relayed")
	check(t, "neither knows the relay", call("", "", "1", "", 0, relay("other", off, "Inbox words")...),
		strings.Replace(receipt, "queued", "unknown", 1))
	if heard() != 0 {
		t.Fatal("a second note after an old dev's write")
	}

	// The manager's refused relay leaves the user's pick unspent
	ask(trial, "trial", "Unspent?")
	asked := time.Now().Unix()
	waitFor(t, "dialog after the ask", func() bool { return time.Now().Unix() > asked })
	setBot(false)
	call(manager, "1", "", "", 0, "todo", "asking", "boss-trial", "4", "--question", "Unspent?")
	call(manager, "1", "", `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"boss-trial #4: Unspent?"}],"answers":{"boss-trial #4: Unspent?":"Wait"}}}`, 0, "state", "working")
	viaManager := []string{"todo", "answer", "boss-trial", "4", "Wait", "--via", "manager", "--question", "Unspent?"}
	setBot(true)
	call(manager, "1", "", "", 1, viaManager...)
	setBot(false)
	call(manager, "1", "", "", 0, viaManager...)

	// A notice queued for the manager before the switch, and its mark on the ask, go with it
	s.T("set-option", "-t", "=boss-trial:", "@dev_started_by", "manager")
	call(trial, "1", "", "", 0, "todo", "ask", "Before the switch?", "--option", "Yes", "--option", "No")
	call(trial, "1", "", "", 0, "todo", "add", "Check display (options: dark mode)", "--no-details")
	call(manager, "1", "", "", 0, "todo", "asking", "boss-trial", "5", "--question", "Before the switch?")
	queuedNote := func(text string) bool {
		t.Helper()
		out, err := exec.Command("grep", "-rlF", text, filepath.Join(state, "dev", "inbox")).Output()
		return err == nil && len(out) != 0
	}
	marked := func() bool {
		t.Helper()
		return strings.Contains(strings.ReplaceAll(call("", "", "", "", 0, "todo", "--all", "--json"), " ", ""), `"asking":true`)
	}
	if !queuedNote("Before the switch? (options: ") || !marked() {
		t.Fatal("bot off: the manager wasn't told of the ask, or its mark doesn't show")
	}
	setBot(true)
	if marked() {
		t.Fatal("the manager's mark still shows with the bot on")
	}
	if out := call(manager, "1", "", `{"hook_event_name":"UserPromptSubmit","prompt":"go on"}`, 0, "state", "working"); strings.Contains(out, "Before the switch?") || !strings.Contains(out, "Check display (options: dark mode)") {
		t.Fatalf("the manager's notes after the switch: %s", out)
	}

	// A boss above that isn't the manager hears of the answer once
	s.T("set-option", "-t", "=boss-other:", "@dev_started_by", "boss-trial")
	above := ask(other, "other", "Tell above?")
	for range 2 {
		call("", "", "1", "", 0, relay("other", above, strings.Repeat("Long words ", 30))...)
	}
	const aboveNote = `☑ answered: "Tell above?": Run`
	heardAbove := strings.ReplaceAll(call(trial, "1", "", `{"hook_event_name":"UserPromptSubmit","prompt":"more"}`, 0, "state", "working"), `\"`, `"`)
	if n := strings.Count(heardAbove, aboveNote) + told("boss-trial", aboveNote); n != 1 {
		t.Fatalf("the boss above heard of the answer %d times: %s", n, heardAbove)
	}

	// The answer is in, the boss's inbox can't be written: a round of the previews delivers it, the bot off by then
	failed := ask(other, "other", "Inbox broken?")
	inboxes := filepath.Join(state, "dev", "inbox")
	if err := os.Chmod(inboxes, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(inboxes, 0o700) })
	out = call("", "", "1", "", 1, relay("other", failed, "Broken words")...)
	if err := os.Chmod(inboxes, 0o700); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"committed":true`) || !strings.Contains(out, `"seq":`) || strings.Contains(out, "delivery") {
		t.Fatalf("relay with a broken inbox: %s", out)
	}
	setBot(false)
	t.Setenv("XDG_STATE_HOME", state) // Watch runs in this process
	t.Setenv("XDG_CONFIG_HOME", config)
	if queuedNote("Broken words") {
		t.Fatal("the failed inbox write left the note")
	}
	if err := inbox.Watch(s.tmux, control.RealClock, other); err != nil {
		t.Fatal(err)
	}
	if !queuedNote("Broken words") && told("boss-other", "Broken words") != 1 {
		t.Fatal("a watch didn't deliver the committed answer")
	}
	t.Log("private tmux: two projects' relays, retries, stale asks, a closed boss told once after the switch-off, inbox off or broken, an old dev's write, an unspent pick, a notice from before the switch")
}
