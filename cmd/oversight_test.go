package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/selector"
)

// A low pool lowers the pick's effort, so the skipped option and the pick differ: the round must still not start.
func TestOversightPickRespectsTheFloor(t *testing.T) {
	now := time.Now()
	quota := func(pct float64) *selector.QuotaSnapshot {
		return &selector.QuotaSnapshot{FetchedAt: now, Pools: map[string]selector.PoolQuota{
			"claude": {Known: true, RemainingPct: pct, At: now, Week: &selector.Window{RemainingPct: pct, At: now}}}}
	}
	if pick, err := oversightPick(selectorContext{quota: quota(3), minPct: 10}); err == nil || !strings.Contains(err.Error(), "limit is too low") {
		t.Errorf("at 3%%: %v, %v; want a refusal", pick, err)
	}
	pick, err := oversightPick(selectorContext{quota: quota(80), minPct: 10})
	if err != nil || pick.Agent != "claude" || pick.Model != "sonnet" {
		t.Errorf("at 80%%: %v, %v; want Claude Sonnet", pick, err)
	}
}

func TestOversightNeedsRestricted(t *testing.T) {
	cmd := newOversightCmd()
	cmd.SetArgs([]string{"dev"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "restricted") {
		t.Errorf("err = %v, want the missing --restricted", err)
	}
}
