package channels

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestChannelStateOnceOnlyAndDailyLimit(t *testing.T) {
	cs := &ChannelState{}
	day1 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	// Unseen IDs are pending until MarkDelivered is called.
	if got := cs.PendingIDs("a", []string{"<m1@orlen.pl>", "<m1@orlen.pl>", "<m2@orlen.pl>"}); !reflect.DeepEqual(got, []string{"<m1@orlen.pl>", "<m2@orlen.pl>"}) {
		t.Fatalf("PendingIDs = %v", got)
	}
	if cs.IsSeen("<m1@orlen.pl>") {
		t.Fatal("m1 must not be marked seen before delivery confirmation")
	}

	// Simulate 6 deliveries on day1 (hits DailyLimit = 6).
	for i := 1; i <= DailyLimit; i++ {
		if !cs.CanDeliverToday(day1) {
			t.Fatalf("delivery %d: expected CanDeliverToday=true", i)
		}
		id := fmt.Sprintf("<m%d@orlen.pl>", i)
		cs.MarkDelivered([]string{id}, day1.Add(time.Duration(i)*time.Minute))
	}
	if cs.DailyUsed(day1) != DailyLimit || cs.DailyRemaining(day1) != 0 || cs.CanDeliverToday(day1) {
		t.Fatalf("after 6 deliveries: used=%d rem=%d can=%v", cs.DailyUsed(day1), cs.DailyRemaining(day1), cs.CanDeliverToday(day1))
	}

	// Already-delivered IDs are filtered out on repeat polls.
	if got := cs.FilterUnseen([]string{"<m1@orlen.pl>", "<m7@orlen.pl>"}); !reflect.DeepEqual(got, []string{"<m7@orlen.pl>"}) {
		t.Fatalf("FilterUnseen = %v, want [<m7@orlen.pl>]", got)
	}

	// 7th and 8th messages hit daily cap: queued without loss, warning emitted ONCE per day.
	cs.Queue("a", []string{"<m7@orlen.pl>"})
	if warn := cs.RecordDailyCapHit(day1.Add(time.Hour)); !warn {
		t.Fatal("first daily cap hit should emit warning")
	}
	cs.Queue("a", []string{"<m7@orlen.pl>", "<m8@orlen.pl>"})
	if warn := cs.RecordDailyCapHit(day1.Add(2 * time.Hour)); warn {
		t.Fatal("second daily cap hit same day should suppress warning")
	}
	if !reflect.DeepEqual(cs.Queued["a"], []string{"<m7@orlen.pl>", "<m8@orlen.pl>"}) {
		t.Fatalf("Queued = %v", cs.Queued)
	}

	// Next day: daily limit resets, queued IDs drain together with newly discovered IDs.
	day2 := day1.Add(24 * time.Hour)
	if !cs.CanDeliverToday(day2) || cs.DailyRemaining(day2) != DailyLimit {
		t.Fatalf("day2 remaining = %d, want %d", cs.DailyRemaining(day2), DailyLimit)
	}
	batch := cs.PendingIDs("a", []string{"<m9@orlen.pl>"})
	wantBatch := []string{"<m7@orlen.pl>", "<m8@orlen.pl>", "<m9@orlen.pl>"}
	if !reflect.DeepEqual(batch, wantBatch) {
		t.Fatalf("day2 PendingIDs = %v, want %v", batch, wantBatch)
	}
	cs.MarkDelivered(batch, day2)
	if cs.QueuedCount() != 0 {
		t.Fatalf("queue not drained: %v", cs.Queued)
	}
	if cs.DailyUsed(day2) != 1 {
		t.Fatalf("day2 DailyUsed = %d, want 1", cs.DailyUsed(day2))
	}
	for _, id := range wantBatch {
		if !cs.IsSeen(id) {
			t.Errorf("%s not marked seen after delivery", id)
		}
	}
}

