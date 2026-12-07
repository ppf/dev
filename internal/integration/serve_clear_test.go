//go:build integration

package integration

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/todo"
)

// clearPage is a stub manager on a private server and a dev serve, run as from a Claude session, with a browser paired
// for the manager.
type clearPage struct {
	*server
	t          *testing.T
	dir, state string // the stub's files, dev's state
	manager    string
	url        string
	browser    *http.Client
	srv        *exec.Cmd
}

func newClearPage(t *testing.T) *clearPage {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &clearPage{t: t, dir: tmp, state: filepath.Join(tmp, "state")}
	t.Setenv("XDG_STATE_HOME", p.state)
	p.server = newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+p.state)
	stub := clearStub(t, filepath.Join(tmp, "bin"))
	p.T("new-session", "-d", "-s", "manager", "-e", "STUB_DIR="+tmp, stub)
	p.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	p.manager = p.T("display", "-t", "=manager:", "-p", "#{pane_id}")
	p.T("set-option", "-p", "-t", p.manager, "@dev_boss_pane", "coordinator")
	waitFor(t, "manager registered", func() bool { return p.conversation() == "s0" })
	p.T("set-option", "-p", "-t", p.manager, "@agent_context", "45")
	p.serve()
	return p
}

// serve starts a dev serve with the marks of a Claude session in the manager's own pane.
func (p *clearPage) serve() {
	p.t.Helper()
	p.url, p.srv = runServe(p.t, p.server, "CLAUDECODE=1", "DEV_AGENT=claude", "TMUX_PANE="+p.manager)
	p.browser = p.paired(serve.ScopeBoard, serve.ScopeManager)
}

func (p *clearPage) paired(scopes ...string) *http.Client {
	p.t.Helper()
	code, err := serve.NewScopedCode(filepath.Join(p.state, "dev", "serve"), scopes, time.Now())
	if err != nil {
		p.t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		p.t.Fatal(err)
	}
	c := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	resp, err := c.Post(p.url+"v1/pair", "application/json", strings.NewReader(`{"code":"`+code+`","device":"`+strings.Join(scopes, " ")+`"}`))
	if err != nil {
		p.t.Fatal(err)
	}
	_ = resp.Body.Close()
	check(p.t, "paired", resp.Status, "200 OK")
	return c
}

func (p *clearPage) conversation() string {
	return p.T("display", "-t", p.manager, "-p", "#{@agent_session}")
}

func (p *clearPage) do(c *http.Client, method, path, body string, header ...string) (int, string) {
	p.t.Helper()
	req, err := http.NewRequest(method, p.url+path, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("X-Dev-Page", "1")
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

// status is the clear as the page reads it.
func (p *clearPage) status() bossclear.Status {
	p.t.Helper()
	code, body := p.do(p.browser, http.MethodGet, "v1/manager/state", "")
	var st serve.ManagerState
	if err := json.Unmarshal([]byte(body), &st); code != http.StatusOK || err != nil {
		p.t.Fatalf("❌ state: %d %s", code, body)
	}
	if st.Clear == nil {
		return bossclear.Status{}
	}
	return *st.Clear
}

func (p *clearPage) ended() bossclear.Status {
	p.t.Helper()
	var s bossclear.Status
	waitFor(p.t, "the clear ended", func() bool { s = p.status(); return s.State == bossclear.Passed || s.State == bossclear.Failed })
	return s
}

// files gives the stub a passing handoff and, when proof, a passing proof.
func (p *clearPage) files(proof bool) {
	writeFile(p.t, filepath.Join(p.dir, "save.md"), "## Key facts\n1. The user reviews on Friday. confirmed: said\n\n## Open asks\n#1 #2 #3: the user's.\n\n"+
		"## Work in flight\nNone.\n\n## The user's standing words\nNone.\n\n## Roles\nThe user answers my prompts and dialogs.\n\n"+
		"## Open risks\nNone.\n\n## Old transcript\n"+filepath.Join(p.dir, "s0.jsonl")+"\n")
	if proof {
		writeFile(p.t, filepath.Join(p.dir, "proof.md"), "## Key facts\n1. Friday review. confirmed: said\n\n## Open asks\n#1 #2 #3: theirs.\n\n## Roles\nThe user answers my prompts.\n")
	}
}

// gate keeps the stub's save turn open until the returned func runs.
func (p *clearPage) gate() func() {
	open := filepath.Join(p.dir, "open")
	path := filepath.Join(p.dir, "on-save")
	writeFile(p.t, path, "#!/bin/sh\nwhile [ ! -f "+shellQuote(open)+" ]; do sleep 0.1; done\n")
	if err := os.Chmod(path, 0o755); err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = os.WriteFile(open, nil, 0o600) })
	return func() { writeFile(p.t, open, "") }
}

func (p *clearPage) list() todo.Store {
	p.t.Helper()
	st, err := todo.ForPane(p.tmux, p.manager)
	if err != nil {
		p.t.Fatal(err)
	}
	return st
}

