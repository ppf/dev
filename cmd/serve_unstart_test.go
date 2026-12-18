package cmd

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/todo"
)

const (
	unstartBossBox    = "$1-1700000000"
	unstartManagerBox = "$11-1700000200"
)

// unstartHarness has the user's own "Water the beans" as item 1 of boss-dev, which works, so its notes wait.
func unstartHarness(t *testing.T) *botStartHarness {
	t.Helper()
	h := newBotStartHarness(t, botStartEnabledConfig)
	h.addCard(todo.Item{Text: "Water the beans", NoDetails: true})
	return h
}

// bosses sets which of boss-dev and the manager run.
func (h *botStartHarness) bosses(dev, manager bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessions = map[string]*fakeTmuxSession{"other": {name: "other", id: "$7", created: "1700000100", paneID: "%7"}}
	if dev {
		h.sessions["boss-dev"] = &fakeTmuxSession{name: "boss-dev", id: "$1", created: "1700000000", paneID: "%1", herd: "1", agentState: "working", agentCmd: "claude", paneCmd: "claude"}
	}
	if manager {
		h.sessions["manager"] = &fakeTmuxSession{name: "manager", id: "$11", created: "1700000200", paneID: "%11", herd: "1", agentState: "working", agentCmd: "claude", paneCmd: "claude"}
	}
}

// got takes the notes waiting in an inbox, as its boss reads them.
func (h *botStartHarness) got(session string) string {
	h.t.Helper()
	box, err := inbox.Open(h.socket, session)
	if err != nil {
		h.t.Fatal(err)
	}
	bt, err := box.Take()
	if err != nil {
		h.t.Fatal(err)
	}
	return bt.String()
}

// managerGot opens the manager, boss-dev closed, and takes what waits for it, its pending notes too.
func (h *botStartHarness) managerGot() string {
	h.t.Helper()
	h.bosses(false, true)
	b, err := inbox.Recipient(todoTmux(), inbox.Manager)
	if err != nil {
		h.t.Fatal(err)
	}
	// Any note sent brings the pending ones in
	if _, err := b.Send(todoTmux(), control.RealClock, inbox.Note{Kind: inbox.Message, Worker: "x", Text: "hello", Key: "k"}); err != nil {
		h.t.Fatal(err)
	}
	got := h.got(unstartManagerBox)
	if err := inbox.HookPrinted(todoTmux(), "%11"); err != nil {
		h.t.Fatal(err)
	}
	return got
}

// noManagerWake keeps a note pending for the closed manager from starting it.
func noManagerWake(t *testing.T) {
	t.Helper()
	prev := inbox.OnManagerPendingWake
	inbox.OnManagerPendingWake = nil
	t.Cleanup(func() { inbox.OnManagerPendingWake = prev })
}

