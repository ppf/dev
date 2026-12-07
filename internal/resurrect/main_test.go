package resurrect

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	if err := os.Unsetenv("DEV_PROOF"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
