package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// bossTmux is a tmux server with one dev boss session, "boss", whose coordinator is %1; todoHerd is the
// @dev_herd its to do list reads ("" makes the list unreadable).
func bossTmux(t *testing.T, todoHerd string) *tmux.Client {
	t.Helper()
	return namedTmux(t, "boss", todoHerd)
}

// namedTmux is bossTmux with the boss session called name.
func namedTmux(t *testing.T, name, todoHerd string) *tmux.Client {
	t.Helper()
	return handoffTmux(t, name, todoHerd, "")
}

// handoffTmux is namedTmux with handoff in the coordinator pane's OptHandoff.
func handoffTmux(t *testing.T, name, todoHerd, handoff string) *tmux.Client {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-panes":
			return tmux.FormatRow(name, "1", "%1", "/p/boss", "t", "claude", "idle", "claude", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case "display-message":
			switch args[len(args)-1] {
			case "#{@dev_boss_pane}":
				return map[string]string{"%1": "coordinator\n", "%2": "previews\n"}[args[3]], nil
			case "#{" + OptHandoff + "}":
				return handoff + "\n", nil
			case "#{" + agent.OptEndedSession + "}":
				return "s0\n", nil
			case "#{session_name}":
				return name + "\n", nil
			case "#{socket_path}":
				return "/tmp/tmux-1/default\n", nil
			}
			if strings.Contains(args[len(args)-1], "@dev_boss_inbox") {
				return tmux.FormatRow("$1", "1700000000", name, "1", "", "/tmp/tmux-1/default"), nil
			}
			return tmux.FormatRow("/tmp/tmux-1/default", name, todoHerd, "$1", "1700000000"), nil
		}
		return "", nil
	})
}

// who is the line the reminders end with, asking who does each item.
const who = "\nWho does an item, when not the user: dev todo add --replaces <n> --on <worker name> (a session), --on boss (your own or parked), --waiting-for <person>, --on me (back to the user, with --details when it has none)."

// addedStamp is the real time the start list gives each item.
var addedStamp = regexp.MustCompile(` \(added \d{4}-\d\d-\d\d \d\d:\d\d\)`)

// nodet is the line the reminders add when an item has no details.
const nodet = "\nAn item marked (no details) gets them: dev todo add --replaces <n> --details '<what it is and why, where it stands, what done looks like>' (an ask: dev todo ask --replaces <n> --details '…')."

