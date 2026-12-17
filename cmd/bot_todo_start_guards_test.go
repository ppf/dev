package cmd

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// TestBotTodoStart_DeliveredPendingKeepsQuotaAndFinalizesOnReplay checks that a delivered
// request interrupted before history append keeps its daily quota slot after a later StartLate
// order on the same card, preventing >5 delivered starts per day, and finalizes with one history
// row and one notification when replayed.
func TestBotTodoStart_DeliveredPendingKeepsQuotaAndFinalizesOnReplay(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id1 := h.addCard(todo.Item{Text: "Primary quota card", On: todo.Boss, Details: "d"})
	sh1 := h.showCard(id1)

	bs, err := todo.OpenBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	reqA := "req-pending-quota-A"
	fpA := todo.BotStartFingerprint("Szef", "dev", id1, sh1.ContentHash, "order A")
	deliveryA := "bot-start:" + reqA

	// Request A reserves pending_commit, marks Card #1 started, and queues the boss note
	// via DeliverOnce, then crashes right before st.AppendHistory.
	if err := bs.WithLock(func(st *todo.BotStartState) error {
		_, serr := startItemWith(todoTmux(), startOpts{
			Boss:        "boss-dev",
			ID:          id1,
			ContentHash: sh1.ContentHash,
			Bot:         &todo.BotStartMeta{By: "Szef", Quote: "order A", RequestID: reqA},
			DeliveryID:  deliveryA,
			Socket:      h.socket,
			Now:         h.now,
			NowFunc:     botTodoStartNow,
			ExpectedDay: h.now.Format("2006-01-02"),
			Warn:        io.Discard,
			BeforeStart: func(sh todo.Shown, receiver string, bossClosed, _ bool, assignGen string) error {
				cardGen := sh.Gen
				if cardGen == "" {
					cardGen = assignGen
				}
				return st.Put(todo.BotStartRecord{
					RequestID:   reqA,
					Fingerprint: fpA,
					Socket:      h.socket,
					Project:     "dev",
					Boss:        "boss-dev",
					ID:          sh.ID,
					UID:         sh.UID,
					CardGen:     cardGen,
					CardAdded:   sh.Added,
					Title:       sh.Text,
					ContentHash: sh1.ContentHash,
					Origin:      sh.Origin,
					By:          "Szef",
					Quote:       "order A",
					StartedAt:   h.now.Unix(),
					Receiver:    receiver,
					BossClosed:  bossClosed,
					DeliveryID:  deliveryA,
					Delivery:    todo.BotStartDeliveryPendingCommit,
					Committed:   false,
					NoticeState: todo.BotStartNoticePending,
				})
			},
		})
		return serr
	}); err != nil {
		t.Fatalf("setup request A failed: %v", err)
	}

	takenA, err := inbox.Taken(h.socket, "boss-dev", deliveryA)
	if err != nil || !takenA {
		t.Fatalf("expected request A delivered, got taken=%v err=%v", takenA, err)
	}

	// After StartLate (>10m), request B starts Card #1. A remains pending_commit and keeps its slot.
	h.mu.Lock()
	h.now = h.now.Add(11 * time.Minute)
	h.mu.Unlock()
	if outB, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id1),
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "order B", "--request-id", "req-pending-quota-B"); err != nil {
		t.Fatalf("request B failed: %v\n%s", err, outB)
	}
	if used, err := todo.CountBotStartsDay(h.now); err != nil || used != 2 {
		t.Fatalf("DayCount after A+B = (%d, %v), want (2, nil)", used, err)
	}

	// Three more cards reach the 5/day limit; a 6th delivered start must be refused with daily_limit.
	for i := 2; i <= 5; i++ {
		cid := h.addCard(todo.Item{Text: "Quota filler " + strconv.Itoa(i), On: todo.Boss, Details: "d"})
		csh := h.showCard(cid)
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(cid),
			"--by", "Szef", "--hash", csh.ContentHash, "--quote", "extra "+strconv.Itoa(i), "--request-id", "req-pending-quota-extra-"+strconv.Itoa(i))
		if i < 5 && err != nil {
			t.Fatalf("start #%d (within 5/day) failed: %v\n%s", i, err, out)
		}
		if i == 5 {
			decodeBotErrCode(t, out, err, 3, botErrDailyLimit)
		}
	}

	// Replaying request A finalizes it with exactly one history row and one notice (no second delivery).
	outReplay, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id1),
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "order A", "--request-id", reqA)
	if err != nil {
		t.Fatalf("replay of request A failed: %v\n%s", err, outReplay)
	}
	var resp botTodoStartOutput
	if err := json.Unmarshal([]byte(outReplay), &resp); err != nil {
		t.Fatalf("decode replay output: %v (%s)", err, outReplay)
	}
	if !resp.Again || !resp.Committed || !resp.Notified {
		t.Fatalf("replay response = %+v, want again=true committed=true notified=true", resp)
	}

	entries, err := todo.ReadBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	histCountA := 0
	for _, e := range entries {
		if e.RequestID == reqA {
			histCountA++
		}
	}
	if histCountA != 1 {
		t.Fatalf("history entries for %q = %d, want 1", reqA, histCountA)
	}
	noticeCountA := 0
	for _, n := range h.notices {
		if n.RequestID == reqA {
			noticeCountA++
		}
	}
	if noticeCountA != 1 {
		t.Fatalf("notices for %q = %d, want 1", reqA, noticeCountA)
	}
	if used, err := todo.CountBotStartsDay(h.now); err != nil || used != 5 {
		t.Fatalf("DayCount after replay = (%d, %v), want (5, nil)", used, err)
	}
}

