package cmd

import (
	"encoding/json"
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
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/serve"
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
	case !fate.Queued && errors.Is(err, inbox.ErrSuperseded):
		return refused(err)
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

func pageStart(stderr io.Writer) func(boss string, id int, text string) (int64, error) {
	return func(boss string, id int, text string) (int64, error) {
		return pageStartWith(tmux.New(), stderr, boss, id, text)
	}
}

func pageStartWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string) (at int64, err error) {
	if err := clearTold(c, boss); err != nil {
		return 0, err
	}
	res, err := startItemWith(c, startOpts{Boss: boss, ID: id, Question: text, Warn: stderr})
	switch {
	case errors.As(err, new(notStarted)):
		return 0, serve.Refused{Code: http.StatusConflict, Err: err}
	case err != nil:
		return 0, refused(err)
	}
	return res.Item.Started.At, nil
}

// pageUnstart takes the user's hand-over of their own item back from the web page.
func pageUnstart(stderr io.Writer) func(boss string, id int, text string, at int64) (string, error) {
	return func(boss string, id int, text string, at int64) (string, error) {
		return pageUnstartWith(tmux.New(), stderr, boss, id, text, at)
	}
}

func pageUnstartWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string, at int64) (untold string, err error) {
	if err := clearTold(c, boss); err != nil {
		return "", err
	}
	s, err := pageList(c, stderr, boss)
	if err != nil {
		return "", err
	}
	was, err := s.WithJournalActor("user", "page").TakeBackStart(id, text, at, time.Now())
	if err != nil {
		return "", refused(err)
	}
	if was == nil {
		return "", nil
	}
	told := false
	socket, err := tmuxSocket(c)
	if err == nil {
		again := func() (bool, error) { return s.StartedNow(id, time.Now()) }
		told, err = inbox.TakeBackStart(c, control.RealClock, socket, *was, boss, id, text, again)
	}
	if err != nil {
		fmt.Fprintf(stderr, "⚠ dev todo: #%d taken back, %s told: %v: %v\n", id, was.To, told, err)
	}
	if !told {
		return was.To, nil
	}
	return "", nil
}

// pageList is boss's list for a change of an open item on it, a closed boss's too.
func pageList(c *tmux.Client, stderr io.Writer, boss string) (todo.Store, error) {
	s, _, err := listStore(boss, true, stderr)
	if err != nil && !errors.As(err, new(unreadList)) && !running(c, boss) {
		log.Printf("dev serve: %v", err)
		return s, serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("no list for %s: not running, and no closed list with an open item", boss)}
	}
	return s, err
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
	_, err := pageReopenNoteWith(c, stderr, boss, id, text, device)
	return err
}

// pageReopenNote is pageReopen returning any user-facing hand-on withdrawal notice (e.g. "already sent").
func pageReopenNote(stderr io.Writer) func(boss string, id int, text string, device *openbot.Device) (string, error) {
	return func(boss string, id int, text string, device *openbot.Device) (string, error) {
		return pageReopenNoteWith(tmux.New(), stderr, boss, id, text, device)
	}
}

