package herd

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
)

// The claude-permission-read-dir, -rm, -write-long, -fetch, -wrapped and -lines goldens are Claude Code 2.1.346's screens.
func TestParsePermission(t *testing.T) {
	type opt struct{ permanent, mode bool }
	for _, tt := range []struct {
		file, head, body, note string
		opts                   []opt
	}{
		{"claude-permission-bash", "Bash command\nTip: auto mode handles these prompts for you — choose \"switch to auto mode\" below\nCreate build/out directory and touch x.txt",
			"mkdir -p build/out && touch build/out/x.txt", "", []opt{{}, {true, false}, {true, true}, {}}},
		{"claude-permission-read-dir", "Bash command\nRun shell command", "cat /private/tmp/claude-503/s/475599576970/scratchpad/probe/outside/a.txt", "",
			[]opt{{}, {true, false}, {true, true}, {}}},
		{"claude-permission-rm", "Bash command\nDelete build/out and write the current date to build/d.txt", "rm -rf build/out && echo $(date) > build/d.txt",
			"A nested command in this command can't be checked before it runs", []opt{{}, {true, true}, {}}},
		{"claude-permission-wrapped", "Bash command\nCreate three directory and touch the listed files",
			"mkdir -p three && touch three/first-file.txt three/second-file.txt three/third-file.txt && touch\n" +
				" three/fourth-file-with-a-long-name.txt three/fifth-file-with-a-long-name.txt three/sixth-file-with-a-long-name.txt\n" +
				" three/seventh-file-with-a-long-name.txt three/eighth-file-with-a-long-name.txt && touch three/ninth-file-with-a-long-name.txt\n" +
				" three/tenth-file-with-a-long-name.txt three/eleventh.txt", "", []opt{{}, {true, false}, {true, true}, {}}},
		{"claude-permission-lines", "Bash command\nRun the commands from cmd.sh.txt verbatim",
			"set -eu\nfor f in a b; do\n  mkdir -p \"four/$f\"\n  printf '%s\\n' \"x\" > \"four/$f/out.txt\"\ndone\n\nls four | wc -l",
			"A variable in this command can't be checked before it runs", []opt{{}, {true, true}, {}}},
		{"claude-permission-write", "Create file\nnotes.txt", "1 hi there", "", []opt{{}, {true, true}, {}}},
	} {
		p, ok := ParsePermission(golden(t, tt.file))
		if !ok || p.Head != tt.head || strings.TrimSpace(p.Body) != tt.body || p.Note != tt.note {
			t.Errorf("%s: %v %+v", tt.file, ok, p)
		}
		var got []opt
		for _, o := range p.Options {
			got = append(got, opt{o.Permanent, o.Mode})
		}
		if !slices.Equal(got, tt.opts) {
			t.Errorf("%s: options %+v, want %+v", tt.file, got, tt.opts)
		}
	}
	fetch, ok := ParsePermission(golden(t, "claude-permission-fetch"))
	if !ok || !fetch.Options[1].Permanent || fetch.Options[2].Permanent {
		t.Errorf("fetch: %v %+v", ok, fetch)
	}
}

func TestParsePermissionNotWhole(t *testing.T) {
	const opts = "\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
	rule := strings.Repeat("─", 60)
	for name, capture := range map[string]string{
		"a file too long for the pane":       golden(t, "claude-permission-write-long"),
		"its end scrolled out":               rule + "\n Bash command\n ls" + opts + " ↓ 12 more lines\n",
		"a rule of the command's own":        " ls; echo \\\n " + rule + "\n harmless" + opts,
		"a question of Claude's":             golden(t, "claude-ask-single"),
		"agy's prompt":                       golden(t, "agy-permission"),
		"a multi-select with the same words": rule + "\n Do you want to proceed?\n ❯ 1. [ ] Yes\n   2. [ ] No\n",
		"another menu, not a permission's":   rule + "\n Pick one\n ❯ 1. Yes\n   2. No\n",
	} {
		if p, ok := ParsePermission(capture); ok {
			t.Errorf("%s: parsed %+v", name, p)
		}
	}
}

