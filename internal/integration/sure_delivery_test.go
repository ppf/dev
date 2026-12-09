//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// An answer and the manager's message reach a boss killed before it read them in its next session, once, also when a
// hook died printing them.
func TestSureDelivery(t *testing.T) {
	tmp := t.TempDir()
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+shellQuote(filepath.Join(tmp, "resurrect"))+"\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+filepath.Join(tmp, "state"), "XDG_CONFIG_HOME="+filepath.Join(tmp, "config"))
	command := func(pane, claude, input string, args ...string) *exec.Cmd {
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE="+claude, "DEV_AGENT=")
		cmd.Stdin = strings.NewReader(input)
		return cmd
	}
	call := func(pane, claude, input string, args ...string) string {
		t.Helper()
		out, err := command(pane, claude, input, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("dev %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	// A draft in the boss's box keeps dev from pasting: its notes wait for its hooks
	start := func(name, draft string) string {
		t.Helper()
		s.T("new-session", "-d", "-s", name, "bash", script, draft, filepath.Join(tmp, name+".log"))
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane := s.T("display", "-p", "-t", "="+name+":", "#{pane_id}")
		s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
		waitFor(t, name+"'s input", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", pane), "❯") })
		call(pane, "1", `{"hook_event_name":"SessionStart","source":"startup"}`, "state", "idle")
		return pane
	}
	restart := func(draft string) string {
		t.Helper()
		s.T("kill-session", "-t", "=boss-app:")
		return start("boss-app", draft)
	}
	prompt := func(pane string) string {
		t.Helper()
		return call(pane, "1", `{"hook_event_name":"UserPromptSubmit","prompt":"hello"}`, "state", "working")
	}
	manager, boss := start("manager", ""), start("boss-app", "half a thought")
	const answer, message = `"Run checks?": Run`, "the checks moved"
	once := func(what, out string, answers, messages int) {
		t.Helper()
		out = strings.ReplaceAll(out, `\"`, `"`)
		if a, m := strings.Count(out, answer), strings.Count(out, message); a != answers || m != messages {
			t.Fatalf("%s: the answer %d times, the message %d; want %d, %d\n%s", what, a, m, answers, messages, out)
		}
	}
	settle := func(question string) {
		t.Helper()
		out := call(boss, "1", "", "todo", "ask", question, "--option", "Run (Recommended)", "--option", "Wait")
		id := regexp.MustCompile(`\d+`).FindString(out)
		call("", "", "", "todo", "answer", "boss-app", id, "Run", "--question", question)
	}
	sent := 0
	send := func() {
		t.Helper()
		sent++
		settle("Run checks?")
		args := []string{"agent", "message", "boss-app", fmt.Sprint(message, " ", sent), "--kind", "question"}
		if sent > 1 {
			args = append(args, "--fyi")
		}
		call(manager, "1", "", args...)
	}

	send()
	boss = restart("half a thought")
	once("after a kill", prompt(boss), 1, 1)
	once("the next prompt", prompt(boss), 0, 0)
	boss = restart("half a thought")
	once("a session after it was read", prompt(boss), 0, 0)

	send()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	dead := command(boss, "1", `{"hook_event_name":"UserPromptSubmit","prompt":"hello"}`, "state", "working")
	dead.Stdout = w
	if err := dead.Run(); err == nil {
		t.Fatal("printed to a closed pipe")
	}
	once("after a hook that died printing", prompt(boss), 1, 1)
	once("the prompt after it", prompt(boss), 0, 0)

	// Dead printing, then the boss killed: its next session, whose empty box takes a paste
	send()
	dead = command(boss, "1", `{"hook_event_name":"Stop"}`, "state", "idle")
	dead.Stdout = w
	if err := dead.Run(); err == nil {
		t.Fatal("printed to a closed pipe")
	}
	boss = restart("")
	settle("Tag it?")
	pasted := func() string {
		data, _ := os.ReadFile(filepath.Join(tmp, "boss-app.log"))
		return string(data)
	}
	waitFor(t, "the paste", func() bool { return strings.Contains(pasted(), "Tag it?") })
	once("held at the kill", pasted(), 1, 1)
	once("the prompt after the paste", prompt(boss), 0, 0)
	if files, err := filepath.Glob(filepath.Join(tmp, "state", "dev", "inbox", "pending-*.json")); err != nil || len(files) != 0 {
		t.Errorf("received notes still kept: %v, %v", files, err)
	}
}
