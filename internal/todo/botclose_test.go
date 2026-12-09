package todo

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

// shownOf is open item id of s as read at now.
func shownOf(t *testing.T, s Store, id int, now time.Time) Shown {
	t.Helper()
	l, err := s.Read(now)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(l.Items, func(it Shown) bool { return it.ID == id && !it.Done })
	if i < 0 {
		t.Fatalf("no open item %d", id)
	}
	return l.Items[i]
}

func TestDoneBotRecordsWhoAndWhy(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	planista := &Origin{Kind: "bot", Name: "Planista"}
	id, err := s.Add(Item{Text: "Old worker task", On: "dev-x", Session: &Session{ID: "local_w", Name: "dev-x"}, Origin: planista}, now)
	if err != nil {
		t.Fatal(err)
	}
	sh := shownOf(t, s, id, now)
	by := Origin{Kind: "bot", Name: "Czyściciel"}
	if err := s.DoneBot(sh, "Old worker task", by, "merged in PR #438 long ago", now.Add(time.Second)); err != nil {
		t.Fatalf("DoneBot: %v", err)
	}
	later := now.Add(time.Minute)
	l, err := s.Read(later)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Finished) != 1 {
		t.Fatalf("finished = %d, want 1", len(l.Finished))
	}
	f := l.Finished[0]
	if f.DoneBy != "bot:Czyściciel" || f.Result != "merged in PR #438 long ago" || f.ClosedBy == nil || *f.ClosedBy != by || f.Origin == nil || *f.Origin != *planista {
		t.Fatalf("finished = %+v, want closed by Czyściciel with reason, origin kept", f)
	}
	if sh := f.Shown(); sh.ClosedBy == nil || sh.ClosedBy.Name != "Czyściciel" {
		t.Errorf("Finished.Shown ClosedBy = %+v", sh.ClosedBy)
	}
	events, err := ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var closed, done int
	for _, e := range events {
		switch e.Kind {
		case TallyBotClosed:
			closed++
			if e.Origin == nil || e.Origin.Name != "Czyściciel" || e.Reason != "merged in PR #438 long ago" {
				t.Errorf("bot-closed event = %+v", e)
			}
		case TallyBotDone:
			done++
			if e.Origin == nil || e.Origin.Name != "Planista" {
				t.Errorf("bot-done event = %+v", e)
			}
		}
	}
	if closed != 1 || done != 1 {
		t.Fatalf("events bot-closed %d, bot-done %d; want 1 each", closed, done)
	}

	// The user reopens it, though it was on a worker, not theirs: ClosedBy, DoneBy and the reason go
	it, err := s.Reopen(id, "Old worker task", later)
	if err != nil {
		t.Fatalf("Reopen of a bot-closed item on a worker: %v", err)
	}
	if it.ClosedBy != nil || it.DoneBy != "" || it.Result != "" || it.Done != 0 || it.Origin == nil {
		t.Fatalf("reopened = %+v", it)
	}
}

func TestReopenStillRefusesOthersItemsNotClosedByBot(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	id, err := s.Add(Item{Text: "On a worker", On: "dev-x", Session: &Session{ID: "local_w", Name: "dev-x"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{id}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reopen(id, "On a worker", now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "not the user's to reopen") {
		t.Fatalf("Reopen = %v, want refused", err)
	}
}

func TestDoneBotRefusals(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	by := Origin{Kind: "bot", Name: "Czyściciel"}
	add := func(it Item) int {
		t.Helper()
		id, err := s.Add(it, now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	plain := add(Item{Text: "Plain"})
	ask := add(Item{Text: "Proceed?", Options: []string{"Yes", "No"}})
	doing := add(Item{Text: "Doing it", On: Boss})
	unlooked := add(Item{Text: "Linked", Link: "https://github.com/ppf/dev/pull/7"})
	started := add(Item{Text: "Started it"})
	if err := s.update(now, func(f *file) error {
		for i := range f.Items {
			switch f.Items[i].ID {
			case doing:
				f.Items[i].Doing = &Doing{Text: "on it", At: now.Unix()}
			case started:
				f.Items[i].Started = &Started{At: now.Unix(), To: "boss-dev"}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pr := shownOf(t, s, plain, now)
	pr.PRState = PROpen
	stale := shownOf(t, s, plain, now)
	stale.Added--
	linked := shownOf(t, s, plain, now)
	linked.Link = "https://github.com/ppf/dev/pull/1"
	for _, tc := range []struct {
		name string
		sh   Shown
		text string
		want string
	}{
		{"title changed", shownOf(t, s, plain, now), "Plain old", "not \"Plain old\""},
		{"question", shownOf(t, s, ask, now), "Proceed?", "question with options"},
		{"doing", shownOf(t, s, doing, now), "Doing it", "someone is doing it"},
		{"started", shownOf(t, s, started, now), "Started it", "started for boss-dev"},
		{"PR open", pr, "Plain", "its PR is open"},
		{"PR not looked up", shownOf(t, s, unlooked, now), "Linked", "hasn't looked up"},
		{"changed while read", stale, "Plain", "changed while it was read"},
		{"link changed while read", linked, "Plain", "changed while it was read"},
	} {
		err := s.DoneBot(tc.sh, tc.text, by, "no longer needed", now)
		if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want Refused with %q", tc.name, err, tc.want)
		}
	}
	if l, _ := s.Read(now); slices.ContainsFunc(l.Items, func(it Shown) bool { return it.Done }) {
		t.Fatal("a refused close ticked an item")
	}
}

func TestCheckBotReason(t *testing.T) {
	for in, ok := range map[string]bool{"": false, "four": false, "  ok fine  ": true, strings.Repeat("x", MaxResult+1): false} {
		if _, err := CheckBotReason(in); (err == nil) != ok {
			t.Errorf("CheckBotReason(%q) = %v, want ok %t", in, err, ok)
		}
	}
}

func TestBotListsSkipsTheManagerAndOtherServers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	socket := "/tmp/tmux-1/default"
	now := time.Unix(1_800_000_000, 0)
	add := func(s Store) {
		t.Helper()
		if _, err := s.Add(Item{Text: "x"}, now); err != nil {
			t.Fatal(err)
		}
	}
	boss, err := BotStore("dev", socket)
	if err != nil {
		t.Fatal(err)
	}
	add(boss)
	manager, err := open(config.ServerKey(socket) + "-" + sessionKey("manager"))
	if err != nil {
		t.Fatal(err)
	}
	manager.boss = "manager"
	add(manager)
	other, err := BotStore("dev", "/tmp/tmux-2/default")
	if err != nil {
		t.Fatal(err)
	}
	add(other)
	desk, err := Desktop("local_abc")
	if err != nil {
		t.Fatal(err)
	}
	add(desk)
	lists, err := BotLists(socket)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range lists {
		got = append(got, l.Kind+":"+l.Name)
	}
	slices.Sort(got)
	if want := []string{"desktop:local_abc", "tmux:boss-dev"}; !slices.Equal(got, want) {
		t.Fatalf("BotLists = %v, want %v", got, want)
	}
	if ok, err := boss.Exists(); !ok || err != nil {
		t.Errorf("Exists = %t, %v", ok, err)
	}
	missing, _ := Desktop("local_none")
	if ok, err := missing.Exists(); ok || err != nil {
		t.Errorf("Exists of no file = %t, %v", ok, err)
	}
}
