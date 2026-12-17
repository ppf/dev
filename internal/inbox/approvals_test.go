package inbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestApprovalLifecycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	store := Handoffs{path: filepath.Join(dir, "handoffs", "srv.json")}
	now := time.Unix(1700000000, 0)
	brief := "Deploy fix X\n\nManager's lines (not the user's words):\ncontract first\n"

	a, err := store.IssueApproval("boss-dev", brief, 42, 1, "page", now)
	if err != nil {
		t.Fatalf("IssueApproval: %v", err)
	}
	if a.ID == "" || a.BriefSHA256 != ExactSum(brief) {
		t.Fatalf("unexpected approval: %+v", a)
	}

	got, ok, err := store.GetApproval(a.ID)
	if err != nil || !ok || got.ID != a.ID {
		t.Fatalf("GetApproval = %+v, %v, %v", got, ok, err)
	}

	// Wrong boss or modified brief must be rejected without consuming
	if _, err := store.ClaimApproval(a.ID, "boss-other", brief, now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "approved for boss-dev") {
		t.Fatalf("wrong boss err = %v", err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-dev", brief+" ", now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "brief changed") {
		t.Fatalf("changed brief err = %v", err)
	}

	// Claim consumes it; Release restores it; second Claim fails as already used
	claimed, err := store.ClaimApproval(a.ID, "boss-dev", brief, now.Add(time.Minute))
	if err != nil || claimed.ConsumedAt == 0 {
		t.Fatalf("ClaimApproval = %+v, %v", claimed, err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-dev", brief, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("second claim err = %v", err)
	}

	if err := store.ReleaseApproval(a.ID); err != nil {
		t.Fatalf("ReleaseApproval: %v", err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-dev", brief, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("reclaim after release: %v", err)
	}

	// Expired approval is refused
	exp, err := store.IssueApproval("boss-dev", brief, 43, 1, "page", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimApproval(exp.ID, "boss-dev", brief, now.Add(ApprovalTTL+time.Second)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired claim err = %v", err)
	}
}

// takePrinted is a hook's Take whose output dev printed (HookPrinted).
func takePrinted(b Box) (Batch, error) {
	bt, err := b.Take()
	return bt, errors.Join(err, b.got(bt.id))
}

func drained(sock, boss string) (notes []Note, err error) {
	p, err := pendingPath(sock, boss)
	if err != nil {
		return nil, err
	}
	return notes, changePending(p, func(all []Note) []Note {
		notes = all
		return nil
	}, nil)
}

func TestPendingNotes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-100/default"
	n1 := Note{Kind: Answered, Key: "answer 7", Text: `#7 "Run migration?" on the phone page: Yes`}
	n2 := AnswerPage(8, "Merge PR?", "Wait")

	if err := AddPendingNote(sock, Manager, n1); err != nil {
		t.Fatal(err)
	}
	if err := AddPendingNote(sock, Manager, n2); err != nil {
		t.Fatal(err)
	}

	notes, err := drained(sock, Manager)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 || notes[0].Text != n1.Text || notes[1].Text != n2.Text {
		t.Fatalf("drained notes = %+v", notes)
	}
	if got, want := notes[0].String(), `you answered #7 "Run migration?" on the phone page: Yes`; got != want {
		t.Errorf("stored answer note = %q, want %q", got, want)
	}
	if other, err := drained(sock, "boss-a"); err != nil || len(other) != 0 {
		t.Fatalf("another boss's = %+v, %v; want none", other, err)
	}
	again, err := drained(sock, Manager)
	if err != nil || len(again) != 0 {
		t.Fatalf("second drain = %+v, %v; want empty", again, err)
	}
}

func TestHookDrainsPendingManagerNotesOnStartupAndResumeWithoutAgentCmd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-101/default"
	off := "off"
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			vals := map[string]string{
				"#{@dev_boss_pane}":    "coordinator",
				"#{session_id}":        "$1",
				"#{session_created}":   "1700000000",
				"#{session_name}":      Manager,
				"#{@dev_herd}":         "1",
				"#{@dev_boss_inbox}":   off,
				"#{socket_path}":       sock,
				"#{window_index}":      "1",
				"#{@dev_boss_handoff}": "",
				"#{@dev_clear_at}":     "",
			}
			fields := strings.Split(fmtStr, tmux.Sep)
			if len(fields) > 1 && fields[len(fields)-1] == "" {
				var row []string
				for _, f := range fields[:len(fields)-1] {
					row = append(row, vals[f])
				}
				return tmux.FormatRow(row...), nil
			}
			return vals[fmtStr], nil
		case "list-panes":
			return "", nil
		}
		return "", nil
	})
	box, err := Open(sock, "$1-1700000000")
	if err != nil {
		t.Fatal(err)
	}

	// startup without @agent_cmd set still drains pending note into Box.
	n1 := AnswerPage(1, "Ship?", "Yes")
	if err := AddPendingNote(sock, Manager, n1); err != nil {
		t.Fatal(err)
	}
	noHint := func(todo.Store) string { return "" }
	start := []byte(`{"hook_event_name":"SessionStart","source":"startup","session_id":"s1"}`)
	// With its inbox off nothing would deliver it: it stays for the next start.
	if _, _, err := BossHookFor(c, "%1", "claude", start, noHint); err != nil {
		t.Fatal(err)
	}
	if bt, err := box.Take(); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("with its inbox off: %+v, %v", bt.Notes, err)
	}
	off = ""
	if _, _, err := BossHookFor(c, "%1", "claude", start, noHint); err != nil {
		t.Fatalf("SessionStart startup err = %v", err)
	}
	bt1, err := takePrinted(box)
	if err != nil || len(bt1.Notes) != 1 || bt1.Notes[0].Text != n1.Text {
		t.Fatalf("startup drained box notes = %+v, %v", bt1.Notes, err)
	}

	// resume also drains pending notes into Box.
	n2 := AnswerPage(2, "Deploy?", "No")
	if err := AddPendingNote(sock, Manager, n2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BossHookFor(c, "%1", "claude", []byte(`{"hook_event_name":"SessionStart","source":"resume","session_id":"s2"}`), noHint); err != nil {
		t.Fatalf("SessionStart resume err = %v", err)
	}
	bt2, err := box.Take()
	if err != nil || len(bt2.Notes) != 1 || bt2.Notes[0].Text != n2.Text {
		t.Fatalf("resume drained box notes = %+v, %v", bt2.Notes, err)
	}
}

