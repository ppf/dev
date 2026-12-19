package cmd

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/tmux"
)

// shownFx records what a bridge's pane is told it waits on.
type shownFx struct{ got []string }

func (f *shownFx) Started() error { return nil }
func (f *shownFx) Asked(p opencode.Permission) error {
	f.got = append(f.got, "asked "+p.ID)
	return nil
}
func (f *shownFx) AskedForm(form opencode.Form) error {
	f.got = append(f.got, "form "+form.ID)
	return nil
}
func (f *shownFx) Answered() error             { f.got = append(f.got, "answered"); return nil }
func (f *shownFx) Finished(string) error       { f.got = append(f.got, "finished"); return nil }
func (f *shownFx) Failed(string, string) error { return nil }
func (f *shownFx) Interrupted() error          { return nil }

// A session whose forms can't be read after a stream break keeps the forms the bridge has, and no other does: the
// form another session opened meanwhile is the worker's, the one it answered is not, and the read is made again.
func TestResyncFormReadFails(t *testing.T) {
	forms, down := map[string]string{"ses_root": `[{"id":"frm_a","sessionID":"ses_root"}]`}, map[string]bool{}
	noKids := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, what, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/session/"), "/")
		data := "[]"
		switch {
		case r.URL.Path == "/api/session" && noKids:
			http.Error(w, "no", http.StatusInternalServerError)
			return
		case r.URL.Path == "/api/session" && r.URL.Query().Get("parentID") == "ses_root":
			data = `[{"id":"ses_kid","parentID":"ses_root"}]`
		case r.URL.Path == "/api/session/active":
			data = `{"ses_root":{},"ses_kid":{}}`
		case what == "form" && down[session]:
			http.Error(w, "no", http.StatusInternalServerError)
			return
		case what == "form" && forms[session] != "":
			data = forms[session]
		}
		_, _ = w.Write([]byte(`{"data":` + data + `}`))
	}))
	defer srv.Close()
	api, fx := opencode.NewFor(opencode.Service{URL: srv.URL, Password: "pw"}), &shownFx{}
	b := opencode.NewBridge("ses_root", fx)
	ids := func() (ids []string) {
		for _, f := range b.Forms() {
			ids = append(ids, f.ID)
		}
		return ids
	}
	step := func(name string, wantBehind bool, wantForms, wantShown []string) {
		t.Helper()
		fx.got = nil
		behind, err := resync(api, b)
		if behind != wantBehind || (err != nil) != wantBehind || !slices.Equal(ids(), wantForms) || !slices.Equal(fx.got, wantShown) {
			t.Errorf("%s: behind %v, %v; forms %q, shown %q; want %v, %q, %q", name, behind, err, ids(), fx.got, wantBehind, wantForms, wantShown)
		}
	}
	step("the root's form", false, []string{"frm_a"}, []string{"form frm_a"})
	forms["ses_kid"] = `[{"id":"frm_k","sessionID":"ses_kid"}]`
	step("the subagent's after it", false, []string{"frm_a", "frm_k"}, nil)
	// The stream broke: frm_a was answered and frm_b opened, and the subagent's forms can't be read
	forms["ses_root"], down["ses_kid"] = `[{"id":"frm_b","sessionID":"ses_root"}]`, true
	step("one read fails", true, []string{"frm_k", "frm_b"}, []string{"form frm_k"})
	forms["ses_kid"], down["ses_kid"] = "", false
	step("read again", false, []string{"frm_b"}, []string{"form frm_b"})
	down["ses_root"], down["ses_kid"] = true, true
	step("every read fails", true, []string{"frm_b"}, nil)
	down, noKids = map[string]bool{}, true
	step("no sessions read", true, []string{"frm_b"}, nil)
}