func (h *botStartHarness) item(id int) todo.Shown {
	h.t.Helper()
	l, err := h.store().Read(time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, it := range l.Items {
		if it.ID == id && !it.Done {
			return it
		}
	}
	h.t.Fatalf("no open item %d", id)
	return todo.Shown{}
}

func (h *botStartHarness) handOver() int64 {
	h.t.Helper()
	at, err := pageStartWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans")
	if err != nil {
		h.t.Fatal(err)
	}
	if it := h.item(1); it.Started == nil || it.Started.At != at {
		h.t.Fatalf("started = %+v, want at %d", it.Started, at)
	}
	return at
}

func (h *botStartHarness) takeBack(at int64) error {
	untold, err := pageUnstartWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", at)
	if untold != "" {
		h.t.Errorf("%s not told", untold)
	}
	return err
}

// A hand-over taken back is the user's again: the note not read yet goes, one read is followed by a second, and taking
// it back twice says nothing more.
func TestPageUnstart(t *testing.T) {
	t.Run("note not read yet", func(t *testing.T) {
		h := unstartHarness(t)
		at := h.handOver()
		for range 2 {
			if err := h.takeBack(at); err != nil {
				t.Fatal(err)
			}
		}
		if it := h.item(1); it.Started != nil || it.On != "" {
			t.Errorf("item = on %q, started %+v, want the user's", it.On, it.Started)
		}
		if got := h.got(unstartBossBox); got != "" {
			t.Errorf("boss got %q, want nothing", got)
		}
	})
	t.Run("note read", func(t *testing.T) {
		h := unstartHarness(t)
		at := h.handOver()
		if got := h.got(unstartBossBox); !strings.Contains(got, "you were asked to start #1") {
			t.Fatalf("boss got %q, want the start", got)
		}
		for range 2 {
			if err := h.takeBack(at); err != nil {
				t.Fatal(err)
			}
		}
		if got := h.got(unstartBossBox); strings.Count(got, `the user took back #1 "Water the beans"`) != 1 || strings.Contains(got, "reopen") {
			t.Errorf("boss got %q, want one note that it was taken back", got)
		}
	})
	t.Run("two devices at once", func(t *testing.T) {
		h := unstartHarness(t)
		at := h.handOver()
		h.got(unstartBossBox)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() { errs[i] = h.takeBack(at) })
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		if got := h.got(unstartBossBox); strings.Count(got, "took back") != 1 {
			t.Errorf("boss got %q, want one note", got)
		}
	})
}

// A start taken up, or made again since, stays as it is.
func TestPageUnstartRefused(t *testing.T) {
	refused := func(t *testing.T, err error, want string) {
		t.Helper()
		var ref serve.Refused
		if !errors.As(err, &ref) || ref.Code != http.StatusConflict || !strings.Contains(err.Error(), want) {
			t.Errorf("take back = %v, want a 409 with %q", err, want)
		}
	}
	for name, on := range map[string]string{"by the boss": todo.Boss, "by a worker": "app-fix"} {
		t.Run("taken "+name, func(t *testing.T) {
			h := unstartHarness(t)
			at := h.handOver()
			h.got(unstartBossBox)
			if err := h.store().Replace(1, todo.Item{Text: "Water the beans", On: on}, time.Now()); err != nil {
				t.Fatal(err)
			}
			refused(t, h.takeBack(at), "already taken up")
			if it := h.item(1); it.On != on {
				t.Errorf("on %q, want %q", it.On, on)
			}
			if got := h.got(unstartBossBox); got != "" {
				t.Errorf("boss got %q, want nothing", got)
			}
		})
	}
	t.Run("started again", func(t *testing.T) {
		h := unstartHarness(t)
		at := h.handOver()
		refused(t, h.takeBack(at-60), "started again since")
		if h.item(1).Started == nil {
			t.Error("the newer start went")
		}
	})
	t.Run("no such item", func(t *testing.T) {
		h := unstartHarness(t)
		at := h.handOver()
		_, err := pageUnstartWith(todoTmux(), io.Discard, "boss-dev", 1, "Other", at)
		refused(t, err, `now, not "Other"`)
		_, err = pageUnstartWith(todoTmux(), io.Discard, "boss-dev", 9, "Other", at)
		refused(t, err, "no open item 9")
	})
}

