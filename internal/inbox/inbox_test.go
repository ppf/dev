package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestFromHook(t *testing.T) {
	long := strings.Repeat("word ", 60)
	tests := []struct {
		name, input string
		want        string
		ok          bool
	}{
		{"finished", `{"hook_event_name":"Stop","last_assistant_message":"Done.\n\nPR opened"}`, "w finished: Done. PR opened", true},
		{"finished without a message", `{"hook_event_name":"Stop"}`, "w finished", true},
		{"failed", `{"hook_event_name":"StopFailure","error":"rate_limit"}`, "w failed: rate_limit", true},
		{"failed with Claude's message", `{"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"You've hit your session limit · resets 7:10pm (Europe/Warsaw)"}`,
			"w failed: rate_limit: You've hit your session limit · resets 7:10pm (Europe/Warsaw)", true},
		{"failed with details", `{"hook_event_name":"StopFailure","error":"rate_limit","error_details":"429 Too Many Requests"}`, "w failed: rate_limit (429 Too Many Requests)", true},
		{"failed with a message and details", `{"hook_event_name":"StopFailure","error":"server_error","error_details":"Overloaded","last_assistant_message":"API Error: 529"}`,
			"w failed: server_error: API Error: 529 (Overloaded)", true},
		{"failed without an error", `{"hook_event_name":"StopFailure"}`, "w failed: stopped on an error", true},
		{"permission", `{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"}`,
			"w needs a decision: Claude needs your permission to use Bash", true},
		{"question", `{"hook_event_name":"Notification","notification_type":"elicitation_dialog","message":"Pick one"}`, "w needs a decision: Pick one", true},
		{"codex permission", `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"rm -rf build","description":"Delete build/"}}`,
			"w needs a decision: Delete build/", true},
		{"codex patch permission", `{"hook_event_name":"PermissionRequest","tool_name":"apply_patch","tool_input":"*** Begin Patch"}`,
			"w needs a decision: permission request apply_patch", true},
		{"codex permission without a tool", `{"hook_event_name":"PermissionRequest"}`, "w needs a decision: permission request", true},
		{"idle reminder makes none", `{"hook_event_name":"Notification","notification_type":"idle_prompt"}`, "", false},
		{"tool event makes none", `{"hook_event_name":"PostToolUse"}`, "", false},
		{"malformed makes none", `{`, "", false},
		{"truncated", `{"hook_event_name":"Stop","last_assistant_message":"` + long + `"}`, "w finished: " + strings.TrimSpace(long), true},
		{"asks", `{"hook_event_name":"Stop","last_assistant_message":"PR #12 merged.\n\nShould I start the next item?"}`, "w asks: Should I start the next item?", true},
		{"asks in bold", `{"hook_event_name":"Stop","last_assistant_message":"Done.\n**Merge it now?**\n"}`, "w asks: **Merge it now?**", true},
		{"asks with its options", `{"hook_event_name":"Stop","last_assistant_message":"Two ways:\nWhich one?\n1. Rewrite\n2. Patch"}`, "w asks: Which one? 1. Rewrite 2. Patch", true},
		{"a question further up isn't asked", `{"hook_event_name":"Stop","last_assistant_message":"Which?\n- a\n- b\n- c\n- d\n- e"}`, "w finished: Which? - a - b - c - d - e", true},
		{"a question answered after isn't asked", `{"hook_event_name":"Stop","last_assistant_message":"Why did it fail?\nThe cache was stale.\nFixed."}`, "w finished: Why did it fail? The cache was stale. Fixed.", true},
		{"code ending in ? isn't asked", `{"hook_event_name":"Stop","last_assistant_message":"Made it optional: ` + "`colou?r?`" + `"}`, "w finished: Made it optional: `colou?r?`", true},
		{"long options keep the question", `{"hook_event_name":"Stop","last_assistant_message":"Which approach?\n1. ` + long + `\n2. b"}`, "w asks: Which approach? 1. " + strings.Repeat("word ", 36) + "…", true},
		{"a heading isn't asked", `{"hook_event_name":"Stop","last_assistant_message":"## What changed?\n- a\n- b"}`, "w finished: ## What changed? - a - b", true},
		{"a long question keeps its end", `{"hook_event_name":"Stop","last_assistant_message":"` + long + `ok?"}`, "w asks: …" + strings.Repeat("word ", 39) + "ok?", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n, ok := FromHook("w", []byte(tt.input))
			if ok != tt.ok || ok && n.String() != tt.want {
				t.Errorf("FromHook = %q, %v; want %q, %v", n.String(), ok, tt.want, tt.ok)
			}
		})
	}
}

