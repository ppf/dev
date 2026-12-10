package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

func TestManagerDrainerDelayedDrainProvenanceAgyAndPicture(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	sock := filepath.Join(tmp, "tmux.sock")

	const rule = "────────────────────────────────────────"
	agyWorking := rule + "\n>\n" + rule + "\nesc to cancel   auto · Gemini 4 Neon · high\n"
	agyIdle := rule + "\n>\n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · high\n"

	var (
		mu             sync.Mutex
		capture        = agyWorking
		hookState      = agent.Working
		convID         = "conv-old"
		transcriptPath = filepath.Join(tmp, "old_transcript_full.jsonl")
		nowTime        = time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	)
	if err := os.WriteFile(transcriptPath, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-10T09:55:00Z","content":"<USER_REQUEST>\nold\n</USER_REQUEST>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c := tmux.NewFake(func(args []string) (string, error) {
		mu.Lock()
		curCap, curState, curConv, curTr := capture, hookState, convID, transcriptPath
		mu.Unlock()
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
				return curConv + "\x1f" + curTr + "\n", nil
			case strings.Contains(fmtStr, "#{pane_current_command}"):
				return tmux.FormatRow("agy", curState, "agy", "1", "", "1700000000", curConv, "1700000000"), nil
			default:
				return sock + "\n", nil
			}
		case "capture-pane":
			return curCap, nil
		}
		return "", nil
	})

	resolve := func(*tmux.Client, string) (control.Agent, error) {
		mu.Lock()
		s := hookState
		mu.Unlock()
		return control.Agent{Pane: "%1", Label: "Agy", State: s}, nil
	}
	var delivered []string
	prompt := func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
		delivered = append(delivered, text)
		return false, nil
	}
	clk := control.Clock{
		Now:   func() time.Time { mu.Lock(); defer mu.Unlock(); return nowTime },
		Sleep: func(time.Duration) {},
	}
	drainer := &managerDrainer{
		c:           c,
		clk:         clk,
		resolveFn:   resolve,
		promptFn:    prompt,
		pickupGrace: time.Second,
		wake:        make(chan struct{}, 1),
	}
	dev := &openbot.Device{ID: "pair-iphone", Label: "iPhone"}

	// 1. Enqueue text message while Agy is WORKING (no false terminal_draft error!).
	res1, err := drainer.Send("delayed-text-1", "Dokończ to zadanie", nil, dev)
	if err != nil {
		t.Fatalf("Send while Agy working: %v", err)
	}
	if res1.State != inbox.UserSendQueued || res1.WaitReason != "working" || res1.QueuePosition != 1 {
		t.Fatalf("Send while Agy working = %+v, want queued working pos 1", res1)
	}
	if len(delivered) != 0 {
		t.Fatalf("delivered immediately while working: %v", delivered)
	}

	// 2. Also enqueue a picture message behind it.
	img := serve.ManagerImage{Ext: ".png", SHA256: "imgsha256", Data: []byte("\x89PNG-pic")}
	res2, err := drainer.Send("delayed-pic-2", "Sprawdź zrzut", []serve.ManagerImage{img}, dev)
	if err != nil || res2.State != inbox.UserSendQueued || res2.QueuePosition != 2 {
		t.Fatalf("Send picture #2 = %+v, %v", res2, err)
	}

	// 3. Advance clock by 40 minutes (> PageSendMaxSkew=30m!), switch to a NEW conversation
	//    and grow the transcript BEFORE draining (simulating /clear or long work turn).
	newTr := filepath.Join(tmp, "new_transcript_full.jsonl")
	priorLine := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-10T10:35:00Z","content":"<USER_REQUEST>\nearlier turn\n</USER_REQUEST>"}` + "\n"
	if err := os.WriteFile(newTr, []byte(priorLine), 0o600); err != nil {
		t.Fatal(err)
	}
	drainOffset := int64(len(priorLine))

	mu.Lock()
	nowTime = nowTime.Add(40 * time.Minute)
	convID = "conv-new"
	transcriptPath = newTr
	capture = agyIdle
	hookState = agent.Idle
	mu.Unlock()

	// Drain item #1.
	drained, err := drainer.DrainOnce(context.Background(), nil)
	if err != nil || !drained || len(delivered) != 1 {
		t.Fatalf("DrainOnce #1 = (%v, %v), delivered=%d", drained, err, len(delivered))
	}
	clean, nonce := inbox.StripAgyPageMarker(delivered[0])
	if clean != "Dokończ to zadanie" || len(nonce) != 32 {
		t.Fatalf("delivered[0] = %q -> (%q, %q), want clean text + fresh 32-hex nonce", delivered[0], clean, nonce)
	}

	// Verify ClaimPageUserSend passes with RequirePageCorrelation=true using drain-time offset, convID, At, and PageNonce!
	rec, tok, err := inbox.ClaimPageUserSend(sock, inbox.PageMatchInput{
		ConversationID:         "conv-new",
		RawText:                clean,
		CleanedText:            clean,
		BaseUUID:               "conv-new:step:1",
		MsgAt:                  nowTime.Add(5 * time.Second),
		Offset:                 drainOffset,
		PrevHumanOffset:        0,
		PageNonce:              nonce,
		RequirePageCorrelation: true,
	})
	if err != nil || rec == nil || tok == "" {
		t.Fatalf("ClaimPageUserSend after 40m delayed drain = (%+v, %q, %v), want valid claim", rec, tok, err)
	}
	if rec.DeviceID != "pair-iphone" || rec.DeviceLabel != "iPhone" || !rec.ManagerScope {
		t.Fatalf("claimed provenance device = %+v, want pair-iphone / ManagerScope=true", rec)
	}
	if rec.BeforeOffset == nil || *rec.BeforeOffset != drainOffset {
		t.Fatalf("claimed BeforeOffset = %v, want %d (drain time, not enqueue time)", rec.BeforeOffset, drainOffset)
	}
	if rec.ConversationID != "conv-new" {
		t.Fatalf("claimed ConversationID = %q, want conv-new", rec.ConversationID)
	}

	// 4. Advance clock past pickupGrace (or flip working->idle) and drain item #2 (picture).
	mu.Lock()
	nowTime = nowTime.Add(5 * time.Second)
	mu.Unlock()

	drained2, err := drainer.DrainOnce(context.Background(), nil)
	if err != nil || !drained2 || len(delivered) != 2 {
		t.Fatalf("DrainOnce #2 = (%v, %v), delivered=%d", drained2, err, len(delivered))
	}
	if !strings.HasPrefix(delivered[1], "Sprawdź zrzut\n\n") || !strings.Contains(delivered[1], "-1.png") {
		t.Fatalf("delivered[1] = %q, want caption + saved png path", delivered[1])
	}
	if !strings.Contains(delivered[1], "<!-- dev-page:") {
		t.Fatalf("delivered[1] = %q, want Agy page marker for text+image (#813)", delivered[1])
	}
	// Picture message MUST have Picture=true in user-sends, so ClaimPageUserSend refuses no-card claim (keeps hand-on card).
	if rec2, _, cerr := inbox.ClaimPageUserSend(sock, inbox.PageMatchInput{
		ConversationID: "conv-new",
		RawText:        delivered[1],
		CleanedText:    "Sprawdź zrzut",
		BaseUUID:       "conv-new:step:2",
		MsgAt:          nowTime.Add(2 * time.Second),
		HasImage:       true,
		Offset:         drainOffset + 200,
	}); cerr == nil || rec2 != nil {
		t.Fatalf("picture message ClaimPageUserSend = (%+v, %v), want refusal (hand-on card required)", rec2, cerr)
	}
}

