package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
)

const heldInput = `{"questions":[{"question":"Which secret color?","header":"Color","multiSelect":false,"options":[{"label":"Teal","description":"t"},{"label":"Plum","description":"p"}]}]}`

// questionsServer is dev serve's own config on a directory short enough for a socket, with its questions held for real and
// one permission prompt open beside them.
func questionsServer(t *testing.T, kind serve.Kind) (*httptest.Server, *pageQuestions, string) {
	t.Helper()
	state, err := os.MkdirTemp("/tmp", "devq")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "dev", "serve")
	cfg := serveConfig(io.Discard, dir, kind)
	auth := serve.Auth{Dir: dir, BindKind: kind}
	p := newPageQuestions(nil, dir, filepath.Join(dir, "answers.log"), auth.AnyMayAnswerQuestions)
	p.broker.Known = func(_, pane string) bool { return pane == "%1" }
	running := make(chan struct{})
	p.broker.OnRun = func() { p.ours.Store(true); close(running) }
	cfg.QuestionReply, cfg.QuestionsSwitch = p.reply, p.flip
	cfg.ManagerDialogs = func() ([]serve.LiveDialog, error) {
		held, err := p.list()
		dialogs := []serve.LiveDialog{{Session: "w", Nonce: "n", Body: "ls", Options: []serve.LiveDialogOption{{Num: 1, Label: "Yes"}}}}
		for _, h := range held {
			dialogs = append(dialogs, heldDialog(h, dialogPane{Session: "asker"}))
		}
		return dialogs, err
	}
	cfg.ManagerState = func() (serve.ManagerState, error) { return serve.ManagerState{}, nil }
	cfg.ManagerStateWithLimit = nil
	srv := httptest.NewServer(serve.Handler(cfg))
	t.Cleanup(srv.Close)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.run(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	<-running
	return srv, p, dir
}

// holdQuestion asks heldInput as call id; out has what the hook prints, "" when it is let go.
func holdQuestion(t *testing.T, p *pageQuestions, id string) (out <-chan string) {
	t.Helper()
	done, held := make(chan string, 1), make(chan struct{})
	go func() {
		var text string
		_, _, _ = pageask.Hold(context.Background(), pageask.Waiting{Dir: p.dir, Pane: "%1", ID: id, Input: json.RawMessage(heldInput),
			OnHeld: func() { close(held) }, Take: func(b []byte) error { text = string(b); return nil }})
		done <- text
	}()
	select {
	case <-held:
	case text := <-done:
		t.Fatalf("not held: %q", text)
	}
	return done
}

func withCookie(c *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(c) } }

func questionReply(t *testing.T, p *pageQuestions, rest string) string {
	t.Helper()
	held := p.broker.List()
	if len(held) != 1 {
		t.Fatalf("held: %+v", held)
	}
	return `{"session":"asker","nonce":"` + held[0].ID + `","key":"` + held[0].Digest + `",` + rest + `}`
}

