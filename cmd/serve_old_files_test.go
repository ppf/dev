package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCleanState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	topic := filepath.Join(home, "state", "dev", "results", "dev-a")
	if err := os.MkdirAll(topic, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topic, "r.md"), []byte("secret text"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var log bytes.Buffer
	cleanState(ctx, time.Hour, func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }, &log)
	if _, err := os.Stat(topic); !os.IsNotExist(err) {
		t.Errorf("old topic stays: %v", err)
	}
	restore := newServeOldFilesCmd(time.Now)
	var restored bytes.Buffer
	restore.SetOut(&restored)
	restore.SetArgs([]string{"--restore", "results/dev-a"})
	if err := restore.Execute(); err != nil || restored.String() != "restored results/dev-a\n" {
		t.Errorf("restore %q %v", restored.String(), err)
	}
	if _, err := os.Stat(filepath.Join(topic, "r.md")); err != nil {
		t.Error(err)
	}
	unread := filepath.Join(home, "state", "dev", "todo")
	if err := os.WriteFile(filepath.Join(home, "state", "dev", "results", "dev-b"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", unread); err != nil {
		t.Fatal(err)
	}
	var warned bytes.Buffer
	cleanState(ctx, 0, func() time.Time { return time.Now().Add(31 * 24 * time.Hour) }, &warned)
	if got := warned.String(); !strings.HasPrefix(got, "⚠ dev serve: old files: old files stay: reading "+unread) {
		t.Errorf("warning %q", got)
	}
	if got := log.String(); !strings.HasPrefix(got, "dev serve: moved results/dev-a (11 B) to the trash, unchanged since ") || strings.Contains(got, "secret") {
		t.Errorf("log %q", got)
	}
}

func TestServeOldFilesRemovesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	path := filepath.Join(home, "dev", "design", "old.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newServeOldFilesCmd(func() time.Time { return time.Now().Add(31 * 24 * time.Hour) })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "design/old.md  1 B  unchanged since ") || !strings.HasSuffix(got, "\n1 to move to the trash, 1 B\n0 in the trash, 0 B\n") {
		t.Errorf("out %q", out.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}
