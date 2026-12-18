package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRemoteMergedKeepsCheckoutUntouched(t *testing.T) {
	root := newRepo(t, "", "")
	clone := filepath.Join(filepath.Dir(root), "clone")
	git(t, root, "clone", "-q", root, clone)
	head := git(t, clone, "rev-parse", "HEAD")
	git(t, root, "commit", "-qm", "new remote tip", "--allow-empty")
	tip := git(t, root, "rev-parse", "HEAD")
	branch, merged, err := RemoteMerged(clone, head)
	if err != nil || !merged || branch != "main" {
		t.Fatalf("branch %q merged %v err %v", branch, merged, err)
	}
	if git(t, clone, "rev-parse", "origin/main") != head || exists(filepath.Join(clone, ".git", "FETCH_HEAD")) {
		t.Fatal("fetch changed refs or FETCH_HEAD")
	}
	if _, err := gitOutput(clone, "cat-file", "-e", tip); err == nil {
		t.Fatal("remote tip left in checkout")
	}
}

// A git that never answers fails its query: the close list's check goes on to "check failed".
func TestHungGitFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitLimit = 100 * time.Millisecond
	t.Cleanup(func() { gitLimit = time.Minute })
	start := time.Now()
	if _, err := Head(dir); err == nil {
		t.Error("Head answered")
	}
	if _, err := GitDirs(dir); err == nil {
		t.Error("GitDirs answered")
	}
	if _, err := Ignored(dir, "RESULT.md"); err == nil {
		t.Error("Ignored answered")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("waited %s for a hung git", took)
	}
}

// A fetch that never ends fails FetchDefault: a close waiting on it is refused, not held.
func TestHungFetchFails(t *testing.T) {
	root := newRepo(t, "", "")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \" $* \" in *\" fetch \"*) exec sleep 60 ;; esac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	fetchLimit = 100 * time.Millisecond
	t.Cleanup(func() { fetchLimit = 2 * time.Minute })
	start := time.Now()
	if _, origin, err := FetchDefault(root); err == nil || !origin || !strings.Contains(err.Error(), "git fetch origin") {
		t.Errorf("FetchDefault: origin %v, %v", origin, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("waited %s for a hung fetch", took)
	}
}
