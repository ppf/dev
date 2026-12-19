package cmd

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestAskActionFlag(t *testing.T) {
	todoEnv(t)
	t.Setenv("CLAUDECODE", "1")
	ask := []string{"todo", "ask", "Start the parser?", "--option", "Start (Recommended)", "--option", "Wait", "--details", "x"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--type", "work_order", "--action", "todo_answer"}, "one of work_order, merge_green_pr"},
		{[]string{"--action", "work_order"}, "--action needs --type"},
		{[]string{"--type", "money", "--action", "work_order"}, "always the user's"},
		{[]string{"--type", "draft", "--action", "work_order"}, "takes only --action draft_prepare"},
		{[]string{"--type", "work_order", "--action", "-"}, "only with --replaces"},
		{[]string{"--type", "work_order", "--action", "work_order", "--decided", "easy", "--knew", "a", "--basis", "b", "--unless", "c"}, "--action is for an open ask"},
		{[]string{"--type", "work_order", "--action", "work_order", "--boss", "boss-other"}, "own boss"},
	} {
		if _, _, err := execute(t, "", append(slices.Clone(ask), tc.args...)...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.args, err, tc.want)
		}
	}
	run(t, "", append(slices.Clone(ask), "--type", "work_order", "--action", "work_order")...)
	if got := run(t, "", "todo", "--json"); !strings.Contains(got, `"action":"work_order"`) && !strings.Contains(got, `"action": "work_order"`) {
		t.Errorf("list = %s, want the action", got)
	}
}

// --recommended is the manager settling a marked ask: refused without --via manager, with an answer, without
// --question, for the manager's own list, and outside the manager's coordinator pane, before any list is read.
func TestTodoAnswerRecommendedRefused(t *testing.T) {
	todoEnv(t)
	t.Setenv("TMUX_PANE", "")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"boss-dev", "1", "Merge", "--recommended", "--question", "Q?"}, "needs --via manager"},
		{[]string{"boss-dev", "1", "Merge", "--why", "cheap", "--question", "Q?", "--via", "manager"}, "only with --recommended"},
		{[]string{"boss-dev", "1", "--recommended", "--question", "Q?", "--via", "manager"}, "needs the recommended option you checked"},
		{[]string{"boss-dev", "1", "Merge", "--recommended", "--via", "manager"}, "needs --question"},
		{[]string{"boss-dev", "1", "1", "--recommended", "--question", "Q?", "--via", "manager"}, "by its label, not its number"},
		{[]string{"manager", "1", "Merge", "--recommended", "--question", "Q?", "--via", "manager"}, "never the manager's own"},
		{[]string{"boss-dev", "1", "Merge", "--recommended", "--question", "Q?", "--via", "manager"}, "missing --knew, --why, --basis, --unless"},
		{[]string{"boss-dev", "1", "Merge", "--recommended", "--question", "Q?", "--via", "manager", "--knew", "facts", "--why", "cheap", "--basis", "plan", "--unless", "changed"}, "only in the manager's coordinator pane"},
		{[]string{"boss-dev", "1", "Merge", "--recommended", "--question", "Q?", "--via", "manager", "--knew", "facts", "--why", "cheap", "--basis", "rule:3", "--unless", "changed"}, `refused without an active approved --rule`},
		{[]string{"boss-dev", "1", "Merge", "--knew", "facts", "--question", "Q?", "--via", "manager"}, "go with --recommended --via manager"},
		{[]string{"boss-dev", "1", "Merge", "--rule", "3", "--question", "Q?", "--via", "manager"}, "--rule goes with --recommended --via manager"},
		{[]string{"boss-dev", "1", "Merge", "--recommended", "--rule", "0", "--question", "Q?", "--via", "manager"}, "rule number must be 1 or more"},
		{[]string{"boss-dev", "1"}, "no answer: give an option"},
	} {
		t.Setenv("CLAUDECODE", "1")
		args := append([]string{"todo", "answer"}, tt.args...)
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("dev %s: %v, want %q", strings.Join(args, " "), err, tt.want)
		}
	}
}

