package todo

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

func store(t *testing.T) Store {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ids is l's items as "<id> <text>", with " on <who>" and " done" when set.
func ids(l List) []string {
	var out []string
	for _, it := range l.Items {
		s := []string{strconv.Itoa(it.ID), it.Text}
		if it.On != "" {
			s = append(s, "on", it.On)
		}
		if it.Done {
			s = append(s, "done")
		}
		out = append(out, strings.Join(s, " "))
	}
	return out
}

func read(t *testing.T, s Store, now time.Time) List {
	t.Helper()
	l, err := s.Read(now)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// set numbers from 1; add takes the next number; waiting-on items show last; a ticked item shows done for
// doneShown, then leaves; numbers start again from 1 only once the list is empty.
func TestList(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if l := read(t, s, now); len(l.Items) != 0 || l.Updated != 0 || l.Items == nil {
		t.Fatalf("missing file: %+v, want empty items", l)
	}
	if err := s.Set([]string{"a", "b", "c"}, now); err != nil {
		t.Fatal(err)
	}
	if id, err := s.Add(Item{Text: "d", On: "Marek"}, now); err != nil || id != 4 {
		t.Fatalf("add = %d, %v; want 4", id, err)
	}
	if id, _ := s.Add(Item{Text: "e", Link: "https://github.com/o/r/pull/87"}, now); id != 5 {
		t.Fatalf("add = %d, want 5", id)
	}
	if got, want := ids(read(t, s, now)), []string{"1 a", "2 b", "3 c", "5 e", "4 d on Marek"}; !slices.Equal(got, want) {
		t.Errorf("list = %q, want %q", got, want)
	}
	if err := s.Done([]int{5}, now); err != nil {
		t.Fatal(err)
	}
	if got := ids(read(t, s, now.Add(doneShown-time.Second))); !slices.Contains(got, "5 e done") {
		t.Errorf("just ticked: %q, want 5 done", got)
	}
	later := now.Add(doneShown)
	if got := ids(read(t, s, later)); slices.ContainsFunc(got, func(s string) bool { return s[0] == '5' }) {
		t.Errorf("after doneShown: %q, want 5 gone", got)
	}
	if id, _ := s.Add(Item{Text: "f"}, later); id != 6 {
		t.Errorf("add after a tick = %d, want 6: no reuse while items are open", id)
	}
	if err := s.Done([]int{1, 2, 3, 4, 6}, later); err != nil {
		t.Fatal(err)
	}
	if id, _ := s.Add(Item{Text: "g"}, later); id != 7 {
		t.Errorf("add while ticked items show = %d, want 7: no number shown twice", id)
	}
	if err := s.Done([]int{7}, later); err != nil {
		t.Fatal(err)
	}
	later = later.Add(doneShown)
	if id, _ := s.Add(Item{Text: "h"}, later); id != 1 {
		t.Errorf("add once the list is empty = %d, want 1", id)
	}
	if err := s.Clear(later); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, later); len(l.Items) != 0 || l.Updated != later.Unix() {
		t.Errorf("cleared: %+v", l)
	}
}

// done refuses a number that isn't an open item, changing nothing.
func TestDoneUnknown(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if err := s.Set([]string{"a", "b"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{1, 9}, now); err == nil || err.Error() != "no open item 9" {
		t.Fatalf("err = %v, want no open item 9", err)
	}
	if err := s.Done([]int{1}, now); err != nil {
		t.Errorf("1 was ticked by the refused call: %v", err)
	}
	if err := s.Done([]int{1}, now); err == nil {
		t.Error("ticking 1 twice: want an error")
	}
}

// A list unchanged for an hour is stale.
func TestStale(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if err := s.Set([]string{"a"}, now); err != nil {
		t.Fatal(err)
	}
	if read(t, s, now.Add(59*time.Minute)).Stale {
		t.Error("stale at 59m")
	}
	if !read(t, s, now.Add(time.Hour)).Stale {
		t.Error("not stale at 1h")
	}
}

// A file that doesn't parse is an error naming it.
func TestReadBroken(t *testing.T) {
	s := store(t)
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(time.Now()); err == nil || !strings.Contains(err.Error(), s.path) {
		t.Errorf("err = %v, want it to name %s", err, s.path)
	}
}

func TestPR(t *testing.T) {
	for link, want := range map[string]int{
		"https://github.com/o/r/pull/87":             87,
		"https://github.com/o/r/pull/87/files":       87,
		"https://gitlab.com/g/p/-/merge_requests/12": 12,
		"https://slack.com/archives/C1/p2":           0,
		"https://github.com/o/r/pull/87x":            0,
		"":                                           0,
	} {
		if got := (Shown{Link: link}).PR(); got != want {
			t.Errorf("PR(%q) = %d, want %d", link, got, want)
		}
	}
}

// A dev boss session's panes share its list, keyed by socket and session name, so a boss reopened under its
// name (a new session id and creation time) gets it back; another session's pane is refused.
func TestForPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	herd := map[string]string{"%1": "1", "%2": "1", "%3": ""}
	c := tmux.NewFake(func(args []string) (string, error) {
		return tmux.FormatRow("/tmp/tmux-1/default", "boss-p", herd[args[3]], "$1", "1700000000"), nil
	})
	a, err := ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := ForPane(c, "%2"); b != a {
		t.Errorf("%%2's store %v, want %%1's %v", b, a)
	}
	if !strings.HasSuffix(a.path, "/todo/tmp_tmux-1_default-boss-p.json") {
		t.Errorf("path = %s", a.path)
	}
	if _, err := ForPane(c, "%3"); err == nil || !errors.Is(err, ErrNotBoss) || !strings.HasPrefix(err.Error(), "boss-p is not a boss session") {
		t.Errorf("err = %v, want not a boss session", err)
	}
}

// Session names a file name would make alike keep lists of their own.
func TestForPaneUnsafeNames(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := func(name string) Store {
		s, err := ForPane(tmux.NewFake(func([]string) (string, error) {
			return tmux.FormatRow("/tmp/tmux-1/default", name, "1", "$1", "1700000000"), nil
		}), "%1")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if a, b := store("boss-app+api"), store("boss-app_api"); a == b {
		t.Errorf("boss-app+api and boss-app_api share %s", a.path)
	}
}

// A boss's list kept under the earlier key (session id and creation time) moves to its name's key, once.
func TestForPaneMovesEarlierKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func([]string) (string, error) {
		return tmux.FormatRow("/tmp/tmux-1/default", "boss-p", "1", "$4", "1700000000"), nil
	})
	old, err := open("/tmp/tmux-1/default-$4-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Add(Item{Text: "kept"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s, err := ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := s.Read(time.Now()); !slices.Equal(ids(l), []string{"1 kept"}) {
		t.Errorf("list = %q, want the earlier key's", ids(l))
	}
	if _, err := os.Stat(old.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("earlier key's file still there (%v)", err)
	}
}

func TestClean(t *testing.T) {
	if got := Clean(" a\tb\n c\x1b[31m d  "); got != "a b c [31m d" {
		t.Errorf("Clean = %q", got)
	}
}

// An item with Until on someone else ticks by itself at that time, shows ticked for doneShown, then leaves; it is no longer open
// for done or Replace.
func TestUntil(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if _, err := s.Add(Item{Text: "meeting", On: "Marek", Until: now.Unix() + 60}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "b"}, now); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now.Add(59*time.Second)); !slices.Equal(ids(l), []string{"2 b", "1 meeting on Marek"}) || l.Items[1].Until != now.Unix()+60 {
		t.Errorf("before until: %+v", l)
	}
	if got := ids(read(t, s, now.Add(time.Minute))); !slices.Equal(got, []string{"2 b", "1 meeting on Marek done"}) {
		t.Errorf("at until: %v", got)
	}
	if got := ids(read(t, s, now.Add(time.Minute+doneShown))); !slices.Equal(got, []string{"2 b"}) {
		t.Errorf("doneShown after until: %v", got)
	}
	if err := s.Done([]int{1}, now.Add(time.Minute)); err == nil {
		t.Error("done on an expired item: want an error")
	}
	if err := s.Replace(1, Item{Text: "x"}, now.Add(time.Minute)); err == nil {
		t.Error("replace of an expired item: want an error")
	}
}

