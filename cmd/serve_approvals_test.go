package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// A held approval's card shows all a decision needs, as it runs, and has buttons only for what the hook would hold.
func TestHeldApprovalCard(t *testing.T) {
	pane := dialogPane{Session: "w", Project: "proj"}
	card := func(a pageask.Approval, answering bool) serve.LiveDialog {
		return heldDialog(pageask.Held{ID: "turn-1", Digest: "dig", At: 7, Approval: &a, Answering: answering}, pane)
	}
	plain := pageask.Approval{Tool: "Bash", Command: "rm -rf build\nls", Reason: "Clean up", Sandbox: "require_escalated", Cwd: "/w/x"}
	d := card(plain, false)
	if d.Session != "w" || d.Project != "proj" || d.Agent != "Codex" || d.Tool != "Bash" || d.Head != "Clean up" || d.Body != plain.Command || d.Cwd != "/w/x" ||
		d.CommandSHA256 != sha(plain.Command) || d.Nonce != "turn-1" || d.Key != "dig" || d.OpenedAt != 7 || d.Note != "Runs outside the sandbox" ||
		!d.Held || d.ReadOnly || d.Unseen || d.Answered || d.Title != "" || len(d.Questions) != 0 || d.GotoCmd != "dev goto w" {
		t.Errorf("card: %+v", d)
	}
	if len(d.Options) != 2 || d.Options[0] != (serve.LiveDialogOption{Num: 1, Label: "Allow once"}) || d.Options[1] != (serve.LiveDialogOption{Num: 2, Label: "Deny"}) {
		t.Errorf("options: %+v", d.Options)
	}
	inside := plain
	inside.Sandbox = ""
	if d := card(inside, false); d.Note != "" || d.ReadOnly {
		t.Errorf("in the sandbox: %+v", d)
	}
	if d := card(plain, true); !d.ReadOnly || !d.Answered || d.Unseen {
		t.Errorf("answering: %+v", d)
	}

	with := func(edit func(*pageask.Approval)) pageask.Approval {
		a := plain
		edit(&a)
		return a
	}
	for name, tt := range map[string]struct {
		a     pageask.Approval
		shown string // in the card, where the reader sees it
	}{
		"a NUL":                        {with(func(a *pageask.Approval) { a.Command = "ls\x00; rm -rf ~" }), "ls[U+0000]; rm -rf ~"},
		"a line drawn over":            {with(func(a *pageask.Approval) { a.Command = "rm -rf ~\r\x1b[2Kls" }), "rm -rf ~[U+000D][U+001B][2Kls"},
		"a bidi mark":                  {with(func(a *pageask.Approval) { a.Command = "ls \u202e" }), "ls [U+202E]"},
		"a zero-width space":           {with(func(a *pageask.Approval) { a.Command = "ls\u200b" }), "ls[U+200B]"},
		"a no-break space":             {with(func(a *pageask.Approval) { a.Command = "cat\u00a0x" }), "cat[U+00A0]x"},
		"an unseen reason":             {with(func(a *pageask.Approval) { a.Reason = "Why\u202e" }), "Why[U+202E]"},
		"an unseen folder":             {with(func(a *pageask.Approval) { a.Cwd = "/w\u202e" }), "/w[U+202E]"},
		"a no-break space in a folder": {with(func(a *pageask.Approval) { a.Cwd = "/w\u00a0x" }), "/w[U+00A0]x"},
		"a space after a backslash":    {with(func(a *pageask.Approval) { a.Command = "echo \\ \ntouch marker" }), "echo \\[U+0020]\ntouch marker"},
		"a tab at the end of a line":   {with(func(a *pageask.Approval) { a.Command = "cat <<EOF\nEOF\t\nls" }), "EOF[U+0009]\nls"},
		"a space at the end":           {with(func(a *pageask.Approval) { a.Command = "rm x\\ " }), "rm x\\[U+0020]"},
		"a folder that ends in one":    {with(func(a *pageask.Approval) { a.Cwd = "/w/x " }), "/w/x[U+0020]"},
	} {
		d := card(tt.a, false)
		if !d.ReadOnly || !d.Unseen || d.Answered || !strings.Contains(d.Head+"\n"+d.Body+"\n"+d.Cwd, tt.shown) || d.CommandSHA256 != sha(tt.a.Command) {
			t.Errorf("%s: %+v", name, d)
		}
		if approvalOnPage(tt.a) {
			t.Errorf("%s: the hook would hold what the card can't answer", name)
		}
	}
	if goesOn := with(func(a *pageask.Approval) { a.Command = "echo \\\n  a  b\tc" }); card(goesOn, false).ReadOnly || !approvalOnPage(goesOn) {
		t.Error("a command that goes on over a line, with nothing after the backslash, has no buttons")
	}
	if nbsp := with(func(a *pageask.Approval) { a.Reason = "Why\u00a0this" }); !approvalOnPage(nbsp) {
		t.Error("a no-break space in the reason stops the hook from holding")
	} else if d := card(nbsp, false); d.ReadOnly || d.Unseen || d.Head != "Why\u00a0this" {
		t.Errorf("a no-break space in the reason: %+v", d)
	}
	if d := card(with(func(a *pageask.Approval) { a.Command = "echo \u2714\ufe0f" }), false); !d.ReadOnly {
		t.Errorf("an emoji's selector, which the hook doesn't hold: %+v", d)
	}
	long := with(func(a *pageask.Approval) { a.Command = strings.Repeat("a", maxOpenCodeBody+1) })
	if d := card(long, false); !d.ReadOnly || d.Unseen || len(d.Body) > maxOpenCodeBody+len("…") {
		t.Errorf("a command too long: read only %v, unseen %v, %d bytes", d.ReadOnly, d.Unseen, len(d.Body))
	}
}