// The boss's open to do list comes with the worker notes it hands over: blocking a Stop, as a prompt's context,
// and alone with a prompt that is a batch Deliver pasted; never without notes, nor with an empty list.
func TestBossHookTodo(t *testing.T) {
	note := Note{Worker: "w", Kind: Finished, Text: "w finished: PR #9 merged", Key: "k"}
	pasted := Batch{Notes: []Note{note}}.String()
	for _, tt := range []struct {
		name, input string
		notes       bool
		list        []string
		want        string // the reason or context; "" for no output
		busy        bool
	}{
		{"stop with notes", `{"hook_event_name":"Stop"}`, true, []string{"Merge PR #9", "Answer Vince"}, pasted + "\n\n[dev todo] Your open to do list:\n1. Merge PR #9 (no details)\n2. Answer Vince (no details)\n" +
			`Tick what these notes closed (dev todo done <n>); an item they changed: dev todo add --replaces <n> "<new text>".` + who + nodet, true},
		{"prompt with notes", `{"hook_event_name":"UserPromptSubmit","prompt":"hi"}`, true, []string{"Merge PR #9"}, pasted + "\n\n[dev todo] Your open to do list:\n1. Merge PR #9 (no details)\n" +
			`Tick what these notes closed (dev todo done <n>); an item they changed: dev todo add --replaces <n> "<new text>".` + who + nodet, false},
		{"notes, empty list", `{"hook_event_name":"Stop"}`, true, nil, pasted, true},
		{"pasted batch", `{"hook_event_name":"UserPromptSubmit","prompt":` + quote(pasted) + `}`, false, []string{"Merge PR #9"}, "[dev todo] Your open to do list:\n1. Merge PR #9 (no details)\n" +
			`Tick what these notes closed (dev todo done <n>); an item they changed: dev todo add --replaces <n> "<new text>".` + who + nodet, false},
		{"pasted batch, empty list", `{"hook_event_name":"UserPromptSubmit","prompt":` + quote(pasted) + `}`, false, nil, "", false},
		{"plain prompt", `{"hook_event_name":"UserPromptSubmit","prompt":"hi"}`, false, []string{"Merge PR #9"}, "", false},
		{"stop without notes", `{"hook_event_name":"Stop"}`, false, []string{"Merge PR #9"}, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := bossTmux(t, "1")
			b, ok, err := Self(c, "%1")
			if !ok || err != nil {
				t.Fatalf("Self = %v, %v", ok, err)
			}
			if tt.notes {
				if _, err := b.Box.Add(note, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if tt.list != nil {
				s, err := todo.ForPane(c, "%1")
				if err == nil {
					err = s.Set(tt.list, time.Now())
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			out, busy, err := BossHook(c, "%1", []byte(tt.input), noHint)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Reason string `json:"reason"`
				Out    struct {
					Event   string `json:"hookEventName"`
					Context string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if out != "" {
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatalf("out %q: %v", out, err)
				}
			}
			if text := got.Reason + got.Out.Context; text != tt.want || busy != tt.busy {
				t.Errorf("BossHook = %q, busy %v; want %q, busy %v", text, busy, tt.want, tt.busy)
			}
		})
	}
}

// The manager coordinator's AskUserQuestion pick is kept as the user's latest prompt; a dismissed one, another
// pane's, another boss's or another tool's isn't.
func TestBossHookPick(t *testing.T) {
	const pick = `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"boss-a #1: Merge #148?"}],"answers":{"boss-a #1: Merge #148?":"Merge"}}}`
	for _, tt := range []struct {
		name, session, pane, input, want string
	}{
		{"pick", Manager, "%1", pick, "boss-a #1: Merge #148? picked Merge"},
		{"another boss", "boss", "%1", pick, ""},
		{"previews pane", Manager, "%2", pick, ""},
		{"dismissed", Manager, "%1", `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Q?"}]}}`, ""},
		{"other tool", Manager, "%1", `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := namedTmux(t, tt.session, "")
			if out, busy, err := BossHook(c, tt.pane, []byte(tt.input), noHint); out != "" || busy || err != nil {
				t.Fatalf("BossHook = %q, %v, %v", out, busy, err)
			}
			b, _, err := Self(c, "%1")
			if err != nil {
				t.Fatal(err)
			}
			p, err := b.Box.UserPrompt()
			switch {
			case err != nil:
				t.Fatal(err)
			case tt.want == "" && p != nil:
				t.Errorf("kept %+v, want none", p)
			case tt.want != "" && (p == nil || p.Text != tt.want || !p.Pick):
				t.Errorf("kept %+v, want pick %q", p, tt.want)
			}
		})
	}
}

// Notes already taken from the inbox still reach the boss when its list can't be read.
func TestBossHookListError(t *testing.T) {
	c := bossTmux(t, "")
	b, _, err := Self(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Box.Add(Note{Worker: "w", Kind: Finished, Text: "w finished", Key: "k"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out, busy, err := BossHook(c, "%1", []byte(`{"hook_event_name":"Stop"}`), noHint)
	if !errors.Is(err, todo.ErrNotBoss) || !busy || !strings.Contains(out, `"reason":"[dev boss inbox] 1 worker update(s):\n- w finished: w finished"}`) {
		t.Errorf("BossHook = %q, busy %v, %v; want the notes, busy, and the list's error", out, busy, err)
	}
}

// deadPID is a pid no process has: a dev agent clear killed before it unset OptHandoff.
const deadPID = "99999999"

// soon is a time a running dev agent clear holds until.
var soon = time.Now().Add(time.Hour)

// A boss /clear'ed by a running dev agent clear (OptHandoff set for the conversation that ended, s0) gets its
// handoff's path after its list, as does one compacted while it runs; a start or resume doesn't, nor a clear without
// one, a leftover of a killed run or one set for another conversation.
func TestBossHookHandoff(t *testing.T) {
	const path = "/s/dev/handoff/boss/2026-11-24 120000.md"
	line := "Your handoff from before this /clear: " + path + ". Read it before acting; dev agent clear asks you for a proof of it next."
	running := ClearValue("s0", path, soon)
	for _, tt := range []struct {
		source, handoff string
		want            bool
	}{
		{"clear", running, true},
		{"clear", "", false},
		{"clear", deadPID + " " + strconv.FormatInt(soon.Unix(), 10) + " s0 " + path, false},
		{"clear", ClearValue("s0", path, time.Now().Add(-time.Minute)), false},
		{"clear", ClearValue("s7", path, soon), false},
		{"startup", running, false},
		{"resume", running, false},
		{"compact", running, true},
		{"compact", "", false},
	} {
		c := handoffTmux(t, "boss", "1", tt.handoff)
		s, err := todo.ForPane(c, "%1")
		if err == nil {
			err = s.Set([]string{"a"}, time.Now())
		}
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"`+tt.source+`"}`), noHint)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Out struct {
				Context string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if out != "" {
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("out %q: %v", out, err)
			}
		}
		if has := strings.HasSuffix(got.Out.Context, "\n"+line); has != tt.want {
			t.Errorf("%s with handoff %q: context = %q, want the handoff line %v", tt.source, tt.handoff, got.Out.Context, tt.want)
		}
	}
	// A malformed hold is reported, and the list still goes out with a line saying a handoff may wait
	c := handoffTmux(t, "boss", "1", path)
	if s, err := todo.ForPane(c, "%1"); err != nil || s.Set([]string{"a"}, time.Now()) != nil {
		t.Fatal(err)
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"clear"}`), noHint)
	if err == nil {
		t.Error("a malformed handoff option passed")
	}
	if !strings.Contains(out, "couldn't tell whether a dev agent clear left you a handoff") || !strings.Contains(out, "1. a") {
		t.Errorf("malformed hold: out %q, want the list and the handoff warning", out)
	}
}

// While a dev agent clear runs, a boss's Stop or prompt hands over no note: they stay in its inbox; a leftover of a
// killed run holds nothing.
func TestBossHookClearHold(t *testing.T) {
	note := Note{Worker: "w", Kind: Finished, Text: "w finished", Key: "k"}
	for _, tt := range []struct {
		handoff string
		held    bool
	}{
		{ClearValue("s0", "/h.md", soon), true},
		{deadPID + " " + strconv.FormatInt(soon.Unix(), 10) + " s0 /h.md", false},
		{ClearValue("s0", "/h.md", time.Now().Add(-time.Minute)), false},
	} {
		c := handoffTmux(t, "boss", "1", tt.handoff)
		b, ok, err := Self(c, "%1")
		if !ok || err != nil {
			t.Fatalf("Self = %v, %v", ok, err)
		}
		if _, err := b.Box.Add(note, time.Now()); err != nil {
			t.Fatal(err)
		}
		out, busy, err := BossHook(c, "%1", []byte(`{"hook_event_name":"Stop"}`), noHint)
		if err != nil {
			t.Fatal(err)
		}
		pending, err := b.Box.Pending()
		if err != nil {
			t.Fatal(err)
		}
		if gave := out != "" || busy; gave == tt.held || pending != tt.held {
			t.Errorf("handoff %q: out %q, busy %v, pending %v; want held %v", tt.handoff, out, busy, pending, tt.held)
		}
	}
}

// A coordinator starting, resumed or /clear'ed gets its open list, kept from an earlier session on a start;
// a compaction too; nothing with no open item, or for another pane in the boss session.
func TestBossHookStart(t *testing.T) {
	check := "\nCheck each still holds: tick what's done (dev todo done <n>), update what changed (dev todo add --replaces <n> \"<new text>\")." + who + nodet
	for _, tt := range []struct {
		name, source, pane string
		list               []string
		want               string
	}{
		{"startup", "startup", "%1", []string{"Mon: reply to Vince"}, "[dev todo] Your open to do list (kept from your last boss session, updated just now):\n1. Mon: reply to Vince (no details)" + check},
		{"clear", "clear", "%1", []string{"a", "b"}, "[dev todo] Your open to do list (updated just now):\n1. a (no details)\n2. b (no details)" + check},
		{"resume", "resume", "%1", []string{"a"}, "[dev todo] Your open to do list (updated just now):\n1. a (no details)" + check},
		{"compact", "compact", "%1", []string{"a"}, "[dev todo] Your open to do list (updated just now):\n1. a (no details)" + check},
		{"empty list", "startup", "%1", nil, ""},
		{"previews pane", "startup", "%2", []string{"a"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := bossTmux(t, "1")
			if tt.list != nil {
				s, err := todo.ForPane(c, "%1")
				if err == nil {
					err = s.Set(tt.list, time.Now())
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			out, busy, err := BossHook(c, tt.pane, []byte(`{"hook_event_name":"SessionStart","source":"`+tt.source+`"}`), noHint)
			if err != nil || busy {
				t.Fatalf("BossHook: busy %v, %v", busy, err)
			}
			var got struct {
				Out struct {
					Event   string `json:"hookEventName"`
					Context string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if out != "" {
				if err := json.Unmarshal([]byte(out), &got); err != nil || got.Out.Event != "SessionStart" {
					t.Fatalf("out %q: %v", out, err)
				}
			}
			if ctx := addedStamp.ReplaceAllString(got.Out.Context, ""); ctx != tt.want {
				t.Errorf("context = %q, want %q", ctx, tt.want)
			}
		})
	}
}

// The age is how long ago the list last changed.
func TestStartContextAge(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := todo.Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	then := time.Unix(1700000000, 0)
	if err := s.Set([]string{"a"}, then); err != nil {
		t.Fatal(err)
	}
	out, err := StartContext(s, func() ([]todo.Session, error) { return nil, nil }, noHint, "", "startup", "c1", then.Add(49*time.Hour))
	if err != nil || !strings.Contains(out, "updated 49h ago):") {
		t.Errorf("StartContext = %q, %v; want updated 49h ago", out, err)
	}
}

func quote(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

// A restored boss is marked one only after its coordinator starts: its SessionStart then gets nothing, quietly.
func TestBossHookStartBeforeMarked(t *testing.T) {
	c := bossTmux(t, "")
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"resume"}`), noHint)
	if out != "" || err != nil {
		t.Errorf("BossHook = %q, %v; want nothing", out, err)
	}
}

