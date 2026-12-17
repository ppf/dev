package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestFinding2_SwitchOffUnderLockAndSzefOnly(t *testing.T) {
	t.Run("only Szef passes even when bot_todo_start_agents lists another bot", func(t *testing.T) {
		h := newBotStartHarness(t, `bot_todo_start_enabled = true

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
bot_todo_start_agents = ["Szef", "Planista"]
`)
		id := h.addCard(todo.Item{Text: "Szef only card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)

		// Planista must be refused on both show and start despite being listed in bot_todo_start_agents.
		outShow, _, err := execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Planista")
		decodeBotErrCode(t, outShow, err, 3, botErrForbiddenBot)

		outStart, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Planista", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f2-planista")
		decodeBotErrCode(t, outStart, err, 3, botErrForbiddenBot)

		// Szef succeeds.
		outOK, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f2-szef")
		if err != nil {
			t.Fatalf("Szef start failed: %v\n%s", err, outOK)
		}
	})

	t.Run("kill switch turned off while waiting on list lock refuses commit", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Switch race card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)

		listLockPath := filepath.Join(h.stateDir, "dev", "todo", filepath.Base(h.storePath())+".lock")
		lf, err := os.OpenFile(listLockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
			_ = lf.Close()
			t.Fatal(err)
		}

		bs, err := todo.OpenBotStarts()
		if err != nil {
			_ = lf.Close()
			t.Fatal(err)
		}

		type result struct {
			out string
			err error
		}
		done := make(chan result, 1)
		c := todoTmux()
		go func() {
			cmd := newBotTodoStartCmd()
			var buf strings.Builder
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			err := runBotTodoStart(cmd, c, "dev", id, "Szef", sh.ContentHash, "race", "req-f2-lock")
			done <- result{buf.String(), err}
		}()

		// Wait until BeforeStart has persisted pending_commit and the goroutine is blocked on the list lock.
		sawPending := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if raw, rerr := os.ReadFile(bs.StatePath()); rerr == nil && strings.Contains(string(raw), "req-f2-lock") {
				sawPending = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !sawPending {
			_ = lf.Close()
			t.Fatal("timed out waiting for req-f2-lock pending_commit before switch-off")
		}

		// Turn switch off in projects.toml while the start is waiting on the list lock.
		cfgFile := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev", "projects.toml")
		disabledCfg := strings.Replace(botStartEnabledConfig, "bot_todo_start_enabled = true", "bot_todo_start_enabled = false", 1)
		if err := os.WriteFile(cfgFile, []byte(disabledCfg), 0o600); err != nil {
			_ = lf.Close()
			t.Fatal(err)
		}

		// Release list lock.
		_ = lf.Close()

		res := <-done
		decodeBotErrCode(t, res.out, res.err, 3, botErrDisabled)

		// Card must remain unstarted, pending intent cancelled, history empty, zero notices, zero daily quota used.
		l, err := h.store().Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		if len(l.Items) != 1 || l.Items[0].Started != nil {
			t.Fatalf("card was started despite switch-off under lock: %+v", l.Items)
		}
		if len(h.notices) != 0 {
			t.Errorf("notices = %d, want 0", len(h.notices))
		}
		if entries, err := todo.ReadBotStarts(); err != nil || len(entries) != 0 {
			t.Errorf("history = %+v, %v; want empty", entries, err)
		}
		if used, err := todo.CountBotStartsDay(h.now); err != nil || used != 0 {
			t.Errorf("CountBotStartsDay after cancelled switch-off = (%d, %v), want (0, nil)", used, err)
		}
		if raw, err := os.ReadFile(bs.StatePath()); err == nil && strings.Contains(string(raw), "req-f2-lock") {
			t.Errorf("cancelled pending_commit req-f2-lock was not removed from bot-starts.json: %s", raw)
		}
	})
}

func (h *botStartHarness) storePath() string {
	h.t.Helper()
	// BotStore path under stateDir/dev/todo/<serverKey>-boss-dev.json
	entries, err := os.ReadDir(filepath.Join(h.stateDir, "dev", "todo"))
	if err != nil {
		h.t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "-boss-dev.json") {
			return filepath.Join(h.stateDir, "dev", "todo", e.Name())
		}
	}
	h.t.Fatal("boss-dev list file not found")
	return ""
}

