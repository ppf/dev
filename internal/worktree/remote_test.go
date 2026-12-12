package worktree

import (
	"path/filepath"
	"testing"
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
