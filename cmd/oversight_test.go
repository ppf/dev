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
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/oversight"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// A used-up pool starts no round, its week's figure at hand or not (that lowers the pick's effort, so it differs from
// the skipped option); a low one does.
func TestOversightPickNeedsQuota(t *testing.T) {
	now := time.Now()
	quota := func(pct float64) *selector.QuotaSnapshot {
		return &selector.QuotaSnapshot{FetchedAt: now, Pools: map[string]selector.PoolQuota{
			"claude": {Known: true, RemainingPct: pct, At: now, Week: &selector.Window{RemainingPct: pct, At: now}}}}
	}
	if pick, err := oversightPick(selectorContext{quota: quota(0)}); err == nil || !strings.Contains(err.Error(), "limit is used up") {
		t.Errorf("at 0%%: %v, %v; want a refusal", pick, err)
	}
	if pick, err := oversightPick(selectorContext{quota: quota(3)}); err != nil || pick.Model != "sonnet" {
		t.Errorf("at 3%%: %v, %v; want Claude Sonnet", pick, err)
	}
	if _, err := oversightPick(selectorContext{quota: quota(80), projectsPath: "/private/projects.toml", models: map[string][]string{"claude": {"opus"}, "codex": {"x"}, "agy": {"x"}}}); err == nil || strings.Contains(err.Error(), "/private") {
		t.Errorf("no model allowed: %v; want a refusal without the path", err)
	}
	pick, err := oversightPick(selectorContext{quota: quota(80)})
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
	f, err := oversight.NewFilter([]string{"secretproj"}, "\\bJan Testowy\\b\n^Ala Nowa$")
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
		{ID: 4, Text: "Third", Details: strings.Repeat("a ", 345) + "Jan Testowy"}, // the cut would split the name
		{ID: 5, Text: "Ala Nowa"},                                                  // matches whole only before its number is put in front
	}}
	f := oversightFilter(t)
	open, rows, titles, err := oversightRows(list, f)
	if err != nil || len(open) != 4 {
		t.Fatalf("open = %+v, %v", open, err)
	}
	for name, r := range map[string][]oversight.Row{"rows": rows, "titles": titles} {
		text, kept, lost := oversight.Rows(r, 2500, 10_000)
		if strings.Contains(text, "Plain title") || kept != 1 || lost[oversight.ByProject].Units != 1 || lost[oversight.ByDeny].Units != 2 {
			t.Errorf("%s: kept %d, lost %v:\n%s", name, kept, lost, text)
		}
	}
	if !strings.Contains(rows[1].Text, " [cut]") {
		t.Errorf("details aren't cut: %s", rows[1].Text)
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
		"memory/_global/AGENTS.md":          "global rule\n\nsecretproj rule",
		"manager/CLAUDE.md":                 "manager rule",
		"decisions/_all/3.md":               "rule three",
		"decisions/_all/secretproj-rule.md": "unnamed inside",
		"memory/dev/jan-testowy.md":         "a wish",
		"memory/dev/secretproj.md":          "unnamed inside",
		"memory/dev/plain.md":               "plain",
		"memory/dev/said.md":                "unnamed inside, as Jan Testowy said",
		"memory/dev/other.md":               "unnamed inside, for secretproj",
		"memory/dev/MEMORY.md":              "index",
	})
	if err := os.Symlink(filepath.Join(memory, "dev", "secretproj.md"), filepath.Join(memory, "dev", "link.md")); err != nil {
		t.Fatal(err)
	}
	f := oversightFilter(t)
	rules, blocked, dropped, err := oversightRules(f)
	if err != nil || len(rules) != 3 || blocked.String() != "nazwa pliku, projekt zastrzeżony 1 (nieczytane)" || dropped[oversight.ByProject].Units != 1 {
		t.Fatalf("rules = %+v, %v, %v, %v; want 3, 1 file and 1 paragraph left out", rules, blocked, dropped, err)
	}
	files, blocked, err := oversightMemory("dev", f)
	if err != nil || len(files) != 1 ||
		blocked.String() != "nazwa pliku, projekt zastrzeżony 2 (nieczytane), nazwa pliku, wzorzec nazw 1 (nieczytane), projekt zastrzeżony 1 (30 znaków), wzorzec nazw 1 (35 znaków)" {
		t.Fatalf("memory = %+v, %v, %v; want 1 and 5 left out", files, blocked, err)
	}
	for _, s := range append(rules, files...) {
		if strings.Contains(strings.ToLower(s.Label), "secretproj") || strings.Contains(s.Label, ".md") || strings.Contains(s.Text, "unnamed inside") {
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
	deny := filepath.Join(t.TempDir(), "deny.txt")
	writeFiles(t, filepath.Dir(deny), map[string]string{"deny.txt": "^Jan Testowy$\r\n"})
	cmd.SetArgs([]string{"jan-testowy", "--restricted", "another", "--deny", deny, "--dry-run"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "name is denied") || strings.Contains(err.Error(), "jan") {
		t.Errorf("err = %v, want a refusal without the name", err)
	}
}

// Restricting the project dev drops no rule for lying in dev's own folder; a round that is left without rules fails.
func TestOversightNeedsRules(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	memory, err := config.MemoryDir()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"memory/_global/AGENTS.md": "global rule", "manager/CLAUDE.md": "manager rule"}
	writeFiles(t, filepath.Dir(memory), files)
	f, err := oversight.NewFilter([]string{"dev"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if rules, _, _, err := oversightRules(f); err != nil || len(rules) != 2 {
		t.Errorf("rules = %+v, %v; want both", rules, err)
	}
	for name := range files {
		files[name] = "a rule of dev"
	}
	files["decisions/_all/3.md"] = "an optional rule, not enough"
	writeFiles(t, filepath.Dir(memory), files)
	if _, _, _, err := oversightRules(f); err == nil || !strings.Contains(err.Error(), "leaves nothing of") {
		t.Errorf("err = %v, want a round without rules refused", err)
	}
}

func TestOversightEventsCheckWholeEvent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Format(time.RFC3339)
	writeFiles(t, state, map[string]string{"openbot/dev/events.jsonl": `{"seq":0,"at":"` + at + `","type":"answer","item":3,"actor":"Ala Nowa","data":{}}
{"seq":1,"at":"` + at + `","type":"answer","item":1,"data":{"pick":"first\nJan Testowy"}}
{"seq":2,"at":"` + at + `","type":"answer","item":2,"data":{"pick":"token=\"` + "abcdef123456" + `\""}}
`})
	rows, err := oversightEvents("dev", oversightFilter(t), time.Now().Add(-time.Hour))
	if err != nil || len(rows) != 3 || rows[2].Why != oversight.ByDeny || rows[0].Why != oversight.BySecret || rows[1].Why != oversight.ByDeny {
		t.Errorf("rows = %+v, %v; want the secret and the name blocked", rows, err)
	}
}

// Every source of every role goes through the filter.
func TestOversightTasksFilterEverySource(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	memory, err := config.MemoryDir()
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Dir(memory), map[string]string{"memory/_global/AGENTS.md": "global rule", "manager/CLAUDE.md": "manager rule"})
	socket := filepath.Join(t.TempDir(), "tmux")
	old := todoTmux
	todoTmux = func() *tmux.Client {
		return tmux.NewFake(func([]string) (string, error) { return socket + "\n", nil })
	}
	t.Cleanup(func() { todoTmux = old })
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{inbox.TypedGo, "own"} {
		if err := store.Add(inbox.Handoff{Kind: kind, At: time.Now().Unix(), Boss: "boss-dev", Brief: "ask worktree " + kind}); err != nil {
			t.Fatal(err)
		}
	}
	f, err := oversight.NewFilter([]string{"secretproj"}, "worktree")
	if err != nil {
		t.Fatal(err)
	}
	sel := selectorContext{project: config.Project{Agents: []string{"worktree"}}}
	tasks, _, notes, err := oversightTasks("dev", sel, todo.List{}, f)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		for _, s := range task.Sources {
			if strings.Contains(strings.ToLower(s.Text), "worktree") {
				t.Errorf("%s reads the name in %q", task.Role, s.Label)
			}
		}
	}
	// Both hand-ons were there to be stopped
	if got := strings.Count(strings.Join(notes, "\n"), "przeczytano 0, pominięto: wzorzec nazw 1 "); got != 2 {
		t.Errorf("%d of 2 hand-ons counted:\n%s", got, strings.Join(notes, "\n"))
	}
}

