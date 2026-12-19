package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestNeutralWakeEnvStripsAgentMarkers(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"TMUX=/tmp/tmux-501/default,123,0",
		"TMUX_PANE=%4",
		"CLAUDECODE=1",
		agent.MarkerEnv + "=claude",
		agent.OpenBotMarkerEnv + "=1",
		agent.BotMarkerEnv + "=1",
		"XDG_STATE_HOME=/tmp/state",
	}
	banned := []string{"TMUX_PANE=", "CLAUDECODE=", agent.MarkerEnv + "=", agent.OpenBotMarkerEnv + "=", agent.BotMarkerEnv + "="}
	for _, k := range agent.ToolMarkers {
		base = append(base, k+"=1")
		banned = append(banned, k+"=")
	}
	got := neutralWakeEnv(base, "/tmp/custom-sock")
	joined := strings.Join(got, "\n")
	for _, banned := range banned {
		if strings.Contains(joined, banned) {
			t.Errorf("neutralWakeEnv kept %s:\n%s", banned, joined)
		}
	}
	if !strings.Contains(joined, "TMUX=/tmp/custom-sock,0,-1") {
		t.Errorf("neutralWakeEnv missing target socket:\n%s", joined)
	}
	if strings.Contains(joined, "/tmp/tmux-501/default") {
		t.Errorf("neutralWakeEnv kept old TMUX when socket override given:\n%s", joined)
	}
	// Without socket override, existing TMUX is preserved.
	kept := strings.Join(neutralWakeEnv(base, ""), "\n")
	if !strings.Contains(kept, "TMUX=/tmp/tmux-501/default,123,0") {
		t.Errorf("neutralWakeEnv dropped TMUX when socket empty:\n%s", kept)
	}
}

