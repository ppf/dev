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
		{"line of its own", "Done.\nreview: rounds=1 not_fixed=0\nNot fixed: none.", 1, 0, true},
		{"zeros are values", "Done.\nreview: rounds=0 not_fixed=0", 0, 0, true},
		{"the last of two", "review: rounds=1 not_fixed=3\nMore.\nreview: rounds=3 not_fixed=2  ", 3, 2, true},
		{"before a closing question", "Cap reached.\nreview: rounds=3 not_fixed=2\n\nMerge PR 7 or one more round?", 3, 2, true},
		{"indented", "Done.\n    review: rounds=2 not_fixed=1\nNo reviews ran.", 0, 0, false},
		{"in a code fence", "The rules ask for:\n```\nreview: rounds=2 not_fixed=1\n```\nNo reviews ran.", 0, 0, false},
		{"after a code fence", "```\ngo test ./...\n```\nreview: rounds=1 not_fixed=0", 1, 0, true},
		{"one line, a quote mark before it", "Done. > review: rounds=2 not_fixed=1", 0, 0, false},
		{"one line, a list mark before it", "The rules ask for: - review: rounds=2 not_fixed=1", 0, 0, false},
		{"one line, the line not last", "Done. review: rounds=1 not_fixed=0 Not fixed: none.", 0, 0, false},
		{"one line, at its end", "PR 9 open, CI green. review: rounds=2 not_fixed=1", 2, 1, true},
		{"only the line", ReviewLine, 2, 1, true},
		{"no line", "PR 9 open, 2 review rounds, nothing left.", 0, 0, false},
		{"empty", "", 0, 0, false},
		{"quoted line", "Done.\n> review: rounds=2 not_fixed=1", 0, 0, false},
		{"in backticks", "Done.\n`review: rounds=2 not_fixed=1`", 0, 0, false},
		{"inside a sentence", "Done.\nThe rules ask for review: rounds=2 not_fixed=1 at the end.", 0, 0, false},
		{"after text on its line", "Done.\nI wrote review: rounds=2 not_fixed=1", 0, 0, false},
		{"one line, quoted at its end", `Done. The rules ask for "review: rounds=2 not_fixed=1"`, 0, 0, false},
		{"one line, not at its end", "review: rounds=2 not_fixed=1 and PR 9 is open", 0, 0, false},
		{"one line, glued to a word", "prereview: rounds=2 not_fixed=1", 0, 0, false},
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