// TestBotTodoStart_PendingNotePreservedAcrossInboxWriteFailure checks both sides of tracked
// pending writes when the boss inbox fails:
//  1. If the pending write succeeds before Box.update fails, the start is accepted as pending and
//     keeps its request ID so it cannot be reused on another card.
//  2. If Box.locked fails before anything is written to pending, rollback leaves no pending note.
func TestBotTodoStart_PendingNotePreservedAcrossInboxWriteFailure(t *testing.T) {
	t.Run("inbox write failure after pending write keeps request pending", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id1 := h.addCard(todo.Item{Text: "First card pending", On: todo.Boss, Details: "d"})
		id2 := h.addCard(todo.Item{Text: "Second card distinct", On: todo.Boss, Details: "d"})
		sh1 := h.showCard(id1)
		sh2 := h.showCard(id2)

		box, err := inbox.Open(h.socket, "$1-1700000000")
		if err != nil {
			t.Fatal(err)
		}
		boxTmp := filepath.Join(h.stateDir, "dev", "inbox", box.Base()+".tmp")
		if err := os.MkdirAll(boxTmp, 0o700); err != nil {
			t.Fatal(err)
		}

		reqID := "req-pending-box-fail"
		out1, _, err1 := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id1),
			"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "start card 1", "--request-id", reqID)
		if err1 != nil {
			t.Fatalf("card 1 start should accept durable pending note on inbox write failure, got err=%v out=%s", err1, out1)
		}
		var r1 botTodoStartOutput
		if err := json.Unmarshal([]byte(out1), &r1); err != nil {
			t.Fatalf("decode card 1 output: %v (%s)", err, out1)
		}
		if !r1.Committed || r1.Delivery != todo.BotStartDeliveryPending {
			t.Fatalf("card 1 response = %+v, want committed=true delivery=%q", r1, todo.BotStartDeliveryPending)
		}

		// Storage recovers.
		if err := os.Remove(boxTmp); err != nil {
			t.Fatal(err)
		}

		// Reusing reqID for Card #2 must be refused as a request_id_conflict, leaving Card #2 unstarted.
		out2, _, err2 := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id2),
			"--by", "Szef", "--hash", sh2.ContentHash, "--quote", "start card 2", "--request-id", reqID)
		decodeBotErrCode(t, out2, err2, 3, botErrRequestIDConflict)

		l, err := h.store().Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		if l.Items[0].Started == nil || l.Items[1].Started != nil {
			t.Fatalf("unexpected started flags: item1=%+v item2=%+v", l.Items[0].Started, l.Items[1].Started)
		}

		// Draining pending delivers Card #1's note.
		var drained []inbox.Note
		if err := inbox.DrainPending(h.socket, "boss-dev", func(notes []inbox.Note) error {
			drained = append(drained, notes...)
			return nil
		}); err != nil {
			t.Fatalf("DrainPending: %v", err)
		}
		if len(drained) != 1 || !strings.Contains(drained[0].Text, "First card pending") {
			t.Fatalf("drained pending notes = %+v, want 1 note for First card pending", drained)
		}
	})

	t.Run("unreadable inbox before pending write rolls back with no leftover pending note", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Corrupt inbox card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)

		box, err := inbox.Open(h.socket, "$1-1700000000")
		if err != nil {
			t.Fatal(err)
		}
		boxPath := filepath.Join(h.stateDir, "dev", "inbox", box.Base())
		if err := os.MkdirAll(filepath.Dir(boxPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(boxPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}

		reqID := "req-corrupt-box"
		if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "start card", "--request-id", reqID); err == nil {
			t.Fatalf("expected failure on corrupt inbox JSON, got stdout=%s", out)
		}
		inPending, err := inbox.HasPendingDelivery(h.socket, "boss-dev", "bot-start:"+reqID)
		if err != nil || inPending {
			t.Fatalf("corrupt inbox rollback left pending note: inPending=%v err=%v", inPending, err)
		}
	})
}

