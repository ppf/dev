package inbox

import (
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

type dayFixture struct {
	dayTarget
	client         *tmux.Client
	current, draft string
	role, handoff  string
	pastes, enters int
}

func newDayFixture(t *testing.T) *dayFixture {
	return dayFixtureFor(t, agent.Agy)
}
func dayFixtureFor(t *testing.T, kind string) *dayFixture {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	sock := t.TempDir() + "/tmux"
	initID := "fake"
	base := fakeMemoryTmux(sock, Manager, Manager, "coordinator", kind, &initID, nil, nil)
	f := &dayFixture{current: "fake", role: "coordinator"}
	var buffer string
	var mu sync.Mutex
	f.client = tmux.NewFake(func(args []string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch args[0] {
		case "display-message":
			switch args[len(args)-1] {
			case "#{@dev_boss_pane}":
				return f.role + "\n", nil
			case "#{@dev_handoff}":
				return f.handoff + "\n", nil
			case tmux.Format[dayStamp]():
				return tmux.FormatRow(sock, "$1", "100", Manager, f.role, f.current, ""), nil
			case tmux.Format[control.Status]():
				return tmux.FormatRow(kind, "idle", kind, "", "", "123", f.current, ""), nil
			case tmux.Format[resumeView]():
				return tmux.FormatRow("", "", "", "", "", "", "", "", "", "1"), nil
			}
		case "capture-pane":
			rule := strings.Repeat("─", 40)
			prompt := "> "
			if kind == agent.Claude {
				prompt = "❯ "
			}
			return rule + "\n" + prompt + f.draft + "\n" + rule + "\n? for shortcuts\n", nil
		case "set-buffer":
			buffer = args[len(args)-1]
			return "", nil
		case "if-shell":
			if strings.Contains(strings.Join(args, " "), "paste-buffer") {
				f.pastes++
				f.draft = buffer
			} else {
				f.enters++
				f.draft = ""
			}
			return "sent", nil
		}
		return base.Run(args...)
	})
	boss, ok, err := Self(f.client, "%1")
	if err != nil || !ok {
		t.Fatal("fixture", err)
	}
	f.dayTarget = dayTarget{boss, "%1", "fake"}
	return f
}

func TestManagerDayRefusesUnsafeDelivery(t *testing.T) {
	for _, scenario := range []string{"old owner", "draft", "ordinary note", "owner after paste", "draft after paste", "midnight"} {
		t.Run(scenario, func(t *testing.T) {
			f := newDayFixture(t)
			now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.Local)
			clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
			want := 0
			switch scenario {
			case "old owner":
				f.current = "other"
			case "draft":
				f.draft = "unsubmitted"
			case "ordinary note":
				if ok, err := f.boss.Box.Add(Note{Kind: Message, Text: "urgent"}, now); err != nil || !ok {
					t.Fatal(err)
				}
			case "owner after paste":
				want = 1
				clk.Sleep = func(time.Duration) { f.current = "other" }
			case "draft after paste":
				want = 1
				clk.Sleep = func(time.Duration) { f.draft += " extra" }
			case "midnight":
				want = 1
				clk.Sleep = func(time.Duration) { now = now.AddDate(0, 0, 1) }
			}
			sent, err := f.deliver(f.client, clk)
			if sent || err == nil || f.pastes != want || f.enters != 0 || errors.Is(err, errDayUnconfirmed) != (want == 1) {
				t.Fatalf("submitted %v, %d pastes, %d enters: %v", sent, f.pastes, f.enters, err)
			}
			if scenario == "ordinary note" {
				if bt, err := f.boss.Box.Take(); err != nil || len(bt.Notes) != 1 || bt.Notes[0].Text != "urgent" {
					t.Fatal("lost note", err)
				}
			}
		})
	}
}