func TestManagerWakeDisabledViaConfigAndEnv(t *testing.T) {
	cfgDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv(managerAutoStartEnv, "")
	if err := os.MkdirAll(filepath.Join(cfgDir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "dev", "projects.toml"), []byte("manager_auto_start = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, _, err := execute(t, "", "manager", "wake", "--json", "--force")
	if err != nil {
		t.Fatalf("dev manager wake --json: %v %q", err, out)
	}
	var res managerwake.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if res.Outcome != managerwake.OutcomeDisabled {
		t.Fatalf("outcome = %q, want %q", res.Outcome, managerwake.OutcomeDisabled)
	}

	// Env opt-out overrides enabled projects.toml.
	if err := os.WriteFile(filepath.Join(cfgDir, "dev", "projects.toml"), []byte("manager_auto_start = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(managerAutoStartEnv, "0")
	out, _, err = execute(t, "", "manager", "wake", "--json", "--force")
	if err != nil {
		t.Fatalf("dev manager wake (env off): %v %q", err, out)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if res.Outcome != managerwake.OutcomeDisabled {
		t.Fatalf("outcome with env=0 = %q, want %q", res.Outcome, managerwake.OutcomeDisabled)
	}
}

// Regression for review-466-r1 finding #1: offline /manager sends persist under their client_msg_id
// (including image attachments and device provenance) before waking, survive a blocked wake, and are
// delivered once with original provenance when the manager starts without a client retry.
func TestPageManagerSendOfflinePersistsAndDeliversAfterBlockedWake(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(managerAutoStartEnv, "")

	sock := filepath.Join(t.TempDir(), "tmux.sock")
	transcript := filepath.Join(t.TempDir(), "mgr.jsonl")
	if err := os.WriteFile(transcript, []byte("{\"type\":\"init\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const rule = "────────────────────────────────────────\n"
	emptyBox := rule + "❯ \n" + rule

	var triggered int
	var gotForce bool
	var gotReason string
	prev := managerWakeTrigger
	managerWakeTrigger = func(_ string, force bool, reason string) {
		triggered++
		gotForce, gotReason = force, reason
	}
	t.Cleanup(func() { managerWakeTrigger = prev })

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case strings.Contains(fmtStr, "#{@agent_session}"):
				return "conv-mgr-after-wake\x1f" + transcript, nil
			case strings.Contains(fmtStr, "#{socket_path}"):
				return sock, nil
			default:
				return "", nil
			}
		case "capture-pane":
			return emptyBox, nil
		case "show-option":
			return "", nil
		}
		return "", nil
	})
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	clk := control.Clock{Now: func() time.Time { return now }}
	offline := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{}, errors.New("not running")
	}
	var delivered []string
	prompt := func(_ *tmux.Client, _ control.Clock, _ string, text string) (bool, error) {
		delivered = append(delivered, text)
		return false, nil
	}
	dev := &openbot.Device{ID: "dev-phone-1", Label: "Phone"}
	img := serve.ManagerImage{Ext: ".png", SHA256: "abc123def456", Data: []byte("fake-png-bytes")}

	// 1. Offline send persists under clientMsgID and queues + triggers wake (no 404).
	res, err := pageManagerSendWith(c, clk, offline, prompt, "msg-wake-1", "check deploy", []serve.ManagerImage{img}, dev)
	if err != nil {
		t.Fatalf("offline pageManagerSendWith: %v", err)
	}
	if res.ClientMsgID != "msg-wake-1" || res.State != inbox.UserSendQueued || res.Via != todo.ViaPage {
		t.Fatalf("offline res = %+v, want queued/page", res)
	}
	if triggered != 1 || !gotForce || gotReason != "page-send" {
		t.Fatalf("wake trigger = (count=%d force=%v reason=%q), want (1, true, page-send)", triggered, gotForce, gotReason)
	}
	if len(delivered) != 0 {
		t.Fatalf("delivered while offline = %v, want none", delivered)
	}

	// Duplicate clientMsgID with different payload is still refused with 409 Conflict.
	var ref serve.Refused
	if _, err := pageManagerSendWith(c, clk, offline, prompt, "msg-wake-1", "different text", nil, dev); !errors.As(err, &ref) || ref.Code != http.StatusConflict {
		t.Fatalf("duplicate conflict err = %v, want 409 Conflict", err)
	}

	// ManagerPending reports the queued offline send as urgent so a non-forced wake sees it.
	sum, err := inbox.ManagerPending(sock, now)
	if err != nil || sum.Total != 1 || sum.Urgent != 1 {
		t.Fatalf("ManagerPending = (%+v, %v), want Total=1 Urgent=1", sum, err)
	}

	// 2. First wake is blocked by a used-up quota: message remains durably queued without any client retry.
	started := false
	w := &managerwake.Waker{
		Dir:       filepath.Join(t.TempDir(), "mgr-wake"),
		ServerKey: "srv-offline-send",
		Enabled:   true,
		Agents:    []string{agent.Claude},
		Now:       func() time.Time { return now },
		IsRunning: func() (bool, error) { return started, nil },
		Pending: func(at time.Time) (managerwake.PendingStatus, error) {
			ps, err := inbox.ManagerPending(sock, at)
			return managerwake.PendingStatus{Total: ps.Total, Urgent: ps.Urgent, Mature: ps.Mature}, err
		},
		ReadQuota: func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
			reset := now.Add(time.Hour)
			return &selector.QuotaSnapshot{
				FetchedAt: now,
				Pools: map[string]selector.PoolQuota{
					"claude": {Known: true, RemainingPct: 0, FiveHour: &selector.Window{RemainingPct: 0, ResetAt: &reset, At: now}},
				},
			}, nil
		},
		Start: func(context.Context, string, string) error {
			started = true
			return nil
		},
	}
	wres, werr := w.Wake(context.Background(), false)
	if werr != nil || wres.Outcome != managerwake.OutcomeQuotaLow || started {
		t.Fatalf("blocked wake = (%+v, %v, started=%v), want quota_low/false", wres, werr, started)
	}

	// 3. Quota recovers 45m later (past PageSendMaxSkew from original submit) -> non-forced wake starts manager.
	now = now.Add(45 * time.Minute)
	w.ReadQuota = func(context.Context, []string, time.Time) (*selector.QuotaSnapshot, error) {
		return &selector.QuotaSnapshot{FetchedAt: now}, nil
	}
	wres, werr = w.Wake(context.Background(), false)
	if werr != nil || wres.Outcome != managerwake.OutcomeStarted || !started {
		t.Fatalf("recovered wake = (%+v, %v, started=%v), want started/true", wres, werr, started)
	}

	// 4. Manager comes online and delivers queued offline send ONCE with original provenance, without client retry.
	online := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{Session: sidebar.Manager, Pane: "%1", Label: "Claude", State: agent.Idle}, nil
	}
	drainer := &managerDrainer{c: c, clk: clk, resolveFn: online, promptFn: prompt, pickupGrace: time.Second}
	if ok, err := drainer.DrainOnce(context.Background(), nil); err != nil || !ok {
		t.Fatalf("DrainOnce = (%v, %v), want (true, nil)", ok, err)
	}
	if len(delivered) != 1 || !strings.HasPrefix(delivered[0], "check deploy\n\n") {
		t.Fatalf("delivered = %q, want original text + saved image path", delivered)
	}
	// Second pass delivers nothing (exactly-once).
	drainer.barrier = nil
	if ok, err := drainer.DrainOnce(context.Background(), nil); err != nil || ok || len(delivered) != 1 {
		t.Fatalf("second drain = (%v, %v, len=%d), want (false, nil, 1)", ok, err, len(delivered))
	}
	if sum, err := inbox.ManagerPending(sock, now); err != nil || sum.Total != 0 {
		t.Fatalf("ManagerPending after drain = (%+v, %v), want Total=0", sum, err)
	}
	// Original picture provenance is preserved (ClaimPageUserSend enforces the web-picture approval card).
	if _, _, cerr := inbox.ClaimPageUserSend(sock, inbox.PageMatchInput{
		ConversationID: "conv-mgr-after-wake",
		RawText:        delivered[0],
		CleanedText:    delivered[0],
		BaseUUID:       "u-1",
		MsgAt:          now.Add(2 * time.Second),
		HasImage:       true,
		Offset:         16,
	}); cerr == nil || !strings.Contains(cerr.Error(), "a web image/picture was sent from /manager") {
		t.Fatalf("ClaimPageUserSend after offline picture delivery = %v, want web picture refusal", cerr)
	}

	// Text-only offline send also preserves device provenance (ClientMsgID, DeviceID, ManagerScope) after blocked wake.
	sockText := filepath.Join(t.TempDir(), "tmux-text.sock")
	cText := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case strings.Contains(fmtStr, "#{@agent_session}"):
				return "conv-mgr-text\x1f" + transcript, nil
			case strings.Contains(fmtStr, "#{socket_path}"):
				return sockText, nil
			default:
				return "", nil
			}
		case "capture-pane":
			return emptyBox, nil
		case "show-option":
			return "", nil
		}
		return "", nil
	})
	if resT, err := pageManagerSendWith(cText, clk, offline, prompt, "msg-wake-text", "run tests now", nil, dev); err != nil || resT.State != inbox.UserSendQueued {
		t.Fatalf("offline text send = (%+v, %v), want queued", resT, err)
	}
	drainerText := &managerDrainer{c: cText, clk: clk, resolveFn: online, promptFn: prompt, pickupGrace: time.Second}
	if ok, err := drainerText.DrainOnce(context.Background(), nil); err != nil || !ok {
		t.Fatalf("DrainOnce(text) = (%v, %v), want (true, nil)", ok, err)
	}
	rec, _, cerr := inbox.ClaimPageUserSend(sockText, inbox.PageMatchInput{
		ConversationID: "conv-mgr-text",
		RawText:        "run tests now",
		CleanedText:    "run tests now",
		BaseUUID:       "u-2",
		MsgAt:          now.Add(2 * time.Second),
		Offset:         16,
	})
	if cerr != nil || rec == nil {
		t.Fatalf("ClaimPageUserSend(text) = (%+v, %v), want claimed record", rec, cerr)
	}
	if rec.ClientMsgID != "msg-wake-text" || rec.DeviceID != "dev-phone-1" || !rec.ManagerScope {
		t.Fatalf("claimed text provenance = %+v, want msg-wake-text / dev-phone-1 / ManagerScope", rec)
	}
}

