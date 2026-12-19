//go:build integration

package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

func codexPageRig(t *testing.T) (*tmux.Client, string, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, filepath.Join(home, key))
	}
	t.Setenv("DEV_MANAGER_AUTO_START", "0")
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("DEV_PROOF", "1")
	profile, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(home, "tmux.conf")
	writeTestFile(t, conf, "set -g @resurrect-dir "+home+"/resurrect\n")
	raw := tmux.NewIsolated(fmt.Sprintf("page-%d-%d", os.Getpid(), time.Now().UnixNano()), conf)
	t.Cleanup(func() { raw.Run("kill-server") })
	run := func(args ...string) string {
		t.Helper()
		out, err := raw.Run(args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	run("new-session", "-d", "-s", "anchor", "/bin/sleep", "120", ";", "set", "-g", "base-index", "1")
	pane := run("new-session", "-dP", "-F", "#{pane_id}", "-s", "manager", "/bin/sleep", "120")
	run("set", "-p", "-t", pane, inbox.OptCodexHome, profile)
	path := filepath.Join(profile, "sessions", "rollout.jsonl")
	writeTestFile(t, path, `{"type":"turn_context","payload":{"model":"fixture-model"}}`+"\n")
	run("set", "-t", pane, "@dev_herd", "1", ";", "set", "-t", pane, "@dev_boss_agent", "codex")
	for k, v := range map[string]string{"@dev_boss_pane": "coordinator", "@agent_cmd": "codex", "@agent_session": "stale", "@agent_transcript": "wrong", "@agent_state": "idle", inbox.OptCodexThread: "current", inbox.OptCodexTranscript: path} {
		run("set", "-p", "-t", pane, k, v)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-panes", "display-message":
			i := len(args) - 1
			args[i] = strings.ReplaceAll(args[i], "#{pane_current_command}", "codex")
		case "capture-pane":
			return "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  GPT-6.2-Sol medium · ~/x\n", nil
		}
		return raw.Run(args...)
	})
	return c, pane, path
}

func TestCodexManagerPage(t *testing.T) {
	c, pane, path := codexPageRig(t)
	profile := filepath.Dir(filepath.Dir(path))
	archive := filepath.Join(profile, "sessions", "archived.jsonl")
	writeTestFile(t, archive, "{}")
	for i, id := range []string{"current", "past", "past"} {
		writeTestFile(t, filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "archive", fmt.Sprintf("manager.%d", i), "session.json"), fmt.Sprintf(`{"session":"manager","agent":"codex","conversation":%q,"codex_home":%q,"transcript":%q,"ended_at":"2026-12-15T10:00:0%dZ"}`, id, profile, archive, i))
	}
	writeTestFile(t, filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "archive", "manager.bad", "session.json"), fmt.Sprintf(`{"session":"manager","agent":"codex","conversation":"other","transcript":%q}`, path))
	s := managerSessions(c)
	if len(s) != 2 || s[0].SessionID != "past" || s[1].SessionID != "current" || s[1].TranscriptPath != path {
		t.Errorf("sessions %+v", s)
	}
	st, err := managerStateFn(c, func() (json.RawMessage, error) { return json.RawMessage("[]"), nil }, func() ([]serve.LiveDialog, error) { return nil, nil })()
	if err != nil || st.Model != "fixture-model" || st.SessionID != "current" || st.Agent != "codex" {
		t.Errorf("state %+v, %v", st, err)
	}
	if _, err := c.Run("set", "-p", "-t", pane, inbox.OptCodexTranscript, path+".gone"); err != nil {
		t.Fatal(err)
	}
	if p, err := readManagerPane(c, control.Agent{Pane: pane}); err != nil || p.Session != "current" || p.Transcript != "" || p.Rollout != path+".gone" {
		t.Errorf("missing rollout: %+v %v", p, err)
	}
	if _, err := c.Run("set", "-pu", "-t", pane, inbox.OptCodexTranscript); err != nil {
		t.Fatal(err)
	}
	if got := managerSessions(c); len(got) != 2 || got[1].TranscriptPath != archive {
		t.Errorf("missing rollout lost archive: %+v", got)
	}
	if _, err := c.Run("set", "-p", "-t", pane, inbox.OptCodexTranscript, path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := inbox.CodexHook(c, pane, agent.Clear, nil); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Run("display-message", "-p", "-t", pane, "#{@agent_ended_session}|#{@agent_ended_transcript}|#{@dev_codex_thread}")
	if err != nil || strings.TrimSpace(got) != "current|"+path+"|" {
		t.Errorf("after exit %q, %v", got, err)
	}
	writeTestFile(t, filepath.Join(profile, "hooks.json"), "changed")
	if got := managerSessions(c); len(got) != 2 || got[0].TranscriptPath != archive {
		t.Errorf("archive after profile drift: %+v", got)
	}
}