func pageReopenNoteWith(c *tmux.Client, stderr io.Writer, boss string, id int, text string, device *openbot.Device) (string, error) {
	if err := clearTold(c, boss); err != nil {
		return "", err
	}
	_, note, err := reopenItemDetailed(c, boss, id, text, todo.ViaPage, device, stderr)
	if errors.As(err, new(noReopenList)) && !errors.As(err, new(unreadList)) && !running(c, boss) {
		log.Printf("dev serve: %v", err)
		return "", serve.Refused{Code: http.StatusNotFound, Err: fmt.Errorf("no list for %s: not running, and no closed list with a ticked item", boss)}
	}
	return note, refused(err)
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

// pageSchedule updates priority, start_at and due on an open item from the web page.
func pageSchedule(stderr io.Writer) func(boss string, id int, text, priority string, startAt, due int64, from *int64) error {
	return func(boss string, id int, text, priority string, startAt, due int64, from *int64) error {
		return pageScheduleWith(tmux.New(), stderr, boss, id, text, priority, startAt, due, from)
	}
}

func pageScheduleWith(c *tmux.Client, stderr io.Writer, boss string, id int, text, priority string, startAt, due int64, from *int64) error {
	if err := clearTold(c, boss); err != nil {
		return err
	}
	s, err := pageList(c, stderr, boss)
	if err != nil {
		return err
	}
	if err := s.WithJournalActor("user", "page").SetScheduleFrom(id, text, priority, startAt, due, from, time.Now()); err != nil {
		return refused(err)
	}
	return nil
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
	if errors.As(err, new(todo.Refused)) || errors.Is(err, inbox.ErrSuperseded) {
		return serve.Refused{Code: http.StatusConflict, Err: err}
	}
	return err
}

var managerSendMu sync.Mutex

func pageManagerSendWith(
	c *tmux.Client,
	clk control.Clock,
	resolveFn func(*tmux.Client, string) (control.Agent, error),
	promptFn func(*tmux.Client, control.Clock, string, string) (bool, error),
	clientMsgID, text string,
	images []serve.ManagerImage,
	device *openbot.Device,
) (serve.ManagerSendResult, error) {
	return pageManagerSendWithDrainer(nil, c, clk, resolveFn, promptFn, clientMsgID, text, images, device)
}

func pageManagerSendWithDrainer(
	d *managerDrainer,
	c *tmux.Client,
	clk control.Clock,
	resolveFn func(*tmux.Client, string) (control.Agent, error),
	promptFn func(*tmux.Client, control.Clock, string, string) (bool, error),
	clientMsgID, text string,
	images []serve.ManagerImage,
	device *openbot.Device,
) (serve.ManagerSendResult, error) {
	managerSendMu.Lock()
	defer managerSendMu.Unlock()

	if len(images) == 0 {
		if stopID, isStop := inbox.ParseStopCommand(text); isStop {
			socket, err := managerSocket(c)
			if err != nil {
				return serve.ManagerSendResult{}, err
			}
			res, err := inbox.StopHandoffWithRequestID(c, socket, clientMsgID, stopID, "/stop", clk.Now())
			if err != nil {
				if errors.Is(err, inbox.ErrStopDelivery) {
					return serve.ManagerSendResult{}, err
				}
				return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
			}
			state := "stopped"
			if res.CancelState == inbox.CancelUnverified {
				state = "stop_unverified"
			}
			return serve.ManagerSendResult{
				ClientMsgID: clientMsgID,
				State:       state,
				CancelState: res.CancelState,
				Via:         todo.ViaPage,
				Message:     res.Message,
			}, nil
		}
		if strings.EqualFold(strings.TrimSpace(text), "wracamy do kart") {
			socket, err := managerSocket(c)
			if err != nil {
				return serve.ManagerSendResult{}, err
			}
			store, err := inbox.OpenHandoffs(socket)
			if err != nil {
				return serve.ManagerSendResult{}, err
			}
			if _, err := store.SetRequireCards(true, "manual (page)", "page", clk.Now()); err != nil {
				return serve.ManagerSendResult{}, err
			}
			return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: "policy_updated", Via: todo.ViaPage, Message: "Przywrócono obowiązkowe karty hand-on dla wszystkich zleceń."}, nil
		}
	}

	socket, err := managerSocket(c)
	if err != nil {
		return serve.ManagerSendResult{}, err
	}
	q, err := inbox.OpenManagerQueue(socket)
	if err != nil {
		return serve.ManagerSendResult{}, err
	}
	// Admission runs under the activity lock so an auto-started manager's idle close can't kill it mid-send.
	var (
		res     serve.ManagerSendResult
		offline bool
	)
	err = managerwake.WithActivityLock(socket, func() (aerr error) {
		res, aerr = pageManagerAdmitLocked(d, c, clk, resolveFn, promptFn, socket, q, clientMsgID, text, images, device, &offline)
		return aerr
	})
	if err == nil && offline {
		triggerManagerWake(c, socket, true, "page-send")
	}
	return res, err
}

