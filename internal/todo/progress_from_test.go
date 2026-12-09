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

func TestTakeOverRemapsFromAndFinishedParents(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dst := deskStore(t, "local_dst11111")
	src := deskStore(t, "local_src22222")
	t0 := time.Unix(1700000000, 0)
	t1 := t0.Add(5 * time.Minute)
	t2 := t0.Add(10 * time.Minute)

	// Destination already has item #1 (unrelated)
	if _, err := dst.Add(Item{Text: "Dest unrelated #1", Details: "d"}, t0); err != nil {
		t.Fatal(err)
	}

	// Source: open batch #1, open topic #2 (From: 1), open existing #3 updated from batch #1,
	// plus finished batch #4 (renamed to collide? let's also add a finished batch whose ID collides with dst #1!)
	// First: create a finished batch #1 on src, tick it, then wait? No: create batch #1, topic #2 from #1, tick batch #1 (stays in done as #1),
	// wait >5s so #1 prunes into done file; then create open batch #3, topic #4 from #3, existing #5 updated from #3.
	finBatch, err := src.Add(Item{Text: "Src finished batch", On: Boss}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Add(Item{Text: "Topic from finished batch", Details: "d", From: finBatch}, t0); err != nil {
		t.Fatal(err)
	}
	if err := src.Done([]int{finBatch}, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Prune finished batch #1 into src's done file while keeping topic #2 open
	openBatch, err := src.Add(Item{Text: "Src open batch", On: Boss}, t1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Add(Item{Text: "Topic from open batch", Details: "d", From: openBatch}, t1); err != nil {
		t.Fatal(err)
	}
	updTopic, err := src.Add(Item{Text: "Updated topic", Details: "d"}, t1)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Replace(updTopic, Item{Details: "Stan: from open batch", From: openBatch}, t1.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Simulate an aged-out parent: topic referencing a nonexistent finished batch key
	agedTopic, err := src.Add(Item{Text: "Aged parent topic", Details: "d", From: openBatch}, t1)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.update(t1.Add(2*time.Minute), func(f *file) error {
		for i := range f.Items {
			if f.Items[i].ID == agedTopic {
				f.Items[i].From, f.Items[i].FromKey = 1, "deadkey000000001"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := dst.TakeOver(src, t2); err != nil {
		t.Fatalf("TakeOver: %v", err)
	}
	l, err := dst.Read(t2)
	if err != nil {
		t.Fatal(err)
	}
	byText := map[string]Shown{}
	for _, it := range l.Items {
		byText[it.Text] = it
	}
	var finByText = map[string]Finished{}
	for _, f := range l.Finished {
		finByText[f.Text] = f
	}

	destUnrelated := byText["Dest unrelated #1"]
	if destUnrelated.ID != 1 {
		t.Fatalf("dest #1 moved: %+v", destUnrelated)
	}
	movedOpenBatch := byText["Src open batch"]
	topicOpen := byText["Topic from open batch"]
	topicUpd := byText["Updated topic"]
	if topicOpen.From != movedOpenBatch.ID || topicOpen.FromKey != movedOpenBatch.Key || topicOpen.From == 1 {
		t.Errorf("open topic = from %d (%s), want %d (%s)", topicOpen.From, topicOpen.FromKey, movedOpenBatch.ID, movedOpenBatch.Key)
	}
	if topicUpd.UpdatedFrom != movedOpenBatch.ID || topicUpd.UpdatedFromKey != movedOpenBatch.Key || topicUpd.UpdatedFrom == 1 {
		t.Errorf("updated topic = updated_from %d (%s), want %d (%s)", topicUpd.UpdatedFrom, topicUpd.UpdatedFromKey, movedOpenBatch.ID, movedOpenBatch.Key)
	}
	movedFinBatch := finByText["Src finished batch"]
	topicFin := byText["Topic from finished batch"]
	if movedFinBatch.ID == 1 || movedFinBatch.ID == 0 {
		t.Errorf("finished batch should be renumbered off colliding #1: %+v", movedFinBatch)
	}
	if topicFin.From != movedFinBatch.ID || topicFin.FromKey != movedFinBatch.Key {
		t.Errorf("topic from finished batch = from %d (%s), want %d (%s)", topicFin.From, topicFin.FromKey, movedFinBatch.ID, movedFinBatch.Key)
	}
	aged := byText["Aged parent topic"]
	if aged.From != 0 || aged.FromKey != "" {
		t.Errorf("aged parent topic should clear missing provenance, got from %d (%s)", aged.From, aged.FromKey)
	}
}

func TestReusedItemNumberKeepsBatchIdentity(t *testing.T) {
	s := store(t)
	t0 := time.Unix(1700000000, 0)
	t1 := t0.Add(time.Minute)

	// Old batch #1 and topic #2, both ticked within retention window
	b1, err := s.Add(Item{Text: "Old batch", On: Boss}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(Item{Text: "Old topic", Details: "d", From: b1}, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.Done([]int{1, 2}, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// List empties after 5s -> new batch reuses ID #1
	b2, err := s.Add(Item{Text: "New batch", On: Boss}, t1)
	if err != nil {
		t.Fatal(err)
	}
	if b2 != 1 {
		t.Fatalf("new batch id = %d, want reused 1", b2)
	}
	if _, err := s.Add(Item{Text: "New topic", Details: "d", From: b2}, t1); err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(t1.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var newBatch, newTopic Shown
	for _, it := range l.Items {
		switch it.Text {
		case "New batch":
			newBatch = it
		case "New topic":
			newTopic = it
		}
	}
	var oldBatch, oldTopic Finished
	for _, f := range l.Finished {
		switch f.Text {
		case "Old batch":
			oldBatch = f
		case "Old topic":
			oldTopic = f
		}
	}
	if oldBatch.Key == "" || newBatch.Key == "" || oldBatch.Key == newBatch.Key {
		t.Fatalf("batch keys must be non-empty and distinct: old=%q new=%q", oldBatch.Key, newBatch.Key)
	}
	if oldTopic.FromKey != oldBatch.Key {
		t.Errorf("old topic FromKey = %q, want %q", oldTopic.FromKey, oldBatch.Key)
	}
	if newTopic.FromKey != newBatch.Key {
		t.Errorf("new topic FromKey = %q, want %q", newTopic.FromKey, newBatch.Key)
	}
}

func TestOrdinaryEditKeepsBatchUpdatedAt(t *testing.T) {
	s := store(t)
	t0 := time.Unix(1700000000, 0)
	t1 := t0.Add(10 * time.Minute)
	t2 := t0.Add(30 * time.Minute)

	batchID, err := s.Add(Item{Text: "Batch #1", On: Boss}, t0)
	if err != nil {
		t.Fatal(err)
	}
	topicID, err := s.Add(Item{Text: "Invoice", Details: "Stan: Initial"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	// Update from batch at t1
	if err := s.Replace(topicID, Item{Details: "Stan: +2 mails", From: batchID}, t1); err != nil {
		t.Fatal(err)
	}
	// Ordinary edit without --from at t2
	if err := s.Replace(topicID, Item{Details: "Stan: typo fixed"}, t2); err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(t2)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range l.Items {
		if it.ID == topicID {
			if it.UpdatedFrom != batchID || it.UpdatedAt != t1.Unix() || it.Created != t0.Unix() || it.Added != t2.Unix() {
				t.Errorf("after ordinary edit: updated_from=%d updated_at=%d created=%d added=%d, want %d/%d/%d/%d",
					it.UpdatedFrom, it.UpdatedAt, it.Created, it.Added, batchID, t1.Unix(), t0.Unix(), t2.Unix())
			}
		}
	}
}

func TestDoingStructuredNowFlag(t *testing.T) {
	legacy := &Doing{Text: "drafting", At: 1700000000}
	if legacy.Progress() != nil {
		t.Errorf("legacy positional doing should not emit Progress: %+v", legacy.Progress())
	}
	explicit := &Doing{Text: "drafting", At: 1700000000, Structured: true}
	p := explicit.Progress()
	if p == nil || p.Now != "drafting" || p.At != 1700000000 {
		t.Errorf("explicit --now doing Progress() = %+v", p)
	}
}

// Empty-destination takeover must not leave two finished keyed batches colliding on the same ID and tick second.
func TestTakeOverEmptyDestSameIDAndTickSecond(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dst := deskStore(t, "local_dstempty")
	src := deskStore(t, "local_srcfull1")
	t0 := time.Unix(1700000000, 0)
	tTick := t0.Add(time.Second)
	tLater := t0.Add(time.Minute)

	// Destination has a finished keyed batch #1 (and finished topic #2), then becomes empty (0 open items, 0 notes)
	if _, err := dst.Add(Item{Text: "Dst batch", On: Boss}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Add(Item{Text: "Dst topic", Details: "d", From: 1}, t0); err != nil {
		t.Fatal(err)
	}
	if err := dst.Done([]int{1, 2}, tTick); err != nil {
		t.Fatal(err)
	}

	// Source has a distinct finished keyed batch #1 ticked at the EXACT SAME second tTick, plus open topic #2 from it
	if _, err := src.Add(Item{Text: "Src batch", On: Boss}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Add(Item{Text: "Src open topic", Details: "d", From: 1}, t0); err != nil {
		t.Fatal(err)
	}
	if err := src.Done([]int{1}, tTick); err != nil {
		t.Fatal(err)
	}
	// Trigger pruning of src's ticked batch #1 into src's done file (while src topic #2 stays open)
	if _, err := src.Add(Item{Text: "Src extra", On: Boss}, tLater); err != nil {
		t.Fatal(err)
	}

	if _, err := dst.TakeOver(src, tLater.Add(time.Second)); err != nil {
		t.Fatalf("empty-dest TakeOver: %v", err)
	}
	l, err := dst.Read(tLater.Add(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var dstBatch, srcBatch Finished
	for _, f := range l.Finished {
		switch f.Text {
		case "Dst batch":
			dstBatch = f
		case "Src batch":
			srcBatch = f
		}
	}
	var srcTopic Shown
	for _, it := range l.Items {
		if it.Text == "Src open topic" {
			srcTopic = it
		}
	}
	if dstBatch.Key == "" || srcBatch.Key == "" || dstBatch.Key == srcBatch.Key {
		t.Fatalf("want distinct batch keys: dst=%+v src=%+v", dstBatch, srcBatch)
	}
	if dstBatch.ID == srcBatch.ID {
		t.Errorf("empty-dest takeover left both finished batches with ID %d", dstBatch.ID)
	}
	if srcTopic.From != srcBatch.ID || srcTopic.FromKey != srcBatch.Key {
		t.Errorf("moved topic = from %d (%s), want src batch %d (%s)", srcTopic.From, srcTopic.FromKey, srcBatch.ID, srcBatch.Key)
	}
}

// Retrying a takeover after Done history was already written (before dst list write succeeded) must not
// duplicate the moved keyed finished batch or assign it a second ID.
func TestTakeOverRetryDoesNotDuplicateFinishedBatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		merge bool
	}{
		{"empty-dest move retry", false},
		{"non-empty merge retry", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dst := deskStore(t, "local_dstretry")
			src := deskStore(t, "local_srcretry")
			t0 := time.Unix(1700000000, 0)
			tTick := t0.Add(time.Second)
			tLater := t0.Add(time.Minute)

			// Destination has a finished keyed batch #1 at tTick
			if _, err := dst.Add(Item{Text: "Dst batch", On: Boss}, t0); err != nil {
				t.Fatal(err)
			}
			if _, err := dst.Add(Item{Text: "Dst topic", Details: "d", From: 1}, t0); err != nil {
				t.Fatal(err)
			}
			if err := dst.Done([]int{1, 2}, tTick); err != nil {
				t.Fatal(err)
			}
			if tc.merge {
				if _, err := dst.Add(Item{Text: "Dst open item", Details: "d"}, tLater); err != nil {
					t.Fatal(err)
				}
			}

			// Source has its own finished keyed batch #1 at tTick and an open topic referencing it
			if _, err := src.Add(Item{Text: "Src batch", On: Boss}, t0); err != nil {
				t.Fatal(err)
			}
			if _, err := src.Add(Item{Text: "Src open topic", Details: "d", From: 1}, t0); err != nil {
				t.Fatal(err)
			}
			if err := src.Done([]int{1}, tTick); err != nil {
				t.Fatal(err)
			}
			// Prune src's ticked batch #1 into src's done file
			if _, err := src.Add(Item{Text: "Src extra", On: Boss}, tLater); err != nil {
				t.Fatal(err)
			}

			// Simulate attempt 1 having written dst's done file (with renumbered src batch) before failing prior to dst list write
			srcDone, err := src.readDone(false)
			if err != nil {
				t.Fatal(err)
			}
			if len(srcDone) != 1 || srcDone[0].Key == "" {
				t.Fatalf("expected 1 keyed finished src batch, got %+v", srcDone)
			}
			preSaved := srcDone[0]
			preSaved.ID = 9
			if err := dst.keepDone([]Item{preSaved}, tLater); err != nil {
				t.Fatal(err)
			}

			// Retry TakeOver
			if _, err := dst.TakeOver(src, tLater.Add(time.Second)); err != nil {
				t.Fatalf("TakeOver retry: %v", err)
			}
			l, err := dst.Read(tLater.Add(2 * time.Second))
			if err != nil {
				t.Fatal(err)
			}
			var srcBatches []Finished
			for _, f := range l.Finished {
				if f.Text == "Src batch" {
					srcBatches = append(srcBatches, f)
				}
			}
			if len(srcBatches) != 1 {
				t.Fatalf("Src batch duplicated after retry: %+v", srcBatches)
			}
			if srcBatches[0].ID != 9 {
				t.Errorf("Src batch ID = %d, want reused pre-saved ID 9", srcBatches[0].ID)
			}
			var topic Shown
			for _, it := range l.Items {
				if it.Text == "Src open topic" {
					topic = it
				}
			}
			if topic.From != 9 || topic.FromKey != preSaved.Key {
				t.Errorf("Src open topic = from %d (%s), want 9 (%s)", topic.From, topic.FromKey, preSaved.Key)
			}
		})
	}
}
