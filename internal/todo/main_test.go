package todo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

// Every list's events go to the tally log in the state directory, whatever the list's own path: never the user's.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "dev-todo-state-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_STATE_HOME", dir); err != nil {
		panic(err)
	}
	for _, k := range agent.ToolMarkers {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		panic(err)
	}
	os.Exit(code)
}

func TestTallyPathIsScratch(t *testing.T) {
	path, err := tallyPath()
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(os.TempDir(), path); err != nil || !filepath.IsLocal(rel) {
		t.Errorf("tally log = %s, want it under %s", path, os.TempDir())
	}
}