// A boss under a manager sends the manager the ask its turn ended on, an instruction to reply included, not its
// finished turns.
func TestWorkerHookBossAsksUp(t *testing.T) {
	for _, tt := range []struct {
		name, last, want string
	}{
		{"asks", replyTurn, "boss-x asks: Reply **Done** once it's connected, or **Skip** to leave the lw check for later."},
		{"finished", "Merged.", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] != "display-message" {
					return "", nil
				}
				if strings.Contains(args[len(args)-1], "@dev_started_by") {
					// The worker pane %5: boss-x, a boss (@dev_herd) the manager started
					return tmux.FormatRow("manager", "boss-x", "", "", "", "", "1"), nil
				}
				return tmux.FormatRow("$1", "1700000000", "manager", "1", "", "/tmp/tmux-1/default"), nil
			})
			in, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "last_assistant_message": tt.last})
			clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
			// The manager's coordinator isn't on the fake server: the note stays queued in its inbox
			_ = WorkerHook(c, clk, "%5", in)
			b, _, ok, err := BossOf(c, "%5")
			if !ok || err != nil {
				t.Fatalf("BossOf = %v, %v", ok, err)
			}
			bt, err := b.Box.Take()
			if err != nil {
				t.Fatal(err)
			}
			if got := bt.String(); tt.want == "" && got != "" || tt.want != "" && !strings.HasSuffix(got, "\n- "+tt.want) {
				t.Errorf("manager's inbox = %q, want %q", got, tt.want)
			}
		})
	}
}

