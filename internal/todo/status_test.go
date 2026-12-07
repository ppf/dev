package todo

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/wait"
)

// OwnerOf takes the sessions the boss started, by id or name, not itself nor another boss's.
func TestOwnerOf(t *testing.T) {
	live := []sidebar.Session{
		{Name: "boss-x", ID: "$1", Boss: true},
		{Name: "w1", StartedBy: sidebar.Starter("$1", "boss-x", true)},
		{Name: "w2", StartedBy: "boss-x"},
		{Name: "other", StartedBy: sidebar.Starter("$9", "boss-y", true)},
	}
	o := OwnerOf(live, "boss-x", true, WorkerCounts(live))
	if o.Name != "boss-x" || !o.Closed || o.Unread || len(o.Workers) != 2 || o.Workers[0].Name != "w1" || o.Workers[1].Name != "w2" {
		t.Errorf("OwnerOf = %+v, want boss-x closed with w1 and w2", o)
	}
	// A boss not listed: an open one's workers can't be told, a closed one's needn't be
	if o := OwnerOf(live, "boss-gone", false, nil); !o.Unread || len(o.Workers) != 0 {
		t.Errorf("OwnerOf(open boss not listed) = %+v, want unread", o)
	}
	if o := OwnerOf(nil, "boss-gone", true, nil); o.Unread || !o.Closed {
		t.Errorf("OwnerOf(closed boss) = %+v, want closed, not unread", o)
	}
}