func TestChannelStateDurableDedupNoPrematureEviction(t *testing.T) {
	// Regression test for Blocker 3: acknowledging a 5,001-ID batch or aging past 90 days
	// must NOT evict seen IDs and requeue delivered messages on the next identical scan.
	const count = 5001
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("<msg-%05d@orlen.pl>", i)
	}

	tmp := t.TempDir()
	store := NewStateStore(filepath.Join(tmp, "channels", "state.json"))
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	if err := store.Update(func(sf *StateFile) error {
		cs := sf.Ensure("vitay", "orlen-mail")
		cs.MarkDelivered(ids, t0)
		return nil
	}); err != nil {
		t.Fatalf("Update 5001 IDs: %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load 5001 IDs: %v", err)
	}
	cs := loaded.Get("vitay", "orlen-mail")
	if got := cs.PendingIDs("a", ids); len(got) != 0 {
		t.Fatalf("requeued %d IDs immediately after 5001-ID batch delivery", len(got))
	}
	if got := cs.FilterUnseen(ids); len(got) != 0 {
		t.Fatalf("FilterUnseen returned %d IDs after 5001-ID batch delivery", len(got))
	}

	// A year later, previously delivered IDs are still retained until explicitly pruned.
	t1 := t0.Add(365 * 24 * time.Hour)
	cs.MarkDelivered([]string{"<newer@orlen.pl>"}, t1)
	if !cs.IsSeen(ids[0]) || len(cs.PendingIDs("a", []string{ids[0]})) != 0 {
		t.Fatal("older delivered ID was evicted and rediscovered")
	}

	// Explicit PruneSeenOlderThan removes entries older than cutoff when a driver's boundary allows it.
	cs.PruneSeenOlderThan(t1.Add(-24 * time.Hour))
	if cs.IsSeen(ids[0]) {
		t.Error("PruneSeenOlderThan did not prune old ID")
	}
	if !cs.IsSeen("<newer@orlen.pl>") {
		t.Error("PruneSeenOlderThan pruned fresh ID")
	}
}

func TestChannelStateSingleWarningAndSanitizedDiagnostics(t *testing.T) {
	cs := &ChannelState{}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// 3 consecutive mail_closed failures -> warn ONLY once.
	if !cs.RecordFailure(StatusMailClosed, 1, now) {
		t.Fatal("first mail_closed should warn")
	}
	if cs.RecordFailure(StatusMailClosed, 1, now.Add(time.Minute)) {
		t.Fatal("second mail_closed should NOT warn again")
	}
	if cs.RecordFailure(StatusMailClosed, 1, now.Add(2*time.Minute)) {
		t.Fatal("third mail_closed should NOT warn again")
	}
	if cs.ConsecutiveErrors != 3 || cs.WarnedStatus != StatusMailClosed || cs.LastError != StatusSummary(StatusMailClosed) {
		t.Fatalf("unexpected error state: consecutive=%d warned=%q lastErr=%q", cs.ConsecutiveErrors, cs.WarnedStatus, cs.LastError)
	}

	// Transition to a different error status warns once (with minConsecutive=2 for wake-race protection).
	if cs.RecordFailure(StatusAccountErr, 2, now.Add(3*time.Minute)) {
		t.Fatal("first account_unavailable with minConsecutive=2 should not warn yet")
	}
	if !cs.RecordFailure(StatusAccountErr, 2, now.Add(4*time.Minute)) {
		t.Fatal("second account_unavailable with minConsecutive=2 should warn")
	}
	if cs.RecordFailure(StatusAccountErr, 2, now.Add(5*time.Minute)) {
		t.Fatal("third account_unavailable should suppress duplicate warning")
	}

	// Recovery clears warned state, so a future outage warns once again.
	cs.RecordSuccess(now.Add(6 * time.Minute))
	if cs.LastStatus != StatusOK || cs.WarnedStatus != "" || cs.ConsecutiveErrors != 0 || cs.LastError != "" {
		t.Fatalf("RecordSuccess did not clear error state: %+v", cs)
	}
	if !cs.RecordFailure(StatusMailClosed, 1, now.Add(7*time.Minute)) {
		t.Fatal("mail_closed after recovery should warn once again")
	}

	// Regression test for Should-Fix 5: arbitrary diagnostic text passed as status is collapsed
	// to StatusError + fixed summary and never persisted verbatim.
	syntheticLeak := "Subject: Confidential Contract from boss@orlen.pl"
	cs.RecordFailure(syntheticLeak, 1, now.Add(8*time.Minute))
	if cs.LastStatus != StatusError || cs.LastError != StatusSummary(StatusError) {
		t.Fatalf("arbitrary status was not normalized: status=%q err=%q", cs.LastStatus, cs.LastError)
	}
	if strings.Contains(cs.LastStatus, "Confidential") || strings.Contains(cs.LastError, "Confidential") {
		t.Fatal("arbitrary diagnostic leaked into durable state fields")
	}
}