func TestResetTime(t *testing.T) {
	warsaw := mustZone(t, "Europe/Warsaw")
	now := time.Date(2026, 10, 20, 18, 30, 0, 0, warsaw)
	tests := []struct {
		name, msg string
		want      time.Time
		ok        bool
	}{
		{"today", "You've hit your session limit · resets 7:10pm (Europe/Warsaw)", time.Date(2026, 10, 20, 19, 10, 0, 0, warsaw), true},
		{"on the hour", "You've hit your session limit · resets 8pm (Europe/Warsaw)", time.Date(2026, 10, 20, 20, 0, 0, 0, warsaw), true},
		{"tomorrow", "You've hit your session limit · resets 2:05am (Europe/Warsaw)", time.Date(2026, 10, 21, 2, 5, 0, 0, warsaw), true},
		{"just passed", "You've hit your session limit · resets 6pm (Europe/Warsaw)", time.Date(2026, 10, 20, 18, 0, 0, 0, warsaw), true},
		{"just passed, before midnight", "resets 11:55pm (Europe/Warsaw)", time.Date(2026, 10, 20, 23, 55, 0, 0, warsaw), true},
		{"noon", "resets 12pm (Europe/Warsaw)", time.Date(2026, 10, 21, 12, 0, 0, 0, warsaw), true},
		{"a date", "You've hit your weekly limit · resets Oct 22 at 8pm (Europe/Warsaw)", time.Date(2026, 10, 22, 20, 0, 0, 0, warsaw), true},
		{"next year's date", "resets Jan 3 at 9am (Europe/Warsaw)", time.Date(2027, 1, 3, 9, 0, 0, 0, warsaw), true},
		{"another zone", "resets 7:10pm (America/New_York)", time.Date(2026, 10, 20, 19, 10, 0, 0, mustZone(t, "America/New_York")), true},
		{"just passed, a zone without clock changes", "resets 9:30pm (Asia/Kolkata)", time.Date(2026, 10, 20, 21, 30, 0, 0, mustZone(t, "Asia/Kolkata")), true},
		{"no zone: now's", "resets 7:10pm", time.Date(2026, 10, 20, 19, 10, 0, 0, warsaw), true},
		{"the last one", "resets 1pm (Europe/Warsaw)\nresets 7:10pm (Europe/Warsaw)", time.Date(2026, 10, 20, 19, 10, 0, 0, warsaw), true},
		{"unknown zone", "resets 7:10pm (Mars/Olympus)", time.Time{}, false},
		{"no reset", "You've hit your monthly spend limit. Run /usage-credits to manage your limit", time.Time{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ResetTime(tt.msg, now)
			if ok != tt.ok || !got.Equal(tt.want) {
				t.Errorf("ResetTime = %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{
		17*time.Minute + 59*time.Second: "17m", time.Hour: "1h", 65 * time.Minute: "1h 5m", 300 * time.Minute: "5h",
	} {
		if got := Span(d); got != want {
			t.Errorf("span(%s) = %q, want %q", d, got, want)
		}
	}
}

func testBox(t *testing.T) Box {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	b, err := Open("/private/tmp/tmux-501/default", "$3")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOpenPath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	b, _ := Open("/private/tmp/tmux-501/default", "$3")
	if b.path != "/state/dev/inbox/private_tmp_tmux-501_default-_3.json" {
		t.Errorf("path = %q", b.path)
	}
}

func note(worker, text string) Note {
	n, _ := FromHook(worker, []byte(`{"hook_event_name":"Stop","last_assistant_message":"`+text+`"}`))
	return n
}

func TestAddDedupesAndTakes(t *testing.T) {
	b := testBox(t)
	for _, n := range []Note{note("a", "x"), note("a", "x"), note("b", "x"), note("a", "y")} {
		if _, err := b.Add(n, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	bt, err := b.Take()
	if err != nil {
		t.Fatal(err)
	}
	want := "[dev boss inbox] 3 worker update(s):\n- a finished: x\n- b finished: x\n- a finished: y"
	if bt.String() != want {
		t.Errorf("batch = %q, want %q", bt, want)
	}
	if bt, _ := b.Take(); bt.String() != "" {
		t.Errorf("second take = %q", bt)
	}
	// Dedupe outlives a take: the same note again is still a repeat
	if added, _ := b.Add(note("a", "y"), time.Time{}); added {
		t.Error("repeat after take was queued")
	}
}

// An Asks note is kept for Watch to repeat until the worker's next prompt (Forget).
func TestAddAsksKeepsQuestion(t *testing.T) {
	b := testBox(t)
	n, _ := FromHook("w", []byte(`{"hook_event_name":"Stop","last_assistant_message":"Merge it?"}`))
	if added, err := b.Add(n, time.Unix(100, 0)); !added || err != nil {
		t.Fatalf("Add = %v, %v", added, err)
	}
	ws, err := b.workers()
	if err != nil || ws["w"] == nil || ws["w"].Question != "Merge it?" || ws["w"].AskedAt != 100 {
		t.Fatalf("workers = %+v, %v; want the question kept", ws["w"], err)
	}
	if err := b.Forget("w"); err != nil {
		t.Fatal(err)
	}
	if ws, _ := b.workers(); ws["w"].Question != "" {
		t.Errorf("question %q kept past a new prompt", ws["w"].Question)
	}
}

func TestAddCaps(t *testing.T) {
	b := testBox(t)
	for i := range maxNotes + 3 {
		_, _ = b.Add(note("w", strings.Repeat("x", i+1)), time.Time{})
	}
	bt, _ := b.Take()
	if len(bt.Notes) != maxNotes || bt.Dropped != 3 || !strings.Contains(bt.String(), "\n(3 older update(s) dropped, kept in ") {
		t.Errorf("got %d notes, %d dropped", len(bt.Notes), bt.Dropped)
	}
}

func TestTakeForPasteRateLimits(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	due := now.Add(collectWindow)
	_, _ = b.Add(note("a", "1"), now)
	if bt, _ := b.TakeForPaste(due, false); len(bt.Notes) != 1 {
		t.Fatalf("first paste took %d", len(bt.Notes))
	}
	_, _ = b.Add(note("a", "2"), now)
	if bt, _ := b.TakeForPaste(due.Add(pasteGap-time.Second), false); len(bt.Notes) != 0 {
		t.Error("paste inside the gap")
	}
	bt, _ := b.TakeForPaste(due.Add(pasteGap), false)
	if len(bt.Notes) != 1 {
		t.Fatal("no paste after the gap")
	}
	_, _ = b.Add(note("b", "3"), now)
	if err := b.Restore(bt); err != nil {
		t.Fatal(err)
	}
	// A restored batch is due at once, ahead of newer notes
	got, _ := b.TakeForPaste(due.Add(pasteGap), false)
	if got.String() != "[dev boss inbox] 2 worker update(s):\n- a finished: 2\n- b finished: 3" {
		t.Errorf("after restore: %q", got)
	}
}

const (
	rule = "\x1b[38;5;244m" + "────────────────────────────────────────" + "\n\x1b[39m"
	foot = "  \x1b[38;5;110m~/repo\x1b[39m\n  auto mode on\n"
)

func TestInputEmpty(t *testing.T) {
	tests := []struct {
		name, screen string
		want         bool
	}{
		{"placeholder", "output\n" + rule + "❯\u00a0\x1b[2mTry \"create a util\"\x1b[0m\n" + rule + foot, true},
		{"blank", "output\n" + rule + "❯\u00a0\n" + rule + foot, true},
		{"named session", "output\n\x1b[38;5;244m──────────────────────────────────────── nightly-scan ─\n\x1b[39m❯\u00a0\n" + rule + foot, true},
		{"old box", "╭────────────────────────╮\n│ > \x1b[2mTry it\x1b[22m │\n╰────────────────────────╯\n", false},
		{"draft", "output\n" + rule + "❯\u00a0fix the login\n" + rule + foot, false},
		{"true-colour draft", "output\n" + rule + "❯\u00a0\x1b[38;2;100;100;100mfix the login\x1b[39m\n" + rule + foot, false},
		{"256-colour draft", "output\n" + rule + "❯\u00a0\x1b[38;5;2mfix\x1b[39m\n" + rule + foot, false},
		{"draft styled after dim reset", "output\n" + rule + "❯\u00a0\x1b[2m\x1b[0mfix\n" + rule + foot, false},
		{"multi-line draft", "output\n" + rule + "❯\u00a0\nsecond line\n" + rule + foot, false},
		{"no box (a dialog)", "Do you want to proceed?\n❯ 1. Yes\n  2. No\n", false},
		{"rule without prompt row", "output\n" + rule + "Esc to cancel\n" + rule + foot, false},
		{"empty screen", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := InputEmpty(tt.screen); got != tt.want {
				t.Errorf("InputEmpty = %v, want %v", got, tt.want)
			}
		})
	}
}

// observer runs Watch's rounds on one state, without tmux: each round returns the queued batch.
type observer struct {
	t   *testing.T
	s   state
	now time.Time
}

func newObserver(t *testing.T) *observer {
	return &observer{t: t, s: state{Last: map[string]string{}, Workers: map[string]*health{}}, now: time.Unix(100_000, 0)}
}

func (o *observer) ago(d time.Duration) string { return strconv.FormatInt(o.now.Add(-d).Unix(), 10) }

// round observes sights after d passes and returns the batch queued, and the notes holding.
func (o *observer) round(d time.Duration, sights ...sight) (queued string, holding []string) {
	o.t.Helper()
	o.now = o.now.Add(d)
	live := map[string]bool{}
	for _, w := range sights {
		live[w.Session] = true
	}
	for _, n := range o.s.observe(o.now, live, sights) {
		holding = append(holding, n.String())
	}
	return o.s.take().String(), holding
}

func worker(state, waitingFor, since string) sight {
	return sight{paneRow: paneRow{Session: "w", Since: since, WaitingFor: waitingFor}, trusted: state}
}

// A working worker is stuck once its hooks and screen both stay still StuckWorking, once per stretch.
func TestObserveProgress(t *testing.T) {
	o := newObserver(t)
	w := worker("working", "", o.ago(5*time.Hour))
	w.Active, w.screen = o.ago(StuckWorking-time.Minute), "s1"
	if got, _ := o.round(0, w); got != "" {
		t.Errorf("a long turn with recent tool calls: %q", got)
	}
	if got, _ := o.round(StuckWorking-time.Second, w); got != "" {
		t.Errorf("before the screen sat still StuckWorking: %q", got)
	}
	got, holding := o.round(time.Second, w)
	if want := "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m"; got != want {
		t.Errorf("stalled = %q, want %q", got, want)
	}
	w.Context = "85" // a note between doesn't let the stuck one repeat
	if got, _ := o.round(0, w); got != "[dev boss inbox] 1 worker update(s):\n- w high context: 85% used" {
		t.Errorf("context in the stretch = %q", got)
	}
	if sights := []sight{w}; len(o.s.observe(o.now, map[string]bool{"w": true}, sights)) == 0 || sights[0].stuckFrom != o.now.Add(-StuckWorking).Unix() {
		t.Errorf("stuckFrom = %d, want its last progress", sights[0].stuckFrom)
	}
	if got, holding2 := o.round(time.Minute, w); got != "" || len(holding2) != 1 || holding2[0] != "w stuck: no progress for 26m" || len(holding) != 1 {
		t.Errorf("same stretch = %q, holding %q then %q; want no repeat, its minutes current", got, holding, holding2)
	}
	w.screen = "s2"
	if got, _ := o.round(time.Minute, w); got != "" {
		t.Errorf("screen moved on: %q", got)
	}
	w.parked = true
	if got, _ := o.round(StuckWorking, w); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m, waiting on its background tasks" {
		t.Errorf("next stretch, parked on background tasks = %q", got)
	}
	w.Active = strconv.FormatInt(o.now.Unix(), 10) // a subagent's tool call
	if got, _ := o.round(StuckWorking-time.Second, w); got != "" {
		t.Errorf("a subagent's recent tool call: %q", got)
	}
}

// Without @agent_active (an older dev's hooks) progress falls back to the state's start.
func TestObserveProgressWithoutActive(t *testing.T) {
	o := newObserver(t)
	w := worker("working", "", o.ago(StuckWorking-time.Minute))
	w.screen = "s1"
	if got, _ := o.round(time.Minute, w); got != "" {
		t.Errorf("first sight: %q; want its screen taken as progress", got)
	}
	if got, _ := o.round(StuckWorking, w); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m" {
		t.Errorf("stalled = %q", got)
	}
}

func TestObserveDecision(t *testing.T) {
	o := newObserver(t)
	if got, _ := o.round(0, worker("waiting", "permission_prompt", o.ago(StuckDecision))); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: waiting on a decision for 3m, unanswered" {
		t.Errorf("unanswered decision = %q", got)
	}
	if got, _ := o.round(time.Minute, worker("waiting", "idle_prompt", o.ago(time.Hour))); got != "" {
		t.Errorf("idle reminder isn't a decision: %q", got)
	}
}

// A decision handed to the Manager goes stuck as "leave it" while the Manager is there; gone, the boss gets it plain.
func TestObserveDecisionHanded(t *testing.T) {
	o := newObserver(t)
	w := worker("waiting", "permission_prompt", o.ago(StuckDecision))
	w.managed = true
	o.s.health("w").Handed = "an earlier wait"
	const plain = "[dev boss inbox] 1 worker update(s):\n- w stuck: waiting on a decision for 3m, unanswered"
	if got, _ := o.round(0, w); got != plain {
		t.Errorf("another wait handed = %q, want %q", got, plain)
	}
	o = newObserver(t)
	o.s.health("w").Handed = w.Since
	got, holding := o.round(0, w)
	if want := plain + "; " + leaveToManager; got != want || len(holding) != 1 || !strings.HasSuffix(holding[0], leaveToManager) {
		t.Errorf("handed = %q, holding %q; want %q", got, holding, want)
	}
	// One the user can answer on the page stays so in the reminder, whose Manager's copy says it
	o.s.health("w").OnPage = true
	notes := o.s.observe(o.now.Add(time.Second), map[string]bool{"w": true}, []sight{w})
	if len(notes) != 1 || !notes[0].Handed || !notes[0].OnPage {
		t.Fatalf("handed, on the page = %+v", notes)
	}
	copied := notes[0]
	copied.Handed, copied.Of = false, "boss-a"
	if got := copied.String(); !strings.Contains(got, onPage) || strings.Contains(got, "ask the user") {
		t.Errorf("the Manager's reminder = %q, want it to say the page answers", got)
	}
	w.managed = false
	if got, _ := o.round(time.Minute, w); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: waiting on a decision for 4m, unanswered" || o.s.health("w").OnPage {
		t.Errorf("Manager gone = %q, on the page %v; want the plain note", got, o.s.health("w").OnPage)
	}
	w.managed = true
	if got, holding := o.round(time.Minute, w); got != "" || len(holding) != 1 || strings.HasSuffix(holding[0], leaveToManager) {
		t.Errorf("Manager back = %q, holding %q; want it kept by the boss", got, holding)
	}
}

// A question a turn ended on is repeated while the worker rests: after AskAgain, then twice as long each time.
func TestObserveAsksAgain(t *testing.T) {
	o := newObserver(t)
	o.s.health("w").Question, o.s.health("w").AskedAt = "Merge it?", o.now.Unix()
	idle := worker("idle", "", o.ago(0))
	idle.Note = "asks: Merge it?"
	if got, _ := o.round(AskAgain-time.Second, idle); got != "" {
		t.Errorf("before AskAgain: %q", got)
	}
	reminded := worker("waiting", "idle_prompt", o.ago(0))
	reminded.Note = "asks: Merge it?"
	if got, _ := o.round(time.Second, reminded); got != "[dev boss inbox] 1 worker update(s):\n- w asks: Merge it? (unanswered for 30m)" {
		t.Errorf("first repeat = %q", got)
	}
	if got, _ := o.round(AskAgain-time.Second, idle); got != "" {
		t.Errorf("before twice AskAgain: %q", got)
	}
	if got, _ := o.round(time.Second, idle); got != "[dev boss inbox] 1 worker update(s):\n- w asks: Merge it? (unanswered for 1h)" {
		t.Errorf("second repeat = %q", got)
	}
	o.now = o.now.Add(5 * time.Hour)
	if got, _ := o.round(0, worker("working", "", o.ago(0))); got != "" {
		t.Errorf("working: %q", got)
	}
	idle.Note = "asks: Merge it? (unanswered for 1h)" // the repeat's own note on the pane
	if got, _ := o.round(time.Minute, idle); got != "[dev boss inbox] 1 worker update(s):\n- w asks: Merge it? (unanswered for 6h 1m)" {
		t.Errorf("past several waits = %q; want one repeat", got)
	}
	if got, _ := o.round(time.Minute, idle); got != "" {
		t.Errorf("right after: %q", got)
	}
	if got, _ := o.round(0); got != "" || len(o.s.Workers) != 0 {
		t.Errorf("worker gone: %q, health %v", got, o.s.Workers)
	}
}

// An idle worker's conclusive PR check with merge conflicts or no CI makes one note per idle stretch.
func TestObservePR(t *testing.T) {
	o := newObserver(t)
	since := o.ago(StuckIdlePR)
	add := func(pr prCheck) string {
		t.Helper()
		if n, ok := o.s.observePR(o.now, "w", since, false, pr); ok != (n.Worker != "") {
			t.Errorf("observePR = %+v, %v", n, ok)
		}
		return o.s.take().String()
	}
	if got := add(prCheck{number: 12, noChecks: true}); got != "" || o.s.health("w").PRChecked != "" {
		t.Errorf("inconclusive = %q, PRChecked %q; want no note, checked again", got, o.s.health("w").PRChecked)
	}
	if got := add(prCheck{number: 12, done: true, conflict: true, noChecks: true}); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: idle for 15m, PR #12 has merge conflicts and no CI checks" {
		t.Errorf("conflicted PR = %q", got)
	}
	if o.s.health("w").PRChecked != since {
		t.Errorf("PRChecked = %q, want the stretch %q", o.s.health("w").PRChecked, since)
	}
	o.round(0, worker("idle", "", since), worker("idle", "", since)) // a note between doesn't let it repeat
	if got := add(prCheck{number: 12, done: true, conflict: true}); got != "" {
		t.Errorf("same stretch: %q", got)
	}
	o.now = o.now.Add(time.Minute)
	since = o.ago(StuckIdlePR)
	if got := add(prCheck{number: 12, done: true, noChecks: true}); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: idle for 15m, PR #12 has no CI checks" {
		t.Errorf("next stretch = %q", got)
	}
	if got := add(prCheck{done: true}); got != "" {
		t.Errorf("merged or failed check: %q", got)
	}
}

