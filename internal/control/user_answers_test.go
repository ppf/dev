package control

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

const askCall = `{"tool":"AskUserQuestion","nonce":"c1","questions":[{"question":"Which?","header":"H","options":[{"label":"a","description":""}]}]}`

// held is st with the question call c1 and the option's value answers.
func held(st Status, answers string) Status {
	st.Question, st.Answers = askCall, answers
	return st
}

// A deciding agent whose question the user answers themselves is refused a prompt, as to be left alone; with the
// option another call's, or its hook dead, it is refused as before.
func TestPromptUserAnswers(t *testing.T) {
	permission := waitingFor("permission_prompt", "2")
	const decision = "agent is waiting for a decision (permission_prompt): read it and answer with send-keys"
	tests := []struct {
		name    string
		st      Status
		errText string
	}{
		{"held on the page", held(permission, "c1 "+fmt.Sprint(os.Getpid())), "agent asks the user a question they answer themselves (page): wait for it"},
		{"taken to the terminal", held(permission, "c1 terminal"), "agent asks the user a question they answer themselves (terminal): wait for it"},
		{"hook gone", held(permission, "c1 999999999"), decision},
		{"another call's", held(permission, "c0 "+fmt.Sprint(os.Getpid())), decision},
		{"no option", held(permission, ""), decision},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: []Status{tt.st}}
			_, err := PromptWait(r.client(), fakeClock(), "%1", "next", 5*time.Second, time.Minute)
			if err == nil || err.Error() != tt.errText || !NotSent(err) || r.pasted != "" {
				t.Errorf("PromptWait = %v, NotSent %v, pasted %q; want %q", err, NotSent(err), r.pasted, tt.errText)
			}
		})
	}
}

// A question held on the page has no dialog on its screen: it isn't captured, and stays waiting; with its hook dead the
// screen is read as before.
func TestReadCheckedUserAnswers(t *testing.T) {
	permission := waitingFor("permission_prompt", "2")
	permission.Since = "1"
	tests := []struct {
		name         string
		answers      string
		state        string
		wantCaptures int
	}{
		{"held on the page", "c1 " + fmt.Sprint(os.Getpid()), "waiting", 0},
		{"hook gone", "c1 999999999", "idle", 1},
		{"no option", "", "idle", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &promptRig{statuses: []Status{held(permission, tt.answers), status("idle", "2")}, screen: idleScreen}
			st, err := ReadChecked(r.client(), "%1")
			if err != nil || st.Trusted() != tt.state || r.captures != tt.wantCaptures {
				t.Errorf("ReadChecked = %q, %v, %d captures; want %q, %d", st.Trusted(), err, r.captures, tt.state, tt.wantCaptures)
			}
		})
	}
}

// Agent.UserAnswers is listed for a deciding Claude's AskUserQuestion held by the user, and for nothing else.
func TestListUserAnswers(t *testing.T) {
	own := "c1 " + fmt.Sprint(os.Getpid())
	line := func(session, pane, state, waitingFor, question, answers string) string {
		return tmux.FormatRow(session, "1", pane, "/p/"+session, "t", "claude", state, "claude", "", "", "%0", "$"+session, "", "", "", "", "", "",
			waitingFor, question, "", "", "", "", "", "", "", answers)
	}
	out := line("page", "%1", "waiting", "permission_prompt", askCall, own) +
		line("terminal", "%2", "waiting", "permission_prompt", askCall, "c1 terminal") +
		line("dead", "%3", "waiting", "permission_prompt", askCall, "c1 999999999") +
		line("other", "%4", "waiting", "permission_prompt", askCall, "c0 terminal") +
		line("plain", "%5", "waiting", "permission_prompt", askCall, "") +
		line("idle", "%6", "waiting", "idle_prompt", askCall, own) +
		line("tool alongside", "%7", "working", "", askCall, own) +
		line("bash", "%8", "waiting", "permission_prompt", `{"tool":"Bash","nonce":"c1","command":"ls"}`, own)
	agents, err := List(tmux.NewFake(func([]string) (string, error) { return out, nil }))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range agents {
		got[a.Session] = a.UserAnswers
	}
	want := map[string]string{"page": "page", "terminal": "terminal", "dead": "", "other": "", "plain": "", "idle": "", "tool alongside": "page", "bash": ""}
	if len(agents) != len(want) {
		t.Fatalf("List = %d agents, want %d", len(agents), len(want))
	}
	for s, w := range want {
		if got[s] != w {
			t.Errorf("%s: UserAnswers = %q, want %q", s, got[s], w)
		}
	}
}
