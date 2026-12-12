package rules

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func kindProposal(kindText string) KindProposal {
	return KindProposal{
		Kind:       "ci_retry",
		KindText:   kindText,
		RuleScope:  "alpha",
		RuleNumber: 10,
		RuleText:   validRuleText("ci_retry", "Auto-retry CI", "Powtarza CI po timeout."),
		Evidence: &EvidenceSummary{
			Total:       5,
			UserAnswers: 5,
			Refs:        []string{"alpha:1", "alpha:2", "alpha:3", "alpha:4", "alpha:5"},
		},
	}
}

func TestNewKindNeverOverwritesUnapprovedFile(t *testing.T) {
	proposed := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
	for _, tt := range []struct{ name, filename, text string }{
		{"valid file", "ci_retry.md", validKindText("ci_retry", "alpha", "Moje ponowienia", "Napisane ręcznie.")},
		{"unparsable file", "ci_retry.md", "moje notatki\n"},
		{"name in another case", "CI_Retry.md", "moje notatki\n"},
		{"extension in another case", "ci_retry.MD", "moje notatki\n"},
		{"the proposed text, name in another case", "CI_Retry.md", proposed},
		{"the proposed text, extension in another case", "ci_retry.MD", proposed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantRefusal := func(step string, err error, path string) {
				t.Helper()
				target := filepath.Join(filepath.Dir(path), "ci_retry.md")
				if !errors.Is(err, ErrKindFileExists) || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), "move it away") {
					t.Errorf("%s = %v, want ErrKindFileExists naming %s and the way out", step, err, target)
				}
				if got, rerr := os.ReadFile(path); rerr != nil || string(got) != tt.text {
					t.Errorf("file after %s = %q, %v, want it untouched", step, got, rerr)
				}
			}

			store := newTestStore(t)
			path := writeKindFile(t, store.Dir, tt.filename, tt.text)
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), "ci_retry.md")); errors.Is(err, os.ErrNotExist) {
				t.Skip("case-sensitive file system: a different file")
			}
			_, err := store.ProposeKind(kindProposal(proposed))
			wantRefusal("ProposeKind", err, path)

			store = newTestStore(t)
			prop, err := store.ProposeKind(kindProposal(proposed))
			if err != nil {
				t.Fatal(err)
			}
			path = writeKindFile(t, store.Dir, tt.filename, tt.text)
			_, err = store.ApproveKind("ci_retry", prop.KindSHA256, "cli")
			wantRefusal("ApproveKind", err, path)

			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
				t.Errorf("ApproveKind once the file is away: %v", err)
			}
		})
	}
}

func TestDisabledKindWithFileCanBeProposedAgain(t *testing.T) {
	store, now := newClockStore(t)
	activeKindRule(t, store, now)
	*now = now.Add(time.Minute)
	if _, _, err := store.DisableKind("ci_retry", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ProposeKind(kindProposal(validKindText("ci_retry", "alpha", "Ponowienie CI", "Nowy zakres."))); err != nil {
		t.Fatalf("ProposeKind for a disabled kind: %v", err)
	}
}