// holdApproval asks the broker to approve command, with reason "Why this" in /w; out has what the hook would print, ""
// when it is let go.
func holdApproval(t *testing.T, p *pageQuestions, command string) (pageask.Held, <-chan string) {
	t.Helper()
	id, call, ok := pageask.HookApproval([]byte(codexHookInput(t, "/w", command, "Why this")))
	if !ok {
		t.Fatal("no approval in the hook's input")
	}
	done, held := make(chan string, 1), make(chan struct{})
	go func() {
		var text string
		_, _, _ = pageask.Hold(context.Background(), pageask.Waiting{Dir: p.dir, Pane: "%1", ID: id, Input: call, Approval: true, Cwd: "/w",
			OnHeld: func() { close(held) }, Take: func(b []byte) error { text = string(b); return nil }})
		done <- text
	}()
	select {
	case <-held:
	case text := <-done:
		t.Fatalf("not held: %q", text)
	}
	for _, h := range p.broker.List() {
		if h.ID == id {
			return h, done
		}
	}
	t.Fatal("held, but not listed")
	return pageask.Held{}, nil
}

func approvalReply(h pageask.Held, rest string) string {
	return fmt.Sprintf(`{"session":"asker","nonce":%q,"key":%q,"command_sha256":%q,%s}`, h.ID, h.Digest, sha(h.Approval.Command), rest)
}

