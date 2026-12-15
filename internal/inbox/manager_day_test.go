package inbox

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

func TestManagerDayConcurrentClaims(t *testing.T) {
	b := testBox(t)
	b.manager = true
	now := time.Date(2026, 12, 15, 23, 59, 59, 0, time.FixedZone("local", 3600))
	var wg sync.WaitGroup
	winners := make(chan string, 32)
	for range cap(winners) {
		wg.Go(func() {
			p, err := b.claimManagerDay("%1", "fake", now)
			switch {
			case p != "" && err == nil:
				winners <- p
			case p == "" && errors.Is(err, errDayUnconfirmed):
			default:
				t.Errorf("claim %q: %v", p, err)
			}
		})
	}
	wg.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Fatalf("got %d pastes, want one", len(winners))
	}
	prompt := <-winners
	next := now.Add(time.Second)
	p, err := b.claimManagerDay("%1", "fake", next)
	if err != nil || !strings.HasPrefix(p, dayPrefix+"2026-12-16 ") {
		t.Fatalf("next local day: %q, %v", p, err)
	}
	if err := b.receiveDay("%1", "fake", prompt); err != nil {
		t.Fatal(err)
	}
	if p, err := b.claimManagerDay("%1", "fake", now); p != "" || !errors.Is(err, errDayPending) {
		t.Fatalf("yesterday's receipt missing: %q, %v", p, err)
	}
	if p, err := b.claimManagerDay("%1", "fake", next); p != "" || !errors.Is(err, errDayUnconfirmed) {
		t.Fatalf("late receipt acknowledged tomorrow: %q, %v", p, err)
	}
}

func TestManagerDayCrashWindow(t *testing.T) {
	b := testBox(t)
	now := time.Now()
	if p, err := b.claimManagerDay("%1", "fake", now); p != "" || err == nil {
		t.Fatal("project boss claimed manager day")
	}
	b.manager = true
	prompt, err := b.claimManagerDay("%1", "fake", now)
	if err != nil || prompt == "" {
		t.Fatal("missing paste", err)
	}
	// Reopen without any sender state, as after a crash before or just after the paste.
	reopened, err := Open(b.socket, b.session)
	if err != nil {
		t.Fatal(err)
	}
	reopened.manager = true
	other, err := Open(b.socket, "$4")
	if err != nil {
		t.Fatal(err)
	}
	other.manager = true
	wrongServer, err := Open("other", b.session)
	if err != nil {
		t.Fatal(err)
	}
	wrongServer.manager = true
	for _, tc := range []struct {
		box          Box
		pane, prompt string
	}{
		{other, "%1", prompt}, {wrongServer, "%1", prompt}, {reopened, "%2", prompt},
		{reopened, "%1", prompt + " quoted"}, {reopened, "%1", prompt[:len(prompt)-1]},
	} {
		if err := tc.box.receiveDay(tc.pane, "fake", tc.prompt); !errors.Is(err, errDayOwner) {
			t.Fatal(err)
		}
		if p, err := tc.box.claimManagerDay("%9", "fake", now); p != "" || !errors.Is(err, errDayUnconfirmed) {
			t.Fatalf("unproven receipt: %q, %v", p, err)
		}
	}
	for range 2 {
		if err := reopened.receiveDay("%1", "fake", prompt); err != nil {
			t.Fatal(err)
		}
		if p, err := other.claimManagerDay("%9", "fake", now); p != "" || !errors.Is(err, errDayPending) {
			t.Fatalf("after receipt: %q, %v", p, err)
		}
	}
}

func TestManagerDayMixedInbox(t *testing.T) {
	for _, kind := range []string{agent.Claude, agent.Agy, agent.Codex} {
		t.Run(kind, func(t *testing.T) {
			c := dayFixtureFor(t, kind).client
			boss, ok, err := Self(c, "%1")
			if !ok || err != nil {
				t.Fatal("missing manager", err)
			}
			b := boss.Box
			now := time.Now()
			if err := b.Arrived("fictional user question", now); err != nil {
				t.Fatal(err)
			}
			for _, msg := range []string{"first-note", "second-note"} {
				if ok, err := b.Add(Note{Kind: Message, Text: msg, Key: msg}, now); err != nil || !ok {
					t.Fatal(msg, err)
				}
			}
			prompt, err := b.claimManagerDay("%1", "fake", now)
			if err != nil || prompt == "" {
				t.Fatal("missing paste", err)
			}
			var out string
			if kind == agent.Agy {
				out, _, err = AgyBossHook(c, "%1", []byte(`{"hookEventName":"PreInvocation","conversationId":"fake","invocationNum":0,"lastUserInput":"`+prompt+`"}`), nil)
			} else {
				out, _, err = BossHookFor(c, "%1", kind, []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"fake","prompt":"`+prompt+`"}`), noHint)
			}
			if err != nil || strings.Count(out, "first-note") != 1 || strings.Count(out, "second-note") != 1 || strings.Index(out, "first-note") > strings.Index(out, "second-note") {
				t.Fatalf("mixed hook: %s %v", out, err)
			}
			if p, err := b.claimManagerDay("%1", "fake", now); !errors.Is(err, errDayPending) || p != "" {
				t.Fatalf("hook receipt: %q %v", p, err)
			}
			if user, err := b.UserPrompt(); err != nil || user == nil || user.N != 1 || user.Text != "fictional user question" {
				t.Fatalf("changed user provenance: %+v %v", user, err)
			}
			if err := HookPrinted(c, "%1"); err != nil {
				t.Fatal(err)
			}
			if s, err := b.locked(); err != nil || s.Held != nil {
				t.Fatal("unreleased batch", err)
			}
			if batch, err := b.Take(); err != nil || len(batch.Notes) != 0 {
				t.Fatalf("replayed notes: %+v %v", batch, err)
			}
		})
	}
}

func TestManagerDayDamagedState(t *testing.T) {
	b := testBox(t)
	b.manager = true
	now := time.Now()
	prompt, err := b.claimManagerDay("%1", "fake", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, broken := range []string{"{", "{}"} {
		if err := os.WriteFile(b.dayPath(now.Format(time.DateOnly)), []byte(broken), 0600); err != nil {
			t.Fatal(err)
		}
		if err := b.receiveDay("%1", "fake", prompt); err == nil {
			t.Fatal("accepted corrupt state")
		}
		if p, err := b.claimManagerDay("%1", "fake", now); err == nil || p != "" {
			t.Fatal("replaced corrupt state")
		}
	}
}

func TestManagerDayLeavesOtherFlight(t *testing.T) {
	b := testBox(t)
	b.manager = true
	now := time.Now()
	if ok, err := b.Add(Note{Kind: Message, Text: "other batch", Key: "other"}, now); !ok || err != nil {
		t.Fatal(err)
	}
	batch, _, err := b.TakeForSend(now.Add(time.Hour), false)
	if err != nil || len(batch.Notes) != 1 {
		t.Fatal("missing ordinary flight", err)
	}
	p, err := b.claimManagerDay("%1", "fake", now)
	if err != nil || p == "" {
		t.Fatal(err)
	}
	if err := b.receiveDay("%1", "fake", p); err != nil {
		t.Fatal(err)
	}
	s, err := b.locked()
	if err != nil || s.InFlight == nil || s.InFlight.batch().String() != batch.String() {
		t.Fatal("day consumed unrelated flight", err)
	}
	if err := b.Arrived(batch.Message(), now); err != nil {
		t.Fatal(err)
	}
	if s, err := b.locked(); err != nil || s.InFlight != nil {
		t.Fatal("ordinary receipt failed", err)
	}
}