// A worker's context use at ContextFull or over makes one note, again only after it drops back.
func TestObserveContext(t *testing.T) {
	o := newObserver(t)
	w := worker("working", "", o.ago(0))
	w.Context = "79"
	if got, _ := o.round(0, w); got != "" {
		t.Errorf("under ContextFull: %q", got)
	}
	w.Context = "85"
	if got, _ := o.round(0, w); got != "[dev boss inbox] 1 worker update(s):\n- w high context: 85% used" {
		t.Errorf("full = %q", got)
	}
	w.Context = "90"
	if got, _ := o.round(0, w); got != "" {
		t.Errorf("still full: %q", got)
	}
	w.Context = "20" // compacted, in the same turn: no prompt between
	o.round(0, w)
	w.Context = "85"
	if got, _ := o.round(time.Second, w); got != "[dev boss inbox] 1 worker update(s):\n- w high context: 85% used" {
		t.Errorf("full again = %q", got)
	}
}

// A decision handed to the manager tells the boss to leave it and the manager to answer the worker; Outside wins.
func TestNoteHanded(t *testing.T) {
	n := Note{Worker: "w", Kind: Decision, Text: "Bash"}
	for _, tt := range []struct {
		name string
		note func(Note) Note
		want string
	}{
		{"boss's", func(n Note) Note { n.Handed = true; return n }, "w needs a decision: Bash; " + leaveToManager},
		{"manager's", func(n Note) Note { n.Of = "boss-a"; return n },
			"w (boss-a's worker) needs a decision: Bash; ask the user, then send-keys only their pick to w yourself (its boss leaves it to you)"},
		{"outside", func(n Note) Note { n.Outside, n.Handed = true, true; return n }, "w needs a decision: Bash; " + leaveIt},
		{"on the page", func(n Note) Note { n.OnPage = true; return n },
			"w needs a decision: Bash; the user can answer it on the /manager page: don't ask it as a question too"},
		{"on the page, boss's", func(n Note) Note { n.OnPage, n.Handed = true, true; return n }, "w needs a decision: Bash; " + leaveToManager},
		{"on the page, manager's", func(n Note) Note { n.OnPage, n.Of = true, "boss-a"; return n },
			"w (boss-a's worker) needs a decision: Bash; the user can answer it on the /manager page: don't ask it as a question too, and send-keys only a pick they give you to w yourself (its boss leaves it to you)"},
	} {
		if got := tt.note(n).String(); got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Only the input dev marks so makes a note the user can answer on the page.
func TestFromHookOnPage(t *testing.T) {
	for field, want := range map[string]bool{`,"` + OnPageField + `":"1"`: true, "": false, `,"` + OnPageField + `":""`: false} {
		n, ok := FromHook("w", []byte(`{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"allow shell: ls"`+field+`}`))
		if !ok || n.Kind != Decision || n.OnPage != want {
			t.Errorf("note of %q = %+v, %v; want on the page %v", field, n, ok, want)
		}
	}
	if n, _ := FromHook("w", []byte(`{"hook_event_name":"Stop","last_assistant_message":"done","dev_on_page":"1"}`)); n.OnPage {
		t.Errorf("a finished turn's note = %+v", n)
	}
}

// Watch's notes on a worker a coordinator outside tmux started tell the boss to leave it, as its hook notes do.
func TestObserveOutside(t *testing.T) {
	o := newObserver(t)
	w := worker("working", "", o.ago(0))
	w.Context, w.Outside = "85", "1"
	want := "[dev boss inbox] 1 worker update(s):\n- w high context: 85% used; " + leaveIt
	if got, _ := o.round(0, w); got != want {
		t.Errorf("outside = %q, want %q", got, want)
	}
}

func TestCheckPR(t *testing.T) {
	old := ghPR
	t.Cleanup(func() { ghPR = old })
	pr := sidebar.PR{Number: 12, State: "open", URL: "https://github.com/o/r/pull/12"}
	repo := t.TempDir()
	dir := filepath.Join(repo, "sub")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(repo, ".github", "workflows"), dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		out  string
		want prCheck
	}{
		{`{"state":"OPEN","mergeable":"CONFLICTING","statusCheckRollup":[]}`, prCheck{number: 12, done: true, conflict: true, noChecks: true}},
		{`{"state":"OPEN","mergeable":"MERGEABLE","statusCheckRollup":[{"name":"test"}]}`, prCheck{number: 12, done: true}},
		{`{"state":"OPEN","mergeable":"UNKNOWN","statusCheckRollup":[{"name":"test"}]}`, prCheck{number: 12}},
		{`{"state":"MERGED","mergeable":"UNKNOWN","statusCheckRollup":[]}`, prCheck{done: true}},
	}
	for _, tt := range tests {
		ghPR = func(url string) ([]byte, error) {
			if url != pr.URL {
				t.Errorf("gh asked for %q", url)
			}
			return []byte(tt.out), nil
		}
		if got, err := checkPR(pr, dir); err != nil || got != tt.want {
			t.Errorf("checkPR(%s) = %+v, %v; want %+v", tt.out, got, err, tt.want)
		}
	}
	// No workflows: no checks are expected
	if err := os.RemoveAll(filepath.Join(repo, ".github")); err != nil {
		t.Fatal(err)
	}
	ghPR = func(string) ([]byte, error) { return []byte(tests[0].out), nil }
	if got, err := checkPR(pr, dir); err != nil || got != (prCheck{number: 12, done: true, conflict: true}) {
		t.Errorf("checkPR without workflows = %+v, %v; want no noChecks", got, err)
	}
}

func TestTeammates(t *testing.T) {
	claude := func(session string, window int, id string) paneRow {
		return paneRow{Session: session, Window: window, Pane: id, Command: "claude", StateCmd: "claude", Sidebar: "%1"}
	}
	rows := []paneRow{
		{Session: "team", Window: 1, Pane: "%1", Command: "dev", Sidebar: "%1"}, // its sidebar
		claude("team", 1, "%2"), claude("team", 1, "%3"), claude("team", 1, "%4"),
		claude("solo", 1, "%5"),
		claude("elsewhere", 2, "%6"), // no agent pane in window 1: not taken for a teammate
	}
	got := teammates(rows)
	for _, pane := range []string{"%1", "%2", "%3", "%4", "%5", "%6"} {
		if want := pane == "%1" || pane == "%3" || pane == "%4"; got[pane] != want {
			t.Errorf("teammates[%s] = %v, want %v", pane, got[pane], want)
		}
	}
}

// An answer's line has no worker; the same answer twice is queued twice, and the batch says it is the user's.
func TestAddAnswer(t *testing.T) {
	b := testBox(t)
	n := Answer(4, "Merge #148?", "Merge")
	for range 2 {
		if added, err := b.Add(n, time.Time{}); !added || err != nil {
			t.Fatalf("Add = %v, %v", added, err)
		}
	}
	bt, _ := b.Take()
	want := "[dev boss inbox] 2 worker update(s):\n- you answered #4 \"Merge #148?\": Merge\n- you answered #4 \"Merge #148?\": Merge\n" + answeredHint
	if bt.String() != want {
		t.Errorf("batch = %q, want %q", bt, want)
	}
}

// A start note says what to do by whose the item is: the user's, the boss's own parked one, a gone or running worker's; a closed
// boss's, whoever's, asks the manager to reopen it.
func TestStarted(t *testing.T) {
	gone := &todo.Session{ID: "$5", Name: "fix-login"}
	for _, tt := range []struct {
		it     todo.Shown
		closed bool
		want   string
	}{
		{todo.Shown{ID: 4, Text: "a"}, false, `#4 "a": while it still reads so and is marked started on your list, start a worker on it and link it with dev todo add --replaces 4 --on <worker>; or, if it is one of the three small things, do it yourself: dev todo add --replaces 4 --on boss, then dev todo doing 4; if it is the user's own to do, say so on the list (dev todo add --replaces 4 --on me "<text, why>", with --details '<what, why, done when>' when it has none)`},
		{todo.Shown{ID: 4, Text: "a", On: todo.Boss}, false, `#4 "a": while it still reads so and is marked started on your list, it is your own parked item: do it yourself (dev todo doing 4 takes the start), or start a worker on it and link it with dev todo add --replaces 4 --on <worker>`},
		{todo.Shown{ID: 4, Text: "a", On: "fix-login", Session: gone, Status: todo.StatusGone}, false, `#4 "a": while it still reads so and is marked started on your list, its worker fix-login is gone: start a fresh one on it and link it with dev todo add --replaces 4 --on <worker>`},
		{todo.Shown{ID: 4, Text: "a", On: "fix-login", Session: gone}, false, `#4 "a": while it still reads so and is marked started on your list, it is on fix-login: see what it does, or start a fresh worker on it and link it with dev todo add --replaces 4 --on <worker>`},
		{todo.Shown{ID: 4, Text: "a", On: "fix-login", Session: gone}, true, `boss-x #4 "a": boss-x is closed: reopen it (dev boss x --background), its start list asks it to start #4`},
		{todo.Shown{ID: 4, Text: "a", Details: "x"}, false, `#4 "a": while it still reads so and is marked started on your list, start a worker on it and link it with dev todo add --replaces 4 --on <worker>; or, if it is one of the three small things, do it yourself: dev todo add --replaces 4 --on boss, then dev todo doing 4; if it is the user's own to do, say so on the list (dev todo add --replaces 4 --on me "<text, why>", with --details '<what, why, done when>' when it has none); it has details: read them in dev todo --json (item 4's details), and put them in a worker's brief`},
		{todo.Shown{ID: 4, Text: "a", Details: "x"}, true, `boss-x #4 "a": boss-x is closed: reopen it (dev boss x --background), its start list asks it to start #4`},
	} {
		if n := Started("boss-x", tt.it, tt.closed); n.Text != tt.want || n.Kind != Start || n.Key != "start boss-x 4" {
			t.Errorf("Started(%+v, %v) = %+v, want text %q", tt.it, tt.closed, n, tt.want)
		}
	}
}

// A full inbox drops its oldest notes, never an answer nor a start: its item is ticked already, or waits on it.
func TestAddCapsKeepsAnswers(t *testing.T) {
	b := testBox(t)
	_, _ = b.Add(Answer(1, "a?", "Yes"), time.Time{})
	_, _ = b.Add(Started("boss-x", todo.Shown{ID: 2, Text: "b"}, false), time.Time{})
	for i := range maxNotes + 3 {
		_, _ = b.Add(note("w", strings.Repeat("x", i+1)), time.Time{})
	}
	bt, _ := b.Take()
	if len(bt.Notes) != maxNotes || bt.Dropped != 5 || bt.Notes[0].Kind != Answered || bt.Notes[1].Kind != Start {
		t.Errorf("got %d notes, %d dropped, first %+v, %+v; want the answer and the start kept first", len(bt.Notes), bt.Dropped, bt.Notes[0], bt.Notes[1])
	}
}

// A worker that is itself a boss sends its boss its unanswered question's repeat and stuck notes, not high context;
// its card's note still shows it.
func TestObserveBoss(t *testing.T) {
	o := newObserver(t)
	o.s.health("w").Question, o.s.health("w").AskedAt = "Merge it?", o.now.Unix()
	w := worker("idle", "", o.ago(0))
	w.Context, w.Herd, w.Note = "85", "1", "asks: Merge it?"
	got, holding := o.round(AskAgain, w)
	if got != "[dev boss inbox] 1 worker update(s):\n- w asks: Merge it? (unanswered for 30m)" {
		t.Errorf("queued = %q", got)
	}
	if !slices.Contains(holding, "w high context: 85% used") {
		t.Errorf("holding = %q, want the high context note", holding)
	}
	w = worker("working", "", o.ago(StuckWorking))
	w.Herd = "1"
	if got, _ := o.round(0, w); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m" {
		t.Errorf("stuck = %q", got)
	}
}

