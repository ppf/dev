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

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// pageAnswer is dev todo answer --question from the phone page: its note says so. $CLAUDECODE's refusal can't apply
// to a server. On a tailnet or LAN bind the Guard's session cookie stands in; on loopback the Guard stops only another
// origin's page, not a process on the Mac.
func pageAnswer(boss string, id int, question, answer string) error {
	return answerPage(boss, id, question, answer, nil)
}

func pageManagerAnswer(boss string, id int, question, answer string, handOnRev int, handOnSHA string) error {
	return answerPage(boss, id, question, answer, &todo.HandOnExpect{Revision: handOnRev, BriefSHA256: handOnSHA})
}

func answerPage(boss string, id int, question, answer string, expect *todo.HandOnExpect) error {
	c := tmux.New()
	if !running(c, boss) {
		if boss == sidebar.Manager {
			return answerOfflineManagerWith(c, boss, id, question, answer, expect)
		}
		return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("%s isn't running: its asks can't be answered", boss)}
	}
	s, it, b, pane, err := answerTickStoreChecked(c, boss, id, question, answer, todo.ViaPage, 0, nil, expect)
	if err != nil {
		return refused(err)
	}
	note := inbox.AnswerPage(it.ID, it.Text, it.Answer)
	if err := issueHandOnIfNeeded(c, s, it, todo.ViaPage, &note); err != nil {
		_, _ = s.Reopen(it.ID, it.Text, time.Now())
		log.Printf("dev serve: issue approval #%d: %v", id, err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: err}
	}
	queued, err := b.Send(c, control.RealClock, note)
	switch {
	case !queued:
		err = fmt.Errorf("#%d answered and ticked, not sent to %s (tell it yourself): %w", id, boss, err)
		log.Printf("dev serve: %v", err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: err}
	case err != nil:
		log.Printf("dev serve: #%d queued in %s's inbox, delivered when it next rests: %v", id, boss, err)
	}
	tellAbove(c, pane, it, note, func(s string) { log.Printf("dev serve: %s", s) })
	return nil
}

// answerOfflineManager ticks manager_ask id on the offline manager's closed store and queues the answer note so the
// manager receives it on next startup.
func answerOfflineManager(c *tmux.Client, boss string, id int, question, answer string) error {
	return answerOfflineManagerWith(c, boss, id, question, answer, nil)
}

func answerOfflineManagerWith(c *tmux.Client, boss string, id int, question, answer string, expect *todo.HandOnExpect) error {
	now := time.Now()
	s, ok, err := todo.ClosedStore(c, boss, now, false)
	if err != nil {
		return err
	}
	if !ok {
		return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("%s isn't running and has no saved list", boss)}
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return err
	}
	it, err := s.AnswerPickChecked(id, question, answer, "", todo.ViaPage, 0, expect, now)
	if err != nil {
		return refused(err)
	}
	note := inbox.AnswerPage(it.ID, it.Text, it.Answer)
	if err := issueHandOnIfNeeded(c, s, it, todo.ViaPage, &note); err != nil {
		_, _ = s.Reopen(it.ID, it.Text, time.Now())
		log.Printf("dev serve: offline issue approval #%d: %v", id, err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: err}
	}
	if err := inbox.AddPendingManagerNote(socket, note); err != nil {
		_, _ = s.Reopen(it.ID, it.Text, time.Now())
		log.Printf("dev serve: queue offline manager answer #%d: %v", id, err)
		return serve.Refused{Code: http.StatusInternalServerError, Err: fmt.Errorf("#%d answered and ticked, not queued for %s's next start: %w", id, boss, err)}
	}
	// If the manager session came up between our initial running check and queueing, deliver immediately.
	if running(c, boss) {
		if b, err := inbox.Recipient(c, boss); err == nil {
			_ = inbox.DrainPendingManagerNotesWith(socket, func(notes []inbox.Note) error {
				for _, n := range notes {
					if _, ferr := b.Send(c, control.RealClock, n); ferr != nil {
						return ferr
					}
				}
				return nil
			})
		}
	}
	return nil
}

// pageDone is dev todo done --text from the phone page.
func pageDone(stderr io.Writer) func(boss string, id int, text string) error {
	return func(boss string, id int, text string) error {
		s, closed, err := listStore(boss, true, stderr)
		switch {
		case err != nil && !errors.As(err, new(unreadList)) && !running(tmux.New(), boss):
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
		if err := s.DoneText(id, text, now); err != nil {
			return refused(err)
		}
		tellTicked(tmux.New(), boss, closed, ticked, wherePage, stderr)
		return nil
	}
}

func pageStart(stderr io.Writer) func(boss string, id int, text string) error {
	return func(boss string, id int, text string) error {
		_, err := startItem(tmux.New(), boss, id, text, stderr)
		if errors.As(err, new(notStarted)) {
			return serve.Refused{Code: http.StatusConflict, Err: err}
		}
		return refused(err)
	}
}

// pageDoing is dev todo doing --question from the phone page, refused once the item's doing or start changed since the page read it.
func pageDoing(stderr io.Writer) func(boss string, id int, text string, seen todo.Seen, doing string, stop bool) error {
	return func(boss string, id int, text string, seen todo.Seen, doing string, stop bool) error {
		c := tmux.New()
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
}

// pageReopen is dev todo reopen --question from the phone page.
func pageReopen(stderr io.Writer) func(boss string, id int, text string) error {
	return func(boss string, id int, text string) error {
		_, err := reopenItem(boss, id, text, stderr)
		if errors.As(err, new(noReopenList)) && !errors.As(err, new(unreadList)) && !running(tmux.New(), boss) {
			log.Printf("dev serve: %v", err)
			return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("no list for %s: not running, and no closed list with a ticked item", boss)}
		}
		return refused(err)
	}
}

// pageOverrule is dev todo overrule --question from the phone page: its boss must run, to be told.
func pageOverrule(stderr io.Writer) func(boss string, id int, text, option string) error {
	return func(boss string, id int, text, option string) error {
		c := tmux.New()
		if !running(c, boss) {
			return serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("%s isn't running: its decisions can't be overruled", boss)}
		}
		_, err := overruleItem(c, stderr, boss, id, text, option, todo.ViaPage)
		if errors.As(err, new(notTold)) {
			log.Printf("dev serve: %v", err)
			return serve.Refused{Code: http.StatusInternalServerError, Err: err}
		}
		return refused(err)
	}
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
