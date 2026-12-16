package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestPartC_ReopenHandOnReportsAlreadySentAndQueuesStopNote(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-partc-reopen/default"
	now := time.Unix(1700000000, 0)

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.IssueApproval("boss-synth", "ship feature", 7, 1, "page", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-synth", "ship feature", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Complete irreversible paste under approvals lock so SentAt is recorded.
	if err := store.WithApprovalLock(a.ID, "boss-synth", "ship feature", now.Add(2*time.Second), func() (bool, error) {
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Synthetic running boss-synth inbox.
	bossBox, err := inbox.Open(sock, "$2-100")
	if err != nil {
		t.Fatal(err)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			format := args[len(args)-1]
			switch {
			case format == "#{socket_path}":
				return sock + "\n", nil
			case strings.Contains(format, "#{session_id}") && strings.Contains(format, "#{socket_path}"):
				return tmux.FormatRow("$2", "100", "boss-synth", "1", "", sock), nil
			}
		case "has-session":
			return "", nil
		}
		return "", nil
	})

	orig := todo.Item{
		ID:     7,
		Text:   "Hand on to boss-synth: ship feature",
		HandOn: &todo.HandOnSpec{TargetBoss: "boss-synth", Brief: "ship feature", ApprovalID: a.ID},
	}
	st, err := revokeHandOnStatus(c, orig)
	if err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	note := handleReopenedHandOn(c, &warn, orig, st, nil)
	if !strings.Contains(note, "already sent to boss-synth") {
		t.Fatalf("handleReopenedHandOn note = %q, want 'already sent to boss-synth'", note)
	}
	if !strings.Contains(warn.String(), "already sent to boss-synth") {
		t.Fatalf("handleReopenedHandOn warn = %q, want 'already sent to boss-synth'", warn.String())
	}
	bt, err := bossBox.Take()
	if err != nil {
		t.Fatal(err)
	}
	if len(bt.Notes) != 1 || bt.Notes[0].Key != "stop:approval:"+a.ID || !strings.Contains(bt.Notes[0].Text, "already sent") {
		t.Fatalf("boss inbox notes after reopen of sent card = %+v, want stop:approval:%s note", bt.Notes, a.ID)
	}
}

func TestReview1136_Finding2_BlockedApprovalPromptNeverClaimsDelivered(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-r1136-f2/default"
	now := time.Unix(1700000000, 0)

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.IssueApproval("boss-synth", "deploy api", 1, 1, "page", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-synth", "deploy api", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeApproval(a.ID); err != nil {
		t.Fatal(err)
	}

	g := &handOn{
		store:         store,
		approvalID:    a.ID,
		approvalBrief: "deploy api",
		h:             inbox.Handoff{Kind: inbox.KindWork, Boss: "boss-synth", Go: "approval:" + a.ID},
	}

	// Simulate the !wait direct-send error path when WithApprovalLock refuses before paste.
	sent := false
	lockErr := g.store.WithApprovalLock(g.approvalID, "boss-synth", g.approvalBrief, now.Add(2*time.Second), func() (bool, error) {
		sent = true
		return true, nil
	})
	if lockErr == nil || sent {
		t.Fatalf("WithApprovalLock = (err=%v, sent=%v), want ErrApprovalRevoked and sent=false", lockErr, sent)
	}
	// Calling g.reached(lockErr) when sent==false currently falsely claims "the brief reached boss-synth's pane"!
	finalErr := g.directSendError(lockErr, sent)
	if strings.Contains(finalErr.Error(), "brief reached") {
		t.Fatalf("blocked direct send falsely claimed delivery: %v", finalErr)
	}
}
