package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// answersPhone pairs an iPhone with srv; the func it returns gives that phone the right to answer permission prompts,
// which lets the broker hold approvals, or takes it away.
func answersQuestionsPhone(t *testing.T, srv *httptest.Server, dir string) func(on bool) {
	t.Helper()
	pairDevice(t, srv, dir, "iPhone", "all")
	set := func(on bool) {
		t.Helper()
		if err := serve.SetAnswers(dir, "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")", on); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	return set
}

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
	prompts := newDialogs(tmux.NewFake(func([]string) (string, error) { return "", nil }), filepath.Join(dir, "answers.log")) // no pane has one
	p := prompts.onPage(dir, &serve.Auth{Dir: dir, BindKind: kind})
	p.broker.Known = func(_, pane string) bool { return pane == "%1" }
	p.sessions = func(_, pane string) ([]string, error) { return map[string][]string{"%1": {"asker"}}[pane], nil }
	running := make(chan struct{})
	p.broker.OnRun = func() { p.ours.Store(true); close(running) }
	cfg.QuestionReply, cfg.QuestionsSwitch = p.reply, p.flip
	cfg.ManagerDialogReply = prompts.reply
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
		if err := p.flip(true, false); err != nil {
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

// codexHookInput is a Codex PermissionRequest hook's input for a shell command that runs in cwd.
func codexHookInput(t *testing.T, cwd, command, reason string) string {
	t.Helper()
	in, err := json.Marshal(map[string]any{
		"session_id": "01a2", "turn_id": "01a3", "transcript_path": "/x.jsonl", "cwd": cwd, "hook_event_name": "PermissionRequest",
		"model": "gpt-5.4", "permission_mode": "default", "tool_name": "Bash",
		"tool_input": map[string]string{"command": command, "description": reason, "sandbox_permissions": "require_escalated"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(in)
}

// hookTmux is the tmux a Codex hook asks, with what it was asked.
type hookTmux struct {
	mu    sync.Mutex
	asked []string
	cwds  []string                            // the folders the pane check got
	reply func(args []string) (string, error) // nil: none of its own
	opts  map[string]string                   // the pane options the hooks set, by name
	notes []string                            // the notes the hooks sent the coordinators: "page" or "plain"
}

var formatToken = regexp.MustCompile(`#\{([^}]+)\}`)

// userAnswers is where the pane's options say the user answers (agent.UserAnswers), and the notes sent so far.
func (h *hookTmux) userAnswers() (where, notes string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return agent.UserAnswers(h.opts[agent.OptUserAnswers], h.opts[agent.OptQuestion]), strings.Join(h.notes, " ")
}

// set keeps the options a tmux command sets or unsets on a pane.
func (h *hookTmux) set(args []string) {
	for len(args) > 0 {
		cmd := args
		if i := slices.Index(args, ";"); i >= 0 {
			cmd, args = args[:i], args[i+1:]
		} else {
			args = nil
		}
		switch {
		case len(cmd) == 6 && cmd[0] == "set-option" && cmd[1] == "-p":
			h.opts[cmd[4]] = cmd[5]
		case len(cmd) == 5 && cmd[0] == "set-option" && cmd[1] == "-pu":
			delete(h.opts, cmd[4])
		}
	}
}

func (h *hookTmux) folders() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.cwds, " ")
}

func (h *hookTmux) run(args []string) (string, error) {
	h.mu.Lock()
	h.asked = append(h.asked, strings.Join(args, " "))
	h.set(args)
	answers, question := h.opts[agent.OptUserAnswers], h.opts[agent.OptQuestion]
	h.mu.Unlock()
	switch {
	case args[0] == "display": // notify.OnPage: a pane with @dev_notify off
		return tmux.FormatRow("off", "", "0", "w", "$1", "", "", "", "0", "0", "0", "/tmp/tmux", "1", "", ""), nil
	case args[0] == "display-message" && strings.Contains(args[len(args)-1], agent.OptUserAnswers): // leavePage
		var row []string
		for _, m := range formatToken.FindAllStringSubmatch(args[len(args)-1], -1) {
			row = append(row, map[string]string{agent.OptUserAnswers: answers, agent.OptQuestion: question, "socket_path": "/tmp/tmux"}[m[1]])
		}
		return tmux.FormatRow(row...), nil
	case args[len(args)-1] == "#{socket_path}":
		return "/tmp/tmux\n", nil
	case h.reply != nil:
		return h.reply(args)
	}
	return "", nil
}

func (h *hookTmux) all() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.asked, "\n")
}

// codexHookTmux gives dev question --codex a tmux of its own; own is whether pane %1's codex runs the hook, nil for what
// the tmux itself says.
func codexHookTmux(t *testing.T, own *bool) *hookTmux {
	t.Helper()
	h := &hookTmux{opts: map[string]string{}}
	oldTmux, oldPane, oldHook := questionTmux, codexHookPane, pageHook
	t.Cleanup(func() { questionTmux, codexHookPane, pageHook = oldTmux, oldPane, oldHook })
	questionTmux = func() *tmux.Client { return tmux.NewFake(h.run) }
	pageHook = func(_ *tmux.Client, _ control.Clock, _ string, input []byte) error {
		note := "plain"
		if n, ok := inbox.FromHook("w", input); !ok || n.Kind != inbox.Decision {
			note = "none"
		} else if n.OnPage {
			note = "page"
		} else if where, _ := h.userAnswers(); where != "" {
			return nil // as WorkerHook: the user has it
		}
		h.mu.Lock()
		h.notes = append(h.notes, note)
		h.mu.Unlock()
		return nil
	}
	if own != nil {
		codexHookPane = func(_ *tmux.Client, cwd, pane string) (bool, error) {
			h.mu.Lock()
			h.cwds = append(h.cwds, cwd)
			h.mu.Unlock()
			return *own && pane == "%1", nil
		}
	}
	return h
}

type hookEnd struct {
	out, errOut string
	err         error
}

// codexHook runs dev question --codex on input in pane; its end comes once the hook is over.
func codexHook(t *testing.T, pane, input string) <-chan hookEnd {
	t.Helper()
	t.Setenv("TMUX_PANE", pane)
	done := make(chan hookEnd, 1)
	go func() {
		out, errOut, err := execute(t, input, "question", "--codex")
		done <- hookEnd{out, errOut, err}
	}()
	return done
}

// over is how the hook behind done ended; a hook still holding its call fails the test.
func over(t *testing.T, done <-chan hookEnd) hookEnd {
	t.Helper()
	select {
	case end := <-done:
		return end
	case <-time.After(10 * time.Second):
		t.Fatal("the hook is still running")
		return hookEnd{}
	}
}

// heldApproval is the approval the hook behind done holds, once its pane says so.
func heldApproval(t *testing.T, p *pageQuestions, h *hookTmux, done <-chan hookEnd) pageask.Held {
	t.Helper()
	for range 500 {
		select {
		case end := <-done:
			t.Fatalf("not held: %+v", end)
		default:
		}
		if _, notes := h.userAnswers(); len(p.broker.List()) == 1 && notes != "" { // the last the hook does once held
			return p.broker.List()[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("not held in 5 s")
	return pageask.Held{}
}

const (
	codexAllow = `{"hookSpecificOutput":{"decision":{"behavior":"allow"},"hookEventName":"PermissionRequest"}}` + "\n"
	codexDeny  = `{"hookSpecificOutput":{"decision":{"behavior":"deny","message":"Denied by the user on the manager page"},"hookEventName":"PermissionRequest"}}` + "\n"
)

// The Codex hook prints exactly the user's decision, and only an approval's answer gives one: picks never allow a command.
func TestCodexApprovalOnPage(t *testing.T) {
	srv, p, dir := questionsServer(t, serve.Loopback)
	answersQuestionsPhone(t, srv, dir)
	own := true
	for _, tt := range []struct {
		name  string
		allow bool
		want  string
	}{{"allow", true, codexAllow}, {"deny", false, codexDeny}} {
		h := codexHookTmux(t, &own)
		done := codexHook(t, "%1", codexHookInput(t, "/w", "ls -la", "Why"))
		held := heldApproval(t, p, h, done)
		if a := held.Approval; a == nil || a.Command != "ls -la" || a.Reason != "Why" || a.Cwd != "/w" || held.Pane != "%1" || held.Socket != "/tmp/tmux" {
			t.Fatalf("%s: held %+v %+v", tt.name, held, held.Approval)
		}
		if got := h.folders(); got != "/w" {
			t.Errorf("%s: the pane was checked for the folder %q", tt.name, got)
		}
		if got, err := p.broker.Answer(held.ID, held.Digest, []pageask.Pick{{Options: []int{0}}}); got != "" || err == nil {
			t.Errorf("%s: picks on an approval: %q %v", tt.name, got, err)
		}
		select {
		case end := <-done:
			t.Fatalf("%s: picks ended the hook: %+v", tt.name, end)
		case <-time.After(50 * time.Millisecond):
		}
		if got, err := p.broker.AnswerApproval(held.ID, held.Digest, tt.allow); got != pageask.Sent || err != nil {
			t.Fatalf("%s: %q %v", tt.name, got, err)
		}
		if end := over(t, done); end.out != tt.want || end.errOut != "" || end.err != nil {
			t.Errorf("%s: the hook ends with %+v", tt.name, end)
		}
		// Read once the hook is over: it records the pane after the mark heldApproval waits for
		asked := h.all()
		if !strings.Contains(asked, "set-option -p -t %1 "+agent.OptUserAnswers+" "+held.ID+" "+strconv.Itoa(os.Getpid())) ||
			!strings.Contains(asked, "@agent_state waiting") || !strings.Contains(asked, "@agent_waiting_for permission_prompt") {
			t.Errorf("%s: the pane while held:\n%s", tt.name, asked)
		}
		// Never working by this hook: another approval of the pane may still wait
		if strings.Contains(asked, agent.InTerminal) || strings.Contains(asked, "@agent_state working") {
			t.Errorf("%s: the pane after the answer:\n%s", tt.name, asked)
		}
		// Answered: the user answers nothing there any more, and no second note says so
		if where, notes := h.userAnswers(); where != "" || notes != "page" || h.opts[agent.OptQuestion]+h.opts[agent.OptUserAnswers] != "" {
			t.Errorf("%s: after the answer the user answers %q, notes %q, options %v", tt.name, where, notes, h.opts)
		}
	}
}

// holdTwoApprovals holds two approvals of pane %1, and gives them with the end of each hook, by command.
func holdTwoApprovals(t *testing.T, p *pageQuestions, h *hookTmux) (held []pageask.Held, ends map[string]<-chan hookEnd) {
	t.Helper()
	ends = map[string]<-chan hookEnd{}
	for i, command := range []string{"ls one", "ls two"} {
		ends[command] = codexHook(t, "%1", codexHookInput(t, "/w", command, "Why"))
		// One after the other: a test's environment isn't set from two goroutines at once
		for wait := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			_, notes := h.userAnswers()
			if held = p.broker.List(); len(held) == i+1 && notes == strings.TrimSpace(strings.Repeat("page ", i+1)) {
				break
			}
			if time.Now().After(wait) {
				t.Fatalf("held %+v, notes %q", held, notes)
			}
		}
	}
	return held, ends
}

// Two commands of one answer are two cards of one pane, each answered by its own id. Whichever ends first, the pane goes
// on saying the user answers on the page while the other waits, also after a command that ran recorded it working.
func TestCodexApprovalsTwoAtOnce(t *testing.T) {
	srv, p, dir := questionsServer(t, serve.Loopback)
	answersQuestionsPhone(t, srv, dir)
	own := true
	for _, namedFirst := range []bool{true, false} {
		h := codexHookTmux(t, &own)
		held, ends := holdTwoApprovals(t, p, h)
		cards := []serve.LiveDialog{heldDialog(held[0], dialogPane{Session: "w"}), heldDialog(held[1], dialogPane{Session: "w"})}
		if cards[0].Nonce == cards[1].Nonce || cards[0].Key == cards[1].Key || cards[0].Body == cards[1].Body || cards[0].ReadOnly || cards[1].ReadOnly {
			t.Fatalf("the two cards: %+v", cards)
		}
		// The mark names the one that wrote last
		first, second := held[0], held[1]
		if strings.HasPrefix(h.opts[agent.OptUserAnswers], first.ID+" ") != namedFirst {
			first, second = second, first
		}
		if got, err := p.broker.AnswerApproval(first.ID, first.Digest, true); got != pageask.Sent || err != nil {
			t.Fatalf("allow: %q %v", got, err)
		}
		if end := over(t, ends[first.Approval.Command]); end.out != codexAllow || end.errOut != "" {
			t.Errorf("the one allowed ends with %+v", end)
		}
		where, _ := h.userAnswers()
		state, waitsFor := agent.OnPageState(agent.Working, "", h.opts[agent.OptUserAnswers], h.opts[agent.OptQuestion])
		if l := p.broker.List(); len(l) != 1 || l[0].ID != second.ID || where != agent.OnPage || !strings.HasPrefix(h.opts[agent.OptUserAnswers], second.ID+" ") ||
			state != agent.Waiting || waitsFor != agent.PermissionPrompt {
			t.Errorf("named first %v: after the first answer held %+v, the user answers %q by %q, a working pane reads %s", namedFirst, l, where, h.opts[agent.OptUserAnswers], state)
		}
		if got, err := p.broker.AnswerApproval(second.ID, second.Digest, false); got != pageask.Sent || err != nil {
			t.Fatalf("deny: %q %v", got, err)
		}
		if end := over(t, ends[second.Approval.Command]); end.out != codexDeny || end.errOut != "" {
			t.Errorf("the one denied ends with %+v", end)
		}
		if where, notes := h.userAnswers(); where != "" || notes != "page page" || h.opts[agent.OptQuestion]+h.opts[agent.OptUserAnswers] != "" {
			t.Errorf("named first %v: after both the user answers %q, notes %q, options %v", namedFirst, where, notes, h.opts)
		}
	}
}

// Of two approvals of one pane one goes to the terminal, whichever the mark named: the pane goes on saying the user
// answers the other on the page, and once that is answered, that they answer in the terminal.
func TestCodexApprovalsOneToTerminal(t *testing.T) {
	srv, p, dir := questionsServer(t, serve.Loopback)
	answersQuestionsPhone(t, srv, dir)
	own := true
	for _, namedFirst := range []bool{true, false} {
		h := codexHookTmux(t, &own)
		held, ends := holdTwoApprovals(t, p, h)
		taken, kept := held[0], held[1]
		if strings.HasPrefix(h.opts[agent.OptUserAnswers], taken.ID+" ") != namedFirst {
			taken, kept = kept, taken
		}
		if got, err := p.broker.ToTerminal(taken.ID, taken.Digest); got != pageask.Terminal || err != nil {
			t.Fatalf("to the terminal: %q %v", got, err)
		}
		if end := over(t, ends[taken.Approval.Command]); end.out != "" || end.errOut != "" {
			t.Errorf("the one taken ends with %+v", end)
		}
		if where, notes := h.userAnswers(); where != agent.OnPage || !strings.HasPrefix(h.opts[agent.OptUserAnswers], kept.ID+" ") || notes != "page page" {
			t.Errorf("named first %v: one taken, the user answers %q by %q, notes %q", namedFirst, where, h.opts[agent.OptUserAnswers], notes)
		}
		if got, err := p.broker.AnswerApproval(kept.ID, kept.Digest, true); got != pageask.Sent || err != nil {
			t.Fatalf("allow: %q %v", got, err)
		}
		if end := over(t, ends[kept.Approval.Command]); end.out != codexAllow || end.errOut != "" {
			t.Errorf("the one allowed ends with %+v", end)
		}
		if where, notes := h.userAnswers(); where != agent.InTerminal || h.opts[agent.OptUserAnswers] != taken.ID+" "+agent.InTerminal || notes != "page page" {
			t.Errorf("named first %v: the other allowed, the user answers %q by %q, notes %q", namedFirst, where, h.opts[agent.OptUserAnswers], notes)
		}
	}
}

// A hook stopped while it holds (Codex interrupted) takes its mark and sends no note: no dialog opens.
func TestCodexApprovalStopped(t *testing.T) {
	_, _, dir := questionsServer(t, serve.Loopback)
	h := codexHookTmux(t, nil)
	c := questionTmux()
	if err := agent.MarkApproval(c, "%1", "Bash", "a", strconv.Itoa(os.Getpid()), ""); err != nil {
		t.Fatal(err)
	}
	if err := leavePage(c, dir, "%1", "Bash", "a", []byte(codexHookInput(t, "/w", "ls", "Why")), pageHold{held: true, stopped: true}); err != nil {
		t.Fatal(err)
	}
	if where, notes := h.userAnswers(); where != "" || notes != "" || len(h.opts) != 0 {
		t.Errorf("stopped, the user answers %q, notes %q, options %v", where, notes, h.opts)
	}
}

// What the page can't answer stays silent, so Codex's own dialog opens: stdout empty, exit 0.
func TestCodexApprovalLetGo(t *testing.T) {
	srv, p, dir := questionsServer(t, serve.Loopback)
	allowed := answersQuestionsPhone(t, srv, dir)
	own := true
	h := codexHookTmux(t, &own)
	ask := codexHookInput(t, "/w", "ls", "Why")
	silent := func(name string, end hookEnd) {
		t.Helper()
		if end.out != "" || end.errOut != "" || end.err != nil {
			t.Errorf("%s: the hook ends with %+v", name, end)
		}
		if held := p.broker.List(); len(held) != 0 {
			t.Errorf("%s: held %+v", name, held)
		}
	}

	done := codexHook(t, "%1", ask)
	held := heldApproval(t, p, h, done)
	if got, err := p.broker.ToTerminal(held.ID, held.Digest); got != pageask.Terminal || err != nil {
		t.Fatalf("to the terminal: %q %v", got, err)
	}
	silent("to the terminal", over(t, done))
	if asked := h.all(); !strings.HasSuffix(asked, "set-option -p -t %1 "+agent.OptUserAnswers+" "+held.ID+" "+agent.InTerminal) {
		t.Errorf("the pane after a let-go to the terminal:\n%s", asked)
	}
	if where, notes := h.userAnswers(); where != agent.InTerminal || notes != "page" {
		t.Errorf("taken to the terminal the user answers %q, notes %q", where, notes)
	}

	// Let go by the switch while held: Codex's dialog opens with nobody told to leave it, so the plain note goes out again
	h = codexHookTmux(t, &own)
	done = codexHook(t, "%1", ask)
	heldApproval(t, p, h, done)
	if where, notes := h.userAnswers(); where != agent.OnPage || notes != "page" || strings.Contains(h.opts[agent.OptQuestion], "ls") {
		t.Errorf("held, the user answers %q, notes %q, the question %s", where, notes, h.opts[agent.OptQuestion])
	}
	if err := p.flip(false, true); err != nil {
		t.Fatal(err)
	}
	silent("switched off while held", over(t, done))
	if where, notes := h.userAnswers(); where != "" || notes != "page plain" || h.opts[agent.OptQuestion]+h.opts[agent.OptUserAnswers] != "" {
		t.Errorf("switched off while held the user answers %q, notes %q, options %v", where, notes, h.opts)
	}
	if err := p.flip(true, true); err != nil {
		t.Fatal(err)
	}

	h = codexHookTmux(t, &own)
	allowed(false)
	silent("no answers device", over(t, codexHook(t, "%1", ask)))
	allowed(true)
	if err := pageask.Switch(dir, false); err != nil {
		t.Fatal(err)
	}
	silent("switch off", over(t, codexHook(t, "%1", ask)))
	if err := pageask.Switch(dir, true); err != nil {
		t.Fatal(err)
	}
	if asked := h.all(); !strings.Contains(asked, "#{socket_path}") || strings.Contains(asked, "set-option") {
		t.Errorf("a hook let go at once wrote to its pane:\n%s", asked)
	}

	// Refused before tmux or the page hears of it
	h = codexHookTmux(t, &own)
	edit := func(key string, value any) string {
		var in map[string]any
		if err := json.Unmarshal([]byte(ask), &in); err != nil {
			t.Fatal(err)
		}
		in[key] = value
		out, _ := json.Marshal(in)
		return string(out)
	}
	for name, input := range map[string]string{
		"another event":            edit("hook_event_name", "PreToolUse"),
		"apply_patch":              edit("tool_name", "apply_patch"),
		"a patch as text":          edit("tool_input", "*** Begin Patch"),
		"a field dev doesn't know": edit("tool_input", map[string]string{"command": "ls", "workdir": "/"}),
		"not JSON":                 "not json",
		"a NUL in the command":     codexHookInput(t, "/w", "ls\x00; rm -rf ~", "Why"),
		"a line drawn over":        codexHookInput(t, "/w", "rm -rf ~\r\x1b[2Kls", "Why"),
		"a bidi mark":              codexHookInput(t, "/w", "ls \u202e", "Why"),
		"a zero-width space":       codexHookInput(t, "/w", "ls\u200b", "Why"),
		"an unseen reason":         codexHookInput(t, "/w", "ls", "Why\u202e"),
		"an unseen folder":         codexHookInput(t, "/w\u202e", "ls", "Why"),
		"a command too long":       codexHookInput(t, "/w", strings.Repeat("a", maxOpenCodeBody+1), "Why"),
		// It shows as "cat x" and runs a program of that name
		"a no-break space":             codexHookInput(t, "/w", "cat\u00a0x", "Why"),
		"a no-break space in a folder": codexHookInput(t, "/w\u00a0x", "ls", "Why"),
	} {
		silent(name, over(t, codexHook(t, "%1", input)))
	}
	if asked := h.all(); asked != "" {
		t.Errorf("tmux was asked for a call the page never takes:\n%s", asked)
	}

	// A folder the broker would refuse: said on stderr, nothing held
	end := over(t, codexHook(t, "%1", edit("cwd", "w")))
	if end.out != "" || !strings.Contains(end.errOut, "❌ dev question: ") || end.err != nil || len(p.broker.List()) != 0 {
		t.Errorf("a folder that isn't absolute: %+v", end)
	}

	// Only the exact key names the folder, for the card as for the pane
	done = codexHook(t, "%1", strings.TrimSuffix(ask, "}")+`,"CWD":"/other"}`)
	if held = heldApproval(t, p, h, done); held.Approval == nil || held.Approval.Cwd != "/w" || !strings.HasSuffix(h.folders(), " /w") {
		t.Errorf("a second folder in other letters: %+v, the pane checked for %q", held.Approval, h.folders())
	}
	if _, err := p.broker.ToTerminal(held.ID, held.Digest); err != nil {
		t.Fatal(err)
	}
	silent("a second folder in other letters", over(t, done))

	// The longest command a card takes, and a no-break space where it is only a space
	done = codexHook(t, "%1", codexHookInput(t, "/w", strings.Repeat("a", maxOpenCodeBody), "Why\u00a0?"))
	if held = heldApproval(t, p, h, done); held.Approval == nil || len(held.Approval.Command) != maxOpenCodeBody {
		t.Errorf("the longest command: %d bytes held", len(held.Approval.Command))
	}
	if _, err := p.broker.ToTerminal(held.ID, held.Digest); err != nil {
		t.Fatal(err)
	}
	silent("the longest command", over(t, done))
}

// An approval is asked only for the pane whose own codex runs the hook: never for the one Codex pane in its directory.
func TestCodexApprovalOwnPane(t *testing.T) {
	srv, p, dir := questionsServer(t, serve.Loopback)
	answersQuestionsPhone(t, srv, dir)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ask := codexHookInput(t, cwd, "ls", "Why")
	h := codexHookTmux(t, nil)
	h.reply = func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			return "", &tmux.Error{Stderr: "can't find pane: %9", Err: errors.New("exit status 1")}
		case "list-panes": // the match by directory would take it
			return tmux.FormatRow("%1", "codex", cwd, ""), nil
		}
		return "", nil
	}
	for name, pane := range map[string]string{"no TMUX_PANE": "", "a pane that is gone": "%9"} {
		end := over(t, codexHook(t, pane, ask))
		if end.out != "" || end.errOut != "" || end.err != nil || len(p.broker.List()) != 0 {
			t.Errorf("%s: %+v, held %+v", name, end, p.broker.List())
		}
	}
	if asked := h.all(); strings.Contains(asked, "list-panes") || strings.Contains(asked, "#{socket_path}") {
		t.Errorf("the hook looked for a pane by its directory, or went on:\n%s", asked)
	}

	// Another session's hook, run where pane %1's codex doesn't run it
	own := false
	h = codexHookTmux(t, &own)
	if end := over(t, codexHook(t, "%1", ask)); end.out != "" || end.errOut != "" || end.err != nil || len(p.broker.List()) != 0 || strings.Contains(h.all(), "#{socket_path}") {
		t.Errorf("not its own pane: %+v", end)
	}
	codexHookPane = func(*tmux.Client, string, string) (bool, error) { return true, errors.New("no ps") }
	if end := over(t, codexHook(t, "%1", ask)); end.out != "" || !strings.Contains(end.errOut, "no ps") || end.err != nil || len(p.broker.List()) != 0 || strings.Contains(h.all(), "#{socket_path}") {
		t.Errorf("a pane check that fails: %+v", end)
	}

	// A call's pane: its own, and still kept from the page
	own = true
	h = codexHookTmux(t, &own)
	h.reply = func(args []string) (string, error) {
		if args[len(args)-1] == "#{@dev_call}" {
			return "1\n", nil
		}
		return "", nil
	}
	if end := over(t, codexHook(t, "%1", ask)); end.out != "" || end.errOut != "" || end.err != nil || len(p.broker.List()) != 0 || !strings.Contains(h.all(), "#{@dev_call}") || strings.Contains(h.all(), "#{socket_path}") {
		t.Errorf("a call's pane: %+v\n%s", end, h.all())
	}

	codexHookPane = func(*tmux.Client, string, string) (bool, error) { panic("boom") }
	if end := over(t, codexHook(t, "%1", ask)); end.out != "" || !strings.Contains(end.errOut, "boom") || end.err != nil {
		t.Errorf("a panic, which would exit 2 and deny: %+v", end)
	}
}
