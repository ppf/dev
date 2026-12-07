package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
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

// Only a change whose note goes to the manager is refused: not a desktop boss's, nor a running boss's.
func TestClearTold(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	lock, err := bossclear.Lock(sidebar.Manager)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := bossclear.Begin(bossclear.Boss{Pane: bossclear.Pane{Session: sidebar.Manager}}, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		if strings.Contains(strings.Join(args, " "), "boss-closed") {
			return "", errors.New("no session")
		}
		return "", nil
	})
	for boss, want := range map[string]bool{"manager": true, "boss-closed": true, "boss-app": false, "local_abc": false} {
		if err := clearTold(c, boss); (err != nil) != want {
			t.Errorf("%s: %v, want refused %v", boss, err, want)
		}
	}
	dir, err := bossclear.Dir(sidebar.Manager)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"state":"running","step":"proof"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if clearTold(c, "manager") == nil || clearTold(c, "boss-closed") != nil {
		t.Error("during the proof: want the manager's own list refused, a closed boss's not")
	}
}