func TestManagerDrainerStrictFIFOAndNotSentVsUncertain(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	sock := filepath.Join(tmp, "tmux.sock")

	const rule = "────────────────────────────────────────\n"
	claudeWorking := rule + "❯\u00a0\n" + rule + "  esc to interrupt\n"
	claudeIdle := rule + "❯\u00a0\n" + rule

	var (
		mu        sync.Mutex
		capture   = claudeWorking
		hookState = agent.Working
		prompts   = "1"
		nowTime   = time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
		promptErr error
		delivered []string
	)
	c := tmux.NewFake(func(args []string) (string, error) {
		mu.Lock()
		curCap, curState, curPrompts := capture, hookState, prompts
		mu.Unlock()
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
				return "sess-fifo\x1f\n", nil
			case strings.Contains(fmtStr, "#{pane_current_command}"):
				return tmux.FormatRow("claude", curState, "claude", curPrompts, "", "1700000000", "sess-fifo", "1700000000"), nil
			default:
				return sock + "\n", nil
			}
		case "capture-pane":
			return curCap, nil
		}
		return "", nil
	})
	resolve := func(*tmux.Client, string) (control.Agent, error) {
		mu.Lock()
		s := hookState
		mu.Unlock()
		return control.Agent{Pane: "%1", Label: "Claude", State: s}, nil
	}
	prompt := func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
		mu.Lock()
		err := promptErr
		mu.Unlock()
		if err != nil {
			return false, err
		}
		delivered = append(delivered, text)
		return false, nil
	}
	clk := control.Clock{
		Now:   func() time.Time { mu.Lock(); defer mu.Unlock(); return nowTime },
		Sleep: func(time.Duration) {},
	}
	drainer := &managerDrainer{
		c:           c,
		clk:         clk,
		resolveFn:   resolve,
		promptFn:    prompt,
		pickupGrace: 5 * time.Second,
		wake:        make(chan struct{}, 1),
	}
	dev := &openbot.Device{ID: "pair-1", Label: "Phone"}

	// Enqueue 3 messages while working.
	for i, msg := range []string{"first", "second", "third"} {
		res, err := drainer.Send(fmt.Sprintf("fifo-%d", i+1), msg, nil, dev)
		if err != nil || res.State != inbox.UserSendQueued || res.QueuePosition != i+1 {
			t.Fatalf("enqueue %s = %+v, %v", msg, res, err)
		}
	}

	// /stop bypasses non-empty queue immediately without disturbing queued items.
	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", Line: "work", Go: "work", Source: inbox.SourcePage, At: nowTime.Unix()}); err != nil {
		t.Fatal(err)
	}
	stopRes, err := drainer.Send("stop-bypass", "/stop", nil, dev)
	if err != nil || stopRes.State != "stop_unverified" {
		t.Fatalf("/stop bypass = %+v, %v", stopRes, err)
	}
	q, _ := inbox.OpenManagerQueue(sock)
	items, _ := q.List()
	if len(items) != 3 {
		t.Fatalf("/stop disturbed queue: len=%d, want 3", len(items))
	}

	// Switch manager to idle/ready, but first simulate control.NotSent -> item #1 MUST remain at head!
	mu.Lock()
	capture = claudeIdle
	hookState = agent.Idle
	badTmux := tmux.NewFake(func([]string) (string, error) { return "", errors.New("dialog popped") })
	_, notSentErr := control.Prompt(badTmux, clk, "%1", "x")
	promptErr = notSentErr
	mu.Unlock()

	drained, err := drainer.DrainOnce(context.Background(), nil)
	if err != nil || drained || len(delivered) != 0 {
		t.Fatalf("DrainOnce on NotSent = (%v, %v), delivered=%v; want (false, nil, [])", drained, err, delivered)
	}
	items, _ = q.List()
	if len(items) != 3 || items[0].ClientMsgID != "fifo-1" {
		t.Fatalf("NotSent removed head from queue: %+v", items)
	}

	// Clear error and drain -> delivers ONLY #1 ("first").
	mu.Lock()
	promptErr = nil
	mu.Unlock()
	drained, err = drainer.DrainOnce(context.Background(), nil)
	if err != nil || !drained || len(delivered) != 1 || delivered[0] != "first" {
		t.Fatalf("DrainOnce #1 = (%v, %v), delivered=%v", drained, err, delivered)
	}

	// Strict 1-by-1 FIFO: immediate second DrainOnce BEFORE #1 is picked up must NOT drain #2!
	drained, err = drainer.DrainOnce(context.Background(), nil)
	if err != nil || drained || len(delivered) != 1 {
		t.Fatalf("DrainOnce before #1 pickup = (%v, %v), delivered=%v; want false", drained, err, delivered)
	}
	if wr := drainer.WaitReason(); wr != "working" {
		t.Fatalf("WaitReason during pickup barrier = %q, want working", wr)
	}

	// Manager enters working for #1 -> still does NOT drain #2.
	mu.Lock()
	capture = claudeWorking
	hookState = agent.Working
	prompts = "2"
	mu.Unlock()
	if drained, err := drainer.DrainOnce(context.Background(), nil); err != nil || drained || len(delivered) != 1 {
		t.Fatalf("DrainOnce while #1 working = (%v, %v), delivered=%v", drained, err, delivered)
	}

	// Manager finishes #1 and returns to idle -> now #2 drains, and simulate UNCERTAIN delivery!
	mu.Lock()
	capture = claudeIdle
	hookState = agent.Idle
	promptErr = errors.New("enter ack failed")
	mu.Unlock()
	drained, err = drainer.DrainOnce(context.Background(), nil)
	if err != nil || !drained {
		t.Fatalf("DrainOnce #2 uncertain = (%v, %v), want (true, nil)", drained, err)
	}
	if drainer.LastWarning() == "" {
		t.Fatal("expected warning to be recorded on uncertain delivery")
	}
	// Uncertain item #2 MUST be removed from queue (never auto-retried/duplicated), leaving only #3!
	items, _ = q.List()
	if len(items) != 1 || items[0].ClientMsgID != "fifo-3" {
		t.Fatalf("queue after uncertain #2 = %+v, want only [fifo-3]", items)
	}
	rec2, found, lerr := inbox.LookupUserSend(sock, "fifo-2", "second", nil)
	if lerr != nil || !found || rec2.State != inbox.UserSendUncertain {
		t.Fatalf("user-send for uncertain #2 = (%+v, %v, %v), want uncertain", rec2, found, lerr)
	}

	// Wait for #2's barrier (simulate prompts increment to "3"), clear error, drain #3.
	mu.Lock()
	prompts = "3"
	promptErr = nil
	mu.Unlock()
	drained, err = drainer.DrainOnce(context.Background(), nil)
	if err != nil || !drained || len(delivered) != 2 || delivered[1] != "third" {
		t.Fatalf("DrainOnce #3 = (%v, %v), delivered=%v", drained, err, delivered)
	}
	items, _ = q.List()
	if len(items) != 0 {
		t.Fatalf("queue not empty after draining all: %+v", items)
	}
}

