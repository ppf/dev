package inbox

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// Manager inbox batches non-urgent notes (WorkDone, ClearIt, CloseIt, WaitsOnYou) over managerCollectWindow (10m),
// separately from regular bosses' collectWindow (1m), while urgent notes (including Triage) are due immediately.
func TestManagerCollectWindow(t *testing.T) {
	defer func(d, m time.Duration) { collectWindow, managerCollectWindow = d, m }(collectWindow, managerCollectWindow)
	collectWindow = time.Minute
	managerCollectWindow = 10 * time.Minute

	now := time.Unix(10_000, 0)
	mgrBox := testBox(t)
	mgrBox.manager = true

	// Non-urgent notes (including non-ask WaitsOnYou) wait 10m (not 1m) on manager box.
	for _, n := range []Note{
		{Worker: "boss-app", Kind: WorkDone, Text: "note work done", Key: "k-wd"},
		{Worker: "boss-app", Kind: ClearIt, Text: "note clear", Key: "k-clear"},
		{Worker: "boss-app", Kind: CloseIt, Text: "note close", Key: "k-close"},
		{Worker: "boss-app", Kind: WaitsOnYou, Text: "#4 Do thing", Key: "k-work", Item: itemWork},
	} {
		b := testBox(t)
		b.manager = true
		if _, err := b.Add(n, now); err != nil {
			t.Fatal(err)
		}
		if due, err := b.Due(now.Add(collectWindow), true); err != nil || due {
			t.Errorf("%s: manager Due at 1m = %v (%v), want false (waits 10m)", n.Kind, due, err)
		}
		if due, err := b.Due(now.Add(managerCollectWindow-time.Second), true); err != nil || due {
			t.Errorf("%s: manager Due at 9m59s = %v (%v), want false", n.Kind, due, err)
		}
		if due, err := b.Due(now.Add(managerCollectWindow), true); err != nil || !due {
			t.Errorf("%s: manager Due at 10m = %v (%v), want true", n.Kind, due, err)
		}
	}

	// On the manager box, non-quiet Message (e.g. a boss's answer to a question) and ask-card WaitsOnYou go at once;
	// quiet Message never wakes the manager.
	for _, tc := range []struct {
		name string
		note Note
		want bool
	}{
		{"non-quiet Message", Note{Worker: "boss-app", Kind: Message, Text: "from boss-app: answer", Key: "m1"}, true},
		{"ask WaitsOnYou (Item=ask)", Note{Worker: "boss-app", Kind: WaitsOnYou, Text: "#5 Ship?", Key: "a1", Item: itemAsk}, true},
		{"ask WaitsOnYou (legacy text)", Note{Worker: "boss-app", Kind: WaitsOnYou, Text: "#6 Ship?" + askOptions + "Yes | No", Key: "a2"}, true},
		{"quiet Message", Note{Worker: "boss-app", Kind: Message, Text: "from boss-app: fyi", Key: "m2", Quiet: true}, false},
	} {
		b := testBox(t)
		b.manager = true
		if _, err := b.Add(tc.note, now); err != nil {
			t.Fatal(err)
		}
		if due, err := b.Due(now, true); err != nil || due != tc.want {
			t.Errorf("%s: manager Due at 0s = %v (%v), want %v", tc.name, due, err, tc.want)
		}
		if !tc.want {
			if due, err := b.Due(now.Add(managerCollectWindow), true); err != nil || due {
				t.Errorf("%s: manager Due at 10m = %v (%v), want false", tc.name, due, err)
			}
		}
	}

	// Regular boss box still uses collectWindow (1m) and does not treat Message/WaitsOnYou(ask) as urgent.
	bossBox := testBox(t)
	if _, err := bossBox.Add(Note{Worker: "w1", Kind: Message, Text: "hi", Key: "bm1"}, now); err != nil {
		t.Fatal(err)
	}
	if due, err := bossBox.Due(now, true); err != nil || due {
		t.Errorf("regular boss Message Due at 0s = %v (%v), want false", due, err)
	}
	if due, err := bossBox.Due(now.Add(collectWindow), true); err != nil || !due {
		t.Errorf("regular boss Due at 1m = %v (%v), want true", due, err)
	}

	// Urgent notes (Decision, Asks, Failed, Stuck, Answered, AskAnswered, Start, User, Channel, Triage) go at once.
	for _, kind := range []string{Decision, Asks, Failed, Stuck, Answered, AskAnswered, Start, User, Channel, Triage} {
		b := testBox(t)
		b.manager = true
		if _, err := b.Add(Note{Worker: "boss-app", Kind: kind, Text: "urgent " + kind, Key: "u-" + kind}, now); err != nil {
			t.Fatal(err)
		}
		if due, err := b.Due(now, true); err != nil || !due {
			t.Errorf("%s: manager urgent Due at 0s = %v (%v), want true", kind, due, err)
		}
	}

	// An urgent note arriving while WorkDone waits takes WorkDone along in the same batch.
	if _, err := mgrBox.Add(WorkDoneNote("boss-app", 7, "Ship feature", "merged PR #99", "wd:1"), now); err != nil {
		t.Fatal(err)
	}
	if due, err := mgrBox.Due(now.Add(2*time.Minute), true); err != nil || due {
		t.Fatalf("WorkDone alone at 2m: due=%v err=%v, want false", due, err)
	}
	if _, err := mgrBox.Add(Note{Worker: "boss-app", Kind: Failed, Text: "CI broken", Key: "f1"}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	bt, err := mgrBox.TakeForPaste(now.Add(2*time.Minute), true)
	if err != nil || len(bt.Notes) != 2 {
		t.Fatalf("TakeForPaste with urgent note = %+v (%v), want 2 notes", bt.Notes, err)
	}
	if !strings.Contains(bt.Notes[0].String(), "boss-app work done: #7 Ship feature — merged PR #99") {
		t.Errorf("first note = %q, want formatted WorkDone", bt.Notes[0].String())
	}
}

// WorkDoneNote formats with and without --result, is kept in pending (sure delivery), and delivers once across restart.
func TestWorkDoneNoteAndDeliverOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	sock := "/tmp/tmux-test/workdone"

	withRes := WorkDoneNote("boss-dev", 12, "Fix bug", "PR #455 merged", "workdone:boss-dev:12:1")
	if got := withRes.String(); got != "boss-dev work done: #12 Fix bug — PR #455 merged" {
		t.Errorf("with result = %q", got)
	}
	noRes := WorkDoneNote("boss-dev", 13, "Clean docs", "", "workdone:boss-dev:13:2")
	if got := noRes.String(); got != "boss-dev work done: #13 Clean docs" {
		t.Errorf("without result = %q", got)
	}

	// Closed manager: queue via DeliverOnce + AddPendingNote, then verify duplicate retry is skipped,
	// and DrainPending delivers it exactly once when manager starts.
	id := "workdone:boss-dev:12:1"
	f, already, err := DeliverOnce(sock, Manager, "", id, func() (Fate, error) {
		aerr := AddPendingNote(sock, Manager, withRes)
		return Fate{Queued: aerr == nil}, aerr
	})
	if err != nil || !f.Queued || already {
		t.Fatalf("first DeliverOnce(closed) = (%+v, already=%v, err=%v)", f, already, err)
	}
	// Duplicate retry must not re-queue.
	calls := 0
	f, already, err = DeliverOnce(sock, Manager, "", id, func() (Fate, error) {
		calls++
		return Fate{Queued: true}, nil
	})
	if err != nil || !already || calls != 0 {
		t.Fatalf("second DeliverOnce(closed) = (%+v, already=%v, err=%v, calls=%d), want already=true calls=0", f, already, err, calls)
	}
	// Manager starts and pulls pending notes into its box.
	box, err := Open(sock, "$1-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	box.manager = true
	mgr := Boss{Name: Manager, Box: box, socket: sock}
	if err := mgr.pull(time.Unix(20_000, 0)); err != nil {
		t.Fatal(err)
	}
	bt, err := mgr.Box.Take()
	if err != nil || len(bt.Notes) != 1 || bt.Notes[0].Kind != WorkDone || !sure(bt.Notes[0]) {
		t.Fatalf("pulled batch = %+v (%v), want 1 sure WorkDone note", bt.Notes, err)
	}
}

// ManagerOver supervises any open non-manager boss without @dev_started_by, unless @dev_boss_inbox=off.
func TestManagerOverAutoSupervision(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	sock := "/tmp/tmux-test/mgr-over"

	makeFake := func(bossStartedBy, bossOff, mgrOff string, mgrAlive bool) *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "display-message" && strings.Contains(joined, "@dev_started_by"):
				// workerView for boss-app
				return tmux.FormatRow(bossStartedBy, "boss-app", "", "", "", "", "1"), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox") && strings.Contains(joined, "=boss-app:"):
				return tmux.FormatRow("$2", "1700000002", "boss-app", "1", bossOff, sock), nil
			case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox") && strings.Contains(joined, "=manager:"):
				if !mgrAlive {
					return "", tmuxError("can't find session: manager")
				}
				return tmux.FormatRow("$1", "1700000001", Manager, "1", mgrOff, sock), nil
			case args[0] == "list-panes":
				if !mgrAlive {
					return "", nil
				}
				vals := map[string]string{
					"#{session_name}":         Manager,
					"#{window_index}":         "1",
					"#{pane_id}":              "%1",
					"#{pane_current_command}": "claude",
					"#{@agent_state}":         "idle",
					"#{@agent_cmd}":           "claude",
					"#{@agent_since}":         "1700000001",
					"#{pane_current_path}":    "/tmp",
					"#{session_id}":           "$1",
					"#{@dev_herd}":            "1",
				}
				fields := strings.Split(args[len(args)-1], "\x1f")
				out := make([]string, len(fields)-1)
				for i := range out {
					out[i] = vals[fields[i]]
				}
				return tmux.FormatRow(out...), nil
			case args[0] == "display-message" && strings.Contains(joined, "#{pane_dead}"):
				return "0", nil
			}
			return "", nil
		})
	}

	// Manually opened boss (no @dev_started_by) with live manager -> supervised!
	c := makeFake("", "", "", true)
	m, ok, err := ManagerOver(c, "boss-app")
	if err != nil || !ok || m.Name != Manager || !m.Box.manager {
		t.Errorf("manual boss with live manager: m=%+v ok=%v err=%v, want manager with box.manager=true", m, ok, err)
	}

	// Manually opened boss with @dev_boss_inbox=off -> opted out!
	c = makeFake("", "off", "", true)
	if _, ok, err := ManagerOver(c, "boss-app"); err != nil || ok {
		t.Errorf("manual boss with inbox=off: ok=%v err=%v, want false", ok, err)
	}

	// Manager-started boss with @dev_boss_inbox=off -> still supervised (opt-out only applies to auto-adopted bosses).
	c = makeFake(Manager, "off", "", true)
	if m, ok, err := ManagerOver(c, "boss-app"); err != nil || !ok || m.Name != Manager {
		t.Errorf("started boss with inbox=off: m=%+v ok=%v err=%v, want manager", m, ok, err)
	}

	// Manager itself -> never over itself!
	c = makeFake("", "", "", true)
	if _, ok, err := ManagerOver(c, Manager); err != nil || ok {
		t.Errorf("ManagerOver(manager): ok=%v err=%v, want false", ok, err)
	}

	// Live manager has its own inbox off -> not supervising!
	c = makeFake("", "", "off", true)
	if _, ok, err := ManagerOver(c, "boss-app"); err != nil || ok {
		t.Errorf("manager inbox=off: ok=%v err=%v, want false", ok, err)
	}

	// No manager running -> false!
	c = makeFake("", "", "", false)
	if _, ok, err := ManagerOver(c, "boss-app"); err != nil || ok {
		t.Errorf("no manager: ok=%v err=%v, want false", ok, err)
	}

	// Unused import guard for control
	_ = control.RealClock
}

