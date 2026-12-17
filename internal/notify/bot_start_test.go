package notify

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/tmux"
)

func TestNotifyBotStart(t *testing.T) {
	origSend := send
	t.Cleanup(func() { send = origSend })

	var captured [][]string
	send = func(args []string) error {
		captured = append(captured, slices.Clone(args))
		return nil
	}

	// 1. Live boss with bot origin and tmux session -> sends notification with -execute and unique -group.
	liveClient := tmux.NewFake(func(args []string) (string, error) {
		if len(args) >= 3 && args[0] == "show-option" && args[2] == "@dev_notify" {
			return "on\n", nil
		}
		if len(args) >= 3 && args[0] == "show-option" && args[2] == "@dev_notify_activate" {
			return "com.mitchellh.ghostty\n", nil
		}
		if len(args) >= 1 && args[0] == "display-message" {
			return "/tmp/tmux-501/dev-test\n", nil
		}
		return "", nil
	})
	sent, err := BotStart(liveClient, BotStartNotice{
		Project:   "dev",
		ID:        901,
		Title:     "Dodać cache listy sesji",
		By:        "Szef",
		AddedBy:   "bot:Planista",
		Receiver:  "boss-dev",
		RequestID: "req-1",
	})
	if err != nil || !sent {
		t.Fatalf("BotStart live = (%v, %v), want (true, nil)", sent, err)
	}
	if len(captured) != 1 {
		t.Fatalf("captured = %d, want 1", len(captured))
	}
	args := captured[0]
	argVal := func(flag string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag {
				return args[i+1]
			}
		}
		return ""
	}
	if got := argVal("-title"); got != "dev · Szef uruchomił #901" {
		t.Errorf("-title = %q", got)
	}
	if got := argVal("-subtitle"); got != "dodane przez: bot:Planista" {
		t.Errorf("-subtitle = %q", got)
	}
	if got := argVal("-message"); got != "Dodać cache listy sesji" {
		t.Errorf("-message = %q", got)
	}
	if got := argVal("-group"); got != "dev-bot-start-dev-901-req-1" {
		t.Errorf("-group = %q", got)
	}
	if got := argVal("-sound"); got != "default" {
		t.Errorf("-sound = %q", got)
	}
	if got := argVal("-execute"); !strings.Contains(got, "switch-client") || !strings.Contains(got, "=boss-dev:") {
		t.Errorf("-execute = %q", got)
	}
	if got := argVal("-activate"); got != "com.mitchellh.ghostty" {
		t.Errorf("-activate = %q", got)
	}

	// 2. Closed boss, user/boss origin, no tmux server -> still notifies with closed boss subtitle.
	captured = nil
	noServer := tmux.NewFake(func(args []string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running", Err: errors.New("exit 1")}
	})
	sent, err = BotStart(noServer, BotStartNotice{
		Project:    "dev",
		ID:         902,
		Title:      "-leading dash title",
		By:         "Szef",
		AddedBy:    "user/boss",
		BossClosed: true,
		Receiver:   "manager",
		RequestID:  "req-2",
	})
	if err != nil || !sent || len(captured) != 1 {
		t.Fatalf("BotStart closed = (%v, %v, len=%d)", sent, err, len(captured))
	}
	args = captured[0]
	if got := argVal("-subtitle"); got != "dodane przez: użytkownik/boss · boss zamknięty → manager" {
		t.Errorf("-subtitle = %q", got)
	}
	if got := argVal("-message"); got != "leading dash title" {
		t.Errorf("-message = %q, want cleaned leading dash", got)
	}

	// 3. @dev_notify = off -> silent, returns sent=false, err=nil.
	captured = nil
	mutedClient := tmux.NewFake(func(args []string) (string, error) {
		if len(args) >= 3 && args[0] == "show-option" && args[2] == "@dev_notify" {
			return "off\n", nil
		}
		return "", nil
	})
	sent, err = BotStart(mutedClient, BotStartNotice{
		Project:   "dev",
		ID:        903,
		Title:     "Muted",
		By:        "Szef",
		RequestID: "req-3",
	})
	if err != nil || sent || len(captured) != 0 {
		t.Fatalf("BotStart muted = (%v, %v, len=%d), want (false, nil, 0)", sent, err, len(captured))
	}

	// 4. send error surfaces cleanly.
	send = func(args []string) error { return errors.New("notifier failed") }
	sent, err = BotStart(nil, BotStartNotice{Project: "dev", ID: 904, Title: "Fail", By: "Szef", RequestID: "req-4"})
	if err == nil || sent {
		t.Fatalf("BotStart send err = (%v, %v), want (false, err)", sent, err)
	}
}
