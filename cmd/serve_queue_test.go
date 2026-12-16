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
		mu.Lock()
		delivered = append(delivered, text)
		capture = agyWorking
		tr := transcriptPath
		step := len(delivered)
		ts := nowTime
		mu.Unlock()
		if f, ferr := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
			_, _ = f.WriteString(agyTestUserRow(t, step, ts, text, nil))
			_ = f.Close()
		}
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
	capture = agyIdle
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

func TestManagerAgyImageOnlyMarkerAndDeliveryVerification(t *testing.T) {
	const rule = "────────────────────────────────────────"
	agyIdle := rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n"
	agyWorking := rule + "\n> \n" + rule + "\nesc to cancel   auto · Gemini 4 Neon · medium\n"
	agyStuckMedia := "\n  ▸ 📎 4 media attached  (ctrl+o to expand)\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n"

	makeImg := func(n int) serve.ManagerImage {
		return serve.ManagerImage{
			Ext:    ".png",
			SHA256: fmt.Sprintf("img-sha-%d", n),
			Data:   []byte(fmt.Sprintf("\x89PNG-fake-%d", n)),
		}
	}

	t.Run("image-only 1, 3, 4 pictures on agy append dev-images marker, preserve order, and deduplicate retries", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		sock := filepath.Join(tmp, "tmux.sock")
		tr := filepath.Join(tmp, "transcript_full.jsonl")
		if err := os.WriteFile(tr, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			capture   = agyIdle
			delivered []string
		)
		c := tmux.NewFake(func(args []string) (string, error) {
			mu.Lock()
			capStr := capture
			mu.Unlock()
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch {
				case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
					return "conv-img\x1f" + tr + "\n", nil
				case strings.Contains(fmtStr, "#{pane_current_command}"):
					return tmux.FormatRow("agy", agent.Idle, "agy", "1", "", "1700000000", "conv-img", "1700000000"), nil
				default:
					return sock + "\n", nil
				}
			case "capture-pane":
				return capStr, nil
			}
			return "", nil
		})
		resolve := func(*tmux.Client, string) (control.Agent, error) {
			return control.Agent{Pane: "%1", Label: "Agy", State: agent.Idle}, nil
		}
		now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
		prompt := func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
			mu.Lock()
			delivered = append(delivered, text)
			capture = agyWorking
			step := len(delivered)
			mu.Unlock()
			f, ferr := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
			if ferr != nil {
				return false, ferr
			}
			_, _ = f.WriteString(agyTestUserRow(t, step, now, text, nil))
			_ = f.Close()
			return false, nil
		}
		clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
		dev := &openbot.Device{ID: "pair-1", Label: "Phone"}

		seenTokens := map[string]bool{}
		for _, count := range []int{1, 3, 4} {
			mu.Lock()
			capture = agyIdle
			mu.Unlock()
			imgs := make([]serve.ManagerImage, count)
			for i := range count {
				imgs[i] = makeImg(count*10 + i + 1)
			}
			msgID := fmt.Sprintf("agy-img-only-%d", count)
			res, err := pageManagerSendWith(c, clk, resolve, prompt, msgID, "", imgs, dev)
			if err != nil || res.State != inbox.UserSendDispatched {
				t.Fatalf("count=%d send = (%+v, %v), want dispatched", count, res, err)
			}
			got := delivered[len(delivered)-1]
			if _, nonce := inbox.StripAgyPageMarker(got); nonce != "" {
				t.Fatalf("count=%d got unexpected dev-page nonce %q in %q", count, nonce, got)
			}
			body, imgTok := inbox.StripAgyImageMarker(got, false)
			if imgTok == "" {
				t.Fatalf("count=%d delivered %q missing per-send dev-images marker", count, got)
			}
			if seenTokens[imgTok] {
				t.Fatalf("count=%d reused dev-images token %q across sends", count, imgTok)
			}
			seenTokens[imgTok] = true
			lines := strings.Split(body, "\n")
			if len(lines) != count {
				t.Fatalf("count=%d delivered paths = %v, want %d lines", count, lines, count)
			}
			for i, line := range lines {
				wantSuffix := fmt.Sprintf("-%d.png", i+1)
				if !strings.HasSuffix(line, wantSuffix) {
					t.Errorf("count=%d path[%d] = %q, want suffix %q", count, i, line, wantSuffix)
				}
			}

			// Exact retry with same client_msg_id must NOT send a second time.
			before := len(delivered)
			resDup, err := pageManagerSendWith(c, clk, resolve, prompt, msgID, "", imgs, dev)
			if err != nil || resDup.State != inbox.UserSendDispatched || len(delivered) != before {
				t.Fatalf("count=%d retry = (%+v, %v, delivered=%d->%d), want idempotent no-resend", count, resDup, err, before, len(delivered))
			}
		}
	})

	t.Run("stuck agy media tray after Enter reports uncertain without double-send", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		sock := filepath.Join(tmp, "tmux.sock")
		tr := filepath.Join(tmp, "transcript_full.jsonl")
		if err := os.WriteFile(tr, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		var (
			mu          sync.Mutex
			capture     = agyIdle
			promptCalls int
		)
		c := tmux.NewFake(func(args []string) (string, error) {
			mu.Lock()
			capStr := capture
			mu.Unlock()
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch {
				case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
					return "conv-stuck\x1f" + tr + "\n", nil
				case strings.Contains(fmtStr, "#{pane_current_command}"):
					return tmux.FormatRow("agy", agent.Idle, "agy", "1", "", "1700000000", "conv-stuck", "1700000000"), nil
				default:
					return sock + "\n", nil
				}
			case "capture-pane":
				return capStr, nil
			}
			return "", nil
		})
		resolve := func(*tmux.Client, string) (control.Agent, error) {
			return control.Agent{Pane: "%1", Label: "Agy", State: agent.Idle}, nil
		}
		prompt := func(_ *tmux.Client, _ control.Clock, _, _ string) (bool, error) {
			mu.Lock()
			promptCalls++
			// Simulate agy swallowing the paste into its media tray and ignoring Enter.
			capture = agyStuckMedia
			mu.Unlock()
			return false, nil
		}
		// Frozen clock tests that verifyAgyDelivery never hangs on a frozen fake clock!
		now := time.Date(2026, 12, 16, 11, 6, 53, 0, time.UTC)
		clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
		dev := &openbot.Device{ID: "pair-1", Label: "Phone"}
		imgs := []serve.ManagerImage{makeImg(1), makeImg(2), makeImg(3), makeImg(4)}

		res, err := pageManagerSendWith(c, clk, resolve, prompt, "agy-stuck-4", "", imgs, dev)
		if err != nil {
			t.Fatalf("stuck send err = %v, want nil with uncertain result", err)
		}
		if res.State != inbox.UserSendUncertain {
			t.Fatalf("stuck send state = %q, want %q", res.State, inbox.UserSendUncertain)
		}
		if promptCalls != 1 {
			t.Fatalf("promptCalls = %d, want 1 (never double-send)", promptCalls)
		}
		// Retry with same client_msg_id stays uncertain and never re-pastes.
		res2, err := pageManagerSendWith(c, clk, resolve, prompt, "agy-stuck-4", "", imgs, dev)
		if err != nil || res2.State != inbox.UserSendUncertain || promptCalls != 1 {
			t.Fatalf("retry after stuck = (%+v, %v, calls=%d), want uncertain with 1 call", res2, err, promptCalls)
		}
		// Queued drainer path also marks uncertain, consumes item, records warning, and never retries.
		drainer := &managerDrainer{
			c:           c,
			clk:         clk,
			resolveFn:   resolve,
			promptFn:    prompt,
			pickupGrace: time.Second,
			wake:        make(chan struct{}, 1),
		}
		mu.Lock()
		capture = agyWorking
		mu.Unlock()
		qRes, err := drainer.Send("agy-stuck-q", "", []serve.ManagerImage{makeImg(9)}, dev)
		if err != nil || qRes.State != inbox.UserSendQueued {
			t.Fatalf("enqueue while working = (%+v, %v)", qRes, err)
		}
		mu.Lock()
		capture = agyIdle
		mu.Unlock()
		drained, err := drainer.DrainOnce(context.Background(), nil)
		if err != nil || !drained {
			t.Fatalf("DrainOnce stuck = (%v, %v), want (true, nil)", drained, err)
		}
		if promptCalls != 2 || !strings.Contains(drainer.LastWarning(), "uncertain") {
			t.Fatalf("drainer stuck calls=%d warn=%q", promptCalls, drainer.LastWarning())
		}
		q, err := inbox.OpenManagerQueue(sock)
		if err != nil {
			t.Fatal(err)
		}
		if items, _ := q.List(); len(items) != 0 {
			t.Fatalf("queue after uncertain drain = %+v, want empty (never auto-retry)", items)
		}
	})

	t.Run("Claude image-only send omits agy marker", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		sock := filepath.Join(tmp, "tmux.sock")
		const claudeRule = "────────────────────────────────────────\n"
		claudeIdle := claudeRule + "❯\u00a0\n" + claudeRule

		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				if fmtStr == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "sess-claude\x1f\n", nil
				}
				return sock + "\n", nil
			case "capture-pane":
				return claudeIdle, nil
			}
			return "", nil
		})
		resolve := func(*tmux.Client, string) (control.Agent, error) {
			return control.Agent{Pane: "%1", Label: "Claude", State: agent.Idle}, nil
		}
		var delivered string
		prompt := func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
			delivered = text
			return false, nil
		}
		clk := control.Clock{Now: func() time.Time { return time.Date(2026, 12, 16, 11, 10, 0, 0, time.UTC) }, Sleep: func(time.Duration) {}}
		res, err := pageManagerSendWith(c, clk, resolve, prompt, "claude-img-3", "", []serve.ManagerImage{makeImg(1), makeImg(2), makeImg(3)}, &openbot.Device{ID: "pair-1"})
		if err != nil || res.State != inbox.UserSendDispatched {
			t.Fatalf("claude send = (%+v, %v)", res, err)
		}
		if strings.Contains(delivered, "dev-images") || strings.Contains(delivered, "dev-page") {
			t.Fatalf("claude image-only delivered unexpected marker: %q", delivered)
		}
		if len(strings.Split(delivered, "\n")) != 3 {
			t.Fatalf("claude image-only delivered = %q, want 3 paths", delivered)
		}
	})

	t.Run("verifyAgyDelivery requires matching USER_INPUT in same conversation and handles slow starts", func(t *testing.T) {
		tmp := t.TempDir()
		tr := filepath.Join(tmp, "transcript_full.jsonl")
		if err := os.WriteFile(tr, []byte("initial\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		initialOff := int64(len("initial\n"))
		now := time.Date(2026, 12, 16, 11, 20, 0, 0, time.UTC)
		advancingClk := func() (control.Clock, *time.Duration) {
			cur := now
			var slept time.Duration
			return control.Clock{
				Now:   func() time.Time { return cur },
				Sleep: func(d time.Duration) { cur = cur.Add(d); slept += d },
			}, &slept
		}
		nonce, _ := inbox.NewPageNonce()
		wrongNonce, _ := inbox.NewPageNonce()
		tok1, _ := inbox.NewAgyImageToken()
		tok2, _ := inbox.NewAgyImageToken()
		p1 := "/Users/alice/.local/state/dev/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png"
		p2 := "/Users/alice/.local/state/dev/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-2.png"
		p3 := "/Users/alice/.local/state/dev/screenshots/web-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-1.png"
		p4 := "/Users/alice/.local/state/dev/screenshots/web-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-2.png"

		// 1. Unrelated activity (SYSTEM_MESSAGE, Working screen, prompt counter increment, dialog, arbitrary bytes,
		// wrong nonce) MUST NOT confirm a failed/stuck send!
		sysRow := `{"step_index":1,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","created_at":"2026-12-16T11:20:01Z","content":"hook"}` + "\n"
		wrongRow := agyTestUserRow(t, 2, now.Add(time.Second), inbox.AppendAgyPageMarker("other", wrongNonce), nil)
		if err := os.WriteFile(tr, []byte("initial\n"+sysRow+wrongRow+"not-json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name    string
			cap     string
			state   string
			prompts string
		}{
			{"SYSTEM_MESSAGE + stuck media tray", agyStuckMedia, agent.Idle, "1"},
			{"unrelated Working screen + prompt bump", agyWorking, agent.Working, "2"},
			{"unrelated trust dialog", "Accessing workspace:\n/tmp\nDo you trust the contents of this project?\n> Yes, I trust this folder\n  No, exit\n", agent.Idle, "1"},
			{"blank capture", "", agent.Idle, "1"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := tmux.NewFake(func(args []string) (string, error) {
					switch args[0] {
					case "capture-pane":
						return tc.cap, nil
					case "display-message":
						if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
							return "conv-1\x1f" + tr + "\n", nil
						}
						return tmux.FormatRow("agy", tc.state, "agy", tc.prompts, "", "1700000000", "conv-1", "1700000000"), nil
					}
					return "", nil
				})
				clk, _ := advancingClk()
				if err := verifyAgyDelivery(context.Background(), c, clk, "%1", "conv-1", true, "1", tr, &initialOff, inbox.AgyDeliveryExpect{PageNonce: nonce}); err == nil {
					t.Fatalf("%s: verifyAgyDelivery = nil, want error", tc.name)
				}
			})
		}

		// 2. Idle stuck send with zero activity stops at agySubmitIdleWait (3s), not agySubmitActiveWait (10s).
		if err := os.WriteFile(tr, []byte("initial\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cStuck := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return agyStuckMedia, nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "conv-1\x1f" + tr + "\n", nil
				}
				return tmux.FormatRow("agy", agent.Idle, "agy", "1", "", "1700000000", "conv-1", "1700000000"), nil
			}
			return "", nil
		})
		clkStuck, sleptStuck := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cStuck, clkStuck, "%1", "conv-1", true, "1", tr, &initialOff, inbox.AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err == nil {
			t.Fatal("stuck idle send returned nil, want error")
		}
		if *sleptStuck > agySubmitIdleWait+agySubmitVerifyPoll {
			t.Fatalf("stuck idle send waited %s, want <= %s (should not hold lock for active window)", *sleptStuck, agySubmitIdleWait+agySubmitVerifyPoll)
		}

		// 3. Slow agy start (>3s): Working activity seen early extends wait, and matching USER_INPUT at 5s confirms!
		slowTr := filepath.Join(tmp, "slow_transcript_full.jsonl")
		if err := os.WriteFile(slowTr, []byte("initial\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cur := now
		wrote := false
		slowClk := control.Clock{
			Now: func() time.Time { return cur },
			Sleep: func(d time.Duration) {
				cur = cur.Add(d)
				if !wrote && cur.Sub(now) >= 5*time.Second {
					wrote = true
					_ = os.WriteFile(slowTr, []byte("initial\n"+agyTestUserRow(t, 3, cur, inbox.AppendAgyImageMarker(p1+"\n"+p2, tok1), nil)), 0o600)
				}
			},
		}
		cSlow := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return agyWorking, nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "conv-1\x1f" + slowTr + "\n", nil
				}
				return tmux.FormatRow("agy", agent.Working, "agy", "2", "", "1700000000", "conv-1", "1700000000"), nil
			}
			return "", nil
		})
		if err := verifyAgyDelivery(context.Background(), cSlow, slowClk, "%1", "conv-1", true, "1", slowTr, &initialOff, inbox.AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err != nil {
			t.Fatalf("slow agy start at 5s = %v, want nil", err)
		}

		// 4. Different conversation (@agent_session changed) MUST NOT confirm even if file has matching row.
		cOtherConv := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return agyIdle, nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "conv-other\x1f" + slowTr + "\n", nil
				}
				return tmux.FormatRow("agy", agent.Idle, "agy", "1", "", "1700000000", "conv-other", "1700000000"), nil
			}
			return "", nil
		})
		clkOther, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cOtherConv, clkOther, "%1", "conv-1", true, "1", slowTr, &initialOff, inbox.AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err == nil {
			t.Fatal("different conversation returned nil, want error")
		}

		// 5. Media-converted image-only turn (per-send token + matching media count) confirms ONLY that send;
		// another send with the same media count (different ImageToken) or wrong count MUST NOT confirm.
		mediaTr := filepath.Join(tmp, "media_transcript_full.jsonl")
		twoMedia := []map[string]string{{"mime_type": "image/png", "uri": "/tmp/.user_uploaded/0.png"}, {"mime_type": "image/png", "uri": "/tmp/.user_uploaded/1.png"}}
		if err := os.WriteFile(mediaTr, []byte("initial\n"+agyTestUserRow(t, 4, now, "<!-- dev-images:"+tok1+" -->", twoMedia)), 0o600); err != nil {
			t.Fatal(err)
		}
		cMedia := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return agyWorking, nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "conv-1\x1f" + mediaTr + "\n", nil
				}
				return tmux.FormatRow("agy", agent.Working, "agy", "2", "", "1700000000", "conv-1", "1700000000"), nil
			}
			return "", nil
		})
		clkM1, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cMedia, clkM1, "%1", "conv-1", true, "1", mediaTr, &initialOff, inbox.AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err != nil {
			t.Fatalf("media-converted matching token+count = %v, want nil", err)
		}
		clkMOther, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cMedia, clkMOther, "%1", "conv-1", true, "1", mediaTr, &initialOff, inbox.AgyDeliveryExpect{ImageToken: tok2, ImagePaths: []string{p3, p4}}); err == nil {
			t.Fatal("media-converted row confirmed a different send with same count, want error")
		}
		clkM2, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cMedia, clkM2, "%1", "conv-1", true, "1", mediaTr, &initialOff, inbox.AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1}}); err == nil {
			t.Fatal("media-converted wrong count = nil, want error")
		}

		// 6. Unknown starting offset (brand-new session or initial metadata read error):
		// older rows NEVER confirm; only rows carrying this send's unique PageNonce or ImageToken confirm.
		freshTr := filepath.Join(tmp, "fresh_transcript_full.jsonl")
		if err := os.WriteFile(freshTr, []byte(
			agyTestUserRow(t, 0, now, "/review\n\n"+p1, nil)+
				agyTestUserRow(t, 1, now, "<!-- dev-images:"+tok1+" -->", twoMedia)+
				agyTestUserRow(t, 2, now, inbox.AppendAgyPageMarker("first", nonce), nil),
		), 0o600); err != nil {
			t.Fatal(err)
		}
		cFresh := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return agyWorking, nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "conv-fresh\x1f" + freshTr + "\n", nil
				}
				return tmux.FormatRow("agy", agent.Working, "agy", "1", "", "1700000000", "conv-fresh", "1700000000"), nil
			}
			return "", nil
		})
		clkFresh, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cFresh, clkFresh, "%1", "", false, "", "", nil, inbox.AgyDeliveryExpect{PageNonce: nonce}); err != nil {
			t.Fatalf("unknown offset with unique PageNonce = %v, want nil", err)
		}
		clkFreshSlash, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cFresh, clkFreshSlash, "%1", "", false, "", "", nil, inbox.AgyDeliveryExpect{SlashText: "/review", ImagePaths: []string{p1}}); err == nil {
			t.Fatal("unknown offset confirmed slash+image from already-existing row, want error")
		}
		clkFreshWrongTok, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cFresh, clkFreshWrongTok, "%1", "", false, "", "", nil, inbox.AgyDeliveryExpect{ImageToken: tok2, ImagePaths: []string{p1, p2}}); err == nil {
			t.Fatal("unknown offset confirmed picture-only send from older row with different token, want error")
		}

		// 7. Slash command (/clear) confirms on empty settled box or session switch; pane gone exits fast.
		clkSlash, _ := advancingClk()
		cSlash := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "capture-pane" {
				return agyIdle, nil
			}
			return tmux.FormatRow("agy", agent.Idle, "agy", "1", "", "1700000000", "conv-1", "1700000000"), nil
		})
		if err := verifyAgyDelivery(context.Background(), cSlash, clkSlash, "%1", "conv-1", true, "1", "", nil, inbox.AgyDeliveryExpect{SlashText: "/clear"}); err != nil {
			t.Fatalf("slash /clear settle = %v, want nil", err)
		}
		// Slash text + attached image is NOT treated as a local slash/reset command: empty box alone must fail,
		// while the delivered kept-path transcript row confirms.
		clkSlashImgFail, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cSlash, clkSlashImgFail, "%1", "conv-1", true, "1", tr, &initialOff, inbox.AgyDeliveryExpect{SlashText: "/clear", ImagePaths: []string{p1}}); err == nil {
			t.Fatal("slash+image confirmed on empty box without transcript row, want error")
		}
		slashImgTr := filepath.Join(tmp, "slash_img_transcript_full.jsonl")
		if err := os.WriteFile(slashImgTr, []byte("initial\n"+agyTestUserRow(t, 5, now, "/review\n\n"+p1, nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		cSlashImgOK := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "capture-pane":
				return agyWorking, nil
			case "display-message":
				if args[len(args)-1] == "#{@agent_session}\x1f#{@agent_transcript}" {
					return "conv-1\x1f" + slashImgTr + "\n", nil
				}
				return tmux.FormatRow("agy", agent.Working, "agy", "2", "", "1700000000", "conv-1", "1700000000"), nil
			}
			return "", nil
		})
		clkSlashImgOK, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cSlashImgOK, clkSlashImgOK, "%1", "conv-1", true, "1", slashImgTr, &initialOff, inbox.AgyDeliveryExpect{SlashText: "/review", ImagePaths: []string{p1}}); err != nil {
			t.Fatalf("slash+image matching transcript = %v, want nil", err)
		}
		gonePolls := 0
		cGone := tmux.NewFake(func(args []string) (string, error) {
			gonePolls++
			return "", errors.New("can't find pane: %1")
		})
		clkGone, _ := advancingClk()
		if err := verifyAgyDelivery(context.Background(), cGone, clkGone, "%1", "conv-1", true, "1", "", nil, inbox.AgyDeliveryExpect{PageNonce: nonce}); err == nil || !strings.Contains(err.Error(), "can't find pane") || gonePolls > 2 {
			t.Fatalf("pane gone = (%v, polls=%d), want fast wrapped error", err, gonePolls)
		}
	})

	t.Run("stop or crash during agy verification persists uncertain before wait and exits early on shutdown", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		sock := filepath.Join(tmp, "tmux.sock")
		tr := filepath.Join(tmp, "transcript_full.jsonl")
		// Seed a SYSTEM_MESSAGE so verification enters the extended active wait (10s).
		sysRow := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","created_at":"2026-12-16T11:25:00Z","content":"hook"}` + "\n"
		if err := os.WriteFile(tr, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		capture := agyIdle
		pastes := 0
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch fmtStr {
				case "#{socket_path}":
					return sock + "\n", nil
				case "#{@agent_session}\x1f#{@agent_transcript}":
					return "conv-stop\x1f" + tr + "\n", nil
				default:
					return tmux.FormatRow("agy", agent.Idle, "agy", "1", "", "1700000000", "conv-stop", "1700000000"), nil
				}
			case "capture-pane":
				mu.Lock()
				out := capture
				mu.Unlock()
				return out, nil
			}
			return "", nil
		})
		resolve := func(*tmux.Client, string) (control.Agent, error) {
			return control.Agent{Pane: "%1", Label: "Agy"}, nil
		}
		prompt := func(_ *tmux.Client, _ control.Clock, _, _ string) (bool, error) {
			mu.Lock()
			pastes++
			capture = agyStuckMedia
			mu.Unlock()
			_ = os.WriteFile(tr, []byte(sysRow), 0o600)
			return false, nil
		}

		msgID := "agy-stop-mid-wait"
		img := makeImg(77)
		now := time.Date(2026, 12, 16, 11, 25, 0, 0, time.UTC)
		cur := now
		var slept time.Duration
		var midWaitState string
		var midWaitFound bool
		ctx, cancel := context.WithCancel(context.Background())

		clk := control.Clock{
			Now: func() time.Time { return cur },
			Sleep: func(d time.Duration) {
				cur = cur.Add(d)
				slept += d
				if !midWaitFound {
					// Right on the first wait tick (before verifyAgyDelivery finishes), the durable record
					// MUST ALREADY say "uncertain" so a hard crash/SIGKILL never leaves "queued".
					rec, found, lerr := inbox.LookupUserSend(sock, msgID, "", []string{img.SHA256})
					if lerr == nil && found {
						midWaitFound = true
						midWaitState = rec.State
					}
				}
				if slept >= 450*time.Millisecond {
					cancel() // simulate SIGTERM / shutdown during the 10s active wait
				}
			},
		}

		d := newManagerDrainer(c)
		d.resolveFn = resolve
		d.clk = clk
		d.promptFn = prompt
		d.runCtx.Store(&ctx)
		dev := &openbot.Device{ID: "pair-1", Label: "Phone"}
		res, err := pageManagerSendWithDrainer(d, c, clk, resolve, prompt, msgID, "", []serve.ManagerImage{img}, dev)
		if err != nil || res.State != inbox.UserSendUncertain {
			t.Fatalf("interrupted send = (%+v, %v), want uncertain", res, err)
		}
		if !midWaitFound || midWaitState != inbox.UserSendUncertain {
			t.Fatalf("durable state during wait = (found=%v, state=%q), want (true, %q)", midWaitFound, midWaitState, inbox.UserSendUncertain)
		}
		if slept >= 2*time.Second {
			t.Fatalf("verifyAgyDelivery waited %s after shutdown cancel, want early exit", slept)
		}
		// Queue must be empty, and retrying the identical message on a fresh drainer must report
		// uncertain (never queued) and NEVER paste a second time.
		q, qerr := inbox.OpenManagerQueue(sock)
		if qerr != nil {
			t.Fatal(qerr)
		}
		if items, _ := q.List(); len(items) != 0 {
			t.Fatalf("queue items = %d, want 0", len(items))
		}
		dRetry := newManagerDrainer(c)
		dRetry.resolveFn = resolve
		resRetry, err := pageManagerSendWithDrainer(dRetry, c, clk, resolve, prompt, msgID, "", []serve.ManagerImage{img}, dev)
		if err != nil || resRetry.State != inbox.UserSendUncertain || resRetry.QueueID != "" {
			t.Fatalf("retry after stop = (%+v, %v), want uncertain with empty QueueID", resRetry, err)
		}
		if pastes != 1 {
			t.Fatalf("pastes = %d, want 1 (retry must never paste again)", pastes)
		}

		// When a matching row DOES land during verification, the durable record is raised from uncertain to dispatched.
		msgOK := "agy-confirm-upgrade"
		imgOK := makeImg(78)
		var okMidState string
		var okDelivered string
		mu.Lock()
		capture = agyIdle
		mu.Unlock()
		promptOK := func(_ *tmux.Client, _ control.Clock, _, deliveredText string) (bool, error) {
			okDelivered = deliveredText
			mu.Lock()
			capture = agyWorking
			mu.Unlock()
			return false, nil
		}
		curOK := now
		wroteOK := false
		clkOK := control.Clock{
			Now: func() time.Time { return curOK },
			Sleep: func(d time.Duration) {
				curOK = curOK.Add(d)
				if okMidState == "" {
					if rec, found, _ := inbox.LookupUserSend(sock, msgOK, "", []string{imgOK.SHA256}); found {
						okMidState = rec.State
					}
				}
				if !wroteOK {
					wroteOK = true
					f, _ := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
					_, _ = f.WriteString(agyTestUserRow(t, 1, curOK, okDelivered, nil))
					_ = f.Close()
				}
			},
		}
		dOK := newManagerDrainer(c)
		dOK.resolveFn = resolve
		resOK, err := pageManagerSendWithDrainer(dOK, c, clkOK, resolve, promptOK, msgOK, "", []serve.ManagerImage{imgOK}, dev)
		if err != nil || resOK.State != inbox.UserSendDispatched {
			t.Fatalf("confirmed upgrade = (%+v, %v), want dispatched", resOK, err)
		}
		if okMidState != inbox.UserSendUncertain {
			t.Fatalf("provisional state before match = %q, want %q", okMidState, inbox.UserSendUncertain)
		}
		if rec, found, _ := inbox.LookupUserSend(sock, msgOK, "", []string{imgOK.SHA256}); !found || rec.State != inbox.UserSendDispatched {
			t.Fatalf("final durable state = (found=%v, state=%q), want (true, %q)", found, rec.State, inbox.UserSendDispatched)
		}
	})
}
