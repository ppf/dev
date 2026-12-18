package herd

import (
	"fmt"
	"os"
	"testing"
)

// Coordinator starts read global rules and write prompts, both under disposable directories.
func TestMain(m *testing.M) {
	if err := os.Unsetenv("DEV_PROOF"); err != nil {
		panic(err)
	}
	dir, err := os.MkdirTemp("", "herd-state-")
	if err == nil {
		err = os.Setenv("XDG_STATE_HOME", dir)
	}
	if err == nil {
		err = os.Setenv("XDG_CONFIG_HOME", dir+"/config")
	}
	if err != nil {
		panic(err)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}

func TestCoordinatorConfigIsolated(t *testing.T) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir == "" || dir != os.Getenv("XDG_STATE_HOME")+"/config" {
		t.Fatal("coordinator tests need a private config directory")
	}
}
