package itemview

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/todo"
)

// handOnCard is a hand-on card whose brief has n lines, and its view's actions, noting what goes out.
func handOnCard(n int) (Item, func() []string, Actions) {
	var lines, calls []string
	for i := range n {
		lines = append(lines, fmt.Sprintf("brief line %d.", i+1))
	}
	brief := strings.Join(lines, "\n")
	it := Item{Boss: "manager", Shown: todo.Shown{ID: 7, Text: "Hand on to boss-dev?", Details: "Sound, small.",
		Options: []string{"Hand it on | send brief (Recommended)", "Drop it | cancel"},
		HandOn:  &todo.HandOnSpec{TargetBoss: "boss-dev", Brief: brief, BriefSHA256: inbox.ExactSum(brief), Revision: 3}}}
	return it, func() []string { return calls }, Actions{
		Answer: func(string, int, string, string) (string, error) { calls = append(calls, "plain"); return "", nil },
		HandOn: func(boss string, id int, q, a string, expect todo.HandOnExpect) (string, error) {
			picked, err := todo.Pick(expect.Options, a)
			if err != nil {
				return "", err
			}
			calls = append(calls, fmt.Sprintf("%s #%d %s %d %v", boss, id, picked, expect.Revision, expect.BriefSHA256 == inbox.ExactSum(brief)))
			return "ok", nil
		},
	}
}

func drawBrief(t *testing.T, m Model) Model {
	t.Helper()
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	out := FrameOutput{File: f, Drawn: func(msg tea.Msg) { m, _ = m.Update(msg) }}
	if _, err := out.Write([]byte(m.View(m.w, m.h, now))); err != nil {
		t.Fatal(err)
	}
	return m
}

// A brief that fits is read at once; the answer carries its revision and hash, also to a closed manager.
func TestHandOnFits(t *testing.T) {
	for _, closed := range []bool{false, true} {
		it, calls, acts := handOnCard(3)
		it.Closed = closed
		m := drawBrief(t, New(it, acts, false).Resize(Width, 40))
		if v := ansi.Strip(m.View(Width, 40, now)); !strings.Contains(v, "brief to boss-dev") || !strings.Contains(v, "brief line 3.") || strings.Contains(v, "pgdn") {
			t.Errorf("view:\n%s", v)
		}
		if m = press(m, "1"); !m.Done || !slices.Equal(calls(), []string{"manager #7 Hand it on 3 true"}) {
			t.Errorf("closed %v: done %v calls %v msg %q", closed, m.Done, calls(), m.msg)
		}
	}
}

// A brief taller than the box is handed on only once every line was on screen, by its key, ⏎ or typed.
func TestHandOnScrolls(t *testing.T) {
	const h = 20
	it, calls, acts := handOnCard(60)
	m := New(it, acts, false).Resize(Width, h)
	for _, ks := range [][]string{{"1"}, {"enter"}, {"m", "hand it on", "enter"}, {"m", "1", "enter"}} {
		if got := press(m, ks...); got.Done || len(calls()) != 0 || !strings.Contains(got.msg, "Read the whole brief") {
			t.Fatalf("%v unread: done %v calls %v msg %q", ks, got.Done, calls(), got.msg)
		}
	}
	seen := map[string]bool{}
	for range 30 {
		v := ansi.Strip(m.View(Width, h, now))
		m = drawBrief(t, m)
		if n := strings.Count(v, "\n") + 1; n > h {
			t.Fatalf("%d rows in a box of %d", n, h)
		}
		for i := range 60 {
			if l := fmt.Sprintf("brief line %d.", i+1); strings.Contains(v, l) {
				seen[l] = true
			}
		}
		if m.allRead != (len(seen) == 60) {
			t.Fatalf("allRead %v with %d of 60 lines shown", m.allRead, len(seen))
		}
		m = press(m, " ")
	}
	if !m.allRead {
		t.Fatal("the end was never reached")
	}
	if m = press(m, "1"); !m.Done || !slices.Equal(calls(), []string{"manager #7 Hand it on 3 true"}) {
		t.Errorf("read: done %v calls %v msg %q", m.Done, calls(), m.msg)
	}
}

// Dropping or correcting needs no reading; a narrower box starts the reading anew, one with no room says so.
func TestHandOnOther(t *testing.T) {
	it, calls, acts := handOnCard(60)
	m := New(it, acts, false).Resize(Width, 20)
	press(m, "2")
	press(m, "m", "smaller", "enter")
	press(m, "m", "2", "enter") // a typed number goes out as the option it names here
	if want := []string{"manager #7 Drop it 3 true", "manager #7 smaller 3 true", "manager #7 Drop it 3 true"}; !slices.Equal(calls(), want) {
		t.Errorf("calls %v, want %v", calls(), want)
	}
	if n := press(m, " ", " ").Resize(50, 20); n.scroll != 0 || n.allRead {
		t.Errorf("narrower: scroll %d, allRead %v", n.scroll, n.allRead)
	}
	if short := press(New(it, acts, false).Resize(Width, 8), "1"); short.Done || !strings.Contains(short.msg, "taller") {
		t.Errorf("too short: done %v msg %q", short.Done, short.msg)
	}
	if unsized := press(New(it, acts, false), "1"); unsized.Done {
		t.Error("handed on before anything was drawn")
	}
}

