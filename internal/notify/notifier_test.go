package notify

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A test that sets no stand-in gets none, wherever the user's terminal-notifier is; only one in a temporary directory runs.
func TestNotifierUnderTest(t *testing.T) {
	bin := t.TempDir()
	path := filepath.Join(bin, notifier)
	t.Setenv("PATH", bin)
	if err := os.Symlink("/bin/sh", path); err != nil {
		t.Fatal(err)
	}
	if got, err := Notifier(); err == nil {
		t.Errorf("a notifier outside the temporary directories = %q; want not found", got)
	}
	if err := startNotifier([]string{"-c", "exit 0"}); err == nil {
		t.Error("startNotifier ran it")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := Notifier(); err != nil || got != path {
		t.Errorf("a stand-in = %q, %v; want %q", got, err, path)
	}
}

// Only Notifier looks terminal-notifier up: a lookup elsewhere would reach the real one from a test.
func TestNotifierOnlyLookup(t *testing.T) {
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == ".claude" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "notifier.go" {
			return nil
		}
		src, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(src), `"`+notifier+`"`) {
			t.Errorf("%s names %s: use notify.Notifier", path, notifier)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
