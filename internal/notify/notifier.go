package notify

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const notifier = "terminal-notifier"

// underTest is set at link time (-X) in the dev binaries tests build: testing.Testing is false there.
var underTest string

// Notifier is terminal-notifier in PATH. A test, or a dev binary one built, only gets a stand-in from a temporary
// directory: the user's real one counts as not installed there.
func Notifier() (string, error) {
	bin, err := exec.LookPath(notifier)
	if err == nil && (testing.Testing() || underTest != "") && !temporary(bin) {
		return "", &exec.Error{Name: notifier, Err: exec.ErrNotFound}
	}
	return bin, err
}

func temporary(path string) bool {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, dir := range []string{os.TempDir(), "/tmp"} {
		if dir, err := filepath.EvalSymlinks(dir); err == nil && strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}