// TestBotTodoStart_BossStartupSkipsUnfinalizedUntilReplay checks that askStarts refuses to
// deliver an interrupted unfinalized bot start (reporting it as an error), and that replaying
// the request delivers once with history and notification.
func TestBotTodoStart_BossStartupSkipsUnfinalizedUntilReplay(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id1 := h.addCard(todo.Item{Text: "Interrupted card", On: todo.Boss, Details: "d"})
	sh1 := h.showCard(id1)

	reqID := "req-startup-unfinalized"
	deliveryID := "bot-start:" + reqID
	gen := todo.NewCardGen()

	// Persist pending_commit reservation and Started on Card #1, then exit before DeliverOnce.
	s := h.store()
	l, err := s.Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	l.SetStatus(todo.Owner{Name: "boss-dev"})
	it1, _, err := s.StartWith(l.Items[0], todo.StartCheck{
		ContentHash: sh1.ContentHash,
		Bot:         &todo.BotStartMeta{By: "Szef", Quote: "start interrupted", RequestID: reqID},
		AssignGen:   gen,
	}, "boss-dev", h.now)
	if err != nil {
		t.Fatalf("setup StartWith: %v", err)
	}
	bs, err := todo.OpenBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.WithLock(func(st *todo.BotStartState) error {
		return st.Put(todo.BotStartRecord{
			RequestID:   reqID,
			Fingerprint: todo.BotStartFingerprint("Szef", "dev", id1, sh1.ContentHash, "start interrupted"),
			Socket:      h.socket,
			Project:     "dev",
			Boss:        "boss-dev",
			ID:          id1,
			UID:         it1.UID,
			CardGen:     it1.Gen,
			CardAdded:   it1.Added,
			Title:       it1.Text,
			ContentHash: sh1.ContentHash,
			By:          "Szef",
			Quote:       "start interrupted",
			StartedAt:   it1.Started.At,
			Receiver:    "boss-dev",
			DeliveryID:  deliveryID,
			Delivery:    todo.BotStartDeliveryPendingCommit,
			Committed:   false,
			NoticeState: todo.BotStartNoticePending,
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Boss startup must skip the unfinalized request, report an error, and NOT enqueue a note.
	askErr := askStarts(todoTmux(), "boss-dev", io.Discard)
	if askErr == nil || !strings.Contains(askErr.Error(), reqID) {
		t.Fatalf("askStarts error = %v, want non-nil error naming %q", askErr, reqID)
	}
	takenBefore, err := inbox.Taken(h.socket, "boss-dev", deliveryID)
	if err != nil || takenBefore {
		t.Fatalf("askStarts delivered unfinalized request: taken=%v err=%v", takenBefore, err)
	}

	// Replaying the request delivers once, appends history, and sends one notification.
	outReplay, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id1),
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "start interrupted", "--request-id", reqID)
	if err != nil {
		t.Fatalf("replay failed: %v\n%s", err, outReplay)
	}
	takenAfter, err := inbox.Taken(h.socket, "boss-dev", deliveryID)
	if err != nil || !takenAfter {
		t.Fatalf("replay did not deliver to boss-dev: taken=%v err=%v", takenAfter, err)
	}
	box, err := inbox.Open(h.socket, "$1-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	bt, err := box.TakeForPaste(h.now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(bt.Notes) != 1 {
		t.Fatalf("boss-dev inbox notes after replay = %d, want 1", len(bt.Notes))
	}
	entries, err := todo.ReadBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].RequestID != reqID {
		t.Fatalf("history entries = %+v, want 1 entry for %q", entries, reqID)
	}
	if len(h.notices) != 1 || h.notices[0].RequestID != reqID {
		t.Fatalf("notices = %+v, want 1 notice for %q", h.notices, reqID)
	}
}

// TestBotTodoStart_DamagedBotProvenanceRefusesOrdinaryHandoff checks that partial/damaged bot
// metadata on a manager-directed start never falls through to the ordinary user-start path on
// boss startup, and that an unrecorded request ID is also refused.
func TestBotTodoStart_DamagedBotProvenanceRefusesOrdinaryHandoff(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	delete(h.sessions, "boss-dev")
	h.sessions["manager"] = &fakeTmuxSession{
		name: "manager", id: "$10", created: "1700000100", paneID: "%10", herd: "1",
		agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
	}
	id := h.addCard(todo.Item{Text: "Damaged provenance card", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)
	reqID := "req-damaged-via"
	if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "start card", "--request-id", reqID); err != nil {
		t.Fatalf("closed-boss bot start failed: %v\n%s", err, out)
	}

	// Damage only "via":"bot" while keeping request_id, by, content_hash, and quote.
	listPath := h.storePath()
	raw, err := os.ReadFile(listPath)
	if err != nil {
		t.Fatal(err)
	}
	damaged := strings.Replace(string(raw), `"via":"bot"`, `"via":""`, 1)
	if damaged == string(raw) {
		t.Fatalf("setup precondition: missing \"via\":\"bot\" in %s", raw)
	}
	if err := os.WriteFile(listPath, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	h.sessions["boss-dev"] = &fakeTmuxSession{
		name: "boss-dev", id: "$11", created: "1700000200", paneID: "%11", herd: "1",
		agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
	}
	h.mu.Unlock()

	askErr := askStarts(todoTmux(), "boss-dev", io.Discard)
	if askErr == nil {
		t.Fatal("askStarts must report error on damaged bot provenance")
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
		t.Fatalf("damaged bot provenance sent note to boss-dev: %+v", bt.Notes)
	}
}

// TestBotTodoStart_SurvivingWorkerBlocksClosedBossStart checks that a closed boss's card linked
// to a surviving live worker is rejected by both show and start, while a closed boss's own stale
// Doing card remains startable.
func TestBotTodoStart_SurvivingWorkerBlocksClosedBossStart(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	idWorker := h.addCard(todo.Item{
		Text:    "Surviving worker card",
		On:      "dev-worker-live",
		Session: &todo.Session{ID: "$2", Name: "dev-worker-live"},
		Details: "d",
	})
	idBossDoing := h.addCard(todo.Item{
		Text:    "Closed boss stale doing card",
		On:      todo.Boss,
		Details: "d",
	})
	if _, err := h.store().SetDoing(idBossDoing, "Closed boss stale doing card", false, nil, &todo.Doing{Text: "working", At: h.now.Unix()}, h.now); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	delete(h.sessions, "boss-dev")
	h.sessions["dev-worker-live"] = &fakeTmuxSession{
		name:       "dev-worker-live",
		id:         "$2",
		created:    "1700000010",
		paneID:     "%2",
		startedBy:  "$1",
		agentState: agent.Working,
		agentCmd:   "claude",
		paneCmd:    "claude",
	}
	h.sessions["manager"] = &fakeTmuxSession{
		name:       "manager",
		id:         "$10",
		created:    "1700000100",
		paneID:     "%10",
		herd:       "1",
		agentState: agent.Working,
		agentCmd:   "claude",
		paneCmd:    "claude",
	}
	h.mu.Unlock()

	shWorker := h.showCard(idWorker)
	if shWorker.Startable {
		t.Fatalf("closed-boss card with surviving live worker must not be startable: %+v", shWorker)
	}
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(idWorker),
		"--by", "Szef", "--hash", shWorker.ContentHash, "--quote", "start anyway", "--request-id", "req-surviving-worker")
	decodeBotErrCode(t, out, err, 3, botErrNotStartable)

	// Closed boss's own stale Doing card (no linked worker) must remain startable.
	shDoing := h.showCard(idBossDoing)
	if !shDoing.Startable {
		t.Fatalf("closed boss stale Doing card should remain startable: %+v", shDoing)
	}
}

// TestBotTodoStart_ScopeEditClearsUntakenBotStartAndWordingHolds checks that changing a card's
// content hash clears an untaken bot Started marker (while leaving ordinary user starts and
// unchanged edits intact), and verifies that the boss start note states it holds only while the
// card is still marked started and reads the same.
func TestBotTodoStart_ScopeEditClearsUntakenBotStartAndWordingHolds(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	idBot := h.addCard(todo.Item{
		Text:    "Refactor auth",
		On:      todo.Boss,
		Context: []string{"scope: read-only audit"},
		Details: "d",
	})
	idUser := h.addCard(todo.Item{
		Text:    "User started card",
		On:      todo.Boss,
		Context: []string{"original context"},
		Details: "d",
	})
	shBot := h.showCard(idBot)
	if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(idBot),
		"--by", "Szef", "--hash", shBot.ContentHash, "--quote", "read-only audit only", "--request-id", "req-scope-edit"); err != nil {
		t.Fatalf("bot start failed: %v\n%s", err, out)
	}
	// Ordinary user start on idUser.
	l0, err := h.store().Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	l0.SetStatus(todo.Owner{Name: "boss-dev"})
	if _, _, err := h.store().Start(l0.Items[1], "User started card", "boss-dev", h.now); err != nil {
		t.Fatalf("ordinary user start failed: %v", err)
	}

	// Verify bot start note wording states the card must still read so and be marked started.
	box, err := inbox.Open(h.socket, "$1-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	bt, err := box.TakeForPaste(h.now, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bt.String(), "while it still reads so and is marked started on your list") {
		t.Fatalf("bot start note missing started-and-unchanged guard:\n%s", bt.String())
	}

	// No-op SetContext (same content hash) preserves bot Started.
	later := h.now.Add(time.Minute)
	if err := h.store().SetContext(idBot, "Refactor auth", []string{"scope: read-only audit"}, later); err != nil {
		t.Fatal(err)
	}
	lSame, err := h.store().Read(later)
	if err != nil {
		t.Fatal(err)
	}
	if lSame.Items[0].Started == nil {
		t.Fatal("unchanged SetContext unexpectedly cleared bot Started")
	}

	// Scope-changing SetContext clears bot Started, but preserves ordinary user Started.
	if err := h.store().SetContext(idBot, "Refactor auth", []string{"scope: drop production database"}, later); err != nil {
		t.Fatal(err)
	}
	if err := h.store().SetContext(idUser, "User started card", []string{"updated user context"}, later); err != nil {
		t.Fatal(err)
	}
	lAfter, err := h.store().Read(later)
	if err != nil {
		t.Fatal(err)
	}
	if lAfter.Items[0].Started != nil {
		t.Fatalf("scope-changing SetContext left bot Started set: %+v", lAfter.Items[0].Started)
	}
	if lAfter.Items[1].Started == nil {
		t.Fatal("SetContext cleared ordinary user Started")
	}

	// SetSchedule changing priority on an untaken bot-started card also clears Started.
	idSched := h.addCard(todo.Item{Text: "Scheduled card", On: todo.Boss, Details: "d"})
	shSched := h.showCard(idSched)
	if out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(idSched),
		"--by", "Szef", "--hash", shSched.ContentHash, "--quote", "go", "--request-id", "req-sched-edit"); err != nil {
		t.Fatalf("bot start scheduled card failed: %v\n%s", err, out)
	}
	if err := h.store().SetSchedule(idSched, "Scheduled card", "high", 0, 0, later); err != nil {
		t.Fatal(err)
	}
	lSched, err := h.store().Read(later)
	if err != nil {
		t.Fatal(err)
	}
	if lSched.Items[2].Started != nil {
		t.Fatalf("SetSchedule left bot Started set: %+v", lSched.Items[2].Started)
	}
}

