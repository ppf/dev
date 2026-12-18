package agent

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/tmux"
)

// The goldens are Claude Code 2.1.302's hook input, captured on a throwaway tmux server.
func TestHookQuestionGolden(t *testing.T) {
	ask := []Ask{
		{Question: "Which color?", Header: "Color", Options: []Choice{{"Red", "Warm"}, {"Blue", "Cool"}}},
		{Question: "Which extras?", Header: "Extras", Options: []Choice{{"Tests", "Unit tests"}, {"Docs", "README"}}, MultiSelect: true},
	}
	tests := []struct {
		file string
		want Question
		ok   bool
	}{
		{"claude-permission-request-ask.json", Question{Tool: AskUserQuestion, Questions: ask}, true},
		{"claude-pretooluse-ask.json", Question{Tool: AskUserQuestion, Nonce: "toolu_01SZeJb82Uy9BDWmPKGaHBZC", Questions: ask}, true},
		{"claude-permission-request-bash.json", Question{Tool: "Bash", Command: "mkdir -p build/out && touch build/out/x.txt",
			Description: "Create build/out directory and touch x.txt"}, true},
		// The file's content is left out
		{"claude-permission-request-write.json", Question{Tool: "Write", File: "/tmp/proj/notes.txt"}, true},
		{"claude-notification-permission.json", Question{}, false},
		{"claude-posttooluse-ask.json", Question{}, false},
	}
	for _, tt := range tests {
		input, err := os.ReadFile("testdata/" + tt.file)
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := HookQuestion(input); ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: %+v %v, want %+v %v", tt.file, got, ok, tt.want, tt.ok)
		}
	}
}

