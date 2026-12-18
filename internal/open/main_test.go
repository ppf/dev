package open

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if err := os.Unsetenv("DEV_PROOF"); err != nil {
		panic(err)
	}
	dir, err := os.MkdirTemp("", "open-config-")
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