// A part of the command that Question.Shows doesn't compare, or a reader can't see, makes it another prompt.
func TestPermissionAsks(t *testing.T) {
	long := strings.Repeat("echo part && ", 20)
	screen := func(body string) Permission { return Permission{Head: "Bash command\nRun it", Body: body} }
	for _, tt := range []struct {
		name string
		p    Permission
		q    agent.QuestionDetail
		want bool
	}{
		{"whole, wrapped", screen(long + "\n  ls"), agent.QuestionDetail{Command: long + "ls"}, true},
		{"another end", screen(long + "ls"), agent.QuestionDetail{Command: long + "rm -rf x"}, false},
		{"more than shown", screen("ls"), agent.QuestionDetail{Command: "ls && rm -rf x"}, false},
		{"a bidi mark", screen("ls \u202e x"), agent.QuestionDetail{Command: "ls \u202e x"}, false},
		{"relative file", Permission{Head: "Create file\na/notes.txt", Body: "1 hi"}, agent.QuestionDetail{File: "/p/a/notes.txt"}, true},
		{"the same name elsewhere", Permission{Head: "Create file\na/notes.txt", Body: "1 hi"}, agent.QuestionDetail{File: "/p/b/notes.txt"}, false},
		{"a longer name", Permission{Head: "Create file\nnotes.txt", Body: "1 hi"}, agent.QuestionDetail{File: "/p/my-notes.txt"}, false},
		{"whole file path", Permission{Head: "Create file\n/p/notes.txt", Body: "1 hi"}, agent.QuestionDetail{File: "/p/notes.txt"}, true},
		{"url", screen("url: https://example.com/"), agent.QuestionDetail{URL: "https://example.com/"}, true},
		{"another url", screen("url: https://example.com/"), agent.QuestionDetail{URL: "https://example.com/evil"}, false},
		{"a file's content with a bidi mark", Permission{Head: "Create file\nnotes.txt", Body: "1 a\u2066b"}, agent.QuestionDetail{File: "/p/notes.txt"}, false},
	} {
		if got := tt.p.Asks(tt.q); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestPressOption(t *testing.T) {
	for _, tt := range []struct {
		name string
		num  int
		next string
		keys []string
		err  error
	}{
		{"closed", 2, "", []string{"-l 2"}, nil},
		{"another prompt", 1, "claude-permission-write", []string{"-l 1"}, nil},
		{"still open", 4, "claude-permission-read-dir", []string{"-l 4"}, ErrStillOpen},
	} {
		c, sent := screens(t, tt.next)
		ok, err := PressOption(c, fakeClock(), "%5", golden(t, "claude-permission-read-dir"), tt.num)
		if !ok || !errors.Is(err, tt.err) || !slices.Equal(*sent, tt.keys) {
			t.Errorf("%s: sent %v %q, %v", tt.name, ok, *sent, err)
		}
	}
	c, sent := screens(t, "")
	if ok, err := PressOption(c, fakeClock(), "%5", golden(t, "claude-permission-read-dir"), 5); ok || err == nil || len(*sent) > 0 {
		t.Errorf("no such option: sent %v %q, %v", ok, *sent, err)
	}
}

// The card's key must tell prompts apart by all they show, also above the last maxWhat lines, and by options' wrapped rest.
func TestDialogViewKey(t *testing.T) {
	screen := func(first, rest string) string {
		return strings.Repeat("─", 60) + "\n Bash command\n " + first + strings.Repeat("\n echo x", maxWhat+5) +
			"\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. Yes, and don't ask again for echo in\n      " + rest + "\n   3. No\n"
	}
	keys := map[string]string{}
	for name, s := range map[string]string{"a": screen("rm a", "/p"), "another first line": screen("rm b", "/p"), "another folder": screen("rm a", "/q")} {
		v, ok := ParseDialogView(s)
		if !ok {
			t.Fatalf("%s: no dialog", name)
		}
		if same := keys[v.Key]; same != "" {
			t.Errorf("%s and %s have one key", name, same)
		}
		keys[v.Key] = name
	}
	// The same with colours as without
	raw := golden(t, "claude-permission-read-dir")
	coloured, _ := ParseDialogView(raw)
	plain, _ := ParseDialogView(ansi.Strip(raw))
	if coloured.Key != plain.Key {
		t.Error("the key depends on the capture's colours")
	}
}