func TestChannelStateDue(t *testing.T) {
	cs := &ChannelState{}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	if !cs.Due(30, now) {
		t.Fatal("never-checked channel should be due")
	}
	cs.RecordSuccess(now)
	if cs.Due(30, now.Add(29*time.Minute)) {
		t.Fatal("29m elapsed should not be due for 30m interval")
	}
	if !cs.Due(30, now.Add(30*time.Minute)) {
		t.Fatal("30m elapsed should be due for 30m interval")
	}
}

func TestStateStorePersistencePermissionsPrivacyAndSymlinks(t *testing.T) {
	tmp := t.TempDir()
	statePath := filepath.Join(tmp, "channels", "state.json")
	store := NewStateStore(statePath)

	// Missing file returns empty state without error.
	sf, err := store.Load()
	if err != nil || sf.Get("vitay", "orlen-mail") != nil {
		t.Fatalf("Load missing = %+v, %v", sf, err)
	}

	now := time.Date(2026, 12, 8, 18, 30, 0, 0, time.UTC)
	if err := store.Update(func(sf *StateFile) error {
		cs := sf.Ensure("vitay", "orlen-mail")
		cs.RecordSuccess(now)
		cs.MarkDelivered([]string{"<abc-123@orlen.pl>"}, now)
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// Verify permissions: 0700 dir, 0600 file.
	if info, err := os.Stat(filepath.Dir(statePath)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("dir perm = %v, %v; want 0700", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(statePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("state.json perm = %v, %v; want 0600", info.Mode().Perm(), err)
	}

	// Privacy check: raw JSON never contains subject, sender, or body keys.
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	lower := strings.ToLower(string(raw))
	for _, forbidden := range []string{"subject", "sender", "body", "from", "content"} {
		if strings.Contains(lower, `"`+forbidden+`"`) {
			t.Errorf("state.json must never store %q:\n%s", forbidden, string(raw))
		}
	}

	// Reload verifies round-trip.
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load after save: %v", err)
	}
	cs := loaded.Get("vitay", "orlen-mail")
	if cs == nil || !cs.IsSeen("<abc-123@orlen.pl>") || cs.DailyUsed(now) != 1 || cs.LastStatus != StatusOK {
		t.Fatalf("reloaded state = %+v", cs)
	}

	// Corrupt JSON fails cleanly with ErrState.
	if err := os.WriteFile(statePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrState) {
		t.Fatalf("corrupt Load err = %v, want ErrState", err)
	}

	// Symlink state.json is refused.
	symDir := filepath.Join(t.TempDir(), "channels")
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(symDir, "other.json")
	if err := os.WriteFile(target, []byte(`{"projects":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	symPath := filepath.Join(symDir, "state.json")
	if err := os.Symlink(target, symPath); err != nil {
		t.Fatal(err)
	}
	symStore := NewStateStore(symPath)
	if _, err := symStore.Load(); !errors.Is(err, ErrState) {
		t.Fatalf("symlink Load err = %v, want ErrState", err)
	}
	if err := symStore.Save(NewStateFile()); !errors.Is(err, ErrState) {
		t.Fatalf("symlink Save err = %v, want ErrState", err)
	}
}