func TestManagerDayConcurrentDispatchAndEffect(t *testing.T) {
	f := newDayFixture(t)
	now := time.Now()
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	var wg sync.WaitGroup
	var submitted, effects atomic.Int32
	for range 8 {
		wg.Go(func() {
			sent, err := f.deliver(f.client, clk)
			if sent && err == nil {
				submitted.Add(1)
			} else if !errors.Is(err, errDayBusy) && !errors.Is(err, errDayUnconfirmed) {
				t.Errorf("submit: %v", err)
			}
		})
	}
	wg.Wait()
	if submitted.Load() != 1 || f.pastes != 1 || f.enters != 1 {
		t.Fatalf("submitted %d, pasted %d, entered %d", submitted.Load(), f.pastes, f.enters)
	}
	b := f.boss.Box
	date := now.Format(time.DateOnly)
	rec, err := readDay(b.dayPath(date), date)
	if err != nil {
		t.Fatal(err)
	}
	p := rec.prompt()
	do := func() error { effects.Add(1); return nil }
	if err := b.receiveDay("%1", "another-conversation", p); !errors.Is(err, errDayOwner) {
		t.Fatal(err)
	}
	if err := f.runEffect(f.client, now, p, do); !errors.Is(err, errDayUnconfirmed) {
		t.Fatal("wrong receipt", err)
	}
	if err := b.receiveDay("%1", "fake", p); err != nil {
		t.Fatal(err)
	}
	f.current = "other"
	if err := f.runEffect(f.client, now, p, do); !errors.Is(err, errDayOwner) {
		t.Fatal("stale owner", err)
	}
	f.current = "fake"
	for range 8 {
		wg.Go(func() {
			if err := f.runEffect(f.client, now, p, do); err != nil && !errors.Is(err, errDayDone) && !errors.Is(err, errDayEffectUnknown) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	rec, err = readDay(b.dayPath(date), date)
	if err != nil || rec.Effect != "done" || effects.Load() != 1 {
		t.Fatalf("completion %s effects %d: %v", rec.Effect, effects.Load(), err)
	}
}

func TestManagerDayUncertainEffect(t *testing.T) {
	f := newDayFixture(t)
	now := time.Now()
	b := f.boss.Box
	p, err := b.claimManagerDay("%1", "fake", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.receiveDay("%1", "fake", p); err != nil {
		t.Fatal(err)
	}
	calls := 0
	for range 2 {
		err := f.runEffect(f.client, now, p, func() error { calls++; return errors.New("lost result") })
		if !errors.Is(err, errDayEffectUnknown) {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("effects %d", calls)
	}
	if p, err := b.claimManagerDay("%1", "fake", now); p != "" || !errors.Is(err, errDayEffectUnknown) {
		t.Fatal("blind retry", err)
	}
}

func TestManagerDayHookCrashBeforePrint(t *testing.T) {
	c := dayFixtureFor(t, agent.Claude).client
	boss, ok, err := Self(c, "%1")
	if !ok || err != nil {
		t.Fatal(err)
	}
	b := boss.Box
	now := time.Now()
	p, err := b.claimManagerDay("%1", "fake", now)
	if err != nil {
		t.Fatal(err)
	}
	if added, err := b.Add(Note{Kind: Message, Text: "other"}, now); !added || err != nil {
		t.Fatal(err)
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fake","prompt":"`+p+`"}`), noHint)
	if err != nil || !strings.Contains(out, "other") {
		t.Fatal(err)
	}
	if restored, err := b.unhold(); !restored || err != nil {
		t.Fatal("unprinted note lost", err)
	}
	bt, err := b.Take()
	if err != nil || len(bt.Notes) != 1 || bt.Notes[0].Text != "other" {
		t.Fatal("restored wrong batch", err)
	}
	if p, err := b.claimManagerDay("%1", "fake", now); !errors.Is(err, errDayPending) || p != "" {
		t.Fatal("replayed day", err)
	}
}

func TestManagerDayStaleHandoff(t *testing.T) {
	for _, held := range []bool{false, true} {
		f := newDayFixture(t)
		until := time.Now().Add(-time.Hour)
		if held {
			until = time.Now().Add(time.Hour)
		}
		f.handoff = ClearValue("fake", "fixture path", until)
		sent, err := f.deliver(f.client, control.RealClock)
		if held && (!errors.Is(err, errDayBusy) || sent) || !held && (err != nil || !sent) {
			t.Fatalf("held=%v sent=%v: %v", held, sent, err)
		}
	}
}

func TestManagerDayFailedHold(t *testing.T) {
	f := newDayFixture(t)
	b := f.boss.Box
	if ok, err := b.Add(Note{Kind: Message, Text: "queued"}, time.Now()); !ok || err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b.path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if bt, err := f.takeWithDay(f.client, b); err == nil || len(bt.Notes) != 0 {
		t.Fatal("would print uncommitted hold", bt, err)
	}
	if s, err := b.locked(); err != nil || len(s.Notes) != 1 || s.Held != nil {
		t.Fatal("lost queue", err)
	}
}

func TestManagerDayRefusesInvalidEffect(t *testing.T) {
	f := newDayFixture(t)
	now := time.Now()
	b := f.boss.Box
	p, err := b.claimManagerDay("%1", "fake", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.receiveDay("%1", "fake", p); err != nil {
		t.Fatal(err)
	}
	do := func() error { t.Error("unexpected effect"); return nil }
	f.role = "previews"
	if err := f.runEffect(f.client, now, p, do); !errors.Is(err, errDayOwner) {
		t.Errorf("lost role: %v", err)
	}
	f.role = "coordinator"
	path := b.dayPath(now.Format(time.DateOnly))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data := strings.Replace(string(raw), `"effect":"pending"`, `"effect":null`, 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.runEffect(f.client, now, p, do); err == nil {
		t.Fatal("accepted null effect")
	}
}

func TestManagerDayLateHookLeavesNewOwnersNotes(t *testing.T) {
	for _, kind := range []string{"agy", "claude", "agy-switch", "claude-switch", "agy-take", "claude-take"} {
		t.Run(kind, func(t *testing.T) {
			f := dayFixtureFor(t, strings.Split(kind, "-")[0])
			now := time.Now()
			b := f.boss.Box
			p, err := b.claimManagerDay("%1", "fake", now)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(kind, "-") {
				original := f.client
				f.client = tmux.NewFake(func(args []string) (string, error) {
					format := args[len(args)-1]
					if (strings.HasSuffix(kind, "-switch") && format == "#{@dev_handoff}") || (strings.HasSuffix(kind, "-take") && format == tmux.Format[dayStamp]()) {
						f.current = "other"
					}
					return original.Run(args...)
				})
			} else {
				f.current = "other"
			}
			if ok, err := b.Add(Note{Kind: Message, Text: "new-owner-note"}, now); err != nil || !ok {
				t.Fatal(err)
			}
			var out string
			if strings.HasPrefix(kind, "agy") {
				out, _, err = AgyBossHook(f.client, "%1", []byte(`{"hookEventName":"PreInvocation","conversationId":"fake","invocationNum":0,"lastUserInput":"`+p+`"}`), nil)
			} else {
				out, _, err = BossHook(f.client, "%1", []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fake","prompt":"`+p+`"}`), noHint)
			}
			if strings.HasSuffix(kind, "-take") && !strings.Contains(out, "Do not repeat") {
				t.Fatal("missing reconciliation warning", out)
			}
			if strings.Contains(out, "Morning review") || strings.Contains(out, "new-owner-note") || !errors.Is(err, errDayOwner) {
				t.Fatal("late hook reached new owner's inbox", err)
			}
			date := now.Format(time.DateOnly)
			d, err := readDay(b.dayPath(date), date)
			if err != nil || !d.Received || d.Effect != "pending" {
				t.Fatal("late receipt must not complete the effect", err)
			}
			s, err := b.locked()
			if err != nil || s.Held != nil || len(s.Notes) != 1 || s.Notes[0].Text != "new-owner-note" {
				t.Fatal("stale hook took new note", err)
			}
		})
	}
}

func TestManagerDaySerializesOrdinaryDelivery(t *testing.T) {
	f := newDayFixture(t)
	now := time.Now()
	b := f.boss.Box
	ordinary := make(chan error, 1)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {
		if ok, err := b.Add(Note{Kind: Message, Text: "during-paste"}, now.Add(-time.Hour)); err != nil || !ok {
			t.Fatal(err)
		}
		go func() {
			collecting, lookup, err := deliver(f.client, control.RealClock, f.boss)
			if !collecting {
				t.Error("ordinary delivery not deferred")
			}
			ordinary <- errors.Join(lookup, err)
		}()
		select {
		case err := <-ordinary:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("ordinary delivery stuck")
		}
	}}
	if sent, err := f.deliver(f.client, clk); err != nil || !sent {
		t.Fatal(sent, err)
	}
	date := now.Format(time.DateOnly)
	rec, err := readDay(b.dayPath(date), date)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := AgyBossHook(f.client, "%1", []byte(`{"hookEventName":"PreInvocation","conversationId":"fake","invocationNum":0,"lastUserInput":"`+rec.prompt()+`"}`), nil)
	if err != nil || strings.Count(out, "during-paste") != 1 {
		t.Fatal("missing or duplicate ordinary message", err)
	}
	if err := HookPrinted(f.client, "%1"); err != nil {
		t.Fatal(err)
	}
	s, err := b.locked()
	if err != nil || s.Held != nil || len(s.Notes) != 0 || s.InFlight != nil {
		t.Fatal("ordinary message still pending", err)
	}
}

// Synthetic effect only. Real manager outcomes cannot be inferred from a hook return.
func (t dayTarget) runEffect(c *tmux.Client, now time.Time, prompt string, effect func() error) error {
	b := t.boss.Box
	date := now.Format(time.DateOnly)
	path := b.dayPath(date)
	advance := func(from, to string) error {
		lock, err := lockPath(path)
		if err != nil {
			return err
		}
		defer lock.Close()
		d, err := readDay(path, date)
		if err != nil {
			return err
		}
		if !d.matches(b, t.pane, t.conversation, prompt) {
			return errDayOwner
		}
		if !d.Received {
			return errDayUnconfirmed
		}
		if d.Effect == "done" {
			return errDayDone
		}
		if d.Effect != from {
			return errDayEffectUnknown
		}
		d.Effect = to
		return writeDurableJSON(path, d)
	}
	if err := t.boss.underActivity(func() error {
		if _, err := t.checkOwner(c); err != nil {
			return err
		}
		return advance("pending", "started")
	}); err != nil {
		return err
	}
	if err := effect(); err != nil {
		return errors.Join(errDayEffectUnknown, err)
	}
	if err := advance("started", "done"); err != nil {
		return errors.Join(errDayEffectUnknown, err)
	}
	return nil
}
