//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
)

// A boss messages the manager, whose plain reply closes the thread: each message reaches the other's inbox as one
// pasted line, sender and thread stamped by dev. A plain pane can't send, nobody replies after a closing reply, the
// manager can't --more in a boss's thread, --done is still accepted, --more keeps a thread open, and outside a boss
// dev agent messages lists every thread.
func TestBossMessages(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state")) // inbox.Here runs in this process
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(tmp, "state"))
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	dev := func(pane string, argv ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return string(out), &exec.ExitError{Stderr: []byte(stderr.String())}
		}
		return string(out), nil
	}
	refused := func(pane, want string, argv ...string) {
		t.Helper()
		_, err := dev(pane, argv...)
		if e, ok := err.(*exec.ExitError); !ok || !strings.Contains(string(e.Stderr), want) {
			t.Errorf("❌ dev %s: %v, want refused with %q", strings.Join(argv, " "), err, want)
		}
	}
	logOf := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(tmp, name+".log"))
		return string(data)
	}
	pane := map[string]string{}
	for _, boss := range []string{"boss-a", inbox.Manager} {
		s.T("new-session", "-d", "-s", boss, "bash", script, "", filepath.Join(tmp, boss+".log"))
		s.T("set-option", "-t", "="+boss+":", "@dev_herd", "1")
		pane[boss] = s.T("display", "-t", "="+boss+":", "-p", "#{pane_id}")
		cmd := exec.Command(devBin, "state", "idle")
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane[boss])
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("❌ register %s: %v %s", boss, err, out)
		}
	}
	s.T("new-session", "-d", "-s", "plain", "sleep 600")
	pane["plain"] = s.T("display", "-t", "=plain:", "-p", "#{pane_id}")
	waitFor(t, "stub boxes drawn", func() bool {
		return strings.Contains(s.T("capture-pane", "-p", "-t", pane["boss-a"]), "Try") &&
			strings.Contains(s.T("capture-pane", "-p", "-t", pane[inbox.Manager]), "Try")
	})

	split := s.T("split-window", "-d", "-t", "=boss-a:", "-P", "-F", "#{pane_id}", "sleep 600")
	refused(split, "is not boss-a's coordinator", "agent", "message", inbox.Manager, "hi")
	refused(pane["plain"], "plain is not a boss session", "agent", "message", "boss-a", "hi")
	refused("", "run it in a boss's coordinator pane", "agent", "message", "boss-a", "hi")
	refused(pane["boss-a"], "plain is not a boss session", "agent", "message", "plain", "hi")
	refused(pane["boss-a"], "no session nobody", "agent", "message", "nobody", "hi")
	refused(pane["boss-a"], "unknown flag: --boss", "agent", "message", "manager", "hi", "--boss", "boss-a")

	out, err := dev(pane["boss-a"], "agent", "message", inbox.Manager, "Is 0.57.0 out?")
	check(t, "message sent", out, "m1 sent to manager\n")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "manager gets the message", func() bool {
		return strings.Contains(logOf(inbox.Manager), "- message m1 from boss-a: Is 0.57.0 out?\n")
	})

	refused(pane[inbox.Manager], "reply without --more", "agent", "reply", "m1", "Checking", "--more", "--kind", "question")
	out, err = dev(pane[inbox.Manager], "agent", "reply", "m1", "Not yet", "--kind", "question")
	check(t, "reply sent", out, "m2 received by boss-a\n")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "boss-a gets the reply", func() bool {
		return strings.Contains(logOf("boss-a"), "- message m2 from manager (thread m1, reply to m1, done: the thread is closed): Not yet\n")
	})
	refused(pane["boss-a"], "thread m1 was closed by a reply", "agent", "reply", "m2", "ok")

	// --done is still accepted
	if _, err := dev(pane["boss-a"], "agent", "message", inbox.Manager, "And 0.58.0?"); err != nil {
		t.Fatal(err)
	}
	if out, err := dev(pane[inbox.Manager], "agent", "reply", "m3", "Not yet", "--done", "--kind", "question"); err != nil {
		t.Fatalf("reply --done: %s, %v", out, err)
	}
	// --more keeps a thread open
	if out, err := dev(pane[inbox.Manager], "agent", "message", "boss-a", "Which branch?", "--kind", "question"); err != nil {
		t.Fatalf("manager's message: %s, %v", out, err)
	}
	if out, err := dev(pane["boss-a"], "agent", "reply", "m5", "Checking", "--more"); err != nil {
		t.Fatalf("reply --more: %s, %v", out, err)
	}

	// Addressed by its session id, a message is stored under the boss's name
	id := s.T("display", "-t", "=boss-a:", "-p", "#{session_id}")
	if out, err := dev(pane[inbox.Manager], "agent", "message", id, "By id", "--kind", "question"); err != nil || !strings.HasPrefix(out, "m7 received by boss-a") {
		t.Errorf("❌ message by session id: %q, %v", out, err)
	}
	// A --fyi waits for its next turn, and says so
	if out, err := dev(pane["boss-a"], "agent", "message", inbox.Manager, "FYI only", "--fyi"); err != nil || out != "m8 sent to manager (waits for its next turn)\n" {
		t.Errorf("❌ fyi message: %q, %v", out, err)
	}

	// - reads the text from stdin, its last newline dropped
	piped := func(pane, text string, argv ...string) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
		cmd.Stdin = strings.NewReader(text)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("❌ dev %s: %v %s", strings.Join(argv, " "), err, out)
		}
	}
	piped(pane["boss-a"], "From stdin\n", "agent", "message", inbox.Manager, "-")
	piped(pane[inbox.Manager], "Got it\n", "agent", "reply", "m9", "-", "--kind", "question")

	out, err = dev("", "agent", "messages", "--json")
	var threads []inbox.Thread
	if err != nil || json.Unmarshal([]byte(out), &threads) != nil || len(threads) != 6 || threads[0].State != inbox.ThreadDone || threads[2].Messages[0].To != "boss-a" || threads[3].State != inbox.ThreadOpen ||
		threads[4].State != inbox.ThreadDone || threads[5].State != inbox.ThreadDone || len(threads[5].Messages) != 2 ||
		len(threads[0].Messages) != 2 || threads[0].Messages[0].Text != "From stdin" || threads[0].Messages[1].Text != "Got it" {
		t.Errorf("❌ messages --json = %s, %v", out, err)
	}
	out, _ = dev(pane["boss-a"], "agent", "messages")
	if !strings.Contains(out, "m5 open 2/6 manager → boss-a\n") || !strings.Contains(out, "m1 done 2/6 boss-a → manager\n") {
		t.Errorf("❌ boss-a's messages = %q", out)
	}

	// Held for more, a message says when it goes; with a batch on its way, only that it waits
	s.T("new-session", "-d", "-s", "boss-c", "sleep 600")
	s.T("set-option", "-t", "=boss-c:", "@dev_herd", "1")
	resting := s.T("display", "-t", "=boss-c:", "-p", "#{pane_id}")
	s.T("set-option", "-p", "-t", resting, "@agent_state", "idle", ";", "set-option", "-p", "-t", resting, "@agent_cmd", "sleep")
	held := func(text string) string {
		t.Helper()
		cmd := exec.Command(devBin, "agent", "message", "boss-c", text)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane["boss-a"], "DEV_INBOX_COLLECT=1m")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("❌ message to boss-c: %v %s", err, out)
		}
		return string(out)
	}
	check(t, "held message", held("First"), "m11 sent to boss-c (goes out within a minute)\n")
	c, ok, err := inbox.Here(s.tmux, resting)
	if err != nil || !ok {
		t.Fatalf("❌ no boss-c inbox: %v", err)
	}
	if bt, _, err := c.Box.TakeForSend(time.Now().Add(2*time.Minute), false); err != nil || len(bt.Notes) != 1 {
		t.Fatalf("❌ batch on its way: %+v, %v", bt, err)
	}
	check(t, "message behind a batch", held("Second"), "m12 sent to boss-c (in its inbox, not read yet)\n")
}
