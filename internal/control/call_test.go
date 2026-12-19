package control

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCallGuardBeforePaste(t *testing.T) {
	rig := &promptRig{statuses: []Status{status("idle", "")}}
	gone := errors.New("owner gone")
	_, err := PromptWaitGuarded(rig.client(), fakeClock(), "%1", "private", time.Second, time.Second, func() { t.Fatal("sent despite guard") }, func() error { return gone })
	if !NotSent(err) || !errors.Is(err, gone) || len(rig.cmds) != 1 || !strings.HasPrefix(rig.cmds[0], "delete-buffer ") {
		t.Fatalf("guard: %v, commands %v", err, rig.cmds)
	}
}
