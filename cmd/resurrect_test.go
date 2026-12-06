package cmd

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/tmux"
)

// A failed kill still turns exit-empty back on, else an empty server would stay up.
func TestCloseLast(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no save.sh
	var calls []string
	boom := errors.New("boom")
	err := closeLast(tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "kill-session" {
			return "", boom
		}
		return "", nil
	}), "a")
	if want := []string{"kill-session -t =a:", "set-option -g exit-empty on"}; !errors.Is(err, boom) || !slices.Equal(calls, want) {
		t.Errorf("closeLast = %v, calls %q; want the kill's error and %q", err, calls, want)
	}
}
