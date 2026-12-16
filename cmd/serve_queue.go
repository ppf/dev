package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const (
	defaultDrainerPollInterval = time.Second
	defaultDrainerPickupGrace  = 2 * time.Second
	// agySubmitIdleWait bounds verification when agy stays completely idle (no activity);
	// agySubmitActiveWait extends polling when agy shows activity (working, cleared box, system row, etc.)
	// while waiting for the matching USER_INPUT row to flush to transcript_full.jsonl.
	agySubmitIdleWait    = 3 * time.Second
	agySubmitActiveWait  = 10 * time.Second
	agySubmitVerifyPoll  = 150 * time.Millisecond
	maxQueuePreviewRunes = 140
)

// turnBarrier enforces strict 1-by-1 FIFO draining: after item #1 is delivered, item #2 waits
// until item #1 is observed working and back to ready, or positive prompt/transcript pickup evidence
// is seen, or pickupGrace elapses with an idle empty input box.
type turnBarrier struct {
	pane           string
	promptsBefore  string
	transcriptPath string
	beforeOffset   int64
	deliveredAt    time.Time
	seenWorking    bool
}

// managerDrainer coordinates single-flight FIFO draining of queued /manager messages together
// with the fast send path, sharing managerSendMu and a reload-drain actions counter.
type managerDrainer struct {
	c            *tmux.Client
	clk          control.Clock
	resolveFn    func(*tmux.Client, string) (control.Agent, error)
	promptFn     func(*tmux.Client, control.Clock, string, string) (bool, error)
	pollInterval time.Duration
	pickupGrace  time.Duration
	wake         chan struct{}
	runCtx       atomic.Pointer[context.Context]

	// barrier and lastWarn are guarded by managerSendMu.
	barrier  *turnBarrier
	lastWarn string
}

func newManagerDrainer(c *tmux.Client) *managerDrainer {
	return &managerDrainer{
		c:            c,
		clk:          control.RealClock,
		resolveFn:    control.Resolve,
		promptFn:     control.Prompt,
		pollInterval: defaultDrainerPollInterval,
		pickupGrace:  defaultDrainerPickupGrace,
		wake:         make(chan struct{}, 1),
	}
}