func (p *clearPage) items() []todo.Shown {
	p.t.Helper()
	l, err := p.list().Read(time.Now())
	if err != nil {
		p.t.Fatal(err)
	}
	return l.Items
}

// offer has dev put its offer on the manager's list.
func (p *clearPage) offer() todo.Shown {
	p.t.Helper()
	p.T("set-option", "-p", "-t", p.manager, "@agent_since", strconv.FormatInt(time.Now().Add(-bossclear.IdleLimit-time.Minute).Unix(), 10))
	if err := bossclear.Offer(p.tmux, control.RealClock, p.manager); err != nil {
		p.t.Fatal(err)
	}
	items := p.items()
	if len(items) == 0 || !items[len(items)-1].ClearOffer {
		p.t.Fatalf("❌ no offer: %+v", items)
	}
	return items[len(items)-1]
}

func answerBody(it todo.Shown, option string) string {
	b, _ := json.Marshal(map[string]any{"boss": "manager", "id": it.ID, "question": it.Text, "option": option})
	return string(b)
}

// The button: refused unpaired, for the board only and from another website; each reason reaches the page; a press
// clears the manager with its proof, though the server carries a Claude session's marks; a second one, a message and
// an answer meanwhile are refused; a dev serve stopped and started in the middle loses nothing.
func TestServeClearManager(t *testing.T) {
	p := newClearPage(t)
	p.files(true)
	const path = "v1/manager/clear"
	for _, r := range []struct {
		name    string
		c       *http.Client
		code    int
		headers []string
	}{
		{"unpaired on 127.0.0.1", http.DefaultClient, http.StatusUnauthorized, nil},
		{"paired for the board only", p.paired(serve.ScopeBoard), http.StatusForbidden, nil},
		{"another website's", p.browser, http.StatusForbidden, []string{"Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site"}},
		{"without the page's header", p.browser, http.StatusForbidden, []string{"X-Dev-Page", ""}},
	} {
		if code, body := p.do(r.c, http.MethodPost, path, "", r.headers...); code != r.code {
			t.Errorf("❌ %s: %d %s, want %d", r.name, code, body, r.code)
		}
	}

	p.T("set-option", "-p", "-t", p.manager, "@agent_context", "12")
	p.T("new-session", "-d", "-s", "boss-new", "sleep 600")
	p.T("set-option", "-t", "=boss-new:", "@dev_started_by", "manager")
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		code, body := p.do(p.browser, method, path, "")
		for _, want := range []string{"boss-new may be working: dev can't tell.", "Its context is only 12% full. Clearing starts at 20%."} {
			if !strings.Contains(body, want) || method == http.MethodPost && code != http.StatusLocked {
				t.Errorf("❌ %s: %d %s, want %q", method, code, body, want)
			}
		}
	}
	if s := p.status(); s.State != "" || p.conversation() != "s0" {
		t.Fatalf("❌ a refused press started something: %+v", s)
	}
	p.T("kill-session", "-t", "=boss-new:")
	p.T("set-option", "-p", "-t", p.manager, "@agent_context", "45")
	t.Log("✅ refused presses start nothing, the reasons reach the page")

	if _, err := p.list().Add(todo.Item{Text: "Merge?", Options: []string{"Yes", "No"}, Details: "The PR is green"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	open := p.gate()
	if code, body := p.do(p.browser, http.MethodPost, path, ""); code != http.StatusOK {
		t.Fatalf("❌ the press: %d %s", code, body)
	}
	waitFor(t, "the save", func() bool { return p.status().Step == bossclear.StepSave })
	if code, body := p.do(p.browser, http.MethodPost, path, ""); code != http.StatusLocked {
		t.Errorf("❌ a second press: %d %s", code, body)
	}
	if code, body := p.do(p.browser, http.MethodPost, "v1/manager/send", `{"client_msg_id":"m1","text":"hi"}`); code != http.StatusLocked {
		t.Errorf("❌ a message meanwhile: %d %s", code, body)
	}
	for _, route := range []string{"v1/answer", "v1/manager/answer"} {
		if code, body := p.do(p.browser, http.MethodPost, route, answerBody(p.items()[0], "Yes")); code != http.StatusLocked {
			t.Errorf("❌ an answer on %s meanwhile: %d %s", route, code, body)
		}
	}
	if err := p.srv.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = p.srv.Wait()
	p.serve()
	if s := p.status(); s.State != bossclear.Running {
		t.Errorf("❌ after the restart: %+v", s)
	}
	open()
	s := p.ended()
	if s.State != bossclear.Passed || s.Facts != 1 || p.conversation() != "s1" {
		t.Fatalf("❌ ended %+v, conversation %s", s, p.conversation())
	}
	for _, f := range []string{s.Handoff, s.Proof} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("❌ %v", err)
		}
	}
	t.Log("✅ a press clears the manager, one at a time, over a restart of dev serve")
}

