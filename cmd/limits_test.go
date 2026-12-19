package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/selector"
)

// limitsPool is the named pool of dev limits --json, wherever it stands in the list.
func limitsPool(t *testing.T, pools []selector.PoolLimits, name string) selector.PoolLimits {
	t.Helper()
	for _, p := range pools {
		if p.Pool == name {
			return p
		}
	}
	t.Fatalf("no pool %q in %+v", name, pools)
	return selector.PoolLimits{}
}

func TestPrintLimits(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 17, 0, 0, time.Local)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	in := func(d time.Duration) *time.Time { return ago(-d) }
	pct := func(p float64) *float64 { return &p }
	var out bytes.Buffer
	if err := printLimits(&out, []selector.PoolLimits{
		{Name: "Claude", FiveHour: selector.Limit{State: selector.LimitNotReported},
			Week: selector.Limit{State: selector.LimitOK, RemainingPct: pct(46), ResetAt: in(80 * time.Hour), At: ago(3 * time.Minute), Source: "claude-statusline"}},
		{Name: "Codex", Out: true, OutUntil: in(3 * time.Hour), OutAt: *ago(time.Hour), OutSource: "selector.jsonl:rate_limit",
			FiveHour: selector.Limit{State: selector.LimitOut, RemainingPct: pct(0), ResetAt: in(3 * time.Hour), At: ago(time.Hour), Source: "selector.jsonl:rate_limit"},
			Week:     selector.Limit{State: selector.LimitLow, RemainingPct: pct(9.6), At: ago(72 * time.Hour), Source: "codex-live"}, Error: "no answer"},
		{Name: "Gemini", Out: true, OutUntil: in(time.Hour), FiveHour: selector.Limit{State: selector.LimitReset, ResetAt: ago(time.Hour), At: ago(0), Source: "agy-usage"},
			Week: selector.Limit{State: selector.LimitOut, RemainingPct: pct(0), At: ago(0), Source: "agy-usage"}},
		{Pool: "agy-claude", Name: "Claude/GPT (agy)", FiveHour: selector.Limit{State: selector.LimitOK, RemainingPct: pct(90), At: ago(0), Source: "agy-usage"},
			Week: selector.Limit{State: selector.LimitOK, RemainingPct: pct(80), At: ago(0), Source: "agy-usage"}},
		{Name: "Other", Out: true, OutAt: *ago(2 * time.Minute), OutSource: "selector.jsonl:rate_limit", FiveHour: selector.Limit{State: selector.LimitUnknown},
			Week: selector.Limit{State: selector.LimitLow, RemainingPct: pct(0.4), At: ago(0), Source: "agy-usage"}},
		{Name: "Off", FiveHour: selector.Limit{State: selector.LimitDisabled, At: ago(0), Source: "agy-usage"},
			Week: selector.Limit{State: selector.LimitOK, RemainingPct: pct(50), At: ago(0), Source: "agy-usage"}},
	}, now); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Claude|5h not reported by Claude now|week 46% left, resets Dec 10 17:17|status line 3m ago",
		"Codex|5h 0% left (out), resets 12:17|week 9% left (low)|5h: limit hit 1h ago; week: codex 3d ago; ⚠ no answer",
		"Gemini|5h reset at 08:17, no figure since|week 0% left (out)|agy usage just now",
		"Other|5h unknown|week <1% left (low)|agy usage just now; out, reset unknown (limit hit 2m ago)",
		"Off|5h no figure, disabled by agy|week 50% left|agy usage just now",
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(want) {
		t.Errorf("%d lines, want %d", len(lines), len(want))
	}
	for i, line := range lines {
		var cells []string
		for _, c := range strings.Split(line, "  ") {
			if c = strings.TrimSpace(c); c != "" {
				cells = append(cells, c)
			}
		}
		if got := strings.Join(cells, "|"); i >= len(want) || got != want[i] {
			t.Errorf("line %d = %q", i, got)
		}
	}
}