// TestBotTodoStart_NullCheckCacheFailsClosed checks that a structurally damaged check cache
// (top-level null or a null map entry) fails closed in strict mode instead of making a Review
// card appear startable.
func TestBotTodoStart_NullCheckCacheFailsClosed(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	link := "https://github.com/ppf/dev/pull/777"
	id := h.addCard(todo.Item{Text: "Merged PR card", On: todo.Boss, Link: link, Details: "d"})
	shBefore := h.showCard(id)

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
	if shMerged := h.showCard(id); shMerged.Startable || shMerged.Column != sidebar.ColumnReview {
		t.Fatalf("expected Review/not-startable after MERGED check: %+v", shMerged)
	}

	for name, content := range map[string]string{
		"top-level null": "null",
		"null entry":     `{"` + key + `": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(checkPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			outShow, _, errShow := execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef")
			if errShow == nil {
				t.Fatalf("show accepted %s check cache: %s", name, outShow)
			}
			outStart, _, errStart := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
				"--by", "Szef", "--hash", shBefore.ContentHash, "--quote", "start merged card", "--request-id", "req-null-chk-"+strings.ReplaceAll(name, " ", "-"))
			if errStart == nil {
				t.Fatalf("start accepted %s check cache: %s", name, outStart)
			}
		})
	}
}

// TestBotTodoStart_PaneOwnerChangeRefusesForeignList checks that if a pane's tmux session
// changes owner between BossPane and todo.ForPane, show and start both refuse instead of reading
// another project's list under the requested project's label.
func TestBotTodoStart_PaneOwnerChangeRefusesForeignList(t *testing.T) {
	h := newBotStartHarness(t, `bot_todo_start_enabled = true

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
bot_todo_start_agents = ["Szef"]

[[project]]
name = "secret"
path = "/tmp/secret"
`)
	h.mu.Lock()
	h.sessions["boss-secret"] = &fakeTmuxSession{
		name: "boss-secret", id: "$20", created: "1700000200", paneID: "%20", herd: "1",
		agentState: agent.Working, agentCmd: "claude", paneCmd: "claude",
	}
	h.mu.Unlock()
	secretStore, err := todo.ForPane(todoTmux(), "%20")
	if err != nil {
		t.Fatalf("setup secret store: %v", err)
	}
	if _, err := secretStore.Add(todo.Item{
		Text:    "Secret payroll migration",
		On:      todo.Boss,
		Context: []string{"confidential salary table"},
		Details: "secret-only details",
	}, h.now); err != nil {
		t.Fatalf("setup secret card: %v", err)
	}
	secretList, err := secretStore.Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	secretHash := secretList.Items[0].ContentHash()
	h.mu.Lock()
	delete(h.sessions, "boss-secret")
	h.mu.Unlock()

	var renamed sync.Once
	origRun := h.runTmux
	withFakeTodoTmux(t, func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		if len(args) >= 4 && args[0] == "display-message" && strings.Contains(joined, "-t %1 ") && strings.Contains(joined, "#{session_name}") {
			renamed.Do(func() {
				h.mu.Lock()
				s := h.sessions["boss-dev"]
				delete(h.sessions, "boss-dev")
				s.name = "boss-secret"
				h.sessions["boss-secret"] = s
				h.mu.Unlock()
			})
		}
		return origRun(args)
	})

	outShow, _, errShow := execute(t, "", "bot", "todo", "show", "dev", "1", "--by", "Szef")
	if errShow == nil || strings.Contains(outShow, "Secret payroll migration") {
		t.Fatalf("show exposed foreign list on pane rename: err=%v out=%s", errShow, outShow)
	}

	// Reset boss-dev on %1 and test the same race in startReceiverWith (bot start path).
	h.mu.Lock()
	s := h.sessions["boss-secret"]
	delete(h.sessions, "boss-secret")
	s.name = "boss-dev"
	h.sessions["boss-dev"] = s
	h.mu.Unlock()
	var renamedStart sync.Once
	withFakeTodoTmux(t, func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		if len(args) >= 4 && args[0] == "display-message" && strings.Contains(joined, "-t %1 ") && strings.Contains(joined, "#{session_name}") {
			renamedStart.Do(func() {
				h.mu.Lock()
				s := h.sessions["boss-dev"]
				delete(h.sessions, "boss-dev")
				s.name = "boss-secret"
				h.sessions["boss-secret"] = s
				h.mu.Unlock()
			})
		}
		return origRun(args)
	})

	outStart, _, errStart := execute(t, "", "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", secretHash, "--quote", "go", "--request-id", "req-pane-owner-race")
	if errStart == nil {
		t.Fatalf("start succeeded against foreign list on pane rename: out=%s", outStart)
	}
}