// pageManagerAdmitLocked delivers or enqueues one page send; offline reports a send queued for a closed manager.
func pageManagerAdmitLocked(
	d *managerDrainer,
	c *tmux.Client,
	clk control.Clock,
	resolveFn func(*tmux.Client, string) (control.Agent, error),
	promptFn func(*tmux.Client, control.Clock, string, string) (bool, error),
	socket string,
	q inbox.ManagerQueue,
	clientMsgID, text string,
	images []serve.ManagerImage,
	device *openbot.Device,
	offline *bool,
) (serve.ManagerSendResult, error) {
	var exts, imageHashes []string
	var pics []inbox.Picture
	if len(images) > 0 {
		exts = make([]string, len(images))
		imageHashes = make([]string, len(images))
		pics = make([]inbox.Picture, len(images))
		for i, img := range images {
			exts[i] = img.Ext
			imageHashes[i] = img.SHA256
			pics[i] = inbox.NewPicture(img.Ext, img.Data)
		}
	}

	chk, err := q.CheckSend(clientMsgID, text, imageHashes)
	if err != nil {
		if errors.Is(err, inbox.ErrUserSendConflict) {
			return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
		}
		return serve.ManagerSendResult{}, err
	}
	if chk.ExistingSend != nil {
		return serve.ManagerSendResult{
			ClientMsgID: chk.ExistingSend.ClientMsgID,
			State:       chk.ExistingSend.State,
			Via:         chk.ExistingSend.Via,
		}, nil
	}
	if chk.ExistingQueue != nil {
		var r screen.PanelReadiness
		if d != nil {
			r, _, _, _ = d.effectiveReadinessLocked()
		} else {
			r, _, _, _ = classifyManagerPanel(c, resolveFn)
		}
		*offline = r == screen.PanelOffline
		return serve.ManagerSendResult{
			ClientMsgID:   chk.ExistingQueue.ClientMsgID,
			State:         inbox.UserSendQueued,
			Via:           todo.ViaPage,
			QueueID:       chk.ExistingQueue.ID,
			QueuePosition: chk.QueuePosition,
			WaitReason:    r.WaitReason(),
		}, nil
	}

	var (
		r  screen.PanelReadiness
		a  control.Agent
		st control.Status
	)
	if d != nil {
		r, a, st, err = d.effectiveReadinessLocked()
	} else {
		r, a, st, err = classifyManagerPanel(c, resolveFn)
	}
	if err != nil {
		return serve.ManagerSendResult{}, err
	}

	// Device provenance: POST /v1/manager/send is guarded by ScopeManager, so a paired device with a non-empty PairID
	// (every pairing, and dev serve's start gives older sessions one) gets ManagerScope=true.
	var pageDev inbox.PageDevice
	if device != nil && strings.TrimSpace(device.ID) != "" {
		pageDev = inbox.PageDevice{ID: device.ID, Label: device.Label, ManagerScope: true}
	}

	// Fast path: queue is empty AND panel is ready -> deliver immediately with zero added latency.
	if chk.QueueLen == 0 && r == screen.PanelReady {
		var targetPaths []string
		if len(images) > 0 {
			targetPaths, err = inbox.WebPicturePaths(clientMsgID, exts)
			if err != nil {
				return serve.ManagerSendResult{}, err
			}
		}
		out, derr := deliverManagerMessage(d.context(), c, clk, promptFn, socket, a, st, clientMsgID, text, targetPaths, imageHashes, pageDev, pics)
		if derr != nil {
			if errors.Is(derr, inbox.ErrUserSendConflict) {
				return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: derr}
			}
			if out.notSent {
				return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: derr}
			}
			if out.state == inbox.UserSendUncertain {
				if d != nil {
					d.barrier = out.barrier
				}
				return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: inbox.UserSendUncertain, Via: todo.ViaPage}, nil
			}
			return serve.ManagerSendResult{}, derr
		}
		if out.alreadyRecorded {
			return serve.ManagerSendResult{ClientMsgID: out.existing.ClientMsgID, State: out.existing.State, Via: out.existing.Via}, nil
		}
		if d != nil {
			d.barrier = out.barrier
		}
		return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: out.state, Via: todo.ViaPage}, nil
	}

	// Queue path: save validated images (0700/0600, O_CREAT|O_EXCL, pinned dirFD), enqueue FIFO, wake drainer.
	if chk.QueueLen >= inbox.MaxManagerQueue {
		return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusTooManyRequests, Err: inbox.ErrManagerQueueFull}
	}
	var savedPics *inbox.SavedWebPictures
	var qImages []inbox.ManagerQueueImage
	if len(pics) > 0 {
		savedPics, err = inbox.SaveWebPictures(clientMsgID, pics, clk.Now())
		if err != nil {
			return serve.ManagerSendResult{}, err
		}
		qImages = make([]inbox.ManagerQueueImage, len(images))
		for i, img := range images {
			qImages[i] = inbox.ManagerQueueImage{
				Path:   savedPics.Paths[i],
				Ext:    img.Ext,
				SHA256: img.SHA256,
				Bytes:  len(img.Data),
			}
		}
	}
	enq, err := q.Enqueue(clientMsgID, text, qImages, pageDev, clk.Now())
	if err != nil {
		if savedPics != nil {
			savedPics.Remove()
		}
		switch {
		case errors.Is(err, inbox.ErrManagerQueueFull):
			return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusTooManyRequests, Err: err}
		case errors.Is(err, inbox.ErrUserSendConflict):
			return serve.ManagerSendResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
		default:
			return serve.ManagerSendResult{}, err
		}
	}
	if enq.ExistingSend != nil {
		if savedPics != nil {
			savedPics.Remove()
		}
		return serve.ManagerSendResult{
			ClientMsgID: enq.ExistingSend.ClientMsgID,
			State:       enq.ExistingSend.State,
			Via:         enq.ExistingSend.Via,
		}, nil
	}
	if !enq.Created {
		if savedPics != nil {
			savedPics.Remove()
		}
	} else if savedPics != nil {
		savedPics.Keep()
	}
	d.Wake()
	*offline = r == screen.PanelOffline
	return serve.ManagerSendResult{
		ClientMsgID:   enq.Item.ClientMsgID,
		State:         inbox.UserSendQueued,
		Via:           todo.ViaPage,
		QueueID:       enq.Item.ID,
		QueuePosition: enq.Position,
		WaitReason:    r.WaitReason(),
	}, nil
}

