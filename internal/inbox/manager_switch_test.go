//go:build integration

package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

type switchRig struct {
	t          *testing.T
	c          *tmux.Client
	pane, sock string
}

func (r *switchRig) check(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *switchRig) run(args ...string) string {
	r.t.Helper()
	out, err := r.c.Run(args...)
	r.check(err)
	return strings.TrimSpace(out)
}

func newSwitchRig(t *testing.T) *switchRig {
	t.Setenv("DEV_PROOF", "1")
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "CODEX_HOME"} {
		t.Setenv(key, filepath.Join(home, key))
	}
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("DEV_MANAGER_AUTO_START", "0")
	conf := filepath.Join(home, "tmux.conf")
	r := &switchRig{t: t}
	r.check(os.WriteFile(conf, []byte("set -g @resurrect-dir "+home+"/resurrect\nset -g base-index 1\nset -g default-shell /bin/sh\n"), 0600))
	r.c = tmux.NewIsolated(fmt.Sprintf("switch1049-%d-%d", os.Getpid(), time.Now().UnixNano()), conf)
	t.Cleanup(func() {
		_, err := r.c.Run("kill-server")
		if err != nil {
			t.Error(err)
		}
	})
	r.sock = r.run("new-session", "-dP", "-F", "#{socket_path}", "-s", "anchor", "/bin/sleep", "120")
	return r
}

func (r *switchRig) start(kind string) Boss {
	home, err := managerhome.Prepare()
	r.check(err)
	// Only the foreground command is synthetic. All identities and options come from private tmux.
	r.pane = r.run("new-session", "-dP", "-F", "#{pane_id}", "-s", Manager, "/bin/sleep", "120")
	r.run("set", "-t", r.pane, "@dev_herd", "1", ";", "set", "-t", r.pane, "@dev_boss_agent", kind,
		";", "set", "-p", "-t", r.pane, "@dev_boss_pane", "coordinator", ";", "set", "-p", "-t", r.pane, "@agent_cmd", kind,
		";", "set", "-p", "-t", r.pane, "@agent_state", "working", ";", "set", "-p", "-t", r.pane, OptAgyInit, "fixture",
		";", "set", "-p", "-t", r.pane, OptCodexThread, "fixture", ";", "set", "-p", "-t", r.pane, OptCodexBin, "fake-codex",
		";", "set", "-p", "-t", r.pane, OptCodexHome, home)
	b, err := Recipient(r.c, Manager)
	r.check(err)
	return b
}

func (r *switchRig) client(kind string) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-panes" || args[0] == "display-message" {
			i := len(args) - 1
			args[i] = strings.ReplaceAll(args[i], "#{pane_current_command}", kind)
		}
		return r.c.Run(args...)
	})
}

func (r *switchRig) post(text string) Msg {
	m, err := OpenMessages(r.sock)
	r.check(err)
	msg, err := m.Post("boss-example", Manager, text, false, time.Now())
	r.check(err)
	r.check(AddPendingNote(r.sock, Manager, msg.note()))
	return msg
}

func (r *switchRig) queue(b Boss) string {
	old := codexQueue
	defer func() { codexQueue = old }()
	var text string
	codexQueue = func(bin, home, thread, prompt string) error {
		if bin != "fake-codex" || thread != "fixture" || managerhome.Check(home) != nil {
			r.t.Fatal(bin, thread)
		}
		text = prompt
		return nil
	}
	done, err := sendCodex(r.c, control.RealClock, b, control.Agent{Pane: r.pane}, false)
	if err != nil || !done || text == "" {
		r.t.Fatalf("queue %t %q %v", done, text, err)
	}
	return text
}

