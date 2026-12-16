package todo

import (
	"testing"
	"time"
)

func TestContentHashCoversEveryFieldAndMatchesShown(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	base := Item{
		ID:       7,
		UID:      "u_01TEST",
		Text:     "Implement cache",
		Details:  "Stan: Zaparkowane.",
		Context:  []string{"touches internal/sidebar"},
		Link:     "https://github.com/ppf/dev/issues/901",
		On:       Boss,
		Session:  &Session{ID: "s1", Name: "w1"},
		Options:  []string{},
		Type:     "work_order",
		Priority: PriorityHigh,
		StartAt:  1_800_000_100,
		Due:      1_800_010_000,
		Until:    1_800_020_000,
		DoneOn:   "merged",
		Ends:     "restart:v0.143.0",
		PartOf:   3,
		For:      2,
		Origin:   &Origin{Kind: "bot", Name: "Planista"},
	}
	baseHash := ContentHash(base)
	if len(baseHash) != 64 {
		t.Fatalf("hash length = %d, want 64", len(baseHash))
	}

	// Nil slices must hash identically to empty slices.
	nilSlices := base
	nilSlices.Options = nil
	if got := ContentHash(nilSlices); got != baseHash {
		t.Errorf("nil Options changed hash: got %s, want %s", got, baseHash)
	}
	nilCtx1 := base
	nilCtx1.Context = nil
	nilCtx2 := base
	nilCtx2.Context = []string{}
	if ContentHash(nilCtx1) != ContentHash(nilCtx2) {
		t.Errorf("nil Context vs empty Context hash mismatch")
	}

	// Transient state must NOT affect ContentHash.
	transient := base
	transient.Started = &Started{At: now.Unix(), To: "boss-dev", By: "Szef", Via: ViaBot, Quote: "go", RequestID: "r1"}
	transient.Doing = &Doing{Text: "working", At: now.Unix()}
	if got := ContentHash(transient); got != baseHash {
		t.Errorf("transient fields changed ContentHash: got %s, want %s", got, baseHash)
	}

	// Every content field must alter ContentHash.
	mutations := []struct {
		name   string
		mutate func(*Item)
	}{
		{"ID", func(it *Item) { it.ID = 8 }},
		{"UID", func(it *Item) { it.UID = "u_OTHER" }},
		{"Text", func(it *Item) { it.Text = "Implement cache v2" }},
		{"Details", func(it *Item) { it.Details = "Stan: Zmienione." }},
		{"Context", func(it *Item) { it.Context = []string{"other line"} }},
		{"Link", func(it *Item) { it.Link = "https://github.com/ppf/dev/pull/999" }},
		{"On", func(it *Item) { it.On = "Marek" }},
		{"Session", func(it *Item) { it.Session = &Session{ID: "s2", Name: "w2"} }},
		{"Options", func(it *Item) { it.Options = []string{"Yes", "No"} }},
		{"HandOn", func(it *Item) {
			it.HandOn = &HandOnSpec{TargetBoss: "boss-dev", BriefSHA256: "abc", Revision: 1}
		}},
		{"ClearOffer", func(it *Item) { it.ClearOffer = true }},
		{"Type", func(it *Item) { it.Type = "new_scope" }},
		{"Priority", func(it *Item) { it.Priority = PriorityLow }},
		{"StartAt", func(it *Item) { it.StartAt++ }},
		{"Due", func(it *Item) { it.Due++ }},
		{"Until", func(it *Item) { it.Until++ }},
		{"DoneOn", func(it *Item) { it.DoneOn = "green" }},
		{"Ends", func(it *Item) { it.Ends = "test:v0.143.0" }},
		{"PartOf", func(it *Item) { it.PartOf = 4 }},
		{"For", func(it *Item) { it.For = 5 }},
		{"Origin", func(it *Item) { it.Origin = &Origin{Kind: "bot", Name: "Szef"} }},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			cp := base
			m.mutate(&cp)
			if got := ContentHash(cp); got == baseHash {
				t.Errorf("mutating %s did not change ContentHash", m.name)
			}
		})
	}

	// Shown.ContentHash() from Store.Read must match resolveItemPartOf + ContentHash (including reverse PartOf!).
	s := store(t)
	if err := s.update(now, func(f *file) error {
		it1 := Item{ID: 1, Text: "Parent part", Details: "details", On: Boss, Added: now.Unix(), Created: now.Unix(), Origin: &Origin{Kind: "bot", Name: "Planista"}}
		it2 := Item{ID: 2, Text: "Second part", PartOf: 1, On: Boss, Added: now.Unix(), Created: now.Unix()}
		f.Items = []Item{it1, it2}
		f.Next = 3
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(now)
	if err != nil {
		t.Fatal(err)
	}
	var sh1 Shown
	for _, it := range l.Items {
		if it.ID == 1 {
			sh1 = it
		}
	}
	if sh1.PartOf != 2 {
		t.Fatalf("expected derived PartOf=2 on item 1, got %d", sh1.PartOf)
	}
	// StartWith must accept sh1.ContentHash() under the list lock.
	l.SetStatus(Owner{Name: "boss-dev"})
	for _, it := range l.Items {
		if it.ID == 1 {
			sh1 = it
		}
	}
	if _, _, err := s.StartWith(sh1, StartCheck{
		ContentHash: sh1.ContentHash(),
		Bot:         &BotStartMeta{By: "Szef", Quote: "start #1", RequestID: "req-partof"},
	}, "boss-dev", now); err != nil {
		t.Fatalf("StartWith with derived PartOf hash failed: %v", err)
	}
}
