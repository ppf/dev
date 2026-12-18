package bossclear

import (
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/todo"
)

// One clear at a time per boss; one whose process is gone without an end reads as failed, not as running.
func TestLockAndStatus(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if s, err := ReadStatus("manager"); s != nil || err != nil {
		t.Fatalf("none yet: %+v, %v", s, err)
	}
	lock, err := Lock("manager")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_700_000_000, 0)
	if err := Begin(Boss{Pane: Pane{Session: "manager"}, Conversation: "s0"}, 7, now); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock("manager"); !errors.Is(err, ErrRunning) {
		t.Errorf("a second lock = %v, want ErrRunning", err)
	}
	if _, err := Lock("boss-a"); err != nil {
		t.Errorf("another boss's lock = %v", err)
	}
	if s, err := ReadStatus("manager"); err != nil || s.State != Running || s.Step != StepCheck || s.Offer != 7 {
		t.Errorf("begun = %+v, %v", s, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadStatus("manager"); err != nil || s.State != Failed || !s.Kept() || !strings.Contains(s.Reason, "its process is gone") || !strings.Contains(s.Reason, "clear.log") {
		t.Errorf("its process gone = %+v, %v", s, err)
	}
	// Readers don't take each other for a clear
	reader, err := tryLock("manager", syscall.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := ReadStatus("manager"); err != nil || s.State != Failed {
		t.Errorf("beside another reader = %+v, %v", s, err)
	}
	_ = reader.Close()
	// Nor does the next clear's lock make the dead one read as running
	next, err := Lock("manager")
	if err != nil {
		t.Fatal(err)
	}
	if s, err := ReadStatus("manager"); err != nil || s.State != Failed {
		t.Errorf("under the next clear's lock = %+v, %v", s, err)
	}
	if err := Fail("manager", errors.New("no such boss"), now); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadStatus("manager"); err != nil || s.State != Failed || s.Reason != "no such boss" || s.Conversation != "s0" {
		t.Errorf("failed before its run = %+v, %v", s, err)
	}
	_ = next.Close()
}

// A lock handed down is that boss's own clear lock, nothing else.
func TestInherited(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	other, err := Lock("boss-a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if _, err := Lock("manager"); err != nil {
		t.Fatal(err)
	}
	// Inherited owns the descriptor it gets: other's own, closed twice, could close a later test's file
	fd, err := syscall.Dup(int(other.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Inherited("manager", uintptr(fd)); err == nil || !strings.Contains(err.Error(), "isn't") {
		t.Errorf("another file's descriptor = %v, want it refused", err)
	}
}

// The page names every reason in its own words, never --force.
func TestPageReasons(t *testing.T) {
	b := Boss{Pane: Pane{Session: "manager", State: agent.Idle, Wait: "until 15:30 · CI", Resume: true}, IsBoss: true, Conversation: "s0", Queued: true, Context: pct(12)}
	workers := []Pane{{Session: "boss-a", State: agent.Working}, {Session: "boss-b"}, {Session: "boss-c", State: agent.Waiting, WaitingFor: agent.PermissionPrompt}}
	pages := func(b Boss, workers []Pane) []string {
		var out []string
		for _, r := range append(blocks(b, workers), contextBlocks(b)...) {
			out = append(out, r.page)
		}
		return out
	}
	want := []string{
		"Its terminal holds text that wasn't sent, maybe your draft.",
		"boss-c waits on a decision.",
		"Notes wait in its inbox. It has to read them first.",
		"The manager has a planned wait until 15:30 · CI.",
		"The manager goes on by itself after a rate limit or a model outage.",
		"Its context is only 12% full. Clearing starts at 20%.",
	}
	if got := pages(b, workers); !slices.Equal(got, want) {
		t.Errorf("reasons =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	b.Session = "boss-x"
	if got := pages(b, workers); !slices.Contains(got, "boss-a is working.") || !slices.Contains(got, "boss-b may be working: dev can't tell.") {
		t.Errorf("a project boss's reasons = %q", got)
	}
	for _, tt := range []struct{ state, waiting, want string }{
		{agent.Working, "", "The manager is working."},
		{"", "", "The manager may be working: dev can't tell."},
		{agent.Waiting, agent.PermissionPrompt, "The manager waits for your answer in its terminal."},
	} {
		if got := pages(Boss{Pane: Pane{Session: "manager", State: tt.state, WaitingFor: tt.waiting}}, nil); !slices.Equal(got, []string{tt.want, "dev doesn't know how full its context is."}) {
			t.Errorf("%q: %q", tt.state, got)
		}
	}
}

// Only "Clear it" on dev's own offer clears: not an ask with its words, not once someone changed its options.
func TestPicksClear(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := todo.Desktop("local_x")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	offerOptions := []string{"Clear it | it saves first, takes a few minutes (Recommended)", "Not now | the manager keeps its context"}
	for _, own := range []bool{true, false} {
		if _, err := s.Add(todo.Item{Text: OfferQuestion, Options: offerOptions, ClearOffer: own}, now); err != nil {
			t.Fatal(err)
		}
	}
	item := func(id int) todo.Shown {
		t.Helper()
		l, err := s.Read(now)
		if err != nil {
			t.Fatal(err)
		}
		return l.Items[id-1]
	}
	for answer, want := range map[string]bool{"Clear it": true, offerOptions[0]: true, "Not now": false, "Clear it later": false, "": false} {
		if got := PicksClear(item(1), answer); got != want {
			t.Errorf("dev's offer, %q = %v", answer, got)
		}
		if PicksClear(item(2), answer) {
			t.Errorf("an ask with its words clears on %q", answer)
		}
	}
	for _, r := range []struct {
		id      int
		options []string
		want    bool
	}{
		{1, offerOptions, true}, // new details only, as the save prompt may have it do
		{2, offerOptions, false},
		{1, []string{"Clear it", "Never"}, false},
		{1, offerOptions, false},
	} {
		if _, err := s.ReplaceAsk(r.id, todo.Item{Options: r.options, Details: "New", ClearOffer: true}, now); err != nil {
			t.Fatal(err)
		}
		if it := item(r.id); PicksClear(it, "Clear it") != r.want || isOffer(it) != r.want {
			t.Errorf("%d replaced with %q: dev's offer = %v, want %v", r.id, r.options, isOffer(it), r.want)
		}
	}
}
