package triage

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func card(list string, id int) Card {
	return Card{Project: "dev", List: list, ID: id, Title: "Old task", CreatedAt: "2026-11-28", Due: "",
		DoneWhen: "PR merged", WhyUncertain: "no change for 11 days"}
}

func testStore(t *testing.T) Store {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := Open("/tmp/tmux-1/default")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestParseCardsNeedsEveryField(t *testing.T) {
	full := `[{"project":"dev","list":"boss-dev","id":3,"title":"T","created_at":"2026-11-28","due":"","done_when":"","why_uncertain":"stale"}]`
	cards, err := ParseCards([]byte(full))
	if err != nil || len(cards) != 1 || cards[0].ID != 3 || cards[0].Due != "" {
		t.Fatalf("ParseCards = %+v, %v", cards, err)
	}
	for _, field := range []string{`"project":"dev",`, `"id":3,`, `"due":"",`, `"done_when":"",`, `"why_uncertain":"stale"`} {
		in := strings.Replace(full, field, "", 1)
		in = strings.Replace(in, `,}`, `}`, 1)
		if _, err := ParseCards([]byte(in)); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Errorf("without %s: err = %v, want missing", field, err)
		}
	}
	if _, err := ParseCards([]byte(strings.Replace(full, `"id":3`, `"id":3,"extra":1`, 1))); err == nil {
		t.Error("an unknown field was taken")
	}
}

func TestCheckCards(t *testing.T) {
	many := make([]Card, MaxCards+1)
	for i := range many {
		many[i] = card("boss-dev", i+1)
	}
	empty := card("boss-dev", 1)
	empty.Title = "  "
	ctrl := card("boss-dev", 1)
	ctrl.Project = "dev\x1b"
	nl := card("boss-dev", 1)
	nl.DoneWhen = "line one\nline two"
	for _, tc := range []struct {
		name  string
		cards []Card
		want  string
	}{
		{"none", nil, "1 to 50"},
		{"too many", many, "1 to 50"},
		{"twice", []Card{card("boss-dev", 1), card("boss-dev", 1)}, "twice"},
		{"bad id", []Card{card("boss-dev", 0)}, "id 0"},
		{"empty title", []Card{empty}, "title is empty"},
		{"control", []Card{ctrl}, "control character"},
		{"newline in done_when", []Card{nl}, ""},
	} {
		err := CheckCards(tc.cards)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestSendIsIdempotentByRequestID(t *testing.T) {
	s := testStore(t)
	now := time.Unix(1_800_000_000, 0)
	cards := []Card{card("boss-dev", 1), card("local_abc", 2)}
	b, again, err := s.Send("req-1", "Czyściciel", cards, now)
	if err != nil || again || b.ID != "tb1" || b.Status != StatusPending || len(b.Cards) != 2 {
		t.Fatalf("Send = %+v, %t, %v", b, again, err)
	}
	b2, again, err := s.Send("req-1", "Czyściciel", cards, now.Add(time.Minute))
	if err != nil || !again || b2.ID != "tb1" {
		t.Fatalf("retry = %+v, %t, %v", b2, again, err)
	}
	if _, _, err := s.Send("req-1", "Czyściciel", cards[:1], now); !errors.As(err, new(Refused)) {
		t.Fatalf("other cards under the same request id: err = %v, want Refused", err)
	}
	b3, _, err := s.Send("req-2", "Czyściciel", cards[:1], now)
	if err != nil || b3.ID != "tb2" {
		t.Fatalf("second batch = %+v, %v", b3, err)
	}
	if _, _, err := s.Send("bad id!", "Czyściciel", cards, now); !errors.As(err, new(Refused)) {
		t.Fatalf("bad request id: err = %v", err)
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store file mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
	pending, err := s.Pending()
	if err != nil || len(pending) != 2 {
		t.Fatalf("Pending = %d, %v", len(pending), err)
	}
}

func TestAnswerNeedsAVerdictOnEveryCard(t *testing.T) {
	s := testStore(t)
	now := time.Unix(1_800_000_000, 0)
	b, _, err := s.Send("req-1", "Czyściciel", []Card{card("boss-dev", 1), card("boss-dev", 2)}, now)
	if err != nil {
		t.Fatal(err)
	}
	stale := Verdict{List: "boss-dev", ID: 1, Verdict: Stale, Note: "merged in #438"}
	keep := Verdict{List: "boss-dev", ID: 2, Verdict: Keep}
	for _, tc := range []struct {
		name string
		v    []Verdict
		want string
	}{
		{"one missing", []Verdict{stale}, "no verdict"},
		{"bad word", []Verdict{stale, {List: "boss-dev", ID: 2, Verdict: "maybe"}}, "want nieaktualne or zostaje"},
		{"twice", []Verdict{stale, stale, keep}, "two verdicts"},
		{"other card", []Verdict{stale, keep, {List: "boss-x", ID: 9, Verdict: Keep}}, "no card"},
	} {
		if _, err := s.Answer(b.ID, tc.v, now); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if _, err := s.Answer("tb9", []Verdict{stale, keep}, now); !errors.Is(err, ErrNoBatch) {
		t.Errorf("unknown batch: err = %v", err)
	}
	got, err := s.Answer(b.ID, []Verdict{keep, stale}, now)
	if err != nil || got.Status != StatusAnswered || got.AnsweredAt != now.Unix() || got.Verdicts[0] != stale {
		t.Fatalf("Answer = %+v, %v", got, err)
	}
	if _, err := s.Answer(b.ID, []Verdict{stale, keep}, now.Add(time.Hour)); err != nil {
		t.Errorf("the same verdicts again: %v", err)
	}
	if _, err := s.Answer(b.ID, []Verdict{stale, {List: "boss-dev", ID: 2, Verdict: Stale}}, now); err == nil {
		t.Error("other verdicts on an answered batch were taken")
	}
	if pending, _ := s.Pending(); len(pending) != 0 {
		t.Errorf("pending after answer = %d", len(pending))
	}
}

func TestSendDropsOldAnsweredBatches(t *testing.T) {
	s := testStore(t)
	now := time.Unix(1_800_000_000, 0)
	b, _, _ := s.Send("req-1", "Czyściciel", []Card{card("boss-dev", 1)}, now)
	if _, err := s.Answer(b.ID, []Verdict{{List: "boss-dev", ID: 1, Verdict: Keep}}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Send("req-2", "Czyściciel", []Card{card("boss-dev", 2)}, now.Add(keptFor)); err != nil {
		t.Fatal(err)
	}
	all, _ := s.List()
	if len(all) != 1 || all[0].ID != "tb2" {
		t.Fatalf("batches = %+v, want only tb2", all)
	}
}