type fakeTmuxErr string

func (e fakeTmuxErr) Error() string { return string(e) }
func tmuxError(s string) error      { return fakeTmuxErr(s) }

func TestManagerPendingAndWakeUrgentHook(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	defer func(m time.Duration, cb func(string, Note)) {
		managerCollectWindow = m
		OnManagerPendingWake = cb
	}(managerCollectWindow, OnManagerPendingWake)
	managerCollectWindow = 10 * time.Minute

	sock := "/tmp/tmux-test/pending-wake"
	now := time.Now()

	var woken []string
	OnManagerPendingWake = func(s string, n Note) {
		if s == sock {
			woken = append(woken, n.Kind+":"+n.Item)
		}
	}

	// Non-urgent WorkDone queued -> does NOT trigger immediate wake, counts as immature pending.
	wd := WorkDoneNote("boss-app", 1, "Ship PR", "done", "wd:1")
	wd.At = now.Unix()
	if err := AddPendingNote(sock, Manager, wd); err != nil {
		t.Fatal(err)
	}
	if len(woken) != 0 {
		t.Fatalf("WorkDone woke manager immediately: %v", woken)
	}
	sum, err := ManagerPending(sock, now.Add(2*time.Minute))
	if err != nil || sum.Total != 1 || sum.Urgent != 0 || sum.Mature != 0 {
		t.Fatalf("ManagerPending at +2m = (%+v, %v), want total=1 urgent=0 mature=0", sum, err)
	}
	sum, err = ManagerPending(sock, now.Add(11*time.Minute))
	if err != nil || sum.Total != 1 || sum.Urgent != 0 || sum.Mature != 1 {
		t.Fatalf("ManagerPending at +11m = (%+v, %v), want total=1 urgent=0 mature=1", sum, err)
	}

	// Urgent Triage queued -> fires OnManagerPendingWake and counts as Urgent.
	tr := Note{Kind: Triage, Key: "triage:tb1", DeliveryID: "triage:tb1", Text: "batch tb1", At: now.Unix()}
	if err := AddPendingNote(sock, Manager, tr); err != nil {
		t.Fatal(err)
	}
	// Boss ask (WaitsOnYou with Item == itemAsk) -> also fires OnManagerPendingWake.
	ask := Note{Worker: "boss-app", Kind: WaitsOnYou, Item: itemAsk, Key: "ask:1", Text: "#1 Ship?", At: now.Unix()}
	if err := AddPendingNote(sock, Manager, ask); err != nil {
		t.Fatal(err)
	}
	// Plain WaitsOnYou (itemWork) -> NOT wake-urgent.
	work := Note{Worker: "boss-app", Kind: WaitsOnYou, Item: itemWork, Key: "work:2", Text: "#2 Todo", At: now.Unix()}
	if err := AddPendingNote(sock, Manager, work); err != nil {
		t.Fatal(err)
	}

	if len(woken) != 2 || woken[0] != Triage+":" || woken[1] != WaitsOnYou+":"+itemAsk {
		t.Fatalf("woken = %v, want [triage batch:, waits on you:ask]", woken)
	}
	sum, err = ManagerPending(sock, now.Add(2*time.Minute))
	if err != nil || sum.Total != 4 || sum.Urgent != 2 || sum.Mature != 0 {
		t.Fatalf("ManagerPending after urgent = (%+v, %v), want total=4 urgent=2 mature=0", sum, err)
	}

	// RecentUserSend detects recent /manager web sends and expires after window.
	if recent, err := RecentUserSend(sock, now, 30*time.Minute); err != nil || recent {
		t.Fatalf("RecentUserSend empty = (%v, %v), want false", recent, err)
	}
	if _, _, err := BeginUserSend(sock, "web-1", "conv-1", "hello", "page", now); err != nil {
		t.Fatal(err)
	}
	if recent, err := RecentUserSend(sock, now.Add(10*time.Minute), 30*time.Minute); err != nil || !recent {
		t.Fatalf("RecentUserSend at +10m = (%v, %v), want true", recent, err)
	}
	if recent, err := RecentUserSend(sock, now.Add(31*time.Minute), 30*time.Minute); err != nil || recent {
		t.Fatalf("RecentUserSend at +31m = (%v, %v), want false", recent, err)
	}
}