func TestHookQuestionFilters(t *testing.T) {
	for _, input := range []string{
		`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`,
		`{"hook_event_name":"PermissionRequest"}`,
		`not json`,
	} {
		if q, ok := HookQuestion([]byte(input)); ok {
			t.Errorf("%s: %+v", input, q)
		}
	}
	long := strings.Repeat("x", 400)
	q, _ := HookQuestion([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_use_id":"tu_123","tool_input":{"command":"` + long + `"}}`))
	if r := []rune(q.Command); len(r) != maxDetail || r[maxDetail-1] != '…' || !q.Truncated || q.Nonce != "tu_123" {
		t.Errorf("long command = %+v", q)
	}
	short, _ := HookQuestion([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`))
	if short.Truncated {
		t.Errorf("short command marked truncated: %+v", short)
	}
	short.EnsureNonce()
	if len(short.Nonce) != 16 {
		t.Errorf("EnsureNonce = %q; want 16 hex chars", short.Nonce)
	}
}

func TestRecordQuestionRoundTrip(t *testing.T) {
	var got []string
	c := tmux.NewFake(func(args []string) (string, error) { got = args; return "", nil })
	q := Question{Tool: "Bash", Command: "echo \"a\tb\"\nls"}
	if err := RecordQuestion(c, "%1", q); err != nil {
		t.Fatal(err)
	}
	// One list-panes row per pane: the value must hold no tab or newline
	if len(got) != 6 || got[4] != OptQuestion || strings.ContainsAny(got[5], "\t\n") {
		t.Fatalf("ran %q", got)
	}
	if back, ok := ParseQuestion(got[5]); !ok || !reflect.DeepEqual(back, q) {
		t.Errorf("round trip %+v", back)
	}
	for _, v := range []string{"", "{", `{"tool":""}`} {
		if _, ok := ParseQuestion(v); ok {
			t.Errorf("ParseQuestion(%q) ok", v)
		}
	}
}

func TestQuestionAsk(t *testing.T) {
	ask := Question{Tool: AskUserQuestion, Questions: []Ask{
		{Question: "Which test color should I pick?", Options: []Choice{{"Red", "Warm"}, {"Green", ""}, {"Blue", "Cool"}}},
		{Question: "Which extras?"},
	}}
	tests := []struct {
		q          Question
		want, seen string
	}{
		{ask, "Which test color should I pick? (Red / Green / Blue) +1 more", "Which test color\n should I pick?\n❯ 1. Red"},
		{Question{Tool: AskUserQuestion, Questions: []Ask{{Question: "Go on?"}}}, "Go on?", "Go on?"},
		{Question{Tool: "Bash", Command: "rm -rf build", Description: "Delete build/"}, "allow Bash: rm -rf build", "rm -rf\n  build\nDo you want to proceed?"},
		{Question{Tool: "Write", File: "/tmp/proj/notes.txt"}, "allow Write: /tmp/proj/notes.txt", "Do you want to create notes.txt?"},
		{Question{Tool: "WebSearch"}, "allow WebSearch", "WebSearch(cats)\nDo you want to proceed?"},
	}
	for _, tt := range tests {
		if got := tt.q.Ask(); got != tt.want {
			t.Errorf("Ask() = %q, want %q", got, tt.want)
		}
		if !tt.q.Shows(tt.seen) {
			t.Errorf("%q: not shown on %q", tt.want, tt.seen)
		}
		if tt.q.Shows("Do you want to proceed?\n❯ 1. Yes") {
			t.Errorf("%q: shown on another dialog", tt.want)
		}
	}
	// A permission needs its "Do you want": a short command is in many a question's words
	if q := (Question{Tool: "Bash", Command: "ls"}); q.Shows("Which tools should I install?\n❯ 1. Red") {
		t.Error("permission shown on a question")
	}
	if q := (Question{Tool: AskUserQuestion, Questions: []Ask{{Question: " "}}}); q.Shows("Which color?") {
		t.Error("blank question shown")
	}
	// Agy permission dialogs (File access, Command, generic menu) match their screen via Description.
	fileScreen := "File access\n──────────────────────────────────────\n\nRead:\n/Users/storm/repo/.git\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Read", File: "/Users/storm/repo/.git", Description: "Allow access to this file?"}); !q.Shows(fileScreen) {
		t.Error("agy File access question not shown on its screen")
	}
	cmdScreen := "Command\n────────────────────\n\nRequesting permission for:\n   echo hi\n\nRun this command?\n> 1. Yes, run command\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"}); !q.Shows(cmdScreen) {
		t.Error("agy Command question not shown on its screen")
	}
	menuScreen := "Choose an action:\n> 1. Allow once\n  2. Deny\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "dialog", Description: "Choose an action:"}); !q.Shows(menuScreen) || q.Ask() != "allow dialog: Choose an action:" {
		t.Errorf("agy generic menu: Shows=%v Ask=%q", q.Shows(menuScreen), q.Ask())
	}
	// Claude Bash description without "Do you want" or agy footer must not match.
	if q := (Question{Tool: "Bash", Command: "rm -rf build", Description: "Delete build/"}); q.Shows("Delete build/\nrm -rf build\n❯ 1. Red") {
		t.Error("Claude description matched without Do you want")
	}
	// Styled wrapped agy File access capture (capture-pane -p -e): ANSI escapes stripped before matching.
	styledFile := "\x1b[1mFile access\x1b[0m\n\x1b[90m────────────────────\x1b[39m\n\n\x1b[1mRead:\x1b[0m\n\x1b[37m/tmp/example/report-\x1b[39m\n\x1b[37mwith-a-long-name.txt\x1b[39m\n\n\x1b[1mAllow access to\x1b[0m\n\x1b[1mthis file?\x1b[0m\n\x1b[94m> 1. Yes, allow access\x1b[39m\n  2. No, deny access\n\n  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m\n\x1b[90mesc to cancel\x1b[39m\n"
	if q := (Question{Tool: "Read", File: "/tmp/example/report-with-a-long-name.txt", Description: "Allow access to this file?"}); !q.Shows(styledFile) {
		t.Error("styled wrapped agy File access question not shown on its screen")
	}
	// Stale retained permission with a "?" description must not attach to a different active menu.
	staleMenu := "The earlier approval was Deploy now? for echo hi\n\nChoose a profile:\n> 1. Staging\n  2. Production\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Deploy now?"}); q.Shows(staleMenu) {
		t.Error("stale retained permission matched a different active menu")
	}
	// Earlier "Do you want" + command text must not bypass agy active-dialog scoping.
	staleDoYouWant := "Earlier: Do you want to run echo hi?\n\nChoose a profile:\n> 1. Staging\n  2. Production\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"}); q.Shows(staleDoYouWant) {
		t.Error("earlier Do you want text attached stale command to active agy menu")
	}
	// Clipped agy Command dialog for echo bye must not inherit echo hi from earlier output.
	clippedBye := "Earlier output: Requesting permission for: echo hi\n\nRequesting permission for:\n   echo bye\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"}); q.Shows(clippedBye) {
		t.Error("clipped dialog inherited earlier command echo hi")
	}
	if q := (Question{Tool: "Bash", Command: "echo bye", Description: "Run this command?"}); !q.Shows(clippedBye) {
		t.Error("clipped dialog did not match its own command echo bye")
	}
	// Adjacent permission blocks without a blank line between them must still isolate the active echo bye dialog.
	adjacentBye := "Requesting permission for:\n   echo hi\nRequesting permission for:\n   echo bye\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"}); q.Shows(adjacentBye) {
		t.Error("adjacent clipped dialog inherited earlier command echo hi")
	}
	if q := (Question{Tool: "Bash", Command: "echo bye", Description: "Run this command?"}); !q.Shows(adjacentBye) {
		t.Error("adjacent clipped dialog did not match its own command echo bye")
	}
	// Clipped command body containing an internal blank line still matches both lines and excludes earlier blocks.
	clippedBlankLine := "Requesting permission for:\n   echo hi\nRequesting permission for:\n   echo one\n\n   echo two\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Run this command?"}); q.Shows(clippedBlankLine) {
		t.Error("clipped multi-line dialog inherited earlier command echo hi")
	}
	if q := (Question{Tool: "Bash", Command: "echo one echo two", Description: "Run this command?"}); !q.Shows(clippedBlankLine) {
		t.Error("clipped multi-line dialog with blank line did not match both lines")
	}
	// Earlier permission marker above an unrelated question menu must not attach stale command metadata.
	unrelatedQuestion := "Requesting permission for:\n   echo hi\n\nWhich profile should I use?\n> 1. Staging\n  2. Production\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Bash", Command: "echo hi", Description: "Which profile should I use?"}); q.Shows(unrelatedQuestion) {
		t.Error("earlier permission marker attached stale command to unrelated question menu")
	}
	// Adjacent clipped File access blocks without a blank line isolate only the active path.
	adjacentFile := "Read:\n/tmp/old.txt\nRead:\n/tmp/new.txt\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Read", File: "/tmp/old.txt", Description: "Allow access to this file?"}); q.Shows(adjacentFile) {
		t.Error("adjacent clipped file dialog inherited earlier old.txt")
	}
	if q := (Question{Tool: "Read", File: "/tmp/new.txt", Description: "Allow access to this file?"}); !q.Shows(adjacentFile) {
		t.Error("adjacent clipped file dialog did not match its own new.txt")
	}
	// Clipped command body containing navigation/footer text must stay intact.
	clippedNav := "Requesting permission for:\n   echo '↑/↓ Navigate'\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "command", Command: "echo '↑/↓ Navigate'", Description: "Run this command?"}); !q.Shows(clippedNav) {
		t.Error("clipped command containing ↑/↓ Navigate not shown")
	}
	clippedEsc := "Requesting permission for:\n   echo 'esc to cancel'\n\nRun this command?\n> 1. Yes, run command\n  2. No, cancel\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "command", Command: "echo 'esc to cancel'", Description: "Run this command?"}); !q.Shows(clippedEsc) {
		t.Error("clipped command containing esc to cancel not shown")
	}
	// Clipped ANSI-styled wrapped file path ending in a colon must not be treated as a new body label.
	clippedColonPath := "\x1b[1mRead:\x1b[0m\n\x1b[37m/tmp/example/\x1b[39m\n\x1b[37mreport:\x1b[39m\n\n\x1b[1mAllow access to this file?\x1b[0m\n\x1b[94m> 1. Yes, allow access\x1b[39m\n  2. No, deny access\n\n  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m\n\x1b[90mesc to cancel\x1b[39m\n"
	if q := (Question{Tool: "Read", File: "/tmp/example/report:", Description: "Allow access to this file?"}); !q.Shows(clippedColonPath) {
		t.Error("clipped styled file path ending in colon not shown")
	}
	clippedCapColonPath := "\x1b[1mRead:\x1b[0m\n\x1b[37m/tmp/example/\x1b[39m\n\x1b[37mReport:\x1b[39m\n\n\x1b[1mAllow access to this file?\x1b[0m\n\x1b[94m> 1. Yes, allow access\x1b[39m\n  2. No, deny access\n\n  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m\n\x1b[90mesc to cancel\x1b[39m\n"
	if q := (Question{Tool: "Read", File: "/tmp/example/Report:", Description: "Allow access to this file?"}); !q.Shows(clippedCapColonPath) {
		t.Error("clipped styled file path ending in capitalized colon not shown")
	}
	clippedPlainCapColonPath := "Read:\n/tmp/example/\nReport:\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Read", File: "/tmp/example/Report:", Description: "Allow access to this file?"}); !q.Shows(clippedPlainCapColonPath) {
		t.Error("clipped plain file path ending in capitalized colon not shown")
	}
	// An active file operation label with no visible path must not inherit an earlier stale file path.
	activeEmptyWrite := "Read:\n/tmp/old.txt\nWrite:\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	if q := (Question{Tool: "Read", File: "/tmp/old.txt", Description: "Allow access to this file?"}); q.Shows(activeEmptyWrite) {
		t.Error("clipped file dialog with empty Write: inherited stale /tmp/old.txt")
	}
}

// Claude Code 2.1.328 draws a multi-line question with a │ gutter on each line (the golden, captured on a throwaway
// tmux server); the manager's layout puts its own lines under the item's.
func TestQuestionShowsLines(t *testing.T) {
	screen, err := os.ReadFile("testdata/claude-ask-lines.txt")
	if err != nil {
		t.Fatal(err)
	}
	q := Question{Tool: AskUserQuestion, Questions: []Ask{{Question: "dev #7: Merge the ask-shape text PR now? Text only, CI green.\n\n" +
		"- Link: https://github.com/ppf/dev/pull/203\n- Code part (context field, caps) comes in a later PR"}}}
	if !q.Shows(string(screen)) {
		t.Error("multi-line question not shown on its dialog")
	}
	q.Questions[0].Question = "dev #7: Merge the ask-shape text PR now?\n\n- Link: https://github.com/ppf/dev/pull/204"
	if q.Shows(string(screen)) {
		t.Error("another multi-line question shown")
	}
	// Only a line's leading gutter goes: a │ in a permission's file name stays
	if q := (Question{Tool: "Write", File: "/tmp/report│draft.txt"}); q.Shows("Do you want to create reportdraft.txt?") {
		t.Error("permission for report│draft.txt shown for reportdraft.txt")
	}
}

// The user's pick reads from AskUserQuestion's PostToolUse (the golden), each question with its answer; a dialog
// dismissed (no answers) or another tool or event is none.
func TestHookPick(t *testing.T) {
	input, err := os.ReadFile("testdata/claude-posttooluse-ask.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []Pick{{"Which color?", "purple", []string{"Red", "Blue"}}, {"Which extras?", "Tests, ci", []string{"Tests", "Docs"}}}
	if got := HookPick(input); !reflect.DeepEqual(got, want) || got[0].String() != "Which color? picked purple" {
		t.Errorf("golden: %+v, want %+v", got, want)
	}
	for _, in := range []string{
		`{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Q?"}]}}`,
		`{"hook_event_name":"PostToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Q?"}],"answers":{"Q?":" "}}}`,
		`{"hook_event_name":"PreToolUse","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Q?"}],"answers":{"Q?":"A"}}}`,
		`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"questions":[{"question":"Q?"}],"answers":{"Q?":"A"}}}`,
	} {
		if got := HookPick([]byte(in)); got != nil {
			t.Errorf("%s: %+v, want none", in, got)
		}
	}
}

// A command's own │ where the screen starts a line isn't Claude's bar.
func TestQuestionShowsOwnBar(t *testing.T) {
	q := Question{Tool: "Bash", Command: "awk -F '│' '{print $1}'"}
	if !q.Shows(" awk -F '\n │' '{print $1}'\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n") {
		t.Error("not shown")
	}
}

func TestOpenCodeForm(t *testing.T) {
	long := strings.Repeat("ż", maxDetail+5)
	asks := []Ask{{Question: "Which style?", Header: "Style", Options: []Choice{{Label: "Diff", Description: long}, {Label: "Code"}}}, {Question: long, MultiSelect: true}}
	q := OpenCodeForm(asks)
	if q.Tool != OpenCodeAsk || q.Ask() != "Which style? (Diff / Code) +1 more" {
		t.Errorf("tool %q asks %q", q.Tool, q.Ask())
	}
	if n := len([]rune(q.Questions[0].Options[0].Description)); n != maxDetail || len([]rune(q.Questions[1].Question)) != maxDetail || !q.Questions[1].MultiSelect {
		t.Errorf("texts not cut to %d: %d", maxDetail, n)
	}
	if asks[0].Options[0].Description != long {
		t.Error("the caller's options were cut")
	}
	// A permission request for the tool itself, as OpenCode asks without dev's rule, has no questions
	if got := OpenCodeQuestion("question", []string{"*"}).Ask(); got != "allow question: *" {
		t.Errorf("permission asks %q", got)
	}
}
