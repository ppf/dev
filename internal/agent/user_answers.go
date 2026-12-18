package agent

import (
	"errors"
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

// SetUserAnswers records that the user answers the call id on pane themselves: where is InTerminal or the hook's pid.
func SetUserAnswers(c *tmux.Client, pane, id, where string) error {
	_, err := c.Run("set-option", "-p", "-t", pane, OptUserAnswers, id+" "+where)
	return err
}