// ask --obvious and --decided: only the list's own boss marks, with a why and exactly one recommended option;
// --decided puts the ask on the list ticked, decided by the boss.
func TestTodoAskObvious(t *testing.T) {
	todoEnv(t)
	t.Setenv("CLAUDECODE", "1")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--obvious", "flake", "--option", "A", "--option", "B"}, "it has 0"},
		{[]string{"--obvious", "flake", "--option", "A (Recommended)", "--option", "B (Recommended)"}, "it has 2"},
		{[]string{"--obvious", " ", "--option", "A (Recommended)"}, "--obvious needs why the ask is obvious"},
		{[]string{"--obvious", "-", "--option", "A (Recommended)"}, "only with --replaces"},
		{[]string{"--decided", "", "--option", "A (Recommended)"}, "missing --knew, --decided, --basis, --unless, --type"},
		{[]string{"--knew", "facts", "--option", "A (Recommended)"}, "go with --decided"},
		{[]string{"--obvious", "flake", "--decided", "flake", "--option", "A (Recommended)"}, "give one"},
		{[]string{"--decided", "flake", "--option", "A (Recommended)", "--for", "1"}, "no item waits on its answer: run it again without --for"},
		{[]string{"--decided", "flake", "--option", "A (Recommended)", "--replaces", "4"}, "run this without --replaces, with the question and options, then tick that one (dev todo done 4 --result '<what was decided>')"},
		{[]string{"--obvious", "flake", "--option", "A (Recommended)", "--boss", "boss-x"}, "leave out --boss"},
	} {
		args := append([]string{"todo", "ask", "Re-run CI?"}, tt.args...)
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("dev %s: %v, want %q", strings.Join(args, " "), err, tt.want)
		}
	}
	if got := run(t, "", "todo", "ask", "Re-run CI?", "--type", "local_check", "--option", "Re-run (Recommended)", "--option", "Look first", "--obvious", "known flake", "--details", "x"); got != "asked 1 · to do 1\n" {
		t.Errorf("ask --obvious = %q", got)
	}
	if _, _, err := execute(t, "", "todo", "ask", "Untyped obvious?", "--option", "A (Recommended)", "--option", "B", "--obvious", "easy", "--details", "x"); err == nil || !strings.Contains(err.Error(), "--obvious needs --type") {
		t.Errorf("ask --obvious without --type = %v, want --obvious needs --type", err)
	}
	run(t, "", "todo", "ask", "Bump the dep?", "--type", "work_order", "--option", "Bump (Recommended)", "--option", "Hold", "--details", "x")
	if got := run(t, "", "todo", "ask", "--replaces", "2", "--obvious", "patch release"); got != "replaced 2 · to do 2\n" {
		t.Errorf("ask --replaces --obvious = %q", got)
	}
	run(t, "", "todo", "ask", "Untyped open?", "--option", "A (Recommended)", "--option", "B", "--details", "x")
	if _, _, err := execute(t, "", "todo", "ask", "--replaces", "3", "--obvious", "easy"); err == nil || !strings.Contains(err.Error(), "--obvious needs --type") {
		t.Errorf("ask --replaces --obvious on untyped = %v, want --obvious needs --type", err)
	}
	run(t, "", "todo", "done", "3", "--result", "moot")
	if got := run(t, "", "todo"); !strings.Contains(got, "\tobvious: patch release") {
		t.Errorf("dev todo = %q, want the mark on an existing ask", got)
	}
	run(t, "", "todo", "done", "2", "--result", "moot")
	if got := run(t, "", "todo"); !strings.Contains(got, "\tobvious: known flake") {
		t.Errorf("dev todo = %q, want the mark", got)
	}
	if got := run(t, "", "todo", "ask", "Parser first?", "--option", "Parser first (Recommended)", "--option", "Export first", "--type", "work_order", "--knew", "export depends on parser", "--decided", "the export needs it", "--basis", "agreed plan", "--unless", "export dropped"); got != "decided 4 · to do 1\n" {
		t.Errorf("ask --decided = %q", got)
	}
	// --decided without --type is refused, and communication/preferences types are refused on --decided and --obvious.
	if _, _, err := execute(t, "", "todo", "ask", "Missing type?", "--option", "A (Recommended)", "--option", "B", "--knew", "facts", "--decided", "easy", "--basis", "plan", "--unless", "changed"); err == nil || !strings.Contains(err.Error(), "missing --type") {
		t.Errorf("ask --decided without --type = %v, want missing --type", err)
	}
	for _, restricted := range []string{"draft", "people", "taste"} {
		if _, _, err := execute(t, "", "todo", "ask", "Restricted?", "--option", "A (Recommended)", "--option", "B", "--type", restricted, "--knew", "facts", "--decided", "easy", "--basis", "plan", "--unless", "changed"); err == nil || !strings.Contains(err.Error(), "--decided cannot be used") {
			t.Errorf("ask --decided --type %s = %v, want refusal", restricted, err)
		}
		if _, _, err := execute(t, "", "todo", "ask", "Restricted?", "--option", "A (Recommended)", "--option", "B", "--type", restricted, "--obvious", "easy"); err == nil || !strings.Contains(err.Error(), "--obvious cannot be used") {
			t.Errorf("ask --obvious --type %s = %v, want refusal", restricted, err)
		}
	}
	if got := run(t, "", "todo"); !strings.Contains(got, "4\t☑\tParser first?\tdecided for you: boss, Parser first over Export first at ") {
		t.Errorf("dev todo = %q, want the decided line", got)
	}
	if got := run(t, "", "todo", "--json"); !strings.Contains(got, `"obvious": "known flake"`) || !strings.Contains(got, `"by": "boss"`) {
		t.Errorf("dev todo --json = %s", got)
	}
}