// A closed boss's item goes to the manager, and so does the word that it was taken back, also while the manager is closed.
func TestPageUnstartManager(t *testing.T) {
	const asked, back = "you were asked to start boss-dev #1", `the user took back boss-dev #1 "Water the beans"`
	for _, tc := range []struct {
		name                   string
		atStart, read, atUnder bool // the manager runs at the start, has read the note, runs at the take-back
		want                   bool // it is told of the take-back
	}{
		{"running, not read", true, false, true, false},
		{"running, read", true, true, true, true},
		{"closed all along", false, false, false, false},
		{"opened since, not read", false, false, true, false},
		{"opened since, read", false, true, true, true},
		{"read, closed since", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := unstartHarness(t)
			t.Setenv("DEV_MANAGER_AUTO_START", "1")
			noManagerWake(t)
			h.bosses(false, tc.atStart)
			at := h.handOver()
			if tc.read {
				if got := h.managerGot(); !strings.Contains(got, asked) {
					t.Fatalf("manager got %q, want the start", got)
				}
			}
			h.bosses(false, tc.atUnder)
			if err := h.takeBack(at); err != nil {
				t.Fatal(err)
			}
			if h.item(1).Started != nil {
				t.Error("still started")
			}
			got := h.managerGot()
			if strings.Contains(got, asked) {
				t.Errorf("the start still reaches the manager: %q", got)
			}
			if told := strings.Contains(got, back); told != tc.want {
				t.Errorf("manager got %q, told of the take-back = %v, want %v", got, told, tc.want)
			}
		})
	}
}

// A start note on its way to the boss doesn't come again once the start is taken back, and the boss is told.
func TestPageUnstartOnItsWay(t *testing.T) {
	h := unstartHarness(t)
	at := h.handOver()
	box, err := inbox.Open(h.socket, unstartBossBox)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if bt, _, err := box.TakeForSend(later, false); err != nil || !strings.Contains(bt.String(), "asked to start #1") {
		t.Fatalf("in flight %q, %v; want the start", bt.String(), err)
	}
	if err := h.takeBack(at); err != nil {
		t.Fatal(err)
	}
	if expired, err := box.Expire(later.Add(time.Hour), later); !expired || err != nil {
		t.Fatalf("Expire = %v, %v", expired, err)
	}
	if got := h.got(unstartBossBox); strings.Contains(got, "asked to start") || strings.Count(got, "took back") != 1 {
		t.Errorf("boss got %q, want only that it was taken back", got)
	}
}

// An undo whose inbox step comes after another device handed the item over again leaves the newer start's note alone.
func TestPageUnstartStartedAgain(t *testing.T) {
	for _, read := range []bool{false, true} {
		h := unstartHarness(t)
		at := h.handOver()
		if read {
			h.got(unstartBossBox)
		}
		was, err := h.store().TakeBackStart(1, "Water the beans", at, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(time.Unix(at+1, 0))) // starts are told apart by the second
		h.handOver()
		again := func() (bool, error) { return h.store().StartedNow(1, time.Now()) }
		if told, err := inbox.TakeBackStart(todoTmux(), control.RealClock, h.socket, *was, "boss-dev", 1, "Water the beans", again); !told || err != nil {
			t.Fatalf("take back = %v, %v", told, err)
		}
		if got := h.got(unstartBossBox); strings.Count(got, "asked to start #1") != 1 || strings.Contains(got, "took back") {
			t.Errorf("read %v: boss got %q, want the newer start alone", read, got)
		}
	}
}

// A start the opened boss took over from the manager: the manager's own unread note of it goes too.
func TestPageUnstartTakenOver(t *testing.T) {
	for _, managerRuns := range []bool{true, false} {
		h := unstartHarness(t)
		t.Setenv("DEV_MANAGER_AUTO_START", "1")
		noManagerWake(t)
		h.bosses(false, managerRuns)
		at := h.handOver()
		h.bosses(true, managerRuns)
		if err := askStarts(todoTmux(), "boss-dev", nil); err != nil {
			t.Fatal(err)
		}
		if it := h.item(1); it.Started == nil || it.Started.To != "boss-dev" {
			t.Fatalf("started = %+v, want with boss-dev", it.Started)
		}
		if err := h.takeBack(at); err != nil {
			t.Fatal(err)
		}
		if got := h.got(unstartBossBox); got != "" {
			t.Errorf("manager runs %v: boss got %q, want nothing", managerRuns, got)
		}
		if got := h.managerGot(); strings.Contains(got, "Water the beans") {
			t.Errorf("manager runs %v: it got %q, want nothing of the item", managerRuns, got)
		}
	}
}