// The grace runs out while the server's state is read, and the server's next turn started before that: its event waits in
// the queue, and neither the read, as old as its question, nor the next tick ends the worker's turn.
func TestResyncGraceRunsOutInRead(t *testing.T) {
	event := func(typ, data string) opencode.Event { return opencode.Event{Type: typ, Data: []byte(data)} }
	rootStarts := event("session.execution.started", `{"sessionID":"ses_root"}`)
	// The grace is 5 s: a second of it is left
	kidEnds := time.Now().Add(-4 * time.Second)
	due := kidEnds.Add(5 * time.Second)
	events := make(chan opencode.Event, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := "[]"
		switch {
		case r.URL.Path == "/api/session/active":
			data = "{}"
		case strings.HasSuffix(r.URL.Path, "/form"):
			events <- rootStarts
			time.Sleep(time.Until(due) + 10*time.Millisecond)
		}
		_, _ = w.Write([]byte(`{"data":` + data + `}`))
	}))
	defer srv.Close()
	api, fx := opencode.NewFor(opencode.Service{URL: srv.URL, Password: "pw"}), &shownFx{}
	b := opencode.NewBridge("ses_root", fx)
	logf := func(err error) {
		if err != nil {
			t.Error(err)
		}
	}
	for _, e := range []opencode.Event{
		rootStarts,
		event("session.created", `{"sessionID":"ses_kid","parentID":"ses_root"}`),
		event("session.execution.started", `{"sessionID":"ses_kid"}`),
		event("session.execution.succeeded", `{"sessionID":"ses_root"}`),
		event("session.execution.succeeded", `{"sessionID":"ses_kid"}`),
	} {
		logf(b.Handle(e, kidEnds))
	}
	if _, err := resync(api, b); err != nil || len(fx.got) > 0 {
		t.Errorf("the read: %v, told %q; want nothing", err, fx.got)
	}
	fx.got = nil
	tickBridge(b, events, time.Now(), logf)
	if len(fx.got) > 0 || len(events) > 0 {
		t.Errorf("the tick after it: told %q, %d events left; want nothing told, none left", fx.got, len(events))
	}
}

func TestResyncBackoff(t *testing.T) {
	var back resyncBackoff
	for _, want := range []string{"3s", "6s", "12s", "24s", "48s", "1m0s", "1m0s"} {
		if back.next(true) == nil || back.wait.String() != want {
			t.Errorf("after a failed read: wait %s, want %s", back.wait, want)
		}
	}
	if back.next(false) != nil || back.wait != 0 {
		t.Errorf("after a read: wait %s, want none", back.wait)
	}
	if back.next(true) == nil || back.wait != bridgeRetry {
		t.Errorf("the next failed read: wait %s, want %s", back.wait, bridgeRetry)
	}
}

// A pane that wasn't told what it waits on gives an opencode.PaneError, so the bridge tells it again; one that was,
// with nobody to tell of it, gives another, so nobody is told twice.
func TestOpenCodePaneError(t *testing.T) {
	setupRulesEnv(t)
	fail := ""
	fx := &openCodeEffects{pane: "%9", session: "ses_root", c: tmux.NewFake(func(args []string) (string, error) {
		if fail != "" && args[0] == "set-option" && slices.Contains(args, fail) {
			return "", errors.New("no server")
		}
		if args[0] == "display-message" && args[len(args)-1] == "#{pane_current_command}" {
			return "opencode\n", nil
		}
		return "", nil
	})}
	ask, form := opencode.Permission{ID: "per_1", SessionID: "ses_kid", Action: "shell"}, opencode.Form{ID: "frm_1", SessionID: "ses_kid"}
	for _, tt := range []struct {
		name, option string
		write        func() error
	}{
		{"a request", opencode.OptAsk, func() error { return fx.Asked(ask) }},
		{"a form", opencode.OptForm, func() error { return fx.AskedForm(form) }},
		{"a form with no question", agent.OptQuestion, func() error { return fx.AskedForm(form) }},
		{"an answer", "-pu", fx.Answered},
		{"a turn's end", opencode.OptForm, func() error { return fx.Finished("bye") }},
		{"an error", opencode.OptAsk, func() error { return fx.Failed("429", "") }},
		{"an interrupt's state", "@agent_state", fx.Interrupted},
	} {
		fail = tt.option
		if err := tt.write(); !errors.As(err, new(opencode.PaneError)) {
			t.Errorf("%s the pane didn't get: %v, want a PaneError", tt.name, err)
		}
		fail = ""
		if err := tt.write(); errors.As(err, new(opencode.PaneError)) {
			t.Errorf("%s the pane got: %v, want no PaneError", tt.name, err)
		}
	}
}