// Wake nudges the background drainer loop immediately (non-blocking).
func (d *managerDrainer) Wake() {
	if d == nil || d.wake == nil {
		return
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Send handles POST /v1/manager/send through this drainer (fast path or FIFO enqueue + wake).
func (d *managerDrainer) Send(clientMsgID, text string, images []serve.ManagerImage, device *openbot.Device) (serve.ManagerSendResult, error) {
	return pageManagerSendWithDrainer(d, d.c, d.clk, d.resolveFn, d.promptFn, clientMsgID, text, images, device)
}

// Remove cancels a single queued message by ID and immediately removes its attached screenshots.
func (d *managerDrainer) Remove(id string, _ *openbot.Device) (serve.ManagerQueueDeleteResult, error) {
	return pageManagerQueueRemoveWith(d.c, d, id)
}

// Clear cancels all queued messages and immediately removes all attached screenshots.
func (d *managerDrainer) Clear(_ *openbot.Device) (serve.ManagerQueueDeleteResult, error) {
	return pageManagerQueueClearWith(d.c, d)
}

// WaitReason returns the current queue wait reason ("" when ready), respecting any active post-delivery turnBarrier.
func (d *managerDrainer) WaitReason() string {
	managerSendMu.Lock()
	r, _, _, err := d.effectiveReadinessLocked()
	managerSendMu.Unlock()
	if err != nil {
		return ""
	}
	if r == screen.PanelReady {
		d.Wake()
	}
	return r.WaitReason()
}

// LastWarning returns the latest delivery warning recorded by this drainer.
func (d *managerDrainer) LastWarning() string {
	managerSendMu.Lock()
	defer managerSendMu.Unlock()
	return d.lastWarn
}

// Run polls and wakes to drain queued /manager messages 1-by-1 until ctx ends.
// actions is incremented across every active paste+Enter so serveReloading waits before re-execing.
func (d *managerDrainer) Run(ctx context.Context, actions *atomic.Int64) {
	if ctx != nil {
		d.runCtx.Store(&ctx)
	}
	interval := d.pollInterval
	if interval <= 0 {
		interval = defaultDrainerPollInterval
	}
	// Resume draining immediately on startup / after reload without waiting for the first tick.
	if ctx.Err() == nil {
		_, _ = d.DrainOnce(ctx, actions)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			if ctx.Err() != nil {
				return
			}
			_, _ = d.DrainOnce(ctx, actions)
		case <-t.C:
			if ctx.Err() != nil {
				return
			}
			_, _ = d.DrainOnce(ctx, actions)
		}
	}
}

func (d *managerDrainer) context() context.Context {
	if d != nil {
		if p := d.runCtx.Load(); p != nil && *p != nil {
			return *p
		}
	}
	return context.Background()
}

// DrainOnce attempts to deliver at most 1 queued item (the FIFO head) if and only if the manager
// panel is ready and no prior turnBarrier is still pending.
func (d *managerDrainer) DrainOnce(ctx context.Context, actions *atomic.Int64) (bool, error) {
	managerSendMu.Lock()
	defer managerSendMu.Unlock()

	if ctx.Err() != nil {
		return false, nil
	}
	socket, err := managerSocket(d.c)
	if err != nil {
		return false, err
	}
	q, err := inbox.OpenManagerQueue(socket)
	if err != nil {
		return false, err
	}
	if _, ok, err := q.Peek(); err != nil || !ok {
		return false, err
	}
	var drained bool
	err = managerwake.WithActivityLock(socket, func() (lerr error) {
		drained, lerr = d.drainLocked(ctx, actions, socket, q)
		return lerr
	})
	return drained, err
}

// drainLocked is DrainOnce's delivery under the activity lock, so an auto-started manager's idle close waits for it.
func (d *managerDrainer) drainLocked(ctx context.Context, actions *atomic.Int64, socket string, q inbox.ManagerQueue) (bool, error) {
	head, ok, err := q.Peek()
	if err != nil || !ok {
		return false, err
	}
	r, a, st, err := d.effectiveReadinessLocked()
	if err != nil || r != screen.PanelReady {
		return false, err
	}

	// Hold serveReloading across the active paste+Enter; re-check ctx after incrementing actions
	// so shutdown cannot race past us into re-exec while we are delivering.
	if actions != nil {
		actions.Add(1)
		defer actions.Add(-1)
	}
	if ctx.Err() != nil {
		return false, nil
	}

	// Re-verify head under lock in case anything external mutated the file.
	head, ok, err = q.Peek()
	if err != nil || !ok {
		return false, err
	}

	res, err := deliverManagerMessage(
		ctx, d.c, d.clk, d.promptFn, socket, a, st,
		head.ClientMsgID, head.Text, head.ImagePaths(), head.ImageHashes(),
		head.Device, nil,
	)
	for _, warning := range []error{errManagerPicture, errCodexThread} {
		if errors.Is(err, warning) && d.lastWarn != warning.Error() {
			d.lastWarn = warning.Error()
			log.Printf("dev serve: %s", d.lastWarn)
		}
	}
	if res.alreadyRecorded {
		// Crash-idempotency: already recorded in user-sends before a restart; drop from queue without duplicating.
		_, _, _ = q.Consume(head.ID)
		return true, nil
	}
	if res.notSent {
		// Nothing reached the pane: keep head in the queue and retry once the panel is ready again.
		return false, nil
	}
	if err != nil && res.state == inbox.UserSendUncertain {
		// Uncertain delivery (paste entered, Enter/ack uncertain): remove from queue, never auto-retry/duplicate.
		if _, _, cerr := q.Consume(head.ID); cerr != nil {
			log.Printf("dev serve: consume uncertain manager queue item %s: %v", head.ID, cerr)
		}
		d.lastWarn = fmt.Sprintf("manager queue item %s (%s) had uncertain delivery: %v", head.ID, head.ClientMsgID, err)
		log.Printf("dev serve: %s", d.lastWarn)
		d.barrier = res.barrier
		return true, nil
	}
	if err != nil {
		return false, err
	}

	// Delivered cleanly: remove head from queue (preserving saved screenshot files on disk for the manager)
	// and arm the strict 1-by-1 FIFO barrier until this turn is picked up and finishes.
	if _, _, cerr := q.Consume(head.ID); cerr != nil {
		log.Printf("dev serve: consume drained manager queue item %s: %v", head.ID, cerr)
	}
	d.barrier = res.barrier
	return true, nil
}

func (d *managerDrainer) effectiveReadinessLocked() (screen.PanelReadiness, control.Agent, control.Status, error) {
	r, a, st, err := classifyManagerPanel(d.c, d.resolveFn)
	if err != nil || d.barrier == nil {
		return r, a, st, err
	}
	if r == screen.PanelOffline || r == screen.PanelClearing || a.Pane != d.barrier.pane {
		d.barrier = nil
		return r, a, st, nil
	}
	if r == screen.PanelWorking {
		d.barrier.seenWorking = true
		return screen.PanelWorking, a, st, nil
	}
	if r != screen.PanelReady {
		return r, a, st, nil
	}
	if d.barrier.seenWorking {
		d.barrier = nil
		return screen.PanelReady, a, st, nil
	}
	if st.Prompts != "" && st.Prompts != d.barrier.promptsBefore {
		d.barrier = nil
		return screen.PanelReady, a, st, nil
	}
	if d.barrier.transcriptPath != "" {
		if info, serr := os.Stat(d.barrier.transcriptPath); serr == nil && info.Size() > d.barrier.beforeOffset {
			d.barrier = nil
			return screen.PanelReady, a, st, nil
		}
	}
	grace := d.pickupGrace
	if grace <= 0 {
		grace = defaultDrainerPickupGrace
	}
	if d.clk.Now().Sub(d.barrier.deliveredAt) >= grace {
		d.barrier = nil
		return screen.PanelReady, a, st, nil
	}
	return screen.PanelWorking, a, st, nil
}

func managerSocket(c *tmux.Client) (string, error) {
	if sock, err := inbox.Socket(c); err == nil && strings.TrimSpace(sock) != "" {
		return strings.TrimSpace(sock), nil
	}
	return tmuxEnvSocket()
}

func isManagerClearing() bool {
	s, err := bossclear.ReadStatus(sidebar.Manager)
	if err != nil {
		log.Printf("dev serve: the manager's clear: %v", err)
		return false
	}
	return s != nil && s.State == bossclear.Running
}

func isTmuxGone(err error) bool {
	if err == nil {
		return false
	}
	if tmux.IsNoServer(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "can't find pane") ||
		strings.Contains(msg, "can't find session") ||
		strings.Contains(msg, "no server running")
}

// classifyManagerPanel returns the exact manager panel readiness state:
// ready | working | terminal_draft | dialog | clearing | offline.
func classifyManagerPanel(c *tmux.Client, resolveFn func(*tmux.Client, string) (control.Agent, error)) (screen.PanelReadiness, control.Agent, control.Status, error) {
	if isManagerClearing() {
		return screen.PanelClearing, control.Agent{}, control.Status{}, nil
	}
	a, err := resolveFn(c, sidebar.Manager)
	if err != nil {
		return screen.PanelOffline, control.Agent{}, control.Status{}, nil
	}
	st, serr := control.ReadChecked(c, a.Pane)
	if serr != nil {
		if isTmuxGone(serr) {
			return screen.PanelOffline, control.Agent{}, control.Status{}, nil
		}
		st = control.Status{}
	}
	hookState := st.Trusted()
	if hookState == "" {
		hookState = a.State
	}
	waitingFor := st.WaitingFor
	if waitingFor == "" && a.Deciding {
		waitingFor = agent.PermissionPrompt
	}
	capture, cerr := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
	if cerr != nil {
		if isTmuxGone(cerr) {
			return screen.PanelOffline, control.Agent{}, control.Status{}, nil
		}
		return screen.PanelOffline, control.Agent{}, control.Status{}, cerr
	}
	return screen.ClassifyPanel(a.Label, hookState, waitingFor, capture), a, st, nil
}

type deliveryOutcome struct {
	state           string
	existing        inbox.UserSendRecord
	alreadyRecorded bool
	notSent         bool
	barrier         *turnBarrier
}

var errManagerPicture = errors.New("manager image changed or unavailable")
var errCodexThread = errors.New("Codex manager thread unavailable")

func checkManagerPictures(id string, paths, hashes []string) error {
	exts := make([]string, len(paths))
	for i, path := range paths {
		exts[i] = filepath.Ext(path)
	}
	want, err := inbox.WebPicturePaths(id, exts)
	if err != nil || len(paths) != len(hashes) {
		return errManagerPicture
	}
	for i, path := range paths {
		if path != want[i] {
			return errManagerPicture
		}
		data, _, err := inbox.ReadWebScreenshot(filepath.Base(path))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != hashes[i] {
			return errManagerPicture
		}
	}
	return nil
}

// deliverManagerMessage captures fresh delivery-time provenance (ConversationID, BeforeOffset,
// PageNonce, deliveredText, At) right before pasting into the manager pane, calling
// BeginUserSendFull + promptFn + FinishUserSend.
func deliverManagerMessage(
	ctx context.Context,
	c *tmux.Client,
	clk control.Clock,
	promptFn func(*tmux.Client, control.Clock, string, string) (bool, error),
	socket string,
	a control.Agent,
	st control.Status,
	clientMsgID, text string,
	imagePaths, imageHashes []string,
	device inbox.PageDevice,
	picsToSave []inbox.Picture,
) (deliveryOutcome, error) {
	var convID, transcriptPath string
	if a.Label == "Codex" {
		p, err := readManagerPane(c, a)
		// The first prompt can precede SessionStart, and the rollout can follow the thread ID.
		if err != nil || p.Agent != agent.Codex || (p.Thread == "" && p.Rollout != "") {
			return deliveryOutcome{}, errCodexThread
		}
		convID, transcriptPath = p.Session, p.Transcript
		if len(imagePaths) > 0 && len(picsToSave) == 0 {
			if err := checkManagerPictures(clientMsgID, imagePaths, imageHashes); err != nil {
				rec, found, lookupErr := inbox.LookupUserSend(socket, clientMsgID, text, imageHashes)
				if lookupErr != nil {
					return deliveryOutcome{}, errors.Join(err, lookupErr)
				}
				if found {
					return deliveryOutcome{alreadyRecorded: true, existing: rec, state: rec.State}, nil
				}
				return deliveryOutcome{}, err
			}
		}
	} else {
		if paneMeta, merr := c.Run("display-message", "-p", "-t", a.Pane, "#{@agent_session}\x1f#{@agent_transcript}"); merr == nil {
			convRaw, transcriptRaw, _ := strings.Cut(strings.TrimSuffix(paneMeta, "\n"), "\x1f")
			convID = strings.TrimSpace(convRaw)
			transcriptPath = strings.TrimSpace(transcriptRaw)
		}
	}

	pageDev := inbox.PageDevice{
		ID:           strings.TrimSpace(device.ID),
		Label:        strings.TrimSpace(device.Label),
		ManagerScope: device.ManagerScope,
	}
	var beforeOff int64
	if transcriptPath != "" {
		if info, serr := os.Stat(transcriptPath); serr == nil {
			off := info.Size()
			beforeOff = off
			pageDev.BeforeOffset = &off
		} else if errors.Is(serr, fs.ErrNotExist) {
			zero := int64(0)
			pageDev.BeforeOffset = &zero
		}
	}

	deliveredText := text
	if len(imagePaths) > 0 {
		joinedPaths := strings.Join(imagePaths, "\n")
		if strings.TrimSpace(text) == "" {
			deliveredText = joinedPaths
		} else {
			deliveredText = text + "\n\n" + joinedPaths
		}
	}
	recordedDelivered := deliveredText
	var agyImageToken string
	if a.Label == "Agy" && strings.TrimSpace(text) != "" && !strings.HasPrefix(strings.TrimSpace(text), "/") {
		// On agy, terminal and web inputs share the exact same USER_INPUT transcript shape. Embed a fresh
		// per-delivery cryptographic correlation nonce at actual delivery time (also for non-empty text + image(s),
		// never image-only or slash commands) so only this specific delivered turn can claim SourcePage.
		// DeliveredSHA256 hashes recordedDelivered before appending the marker so stripped-marker transcript
		// matching works for both kept-path and media forms.
		nonce, nerr := inbox.NewPageNonce()
		if nerr != nil {
			return deliveryOutcome{}, nerr
		}
		pageDev.PageNonce = nonce
		deliveredText = inbox.AppendAgyPageMarker(deliveredText, nonce)
	} else if a.Label == "Agy" && strings.TrimSpace(text) == "" && len(imagePaths) > 0 {
		// Prevent agy from swallowing path-only pastes into its media tray without submitting;
		// uses a per-send random token separate from PageNonce so it never counts as user words or approval.
		tok, terr := inbox.NewAgyImageToken()
		if terr != nil {
			return deliveryOutcome{}, terr
		}
		agyImageToken = tok
		deliveredText = inbox.AppendAgyImageMarker(deliveredText, tok)
	}

	now := clk.Now()
	rec, created, err := inbox.BeginUserSendFull(socket, clientMsgID, convID, text, recordedDelivered, imageHashes, todo.ViaPage, pageDev, now)
	if err != nil {
		return deliveryOutcome{}, err
	}
	if !created {
		return deliveryOutcome{alreadyRecorded: true, existing: rec, state: rec.State}, nil
	}

	var savedPics *inbox.SavedWebPictures
	if len(picsToSave) > 0 {
		savedPics, err = inbox.SaveWebPictures(clientMsgID, picsToSave, now)
		if err != nil {
			_ = inbox.FinishUserSend(socket, clientMsgID, "", true)
			return deliveryOutcome{}, err
		}
		defer savedPics.Keep()
	}

	if a.Label == "Codex" && savedPics != nil {
		if err := checkManagerPictures(clientMsgID, imagePaths, imageHashes); err != nil {
			savedPics.Remove()
			return deliveryOutcome{}, errors.Join(err, inbox.FinishUserSend(socket, clientMsgID, "", true))
		}
	}
	queued, err := promptFn(c, clk, a.Pane, deliveredText)
	if err == nil && a.Label == "Agy" {
		// Paste+Enter already happened: persist UserSendUncertain BEFORE waiting so a stop, crash,
		// or reload during verification never leaves a phantom "queued" record with an empty queue.
		// Only a confirmed transcript match below raises the durable record to dispatched/queued.
		if uerr := inbox.FinishUserSend(socket, clientMsgID, inbox.UserSendUncertain, false); uerr != nil {
			log.Printf("dev serve: record provisional uncertain state %s: %v", clientMsgID, uerr)
		}
		expect := inbox.AgyDeliveryExpect{
			PageNonce:  pageDev.PageNonce,
			ImageToken: agyImageToken,
		}
		if expect.PageNonce == "" {
			if strings.HasPrefix(strings.TrimSpace(text), "/") {
				expect.SlashText = text
			}
			if len(imagePaths) > 0 {
				expect.ImagePaths = imagePaths
			}
		}
		err = verifyAgyDelivery(ctx, c, clk, a.Pane, convID, st.Command != "", st.Prompts, transcriptPath, pageDev.BeforeOffset, expect)
	}
	barrier := &turnBarrier{
		pane:           a.Pane,
		promptsBefore:  st.Prompts,
		transcriptPath: transcriptPath,
		beforeOffset:   beforeOff,
		deliveredAt:    clk.Now(),
	}
	if err != nil {
		if control.NotSent(err) {
			if savedPics != nil {
				savedPics.Remove()
			}
			_ = inbox.FinishUserSend(socket, clientMsgID, "", true)
			return deliveryOutcome{notSent: true}, err
		}
		// Uncertain delivery (paste succeeded, Enter/ack failed): keep savedPics on disk because the agent may have them.
		_ = inbox.FinishUserSend(socket, clientMsgID, inbox.UserSendUncertain, false)
		return deliveryOutcome{state: inbox.UserSendUncertain, barrier: barrier}, err
	}
	state := inbox.UserSendDispatched
	if queued {
		state = inbox.UserSendQueued
	}
	if ferr := inbox.FinishUserSend(socket, clientMsgID, state, false); ferr != nil {
		log.Printf("dev serve: record manager send state %s: %v", clientMsgID, ferr)
	}
	return deliveryOutcome{state: state, barrier: barrier}, nil
}

// verifyAgyDelivery confirms right after paste+Enter on an agy pane that THIS exact message landed as a
// new USER_INPUT row in the same conversation (matched by page nonce, ordered image paths, or image marker +
// media count). Other activity (working screen, cleared box, prompt count, dialogs, non-matching rows) is
// treated only as a reason to keep polling up to agySubmitActiveWait, never as confirmation; slash commands
// may additionally confirm on session switch (/clear) or a settled empty box. Never sends a second Enter.
func verifyAgyDelivery(ctx context.Context, c *tmux.Client, clk control.Clock, pane, convBefore string, hasPromptsBefore bool, promptsBefore, transcriptPath string, beforeOff *int64, expect inbox.AgyDeliveryExpect) error {
	start := clk.Now()
	maxIdlePolls := int(agySubmitIdleWait/agySubmitVerifyPoll) + 1
	maxActivePolls := int(agySubmitActiveWait/agySubmitVerifyPoll) + 1
	isSlash := expect.SlashText != "" && len(expect.ImagePaths) == 0
	isReset := isSlash && (strings.TrimSpace(expect.SlashText) == "/clear" || strings.TrimSpace(expect.SlashText) == "/reset" || strings.TrimSpace(expect.SlashText) == "/new")
	// Scan from beforeOff when known before send; when starting offset is unknown (brand-new session,
	// metadata read failure, or stat error), only scan from 0 when expect carries this send's unique
	// PageNonce or ImageToken so older rows can never confirm.
	offsetKnown := beforeOff != nil
	curTranscript := transcriptPath
	scanOff := int64(-1)
	if beforeOff != nil {
		scanOff = *beforeOff
	} else if expect.HasUniqueToken() {
		scanOff = 0
	}

	var (
		sawActivity bool
		sawCapture  bool
		lastErr     error
	)
	for poll := 0; ; poll++ {
		if ctx != nil && ctx.Err() != nil {
			return fmt.Errorf("agy delivery verification interrupted by shutdown: %w", ctx.Err())
		}
		curConv := convBefore
		if meta, merr := c.Run("display-message", "-p", "-t", pane, "#{@agent_session}\x1f#{@agent_transcript}"); merr == nil {
			cRaw, tRaw, _ := strings.Cut(strings.TrimSuffix(meta, "\n"), "\x1f")
			if cTrim := strings.TrimSpace(cRaw); cTrim != "" {
				curConv = cTrim
			}
			if curTranscript == "" {
				if tTrim := strings.TrimSpace(tRaw); tTrim != "" {
					curTranscript = tTrim
					if offsetKnown {
						sawActivity = true
					}
				}
			}
		} else if isTmuxGone(merr) {
			return fmt.Errorf("agy pane unavailable after Enter: %w", merr)
		}

		sameConv := convBefore == "" || curConv == "" || curConv == convBefore
		if isReset && convBefore != "" && curConv != "" && curConv != convBefore {
			return nil
		}
		if sameConv && curTranscript != "" && scanOff >= 0 {
			matched, sawOther, terr := inbox.MatchAgyTranscript(curTranscript, scanOff, expect)
			if terr == nil {
				if matched {
					return nil
				}
				if sawOther && offsetKnown {
					sawActivity = true
				}
			} else if !errors.Is(terr, fs.ErrNotExist) {
				lastErr = terr
			}
		}

		if st, rerr := control.ReadChecked(c, pane); rerr == nil {
			if (hasPromptsBefore && st.Prompts != "" && st.Prompts != promptsBefore) || st.Trusted() == agent.Working {
				sawActivity = true
			}
		} else if isTmuxGone(rerr) {
			return fmt.Errorf("agy pane unavailable after Enter: %w", rerr)
		} else {
			lastErr = rerr
		}

		if capture, cerr := c.Run("capture-pane", "-p", "-e", "-t", pane); cerr == nil {
			sawCapture = true
			if screen.AgyWorking(capture) {
				sawActivity = true
			} else if _, _, _, ok := screen.AgyPermission(capture); ok {
				sawActivity = true
			} else if _, _, ok := screen.AgyTrust(capture); ok {
				sawActivity = true
			} else if isSlash && poll > 0 && screen.AgyInputEmpty(capture) {
				return nil
			}
		} else if isTmuxGone(cerr) {
			return fmt.Errorf("agy pane unavailable after Enter: %w", cerr)
		} else {
			lastErr = cerr
		}

		waitLimit := agySubmitIdleWait
		pollLimit := maxIdlePolls
		if sawActivity {
			waitLimit = agySubmitActiveWait
			pollLimit = maxActivePolls
		}
		if poll >= pollLimit || clk.Now().Sub(start) >= waitLimit {
			if !sawCapture && lastErr != nil {
				return fmt.Errorf("could not verify agy delivery after Enter: %w", lastErr)
			}
			return errors.New("agy did not record this message in its transcript after Enter")
		}
		if ctx != nil && ctx.Err() != nil {
			return fmt.Errorf("agy delivery verification interrupted by shutdown: %w", ctx.Err())
		}
		clk.Sleep(agySubmitVerifyPoll)
	}
}

func pageManagerQueueRemoveWith(c *tmux.Client, drainer *managerDrainer, id string) (serve.ManagerQueueDeleteResult, error) {
	managerSendMu.Lock()
	defer managerSendMu.Unlock()

	socket, err := managerSocket(c)
	if err != nil {
		return serve.ManagerQueueDeleteResult{}, err
	}
	q, err := inbox.OpenManagerQueue(socket)
	if err != nil {
		return serve.ManagerQueueDeleteResult{}, err
	}
	if _, err := q.Remove(id); err != nil {
		if errors.Is(err, inbox.ErrManagerQueueNotFound) {
			return serve.ManagerQueueDeleteResult{}, serve.Refused{Code: http.StatusNotFound, Err: err}
		}
		return serve.ManagerQueueDeleteResult{}, err
	}
	drainer.Wake()
	return serve.ManagerQueueDeleteResult{OK: true, ID: id, Removed: 1}, nil
}

func pageManagerQueueClearWith(c *tmux.Client, drainer *managerDrainer) (serve.ManagerQueueDeleteResult, error) {
	managerSendMu.Lock()
	defer managerSendMu.Unlock()

	socket, err := managerSocket(c)
	if err != nil {
		return serve.ManagerQueueDeleteResult{}, err
	}
	q, err := inbox.OpenManagerQueue(socket)
	if err != nil {
		return serve.ManagerQueueDeleteResult{}, err
	}
	n, err := q.Clear()
	if err != nil {
		return serve.ManagerQueueDeleteResult{}, err
	}
	drainer.Wake()
	return serve.ManagerQueueDeleteResult{OK: true, Removed: n}, nil
}

// managerQueueState builds the public queue snapshot and wait reason for ManagerState.
// It never leaks local filesystem paths for attached screenshots.
func managerQueueState(c *tmux.Client, drainer *managerDrainer) ([]serve.ManagerQueueItem, string) {
	socket, err := managerSocket(c)
	if err != nil {
		return nil, ""
	}
	q, err := inbox.OpenManagerQueue(socket)
	if err != nil {
		return nil, ""
	}
	items, err := q.List()
	if err != nil || len(items) == 0 {
		return nil, ""
	}
	scrub := homeScrubber()
	out := make([]serve.ManagerQueueItem, len(items))
	for i, it := range items {
		out[i] = serve.ManagerQueueItem{
			ID:          it.ID,
			ClientMsgID: it.ClientMsgID,
			TextPreview: queueTextPreview(it.Text, scrub),
			ImageCount:  len(it.Images),
			Images:      queueItemImages(it.Images),
			EnqueuedAt:  it.EnqueuedAt,
			Position:    i + 1,
		}
	}
	var waitReason string
	if drainer != nil {
		waitReason = drainer.WaitReason()
	} else if r, _, _, rerr := classifyManagerPanel(c, control.Resolve); rerr == nil {
		waitReason = r.WaitReason()
	}
	return out, waitReason
}

func queueTextPreview(text string, scrub func(string) string) string {
	s := inbox.RedactImagePaths(text, "[image]")
	if scrub != nil {
		s = scrub(s)
	}
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxQueuePreviewRunes {
		return string(runes[:maxQueuePreviewRunes-1]) + "…"
	}
	return s
}

// queueItemImages maps persisted queued image paths to strictly allowlisted web screenshot IDs (never leaking paths).
func queueItemImages(imgs []inbox.ManagerQueueImage) []serve.ManagerMessageImage {
	if len(imgs) == 0 {
		return nil
	}
	shotDir, _ := inbox.ScreenshotsDir()
	cleanShotDir := ""
	if shotDir != "" {
		cleanShotDir = filepath.Clean(shotDir)
	}
	var out []serve.ManagerMessageImage
	for _, img := range imgs {
		if img.Path == "" {
			continue
		}
		cleanP := filepath.Clean(img.Path)
		if cleanShotDir != "" && filepath.Dir(cleanP) != cleanShotDir {
			continue
		}
		id := filepath.Base(cleanP)
		if !inbox.ValidWebScreenshotID(id) {
			continue
		}
		out = append(out, serve.ManagerMessageImage{ID: id})
	}
	return out
}