// A worker's finished note reaches its boss whole up to maxFinished; past it the line holds its first maxFinished characters and the path of a file with all of it.
func TestWorkerHookFinishedWhole(t *testing.T) {
	for _, tt := range []struct {
		name, last string
		inLine     bool
	}{
		{"whole", strings.Repeat("Merged PR 9, tests green. ", 40), true},
		{"in a file", strings.Repeat("Merged PR 9, tests green. ", 100), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] != "display-message" {
					return "", nil
				}
				if strings.Contains(args[len(args)-1], "@dev_started_by") {
					return tmux.FormatRow("boss", "w", "", "", "", "", ""), nil
				}
				return tmux.FormatRow("$1", "1700000000", "boss", "1", "", "/tmp/tmux-1/default"), nil
			})
			in, _ := json.Marshal(map[string]string{"hook_event_name": "Stop", "last_assistant_message": tt.last})
			clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
			_ = WorkerHook(c, clk, "%5", in)
			b, _, ok, err := BossOf(c, "%5")
			if !ok || err != nil {
				t.Fatalf("BossOf = %v, %v", ok, err)
			}
			bt, err := b.Box.Take()
			if err != nil || len(bt.Notes) != 1 {
				t.Fatalf("Take = %v, %v; want one note", bt, err)
			}
			got := bt.Notes[0].Text
			if tt.inLine {
				if got != strings.TrimSpace(tt.last) {
					t.Errorf("note = %q, want the whole message", got)
				}
				return
			}
			if len(bt.Notes[0].Key) > len(got)+len(Finished)+1 {
				t.Errorf("key holds %d bytes, want it to follow the short line", len(bt.Notes[0].Key))
			}
			head, path, ok := strings.Cut(got, "characters: ")
			if !ok {
				t.Fatalf("note = %q, want a file path", got)
			}
			if want := string([]rune(strings.Join(strings.Fields(tt.last), " "))[:maxFinished]) + "… (whole note, "; !strings.HasPrefix(head, want) {
				t.Errorf("line starts %q, want the first %d characters then the file", head, maxFinished)
			}
			if body, err := os.ReadFile(strings.TrimSuffix(path, ")")); err != nil || string(body) != tt.last+"\n" {
				t.Errorf("file = %q, %v; want the whole message", body, err)
			}
		})
	}
}