func TestManagerDrainerReloadGuardAndNoPathLeak(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	sock := filepath.Join(tmp, "tmux.sock")

	const rule = "────────────────────────────────────────\n"
	capture := rule + "❯\u00a0\n" + rule

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			if fmtStr == "#{@agent_session}\x1f#{@agent_transcript}" {
				return "sess-1\x1f\n", nil
			}
			return sock + "\n", nil
		case "capture-pane":
			return capture, nil
		}
		return "", nil
	})

	started := make(chan struct{})
	release := make(chan struct{})
	drainer := &managerDrainer{
		c:   c,
		clk: control.RealClock,
		resolveFn: func(*tmux.Client, string) (control.Agent, error) {
			return control.Agent{Pane: "%1", Label: "Claude", State: agent.Idle}, nil
		},
		promptFn: func(_ *tmux.Client, _ control.Clock, _, _ string) (bool, error) {
			close(started)
			<-release
			return false, nil
		},
		pickupGrace: time.Second,
		wake:        make(chan struct{}, 1),
	}

	// Enqueue an item with an image and a path in text while offline, then check ManagerState never leaks paths.
	img := serve.ManagerImage{Ext: ".png", SHA256: "abc123", Data: []byte("\x89PNG-secret")}
	offline := func(*tmux.Client, string) (control.Agent, error) { return control.Agent{}, errors.New("down") }
	res, err := pageManagerSendWith(c, control.RealClock, offline, drainer.promptFn, "leak-1", "Look at /Users/alice/secret/shot.png please", []serve.ManagerImage{img}, &openbot.Device{ID: "dev-1"})
	if err != nil || res.State != inbox.UserSendQueued {
		t.Fatalf("enqueue while offline = %+v, %v", res, err)
	}

	qItems, waitReason := managerQueueState(c, drainer)
	raw, err := json.Marshal(struct {
		Queue  []serve.ManagerQueueItem `json:"queue"`
		Reason string                   `json:"queue_wait_reason"`
	}{qItems, waitReason})
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if len(qItems) != 1 || qItems[0].ImageCount != 1 {
		t.Fatalf("managerQueueState = %+v", qItems)
	}
	if len(qItems[0].Images) != 1 || !inbox.ValidWebScreenshotID(qItems[0].Images[0].ID) {
		t.Fatalf("managerQueueState Images = %+v, want 1 allowlisted web-* ID", qItems[0].Images)
	}
	if strings.Contains(body, "screenshots/") || strings.Contains(body, "/Users/alice/secret/shot.png") || strings.Contains(body, tmp) {
		t.Fatalf("managerQueueState leaked local filesystem path: %s", body)
	}

	// Reload-drain guard: actions counter MUST be > 0 while paste+Enter is in flight.
	var actions atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = drainer.DrainOnce(context.Background(), &actions)
	}()
	<-started
	if got := actions.Load(); got != 1 {
		t.Fatalf("actions during in-flight drain = %d, want 1", got)
	}
	close(release)
	<-done
	if got := actions.Load(); got != 0 {
		t.Fatalf("actions after drain completed = %d, want 0", got)
	}
}

