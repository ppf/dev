package selector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fableUsageText = "You are currently using your subscription\n\n" +
	"Current week (all models): 45% used · day 1 of 7 · resets Dec 24 at 7pm (Europe/Warsaw)\n" +
	"Current week (Fable): 24% used · resets Dec 24 at 7pm (Europe/Warsaw)\n\nWhat's contributing to your usage?\n"

// stubFableUsage makes claude's /usage answer text (or fail on ""), and returns how often it was asked.
func stubFableUsage(t *testing.T, text string) *int {
	t.Helper()
	asked, old := 0, fableUsage
	fableUsage = func(context.Context) (string, error) {
		asked++
		if text == "" {
			return "", errors.New("no claude")
		}
		return text, nil
	}
	t.Cleanup(func() { fableUsage = old })
	return &asked
}

func writeTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseFableUsage(t *testing.T) {
	if used, resets, ok := parseFableUsage(fableUsageText); !ok || used != 24 || resets != "Dec 24 at 7pm (Europe/Warsaw)" {
		t.Errorf("parseFableUsage = %v, %q, %v", used, resets, ok)
	}
	if used, resets, ok := parseFableUsage("x\r\n  Current week (Fable): 99.5% used · resets Dec 24 \r\ny"); !ok || used != 99.5 || resets != "Dec 24" {
		t.Errorf("a line with spaces and CRLF = %v, %q, %v", used, resets, ok)
	}
	if used, resets, ok := parseFableUsage("Current week (Fable): 100% used"); !ok || used != 100 || resets != "" {
		t.Errorf("a line without a reset = %v, %q, %v", used, resets, ok)
	}
	for _, text := range []string{"", "Current week (all models): 45% used", "Current week (Fable): lots used"} {
		if _, _, ok := parseFableUsage(text); ok {
			t.Errorf("parseFableUsage(%q) gave a figure", text)
		}
	}
}

func TestReadFable(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	full := strings.Replace(fableUsageText, "(Fable): 24%", "(Fable): 100%", 1)
	hit := func(model string, at time.Time) string {
		return `{"time":"` + at.Format(time.RFC3339) + `","event":"rate_limit","session":"w","agent":"claude","model":"` + model + `"}` + "\n"
	}
	for _, tt := range []struct {
		name, usage, log string
		refresh          bool
		wantOut          bool
		wantNote         string
		wantMeter        bool
	}{
		{"its week below 100%", fableUsageText, "", true, false, "Claude on Fable, its week 24% used", true},
		{"its week used up", full, "", true, true, "Fable week 100% used: normal table", true},
		{"claude gives no usage: unknown, still on Fable", "", "", true, false, "Claude on Fable, its week unknown (claude /usage: no claude)", false},
		{"a usage text without a Fable week: unknown", "Current week (all models): 45% used", "", true, false,
			"Claude on Fable, its week unknown (claude /usage names no Fable week)", false},
		{"a hit of Fable by its full name", fableUsageText, hit("claude-fable-5-2", now.Add(-5*time.Minute)), true, true, "Fable limit hit: normal table", true},
		{"nothing kept and nothing asked: unknown", fableUsageText, "", false, false, "Claude on Fable, its week unknown", false},
		{"a Fable worker hit a limit", fableUsageText, hit("fable", now.Add(-5*time.Minute)), true, true, "Fable limit hit: normal table", true},
		{"an old hit says nothing", fableUsageText, hit("fable", now.Add(-time.Hour)), true, false, "Claude on Fable, its week 24% used", true},
		{"another model's hit says nothing", fableUsageText, hit("opus", now.Add(-5*time.Minute)), true, false, "Claude on Fable, its week 24% used", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stubFableUsage(t, tt.usage)
			if tt.log != "" {
				writeTestFile(t, dir, "selector.jsonl", tt.log)
			}
			f := ReadFable(context.Background(), dir, now, tt.refresh)
			if f.Out != tt.wantOut || f.Note != tt.wantNote || (f.Meter != nil) != tt.wantMeter {
				t.Errorf("ReadFable = %+v; want out %v, note %q, meter %v", f, tt.wantOut, tt.wantNote, tt.wantMeter)
			}
		})
	}
}