// A Stop puts the review line its finished message ends with on the worker's own pane, read before the note's
// whitespace is collapsed, and unsets an earlier turn's otherwise.
func TestWorkerHookReviewLine(t *testing.T) {
	set, unset := "set-option -p -t %5 "+OptReview+" ", "set-option -pu -t %5 "+OptReview
	for _, tt := range []struct {
		name, event, last, want string
	}{
		{"short note", "Stop", "PR 7 open.\n\nreview: rounds=2 not_fixed=1", set + "review: rounds=2 not_fixed=1"},
		{"note long enough for a file", "Stop", strings.Repeat("Merged PR 9, tests green.\n", 100) + "review: rounds=3 not_fixed=0\n", set + "review: rounds=3 not_fixed=0"},
		{"indented example in a short note", "Stop", "Done.\n\n    review: rounds=2 not_fixed=1", unset},
		{"fenced example, prose after", "Stop", "Example:\n~~~text\nreview: rounds=2 not_fixed=1\n~~~\nNo reviews ran.", unset},
		{"no line", "Stop", "PR 8 open after 2 review rounds.", unset},
		{"question after the line", "Stop", "Cap reached.\nreview: rounds=3 not_fixed=2\n\nMerge PR 7 or one more round?", unset},
		{"prompt", "UserPromptSubmit", "", unset},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var got []string
			c := tmux.NewFake(func(args []string) (string, error) {
				if call := strings.Join(args, " "); strings.Contains(call, OptReview) {
					got = append(got, call)
				}
				if args[0] != "display-message" {
					return "", nil
				}
				if strings.Contains(args[len(args)-1], "@dev_started_by") {
					return tmux.FormatRow("boss", "w", "", "", "", "", ""), nil
				}
				return tmux.FormatRow("$1", "1700000000", "boss", "1", "", "/tmp/tmux-1/default"), nil
			})
			clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
			in, _ := json.Marshal(map[string]string{"hook_event_name": tt.event, "last_assistant_message": tt.last})
			_ = WorkerHook(c, clk, "%5", in)
			if strings.Join(got, "; ") != tt.want {
				t.Errorf("tmux calls on %s = %q, want %q", OptReview, got, tt.want)
			}
		})
	}
}

// A start, /clear or compaction tells an --until tick once; workers that can't be read leave it.
func TestStartContextTicked(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := todo.Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	then := time.Unix(1700000000, 0)
	if _, err := s.Add(todo.Item{Text: "Sync", On: todo.Boss, Until: then.Add(time.Hour).Unix()}, then); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Rework", On: "fix", Session: &todo.Session{ID: "fix", Name: "fix"}}, then); err != nil {
		t.Fatal(err)
	}
	later := then.Add(2 * time.Hour)
	none := func() ([]todo.Session, error) { return nil, nil }
	if _, err := StartContext(s, func() ([]todo.Session, error) { return nil, errors.New("no workers") }, noHint, "", "clear", "c1", later); err == nil {
		t.Errorf("workers failing: no error")
	}
	tick := `#1 \"Sync\" ticked by itself: its --until time came`
	if out, err := StartContext(s, none, noHint, "", "compact", "c1", later); err != nil || !strings.Contains(out, tick) {
		t.Errorf("compact = %q, %v; want the tick", out, err)
	}
	if out, _ := StartContext(s, none, noHint, "", "clear", "c1", later); strings.Contains(out, "ticked by itself") {
		t.Errorf("again = %q, want the tick told once", out)
	}
}

// Notes follow the open list on every start, a compaction too, alone when nothing is open; a tick goes out once, the notes each time.
func TestStartContextNotes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := todo.Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	then := time.Unix(1700000000, 0)
	none := func() ([]todo.Session, error) { return nil, nil }
	if out, _ := StartContext(s, none, noHint, "", "startup", "c1", then); out != "" {
		t.Errorf("no list, no notes = %q, want nothing", out)
	}
	if _, err := s.AddNote(todo.Note{Kind: todo.NoteDecided, Text: "CSV only", Why: "parser"}, then); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"startup", "clear", "resume"} {
		out, err := StartContext(s, none, noHint, "", source, "c1", then.Add(8*24*time.Hour))
		if err != nil || !strings.Contains(out, "Your notes (1 of 12, oldest 8d)") || !strings.Contains(out, "CSV only (why: parser) (8d, still true?)") || strings.Contains(out, "open to do list") {
			t.Errorf("%s, notes only = %q, %v", source, out, err)
		}
	}
	if _, err := s.Add(todo.Item{Text: "Ship"}, then); err != nil {
		t.Fatal(err)
	}
	out, err := StartContext(s, none, noHint, "", "clear", "c1", then.Add(time.Hour))
	list, notes := strings.Index(out, "Your open to do list"), strings.Index(out, "Your notes")
	if err != nil || list < 0 || notes < list || strings.Contains(out, "still true?") {
		t.Errorf("list and notes = %q, %v; want the list, then the notes, no 7d mark", out, err)
	}
	if out, _ := StartContext(s, none, noHint, "", "compact", "c1", then.Add(time.Hour)); !strings.Contains(out, "Your open to do list") || !strings.Contains(out, "Your notes") {
		t.Errorf("compact = %q, want the list and notes", out)
	}
	if _, err := s.Add(todo.Item{Text: "Sync", On: todo.Boss, Until: then.Add(time.Hour).Unix()}, then); err != nil {
		t.Fatal(err)
	}
	later := then.Add(2 * time.Hour)
	out, err = StartContext(s, none, noHint, "", "clear", "c1", later)
	tick, notes := strings.Index(out, "ticked by itself"), strings.Index(out, "Your notes")
	if err != nil || tick < 0 || notes < tick {
		t.Errorf("tick and notes = %q, %v; want the tick, then the notes", out, err)
	}
	if out, _ := StartContext(s, none, noHint, "", "clear", "c1", later); strings.Contains(out, "ticked by itself") || !strings.Contains(out, "Your notes") {
		t.Errorf("again = %q, want the notes without the tick", out)
	}
}