func (r *switchRig) submit(text, thread string) (string, error) {
	input, err := json.Marshal(map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": thread, "prompt": text})
	r.check(err)
	return RepeatBlock(r.client(agent.Codex), r.pane, input)
}

func TestManagerSwitchOwner(t *testing.T) {
	r := newSwitchRig(t)
	old := r.start(agent.Claude)
	r.run("kill-session", "-t", r.pane)
	b := r.start(agent.Codex)
	r.post("new owner only")
	r.check(b.pull(time.Now()))
	if err := carryPriorManager(r.sock, old.Box.session); err == nil {
		t.Error("stale lookup reclaimed manager")
	}
	s, err := b.Box.locked()
	r.check(err)
	if len(s.Notes) != 1 {
		t.Fatal("replacement inbox stolen")
	}
}

func TestManagerQueueHome(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	r.post("preserve this")
	r.check(b.pull(time.Now()))
	home, err := managerhome.Path()
	r.check(err)
	for _, bad := range []string{"", os.Getenv("CODEX_HOME")} {
		r.run("set", "-p", "-t", r.pane, OptCodexHome, bad)
		done, err := sendCodex(r.c, control.RealClock, b, control.Agent{Pane: r.pane}, false)
		if !done || err == nil || !strings.Contains(err.Error(), "CODEX_HOME") {
			t.Fatalf("fallback for %q: %v %v", bad, done, err)
		}
	}
	r.run("set", "-p", "-t", r.pane, OptCodexHome, home)
	if !strings.Contains(r.queue(b), "preserve this") {
		t.Fatal("lost note")
	}
}

func TestManagerSwitchBatch(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	r.post("first")
	r.check(b.pull(time.Now()))
	text := r.queue(b)
	if out, err := r.submit(text, "foreign"); err != nil || out == "" {
		t.Errorf("foreign thread allowed %q %v", out, err)
	}
	if out, err := r.submit(text+" changed", "fixture"); err != nil || out == "" {
		t.Errorf("changed text allowed %q %v", out, err)
	}
	tmp := b.Box.path + ".tmp"
	r.check(os.Mkdir(tmp, 0700))
	if out, err := r.submit(text, "fixture"); err == nil || out == "" {
		t.Errorf("failed receipt allowed %q %v", out, err)
	}
	r.check(os.Remove(tmp))
	if out, err := r.submit(text, "fixture"); err != nil || out != "" {
		t.Fatal(out, err)
	}
	if out, err := r.submit(text, "fixture"); err != nil || out == "" {
		t.Errorf("repeat allowed %q %v", out, err)
	}
	r.run("kill-session", "-t", r.pane)
	next := r.start(agent.Codex)
	r.post("second")
	r.check(next.pull(time.Now()))
	nextText := r.queue(next)
	if strings.Contains(nextText, "first") {
		t.Error("acknowledged message replayed after crash")
	}
	if out, err := r.submit(text, "fixture"); err != nil || out == "" {
		t.Errorf("old batch allowed %q %v", out, err)
	}
	if out, err := r.submit(nextText, "fixture"); err != nil || out != "" {
		t.Fatal(out, err)
	}
}

func TestManagerSwitchRoundTrip(t *testing.T) {
	for _, kind := range []string{agent.Claude, agent.Agy} {
		t.Run(kind, func(t *testing.T) {
			r := newSwitchRig(t)
			b := r.start(kind)
			first := r.post("first-example")
			r.check(b.pull(time.Now()))
			undo, err := BossClosing(r.c, Manager, 0)
			r.check(err)
			if undo == nil {
				t.Fatal("missing undo")
			}
			r.check(undo())
			r.check(b.pull(time.Now()))
			_, err = BossClosing(r.c, Manager, 0)
			r.check(err)
			r.run("kill-session", "-t", r.pane)
			second := r.post("second-example")
			q, err := OpenManagerQueue(r.sock)
			r.check(err)
			item, err := q.Enqueue("client-one", "queued-example", nil, PageDevice{}, time.Now())
			r.check(err)
			codex := r.start(agent.Codex)
			r.check(drainPending(r.c, r.pane))
			text := r.queue(codex)
			for _, m := range []Msg{first, second} {
				if strings.Count(text, m.Text) != 1 || !strings.Contains(text, m.ID) {
					t.Fatalf("missing or repeated %s: %s", m.ID, text)
				}
			}
			if strings.Index(text, first.Text) > strings.Index(text, second.Text) {
				t.Fatal("reordered")
			}
			if out, err := r.submit(text, "fixture"); err != nil || out != "" {
				t.Fatal(out, err)
			}
			m, err := OpenMessages(r.sock)
			r.check(err)
			reply, err := m.Reply(Manager, first.ID, "fixture response", true, time.Now(), nil)
			r.check(err)
			if reply.Thread != first.Thread || reply.ReplyTo != first.ID {
				t.Fatal(reply)
			}
			third := r.post("third-example")
			r.check(codex.pull(time.Now()))
			old := codexQueue
			t.Cleanup(func() { codexQueue = old })
			failure := errors.New("queue unavailable")
			codexQueue = func(_, _, _, _ string) error { return failure }
			if _, err := sendCodex(r.c, control.RealClock, codex, control.Agent{Pane: r.pane}, false); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			_, err = BossClosing(r.c, Manager, 0)
			r.check(err)
			r.run("kill-session", "-t", r.pane)
			fourth := r.post("fourth-example")
			r.start(kind)
			c := r.client(kind)
			for i := range 2 {
				var out string
				if kind == agent.Agy {
					out, _, err = AgyBossHook(c, r.pane, []byte(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"fixture"}`), nil)
				} else {
					out, _, err = BossHook(c, r.pane, []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fixture","prompt":"hello"}`), nil)
				}
				r.check(err)
				r.check(HookPrinted(c, r.pane))
				for _, msg := range []Msg{third, fourth} {
					if strings.Count(out, msg.Text) != 1-i || strings.Contains(out, first.Text) || strings.Contains(out, second.Text) {
						t.Fatalf("delivery %d: %s", i, out)
					}
				}
			}
			again, err := OpenManagerQueue(r.sock)
			r.check(err)
			found, err := again.CheckSend("client-one", "queued-example", nil)
			r.check(err)
			if found.QueueLen != 1 || found.ExistingQueue == nil || found.ExistingQueue.ID != item.Item.ID {
				t.Fatal(found)
			}
		})
	}
}

