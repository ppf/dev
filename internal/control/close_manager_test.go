package control

import (
	"errors"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/tmux"
)

// CloseBoss scopes @dev_boss_inbox=off and session_attached!=0 refusals to auto-adopted bosses (StartedBy == ""),
// leaving manager-started bosses (StartedBy == "manager") allowed as before.
func TestCloseBossAutoAdoptedGuards(t *testing.T) {
	sentinel := errors.New("reached-free")
	makeFake := func(inboxOff, attached string, errOn string) *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			if args[0] != "display-message" {
				return "", nil
			}
			fmtArg := args[len(args)-1]
			switch fmtArg {
			case "#{session_name}":
				return "manager\n", nil
			case "#{@dev_boss_inbox}":
				if errOn == "inbox" {
					return "", errors.New("tmux inbox error")
				}
				return inboxOff + "\n", nil
			case "#{session_attached}":
				if errOn == "attached" {
					return "", errors.New("tmux attached error")
				}
				return attached + "\n", nil
			}
			return "", nil
		})
	}

	// 1. Auto-adopted boss (StartedBy == "") with @dev_boss_inbox=off -> refused before free.
	a := Agent{Session: "boss-app", Pane: "%2", Boss: true}
	err := CloseBoss(makeFake("off", "0", ""), "%1", a, func() error { return sentinel })
	if err == nil || !strings.Contains(err.Error(), "@dev_boss_inbox=off") {
		t.Errorf("auto-adopted inbox=off: got %v, want @dev_boss_inbox=off error", err)
	}

	// 2. Auto-adopted boss with tmux error reading @dev_boss_inbox -> fail closed.
	err = CloseBoss(makeFake("", "0", "inbox"), "%1", a, func() error { return sentinel })
	if err == nil || !strings.Contains(err.Error(), "tmux inbox error") {
		t.Errorf("auto-adopted inbox error: got %v, want tmux inbox error", err)
	}

	// 3. Auto-adopted boss with attached client -> refused before free.
	err = CloseBoss(makeFake("", "1", ""), "%1", a, func() error { return sentinel })
	if err == nil || !strings.Contains(err.Error(), "client attached") {
		t.Errorf("auto-adopted attached=1: got %v, want client attached error", err)
	}

	// 4. Auto-adopted boss with tmux error reading session_attached -> fail closed.
	err = CloseBoss(makeFake("", "0", "attached"), "%1", a, func() error { return sentinel })
	if err == nil || !strings.Contains(err.Error(), "tmux attached error") {
		t.Errorf("auto-adopted attached error: got %v, want tmux attached error", err)
	}

	// 5. Auto-adopted boss detached and inbox on -> passes guards and reaches free().
	err = CloseBoss(makeFake("", "0", ""), "%1", a, func() error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Errorf("auto-adopted detached: got %v, want sentinel", err)
	}

	// 6. Manager-started boss (StartedBy == "manager") with @dev_boss_inbox=off and attached=1 -> still allowed (reaches free).
	started := Agent{Session: "boss-app", Pane: "%2", Boss: true, StartedBy: "manager"}
	err = CloseBoss(makeFake("off", "1", ""), "%1", started, func() error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Errorf("manager-started boss with inbox=off & attached=1: got %v, want sentinel", err)
	}
}
