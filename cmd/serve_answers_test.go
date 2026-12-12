package cmd

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
)

// answersServer is dev serve's own config on one prompt, its replies recorded instead of sent.
func answersServer(t *testing.T, kind serve.Kind) (srv *httptest.Server, dir string, replies *[]string) {
	t.Helper()
	dir = filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "serve")
	cfg := serveConfig(io.Discard, dir, kind)
	cfg.ManagerDialogs = func() ([]serve.LiveDialog, error) {
		return []serve.LiveDialog{{Session: "w", Nonce: "n", Body: "ls " + os.Getenv("HOME") + "/x", Options: []serve.LiveDialogOption{{Num: 1, Label: "Yes, in " + os.Getenv("HOME") + "/x"}}}}, nil
	}
	cfg.ManagerState = func() (serve.ManagerState, error) { return serve.ManagerState{}, nil }
	cfg.ManagerStateWithLimit = nil
	replies = new([]string)
	cfg.ManagerDialogReply = func(r serve.DialogReply, d *openbot.Device, may func() bool) (serve.DialogReplyResult, error) {
		if !may() {
			t.Error("a device let in may not answer")
		}
		*replies = append(*replies, d.Label+" "+r.Session)
		return serve.DialogReplyResult{Result: serve.ReplySent}, nil
	}
	srv = httptest.NewServer(serve.Handler(cfg))
	t.Cleanup(srv.Close)
	return srv, dir, replies
}

func pairDevice(t *testing.T, srv *httptest.Server, dir, device, scope string) *http.Cookie {
	t.Helper()
	scopes, err := parseServeScopes(scope)
	if err != nil {
		t.Fatal(err)
	}
	code, err := serve.NewScopedCode(dir, scopes, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(srv.URL+"/v1/pair", "application/json", strings.NewReader(`{"code":"`+code+`","device":"`+device+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 {
		t.Fatalf("pair %s: %d", device, resp.StatusCode)
	}
	return resp.Cookies()[0]
}

const replyBody = `{"session":"w","nonce":"n","key":"k","command_sha256":"","option":1}`

func call(t *testing.T, srv *httptest.Server, method, path, body string, edit func(*http.Request)) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Dev-Page", "1")
	edit(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp.StatusCode, b.String()
}

// Only a device given the right by hand sees prompts it can answer, and only its browser's cookie answers them.
func TestAnswersRight(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, dir, replies := answersServer(t, serve.Loopback)
	host := strings.TrimPrefix(srv.URL, "http://")
	phone := "iPhone (" + host + ")"
	cookie := pairDevice(t, srv, dir, "iPhone", "all")
	with := func(c *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(c) } }
	reply := func(edit func(*http.Request)) int {
		code, _ := call(t, srv, http.MethodPost, "/v1/manager/dialogs/reply", replyBody, edit)
		return code
	}
	sees := func(c *http.Cookie, want bool) {
		t.Helper()
		if code, body := call(t, srv, http.MethodGet, "/v1/manager/dialogs", "", with(c)); code != http.StatusOK || strings.Contains(body, `"read_only": false`) != want || strings.Contains(body, os.Getenv("HOME")+"/x") != want {
			t.Errorf("dialogs %d answerable != %v: %s", code, want, body)
		}
		if _, body := call(t, srv, http.MethodGet, "/v1/manager/state", "", with(c)); strings.Contains(body, `"answers_prompts": true`) != want {
			t.Errorf("state answers_prompts != %v: %s", want, body)
		}
	}

	// --scope all gives everything but this right
	sees(cookie, false)
	if code, body := call(t, srv, http.MethodPost, "/v1/manager/dialogs/reply", replyBody, with(cookie)); code != http.StatusForbidden || !strings.Contains(body, "dev serve answers") {
		t.Errorf("reply without the right: %d %s", code, body)
	}

	if out, _, err := execute(t, "", "serve", "answers", "on", phone); err != nil || out != phone+" can now answer permission prompts\n" {
		t.Fatalf("answers on: %q %v", out, err)
	}
	sees(cookie, true)
	if _, body := call(t, srv, http.MethodGet, "/v1/manager/dialogs", "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+cookie.Value) }); !strings.Contains(body, `"no_right": true`) {
		t.Errorf("dialogs with a bearer: %s", body)
	}
	if code := reply(with(cookie)); code != http.StatusOK {
		t.Errorf("reply with the right: %d", code)
	}
	for name, edit := range map[string]func(*http.Request){
		"no cookie":    func(*http.Request) {},
		"a bearer":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+cookie.Value) },
		"both":         func(r *http.Request) { r.AddCookie(cookie); r.Header.Set("Authorization", "Bearer "+cookie.Value) },
		"another site": func(r *http.Request) { r.AddCookie(cookie); r.Header.Set("Origin", "http://evil.example") },
		"a form":       func(r *http.Request) { r.AddCookie(cookie); r.Header.Del("X-Dev-Page") },
	} {
		if code := reply(edit); code != http.StatusForbidden && code != http.StatusUnauthorized {
			t.Errorf("reply with %s: %d", name, code)
		}
	}
	if out, _, err := execute(t, "", "serve", "answers"); err != nil || !strings.HasPrefix(out, "yes  "+phone+"  paired ") {
		t.Errorf("answers: %q %v", out, err)
	}

	// The same sessions on a plain LAN address
	lan, _, lanReplies := answersServer(t, serve.LAN)
	lanCookie := *cookie
	lanCookie.Name = "dev_session_" + lan.URL[strings.LastIndex(lan.URL, ":")+1:]
	if code, _ := call(t, lan, http.MethodPost, "/v1/manager/dialogs/reply", replyBody, with(&lanCookie)); code != http.StatusForbidden || len(*lanReplies) > 0 {
		t.Errorf("reply over LAN: %d", code)
	}

	// Taken away at once; and a new pairing under the same name starts without
	if _, _, err := execute(t, "", "serve", "answers", "off", phone); err != nil {
		t.Fatal(err)
	}
	sees(cookie, false)
	if code := reply(with(cookie)); code != http.StatusForbidden {
		t.Errorf("reply after off: %d", code)
	}
	if _, _, err := execute(t, "", "serve", "answers", "on", phone); err != nil {
		t.Fatal(err)
	}
	again := pairDevice(t, srv, dir, "iPhone", "all")
	sees(again, false)
	if code := reply(with(cookie)); code != http.StatusUnauthorized {
		t.Errorf("reply with the replaced pairing: %d", code)
	}
	if len(*replies) != 1 || (*replies)[0] != phone+" w" {
		t.Errorf("replies that got through: %q", *replies)
	}
}