func noHint(todo.Store) string { return "" }

// The take-over hint's line goes out after the list and notes, alone when they are empty; after a compaction too.
func TestStartContextHint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := todo.Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	none := func() ([]todo.Session, error) { return nil, nil }
	hint := func(todo.Store) string { return "[dev todo] An earlier boss's list for dev waits" }
	out, err := StartContext(s, none, hint, "", "startup", "c1", now)
	if err != nil || !strings.Contains(out, `"additionalContext":"[dev todo] An earlier boss's list for dev waits"`) {
		t.Errorf("empty list: %q, %v, want the hint alone", out, err)
	}
	if out, _ := StartContext(s, none, hint, "", "compact", "c1", now); !strings.Contains(out, "An earlier boss's list for dev waits") {
		t.Errorf("compact: %q, want the hint", out)
	}
}

// A start's list is what the next reminder compares against, a compaction's too.
func TestStartContextShown(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := todo.Desktop("local_boss")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	if _, err := s.Add(todo.Item{Text: "Ship", Details: "d"}, now); err != nil {
		t.Fatal(err)
	}
	none := func() ([]todo.Session, error) { return nil, nil }
	remind := func() string {
		t.Helper()
		l, err := s.Read(now)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Remind(l, nil, "c1", now)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, err := StartContext(s, none, noHint, "", "clear", "c1", now); err != nil {
		t.Fatal(err)
	}
	if got := remind(); !strings.Contains(got, "1 open, none new or changed") {
		t.Errorf("after a start = %q, want the count line", got)
	}
	if _, err := StartContext(s, none, noHint, "", "compact", "c1", now); err != nil {
		t.Fatal(err)
	}
	if got := remind(); !strings.Contains(got, "1 open, none new or changed") {
		t.Errorf("after a compaction = %q, want the count line", got)
	}
}

// After a dev agent clear's /clear, a start hook that can't read the list still gives the handoff's line, with why
// the list is missing, and reports the error: the fresh boss isn't left without it.
func TestBossHookHandoffListError(t *testing.T) {
	const path = "/s/dev/handoff/boss/2026-11-24-120000.md"
	c := handoffTmux(t, "boss", "1", ClearValue("s0", path, soon))
	s, err := todo.ForPane(c, "%1")
	if err == nil {
		err = s.Set([]string{"a"}, time.Now())
	}
	if err != nil {
		t.Fatal(err)
	}
	lists, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*"))
	if err != nil || len(lists) == 0 {
		t.Fatalf("no list file: %v", err)
	}
	for _, l := range lists {
		if err := os.WriteFile(l, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"clear"}`), noHint)
	if err == nil {
		t.Error("the list's error isn't reported")
	}
	var got struct {
		Out struct {
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if jerr := json.Unmarshal([]byte(out), &got); jerr != nil {
		t.Fatalf("out %q: %v", out, jerr)
	}
	for _, want := range []string{"Your handoff from before this /clear: " + path, "dev couldn't give your list and notes", "run dev todo and dev todo note"} {
		if !strings.Contains(got.Out.Context, want) {
			t.Errorf("context = %q, want %q in it", got.Out.Context, want)
		}
	}
}

// A coordinator's fresh start (startup, not clear or resume) records the version of the dev that started it; with
// every coordinator restarted on it, a restart:<version> item ticks by dev at that start, its boss told in its list.
func TestBossHookStartVersion(t *testing.T) {
	for _, tt := range []struct{ name, source, started, want string }{
		{"startup", "startup", "v0.93.0", "v0.93.0"},
		{"started by an older dev than the hook's", "startup", "v0.92.0", "v0.92.0"},
		{"started by a dev that passes no version", "startup", "", "unknown"},
		{"clear", "clear", "v0.93.0", ""},
		{"resume", "resume", "v0.93.0", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(agent.VersionEnv, tt.started)
			source := tt.source
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			version := ""
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "set-option":
					if args[len(args)-2] == todo.OptVersion {
						version = args[len(args)-1]
					}
				case "list-panes":
					if strings.Contains(args[len(args)-1], todo.OptVersion) {
						return tmux.FormatRow("boss", "coordinator", version, "0"), nil
					}
				case "display-message":
					switch args[len(args)-1] {
					case "#{@dev_boss_pane}":
						return "coordinator\n", nil
					case "#{" + OptHandoff + "}", "#{" + agent.OptEndedSession + "}":
						return "\n", nil
					}
					if strings.Contains(args[len(args)-1], "@dev_boss_inbox") {
						return tmux.FormatRow("$1", "1700000000", "boss", "1", "", "/tmp/tmux-1/default"), nil
					}
					return tmux.FormatRow("/tmp/tmux-1/default", "boss", "1", "$1", "1700000000"), nil
				}
				return "", nil
			})
			s, err := todo.ForPane(c, "%1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Add(todo.Item{Text: "Restart for v0.93.0", Ends: "restart:v0.93.0", Details: "close and start each boss"}, time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"SessionStart","source":"`+source+`"}`), noHint)
			if err != nil {
				t.Fatal(err)
			}
			at, v, _ := strings.Cut(version, " ")
			ticked := strings.Contains(out, `#1 \"Restart for v0.93.0\" closed by dev: restarted on v0.93.0 (--ends restart:v0.93.0)`)
			if source != "startup" {
				if version != "" || ticked {
					t.Errorf("❌ %s recorded %q, ticked %v: no fresh start", source, version, ticked)
				}
				return
			}
			if sec, err := strconv.ParseInt(at, 10, 64); err != nil || time.Since(time.Unix(sec, 0)) > time.Minute || v != tt.want {
				t.Errorf("❌ recorded %q, want <now> %s", version, tt.want)
			}
			if want := tt.want == "v0.93.0"; ticked != want || strings.Contains(out, `\n1. Restart`) == want {
				t.Errorf("❌ start list %q: restart item ticked %v, want %v", out, ticked, want)
			}
		})
	}
}