// Regression for review-466-r1 finding #2: cleanupFailedAutoManager issues an atomic guarded
// tmux kill checking identity, attachment history, and auto-started mark.
func TestCleanupFailedAutoManagerGuard(t *testing.T) {
	var gotArgs []string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "if-shell":
			gotArgs = append([]string(nil), args...)
		case "display-message":
			return "$7\x1f1700000000\x1fmanager\x1f\x1f\x1f\x1f\n", nil
		}
		return "", nil
	})
	if err := cleanupFailedAutoManager(c, herd.SessionIdentity{ID: "$7", Created: "1700000000"}, true); err != nil {
		t.Fatalf("cleanupFailedAutoManager: %v", err)
	}
	if len(gotArgs) < 6 || gotArgs[0] != "if-shell" || gotArgs[1] != "-t" || gotArgs[2] != "$7" || gotArgs[3] != "-F" {
		t.Fatalf("unexpected tmux args: %q", gotArgs)
	}
	cond := gotArgs[4]
	for _, want := range []string{
		"#{==:#{session_id}-#{session_created},$7-1700000000}",
		"#{==:#{session_attached},0}",
		"#{==:#{session_last_attached},0}",
		"#{==:#{" + control.OptAutoStartedManager + "},$7-1700000000}",
	} {
		if !strings.Contains(cond, want) {
			t.Errorf("guard condition %q missing %q", cond, want)
		}
	}
	if gotArgs[5] != "kill-session -t $7" {
		t.Errorf("kill cmd = %q, want kill-session -t $7", gotArgs[5])
	}
}