// Status takes the first that holds, where several do.
func TestStatus(t *testing.T) {
	merged := &sidebar.Check{Kind: sidebar.CheckMerged, PR: 7}
	unchanged := &sidebar.Check{Kind: sidebar.CheckUnchanged}
	link := func(n string) *Session { return &Session{ID: n, Name: n} }
	held := wait.Wait{Until: time.Now().Add(time.Hour)}
	workers := []sidebar.Session{
		{Name: "busy", Agent: "Claude", State: agent.Working},
		{Name: "asking", Agent: "Claude", State: agent.Waiting, Deciding: true},
		{Name: "asked", Agent: "Claude", State: agent.Idle, Note: sidebar.NoteAsks + ": which one?", BossRuns: true},
		{Name: "asked-alone", Agent: "Claude", State: agent.Idle, Note: sidebar.NoteAsks + ": which one?"},
		{Name: "asked-dialog", Agent: "Claude", State: agent.Waiting, Deciding: true, Note: sidebar.NoteAsks + ": which one?", BossRuns: true},
		{Name: "asked-working", Agent: "Claude", State: agent.Working, Note: sidebar.NoteAsks + ": which one?"},
		{Name: "failed", Agent: "Claude", State: agent.Idle, Note: sidebar.NoteFailed + ": API error"},
		{Name: "stuck", Agent: "Claude", State: agent.Working, Note: sidebar.NoteStuck + ": no progress for 20m"},
		{Name: "planned", Agent: "Claude", State: agent.Idle, Wait: held},
		{Name: "limited", Agent: "Claude", State: agent.Idle, Resume: true, Note: sidebar.NoteFailed + ": rate limit"},
		{Name: "resting", Agent: "Claude", State: agent.Idle},
		{Name: "shell"},
	}
	live := Owner{Name: "boss-x", Workers: workers}
	for _, tt := range []struct {
		name     string
		owner    Owner
		it       Shown
		want, on string
	}{
		{"ticked", live, Shown{Done: true, On: "busy"}, "", ""},
		{"closed", Owner{Name: "boss-x", Closed: true}, Shown{On: "Ola", Check: &sidebar.Check{Kind: sidebar.CheckBossClosed}}, StatusBossClosed, "Ola"},
		{"closed, own name, PR merged", Owner{Name: "boss-x", Closed: true}, Shown{On: "boss-x", Check: merged}, StatusCheck, ""},
		{"closed, PR merged", Owner{Name: "boss-x", Closed: true}, Shown{On: "Ola", Check: merged}, StatusCheck, "Ola"},
		{"closed ask", Owner{Name: "boss-x", Closed: true}, Shown{Options: []string{"a", "b"}}, StatusBossClosed, ""},
		{"ask", live, Shown{Options: []string{"a", "b"}, Check: merged}, StatusDecide, ""},
		{"ask handed to a worker", live, Shown{Options: []string{"a", "b"}, On: "busy", Session: link("busy")}, StatusWorking, "busy"},
		{"linked to a worker named as the boss, case aside", Owner{Name: "boss-x", Workers: []sidebar.Session{{Name: "Boss-X", Agent: "Claude", State: agent.Working}}},
			Shown{On: "Boss-X", Session: link("Boss-X")}, StatusWorking, "Boss-X"},
		{"no one", live, Shown{}, StatusYours, ""},
		{"started, PR merged", live, Shown{Started: &Started{To: "boss-x"}, Check: merged}, StatusStarting, "boss-x"},
		{"started, boss closed", Owner{Name: "boss-x", Closed: true}, Shown{Started: &Started{To: sidebar.Manager}}, StatusStarting, sidebar.Manager},
		{"no one, unchanged", live, Shown{Check: unchanged}, StatusYours, ""},
		{"no one, PR merged", live, Shown{Check: merged}, StatusCheck, ""},
		{"its own boss", live, Shown{On: "Boss-X"}, StatusYours, ""},
		{"own boss, workers unread", Owner{Name: "boss-x", Unread: true}, Shown{On: "boss-x"}, StatusYours, ""},
		{"on someone, workers unread", Owner{Unread: true}, Shown{On: "busy", Session: link("busy")}, "", ""},
		{"linked, gone", live, Shown{On: "old", Session: link("old"), Check: merged}, StatusGone, "old"},
		{"linked to a session it didn't start", live, Shown{On: "other", Session: link("other")}, StatusGone, "other"},
		{"dialog", live, Shown{On: "asking", Session: link("asking"), Check: merged}, StatusBlocked, "asking"},
		{"turn ended on a question: its boss answers", live, Shown{On: "asked"}, StatusAsks, "asked"},
		{"turn ended on a question, PR merged", live, Shown{On: "asked", Session: link("asked"), Check: merged}, StatusAsks, "asked"},
		{"a question no running boss answers (inbox off, coordinator gone, outside)", live, Shown{On: "asked-alone", Session: link("asked-alone")}, StatusBlocked, "asked-alone"},
		{"a question, then a dialog", live, Shown{On: "asked-dialog", Session: link("asked-dialog")}, StatusBlocked, "asked-dialog"},
		{"a question, working again", live, Shown{On: "asked-working", Session: link("asked-working")}, StatusWorking, "asked-working"},
		{"on boss: parked", live, Shown{On: Boss}, StatusParked, "boss-x"},
		{"on boss, doing", live, Shown{On: Boss, Doing: &Doing{Text: "x"}}, StatusWorking, "boss-x"},
		{"on boss, started", live, Shown{On: Boss, Started: &Started{To: "boss-x"}}, StatusIdle, "boss-x"},
		{"failed turn", live, Shown{On: "failed", Session: link("failed")}, StatusBlocked, "failed"},
		{"stuck note", live, Shown{On: "stuck", Session: link("stuck")}, StatusWorking, "stuck"},
		{"working, PR merged", live, Shown{On: "busy", Session: link("busy"), Check: merged}, StatusCheck, "busy"},
		{"working", live, Shown{On: "busy", Session: link("busy"), Check: unchanged}, StatusWorking, "busy"},
		{"unlinked worker by name", live, Shown{On: " BUSY"}, StatusWorking, "busy"},
		{"unlinked just before linking: the worker by name", live, Shown{On: "busy", Added: linked - 1}, StatusWorking, "busy"},
		{"unlinked since linking: a person, not a worker of that name", live, Shown{On: "busy", Added: linked}, StatusWaiting, "busy"},
		{"planned wait", live, Shown{On: "planned", Session: link("planned")}, StatusWaiting, "planned"},
		{"rate-limit resume", live, Shown{On: "limited", Session: link("limited")}, StatusWaiting, "limited"},
		{"resting", live, Shown{On: "resting", Session: link("resting")}, StatusIdle, "resting"},
		{"no agent", live, Shown{On: "shell", Session: link("shell")}, StatusIdle, "shell"},
		{"unlinked, no agent: a person", live, Shown{On: "shell"}, StatusWaiting, "shell"},
		{"person", live, Shown{On: "Ola"}, StatusWaiting, "Ola"},
		{"person, PR merged", live, Shown{On: "Ola", Check: merged}, StatusCheck, "Ola"},
	} {
		if got, on := tt.owner.Status(tt.it); got != tt.want || on != tt.on {
			t.Errorf("%s: Status = %q, %q; want %q, %q", tt.name, got, on, tt.want, tt.on)
		}
	}
}