// An item waiting on a hand-on card shows its brief too.
func TestHandOnWaitsOn(t *testing.T) {
	card, calls, acts := handOnCard(3)
	it := Item{Boss: "manager", Shown: todo.Shown{ID: 8, Text: "Cache CI", WaitsOn: &todo.WaitsOn{ID: 7, Text: card.Text, Options: card.Options, HandOn: card.HandOn}}}
	m := drawBrief(t, New(it, acts, false).Resize(Width, 40))
	if v := ansi.Strip(m.View(Width, 40, now)); !strings.Contains(v, "brief line 3.") {
		t.Errorf("view:\n%s", v)
	}
	if press(m, "1"); !slices.Equal(calls(), []string{"manager #7 Hand it on 3 true"}) {
		t.Errorf("calls %v", calls())
	}
}

// What would act on the terminal or hide text shows as its code; the hash stays the original's.
func TestBriefShown(t *testing.T) {
	for in, want := range map[string]string{
		"a\U000e0100\ufe0e\u3164\u2800b":                     "a<U+E0100><U+FE0E><U+3164><U+2800>b",
		"a\ufe0f\u200db `\u200drm`":                          "a<U+FE0F><U+200D>b `<U+200D>rm`",
		"v1\ufe0f *\ufe0f |\ufe0f 1\ufe0f\u200d2":            "v1<U+FE0F> *<U+FE0F> |<U+FE0F> 1<U+FE0F><U+200D>2",
		"\U0001f525\u200drm":                                 "\U0001f525<U+200D>rm",
		"\U0001f469\U0001f3fd\u200d\U0001f4bb #\ufe0f\u20e3": "\U0001f469\U0001f3fd\u200d\U0001f4bb #\ufe0f\u20e3",
		"1\ufe0f\u20e3 \u2194\ufe0f":                         "1\ufe0f\u20e3 \u2194\ufe0f",
		"x\u200dy\u2764\ufe0f\u200d\U0001f525":               "x<U+200D>y\u2764\ufe0f\u200d\U0001f525",
	} {
		if got := (todo.HandOnSpec{Brief: in}).Shown(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	h := todo.HandOnSpec{Brief: "a\x1b[2Kb\r\n\tc\u202ed 👨\u200d👩"}
	if got, want := h.Shown(), "a<U+001B>[2Kb<U+000D>\n<U+0009>c<U+202E>d 👨\u200d👩"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A long line wraps, and what would act on the terminal shows as its code: nothing of a brief is hidden in the box.
func TestHandOnWholeLine(t *testing.T) {
	it, _, acts := handOnCard(1)
	it.HandOn.Brief = strings.Repeat("word ", 60) + "keep\x1b[2Kgone"
	m := drawBrief(t, New(it, acts, false).Resize(Width, 40))
	if v := m.View(Width, 40, now); !m.allRead || !strings.Contains(ansi.Strip(v), "keep<U+001B>[2Kgone") || strings.Contains(v, "\x1b[2K") {
		t.Errorf("all read %v:\n%s", m.allRead, ansi.Strip(v))
	}
}

// A width changed while a message takes rows: paging on skips none, and the brief's end still counts as read.
func TestHandOnResizedUnderMessage(t *testing.T) {
	it, calls, acts := handOnCard(60)
	m := press(New(it, acts, false).Resize(Width, 20), "1").Resize(60, 20)
	if m.msg == "" {
		t.Fatal("no message on screen")
	}
	for range 30 {
		m = press(drawBrief(t, m), " ")
	}
	if m = press(m, "1"); len(calls()) != 1 {
		t.Errorf("read to the end, not handed on: %q", m.msg)
	}
}
func TestHandOnCountsWrittenFrames(t *testing.T) {
	it, calls, acts := handOnCard(60)
	m := drawBrief(t, New(it, acts, false).Resize(Width, 20))
	for range 30 {
		m = press(m, " ")
		_ = m.View(Width, 20, now) // Prepared, then replaced in the renderer's buffer.
	}
	if got := press(m, "1"); got.Done || len(calls()) != 0 {
		t.Fatalf("approved without writing the pages: %v", calls())
	}
	tall := m.Resize(Width, 100)
	if got := press(tall, "1"); got.Done {
		t.Fatal("approved before the taller frame was written")
	}
	_, _, tallSpan := tall.render(tall.w, tall.h, now)
	frame := briefFrame{tall.layout, tallSpan}
	if drawn, _ := tall.Update(frame); !drawn.allRead {
		t.Fatal("the full frame did not count at its original width")
	}
	m = m.Resize(Width-1, 20)
	m, _ = m.Update(frame)
	if got := press(m, "1"); got.Done {
		t.Fatal("an acknowledgement from the old width counted after rewrapping")
	}
	for range 30 {
		m = press(drawBrief(t, m), " ")
	}
	if got := press(drawBrief(t, m), "1"); !got.Done || len(calls()) != 1 {
		t.Fatalf("a written brief could not be approved: %v", calls())
	}
}

func TestHandOnKeepsIndentation(t *testing.T) {
	it, _, acts := handOnCard(1)
	it.HandOn.Brief = "        a\n            b\n\tc"
	m := New(it, acts, false).Resize(20, 40)
	view := ansi.Strip(m.View(20, 40, now))
	for _, line := range []string{"│         a", "│             b", "│ <U+0009>c"} {
		if !strings.Contains(view, line) {
			t.Errorf("missing %q in:\n%s", line, view)
		}
	}
}