// User items and asks past Until stay open as Overdue under their number, and can still be started, replaced, answered,
// handed on and ticked; worker, boss and person items tick themselves.
func TestUntilUserOverdue(t *testing.T) {
	s := store(t)
	s.boss = "boss-dev"
	now := time.Unix(1800000000, 0)
	due := now.Unix() + 60
	later := now.Add(time.Minute + doneShown)

	userID, err := s.Add(Item{Text: "Send the mail", Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	askID, err := s.Add(Item{Text: "Ship it?", Options: []string{"Yes", "No"}, Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Add(Item{Text: "Fix CI", On: "w1", Session: &Session{ID: "w1", Name: "w1"}, Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Add(Item{Text: "Review logs", On: Boss, Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Add(Item{Text: "Wait for Marek", On: "Marek", Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}

	before := read(t, s, now.Add(59*time.Second))
	if len(before.Items) != 5 {
		t.Fatalf("before until: %d items, want 5", len(before.Items))
	}
	for _, it := range before.Items {
		if it.Overdue {
			t.Errorf("before until: #%d overdue", it.ID)
		}
	}

	// The worker, boss and person items ticked and left
	l := read(t, s, later)
	if len(l.Items) != 2 || l.Items[0].ID != userID || l.Items[0].Done || !l.Items[0].Overdue ||
		l.Items[1].ID != askID || l.Items[1].Done || !l.Items[1].Overdue {
		t.Fatalf("past until: %+v", l.Items)
	}
	if !l.Items[0].Flagged() || !strings.Contains(l.Items[0].line(later), "⚠ overdue") {
		t.Errorf("overdue item not flagged/marked: flagged=%v line=%q", l.Items[0].Flagged(), l.Items[0].line(later))
	}

	// No new field on disk: an older dev would drop it
	raw, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"overdue"`) {
		t.Errorf("on-disk list contains overdue field: %s", raw)
	}

	closedList := read(t, s, later)
	closedList.MarkBossClosed()
	if len(closedList.Items) != 2 || !closedList.Items[0].Overdue || closedList.Items[0].Done {
		t.Errorf("closed boss list: %+v", closedList.Items)
	}

	l.SetStatus(Owner{Name: "boss-dev", Workers: []sidebar.Session{}})
	if _, _, err := s.Start(l.Items[0], "Send the mail", "boss-dev", later); err != nil {
		t.Errorf("start overdue: %v", err)
	}

	newDue := later.Add(time.Hour).Unix()
	if err := s.Replace(userID, Item{Until: newDue}, later.Add(time.Second)); err != nil {
		t.Fatalf("replace with new until: %v", err)
	}
	afterReplace := read(t, s, later.Add(2*time.Second))
	if afterReplace.Items[0].ID != userID || afterReplace.Items[0].Overdue || afterReplace.Items[0].Until != newDue {
		t.Errorf("after new until: %+v", afterReplace.Items[0])
	}

	if _, err := s.Answer(askID, "Ship it?", "Yes", 0, later.Add(2*time.Second)); err != nil {
		t.Errorf("answer overdue ask: %v", err)
	}

	// Handed on without a new --until, it drops the passed one, so it stays open
	handID, err := s.Add(Item{Text: "Hand me on", Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(handID, Item{On: "w2", Session: &Session{ID: "w2", Name: "w2"}}, later.Add(3*time.Second)); err != nil {
		t.Fatalf("hand on overdue: %v", err)
	}
	afterHand := read(t, s, later.Add(time.Minute))
	idx := slices.IndexFunc(afterHand.Items, func(x Shown) bool { return x.ID == handID })
	if idx < 0 || afterHand.Items[idx].Done || afterHand.Items[idx].Overdue || afterHand.Items[idx].Until != 0 {
		t.Errorf("after hand-on: %+v", afterHand.Items)
	}

	tickID, err := s.Add(Item{Text: "Tick me", Until: due}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{tickID}, later.Add(4*time.Second)); err != nil {
		t.Errorf("tick overdue: %v", err)
	}

	// A list an older dev wrote, with an item already ticked by its until
	oldStore := store(t)
	if err := os.MkdirAll(filepath.Dir(oldStore.path), 0o700); err != nil {
		t.Fatal(err)
	}
	oldJSON := fmt.Sprintf(`{"items":[{"id":1,"text":"Legacy open","until":%d,"added":%d},{"id":2,"text":"Legacy ticked","done":%d,"until":%d,"done_by":"until","added":%d}],"updated":%d,"next":3}`,
		due, now.Unix(), due, due, now.Unix(), now.Unix())
	if err := os.WriteFile(oldStore.path, []byte(oldJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	oldRead := read(t, oldStore, later)
	if len(oldRead.Items) != 1 || oldRead.Items[0].ID != 1 || !oldRead.Items[0].Overdue || oldRead.Items[0].Done {
		t.Errorf("legacy list items: %+v", oldRead.Items)
	}
	if len(oldRead.Finished) != 1 || oldRead.Finished[0].ID != 2 || oldRead.Finished[0].DoneBy != DoneByUntil {
		t.Errorf("legacy already-ticked item: %+v", oldRead.Finished)
	}
}

// An older dev ticks each open item at its stored Until: the user's is stored far ahead, so it stays open through its
// writes; one it ticked reads with its real time.
func TestUntilOlderDev(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	due := now.Unix() + 60
	for _, it := range []Item{{Text: "mail", Until: due}, {Text: "ask?", Options: []string{"Yes", "No"}, Until: due}, {Text: "theirs", On: "Marek", Until: due}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	stored := func() []Item {
		var f file
		data, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &f); err != nil {
			t.Fatal(err)
		}
		return f.Items
	}
	// Twice: a second write doesn't move it on
	if _, err := s.Add(Item{Text: "more"}, now); err != nil {
		t.Fatal(err)
	}
	items := stored()
	if items[0].Until != due+keptOpen || items[1].Until != due+keptOpen || items[2].Until != due {
		t.Fatalf("stored untils %d %d %d", items[0].Until, items[1].Until, items[2].Until)
	}
	later := now.Add(48 * time.Hour)
	if l := read(t, s, later); len(l.Items) != 3 || !l.Items[0].Overdue || !l.Items[1].Overdue || l.Items[0].Until != due {
		t.Errorf("read back: %+v", l.Items)
	}
	// The older dev's done file holds an item the user ticked there with the stored time
	items[0].Done = later.Unix()
	if err := s.saveDone(items[:1]); err != nil {
		t.Fatal(err)
	}
	if done, err := s.readDone(false); err != nil || len(done) != 1 || done[0].Until != due {
		t.Errorf("finished: %+v %v", done, err)
	}
}

// The user's item due before overdueFrom, open on disk as an older dev only showed it ticked, stays ticked; one an older
// dev ticked at its time reopens under its number, without the passed time.
func TestUntilTickedByOlderDev(t *testing.T) {
	s := store(t)
	old := overdueFrom - 3600
	now := time.Unix(overdueFrom+3600, 0)
	raw := fmt.Sprintf(`{"items":[{"id":1,"text":"shown ticked","until":%d,"added":%d},{"id":2,"text":"ticked","done":%d,"until":%d,"done_by":"until","added":%d}],"next":3}`, old, old-60, old, old, old-60)
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now); len(l.Items) != 0 || len(l.Finished) != 2 {
		t.Errorf("read: %+v", l)
	}
	if it, err := s.Reopen(2, "ticked", now); err != nil || it.ID != 2 || it.Until != 0 || it.Done != 0 {
		t.Errorf("reopen: %+v %v", it, err)
	}
}

// Replace puts the new item in the old one's place and number, keeping the On, Link and Until it doesn't set;
// a number that isn't open changes nothing.
func TestReplace(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if err := s.Set([]string{"a", "b", "c"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(2, Item{Text: "b2"}, now); err != nil {
		t.Fatal(err)
	}
	if got := ids(read(t, s, now)); !slices.Equal(got, []string{"1 a", "2 b2", "3 c"}) {
		t.Errorf("after replace: %v", got)
	}
	if _, err := s.Add(Item{Text: "d", On: "Marek", Link: "https://x/pull/1", Until: now.Unix() + 60}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(3, Item{}, now); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, now).Items[2].Text; got != "c" {
		t.Errorf("replace without text: %q, want c kept", got)
	}
	if err := s.Replace(4, Item{Text: "d2", On: "Ola"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(9, Item{Text: "z"}, now); err == nil || err.Error() != "no open item 9" {
		t.Errorf("err = %v, want no open item 9", err)
	}
	l := read(t, s, now)
	if got := ids(l); !slices.Equal(got, []string{"1 a", "2 b2", "3 c", "4 d2 on Ola"}) || l.Items[3].Link != "https://x/pull/1" || l.Items[3].Until != now.Unix()+60 {
		t.Errorf("after replace keeping link and until: %+v", l)
	}
	if id, err := s.Add(Item{Text: "e"}, now); err != nil || id != 5 {
		t.Errorf("next add = %d, %v; want 5", id, err)
	}
}

// A worker's item keeps its session through a replace that doesn't name who does it; --on another takes its own
// (none for a person); --on me gives it back to the user, as does an add with it.
func TestReplaceSession(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	w := &Session{ID: "local_w", Name: "fix-login"}
	if _, err := s.Add(Item{Text: "a", On: "fix-login", Session: w}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(1, Item{Text: "a2"}, now); err != nil {
		t.Fatal(err)
	}
	if it := read(t, s, now).Items[0]; it.On != "fix-login" || it.Session == nil || *it.Session != *w {
		t.Errorf("replace without --on: %+v, want the worker kept", it)
	}
	if err := s.Replace(1, Item{Text: "a3", On: "Marek"}, now); err != nil {
		t.Fatal(err)
	}
	if it := read(t, s, now).Items[0]; it.On != "Marek" || it.Session != nil {
		t.Errorf("replace --on a person: %+v, want no session", it)
	}
	if err := s.Replace(1, Item{Text: "a4", On: Me}, now); err != nil {
		t.Fatal(err)
	}
	if it := read(t, s, now).Items[0]; it.On != "" || it.Session != nil {
		t.Errorf("replace --on me: %+v, want the user's", it)
	}
	if _, err := s.Add(Item{Text: "b", On: Me}, now); err != nil {
		t.Fatal(err)
	}
	if it := read(t, s, now).Items[0]; it.Text != "a4" || read(t, s, now).Items[1].On != "" {
		t.Errorf("add --on me: %+v, want the user's", read(t, s, now).Items)
	}
}

// The session goes out in --json as {id, name}, and only for a worker's item.
func TestSessionJSON(t *testing.T) {
	got, err := json.Marshal([]Shown{{ID: 1, Text: "a", On: "w", Session: &Session{ID: "local_1", Name: "w"}}, {ID: 2, Text: "b", On: "Ola"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"id":1,"text":"a","on":"w","session":{"id":"local_1","name":"w"},"done":false},{"id":2,"text":"b","on":"Ola","done":false}]`; string(got) != want {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}

// Match finds a worker by id, then by its unique name; a shared name or anything else is a person.
func TestMatch(t *testing.T) {
	ws := []Session{{ID: "local_1", Name: "Fix login"}, {ID: "local_2", Name: "local_1"}, {ID: "local_3", Name: "twin"}, {ID: "local_5", Name: "Twin"}, {ID: "local_4", Name: " Spaced "}}
	for _, tt := range []struct {
		on, want string // want: the id, "" for none
	}{
		{"local_1", "local_1"},
		{" fix LOGIN ", "local_1"},
		{"Fix login", "local_1"},
		{"local_2", "local_2"},
		{"Marek", ""},
		{"fix", ""},
		{"Twin", ""},
		{"spaced", "local_4"},
	} {
		w, ok := Match(tt.on, ws)
		if ok != (tt.want != "") || w.ID != tt.want {
			t.Errorf("Match(%q) = %+v, %t; want %q", tt.on, w, ok, tt.want)
		}
	}
}

// Workers lists the sessions the pane's boss started, bosses too (a manager's items go on them), by name, leaving
// out other sessions' workers; a boss names them by its name, an older dev by its session id.
func TestWorkers(t *testing.T) {
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			return tmux.FormatRow("/tmp/tmux-1/default", "boss-p", "1", "$1", "1700000000"), nil
		}
		return strings.Join([]string{
			tmux.FormatRow("boss-p", ""),
			tmux.FormatRow("fix-login", "boss-p"),
			tmux.FormatRow("old-worker", "$1"),
			tmux.FormatRow("sub-boss", "boss-p"),
			tmux.FormatRow("theirs", "boss-q"),
		}, ""), nil
	})
	got, err := Workers(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []Session{{"fix-login", "fix-login"}, {"old-worker", "old-worker"}, {"sub-boss", "sub-boss"}}; !slices.Equal(got, want) {
		t.Errorf("Workers = %+v, want %+v", got, want)
	}
}

func TestParseUntil(t *testing.T) {
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 13, 14, 0, 0, 0, warsaw)
	for _, tt := range []struct {
		in, want string // want "" for an error
	}{
		{"15:30", "2026-11-13 15:30"},
		{"2026-11-16", "2026-11-17 00:00"},
		{"2026-11-16 10:00", "2026-11-16 10:00"},
		{"13:59", ""},
		{"2026-11-12", ""},
		{"tomorrow", ""},
		{"25:00", ""},
	} {
		got, err := ParseUntil(tt.in, now)
		if tt.want == "" {
			if err == nil {
				t.Errorf("ParseUntil(%q) = %v, want an error", tt.in, got)
			}
			continue
		}
		if err != nil || got.Format("2006-01-02 15:04") != tt.want || got.Location() != warsaw {
			t.Errorf("ParseUntil(%q) = %v, %v; want %s in Warsaw", tt.in, got, err, tt.want)
		}
	}
}

// Reminder lists the open items with their number, who they wait on and until when (dated before undated); "" with none open.
func TestReminder(t *testing.T) {
	l := List{Items: []Shown{{ID: 1, Text: "a", Details: "d"}, {ID: 2, Text: "b", Done: true}, {ID: 3, Text: "c", On: "Marek", Details: "d", Until: time.Date(2026, 11, 16, 10, 0, 0, 0, time.Local).Unix()}}}
	want := "[dev todo] Your open to do list:\n3. c (on Marek) (until 2026-11-16 10:00)\n1. a\n" +
		`Tick what these notes closed (dev todo done <n>); an item they changed: dev todo add --replaces <n> "<new text>".` + whoLine
	if got := l.Reminder(nil, time.Now()); got != want {
		t.Errorf("Reminder = %q, want %q", got, want)
	}
	if got := (List{Items: []Shown{{ID: 2, Text: "b", Done: true}}}).Reminder(nil, time.Now()); got != "" {
		t.Errorf("all done: %q, want none", got)
	}
}

// The list a boss gets at its start names at most startShown open items, then how many more.
func TestStartReminder(t *testing.T) {
	var l List
	for i := 1; i <= startShown+3; i++ {
		l.Items = append(l.Items, Shown{ID: i, Text: "t" + strconv.Itoa(i), Details: "d", Done: i == 1})
	}
	got := l.startReminder(true, "2h ago", nil, time.Now())
	if !strings.HasPrefix(got, "[dev todo] Your open to do list (kept from your last boss session, updated 2h ago):\n2. t2\n") ||
		!strings.Contains(got, "\n21. t21\n+2 more: dev todo\nCheck each still holds") || strings.Contains(got, "t22") {
		t.Errorf("StartReminder = %q", got)
	}
	if got := (List{Items: []Shown{{ID: 1, Text: "a", Done: true}}}).startReminder(false, "now", nil, time.Now()); got != "" {
		t.Errorf("all done: %q, want none", got)
	}
}

// A desktop boss without a list takes over the most recently changed list with open items of an earlier boss,
// once: the file moves, and a list it has already keeps it from asking again.
func TestAdoptDesktop(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Unix(1700000000, 0)
	for i, id := range []string{"local_a", "local_b", "local_live", "local_emptied"} {
		s, err := Desktop(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(Item{Text: id}, now.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	// Newest, but emptied: not taken
	emptied, _ := Desktop("local_emptied")
	if err := emptied.Clear(now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	asked := 0
	earlier := func() (func(string) bool, error) {
		asked++
		return func(id string) bool { return id != "local_live" }, nil
	}
	s, err := Desktop("local_new")
	if err != nil {
		t.Fatal(err)
	}
	if adopted, err := s.AdoptDesktop(earlier); err != nil || !adopted {
		t.Fatalf("AdoptDesktop = %v, %v; want adopted", adopted, err)
	}
	if l, _ := s.Read(now); !slices.Equal(ids(l), []string{"1 local_b"}) {
		t.Errorf("adopted %q, want local_b's list (newest of the earlier ones)", ids(l))
	}
	b, _ := Desktop("local_b")
	if _, err := os.Stat(b.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("local_b's file still there (%v): adopted twice", err)
	}
	if adopted, err := s.AdoptDesktop(earlier); err != nil || adopted || asked != 1 {
		t.Errorf("again: adopted %v, err %v, asked %d; want nothing, earlier not asked", adopted, err, asked)
	}
	none, _ := Desktop("local_none")
	if adopted, err := none.AdoptDesktop(func() (func(string) bool, error) {
		return func(string) bool { return false }, nil
	}); err != nil || adopted {
		t.Errorf("no earlier list: adopted %v, err %v", adopted, err)
	}
	if _, err := os.Stat(none.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no earlier list made a file (%v)", err)
	}
}

// A list it can't read is skipped and reported; the newest readable one is still taken over.
func TestAdoptDesktopUnreadable(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	good, _ := Desktop("local_good")
	if _, err := good.Add(Item{Text: "kept"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(good.path), "desktop-local_bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := Desktop("local_new")
	adopted, err := s.AdoptDesktop(func() (func(string) bool, error) { return func(string) bool { return true }, nil })
	if !adopted || err == nil || !strings.Contains(err.Error(), "desktop-local_bad.json") {
		t.Errorf("AdoptDesktop = %v, %v; want local_good's list and local_bad's error", adopted, err)
	}
}

// MarkGone reads the workers only when an open item has one, and the reminders show gone items.
func TestMarkGone(t *testing.T) {
	read := 0
	workers := func() ([]Session, error) { read++; return []Session{{ID: "live", Name: "live"}}, nil }
	l := List{Items: []Shown{{ID: 1, Text: "a", On: "Ola"}}}
	if err := l.MarkGone(workers); err != nil || read != 0 {
		t.Errorf("no linked item: %v, %d reads; want none", err, read)
	}
	l.Items = append(l.Items,
		Shown{ID: 2, Text: "b", On: "live", Session: &Session{ID: "live", Name: "live"}},
		Shown{ID: 3, Text: "c", On: "old", Session: &Session{ID: "old", Name: "old"}},
		Shown{ID: 4, Text: "d", On: "old", Session: &Session{ID: "old", Name: "old"}, Done: true})
	if err := l.MarkGone(workers); err != nil || read != 1 {
		t.Fatalf("MarkGone: %v, %d reads", err, read)
	}
	if got := []bool{l.Items[0].Gone, l.Items[1].Gone, l.Items[2].Gone, l.Items[3].Gone}; !slices.Equal(got, []bool{false, false, true, false}) {
		t.Errorf("gone = %v, want only the open item on old", got)
	}
	if got := l.Reminder(nil, time.Now()); !strings.Contains(got, "(dev todo add --replaces <n>, with --details when it is the user's and has none):\n3. c (on old, session gone)\nThe rest:\n1. a (on Ola) (no details)\n2. b (on live)\n") {
		t.Errorf("Reminder = %q", got)
	}
}

// An answer picks an option by number or label, "(Recommended)" and case aside, else is the user's own words.
func TestPick(t *testing.T) {
	opts := []string{"Merge (Recommended)", "Wait for review"}
	for _, tt := range []struct{ arg, want, err string }{
		{"1", "Merge", ""},
		{"2", "Wait for review", ""},
		{" wait FOR review ", "Wait for review", ""},
		{"merge (recommended)", "Merge", ""},
		{"after the release", "after the release", ""},
		{"3", "", "option 3: it has 2 (1-2)"},
		{"0", "", "option 0: it has 2 (1-2)"},
		{"  ", "", "empty answer"},
	} {
		got, err := Pick(opts, tt.arg)
		if got != tt.want || (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("Pick(%q) = %q, %v; want %q, %q", tt.arg, got, err, tt.want, tt.err)
		}
	}
	if got, err := Pick([]string{"30", "60 (Recommended)"}, "60"); got != "60" || err != nil {
		t.Errorf("a number that is a label: Pick(60) = %q, %v; want 60", got, err)
	}
	if got, err := Pick(nil, "2"); got != "2" || err != nil {
		t.Errorf("no options: Pick(2) = %q, %v; want the text", got, err)
	}
}

// An ask keeps its options through a replace; answering ticks it with the answer, once; an item on someone else
// isn't the user's to answer.
func TestAnswer(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Merge #148?", Options: []string{"Merge (Recommended)", "Wait"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "Staging", On: "Marek"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(id, Item{Text: "Merge #148 now?"}, now); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now); !slices.Equal(l.Items[0].Options, []string{"Merge (Recommended)", "Wait"}) {
		t.Errorf("options after replace: %+v", l.Items[0])
	}
	if _, err := s.Answer(2, "", "ok", 0, now); err == nil || err.Error() != "item 2 is on Marek, not the user's to answer" {
		t.Errorf("answer an item on Marek: %v", err)
	}
	if _, err := s.Answer(id, "", "5", 0, now); err == nil {
		t.Error("option 5 of 2 answered")
	}
	if _, err := s.Answer(id, "Another question?", "2", 0, now); err == nil || !strings.Contains(err.Error(), `is "Merge #148 now?" now, not "Another question?"`) {
		t.Errorf("answer with another question: %v", err)
	}
	it, err := s.Answer(id, "Merge #148 now?", "2", 0, now)
	if err != nil || it.Text != "Merge #148 now?" || it.Answer != "Wait" || it.Done != now.Unix() {
		t.Errorf("Answer = %+v, %v", it, err)
	}
	if l := read(t, s, now); !l.Items[0].Done || l.Items[0].Answer != "Wait" {
		t.Errorf("after answer: %+v", l.Items[0])
	}
	if _, err := s.Answer(id, "", "1", 0, now); err == nil || err.Error() != `item 1 is answered already: the user answered "Wait" in the sidebar, a board or a shell, not "Merge"` {
		t.Errorf("second answer: %v, want answered already", err)
	}
	plain, _ := s.Add(Item{Text: "Answer Vince"}, now)
	if _, err := s.Answer(plain, "", "ok", 0, now); err == nil || !strings.Contains(err.Error(), "is no question") {
		t.Errorf("answer a plain item: %v, want refused", err)
	}
}

// An answer to an ask answered already elsewhere, once it left the list too, says who answered it, what and where, and
// whether it is the same answer: the manager's question for it may have been up all along. Numbers restart: only by
// the question's text.
func TestAnswerAnsweredElsewhere(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Filter row?", Options: []string{"A: chips", "B: label + filter row (Recommended)"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(id, "Filter row?", "B: label + filter row", "", "page", 0, now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Minute)
	if l := read(t, s, later); len(l.Items) != 0 {
		t.Fatalf("answered item still listed: %+v", l.Items)
	}
	for _, tt := range []struct {
		arg  string
		same bool
		want string
	}{
		{"2", true, `item 1 is answered already: the user answered "B: label + filter row" on the web page`},
		{"A: chips", false, `item 1 is answered already: the user answered "B: label + filter row" on the web page, not "A: chips"`},
	} {
		_, err := s.AnswerPick(id, "Filter row?", tt.arg, tt.arg, ViaManager, 0, later)
		var a Answered
		if !errors.As(err, &a) || a.Same != tt.same || a.Item.Via != ViaPage || err.Error() != tt.want {
			t.Errorf("late answer %q: %v (%+v), want %q", tt.arg, err, a, tt.want)
		}
	}
	if _, err := s.Answer(id, "", "2", 0, later); err == nil || err.Error() != "no open item 1" {
		t.Errorf("late answer without the question: %v, want no open item", err)
	}
	if _, err := s.Answer(id, "Other?", "2", 0, later); err == nil || err.Error() != "no open item 1" {
		t.Errorf("late answer to another question: %v, want no open item", err)
	}
	same := func(what string, err error, want bool) {
		t.Helper()
		var a Answered
		if !errors.As(err, &a) || a.Same != want {
			t.Errorf("%s: %v (same %v), want same %v", what, err, a.Same, want)
		}
	}
	// The user's pick decides, not what the manager relays; an item added after the pick is another
	_, err = s.AnswerPick(id, "Filter row?", "2", "A: chips", ViaManager, 0, later)
	same("a relay other than the pick", err, false)
	_, err = s.AnswerPick(id, "Filter row?", "2", "2", ViaManager, now.Unix(), later)
	same("a pick older than the item", err, false)
	_, err = s.AnswerPick(id, "Filter row?", "2", "2", ViaManager, now.Unix()+1, later)
	same("a pick newer than the item", err, true)
	// Its number given to a new item since
	if _, err := s.Add(Item{Text: "Ship it?", Options: []string{"Ship"}}, later); err != nil {
		t.Fatal(err)
	}
	_, err = s.AnswerPick(id, "Filter row?", "2", "2", ViaManager, 0, later)
	same("its number reused", err, true)
	// Typed answers match exactly
	free, _ := s.Add(Item{Text: "Branch?", Options: []string{"main"}}, later)
	if _, err := s.Answer(free, "Branch?", "Release/ABC", 0, later); err != nil {
		t.Fatal(err)
	}
	_, err = s.Answer(free, "Branch?", "release/abc", 0, later)
	same("a typed answer in another case", err, false)
}

// The open list a boss gets names an ask's options, so a cleared boss knows it still waits on the user.
func TestReminderAsk(t *testing.T) {
	l := List{Items: []Shown{{ID: 2, Text: "Merge?", Details: "d", Options: []string{"Merge (Recommended)", "Wait"}}}}
	if got := l.lines(0, time.Now()); got != "\n2. Merge? (asked, options: Merge (Recommended) · Wait)" {
		t.Errorf("lines = %q", got)
	}
}

// A board's answer carries the question it showed: numbers restart once a list empties, so a stale board's #1 may be a newer ask.
func TestAnswerQuestionGuard(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if _, err := s.Add(Item{Text: "Merge #148?", Options: []string{"Merge", "Wait"}}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Clear(now); err != nil {
		t.Fatal(err)
	}
	id, err := s.Add(Item{Text: "Release now?", Options: []string{"Merge", "Wait"}}, now)
	if err != nil || id != 1 {
		t.Fatalf("new ask: %d, %v, want #1 again", id, err)
	}
	if _, err := s.Answer(1, "Merge #148?", "Merge", 0, now); err == nil || !strings.Contains(err.Error(), "look at the list again") {
		t.Errorf("answer by the old question: %v, want refused", err)
	}
	if l := read(t, s, now); l.Items[0].Done {
		t.Error("refused answer ticked the item")
	}
	if it, err := s.Answer(1, "Release now?", "Wait", 0, now); err != nil || it.Answer != "Wait" {
		t.Errorf("answer by its own question: %+v, %v", it, err)
	}
}

// An answer relayed by the manager needs an item the user saw: added, or last replaced, before their latest prompt.
// A pick answers only with the option it picked, by label or number, case and "(Recommended)" aside.
func TestAnswerPick(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Merge #148?", Options: []string{"Merge (Recommended)", "Wait"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(id, "", "Wait", "Merge (Recommended)", "", 0, now); err == nil || !strings.Contains(err.Error(), `the user picked "Merge (Recommended)", not "Wait"`) {
		t.Errorf("another option: %v, want refused", err)
	}
	if it, err := s.AnswerPick(id, "", "1", "merge (recommended)", "", 0, now); err != nil || it.Answer != "Merge" {
		t.Errorf("AnswerPick = %+v, %v", it, err)
	}
	id, err = s.Add(Item{Text: "Branch?", Options: []string{"main"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(id, "", "release/abc", "Release/ABC", "", 0, now); err == nil {
		t.Error("free text with another case: answered, want refused")
	}
}

func TestAnswerBefore(t *testing.T) {
	s := store(t)
	added := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Merge #148?", Options: []string{"Merge", "Wait"}}, added)
	if err != nil {
		t.Fatal(err)
	}
	for _, before := range []int64{added.Unix() - 5, added.Unix()} {
		if _, err := s.Answer(id, "", "Merge", before, added); err == nil || !strings.Contains(err.Error(), "newer than the user's latest prompt") {
			t.Errorf("before %d: %v, want refused", before, err)
		}
	}
	if err := s.Replace(id, Item{Text: "Merge #148 now?"}, added.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Answer(id, "", "Merge", added.Unix()+30, added); err == nil {
		t.Error("an item replaced after the prompt answered")
	}
	if it, err := s.Answer(id, "", "Merge", added.Unix()+61, added); err != nil || it.Answer != "Merge" {
		t.Errorf("Answer = %+v, %v", it, err)
	}
	// A list from before items were stamped can't show the user saw it
	legacy, _ := s.Add(Item{Text: "Old?", Options: []string{"Yes", "No"}}, added)
	if err := s.update(added, func(f *file) error {
		f.Items[len(f.Items)-1].Added = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Answer(legacy, "", "Yes", added.Unix()+100, added); err == nil {
		t.Error("an unstamped item answered via the manager")
	}
}

func TestDiskReadErrors(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const socket = "/tmp/test/default"
	s, err := BotStore("app+api", socket)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DiskStore(socket, s.Boss()); err == nil || !strings.Contains(err.Error(), s.path) {
		t.Errorf("bad JSON in a hashed file: %v", err)
	}
	if err := os.WriteFile(s.path, []byte(`{"boss":"boss-other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := DiskStore(socket, s.Boss()); err != nil || ok {
		t.Errorf("accepted a different boss under the same key: %v, %v", ok, err)
	}
	// A regular file where a directory should be fails even when tests run as root.
	if err := os.Rename(dir, dir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AllFromDisk(socket, time.Now(), nil, true); err == nil {
		t.Error("unreadable list directory reported as empty")
	}
}

func TestAllNoServer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const socket = "/tmp/test/default"
	t.Setenv("TMUX", socket+",123,0")
	now := time.Unix(1800000000, 0)
	for _, name := range []string{"open", "finished", "empty"} {
		s, err := BotStore(name, socket)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set([]string{name}, now); err != nil {
			t.Fatal(err)
		}
		switch name {
		case "finished":
			err = s.Done([]int{1}, now)
		case "empty":
			err = s.Clear(now)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Minute)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] != "list-sessions" {
			t.Fatalf("unexpected tmux call: %v", args)
		}
		return "", &tmux.Error{Stderr: "no server running on " + socket, Err: errors.New("exit 1")}
	})
	all, err := All(c, now, nil, true, true)
	if err != nil || len(all) != 2 || all[0].Boss != "boss-finished" || len(all[0].Finished) != 1 || all[1].Boss != "boss-open" {
		t.Fatalf("lists: %+v, %v", all, err)
	}
	for _, l := range all {
		if !l.Closed || l.Source != "disk" || l.Err != nil {
			t.Errorf("disk list: %+v", l)
		}
	}
	if l, err := All(c, now, nil, true, false); err != nil || len(l) != 1 || l[0].Boss != "boss-open" {
		t.Errorf("open only: %+v, %v", l, err)
	}
	if l, err := All(c, now, nil, false, true); err != nil || len(l) != 0 {
		t.Errorf("live only: %+v, %v", l, err)
	}
	if l, err := AllFromDisk(socket, now, func(b string) bool { return b == "boss-finished" }, true); err != nil || len(l) != 1 || l[0].Boss != "boss-finished" {
		t.Errorf("filtered: %+v, %v", l, err)
	}
	s, ok, err := DiskStore(socket, "boss-empty")
	if err != nil || !ok || len(read(t, s, now).Items) != 0 {
		t.Errorf("empty list: found %v, %v", ok, err)
	}
	if err := s.Set([]string{"change"}, now); err == nil {
		t.Error("disk-only store accepted a write")
	}
	if _, ok, err := DiskStore(socket, "boss-missing"); err != nil || ok {
		t.Errorf("missing list: found %v, %v", ok, err)
	}
}

// All reads each boss session's list, by name: a session that isn't a boss and an empty list are left out, a list
// not read comes with why, a boss closed since list-sessions is left out.
func TestAll(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-z", "1") + tmux.FormatRow("w", "") + tmux.FormatRow("boss-a", "1") +
				tmux.FormatRow("boss-empty", "1") + tmux.FormatRow("boss-gone", "1") + tmux.FormatRow("boss-bad", "1"), nil
		case "display-message":
			name := strings.Trim(args[3], "=:")
			if name == "boss-gone" {
				return "", errors.New("can't find session")
			}
			return tmux.FormatRow("/tmp/tmux-1/default", name, "1", "$1", "1700000000"), nil
		case "has-session":
			if strings.Contains(args[2], "boss-gone") {
				return "", errors.New("can't find session")
			}
		}
		return "", nil
	})
	now := time.Now()
	for _, name := range []string{"boss-a", "boss-z", "boss-bad"} {
		s, err := ForPane(c, tmux.SessionTarget(name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Add(Item{Text: name + "'s"}, now); err != nil {
			t.Fatal(err)
		}
		if name == "boss-bad" {
			if err := os.WriteFile(s.path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	all, err := All(c, now, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range all {
		got = append(got, fmt.Sprintf("%s %q %v", l.Boss, ids(l.List), l.Err != nil))
	}
	want := []string{`boss-a ["1 boss-a's"] false`, `boss-bad [] true`, `boss-z ["1 boss-z's"] false`}
	if !slices.Equal(got, want) {
		t.Errorf("All = %q, want %q", got, want)
	}
}

// DoneText ticks only the user's own item that still reads the text a board showed.
func TestDoneText(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a"}, {Text: "b", On: "Marek"}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DoneText(1, "other", now); err == nil || !strings.Contains(err.Error(), "look at the list again") {
		t.Errorf("another text: %v", err)
	}
	if err := s.DoneText(2, "b", now); err == nil || !strings.Contains(err.Error(), "on Marek") {
		t.Errorf("an item on someone: %v", err)
	}
	if err := s.DoneText(9, "a", now); err == nil || err.Error() != "no open item 9" {
		t.Errorf("no item: %v", err)
	}
	if err := s.DoneText(1, "a", now); err != nil {
		t.Errorf("the item as shown: %v", err)
	}
	if err := s.DoneText(9, "a", now); !errors.As(err, new(Refused)) {
		t.Errorf("a refusal isn't Refused: %v", err)
	}
	if err := os.WriteFile(s.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.DoneText(1, "a", now); err == nil || errors.As(err, new(Refused)) {
		t.Errorf("an unreadable list is Refused: %v", err)
	}
}

// An item an older dev filed on its own boss's name, unlinked, is the user's: DoneText ticks it and Answer answers
// it; on another list, or linked to a session by that name, it stays someone else's.
func TestOwnNameItem(t *testing.T) {
	s := store(t)
	s.boss = "boss-a"
	now := time.Unix(1700000000, 0)
	for _, it := range []Item{{Text: "a", On: "boss-a"}, {Text: "b?", On: "Boss-A", Options: []string{"Yes", "No"}},
		{Text: "c", On: "boss-a", Session: &Session{ID: "boss-a", Name: "boss-a"}}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DoneText(1, "a", now); err != nil {
		t.Errorf("own name: %v", err)
	}
	if _, err := s.Answer(2, "b?", "Yes", 0, now); err != nil {
		t.Errorf("own name, case aside: %v", err)
	}
	if err := s.DoneText(3, "c", now); err == nil {
		t.Error("linked to a session: ticked")
	}
	if _, err := s.Add(Item{Text: "e", On: "boss-a"}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Start(placed(t, s, Owner{Name: "boss-a"}, 4, now), "e", "boss-a", now); err != nil {
		t.Errorf("own name: not started: %v", err)
	}
	other := store(t)
	if _, err := other.Add(Item{Text: "d", On: "boss-a"}, now); err != nil {
		t.Fatal(err)
	}
	if err := other.DoneText(1, "d", now); err == nil {
		t.Error("another list's boss: ticked")
	}
}

// An option splits into its label, the detail after " | " and its mark, wherever the mark is, and is stored with
// the mark last; a label without a detail reads as before.
func TestSplit(t *testing.T) {
	for _, tt := range []struct {
		o, stored string
		want      Choice
	}{
		{"Merge", "Merge", Choice{Label: "Merge"}},
		{"Merge (Recommended)", "Merge (Recommended)", Choice{Label: "Merge", Recommended: true}},
		{"Merge | ~1 day", "Merge | ~1 day", Choice{Label: "Merge", Detail: "~1 day"}},
		{"Merge | ~1 day (recommended)", "Merge | ~1 day (Recommended)", Choice{Label: "Merge", Detail: "~1 day", Recommended: true}},
		{"Merge (Recommended) | ~1 day", "Merge | ~1 day (Recommended)", Choice{Label: "Merge", Detail: "~1 day", Recommended: true}},
		{"A | b | c", "A | b | c", Choice{Label: "A", Detail: "b | c"}},
		{"a|b", "a|b", Choice{Label: "a|b"}},
		{"Merge |", "Merge", Choice{Label: "Merge"}},
		{"| detail", " | detail", Choice{Detail: "detail"}},
	} {
		got := Split(tt.o)
		if got != tt.want || got.String() != tt.stored {
			t.Errorf("Split(%q) = %+v %q, want %+v %q", tt.o, got, got.String(), tt.want, tt.stored)
		}
	}
	if l, rec := Label("Merge (Recommended) | ~1 day"); l != "Merge | ~1 day" || !rec {
		t.Errorf("Label = %q %v", l, rec)
	}
	if d := Detail("Merge | ~1 day (Recommended)"); d != "~1 day" {
		t.Errorf("Detail = %q", d)
	}
}

// An answer names an option by its label only: a board sends the option as stored, detail and all.
func TestPickDetail(t *testing.T) {
	opts := []string{"Merge | now, CI green (Recommended)", "Wait | ~1 day"}
	for _, tt := range []struct{ arg, want string }{
		{"Merge | now, CI green (Recommended)", "Merge"},
		{"wait", "Wait"},
		{"2", "Wait"},
		{"Wait | ~1 DAY", "Wait"},
		{"Merge | but only after CI", "Merge | but only after CI"},
		{"later | maybe", "later | maybe"},
	} {
		if got, err := Pick(opts, tt.arg); got != tt.want || err != nil {
			t.Errorf("Pick(%q) = %q, %v; want %q", tt.arg, got, err, tt.want)
		}
	}
	// An older ask's options sharing a label before " | " answer whole
	older := []string{"Deploy | staging", "Deploy | production (Recommended)"}
	for _, tt := range []struct{ arg, want string }{{"2", "Deploy | production"}, {"Deploy | staging", "Deploy | staging"}} {
		if got, err := Pick(older, tt.arg); got != tt.want || err != nil {
			t.Errorf("older Pick(%q) = %q, %v; want %q", tt.arg, got, err, tt.want)
		}
	}
}

// An ask's question over 100 characters and a label over 30 are refused, counted in characters, the label without its
// detail and mark; a replace refuses an ask's long new text, not a plain item's, nor an ask's kept text.
func TestAskCaps(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	q := strings.Repeat("ż", 99) + "?"
	label := strings.Repeat("ł", 30)
	id, err := s.Add(Item{Text: q, Options: []string{label + " | " + strings.Repeat("x", 80) + " (Recommended)", "No"}}, now)
	if err != nil {
		t.Fatalf("100 characters, a 30-character label: %v", err)
	}
	if _, err := s.Add(Item{Text: q + "?", Options: []string{"Yes"}}, now); err == nil || err.Error() != "question is 101 characters, at most 100: put the findings in --context lines or a file" {
		t.Errorf("101 characters: %v", err)
	}
	if _, err := s.Add(Item{Text: "Ok?", Options: []string{"Yes", label + "ł (Recommended)"}}, now); err == nil || !strings.Contains(err.Error(), "option 2's label") || !strings.HasSuffix(err.Error(), "is 31 characters, at most 30 (its detail and \" (Recommended)\" aside): put the rest after ' | '") {
		t.Errorf("31-character label: %v", err)
	}
	if err := s.Replace(id, Item{Text: q + "?"}, now); err == nil || !strings.Contains(err.Error(), "question is 101 characters") {
		t.Errorf("replace an ask with 101 characters: %v", err)
	}
	if err := s.Replace(id, Item{On: "Marek"}, now); err != nil {
		t.Errorf("replace keeping the text: %v", err)
	}
	four := []string{"a", "b", "c", "/tmp/d.md"}
	const over = "4 --context lines, at most 3 (two findings and a file's path): put the rest in --details or that file"
	if _, err := s.Add(Item{Text: "Ok?", Options: []string{"Yes"}, Context: four}, now); err == nil || err.Error() != over {
		t.Errorf("an ask with 4 context lines: %v", err)
	}
	if _, err := s.ReplaceAsk(id, Item{Context: four}, now); err == nil || err.Error() != over {
		t.Errorf("replace an ask with 4 context lines: %v", err)
	}
	if err := s.Replace(id, Item{Context: four[:3]}, now); err != nil {
		t.Errorf("3 context lines: %v", err)
	}
	if _, err := s.Add(Item{Text: "b", Context: four}, now); err != nil {
		t.Errorf("a plain item's 4 context lines: %v", err)
	}
	// An older dev's ask with more lines is kept, replaced and answered
	if err := s.update(now, func(f *file) error { f.Items[0].Context = four; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceAsk(id, Item{Text: "Ship?", On: Me, Options: []string{"Yes", "No"}}, now); err != nil {
		t.Errorf("replace an ask stored with 4 context lines: %v", err)
	}
	if l, err := s.Read(now); err != nil || !slices.ContainsFunc(l.Items, func(it Shown) bool { return it.ID == id && slices.Equal(it.Context, four) }) {
		t.Errorf("stored context not kept: %+v, %v", l.Items, err)
	}
	if it, err := s.Answer(id, "Ship?", "Yes", 0, now); err != nil || it.Answer != "Yes" {
		t.Errorf("answer an ask stored with 4 context lines: %+v, %v", it, err)
	}
	plain, _ := s.Add(Item{Text: "a"}, now)
	if err := s.Replace(plain, Item{Text: q + q}, now); err != nil {
		t.Errorf("a plain item's long text: %v", err)
	}
}

// An ask's context lines read back in order; a replace keeps them unless it gives new ones; the JSON carries them and
// each option's parts.
func TestContext(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Merge?", Options: []string{"Merge | CI green (Recommended)", "Wait"}, Context: []string{"CI green", "~/memo.md"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(id, Item{Text: "Merge now?"}, now); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s, now).Items[0].Context; !slices.Equal(got, []string{"CI green", "~/memo.md"}) {
		t.Errorf("context after a replace without it: %q", got)
	}
	if err := s.Replace(id, Item{Context: []string{"review in"}}, now); err != nil {
		t.Fatal(err)
	}
	l := read(t, s, now)
	if got := l.Items[0].Context; !slices.Equal(got, []string{"review in"}) {
		t.Errorf("context after a replace with it: %q", got)
	}
	data, err := json.Marshal(l.Items[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"context":["review in"]`, `"choices":[{"label":"Merge","detail":"CI green","recommended":true},{"label":"Wait"}]`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("json = %s, want %s", data, want)
		}
	}
	plain, _ := s.Add(Item{Text: "a"}, now)
	if data, _ := json.Marshal(read(t, s, now).Items[plain-1]); strings.Contains(string(data), "context") || strings.Contains(string(data), "choices") {
		t.Errorf("a plain item's json = %s, want no context nor choices", data)
	}
}

// placed is open item id of s placed on o's list as startItem places it; just its id when none.
func placed(t *testing.T, s Store, o Owner, id int, now time.Time) Shown {
	t.Helper()
	l := read(t, s, now)
	i := slices.IndexFunc(l.Items, func(it Shown) bool { return it.ID == id && !it.Done })
	if i < 0 {
		return Shown{ID: id}
	}
	l.Items = l.Items[i : i+1]
	l.SetStatus(o)
	return l.Items[0]
}

// Start marks the user's own open item once, while its text holds; Read says when it is late; --replaces clears it.
func TestStart(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	o := Owner{Name: "boss-x"}
	start := func(id int, text, to string, at time.Time) (Item, Item, error) {
		return s.Start(placed(t, s, o, id, at), text, to, at)
	}
	for _, it := range []Item{{Text: "a"}, {Text: "b", On: "Marek"}, {Text: "c?", Options: []string{"x", "y"}}} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		id         int
		text, want string
	}{
		{1, "other", "look at the list again"},
		{2, "b", "is in Waiting (Marek), not To do: only a To do card starts"},
		{3, "c?", "is a question"},
		{9, "a", "no open item 9"},
	} {
		if _, _, err := start(tt.id, tt.text, "boss-x", now); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("start %d %q: %v, want %q", tt.id, tt.text, err, tt.want)
		}
	}
	if _, _, err := start(1, "other", "boss-x", now); !errors.As(err, new(Refused)) {
		t.Errorf("a changed item's start: %v, want Refused", err)
	}
	it, prev, err := start(1, "a", "boss-x", now)
	if err != nil || prev.Started != nil || it.Started == nil || *it.Started != (Started{At: now.Unix(), To: "boss-x"}) {
		t.Fatalf("Start = %+v, %v", it, err)
	}
	if _, _, err := start(1, "a", "manager", now.Add(2*time.Minute)); err == nil || err.Error() != "item 1: already sent to boss-x 2m ago" {
		t.Errorf("second start: %v", err)
	}
	if sh := read(t, s, now.Add(StartLate-time.Second)).Items[0]; sh.Started == nil || sh.StartLate {
		t.Errorf("before StartLate: %+v", sh)
	}
	if sh := read(t, s, now.Add(StartLate)).Items[0]; !sh.StartLate {
		t.Errorf("at StartLate: %+v", sh)
	}
	it, prev, err = start(1, "a", "manager", now.Add(StartLate))
	if err != nil || *it.Started != (Started{At: now.Add(StartLate).Unix(), To: "manager"}) || *prev.Started != (Started{At: now.Unix(), To: "boss-x"}) {
		t.Errorf("a late start sent again = %+v, %+v, %v", it, prev, err)
	}
	if r := read(t, s, now).startReminder(false, "1m ago", nil, now); !strings.Contains(r, "1. a (the user asked to start it: start a worker") {
		t.Errorf("StartReminder doesn't name the start: %s", r)
	}
	if err := s.Unstart(1, now.Unix(), Item{}, now); err != nil || read(t, s, now).Items[0].Started.To != "manager" {
		t.Errorf("Unstart of another start changed it: %v", err)
	}
	if err := s.Unstart(1, now.Add(StartLate).Unix(), prev, now); err != nil || *read(t, s, now).Items[0].Started != *prev.Started {
		t.Errorf("Unstart didn't put back the earlier start: %v", err)
	}
	if err := s.Unstart(1, now.Unix(), Item{}, now); err != nil || read(t, s, now).Items[0].Started != nil {
		t.Errorf("Unstart: %v", err)
	}
	if _, _, err := start(1, "a", "boss-x", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(1, Item{On: "worker"}, now); err != nil {
		t.Fatal(err)
	}
	if sh := read(t, s, now).Items; slices.ContainsFunc(sh, func(x Shown) bool { return x.Started != nil }) {
		t.Errorf("--replaces kept the start: %+v", sh)
	}
}

// A quiet item reads back quiet and stays so through a replace that doesn't say it.
func TestQuiet(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	if _, err := s.Add(Item{Text: "test ask?", Options: []string{"A", "B"}, Quiet: true}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "real"}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Replace(1, Item{Text: "test ask 2?"}, now); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now); !l.Items[0].Quiet || l.Items[1].Quiet {
		t.Errorf("quiet = %v, %v; want true, false", l.Items[0].Quiet, l.Items[1].Quiet)
	}
}

// ReplaceAsk corrects an open ask in place: same number, its question kept, so a pick made before it still answers it
// with an option kept, never one it dropped or changed; refused for an item that is no ask, ticked or answered.
func TestReplaceAsk(t *testing.T) {
	s := store(t)
	asked := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Merge #148?", Options: []string{"Merge | now (Recommended)", "Wait | a day", "Drop"}, Context: []string{"wrong"}}, asked)
	if err != nil {
		t.Fatal(err)
	}
	fixed := asked.Add(time.Minute)
	if _, err := s.ReplaceAsk(id, Item{Options: []string{"Merge | now (Recommended)", "Wait | a week"}, Context: []string{"CI green"}, Link: "https://x/148"}, fixed); err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(fixed)
	if err != nil || len(l.Items) != 1 {
		t.Fatalf("Read = %+v, %v", l, err)
	}
	if it := l.Items[0]; it.ID != id || it.Text != "Merge #148?" || strings.Join(it.Options, "|") != "Merge | now (Recommended)|Wait | a week" ||
		strings.Join(it.Context, "|") != "CI green" || it.Link != "https://x/148" {
		t.Errorf("replaced = %+v", it)
	}
	// The pick came between the two: the user saw the question
	before := asked.Unix() + 30
	for _, tt := range []struct{ arg, want string }{
		{"Drop", `option "Drop" was changed or removed since`},
		{"Wait | a day", `option "Wait" was changed or removed since`},
	} {
		if _, err := s.AnswerPick(id, "Merge #148?", tt.arg, tt.arg, ViaManager, before, fixed); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("pick %q: %v, want %q", tt.arg, err, tt.want)
		}
	}
	if it, err := s.AnswerPick(id, "Merge #148?", "Merge", "Merge", ViaManager, before, fixed); err != nil || it.Answer != "Merge" {
		t.Errorf("a kept option: %+v, %v", it, err)
	}
	// The same pick relayed again after the user answered it elsewhere is the same answer
	var already Answered
	if _, err := s.AnswerPick(id, "Merge #148?", "Merge", "Merge", ViaManager, before, fixed); !errors.As(err, &already) || !already.Same {
		t.Errorf("relayed again: %v, want the same answer", err)
	}
	for _, tt := range []struct {
		id   int
		want string
	}{
		{id, "is answered or ticked"},
		{9, "no open item 9"},
	} {
		if _, err := s.ReplaceAsk(tt.id, Item{Context: []string{"x"}}, fixed); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("ReplaceAsk(%d): %v, want %q", tt.id, err, tt.want)
		}
	}
	// add --replaces keeps no pick from before it
	other, _ := s.Add(Item{Text: "Tag?", Options: []string{"Tag"}}, asked)
	if err := s.Replace(other, Item{Link: "https://x/1"}, fixed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(other, "Tag?", "Tag", "Tag", ViaManager, before, fixed); err == nil || !strings.Contains(err.Error(), "newer than the user's latest prompt") {
		t.Errorf("a pick from before add --replaces: %v, want refused", err)
	}
	plain, _ := s.Add(Item{Text: "Ship"}, fixed)
	if _, err := s.ReplaceAsk(plain, Item{Context: []string{"x"}}, fixed); err == nil || !strings.Contains(err.Error(), "is no question") {
		t.Errorf("ReplaceAsk(plain): %v, want refused", err)
	}
	// A new question starts afresh: a pick from before it no longer counts
	q, _ := s.Add(Item{Text: "Deploy?", Options: []string{"Yes", "No"}}, asked)
	if _, err := s.ReplaceAsk(q, Item{Text: "Deploy today?", Options: []string{"Yes", "No", "Later"}}, fixed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(q, "Deploy?", "Yes", "Yes", ViaManager, before, fixed); !errors.As(err, new(Rewritten)) {
		t.Errorf("a changed question: %v, want refused as rewritten", err)
	}
	if _, err := s.ReplaceAsk(q, Item{Options: []string{"Yes", strings.Repeat("x", 31)}}, fixed); err == nil || !strings.Contains(err.Error(), "at most 30") {
		t.Errorf("a long label: %v, want refused", err)
	}
}

// Corrections add up: the first ask's time and every option dropped since stay, an option given back can be picked
// again, and a new question drops both.
func TestReplaceAskTwice(t *testing.T) {
	s := store(t)
	asked := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Merge?", Options: []string{"Merge", "Wait", "Drop"}}, asked)
	if err != nil {
		t.Fatal(err)
	}
	before := asked.Unix() + 30
	for i, opts := range [][]string{{"Merge", "Wait"}, {"Merge", "Wait"}, {"Merge"}, {"Merge", "Wait"}} {
		if _, err := s.ReplaceAsk(id, Item{Options: opts}, asked.Add(time.Duration(i+1)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	now := asked.Add(10 * time.Minute)
	if _, err := s.AnswerPick(id, "Merge?", "Drop", "Drop", ViaManager, before, now); err == nil || !strings.Contains(err.Error(), `option "Drop" was changed or removed`) {
		t.Errorf("an option dropped two replaces ago: %v, want refused", err)
	}
	if _, err := s.AnswerPick(id, "Merge?", "Wait", "Merge", ViaManager, before, now); err == nil || !strings.Contains(err.Error(), `the user picked "Merge"`) {
		t.Errorf("arg other than the pick: %v, want refused", err)
	}
	if it, err := s.AnswerPick(id, "Merge?", "Wait", "Wait", ViaManager, before, now); err != nil || it.Answer != "Wait" {
		t.Errorf("an option given back: %+v, %v", it, err)
	}
	q, _ := s.Add(Item{Text: "Deploy?", Options: []string{"Yes", "No"}}, asked)
	if _, err := s.ReplaceAsk(q, Item{Text: "Deploy now?", Options: []string{"Yes"}}, asked.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(q, "Deploy now?", "Yes", "Yes", ViaManager, before, now); err == nil || !strings.Contains(err.Error(), "newer than the user's latest prompt") {
		t.Errorf("a new question picked before it: %v, want refused", err)
	}
	if it, err := s.AnswerPick(q, "Deploy now?", "No", "", "", 0, now); err != nil || it.Answer != "No" {
		t.Errorf("a new question keeps no dropped options: %+v, %v", it, err)
	}
	// A label alone names the option it still has; the option as stored before its detail changed is refused
	d, _ := s.Add(Item{Text: "Cache?", Options: []string{"Keep | free", "Drop"}}, asked)
	if _, err := s.ReplaceAsk(d, Item{Options: []string{"Keep | 2 GB", "Drop"}}, asked.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AnswerPick(d, "Cache?", "Keep | free", "", "", 0, now); err == nil || !strings.Contains(err.Error(), `option "Keep" was changed or removed`) {
		t.Errorf("the option as stored before: %v, want refused", err)
	}
	if it, err := s.AnswerPick(d, "Cache?", "Keep", "Keep", ViaManager, before, now); err != nil || it.Answer != "Keep" {
		t.Errorf("a label picked before its detail changed: %+v, %v", it, err)
	}
}

// The start list marks an open item without details that the user does or a person owes, never a worker's, the
// boss's own, a gone worker's or a test item, and ends with how to add them only when one is marked.
func TestReminderNoDetails(t *testing.T) {
	sess := &Session{ID: "w", Name: "w"}
	l := List{Items: []Shown{
		{ID: 1, Text: "bare"},
		{ID: 2, Text: "waits", On: "Ola"},
		{ID: 3, Text: "documented", Details: "d"},
		{ID: 4, Text: "worker's", On: "w", Session: sess},
		{ID: 5, Text: "own", On: Boss},
		{ID: 6, Text: "test", Quiet: true},
		{ID: 7, Text: "gone", On: "w", Session: sess, Gone: true},
		{ID: 8, Text: "done", Done: true},
		{ID: 10, Text: "start asked", Started: &Started{}},
		{ID: 9, Text: "pr", On: "Ola", Check: &sidebar.Check{Kind: sidebar.CheckBossClosed}},
		{ID: 11, Text: "plain", NoDetails: true},
	}}
	got := l.startReminder(false, "now", nil, time.Now())
	for _, want := range []string{"\n1. bare (no details)", "\n2. waits (on Ola) (no details)", "\n3. documented\n", "\n6. test\n", "\n11. plain\n", "\n9. pr (on Ola) ⚠ boss closed (no details)", "--details '<what it is and why"} {
		if !strings.Contains(got, want) {
			t.Errorf("StartReminder lacks %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "(no details)"); n != 4 {
		t.Errorf("%d marks, want 3 on items and 1 in the closing line:\n%s", n, got)
	}
	// A mark past the cut is not shown, so no closing line either
	var long List
	for i := 1; i <= startShown; i++ {
		long.Items = append(long.Items, Shown{ID: i, Text: "x", Details: "d"})
	}
	long.Items = append(long.Items, Shown{ID: 99, Text: "hidden"})
	if got := long.startReminder(false, "now", nil, time.Now()); strings.Contains(got, "no details") {
		t.Errorf("mark past the cut: %s", got)
	}
	if got := (List{Items: []Shown{{ID: 1, Text: "a", NoDetails: true}}}).startReminder(false, "now", nil, time.Now()); strings.Contains(got, "no details") {
		t.Errorf("only --no-details items: %s", got)
	}
	if got := (List{Items: []Shown{{ID: 1, Text: "a", Details: "d"}}}).startReminder(false, "now", nil, time.Now()); strings.Contains(got, "no details") {
		t.Errorf("all documented: %s", got)
	}
}

// A pick relayed for an ask whose question changed while the user was asked isn't its answer: it stays on the item
// as its earlier pick, shown when the ask is put again; a pick of the new question answers it.
func TestChangedAskKeepsEarlierPick(t *testing.T) {
	s := store(t)
	asked := time.Unix(1700000000, 0)
	fixed, before := asked.Add(time.Minute), asked.Unix()+30
	q, _ := s.Add(Item{Text: "Teams to Ernest, this text?", Options: []string{"This text", "In English"}}, asked)
	if _, err := s.ReplaceAsk(q, Item{Text: "Teams to Ernest: this Polish text, or in English?"}, fixed); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, err := s.AnswerPick(q, "Teams to Ernest, this text?", "This text", "This text", ViaManager, before, fixed)
		if !errors.As(err, new(Rewritten)) || !strings.Contains(err.Error(), `Their pick "This text" isn't its answer; it's kept on the item as its earlier pick: its card stays open`) {
			t.Fatalf("❌ a pick of the earlier question: %v, want refused, kept as the earlier pick", err)
		}
	}
	l, err := s.Read(fixed)
	if err != nil {
		t.Fatal(err)
	}
	it := l.Items[0]
	if it.Done || it.Answer != "" {
		t.Errorf("❌ answered with the earlier pick: %+v", it)
	}
	if it.Earlier == nil || it.Earlier.Pick != "This text" || it.Earlier.Question != "Teams to Ernest, this text?" {
		t.Errorf("❌ earlier = %+v, want the pick of the earlier question", it.Earlier)
	}
	// Another number's question, or a typed answer with no pick, keeps nothing
	if _, err := s.AnswerPick(q, "Something else?", "This text", "This text", ViaManager, before, fixed); err == nil || errors.As(err, new(Rewritten)) {
		t.Errorf("❌ a question the item never read: %v, want refused as another item", err)
	}
	// Asked again: the pick of the new question answers it
	again := fixed.Add(time.Minute)
	got, err := s.AnswerPick(q, "Teams to Ernest: this Polish text, or in English?", "This text", "This text", ViaManager, again.Unix(), again)
	if err != nil || got.Answer != "This text" {
		t.Fatalf("❌ the pick asked again: %+v, %v", got, err)
	}
	// Reopened, it is asked afresh: no earlier pick
	if re, err := s.Reopen(q, got.Text, again); err != nil || re.Earlier != nil || re.Was != nil {
		t.Errorf("❌ reopened: %+v, %v, want no earlier pick", re, err)
	}
}

func TestReplacedAddedStamp(t *testing.T) {
	at := time.Date(2026, 11, 26, 12, 34, 59, 0, time.Local)
	for _, delay := range []time.Duration{0, time.Hour} {
		s := store(t)
		id, err := s.Add(Item{Text: "first", Details: "details"}, at)
		if err != nil {
			t.Fatal(err)
		}
		now := at.Add(delay)
		for _, title := range []string{"second", "third"} {
			if err := s.Replace(id, Item{Text: title}, now); err != nil {
				t.Fatal(err)
			}
			l := read(t, s, now)
			if got := l.startReminder(false, "just now", nil, now); !strings.Contains(got, title+" (added 2026-11-26 12:34)") {
				t.Errorf("delay %v: got %q", delay, got)
			}
		}
	}
}

func TestReplaceAskRenamed(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Review (2 of 5)?", Options: []string{"Yes"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		text string
		want bool
	}{{"Review (3 of 5)?", false}, {"Send it?", true}} {
		got, err := s.ReplaceAsk(id, Item{Text: tt.text}, now)
		if err != nil || got != tt.want {
			t.Errorf("replace %q: renamed %v, %v, want %v", tt.text, got, err, tt.want)
		}
	}
}

func TestRewrittenAskReusedNumber(t *testing.T) {
	for _, prior := range []string{"clear", "answer"} {
		t.Run(prior, func(t *testing.T) {
			s := store(t)
			now := time.Unix(1700000000, 0)
			original := Item{Text: "Ship?", Options: []string{"Yes"}}
			id, err := s.Add(original, now)
			if err != nil {
				t.Fatal(err)
			}
			picked := now.Add(time.Second)
			now = now.Add(time.Minute)
			if prior == "answer" {
				if _, err := s.Answer(id, original.Text, "Yes", 0, now); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
			} else if err := s.Clear(now); err != nil {
				t.Fatal(err)
			}
			reused, err := s.Add(original, now)
			if err != nil || reused != id {
				t.Fatalf("re-add got item %d, %v; want %d", reused, err, id)
			}
			if prior == "answer" {
				picked = now.Add(time.Second)
			}
			now = now.Add(2 * time.Second)
			if _, err := s.ReplaceAsk(id, Item{Text: "Ship tomorrow?"}, now); err != nil {
				t.Fatal(err)
			}
			_, err = s.AnswerPick(id, original.Text, "Yes", "Yes", ViaManager, picked.Unix(), now)
			got := read(t, s, now).Items[0].Earlier
			if prior == "answer" {
				if !errors.As(err, new(Rewritten)) || got == nil || got.Pick != "Yes" {
					t.Fatalf("new pick: %v, saved %+v", err, got)
				}
			} else if err == nil || errors.As(err, new(Rewritten)) || got != nil {
				t.Fatalf("stale pick: %v, saved %+v", err, got)
			}
		})
	}
}

func TestRewrittenRefusalReportsOnlySavedPick(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	id, err := s.Add(Item{Text: "Ship?", Options: []string{"Yes"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := now.Add(time.Minute)
	if _, err := s.ReplaceAsk(id, Item{Text: "Ship tomorrow?"}, rewritten); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = s.AnswerPick(id, "Ship?", "Yes", "Yes", ViaManager, now.Unix()+1, rewritten)
	if !errors.As(err, new(*os.PathError)) || errors.As(err, new(Rewritten)) {
		t.Fatalf("want write error without a claim that the pick was saved: %v", err)
	}
	if got := read(t, s, rewritten).Items[0].Earlier; got != nil {
		t.Fatalf("unexpected saved pick: %+v", got)
	}
}

// A list an older dev wrote, at its cap with the state note and with earlier questions without their times, loses nothing:
// also one a still running older dev rewrote, dropping created and was_asked.
func TestOlderDevList(t *testing.T) {
	s := store(t)
	now := time.Unix(1700000000, 0)
	var notes []string
	for i := 1; i < MaxNotes; i++ {
		notes = append(notes, fmt.Sprintf(`{"id":%d,"kind":"decided","text":"d%d","added":1699990000}`, i, i))
	}
	notes = append(notes, `{"id":12,"kind":"state","text":"hand-off","added":1699990000}`)
	old := `{"items":[{"id":1,"text":"Now?","options":["Yes","No"],"added":1699999000,"was":["First?","Second?"],` +
		`"earlier":{"question":"First?","pick":"No","at":1699999100}}],"next":2,"updated":1699999000,"notes":[` + strings.Join(notes, ",") + `],"next_note":13}`
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now); len(l.Items) != 1 || l.Items[0].Earlier == nil || l.Items[0].Earlier.Pick != "No" {
		t.Fatalf("read: %+v", l.Items)
	}
	if _, dropped, err := s.AddNoteDropping(Note{Kind: NoteRisk, Text: "new"}, now); err != nil || dropped != nil {
		t.Fatalf("note at an older list's cap: dropped %+v, %v", dropped, err)
	}
	if got, err := s.Notes(now); err != nil || len(got) != MaxNotes+1 {
		t.Fatalf("%d notes, %v, want all kept", len(got), err)
	}
	pick := func(question string) {
		t.Helper()
		_, err := s.AnswerPick(1, question, "Yes", "Yes", ViaManager, now.Unix(), now)
		if e := read(t, s, now).Items[0].Earlier; !errors.As(err, new(Rewritten)) || e == nil || e.Question != question || e.Pick != "Yes" {
			t.Errorf("pick of %q: %v, kept %+v", question, err, e)
		}
	}
	pick("Second?")
	if _, err := s.ReplaceAsk(1, Item{Text: "Later?"}, now); err != nil {
		t.Fatal(err)
	}
	pick("First?")
	pick("Now?")
	if it := read(t, s, now).Items[0]; it.Created != 1699999000 {
		t.Errorf("created %d, want the older list's added time", it.Created)
	}
}

// Expire stores an older dev's list anew, once, so that dev doesn't tick the user's item.
func TestExpireStoresPlainUntil(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	due := now.Unix() - 60
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, fmt.Appendf(nil, `{"items":[{"id":1,"text":"mail","until":%d,"added":%d}],"updated":5,"next":2}`, due, due-60), 0o600); err != nil {
		t.Fatal(err)
	}
	var before os.FileInfo
	for range 2 {
		if n, err := s.Expire(now, nil); n != 0 || err != nil {
			t.Fatalf("Expire = %d, %v", n, err)
		}
		if f := rawFile(t, s); f.Items[0].Until != due+keptOpen || f.Items[0].Done != 0 || f.Updated != 5 {
			t.Errorf("stored %+v", f)
		}
		info, err := os.Stat(s.path)
		if err != nil {
			t.Fatal(err)
		}
		if before != nil && !os.SameFile(before, info) {
			t.Error("written again")
		}
		before = info
	}
}

// An item an older dev gave to a worker keeps the stored time: passed by then, it reads without one, open; else it ticks
// at it.
func TestOlderDevHandsOn(t *testing.T) {
	s := store(t)
	now := time.Unix(1_800_000_000, 0)
	raw := fmt.Sprintf(`{"items":[{"id":1,"text":"passed","on":"w","session":{"id":"w","name":"w"},"until":%d,"added":%d},{"id":2,"text":"to come","on":"w","session":{"id":"w","name":"w"},"until":%d,"added":%[2]d}],"next":3}`,
		now.Unix()-60+keptOpen, now.Unix(), now.Unix()+60+keptOpen)
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if l := read(t, s, now); len(l.Items) != 2 || l.Items[0].Done || l.Items[0].Until != 0 || l.Items[1].Done || l.Items[1].Until != now.Unix()+60 {
		t.Errorf("read: %+v", l.Items)
	}
	if l := read(t, s, now.Add(time.Minute)); len(l.Items) != 2 || l.Items[0].Done || !l.Items[1].Done {
		t.Errorf("at its time: %+v", l.Items)
	}
}

func TestSnapshotAllLeavesEarlierKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-sessions" {
			return tmux.FormatRow("boss-p", "1"), nil
		}
		return tmux.FormatRow("/tmp/tmux-1/default", "boss-p", "1", "$4", "1700000000"), nil
	})
	old, err := open("/tmp/tmux-1/default-$4-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := old.Add(Item{Text: "kept"}, now); err != nil {
		t.Fatal(err)
	}
	lists, err := SnapshotAll(c, now)
	if err != nil || len(lists) != 1 || !slices.Equal(ids(lists[0].List), []string{"1 kept"}) {
		t.Fatal(lists, err)
	}
	if _, err := os.Stat(old.path); err != nil {
		t.Fatal("migrated during snapshot", err)
	}
}