// Regression for Stage 2 (#1216): selectAgyModelForPool picks only from agy-gemini and refuses agy-claude.
func TestSelectAgyModelForPool(t *testing.T) {
	models := []string{"claude-opus-5-5-medium", "gemini-4-neon-medium", "gemini-4-neon-high"}
	if got, err := selectAgyModelForPool(models, "agy-gemini"); err != nil || got != "gemini-4-neon-medium" {
		t.Fatalf("agy-gemini pick = (%q, %v), want gemini-4-neon-medium", got, err)
	}
	if got, err := selectAgyModelForPool([]string{"gemini-4-hydrogen-high", "gemini-helium-low", "gemini-helium-high"}, "agy-gemini"); err != nil || got != "gemini-helium-high" {
		t.Fatalf("agy-gemini pick without neon = (%q, %v), want gemini-helium-high", got, err)
	}
	if got, err := selectAgyModelForPool([]string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-high"}, "agy-gemini"); err != nil || got != "gemini-4-hydrogen-high" {
		t.Fatalf("agy-gemini pick of an agy without helium = (%q, %v), want gemini-4-hydrogen-high", got, err)
	}
	if _, err := selectAgyModelForPool(models, "agy-claude"); err == nil {
		t.Fatal("expected error for disallowed agy-claude pool")
	}
	if _, err := selectAgyModelForPool([]string{"claude-opus-5-5-medium"}, "agy-gemini"); err == nil {
		t.Fatal("expected error when no model belongs to agy-gemini")
	}
}