func TestFinding3_CaseCollisionAndForeignListRefused(t *testing.T) {
	t.Run("case-colliding dev and DEV refused before anything is shown", func(t *testing.T) {
		h := newBotStartHarness(t, `bot_todo_start_enabled = true

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
bot_todo_start_agents = ["Szef"]

[[project]]
name = "DEV"
path = "/tmp/DEV"
bot_todo = true
`)
		id := h.addCard(todo.Item{Text: "Secret card", On: todo.Boss, Details: "d"})
		out, _, err := execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef")
		if err == nil {
			t.Fatalf("expected collision refusal, got stdout=%s", out)
		}
		if strings.Contains(out, "Secret card") {
			t.Fatalf("refused show leaked card title: %s", out)
		}
	})

	t.Run("list owned by boss-DEV refused before show and start", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		// Write explicit foreign boss-DEV metadata inside the boss-dev list path (works on both case-sensitive and case-insensitive FS).
		id := h.addCard(todo.Item{Text: "Foreign DEV card", On: todo.Boss, Details: "d"})
		shFake := h.showCard(id)
		listPath := h.storePath()
		raw, err := os.ReadFile(listPath)
		if err != nil {
			t.Fatal(err)
		}
		foreign := strings.Replace(string(raw), `"boss":"boss-dev"`, `"boss":"boss-DEV"`, 1)
		if !strings.Contains(foreign, `"boss":"boss-DEV"`) {
			t.Fatalf("failed to rewrite boss metadata in test fixture: %s", raw)
		}
		if err := os.WriteFile(listPath, []byte(foreign), 0o600); err != nil {
			t.Fatal(err)
		}

		outShow, _, err := execute(t, "", "bot", "todo", "show", "dev", "1", "--by", "Szef")
		if err == nil || !strings.Contains(err.Error(), `belongs to "boss-DEV"`) {
			t.Fatalf("show against foreign boss-DEV list: err=%v out=%s", err, outShow)
		}
		if strings.Contains(outShow, "Foreign DEV card") {
			t.Fatalf("show leaked foreign card: %s", outShow)
		}

		outStart, _, err := execute(t, "", "bot", "todo", "start", "dev", "1",
			"--by", "Szef", "--hash", shFake.ContentHash, "--quote", "go", "--request-id", "req-f3-foreign")
		if err == nil || !strings.Contains(err.Error(), `belongs to "boss-DEV"`) {
			t.Fatalf("start against foreign boss-DEV list: err=%v out=%s", err, outStart)
		}
		after, err := os.ReadFile(listPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(after), `"boss":"boss-DEV"`) {
			t.Fatalf("foreign boss-DEV list owner was rewritten: %s", after)
		}
	})

	t.Run("closed boss with running manager refuses corrupt checks cache without deleting it", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Closed boss corrupt checks", On: todo.Boss, Link: "https://github.com/ppf/dev/pull/1", Details: "d"})
		sh := h.showCard(id)
		delete(h.sessions, "boss-dev")
		h.sessions["manager"] = &fakeTmuxSession{
			name: "manager", id: "$10", created: "1700000100", paneID: "%10", herd: "1",
			agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
		}
		checkDir := filepath.Join(h.stateDir, "dev", "todo", "checks")
		if err := os.MkdirAll(checkDir, 0o700); err != nil {
			t.Fatal(err)
		}
		checkPath := filepath.Join(checkDir, filepath.Base(h.storePath()))
		if err := os.WriteFile(checkPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-closed-corrupt-chk")
		if err == nil {
			t.Fatalf("closed boss start succeeded despite corrupt checks cache: %s", out)
		}
		if _, statErr := os.Stat(checkPath); statErr != nil {
			t.Fatalf("closed boss start deleted corrupt checks cache: %v", statErr)
		}
	})
}

func TestFinding4_UnifiedEligibilityWaitsOnReviewAndLateLiveWorker(t *testing.T) {
	t.Run("open ask with For:1 blocks show and start even with original hash", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Parked parent", On: todo.Boss, Details: "d"})
		shBefore := h.showCard(id)
		if !shBefore.Startable {
			t.Fatalf("expected startable before ask: %+v", shBefore)
		}
		// Add an open ask waiting on #1.
		if _, err := h.store().Add(todo.Item{Text: "Start #1?", Options: []string{"Start", "Decline"}, For: id}, h.now); err != nil {
			t.Fatal(err)
		}
		shAfter := h.showCard(id)
		if shAfter.Startable {
			t.Fatalf("show must report startable=false when open ask waits on card: %+v", shAfter)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", shBefore.ContentHash, "--quote", "go", "--request-id", "req-f4-ask")
		decodeBotErrCode(t, out, err, 3, botErrNotStartable)
	})

	t.Run("PR moved to Review blocks show and start even with original hash", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		link := "https://github.com/ppf/dev/pull/444"
		id := h.addCard(todo.Item{Text: "PR card", On: todo.Boss, Link: link, Details: "d"})
		shBefore := h.showCard(id)
		if !shBefore.Startable {
			t.Fatalf("expected startable before PR merge: %+v", shBefore)
		}
		// Write synthetic MERGED check cache for the card.
		l, err := h.store().Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		checkDir := filepath.Join(h.stateDir, "dev", "todo", "checks")
		if err := os.MkdirAll(checkDir, 0o700); err != nil {
			t.Fatal(err)
		}
		checkPath := filepath.Join(checkDir, filepath.Base(h.storePath()))
		key := strconv.Itoa(id) + ":" + strconv.FormatInt(l.Items[0].Added, 10)
		payload := map[string]any{
			key: map[string]any{
				"link":    link,
				"checked": h.now.Unix(),
				"first":   map[string]any{"state": "OPEN", "at": h.now.Unix() - 60},
				"last":    map[string]any{"state": "MERGED", "at": h.now.Unix()},
			},
		}
		raw, _ := json.Marshal(payload)
		if err := os.WriteFile(checkPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		shAfter := h.showCard(id)
		if shAfter.Startable || shAfter.Column != sidebar.ColumnReview {
			t.Fatalf("expected Review/not startable after MERGED check: %+v", shAfter)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", shBefore.ContentHash, "--quote", "go", "--request-id", "req-f4-pr")
		decodeBotErrCode(t, out, err, 3, botErrNotStartable)
	})

	t.Run("StartLate with restored active worker is refused by both show and start", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{
			Text:    "Worker card",
			On:      "dev-worker-1",
			Session: &todo.Session{ID: "dev-worker-1", Name: "dev-worker-1"},
			Details: "d",
		})
		// Worker is gone initially -> startable.
		sh1 := h.showCard(id)
		if !sh1.Startable {
			t.Fatalf("gone worker card should be startable: %+v", sh1)
		}
		if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "first", "--request-id", "req-f4-late-1"); err != nil {
			t.Fatalf("first start failed: %v\n%s", err, out)
		}
		// Restore the worker as working under boss-dev and advance clock 11 minutes.
		h.mu.Lock()
		h.sessions["dev-worker-1"] = &fakeTmuxSession{
			name:       "dev-worker-1",
			id:         "$2",
			created:    "1700000010",
			paneID:     "%2",
			startedBy:  "$1",
			agentState: agent.Working,
			agentCmd:   "claude",
			paneCmd:    "claude",
		}
		h.now = h.now.Add(11 * time.Minute)
		h.mu.Unlock()

		shLate := h.showCard(id)
		if shLate.Startable {
			t.Fatalf("StartLate with active live worker must NOT be startable: %+v", shLate)
		}
		if shLate.WorkPhase != "work_began" {
			t.Errorf("work_phase = %q, want work_began", shLate.WorkPhase)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", shLate.ContentHash, "--quote", "second", "--request-id", "req-f4-late-2")
		decodeBotErrCode(t, out, err, 3, botErrNotStartable)
	})
}

