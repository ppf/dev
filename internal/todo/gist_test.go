package todo

import "testing"

// A bumped count is no news to the boss above; another number, unit, word or option is.
func TestGist(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"Opróżnij kosz Sii (4 maile)", "Opróżnij kosz Sii (24 maili)", true},
		{"Empty the trash (6 mails)", "Empty the trash (7 mails)", true},
		{"Opróżnij kosz Sii (35 maili; ostatni: kopia)", "Opróżnij kosz Sii (36 maili; ostatni: kopia)", true},
		{"Opróżnij kosz Sii (28 maili)", "Opróżnij kosz Sii (35 maili; ostatni: kopia)", false},
		{"Opróżnij kosz Sii (2 maile: kopie)", "Opróżnij kosz Sii (3 maile: kopie + poprawka)", false},
		{"Renew hosting (100 USD/month)", "Renew hosting (200 USD/month)", false},
		{"Review 3 PRs", "Review 3 issues", false},
		{"Review 3 contracts", "Review 3 configs", false},
		{"Review (3 contracts)", "Review (3 configs)", false},
		{"Pay 50 EUR", "Pay 500 EUR", false},
		{"Termin (30 listopada)", "Termin (28 listopada)", false},
		{"Due (30 November)", "Due (28 November)", false},
		{"Due (30 Nov)", "Due (28 Nov)", false},
		{"Termin (30 lis)", "Termin (28 lis)", false},
		{"Inbox (6 maili)", "Inbox (7 maili)", true},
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
		if got := Gist(tc.a, nil) == Gist(tc.b, nil); got != tc.same {
			t.Errorf("❌ same gist %q, %q = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
	if Gist("Pick", []string{"A"}) == Gist("Pick", []string{"B"}) {
		t.Error("❌ other options are no news")
	}
}
