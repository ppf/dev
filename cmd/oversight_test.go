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
	f, err := oversight.NewFilter([]string{"secretproj"}, []string{`Jan Testowy`})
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
		{ID: 2, Text: "Second", Details: strings.Repeat("b", 800)},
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
	if !strings.Contains(rows[1].Text, " [cut]") {
		t.Error("long details aren't cut")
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
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "core.hooksPath="}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	writeFiles(t, repo, map[string]string{"a.txt": "a"})
	git("add", "a.txt")
	git("commit", "-qm", "a")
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
		"memory/_global/AGENTS.md":          "global rule",
		"manager/CLAUDE.md":                 "manager rule",
		"decisions/_all/3.md":               "rule three",
		"decisions/_all/secretproj-rule.md": "unnamed inside",
		"memory/dev/jan-testowy.md":         "a wish",
		"memory/dev/secretproj.md":          "unnamed inside",
		"memory/dev/plain.md":               "plain",
		"memory/dev/MEMORY.md":              "index",
	})
	if err := os.Symlink(filepath.Join(memory, "dev", "secretproj.md"), filepath.Join(memory, "dev", "link.md")); err != nil {
		t.Fatal(err)
	}
	f := oversightFilter(t)
	rules, blocked, err := oversightRules(f)
	if err != nil || len(rules) != 3 || blocked != 1 {
		t.Fatalf("rules = %+v, %d, %v; want 3 and 1 left out", rules, blocked, err)
	}
	files, kept, blocked, err := oversightMemory("dev", f)
	if err != nil || kept != 2 || blocked != 2 {
		t.Fatalf("memory = %+v, %d, %d, %v; want 2 and 2 left out", files, kept, blocked, err)
	}
	for _, s := range append(rules, files...) {
		if strings.Contains(strings.ToLower(s.Label), "secretproj") || strings.Contains(s.Label, "testowy") || strings.Contains(s.Text, "unnamed inside") {
			t.Errorf("source %q: %q", s.Label, s.Text)
		}
	}
}