// pageManagerStopHandoff handles POST /v1/manager/handoffs/stop (UI "Zatrzymaj" button).
func pageManagerStopHandoff(id string, device *openbot.Device) (serve.ManagerStopResult, error) {
	return pageManagerStopHandoffWith(tmux.New(), time.Now, id, device)
}

func pageManagerStopHandoffWith(c *tmux.Client, nowFn func() time.Time, id string, _ *openbot.Device) (serve.ManagerStopResult, error) {
	socket, err := inbox.Socket(c)
	if err != nil {
		return serve.ManagerStopResult{}, err
	}
	now := nowFn()
	res, err := inbox.StopHandoff(c, socket, id, "page", now)
	if err != nil {
		if errors.Is(err, inbox.ErrStopDelivery) {
			return serve.ManagerStopResult{}, err
		}
		return serve.ManagerStopResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return serve.ManagerStopResult{}, err
	}
	stats, _ := store.Stats(now)
	return serve.ManagerStopResult{
		OK:              true,
		ID:              res.Handoff.ID,
		Boss:            res.Handoff.Boss,
		AlreadyStopped:  res.AlreadyStopped,
		CancelState:     res.CancelState,
		CancelledQueued: res.CancelledQueued,
		Interrupted:     res.Interrupted,
		AutoFallback:    res.AutoFallback,
		Policy:          toServePolicy(stats),
		Message:         res.Message,
	}, nil
}