// An ask answered elsewhere leaves the closed manager's pending queue; other asks stay.
func TestWithdrawClosedManagerAsk(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := filepath.Join(t.TempDir(), "tmux.sock")
	for _, n := range []Note{
		{Worker: "boss-a", Kind: WaitsOnYou, Item: itemAsk, Text: "#3 ask: ship? (yes / no)", Key: "k3"},
		{Worker: "boss-a", Kind: WaitsOnYou, Item: itemAsk, Text: "#31 ask: other? (yes / no)", Key: "k31"},
		{Worker: "boss-b", Kind: WaitsOnYou, Item: itemAsk, Text: "#3 ask: theirs? (yes / no)", Key: "kb3"},
	} {
		if err := AddPendingNote(sock, Manager, n); err != nil {
			t.Fatal(err)
		}
	}
	c := tmux.NewFake(func(args []string) (string, error) { return sock + "\n", nil })
	if err := withdrawClosedManagerAsk(c, "boss-a", 3); err != nil {
		t.Fatalf("withdrawClosedManagerAsk: %v", err)
	}
	sum, err := ManagerPending(sock, time.Now())
	if err != nil || sum.Total != 2 {
		t.Fatalf("ManagerPending = (%+v, %v), want Total=2", sum, err)
	}
}

// A routine's task pending for the closed manager neither wakes it nor counts for the waker: dev routines starts its
// target. DropPendingDelivery takes it back and leaves the rest.
func TestRoutinePendingLeavesManagerClosed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	defer func(cb func(string, Note)) { OnManagerPendingWake = cb }(OnManagerPendingWake)
	woken := 0
	OnManagerPendingWake = func(string, Note) { woken++ }
	sock, now, id := "/tmp/tmux-test/routine-pending", time.Now(), "routine a 2026-12-18"
	if err := AddPendingNote(sock, Manager, Note{Kind: Routine, Key: id, DeliveryID: id, Text: "task", At: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	sum, err := ManagerPending(sock, now.Add(time.Hour))
	if err != nil || sum != (ManagerPendingSummary{}) || woken != 0 {
		t.Fatalf("a routine's task: %+v, %v, woken %d", sum, err, woken)
	}
	if err := AddPendingNote(sock, Manager, Note{Kind: Triage, Key: "triage:t1", DeliveryID: "triage:t1", Text: "batch", At: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if gone, err := DropPendingDelivery(sock, Manager, id, ""); err != nil || !gone {
		t.Fatal(gone, err)
	}
	if gone, err := DropPendingDelivery(sock, Manager, id, ""); err != nil || gone {
		t.Fatal("dropped twice", err)
	}
	waiting, err := HasPendingDelivery(sock, Manager, id)
	sum, serr := ManagerPending(sock, now)
	if err != nil || serr != nil || waiting || sum.Total != 1 || sum.Urgent != 1 || woken != 1 {
		t.Fatalf("after the drop: waiting %v, %+v, woken %d, %v %v", waiting, sum, woken, err, serr)
	}
}
