package inbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

// A hand-on question's pick is dropped or corrected unless "Hand it on"; any other question's pick is none.
func TestHandOnOutcome(t *testing.T) {
	gate := []string{HandItOn, DropIt}
	for _, tt := range []struct {
		picks []agent.Pick
		want  string
	}{
		{[]agent.Pick{{Question: "Hand on?", Answer: HandItOn, Labels: gate}}, ""},
		// Typed under Other, the label's words are a correction too
		{[]agent.Pick{{Question: "Hand on?", Answer: "hand it on", Labels: []string{"Hand it on (Recommended)", DropIt}}}, Corrected},
		{[]agent.Pick{{Question: "Hand on?", Answer: DropIt, Labels: gate}}, Dropped},
		{[]agent.Pick{{Question: "Hand on?", Answer: "Drop it (Recommended)", Labels: []string{HandItOn, "Drop it (Recommended)"}}}, Dropped},
		{[]agent.Pick{{Question: "Hand on?", Answer: "Hand it on (Recommended)", Labels: []string{"Hand it on (Recommended)", DropIt}}}, ""},
		{[]agent.Pick{{Question: "Hand on?", Answer: "only the release builds", Labels: gate}}, Corrected},
		{[]agent.Pick{{Question: "dev #7: Merge?", Answer: "Wait", Labels: []string{"Merge", "Wait"}}}, ""},
		{[]agent.Pick{{Question: "Hand on?", Answer: DropIt, Labels: gate}, {Question: "B?", Answer: "y"}}, ""},
		// Among others it sends nothing whatever was picked: asked again alone, recorded then
		{[]agent.Pick{{Question: "a #1: B?", Answer: "y"}, {Question: "Hand on to boss-a?\n\nCache.", Answer: DropIt, Labels: gate}}, ""},
	} {
		if got := handOnOutcome(tt.picks); got != tt.want {
			t.Errorf("%+v: %q, want %q", tt.picks, got, tt.want)
		}
	}
}

// List puts ungated kinds first, then work, then hand-on questions that sent nothing, newest first in each; Tally
// counts them.
func TestHandoffsList(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-501/default")
	if err != nil {
		t.Fatal(err)
	}
	for i, k := range []string{Dropped, KindWork, KindQuestion, KindOwn, KindWork, Corrected, Refused, Command, Screenshot} {
		if err := s.Add(Handoff{Kind: k, At: int64(100 + i), Line: k}); err != nil {
			t.Fatal(err)
		}
	}
	hs, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, h := range hs {
		got = append(got, h.At)
	}
	if want := []int64{103, 102, 108, 107, 104, 101, 106, 105, 100}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("order %v, want %v", got, want)
	}
	if got, want := Tally(hs), "gated 2 · typed go 0 · command 1 · screenshot 1 · ungated: question 1, pick 0, own 1 · dropped 1 · corrected 1 · refused 1"; got != want {
		t.Errorf("Tally = %q, want %q", got, want)
	}
	if got := FirstLine("\n  Cache   the builds.\ncontract first"); got != "Cache the builds." {
		t.Errorf("FirstLine = %q", got)
	}
}

