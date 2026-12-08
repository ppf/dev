package cmd

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// pageAnswer is dev todo answer --question from the web page. The refusal in an agent's session can't apply to a server:
// the Guard's paired session stands in.
func pageAnswer(boss string, id int, question, answer, reason string, device *openbot.Device) error {
	return answerPageWith(tmux.New(), boss, id, question, answer, reason, nil, device)
}

func pageManagerAnswer(boss string, id int, question, answer string, handOnRev int, handOnSHA, reason string, device *openbot.Device) error {
	return answerPageWith(tmux.New(), boss, id, question, answer, reason, &todo.HandOnExpect{Revision: handOnRev, BriefSHA256: handOnSHA}, device)
}

func answerPageWith(c *tmux.Client, boss string, id int, question, answer, reason string, expect *todo.HandOnExpect, device *openbot.Device) error {
	// The handoff would miss it, also another boss's on its way up
	if err := clearRuns("Not sent: the manager is being cleared. Answer once its new conversation started.", bossclear.StepProof); err != nil {
		return err
	}
	a, err := answerTick(c, boss, id, question, answer, reason, todo.ViaPage, 0, nil, expect, device)
	if errors.As(err, new(noList)) {
		return serve.Refused{Code: http.StatusNotFound, Err: err}
	}
	if err != nil {
		return refused(err)
	}
	note := inbox.AnswerPage(a.item.ID, a.item.Text, a.item.Answer)
	addHandOnApproval(a.item, &note)
	fate, err := a.send(c, note)
	switch {
	case !fate.Queued:
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: err}
	case err != nil:
		log.Printf("dev serve: #%d %s: %v", id, fate.Despite(boss), err)
	}
	if err := recordCard(c, a.item); err != nil {
		log.Printf("dev serve: #%d not counted in dev agent handoffs: %v", id, err)
	}
	if a.pane != "" {
		tellAbove(c, a.pane, a.item, note, func(s string) { log.Printf("dev serve: %s", s) })
	}
	return nil
}

// pageDone is dev todo done --text from the web page.
func pageDone(stderr io.Writer) func(boss string, id int, text string) error {
	return func(boss string, id int, text string) error {
		return pageDoneWith(tmux.New(), stderr, boss, id, text)
	}
}

func pageDoneWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string) error {
	if err := clearTold(c, boss); err != nil {
		return err
	}
	s, closed, err := listStore(boss, true, stderr)
	switch {
	case err != nil && !errors.As(err, new(unreadList)) && !running(c, boss):
		// A closed boss's list leaves once its last item is ticked: that and an unknown boss look the same
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("no list for %s: not running, and no closed list with an open item", boss)}
	case err != nil:
		return err
	}
	now := time.Now()
	ticked, err := openItems(s, []int{id}, now)
	if err != nil {
		return err
	}
	if err := s.WithJournalActor("user", "page").DoneText(id, text, now); err != nil {
		return refused(err)
	}
	tellTicked(c, boss, closed, ticked, wherePage, stderr)
	return nil
}

func pageStart(stderr io.Writer) func(boss string, id int, text string) error {
	return func(boss string, id int, text string) error {
		return pageStartWith(tmux.New(), stderr, boss, id, text)
	}
}

func pageStartWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string) error {
	if err := clearTold(c, boss); err != nil {
		return err
	}
	_, err := startItem(c, boss, id, text, stderr)
	if errors.As(err, new(notStarted)) {
		return serve.Refused{Code: http.StatusConflict, Err: err}
	}
	return refused(err)
}

// pageDoing is dev todo doing --question from the web page, refused once the item's doing or start changed since the page read it.
func pageDoing(stderr io.Writer) func(boss string, id int, text string, seen todo.Seen, doing string, stop bool) error {
	return func(boss string, id int, text string, seen todo.Seen, doing string, stop bool) error {
		return pageDoingWith(tmux.New(), stderr, boss, id, text, seen, doing, stop)
	}
}

func pageDoingWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string, seen todo.Seen, doing string, stop bool) error {
	if err := clearTold(c, boss); err != nil {
		return err
	}
	_, err := userDoing(c, boss, id, text, &seen, doing, stop, stderr)
	switch {
	case errors.As(err, new(noList)) && !errors.As(err, new(unreadList)) && !running(c, boss):
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("no list for %s: not running, and no closed list with an open item", boss)}
	case errors.As(err, new(notTold)):
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: err}
	}
	return refused(err)
}

// pageReopen is dev todo reopen --question from the web page.
func pageReopen(stderr io.Writer) func(boss string, id int, text string, device *openbot.Device) error {
	return func(boss string, id int, text string, device *openbot.Device) error {
		return pageReopenWith(tmux.New(), stderr, boss, id, text, device)
	}
}

func pageReopenWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string, device *openbot.Device) error {
	if err := clearTold(c, boss); err != nil {
		return err
	}
	_, err := reopenItem(boss, id, text, todo.ViaPage, device, stderr)
	if errors.As(err, new(noReopenList)) && !errors.As(err, new(unreadList)) && !running(c, boss) {
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("no list for %s: not running, and no closed list with a ticked item", boss)}
	}
	return refused(err)
}