// Regression for review-466-r1 finding #5: auto-close coordinates with web-send admission via
// WithActivityLock so a send admitted before close blocks the close, and a send losing the race
// durably queues for the successor manager.
func TestAutoCloseRaceWithWebSend(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(managerAutoStartEnv, "")

	sock := filepath.Join(t.TempDir(), "tmux-race.sock")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clk := control.Clock{Now: func() time.Time { return now }}
	const rule = "────────────────────────────────────────\n"
	emptyBox := rule + "❯ \n" + rule

	// Subcase A: web send acquires WithActivityLock first -> records user send -> CloseAutoManager's
	// final check sees RecentUserSend and refuses to close.
	const statusRow = "claude\x1fidle\x1fclaude\x1f0\x1f\x1f1700000000\x1fconv-race\x1f\x1f\n"
	var closed bool
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case strings.Contains(fmtStr, "@dev_auto_started_manager"):
				return "$1-100\x1f$1\x1f100\x1f0\x1f0\x1f" + sock + "\x1f\n", nil
			case strings.Contains(fmtStr, "@agent_state"):
				return statusRow, nil
			case strings.Contains(fmtStr, "@agent_session"):
				return "conv-race\x1f", nil
			case strings.Contains(fmtStr, "socket_path"):
				return sock, nil
			default:
				return "", nil
			}
		case "capture-pane":
			return emptyBox, nil
		case "show-option":
			return "", nil
		case "kill-session", "if-shell":
			closed = true
			return "", nil
		}
		return "", nil
	})

	a := control.Agent{Session: sidebar.Manager, Pane: "%1", Label: "Claude", State: agent.Idle}
	dev := &openbot.Device{ID: "dev-race", Label: "Phone"}
	online := func(*tmux.Client, string) (control.Agent, error) { return a, nil }
	prompt := func(*tmux.Client, control.Clock, string, string) (bool, error) { return false, nil }

	var sendWg sync.WaitGroup
	checkCalls := 0
	free := func() error {
		checkCalls++
		if checkCalls == 1 {
			// Simulate a web send arriving right between CloseAutoManager's first check and its locked final check.
			sendWg.Add(1)
			go func() {
				defer sendWg.Done()
				_, _ = pageManagerSendWith(c, clk, online, prompt, "msg-race-1", "keep manager open", nil, dev)
			}()
			sendWg.Wait()
		}
		recent, err := inbox.RecentUserSend(sock, now, 30*time.Minute)
		if err != nil {
			return err
		}
		if recent {
			return errors.New("active /manager conversation")
		}
		return nil
	}

	err := control.CloseAutoManager(c, a, "1700000000", free)
	if err == nil || !strings.Contains(err.Error(), "active /manager conversation") {
		t.Fatalf("CloseAutoManager = %v, want active /manager conversation refusal", err)
	}
	if closed {
		t.Fatal("CloseAutoManager killed manager despite admitted web send")
	}

	// Subcase B: CloseAutoManager holds WithActivityLock and closes the manager first; a racing web
	// send waiting on WithActivityLock then sees the manager offline, durably queues for the successor,
	// and triggers a wake.
	sockB := filepath.Join(t.TempDir(), "tmux-race-b.sock")
	var mgrAlive sync.Mutex
	alive := true
	inCloseLock := make(chan struct{})
	releaseClose := make(chan struct{})
	var woke bool
	prevWake := managerWakeTrigger
	managerWakeTrigger = func(_ string, force bool, reason string) {
		if force && reason == "page-send" {
			woke = true
		}
	}
	t.Cleanup(func() { managerWakeTrigger = prevWake })

	cB := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			return sockB, nil
		}
		return "", nil
	})
	resolveB := func(*tmux.Client, string) (control.Agent, error) {
		mgrAlive.Lock()
		defer mgrAlive.Unlock()
		if !alive {
			return control.Agent{}, errors.New("not running")
		}
		return a, nil
	}

	var closeWg sync.WaitGroup
	closeWg.Add(1)
	go func() {
		defer closeWg.Done()
		_ = managerwake.WithActivityLock(sockB, func() error {
			close(inCloseLock)
			<-releaseClose
			mgrAlive.Lock()
			alive = false
			mgrAlive.Unlock()
			return nil
		})
	}()

	<-inCloseLock
	sendDone := make(chan struct{})
	var sendRes serve.ManagerSendResult
	var sendErr error
	go func() {
		defer close(sendDone)
		sendRes, sendErr = pageManagerSendWith(cB, clk, resolveB, prompt, "msg-race-lose", "after close", nil, dev)
	}()
	time.Sleep(25 * time.Millisecond)
	close(releaseClose)
	closeWg.Wait()
	<-sendDone

	if sendErr != nil || sendRes.State != inbox.UserSendQueued || !woke {
		t.Fatalf("racing web send after close = (%+v, %v, woke=%v), want queued + wake", sendRes, sendErr, woke)
	}
	if sum, err := inbox.ManagerPending(sockB, now); err != nil || sum.Total != 1 {
		t.Fatalf("ManagerPending after lost race = (%+v, %v), want Total=1", sum, err)
	}

	// Subcase C: a newly persisted ask on the manager's todo list between CloseAutoManager's first
	// check and its locked final check blocks auto-close.
	sockC := filepath.Join(t.TempDir(), "tmux-race-c.sock")
	var closedC bool
	cC := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case strings.Contains(fmtStr, "@dev_auto_started_manager"):
				return "$2-200\x1f$2\x1f200\x1f0\x1f0\x1f" + sockC + "\x1f\n", nil
			case strings.Contains(fmtStr, "@agent_state"):
				return statusRow, nil
			case strings.Contains(fmtStr, "#{@dev_herd}"):
				return sockC + "\x1fmanager\x1f1\x1f$2\x1f200\x1f\n", nil
			case strings.Contains(fmtStr, "socket_path"):
				return sockC, nil
			default:
				return "", nil
			}
		case "capture-pane":
			return emptyBox, nil
		case "show-option":
			return "", nil
		case "kill-session", "if-shell":
			closedC = true
			return "", nil
		}
		return "", nil
	})
	storeC, err := todo.ForPane(cC, "%1")
	if err != nil {
		t.Fatalf("todo.ForPane: %v", err)
	}
	checkCallsC := 0
	freeC := func() error {
		checkCallsC++
		if checkCallsC == 1 {
			if _, aerr := storeC.Add(todo.Item{
				Text:    "Deploy now?",
				Options: []string{"Yes", "No"},
			}, now); aerr != nil {
				return aerr
			}
		}
		list, rerr := storeC.Read(now)
		if rerr != nil {
			return rerr
		}
		for _, it := range list.Items {
			if !it.Done && len(it.Options) > 0 {
				return errors.New("an open ask is on its list")
			}
		}
		return nil
	}
	err = control.CloseAutoManager(cC, a, "1700000000", freeC)
	if err == nil || !strings.Contains(err.Error(), "an open ask is on its list") {
		t.Fatalf("CloseAutoManager with racing ask = %v, want open ask refusal", err)
	}
	if closedC {
		t.Fatal("CloseAutoManager killed manager despite newly persisted ask")
	}
}