// dev's rules failing (the coordinators unreadable) still give the start list, with the error.
func TestBossHookStartExpireError(t *testing.T) {
	c := handoffTmux(t, "boss", "1", "")
	failing := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-panes" && strings.Contains(args[len(args)-1], todo.OptVersion) {
			return "", errors.New("list-panes failed")
		}
		return c.Run(args...)
	})
	s, err := todo.ForPane(failing, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Restart for v0.93.0", Ends: "restart:v0.93.0", Details: "close and start each boss"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out, _, err := BossHook(failing, "%1", []byte(`{"hook_event_name":"SessionStart","source":"resume"}`), noHint)
	if err == nil || !strings.Contains(err.Error(), "list-panes failed") || !strings.Contains(out, "1. Restart for v0.93.0") {
		t.Errorf("❌ out %q, err %v: want the list and the error", out, err)
	}
}

// A StopFailure whose error isn't a string still decodes: the event's notes go out, only the rate limit check misses.
func TestBossEventErrorNotString(t *testing.T) {
	var e bossEvent
	if err := json.Unmarshal([]byte(`{"hook_event_name":"StopFailure","error":{"type":"rate_limit"}}`), &e); err != nil || e.Name != "StopFailure" {
		t.Fatalf("decode = %+v, %v", e, err)
	}
}