// pageOverrule is dev todo overrule --question from the web page: its boss must run, to be told.
func pageOverrule(stderr io.Writer) func(boss string, id int, text, option, reason string, device *openbot.Device) error {
	return func(boss string, id int, text, option, reason string, device *openbot.Device) error {
		return pageOverruleWith(tmux.New(), stderr, boss, id, text, option, reason, device)
	}
}

func pageOverruleWith(c *tmux.Client, stderr io.Writer, boss string, id int, text, option, reason string, device *openbot.Device) error {
	if !running(c, boss) {
		return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("%s isn't running: its decisions can't be overruled", boss)}
	}
	if err := clearTold(c, boss); err != nil {
		return err
	}
	_, err := overruleItem(c, stderr, boss, id, text, option, reason, todo.ViaPage, device)
	if errors.As(err, new(notTold)) {
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: err}
	}
	return refused(err)
}

// running is whether boss's session is on c's server.
func running(c *tmux.Client, boss string) bool {
	_, err := c.Run("has-session", "-t", tmux.SessionTarget(boss))
	return err == nil
}

// refused is err as a 409 when the list refused it, 403 for missing manager scope on hand_on, else err as is.
func refused(err error) error {
	if errors.Is(err, todo.ErrHandOnScope) {
		return serve.Refused{Code: http.StatusForbidden, Err: err}
	}
	if errors.As(err, new(todo.Refused)) {
		return serve.Refused{Code: http.StatusConflict, Err: err}
	}
	return err
}

var managerSendMu sync.Mutex

// pageManagerSend dispatches an authenticated prompt from /manager directly to the running manager pane (never batched
// into [dev boss inbox]), idempotently keyed by clientMsgID and rejecting if tmux has an unsent typed draft.
func pageManagerSend(clientMsgID, text string) (serve.ManagerSendResult, error) {
	return pageManagerSendWith(tmux.New(), control.RealClock, control.Resolve, control.Prompt, clientMsgID, text)
}

func pageManagerSendWith(
	c *tmux.Client,
	clk control.Clock,
	resolveFn func(*tmux.Client, string) (control.Agent, error),
	promptFn func(*tmux.Client, control.Clock, string, string) (bool, error),
	clientMsgID, text string,
) (serve.ManagerSendResult, error) {
	managerSendMu.Lock()
	defer managerSendMu.Unlock()

	a, err := resolveFn(c, sidebar.Manager)
	if err != nil {
		return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusNotFound, Err: errors.New("manager session is not running")}
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return serve.ManagerSendResult{}, err
	}
	convRaw, _ := c.Run("display-message", "-p", "-t", a.Pane, "#{@agent_session}")
	convID := strings.TrimSpace(convRaw)

	rec, created, err := inbox.BeginUserSend(socket, clientMsgID, convID, text, todo.ViaPage, clk.Now())
	if err != nil {
		if errors.Is(err, inbox.ErrUserSendConflict) {
			return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
		}
		return serve.ManagerSendResult{}, err
	}
	if !created {
		return serve.ManagerSendResult{ClientMsgID: rec.ClientMsgID, State: rec.State, Via: rec.Via}, nil
	}
	if err := clearRuns("Not sent: the manager is being cleared. Write to it when that ended.", ""); err != nil {
		_ = inbox.FinishUserSend(socket, clientMsgID, "", true)
		return serve.ManagerSendResult{}, err
	}

	capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
	if err != nil {
		_ = inbox.FinishUserSend(socket, clientMsgID, "", true)
		return serve.ManagerSendResult{}, err
	}
	empty := false
	switch a.Label {
	case "Codex":
		empty = screen.CodexIdle(capture)
	case "Agy":
		empty = screen.AgyInputEmpty(capture)
	default:
		empty = inbox.InputEmpty(capture)
	}
	if !empty {
		_ = inbox.FinishUserSend(socket, clientMsgID, "", true)
		return serve.ManagerSendResult{}, serve.Refused{
			Code: http.StatusConflict,
			Err:  errors.New("manager terminal has an unsent draft: clear or submit it there first"),
		}
	}

	queued, err := promptFn(c, clk, a.Pane, text)
	if err != nil {
		if control.NotSent(err) {
			_ = inbox.FinishUserSend(socket, clientMsgID, "", true)
			return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
		}
		_ = inbox.FinishUserSend(socket, clientMsgID, inbox.UserSendUncertain, false)
		return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: inbox.UserSendUncertain, Via: todo.ViaPage}, nil
	}
	state := inbox.UserSendDispatched
	if queued {
		state = inbox.UserSendQueued
	}
	if ferr := inbox.FinishUserSend(socket, clientMsgID, state, false); ferr != nil {
		log.Printf("dev serve: record manager send state %s: %v", clientMsgID, ferr)
	}
	return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: state, Via: todo.ViaPage}, nil
}