func TestReadFableCache(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	asked := stubFableUsage(t, fableUsageText)
	ReadFable(context.Background(), dir, now, true)
	if f := ReadFable(context.Background(), dir, now.Add(4*time.Minute), true); *asked != 1 || f.Meter == nil {
		t.Fatalf("a figure 4 minutes old: asked %d times, %+v; want it kept", *asked, f)
	}
	if f := ReadFable(context.Background(), dir, now.Add(6*time.Minute), true); *asked != 2 || f.Meter == nil || !f.Meter.At.Equal(now.Add(6*time.Minute)) {
		t.Fatalf("a figure 6 minutes old: asked %d times, %+v; want it asked again", *asked, f)
	}
	// Claude stops answering: the kept figure counts for half an hour, then the week is unknown and Fable stays on
	stubFableUsage(t, "")
	if f := ReadFable(context.Background(), dir, now.Add(30*time.Minute), true); f.Meter == nil || f.Out {
		t.Errorf("a figure 24 minutes old with claude silent = %+v; want it kept", f)
	}
	silent := stubFableUsage(t, "")
	if f := ReadFable(context.Background(), dir, now.Add(time.Hour), true); f.Meter != nil || f.Out || f.Note != "Claude on Fable, its week unknown (claude /usage: no claude)" {
		t.Errorf("a figure 54 minutes old with claude silent = %+v; want unknown with the reason, on Fable", f)
	}
	// A claude that fails isn't asked at every pick, but again after a Fable session's limit hit
	if f := ReadFable(context.Background(), dir, now.Add(time.Hour+2*time.Minute), true); *silent != 1 || f.Meter != nil || !strings.HasSuffix(f.Note, "(claude /usage: no claude)") {
		t.Errorf("2 minutes after a failed ask: asked %d times, %+v; want it not asked again, the reason kept", *silent, f)
	}
	writeTestFile(t, dir, "selector.jsonl", `{"time":"`+now.Add(time.Hour+3*time.Minute).Format(time.RFC3339)+`","event":"rate_limit","session":"w","agent":"claude","model":"fable"}`+"\n")
	if ReadFable(context.Background(), dir, now.Add(time.Hour+4*time.Minute), true); *silent != 2 {
		t.Errorf("after a Fable limit hit: asked %d times, want 2", *silent)
	}
	// A kept file that can't be parsed gives no figure
	writeTestFile(t, dir, claudeFableFile, `{"":{"used_pct":"100","at":"`+now.Add(time.Hour).Format(time.RFC3339)+`"}}`)
	if f := ReadFable(context.Background(), dir, now.Add(time.Hour+5*time.Minute), false); f.Meter != nil {
		t.Errorf("an unparsable kept file = %+v; want unknown", f)
	}
	// Another account has no figure of this one
	writeTestFile(t, dir, claudeFableFile, `{"":{"used_pct":24,"at":"`+now.Format(time.RFC3339)+`"}}`)
	if f := ReadFable(context.Background(), dir, now.Add(7*time.Minute), false); f.Meter == nil {
		t.Fatalf("this account = %+v; want its figure", f)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if f := ReadFable(context.Background(), dir, now.Add(7*time.Minute), false); f.Meter != nil {
		t.Errorf("another account = %+v; want unknown", f)
	}
}

// Two picks at once over an old figure: one asks, the other waits and reads what the first kept. Without the lock the
// second's failed ask put the old figure back over the first's 100%.
func TestReadFableTwoPicks(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	old := now.Add(-10 * time.Minute).Format(time.RFC3339)
	writeTestFile(t, dir, claudeFableFile, `{"":{"used_pct":24,"at":"`+old+`","asked":"`+old+`"}}`)
	first, second, firstDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var asked atomic.Int32
	prev := fableUsage
	t.Cleanup(func() { fableUsage = prev })
	fableUsage = func(context.Context) (string, error) {
		if asked.Add(1) == 1 {
			close(first)
			select {
			case <-second: // unlocked: the second pick read the old figure and asks too
			case <-time.After(300 * time.Millisecond):
			}
			return strings.Replace(fableUsageText, "(Fable): 24%", "(Fable): 100%", 1), nil
		}
		close(second)
		<-firstDone
		return "", errors.New("no claude")
	}
	go func() {
		defer close(firstDone)
		ReadFable(context.Background(), dir, now, true)
	}()
	<-first
	if f := ReadFable(context.Background(), dir, now, true); !f.Out || asked.Load() != 1 {
		t.Errorf("the second pick = %+v, claude asked %d times; want the first's 100%% and one ask", f, asked.Load())
	}
	<-firstDone
	if f := ReadFable(context.Background(), dir, now.Add(time.Minute), false); !f.Out || f.Meter == nil || f.Meter.UsedPct != 100 {
		t.Errorf("the figure kept = %+v; want the 100%% of the pick that got one", f)
	}
}

// A figure that can't be kept is still used, and the note says claude is asked every time.
func TestReadFableUnsaved(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, claudeFableFile), 0o700); err != nil {
		t.Fatal(err)
	}
	asked := stubFableUsage(t, fableUsageText)
	want := "Claude on Fable, its week 24% used; claude-fable.json can't be written, so claude is asked at every pick"
	for range 2 {
		if f := ReadFable(context.Background(), dir, now, true); f.Out || f.Meter == nil || f.Note != want {
			t.Errorf("ReadFable = %+v; want note %q", f, want)
		}
	}
	if *asked != 2 {
		t.Errorf("asked %d times, want 2", *asked)
	}
}