func TestUp(t *testing.T) {
	for kind, want := range map[string]bool{WaitsOnYou: true, Asks: true, Decision: true, Failed: true, Stuck: true,
		Finished: false, Context: false, Resumed: false} {
		if up(kind) != want {
			t.Errorf("up(%q) = %v", kind, !want)
		}
	}
}

// A planned wait mutes the stuck note of a worker parked on background tasks and the repeat of its question, not
// the stuck note of one still working nor a decision; once the wait ends while it works, its stuck clock starts there.
func TestObserveWaiting(t *testing.T) {
	o := newObserver(t)
	parked := worker("working", "", o.ago(5*time.Hour))
	parked.screen, parked.parked, parked.waiting = "s1", true, true
	o.round(0, parked)
	if got, _ := o.round(StuckWorking, parked); got != "" {
		t.Errorf("parked in a planned wait: %q", got)
	}
	busy := parked
	busy.parked = false
	if got, _ := o.round(time.Minute, busy); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 26m" {
		t.Errorf("working through a planned wait = %q, want stuck", got)
	}

	o = newObserver(t)
	parked.Since = o.ago(5 * time.Hour)
	o.round(0, parked)
	ended := parked
	ended.waiting, ended.waitEnd = false, o.now.Unix()
	if got, _ := o.round(time.Minute, ended); got != "" {
		t.Errorf("right after its wait ended: %q", got)
	}
	after := ended
	after.waitEnd = 0
	if got, _ := o.round(StuckWorking-time.Minute, after); got != "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m, waiting on its background tasks" {
		t.Errorf("25m after its wait ended = %q", got)
	}

	o = newObserver(t)
	o.s.health("w").Question, o.s.health("w").AskedAt = "Merge it?", o.now.Unix()
	idle := worker("idle", "", o.ago(0))
	idle.waiting = true
	if got, _ := o.round(AskAgain, idle); got != "" {
		t.Errorf("asks again in a planned wait: %q", got)
	}
	deciding := worker("waiting", "permission_prompt", o.ago(StuckDecision))
	deciding.waiting = true
	if got, _ := o.round(0, deciding); !strings.Contains(got, "w stuck: waiting on a decision for 3m, unanswered") {
		t.Errorf("a decision in a planned wait = %q, want it reported", got)
	}
}

// Real turn ends (boss-nocworx-core, 2026-11-18): an instruction to reply naming its options, and list items asking
// questions with a recommendation under a lead-in.
const (
	replyTurn = "**Step 2 of 4: connect the VPN.** I just checked and git.liquidweb.com still times out. Once you're connected, the pr-care worker (still open) checks the lw merge requests, including whether !2408 (CLOUD-539) has a reviewer yet.\n\n" +
		"Reply **Done** once it's connected, or **Skip** to leave the lw check for later."
	questionsTurn = "## To do\n1. ✅ Triage permission prompt\n2. ✅ lw merge request check\n" +
		"3. 👉 #11691: what to do with Priyanka's 2 non-blocking threads (Step 3 above)\n4. ⏳ !2408: add Carl as reviewer\n" +
		"5. ⏳ Send your Slack drafts: Vince (COM-120), Martin (CLOUD-360), David handover DM (#23)\n\n" +
		"Two questions:\n" +
		"- **#11691 threads:** should I post the two \"follow-up\" replies and file an unassigned COM card? I recommend **Yes**.\n" +
		"- **!2408:** should the pr-care worker add Carl as reviewer? I recommend **Yes**. He already plans to review it, and the reviewer notification is the only message he'd get."
)

// A turn ending on an instruction to reply with named options, or on list items that are questions, asks; a reply
// line naming no option and a courtesy closing don't.
func TestFromHookTurnEndAsks(t *testing.T) {
	tests := []struct {
		name, last, want string
		options          []string
	}{
		{"reply with bold options", replyTurn, "w asks: Reply **Done** once it's connected, or **Skip** to leave the lw check for later.", []string{"Done", "Skip"}},
		{"reply with slash options", "Merged.\nReply Done / Skip.", "w asks: Reply Done / Skip.", []string{"Done", "Skip"}},
		{"answer with bold options", "Answer **yes** or **no**.", "w asks: Answer **yes** or **no**.", []string{"yes", "no"}},
		{"answer either", "Answer either **A**, **B** or **C**.", "w asks: Answer either **A**, **B** or **C**.", []string{"A", "B", "C"}},
		{"hyphenated slash options", "Reply go/no-go.", "w asks: Reply go/no-go.", []string{"go", "no-go"}},
		{"options stop with the sentence", "Reply **Done** when it's up. I'll rerun **foo** then.", "w asks: Reply **Done** when it's up. I'll rerun **foo** then.", []string{"Done"}},
		{"reply after a sentence", "The VPN is down. Reply **Done** when it's up.", "w asks: The VPN is down. Reply **Done** when it's up.", []string{"Done"}},
		{"questions with recommendations", questionsTurn,
			"w asks: Two questions: - **#11691 threads:** should I post the two \"follow-up\" replies and file an unassigned COM card? I recommend **Yes**. - **!2408:** should the pr-care worker add Carl as reviewer? I rec…", nil},
		{"questions without a lead-in", "Done.\n- Post it? I recommend **Yes**.\n- Ping Carl? I'd suggest **No**.",
			"w asks: - Post it? I recommend **Yes**. - Ping Carl? I'd suggest **No**.", nil},
		{"questions under a question", "Which one?\n- Post it? I recommend **Yes**.\n- Ping? I recommend **No**.",
			"w asks: Which one? - Post it? I recommend **Yes**. - Ping? I recommend **No**.", nil},
		{"long questions keep the first", "Two questions:\n- " + strings.Repeat("word ", 25) + "post it? I recommend **Yes**.\n- " + strings.Repeat("word ", 25) + "ping? I recommend **No**.",
			"w asks: Two questions: - " + strings.Repeat("word ", 25) + "post it? I recommend **Yes**. - " + strings.Repeat("word ", 4) + "word …", nil},
		{"questions past the lines read", "Six questions:\n- A? I recommend **Yes**.\n- B? I recommend **Yes**.\n- C? I recommend **Yes**.\n- D? I recommend **Yes**.\n- E? I recommend **Yes**.\n- F? I recommend **Yes**.",
			"w asks: - B? I recommend **Yes**. - C? I recommend **Yes**. - D? I recommend **Yes**. - E? I recommend **Yes**. - F? I recommend **Yes**.", nil},
		{"options under a question asking more", "Which one?\n- A: cache it? I recommend **this**.\n- B: drop it", "w asks: Which one? - A: cache it? I recommend **this**. - B: drop it",
			[]string{"A: cache it? I recommend this.", "B: drop it"}},
		{"a quoted question label", "Your question: did the wait-until call succeed?\n- The call succeeded.\n- Nothing woke me.", "w finished: Your question: did the wait-until call succeed? - The call succeeded. - Nothing woke me.", nil},
		{"a bold quoted question label", "**Your question:** did it work?\n- Yes.", "w finished: **Your question:** did it work? - Yes.", nil},
		{"a question label", "Question: is it done?\n1. Yes", "w finished: Question: is it done? 1. Yes", nil},
		{"a q label", "q: is it done?\n- yes", "w finished: q: is it done? - yes", nil},
		{"a you asked label", "You asked: is it done?\n- Yes.", "w finished: You asked: is it done? - Yes.", nil},
		{"a blockquote question", "> is it done?\n- Yes.", "w finished: > is it done? - Yes.", nil},
		{"questions after a quote", "> is it done?\nTwo questions:\n- Deploy now? I recommend **Yes**.\n- Ping? I recommend **No**.", "w asks: Two questions: - Deploy now? I recommend **Yes**. - Ping? I recommend **No**.", nil},
		{"questions right under a quote", "> is it done?\n- Deploy now? I recommend **Yes**.", "w asks: - Deploy now? I recommend **Yes**.", nil},
		{"a closing question with options", "Which variants should I build: A1 + B1 + C1, and D1 too?\n- A1\n- B1", "w asks: Which variants should I build: A1 + B1 + C1, and D1 too? - A1 - B1", []string{"A1", "B1"}},
		{"a closing question with numbered options", "Merge now?\n1. Yes\n2. No", "w asks: Merge now? 1. Yes 2. No", []string{"Yes", "No"}},
		{"a reply sent", "Reply sent to Vince.", "w finished: Reply sent to Vince.", nil},
		{"a bold name after a reply verb", "Reply sent to **Vince**.", "w finished: Reply sent to **Vince**.", nil},
		{"a courtesy closing", "Merged and released v1.2.\nLet me know if anything breaks.", "w finished: Merged and released v1.2. Let me know if anything breaks.", nil},
		{"a reply instruction above the end", "Reply **Done** when connected.\nI'll wait.", "w finished: Reply **Done** when connected. I'll wait.", nil},
		{"a summary list", "Summary:\n- a\n- b", "w finished: Summary: - a - b", nil},
		{"a command to type", "Added the alias.\nType `dev status` to see it.", "w finished: Added the alias. Type `dev status` to see it.", nil},
		{"a check to confirm", "Released.\nConfirm `go test ./...` passes before merging.", "w finished: Released. Confirm `go test ./...` passes before merging.", nil},
		{"a slash after let me know", "Merged.\nLet me know if/when it lands.", "w finished: Merged. Let me know if/when it lands.", nil},
		{"an answer with a slash", "Answer: CI/CD pipelines are green.", "w finished: Answer: CI/CD pipelines are green.", nil},
		{"pick up with a slash", "Pushed.\nPick up/drop off logic fixed.", "w finished: Pushed. Pick up/drop off logic fixed.", nil},
		{"a how-to with two bold options", "Choose **Settings** or **Preferences** to find the toggle.", "w finished: Choose **Settings** or **Preferences** to find the toggle.", nil},
		{"slash words in a reply's sentence", "Reply with TCP/IP settings when you have them.", "w finished: Reply with TCP/IP settings when you have them.", nil},
		{"a recommendation without a bold answer", "Notes:\n- Was it slow? Yes, so I recommend caching.\n- Retry? Added; I suggest 3.", "w finished: Notes: - Was it slow? Yes, so I recommend caching. - Retry? Added; I suggest 3.", nil},
		{"answered questions in a list", "Findings:\n- Why did it fail? The cache was stale.\n- Fixed? Yes.", "w finished: Findings: - Why did it fail? The cache was stale. - Fixed? Yes.", nil},
		{"some items aren't questions", "Two things:\n- Post it? I recommend **Yes**.\n- Done the rest.", "w finished: Two things: - Post it? I recommend **Yes**. - Done the rest.", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "last_assistant_message": tt.last})
			if n, _ := FromHook("w", in); n.String() != tt.want {
				t.Errorf("FromHook = %q\nwant        %q", n.String(), tt.want)
			}
			var lines []string
			for l := range strings.Lines(tt.last) {
				if strings.TrimSpace(l) != "" {
					lines = append(lines, strings.TrimRight(l, "\n"))
				}
			}
			var opts []string
			if i := QuestionAt(lines); i >= 0 {
				opts = Options(lines[i:])
			}
			if !slices.Equal(opts, tt.options) {
				t.Errorf("Options = %q, want %q", opts, tt.options)
			}
		})
	}
}

