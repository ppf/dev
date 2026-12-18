package agent

import (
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
	if q, ok := ParseQuestion(question); !ok || id == "" || q.Nonce != id {
		return ""
	}
	if where == InTerminal {
		return InTerminal
	}
	if pid, err := strconv.Atoi(where); err != nil || pid <= 0 || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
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
