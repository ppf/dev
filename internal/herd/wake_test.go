package herd

import (
	"errors"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/ppf/dev/internal/sidebar"
)

// runNow runs cmd and the commands it batches, leaving out what doesn't return at once (a tick, a refresh).
func runNow(cmd tea.Cmd) (msgs []tea.Msg) {
	if cmd == nil {
		return nil
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				msgs = append(msgs, runNow(c)...)
			}
			return msgs
		}
		return []tea.Msg{msg}
	case <-time.After(200 * time.Millisecond):
		return nil
	}
}

// Hidden previews poll slower and arm the wake hook once; a wake refreshes at once in place of the pending tick, and
// a refresh that sees a client wakes them.
func TestPreviewsSleepWhileHidden(t *testing.T) {
	m := board4()
	m.chain = sidebar.NewChain()
	arms := 0
	m.armWake = func() error { arms++; return nil }
	hidden := board4().snap
	hidden.visible = false
	for range 2 {
		next, cmd := m.Update(refreshMsg{snap: hidden, inputs: m.inputs})
		m = next.(Model)
		runNow(cmd)
	}
	if !m.asleep || arms != 1 {
		t.Fatalf("hidden twice: asleep %v, arms %d; want asleep, 1", m.asleep, arms)
	}
	next, cmd := m.Update(sidebar.WakeMsg{})
	if m = next.(Model); cmd == nil || m.chain.Due(0) {
		t.Fatal("a wake didn't refresh in place of the pending tick")
	}
	shown := board4().snap
	shown.visible = true
	next, _ = m.Update(refreshMsg{snap: shown, inputs: m.inputs})
	if m = next.(Model); m.asleep {
		t.Fatal("a refresh that sees a client left the previews asleep")
	}
	// A failed refresh keeps the state it had
	m.asleep = true
	next, _ = m.Update(refreshMsg{err: errors.New("boom"), inputs: m.inputs})
	if !next.(Model).asleep {
		t.Error("a failed refresh woke the previews")
	}
}

// Asleep previews tick every sidebar.SleepInterval; a failed arm alerts once, is tried again at each sleeping
// refresh until it takes, and the alert goes then.
func TestPreviewsWakeArmRetried(t *testing.T) {
	m := board4()
	m.chain = sidebar.NewChain()
	fails := 2
	arms := 0
	m.armWake = func() error {
		arms++
		if arms <= fails {
			return errors.New("no server")
		}
		return nil
	}
	if m.interval() != pollInterval {
		t.Fatalf("awake interval %s, want %s", m.interval(), pollInterval)
	}
	hidden := board4().snap
	hidden.visible = false
	alerts := 0
	for range 4 {
		next, cmd := m.Update(refreshMsg{snap: hidden, inputs: m.inputs})
		m = next.(Model)
		for _, msg := range runNow(cmd) {
			was := m.msg.alert
			next, _ = m.Update(msg)
			if m = next.(Model); m.msg.alert && !was {
				alerts++
			}
		}
	}
	if m.interval() != sidebar.SleepInterval {
		t.Errorf("asleep interval %s, want %s", m.interval(), sidebar.SleepInterval)
	}
	if arms != 3 || alerts != 1 || m.wakeErr != nil || m.msg.alert {
		t.Errorf("arms %d, alerts %d, wakeErr %v, alert left %v; want 3 arms (2 failed), 1 alert, taken back", arms, alerts, m.wakeErr, m.msg.alert)
	}
}

// Shown, the previews drop the wake alert: it is about hidden refreshes.
func TestPreviewsAwakeDropWakeAlert(t *testing.T) {
	m := board4()
	m.chain = sidebar.NewChain()
	m.asleep, m.wakeErr, m.msg = true, errors.New("no server"), alert(wakeAlert+"no server")
	shown := board4().snap
	shown.visible = true
	next, _ := m.Update(refreshMsg{snap: shown, inputs: m.inputs})
	if m = next.(Model); m.msg.alert {
		t.Errorf("awake previews still show %q", m.msg.text)
	}
}
