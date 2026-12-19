package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestCodexManagerReady(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	if err := os.Mkdir(filepath.Join(dir, "dev"), 0700); err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"session_id":"same"}`)

	start := func() managerContext {
		t.Helper()
		g, err := managerGate("launch", "SessionStart", input)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := g.ready.Close(); err != nil {
				t.Error(err)
			}
		})
		return g
	}
	check := func(want bool) {
		t.Helper()
		_, err := managerGate("launch", "UserPromptSubmit", input)
		if (err == nil) != want {
			t.Fatalf("want ready %t, got %v", want, err)
		}
	}
	check(false)
	publish := func(g managerContext) {
		t.Helper()
		if _, err := io.WriteString(g.ready, g.thread+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	old := start()
	latest := start()
	publish(old)
	check(false)
	publish(latest)
	check(true)
	if _, err := managerGate("other", "UserPromptSubmit", input); err == nil {
		t.Fatal("different launch accepted")
	}
}

func TestCodexManagerMalformed(t *testing.T) {
	t.Setenv("DEV_CODEX_MANAGER", "launch")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, src := range []io.Reader{strings.NewReader("{"), iotest.ErrReader(io.ErrUnexpectedEOF)} {
		cmd := newStateCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetIn(src)
		cmd.SetArgs([]string{"--codex", "idle"})
		if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), `"continue":false`) {
			t.Errorf("malformed input allowed %s %v", out.String(), err)
		}
	}
}
