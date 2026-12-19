package agent

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"github.com/ppf/dev/internal/tmux"
)

// OptUserAnswers is the pane option saying the user answers its AskUserQuestion themselves, so no boss relays it: "<call
// id> <pid>" while the hook pid holds it on the manager page, "<call id> terminal" once they took it to the terminal.
const OptUserAnswers = "@dev_user_answers"

// Where the user answers a question themselves.
const (
	OnPage     = "page"
	InTerminal = "terminal"
)

// UserAnswers is where the user answers question, an OptQuestion value, themselves by v, an OptUserAnswers value; "" for
// neither: another call's, or its hook is gone.
func UserAnswers(v, question string) string {
	id, where, _ := strings.Cut(v, " ")
	q, ok := ParseQuestion(question)
	if !ok || id == "" || q.Nonce != id {
		return ""
	}
	if where == InTerminal {
		return InTerminal
	}
	if pid, err := strconv.Atoi(where); err != nil || pid <= 0 || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if q.Taken != "" {
			return InTerminal
		}
		return ""
	}
	return OnPage
}

// OnPageState is a pane's state and what it waits for, by its options: a question held on the page still waits when a
// tool run alongside it recorded the pane working.
func OnPageState(state, waitingFor, answers, question string) (string, string) {
	if state == Working && UserAnswers(answers, question) == OnPage {
		return Waiting, PermissionPrompt
	}
	return state, waitingFor
}

// SetUserAnswers records that the user answers the call id on pane themselves: where is InTerminal or the hook's pid.
func SetUserAnswers(c *tmux.Client, pane, id, where string) error {
	_, err := c.Run("set-option", "-p", "-t", pane, OptUserAnswers, id+" "+where)
	return err
}

// MarkApproval records on pane, in one tmux call, that the user answers the call id of tool themselves, where as for
// SetUserAnswers: for a pane whose agent records no question of its own (Codex). taken is another call of the pane they
// took to the terminal, "" for none. The question the mark is told by says only the tool, so no command stays behind on
// the pane.
func MarkApproval(c *tmux.Client, pane, tool, id, where, taken string) error {
	q, err := json.Marshal(Question{Tool: tool, Nonce: id, Taken: taken})
	if err != nil {
		return err
	}
	_, err = c.Run("set-option", "-p", "-t", pane, OptQuestion, string(q), ";", "set-option", "-p", "-t", pane, OptUserAnswers, id+" "+where)
	return err
}

// UnmarkApproval takes MarkApproval's question and mark from pane.
func UnmarkApproval(c *tmux.Client, pane string) error {
	_, err := c.Run("set-option", "-pu", "-t", pane, OptQuestion, ";", "set-option", "-pu", "-t", pane, OptUserAnswers)
	return err
}

// NewApproval takes MarkApproval's InTerminal mark from pane as its Codex asks another approval: the one the user took
// there came before, so the new one's note must not wait behind it. A call held on the page keeps its mark.
func NewApproval(c *tmux.Client, pane string) error {
	unset := "set-option -pu -t " + pane + " "
	_, err := c.Run("if-shell", "-F", "-t", pane, "#{m:* "+InTerminal+",#{"+OptUserAnswers+"}}", unset+OptQuestion+" ; "+unset+OptUserAnswers)
	return err
}

// TakenToTerminal is the call id of q, a dialog's PermissionRequest, which Claude sends without one, when the user took
// that call from the manager page to the terminal; else "".
func TakenToTerminal(c *tmux.Client, pane string, q Question) (string, error) {
	row, err := tmux.Display[struct {
		Question string `tmux:"@agent_question"`
		Answers  string `tmux:"@dev_user_answers"`
	}](c, pane)
	if err != nil || UserAnswers(row.Answers, row.Question) != InTerminal {
		return "", err
	}
	if was, ok := ParseQuestion(row.Question); ok && reflect.DeepEqual(was.Questions, q.Questions) {
		return was.Nonce, nil
	}
	return "", nil
}
