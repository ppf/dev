package agent

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if err := os.Unsetenv("DEV_PROOF"); err != nil {
		panic(err)
	}
	for _, k := range ToolMarkers {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
