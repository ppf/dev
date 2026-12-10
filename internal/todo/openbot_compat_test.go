package todo

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

func stripOpenBotList(t *testing.T, raw string) string {
	t.Helper()
	var f file
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	f.OpenBot = nil
	for i := range f.Items {
		f.Items[i].OpenBot = nil
	}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal stripped list: %v", err)
	}
	return string(b)
}

func stripOpenBotDone(t *testing.T, raw string) string {
	t.Helper()
	if raw == "" {
		return ""
	}
	var items []Item
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatalf("unmarshal done: %v", err)
	}
	for i := range items {
		items[i].OpenBot = nil
	}
	b, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal stripped done: %v", err)
	}
	return string(b)
}

func runOffListChanges(t *testing.T, s Store, check func(string, string, string)) {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	q := Item{Text: "Choose?", Options: []string{"Yes (Recommended)", "No"}}
	saved := func(step string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		list, err := os.ReadFile(s.path)
		if err != nil {
			t.Fatal(err)
		}
		done, err := os.ReadFile(s.donePath())
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		check(step, string(list), string(done))
	}
	id, err := s.Add(q, now)
	saved("add ask", err)
	_, err = s.AnswerPick(id, q.Text, "Yes", "", ViaPage, 0, now.Add(time.Second))
	saved("answer", err)
	_, err = s.Reopen(id, q.Text, now.Add(2*time.Second))
	saved("reopen", err)
	q.Text = "Decide?"
	qDec := q
	qDec.Type = "work_order"
	decided, err := s.Decide(qDec, testReason("Agreed"), now.Add(10*time.Second))
	saved("decide", err)
	_, _, err = s.Overrule(decided, q.Text, "No", "", now.Add(11*time.Second))
	saved("overrule", err)
	work, err := s.Add(Item{Text: "Work"}, now.Add(20*time.Second))
	saved("add work", err)
	saved("done", s.WithResult("Finished").Done([]int{work}, now.Add(21*time.Second)))
	saved("clear", s.Clear(now.Add(30*time.Second)))
}

func TestOpenBotOffMatchesOriginMainListAndDoneBytes(t *testing.T) {
	// Captured from origin/main (3d8a35de) by runOffListChanges.
	// With R2 recording enabled everywhere, removing openbot fields must still match origin/main bytes.
	want := []struct{ step, list, done string }{
		{"add ask", `{"items":[{"id":1,"text":"Choose?","options":["Yes (Recommended)","No"],"added":1800000000,"created":1800000000}],"updated":1800000000,"next":2,"boss":"boss-trial"}`, ``},
		{"answer", `{"items":[{"id":1,"text":"Choose?","done":1800000001,"options":["Yes (Recommended)","No"],"done_by":"you","answer":"Yes","via":"page","added":1800000000,"created":1800000000}],"updated":1800000001,"next":2,"boss":"boss-trial"}`, ``},
		{"reopen", `{"items":[{"id":1,"text":"Choose?","options":["Yes (Recommended)","No"],"added":1800000002,"created":1800000000}],"updated":1800000002,"next":2,"boss":"boss-trial"}`, ``},
		{"decide", `{"items":[{"id":1,"text":"Choose?","options":["Yes (Recommended)","No"],"added":1800000002,"created":1800000000},{"id":2,"text":"Decide?","done":1800000010,"options":["Yes (Recommended)","No"],"done_by":"boss-trial","answer":"Yes","added":1800000010,"created":1800000010,"decided":{"by":"boss","pick":"Yes (Recommended)","over":["No"],"why":"Agreed","knew":"facts checked","basis":"agreed plan","unless":"conditions change","at":1800000010},"type":"work_order"}],"updated":1800000010,"next":3,"boss":"boss-trial"}`, ``},
		{"overrule", `{"items":[{"id":1,"text":"Choose?","options":["Yes (Recommended)","No"],"added":1800000002,"created":1800000000},{"id":2,"text":"Decide?","done":1800000011,"options":["Yes (Recommended)","No"],"done_by":"you","answer":"No","added":1800000011,"created":1800000010,"type":"work_order"}],"updated":1800000011,"next":3,"boss":"boss-trial"}`, ``},
		{"add work", `{"items":[{"id":1,"text":"Choose?","options":["Yes (Recommended)","No"],"added":1800000002,"created":1800000000},{"id":3,"text":"Work","added":1800000020,"created":1800000020}],"updated":1800000020,"next":4,"boss":"boss-trial"}`, `[{"id":2,"text":"Decide?","done":1800000011,"options":["Yes (Recommended)","No"],"done_by":"you","answer":"No","added":1800000011,"created":1800000010,"type":"work_order"}]`},
		{"done", `{"items":[{"id":1,"text":"Choose?","options":["Yes (Recommended)","No"],"added":1800000002,"created":1800000000},{"id":3,"text":"Work","done":1800000021,"result":"Finished","done_by":"boss-trial","added":1800000020,"created":1800000020}],"updated":1800000021,"next":4,"boss":"boss-trial"}`, `[{"id":2,"text":"Decide?","done":1800000011,"options":["Yes (Recommended)","No"],"done_by":"you","answer":"No","added":1800000011,"created":1800000010,"type":"work_order"}]`},
		{"clear", `{"items":null,"updated":1800000030,"next":1,"boss":"boss-trial"}`, `[{"id":3,"text":"Work","done":1800000021,"result":"Finished","done_by":"boss-trial","added":1800000020,"created":1800000020},{"id":2,"text":"Decide?","done":1800000011,"options":["Yes (Recommended)","No"],"done_by":"you","answer":"No","added":1800000011,"created":1800000010,"type":"work_order"}]`},
	}
	for name, flag := range map[string]string{"unset": "", "explicit off": "bot = false\n"} {
		t.Run(name, func(t *testing.T) {
			s, enable := botProjectFixture(t, "trial")
			enable(false)
			path, err := config.DefaultPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("[[project]]\nname = 'trial'\npath = '/tmp/trial'\n"+flag), 0o600); err != nil {
				t.Fatal(err)
			}
			i := 0
			runOffListChanges(t, s, func(step, list, done string) {
				entry := want[i]
				i++
				gotList := stripOpenBotList(t, list)
				gotDone := stripOpenBotDone(t, done)
				if step != entry.step || gotList != entry.list || gotDone != entry.done {
					t.Errorf("%s bytes differ from origin/main (excluding openbot)\nlist: %s\nwant: %s\ndone: %s\nwant: %s", step, gotList, entry.list, gotDone, entry.done)
				}
			})
			if i != len(want) {
				t.Fatalf("checked %d snapshots, want %d", i, len(want))
			}
			events, err := s.ReadJournal(time.Unix(1_800_000_040, 0))
			if err != nil {
				t.Fatalf("read journal: %v", err)
			}
			if len(events) != 6 {
				t.Fatalf("expected 6 recorded events with bot off, got %d: %+v", len(events), events)
			}
		})
	}
}
