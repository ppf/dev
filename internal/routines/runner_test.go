package routines

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type crash struct{ step string }

// world is a fake Host; it outlives the runners that crash in it.
type world struct {
	t     *testing.T
	now   time.Time
	store Store
	// sessions holds the open targets; inbox counts the deliveries by ID, as DeliverOnce does.
	sessions map[string]*Session
	inbox    map[string][]string
	unread   map[string]bool
	starts   []Definition
	stops    []string
	capErr   error
	unsent   []string
	// drained: the target reads its task right before it is taken back.
	drained  bool
	warned   []string
	crashAt  string
	startErr error
	// takenErr and waitErr: the inbox's files can't be read.
	takenErr, waitErr error
	hold              string
	checkErr          error
	// between runs between a delivery's start and its queueing.
	between func()
	// onStart runs while a start is under way.
	onStart func()
	keys    int
}

func (w *world) step(name string) {
	if w.crashAt == name {
		w.crashAt = ""
		panic(crash{name})
	}
}

func (w *world) Check(Definition) error                  { return w.checkErr }
func (w *world) Hold(context.Context, Definition) string { return w.hold }
func (w *world) Socket() (string, error)                 { w.step("before try is saved"); return "/tmp/s", nil }

func (w *world) Look(target string, _ time.Time) (Session, error) {
	w.step("look")
	if s := w.sessions[target]; s != nil {
		return *s, nil
	}
	return Session{}, nil
}

func (w *world) Start(_ context.Context, d Definition) error {
	w.step("before start")
	if w.startErr != nil {
		return w.startErr
	}
	w.starts = append(w.starts, d)
	if w.onStart != nil {
		w.onStart()
	}
	w.keys++
	w.sessions[d.Target] = &Session{Open: true, Key: fmt.Sprint("$", w.keys), Agent: d.Agent, Model: d.Model, Effort: d.Effort, Resting: true, Since: w.now}
	w.step("after start")
	return nil
}

func (w *world) Deliver(d Definition, r Run, still func() (bool, error)) error {
	w.step("before delivery")
	if len(w.inbox[r.DeliveryID()]) > 0 {
		return nil
	}
	if w.between != nil {
		w.between()
	}
	if ok, err := still(); err != nil {
		return err
	} else if !ok {
		return ErrNotApproved
	}
	w.inbox[r.DeliveryID()] = append(w.inbox[r.DeliveryID()], d.Task)
	w.step("after delivery")
	return nil
}

func (w *world) Taken(r Run) (bool, error) {
	return len(w.inbox[r.DeliveryID()]) > 0 && w.takenErr == nil, w.takenErr
}
func (w *world) Waiting(r Run) (bool, error) {
	return w.unread[r.DeliveryID()] && w.waitErr == nil, w.waitErr
}
func (w *world) OverCap(r Run) error {
	if w.capErr != nil {
		return w.capErr
	}
	w.stops = append(w.stops, r.DeliveryID())
	return nil
}
func (w *world) Unsend(r Run) (bool, error) {
	if w.drained {
		delete(w.unread, r.DeliveryID())
	}
	if !w.unread[r.DeliveryID()] {
		return false, nil
	}
	w.unsent = append(w.unsent, r.DeliveryID())
	delete(w.unread, r.DeliveryID())
	return true, nil
}
func (w *world) Warn(name, text string) { w.warned = append(w.warned, name+": "+text) }

// tick runs one tick; crashed reports that it died at crashAt.
func (w *world) tick() (err error, crashed bool) {
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(crash); !ok {
				panic(p)
			}
			crashed = true
		}
	}()
	r := &Runner{Store: w.store, Host: w, Now: func() time.Time { return w.now }, DailyLimit: 6}
	return r.Tick(context.Background()), false
}

func (w *world) mustTick() {
	w.t.Helper()
	if err, crashed := w.tick(); err != nil || crashed {
		w.t.Fatalf("tick: %v, crashed %v", err, crashed)
	}
}

func (w *world) runsNow() []Run {
	w.t.Helper()
	runs, err := w.store.Runs()
	if err != nil {
		w.t.Fatal(err)
	}
	return runs
}