// pageManagerRateHandoff handles POST /v1/manager/handoffs/rate (UI "Zgadzam się" / "Nie zgadzam się" rating buttons).
func pageManagerRateHandoff(id, verdict, whyNot string, device *openbot.Device) (serve.ManagerRateResult, error) {
	return pageManagerRateHandoffWith(tmux.New(), time.Now, id, verdict, whyNot, device)
}

func pageManagerRateHandoffWith(c *tmux.Client, nowFn func() time.Time, id, verdict, whyNot string, device *openbot.Device) (serve.ManagerRateResult, error) {
	if device == nil {
		return serve.ManagerRateResult{}, serve.Refused{Code: http.StatusForbidden, Err: inbox.ErrRatingUserOnly}
	}
	devLabel := strings.TrimSpace(device.Label)
	if devLabel == "" {
		devLabel = strings.TrimSpace(device.ID)
	}
	if devLabel == "" {
		return serve.ManagerRateResult{}, serve.Refused{Code: http.StatusForbidden, Err: inbox.ErrRatingUserOnly}
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return serve.ManagerRateResult{}, err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return serve.ManagerRateResult{}, err
	}
	h, err := store.RateNoCard(id, verdict, whyNot, "user", todo.ViaPage, devLabel, nowFn())
	if err != nil {
		switch {
		case errors.Is(err, inbox.ErrRatingUserOnly):
			return serve.ManagerRateResult{}, serve.Refused{Code: http.StatusForbidden, Err: err}
		case errors.Is(err, inbox.ErrRatingInvalid):
			return serve.ManagerRateResult{}, serve.Refused{Code: http.StatusBadRequest, Err: err}
		case errors.Is(err, inbox.ErrHandoffNotFound):
			return serve.ManagerRateResult{}, serve.Refused{Code: http.StatusNotFound, Err: err}
		default:
			return serve.ManagerRateResult{}, err
		}
	}
	msg := fmt.Sprintf("Zapisano ocenę „Zgadzam się” dla #%s.", h.ID)
	if h.Rating != nil && h.Rating.Verdict == inbox.RatingDisagree {
		msg = fmt.Sprintf("Zapisano ocenę „Nie zgadzam się” dla #%s.", h.ID)
	}
	return serve.ManagerRateResult{
		OK:      true,
		ID:      h.ID,
		Rating:  toServeRating(h.Rating),
		Message: msg,
	}, nil
}

func toServeRating(r *inbox.HandoffRating) *serve.ManagerHandoffRating {
	if r == nil {
		return nil
	}
	scrub := homeScrubber()
	unverified := !r.IsPersonal() && r.Verdict != inbox.RatingCleared
	sourceLabel := ""
	if unverified {
		sourceLabel = inbox.ChatUnverifiedLabelPL
	}
	return &serve.ManagerHandoffRating{
		Verdict:      r.Verdict,
		WhyNot:       scrub(r.WhyNot),
		Actor:        r.Actor,
		Via:          r.Via,
		At:           r.At,
		Unverified:   unverified,
		SourceLabel:  sourceLabel,
		BatchID:      r.BatchID,
		Mode:         r.Mode,
		Bot:          r.Bot,
		UserQuote:    scrub(r.UserQuote),
		ConfirmQuote: scrub(r.ConfirmQuote),
	}
}

// pageManagerRateDecision handles POST /v1/manager/decisions/rate (R2 decision rating from /manager).
func pageManagerRateDecision(project string, seq uint64, verdict, whyNot, pick string, device *openbot.Device) (serve.ManagerDecisionRateResult, error) {
	return pageManagerRateDecisionWith(tmux.New(), time.Now, project, seq, verdict, whyNot, pick, device)
}

