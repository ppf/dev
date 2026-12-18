package agent

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTyped(t *testing.T) {
	dir := t.TempDir()
	state := func() (string, error) { return dir, nil }
	starts := filepath.Join(dir, "starts")
	files := func() []string {
		t.Helper()
		entries, err := os.ReadDir(starts)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}

	short := "echo " + strings.Repeat("x", TypedMax-len("echo "))
	typed, remove, err := Typed(func() (string, error) { return "", errors.New("no state") }, short)
	if err != nil || typed != short || remove() != nil || len(files()) != 0 {
		t.Fatalf("a line of %d bytes: typed %q, %v, files %q; want it as it is and no file", len(short), typed, err, files())
	}

	// One byte more than is typed as it is: the shell runs it itself, so the variable it sets stays
	long := "_typed=" + strings.Repeat("x", TypedMax-len("_typed=")+1)
	typed, remove, err = Typed(state, long)
	if err != nil || len(typed) > 200 || len(files()) != 1 {
		t.Fatalf("a line of %d bytes: typed %q, %v, files %q; want a short line and one file", len(long), typed, err, files())
	}
	file := filepath.Join(starts, files()[0])
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("start file: %v, %v; want mode 0600", info, err)
	}
	out, err := exec.Command("sh", "-c", typed+` && printf %s "$_typed"`).CombinedOutput()
	if err != nil || "_typed="+string(out) != long {
		t.Errorf("read by a shell: %.60q, %v; want the line run in that shell", out, err)
	}
	if len(files()) != 0 {
		t.Errorf("start files after the shell read one: %q, want none", files())
	}
	if err := remove(); err != nil {
		t.Errorf("remove after the shell's own: %v", err)
	}

	// Never typed: the caller's remove deletes it. A later start deletes one left over a day, and keeps a newer one
	if _, remove, err = Typed(state, long); err != nil || len(files()) != 1 || remove() != nil || len(files()) != 0 {
		t.Fatalf("an unread start file: %v, files %q; want it removed", err, files())
	}
	if _, _, err = Typed(state, long); err != nil {
		t.Fatal(err)
	}
	if _, _, err = Typed(state, long); err != nil || len(files()) != 2 {
		t.Fatalf("two starts: %v, files %q; want the first one's file kept", err, files())
	}
	old := files()
	stale := time.Now().Add(-typedStale - time.Minute)
	if err := os.Chtimes(filepath.Join(starts, old[0]), stale, stale); err != nil {
		t.Fatal(err)
	}
	// Another file kept there, however old, is not a start file
	for _, name := range []string{"diagnostic.log", "start-notes.sh"} {
		if err := os.WriteFile(filepath.Join(starts, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(starts, name), stale, stale); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err = Typed(state, long); err != nil || len(files()) != 4 || slices.Contains(files(), old[0]) || !slices.Contains(files(), old[1]) ||
		!slices.Contains(files(), "diagnostic.log") || !slices.Contains(files(), "start-notes.sh") {
		t.Errorf("after a start a day later: %v, files %q; want %q gone, %q and the two other files kept", err, files(), old[0], old[1])
	}
}

// A state directory so deep that the line naming the start file is itself too long to type: an error, and no file left.
func TestTypedDeepState(t *testing.T) {
	dir := t.TempDir()
	// Under the 1024 bytes a path has on macOS, the start file's name included
	for want := TypedMax - 30; len(dir) < want; {
		dir = filepath.Join(dir, strings.Repeat("d", max(1, min(200, want-len(dir)-1))))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Skip("no path this deep here:", err)
	}
	typed, _, err := Typed(func() (string, error) { return dir, nil }, strings.Repeat("x", TypedMax+1))
	if err == nil {
		t.Fatalf("typed a line of %d bytes, want an error at over %d", len(typed), TypedMax)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "starts")); len(entries) != 0 {
		t.Errorf("start files left after the error: %d, want none", len(entries))
	}
}
