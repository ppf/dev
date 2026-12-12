package todo

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDailyRuleCapCountsOtherProjectsPendingSettles(t *testing.T) {
	noHandOn := func(Item) bool { return false }
	opts := []string{"Retry (Recommended)", "Debug"}
	for _, kind := range []string{"ci_retry", "draft"} {
		t.Run(kind, func(t *testing.T) {
			alpha, enable := botProjectFixture(t, "alpha")
			enable(false)
			beta, ok := alpha.siblingStore("beta")
			if !ok {
				t.Fatal("no sibling store")
			}
			rs, rulesDir := setupRulesStore(t)
			now := time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local)
			alpha, beta = alpha.WithRulesStore(rs), beta.WithRulesStore(rs)
			if kind == "ci_retry" {
				writeAndApproveKind(t, rs, rulesDir, kind, "_all", true)
			}
			writeAndApproveRule(t, rs, rulesDir, "_all", "10.md", sampleDraftRuleText(kind), true)

			n := 0
			settle := func(add, settler Store) error {
				t.Helper()
				n++
				q := fmt.Sprintf("Retry #%d?", n)
				at := now.Add(time.Duration(n) * time.Minute)
				id, err := add.WithJournalActor("boss:"+add.Boss(), "cli").Add(Item{Text: q, Options: opts, Type: kind}, at)
				if err != nil {
					t.Fatal(err)
				}
				_, err = settler.SettleWithRule(id, q, "Retry", testReason("rule 10"), 10, noHandOn, at.Add(time.Second))
				return err
			}
			for range 4 {
				if err := settle(alpha, alpha); err != nil {
					t.Fatal(err)
				}
			}

			// Alpha's fifth commits to its list, but its journal append fails.
			down := alpha.WithFault(func(phase string) error {
				if phase == "append" {
					return errors.New("append down")
				}
				return nil
			})
			if err := settle(alpha, down); err != nil {
				t.Fatalf("fifth settle: %v", err)
			}
			f, err := alpha.read()
			if err != nil {
				t.Fatal(err)
			}
			if len(f.OpenBot.Pending)+len(f.OpenBot.Unnumbered) == 0 {
				t.Fatal("alpha's fifth settle is not pending: the test proves nothing")
			}

			if err := settle(beta, beta); err == nil || !strings.Contains(err.Error(), "daily limit of 5") {
				t.Fatalf("beta's settle, the sixth today = %v, want the daily limit", err)
			}

			// Published later, the row counts once.
			if _, err := alpha.ReadJournalReadOnly(now.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			bf, err := beta.read()
			if err != nil {
				t.Fatal(err)
			}
			if got, err := beta.countDailyRuleDecisions(&bf, kind, now); err != nil || got != 5 {
				t.Fatalf("count after alpha's recovery = %d, %v, want 5", got, err)
			}
		})
	}
}

func TestDailyRuleCapCountsPublishedButUnacknowledgedSettleOnce(t *testing.T) {
	alpha, enable := botProjectFixture(t, "alpha")
	enable(false)
	beta, _ := alpha.siblingStore("beta")
	rs, rulesDir := setupRulesStore(t)
	alpha = alpha.WithRulesStore(rs)
	writeAndApproveRule(t, rs, rulesDir, "_all", "10.md", sampleDraftRuleText("draft"), true)
	now := time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local)
	id, err := alpha.WithJournalActor("boss:"+alpha.Boss(), "cli").Add(Item{Text: "Draft?", Options: []string{"Save (Recommended)", "Ask"}, Type: "draft"}, now)
	if err != nil {
		t.Fatal(err)
	}
	unacked := alpha.WithFault(func(phase string) error {
		if phase == "ack" {
			return errors.New("ack down")
		}
		return nil
	})
	if _, err := unacked.SettleWithRule(id, "Draft?", "Save", testReason("rule 10"), 10, func(Item) bool { return false }, now); err != nil {
		t.Fatal(err)
	}
	f, err := alpha.read()
	if err != nil || len(f.OpenBot.Pending) == 0 {
		t.Fatalf("alpha's settle is not pending (%v): the test proves nothing", err)
	}
	if got, err := beta.countDailyRuleDecisions(nil, "draft", now); err != nil || got != 1 {
		t.Fatalf("count = %d, %v, want 1", got, err)
	}

	// Another project's unreadable list may hide a settle: the rule stays off.
	if err := os.WriteFile(alpha.path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := beta.countDailyRuleDecisions(nil, "draft", now); err == nil {
		t.Fatal("counted past an unreadable list")
	}
}
