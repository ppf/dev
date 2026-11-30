package cmd

import (
	"testing"

	"github.com/ppf/dev/internal/todo"
)

// A bumped count is no news to the boss above; another number, unit, word or option is.
func TestSameNews(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"Opróżnij kosz Sii (4 maile)", "Opróżnij kosz Sii (24 maili)", true},
		{"Empty the trash (6 mails)", "Empty the trash (7 mails)", true},
		{"Review 3 PRs", "Review 3 issues", false},
		{"Review 3 contracts", "Review 3 configs", false},
		{"Review (3 contracts)", "Review (3 configs)", false},
		{"Pay 50 EUR", "Pay 500 EUR", false},
		{"Answer by 30 November", "Answer by 2 November", false},
		{"Empty the trash (1 mail)", "Empty the trash (4 mails)", true},
		{"Restart 2 bosses", "Restart 2 workers", false},
		{"Merge PR #362", "Merge PR #365", false},
		{"Review PR 358", "Review PR 361", false},
		{"Release v0.107.0 install", "Release v0.108.0 install", false},
		{"Answer by 10:00 today", "Answer by 14:00 today", false},
		{"Bryll 1.12: paste", "Bryll 2.12: paste", false},
		{"Empty the trash (6 mails)", "Empty the Sii trash (6 mails)", false},
	} {
		if got := sameNews(todo.Shown{Text: tc.a}, todo.Shown{Text: tc.b}); got != tc.same {
			t.Errorf("❌ sameNews(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
	if sameNews(todo.Shown{Text: "Pick", Options: []string{"A"}}, todo.Shown{Text: "Pick", Options: []string{"B"}}) {
		t.Error("❌ other options are no news")
	}
}
