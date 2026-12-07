package todo

import "testing"

// Asks about one decision, reworded, are similar; asks that share only a project or a date are not.
func TestSimilar(t *testing.T) {
	if Similar("Merge PR #377 into main now?", "Merge PR #378 into main now?") {
		t.Error("different PRs matched")
	}
	if !Similar("Merge PR #377 into main now?", "Merge PR #377 into main today?") {
		t.Error("same PR did not match")
	}
	for _, tc := range []struct {
		a, b    string
		similar bool
	}{
		{"Ewidencja listopad: podział 96 h moduł / 64 h reszta i format kol. I — OK?", "Ewidencja listopad: jak ustalić godziny modułu faktur (szkic 96 h z 160)?", true},
		{"Ewidencja listopad: jak ustalić godziny modułu faktur (szkic 96 h z 160)?", "Ewidencja XI: rekordy dają moduł 94 h (szkic 96) — CRM 4 h i format kol. I?", true},
		{"Appka LT: v0.9.2 diagramu (TEST=UAT, blokada FW) przed Cyber 4.12?", "Diagram LT v0.9.2 (PL i EN) — co z PDF przed Cyber 14:00?", true},
		{"Rebase PR #150 on main before the release?", "PR #150: rebase on main now or after the release?", true},
		{"Cyber 4.12 14:00: co pokazać — nasz v0.9.1 czy IcePanel?", "Appka LT: v0.9.2 diagramu (TEST=UAT, blokada FW) przed Cyber 4.12?", false},
		{"Ewidencja listopad: wysłać mail do Miernika?", "Ewidencja listopad: podział 96 h moduł / 64 h reszta i format kol. I — OK?", false},
		{"Merge PR #377 now?", "Merge PR #378 now?", false},
		{"PR #150: merge OK?", "PR #150: rebase OK?", false},
		{"Merge #148?", " merge  #148?", true},
		{"Cyber 4.12 14:00: co pokazać?", "Cyber 4.12 14:00: kto prowadzi?", false},
		{"Deploy v0.9.2 to eu-west-1?", "Deploy v0.9.2 on eu-west-1 now?", true},
		{"Rebase PR #150:main?", "Rebase PR #150: main?", true},
		{"Which model for the review workers?", "Which model for the release workers?", false},
	} {
		if got := Similar(tc.a, tc.b); got != tc.similar {
			t.Errorf("Similar(%q, %q) = %v, want %v (%v / %v)", tc.a, tc.b, got, tc.similar, topicWords(tc.a), topicWords(tc.b))
		}
	}
}
