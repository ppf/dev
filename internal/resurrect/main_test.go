package resurrect

import (
	"os"
	"syscall"
	"testing"
)

func TestMain(m *testing.M) {
	// This package cannot import cmd. Forward the coordinator's self-invocation to the fixture build.
	if len(os.Args) == 3 && os.Args[1] == "manager" && os.Args[2] == "check-profile" {
		panic(syscall.Exec(os.Getenv("DEV_TEST_BINARY"), os.Args, os.Environ()))
	}
	if err := os.Unsetenv("DEV_PROOF"); err != nil {
		panic(err)
	}
	dir, err := os.MkdirTemp("", "resurrect-config-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", dir); err != nil {
		panic(err)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		panic(err)
	}
	os.Exit(code)
}