// "Clear it" on dev's own offer runs the clear; an ask with the same words doesn't, nor a device paired for the board
// only. Failed before the /clear the offer stays open with the reason, also once the manager works on; a pick that
// passes ticks it.
func TestServeClearOffer(t *testing.T) {
	p := newClearPage(t)
	it := p.offer()
	if _, err := p.list().Add(todo.Item{Text: it.Text, Options: it.Options, Details: "Not dev's"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.list().Add(todo.Item{Text: "Keep me", Details: "Never ticked"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// No handoff is written: it fails at the save
	if code, body := p.do(p.browser, http.MethodPost, "v1/answer", answerBody(it, "Clear it")); code != http.StatusOK || !strings.Contains(body, `"clearing": true`) {
		t.Fatalf("❌ the pick: %d %s", code, body)
	}
	if s := p.ended(); s.State != bossclear.Failed || s.Step != bossclear.StepSave || s.Offer != it.ID || !strings.Contains(s.Reason, "wasn't written") {
		t.Fatalf("❌ ended %+v", s)
	}
	for range 2 {
		if err := bossclear.Offer(p.tmux, control.RealClock, p.manager); err != nil {
			t.Fatal(err)
		}
		got := p.items()[0]
		if got.Done || len(got.Context) != 2 || !strings.HasPrefix(got.Context[1], "Not cleared: its handoff still misses") {
			t.Fatalf("❌ the offer after a failed clear: %+v", got)
		}
		// The manager works on, in the same conversation
		p.T("set-option", "-p", "-t", p.manager, "@agent_since", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
	}
	t.Log("✅ a failed clear leaves the offer open with the reason")

	p.files(true)
	if code, body := p.do(p.browser, http.MethodPost, "v1/manager/answer", answerBody(it, "Clear it")); code != http.StatusOK || !strings.Contains(body, `"clearing": true`) {
		t.Fatalf("❌ the second pick: %d %s", code, body)
	}
	if s := p.ended(); s.State != bossclear.Passed || p.conversation() != "s1" {
		t.Fatalf("❌ ended %+v", s)
	}
	items := p.items()
	if !items[0].Done || items[0].Answer != "Clear it" || items[1].Done {
		t.Fatalf("❌ after the clear: %+v", items)
	}
	t.Log("✅ the pick clears the manager and ticks the offer, not its look-alike")

	if code, body := p.do(p.browser, http.MethodPost, "v1/answer", answerBody(items[1], "Clear it")); code != http.StatusOK || strings.Contains(body, "clearing") {
		t.Errorf("❌ the look-alike: %d %s", code, body)
	}
	own, err := p.list().Add(todo.Item{Text: it.Text, Options: it.Options, ClearOffer: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	it.ID = own
	if code, body := p.do(p.paired(serve.ScopeBoard), http.MethodPost, "v1/answer", answerBody(it, "Clear it")); code != http.StatusOK || strings.Contains(body, "clearing") {
		t.Errorf("❌ picked on a device paired for the board only: %d %s", code, body)
	}
	time.Sleep(time.Second)
	if s := p.status(); s.State == bossclear.Running || p.conversation() != "s1" {
		t.Errorf("❌ a pick that isn't one cleared: %+v", s)
	}
	t.Log("✅ other picks are answers like any other")
}

// Cleared without its proof, the offer is ticked saying so and the page has the proof prompt; a clear killed on the
// way reads as stopped, and the next press goes.
func TestServeClearFailures(t *testing.T) {
	p := newClearPage(t)
	p.offer()
	open := p.gate()
	p.files(false)
	if code, body := p.do(p.browser, http.MethodPost, "v1/manager/clear", ""); code != http.StatusOK {
		t.Fatalf("❌ the press: %d %s", code, body)
	}
	waitFor(t, "the save", func() bool { return p.status().Step == bossclear.StepSave })
	pid, _, _ := strings.Cut(p.T("display", "-t", p.manager, "-p", "#{@dev_handoff}"), " ")
	killPid(t, pid)
	if s := p.ended(); !s.Kept() || !strings.Contains(s.Reason, "its process is gone") {
		t.Fatalf("❌ killed: %+v", s)
	}
	open()
	waitFor(t, "the manager rests", func() bool { return p.T("display", "-t", p.manager, "-p", "#{@agent_state}") == "idle" })
	if code, body := p.do(p.browser, http.MethodPost, "v1/manager/clear", ""); code != http.StatusOK {
		t.Fatalf("❌ the press after a killed clear: %d %s", code, body)
	}
	s := p.ended()
	if s.State != bossclear.Failed || s.Step != bossclear.StepProof || !strings.Contains(s.Prompt, "[dev agent clear] Read ") || p.conversation() != "s1" {
		t.Fatalf("❌ without a proof: %+v", s)
	}
	if it := p.items()[0]; !it.Done || it.Answer != "" || it.Result != "cleared, proof failed" {
		t.Errorf("❌ the offer: %+v", it)
	}
	t.Log("✅ cleared without its proof: ticked saying so")
}

func killPid(t *testing.T, pid string) {
	t.Helper()
	var n int
	if err := json.Unmarshal([]byte(pid), &n); err != nil {
		t.Fatalf("❌ pid %q: %v", pid, err)
	}
	if err := syscall.Kill(n, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
}
