package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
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
	} {
		d := card(tt.a, false)
		if !d.ReadOnly || !d.Unseen || d.Answered || !strings.Contains(d.Head+"\n"+d.Body+"\n"+d.Cwd, tt.shown) || d.CommandSHA256 != sha(tt.a.Command) {
			t.Errorf("%s: %+v", name, d)
		}
		if approvalOnPage(tt.a) {
			t.Errorf("%s: the hook would hold what the card can't answer", name)
		}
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
// questions shows its card without buttons and can't even send it to the terminal.
func TestApprovalsRight(t *testing.T) {
	setupRulesEnv(t)
	withTerminal(t, true)
	srv, p, dir := questionsServer(t, serve.Loopback)
	at := " (" + strings.TrimPrefix(srv.URL, "http://") + ")"
	mac, phone := pairDevice(t, srv, dir, "Chrome on Mac", "all"), pairDevice(t, srv, dir, "iPhone", "all")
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
	if got := list(mac); !strings.Contains(got, `"no_right": true`) || !strings.Contains(got, `"read_only": true`) || !strings.Contains(got, `"held": true`) {
		t.Errorf("a Mac with the right to questions sees %s", got)
	}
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

	other := held
	other.Digest = "0000"
	for name, body := range map[string]string{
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

	if code, got := answer(allow, phone); code != http.StatusOK || !strings.Contains(got, `"sent"`) {
		t.Errorf("allow: %d %s", code, got)
	}
	if got := <-out; got+"\n" != codexAllow {
		t.Errorf("after allow the hook prints %s", got)
	}
	if code, got := answer(strings.Replace(allow, `"option":1`, `"option":2`, 1), phone); code != http.StatusConflict || strings.Contains(got, `"sent"`) {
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