// A browser on a Mac sees the questions but answers them only with the right given by hand, which never covers permission
// prompts; a device that answers those answers questions too.
func TestQuestionsRight(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, p, dir := questionsServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	mac, phone := pairDevice(t, srv, dir, "Chrome on Mac", "all"), pairDevice(t, srv, dir, "iPhone", "all")
	on := func(right, device string) {
		t.Helper()
		if _, _, err := execute(t, "", "serve", right, "on", device+at); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(body string, edit func(*http.Request)) (int, string) {
		return call(t, srv, http.MethodPost, "/v1/manager/questions/reply", body, edit)
	}
	on("answers", "iPhone")
	out := holdQuestion(t, p, "toolu_1")
	body := questionReply(t, p, `"picks":[{"options":[1]}]`)

	if _, got := call(t, srv, http.MethodGet, "/v1/manager/dialogs", "", withCookie(mac)); !strings.Contains(got, "Which secret color?") || strings.Contains(got, `"read_only": false`) {
		t.Errorf("a Mac without the right sees %s", got)
	}
	if code, got := reply(body, withCookie(mac)); code != http.StatusForbidden || !strings.Contains(got, "dev serve questions") {
		t.Errorf("a Mac without the right answers: %d %s", code, got)
	}
	if code, _ := call(t, srv, http.MethodPost, "/v1/manager/questions/switch", `{"on":false}`, withCookie(mac)); code != http.StatusForbidden {
		t.Errorf("a Mac without the right switches: %d", code)
	}
	if len(p.broker.List()) != 1 {
		t.Fatal("the question is gone")
	}

	on("questions", "Chrome on Mac")
	for name, edit := range map[string]func(*http.Request){
		"no cookie":    func(*http.Request) {},
		"a bearer":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+mac.Value) },
		"another site": func(r *http.Request) { r.AddCookie(mac); r.Header.Set("Origin", "http://evil.example") },
		"a form":       func(r *http.Request) { r.AddCookie(mac); r.Header.Del("X-Dev-Page") },
	} {
		if code, _ := reply(body, edit); code != http.StatusForbidden && code != http.StatusUnauthorized {
			t.Errorf("reply with %s: %d", name, code)
		}
	}
	if code, got := reply(body, withCookie(mac)); code != http.StatusOK || !strings.Contains(got, `"sent"`) {
		t.Errorf("a Mac with the right: %d %s", code, got)
	}
	if got := <-out; !strings.Contains(got, `"answers":{"Which secret color?":"Plum"}`) {
		t.Errorf("the hook prints %s", got)
	}
	if code, _ := call(t, srv, http.MethodPost, "/v1/manager/dialogs/reply", replyBody, withCookie(mac)); code != http.StatusForbidden {
		t.Errorf("a Mac with the right to questions answers a permission prompt: %d", code)
	}
	if _, _, err := execute(t, "", "serve", "answers", "on", "Chrome on Mac"+at); err == nil || !strings.Contains(err.Error(), "a browser on a Mac") {
		t.Errorf("answers on for a Mac: %v", err)
	}

	out = holdQuestion(t, p, "toolu_2")
	if code, got := reply(questionReply(t, p, `"picks":[{"text":"my own teal words"}]`), withCookie(phone)); code != http.StatusOK || !strings.Contains(got, `"sent"`) {
		t.Errorf("a phone that answers prompts: %d %s", code, got)
	}
	<-out

	// A new pairing under the same name starts without
	again := pairDevice(t, srv, dir, "Chrome on Mac", "all")
	out = holdQuestion(t, p, "toolu_3")
	body = questionReply(t, p, `"terminal":true`)
	if code, _ := reply(body, withCookie(again)); code != http.StatusForbidden {
		t.Errorf("a new pairing: %d", code)
	}
	if code, got := reply(body, withCookie(phone)); code != http.StatusOK || !strings.Contains(got, `"terminal"`) {
		t.Errorf("to the terminal: %d %s", code, got)
	}
	if got := <-out; got != "" {
		t.Errorf("to the terminal the hook prints %s", got)
	}

	log, err := os.ReadFile(filepath.Join(dir, "answers.log"))
	if err != nil || strings.Count(string(log), "\n") != 3 {
		t.Errorf("log: %v\n%s", err, log)
	}
	for _, text := range []string{"secret", "Plum", "Teal", "my own"} {
		if strings.Contains(string(log), text) {
			t.Errorf("the log has %q: %s", text, log)
		}
	}
	for name, want := range map[string]os.FileMode{"questions.sock": 0o600, "answers.log": 0o600, "": 0o700} {
		if st, err := os.Stat(filepath.Join(dir, name)); err != nil || st.Mode().Perm() != want {
			t.Errorf("mode of %q: %v %v", name, st, err)
		}
	}
}

// Over a plain LAN address no device may answer, so no question waits there.
func TestQuestionsNotOverLAN(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, _, dir := questionsServer(t, serve.Loopback)
	phone := pairDevice(t, srv, dir, "iPhone", "all")
	if _, _, err := execute(t, "", "serve", "questions", "on", "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")"); err != nil {
		t.Fatal(err)
	}
	if may, err := (&serve.Auth{Dir: dir, BindKind: serve.LAN}).AnyMayAnswerQuestions(); may || err != nil {
		t.Errorf("some device may answer over LAN: %v, %v", may, err)
	}
	lan := httptest.NewServer(serve.Handler(serveConfig(io.Discard, dir, serve.LAN)))
	defer lan.Close()
	cookie := *phone
	cookie.Name = "dev_session_" + lan.URL[strings.LastIndex(lan.URL, ":")+1:]
	if code, _ := call(t, lan, http.MethodPost, "/v1/manager/questions/reply", `{"nonce":"n","key":"k","terminal":true}`, withCookie(&cookie)); code != http.StatusForbidden {
		t.Errorf("reply over LAN: %d", code)
	}
}

func TestQuestionsRefused(t *testing.T) {
	setupRulesEnv(t)
	srv, p, dir := questionsServer(t, serve.Loopback)
	device := "Chrome on Mac (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	pairDevice(t, srv, dir, "Chrome on Mac", "all")
	for _, args := range [][]string{{"on", device}, {"off", device}, {"switch", "off"}} {
		for _, tt := range []struct {
			name, env, want string
			terminal        bool
		}{
			{"an agent's session", "CLAUDECODE", "refused in an agent's session", true},
			{"a worker dev started", "DEV_AGENT", "refused in an agent's session", true},
			{"a bot", "DEV_BOT_PROCESS", "bot callers may only", true},
			{"no terminal", "", "refused outside a terminal", false},
		} {
			t.Run(args[0]+" in "+tt.name, func(t *testing.T) {
				withTerminal(t, tt.terminal)
				if tt.env != "" {
					t.Setenv(tt.env, "1")
				}
				if _, _, err := execute(t, "", append([]string{"serve", "questions"}, args...)...); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("%v, want %q", err, tt.want)
				}
			})
		}
	}
	if off, err := pageask.Off(dir); off || err != nil {
		t.Errorf("switch: off %v, %v", off, err)
	}
	if may, err := p.broker.Allowed(); may || err != nil {
		t.Errorf("a device has the right: %v, %v", may, err)
	}
}