// A lock that can't be taken doesn't stop the pick, the note says what it costs, and the file another pick may be
// writing stays as it is.
func TestReadFableUnlocked(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	kept := `{"/other":{"used_pct":100,"at":"2026-12-18T17:59:00Z","asked":"2026-12-18T17:59:00Z"}}`
	writeTestFile(t, dir, claudeFableFile, kept)
	if err := os.Mkdir(filepath.Join(dir, claudeFableFile+".lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	stubFableUsage(t, fableUsageText)
	f := ReadFable(context.Background(), dir, now, true)
	if f.Out || f.Meter == nil || !strings.HasPrefix(f.Note, "Claude on Fable, its week 24% used; claude-fable.json.lock can't be taken (") ||
		!strings.HasSuffix(f.Note, "), so the figure asked now isn't kept") {
		t.Errorf("ReadFable = %+v; want the figure and a note on the lock", f)
	}
	if data, err := os.ReadFile(filepath.Join(dir, claudeFableFile)); err != nil || string(data) != kept {
		t.Errorf("the meters file after an unlocked pick = %q, %v; want it untouched", data, err)
	}
}

// A pick cancelled before the ask, or during it, stores no "just asked": the next pick asks.
func TestReadFableCancelled(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	old := now.Add(-10 * time.Minute).Format(time.RFC3339)
	writeTestFile(t, dir, claudeFableFile, `{"":{"used_pct":24,"at":"`+old+`","asked":"`+old+`"}}`)
	asked := stubFableUsage(t, strings.Replace(fableUsageText, "(Fable): 24%", "(Fable): 100%", 1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if f := ReadFable(ctx, dir, now, true); *asked != 0 || f.Out || f.Meter == nil || f.Meter.UsedPct != 24 {
		t.Errorf("a cancelled pick: asked %d times, %+v; want the kept 24%% and no ask", *asked, f)
	}
	prev := fableUsage
	fableUsage = func(ctx context.Context) (string, error) {
		cancel()
		return "", ctx.Err()
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	if f := ReadFable(ctx, dir, now, true); f.Out || f.Meter == nil || f.Meter.UsedPct != 24 {
		t.Errorf("a pick cancelled during the ask = %+v; want the kept 24%%", f)
	}
	fableUsage = prev
	if f := ReadFable(context.Background(), dir, now.Add(time.Minute), true); *asked != 1 || !f.Out {
		t.Errorf("the pick after cancelled ones: asked %d times, %+v; want claude asked and Fable out", *asked, f)
	}
}

// Another account's Fable hit leaves this account's Claude pool alone; its hit of any other model, and this account's
// own Fable hit, empty it.
func TestClaudeQuotaOtherAccountFable(t *testing.T) {
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	for _, tt := range []struct {
		name, model, account string
		want                 bool
	}{
		{"another account's Fable hit", "fable", "/other", false},
		{"another account's Opus hit", "opus", "/other", true},
		{"its own Fable hit", "fable", "", true},
	} {
		dir := t.TempDir()
		writeTestFile(t, dir, "selector.jsonl", `{"time":"`+now.Add(-5*time.Minute).Format(time.RFC3339)+
			`","event":"rate_limit","session":"w","agent":"claude","model":"`+tt.model+`","account":"`+tt.account+`"}`+"\n")
		if q := ClaudeQuota(dir, now); q.Known != tt.want {
			t.Errorf("%s: ClaudeQuota known = %v, want %v", tt.name, q.Known, tt.want)
		}
	}
}

func TestFableSubagent(t *testing.T) {
	var off *Fable
	for _, tt := range []struct {
		f     *Fable
		model string
		want  string
	}{
		{off, "fable", ""},
		{&Fable{}, "fable", "fable"},
		{&Fable{}, "opus", ""},
		{&Fable{}, "", ""},
		{&Fable{Out: true}, "fable", ""},
	} {
		if got := tt.f.Subagent(tt.model); got != tt.want {
			t.Errorf("%+v.Subagent(%q) = %q, want %q", tt.f, tt.model, got, tt.want)
		}
	}
}

func TestResolveClaudeOnFable(t *testing.T) {
	on := &Fable{Note: "Claude on Fable, its week 24% used"}
	unknown := &Fable{Note: "Claude on Fable, its week unknown"}
	out := &Fable{Out: true, Note: "Fable week 100% used: normal table"}
	all := []string{"codex", "agy"}
	for _, tt := range []struct {
		name string
		r    Request
		want string
		note string
	}{
		{"setting off", Request{Kind: Feature}, "claude opus medium", ""},
		{"setting on", Request{Kind: Feature, Fable: on}, "claude fable medium", on.Note},
		{"meter unknown: still Fable", Request{Kind: Feature, Fable: unknown}, "claude fable medium", unknown.Note},
		{"Fable at 100%: the normal table", Request{Kind: Feature, Fable: out}, "claude opus medium", out.Note},
		{"--model given wins", Request{Kind: Feature, Fable: on, Model: "opus"}, "claude opus medium", ""},
		{"--change scales the effort, not the model", Request{Kind: Feature, Change: Hard, Reason: "why", Fable: on}, "claude fable high", on.Note},
		{"a simple change", Request{Kind: Feature, Change: Simple, Fable: on}, "claude fable medium", on.Note},
		{"hardest: the first of its two Claude options", Request{Kind: Hardest, Fable: on}, "claude fable high", on.Note},
		{"hardest: its second by --effort", Request{Kind: Hardest, Fable: on, Agent: "claude", Effort: "medium"}, "claude fable medium", on.Note},
		{"skill-run: its two Claude options are one", Request{Kind: SkillRun, Fable: on}, "claude fable medium", on.Note},
		{"no Claude option left for the project: no note", Request{Kind: Feature, Agents: all, Fable: on, Models: map[string][]string{"claude": {"sonnet"}}},
			"codex gpt-6.3-astra medium", ""},
		{"easy for a Claude-only project: haiku's place, low", Request{Kind: Easy, Fable: on}, "claude fable low", on.Note},
		{"the order between agents stays", Request{Kind: ScopedCode, Agents: all, Fable: on}, "agy gemini-4-neon-medium", on.Note},
		{"allowed models still bind", Request{Kind: Feature, Fable: on, Models: map[string][]string{"claude": {"opus"}}},
			"claude opus medium", "fable is not on the allowed models list: normal table"},
		{"allowed models with fable", Request{Kind: Feature, Fable: on, Models: map[string][]string{"claude": {"fable"}}},
			"claude fable medium", on.Note},
		{"--model fable: the pick's own model", Request{Kind: Feature, Fable: on, Model: "fable"}, "claude fable medium", on.Note},
		{"--model fable by --override while Fable is out: no note", Request{Kind: Feature, Fable: out, Model: "fable", Override: "why"}, "claude fable medium", ""},
		{"--model fable, only fable allowed", Request{Kind: Feature, Fable: on, Model: "fable", Models: map[string][]string{"claude": {"fable"}}},
			"claude fable medium", on.Note},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.r.MinRemainingPct = -1
			res, err := Resolve(tt.r)
			if err != nil || res.Start.String() != tt.want || res.Fable != tt.note {
				t.Fatalf("Resolve = %s, fable %q, %v; want %s, %q", res.Start, res.Fable, err, tt.want, tt.note)
			}
			if tt.note != "" && !strings.Contains(res.PickReason, "; "+tt.note) {
				t.Errorf("pick reason %q doesn't say %q", res.PickReason, tt.note)
			}
			if tt.note == "" && strings.Contains(res.PickReason, "Fable") {
				t.Errorf("pick reason %q names Fable", res.PickReason)
			}
		})
	}
	// The Claude option stays where it was in the row
	res, err := Resolve(Request{Kind: ScopedCode, Agents: all, Fable: on, MinRemainingPct: -1})
	if err != nil || len(res.Alternatives) < 2 || res.Alternatives[1].String() != "claude fable medium" {
		t.Errorf("scoped-code alternatives = %v, %v; want claude fable medium third in the row", res.Alternatives, err)
	}
}

func TestResolveReviewerClaudeOnFable(t *testing.T) {
	on := &Fable{Note: "Claude on Fable, its week 24% used"}
	out := &Fable{Out: true, Note: "Fable week 100% used: normal table"}
	for _, tt := range []struct {
		name string
		r    ReviewRequest
		want string
		note string
	}{
		{"setting off", ReviewRequest{Author: "codex"}, "claude opus medium", ""},
		{"setting on", ReviewRequest{Author: "codex", Fable: on}, "claude fable medium", on.Note},
		{"a hard change", ReviewRequest{Author: "codex", Change: Hard, Fable: on}, "claude fable high", on.Note},
		{"Fable at 100%", ReviewRequest{Author: "codex", Fable: out}, "claude opus medium", out.Note},
		{"--model given wins", ReviewRequest{Author: "codex", Fable: on, Model: "opus"}, "claude opus medium", ""},
		{"only fable allowed", ReviewRequest{Author: "codex", Fable: on, Models: map[string][]string{"claude": {"fable"}}}, "claude fable medium", on.Note},
		{"--model fable, only fable allowed", ReviewRequest{Author: "codex", Fable: on, Model: "fable", Models: map[string][]string{"claude": {"fable"}}},
			"claude fable medium", on.Note},
		{"Claude's own code: no Claude reviewer, no note", ReviewRequest{Author: "claude", Agents: []string{"codex"}, Fable: on}, "codex gpt-6.3-astra medium", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.r.MinRemainingPct = -1
			res, err := ResolveReviewer(tt.r)
			if err != nil || res.Start.String() != tt.want || res.Fable != tt.note {
				t.Fatalf("ResolveReviewer = %s, fable %q, %v; want %s, %q", res.Start, res.Fable, err, tt.want, tt.note)
			}
			if tt.note != "" && !strings.Contains(res.PickReason, "; "+tt.note) {
				t.Errorf("pick reason %q doesn't say %q", res.PickReason, tt.note)
			}
		})
	}
}