func TestFinding5_CrossServerDailyCapAndUniqueRequestID(t *testing.T) {
	t.Run("two tmux servers share the 5/day cap under one state-wide lock", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		// Seed 4 committed starts on server 1.
		for i := 1; i <= 4; i++ {
			id := h.addCard(todo.Item{Text: "S1 card " + strconv.Itoa(i), On: todo.Boss, Details: "d"})
			sh := h.showCard(id)
			if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
				"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-s1-"+strconv.Itoa(i)); err != nil {
				t.Fatalf("start #%d failed: %v\n%s", i, err, out)
			}
		}
		// Prepare card 5 on server 1 and card 1 on a second tmux socket sharing XDG_STATE_HOME.
		idS1 := h.addCard(todo.Item{Text: "S1 card 5", On: todo.Boss, Details: "d"})
		shS1 := h.showCard(idS1)

		sock2 := filepath.Join(t.TempDir(), "sock-server-2")
		s2, err := todo.BotStore("dev", sock2)
		if err != nil {
			t.Fatal(err)
		}
		idS2, err := s2.Add(todo.Item{Text: "S2 card 1", On: todo.Boss, Details: "d"}, h.now)
		if err != nil {
			t.Fatal(err)
		}
		l2, err := s2.Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		hashS2 := l2.Items[0].ContentHash()

		// Run start on server 1 and server 2 concurrently using separate fake tmux clients.
		h2 := &botStartHarness{
			t:        t,
			socket:   sock2,
			stateDir: h.stateDir,
			serverUp: true,
			now:      h.now,
			sessions: map[string]*fakeTmuxSession{
				"boss-dev": {
					name:       "boss-dev",
					id:         "$21",
					created:    "1700000500",
					paneID:     "%21",
					herd:       "1",
					agentState: agent.Working,
					agentCmd:   "claude",
					paneCmd:    "claude",
				},
			},
		}
		c1 := tmux.NewFake(h.runTmux)
		c2 := tmux.NewFake(h2.runTmux)

		var wg sync.WaitGroup
		errs := make([]error, 2)
		outs := make([]string, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			cmd := newBotTodoStartCmd()
			var buf strings.Builder
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			errs[0] = runBotTodoStart(cmd, c1, "dev", idS1, "Szef", shS1.ContentHash, "go s1", "req-last-s1")
			outs[0] = buf.String()
		}()
		go func() {
			defer wg.Done()
			cmd := newBotTodoStartCmd()
			var buf strings.Builder
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			errs[1] = runBotTodoStart(cmd, c2, "dev", idS2, "Szef", hashS2, "go s2", "req-last-s2")
			outs[1] = buf.String()
		}()
		wg.Wait()

		okCount, limitCount := 0, 0
		for i := range 2 {
			if errs[i] == nil {
				okCount++
			} else if strings.Contains(outs[i], `"code":"daily_limit"`) {
				limitCount++
			} else {
				t.Fatalf("slot %d unexpected error: %v\n%s", i, errs[i], outs[i])
			}
		}
		if okCount != 1 || limitCount != 1 {
			t.Fatalf("cross-server last slot race: ok=%d daily_limit=%d (out0=%s out1=%s)", okCount, limitCount, outs[0], outs[1])
		}
	})

	t.Run("overlapping pending_commit on server 1 blocks server 2 for both 5th slot and same request_id", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		// Seed 4 committed starts on server 1, plus 1 unresolved pending_commit (before history append) on server 1.
		for i := 1; i <= 4; i++ {
			id := h.addCard(todo.Item{Text: "S1 card " + strconv.Itoa(i), On: todo.Boss, Details: "d"})
			sh := h.showCard(id)
			if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
				"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-s1-ov-"+strconv.Itoa(i)); err != nil {
				t.Fatalf("start #%d failed: %v\n%s", i, err, out)
			}
		}
		id5 := h.addCard(todo.Item{Text: "S1 pending card 5", On: todo.Boss, Details: "d"})
		sh5 := h.showCard(id5)
		bs, err := todo.OpenBotStarts()
		if err != nil {
			t.Fatal(err)
		}
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			return st.Put(todo.BotStartRecord{
				RequestID:   "req-in-flight-s1",
				Fingerprint: todo.BotStartFingerprint("Szef", "dev", id5, sh5.ContentHash, "go s1"),
				Socket:      h.socket,
				Project:     "dev",
				Boss:        "boss-dev",
				ID:          id5,
				Title:       "S1 pending card 5",
				ContentHash: sh5.ContentHash,
				By:          "Szef",
				Quote:       "go s1",
				StartedAt:   h.now.Unix(),
				Receiver:    "boss-dev",
				DeliveryID:  "bot-start:req-in-flight-s1",
				Delivery:    todo.BotStartDeliveryPendingCommit,
				Committed:   false,
				NoticeState: todo.BotStartNoticePending,
			})
		}); err != nil {
			t.Fatal(err)
		}

		// Server 2 sharing XDG_STATE_HOME must see BOTH:
		// 1) daily_limit (4 history + 1 unresolved server-1 pending_commit = 5/5), and
		// 2) request_id_conflict for "req-in-flight-s1" even though it is NOT in bot-starts.jsonl yet!
		sock2 := filepath.Join(t.TempDir(), "sock-server-2b")
		s2, err := todo.BotStore("dev", sock2)
		if err != nil {
			t.Fatal(err)
		}
		id2, err := s2.Add(todo.Item{Text: "Server 2 card", On: todo.Boss, Details: "d"}, h.now)
		if err != nil {
			t.Fatal(err)
		}
		l2, err := s2.Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		h2 := &botStartHarness{
			t:        t,
			socket:   sock2,
			stateDir: h.stateDir,
			serverUp: true,
			now:      h.now,
			sessions: map[string]*fakeTmuxSession{
				"boss-dev": {
					name: "boss-dev", id: "$22", created: "1700000501", paneID: "%22", herd: "1",
					agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
				},
			},
		}
		c2 := tmux.NewFake(h2.runTmux)

		cmdConflict := newBotTodoStartCmd()
		var bufConflict strings.Builder
		cmdConflict.SetOut(&bufConflict)
		cmdConflict.SetErr(&bufConflict)
		err = runBotTodoStart(cmdConflict, c2, "dev", id2, "Szef", l2.Items[0].ContentHash(), "go s2", "req-in-flight-s1")
		decodeBotErrCode(t, bufConflict.String(), err, 3, botErrRequestIDConflict)

		cmdCap := newBotTodoStartCmd()
		var bufCap strings.Builder
		cmdCap.SetOut(&bufCap)
		cmdCap.SetErr(&bufCap)
		err = runBotTodoStart(cmdCap, c2, "dev", id2, "Szef", l2.Items[0].ContentHash(), "go s2", "req-s2-new-id")
		decodeBotErrCode(t, bufCap.String(), err, 3, botErrDailyLimit)

		// Server 2's card must NOT have been marked started.
		l2After, err := s2.Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		if l2After.Items[0].Started != nil {
			t.Fatalf("server 2 card was started despite cross-server lock/state: %+v", l2After.Items[0].Started)
		}
	})
}