// The user's doing note names the item, what they do, or that they stopped, the closed boss for the manager's; a newer
// one for the same item replaces the one still queued, others queue beside it, and a full inbox keeps it.
func TestAddUserDoing(t *testing.T) {
	for _, tt := range []struct {
		note Note
		want string
	}{
		{UserDoing("boss-a", 4, "Send the cert", "mailing ops", false, false), `the user is on #4 "Send the cert": mailing ops`},
		{UserDoing("boss-a", 4, "Send the cert", "", false, false), `the user is on #4 "Send the cert"`},
		{UserDoing("boss-a", 4, "Send the cert", "", true, false), `the user is on #4 "Send the cert": no longer on it`},
		{UserDoing("boss-a", 4, "Send the cert", "mailing ops", false, true), `the user is on boss-a #4 "Send the cert": mailing ops (boss-a is closed)`},
	} {
		if got := tt.note.String(); got != tt.want {
			t.Errorf("note = %q, want %q", got, tt.want)
		}
	}
	b := testBox(t)
	for _, n := range []Note{
		UserDoing("boss-a", 4, "a", "first", false, false),
		UserDoing("boss-a", 5, "b", "other item", false, false),
		UserDoing("boss-a", 4, "a", "second", false, false),
		UserDoing("boss-b", 4, "a", "closed one", false, true),
	} {
		if added, err := b.Add(n, time.Time{}); !added || err != nil {
			t.Fatalf("Add = %v, %v", added, err)
		}
	}
	for i := range maxNotes + 3 {
		_, _ = b.Add(note("w", strings.Repeat("x", i+1)), time.Time{})
	}
	bt, _ := b.Take()
	if len(bt.Notes) != maxNotes || bt.Notes[0].Text != `#4 "a": second` || bt.Notes[1].Text != `#5 "b": other item` || bt.Notes[2].Text != `boss-b #4 "a": closed one (boss-b is closed)` {
		t.Errorf("got %d notes, first %+v, %+v, %+v; want #4's second line in its place, #5 and boss-b's #4 beside it, all kept", len(bt.Notes), bt.Notes[0], bt.Notes[1], bt.Notes[2])
	}
}

// Doing notes past the cap go too, the oldest first, once no other droppable note is left.
func TestAddCapsDoing(t *testing.T) {
	b := testBox(t)
	_, _ = b.Add(Answer(1, "a?", "Yes"), time.Time{})
	for i := range maxNotes + 3 {
		_, _ = b.Add(UserDoing("boss-a", i+2, "x", "", false, false), time.Time{})
	}
	bt, _ := b.Take()
	if len(bt.Notes) != maxNotes || bt.Dropped != 4 || bt.Notes[0].Kind != Answered || bt.Notes[1].Key != "doing boss-a 6" {
		t.Errorf("got %d notes, %d dropped, first %+v, %+v; want %d, the answer kept, doing #2-#5 dropped", len(bt.Notes), bt.Dropped, bt.Notes[0], bt.Notes[1], maxNotes)
	}
}

// A queued doing note goes once its item is ticked or gone, or another item without doing took its number; a reworded
// item still marked doing keeps it, as does a stop on an open item; a failed lookup keeps it.
func TestWithdrawTicked(t *testing.T) {
	b := testBox(t)
	for _, n := range []Note{
		UserDoing("boss-a", 1, "old text", "on it", false, false),
		UserDoing("boss-a", 2, "ticked", "", false, false),
		UserDoing("boss-a", 3, "same title", "", false, false),
		UserDoing("boss-a", 4, "stopped", "", true, false),
		UserDoing("boss-b", 1, "unread", "", true, true),
		Answer(2, "q?", "Yes"),
	} {
		_, _ = b.Add(n, time.Time{})
	}
	type item struct{ doing bool }
	lists := map[string]map[int]item{"boss-a": {1: {doing: true}, 3: {}, 4: {}}}
	err := b.WithdrawTicked(func(boss string, id int) (bool, bool, error) {
		if boss == "boss-b" {
			return false, false, errors.New("list unread")
		}
		it, ok := lists[boss][id]
		return ok, it.doing, nil
	})
	if err == nil || !strings.Contains(err.Error(), "list unread") {
		t.Errorf("err = %v, want the failed lookup", err)
	}
	bt, _ := b.Take()
	var keys []string
	for _, n := range bt.Notes {
		keys = append(keys, n.Key)
	}
	if want := []string{"doing boss-a 1", "doing boss-a 4", "doing boss-b 1", "answer 2"}; !slices.Equal(keys, want) {
		t.Errorf("left %q, want %q", keys, want)
	}
}

// A batch put back after a failed send drops its doing note when a newer one for that item was queued meanwhile.
func TestRestoreKeepsNewerDoing(t *testing.T) {
	b := testBox(t)
	_, _ = b.Add(UserDoing("boss-a", 4, "a", "first", false, false), time.Time{})
	_, _ = b.Add(Answer(1, "q?", "Yes"), time.Time{})
	bt, _ := b.Take()
	_, _ = b.Add(UserDoing("boss-a", 4, "a", "", true, false), time.Time{})
	if err := b.Restore(bt); err != nil {
		t.Fatal(err)
	}
	got, _ := b.Take()
	if len(got.Notes) != 2 || got.Notes[0].Kind != Answered || got.Notes[1].Text != `#4 "a": no longer on it` {
		t.Errorf("after restore: %+v, want the answer, then only the stop", got.Notes)
	}
}

// A question its box never recorded (asked while the boss's inbox was off) is queued once the watcher sees it resting
// with that asks note: the boss gets it, then it repeats only as any asked question does.
func TestObserveUnsentQuestion(t *testing.T) {
	o := newObserver(t)
	idle := worker("idle", "", o.ago(time.Hour))
	idle.Note = "asks: Red or blue?"
	if got, _ := o.round(0, idle); got != "[dev boss inbox] 1 worker update(s):\n- w asks: Red or blue?" {
		t.Errorf("unsent question = %q", got)
	}
	if got, _ := o.round(time.Minute, idle); got != "" {
		t.Errorf("sent once: %q", got)
	}
	if got, _ := o.round(AskAgain, idle); got != "[dev boss inbox] 1 worker update(s):\n- w asks: Red or blue? (unanswered for 31m)" {
		t.Errorf("then repeated as any asked question: %q", got)
	}
	held := worker("idle", "", o.ago(time.Hour))
	held.Session, held.Note, held.waiting = "w3", "asks: Later?", true
	if got, _ := o.round(0, held); got != "" {
		t.Errorf("a worker in its planned wait: %q", got)
	}
	busy := worker("working", "", o.ago(time.Minute))
	busy.Session, busy.Note = "w2", "asks: Old?"
	if got, _ := o.round(0, busy); got != "" {
		t.Errorf("a working worker's old note: %q", got)
	}
	// Answered while the inbox was off (the box kept the old question): a new question is sent, the old never repeated
	o2 := newObserver(t)
	o2.s.health("w").Question, o2.s.health("w").AskedAt = "Old?", o2.now.Unix()
	next := worker("idle", "", o2.ago(0))
	next.Note = "asks: New?"
	if got, _ := o2.round(AskAgain, next); got != "[dev boss inbox] 1 worker update(s):\n- w asks: New?" {
		t.Errorf("a new question over an old one = %q", got)
	}
	done := worker("idle", "", o2.ago(0))
	o2.s.health("w").Question, o2.s.health("w").AskedAt = "Old?", o2.now.Unix()
	done.Note = "finished: merged"
	if got, _ := o2.round(4*AskAgain, done); got != "" {
		t.Errorf("an answered question repeated: %q", got)
	}
	// A health note took the question's place on its pane: the question still repeats
	o3 := newObserver(t)
	o3.s.health("w").Question, o3.s.health("w").AskedAt = "Merge?", o3.now.Unix()
	full := worker("idle", "", o3.ago(0))
	full.Note = "high context: 85% used"
	if got, _ := o3.round(AskAgain, full); !strings.Contains(got, "w asks: Merge? (unanswered for 30m)") {
		t.Errorf("under a health note = %q", got)
	}
}