// A start taken back before its note went out sends none.
func TestPageUnstartBeforeNote(t *testing.T) {
	for _, managerRuns := range []bool{true, false} {
		h := unstartHarness(t)
		t.Setenv("DEV_MANAGER_AUTO_START", "1")
		noManagerWake(t)
		h.bosses(false, managerRuns)
		taken := false
		withFakeTodoTmux(t, func(args []string) (string, error) {
			if !taken {
				if l, err := h.store().Read(time.Now()); err == nil && len(l.Items) == 1 && l.Items[0].Started != nil {
					taken = true
					if _, err := h.store().TakeBackStart(1, "Water the beans", l.Items[0].Started.At, time.Now()); err != nil {
						t.Error(err)
					}
				}
			}
			return h.runTmux(args)
		})
		if _, err := pageStartWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans"); !taken || err == nil {
			t.Fatalf("manager runs %v: start = %v, taken back meanwhile %v, want a refusal", managerRuns, err, taken)
		}
		if got := h.managerGot(); strings.Contains(got, "Water the beans") {
			t.Errorf("manager runs %v: it got %q, want nothing of the item", managerRuns, got)
		}
	}
}

// A tick undone while the manager is closed leaves only the word that the item is open again.
func TestPageReopenManagerClosed(t *testing.T) {
	h := unstartHarness(t)
	h.bosses(false, false)
	noManagerWake(t)
	h.addCard(todo.Item{Text: "Keep the list", NoDetails: true})
	if err := pageDoneWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans"); err != nil {
		t.Fatal(err)
	}
	if err := pageReopenWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", nil); err != nil {
		t.Fatal(err)
	}
	got := h.managerGot()
	if strings.Contains(got, "the user ticked") || !strings.Contains(got, "the user reopened boss-dev #1") || !strings.Contains(got, "not yet delivered, is dropped") {
		t.Errorf("manager got %q, want the reopen alone", got)
	}
}

// An item put off leaves the board's waiting ones until its day.
func TestBoardPutOff(t *testing.T) {
	h := unstartHarness(t)
	now := time.Date(2026, 12, 18, 22, 0, 0, 0, time.Local)
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.Local)
	waiting := func(at time.Time) bool {
		t.Helper()
		board, err := boardLists(todoTmux(), io.Discard, func() time.Time { return at })()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(board), `"waiting":true`)
	}
	if !waiting(now) {
		t.Fatal("the user's item doesn't wait")
	}
	if err := pageScheduleWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", "", day.Unix(), 0, nil); err != nil {
		t.Fatal(err)
	}
	if waiting(now) || waiting(day.Add(-time.Second)) {
		t.Error("put off, it still waits")
	}
	if !waiting(day) {
		t.Error("on its day it doesn't wait")
	}
	if got := h.got(unstartBossBox); got != "" {
		t.Errorf("boss got %q, want nothing", got)
	}
	if err := pageScheduleWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", "", todo.ClearDate, 0, nil); err != nil {
		t.Fatal(err)
	}
	if !waiting(now) {
		t.Error("the put-off undone, it doesn't wait")
	}
	later, from := day.AddDate(0, 0, 1).Unix(), day.Unix()
	if err := pageScheduleWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", "", later, 0, nil); err != nil {
		t.Fatal(err)
	}
	var ref serve.Refused
	if err := pageScheduleWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", "", todo.ClearDate, 0, &from); !errors.As(err, &ref) || ref.Code != http.StatusConflict {
		t.Errorf("undo of a date changed since = %v, want a 409", err)
	}
	if it := h.item(1); it.StartAt != later {
		t.Errorf("start_at = %d, want the newer %d", it.StartAt, later)
	}
	if err := pageScheduleWith(todoTmux(), io.Discard, "boss-dev", 1, "Water the beans", "", later, 0, &from); err != nil {
		t.Errorf("the date it has already = %v", err)
	}
}