// Reserve refuses a send of the same text, whitespace aside, to the same boss within ResendWindow, else records it;
// another boss's, an older one or a hand-on question that sent nothing doesn't count. Drop takes a record back.
func TestHandoffsReserve(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-501/default")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(10_000, 0)
	text := "#3 \"Merge #148?\": Merge"
	for _, h := range []Handoff{
		{Kind: KindPick, Boss: "boss-a", At: now.Add(-ResendWindow - time.Second).Unix(), Sum: TextSum("old")},
		{Kind: Refused, Boss: "boss-a", At: now.Unix(), Sum: TextSum("refused")},
		{Kind: KindPick, Boss: "boss-b", At: now.Unix(), Sum: TextSum("b's")},
		{Kind: KindPick, Boss: "boss-a", At: now.Add(-time.Minute).Unix(), Line: text, Sum: TextSum(text)},
	} {
		if err := s.Add(h); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		boss, text string
		sent       bool
	}{
		{"boss-a", text, true},
		{"boss-a", "  #3  \"Merge #148?\":\nMerge ", true},
		{"boss-a", "#3 \"Merge #148?\": Wait", false},
		{"boss-b", text, false},
		{"boss-a", "old", false},
		{"boss-a", "refused", false},
		{"boss-b", "b's", true},
	} {
		h := Handoff{Kind: KindQuestion, Boss: tc.boss, At: now.Unix(), Sum: TextSum(tc.text)}
		got, ok, err := s.Reserve(h)
		if err != nil || ok == tc.sent {
			t.Errorf("Reserve(%s, %q) = %v %v, want sent %v", tc.boss, tc.text, ok, err, tc.sent)
		}
		if tc.sent && tc.text == text && got.Line != text {
			t.Errorf("Reserve gave %+v", got)
		}
		if !ok {
			continue
		}
		// Recorded: the same send again is refused until dropped
		if _, again, err := s.Reserve(h); err != nil || again {
			t.Errorf("Reserve(%s, %q) twice = %v %v", tc.boss, tc.text, again, err)
		}
		if err := s.Drop(got); err != nil {
			t.Fatal(err)
		}
		if _, again, err := s.Reserve(h); err != nil || !again {
			t.Errorf("Reserve(%s, %q) after Drop = %v %v", tc.boss, tc.text, again, err)
		}
		if err := s.Drop(got); err != nil {
			t.Fatal(err)
		}
	}
}

// A pick off the question's options is typed under Other; without options in the payload it never reads as one.
func TestPickedTyped(t *testing.T) {
	b := testBox(t)
	at := time.Unix(1700000000, 0)
	for _, tt := range []struct {
		labels []string
		answer string
		want   bool
	}{
		{[]string{HandItOn, DropIt}, "only the release builds", true},
		{[]string{" Hand it on ", DropIt}, HandItOn, false},
		{nil, "only the release builds", false},
	} {
		if err := b.Picked([]agent.Pick{{Question: "Hand on?", Answer: tt.answer, Labels: tt.labels}}, at); err != nil {
			t.Fatal(err)
		}
		if p, err := b.UserPrompt(); err != nil || p == nil || p.Typed != tt.want {
			t.Errorf("%q of %q: %+v, %v; want typed %v", tt.answer, tt.labels, p, err, tt.want)
		}
	}
}

// The manager's hand-on question offers "Hand it on" or, in a dialog of several, starts "Hand on to boss-".
func TestIsHandOn(t *testing.T) {
	gate, item := []string{HandItOn, DropIt}, []string{"Merge", "Wait"}
	for _, tt := range []struct {
		q      string
		labels []string
		want   bool
	}{
		{"Hand on to boss-a?\n\nCache.", item, true},
		{"hand on to boss-a: cache it?", nil, true},
		{"Send boss-api the fix for PR #148: cache CI?", gate, true},
		{"Hand on to dev: cache it?", []string{HandItOn, "Revise"}, true},
		// An item's ask offering it counts too: the safe side
		{"a #1: Ship X?", []string{HandItOn, "Keep it"}, true},
		{"Hand on to docs #2: Publish?", item, false},
		{"a #1: Hand on to boss-b?", item, false},
		{"Should we hand on to boss-a?", item, false},
	} {
		if got := IsHandOn(tt.q, tt.labels); got != tt.want {
			t.Errorf("IsHandOn(%q, %q) = %v, want %v", tt.q, tt.labels, got, tt.want)
		}
	}
}

