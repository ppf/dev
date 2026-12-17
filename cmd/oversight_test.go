package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/oversight"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/todo"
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

func oversightFilter(t *testing.T) oversight.Filter {
	t.Helper()
	f, err := oversight.NewFilter([]string{"secretproj"}, []string{`\bJan Testowy\b`})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// What names a restricted project only past the cut keeps the item from every role, counted once.
func TestOversightRowsCheckWholeItem(t *testing.T) {
	list := todo.List{Items: []todo.Shown{
		{ID: 1, Text: "Plain title", Details: strings.Repeat("a ", 800) + "secretproj"},
		{ID: 2, Text: "Second", Details: "by\nJan Testowy " + strings.Repeat("b", 675) + " Jan Testowy " + strings.Repeat("c", 100)},
		{ID: 3, Text: "Ticked", Done: true},
	}}
	f := oversightFilter(t)
	open, rows, titles, err := oversightRows(list, f)
	if err != nil || len(open) != 2 {
		t.Fatalf("open = %+v, %v", open, err)
	}
	for name, r := range map[string][]oversight.Row{"rows": rows, "titles": titles} {
		text, kept, blocked, _ := f.Rows(r, 2500, 10_000)
		if strings.Contains(text, "Plain title") || kept != 1 || blocked != 1 {
			t.Errorf("%s: kept %d, blocked %d:\n%s", name, kept, blocked, text)
		}
	}
	if !strings.Contains(rows[1].Text, " [cut]") || strings.Contains(rows[1].Text, "Jan") {
		t.Errorf("details aren't cut, or hold a name: %s", rows[1].Text)
	}
}

func TestOversightItemsSeeEveryStoredField(t *testing.T) {
	stored := func(it todo.Shown) string {
		s, err := oversightItems(todo.List{Items: []todo.Shown{it}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	base := todo.Shown{ID: 1, Text: "a", Details: "one"}
	edited, read := base, base
	edited.Details = "two"
	read.Status, read.Now, read.PRState, read.Overdue = "working", "go test", "open", true
	if stored(base) == stored(edited) {
		t.Error("an edit of the details went unseen")
	}
	if stored(base) != stored(read) {
		t.Error("what dev works out at each read counts as a change")
	}
}

func TestOversightRepoSeesContent(t *testing.T) {
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	repo := newGitRepo(t)
	writeFiles(t, repo, map[string]string{"a.txt": "a"})
	for _, args := range [][]string{{"add", "a.txt"}, {"commit", "-qm", "a"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	var seen []string
	for _, files := range []map[string]string{{"a.txt": "one"}, {"a.txt": "two"}, {"new/b c.txt": "one"}, {"new/b c.txt": "two"}} {
		writeFiles(t, repo, files)
		s, err := oversightRepo(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(seen, s) {
			t.Errorf("after %v the repository looks unchanged", files)
		}
		seen = append(seen, s)
	}
}

// Rule and memory files whose name is restricted are neither read nor named; a masked name never shows.
func TestOversightFilesHideNames(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	memory, err := config.MemoryDir()
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Dir(memory), map[string]string{
		"memory/_global/AGENTS.md":          "global rule\n-----BEGIN " + "PRIVATE KEY-----\nunnamed inside\n-----END " + "PRIVATE KEY-----\nsecretproj rule",
		"manager/CLAUDE.md":                 "manager rule",
		"decisions/_all/3.md":               "rule three",
		"decisions/_all/secretproj-rule.md": "unnamed inside",
		"memory/dev/jan-testowy.md":         "a wish",
		"memory/dev/secretproj.md":          "unnamed inside",
		"memory/dev/plain.md":               "plain, as Jan Testowy said",
		"memory/dev/other.md":               "unnamed inside, for secretproj",
		"memory/dev/MEMORY.md":              "index",
	})
	if err := os.Symlink(filepath.Join(memory, "dev", "secretproj.md"), filepath.Join(memory, "dev", "link.md")); err != nil {
		t.Fatal(err)
	}
	f := oversightFilter(t)
	rules, blocked, dropped, err := oversightRules(f)
	if err != nil || len(rules) != 3 || blocked != 1 || dropped != 4 || rules[0].Text != "global rule\n\n\n\n" {
		t.Fatalf("rules = %+v, %d, %d, %v; want 3, 1 file and 4 lines left out", rules, blocked, dropped, err)
	}
	files, kept, blocked, err := oversightMemory("dev", f)
	if err != nil || kept != 2 || blocked != 3 {
		t.Fatalf("memory = %+v, %d, %d, %v; want 2 and 3 left out", files, kept, blocked, err)
	}
	for _, s := range append(rules, files...) {
		if strings.Contains(strings.ToLower(s.Label), "secretproj") || strings.Contains(s.Label, "testowy") || strings.Contains(s.Text, "unnamed inside") || strings.Contains(s.Text, "Testowy") {
			t.Errorf("source %q: %q", s.Label, s.Text)
		}
	}
}

func TestOversightRefusesRestrictedTarget(t *testing.T) {
	cmd := newOversightCmd()
	cmd.SetArgs([]string{"vitay", "--restricted", "another", "--dry-run"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "is restricted") {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestOversightEventsCheckWholeEvent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Format(time.RFC3339)
	writeFiles(t, state, map[string]string{"openbot/dev/events.jsonl": `{"seq":1,"at":"` + at + `","type":"answer","item":1,"data":{"pick":"first\nJan Testowy"}}
{"seq":2,"at":"` + at + `","type":"answer","item":2,"data":{"pick":"token=\"` + "abcdef123456" + `\""}}
`})
	rows, err := oversightEvents("dev", oversightFilter(t), time.Now().Add(-time.Hour))
	if err != nil || len(rows) != 2 || !rows[0].Blocked || rows[1].Blocked || strings.Contains(rows[1].Text, "Testowy") {
		t.Errorf("rows = %+v, %v; want the secret blocked and the name masked", rows, err)
	}
}