func TestManagerSwitchUncertainQueue(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	r.post("accepted before queue error")
	r.check(b.pull(time.Now()))
	old := codexQueue
	t.Cleanup(func() { codexQueue = old })
	failure := errors.New("lost queue response")
	codexQueue = func(_, _, thread, text string) error {
		type result struct {
			out string
			err error
		}
		results := make(chan result, 2)
		for range 2 {
			go func() { out, err := r.submit(text, thread); results <- result{out, err} }()
		}
		a, z := <-results, <-results
		if a.err != nil || z.err != nil || (a.out == "") == (z.out == "") {
			t.Fatalf("concurrent submissions %+v %+v", a, z)
		}
		return failure
	}
	if _, err := sendCodex(r.c, control.RealClock, b, control.Agent{Pane: r.pane}, false); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	r.run("kill-session", "-t", r.pane)
	next := r.start(agent.Agy)
	r.check(next.pull(time.Now()))
	s, err := next.Box.locked()
	r.check(err)
	if len(s.Notes) != 0 || s.InFlight != nil {
		t.Fatal("queue error replayed accepted message")
	}
}

func TestManagerSwitchChangedThread(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	r.post("still owed")
	now := time.Now()
	r.check(b.pull(now))
	text := r.queue(b)
	_, err := b.Box.ExpireCodex(now.Add(2*flightTimeout), now, func(string) (bool, error) { return true, nil })
	r.check(err)
	r.run("set", "-p", "-t", r.pane, OptCodexThread, "replacement")
	if out, err := r.submit(text, "fixture"); err != nil || out == "" {
		t.Fatal("stale thread accepted before retry", out, err)
	}
	old := codexQueue
	t.Cleanup(func() { codexQueue = old })
	codexQueue = func(_, _, _, _ string) error { t.Fatal("sent stale batch to a different thread"); return nil }
	if err := Deliver(r.client(agent.Codex), control.RealClock, b); err == nil {
		t.Error("silent owner change")
	}
	if out, err := r.submit(text, "fixture"); err != nil || out == "" {
		t.Fatal(out, err)
	}
	r.run("kill-session", "-t", r.pane)
	next := r.start(agent.Claude)
	r.check(next.pull(time.Now()))
	s, err := next.Box.locked()
	r.check(err)
	if len(s.Notes) != 1 || !strings.Contains(s.Notes[0].Text, "still owed") {
		t.Fatal(s.Notes)
	}
}

func TestManagerSwitchLookupFailure(t *testing.T) {
	r := newSwitchRig(t)
	b := r.start(agent.Codex)
	r.post("retry immediately")
	r.check(b.pull(time.Now()))
	if _, _, err := b.Box.TakeForCodex(time.Now(), false); err == nil {
		t.Error("reserved without destination")
	}
	failure := errors.New("owner unavailable")
	c := tmux.NewFake(func(args []string) (string, error) {
		if strings.Contains(args[len(args)-1], "#{session_id}") {
			return "", failure
		}
		return r.c.Run(args...)
	})
	if _, err := sendCodex(c, control.RealClock, b, control.Agent{Pane: r.pane}, false); !errors.Is(err, failure) {
		t.Error("lookup failure not surfaced", err)
	}
	if text := r.queue(b); strings.Count(text, "retry immediately") != 1 {
		t.Fatal(text)
	}
}
