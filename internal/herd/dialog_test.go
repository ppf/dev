package herd

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func golden(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(raw), `\x1b`, "\x1b")
}

// The claude-* goldens are Claude Code 2.1.302's screens, captured on a throwaway tmux server.
func TestParseDialogGolden(t *testing.T) {
	tests := []struct {
		file string
		want dialog
	}{
		{"claude-ask-q1", dialog{title: "Which color should the theme use?", tabs: []string{"Color", "Extras", "Submit"}, done: []bool{false, false, true}, cursor: 0, opts: []option{
			{num: 1, label: "Red", desc: "Warm and loud"}, {num: 2, label: "Green", desc: "Calm"}, {num: 3, label: "Blue", desc: "Cool and safe"},
			{num: 4, label: "Type something."}, {num: 5, label: "Chat about this"}}}},
		{"claude-ask-q2-checked", dialog{title: "Which extras do you want?", tabs: []string{"Color", "Extras", "Submit"}, done: []bool{true, true, true}, cursor: 0, multi: true, submitAt: 4, opts: []option{
			{num: 1, label: "Tests", desc: "Add unit tests", checkbox: true, checked: true}, {num: 2, label: "Docs", desc: "Write README", checkbox: true},
			{num: 3, label: "Lint", desc: "Run linter", checkbox: true, checked: true}, {num: 4, label: "Type something", checkbox: true}, {num: 5, label: "Chat about this"}}}},
		{"claude-ask-multi-other-typed", dialog{title: "Which pets?", tabs: []string{"Pets", "Submit"}, done: []bool{true, true}, cursor: 2, multi: true, submitAt: 3, opts: []option{
			{num: 1, label: "Cat", desc: "Independent", checkbox: true}, {num: 2, label: "Dog", desc: "Loyal", checkbox: true, checked: true},
			{num: 3, label: "a fish", checkbox: true, checked: true}, {num: 4, label: "Chat about this"}}}},
		{"claude-ask-single", dialog{title: "Which size?", tabs: []string{"Size"}, done: []bool{false}, cursor: 0, opts: []option{
			{num: 1, label: "Small", desc: "Fast"}, {num: 2, label: "Large", desc: "Thorough"}, {num: 3, label: "Type something."}, {num: 4, label: "Chat about this"}}}},
		{"claude-ask-review", dialog{title: "Ready to submit your answers?", what: "←☒Color☒Extras✔Submit→Reviewyouranswers●Whichcolorshouldthethemeuse?→Green●Whichextrasdoyouwant?→Tests,Lint", cursor: 0, opts: []option{{num: 1, label: "Submit answers"}, {num: 2, label: "Cancel"}}}},
		{"claude-permission-write", dialog{title: "Do you want to create notes.txt?", what: "Createfilenotes.txt1hithere", cursor: 0, opts: []option{{num: 1, label: "Yes"},
			{num: 2, label: "Yes, and switch to accept edits (auto-approve file edits and common file commands) for this session (shift+tab)"}, {num: 3, label: "No"}}}},
		{"agy-permission", dialog{title: "Run this command?", what: "Requestingpermissionfor:echohi", cursor: 0, opts: []option{{num: 1, label: "Yes, run command"},
			{num: 2, label: "Yes, and always allow in this conversation for commands that start with 'echo'"},
			{num: 3, label: "Yes, and always allow for commands that start with 'echo' (Persist to settings.json)"}, {num: 4, label: "No, cancel"}}}},
		{"agy-question", dialog{title: "Question 1/1: Do you prefer red or blue?", what: "", cursor: 0, opts: []option{{num: 1, label: "(Recommended) Red"},
			{num: 2, label: "Blue"}, {num: 3, label: "Write-in..."}}}},
		{"codex-trust", dialog{what: "Folderaccess/private/tmp/claude-503/-Users-storm-PhpstormProjects-ppf-dev--claude-worktrees-tile-crop-codex-grok/bff0037d-9894-44df-8196-ded6b8137fb9/scratchpad/play", title: "Trust this folder? Codex can read, edit, and run files here, subject to your permission settings. Folder settings can run code automatically, even without a model request. Continue only if you trust these files. Your trust decision will be saved.",
			cursor: 0, opts: []option{{num: 1, label: "Trust and continue"}, {num: 2, label: "Back to Agent Command Center"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			screen := golden(t, tt.file)
			got, ok := parseDialog(screen)
			// A Claude dialog starts at its top rule, or its tabs
			if top := screenLines(screen)[got.top]; strings.HasPrefix(tt.file, "claude-") && !isTopRule(ansi.Strip(top)) && !tabRow(ansi.Strip(top)) {
				t.Errorf("top %d is %q", got.top, ansi.Strip(top))
			}
			// The title starts at titleAt
			if first := strings.Fields(got.title); len(first) > 0 && !strings.Contains(ansi.Strip(screenLines(screen)[got.titleAt]), first[0]) {
				t.Errorf("titleAt %d is %q, want the title's first line", got.titleAt, ansi.Strip(screenLines(screen)[got.titleAt]))
			}
			got.top, got.titleAt = 0, 0
			for i, o := range got.opts {
				if got.opts[i].rest = nil; strings.Join(o.rest, " ") != o.desc {
					t.Errorf("option %d: rest %q, desc %q", o.num, o.rest, o.desc)
				}
			}
			if !ok || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseDialog = %v %+v\nwant %+v", ok, got, tt.want)
			}
		})
	}
}

func TestParseDialogBash(t *testing.T) {
	d, ok := parseDialog(golden(t, "claude-permission-bash"))
	if !ok || d.title != "Do you want to proceed?" || len(d.opts) != 4 || d.opts[3].label != "No" || d.cursor != 0 {
		t.Fatalf("parseDialog = %v %+v", ok, d)
	}
	// The wrapped rest of a long label is its desc
	if o := d.opts[1]; o.label != "Yes, and don't ask again for mkdir -p build/out and touch build/out/x.txt commands in" || !strings.HasPrefix(o.desc, "/private/tmp/") {
		t.Errorf("option 2 = %+v", o)
	}
}

// agy in a narrow pane wraps an option's label flush left
func TestParseDialogAgyNarrow(t *testing.T) {
	d, ok := parseDialog(golden(t, "agy-permission-narrow"))
	if !ok || d.title != "Run this command?" || len(d.opts) != 4 || d.cursor != 0 || d.opts[3].label != "No, cancel" ||
		d.opts[1].desc != "commands that start with 'echo'" {
		t.Fatalf("parseDialog = %v %+v", ok, d)
	}
}

func TestParseDialogNone(t *testing.T) {
	for _, capture := range []string{
		golden(t, "claude-trust"), // unnumbered
		golden(t, "codex-idle"),
		"1. a numbered list\n2. in the conversation\nthen\nmore\nlines\nof\ntext\nunder it\n",
		"  1. one\n  3. skips two\n",
		"",
	} {
		if d, ok := parseDialog(capture); ok {
			t.Errorf("parseDialog found %+v in:\n%s", d, capture)
		}
	}
}

func TestParseDialogTitleGutter(t *testing.T) {
	d, ok := parseDialog("────────\n│\n│ ❓ Which color?\n\n❯ 1. Red\n  2. Green\n")
	if !ok || d.title != "❓ Which color?" {
		t.Errorf("title %q ok %v", d.title, ok)
	}
}

func TestParseDialogView(t *testing.T) {
	capture := "────────────────────────────────────────\nBash command: rm -rf tmp\nDo you want to proceed?\n❯ 1. Yes\n  2. Yes, and don't ask again for Bash\n  3. No\n"
	v, ok := ParseDialogView(capture)
	if !ok {
		t.Fatal("ParseDialogView = false")
	}
	if len(v.Options) != 3 || v.Key == "" {
		t.Fatalf("ParseDialogView = %+v", v)
	}
	fileAccess := "File access\n──────────────────────────────────────\n\nRead:\n/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git\n\nAllow access to this file?\n> 1. Yes, allow access\n  2. No, deny access\n\n  ↑/↓ Navigate\nesc to cancel\n"
	fv, ok := ParseDialogView(fileAccess)
	if !ok {
		t.Fatal("ParseDialogView(fileAccess) = false")
	}
	if fv.Title != "Allow access to this file?" || len(fv.Options) != 2 || fv.Options[0].Label != "Yes, allow access" || fv.Options[1].Label != "No, deny access" || fv.Above != "Read:\n/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git" {
		t.Fatalf("ParseDialogView(fileAccess) = %+v", fv)
	}
}