func (w *world) define(body string) {
	w.t.Helper()
	if err := os.WriteFile(w.store.ConfigPath, []byte(body), 0600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) approve(id string) {
	w.t.Helper()
	e, err := w.store.Find(id)
	if err == nil {
		err = w.store.Approve(e)
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

func warsaw(t *testing.T, at string) time.Time {
	t.Helper()
	zone, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	when, err := time.ParseInLocation("2006-01-02 15:04", at, zone)
	if err != nil {
		t.Fatal(err)
	}
	return when
}

func routineBody(id, schedule string) string {
	return fmt.Sprintf(`[[routine]]
id = %q
schedule = %q
project = "demo"
target = "boss-demo"
agent = "codex"
model = "gpt-x"
effort = "medium"
cost_cap_usd_cents = 500
task = "Line one\n  line two"
done = "Reported"
`, id, schedule)
}

// newWorld is a world with routine "morning", daily 09:00, approved the day before.
func newWorld(t *testing.T) *world {
	t.Helper()
	noAgent(t)
	w := &world{t: t, sessions: map[string]*Session{}, inbox: map[string][]string{}, unread: map[string]bool{}, now: warsaw(t, "2026-12-17 20:00")}
	w.store = Store{ConfigPath: filepath.Join(t.TempDir(), "routines.toml"), StateDir: t.TempDir(), Now: func() time.Time { return w.now }}
	w.define(routineBody("morning", "daily 09:00"))
	w.approve("morning")
	return w
}

func TestRunOnceAtItsTime(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 08:59")
	w.mustTick()
	if len(w.starts) != 0 || len(w.runsNow()) != 0 {
		t.Fatal("ran before its time")
	}
	w.now = warsaw(t, "2026-12-18 09:00")
	for range 3 {
		w.mustTick()
	}
	id := "routine morning 2026-12-18"
	if got := w.inbox[id]; !slices.Equal(got, []string{"Line one\n  line two"}) {
		t.Fatalf("delivered %q", got)
	}
	if len(w.starts) != 1 || w.starts[0].Agent != "codex" || w.starts[0].Model != "gpt-x" || w.starts[0].Effort != "medium" {
		t.Fatalf("started %+v", w.starts)
	}
	s := w.sessions["boss-demo"]
	s.Resting = false
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if r := w.runsNow()[0]; r.Outcome() != "delivered" {
		t.Fatalf("working, but %s", r.Outcome())
	}
	s.Resting, s.Since = true, w.now
	w.mustTick()
	if w.runsNow()[0].Finished != nil {
		t.Fatal("finished without resting a minute")
	}
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	r := w.runsNow()[0]
	if r.Outcome() != "finished" || r.Cost() != "unknown" || r.Due != "2026-12-18 09:00" || r.Model != "gpt-x" || r.Session != "$1" {
		t.Fatalf("%+v", r)
	}
	w.now = warsaw(t, "2026-12-19 09:01")
	w.mustTick()
	if len(w.inbox) != 2 || len(w.starts) != 1 {
		t.Fatal("the next day's run didn't go to the open session")
	}
}

// A crash at each step: the next tick finishes the run, the task is delivered once.
func TestRunSurvivesCrashes(t *testing.T) {
	for _, step := range []string{"before try is saved", "look", "before start", "after start", "before delivery", "after delivery"} {
		t.Run(step, func(t *testing.T) {
			w := newWorld(t)
			w.now = warsaw(t, "2026-12-18 09:00")
			w.crashAt = step
			if _, crashed := w.tick(); !crashed {
				t.Fatal("no crash")
			}
			w.now = w.now.Add(time.Minute)
			w.mustTick()
			if got := len(w.inbox["routine morning 2026-12-18"]); got != 1 || len(w.starts) != 1 {
				t.Fatalf("delivered %d times, %d starts", got, len(w.starts))
			}
			if r := w.runsNow(); len(r) != 1 || r[0].Deliver == nil {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// The session may end its work before the tick that finds the task delivered.
func TestFinishAfterCrashedDelivery(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.crashAt = "after delivery"
	_, _ = w.tick()
	w.sessions["boss-demo"].Since = w.now.Add(20 * time.Second)
	w.now = w.now.Add(2 * time.Minute)
	w.mustTick()
	w.mustTick()
	if r := w.runsNow()[0]; r.Finished == nil {
		t.Fatalf("%+v", r)
	}
}

func TestMissedRuns(t *testing.T) {
	w := newWorld(t)
	// Asleep from the 18th to the 21st at 14:30
	w.now = warsaw(t, "2026-12-21 14:30")
	w.mustTick()
	w.mustTick()
	runs := w.runsNow()
	if len(runs) != 2 || runs[0].Date != "2026-12-20" || !strings.HasPrefix(runs[0].Outcome(), "failed: missed") || runs[1].Date != "2026-12-21" || runs[1].Deliver == nil {
		t.Fatalf("%+v", runs)
	}
	if len(w.inbox) != 1 {
		t.Fatalf("caught up %d runs", len(w.inbox))
	}
}

func TestApprovalAndSwitchWaitForTheNextTime(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 10:00")
	w.define(routineBody("late", "daily 09:00"))
	w.approve("late")
	w.mustTick()
	if len(w.inbox) != 0 {
		t.Fatal("ran for a time before its approval")
	}
	if err := w.store.TurnOff(); err != nil {
		t.Fatal(err)
	}
	w.now = warsaw(t, "2026-12-19 09:00")
	w.mustTick()
	w.now = warsaw(t, "2026-12-19 12:00")
	if err := w.store.TurnOn(); err != nil {
		t.Fatal(err)
	}
	w.mustTick()
	if len(w.inbox) != 0 || len(w.runsNow()) != 0 {
		t.Fatal("ran for a time while all were off")
	}
	w.now = warsaw(t, "2026-12-20 09:00")
	w.mustTick()
	if len(w.inbox) != 1 {
		t.Fatal("didn't run at its next time")
	}
}

func TestClockChanges(t *testing.T) {
	w := newWorld(t)
	w.define(routineBody("night", "daily 02:30"))
	w.now = warsaw(t, "2027-03-27 12:00")
	w.approve("night")
	// 02:00 to 03:00 is skipped on the 28th
	w.now = time.Date(2027, 3, 28, 0, 59, 0, 0, time.UTC).In(w.now.Location())
	w.mustTick()
	if len(w.inbox) != 0 {
		t.Fatal("ran before the skipped hour")
	}
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if len(w.inbox) != 1 || w.now.Format("15:04") != "03:00" {
		t.Fatal("the skipped hour lost the run")
	}
	// 02:00 to 03:00 comes twice on 31 October
	w = newWorld(t)
	w.define(routineBody("night", "daily 02:30"))
	w.now = warsaw(t, "2027-10-30 12:00")
	w.approve("night")
	w.now = time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC).In(w.now.Location())
	for range 4 {
		w.mustTick()
		w.now = w.now.Add(30 * time.Minute)
	}
	if len(w.inbox) != 1 || len(w.runsNow()) != 1 {
		t.Fatalf("%d runs", len(w.runsNow()))
	}
	// Approved at the second 02:10, or switched on then: the day's 02:30 was the first one, already over
	for name, again := range map[string]func(w *world){
		"approved":    func(w *world) { w.approve("night") },
		"switched on": func(w *world) { _ = w.store.TurnOn() },
	} {
		w = newWorld(t)
		w.define(routineBody("night", "daily 02:30"))
		if name == "switched on" {
			w.now = warsaw(t, "2027-10-30 12:00")
			w.approve("night")
		}
		w.now = time.Date(2027, 10, 31, 1, 10, 0, 0, time.UTC).In(w.now.Location())
		again(w)
		for range 3 {
			w.mustTick()
			w.now = w.now.Add(20 * time.Minute)
		}
		if len(w.inbox) != 0 {
			t.Fatalf("%s after the first 02:30: ran at the second", name)
		}
	}
}

// The Mac moves to another time zone while a run waits for its next try: what came before the run was due, or after it,
// still did.
func TestZoneChangeKeepsTheOrder(t *testing.T) {
	for zone, offOn := range map[string]bool{"Asia/Tokyo": false, "America/New_York": true} {
		w := newWorld(t)
		w.now = warsaw(t, "2026-12-18 08:30")
		_ = w.store.Withdraw("morning")
		w.approve("morning")
		w.now = warsaw(t, "2026-12-18 09:00")
		w.startErr = errors.New("no start")
		_, _ = w.tick()
		w.now = w.now.Add(3 * time.Minute)
		if offOn {
			_ = w.store.TurnOff()
			_ = w.store.TurnOn()
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		w.now, w.startErr = w.now.Add(retryAfter).In(loc), nil
		w.mustTick()
		if r := w.runsNow()[0]; (r.Failed != nil) != offOn || (r.Deliver != nil) == offOn {
			t.Errorf("%s, off and on %v: %+v", zone, offOn, r)
		}
	}
}

// What isn't approved now never runs, and is said once.
func TestUnusableRunsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(w *world)
		want string
	}{
		{"changed", func(w *world) {
			w.define(strings.Replace(routineBody("morning", "daily 09:00"), "line two", "line 2", 1))
		}, "changed"},
		{"withdrawn", func(w *world) { _ = w.store.Withdraw("morning") }, "withdrawn"},
		{"never approved", func(w *world) { w.define(routineBody("other", "daily 09:00")) }, "waiting"},
		{"not allowed", func(w *world) { w.checkErr = errors.New("project demo doesn't allow codex") }, "doesn't allow"},
		{"low limit", func(w *world) { w.hold = "waits: weekly limit" }, "weekly limit"},
		{"broken file", func(w *world) { w.define("[broken") }, "toml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			tc.make(w)
			w.now = warsaw(t, "2026-12-18 09:00")
			for range 3 {
				_, _ = w.tick()
				w.now = w.now.Add(time.Minute)
			}
			if len(w.inbox) != 0 || len(w.starts) != 0 || len(w.runsNow()) != 0 {
				t.Fatal("it ran")
			}
			if len(w.warned) != 1 || !strings.Contains(w.warned[0], tc.want) {
				t.Fatalf("warned %q", w.warned)
			}
		})
	}
}

// Withdrawn, changed or switched off between the start and the delivery: nothing is queued.
func TestStoppedBeforeDelivery(t *testing.T) {
	for name, stop := range map[string]func(w *world){
		"withdrawn":  func(w *world) { _ = w.store.Withdraw("morning") },
		"changed":    func(w *world) { w.define(routineBody("morning", "daily 09:01")) },
		"all off":    func(w *world) { _ = w.store.TurnOff() },
		"definition": func(w *world) { w.define("") },
	} {
		t.Run(name, func(t *testing.T) {
			for _, crashed := range []bool{false, true} {
				w := newWorld(t)
				w.now = warsaw(t, "2026-12-18 09:00")
				if crashed {
					w.crashAt = "after start"
					_, _ = w.tick()
					stop(w)
				} else {
					w.between = func() { stop(w) }
				}
				w.mustTick()
				w.mustTick()
				if len(w.inbox) != 0 {
					t.Fatal("delivered")
				}
				if r := w.runsNow(); len(r) != 1 || r[0].Failed == nil || len(w.warned) != 1 {
					t.Fatalf("%+v %q", r, w.warned)
				}
			}
		})
	}
}

func TestFailedStartGivesUp(t *testing.T) {
	w := newWorld(t)
	w.startErr = errors.New("no such\nmodel")
	w.now = warsaw(t, "2026-12-18 09:00")
	for range 120 {
		_, _ = w.tick()
		w.now = w.now.Add(time.Minute)
	}
	r := w.runsNow()
	if len(r) != 1 || r[0].Failed == nil || r[0].Tries != maxTries || !strings.Contains(r[0].Reason, "no such model") || len(w.warned) != 1 {
		t.Fatalf("%+v %q", r, w.warned)
	}
}

func TestRunNotStartedDaysLater(t *testing.T) {
	w := newWorld(t)
	w.startErr = errors.New("asleep")
	w.now = warsaw(t, "2026-12-18 09:00")
	_, _ = w.tick()
	w.startErr = nil
	w.now = warsaw(t, "2026-12-20 08:00")
	w.mustTick()
	if len(w.inbox) != 0 || !strings.Contains(w.runsNow()[0].Reason, "not delivered in time") {
		t.Fatalf("%+v", w.runsNow())
	}
}

func TestCostAndCap(t *testing.T) {
	w := newWorld(t)
	base, cents := int64(1200), func(n int64) *int64 { return &n }
	w.sessions["boss-demo"] = &Session{Open: true, Key: "$9", Agent: "claude", Model: "fable", CostCents: &base}
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	if r := w.runsNow()[0]; len(w.starts) != 0 || r.Agent != "claude" || r.Model != "fable" || r.Cost() != "unknown" {
		t.Fatalf("an open session: %+v", r)
	}
	s := w.sessions["boss-demo"]
	s.CostCents = cents(1650)
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if r := w.runsNow()[0]; r.Cost() != "USD 4.50" || len(w.stops) != 0 {
		t.Fatalf("%+v", r)
	}
	// The cap is the approved one, whatever the file says since, or no longer says
	w.define(strings.Replace(routineBody("morning", "daily 09:00"), "= 500", "= 50000", 1))
	s.CostCents = cents(1701)
	w.mustTick()
	if len(w.stops) != 1 {
		t.Fatal("the file's new cap counted")
	}
	w.define("")
	for range 2 {
		w.now = w.now.Add(time.Minute)
		w.mustTick()
	}
	if r := w.runsNow()[0]; !r.OverCap || len(w.stops) != 1 || len(w.warned) != 1 {
		t.Fatalf("%+v %q", r, w.stops)
	}
	// Part of the work on an agent that tells no cost
	s.CostUnknown = true
	w.mustTick()
	if r := w.runsNow()[0]; r.Cost() != "unknown" {
		t.Fatalf("%+v", r)
	}
}

func TestClosedSession(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	id := "routine morning 2026-12-18"
	w.unread[id] = true
	delete(w.sessions, "boss-demo")
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if len(w.starts) != 2 || w.starts[1] != w.starts[0] || len(w.inbox[id]) != 1 {
		t.Fatalf("unread: starts %+v, %q", w.starts, w.inbox[id])
	}
	w.unread[id] = false
	delete(w.sessions, "boss-demo")
	w.mustTick()
	if r := w.runsNow()[0]; r.Failed == nil || len(w.starts) != 2 || r.Cost() != "unknown" {
		t.Fatalf("%+v", r)
	}
}

// An unread task is taken back once its routine is no longer approved or all are off: its closed target isn't started
// for it, nor does it wait there for a later start.
func TestUnreadTaskTakenBack(t *testing.T) {
	id := "routine morning 2026-12-18"
	for name, stop := range map[string]func(w *world){
		"withdrawn": func(w *world) { _ = w.store.Withdraw("morning") },
		"changed": func(w *world) {
			w.define(strings.Replace(routineBody("morning", "daily 09:00"), "line two", "line 2", 1))
		},
		"removed": func(w *world) { w.define("") },
		"off":     func(w *world) { _ = w.store.TurnOff() },
		"refused": func(w *world) { w.checkErr = errors.New("project demo doesn't allow codex") },
		"a day later": func(w *world) {
			w.startErr = errors.New("no start")
			w.now = w.now.Add(watchFor)
		},
		"too many starts": func(w *world) {
			w.startErr = errors.New("no start")
			for range maxTries {
				w.now = w.now.Add(retryAfter)
				_, _ = w.tick()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.now = warsaw(t, "2026-12-18 09:00")
			w.mustTick()
			w.unread[id] = true
			delete(w.sessions, "boss-demo")
			stop(w)
			w.now = w.now.Add(time.Minute)
			for range 2 {
				_, _ = w.tick()
			}
			if r := w.runsNow()[0]; r.Failed == nil || len(w.starts) != 1 || !slices.Equal(w.unsent, []string{id}) || len(w.warned) != 1 {
				t.Fatalf("%+v, %d starts, unsent %q, warned %q", r, len(w.starts), w.unsent, w.warned)
			}
		})
	}
}

// Switched off while one routine's target starts: the next one due in the same tick starts nothing.
func TestOffDuringAStart(t *testing.T) {
	w := newWorld(t)
	w.define(routineBody("a", "daily 09:00") + strings.ReplaceAll(routineBody("b", "daily 09:00"), "demo", "other"))
	w.approve("a")
	w.approve("b")
	w.now = warsaw(t, "2026-12-18 09:00")
	w.onStart = func() { _ = w.store.TurnOff() }
	w.mustTick()
	runs := w.runsNow()
	if len(w.starts) != 1 || len(w.inbox) != 0 || len(runs) != 2 || runs[0].Failed == nil || runs[1].Failed == nil {
		t.Fatalf("%d starts, %d delivered, %+v", len(w.starts), len(w.inbox), runs)
	}
}

// A session a failed start left without an agent doesn't get the task: the start is tried again.
func TestHalfStartedSession(t *testing.T) {
	w := newWorld(t)
	w.sessions["boss-demo"] = &Session{Open: true, Key: "$9"}
	w.now = warsaw(t, "2026-12-18 09:00")
	w.startErr = errors.New("its screen: trust this folder?")
	if err, _ := w.tick(); err == nil || len(w.inbox) != 0 {
		t.Fatalf("delivered to a session with no agent: %v", err)
	}
	w.now, w.startErr = w.now.Add(retryAfter), nil
	w.mustTick()
	if len(w.starts) != 1 || len(w.inbox) != 1 {
		t.Fatalf("%d starts, %d delivered", len(w.starts), len(w.inbox))
	}
}

// A task that can't be taken back goes on, its run with it: one its closed target read just before, and one an open
// target holds in its own inbox, which is followed to its end.
func TestTaskNotTakenBack(t *testing.T) {
	id := "routine morning 2026-12-18"
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	w.unread[id], w.drained = true, true
	delete(w.sessions, "boss-demo")
	_ = w.store.Withdraw("morning")
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if r := w.runsNow()[0]; !r.open() || len(w.unsent) != 0 || len(w.warned) != 0 {
		t.Fatalf("read just before: %+v, unsent %q", r, w.unsent)
	}
	// By a session opened by hand: it is the run's now, followed with its cap
	spent := int64(501)
	w.sessions["boss-demo"] = &Session{Open: true, Key: "$7", Agent: "claude", CostCents: &spent}
	w.mustTick()
	if r := w.runsNow()[0]; !r.open() || r.Session != "$7" || !r.OverCap {
		t.Fatalf("the session that read it: %+v", r)
	}

	// Same when the first session already had cost before the task: the new session's cost starts from zero, not the old base
	w = newWorld(t)
	base := int64(400)
	w.sessions["boss-demo"] = &Session{Open: true, Key: "$1", Agent: "claude", CostCents: &base}
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	w.unread[id], w.drained = true, true
	delete(w.sessions, "boss-demo")
	_ = w.store.Withdraw("morning")
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	spent = 501
	w.sessions["boss-demo"] = &Session{Open: true, Key: "$7", Agent: "claude", CostCents: &spent}
	w.mustTick()
	if r := w.runsNow()[0]; !r.open() || r.Session != "$7" || r.Cost() != "USD 5.01" || !r.OverCap {
		t.Fatalf("the session that read it after a costlier one: %+v", r)
	}

	w = newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	w.unread[id] = true
	_ = w.store.TurnOff()
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if r := w.runsNow()[0]; !r.open() || len(w.unsent) != 0 {
		t.Fatalf("an open target: %+v, unsent %q", r, w.unsent)
	}
	w.unread[id] = false
	w.sessions["boss-demo"].Since = w.now
	w.now = w.now.Add(restFor)
	w.mustTick()
	if r := w.runsNow()[0]; r.Finished == nil {
		t.Fatalf("%+v", r)
	}
}

// Switched off and on, or withdrawn and approved again, after the run was due: what was allowed at its time is not
// what is allowed now, so a later try starts nothing and an unread task is taken back.
func TestAllowedAgainAfterDueEndsTheRun(t *testing.T) {
	id := "routine morning 2026-12-18"
	for name, again := range map[string]func(w *world){
		"off and on": func(w *world) {
			_ = w.store.TurnOff()
			w.now = w.now.Add(time.Minute)
			_ = w.store.TurnOn()
		},
		"withdrawn and approved": func(w *world) {
			_ = w.store.Withdraw("morning")
			w.now = w.now.Add(time.Minute)
			w.approve("morning")
		},
	} {
		t.Run(name+", before a retry", func(t *testing.T) {
			w := newWorld(t)
			w.now = warsaw(t, "2026-12-18 09:00")
			w.startErr = errors.New("no start")
			_, _ = w.tick()
			w.now = warsaw(t, "2026-12-18 09:03")
			again(w)
			w.now, w.startErr = warsaw(t, "2026-12-18 09:10"), nil
			w.mustTick()
			if r := w.runsNow(); len(r) != 1 || r[0].Failed == nil || !strings.Contains(r[0].Reason, "after it was due") || len(w.starts) != 0 || len(w.inbox) != 0 {
				t.Fatalf("%+v, %d starts, %d delivered", r, len(w.starts), len(w.inbox))
			}
		})
		t.Run(name+", as the task is queued", func(t *testing.T) {
			w := newWorld(t)
			w.now = warsaw(t, "2026-12-18 09:00")
			w.between = func() { again(w) }
			w.mustTick()
			if r := w.runsNow(); len(r) != 1 || r[0].Failed == nil || len(w.inbox) != 0 {
				t.Fatalf("%+v, %d delivered", r, len(w.inbox))
			}
		})
		t.Run(name+", task unread", func(t *testing.T) {
			w := newWorld(t)
			w.now = warsaw(t, "2026-12-18 09:00")
			w.mustTick()
			w.unread[id] = true
			delete(w.sessions, "boss-demo")
			w.now = warsaw(t, "2026-12-18 09:03")
			again(w)
			w.now = warsaw(t, "2026-12-18 09:05")
			w.mustTick()
			if r := w.runsNow()[0]; r.Failed == nil || len(w.starts) != 1 || !slices.Equal(w.unsent, []string{id}) {
				t.Fatalf("%+v, %d starts, unsent %q", r, len(w.starts), w.unsent)
			}
		})
	}
}

// While it can't be read whether the task was taken or read, the run stays open past every limit: ended, a task still
// there would run with nobody following it.
func TestUnknownReceiptKeepsTheRun(t *testing.T) {
	id := "routine morning 2026-12-18"
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	w.unread[id] = true
	delete(w.sessions, "boss-demo")
	w.startErr, w.waitErr = errors.New("no start"), errors.New("pending notes: unreadable")
	w.now = w.now.Add(watchFor + time.Minute)
	for range 2 {
		if err, _ := w.tick(); err == nil {
			t.Fatal("the unread file went unsaid")
		}
	}
	if r := w.runsNow()[0]; !r.open() || len(w.unsent) != 0 || len(w.warned) != 1 || !strings.Contains(w.warned[0], "unreadable") {
		t.Fatalf("unknown whether read: %+v, unsent %q, warned %q", r, w.unsent, w.warned)
	}
	w.waitErr = nil
	_, _ = w.tick()
	if r := w.runsNow()[0]; r.Failed == nil || !slices.Equal(w.unsent, []string{id}) {
		t.Fatalf("readable again: %+v, unsent %q", r, w.unsent)
	}

	// A try whose delivery is unknown, days later
	w = newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.crashAt = "after delivery"
	_, _ = w.tick()
	w.takenErr = errors.New("deliveries: unreadable")
	w.now = warsaw(t, "2026-12-20 08:00")
	if err, _ := w.tick(); err == nil || !w.runsNow()[0].open() || !strings.Contains(w.warned[0], "can't be followed") {
		t.Fatalf("unknown whether taken: %v, %+v, warned %q", err, w.runsNow()[0], w.warned)
	}
	w.takenErr = nil
	w.mustTick()
	if r := w.runsNow()[0]; r.Deliver == nil {
		t.Fatalf("%+v", r)
	}
}

// A run that ends at its 24 hours leaves no unread task behind, in an open target's inbox either; one read just then
// keeps its run, which is followed from then on, with its cap.
func TestExpiredRunTakesItsTaskBack(t *testing.T) {
	id := "routine morning 2026-12-18"
	for _, drained := range []bool{false, true} {
		w := newWorld(t)
		base, spent := int64(0), int64(501)
		w.sessions["boss-demo"] = &Session{Open: true, Key: "$9", Agent: "claude", CostCents: &base}
		w.now = warsaw(t, "2026-12-18 09:00")
		w.mustTick()
		w.unread[id], w.drained = true, drained
		w.now = w.now.Add(watchFor + time.Minute)
		w.mustTick()
		r := w.runsNow()[0]
		if !drained {
			if r.Failed == nil || !slices.Equal(w.unsent, []string{id}) {
				t.Fatalf("unread: %+v, unsent %q", r, w.unsent)
			}
			continue
		}
		if !r.open() || len(w.unsent) != 0 {
			t.Fatalf("read just then: %+v, unsent %q", r, w.unsent)
		}
		w.sessions["boss-demo"].CostCents = &spent
		w.now = w.now.Add(time.Hour)
		w.mustTick()
		if r := w.runsNow()[0]; !r.OverCap || !slices.Contains(w.stops, id) {
			t.Fatalf("not followed: %+v, stops %q", r, w.stops)
		}
	}
}

// A limit that came after the claim holds a later start too, a retry's and one for an unread task, and costs no try.
func TestLimitHoldsLaterStarts(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.startErr = errors.New("no start")
	_, _ = w.tick()
	w.startErr, w.hold = nil, "waits: codex's weekly limit is below 10%"
	for range 3 {
		w.now = w.now.Add(retryAfter)
		w.mustTick()
	}
	if r := w.runsNow()[0]; !r.open() || r.Tries != 1 || len(w.starts) != 0 || len(w.inbox) != 0 || len(w.warned) != 1 {
		t.Fatalf("a retry: %+v, %d starts, warned %q", r, len(w.starts), w.warned)
	}
	w.hold = ""
	w.mustTick()
	if r := w.runsNow()[0]; r.Deliver == nil || r.Tries != 2 || len(w.starts) != 1 {
		t.Fatalf("the limit back: %+v, %d starts", r, len(w.starts))
	}
	w.unread["routine morning 2026-12-18"] = true
	delete(w.sessions, "boss-demo")
	w.hold = "waits: codex's weekly limit is below 10%"
	w.now = w.now.Add(time.Minute)
	w.mustTick()
	if r := w.runsNow()[0]; !r.open() || r.Tries != 2 || len(w.starts) != 1 || len(w.unsent) != 0 {
		t.Fatalf("an unread task: %+v, %d starts, unsent %q", r, len(w.starts), w.unsent)
	}
	w.hold = ""
	w.mustTick()
	if r := w.runsNow()[0]; r.Tries != 3 || len(w.starts) != 2 {
		t.Fatalf("%+v, %d starts", r, len(w.starts))
	}
}

// A stop note that can't be placed is told once, tried again, and doesn't keep the run from its end.
func TestCapNoteFails(t *testing.T) {
	w := newWorld(t)
	base, spent := int64(0), int64(501)
	w.sessions["boss-demo"] = &Session{Open: true, Key: "$9", Agent: "claude", CostCents: &base}
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	s := w.sessions["boss-demo"]
	s.CostCents, w.capErr = &spent, errors.New("no inbox")
	for range 2 {
		w.now = w.now.Add(time.Minute)
		if err, _ := w.tick(); err == nil {
			t.Fatal("the failed note went unsaid")
		}
	}
	if r := w.runsNow()[0]; r.OverCap || len(w.warned) != 1 || !strings.Contains(w.warned[0], "could not be told") {
		t.Fatalf("%+v %q", r, w.warned)
	}
	s.Resting, s.Since = true, w.now
	w.now = w.now.Add(restFor)
	_, _ = w.tick()
	if r := w.runsNow()[0]; r.Finished == nil {
		t.Fatalf("%+v", r)
	}
}

// With no approval ever given a tick does nothing, and leaves no state folder.
func TestNothingBeforeAnApproval(t *testing.T) {
	noAgent(t)
	w := &world{t: t, now: warsaw(t, "2026-12-18 09:00")}
	w.store = Store{ConfigPath: filepath.Join(t.TempDir(), "routines.toml"), StateDir: filepath.Join(t.TempDir(), "routines"), Now: func() time.Time { return w.now }}
	w.define(routineBody("morning", "daily 09:00"))
	w.mustTick()
	if _, err := os.Lstat(w.store.StateDir); !errors.Is(err, os.ErrNotExist) || len(w.warned) != 0 {
		t.Fatalf("state folder: %v, warned %q", err, w.warned)
	}
}

// An unreadable switch holds a run under way, and doesn't end it as switched off.
func TestDamagedSwitchHoldsRun(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.startErr = errors.New("no start")
	_, _ = w.tick()
	path := filepath.Join(w.store.StateDir, switchFile)
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	w.now, w.startErr = w.now.Add(retryAfter), nil
	if err, _ := w.tick(); err == nil || w.runsNow()[0].Failed != nil || len(w.inbox) != 0 {
		t.Fatalf("%v %+v", err, w.runsNow()[0])
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	w.mustTick()
	if len(w.inbox) != 1 {
		t.Fatalf("%+v", w.runsNow()[0])
	}
	// Nor is an unread task taken back for it
	w.unread["routine morning 2026-12-18"] = true
	delete(w.sessions, "boss-demo")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err, _ := w.tick(); err == nil || w.runsNow()[0].Failed != nil || len(w.unsent) != 0 {
		t.Fatalf("%v %+v, unsent %q", err, w.runsNow()[0], w.unsent)
	}
}

func TestDailyLimit(t *testing.T) {
	w := newWorld(t)
	var body strings.Builder
	for i := range 8 {
		body.WriteString(routineBody(fmt.Sprint("r", i), "daily 09:00"))
	}
	w.define(body.String())
	for i := range 8 {
		w.approve(fmt.Sprint("r", i))
	}
	w.now = warsaw(t, "2026-12-18 09:00")
	w.mustTick()
	w.mustTick()
	if len(w.inbox) != 6 || len(w.warned) != 2 {
		t.Fatalf("%d delivered, %q", len(w.inbox), w.warned)
	}
}

func TestDamagedFilesStopRoutines(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{runsFile, "{"}, {runsFile, "null"},
		{switchFile, "{"}, {switchFile, ""}, {switchFile, "null"}, {switchFile, "{}"}, {switchFile, `{"off":null}`},
		{switchFile, `{"off":false}`}, {switchFile, `{"off":false,"at":null}`},
		{switchFile, `{"off":false,"at":"0001-01-01T00:00:00Z"}`}, {switchFile, `{"at":"2026-12-17T10:00:00Z"}`},
	} {
		w := newWorld(t)
		if err := os.WriteFile(filepath.Join(w.store.StateDir, tc.name), []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		w.now = warsaw(t, "2026-12-18 09:00")
		_, _ = w.tick()
		if err, _ := w.tick(); err == nil || len(w.inbox) != 0 || len(w.warned) != 1 {
			t.Errorf("%s %q: %v, %d delivered, warned %q", tc.name, tc.data, err, len(w.inbox), w.warned)
		}
	}
}

func TestOneTickAtATime(t *testing.T) {
	w := newWorld(t)
	w.now = warsaw(t, "2026-12-18 09:00")
	w.between = func() {
		if err, _ := w.tick(); !errors.Is(err, ErrTickRunning) {
			t.Errorf("second tick: %v", err)
		}
	}
	w.mustTick()
}

func TestSwitchOnRefusesAgents(t *testing.T) {
	w := newWorld(t)
	t.Setenv("CLAUDECODE", "1")
	if err := w.store.TurnOff(); err != nil {
		t.Fatal(err)
	}
	if err := w.store.TurnOn(); err == nil {
		t.Fatal("an agent switched routines on")
	}
}

func TestNext(t *testing.T) {
	d := Definition{Schedule: "Thu 09:00"}
	for at, want := range map[string]string{
		"2026-12-17 08:59": "2026-12-17 09:00",
		"2026-12-17 09:00": "2026-12-24 09:00",
		"2026-12-18 12:00": "2026-12-24 09:00",
	} {
		if got := d.Next(warsaw(t, at)); got != want {
			t.Errorf("%s: %s, want %s", at, got, want)
		}
	}
	// 31 October 2027 has 02:00 to 03:00 twice in Warsaw
	d = Definition{Schedule: "daily 02:30"}
	for at, want := range map[time.Time]string{
		time.Date(2027, 10, 31, 0, 29, 0, 0, time.UTC): "2027-10-31 02:30",
		time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC): "2027-11-01 02:30",
		time.Date(2027, 10, 31, 1, 10, 0, 0, time.UTC): "2027-11-01 02:30",
	} {
		if got := d.Next(at.In(warsaw(t, "2027-10-31 12:00").Location())); got != want {
			t.Errorf("%s: %s, want %s", at, got, want)
		}
	}
}

func TestTrimRuns(t *testing.T) {
	var runs []Run
	for i := range keepRuns + 5 {
		runs = append(runs, Run{Routine: "a", Date: fmt.Sprint(i)}, Run{Routine: "A", Date: fmt.Sprint(i)})
	}
	runs = append(runs, Run{Routine: "b"})
	got := trimRuns(runs)
	if len(got) != keepRuns+1 || got[len(got)-2].Date != fmt.Sprint(keepRuns+4) {
		t.Fatalf("%d kept", len(got))
	}
}

// noAgent drops the marks of an agent session the tests run in.
func noAgent(t *testing.T) {
	t.Helper()
	for _, key := range approvalMarkers {
		t.Setenv(key, "")
	}
}
