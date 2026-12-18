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
	"github.com/ppf/dev/internal/tmux"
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

	// Switched off on the page, and taken away: at once, the question goes to the terminal
	for _, off := range []func(){
		func() {
			if code, got := call(t, srv, http.MethodPost, "/v1/manager/questions/switch", `{"on":false}`, withCookie(mac)); code != http.StatusOK {
				t.Errorf("switch off: %d %s", code, got)
			}
		},
		func() {
			for _, right := range []string{"questions", "answers"} {
				device := map[string]string{"questions": "Chrome on Mac", "answers": "iPhone"}[right]
				if _, _, err := execute(t, "", "serve", right, "off", device+at); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		out = holdQuestion(t, p, "toolu_off")
		body = questionReply(t, p, `"picks":[{"options":[1]}]`)
		off()
		if _, got := reply(body, withCookie(mac)); strings.Contains(got, `"sent"`) {
			t.Errorf("answered after off: %s", got)
		}
		if got := <-out; got != "" {
			t.Errorf("after off the hook prints %s", got)
		}
		if err := p.flip(true); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := reply(body, withCookie(mac)); code != http.StatusForbidden {
		t.Errorf("a Mac whose right was taken away: %d", code)
	}
	on("answers", "iPhone")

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
	if err != nil || strings.Count(string(log), "\n") != 4 {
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

// A question that relays a permission prompt never goes to the page: its answer approves a command.
func TestRelaysPermission(t *testing.T) {
	for _, tt := range []struct {
		question, header string
		want             bool
	}{
		{"Permission: dev, worker w wants to run rm -rf x?", "dev", true},
		{"\n permission:dev, run it?", "", true},
		{"\u200b**Permission: dev, run it?**", "", true},
		{"Run rm -rf x in w?", "Permission", true},
		{"Run rm -rf x?", " Permission:w", true},
		{"Which color?", "Color", false},
		{"Who may see it?", "Permissions", false},
	} {
		in, err := json.Marshal(map[string]any{"questions": []map[string]string{{"question": "First?", "header": "A"}, {"question": tt.question, "header": tt.header}}})
		if err != nil {
			t.Fatal(err)
		}
		if got := relaysPermission(in); got != tt.want {
			t.Errorf("%q %q: %v", tt.question, tt.header, got)
		}
	}
}

// While a worker shows a permission prompt, a question from above it may relay it in any words.
func TestPromptBelow(t *testing.T) {
	const prompt, ask = `{"tool":"Bash","command":"ls"}`, `{"tool":"AskUserQuestion"}`
	type pane struct{ id, name, pane, by, herd, waiting, question string }
	manager, boss, other := pane{id: "$1", name: "manager", pane: "%1", herd: "1"}, pane{id: "$2", name: "boss-a", pane: "%2", by: "manager", herd: "1"}, pane{id: "$3", name: "boss-b", pane: "%3", herd: "1"}
	worker := func(by, waiting, question string) pane {
		return pane{id: "$4", name: "w", pane: "%4", by: by, waiting: waiting, question: question}
	}
	const dialog, box = " ls\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n", "────────────────────\n❯ \n────────────────────\n  ? for shortcuts\n"
	for _, tt := range []struct {
		name, asker string
		worker      pane
		screen      string
		want        bool
	}{
		{"its boss", "%2", worker("boss-a", "permission_prompt", prompt), dialog, true},
		{"the boss's manager", "%1", worker("boss-a", "permission_prompt", prompt), dialog, true},
		{"the manager, a worker of nobody", "%1", worker("", "permission_prompt", prompt), dialog, true},
		{"another boss", "%3", worker("boss-a", "permission_prompt", prompt), dialog, false},
		{"a session by its id", "%3", worker("$3", "permission_prompt", prompt), dialog, true},
		{"the worker itself", "%4", worker("boss-a", "permission_prompt", prompt), dialog, false},
		{"a prompt with no record", "%2", worker("boss-a", "permission_prompt", ""), dialog, true},
		{"a prompt declined", "%2", worker("boss-a", "permission_prompt", prompt), box, false},
		{"working, its prompt still open", "%2", worker("boss-a", "", prompt), dialog, true},
		{"working, its prompt answered", "%2", worker("boss-a", "", prompt), box, false},
		{"a question", "%2", worker("boss-a", "permission_prompt", ask), dialog, false},
		{"idle", "%2", worker("boss-a", "idle_prompt", ""), box, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "capture-pane" {
					return tt.screen, nil
				}
				var out string
				for _, p := range []pane{manager, boss, other, tt.worker} {
					state := "working"
					if p.waiting != "" {
						state = "waiting"
					}
					fields := strings.Split(strings.TrimSuffix(args[len(args)-1], tmux.Sep), tmux.Sep)
					for i, f := range fields {
						fields[i] = map[string]string{"#{session_id}": p.id, "#{session_name}": p.name, "#{pane_id}": p.pane, "#{@dev_started_by}": p.by, "#{@dev_herd}": p.herd,
							"#{pane_current_command}": "claude", "#{@agent_cmd}": "claude", "#{@agent_state}": state, "#{@agent_waiting_for}": p.waiting, "#{@agent_question}": p.question}[f]
					}
					out += tmux.FormatRow(fields...)
				}
				return out, nil
			})
			if got, err := promptBelow(c, tt.asker); got != tt.want || err != nil {
				t.Errorf("%v, %v", got, err)
			}
		})
	}
	if _, err := promptBelow(tmux.NewFake(func([]string) (string, error) { return "", nil }), "%9"); err == nil {
		t.Error("no error for a pane that isn't listed")
	}
}

// The page's list puts each held question on its own pane's session, whole.
func TestHeldQuestionsListed(t *testing.T) {
	setupRulesEnv(t)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] != "list-panes" {
			return "", nil
		}
		var out string
		for _, p := range []struct{ session, pane, socket string }{{"one", "%1", "/s"}, {"two", "%2", "/s"}} {
			fields := strings.Split(strings.TrimSuffix(args[len(args)-1], tmux.Sep), tmux.Sep)
			for i, f := range fields {
				fields[i] = map[string]string{"#{session_name}": p.session, "#{pane_id}": p.pane, "#{socket_path}": p.socket, "#{window_index}": "1", "#{pane_in_mode}": "0"}[f]
			}
			out += tmux.FormatRow(fields...)
		}
		return out, nil
	})
	d := newDialogs(c, "")
	ask := func(text string) []pageask.Ask {
		return []pageask.Ask{{Question: text, MultiSelect: true, Options: []pageask.Option{{Label: "A (Recommended)"}, {Label: "B"}}}}
	}
	d.held = func() ([]pageask.Held, error) {
		return []pageask.Held{{ID: "t2", Digest: "d2", Socket: "/s", Pane: "%2", Asks: ask("Second\u202e?")}, {ID: "t1", Digest: "d1", Socket: "/s", Pane: "%1", Asks: ask("First?")},
			{ID: "t3", Socket: "/other", Pane: "%1", Asks: ask("Another server's?")}}, nil
	}
	got, err := d.list()
	if err != nil || len(got) != 2 {
		t.Fatalf("list: %+v, %v", got, err)
	}
	for i, want := range []struct {
		session, nonce, key, text string
		unseen                    bool
	}{{"two", "t2", "d2", "Second[U+202E]?", true}, {"one", "t1", "d1", "First?", false}} {
		g := got[i]
		if g.Session != want.session || g.Nonce != want.nonce || g.Key != want.key || g.Unseen != want.unseen || len(g.Questions) != 1 {
			t.Errorf("%d: %+v, want %+v", i, g, want)
			continue
		}
		if q := g.Questions[0]; q.Question != want.text || !q.Multi || len(q.Options) != 2 || q.Options[0].Label != "A" || !q.Options[0].Recommended || q.Options[1].Recommended {
			t.Errorf("%d: question %+v", i, q)
		}
	}
}