func TestFinding7_MidnightLockWaitChargesNewDay(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	loc := time.FixedZone("CET", 3600)
	h.now = time.Date(2026, 12, 16, 23, 59, 59, 0, loc)

	id1 := h.addCard(todo.Item{Text: "Midnight card", On: todo.Boss, Details: "d"})
	sh1 := h.showCard(id1)

	// Hold state-wide bot-starts.lock at 23:59:59, launch start, advance clock to 00:00:01, release lock.
	lockPath := filepath.Join(h.stateDir, "dev", "todo", "bot-starts.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		_ = lf.Close()
		t.Fatal(err)
	}

	type res struct {
		out string
		err error
	}
	started := make(chan struct{})
	done := make(chan res, 1)
	c := todoTmux()
	go func() {
		cmd := newBotTodoStartCmd()
		var buf strings.Builder
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		close(started)
		err := runBotTodoStart(cmd, c, "dev", id1, "Szef", sh1.ContentHash, "midnight", "req-midnight-1")
		done <- res{buf.String(), err}
	}()
	<-started
	// Wait until the goroutine is blocked waiting for bot-starts.lock (confirmed because we still hold lf).
	select {
	case r := <-done:
		_ = lf.Close()
		t.Fatalf("start completed while bot-starts.lock was held: err=%v out=%s", r.err, r.out)
	case <-time.After(30 * time.Millisecond):
	}

	// Advance clock across midnight before releasing the lock.
	day2Start := time.Date(2026, 12, 17, 0, 0, 1, 0, loc)
	h.mu.Lock()
	h.now = day2Start
	h.mu.Unlock()
	_ = lf.Close()

	r := <-done
	if r.err != nil {
		t.Fatalf("midnight start failed: %v\n%s", r.err, r.out)
	}
	var resp botTodoStartOutput
	if err := json.Unmarshal([]byte(r.out), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.StartedAt != day2Start.Unix() || resp.DailyUsed != 1 {
		t.Fatalf("midnight start charged to wrong day: started_at=%d want %d, daily_used=%d", resp.StartedAt, day2Start.Unix(), resp.DailyUsed)
	}

	// Also verify list-lock midnight rollover (ErrDayRolledOver retry loop): hold list lock across midnight into Day 3!
	h.mu.Lock()
	h.now = time.Date(2026, 12, 17, 23, 59, 59, 0, loc)
	h.mu.Unlock()
	idRoll := h.addCard(todo.Item{Text: "List-lock midnight rollover", On: todo.Boss, Details: "d"})
	shRoll := h.showCard(idRoll)
	listLockPath := filepath.Join(h.stateDir, "dev", "todo", filepath.Base(h.storePath())+".lock")
	llf, err := os.OpenFile(listLockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(llf.Fd()), syscall.LOCK_EX); err != nil {
		_ = llf.Close()
		t.Fatal(err)
	}
	bs, _ := todo.OpenBotStarts()
	rollDone := make(chan res, 1)
	go func() {
		cmd := newBotTodoStartCmd()
		var buf strings.Builder
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		err := runBotTodoStart(cmd, c, "dev", idRoll, "Szef", shRoll.ContentHash, "rollover", "req-midnight-roll")
		rollDone <- res{buf.String(), err}
	}()
	sawRollPending := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if raw, rerr := os.ReadFile(bs.StatePath()); rerr == nil && strings.Contains(string(raw), "req-midnight-roll") {
			sawRollPending = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawRollPending {
		_ = llf.Close()
		t.Fatal("timed out waiting for req-midnight-roll pending_commit")
	}
	day3Start := time.Date(2026, 12, 18, 0, 0, 2, 0, loc)
	h.mu.Lock()
	h.now = day3Start
	h.mu.Unlock()
	_ = llf.Close()

	rr := <-rollDone
	if rr.err != nil {
		t.Fatalf("list-lock rollover start failed: %v\n%s", rr.err, rr.out)
	}
	var respRoll botTodoStartOutput
	if err := json.Unmarshal([]byte(rr.out), &respRoll); err != nil {
		t.Fatal(err)
	}
	if respRoll.StartedAt != day3Start.Unix() || respRoll.DailyUsed != 1 {
		t.Fatalf("list-lock rollover charged to wrong day: started_at=%d want %d, daily_used=%d", respRoll.StartedAt, day3Start.Unix(), respRoll.DailyUsed)
	}

	// Only 4 more starts may commit on Day 3 (the 5th extra = 6th on Day 3 MUST hit daily_limit).
	for i := 2; i <= 5; i++ {
		id := h.addCard(todo.Item{Text: "Day3 card " + strconv.Itoa(i), On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-midnight-d3-"+strconv.Itoa(i)); err != nil {
			t.Fatalf("Day3 start #%d failed: %v\n%s", i, err, out)
		}
	}
	id6 := h.addCard(todo.Item{Text: "Day3 card 6", On: todo.Boss, Details: "d"})
	sh6 := h.showCard(id6)
	out6, _, err6 := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id6),
		"--by", "Szef", "--hash", sh6.ContentHash, "--quote", "go", "--request-id", "req-midnight-d3-6")
	decodeBotErrCode(t, out6, err6, 3, botErrDailyLimit)
}

func TestFinding8_RecoveryBindingObsolescenceAndAskStartsReplace(t *testing.T) {
	t.Run("crash after card write then SetContext refuses recovery of changed content", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Mutated recovery card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		s := h.store()
		l, _ := s.Read(h.now)
		l.SetStatus(todo.Owner{Name: "boss-dev"})
		it, _, err := s.StartWith(l.Items[0], todo.StartCheck{
			ContentHash: sh.ContentHash,
			Bot:         &todo.BotStartMeta{By: "Szef", Quote: "go", RequestID: "req-f8-mut"},
			AssignGen:   todo.NewCardGen(),
		}, "boss-dev", h.now)
		if err != nil {
			t.Fatal(err)
		}
		bs, _ := todo.OpenBotStarts()
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			return st.Put(todo.BotStartRecord{
				RequestID:   "req-f8-mut",
				Fingerprint: todo.BotStartFingerprint("Szef", "dev", id, sh.ContentHash, "go"),
				Socket:      h.socket,
				Project:     "dev",
				Boss:        "boss-dev",
				ID:          id,
				CardGen:     it.Gen,
				CardAdded:   it.Added,
				Title:       it.Text,
				ContentHash: sh.ContentHash,
				By:          "Szef",
				Quote:       "go",
				StartedAt:   it.Started.At,
				Receiver:    "boss-dev",
				DeliveryID:  "bot-start:req-f8-mut",
				Delivery:    todo.BotStartDeliveryPendingCommit,
				Committed:   false,
				NoticeState: todo.BotStartNoticePending,
			})
		}); err != nil {
			t.Fatal(err)
		}
		// Change context while preserving Started!
		if err := s.SetContext(id, it.Text, []string{"changed scope after crash"}, h.now); err != nil {
			t.Fatal(err)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f8-mut")
		decodeBotErrCode(t, out, err, 3, botErrContentChanged)
		taken, _ := inbox.Taken(h.socket, "boss-dev", "bot-start:req-f8-mut")
		if taken {
			t.Fatal("recovery queued note for modified card")
		}
	})

	t.Run("superseded request A never starts again after B ran and aged", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Obsolete A card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		s := h.store()
		l, _ := s.Read(h.now)
		l.SetStatus(todo.Owner{Name: "boss-dev"})
		itA, _, err := s.StartWith(l.Items[0], todo.StartCheck{
			ContentHash: sh.ContentHash,
			Bot:         &todo.BotStartMeta{By: "Szef", Quote: "order A", RequestID: "req-f8-A"},
			AssignGen:   todo.NewCardGen(),
		}, "boss-dev", h.now)
		if err != nil {
			t.Fatal(err)
		}
		bs, _ := todo.OpenBotStarts()
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			return st.Put(todo.BotStartRecord{
				RequestID:   "req-f8-A",
				Fingerprint: todo.BotStartFingerprint("Szef", "dev", id, sh.ContentHash, "order A"),
				Socket:      h.socket,
				Project:     "dev",
				Boss:        "boss-dev",
				ID:          id,
				CardGen:     itA.Gen,
				CardAdded:   itA.Added,
				Title:       itA.Text,
				ContentHash: sh.ContentHash,
				By:          "Szef",
				Quote:       "order A",
				StartedAt:   itA.Started.At,
				Receiver:    "boss-dev",
				DeliveryID:  "bot-start:req-f8-A",
				Delivery:    todo.BotStartDeliveryPendingCommit,
				Committed:   false,
				NoticeState: todo.BotStartNoticePending,
			})
		}); err != nil {
			t.Fatal(err)
		}
		// Age A by 650s, start B, age B by 650s.
		h.mu.Lock()
		h.now = h.now.Add(650 * time.Second)
		h.mu.Unlock()
		if outB, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "order B", "--request-id", "req-f8-B"); err != nil {
			t.Fatalf("start B failed: %v\n%s", err, outB)
		}
		h.mu.Lock()
		h.now = h.now.Add(650 * time.Second)
		h.mu.Unlock()

		// Replaying old request A must be refused and must NOT queue a note.
		// Request A stays pending until its replay proves it was never delivered (so uncertain
		// starts keep their daily quota slot), at which point recovery marks it superseded and
		// refuses it with not_startable.
		outA, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "order A", "--request-id", "req-f8-A")
		decodeBotErrCode(t, outA, err, 3, botErrNotStartable)
		takenA, _ := inbox.Taken(h.socket, "boss-dev", "bot-start:req-f8-A")
		if takenA {
			t.Fatal("obsolete request A queued a note")
		}
	})

	t.Run("askStarts skips replaced card without sending ordinary note", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		delete(h.sessions, "boss-dev")
		h.sessions["manager"] = &fakeTmuxSession{
			name: "manager", id: "$10", created: "1700000100", paneID: "%10", herd: "1",
			agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
		}
		id := h.addCard(todo.Item{Text: "Original card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f8-handoff"); err != nil {
			t.Fatalf("closed start failed: %v\n%s", err, out)
		}
		// Reopen boss-dev, mutate context of card #1 (preserving Started), and run askStarts.
		h.mu.Lock()
		h.sessions["boss-dev"] = &fakeTmuxSession{
			name: "boss-dev", id: "$11", created: "1700000200", paneID: "%11", herd: "1",
			agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
		}
		h.mu.Unlock()
		if err := h.store().SetContext(id, "Original card", []string{"mutated before handoff"}, h.now); err != nil {
			t.Fatal(err)
		}
		if err := askStarts(todoTmux(), "boss-dev", nil); err != nil {
			t.Fatalf("askStarts: %v", err)
		}
		box, err := inbox.Open(h.socket, "$11-1700000200")
		if err != nil {
			t.Fatal(err)
		}
		bt, err := box.TakeForPaste(h.now, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(bt.Notes) != 0 {
			t.Fatalf("askStarts sent note for mutated card: %+v", bt.Notes)
		}
	})

	t.Run("VerifyBotStartCard rejects card replaced between placed and PlaceIf", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Original before replace", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		s := h.store().WithStrictBoss().WithStrictChecks()
		l, _ := s.Read(h.now)
		l.SetStatus(todo.Owner{Name: "boss-dev"})
		it, _, err := s.StartWith(l.Items[0], todo.StartCheck{
			ContentHash: sh.ContentHash,
			Bot:         &todo.BotStartMeta{By: "Szef", Quote: "go", RequestID: "req-f8-verify"},
			AssignGen:   todo.NewCardGen(),
		}, "boss-dev", h.now)
		if err != nil {
			t.Fatal(err)
		}
		// Replace the card on disk (clearing Started) right before PlaceIf's verify callback runs!
		if err := s.Replace(id, todo.Item{Text: "Replacement card", On: todo.Boss, Details: "d"}, h.now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		ok, err := s.VerifyBotStartCard(it.ID, it.UID, it.Gen, sh.ContentHash, it.Added, "req-f8-verify", h.now.Add(time.Second))
		if err != nil || ok {
			t.Fatalf("VerifyBotStartCard after Replace = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("Crash Cut A on StartLate retry succeeds despite older finalized start on same card", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Late retry Cut A", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		if out1, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "first try", "--request-id", "req-cuta-1"); err != nil {
			t.Fatalf("first start failed: %v\n%s", err, out1)
		}
		// Advance 11 minutes so card is StartLate; simulate Crash Cut A for req-cuta-2 (pending_commit before StartWith).
		h.mu.Lock()
		h.now = h.now.Add(11 * time.Minute)
		h.mu.Unlock()
		l, _ := h.store().Read(h.now)
		card := l.Items[0]
		bs, _ := todo.OpenBotStarts()
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			return st.Put(todo.BotStartRecord{
				RequestID:            "req-cuta-2",
				Fingerprint:          todo.BotStartFingerprint("Szef", "dev", id, sh.ContentHash, "second try"),
				Socket:               h.socket,
				Project:              "dev",
				Boss:                 "boss-dev",
				ID:                   id,
				CardGen:              card.Gen,
				CardAdded:            card.Added,
				PrevStartedAt:        card.Started.At,
				PrevStartedRequestID: card.Started.RequestID,
				Title:                card.Text,
				ContentHash:          sh.ContentHash,
				By:                   "Szef",
				Quote:                "second try",
				StartedAt:            h.now.Unix(),
				Receiver:             "boss-dev",
				DeliveryID:           "bot-start:req-cuta-2",
				Delivery:             todo.BotStartDeliveryPendingCommit,
				Committed:            false,
				NoticeState:          todo.BotStartNoticePending,
			})
		}); err != nil {
			t.Fatal(err)
		}
		out2, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "second try", "--request-id", "req-cuta-2")
		if err != nil {
			t.Fatalf("Crash Cut A retry of StartLate request failed: %v\n%s", err, out2)
		}
	})
}

