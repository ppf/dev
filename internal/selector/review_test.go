package selector

import (
	"strings"
	"testing"

	"github.com/ppf/dev/internal/skill"
)

// The line the standing rules show a worker is the one a close reads.
func TestReviewLineInWorkerRules(t *testing.T) {
	for _, kind := range []string{"claude", "codex", "agy"} {
		if rules := skill.WorkerRules(kind); !strings.Contains(rules, "`"+ReviewLine+"`") {
			t.Errorf("%s worker rules lack the line %q", kind, ReviewLine)
		}
	}
	if _, _, ok := ReviewFields("Done.\n" + ReviewLine); !ok {
		t.Errorf("ReviewFields doesn't read %q", ReviewLine)
	}
}

func TestReviewFields(t *testing.T) {
	for _, tt := range []struct {
		name, note       string
		rounds, notFixed int
		ok               bool
	}{
		{"last line", "PR 9 open, CI green.\n\nreview: rounds=2 not_fixed=1\n", 2, 1, true},
		{"zeros are values", "Done.\nreview: rounds=0 not_fixed=0", 0, 0, true},
		{"the last of two", "review: rounds=1 not_fixed=3\nMore.\nreview: rounds=3 not_fixed=2  ", 3, 2, true},
		{"after a code fence", "```\ngo test ./...\n```\nreview: rounds=1 not_fixed=0", 1, 0, true},
		{"after a tilde fence", "~~~\ngo test ./...\n~~~\nreview: rounds=1 not_fixed=0", 1, 0, true},
		{"only the line", ReviewLine, 2, 1, true},
		{"not the last line", "Done.\nreview: rounds=1 not_fixed=0\nNot fixed: none.", 0, 0, false},
		{"before a closing question", "Cap reached.\nreview: rounds=3 not_fixed=2\n\nMerge PR 7 or one more round?", 0, 0, false},
		{"indented", "Done.\n\n    review: rounds=2 not_fixed=1", 0, 0, false},
		{"in an open code fence", "The rules ask for:\n```\nreview: rounds=2 not_fixed=1", 0, 0, false},
		{"in an open tilde fence", "The rules ask for:\n~~~text\nreview: rounds=2 not_fixed=1", 0, 0, false},
		{"a tilde fence a backtick line doesn't close", "~~~\n```\nreview: rounds=2 not_fixed=1", 0, 0, false},
		{"a longer fence a shorter run doesn't close", "~~~~text\n~~~\nreview: rounds=2 not_fixed=1", 0, 0, false},
		{"a fence a run with text after doesn't close", "```\n```go\nreview: rounds=2 not_fixed=1", 0, 0, false},
		{"after a longer closing run", "```\ngo test ./...\n`````\nreview: rounds=1 not_fixed=0", 1, 0, true},
		{"in a tilde fence, prose after", "Example:\n~~~text\nreview: rounds=2 not_fixed=1\n~~~\nNo reviews ran.", 0, 0, false},
		{"whitespace collapsed", "PR 9 open, CI green. review: rounds=2 not_fixed=1", 0, 0, false},
		{"no line", "PR 9 open, 2 review rounds, nothing left.", 0, 0, false},
		{"empty", "", 0, 0, false},
		{"quoted line", "Done.\n> review: rounds=2 not_fixed=1", 0, 0, false},
		{"in backticks", "Done.\n`review: rounds=2 not_fixed=1`", 0, 0, false},
		{"after text on its line", "Done.\nI wrote review: rounds=2 not_fixed=1", 0, 0, false},
		{"not a number", "Done.\nreview: rounds=two not_fixed=1", 0, 0, false},
		{"too long a number", "Done.\nreview: rounds=1000 not_fixed=1", 0, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rounds, notFixed, ok := ReviewFields(tt.note)
			if rounds != tt.rounds || notFixed != tt.notFixed || ok != tt.ok {
				t.Errorf("ReviewFields(%q) = %d, %d, %v; want %d, %d, %v", tt.note, rounds, notFixed, ok, tt.rounds, tt.notFixed, tt.ok)
			}
		})
	}
}
