package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
)

func TestCallInputs(t *testing.T) {
	dir := t.TempDir()
	policy := filepath.Join(dir, ".dev", "call")
	if err := os.MkdirAll(policy, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	private := filepath.Join(t.TempDir(), "details.md")
	skill := filepath.Join(policy, "SKILL.md")
	topics := filepath.Join(policy, "topics.toml")
	const rules = "Fictional rules\n"
	const details = "## Temat\ndemo\n\n## Rozmowa\nprivate-marker\n"
	read := func(file string) (string, error) { return callInput(dir, "demo", "codex", file) }
	deny := func(file string) {
		t.Helper()
		if _, err := read(file); err == nil || strings.Contains(err.Error(), "private-marker") {
			t.Fatalf("expected safe refusal, got %v", err)
		}
	}
	deny("")
	write(skill, rules)
	deny("")
	for _, bad := range []string{"", "[demo]", "demo = 5", "demo = []", "demo = [\"claude\"]", "other = [\"codex\"]", "demo = [\"codex\"]\nother = [\"bogus\"]", "demo = [\"codex\",", "demo = [\"codex\"]\n[a]\nx=[]"} {
		write(topics, bad)
		deny("")
	}
	write(topics, "demo = [\"codex\"]")
	deny(private)
	deny(dir)
	write(filepath.Join(dir, "details"), details)
	deny(filepath.Join(dir, "details"))
	for _, bad := range []string{"", "Temat: wrong", "Temat: demo\nTemat: wrong", "private-marker", "Temat: demo\n\x1b[201~\r", "Temat: demo\n\xff"} {
		write(private, bad)
		deny(private)
	}
	for _, good := range []string{details, "Temat: demo\n", "**Temat:** demo\n", "# Temat: demo\r\n"} {
		write(private, good)
		if got, err := read(private); err != nil || got != rules+"\n\n"+good {
			t.Fatalf("rules or details changed: %v", err)
		}
	}
	if got, err := read(""); err != nil || !strings.HasSuffix(got, "Brak szczegółów rozmowy") {
		t.Fatalf("missing details: %v", err)
	}
	write(skill, " \n")
	deny("")
	write(skill, rules)
	deny(filepath.Dir(private) + "/missing/../details.md")
	t.Run("project behind a link", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(dir, "details"), details)
		if _, err := callInput(link, "demo", "codex", filepath.Join(dir, "details")); err == nil {
			t.Error("accepted a brief inside the project reached through a link")
		}
	})
	t.Run("logical working directory", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(dir, alias); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		t.Setenv("PWD", alias)
		if _, err := read("details"); err == nil {
			t.Error("accepted a relative in-project brief")
		}
	})
	if err := os.Rename(skill, skill+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, skill); err != nil {
		t.Fatal(err)
	}
	deny("")
}

func TestCallQuota(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		pool       string
		left       float64
		deny, warn bool
	}{
		{"codex", 0, true, false}, {"codex", 0.01, false, true}, {"codex", 10, false, true}, {"codex", 10.01, false, false}, {"agy-gemini", 9, false, true}, {"agy-gemini", 11, false, false}, {"claude", 1, false, true}, {"claude", 0, true, false},
	} {
		q := &selector.QuotaSnapshot{Pools: map[string]selector.PoolQuota{tc.pool: {Known: true, RemainingPct: tc.left}}}
		warn, err := callQuota(q, tc.pool, now)
		if (err != nil) != tc.deny || warn != tc.warn {
			t.Errorf("%+v: %v %v", tc, warn, err)
		}
	}
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	q := &selector.QuotaSnapshot{Pools: map[string]selector.PoolQuota{"codex": {Known: true, ResetAt: &past, Week: &selector.Window{ResetAt: &future}}}}
	if _, err := callQuota(q, "codex", now); err == nil {
		t.Error("exhausted week after five-hour reset")
	}
}

func TestCallFlags(t *testing.T) {
	for _, args := range [][]string{{}, {"--agent", "claude"}, {"--topic", "demo"}, {"--topic", "demo", "--agent", "other"}, {"--agent", "codex", "--topic", "demo", "--override", "yes"}, {"--agent", "agy", "--topic", "demo", "--details="}} {
		_, _, err := execute(t, "", append([]string{"call", "demo"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "--") {
			t.Errorf("%v: expected flag refusal, got %v", args, err)
		}
	}
}

func TestCallLockTimeout(t *testing.T) {
	dir := t.TempDir()
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := openCall(tmux.New(), dir, open.Options{}, io.Discard, time.Millisecond); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected worktree lock timeout, got %v", err)
	}
}
