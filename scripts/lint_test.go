package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLintUsesPinnedModule(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cmd := exec.Command("./scripts/lint.sh")
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("lint did not propagate the Go command's failure: %v\n%s", err, out)
	}
	pin, err := os.ReadFile("../.golangci-lint-version")
	if err != nil {
		t.Fatal(err)
	}
	want := "run\ngithub.com/golangci/golangci-lint/v2/cmd/golangci-lint@" + strings.TrimSpace(string(pin)) + "\nrun\n"
	if string(out) != want {
		t.Errorf("go arguments = %q, want %q", out, want)
	}
}