// SetStatus fills each item's Status and StatusOn.
func TestSetStatus(t *testing.T) {
	l := List{Items: []Shown{{ID: 1}, {ID: 2, On: "Ola"}, {ID: 3, Done: true}}}
	l.SetStatus(Owner{Name: "boss-x"})
	for i, want := range [][2]string{{StatusYours, ""}, {StatusWaiting, "Ola"}, {"", ""}} {
		if got := [2]string{l.Items[i].Status, l.Items[i].StatusOn}; got != want {
			t.Errorf("item %d = %v, want %v", i+1, got, want)
		}
	}
}

// An item on a boss resting while its workers work is working, with their count, in progress even with its PR open; on
// a resting boss with none working it stays idle.
func TestSetStatusBossOnWorkers(t *testing.T) {
	live := []sidebar.Session{
		{Name: "manager", ID: "$1", Boss: true, Agent: "Claude", State: agent.Idle},
		{Name: "boss-dev", ID: "$2", Boss: true, StartedBy: "manager", Agent: "Claude", State: agent.Idle},
		{Name: "dev-w", ID: "$3", StartedBy: "boss-dev", Agent: "Claude", State: agent.Working},
		{Name: "boss-ops", ID: "$4", Boss: true, StartedBy: "manager", Agent: "Claude", State: agent.Idle},
	}
	l := List{Items: []Shown{
		{ID: 1, On: "boss-dev", Session: &Session{ID: "$2", Name: "boss-dev"}, PRState: PROpen},
		{ID: 2, On: "boss-ops", Session: &Session{ID: "$4", Name: "boss-ops"}},
	}}
	l.SetStatus(OwnerOf(live, "manager", false, WorkerCounts(live)))
	for i, want := range []string{"working boss-dev 1 progress", "idle boss-ops 0 progress"} {
		it := l.Items[i]
		if got := fmt.Sprintf("%s %s %d %s", it.Status, it.StatusOn, it.WorkersWorking, it.Column); got != want {
			t.Errorf("item %d = %q, want %q", it.ID, got, want)
		}
	}
	// Its workers rest: idle, the count cleared, back to Review for its open PR
	live[2].State = agent.Idle
	l.SetStatus(OwnerOf(live, "manager", false, WorkerCounts(live)))
	if it := l.Items[0]; it.Status != StatusIdle || it.WorkersWorking != 0 || it.Column != sidebar.ColumnReview {
		t.Errorf("after its workers rest: %s %d %s", it.Status, it.WorkersWorking, it.Column)
	}
}

// An item's count leaves out a working sub-boss, as the sidebar's does.
func TestSetStatusCountNoSubBoss(t *testing.T) {
	live := []sidebar.Session{
		{Name: "manager", ID: "$1", Boss: true, Agent: "Claude", State: agent.Idle},
		{Name: "boss-dev", ID: "$2", Boss: true, StartedBy: "manager", Agent: "Claude", State: agent.Idle},
		{Name: "boss-sub", ID: "$3", Boss: true, StartedBy: "boss-dev", Agent: "Claude", State: agent.Working},
		{Name: "w1", ID: "$4", StartedBy: "boss-sub", Agent: "Claude", State: agent.Working},
	}
	l := List{Items: []Shown{{On: "boss-dev", Session: &Session{ID: "$2", Name: "boss-dev"}}}}
	l.SetStatus(OwnerOf(live, "manager", false, WorkerCounts(live)))
	if it := l.Items[0]; it.Status != StatusWorking || it.WorkersWorking != 1 {
		t.Errorf("%s with %d workers, want working with 1", it.Status, it.WorkersWorking)
	}
}

