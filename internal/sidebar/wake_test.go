package sidebar

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestChain(t *testing.T) {
	c := NewChain()
	if c.Due(0) {
		t.Fatal("a tick during Init's refresh started another")
	}
	if again, seq := c.Done(); again || seq != 0 {
		t.Fatalf("Done = %v, %d; want the tick of seq 0", again, seq)
	}
	// A wake replaces the pending tick
	if !c.Wake() {
		t.Fatal("a wake between refreshes didn't refresh")
	}
	if c.Due(0) {
		t.Fatal("the tick a wake replaced refreshed")
	}
	// A wake during that refresh runs another right after it, once
	for range 2 {
		if c.Wake() {
			t.Fatal("a wake during a refresh started a second one")
		}
	}
	if again, _ := c.Done(); !again {
		t.Fatal("the wake during the refresh was lost")
	}
	again, seq := c.Done()
	if again || !c.Due(seq) {
		t.Fatalf("Done = %v, %d: the next tick didn't refresh", again, seq)
	}
}

func TestArmWake(t *testing.T) {
	c, calls := recorder(nil)
	if err := ArmWake(c, "%7"); err != nil {
		t.Fatal(err)
	}
	args := (*calls)[0]
	if want := []string{"set-option", "-p", "-t", "%7", "@dev_wake", "1"}; !slices.Equal(args[:6], want) {
		t.Errorf("args = %q, want %q first", args, want)
	}
	for _, h := range wakeHooks {
		i := slices.Index(args, h+"[83]")
		if i < 0 || args[i-2] != "set-hook" || args[i+1] != wakeCommand {
			t.Errorf("no indexed %s hook in %q", h, args)
		}
	}
	if !strings.Contains(wakeCommand, "kill -WINCH") {
		t.Errorf("wake command %q doesn't send SIGWINCH", wakeCommand)
	}
}

// sleeper is an awake sidebar (a client views its session), with a recorded ArmWake and TO DO read.
func sleeper() (Model, *int, *int) {
	arms, reads := new(int), new(int)
	m := Model{chain: NewChain(), snap: snapshot{current: "app", viewed: true}}
	m.armWake = func() error { *arms++; return nil }
	m.needsLoad = func() ([]NeedList, error) { *reads++; return nil, nil }
	return m, arms, reads
}

// run runs cmd and the commands it batches, leaving out what doesn't return at once (a tick).
func run(cmd tea.Cmd) (msgs []tea.Msg) {
	if cmd == nil {
		return nil
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				msgs = append(msgs, run(c)...)
			}
			return msgs
		}
		return []tea.Msg{msg}
	case <-time.After(200 * time.Millisecond):
		return nil
	}
}

func TestSidebarSleepsWhileHidden(t *testing.T) {
	// The client leaves: the sidebar polls slower, arms the hook, its TO DO chain stops
	m, arms, reads := sleeper()
	next, cmd := m.Update(refreshMsg{snap: snapshot{current: "app", height: 10}, gen: m.gen})
	m = next.(Model)
	run(cmd)
	if !m.asleep() || m.interval() != SleepInterval || *arms != 1 {
		t.Fatalf("hidden: asleep %v, interval %s, arms %d; want asleep, %s, 1", m.asleep(), m.interval(), *arms, SleepInterval)
	}
	if next, cmd := m.Update(needsTickMsg{}); cmd != nil || !next.(Model).needsAsleep {
		t.Fatal("TO DO read while asleep")
	} else {
		m = next.(Model)
	}
	// Still hidden: no second arm
	next, _ = m.Update(tickMsg{seq: m.chain.seq})
	m = next.(Model)
	next, cmd = m.Update(refreshMsg{snap: snapshot{current: "app", height: 10}, gen: m.gen})
	m = next.(Model)
	run(cmd)
	if *arms != 1 {
		t.Errorf("arms = %d while staying asleep, want 1", *arms)
	}

	// The hook's wake: a refresh at once that sees the client, then the fast poll and TO DO read at once
	next, cmd = m.Update(WakeMsg{})
	m = next.(Model)
	if !m.chain.running || cmd == nil {
		t.Fatal("a wake didn't refresh")
	}
	next, cmd = m.Update(refreshMsg{snap: snapshot{current: "app", viewed: true, height: 10}, gen: m.gen})
	m = next.(Model)
	if m.asleep() || m.interval() != pollInterval || m.needsAsleep {
		t.Fatalf("woken: asleep %v, interval %s, TO DO asleep %v", m.asleep(), m.interval(), m.needsAsleep)
	}
	before := *reads
	for _, msg := range run(cmd) {
		if _, ok := msg.(needsMsg); ok && *reads == before+1 {
			return
		}
	}
	t.Errorf("waking didn't read TO DO (reads %d, before %d)", *reads, before)
}

// A failed hook is shown, and the slow poll still finds the client: the fallback.
func TestSidebarWakeHookFails(t *testing.T) {
	m, _, _ := sleeper()
	m.armWake = func() error { return errors.New("no server") }
	next, _ := m.Update(refreshMsg{snap: snapshot{current: "app", width: 80, height: 10}, gen: m.gen})
	next, _ = next.Update(m.arm()())
	m = next.(Model)
	if row := m.bottomRow(); !strings.Contains(row, "wake hook not set") {
		t.Errorf("bottom row %q doesn't say the hook failed", row)
	}
	if !m.chain.Due(m.chain.seq) {
		t.Fatal("the fallback tick didn't refresh")
	}
	// Awake, the warning about hidden refreshes goes
	next, _ = m.Update(refreshMsg{snap: snapshot{current: "app", viewed: true, width: 80, height: 10}, gen: m.gen})
	if row := next.(Model).bottomRow(); strings.Contains(row, "wake hook not set") {
		t.Errorf("awake bottom row %q still warns", row)
	}
}

// An arm that takes looks once more: a client may have switched here before the pane was marked.
func TestSidebarArmedRefreshes(t *testing.T) {
	m, _, _ := sleeper()
	m.chain = Chain{}
	next, cmd := m.Update(wakeArmedMsg{})
	if !next.(Model).chain.running || cmd == nil {
		t.Error("a successful arm didn't refresh")
	}
}

// A failed arm is tried again at each sleeping refresh; the one that takes clears the bottom row.
func TestSidebarWakeArmRetried(t *testing.T) {
	m, arms, _ := sleeper()
	m.armWake = func() error {
		if *arms++; *arms == 1 {
			return errors.New("no server")
		}
		return nil
	}
	for range 3 {
		next, cmd := m.Update(refreshMsg{snap: snapshot{current: "app", width: 80, height: 10}, gen: m.gen})
		m = next.(Model)
		for _, msg := range run(cmd) {
			next, _ = m.Update(msg)
			m = next.(Model)
		}
	}
	if *arms != 2 || m.wakeErr != nil {
		t.Errorf("arms %d, wakeErr %v; want a retry that took, then no more", *arms, m.wakeErr)
	}
}