// The answer to an ask the user reopened goes from the pending notes, in whichever words it was relayed, others stay.
func TestWithdrawPending(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const sock, boss = "/tmp/tmux-102/default", "boss-a"
	withdraw := func(id int, text string) {
		t.Helper()
		if err := WithdrawPending(sock, boss, id, text); err != nil {
			t.Fatal(err)
		}
	}
	withdraw(4, "Tag it?")
	for _, n := range []Note{Answer(4, "Tag it?", "Tag"), AnswerPage(4, "Tag it?", "Tag"), AnswerVia(4, "Tag it?", "Tag", "picked Tag")} {
		for _, p := range []Note{Answer(5, "Tag it?", "Tag"), n, Answer(4, "Tag", "No")} {
			if err := AddPendingNote(sock, boss, p); err != nil {
				t.Fatal(err)
			}
		}
		withdraw(4, "Tag it?")
		if left, err := drained(sock, boss); err != nil || len(left) != 2 || left[0].Text != `#5 "Tag it?": Tag` || left[1].Text != `#4 "Tag": No` {
			t.Errorf("%q withdrawn: %+v, %v", n.Text, left, err)
		}
	}
	// The last one takes the file along; answered again, only the new answer waits
	for _, answer := range []string{"Tag", "Wait"} {
		withdraw(4, "Tag it?")
		if err := AddPendingNote(sock, boss, Answer(4, "Tag it?", answer)); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := drained(sock, boss); err != nil || len(left) != 1 || left[0].Text != `#4 "Tag it?": Wait` {
		t.Errorf("answered again: %+v, %v", left, err)
	}
}

// A pending file that outlived its drain (dev killed before the remove, or the remove failing) gives its notes once; one
// added since still comes, as do an older dev's, which have no mark.
func TestDrainPendingOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const sock, boss = "/tmp/tmux-103/default", "boss-a"
	box, err := Open(sock, "$1-1")
	if err != nil {
		t.Fatal(err)
	}
	path, err := pendingPath(sock, boss)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	took := func(what, want string) {
		t.Helper()
		if err := (Boss{Name: boss, Box: box, socket: sock}).pull(now); err != nil {
			t.Fatal(err)
		}
		bt, err := takePrinted(box)
		var got []string
		for _, n := range bt.Notes {
			got = append(got, n.Text)
		}
		if strings.Join(got, "|") != want || err != nil {
			t.Errorf("%s: took %q, %v; want %q", what, got, err, want)
		}
	}
	if err := AddPendingNote(sock, boss, Answer(1, "Ship?", "Yes")); err != nil {
		t.Fatal(err)
	}
	stays, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An older dev wrote the inbox since the first drain, leaving out Drained: still queued, it isn't taken again
	if err := (Boss{Name: boss, Box: box, socket: sock}).pull(now); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(path, stays, 0o600), box.update(func(s *state) error {
		s.Drained = nil
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	took("first", `#1 "Ship?": Yes`)
	for range 2 {
		if err := os.WriteFile(path, stays, 0o600); err != nil {
			t.Fatal(err)
		}
		took("the file still there", "")
	}
	if err := os.WriteFile(path, stays, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddPendingNote(sock, boss, Answer(1, "Ship?", "Yes")); err != nil {
		t.Fatal(err)
	}
	took("the same answer given again", `#1 "Ship?": Yes`)
	for range 2 {
		if err := writeJSON(path, []Note{Answer(1, "Ship?", "Yes")}); err != nil {
			t.Fatal(err)
		}
		took("an older dev's", `#1 "Ship?": Yes`)
	}
}

func TestRevokeExactApproval(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/revoke")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a, err := s.IssueApproval("boss-a", "Cache the CI", 1, 1, "", now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.IssueApproval("boss-a", "Cache the CI", 1, 1, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(a.ID, "boss-a", "Cache the CI", now); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.RevokeApproval(a.ID), s.ReleaseApproval(a.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(a.ID, "boss-a", "Cache the CI", now); err == nil {
		t.Error("❌ a revoked approval came back with its failed send")
	}
	if _, err := s.ClaimApproval(other.ID, "boss-a", "Cache the CI", now); err != nil {
		t.Errorf("❌ another card with the same number and brief lost its approval: %v", err)
	}
}

// An interrupted DeliverOnce whose PlaceIf fell back to boss-wide pending on a stale session must still be reported
// Taken=true (and promoted to delivered) so channel settlement never drops the batch or deletes its payload.
func TestTakenFallsThroughToPendingAfterStaleSessionReservation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const sock, boss = "/tmp/tmux-stale-res/default", "boss-a"
	const deliveryID = "channel vitay/orlen-mail batch-1"

	// Create the old session's inbox (without deliveryID) and write a leftover "pending" reservation targeting it.
	if _, err := Open(sock, "$1-100"); err != nil {
		t.Fatal(err)
	}
	p, err := deliveriesPath(sock, boss)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(p, []deliveryRecord{{ID: deliveryID, State: deliveryPending, TargetSession: "$1-100"}}); err != nil {
		t.Fatal(err)
	}
	// Simulate PlaceIf falling back to boss-wide pending queue for a stale recipient.
	if err := AddPendingNote(sock, boss, Note{Kind: Channel, Key: "channel /tmp/b1.json", DeliveryID: deliveryID, Text: "vitay/orlen-mail: 1 new message(s)"}); err != nil {
		t.Fatal(err)
	}

	taken, err := Taken(sock, boss, deliveryID)
	if err != nil || !taken {
		t.Fatalf("Taken = (%v, %v); want (true, nil)", taken, err)
	}
	// Verify the ledger was promoted to delivered so even after pending is cleared, Taken still returns true.
	all, err := readDeliveries(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != deliveryID || all[0].State != deliveryDelivered {
		t.Fatalf("ledger after Taken = %+v; want delivered", all)
	}

	// Negative case: leftover pending reservation proven absent from both old inbox and boss-wide pending -> false + removed.
	const absentID = "channel vitay/orlen-mail batch-absent"
	if err := writeJSON(p, append(all, deliveryRecord{ID: absentID, State: deliveryPending, TargetSession: "$1-100"})); err != nil {
		t.Fatal(err)
	}
	taken, err = Taken(sock, boss, absentID)
	if err != nil || taken {
		t.Fatalf("absent Taken = (%v, %v); want (false, nil)", taken, err)
	}
	all, err = readDeliveries(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != deliveryID {
		t.Fatalf("ledger after absent Taken = %+v; want only %s", all, deliveryID)
	}
}

// Channel and triage delivery records survive ledger trimming past maxBossDeliveries other entries, while those
// remain bounded to maxBossDeliveries.
func TestDeliveriesLedgerKeepsChannelRecordsAcrossTrim(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const sock, boss = "/tmp/tmux-trim/default", "boss-a"
	const chID, triageID = "channel vitay/orlen-mail batch-keep", "triage:tb1:req-1"

	p, err := deliveriesPath(sock, boss)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	records := make([]deliveryRecord, 0, maxBossDeliveries+10)
	records = append(records, deliveryRecord{ID: chID, State: deliveryDelivered}, deliveryRecord{ID: triageID, State: deliveryDelivered})
	for i := range maxBossDeliveries + 5 {
		records = append(records, deliveryRecord{ID: fmt.Sprintf("msg-%d", i), State: deliveryDelivered})
	}
	if err := markDeliveriesDoneLocked(p, records, []string{"msg-final"}); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{chID, triageID} {
		if taken, err := Taken(sock, boss, id); err != nil || !taken {
			t.Fatalf("%s Taken after trim = (%v, %v); want (true, nil)", id, taken, err)
		}
	}
	all, err := readDeliveries(p)
	if err != nil {
		t.Fatal(err)
	}
	nonCh := 0
	for _, r := range all {
		if !r.kept() {
			nonCh++
		}
	}
	if nonCh != maxBossDeliveries {
		t.Fatalf("non-channel records = %d, want %d", nonCh, maxBossDeliveries)
	}
	if takenOld, err := Taken(sock, boss, "msg-0"); err != nil || takenOld {
		t.Fatalf("evicted non-channel msg-0 Taken = (%v, %v); want (false, nil)", takenOld, err)
	}
}

func TestWithBatchApprovalLockRejectsExpired(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-expired/default")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	expired, err := s.IssueApproval("boss-app", "ship v1", 1, 1, "user", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(expired.ID, "boss-app", "ship v1", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	sentAndExpired, err := s.IssueApproval("boss-app", "ship v2", 2, 1, "user", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(sentAndExpired.ID, "boss-app", "ship v2", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if blocked, err := s.WithBatchApprovalLock("boss-app", []string{sentAndExpired.ID}, func() time.Time { return now.Add(2 * time.Second) }, func() (bool, error) {
		return true, nil
	}); err != nil || len(blocked) != 0 {
		t.Fatalf("mark sent: blocked=%+v err=%v", blocked, err)
	}

	called := 0
	atExpiry := time.Unix(expired.ExpiresAt, 0)
	blocked, err := s.WithBatchApprovalLock("boss-app", []string{expired.ID, sentAndExpired.ID}, func() time.Time { return atExpiry }, func() (bool, error) {
		called++
		return true, nil
	})
	if err != nil {
		t.Fatalf("WithBatchApprovalLock: %v", err)
	}
	if called != 0 {
		t.Fatalf("fn called %d times, want 0", called)
	}
	if blocked[expired.ID] != BlockExpired {
		t.Errorf("expired reason = %q, want %q", blocked[expired.ID], BlockExpired)
	}
	if blocked[sentAndExpired.ID] != BlockAlreadySent {
		t.Errorf("sentAndExpired reason = %q, want %q", blocked[sentAndExpired.ID], BlockAlreadySent)
	}

	r := newSureRig(t, agent.Claude)
	bt := Batch{Notes: []Note{
		{Kind: Message, Key: pendingKey("exp"), Text: "ship v1", ApprovalID: expired.ID},
		{Kind: Message, Key: pendingKey("keep"), Text: "regular"},
	}}
	kept, unconfirmed, err := r.boss.dropBlockedApprovals(bt, map[string]ApprovalBlockReason{expired.ID: BlockExpired})
	if err != nil {
		t.Fatalf("dropBlockedApprovals: %v", err)
	}
	if len(unconfirmed) != 0 {
		t.Errorf("BlockExpired emitted unconfirmed reports: %+v", unconfirmed)
	}
	if len(kept.Notes) != 1 || kept.Notes[0].Text != "regular" {
		t.Errorf("kept notes = %+v, want only regular", kept.Notes)
	}
}

func TestWithBatchApprovalLockReadsClockAfterLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-lock-clock/default")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	a, err := s.IssueApproval("boss-app", "ship v1", 1, 1, "user", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(a.ID, "boss-app", "ship v1", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	lock, err := lockPath(s.approvalsPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()

	var mu sync.Mutex
	cur := now.Add(2 * time.Second)
	var lockReleased atomic.Bool
	var clockReadBeforeRelease atomic.Bool
	clockFn := func() time.Time {
		if !lockReleased.Load() {
			clockReadBeforeRelease.Store(true)
		}
		mu.Lock()
		defer mu.Unlock()
		return cur
	}

	type result struct {
		blocked map[string]ApprovalBlockReason
		err     error
	}
	started := make(chan struct{})
	done := make(chan result, 1)
	var fnCalled atomic.Int32
	go func() {
		close(started)
		blocked, err := s.WithBatchApprovalLock("boss-app", []string{a.ID}, clockFn, func() (bool, error) {
			fnCalled.Add(1)
			return true, nil
		})
		done <- result{blocked: blocked, err: err}
	}()
	<-started
	// Give the goroutine a moment to block on flock before advancing the clock.
	time.Sleep(20 * time.Millisecond)

	mu.Lock()
	cur = time.Unix(a.ExpiresAt, 0)
	mu.Unlock()
	lockReleased.Store(true)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	lock = nil

	res := <-done
	if res.err != nil {
		t.Fatalf("WithBatchApprovalLock: %v", res.err)
	}
	if clockReadBeforeRelease.Load() {
		t.Fatal("clock was read before approvals flock was acquired")
	}
	if got := fnCalled.Load(); got != 0 {
		t.Fatalf("fn called %d times after expiry while waiting for lock, want 0", got)
	}
	if res.blocked[a.ID] != BlockExpired {
		t.Fatalf("blocked[%s] = %q, want %q", a.ID, res.blocked[a.ID], BlockExpired)
	}
}