// The status line records Claude's limits and dev limits shows them, beside agy and Codex not answering.
func TestLimitsCommand(t *testing.T) {
	t.Setenv("TMUX_PANE", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	input := fmt.Sprintf(`{"rate_limits":{"seven_day":{"used_percentage":54,"resets_at":%d}}}`, time.Now().Add(80*time.Hour).Unix())
	if out, errOut, err := execute(t, input, "statusline"); err != nil || out != "" || errOut != "" {
		t.Fatalf("statusline = %q, %q, %v", out, errOut, err)
	}
	out, errOut, err := execute(t, "", "limits")
	if err != nil || !strings.Contains(out, "46% left") || strings.Count(out, "\n") != 3 || strings.Count(out, "⚠ agy usage failed: not found on PATH") != 1 || !strings.Contains(out, "Gemini (agy)") || strings.Contains(out, "Claude/GPT (agy)") || strings.Contains(out, "OpenCode") || errOut != "" {
		t.Errorf("limits = %q, %q, %v; want three lines, Claude's week at 46%% and Gemini (agy) without Claude/GPT (agy) or OpenCode", out, errOut, err)
	}
	out, _, err = execute(t, "", "limits", "--json")
	var pools []selector.PoolLimits
	if err != nil || json.Unmarshal([]byte(out), &pools) != nil || len(pools) != 5 {
		t.Fatalf("limits --json = %q, %v", out, err)
	}
	limitsPool(t, pools, "agy-claude")
	limitsPool(t, pools, "opencode")
	if c := limitsPool(t, pools, "claude"); c.FiveHour.State != selector.LimitNotReported || c.Week.State != selector.LimitOK || *c.Week.RemainingPct != 46 || c.Week.At == nil {
		t.Errorf("Claude = %+v", c)
	}
	if c := limitsPool(t, pools, "codex"); c.FiveHour.State != selector.LimitUnknown || c.Error == "" {
		t.Errorf("Codex = %+v; want unknown and why", c)
	}
}

// What agy itself says as it fails may hold account data.
func TestLimitsCommandHidesAgyStderr(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\necho me@example.com >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args      []string
		wantCount int
	}{
		{[]string{"limits"}, 1},
		{[]string{"limits", "--json"}, 2},
	} {
		out, errOut, err := execute(t, "", tc.args...)
		if err != nil || strings.Count(out, "agy usage failed") != tc.wantCount || strings.Contains(out+errOut, "example.com") {
			t.Errorf("%v = %q, %q, %v; want %d agy failures without its words", tc.args, out, errOut, err, tc.wantCount)
		}
	}
}

func TestStatuslineLimitsFailureStillRenders(t *testing.T) {
	t.Setenv("TMUX_PANE", "")
	file := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", file)
	input := fmt.Sprintf(`{"rate_limits":{"seven_day":{"used_percentage":54,"resets_at":%d}}}`, time.Now().Add(time.Hour).Unix())
	out, errOut, err := execute(t, input, "statusline", "--", "/bin/cat")
	if err != nil || out != input || !strings.Contains(errOut, "❌ dev statusline: ") {
		t.Errorf("statusline = %q, %q, %v; want the input passed through and the error on stderr", out, errOut, err)
	}
}

// The command reads again over a cache without windows, and goes by the configured threshold.
func TestLimitsCommandWiring(t *testing.T) {
	state, bin := t.TempDir(), t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", bin)
	reset := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	var usage strings.Builder
	for _, pool := range []string{"Gemini Models", "Claude and GPT models"} {
		fmt.Fprintf(&usage, "%s\tWeekly Limit Remaining\t30%%\t%s\n%s\tFive Hour Limit Remaining\t60%%\t%s\n", pool, reset, pool, reset)
	}
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\n/bin/cat <<'EOF'\n"+usage.String()+"EOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	cached := fmt.Sprintf(`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":70,"known":true},"agy-claude":{"remaining_pct":70,"known":true}}}`, time.Now().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(state, "dev", "quota-cache.json"), []byte(cached), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfig(t, "[selector]\nmin_remaining_pct = 50\n")
	out, errOut, err := execute(t, "", "limits")
	if err != nil || strings.Count(out, "30% left (low)") != 1 || strings.Count(out, "60% left,") != 1 || strings.Contains(out, "Claude/GPT (agy)") {
		t.Errorf("limits = %q, %q, %v; want Gemini (agy) read, the week low at 30%%, and Claude/GPT (agy) hidden", out, errOut, err)
	}
}

func TestLimitsCommandBothWindowsDisabled(t *testing.T) {
	state, bin := t.TempDir(), t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PATH", bin)
	usage := "Gemini Models\tWeekly Limit Remaining\tdisabled\t\nGemini Models\tFive Hour Limit Remaining\tdisabled\t\n" +
		"Claude and GPT models\tWeekly Limit Remaining\tdisabled\t\nClaude and GPT models\tFive Hour Limit Remaining\tdisabled\t\n"
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\n/bin/cat <<'EOF'\n"+usage+"EOF\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := execute(t, "", "limits")
	if err != nil || errOut != "" || !strings.Contains(out, "5h no figure, disabled by agy") || !strings.Contains(out, "week no figure, disabled by agy") || strings.Contains(out, "Claude/GPT (agy)") || strings.Contains(out, "agy usage's output can't be read") {
		t.Errorf("limits = %q, stderr = %q, err = %v; want both windows disabled without error and Claude/GPT (agy) hidden", out, errOut, err)
	}
	jsonOut, _, err := execute(t, "", "limits", "--json")
	var pools []selector.PoolLimits
	if err != nil || json.Unmarshal([]byte(jsonOut), &pools) != nil || len(pools) != 5 {
		t.Fatalf("limits --json = %q, %v", jsonOut, err)
	}
	if g := limitsPool(t, pools, "agy-gemini"); g.FiveHour.State != selector.LimitDisabled || g.Week.State != selector.LimitDisabled || g.Error != "" {
		t.Errorf("agy-gemini = %+v; want both windows disabled with no error", g)
	}
	if cl := limitsPool(t, pools, "agy-claude"); cl.FiveHour.State != selector.LimitDisabled || cl.Week.State != selector.LimitDisabled || cl.Error != "" {
		t.Errorf("agy-claude = %+v; want both windows disabled with no error", cl)
	}
}