func pageManagerRateDecisionWith(c *tmux.Client, nowFn func() time.Time, project string, seq uint64, verdict, whyNot, pick string, device *openbot.Device) (serve.ManagerDecisionRateResult, error) {
	if device == nil || (strings.TrimSpace(device.ID) == "" && strings.TrimSpace(device.Label) == "") {
		return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusForbidden, Err: inbox.ErrRatingUserOnly}
	}
	if !openbot.ValidProjectName(project) {
		return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusBadRequest, Err: fmt.Errorf("invalid project name %q", project)}
	}
	if seq == 0 {
		return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusBadRequest, Err: errors.New("decision seq must be 1 or more")}
	}
	cleanWhyNot, cleanPick, err := todo.CheckRating(verdict, whyNot, pick)
	if err != nil {
		return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusBadRequest, Err: err}
	}
	socket, err := decisionSocket(c)
	if err != nil {
		return serve.ManagerDecisionRateResult{}, err
	}
	s, err := todo.DecisionStore(project, socket)
	if err != nil {
		return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusBadRequest, Err: err}
	}
	ev, err := s.Rate(seq, verdict, cleanWhyNot, cleanPick, "web", device, nowFn())
	if errors.As(err, new(todo.StillDone)) {
		// Saved all the same: a retry would only add another rating
		log.Printf("dev serve: %v", err)
	} else if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "not found") || strings.Contains(msg, "no decision journal"):
			return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusNotFound, Err: err}
		case strings.Contains(msg, "not a settled decision"):
			return serve.ManagerDecisionRateResult{}, serve.Refused{Code: http.StatusConflict, Err: err}
		default:
			return serve.ManagerDecisionRateResult{}, err
		}
	}
	// Decode the stored rating data so any option-label normalization done by Store.Rate is reflected back.
	var stored struct {
		WhyNot string `json:"why_not"`
		Pick   string `json:"pick"`
	}
	if json.Unmarshal(ev.Data, &stored) == nil {
		cleanWhyNot = stored.WhyNot
		cleanPick = stored.Pick
	}
	scrub := homeScrubber()
	rating := &todo.DecisionRating{
		Seq:     ev.Seq,
		At:      ev.At,
		Verdict: verdict,
		WhyNot:  scrub(cleanWhyNot),
		Pick:    scrub(cleanPick),
		Actor:   ev.Actor,
		Via:     ev.Via,
	}
	msg := fmt.Sprintf("Zapisano ocenę „Zgadzam się” dla %s:%d.", project, seq)
	if verdict == "disagree" {
		msg = fmt.Sprintf("Zapisano ocenę „Nie zgadzam się” dla %s:%d.", project, seq)
	}
	return serve.ManagerDecisionRateResult{
		OK:      true,
		Project: project,
		Seq:     seq,
		Rating:  rating,
		Message: msg,
	}, nil
}

// pageManagerSetPolicy handles POST /v1/manager/handoffs/policy (manual card-requirement switch on /manager).
func pageManagerSetPolicy(requireCards bool, device *openbot.Device) (serve.ManagerHandOnPolicy, error) {
	return pageManagerSetPolicyWith(tmux.New(), time.Now, requireCards, device)
}

func pageManagerSetPolicyWith(c *tmux.Client, nowFn func() time.Time, requireCards bool, _ *openbot.Device) (serve.ManagerHandOnPolicy, error) {
	socket, err := inbox.Socket(c)
	if err != nil {
		return serve.ManagerHandOnPolicy{}, err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return serve.ManagerHandOnPolicy{}, err
	}
	now := nowFn()
	if _, err := store.SetRequireCards(requireCards, "manual", "page", now); err != nil {
		return serve.ManagerHandOnPolicy{}, err
	}
	stats, err := store.Stats(now)
	if err != nil {
		return serve.ManagerHandOnPolicy{}, err
	}
	return toServePolicy(stats), nil
}

func toServePolicy(st inbox.FalseStartStats) serve.ManagerHandOnPolicy {
	return serve.ManagerHandOnPolicy{
		RequireCards:      st.RequireCards,
		Reason:            st.Reason,
		WindowTotal:       st.WindowTotal,
		WindowFalseStarts: st.WindowFalseStarts,
		ConsecutiveFalse:  st.ConsecutiveFalse,
		Last7dTotal:       st.Last7dTotal,
		Last7dFalseStarts: st.Last7dFalseStarts,
	}
}