// An approval is held only for a device that answers permission prompts, and answered only by one: the right to
// questions shows only that something waits, and can't even send it to the terminal.
func TestApprovalsRight(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, p, dir := questionsServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	mac, phone, pad := pairDevice(t, srv, dir, "Chrome on Mac", "all"), pairDevice(t, srv, dir, "iPhone", "all"), pairDevice(t, srv, dir, "iPad", "all")
	set := func(right, to, device string) error {
		_, _, err := execute(t, "", "serve", right, to, device+at)
		return err
	}
	answer := func(body string, c *http.Cookie) (int, string) {
		return call(t, srv, http.MethodPost, "/v1/manager/dialogs/reply", body, withCookie(c))
	}
	asQuestion := func(body string, c *http.Cookie) (int, string) {
		return call(t, srv, http.MethodPost, "/v1/manager/questions/reply", body, withCookie(c))
	}
	list := func(c *http.Cookie) string {
		_, got := call(t, srv, http.MethodGet, "/v1/manager/dialogs", "", withCookie(c))
		_, got, _ = strings.Cut(got, `"session": "asker"`) // after the permission prompt beside it
		return got
	}
	stillHeld := func(what string) {
		t.Helper()
		if held := p.broker.List(); len(held) != 1 || held[0].Answering {
			t.Fatalf("%s: held %+v", what, held)
		}
	}
	const command = "echo secret-cmd"
	id, input, _ := pageask.HookApproval([]byte(codexHookInput(t, "/w", command, "Why this")))
	notHeld := func(what string) {
		t.Helper()
		_, let, err := pageask.Hold(context.Background(), pageask.Waiting{Dir: p.dir, Pane: "%1", ID: id, Input: input, Approval: true, Cwd: "/w"})
		if let != pageask.LetNobody || err != nil {
			t.Errorf("%s: let %q, %v", what, let, err)
		}
	}

	notHeld("no device with a right")
	if err := set("questions", "on", "Chrome on Mac"); err != nil {
		t.Fatal(err)
	}
	notHeld("a device with the right to questions")
	if err := set("answers", "on", "Chrome on Mac"); err == nil || !strings.Contains(err.Error(), "a browser on a Mac") {
		t.Errorf("answers on for a Mac: %v", err)
	}
	if err := set("answers", "on", "iPhone"); err != nil {
		t.Fatal(err)
	}

	held, out := holdApproval(t, p, command)
	allow := approvalReply(held, `"option":1`)
	second, secondOut := holdApproval(t, p, command+" two")
	for name, c := range map[string]*http.Cookie{"a Mac with the right to questions": mac, "a device with no right": pad} {
		_, got := call(t, srv, http.MethodGet, "/v1/manager/dialogs", "", withCookie(c))
		for _, secret := range []string{"secret-cmd", "Why this", `"/w"`, "sandbox", "Allow once", held.ID, held.Digest, sha(command)} {
			if strings.Contains(got, secret) {
				t.Errorf("%s gets %q: %s", name, secret, got)
			}
		}
		if got := list(c); !strings.Contains(got, `"no_right": true`) || !strings.Contains(got, `"read_only": true`) || !strings.Contains(got, `"held": true`) ||
			!strings.Contains(got, `"agent": "Codex"`) || strings.Contains(got, `"asker"`) { // one card for both
			t.Errorf("%s sees %s", name, got)
		}
	}
	if code, got := answer(approvalReply(second, `"terminal":true`), phone); code != http.StatusOK {
		t.Fatalf("the second one to the terminal: %d %s", code, got)
	}
	<-secondOut
	got := list(phone)
	for _, want := range []string{`"read_only": false`, `"agent": "Codex"`, `"tool": "Bash"`, `"head": "Why this"`, `"body": "echo secret-cmd"`, `"cwd": "/w"`, `"held": true`,
		`"note": "Runs outside the sandbox"`, `"label": "Allow once"`, `"label": "Deny"`, `"command_sha256": "` + sha(command) + `"`} {
		if !strings.Contains(got, want) {
			t.Errorf("the phone's card lacks %s: %s", want, got)
		}
	}
	if strings.Contains(got, `"questions"`) || strings.Contains(got, `"permanent"`) {
		t.Errorf("the phone's card: %s", got)
	}
	if code, got := answer(allow, mac); code != http.StatusForbidden || !strings.Contains(got, "dev serve answers") {
		t.Errorf("a Mac with the right to questions allows: %d %s", code, got)
	}
	for name, c := range map[string]*http.Cookie{"the Mac": mac, "the phone": phone} {
		for _, rest := range []string{`"terminal":true`, `"picks":[{"options":[0]}]`} {
			if code, got := asQuestion(approvalReply(held, rest), c); code != http.StatusForbidden && code != http.StatusBadRequest {
				t.Errorf("%s answers it as a question with %s: %d %s", name, rest, code, got)
			}
		}
	}
	if code, _ := call(t, srv, http.MethodPost, "/v1/manager/dialogs/reply", allow, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+phone.Value) }); code != http.StatusForbidden {
		t.Errorf("a bearer allows: %d", code)
	}
	stillHeld("after the replies of no right")

	// The pane went to another session, or is gone: a reply to the card of before does nothing
	sessions := p.sessions
	for want, in := range map[string][]string{"changed": {"mover"}, "gone": nil} {
		p.sessions = func(_, _ string) ([]string, error) { return in, nil }
		for _, body := range []string{allow, approvalReply(held, `"terminal":true`)} {
			if code, got := answer(body, phone); code != http.StatusConflict || !strings.Contains(got, `"`+want+`"`) {
				t.Errorf("the pane in %q, %s: %d %s", in, body, code, got)
			}
		}
	}
	p.sessions = func(_, _ string) ([]string, error) { return nil, errors.New("no tmux") }
	if code, got := answer(allow, phone); code != http.StatusConflict || !strings.Contains(got, "nothing was sent") {
		t.Errorf("the panes not read: %d %s", code, got)
	}
	p.sessions = sessions
	stillHeld("after the replies of another session")

	other := held
	other.Digest = "0000"
	for name, body := range map[string]string{
		"another session":        strings.Replace(allow, `"asker"`, `"mover"`, 1),
		"another command's hash": strings.Replace(allow, sha(command), sha("echo other"), 1),
		"no hash":                strings.Replace(allow, sha(command), "", 1),
		"another key":            approvalReply(other, `"option":1`),
		"option 3":               approvalReply(held, `"option":3`),
	} {
		if code, got := answer(body, phone); code != http.StatusConflict || !strings.Contains(got, `"changed"`) {
			t.Errorf("%s: %d %s", name, code, got)
		}
	}
	stillHeld("after the replies that don't match")

	// The route's own look at the right passed, and then the reply waited for the log
	for _, req := range []serve.DialogReply{{Option: 1}, {Terminal: true}} {
		req.Session, req.Nonce, req.Key, req.CommandSHA256 = "asker", held.ID, held.Digest, sha(command)
		var refused serve.Refused
		if _, ok, err := p.replyApproval(req, &answerEntry{}, func() bool { return false }); !ok || !errors.As(err, &refused) || refused.Code != http.StatusForbidden {
			t.Errorf("the right gone meanwhile, %+v: %v, %v", req, ok, err)
		}
	}
	stillHeld("after the right went meanwhile")

	if code, got := answer(allow, phone); code != http.StatusOK || !strings.Contains(got, `"sent"`) {
		t.Errorf("allow: %d %s", code, got)
	}
	if got := <-out; got+"\n" != codexAllow {
		t.Errorf("after allow the hook prints %s", got)
	}
	if code, got := answer(strings.Replace(allow, `"option":1`, `"option":2`, 1), phone); code != http.StatusOK || !strings.Contains(got, `"taken"`) {
		t.Errorf("a second answer: %d %s", code, got)
	}

	held, out = holdApproval(t, p, command)
	if code, got := answer(approvalReply(held, `"option":2`), phone); code != http.StatusOK || !strings.Contains(got, `"sent"`) {
		t.Errorf("deny: %d %s", code, got)
	}
	if got := <-out; got+"\n" != codexDeny {
		t.Errorf("after deny the hook prints %s", got)
	}

	// What the hook wouldn't hold has no buttons, and no reply allows it; the terminal still takes it
	held, out = holdApproval(t, p, "ls \u202e")
	if got := list(phone); !strings.Contains(got, `"read_only": true`) || !strings.Contains(got, `"unseen": true`) || !strings.Contains(got, "ls [U+202E]") || strings.Contains(got, `"no_right"`) {
		t.Errorf("an unseen character: %s", got)
	}
	if code, got := answer(approvalReply(held, `"option":1`), phone); code != http.StatusConflict || !strings.Contains(got, `"changed"`) {
		t.Errorf("allow with an unseen character: %d %s", code, got)
	}
	stillHeld("after an allow of an unseen character")
	if code, got := answer(approvalReply(held, `"terminal":true`), phone); code != http.StatusOK || !strings.Contains(got, `"terminal"`) {
		t.Errorf("to the terminal: %d %s", code, got)
	}
	if got := <-out; got != "" {
		t.Errorf("to the terminal the hook prints %s", got)
	}
	if _, got := answer(approvalReply(held, `"option":1`), phone); !strings.Contains(got, `"terminal"`) {
		t.Errorf("allowed once it is in the terminal: %s", got)
	}

	// The right taken away: no reply any more, and the approval goes to the terminal
	held, out = holdApproval(t, p, command)
	if err := set("answers", "off", "iPhone"); err != nil {
		t.Fatal(err)
	}
	if code, _ := answer(approvalReply(held, `"option":1`), phone); code != http.StatusForbidden {
		t.Errorf("allow without the right any more: %d", code)
	}
	select {
	case got := <-out:
		if got != "" {
			t.Errorf("after the right went the hook prints %s", got)
		}
	case <-time.After(10 * time.Second):
		t.Error("held still, with no device to answer")
	}

	log, err := os.ReadFile(filepath.Join(dir, "answers.log"))
	if err != nil || strings.Count(string(log), `"command_sha256":"`+sha(command)+`"`) < 4 {
		t.Errorf("log: %v\n%s", err, log)
	}
	for _, text := range []string{"secret", "Why this", `"/w"`, "202E", "\u202e"} {
		if strings.Contains(string(log), text) {
			t.Errorf("the log has %q: %s", text, log)
		}
	}
	for _, want := range []string{`"answer":"Allow once"`, `"answer":"Deny"`, `"answer":"terminal"`, `"tool":"Bash"`, `"device":"iPhone`} {
		if !strings.Contains(string(log), want) {
			t.Errorf("the log lacks %s: %s", want, log)
		}
	}
}

