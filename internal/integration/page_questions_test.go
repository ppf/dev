//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
)

// dev question --page against a real dev serve: an answer from the page, the user's pick of the terminal, and the dialog
// left to the terminal once dev serve stops or without one.
func TestPageQuestions(t *testing.T) {
	state, err := os.MkdirTemp("/tmp", "devpq") // a socket's path has at most 104 characters on macOS
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("XDG_STATE_HOME", state)
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+state)
	s.T("new-session", "-d", "-s", "w", "sleep", "600")
	pane := s.T("display", "-t", "=w:", "-p", "#{pane_id}")
	option := func(name string) string { return s.T("show-options", "-pqv", "-t", pane, name) }

	url, srv := runServe(t, s)
	dir := filepath.Join(state, "dev", "serve")
	code, err := serve.NewScopedCode(dir, serve.AllScopes, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	do := func(path, body string) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Dev-Page", "1")
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.Status
	}
	check(t, "paired", do("v1/pair", `{"code":"`+code+`","device":"Chrome on Mac"}`), "200 OK")
	devices, err := serve.Devices(dir)
	if err != nil || len(devices) != 1 {
		t.Fatalf("❌ devices: %+v %v", devices, err)
	}

	input := func(event, id string) string {
		in := map[string]any{"hook_event_name": event, "session_id": "c1", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []map[string]any{{"question": "Which color?", "header": "Color", "multiSelect": false, "options": []map[string]string{{"label": "Teal"}, {"label": "Plum"}}}}}}
		if id != "" {
			in["tool_use_id"] = id
		}
		data, _ := json.Marshal(in)
		return string(data)
	}
	// hook runs one; its output is out's once it ends
	hook := func(stdin string, args ...string) (out <-chan string) {
		t.Helper()
		cmd := exec.Command(devBin, append([]string{"question"}, args...)...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=1")
		cmd.Stdin = strings.NewReader(stdin)
		done := make(chan string, 1)
		go func() {
			data, err := cmd.Output()
			if err != nil {
				data = append(data, err.Error()...)
			}
			done <- string(data)
		}()
		return done
	}
	ends := func(name string, out <-chan string) string {
		t.Helper()
		select {
		case got := <-out:
			return got
		case <-time.After(30 * time.Second):
			t.Fatalf("❌ %s: the hook still runs", name)
			return ""
		}
	}
	held := func(id string) serve.LiveDialog {
		t.Helper()
		var d serve.LiveDialog
		waitFor(t, id+" on the page", func() bool {
			resp, err := browser.Get(url + "v1/manager/dialogs")
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			var all []serve.LiveDialog
			if json.NewDecoder(resp.Body).Decode(&all) != nil || len(all) != 1 || all[0].Nonce != id {
				return false
			}
			d = all[0]
			return strings.HasPrefix(option("@dev_user_answers"), id+" ") && option("@agent_waiting_for") != ""
		})
		return d
	}
	reply := func(d serve.LiveDialog, rest string) string {
		return do("v1/manager/questions/reply", `{"session":"w","nonce":"`+d.Nonce+`","key":"`+d.Key+`",`+rest+`}`)
	}

	check(t, "no device with the right", ends("no right", hook(input("PreToolUse", "t0"), "--page")), "")
	if err := serve.SetQuestions(dir, devices[0].Device, true); err != nil {
		t.Fatal(err)
	}

	out := hook(input("PreToolUse", "t1"), "--page")
	d := held("t1")
	check(t, "held", option("@agent_state")+" "+option("@agent_waiting_for"), "waiting permission_prompt")
	check(t, "answered", reply(d, `"picks":[{"options":[1]}]`), "200 OK")
	if got := ends("answered", out); !strings.Contains(got, `"answers":{"Which color?":"Plum"}`) || !strings.Contains(got, `"permissionDecision":"allow"`) {
		t.Errorf("❌ the hook's answer: %s", got)
	}

	out = hook(input("PreToolUse", "t2"), "--page")
	check(t, "to the terminal", reply(held("t2"), `"terminal":true`), "200 OK")
	check(t, "to the terminal, the hook", ends("terminal", out), "")
	ends("the dialog's own hook", hook(input("PermissionRequest", "")))
	var q struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal([]byte(option("@agent_question")), &q); err != nil {
		t.Fatal(err)
	}
	check(t, "the dialog keeps the call the user took", q.Nonce+", "+option("@dev_user_answers"), "t2, t2 terminal")

	relay := strings.Replace(input("PreToolUse", "t5"), "Which color?", "Permission: w wants to run ls?", 2)
	check(t, "a permission relayed stays in the terminal", ends("relay", hook(relay, "--page"))+option("@dev_user_answers"), "t2 terminal")

	s.T("new-session", "-d", "-s", "below", "sleep", "600")
	s.T("set-option", "-t", "=below:", "@dev_started_by", s.T("display", "-t", "=w:", "-p", "#{session_id}"))
	for name, value := range map[string]string{"@agent_state": "waiting", "@agent_cmd": "sleep", "@agent_waiting_for": "permission_prompt", "@agent_question": `{"tool":"Bash","command":"ls"}`} {
		s.T("set-option", "-p", "-t", "=below:", name, value)
	}
	check(t, "asked while a worker shows a permission prompt", ends("prompt below", hook(input("PreToolUse", "t6"), "--page"))+option("@dev_user_answers"), "t2 terminal")
	s.T("kill-session", "-t", "=below")

	out = hook(input("PreToolUse", "t3"), "--page")
	held("t3")
	if err := srv.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	check(t, "dev serve stopped", ends("dev serve stopped", out), "")
	check(t, "no dev serve", ends("no dev serve", hook(input("PreToolUse", "t4"), "--page")), "")
}
