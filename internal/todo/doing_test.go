package todo

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
)

// The user marks only their own item that is no ask, while it reads its text; a boss only its own (--on boss); ending
// what isn't marked, and a line over MaxDoing, are refused, all as Refused.
func TestSetDoing(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	w := &Session{ID: "w", Name: "fix-login"}
	for _, it := range []Item{{Text: "mine"}, {Text: "parked", On: Boss}, {Text: "q?", Options: []string{"x", "y"}}, {Text: "theirs", On: "fix-login", Session: w}, {Text: "Carl's", On: "Carl"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	d := func(text string) *Doing { return &Doing{Text: text} }
	for _, tt := range []struct {
		id    int
		text  string
		user  bool
		doing *Doing
		want  string
	}{
		{1, "other", true, d("x"), "look at the list again"},
		{2, "parked", true, d("x"), "on boss, not the user's"},
		{3, "q?", true, d("x"), "is a question"},
		{4, "theirs", true, d("x"), "on fix-login, not the user's"},
		{5, "Carl's", true, d("x"), "on Carl, not the user's"},
		{1, "", false, d("x"), "isn't your own (--on boss)"},
		{4, "", false, d("x"), "isn't your own (--on boss)"},
		{1, "mine", true, nil, "isn't marked doing"},
		{9, "", true, d("x"), "no open item 9"},
		{1, "mine", true, d(strings.Repeat("x", MaxDoing+1)), "at most 100"},
	} {
		if _, err := s.SetDoing(tt.id, tt.text, tt.user, nil, tt.doing, now); err == nil || !strings.Contains(err.Error(), tt.want) || !errors.As(err, new(Refused)) {
			t.Errorf("SetDoing(%d, %q, user %v): %v, want Refused %q", tt.id, tt.text, tt.user, err, tt.want)
		}
	}
	it, err := s.SetDoing(1, "mine", true, nil, d("  sending\tthe cert "), now)
	if err != nil || it.Doing == nil || *it.Doing != (Doing{Text: "sending the cert", At: now.Unix()}) {
		t.Fatalf("user SetDoing = %+v, %v", it.Doing, err)
	}
	if _, err := s.SetDoing(2, "", false, nil, d(""), now); err != nil {
		t.Fatal(err)
	}
	f, _ := s.read()
	if f.Items[0].Doing == nil || f.Items[0].Doing.Text != "sending the cert" || f.Items[1].Doing == nil || f.Items[1].Doing.Text != "" {
		t.Errorf("stored: %+v / %+v, want both doing", f.Items[0].Doing, f.Items[1].Doing)
	}
	if it, err := s.SetDoing(1, "", true, nil, nil, now); err != nil || it.Doing != nil {
		t.Errorf("stop = %+v, %v", it.Doing, err)
	}
	if f, _ := s.read(); f.Items[0].Doing != nil {
		t.Errorf("after stop: %+v", f.Items[0].Doing)
	}
}

// Doing places the user's item and the boss's own in progress, under the old words yours and working.
func TestDoingPlaced(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "mine"}, {Text: "parked", On: Boss}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetDoing(1, "mine", true, nil, &Doing{Text: "x"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDoing(2, "", false, nil, &Doing{}, now); err != nil {
		t.Fatal(err)
	}
	l := read(t, s, now)
	l.SetStatus(Owner{Name: "boss-x", Workers: []sidebar.Session{}})
	for i, want := range []struct{ status, kind string }{{StatusYours, sidebar.AssigneeYou}, {StatusWorking, sidebar.AssigneeBoss}} {
		if it := l.Items[i]; it.Column != sidebar.ColumnProgress || it.Status != want.status || it.Assignee.Kind != want.kind {
			t.Errorf("item %d: column %q status %q assignee %+v, want progress %s %s", it.ID, it.Column, it.Status, it.Assignee, want.status, want.kind)
		}
	}
}

// A tick, by hand, by --text, by an answer or by --until, ends doing; a replace keeps it while its --on stays, and
// ends it once another takes the item.
func TestDoingEnds(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b"}, {Text: "c", On: Boss, Until: now.Unix() + 60}, {Text: "d"}, {Text: "e", On: Boss}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	for id, text := range map[int]string{1: "a", 2: "b", 4: "d"} {
		if _, err := s.SetDoing(id, text, true, nil, &Doing{Text: "on it"}, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int{3, 5} {
		if _, err := s.SetDoing(id, "", false, nil, &Doing{Text: "on it"}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Done([]int{1}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.DoneText(2, "b", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(4, Item{Text: "d2"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(5, Item{Text: "e2"}, now); err != nil {
		t.Fatal(err)
	}
	f, _ := s.read()
	for _, it := range f.Items[:2] {
		if it.Done == 0 || it.Doing != nil {
			t.Errorf("ticked item %d: done %d doing %+v, want ticked, no doing", it.ID, it.Done, it.Doing)
		}
	}
	if err := s.update(now.Add(time.Minute), func(*file) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.read(); f.Items[0].ID != 3 || f.Items[0].Done == 0 || f.Items[0].Doing != nil {
		t.Errorf("--until tick: %+v, want ticked, no doing", f.Items[0])
	}
	l := read(t, s, now.Add(time.Minute))
	for _, it := range l.Items {
		if it.ID >= 4 && (it.Doing == nil || it.Doing.Text != "on it") {
			t.Errorf("replaced item %d: doing %+v, want kept", it.ID, it.Doing)
		}
	}
	if err := s.Replace(4, Item{On: "Carl"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(5, Item{On: Me}, now); err != nil {
		t.Fatal(err)
	}
	for _, it := range read(t, s, now).Items {
		if it.ID >= 4 && it.Doing != nil {
			t.Errorf("item %d handed on: doing %+v, want ended", it.ID, it.Doing)
		}
	}
}

// An answer ends doing too (an ask is never marked by the user, but an older one may be).
func TestDoingEndsOnAnswer(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if err := s.update(now, func(f *file) error {
		f.Items = []Item{{ID: 1, Text: "q?", Options: []string{"x", "y"}, Doing: &Doing{Text: "old"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	it, err := s.Answer(1, "q?", "x", 0, now)
	if err != nil || it.Doing != nil {
		t.Errorf("answer = %+v, %v; want no doing", it.Doing, err)
	}
}

// --part-of links two open items, shown both ways; it refuses itself, no such open item, and an item linked already;
// a replace keeps it or sets a new one; the link clears once its other half leaves.
func TestPartOf(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "send the cert"}, {Text: "c"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	id, err := s.Add(Item{Text: "install the cert", On: Boss, PartOf: 1}, now)
	if err != nil || id != 3 {
		t.Fatalf("add --part-of 1 = %d, %v", id, err)
	}
	partOf := func(l List) map[int]int {
		m := map[int]int{}
		for _, it := range l.Items {
			m[it.ID] = it.PartOf
		}
		return m
	}
	if got := partOf(read(t, s, now)); got[1] != 3 || got[3] != 1 || got[2] != 0 {
		t.Errorf("part_of = %v, want 1⇄3", got)
	}
	for _, tt := range []struct {
		partOf int
		want   string
	}{
		{1, "already linked"},
		{3, "already linked"},
		{9, "no open item 9"},
	} {
		if _, err := s.Add(Item{Text: "x", PartOf: tt.partOf}, now); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("add --part-of %d: %v, want %q", tt.partOf, err, tt.want)
		}
	}
	if err := s.Replace(2, Item{PartOf: 2}, now); err == nil || !strings.Contains(err.Error(), "isn't part of itself") {
		t.Errorf("replace --part-of itself: %v", err)
	}
	if err := s.Replace(2, Item{PartOf: 1}, now); err == nil || !strings.Contains(err.Error(), "already linked") {
		t.Errorf("replace onto a linked item: %v", err)
	}
	if err := s.Replace(3, Item{Text: "install it", On: "Carl"}, now); err != nil {
		t.Fatal(err)
	}
	if got := partOf(read(t, s, now)); got[1] != 3 || got[3] != 1 {
		t.Errorf("after --replaces: %v, want 1⇄3 kept", got)
	}
	if err := s.Done([]int{1}, now); err != nil {
		t.Fatal(err)
	}
	if got := partOf(read(t, s, now.Add(time.Second))); got[3] != 1 {
		t.Errorf("other half ticked, still shown: %v, want 3→1", got)
	}
	if got := partOf(read(t, s, now.Add(doneShown))); got[3] != 0 {
		t.Errorf("other half gone: %v, want 3 unlinked", got)
	}
	if err := s.Replace(2, Item{PartOf: 3}, now.Add(doneShown)); err != nil {
		t.Fatalf("relink after unlink: %v", err)
	}
	if got := partOf(read(t, s, now.Add(doneShown))); got[2] != 3 || got[3] != 2 {
		t.Errorf("replace --part-of 3: %v, want 2⇄3", got)
	}
}

// A boss's list names what the user and the boss are on, so a cleared or reopened boss learns it.
func TestDoingLines(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "send the cert"}, {Text: "install it", On: Boss}, {Text: "read"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetDoing(1, "send the cert", true, nil, &Doing{Text: "mailing ops"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDoing(2, "", false, nil, &Doing{}, now); err != nil {
		t.Fatal(err)
	}
	got := read(t, s, now).lines(0, now)
	for _, want := range []string{"\n1. send the cert (the user is on it: mailing ops)", "\n2. install it (yours to do, --on boss) (you are on it)", "\n3. read"} {
		if !strings.Contains(got, want) {
			t.Errorf("lines = %q, want %q", got, want)
		}
	}
}

// A --done-on tick ends doing too; --on me on the user's item keeps it; restating a link from its other side keeps it.
func TestDoingDoneOnAndRestate(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	pr := "https://github.com/o/r/pull/9"
	for _, it := range []Item{{Text: "a", Link: pr, DoneOn: "merged"}, {Text: "b"}, {Text: "c", PartOf: 2}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	for id, text := range map[int]string{1: "a", 2: "b"} {
		if _, err := s.SetDoing(id, text, true, nil, &Doing{Text: "on it"}, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Replace(2, Item{On: Me, PartOf: 3}, now); err != nil {
		t.Fatalf("restate the link from 2: %v", err)
	}
	if err := s.Lookup(now, 0, 0, func(string) (sidebar.PRView, error) { return sidebar.PRView{State: "MERGED"}, nil }); err != nil {
		t.Fatal(err)
	}
	f, _ := s.read()
	if f.Items[0].Done == 0 || f.Items[0].Doing != nil {
		t.Errorf("--done-on tick: %+v, want ticked, no doing", f.Items[0])
	}
	if f.Items[1].Doing == nil || f.Items[1].PartOf != 0 || f.Items[2].PartOf != 2 {
		t.Errorf("after --on me and the restated link: %+v / %+v, want doing kept, the link stored on 3 only", f.Items[1], f.Items[2])
	}
}

// The user on their item ends a start asked for it; a replace into an ask ends doing; a ticked half still shown links
// nothing.
func TestDoingStartAskTicked(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b"}, {Text: "c"}, {Text: "d", PartOf: 3}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Start(placed(t, s, Owner{Name: "boss-x"}, 1, now), "a", "boss-x", now); err != nil {
		t.Fatal(err)
	}
	if it, err := s.SetDoing(1, "a", true, nil, &Doing{Text: "mine after all"}, now); err != nil || it.Started != nil {
		t.Errorf("doing after a start: %+v, %v; want the start ended", it.Started, err)
	}
	if _, err := s.SetDoing(2, "b", true, nil, &Doing{}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(2, Item{Text: "b?", Options: []string{"x", "y"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{4}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "e", PartOf: 3}, now); err != nil {
		t.Errorf("link to 3 while its ticked half shows: %v", err)
	}
	for _, it := range read(t, s, now).Items {
		if it.ID == 3 && it.PartOf != 5 {
			t.Errorf("3's partner = %d, want the open 5 over the ticked 4", it.PartOf)
		}
	}
	if f, _ := s.read(); f.Items[1].Doing != nil {
		t.Errorf("replaced into an ask: doing %+v, want none", f.Items[1].Doing)
	}
}

// The user's own item on a closed boss's list is in progress while they are on it, its old word still boss closed.
func TestDoingClosedBoss(t *testing.T) {
	l := List{Items: []Shown{{ID: 1, Text: "a", Doing: &Doing{Text: "x"}}, {ID: 2, Text: "b"}}}
	l.SetStatus(Owner{Name: "boss-x", Closed: true})
	if a, b := l.Items[0], l.Items[1]; a.Column != sidebar.ColumnProgress || a.Status != StatusBossClosed || b.Column != sidebar.ColumnTodo {
		t.Errorf("closed: %s %s / %s, want progress, boss closed / todo", a.Column, a.Status, b.Column)
	}
}

// A new --part-of from the half that holds no stored link moves the link, as from the other half.
func TestPartOfRetarget(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b", PartOf: 1}, {Text: "c"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Replace(1, Item{PartOf: 3}, now); err != nil {
		t.Fatalf("retarget from 1: %v", err)
	}
	got := map[int]int{}
	for _, it := range read(t, s, now).Items {
		got[it.ID] = it.PartOf
	}
	if got[1] != 3 || got[3] != 1 || got[2] != 0 {
		t.Errorf("part_of = %v, want 1⇄3, 2 unlinked", got)
	}
}

// A link whose other half is ticked, stored on either side, gives way to a new one, and only that link; restating it
// keeps it quietly; an ask replaced keeps its doing.
func TestPartOfTickedHalf(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b", PartOf: 1}, {Text: "q?", On: Boss, Options: []string{"x", "y"}, Doing: &Doing{Text: "on it"}}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Replace(1, Item{PartOf: 2}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{2}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(1, Item{Text: "a2", PartOf: 2}, now); err != nil {
		t.Errorf("restate a link to a ticked half: %v, want kept quietly", err)
	}
	if id, err := s.Add(Item{Text: "c", PartOf: 1}, now); err != nil || id != 4 {
		t.Fatalf("link to 1, its old half ticked: %d, %v", id, err)
	}
	got := map[int]int{}
	for _, it := range read(t, s, now).Items {
		got[it.ID] = it.PartOf
	}
	if got[1] != 4 || got[4] != 1 || got[2] != 0 {
		t.Errorf("part_of = %v, want 1⇄4, ticked 2 unlinked", got)
	}
	if err := s.Replace(3, Item{Context: []string{"more"}}, now); err != nil {
		t.Fatal(err)
	}
	if f, _ := s.read(); f.Items[2].Doing == nil {
		t.Errorf("an ask replaced: doing dropped")
	}
}

// A new link leaves an unrelated one with a ticked half shown as it is.
func TestPartOfOthersKept(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b", PartOf: 1}, {Text: "c"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Done([]int{2}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "d", PartOf: 3}, now); err != nil {
		t.Fatal(err)
	}
	got := map[int]int{}
	for _, it := range read(t, s, now).Items {
		got[it.ID] = it.PartOf
	}
	if got[1] != 2 || got[2] != 1 || got[3] != 4 {
		t.Errorf("part_of = %v, want 1⇄2 kept beside 3⇄4", got)
	}
}

// A board's doing is refused once the item's start or doing line changed since the board read it: the same words set
// again later too.
func TestSetDoingSeen(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	started, _, err := s.Start(placed(t, s, Owner{Name: "boss-x"}, 1, now), "a", "boss-x", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDoing(1, "a", true, &Seen{}, &Doing{Text: "x"}, now); err == nil || !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "changed since it was read") {
		t.Errorf("started since: %v, want Refused", err)
	}
	if _, err := s.SetDoing(1, "a", true, &Seen{Started: started.Started}, &Doing{Text: "x"}, now); err != nil {
		t.Errorf("start as seen: %v", err)
	}
	first, err := s.SetDoing(2, "b", true, &Seen{}, &Doing{Text: "on it"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetDoing(2, "b", true, nil, &Doing{Text: "on it"}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, seen := range []*Seen{{}, {Doing: first.Doing}} {
		if _, err := s.SetDoing(2, "b", true, seen, nil, now); err == nil || !strings.Contains(err.Error(), "changed since it was read") {
			t.Errorf("stop seen %+v: %v, want Refused", seen.Doing, err)
		}
	}
	if it, err := s.SetDoing(2, "b", true, &Seen{Doing: &Doing{Text: "on it", At: now.Add(time.Minute).Unix()}}, nil, now); err != nil || it.Doing != nil {
		t.Errorf("stop as seen: %+v, %v", it.Doing, err)
	}
}