// The page's switch, turned by a device with the right to questions alone, leaves a held approval where it is; by one
// that answers permission prompts it lets that go too.
func TestApprovalsSwitch(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, p, dir := questionsServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	mac, phone := pairDevice(t, srv, dir, "Chrome on Mac", "all"), pairDevice(t, srv, dir, "iPhone", "all")
	if err := errors.Join(serve.SetQuestions(dir, "Chrome on Mac"+at, true), serve.SetAnswers(dir, "iPhone"+at, true)); err != nil {
		t.Fatal(err)
	}
	turn := func(c *http.Cookie, on bool) {
		t.Helper()
		if code, got := call(t, srv, http.MethodPost, "/v1/manager/questions/switch", fmt.Sprintf(`{"on":%v}`, on), withCookie(c)); code >= 300 {
			t.Fatalf("switch: %d %s", code, got)
		}
	}
	listed := func() string {
		t.Helper()
		out, _, err := execute(t, "", "serve", "questions")
		if err != nil {
			t.Fatal(err)
		}
		line, _, _ := strings.Cut(out, "\n")
		return line
	}
	_, approval := holdApproval(t, p, "ls")
	question := holdQuestion(t, p, "toolu_1")

	turn(mac, false)
	if got := <-question; got != "" {
		t.Errorf("switched off the question's hook prints %s", got)
	}
	if held := p.broker.List(); len(held) != 1 || held[0].Approval == nil {
		t.Fatalf("switched off by a device with questions alone: held %+v", held)
	}
	if got := listed(); got != "switch: off, for Codex approvals on" {
		t.Errorf("listed: %s", got)
	}

	turn(phone, false)
	if got := <-approval; got != "" || len(p.broker.List()) != 0 {
		t.Errorf("switched off by the phone the approval's hook prints %s, held %+v", got, p.broker.List())
	}
	if got := listed(); got != "switch: off" {
		t.Errorf("listed: %s", got)
	}

	turn(mac, true)
	if got := listed(); got != "switch: on, for Codex approvals off" {
		t.Errorf("on by a device with questions alone, listed: %s", got)
	}
	turn(phone, true)
	if got := listed(); got != "switch: on" {
		t.Errorf("listed: %s", got)
	}
}

