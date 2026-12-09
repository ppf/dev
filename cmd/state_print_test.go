package cmd

import (
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// A hook's notes are received only once printed, by a hook its agent listens to.
func TestPrintHook(t *testing.T) {
	for _, tt := range []struct {
		name  string
		out   io.Writer
		taken bool
		held  bool
	}{{"printed", io.Discard, true, false}, {"not printed", brokenPipe{}, true, true}, {"its state not recorded", io.Discard, false, true}} {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		sock := filepath.Join(dir, "sock")
		c := tmux.NewFake(func([]string) (string, error) { return tmux.FormatRow("$1", "100", "boss-app", "1", "", sock), nil })
		box, err := inbox.Open(sock, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		n := inbox.Answer(1, "Ship?", "Yes")
		n.Key += "\x00pending 1"
		if _, err := box.Add(n, time.Now()); err != nil {
			t.Fatal(err)
		}
		if bt, err := box.Take(); err != nil || len(bt.Notes) != 1 {
			t.Fatal(bt, err)
		}
		cmd := &cobra.Command{}
		cmd.SetOut(tt.out)
		cmd.SetErr(io.Discard)
		printHook(cmd, c, "%1", "{}", tt.taken)
		if held, err := box.Sent(); held != tt.held || err != nil {
			t.Errorf("%s: held %v, %v", tt.name, held, err)
		}
	}
}
