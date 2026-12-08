package todo

import (
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/sidebar"
)

func TestSetStatusProgress(t *testing.T) {
	now := time.Unix(1700001000, 0)
	wp := &progress.Progress{
		Done:  []string{"fetched 12"},
		Now:   "drafting reply",
		Next:  []string{"summary"},
		Count: "12 found, 4 filed",
		Of:    &[2]int{4, 12},
		At:    now.Add(-5 * time.Minute).Unix(),
	}
	bp := &Doing{
		Text:  "sorting",
		At:    now.Unix(),
		Done:  []string{"read inbox"},
		Next:  []string{"file topics"},
		Count: "2/5",
		Of:    &[2]int{2, 5},
	}
	l := List{Items: []Shown{
		{ID: 1, Text: "batch", On: "w1", Session: &Session{ID: "w1", Name: "w1"}},
		{ID: 2, Text: "boss task", On: Boss, Doing: bp, Progress: bp.Progress()},
		{ID: 3, Text: "mine"},
	}}
	l.SetStatus(Owner{
		Name: "boss-x",
		Workers: []sidebar.Session{
			{Name: "w1", ID: "w1", Agent: "Claude", State: agent.Working, Doing: "Edit a.md", Progress: wp},
		},
	})
	if !progress.Equal(l.Items[0].Progress, wp) {
		t.Errorf("worker item progress = %+v, want %+v", l.Items[0].Progress, wp)
	}
	if l.Items[1].Progress == nil || l.Items[1].Progress.Now != "sorting" || l.Items[1].Progress.Of == nil || *l.Items[1].Progress.Of != [2]int{2, 5} {
		t.Errorf("boss doing item progress = %+v", l.Items[1].Progress)
	}
	if l.Items[2].Progress != nil {
		t.Errorf("plain item progress = %+v, want nil", l.Items[2].Progress)
	}
}

func TestFromAndUpdatedFrom(t *testing.T) {
	s := store(t)
	t0 := time.Unix(1700000000, 0)
	t1 := t0.Add(10 * time.Minute)
	t2 := t0.Add(20 * time.Minute)

	batchID, err := s.Add(Item{Text: "Evening mails", On: Boss}, t0)
	if err != nil {
		t.Fatalf("add batch: %v", err)
	}
	existingID, err := s.Add(Item{Text: "Invoice rate", Details: "Stan: Draft ready."}, t0)
	if err != nil {
		t.Fatalf("add existing: %v", err)
	}
	// Many topics may share the same From
	topic1, err := s.Add(Item{Text: "Firewall window", Details: "Stan: Draft ready.", From: batchID}, t1)
	if err != nil {
		t.Fatalf("add topic 1: %v", err)
	}
	topic2, err := s.Add(Item{Text: "VPN cert", Details: "Stan: Waiting.", On: "Anna", From: batchID}, t1)
	if err != nil {
		t.Fatalf("add topic 2: %v", err)
	}
	// --replaces --from sets UpdatedFrom while preserving Created and original From
	if err := s.Replace(existingID, Item{Details: "Stan: +2 mails.", From: batchID}, t2); err != nil {
		t.Fatalf("replace existing with --from: %v", err)
	}
	// Replacing topic1 with --from keeps its original From and sets UpdatedFrom
	if err := s.Replace(topic1, Item{Details: "Stan: updated.", From: batchID}, t2); err != nil {
		t.Fatalf("replace topic1 with --from: %v", err)
	}

	l, err := s.Read(t2)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	byID := map[int]Shown{}
	for _, it := range l.Items {
		byID[it.ID] = it
	}
	if got := byID[topic1]; got.From != batchID || got.UpdatedFrom != batchID {
		t.Errorf("topic1 = from %d updated_from %d, want %d/%d", got.From, got.UpdatedFrom, batchID, batchID)
	}
	if got := byID[topic2]; got.From != batchID || got.UpdatedFrom != 0 {
		t.Errorf("topic2 = from %d updated_from %d, want %d/0", got.From, got.UpdatedFrom, batchID)
	}
	if got := byID[existingID]; got.From != 0 || got.UpdatedFrom != batchID || got.Created != t0.Unix() || got.Added <= got.Created {
		t.Errorf("existing = from %d updated_from %d created %d added %d", got.From, got.UpdatedFrom, got.Created, got.Added)
	}

	// Refusals: missing, negative, self
	if _, err := s.Add(Item{Text: "bad", Details: "x", From: 999}, t2); err == nil || !strings.Contains(err.Error(), "no open item 999") {
		t.Errorf("missing from: err = %v", err)
	}
	if _, err := s.Add(Item{Text: "bad", Details: "x", From: -1}, t2); err == nil || !strings.Contains(err.Error(), "invalid item number") {
		t.Errorf("negative from: err = %v", err)
	}
	if err := s.Replace(batchID, Item{From: batchID}, t2); err == nil || !strings.Contains(err.Error(), "isn't from itself") {
		t.Errorf("self from: err = %v", err)
	}

	// Ticking the batch item leaves its topics open with their From/UpdatedFrom intact
	if err := s.Done([]int{batchID}, t2.Add(time.Minute)); err != nil {
		t.Fatalf("tick batch: %v", err)
	}
	l2, err := s.Read(t2.Add(2 * time.Minute))
	if err != nil {
		t.Fatalf("Read after tick: %v", err)
	}
	for _, it := range l2.Items {
		if it.ID == topic2 && it.From != batchID {
			t.Errorf("topic2 lost From after batch ticked: %+v", it)
		}
	}
}