func TestAnswersRefused(t *testing.T) {
	setupRulesEnv(t)
	srv, dir, _ := answersServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	pairDevice(t, srv, dir, "Chrome on Mac", "all")
	pairDevice(t, srv, dir, "iPad", "manager")
	pairDevice(t, srv, dir, "iPad 2", "manager,dialogs")
	pairDevice(t, srv, dir, "iPhone", "all")
	file := filepath.Join(dir, "sessions.json")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, device, env, want string
		terminal                bool
	}{
		{"an agent's session", "iPhone" + at, "CLAUDECODE", "refused in an agent's session", true},
		{"a worker dev started", "iPhone" + at, "DEV_AGENT", "refused in an agent's session", true},
		{"OpenBot", "iPhone" + at, "OPENBOT_AGENT_PROCESS", "bot callers may only", true},
		{"another bot", "iPhone" + at, "DEV_BOT_PROCESS", "bot callers may only", true},
		{"no terminal", "iPhone" + at, "", "refused outside a terminal", false},
		{"a Mac's browser", "Chrome on Mac" + at, "", "a browser on a Mac", true},
		{"one that sees no prompts", "iPad" + at, "", "--scope all", true},
		{"one that can't open the page", "iPad 2" + at, "", "--scope all", true},
		{"no such device", "iPhone", "", "no paired device named", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withTerminal(t, tt.terminal)
			if tt.env != "" {
				t.Setenv(tt.env, "1")
			}
			if _, _, err := execute(t, "", "serve", "answers", "on", tt.device); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("on: %v, want %q", err, tt.want)
			}
			if tt.env != "" || !tt.terminal {
				if _, _, err := execute(t, "", "serve", "answers", "off", tt.device); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("off: %v, want %q", err, tt.want)
				}
			}
		})
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
		t.Errorf("a refused call changed the sessions: %v", err)
	}
}

// No pairing gives the right: not by a --scope, nor by a pairing file that names it.
func TestAnswersNotPaired(t *testing.T) {
	setupRulesEnv(t)
	for _, flag := range []string{"answers", "board,answers", "all,answers"} {
		if scopes, err := parseServeScopes(flag); err == nil {
			t.Errorf("--scope %s gave %q", flag, scopes)
		}
	}
	srv, dir, _ := answersServer(t, serve.Loopback)
	code, err := serve.NewScopedCode(dir, []string{"board", "dialogs", "manager", "answers"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if status, body := call(t, srv, http.MethodPost, "/v1/pair", `{"code":"`+code+`","device":"iPhone"}`, func(*http.Request) {}); status != http.StatusOK {
		t.Fatalf("pair: %d %s", status, body)
	}
	if devices, err := serve.Devices(dir); err != nil || len(devices) != 1 || devices[0].Answers {
		t.Errorf("devices %+v %v", devices, err)
	}
}

// Two changes at once: neither undoes the other.
func TestSetAnswersAtOnce(t *testing.T) {
	setupRulesEnv(t)
	srv, dir, _ := answersServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	pairDevice(t, srv, dir, "iPhone", "all")
	pairDevice(t, srv, dir, "iPad", "all")
	var wg sync.WaitGroup
	for _, device := range []string{"iPhone", "iPad"} {
		wg.Go(func() {
			for i := range 41 {
				if err := serve.SetAnswers(dir, device+at, i%2 == 0); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if devices, err := serve.Devices(dir); err != nil || len(devices) != 2 || !devices[0].Answers || !devices[1].Answers {
		t.Errorf("devices %+v %v", devices, err)
	}
}

// Home cut by the screen's wrap is shortened too.
func TestScrubHomeWrapped(t *testing.T) {
	t.Setenv("HOME", "/Users/anna")
	scrub := screenHomeScrubber()
	for text, want := range map[string]string{
		"rm /Users/anna/x":             "rm ~/x",
		"rm /Users/an\n      na/x":     "rm ~\n      /x",
		"│ rm /Us\n│ ers/anna/x":       "│ rm ~\n│ /x",
		"rm -rf /Users/an na/x":        "rm -rf /Users/an na/x", // two folders, neither home
		"rm /Users/anna":               "rm ~",
		"rm /Users/annabel/x\nls /tmp": "rm /Users/annabel/x\nls /tmp",
	} {
		if got := scrub(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}