// A dangling link fails the round without its target, and a name across the cut keeps the file out.
func TestOversightFilesErrorsAndCut(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	memory, err := config.MemoryDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(memory)
	writeFiles(t, root, map[string]string{"memory/_global/AGENTS.md": "global rule", "manager/CLAUDE.md": "manager rule",
		"decisions/_all/topsecretname.md": "rule", "memory/dev/topsecretname.md": "a wish", "memory/dev/cut.md": strings.Repeat("a ", 2996) + "Jan Testowy"})
	f := oversightFilter(t)
	rules, _, _, err := oversightRules(f)
	if err != nil || len(rules) != 3 {
		t.Fatalf("rules = %+v, %v", rules, err)
	}
	files, _, err := oversightMemory("dev", f)
	if err != nil || len(files) != 1 {
		t.Fatalf("memory = %+v, %v; want the cut file left out", files, err)
	}
	for _, s := range append(rules, files...) {
		if strings.Contains(s.Label, "topsecret") {
			t.Errorf("label %q holds the file's name", s.Label)
		}
	}
	for _, dir := range []string{"decisions/_all", "memory/dev"} {
		if err := os.Symlink(filepath.Join(root, "secretproj-none"), filepath.Join(root, dir, "gone.md")); err != nil {
			t.Fatal(err)
		}
	}
	_, _, _, rulesErr := oversightRules(f)
	_, _, memoryErr := oversightMemory("dev", f)
	for _, err := range []error{rulesErr, memoryErr} {
		if err == nil || strings.Contains(err.Error(), "secretproj") || strings.Contains(err.Error(), "gone") {
			t.Errorf("err = %v, want a failure without the link's target", err)
		}
	}
}
