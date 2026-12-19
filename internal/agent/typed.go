package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// TypedMax is the longest line typed into a pane as it is. A shell still starting gets its input through the
// terminal's line buffer, which on macOS keeps 1023 bytes of a line and drops the rest, the Enter too.
const TypedMax = 1000

// typedStale is the age at which a start file no shell ever read is removed.
const typedStale = 24 * time.Hour

// Typed is what to type into a pane's shell to run line: line itself up to TypedMax, else a short line that reads
// a 0600 file in starts under the state directory (state is asked for it only then). The shell runs its text as if
// typed, so an alias applies, the agent stays the pane's command and ends with the pane (bash leaves a job started
// from a file it reads with "." running). The file removes itself first, and remove deletes one that was never typed.
// A state directory so deep that the short line is over TypedMax too is an error.
func Typed(state func() (string, error), line string) (typed string, remove func() error, err error) {
	if len(line) <= TypedMax {
		return line, func() error { return nil }, nil
	}
	stateDir, err := state()
	if err != nil {
		return "", nil, err
	}
	dir, err := filepath.Abs(filepath.Join(stateDir, "starts"))
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	removeStale(dir)
	f, err := os.CreateTemp(dir, "start-*.sh")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	remove = func() error {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	_, err = f.WriteString("command rm -f -- " + tmux.ShellJoin(path) + "\n" + line + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return "", nil, errors.Join(err, remove())
	}
	typed = `eval "$(command cat ` + tmux.ShellJoin(path) + `)"`
	if len(typed) > TypedMax {
		return "", nil, errors.Join(fmt.Errorf("the start file's path is too long to type (%d bytes, at most %d): %s", len(typed), TypedMax, path), remove())
	}
	return typed, remove, nil
}

// startFile is a name os.CreateTemp gives a start file.
var startFile = regexp.MustCompile(`^start-\d+\.sh$`)

// removeStale removes the start files in dir older than typedStale: their pane went away before its shell read them.
func removeStale(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !startFile.MatchString(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > typedStale {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