func TestPlaceIfApprovalExpiresBetweenAdmissionAndFlush(t *testing.T) {
	for _, tc := range []struct {
		name          string
		withUnrelated bool
	}{
		{name: "with_unrelated_note", withUnrelated: true},
		{name: "only_expired_note", withUnrelated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSureRig(t, agent.Claude)
			s, err := OpenHandoffs(r.boss.socket)
			if err != nil {
				t.Fatal(err)
			}
			a, err := s.IssueApproval(r.boss.Name, "ship v1", 1, 1, "user", r.now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.ClaimApproval(a.ID, r.boss.Name, "ship v1", r.now.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if tc.withUnrelated {
				r.keep(Note{Kind: Message, Key: "m-other", Text: "unrelated note"})
			}

			var mu sync.Mutex
			cur := r.now.Add(2 * time.Second)
			clk := control.Clock{
				Now: func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					return cur
				},
				Sleep: func(time.Duration) {},
			}

			var sentPayloads []string
			origSocketSend := socketSend
			socketSend = func(_ string, msg string) error {
				sentPayloads = append(sentPayloads, msg)
				return nil
			}
			t.Cleanup(func() { socketSend = origSocketSend })

			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" {
					format := args[len(args)-1]
					switch {
					case strings.Contains(format, "@dev_resume_at"):
						return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
					case strings.Contains(format, "@agent_socket"):
						mu.Lock()
						cur = time.Unix(a.ExpiresAt, 0)
						mu.Unlock()
						return tmux.FormatRow("/tmp/fake-agent.sock", "default"), nil
					case strings.Contains(format, "@agent_state"):
						return tmux.FormatRow("idle", "1", "Claude", "", "", "", "1700000000", ""), nil
					}
				}
				return r.c.Run(args...)
			})

			note := Note{Kind: Message, Key: "m-exp", Text: "approved order", ApprovalID: a.ID}
			f, err := r.boss.PlaceIf(c, clk, note, nil)
			if !errors.Is(err, ErrApprovalExpired) {
				t.Fatalf("PlaceIf err = %v, want ErrApprovalExpired", err)
			}
			if f.Queued {
				t.Fatalf("PlaceIf Fate = %+v, want Queued=false", f)
			}
			st := r.state()
			if tc.withUnrelated {
				if len(sentPayloads) != 1 || !strings.Contains(sentPayloads[0], "unrelated note") || strings.Contains(sentPayloads[0], "approved order") {
					t.Fatalf("socketSend payloads = %v, want only unrelated note", sentPayloads)
				}
				if len(st.Notes) != 0 || st.Held != nil || st.InFlight == nil || len(st.InFlight.Notes) != 1 || st.InFlight.Notes[0].Text != "unrelated note" {
					t.Fatalf("unexpected inbox state: Notes=%+v Held=%+v InFlight=%+v", st.Notes, st.Held, st.InFlight)
				}
			} else {
				if len(sentPayloads) != 0 {
					t.Fatalf("socketSend calls = %d (%v), want 0", len(sentPayloads), sentPayloads)
				}
				if len(st.Notes) != 0 || st.Held != nil || st.InFlight != nil {
					t.Fatalf("inbox not empty after dropping only expired note: Notes=%+v Held=%+v InFlight=%+v", st.Notes, st.Held, st.InFlight)
				}
			}
		})
	}
}