// The decided line names who, the pick over the others by their labels, and when.
func TestDecidedLine(t *testing.T) {
	at := time.Date(2026, 11, 24, 14, 32, 0, 0, time.Local)
	d := todo.Decided{By: todo.DecidedManager, Pick: "Re-run | known flake (Recommended)", Over: []string{"Look first | reads the log", "Skip"}, At: at.Unix()}
	if got, want := decidedLine(d), "decided for you: manager, Re-run over Look first · Skip at 14:32"; got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
	d.Rule = &todo.RuleRef{ID: 3, SHA256: "abc"}
	if got, want := decidedLine(d), "decided for you: manager (rule #3), Re-run over Look first · Skip at 14:32"; got != want {
		t.Errorf("line with rule = %q, want %q", got, want)
	}
}

func TestTodoDraftUncheckedByManagerIndicator(t *testing.T) {
	todoEnv(t)
	prev := managerRunningCheck
	t.Cleanup(func() { managerRunningCheck = prev })

	run(t, "", "todo", "ask", "Reply to client?", "--type", "draft", "--option", "Save draft (Recommended)", "--option", "Ask user", "--details", "Stan: Draft ready, not sent")

	// When manager is closed, open draft asks show "niesprawdzony przez managera" and unchecked_by_manager=true.
	managerRunningCheck = func(*tmux.Client) bool { return false }
	if got := run(t, "", "todo"); !strings.Contains(got, "niesprawdzony przez managera") {
		t.Errorf("dev todo (manager closed) = %q, want niesprawdzony przez managera", got)
	}
	if got := run(t, "", "todo", "--json"); !strings.Contains(got, `"type": "draft"`) || !strings.Contains(got, `"unchecked_by_manager": true`) {
		t.Errorf("dev todo --json (manager closed) = %s", got)
	}

	// When manager is running, the unchecked badge does not appear.
	managerRunningCheck = func(*tmux.Client) bool { return true }
	if got := run(t, "", "todo"); strings.Contains(got, "niesprawdzony przez managera") {
		t.Errorf("dev todo (manager running) = %q, unexpected unchecked badge", got)
	}
	if got := run(t, "", "todo", "--json"); strings.Contains(got, `"unchecked_by_manager"`) {
		t.Errorf("dev todo --json (manager running) = %s, unexpected unchecked_by_manager", got)
	}
}

func TestTodoSimilarAfterDeciding(t *testing.T) {
	todoEnv(t)
	run(t, "", "todo", "ask", "Merge PR #377 into main now?", "--option", "Yes", "--details", "x")
	_, stderr, err := execute(t, "", "todo", "ask", "Merge PR #377 into main today?", "--option", "Yes (Recommended)", "--option", "No", "--type", "work_order", "--knew", "CI green", "--decided", "Checks passed", "--basis", "agreed merge plan", "--unless", "review open")
	if err != nil || !strings.Contains(stderr, "looks like open ask #1") || !strings.Contains(stderr, "dev todo done 1 --result 'decided in #2'") {
		t.Fatalf("decided warning: %q, %v", stderr, err)
	}
}