// The sessions of a held approval's pane are read from its own tmux server, by the pane's id.
func TestApprovalSessions(t *testing.T) {
	rows := [][3]string{{"one", "%1", "/s"}, {"linked", "%1", "/s"}, {"two", "%2", "/s"}}
	var fails error
	p := newPageQuestions(tmux.NewFake(func([]string) (string, error) {
		var out string
		for _, r := range rows {
			out += tmux.FormatRow(r[0], r[1], r[2])
		}
		return out, fails
	}), "", "", nil, nil)
	for _, tt := range []struct{ socket, pane, want string }{{"/s", "%1", "one linked"}, {"/s", "%2", "two"}, {"/s", "%3", ""}, {"/other", "%1", ""}} {
		if got, err := p.sessions(tt.socket, tt.pane); strings.Join(got, " ") != tt.want || err != nil {
			t.Errorf("%s on %s: %q, %v, want %q", tt.pane, tt.socket, got, err, tt.want)
		}
	}
	fails = errors.New("no answer")
	if _, err := p.sessions("/s", "%1"); err == nil {
		t.Error("a failed read is no error")
	}
}

// With one approval of a pane held, a dialog open there is another call's: its card doesn't take the held one's id.
func TestHeldBesideOpenDialog(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	open := p.shown(t)
	p.d.held = func() ([]pageask.Held, error) {
		return []pageask.Held{{ID: open.Nonce, Digest: "dig", Socket: "/tmp/s", Pane: "%9", Approval: &pageask.Approval{Tool: "Bash", Command: "ls"}}}, nil
	}
	got, err := p.d.list()
	if err != nil || len(got) != 2 || got[0].Held || got[0].Nonce != "" || got[0].Key != open.Key || !got[1].Held || got[1].Nonce != open.Nonce {
		t.Errorf("list: %+v, %v", got, err)
	}
}