func TestCodexManagerPageQueue(t *testing.T) {
	c, pane, path := codexPageRig(t)
	socket, err := managerSocket(c)
	if err != nil {
		t.Fatal(err)
	}
	q, err := inbox.OpenManagerQueue(socket)
	if err != nil {
		t.Fatal(err)
	}
	d := newManagerDrainer(c)
	var sent []string
	d.promptFn = func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
		sent = append(sent, text)
		return false, nil
	}
	img := []byte("fictional picture")
	hash := fmt.Sprintf("%x", sha256.Sum256(img))
	saved, err := inbox.SaveWebPictures("pic", []inbox.Picture{inbox.NewPicture(".png", img)}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	saved.Keep()
	file := saved.Paths[0]
	_, err = q.Enqueue("pic", "caption", []inbox.ManagerQueueImage{{Path: file, Ext: ".png", SHA256: hash}}, inbox.PageDevice{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), filepath.Base(file))
	writeTestFile(t, other, string(img))
	if err := checkManagerPictures("pic", []string{other}, []string{hash}); err == nil {
		t.Error("accepted a different directory")
	}
	if _, err := c.Run("set", "-pu", "-t", pane, inbox.OptCodexThread); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.DrainOnce(t.Context(), nil); err == nil || ok || len(sent) != 0 || d.LastWarning() != errCodexThread.Error() {
		t.Errorf("missing thread %v %v %v", ok, err, sent)
	}
	if _, err := c.Run("set", "-p", "-t", pane, inbox.OptCodexThread, "current"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, file, "replaced")
	if ok, err := d.DrainOnce(t.Context(), nil); err == nil || ok || len(sent) != 0 || d.LastWarning() != errManagerPicture.Error() {
		t.Fatalf("replacement %v %v %v", ok, err, sent)
	}
	if _, found, err := inbox.LookupUserSend(socket, "pic", "caption", []string{hash}); err != nil || found {
		t.Fatal("unexpected send record", err)
	}
	writeTestFile(t, file, string(img))
	pending, err := os.ReadFile(q.Path())
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.DrainOnce(t.Context(), nil); err != nil || !ok || len(sent) != 1 || sent[0] != "caption\n\n"+file {
		t.Fatalf("drain %v %v %v", ok, err, sent)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	rec, found, err := inbox.LookupUserSend(socket, "pic", "caption", []string{hash})
	if err != nil || !found || rec.ConversationID != "current" || rec.BeforeOffset == nil || *rec.BeforeOffset != info.Size() || d.barrier.transcriptPath != path {
		t.Fatalf("record %+v, %v", rec, err)
	}
	// Simulate a restart after recording delivery but before consuming the head.
	writeTestFile(t, q.Path(), string(pending))
	writeTestFile(t, file, "changed again")
	d.barrier = nil
	if ok, err := d.DrainOnce(t.Context(), nil); err != nil || !ok || len(sent) != 1 {
		t.Fatalf("restart %v %v %v", ok, err, sent)
	}
	if _, found, err := q.Peek(); err != nil || found {
		t.Fatal("head left after recovery", err)
	}
}

func TestCodexManagerPageFirstSend(t *testing.T) {
	c, pane, _ := codexPageRig(t)
	if _, err := c.Run("set", "-pu", "-t", pane, inbox.OptCodexThread, ";", "set", "-pu", "-t", pane, inbox.OptCodexTranscript); err != nil {
		t.Fatal(err)
	}
	d := newManagerDrainer(c)
	var sent []string
	d.promptFn = func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
		sent = append(sent, text)
		return false, nil
	}
	for range 2 {
		res, err := d.Send("first", "hello", nil, nil)
		if err != nil || res.State != inbox.UserSendDispatched {
			t.Fatalf("first send %+v %v", res, err)
		}
	}
	if len(sent) != 1 || sent[0] != "hello" {
		t.Fatalf("sent %v", sent)
	}
	if _, err := c.Run("set", "-p", "-t", pane, inbox.OptCodexThread, "new", ";", "set", "-p", "-t", pane, "@agent_prompts", "1"); err != nil {
		t.Fatal(err)
	}
	if res, err := d.Send("next", "second", nil, nil); err != nil || res.State != inbox.UserSendDispatched || len(sent) != 2 {
		t.Fatalf("ID only %+v %v %v", res, err, sent)
	}
}

// A box ticked in a prompt moves the prompts' version and the stream's: the page reads the prompts only on such a tick.
func TestManagerStateDialogsVersion(t *testing.T) {
	c, _, _ := codexPageRig(t)
	state := func(checked bool) serve.ManagerState {
		d := []serve.LiveDialog{{Session: "work-1", Nonce: "n1", Options: []serve.LiveDialogOption{{Num: 1, Label: "a", Checkbox: true, Checked: checked}}}}
		st, err := managerStateFn(c, func() (json.RawMessage, error) { return json.RawMessage("[]"), nil }, func() ([]serve.LiveDialog, error) { return d, nil })()
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	was, now := state(false), state(true)
	if was.DialogsVersion == "" || was.DialogsVersion == now.DialogsVersion || was.StreamVersion == now.StreamVersion {
		t.Errorf("dialogs %q → %q, stream %q → %q", was.DialogsVersion, now.DialogsVersion, was.StreamVersion, now.StreamVersion)
	}
}
