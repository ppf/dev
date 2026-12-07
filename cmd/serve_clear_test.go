package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/sidebar"
)

// Answers pass again from the proof on, messages once the clear ended; an unreadable status refuses nothing.
func TestClearRuns(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	lock, err := bossclear.Lock(sidebar.Manager)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	dir, err := bossclear.Dir(sidebar.Manager)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		status           string
		answers, message bool // refused
	}{
		{`{"state":"running","step":"save"}`, true, true},
		{`{"state":"running","step":"clear"}`, true, true},
		{`{"state":"running","step":"proof"}`, false, true},
		{`{"state":"passed","step":"proof"}`, false, false},
		{``, false, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(tt.status), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := clearRuns("no", bossclear.StepProof); (err != nil) != tt.answers {
			t.Errorf("%s: an answer = %v", tt.status, err)
		}
		if err := clearRuns("no", ""); (err != nil) != tt.message {
			t.Errorf("%s: a message = %v", tt.status, err)
		}
	}
}
