package inbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestManagerQueuePersistencePermissionsAndIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sockA := "/tmp/tmux-test/server-a"
	sockB := "/tmp/tmux-test/server-b"

	qA, err := OpenManagerQueue(sockA)
	if err != nil {
		t.Fatal(err)
	}
	qB, err := OpenManagerQueue(sockB)
	if err != nil {
		t.Fatal(err)
	}
	if qA.Path() == qB.Path() {
		t.Fatalf("expected isolated queue paths per server key, both = %s", qA.Path())
	}

	now := time.Unix(1700000000, 0)
	off := int64(999)
	dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true, BeforeOffset: &off, PageNonce: "stale-nonce"}
	res1, err := qA.Enqueue("msg-1", "first message", nil, dev, now)
	if err != nil || !res1.Created || res1.Position != 1 || res1.Item.ID == "" {
		t.Fatalf("Enqueue 1 = %+v, %v", res1, err)
	}
	res2, err := qA.Enqueue("msg-2", "second ~/photo.png", nil, dev, now.Add(time.Second))
	if err != nil || !res2.Created || res2.Position != 2 {
		t.Fatalf("Enqueue 2 = %+v, %v", res2, err)
	}

	// File permissions must be 0600.
	info, err := os.Stat(qA.Path())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("queue file perm = %04o, want 0600", perm)
	}

	// Simulate dev serve reload by opening a fresh handle on the same socket.
	reloaded, err := OpenManagerQueue(sockA)
	if err != nil {
		t.Fatal(err)
	}
	items, err := reloaded.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ClientMsgID != "msg-1" || items[1].ClientMsgID != "msg-2" {
		t.Fatalf("reloaded FIFO = %+v", items)
	}
	// Stored device must keep ID/Label/ManagerScope and NEVER persist BeforeOffset or PageNonce.
	if items[0].Device.ID != "pair-1" || items[0].Device.Label != "Phone" || !items[0].Device.ManagerScope ||
		items[0].Device.BeforeOffset != nil || items[0].Device.PageNonce != "" {
		t.Fatalf("stored device = %+v, want clean ID/Label/ManagerScope with nil BeforeOffset & empty PageNonce", items[0].Device)
	}
	// Picture flag must be preserved for parsed image paths in text.
	if items[0].Picture || !items[1].Picture {
		t.Fatalf("picture flags = [%v, %v], want [false, true]", items[0].Picture, items[1].Picture)
	}

	// Server B remains completely isolated (empty).
	itemsB, err := qB.List()
	if err != nil || len(itemsB) != 0 {
		t.Fatalf("isolated server B queue = %+v, %v", itemsB, err)
	}
}

func TestManagerQueueCapAndIdempotency(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-test/cap"
	q, err := OpenManagerQueue(sock)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}

	// Record a completed send in user-sends to test cross-store idempotency.
	if _, _, err := BeginUserSendFull(sock, "sent-1", "conv-1", "already sent", "already sent", []string{"h1"}, "page", dev, now); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(sock, "sent-1", UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}

	// Same client_msg_id & payload as user-sends returns ExistingSend without enqueueing.
	enqSent, err := q.Enqueue("sent-1", "already sent", []ManagerQueueImage{{Path: "/tmp/x.png", Ext: ".png", SHA256: "h1"}}, dev, now)
	if err != nil || enqSent.ExistingSend == nil || enqSent.ExistingSend.State != UserSendDispatched || enqSent.Created {
		t.Fatalf("Enqueue existing user-send = %+v, %v", enqSent, err)
	}
	// Same client_msg_id with different text -> ErrUserSendConflict.
	if _, err := q.Enqueue("sent-1", "different text", []ManagerQueueImage{{Path: "/tmp/x.png", Ext: ".png", SHA256: "h1"}}, dev, now); !errors.Is(err, ErrUserSendConflict) {
		t.Fatalf("Enqueue conflict vs user-sends err = %v, want ErrUserSendConflict", err)
	}
	// Same client_msg_id with different image hashes -> ErrUserSendConflict.
	if _, err := q.Enqueue("sent-1", "already sent", []ManagerQueueImage{{Path: "/tmp/x.png", Ext: ".png", SHA256: "h2"}}, dev, now); !errors.Is(err, ErrUserSendConflict) {
		t.Fatalf("Enqueue image conflict vs user-sends err = %v, want ErrUserSendConflict", err)
	}

	// Fill up to MaxManagerQueue (20).
	for i := 1; i <= MaxManagerQueue; i++ {
		id := "q-msg-" + string(rune('a'+i-1))
		res, err := q.Enqueue(id, "body "+id, nil, dev, now.Add(time.Duration(i)*time.Second))
		if err != nil || !res.Created || res.Position != i {
			t.Fatalf("Enqueue #%d = %+v, %v", i, res, err)
		}
	}

	// Idempotent retry on a queued item succeeds even when the queue is full.
	dup, err := q.Enqueue("q-msg-a", "body q-msg-a", nil, dev, now)
	if err != nil || dup.Created || dup.Position != 1 {
		t.Fatalf("idempotent queued retry = %+v, %v", dup, err)
	}
	// Conflict on a queued item returns ErrUserSendConflict.
	if _, err := q.Enqueue("q-msg-a", "mutated body", nil, dev, now); !errors.Is(err, ErrUserSendConflict) {
		t.Fatalf("queued conflict err = %v, want ErrUserSendConflict", err)
	}
	// 21st distinct item hits hard cap.
	if _, err := q.Enqueue("q-msg-overflow", "overflow", nil, dev, now); !errors.Is(err, ErrManagerQueueFull) {
		t.Fatalf("21st item err = %v, want ErrManagerQueueFull", err)
	}
}