// A quiet note doesn't block the coordinator's Stop; its next prompt gets it as context.
func TestBossHookQuiet(t *testing.T) {
	c := bossTmux(t, "1")
	b, ok, err := Self(c, "%1")
	if !ok || err != nil {
		t.Fatalf("Self = %v, %v", ok, err)
	}
	if _, err := b.Box.Add(Note{Worker: "boss-x", Kind: Message, Text: "m1 from boss-x (fyi, takes no reply): v2 is out", Key: "m1", Quiet: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if out, busy, err := BossHook(c, "%1", []byte(`{"hook_event_name":"Stop"}`), noHint); out != "" || busy || err != nil {
		t.Fatalf("Stop = %q, busy %v, %v", out, busy, err)
	}
	out, _, err := BossHook(c, "%1", []byte(`{"hook_event_name":"UserPromptSubmit","prompt":"hi"}`), noHint)
	if err != nil || !strings.Contains(out, "v2 is out") {
		t.Errorf("prompt = %q, %v", out, err)
	}
}

// A rate limit in a session no one started is logged with its project; another failure there isn't.
func TestWorkerHookUnstartedRateLimit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-panes":
			var row []string
			for _, f := range strings.Split(strings.TrimSuffix(args[len(args)-1], tmux.Sep), tmux.Sep) {
				row = append(row, map[string]string{"#{session_name}": "plain", "#{pane_id}": "%5", "#{@project}": "app",
					"#{pane_current_command}": "claude", "#{window_index}": "1"}[f])
			}
			return tmux.FormatRow(row...), nil
		case "display-message":
			return tmux.FormatRow("", "plain", "", "", "", "", ""), nil
		}
		return "", nil
	})
	for _, e := range []string{"server_error", "rate_limit"} {
		if err := WorkerHook(c, control.RealClock, "%5", []byte(`{"hook_event_name":"StopFailure","error":"`+e+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"event":"rate_limit","session":"plain","project":"app","agent":"claude"`) {
		t.Errorf("selector log = %q", got)
	}
}

func TestBossHookClearsEarlierOnlyOnPick(t *testing.T) {
	for _, answer := range []string{"", LeaveOpen, "Yes"} {
		t.Run(answer, func(t *testing.T) {
			base := namedTmux(t, Manager, "1")
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" {
					switch args[3] {
					case tmux.SessionTarget("boss-app"):
						return "%3\t1\n", nil
					case "%3":
						return tmux.FormatRow("/tmp/tmux-1/default", "boss-app", "1", "$3", "1700000000"), nil
					}
				}
				return base.Run(args...)
			})
			s, err := todo.ForPane(c, "%3")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(-time.Minute)
			id, err := s.Add(todo.Item{Text: "First?", Options: []string{"Yes"}}, now)
			if err != nil {
				t.Fatal(err)
			}
			current := now.Add(5 * time.Second)
			if _, err := s.ReplaceAsk(id, todo.Item{Text: "Current?"}, current); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AnswerPick(id, "First?", "Yes", "Yes", todo.ViaManager, now.Unix()+1, current); !errors.As(err, new(todo.Rewritten)) {
				t.Fatalf("setup earlier pick: %v", err)
			}
			b, _, err := Coordinator(c, "%1")
			if err != nil {
				t.Fatal(err)
			}
			if err := b.Box.SetAsking([]Asking{{Boss: "boss-app", ID: id, Text: "Current?", At: current.Unix(), Added: current.Unix()}}); err != nil {
				t.Fatal(err)
			}
			input := `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"app #1: Current?"}]`
			if answer != "" {
				input += `,"answers":{"app #1: Current?":` + quote(answer) + `}`
			}
			if _, _, err := BossHook(c, "%1", []byte(input+`}}`), noHint); err != nil {
				t.Fatal(err)
			}
			l, err := s.Read(time.Now())
			if err != nil || l.Items[0].Done || (l.Items[0].Earlier == nil) != (answer != "") {
				t.Fatalf("answer %q: want it open, clearing Earlier only on a pick: %+v, %v", answer, l.Items, err)
			}
		})
	}
}

// Of two asks in a dialog up for an hour, only the one answered drops its earlier pick, and none when it changed meanwhile.
func TestBossHookClearsEarlierOfAnswered(t *testing.T) {
	base := namedTmux(t, Manager, "1")
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			switch args[3] {
			case tmux.SessionTarget("boss-app"):
				return "%3\t1\n", nil
			case "%3":
				return tmux.FormatRow("/tmp/tmux-1/default", "boss-app", "1", "$3", "1700000000"), nil
			}
		}
		return base.Run(args...)
	})
	s, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour)
	var marks []Asking
	for _, text := range []string{"One", "Two", "Three"} {
		id, err := s.Add(todo.Item{Text: text + " before?", Options: []string{"Yes", "No"}}, at)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReplaceAsk(id, todo.Item{Text: text + "?"}, at.Add(5*time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AnswerPick(id, text+" before?", "Yes", "Yes", todo.ViaManager, at.Unix()+1, at.Add(5*time.Second)); !errors.As(err, new(todo.Rewritten)) {
			t.Fatalf("setup earlier pick: %v", err)
		}
		marks = append(marks, Asking{Boss: "boss-app", ID: id, Text: text + "?", At: at.Unix() + 6, Added: at.Unix() + 5})
	}
	if _, err := s.ReplaceAsk(3, todo.Item{Options: []string{"Yes", "Later"}}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	b, _, err := Coordinator(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Box.SetAsking(marks); err != nil {
		t.Fatal(err)
	}
	input := `{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"app #1: One?"},{"question":"app #2: Two?"},{"question":"app #3: Three?"}],` +
		`"answers":{"app #1: One?":"Leave it open","app #3: Three?":"Leave it open"}}}`
	if _, _, err := BossHook(c, "%1", []byte(input), noHint); err != nil {
		t.Fatal(err)
	}
	l, err := s.Read(time.Now())
	if err != nil || len(l.Items) != 3 || l.Items[0].Earlier != nil || l.Items[1].Earlier == nil || l.Items[2].Earlier == nil {
		t.Errorf("want only #1's earlier pick cleared: %+v, %v", l.Items, err)
	}
}