func TestManagerSendQueueFull429(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	sock := filepath.Join(tmp, "tmux.sock")
	c := tmux.NewFake(func(args []string) (string, error) {
		return sock + "\n", nil
	})
	offline := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{}, errors.New("not running")
	}
	prompt := func(_ *tmux.Client, _ control.Clock, _, _ string) (bool, error) {
		t.Fatal("prompt must not be called while offline")
		return false, nil
	}
	dev := &openbot.Device{ID: "pair-1"}
	for i := 1; i <= inbox.MaxManagerQueue; i++ {
		res, err := pageManagerSendWith(c, control.RealClock, offline, prompt, fmt.Sprintf("cap-%d", i), "msg", nil, dev)
		if err != nil || res.QueuePosition != i {
			t.Fatalf("enqueue %d = %+v, %v", i, res, err)
		}
	}
	img := serve.ManagerImage{Ext: ".png", SHA256: "over-sha", Data: []byte("\x89PNG-over")}
	overPaths, _ := inbox.WebPicturePaths("cap-21", []string{".png"})
	_, err := pageManagerSendWith(c, control.RealClock, offline, prompt, "cap-21", "overflow", []serve.ManagerImage{img}, dev)
	var ref serve.Refused
	if !errors.As(err, &ref) || ref.Code != http.StatusTooManyRequests {
		t.Fatalf("21st send err = %v, want 429 Refused", err)
	}
	if _, statErr := os.Stat(overPaths[0]); !os.IsNotExist(statErr) {
		t.Fatalf("overflow 429 left image file on disk: %v", statErr)
	}
}