// Reopened, an item's newest queued settled note goes; the user's own answer to it and other items' stay.
func TestWithdrawSettled(t *testing.T) {
	b := testBox(t)
	// An older note with the same number and text is an earlier item's (numbers restart): only the newest goes
	older := AnswerSettled(4, "Re-run CI?", "Retry")
	settled := AnswerSettled(4, "Re-run CI?", "Re-run")
	keep := []Note{older, Answer(4, "Re-run CI?", "Look first"), AnswerSettled(4, "Other?", "Yes"), AnswerSettled(5, "Re-run CI?", "Re-run")}
	for _, n := range []Note{older, settled, keep[1], keep[2], keep[3]} {
		if _, err := b.Add(n, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.WithdrawSettled(4, "Re-run CI?"); err != nil {
		t.Fatal(err)
	}
	bt, _ := b.Take()
	for i := range keep {
		keep[i].At = time.Time{}.Unix()
	}
	if !slices.Equal(bt.Notes, keep) {
		t.Errorf("left = %+v, want %+v", bt.Notes, keep)
	}
	n := AnswerOverruled(4, "Re-run CI?", "Look first", "Re-run", "manager")
	if want := `#4 "Re-run CI?" overruled by the user (the manager had settled it with Re-run): Look first`; n.Text != want || n.Key != "answer 4" {
		t.Errorf("overruled = %+v, want %q", n, want)
	}
	if n := AnswerOverruled(4, "Q?", "B", "A", "boss"); !strings.Contains(n.Text, "(you had decided A): B") {
		t.Errorf("overruled a boss's own = %q", n.Text)
	}
	// Rule-settled note is also withdrawn when reopened/overruled.
	rb := testBox(t)
	rn := AnswerSettledByRule(7, "Confirm draft?", "Save draft", 3)
	if want := `#7 "Confirm draft?" settled by the manager with your recommended option: Save draft (rule #3)`; rn.Text != want {
		t.Errorf("AnswerSettledByRule = %q, want %q", rn.Text, want)
	}
	if _, err := rb.Add(rn, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := rb.WithdrawSettled(7, "Confirm draft?"); err != nil {
		t.Fatal(err)
	}
	if got, _ := rb.Take(); len(got.Notes) != 0 {
		t.Errorf("WithdrawSettled left rule-settled note: %+v", got.Notes)
	}
}

func TestSpillFinished(t *testing.T) {
	b := Box{path: t.TempDir() + "/inbox.json"}
	finished := func(msg string) Note {
		n, _ := FromHook("w", []byte(`{"hook_event_name":"Stop","last_assistant_message":"`+msg+`"}`))
		return n
	}
	whole := strings.TrimSpace(strings.Repeat("word ", maxFinished/5))
	if got, err := b.spill(finished(whole)); err != nil || got != whole {
		t.Errorf("a note of %d characters = %q, %v; want it whole", len(whole), got, err)
	}
	long := strings.Repeat("line one\\nline two ", 100)
	got, err := b.spill(finished(long))
	if err != nil {
		t.Fatal(err)
	}
	head, path, ok := strings.Cut(got, " (whole note, ")
	if !ok || len([]rune(head)) != maxFinished+1 || !strings.HasPrefix(head, "line one line two") {
		t.Fatalf("a long note = %q; want its head and a path", got)
	}
	path = path[strings.Index(path, ": ")+2 : len(path)-1]
	if body, err := os.ReadFile(path); err != nil || string(body) != strings.ReplaceAll(long, "\\n", "\n")+"\n" {
		t.Errorf("file %s = %q, %v; want the whole message as sent", path, body, err)
	}
	if again, _ := b.spill(finished(long)); again != got {
		t.Errorf("a repeat = %q, want the same line %q", again, got)
	}
}

func TestSpillFinishedEdges(t *testing.T) {
	finished := func(msg string) Note {
		n, _ := FromHook("w", []byte(`{"hook_event_name":"Stop","last_assistant_message":"`+msg+`"}`))
		return n
	}
	dir := t.TempDir()
	b := Box{path: dir + "/inbox.json"}
	if got, err := b.spill(finished(strings.Repeat("x", maxFinished+1))); err != nil || !strings.Contains(got, "whole note, 1501 characters") {
		t.Errorf("one rune over the cap = %q, %v; want a file", got, err)
	}
	// The notes directory can't be made: the line says so and the error comes back
	if err := os.WriteFile(dir+"/file", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := Box{path: dir + "/file/inbox.json"}
	got, err := blocked.spill(finished(strings.Repeat("é", maxFinished+1)))
	if err == nil || !strings.Contains(got, "whole note not saved") || strings.Contains(got, "whole note,") || len([]rune(got)) < maxFinished {
		t.Errorf("a failed write = %q, %v; want the head, a not-saved marker and an error", got, err)
	}
}

// Every kind is urgent, waits the collect window, or is quiet.
func TestUrgent(t *testing.T) {
	for kind, want := range map[string]bool{Decision: true, Asks: true, Failed: true, Stuck: true, Answered: true, AskAnswered: true, Start: true,
		UserOn: true, User: true, Finished: false, Resumed: false, Waits: false, Message: false, WaitsOnYou: false,
		ToDo: false, ClearIt: false, CloseIt: false} {
		if urgent(kind) != want {
			t.Errorf("urgent(%q) = %v", kind, !want)
		}
	}
	if !(Note{Kind: Context}).quiet() || !(Note{Kind: Message, Quiet: true}).quiet() || (Note{Kind: Message}).quiet() {
		t.Error("quiet: high context and marked notes only")
	}
}

// A resting coordinator's notes are due once one is urgent or one waited collectWindow; quiet ones never are, nor pending.
func TestDue(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	due := func(at time.Time, hold bool) bool {
		t.Helper()
		ok, err := b.Due(at, hold)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	_, _ = b.Add(Note{Worker: "a", Kind: Context, Text: "85% used", Key: "1"}, now)
	_, _ = b.Add(Note{Worker: "x", Kind: Message, Text: "fyi", Key: "m1", Quiet: true}, now)
	if pending, err := b.Pending(); err != nil || pending || due(now.Add(time.Hour), true) || due(now, false) {
		t.Error("quiet notes are pending or due")
	}
	// The takes check it under their lock: a prompt may have taken the due notes since
	if bt, _, _ := b.TakeForSend(now, false); len(bt.Notes) != 0 {
		t.Error("sent quiet notes alone")
	}
	if bt, _ := b.TakeForPaste(now.Add(time.Hour), false); len(bt.Notes) != 0 {
		t.Error("pasted quiet notes alone")
	}
	_, _ = b.Add(note("b", "done"), now)
	if pending, err := b.Pending(); err != nil || !pending {
		t.Error("finished note isn't pending")
	}
	if due(now.Add(collectWindow-time.Second), true) || due(now.Add(collectWindow-time.Second), false) {
		t.Error("due inside the window")
	}
	if !due(now.Add(collectWindow), true) || !due(now.Add(collectWindow), false) {
		t.Error("not due past the window")
	}
	if bt, _ := b.TakeForPaste(now.Add(collectWindow-time.Second), true); len(bt.Notes) != 0 {
		t.Error("pasted inside the window")
	}
	var kept []Note
	if err := b.update(func(s *state) error {
		kept = s.Notes
		s.Notes = nil
		for range maxNotes {
			s.Notes = append(s.Notes, Note{Worker: "e", Kind: Finished, At: now.Unix()})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !due(now, true) {
		t.Error("a full inbox isn't due")
	}
	if err := b.update(func(s *state) error { s.Notes = kept; return nil }); err != nil {
		t.Fatal(err)
	}
	_, _ = b.Add(Note{Worker: "c", Kind: Failed, Text: "boom", Key: "f"}, now)
	if !due(now, true) {
		t.Error("urgent note not due at once")
	}
	if bt, _ := b.Take(); len(bt.Notes) != 4 {
		t.Errorf("took %d, want all 4", len(bt.Notes))
	}
	// Queued before notes carried a time
	if err := b.update(func(s *state) error { s.Notes = []Note{{Worker: "d", Kind: Finished, Key: "old"}}; return nil }); err != nil {
		t.Fatal(err)
	}
	if !due(now, true) {
		t.Error("a note without a time isn't due")
	}
}

// A coordinator's Stop takes nothing while only quiet notes wait, everything once another does.
func TestTakeAwake(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	_, _ = b.Add(Note{Worker: "a", Kind: Context, Text: "85% used", Key: "1"}, now)
	if bt, _ := b.TakeAwake(); len(bt.Notes) != 0 {
		t.Errorf("took %d quiet notes", len(bt.Notes))
	}
	_, _ = b.Add(note("b", "done"), now)
	if bt, _ := b.TakeAwake(); len(bt.Notes) != 2 {
		t.Errorf("took %d, want both", len(bt.Notes))
	}
}

func TestInterim(t *testing.T) {
	for text, want := range map[string]bool{
		"unknown, checking by 14:30: https://ci.x/run?id=3": true,
		"unknown, checking by 14:30: is it https://ci.x/r?": false,
		"unknown, checking by 14:30. Is CI red?":            false,
	} {
		if got := (Msg{ReplyTo: "m1", Text: text}).note().Quiet; got != want {
			t.Errorf("quiet(%q) = %v", text, got)
		}
	}
	for text, want := range map[string]bool{
		"unknown, checking by 14:30":                       true,
		"Unknown — checking by 9:05, will reply in thread": true,
		"**Unknown** yet, checking by 09:05":               true,
		"PR #9 merged; I was checking by 14:30":            false,
		"unknown":                                          false,
		"The release is unknown to me, I am checking":      false,
	} {
		if interim.MatchString(text) != want {
			t.Errorf("interim(%q) = %v", text, !want)
		}
	}
}

// Past maxNotes quiet notes go first, before any that wakes the coordinator.
func TestAddCapsQuietFirst(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	_, _ = b.Add(note("a", "done"), now)
	for i := range maxNotes {
		_, _ = b.Add(Note{Worker: "x", Kind: Message, Text: "fyi", Key: "m" + strconv.Itoa(i), Quiet: true}, now)
	}
	bt, _ := b.Take()
	if bt.Notes[0].Worker != "a" || bt.Dropped != 1 || bt.Notes[1].Key != "m1" {
		t.Errorf("kept %+v, dropped %d", bt.Notes[:2], bt.Dropped)
	}
}

// ParseCollect sets the windows from DEV_INBOX_COLLECT and DEV_MANAGER_COLLECT, refusing a bad value with its name.
func TestParseCollect(t *testing.T) {
	defer func(d, m time.Duration) { collectWindow, managerCollectWindow = d, m }(collectWindow, managerCollectWindow)
	t.Setenv("DEV_INBOX_COLLECT", "60")
	if err := ParseCollect(); err == nil || !strings.Contains(err.Error(), "DEV_INBOX_COLLECT=\"60\"") || collectWindow != 2*time.Minute {
		t.Errorf("bad value: %v, window %s", err, collectWindow)
	}
	t.Setenv("DEV_INBOX_COLLECT", "3s")
	if err := ParseCollect(); err != nil || collectWindow != 3*time.Second {
		t.Errorf("3s: %v, window %s", err, collectWindow)
	}
	t.Setenv("DEV_MANAGER_COLLECT", "10")
	if err := ParseCollect(); err == nil || !strings.Contains(err.Error(), "DEV_MANAGER_COLLECT=\"10\"") || managerCollectWindow != 10*time.Minute {
		t.Errorf("bad manager value: %v, window %s", err, managerCollectWindow)
	}
	t.Setenv("DEV_MANAGER_COLLECT", "45s")
	if err := ParseCollect(); err != nil || managerCollectWindow != 45*time.Second || collectWindow != 3*time.Second {
		t.Errorf("45s: %v, mgr %s, boss %s", err, managerCollectWindow, collectWindow)
	}
}

// A full inbox is due at once when any note in it wakes the coordinator, quiet ones along or not; all quiet, never.
func TestDueFull(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, tt := range []struct {
		quiet int
		want  bool
	}{{0, true}, {1, true}, {maxNotes - 1, true}, {maxNotes, false}} {
		b := testBox(t)
		for i := range maxNotes {
			if _, err := b.Add(Note{Worker: "x", Kind: Message, Text: "m", Key: strconv.Itoa(i), Quiet: i < tt.quiet}, now); err != nil {
				t.Fatal(err)
			}
		}
		if due, err := b.Due(now, true); err != nil || due != tt.want {
			t.Errorf("full with %d quiet: due %v, %v; want %v", tt.quiet, due, err, tt.want)
		}
	}
}

// The notes a full inbox drops are kept in a file their batch names, the next ones after them.
func TestDroppedKept(t *testing.T) {
	b := testBox(t)
	now := time.Unix(1000, 0)
	for i := range maxNotes + 2 {
		if _, err := b.Add(note("w"+strconv.Itoa(i), "done "+strconv.Itoa(i)), now); err != nil {
			t.Fatal(err)
		}
	}
	bt, err := b.Take()
	if err != nil {
		t.Fatal(err)
	}
	if want := "\n(2 older update(s) dropped, kept in " + b.droppedPath() + " (the newest last): run dev agent list --mine"; !strings.Contains(bt.String(), want) {
		t.Errorf("batch %q, want %q in it", bt, want)
	}
	data, err := os.ReadFile(b.droppedPath())
	if at := now.Format("2006-01-02 15:04 "); err != nil || string(data) != at+"w0 finished: done 0\n"+at+"w1 finished: done 1\n" {
		t.Errorf("dropped file %q, %v", data, err)
	}
	// A batch put back still names it, also over the socket, where its prompt must read as sent
	if err := b.Restore(bt); err != nil {
		t.Fatal(err)
	}
	sent, _, err := b.TakeForSend(now, false)
	if err != nil || sent.DroppedIn != b.droppedPath() {
		t.Fatalf("sent %+v, %v", sent, err)
	}
	if err := b.Arrived(sent.Message(), now); err != nil {
		t.Fatal(err)
	}
	if pending, err := b.Pending(); err != nil || pending {
		t.Errorf("still in flight after it arrived: %v, %v", pending, err)
	}
}

// Files of whole notes older than keepNotes go unless an open item of a list names them; none go when a list isn't read.
func TestPruneNotes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	b, err := Open("/tmp/tmux-1/default", "$1-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(b.notesDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	for name, age := range map[string]time.Duration{"old.txt": keepNotes + time.Hour, "named.txt": keepNotes + time.Hour, "young.txt": keepNotes - time.Hour} {
		path := filepath.Join(b.notesDir(), name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	left := func() string {
		t.Helper()
		entries, err := os.ReadDir(b.notesDir())
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, " ")
	}
	lists := filepath.Join(filepath.Dir(filepath.Dir(b.path)), "todo")
	unread := filepath.Join(lists, "unread.json")
	if err := os.MkdirAll(unread, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := b.pruneNotes(now); err == nil || left() != "named.txt old.txt young.txt" {
		t.Errorf("a list not read: %v, left %s", err, left())
	}
	if err := os.Remove(unread); err != nil {
		t.Fatal(err)
	}
	l, err := todo.Desktop("local_1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Add(todo.Item{Text: "Read it", Details: "in " + filepath.Join(b.notesDir(), "named.txt")}, now); err != nil {
		t.Fatal(err)
	}
	// One written while the prune waits for the notes' lock stays
	lock, err := b.lockNotes()
	if err != nil {
		t.Fatal(err)
	}
	pruned := make(chan error)
	go func() { pruned <- b.pruneNotes(now) }()
	time.Sleep(100 * time.Millisecond)
	old := filepath.Join(b.notesDir(), "old.txt")
	if err := errors.Join(os.Chtimes(old, now, now), lock.Close(), <-pruned); err != nil || left() != "named.txt old.txt young.txt" {
		t.Errorf("written meanwhile: %v, left %s", err, left())
	}
	if err := os.Chtimes(old, now.Add(-2*keepNotes), now.Add(-2*keepNotes)); err != nil {
		t.Fatal(err)
	}
	if err := b.pruneNotes(now); err != nil || left() != "named.txt young.txt" {
		t.Errorf("%v, left %s", err, left())
	}
}

// A file path in a note is quoted only when a shell needs it.
func TestSpillPathQuoted(t *testing.T) {
	for dir, quote := range map[string]string{"plain": "", "with space": "'"} {
		b := Box{path: filepath.Join(t.TempDir(), dir, "box.json")}
		got, err := b.spill(Note{Worker: "w", Kind: Finished, Text: strings.Repeat("x", maxFinished+1)})
		if err != nil || !strings.Contains(got, "characters: "+quote+b.notesDir()) || !strings.HasSuffix(got, ".txt"+quote+")") {
			t.Errorf("%s: %q, %v", dir, got[maxFinished:], err)
		}
	}
}

// A note dropped by an inbox full of answers stays a note sent, its receipt naming the file that has it; a message isn't
// dropped.
func TestPlaceDropped(t *testing.T) {
	b := Boss{Name: "boss-a", Box: testBox(t)}
	gone := errors.New("no session")
	c := tmux.NewFake(func([]string) (string, error) { return "", gone })
	for i := range maxNotes {
		if _, err := b.Box.Add(Answer(i, "q", "a"), time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if f, err := (Msg{ID: "m1", From: "boss-b", To: "boss-a", Text: "hello"}).Deliver(c, control.RealClock, b); !errors.Is(err, gone) || !f.Queued || f.Dropped != "" || f.Waits == "" {
		t.Errorf("message: %+v, %v", f, err)
	}
	f, err := b.Place(c, control.RealClock, note("w", "hello"))
	if !errors.Is(err, gone) || !f.Queued || f.Waits != "" || f.Dropped != b.Box.droppedPath() {
		t.Errorf("Place = %+v, %v", f, err)
	}
	if got := f.Receipt("sent to boss-a", "boss-a"); !strings.HasPrefix(got, "not in boss-a's inbox, which is full: kept in "+f.Dropped) {
		t.Errorf("receipt %q", got)
	}
	if data, err := os.ReadFile(f.Dropped); err != nil || !strings.Contains(string(data), "hello") {
		t.Errorf("dropped file %q, %v", data, err)
	}
	s, err := b.Box.locked()
	if err != nil || len(s.Notes) != maxNotes+1 {
		t.Errorf("%d notes, %v", len(s.Notes), err)
	}
}

// An order used stays used after 60 others.
func TestGoSpentKept(t *testing.T) {
	b := testBox(t)
	for i := range 61 {
		if err := b.ClaimGo(Go{UUID: "u" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.ClaimGo(Go{UUID: "u0"}); err == nil {
		t.Error("the first order used again")
	}
}

// Every note queued by a Watch round or an overrule carries its queue time.
func TestAddStampsTime(t *testing.T) {
	now := time.Unix(100000, 0)
	s := state{Last: map[string]string{}, Workers: map[string]*health{}}
	s.observe(now, map[string]bool{"w": true}, []sight{{paneRow: paneRow{Session: "w", Since: "1"}, trusted: agent.Working, screen: "x"}})
	s.Workers["w"].ScreenAt = 1
	s.observe(now, map[string]bool{"w": true}, []sight{{paneRow: paneRow{Session: "w", Since: "1"}, trusted: agent.Working, screen: "x"}})
	if len(s.Notes) != 1 || s.Notes[0].Kind != Stuck || s.Notes[0].At != now.Unix() {
		t.Errorf("stuck note: %+v", s.Notes)
	}
	b := Boss{Name: "boss-a", Box: testBox(t)}
	c := tmux.NewFake(func([]string) (string, error) { return "", errors.New("no session") })
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	if queued, _ := b.SendOverruled(c, clk, AnswerOverruled(1, "q", "b", "a", todo.DecidedManager), 1, "q"); !queued {
		t.Fatal("not queued")
	}
	if got, err := b.Box.locked(); err != nil || len(got.Notes) != 1 || got.Notes[0].At != now.Unix() {
		t.Errorf("overrule note: %+v, %v", got.Notes, err)
	}
}

// Both writers of the notes directory wait for its lock, which a prune holds from its last look at a file to its removal.
func TestNotesWritersLock(t *testing.T) {
	b := testBox(t)
	for name, write := range map[string]func() error{
		"whole note": func() error { _, err := b.spill(note("w", strings.Repeat("x", maxFinished+1))); return err },
		"dropped":    func() error { _, err := b.keepDropped([]Note{note("w", "1")}); return err },
	} {
		lock, err := b.lockNotes()
		if err != nil {
			t.Fatal(err)
		}
		wrote := make(chan error, 1)
		go func() { wrote <- write() }()
		select {
		case err := <-wrote:
			t.Errorf("%s: written under another's lock, %v", name, err)
			_ = lock.Close()
			continue
		case <-time.After(100 * time.Millisecond):
		}
		if err := errors.Join(lock.Close(), <-wrote); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Non-urgent notes collect for 2m even while the coordinator is working (hold == false),
// while urgent asks/answers/permissions/failures and approved orders are still due immediately.
func TestCollectWindowTwoMinutesAndHoldFalse(t *testing.T) {
	if collectWindow != 2*time.Minute {
		t.Fatalf("collectWindow = %s, want 2m0s", collectWindow)
	}
	now := time.Unix(1000, 0)
	b := testBox(t)
	_, _ = b.Add(note("w1", "PR #1 merged"), now)
	_, _ = b.Add(note("w2", "PR #2 merged"), now.Add(45*time.Second))

	for _, hold := range []bool{false, true} {
		for _, dt := range []time.Duration{0, time.Minute, 2*time.Minute - time.Second} {
			if due, err := b.Due(now.Add(dt), hold); err != nil || due {
				t.Errorf("Due(now+%s, hold=%v) = %v, %v; want false inside 2m window", dt, hold, due, err)
			}
		}
		if due, err := b.Due(now.Add(2*time.Minute), hold); err != nil || !due {
			t.Errorf("Due(now+2m, hold=%v) = %v, %v; want true at 2m", hold, due, err)
		}
	}
	inside := now.Add(2*time.Minute - time.Second)
	if bt, paste, err := b.TakeForSend(inside, false); err != nil || paste || len(bt.Notes) != 0 {
		t.Fatalf("TakeForSend inside 2m = %+v, paste=%v, err=%v; want empty", bt.Notes, paste, err)
	}
	if q, paste, err := b.TakeForCodex(inside, false); err != nil || paste || q.Text != "" {
		t.Fatalf("TakeForCodex inside 2m = %+v, paste=%v, err=%v; want empty", q, paste, err)
	}
	if bt, err := b.TakeForPaste(inside, false); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("TakeForPaste inside 2m = %+v, err=%v; want empty", bt.Notes, err)
	}
	bt, paste, err := b.TakeForSend(now.Add(2*time.Minute), false)
	if err != nil || paste || len(bt.Notes) != 2 {
		t.Fatalf("TakeForSend at 2m = %+v, paste=%v, err=%v; want 2 collected notes", bt.Notes, paste, err)
	}

	wsBox := testBox(t)
	_, _ = wsBox.Add(Note{Worker: Manager, Kind: Message, Text: "plain msg", Key: "m-ws", ApprovalID: "   "}, now)
	if due, err := wsBox.Due(now, false); err != nil || due {
		t.Errorf("whitespace ApprovalID Due(now, false) = %v, %v; want false", due, err)
	}

	urgentNotes := []Note{
		{Worker: "w", Kind: Asks, Text: "which branch?", Key: "a1"},
		{Worker: "w", Kind: Decision, Text: "allow bash?", Key: "d1"},
		{Worker: "w", Kind: Answered, Text: "you answered #1: Yes", Key: "ans1"},
		{Worker: "w", Kind: Failed, Text: "tests failed", Key: "f1"},
		{Worker: Manager, Kind: Message, Text: "approved order", Key: "m1", ApprovalID: "appr-1"},
	}
	for _, un := range urgentNotes {
		ub := testBox(t)
		_, _ = ub.Add(note("bg", "done"), now)
		_, _ = ub.Add(un, now)
		for _, hold := range []bool{false, true} {
			if due, err := ub.Due(now, hold); err != nil || !due {
				t.Errorf("urgent %s (ApprovalID=%q): Due(now, hold=%v) = %v, %v; want true immediately", un.Kind, un.ApprovalID, hold, due, err)
			}
		}
	}
}

func TestCollectWaitTextAndDefaultReceipt(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "goes out soon"},
		{time.Second, "goes out within a second"},
		{30 * time.Second, "goes out within 30 seconds"},
		{time.Minute, "goes out within a minute"},
		{90 * time.Second, "goes out within 1m30s"},
		{2 * time.Minute, "goes out within 2 minutes"},
		{10 * time.Minute, "goes out within 10 minutes"},
	}
	for _, tc := range cases {
		if got := collectWaitText(tc.d); got != tc.want {
			t.Errorf("collectWaitText(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}

	// End-to-end receipt on a resting boss with the default 2-minute collectWindow.
	r := newSureRig(t, agent.Claude)
	clk := control.Clock{Now: func() time.Time { return r.now }, Sleep: func(time.Duration) {}}
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			format := args[len(args)-1]
			switch {
			case strings.Contains(format, "@dev_resume_at"):
				return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
			case strings.Contains(format, "@agent_state"):
				return tmux.FormatRow("claude", "idle", "claude", "1", "", "1700000000", "", ""), nil
			}
		}
		return r.c.Run(args...)
	})
	f, err := r.boss.Place(c, clk, note("w1", "PR merged"))
	if err != nil {
		t.Fatalf("Place: %v", err)
	}
	if !f.Queued || f.Waits != "goes out within 2 minutes" {
		t.Fatalf("default collect receipt: Fate = %+v, want Queued=true Waits=%q", f, "goes out within 2 minutes")
	}
}

// A review line after a closing question hides the question, so the worker rules keep it off such a note.
func TestReviewLineKeepsQuestion(t *testing.T) {
	stop := func(last string) string {
		in, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "last_assistant_message": last})
		return string(in)
	}
	for last, want := range map[string]string{
		"Cap reached.\nreview: rounds=3 not_fixed=2\n\nMerge PR 7 or one more round?": Asks,
		"Cap reached. Merge PR 7 or one more round?\n\nreview: rounds=3 not_fixed=2":  Finished,
	} {
		if n, ok := FromHook("w", []byte(stop(last))); !ok || n.Kind != want {
			t.Errorf("FromHook(%q) = %q, %v; want %q", last, n.Kind, ok, want)
		}
	}
}

// The Manager's reminder says the page answers only while the prompt still has its buttons there. Once it hasn't, also
// after a reminder that said so, one more has the Manager ask the user, and none follows it.
func TestRemindManagerOnPage(t *testing.T) {
	orig := OnPageNow
	t.Cleanup(func() { OnPageNow = orig })
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := filepath.Join(t.TempDir(), "s")
	box, err := Open(sock, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	// The Manager is at work: its notes wait in its inbox
	c := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && args[len(args)-1] == tmux.Format[workerView]():
			return tmux.FormatRow(Manager, "", "", "", "", "", "1"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", Manager, "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "#{pane_dead}"):
			return "0\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_resume_at"):
			return tmux.FormatRow("", "0", "", "", "", "", "", "", "", "1"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_socket"):
			return tmux.FormatRow("", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_state"):
			return tmux.FormatRow("working", "1", agent.Claude, "", "", "", "1700000000", ""), nil
		case args[0] == "list-panes":
			return tmux.FormatRow(Manager, "1", "%9", "/tmp", "t", agent.Claude, "working", agent.Claude, "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		}
		return "", nil
	})
	clk := control.Clock{Now: func() time.Time { return time.Unix(1700000000, 0) }, Sleep: func(time.Duration) {}}
	boss, mgr := Boss{Name: "boss-dev", socket: sock}, Boss{Name: Manager, Box: box, socket: sock}
	panes := map[string]string{"w": "%1", "asked": "%2", "own": "%3", "new": "%4"}
	var read []string
	on, failing := true, error(nil)
	OnPageNow = func(_ *tmux.Client, pane string) (bool, error) {
		read = append(read, pane)
		return on, failing
	}
	// remind is the Manager's new notes after a round holding w's stuck note, and the round's error
	remind := func(holding ...Note) ([]Note, error) {
		t.Helper()
		err := remindManager(c, clk, boss, mgr, panes, holding)
		bt, terr := box.Take()
		if terr != nil {
			t.Fatal(terr)
		}
		return bt.Notes, err
	}
	stuck := Note{Worker: "w", Kind: Stuck, Key: "stuck\x001\x00handed", Text: "waiting 3m", Handed: true, OnPage: true}
	const page = "on the /manager page"

	notes, err := remind(stuck,
		Note{Worker: "asked", Kind: Stuck, Key: "k", Handed: true},
		Note{Worker: "own", Kind: Stuck, Key: "k", OnPage: true},
		Note{Worker: "new", Kind: Decision, Key: "k", Handed: true, OnPage: true})
	if err != nil || len(notes) != 2 || !slices.Equal(read, []string{"%1"}) {
		t.Fatalf("first round: %+v, %v, read %q", notes, err, read)
	}
	if n := notes[0]; n.Worker != "w" || !n.OnPage || n.Of != "boss-dev" || n.Handed || !strings.Contains(n.String(), page) {
		t.Errorf("with its buttons: %+v, %q", n, n.String())
	}
	if n := notes[1]; n.Worker != "asked" || n.OnPage || strings.Contains(n.String(), page) {
		t.Errorf("a prompt the Manager asked about: %+v", n)
	}
	if notes, err := remind(stuck); err != nil || len(notes) != 0 {
		t.Errorf("still with its buttons: %+v, %v", notes, err)
	}

	on, read = false, nil
	notes, err = remind(stuck)
	if err != nil || len(notes) != 1 || notes[0].OnPage || notes[0].Of != "boss-dev" || strings.Contains(notes[0].String(), page) {
		t.Fatalf("its buttons gone: %+v, %v", notes, err)
	}
	on = true
	if notes, err := remind(stuck); err != nil || len(notes) != 0 || !slices.Equal(read, []string{"%1"}) {
		t.Errorf("after the Manager was told to ask: %+v, %v, read %q", notes, err, read)
	}

	// A page that can't be read is no page
	failing = errors.New("boom")
	next := stuck
	next.Key = "stuck\x002\x00handed"
	notes, err = remind(next)
	if err == nil || !strings.Contains(err.Error(), "boom") || len(notes) != 1 || notes[0].OnPage {
		t.Errorf("an unread page: %+v, %v", notes, err)
	}

	// A pane closed since the round saw it has nobody to ask about
	failing = errors.New("can't find pane: %1")
	next.Key = "stuck\x004\x00handed"
	if notes, err := remind(next); err != nil || len(notes) != 0 {
		t.Errorf("a closed pane: %+v, %v", notes, err)
	}

	// The first note still waits in the Manager's inbox: with the buttons gone it is that note that changes, and no
	// second one follows it
	failing = nil
	first := Note{Worker: "w", Kind: Decision, Text: "allow Bash: ls", Of: "boss-dev", OnPage: true}
	next.Key = "stuck\x005\x00handed"
	for _, on = range []bool{true, false} {
		first.Key = Decision + "\x00" + strconv.FormatBool(on)
		if added, err := box.Add(first, clk.Now()); !added || err != nil {
			t.Fatal(added, err)
		}
		if err := remindManager(c, clk, boss, mgr, panes, []Note{next}); err != nil {
			t.Fatal(err)
		}
		// The wait's own key stays its last: a hook that comes again for it queues no second note
		if added, err := box.Add(first, clk.Now()); added || err != nil {
			t.Errorf("the first note again, buttons %v: added %v, %v", on, added, err)
		}
		notes, err = remind(next)
		if err != nil || len(notes) != 1 || notes[0].Kind != Decision || notes[0].OnPage != on || strings.Contains(notes[0].String(), page) != on {
			t.Errorf("the first note still queued, buttons %v: %+v, %v", on, notes, err)
		}
	}
	on = true
	if notes, err := remind(next); err != nil || len(notes) != 0 {
		t.Errorf("after the queued note said to ask: %+v, %v", notes, err)
	}
	// That holds for the one wait: the worker's next one is told of as any other
	on, next.Key = false, "stuck\x006\x00handed"
	if notes, err := remind(next); err != nil || len(notes) != 1 || notes[0].OnPage {
		t.Errorf("the next wait: %+v, %v", notes, err)
	}

	OnPageNow = nil
	next.Key = "stuck\x003\x00handed"
	if notes, err := remind(next); err != nil || len(notes) != 1 || !notes[0].OnPage {
		t.Errorf("nothing to read the page with: %+v, %v", notes, err)
	}
}