// Codex's own dialog, open once the user took its approval to the terminal, is a card of its screen for a device that
// answers prompts; any other learns only that the session waits, with another approval held beside it too.
func TestApprovalInTerminalUnread(t *testing.T) {
	p := newPromptPane(t, "claude-permission-read-dir", readDir())
	p.command, p.stateCmd = "codex", "codex"
	p.question = `{"tool":"Bash","nonce":"second","taken":"first"}`
	p.screen = `› go
    ▸ Running cat secret-file

  Would you like to run the following command?

  Environment: local

  Reason: Secret reason?

  $ cat secret-file

› 1. Yes, proceed (y)
  2. Yes, and don't ask again for commands that start with ` + "`cat secret-file`" + ` (p)
  3. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel
`
	held := []pageask.Held{{ID: "second", Digest: "dig", Socket: "/tmp/s", Pane: "%9", Approval: &pageask.Approval{Tool: "Bash", Command: "rm secret-two", Cwd: "/w"}}}
	p.d.held = func() ([]pageask.Held, error) { return held, nil }
	list := func(may bool) string {
		t.Helper()
		w := httptest.NewRecorder()
		open := func(next http.Handler) http.Handler { return next }
		serve.Handler(serve.Config{Guard: open, Pair: http.NotFoundHandler(), ManagerDialogs: p.d.list, MayAnswerDialogs: func(*http.Request) bool { return may },
			MayAnswerQuestions: func(*http.Request) bool { return true }}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:1/v1/manager/dialogs", nil))
		return w.Body.String()
	}
	if got := list(true); !strings.Contains(got, "cat secret-file") || !strings.Contains(got, "rm secret-two") || strings.Count(got, `"session"`) != 2 {
		t.Errorf("a device that answers prompts sees %s", got)
	}
	for range 2 {
		got := list(false)
		if strings.Contains(strings.ToLower(got), "secret") || strings.Contains(got, `"nonce"`) || strings.Contains(got, `"key"`) || strings.Count(got, `"session": "w"`) != 1 {
			t.Errorf("%d held beside it, a device with the right to questions sees %s", len(held), got)
		}
		held, p.question = nil, `{"tool":"Bash","nonce":"first"}`
	}
}
