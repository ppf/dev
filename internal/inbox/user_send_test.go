package inbox

import (
	"testing"
	"time"
)

func TestUserSendLaneIdempotencyAndProvenance(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-100/default"
	now := time.Unix(1700000000, 0)

	rec, created, err := BeginUserSend(sock, "msg-1", "conv-a", "Please check boss-dev status", "page", now)
	if err != nil || !created || rec.State != UserSendQueued {
		t.Fatalf("BeginUserSend = %+v, %v, %v", rec, created, err)
	}

	// Duplicate client_msg_id with identical text is idempotent; different text conflicts
	again, created2, err := BeginUserSend(sock, "msg-1", "conv-a", "Please check boss-dev status", "page", now.Add(time.Second))
	if err != nil || created2 || again.ClientMsgID != "msg-1" {
		t.Fatalf("duplicate BeginUserSend = %+v, %v, %v", again, created2, err)
	}
	if _, _, err := BeginUserSend(sock, "msg-1", "conv-a", "Different text", "page", now.Add(time.Second)); err != ErrUserSendConflict {
		t.Fatalf("conflicting reuse err = %v, want ErrUserSendConflict", err)
	}

	if err := FinishUserSend(sock, "msg-1", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}

	// TypedGo exclusion: app-originated messages match across normalized markers and conversation scope
	ok, err := IsAppUserSend(sock, "conv-a", "Please   check boss-dev status")
	if err != nil || !ok {
		t.Fatalf("IsAppUserSend = %v, %v; want true", ok, err)
	}
	diffConv, err := IsAppUserSend(sock, "conv-b", "Please check boss-dev status")
	if err != nil || diffConv {
		t.Fatalf("IsAppUserSend(conv-b) = %v, %v; want false", diffConv, err)
	}
	other, err := IsAppUserSend(sock, "conv-a", "Something typed directly in tmux")
	if err != nil || other {
		t.Fatalf("IsAppUserSend(other) = %v, %v; want false", other, err)
	}

	// Image/pasted placeholders normalized identically to typedgo
	if _, _, err := BeginUserSend(sock, "msg-img", "conv-a", "run it [Image #1]", "page", now); err != nil {
		t.Fatal(err)
	}
	if matched, err := IsAppUserSend(sock, "conv-a", "run it"); err != nil || !matched {
		t.Fatalf("normalized image strip match = %v, %v; want true", matched, err)
	}

	// Rolling back a failed unsent draft removes its record cleanly
	if _, _, err := BeginUserSend(sock, "msg-2", "conv-a", "Will be rolled back", "page", now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "msg-2", "", true); err != nil {
		t.Fatal(err)
	}
	removed, err := IsAppUserSend(sock, "conv-a", "Will be rolled back")
	if err != nil || removed {
		t.Fatalf("IsAppUserSend after remove = %v, %v; want false", removed, err)
	}
}