func TestFinding9_GuaranteedBossDeliveryReopenDisappearingAndManagerClear(t *testing.T) {
	t.Run("crash after Handed before boss enqueue is recovered by askStarts and CLI replay", func(t *testing.T) {
		for _, mode := range []string{"askStarts", "replay"} {
			t.Run(mode, func(t *testing.T) {
				h := newBotStartHarness(t, botStartEnabledConfig)
				delete(h.sessions, "boss-dev")
				h.sessions["manager"] = &fakeTmuxSession{
					name: "manager", id: "$10", created: "1700000100", paneID: "%10", herd: "1",
					agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
				}
				id := h.addCard(todo.Item{Text: "Handoff crash card", On: todo.Boss, Details: "d"})
				sh := h.showCard(id)
				reqID := "req-f9-handoff-" + mode
				if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
					"--by", "Szef", "--hash", sh.ContentHash, "--quote", "open boss", "--request-id", reqID); err != nil {
					t.Fatalf("closed start failed: %v\n%s", err, out)
				}
				// Reopen boss-dev and simulate interruption right after Handed (Started.To = boss-dev, Taken = false).
				h.mu.Lock()
				h.sessions["boss-dev"] = &fakeTmuxSession{
					name: "boss-dev", id: "$11", created: "1700000200", paneID: "%11", herd: "1",
					agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
				}
				h.mu.Unlock()
				l, _ := h.store().Read(h.now)
				if moved, err := h.store().Handed(id, l.Items[0].Started.At, inbox.Manager, "boss-dev", h.now); err != nil || !moved {
					t.Fatalf("simulate Handed: moved=%v err=%v", moved, err)
				}

				if mode == "askStarts" {
					if err := askStarts(todoTmux(), "boss-dev", nil); err != nil {
						t.Fatalf("askStarts recovery: %v", err)
					}
				} else {
					out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
						"--by", "Szef", "--hash", sh.ContentHash, "--quote", "open boss", "--request-id", reqID)
					if err != nil {
						t.Fatalf("replay recovery: %v\n%s", err, out)
					}
				}
				taken, err := inbox.Taken(h.socket, "boss-dev", "bot-start:"+reqID)
				if err != nil || !taken {
					t.Fatalf("%s did not deliver to boss-dev: taken=%v err=%v", mode, taken, err)
				}
				box, _ := inbox.Open(h.socket, "$11-1700000200")
				bt, _ := box.TakeForPaste(h.now, false)
				if len(bt.Notes) != 1 || !strings.Contains(bt.String(), `via bot "Szef"`) {
					t.Fatalf("%s boss inbox notes = %d (%s), want 1 bot start note", mode, len(bt.Notes), bt.String())
				}
			})
		}
	})

	t.Run("boss closes and reopens with new session ID before PlaceIf delivers to new session", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Bounce boss card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)

		// Intercept tmux calls: once StartWith finishes and PlaceIf calls sameSession (display-message on =boss-dev:),
		// swap boss-dev to a brand new session ID ($99) on the first sameSession probe!
		var swapped sync.Once
		origRun := h.runTmux
		withFakeTodoTmux(t, func(args []string) (string, error) {
			if len(args) >= 4 && args[0] == "display-message" && strings.Contains(strings.Join(args, " "), "#{session_id}") {
				// First display-message is Recipient lookup (gets $1). Swap to $99 after we see $1's pane or second call.
				h.mu.Lock()
				curID := h.sessions["boss-dev"].id
				h.mu.Unlock()
				if curID == "$1" && strings.Contains(strings.Join(args, " "), "=boss-dev:") {
					// Check if card is already started on disk (meaning we are in PlaceIf's b.gone check!).
					if l, err := h.store().Read(h.now); err == nil && len(l.Items) > 0 && l.Items[0].Started != nil {
						swapped.Do(func() {
							h.mu.Lock()
							h.sessions["boss-dev"] = &fakeTmuxSession{
								name: "boss-dev", id: "$99", created: "1700009999", paneID: "%99", herd: "1",
								agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
							}
							h.mu.Unlock()
						})
					}
				}
			}
			return origRun(args)
		})

		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "bounce", "--request-id", "req-f9-bounce")
		if err != nil {
			t.Fatalf("start across boss reopen failed: %v\n%s", err, out)
		}
		// New session $99 MUST hold the note; dead session $1 MUST NOT!
		newBox, _ := inbox.Open(h.socket, "$99-1700009999")
		newBt, _ := newBox.TakeForPaste(h.now, false)
		if len(newBt.Notes) != 1 {
			t.Fatalf("new boss session $99 notes = %d, want 1", len(newBt.Notes))
		}
		oldBox, _ := inbox.Open(h.socket, "$1-1700000000")
		oldBt, _ := oldBox.TakeForPaste(h.now, false)
		if len(oldBt.Notes) != 0 {
			t.Fatalf("dead boss session $1 got %d notes, want 0", len(oldBt.Notes))
		}
	})

	t.Run("manager clear blocks closed-boss start until StepProof", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		delete(h.sessions, "boss-dev")
		h.sessions["manager"] = &fakeTmuxSession{
			name: "manager", id: "$10", created: "1700000100", paneID: "%10", herd: "1",
			agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
		}
		id := h.addCard(todo.Item{Text: "Clear guard card", On: todo.Boss, Details: "d"})
		shBefore := h.showCard(id)

		lock, err := bossclear.Lock(sidebar.Manager)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		if err := bossclear.Begin(bossclear.Boss{Session: sidebar.Manager}, 0, h.now); err != nil {
			t.Fatal(err)
		}

		shClearing := h.showCard(id)
		if shClearing.ReceiverReady || shClearing.Startable {
			t.Fatalf("show during manager clear should not be startable: %+v", shClearing)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", shBefore.ContentHash, "--quote", "go", "--request-id", "req-f9-clear")
		decodeBotErrCode(t, out, err, 3, botErrNoReceiver)

		// Advance clear to StepProof: proof-stage exception allows closed-boss handoff.
		clearDir, err := bossclear.Dir(sidebar.Manager)
		if err != nil {
			t.Fatal(err)
		}
		statusPath := filepath.Join(clearDir, "status.json")
		rawStatus, err := os.ReadFile(statusPath)
		if err != nil {
			t.Fatal(err)
		}
		var st bossclear.Status
		if err := json.Unmarshal(rawStatus, &st); err != nil {
			t.Fatal(err)
		}
		st.Step = bossclear.StepProof
		outStatus, _ := json.Marshal(st)
		if err := os.WriteFile(statusPath, outStatus, 0o600); err != nil {
			t.Fatal(err)
		}
		outOK, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", shBefore.ContentHash, "--quote", "go", "--request-id", "req-f9-clear-proof")
		if err != nil {
			t.Fatalf("start at StepProof failed: %v\n%s", err, outOK)
		}
	})
}