// Both lists use the counts given, read once.
func TestSetStatusSharedWorkerCounts(t *testing.T) {
	live := []sidebar.Session{
		{Name: "manager", ID: "$1", Boss: true, Agent: "Claude", State: agent.Idle},
		{Name: "boss-dev", ID: "$2", Boss: true, StartedBy: "manager", Agent: "Claude", State: agent.Idle},
		{Name: "boss-sub", ID: "$3", Boss: true, StartedBy: "boss-dev", Agent: "Claude", State: agent.Idle},
		{Name: "w1", ID: "$4", StartedBy: "boss-sub", Agent: "Claude", State: agent.Working},
		{Name: "w2", ID: "$5", StartedBy: "boss-sub", Agent: "Claude", State: agent.Working},
	}
	counts := WorkerCounts(live)
	// A second computation would now return different counts.
	live[3].State, live[4].State = agent.Idle, agent.Idle
	for _, tt := range []struct{ boss, worker, id string }{
		{"manager", "boss-dev", "$2"},
		{"boss-dev", "boss-sub", "$3"},
	} {
		l := List{Items: []Shown{{On: tt.worker, Session: &Session{ID: tt.id, Name: tt.worker}}}}
		l.SetStatus(OwnerOf(live, tt.boss, false, counts))
		if it := l.Items[0]; it.Status != StatusWorking || it.WorkersWorking != 2 {
			t.Errorf("%s's list = %s with %d workers, want working with 2", tt.boss, it.Status, it.WorkersWorking)
		}
	}
}

// SetStatus gives an item on a live worker its Doing as Now and its latest note as Note (its PR moved too), and none
// to the user's own, a person's or a gone worker's, clearing what an earlier SetStatus set; Owner.Doing, when set, is asked for those workers only.
func TestSetStatusNow(t *testing.T) {
	fix := sidebar.Session{Name: "fix-a", ID: "$2", Agent: "Claude", State: "working", Doing: "Run the tests", Note: "finished: PR #12 open"}
	idle := sidebar.Session{Name: "fix-c", ID: "$3", Agent: "Claude", State: "idle", Doing: "unused"}
	items := func() []Shown {
		return []Shown{{ID: 1, On: "fix-a"}, {ID: 2, Now: "stale", Note: "stale"}, {ID: 3, On: "Ola"}, {ID: 4, On: "fix-b", Session: &Session{ID: "$9", Name: "fix-b"}},
			{ID: 5, On: "fix-a", Check: &sidebar.Check{Kind: sidebar.CheckMerged, PR: 3}}}
	}
	l := List{Items: items()}
	l.SetStatus(Owner{Name: "boss-x", Workers: []sidebar.Session{fix, idle}})
	for i, want := range []string{"Run the tests", "", "", "", "Run the tests"} {
		if l.Items[i].Now != want {
			t.Errorf("item %d (%s): Now = %q, want %q", i+1, l.Items[i].Status, l.Items[i].Now, want)
		}
		if note := map[bool]string{true: fix.Note}[want != ""]; l.Items[i].Note != note {
			t.Errorf("item %d (%s): Note = %q, want %q", i+1, l.Items[i].Status, l.Items[i].Note, note)
		}
	}
	// A question to its running boss: the item keeps its Now and the asks note
	ask := sidebar.Session{Name: "ask-a", ID: "$4", Agent: "Claude", State: "idle", Doing: "x", Note: "asks: A or B?", BossRuns: true}
	l = List{Items: []Shown{{ID: 6, On: "ask-a", Session: &Session{ID: "$4", Name: "ask-a"}}}}
	l.SetStatus(Owner{Name: "boss-x", Workers: []sidebar.Session{ask}})
	if it := l.Items[0]; it.Status != StatusAsks || it.Now != "x" || it.Note != "asks: A or B?" {
		t.Errorf("asks: %s now %q note %q", it.Status, it.Now, it.Note)
	}
	var asked []string
	l = List{Items: items()}
	l.SetStatus(Owner{Name: "boss-x", Workers: []sidebar.Session{fix, idle}, Doing: func(s sidebar.Session) string {
		asked = append(asked, s.Name)
		return "read " + s.Name
	}})
	if l.Items[0].Now != "read fix-a" || !slices.Equal(asked, []string{"fix-a", "fix-a"}) {
		t.Errorf("with Doing: Now = %q, asked %v; want read fix-a, asked for fix-a's two items only", l.Items[0].Now, asked)
	}
}

// The desktop board's mod orders and words statuses as Statuses does.
func TestModStatuses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "mods", "dev-board", "hooks", "register.tsx"))
	if err != nil {
		t.Fatal(err)
	}
	want := "export const STATUSES = ['" + strings.Join(Statuses, "', '") + "'] as const"
	if !strings.Contains(string(data), want) {
		t.Errorf("register.tsx has no line %q", want)
	}
}
