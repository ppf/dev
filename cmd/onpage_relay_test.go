package cmd

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/serve"
)

// A relay's card names a worker's own card only when that card has the buttons, as has every prompt the relay may repeat.
func TestPointRelays(t *testing.T) {
	const ls, lsHere = "Permission: dev, run ls?", "Permission: run ls?"
	projects := map[string]string{"w": "dev", "w2": "dev", "kid": "dev", "loop": "dev", "x": "web"}
	prompt := func(session string, readOnly bool) serve.LiveDialog {
		return serve.LiveDialog{Session: session, Project: projects[session], Tool: "Bash", Title: "Do you want to proceed?", ReadOnly: readOnly, OpenedAt: 94}
	}
	at := func(d serve.LiveDialog, opened int64) serve.LiveDialog {
		d.OpenedAt = opened
		return d
	}
	relay := serve.LiveDialog{Tool: agent.AskUserQuestion, Nonce: "r1", Title: "Allow?", ReadOnly: true, OpenedAt: 100}
	held := serve.LiveDialog{Session: "w2", Project: "dev", Tool: agent.AskUserQuestion, Questions: []serve.LiveQuestion{{Question: "Which colour?"}}}
	for _, tt := range []struct {
		name, session, question, header string
		card                            serve.LiveDialog // the session's
		others                          []serve.LiveDialog
		want                            []string
	}{
		{"the manager's, the worker's card has buttons", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", false)}, []string{"w"}},
		{"a relay of several paragraphs: the screen's title is its last", "manager", "Permission: dev, w wants to run:\n\nls\n\nAllow?", "", relay, []serve.LiveDialog{prompt("w", false)}, []string{"w"}},
		{"the worker's card has none", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", true)}, nil},
		{"one of the project's two has none: the relay may be its", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", false), prompt("w2", true)}, nil},
		{"another project's prompt without buttons isn't it", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", false), prompt("x", true)}, []string{"w"}},
		{"nor is another project's with buttons", "manager", ls, "", relay, []serve.LiveDialog{prompt("x", false)}, nil},
		{"two of the project with buttons", "manager", ls, "", relay, []serve.LiveDialog{prompt("w2", false), prompt("w", false), prompt("w", false)}, []string{"w", "w2"}},
		{"two questions, two projects", "manager", ls + "\x00Permission: web, run rm?", "", relay, []serve.LiveDialog{prompt("w", false), prompt("x", false)}, []string{"w", "x"}},
		{"the manager's naming no project", "manager", lsHere, "", relay, []serve.LiveDialog{prompt("w", false)}, nil},
		{"the manager's, a relay by its header alone", "manager", "dev wants to run ls", "Permission", relay, []serve.LiveDialog{prompt("w", false)}, nil},
		{"no card but the relay", "manager", ls, "", relay, nil, nil},
		{"a prompt opened in the relay's second", "manager", ls, "", relay, []serve.LiveDialog{at(prompt("w", false), 100)}, []string{"w"}},
		{"a prompt opened after the relay isn't what it repeats", "manager", ls, "", relay, []serve.LiveDialog{at(prompt("w", false), 101)}, nil},
		{"nor does one opened after it, without buttons, hide the other", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", false), at(prompt("w2", true), 101)}, []string{"w"}},
		{"a prompt whose start dev doesn't know", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", false), at(prompt("w2", false), 0)}, nil},
		{"a relay whose start dev doesn't know", "manager", ls, "", at(relay, 0), []serve.LiveDialog{prompt("w", false)}, nil},
		{"a boss's, its worker's card", "boss-dev", lsHere, "", relay, []serve.LiveDialog{prompt("w2", false)}, []string{"w2"}},
		{"a boss's, by its header alone", "boss-dev", "w2 wants to run ls", "Permission", relay, []serve.LiveDialog{prompt("w2", false)}, []string{"w2"}},
		{"a boss's, its worker's worker", "boss-dev", lsHere, "", relay, []serve.LiveDialog{prompt("kid", false)}, []string{"kid"}},
		{"a boss's, another boss's worker", "boss-dev", lsHere, "", relay, []serve.LiveDialog{prompt("x", false)}, nil},
		{"a boss's, a session that started itself", "boss-dev", lsHere, "", relay, []serve.LiveDialog{prompt("loop", false)}, nil},
		{"a boss's, the manager's prompt", "boss-dev", lsHere, "", relay, []serve.LiveDialog{prompt("manager", false)}, nil},
		{"a question that relays nothing", "manager", "Which colour for dev, red?", "", relay, []serve.LiveDialog{prompt("w", false)}, nil},
		{"a question on the page below is no prompt", "manager", ls, "", relay, []serve.LiveDialog{prompt("w", false), held}, []string{"w"}},
		{"a prompt is no relay", "manager", ls, "", serve.LiveDialog{Tool: "Bash", Nonce: "r1", ReadOnly: true, OpenedAt: 100}, []serve.LiveDialog{prompt("w", false)}, nil},
		{"a question held on the page is no relay", "manager", ls, "", serve.LiveDialog{Tool: agent.AskUserQuestion, Nonce: "r1", OpenedAt: 100,
			Questions: []serve.LiveQuestion{{Question: ls}}}, []serve.LiveDialog{prompt("w", false)}, nil},
		{"the record of another call", "manager", ls, "", serve.LiveDialog{Tool: agent.AskUserQuestion, Nonce: "r2", ReadOnly: true, OpenedAt: 100}, []serve.LiveDialog{prompt("w", false)}, nil},
	} {
		var asks []agent.Ask
		for q := range strings.SplitSeq(tt.question, "\x00") {
			asks = append(asks, agent.Ask{Question: q, Header: tt.header})
		}
		recorded, err := json.Marshal(agent.Question{Tool: agent.AskUserQuestion, Nonce: "r1", Questions: asks})
		if err != nil {
			t.Fatal(err)
		}
		rows := []dialogPane{
			{Session: "manager", SessionID: "$1"},
			{Session: "boss-dev", SessionID: "$2"},
			{Session: "w", SessionID: "$3", StartedBy: "boss-dev"},
			{Session: "w2", SessionID: "$4", StartedBy: "$2"},
			{Session: "boss-web", SessionID: "$5"},
			{Session: "x", SessionID: "$6", StartedBy: "boss-web"},
			{Session: "kid", SessionID: "$7", StartedBy: "$3"},
			{Session: "loop", SessionID: "$8", StartedBy: "$8"},
		}
		rows[slices.IndexFunc(rows, func(r dialogPane) bool { return r.Session == tt.session })].Question = string(recorded)
		tt.card.Session = tt.session
		dlgs := append([]serve.LiveDialog{tt.card}, tt.others...)
		pointRelays(dlgs, rows)
		if got := dlgs[0].AnswerOn; !slices.Equal(got, tt.want) {
			t.Errorf("%s: answer on %q, want %q", tt.name, got, tt.want)
		}
		for _, d := range dlgs[1:] {
			if d.AnswerOn != nil {
				t.Errorf("%s: %s answer on %q", tt.name, d.Session, d.AnswerOn)
			}
		}
	}
}