func TestFinding11_ReplayIdentityAndUnreadableList(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Original #1", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)
	if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f11-1"); err != nil {
		t.Fatalf("start #1: %v\n%s", err, out)
	}

	// Legitimate worker linkage via Replace preserves Gen -> replay reports work_began.
	h.mu.Lock()
	h.sessions["dev-worker-11"] = &fakeTmuxSession{
		name: "dev-worker-11", id: "$15", created: "1700000150", paneID: "%15", startedBy: "$1",
		agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
	}
	h.mu.Unlock()
	if err := h.store().Replace(id, todo.Item{
		Text:    "Original #1",
		On:      "dev-worker-11",
		Session: &todo.Session{ID: "dev-worker-11", Name: "dev-worker-11"},
	}, h.now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	outLinked, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f11-1")
	if err != nil {
		t.Fatalf("replay linked: %v\n%s", err, outLinked)
	}
	var rLinked botTodoStartOutput
	_ = json.Unmarshal([]byte(outLinked), &rLinked)
	if rLinked.WorkPhase != "work_began" {
		t.Fatalf("linked replay work_phase = %q, want work_began", rLinked.WorkPhase)
	}

	// Tick original #1 done, then Set replaces list with a BRAND NEW #1 in Doing!
	if err := h.store().Done([]int{id}, h.now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := h.store().Set([]string{"Brand new replacement #1"}, h.now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store().SetDoing(1, "Brand new replacement #1", true, nil, &todo.Doing{Text: "working on replacement", At: h.now.Add(3 * time.Minute).Unix()}, h.now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	outRep, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f11-1")
	if err != nil {
		t.Fatalf("replay after Set: %v\n%s", err, outRep)
	}
	var rRep botTodoStartOutput
	_ = json.Unmarshal([]byte(outRep), &rRep)
	if rRep.WorkPhase == "work_began" {
		t.Fatalf("Finding 11: replay claimed replacement #1's work_began! resp=%+v", rRep)
	}
	if rRep.WorkPhase != "done" || rRep.Title != "Original #1" {
		t.Fatalf("expected original title + done (from Finished Gen match), got %+v", rRep)
	}

	// Corrupt list file -> replay preserves committed=true and reports work_phase="unknown" (never "passed_on").
	if err := os.WriteFile(h.storePath(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	outUnreadable, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f11-1")
	if err != nil {
		t.Fatalf("replay with unreadable list: %v\n%s", err, outUnreadable)
	}
	var rUnreadable botTodoStartOutput
	_ = json.Unmarshal([]byte(outUnreadable), &rUnreadable)
	if !rUnreadable.Committed || !rUnreadable.Again || rUnreadable.WorkPhase != "unknown" {
		t.Fatalf("unreadable list replay = %+v, want committed=true again=true work_phase=unknown", rUnreadable)
	}
}

func TestFinding12_NoticeRetriedUntilHandedOver(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Retry notice card", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)

	calls := 0
	h.notifyFn = func(_ *tmux.Client, _ notify.BotStartNotice) (bool, error) {
		calls++
		if calls == 1 {
			return false, errors.New("terminal-notifier crashed")
		}
		return true, nil
	}

	// 1. First start commits, notifier fails -> notified=false, NoticeState remains pending on disk.
	out1, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f12-1")
	if err != nil {
		t.Fatalf("first start: %v\n%s", err, out1)
	}
	var r1 botTodoStartOutput
	_ = json.Unmarshal([]byte(out1), &r1)
	if !r1.Committed || r1.Notified {
		t.Fatalf("first start = %+v, want committed=true notified=false", r1)
	}

	// 2. Replay retries notifier, succeeds -> notified=true, NoticeState becomes sent on disk.
	out2, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f12-1")
	if err != nil {
		t.Fatalf("retry start: %v\n%s", err, out2)
	}
	var r2 botTodoStartOutput
	_ = json.Unmarshal([]byte(out2), &r2)
	if !r2.Again || !r2.Committed || !r2.Notified {
		t.Fatalf("retry start = %+v, want again=true committed=true notified=true", r2)
	}
	if calls != 2 {
		t.Fatalf("notifier calls = %d, want 2", calls)
	}

	// 3. Third replay does NOT invoke notifier again.
	out3, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-f12-1")
	if err != nil {
		t.Fatalf("third replay: %v\n%s", err, out3)
	}
	var r3 botTodoStartOutput
	_ = json.Unmarshal([]byte(out3), &r3)
	if r3.Notified || calls != 2 {
		t.Fatalf("third replay called notifier again: notified=%v calls=%d", r3.Notified, calls)
	}

	// 4. Suppressed notice (@dev_notify off -> sent=false, err=nil) is persisted as suppressed and not retried.
	id2 := h.addCard(todo.Item{Text: "Suppressed notice card", On: todo.Boss, Details: "d"})
	sh2 := h.showCard(id2)
	supCalls := 0
	h.notifyFn = func(_ *tmux.Client, _ notify.BotStartNotice) (bool, error) {
		supCalls++
		return false, nil
	}
	if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id2),
		"--by", "Szef", "--hash", sh2.ContentHash, "--quote", "go", "--request-id", "req-f12-sup"); err != nil {
		t.Fatalf("suppressed start: %v\n%s", err, out)
	}
	if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id2),
		"--by", "Szef", "--hash", sh2.ContentHash, "--quote", "go", "--request-id", "req-f12-sup"); err != nil {
		t.Fatalf("suppressed replay: %v\n%s", err, out)
	}
	if supCalls != 1 {
		t.Fatalf("suppressed notice retried: supCalls=%d, want 1", supCalls)
	}
}

func TestParked2_OrdinaryPageStartOfflineParity(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Offline page card", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)
	t.Setenv("DEV_MANAGER_AUTO_START", "1")
	h.mu.Lock()
	h.serverUp = false
	h.sessions = map[string]*fakeTmuxSession{}
	h.mu.Unlock()

	// Ordinary pageStartWith with no tmux server must fail and NOT write Started to disk (pre-PR behavior).
	if err := pageStartWith(todoTmux(), nil, "boss-dev", id, "Offline page card"); err == nil {
		t.Fatal("Parked 2: pageStartWith succeeded with no tmux server running")
	}
	l, err := h.store().Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	if l.Items[0].Started != nil {
		t.Fatalf("Parked 2: pageStartWith wrote Started offline: %+v", l.Items[0].Started)
	}

	// Bot offline start path still works when manager auto-start is on.
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "offline bot", "--request-id", "req-parked2-bot")
	if err != nil {
		t.Fatalf("bot offline start failed: %v\n%s", err, out)
	}
}