// A reserved send is pending until it went; one to a boss restarted under its name since is no resend.
func TestHandoffsPendingAndSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-1/default")
	if err != nil {
		t.Fatal(err)
	}
	h := Handoff{Kind: KindQuestion, Boss: "boss-a", At: 10_000, Sum: TextSum("q"), Session: "$1-100"}
	sent, ok, err := s.Reserve(h)
	if err != nil || !ok {
		t.Fatalf("Reserve = %v, %v", ok, err)
	}
	if was, ok, err := s.Reserve(h); err != nil || ok || !was.Pending {
		t.Errorf("while it goes: %+v, %v, %v; want the pending one", was, ok, err)
	}
	if err := s.Sent(sent); err != nil {
		t.Fatal(err)
	}
	if was, ok, err := s.Reserve(h); err != nil || ok || was.Pending {
		t.Errorf("once gone: %+v, %v, %v; want it no longer pending", was, ok, err)
	}
	old := h
	old.Session = ""
	if _, ok, err := s.Reserve(old); err != nil || ok {
		t.Errorf("a record without a session: %v, %v; want refused by name", ok, err)
	}
	h.Session = "$1-200"
	if _, ok, err := s.Reserve(h); err != nil || !ok {
		t.Errorf("restarted under its name: %v, %v; want it to pass", ok, err)
	}

	// An older dev rewrote the record since, leaving out what it doesn't know: the send's end still finds it
	h.Sum = TextSum("another")
	for _, end := range []func(Handoff) error{s.Sent, s.Drop} {
		sent, ok, err := s.Reserve(h)
		if err != nil || !ok {
			t.Fatalf("Reserve = %v, %v", ok, err)
		}
		all, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		for i := range all {
			all[i].Session, all[i].Pending = "", false
		}
		if err := errors.Join(writeJSON(s.path, all), end(sent)); err != nil {
			t.Fatal(err)
		}
		h.Sum = TextSum("a third")
	}
	h.Session = ""
	if _, ok, err := s.Reserve(h); err != nil || !ok {
		t.Errorf("after a send dropped under an older dev: %v, %v; want it to pass", ok, err)
	}
}

func TestHandoffBriefPersistenceAndLegacy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-501/brief")
	if err != nil {
		t.Fatal(err)
	}
	// Seed a legacy handoffs.json entry without the "brief" field.
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyJSON := `[{"id":"H1","kind":"typed go","at":1700000100,"boss":"boss-dev","line":"legacy line","go":"run it","source":"page"}]`
	if err := os.WriteFile(s.path, []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	fullBrief := "First line summary\n\nSecond paragraph with details\n- step 1"
	saved, err := s.AddRecord(Handoff{
		Kind:     Command,
		At:       1700000200,
		Boss:     "boss-dev",
		Line:     FirstLine(fullBrief),
		Brief:    fullBrief,
		Go:       "do it",
		Why:      "explicit order",
		Source:   "page",
		Delivery: "prompt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID != "H2" || saved.Brief != fullBrief {
		t.Fatalf("saved = %+v, want ID=H2 and full brief", saved)
	}
	recent, err := s.RecentNoCard(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 {
		t.Fatalf("len(recent) = %d, want 2", len(recent))
	}
	if recent[0].ID != "H2" || recent[0].Brief != fullBrief || recent[0].Why != "explicit order" || recent[0].Delivery != "prompt" {
		t.Errorf("recent[0] = %+v, want H2 with brief/why/delivery", recent[0])
	}
	if recent[1].ID != "H1" || recent[1].Brief != "" || recent[1].Line != "legacy line" {
		t.Errorf("recent[1] = %+v, want legacy H1 with empty brief", recent[1])
	}
}

func TestHandoffsSentUpdatesBriefPreservingSum(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/tmux-501/sent-brief")
	if err != nil {
		t.Fatal(err)
	}
	baseBrief := "Ship fix for PR #449"
	baseSum := TextSum(baseBrief)
	reserved, err := s.ReserveNoCard(Handoff{
		Kind:   TypedGo,
		At:     1700000300,
		Boss:   "boss-dev",
		Line:   FirstLine(baseBrief),
		Brief:  baseBrief,
		Go:     "ship it",
		Source: SourceTyped,
		Sum:    baseSum,
	})
	if err != nil {
		t.Fatal(err)
	}
	assembled := baseBrief + "\n\n--- dev: boss-dev's list at 10:00:\nOpen asks: #1 Review PR\nIn progress: #2 Fix tests"
	reserved.Brief = assembled
	reserved.Delivery = "prompt"
	if err := s.Sent(reserved); err != nil {
		t.Fatal(err)
	}
	recent, err := s.RecentNoCard(5)
	if err != nil || len(recent) != 1 {
		t.Fatalf("RecentNoCard(5) = %+v, %v; want 1 record", recent, err)
	}
	got := recent[0]
	if got.ID != reserved.ID {
		t.Fatalf("got.ID = %q, want %q", got.ID, reserved.ID)
	}
	if got.Pending {
		t.Fatalf("got.Pending = true, want false")
	}
	if got.Brief != assembled {
		t.Fatalf("got.Brief = %q, want %q", got.Brief, assembled)
	}
	if got.Sum != baseSum {
		t.Fatalf("got.Sum = %q, want %q (resend hash must stay based on original brief)", got.Sum, baseSum)
	}
}
