package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

func TestPartB_StoppedBeforeDeliveryKeepsFalseStartAndDoesNotUnclaimGo(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-partb-cmd/default"
	now := time.Unix(1700000000, 0)

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	mgrBox, err := inbox.Open(sock, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	typed := inbox.Go{UUID: "msg-uuid-1", Text: "go ship it", Source: inbox.SourceTyped, At: now}
	if err := mgrBox.ClaimGo(typed); err != nil {
		t.Fatal(err)
	}

	h, err := store.ReserveNoCard(inbox.Handoff{
		Kind: inbox.TypedGo, Boss: "boss-synth", Line: "ship it", Go: "go ship it",
		Source: inbox.SourceTyped, MsgUUID: typed.UUID, Session: "$2-100", At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate /stop arriving while handoff is still Pending (before control.Prompt).
	if _, err := inbox.StopHandoff(nil, sock, h.ID, "/stop", now.Add(time.Second)); err != nil {
		t.Fatalf("StopHandoff(%s): %v", h.ID, err)
	}

	g := &handOn{
		store:    store,
		box:      mgrBox,
		typed:    &typed,
		h:        h,
		reserved: true,
	}
	stopped, err := g.stoppedBeforeDelivery()
	if err != nil || !stopped {
		t.Fatalf("stoppedBeforeDelivery() = (%v, %v), want (true, nil)", stopped, err)
	}

	// Verify false-start record is preserved as Pending=false, CancelConfirmed.
	hs, err := store.RecentNoCard(5)
	if err != nil || len(hs) != 1 || hs[0].ID != h.ID || !hs[0].FalseStart || hs[0].Pending || hs[0].CancelState != inbox.CancelConfirmed {
		t.Fatalf("RecentNoCard after stoppedBeforeDelivery = %+v, %v", hs, err)
	}

	// Also verify g.done(false, now) does NOT unclaim the spent user message when stopped.
	if err := g.done(false, now.Add(2*time.Second)); err != nil {
		t.Fatalf("g.done(false): %v", err)
	}
	if err := mgrBox.ClaimGo(typed); err == nil {
		t.Fatal("ClaimGo succeeded after stopped handoff; spent user message must not be unclaimed on /stop")
	}
}

func TestRecheck1138_ReconcileStoppedAfterSendSurfacesErrors(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-recheck1138-err/default"
	now := time.Unix(1700000000, 0)

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.ReserveNoCard(inbox.Handoff{
		Kind: inbox.TypedGo, Boss: "boss-synth", Line: "ship it", Go: "go", Source: inbox.SourceTyped,
		Session: "$2-100", At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inbox.StopHandoff(nil, sock, h.ID, "/stop", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	g := &handOn{store: store, h: h}
	var errOut bytes.Buffer
	// Fake tmux returning an error on socket lookup must surface a warning to errOut instead of silently dropping it.
	c := tmux.NewFake(func([]string) (string, error) {
		return "", errors.New("tmux socket unavailable")
	})
	g.reconcileStoppedAfterSend(c, &errOut, now.Add(2*time.Second))
	if !strings.Contains(errOut.String(), "reconciliation failed") {
		t.Fatalf("reconcileStoppedAfterSend errOut = %q, want warning about reconciliation failure", errOut.String())
	}
}