// A failed auto-start's kill returns notes its start already took from pending, so the next wake still sees them;
// a session the user kept gets them back.
func TestCleanupFailedAutoManagerReturnsNotes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		survives  bool
		holder    string
		wantTotal int
	}{{"killed", false, "$7", 1}, {"kept", true, "$7", 0}, {"replaced", false, "$9", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			sock := filepath.Join(t.TempDir(), "tmux.sock")
			box, err := inbox.Open(sock, "$7-1700000000")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if _, err := box.Add(inbox.Note{Worker: "boss-a", Kind: inbox.Asks, Text: "pick one", Key: "k1"}, now); err != nil {
				t.Fatal(err)
			}
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "display-message":
					if args[len(args)-1] == "#{session_id}" {
						return tc.holder + "\n", nil
					}
					return "$7\x1f1700000000\x1fmanager\x1fmanager\x1f\x1f" + sock + "\x1f\n", nil
				case "has-session":
					if tc.survives {
						return "", nil
					}
					return "", errors.New("can't find session")
				}
				return "", nil
			})
			if err := cleanupFailedAutoManager(c, herd.SessionIdentity{ID: "$7", Created: "1700000000"}, true); err != nil {
				t.Fatalf("cleanupFailedAutoManager: %v", err)
			}
			sum, err := inbox.ManagerPending(sock, now)
			if err != nil || sum.Total != tc.wantTotal {
				t.Fatalf("ManagerPending = (%+v, %v), want Total=%d", sum, err, tc.wantTotal)
			}
			if queued, err := box.Pending(); err != nil || queued != (tc.wantTotal == 0) {
				t.Fatalf("box pending = (%v, %v), want %v", queued, err, tc.wantTotal == 0)
			}
		})
	}
}

// The drainer delivers under the activity lock, so an auto-close holding it can't kill the manager mid-paste.
func TestDrainOnceWaitsForActivityLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	prev := managerWakeTrigger
	managerWakeTrigger = func(string, bool, string) {}
	t.Cleanup(func() { managerWakeTrigger = prev })

	sock := filepath.Join(t.TempDir(), "tmux.sock")
	const rule = "────────────────────────────────────────\n"
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			if strings.Contains(args[len(args)-1], "#{socket_path}") {
				return sock, nil
			}
		case "capture-pane":
			return rule + "❯ \n" + rule, nil
		}
		return "", nil
	})
	clk := control.Clock{Now: time.Now}
	offline := func(*tmux.Client, string) (control.Agent, error) { return control.Agent{}, errors.New("not running") }
	var mu sync.Mutex
	var delivered []string
	prompt := func(_ *tmux.Client, _ control.Clock, _ string, text string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		delivered = append(delivered, text)
		return false, nil
	}
	if res, err := pageManagerSendWith(c, clk, offline, prompt, "msg-lock-1", "hello", nil, nil); err != nil || res.State != inbox.UserSendQueued {
		t.Fatalf("offline send = (%+v, %v), want queued", res, err)
	}
	online := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{Session: sidebar.Manager, Pane: "%1", Label: "Claude", State: agent.Idle}, nil
	}
	drainer := &managerDrainer{c: c, clk: clk, resolveFn: online, promptFn: prompt, pickupGrace: time.Second}

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_ = managerwake.WithActivityLock(sock, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	go func() {
		_, err := drainer.DrainOnce(context.Background(), nil)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	early := len(delivered)
	mu.Unlock()
	if early != 0 {
		t.Fatalf("delivered %d while the activity lock was held, want 0", early)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if len(delivered) != 1 || delivered[0] != "hello" {
		t.Fatalf("delivered = %q, want [hello]", delivered)
	}
}