func TestManagerQueueScreenshotCleanupAndPruneProtection(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-test/shots"
	q, err := OpenManagerQueue(sock)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	dev := PageDevice{ID: "pair-1", Label: "Phone", ManagerScope: true}

	// Save two queued messages with images and one unreferenced old screenshot.
	saved1, err := SaveWebPictures("shot-1", []Picture{NewPicture(".png", []byte("\x89PNG-1"))}, now)
	if err != nil {
		t.Fatal(err)
	}
	saved1.Keep()
	saved2, err := SaveWebPictures("shot-2", []Picture{NewPicture(".jpg", []byte("\xff\xd8\xff-2"))}, now)
	if err != nil {
		t.Fatal(err)
	}
	saved2.Keep()
	saved3, err := SaveWebPictures("shot-3", []Picture{NewPicture(".png", []byte("\x89PNG-3"))}, now)
	if err != nil {
		t.Fatal(err)
	}
	saved3.Keep()
	unref, err := SaveWebPictures("unref-old", []Picture{NewPicture(".png", []byte("\x89PNG-old"))}, now)
	if err != nil {
		t.Fatal(err)
	}
	unref.Keep()

	enq1, err := q.Enqueue("shot-1", "img 1", []ManagerQueueImage{{Path: saved1.Paths[0], Ext: ".png", SHA256: "s1", Bytes: 6}}, dev, now)
	if err != nil {
		t.Fatal(err)
	}
	enq2, err := q.Enqueue("shot-2", "img 2", []ManagerQueueImage{{Path: saved2.Paths[0], Ext: ".jpg", SHA256: "s2", Bytes: 5}}, dev, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue("shot-3", "img 3", []ManagerQueueImage{{Path: saved3.Paths[0], Ext: ".png", SHA256: "s3", Bytes: 6}}, dev, now); err != nil {
		t.Fatal(err)
	}

	// Age all files to 10 days old (> keepThreads = 7 days).
	oldTime := now.Add(-10 * 24 * time.Hour)
	for _, p := range []string{saved1.Paths[0], saved2.Paths[0], saved3.Paths[0], unref.Paths[0]} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// PruneScreenshots must delete the unreferenced old screenshot, while protecting all 3 queued screenshots!
	if err := PruneScreenshots(now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unref.Paths[0]); !os.IsNotExist(err) {
		t.Fatalf("unreferenced old screenshot was not pruned: %v", err)
	}
	for _, p := range []string{saved1.Paths[0], saved2.Paths[0], saved3.Paths[0]} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("queued screenshot %s was erroneously pruned: %v", filepath.Base(p), err)
		}
	}

	// Remove(id) immediately deletes attached screenshot file on cancel.
	if _, err := q.Remove(enq1.Item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(saved1.Paths[0]); !os.IsNotExist(err) {
		t.Fatalf("Remove did not immediately delete screenshot %s: %v", saved1.Paths[0], err)
	}
	if _, err := q.Remove("q-missing"); !errors.Is(err, ErrManagerQueueNotFound) {
		t.Fatalf("Remove missing err = %v, want ErrManagerQueueNotFound", err)
	}

	// Consume(id) removes from queue WITHOUT deleting the screenshot (delivered to manager).
	if _, ok, err := q.Consume(enq2.Item.ID); err != nil || !ok {
		t.Fatalf("Consume = %v, %v", ok, err)
	}
	if _, err := os.Stat(saved2.Paths[0]); err != nil {
		t.Fatalf("Consume deleted delivered screenshot: %v", err)
	}
	// Once consumed, PruneScreenshots CAN prune the >7-day file.
	if err := PruneScreenshots(now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(saved2.Paths[0]); !os.IsNotExist(err) {
		t.Fatalf("consumed >7d screenshot was not pruned: %v", err)
	}
	// enq3 is still queued, so its screenshot is still protected.
	if _, err := os.Stat(saved3.Paths[0]); err != nil {
		t.Fatalf("still-queued screenshot 3 was pruned: %v", err)
	}

	// Clear() removes all remaining items and immediately deletes their screenshots.
	n, err := q.Clear()
	if err != nil || n != 1 {
		t.Fatalf("Clear = %d, %v; want 1, nil", n, err)
	}
	if _, err := os.Stat(saved3.Paths[0]); !os.IsNotExist(err) {
		t.Fatalf("Clear did not immediately delete screenshot 3: %v", err)
	}
}
