package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/ppf/dev/internal/tmux"
)

func askJSON(t *testing.T, id string, asks ...Ask) string {
	t.Helper()
	b, err := json.Marshal(Question{Tool: AskUserQuestion, Nonce: id, Questions: asks})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUserAnswers(t *testing.T) {
	own := fmt.Sprint(os.Getpid())
	q := askJSON(t, "c1", Ask{Question: "Which?"})
	tests := []struct {
		name, v, question, want string
	}{
		{"page: own pid alive", "c1 " + own, q, OnPage},
		{"dead pid", "c1 999999999", q, ""},
		{"dead pid beside a call taken to the terminal", "c1 999999999", `{"tool":"Bash","nonce":"c1","taken":"c0"}`, InTerminal},
		{"alive beside a call taken to the terminal", "c1 " + own, `{"tool":"Bash","nonce":"c1","taken":"c0"}`, OnPage},
		{"other call id", "c2 " + own, q, ""},
		{"terminal", "c1 " + InTerminal, q, InTerminal},
		{"terminal, other call id", "c2 " + InTerminal, q, ""},
		{"unset", "", q, ""},
		{"no pid", "c1", q, ""},
		{"pid not a number", "c1 abc", q, ""},
		{"pid zero", "c1 0", q, ""},
		{"pid negative", "c1 -5", q, ""},
		{"no call id", " " + own, q, ""},
		{"no question", "c1 " + own, "", ""},
		{"question malformed", "c1 " + own, "{", ""},
		{"question without a call id", "c1 " + own, askJSON(t, ""), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UserAnswers(tt.v, tt.question); got != tt.want {
				t.Errorf("UserAnswers(%q) = %q, want %q", tt.v, got, tt.want)
			}
		})
	}
}

// A pane whose agent records no question of its own gets one with the mark, in one tmux call: two hooks writing at once
// never leave one's question with the other's mark.
func TestMarkApproval(t *testing.T) {
	var runs [][]string
	c := tmux.NewFake(func(args []string) (string, error) {
		runs = append(runs, args)
		return "", nil
	})
	if err := MarkApproval(c, "%1", "Bash", "turn-1-ab", strconv.Itoa(os.Getpid()), ""); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || len(runs[0]) != 13 || runs[0][4] != OptQuestion || runs[0][6] != ";" || runs[0][11] != OptUserAnswers {
		t.Fatalf("tmux was asked %q", runs)
	}
	question, answers := runs[0][5], runs[0][12]
	if got := UserAnswers(answers, question); got != OnPage {
		t.Errorf("UserAnswers(%q, %q) = %q", answers, question, got)
	}
	if q, ok := ParseQuestion(question); !ok || q.Tool != "Bash" || q.Command != "" {
		t.Errorf("the question: %+v", q)
	}
	runs = nil
	if err := UnmarkApproval(c, "%1"); err != nil || len(runs) != 1 || runs[0][1] != "-pu" || runs[0][4] != OptQuestion || runs[0][10] != OptUserAnswers {
		t.Errorf("off the page: %v, tmux was asked %q", err, runs)
	}
}

func TestTakenToTerminal(t *testing.T) {
	asks := []Ask{{Question: "Which?", Header: "H", Options: []Choice{{"Red", ""}, {"Blue", ""}}}}
	same := Question{Tool: AskUserQuestion, Questions: asks}
	other := Question{Tool: AskUserQuestion, Questions: []Ask{{Question: "Else?"}}}
	own := fmt.Sprint(os.Getpid())
	tests := []struct {
		name, answers string
		asked         Question
		want          string
	}{
		{"same questions after a terminal pick", "c1 " + InTerminal, same, "c1"},
		{"other questions", "c1 " + InTerminal, other, ""},
		{"held on the page", "c1 " + own, same, ""},
		{"another call's mark", "c0 " + InTerminal, same, ""},
		{"no mark", "", same, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := askJSON(t, "c1", asks...)
			c := tmux.NewFake(func([]string) (string, error) { return tmux.FormatRow(rec, tt.answers), nil })
			got, err := TakenToTerminal(c, "%1", tt.asked)
			if err != nil || got != tt.want {
				t.Errorf("TakenToTerminal = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestOnPageState(t *testing.T) {
	const question = `{"tool":"AskUserQuestion","nonce":"c1","questions":[{"question":"Q?"}]}`
	own := fmt.Sprintf("c1 %d", os.Getpid())
	for _, tt := range []struct{ name, state, answers, want string }{
		{"a tool ran alongside", Working, own, Waiting + " " + PermissionPrompt},
		{"its hook gone", Working, "c1 999999999", Working + " "},
		{"taken to the terminal", Working, "c1 terminal", Working + " "},
		{"at rest", Idle, own, Idle + " "},
	} {
		if state, waitingFor := OnPageState(tt.state, "", tt.answers, question); state+" "+waitingFor != tt.want {
			t.Errorf("%s: %s %s, want %s", tt.name, state, waitingFor, tt.want)
		}
	}
}
