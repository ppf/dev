package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/tmux"
)

// sandbox keeps the user's git config (hooks, signing) away from both the test helpers and the code under test.
func sandbox(t *testing.T) string {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "dev-test", "GIT_AUTHOR_EMAIL": "dev-test@example.com",
		"GIT_COMMITTER_NAME": "dev-test", "GIT_COMMITTER_EMAIL": "dev-test@example.com",
	} {
		t.Setenv(k, v)
	}
	// git reports realpaths (/private/var on macOS)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// newRepo creates a repo on main with a bare origin, committing .gitignore and .worktreeinclude.
func newRepo(t *testing.T, gitignore, include string) string {
	t.Helper()
	dir := sandbox(t)
	root, origin := filepath.Join(dir, "repo"), filepath.Join(dir, "origin.git")
	git(t, dir, "init", "-q", "-b", "main", root)
	git(t, dir, "init", "-q", "--bare", "-b", "main", origin)
	writeFile(t, filepath.Join(root, ".gitignore"), gitignore)
	writeFile(t, filepath.Join(root, ".worktreeinclude"), include)
	git(t, root, "add", ".gitignore", ".worktreeinclude")
	git(t, root, "commit", "-qm", "init")
	git(t, root, "remote", "add", "origin", origin)
	git(t, root, "push", "-q", "origin", "main")
	return root
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// failingRsync puts an rsync that always exits 1 first on PATH.
func failingRsync(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "rsync"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(dir, "rsync"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func collect(msgs *[]string) func(string) {
	return func(m string) { *msgs = append(*msgs, m) }
}

func TestEnsureWorktreeInclude(t *testing.T) {
	tests := []struct {
		name, gitignore, include string
		files                    []string
		nested                   string // ignored dir that is its own git repo
		copied, notCopied        []string
	}{
		{
			name:      "whole dir",
			gitignore: "vendor/\nbuild/\n", include: "vendor/\nnotes.txt\n",
			files:     []string{"vendor/pkg/a.go", "vendor/b.txt", "build/out.txt", "notes.txt"},
			copied:    []string{"vendor/pkg/a.go", "vendor/b.txt"},
			notCopied: []string{"build/out.txt", "notes.txt"},
		},
		{
			name:      "single file in ignored dir",
			gitignore: "config/\n", include: "config/local.env\n",
			files:     []string{"config/local.env", "config/other.env"},
			copied:    []string{"config/local.env"},
			notCopied: []string{"config/other.env"},
		},
		{
			name:      "nested git repo",
			gitignore: "libs/\n", include: "libs/inner/\n",
			nested: "libs/inner",
			copied: []string{"libs/inner/f.txt", "libs/inner/.git/HEAD"},
		},
		{
			// check-ignore exits 1 when nothing it's given is ignored; that is not a failure
			name:      "nothing ignored matches",
			gitignore: "build/\n", include: "notes.txt\n",
			files:     []string{"notes.txt", "build/out.txt"},
			notCopied: []string{"notes.txt", "build/out.txt"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRepo(t, tt.gitignore, tt.include)
			for _, f := range tt.files {
				writeFile(t, filepath.Join(root, f), f)
			}
			if tt.nested != "" {
				nested := filepath.Join(root, tt.nested)
				writeFile(t, filepath.Join(nested, "f.txt"), "nested")
				git(t, nested, "init", "-q")
				git(t, nested, "add", "f.txt")
				git(t, nested, "commit", "-qm", "nested")
			}

			var msgs []string
			wt, err := Ensure(root, "feat", collect(&msgs))
			if err != nil {
				t.Fatal(err)
			}
			if want := root + "/.claude/worktrees/feat"; wt != want {
				t.Fatalf("path = %q, want %q", wt, want)
			}
			if len(msgs) != 0 {
				t.Errorf("notices = %q, want none", msgs)
			}
			for _, f := range tt.copied {
				if !exists(filepath.Join(wt, f)) {
					t.Errorf("%s not copied", f)
				}
			}
			for _, f := range tt.notCopied {
				if exists(filepath.Join(wt, f)) {
					t.Errorf("%s copied", f)
				}
			}
		})
	}
}

func TestEnsureFailedCopy(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new branch removed"
		if existing {
			name = "existing branch kept"
		}
		t.Run(name, func(t *testing.T) {
			root := newRepo(t, "vendor/\n", "vendor/\n")
			writeFile(t, filepath.Join(root, "vendor/a.txt"), "a")
			if existing {
				git(t, root, "branch", "feat")
			}
			failingRsync(t)

			_, err := Ensure(root, "feat", func(string) {})
			wt := root + "/.claude/worktrees/feat"
			if want := "Copying .worktreeinclude files into " + wt + " failed — worktree removed"; err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if exists(wt) {
				t.Error("worktree dir left behind")
			}
			if strings.Contains(git(t, root, "worktree", "list", "--porcelain"), wt) {
				t.Error("worktree still registered")
			}
			branch := exec.Command("git", "-C", root, "show-ref", "--quiet", "--verify", "refs/heads/feat").Run() == nil
			if branch != existing {
				t.Errorf("branch feat present = %v, want %v", branch, existing)
			}
		})
	}
}

func TestEnsureReuseDoesNotCopyAgain(t *testing.T) {
	root := newRepo(t, "vendor/\n", "vendor/\n")
	writeFile(t, filepath.Join(root, "vendor/a.txt"), "a")
	first, err := Ensure(root, "feat", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "vendor/b.txt"), "b")
	failingRsync(t)

	var msgs []string
	second, err := Ensure(root, "feat", collect(&msgs))
	if err != nil || second != first {
		t.Fatalf("Ensure = %q, %v; want %q", second, err, first)
	}
	if len(msgs) != 0 {
		t.Errorf("notices = %q, want none", msgs)
	}
	if exists(filepath.Join(first, "vendor/b.txt")) {
		t.Error("reused worktree copied again")
	}
}

func TestEnsureBase(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, root string)
		want  func(t *testing.T, root string) string // commit the worktree must be on
		msgs  []string
	}{
		{
			name: "origin HEAD, not local HEAD",
			setup: func(t *testing.T, root string) {
				git(t, root, "commit", "-q", "--allow-empty", "-m", "local only")
			},
			want: func(t *testing.T, root string) string { return git(t, root, "rev-parse", "origin/main") },
		},
		{
			name: "no origin",
			setup: func(t *testing.T, root string) {
				git(t, root, "remote", "remove", "origin")
			},
			want: func(t *testing.T, root string) string { return git(t, root, "rev-parse", "HEAD") },
			msgs: []string{
				"⚠  Could not reach origin — branching from local refs",
				"⚠  No origin/HEAD — branching from current HEAD",
			},
		},
		{
			name: "unreachable origin falls back to local origin/HEAD",
			setup: func(t *testing.T, root string) {
				git(t, root, "remote", "set-head", "--auto", "origin")
				git(t, root, "commit", "-q", "--allow-empty", "-m", "local only")
				git(t, root, "remote", "set-url", "origin", filepath.Join(filepath.Dir(root), "missing.git"))
			},
			want: func(t *testing.T, root string) string { return git(t, root, "rev-parse", "origin/main") },
			msgs: []string{"⚠  Could not reach origin — branching from local refs"},
		},
		{
			name: "existing branch checked out as-is",
			setup: func(t *testing.T, root string) {
				git(t, root, "branch", "feat")
				git(t, root, "commit", "-q", "--allow-empty", "-m", "after feat")
				git(t, root, "push", "-q", "origin", "main")
			},
			want: func(t *testing.T, root string) string { return git(t, root, "rev-parse", "feat") },
			msgs: []string{"ℹ  Branch feat exists — checking it out as-is"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRepo(t, "", "")
			tt.setup(t, root)
			want := tt.want(t, root)

			var msgs []string
			wt, err := Ensure(root, "feat", collect(&msgs))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(msgs, tt.msgs) {
				t.Errorf("notices = %q, want %q", msgs, tt.msgs)
			}
			if got := git(t, wt, "rev-parse", "HEAD"); got != want {
				t.Errorf("worktree HEAD = %s, want %s", got, want)
			}
			if got := git(t, wt, "branch", "--show-current"); got != "feat" {
				t.Errorf("branch = %q, want feat", got)
			}
		})
	}
}

func TestEnsurePrunesDeletedWorktree(t *testing.T) {
	root := newRepo(t, "", "")
	wt, err := Ensure(root, "feat", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	var msgs []string
	if _, err := Ensure(root, "feat", collect(&msgs)); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(wt, ".gitignore")) {
		t.Error("worktree not recreated")
	}
	if want := []string{"ℹ  Branch feat exists — checking it out as-is"}; !slices.Equal(msgs, want) {
		t.Errorf("notices = %q, want %q", msgs, want)
	}
}

func TestEnsureErrors(t *testing.T) {
	dir := sandbox(t)
	if _, err := Ensure(dir, "feat", func(string) {}); err == nil || err.Error() != "Not a git repo: "+dir {
		t.Errorf("not a repo: err = %v", err)
	}

	root := newRepo(t, "", "")
	git(t, root, "remote", "remove", "origin")
	// a name git rejects as a branch makes worktree add fail
	_, err := Ensure(root, "bad..name", func(string) {})
	if want := "Failed to create worktree " + root + "/.claude/worktrees/bad..name from HEAD"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

func TestList(t *testing.T) {
	root := newRepo(t, "", "")
	for _, name := range []string{"feature/one", "plain"} {
		if _, err := Ensure(root, name, func(string) {}); err != nil {
			t.Fatal(err)
		}
	}
	git(t, root, "worktree", "add", "-q", filepath.Join(filepath.Dir(root), "elsewhere"))

	got, err := List(root)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"feature/one", "plain"}; !slices.Equal(got, want) {
		t.Errorf("List = %q, want %q", got, want)
	}
}

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"feature/one-2.x_y": "feature/one-2.x_y",
		"a b\tc":            "abc",
		"fix:bug~1^":        "fixbug1",
		"zażółć\xff":        "za",
		"":                  "",
	} {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSessionWorktree(t *testing.T) {
	root := newRepo(t, "", "")
	wt, err := Ensure(root, "feature/one", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(wt, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	if mainRoot, wtPath, ok := SessionWorktree(sub); !ok || mainRoot != root || wtPath != wt {
		t.Errorf("SessionWorktree(sub) = %q, %q, %v; want %q, %q, true", mainRoot, wtPath, ok, root, wt)
	}
	for _, p := range []string{root, filepath.Dir(root)} {
		if _, _, ok := SessionWorktree(p); ok {
			t.Errorf("SessionWorktree(%s) ok, want not a worktree", p)
		}
	}
}

func TestRemove(t *testing.T) {
	root := newRepo(t, "", "")
	wt, err := Ensure(root, "feat", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "dirty.txt"), "uncommitted")

	// The "server" is this test process, working in a subdirectory of wt
	sub := filepath.Join(wt, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	server := tmux.NewFake(func([]string) (string, error) { return strconv.Itoa(os.Getpid()), nil })
	if err := Remove(server, root, wt); err == nil || !strings.Contains(err.Error(), "the tmux server works in "+sub) || !exists(wt) {
		t.Errorf("Remove with the server inside = %v, want refused and kept", err)
	}
	// Given through a symlink: lsof reports the real path
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(wt), link); err != nil {
		t.Fatal(err)
	}
	if err := Remove(server, root, filepath.Join(link, filepath.Base(wt))); err == nil || !exists(wt) {
		t.Errorf("Remove through a symlink with the server inside = %v, want refused and kept", err)
	}
	// A sibling whose name starts with wt's isn't inside it
	sibling := wt + "-2"
	if err := os.Mkdir(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sibling)
	if err := ServerOutside(server, wt); err != nil {
		t.Errorf("server in sibling %s: %v, want allowed", sibling, err)
	}
	t.Chdir(wd)

	if err := Remove(server, root, wt); err != nil {
		t.Fatal(err)
	}
	if exists(wt) || strings.Contains(git(t, root, "worktree", "list", "--porcelain"), wt) {
		t.Error("worktree not removed")
	}
	if err := Remove(noServer(), root, wt); err == nil || !strings.Contains(err.Error(), "is not a working tree") {
		t.Errorf("second Remove err = %v, want git's message", err)
	}
}

func noServer() *tmux.Client {
	return tmux.NewFake(func([]string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running on /tmp/x", Err: errors.New("exit status 1")}
	})
}

func TestDirty(t *testing.T) {
	root := newRepo(t, "", "")
	for _, tt := range []struct {
		name  string
		setup func()
		want  bool
	}{
		{"clean", func() {}, false},
		{"untracked only", func() { writeFile(t, filepath.Join(root, "new.txt"), "x") }, false},
		{"staged", func() { git(t, root, "add", "new.txt") }, true},
		{"modified", func() {
			git(t, root, "rm", "-q", "--cached", "new.txt")
			writeFile(t, filepath.Join(root, ".gitignore"), "x")
		}, true},
	} {
		tt.setup()
		if got, err := Dirty(root); err != nil || got != tt.want {
			t.Errorf("%s: Dirty = %t, %v; want %t", tt.name, got, err, tt.want)
		}
	}
}

// commit commits a new file name in dir.
func commit(t *testing.T, dir, name string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), name)
	git(t, dir, "add", name)
	git(t, dir, "commit", "-qm", name)
}

func TestMerged(t *testing.T) {
	root := newRepo(t, "", "")
	wt, err := Ensure(root, "feat", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	merged := func(name string, want bool) {
		t.Helper()
		base, origin, err := FetchDefault(root)
		if err != nil || base != "origin/main" || !origin {
			t.Fatalf("FetchDefault = %q, %v, %v; want origin/main", base, origin, err)
		}
		if got, err := Merged(wt, base); err != nil || got != want {
			t.Errorf("%s: Merged = %t, %v; want %t", name, got, err, want)
		}
	}
	merged("fresh worktree", true)

	// The PR's branch is pushed, then gets one more commit merged without pushing it again: origin/feat
	// is stale, so git branch -d refuses, though everything is in origin/main
	commit(t, wt, "a.txt")
	git(t, wt, "push", "-q", "-u", "origin", "feat")
	commit(t, wt, "b.txt")
	merged("commits not in origin/main", false)
	other := filepath.Join(filepath.Dir(root), "other")
	git(t, root, "clone", "-q", filepath.Join(filepath.Dir(root), "origin.git"), other)
	git(t, other, "fetch", "-q", wt, "feat")
	git(t, other, "merge", "-q", "--no-ff", "-m", "merge", "FETCH_HEAD")
	git(t, other, "push", "-q", "origin", "main")
	if got, err := Merged(wt, "origin/main"); err != nil || got {
		t.Errorf("before the fetch: Merged = %t, %v; want false", got, err)
	}
	merged("merged on origin, upstream stale", true)
	if _, err := Merged(wt, "origin/nope"); err == nil {
		t.Error("Merged with an unknown ref: no error")
	}
	if err := Remove(noServer(), root, wt); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "branch", "-d", "feat").CombinedOutput(); err == nil {
		t.Errorf("git branch -d deleted feat despite its stale upstream: %s", out)
	}
	if err := DeleteBranch(root, "feat"); err != nil {
		t.Error(err)
	}
}

func TestBranch(t *testing.T) {
	root := newRepo(t, "", "")
	wt, err := Ensure(root, "feat", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Branch(wt); err != nil || got != "feat" {
		t.Errorf("Branch = %q, %v; want feat", got, err)
	}
	git(t, wt, "checkout", "-q", "--detach")
	if got, err := Branch(wt); err != nil || got != "" {
		t.Errorf("detached: Branch = %q, %v; want empty", got, err)
	}
	if err := DeleteBranch(root, "feat"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteBranch(root, "feat"); err == nil {
		t.Error("second DeleteBranch: no error")
	}
}

func TestArchiveUntracked(t *testing.T) {
	root := newRepo(t, "ignored.txt\n", "")
	writeFile(t, filepath.Join(root, "RESULT.md"), "result")
	writeFile(t, filepath.Join(root, "notes", "a.txt"), "a")
	writeFile(t, filepath.Join(root, "ignored.txt"), "ignored")
	if err := os.Chmod(filepath.Join(root, "notes", "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("RESULT.md", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "inner")
	git(t, root, "init", "-q", nested)
	writeFile(t, filepath.Join(nested, "f.txt"), "f")

	paths, err := Untracked(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"RESULT.md", "inner/", "link", "notes/a.txt"}; !slices.Equal(paths, want) {
		t.Fatalf("Untracked = %q, want %q", paths, want)
	}
	dir := filepath.Join(sandbox(t), "results", "s")
	if err := Archive(root, dir, paths); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"RESULT.md": "result", "notes/a.txt": "a", "inner/f.txt": "f", "link": "result"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if link, err := os.Readlink(filepath.Join(dir, "link")); err != nil || link != "RESULT.md" {
		t.Errorf("link -> %q, %v; want a symlink to RESULT.md", link, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "notes", "a.txt")); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("notes/a.txt mode = %v, %v; want 0755", info.Mode(), err)
	}
	if exists(filepath.Join(dir, "ignored.txt")) {
		t.Error("ignored file archived")
	}
	if err := Archive(root, dir, paths); err != nil {
		t.Errorf("second Archive: %v", err)
	}
}

func TestFetchDefaultNoOrigin(t *testing.T) {
	root := newRepo(t, "", "")
	git(t, root, "remote", "remove", "origin")
	git(t, root, "checkout", "-q", "-b", "trunk")
	if base, _, err := FetchDefault(root); err != nil || base != "trunk" {
		t.Errorf("FetchDefault = %q, %v; want trunk", base, err)
	}
	git(t, root, "remote", "add", "origin", filepath.Join(filepath.Dir(root), "missing.git"))
	if _, _, err := FetchDefault(root); err == nil || !strings.Contains(err.Error(), "git fetch origin") {
		t.Errorf("unreachable origin: FetchDefault err = %v; want the fetch's error", err)
	}
}

func TestUnpushedAndLocalDefault(t *testing.T) {
	root := newRepo(t, "", "")
	if n, err := Unpushed(root, "HEAD", "", true); err != nil || n != 0 {
		t.Fatalf("❌ Unpushed on pushed main = %d, %v; want 0", n, err)
	}
	commit(t, root, "a")
	commit(t, root, "b")
	if n, err := Unpushed(root, "HEAD", "", true); err != nil || n != 2 {
		t.Errorf("❌ Unpushed with 2 new commits = %d, %v; want 2", n, err)
	}
	// Pushed to any remote branch counts as kept
	git(t, root, "push", "-q", "origin", "main:other")
	if n, err := Unpushed(root, "HEAD", "", true); err != nil || n != 0 {
		t.Errorf("❌ Unpushed after a push to another branch = %d, %v; want 0", n, err)
	}
	if got, _, err := LocalDefault(root); err == nil || !strings.Contains(err.Error(), "set-head") {
		t.Errorf("❌ LocalDefault without origin/HEAD = %q, %v; want an error naming set-head", got, err)
	}
	git(t, root, "remote", "set-head", "origin", "main")
	if got, origin, err := LocalDefault(root); err != nil || got != "origin/main" || !origin {
		t.Errorf("❌ LocalDefault = %q, %v, %v; want origin/main", got, origin, err)
	}
	git(t, root, "checkout", "-q", "--detach")
	commit(t, root, "c")
	if n, err := Unpushed(root, "HEAD", "origin/main", true); err != nil || n != 1 {
		t.Errorf("❌ Unpushed on a detached HEAD = %d, %v; want 1", n, err)
	}
	// Only origin counts
	git(t, root, "remote", "add", "backup", git(t, root, "remote", "get-url", "origin"))
	git(t, root, "update-ref", "refs/remotes/backup/c", "HEAD")
	if n, err := Unpushed(root, "HEAD", "origin/main", true); err != nil || n != 1 {
		t.Errorf("❌ Unpushed of a commit on another remote = %d, %v; want 1", n, err)
	}
}

func TestLocalDefaultAndUnpushedWithoutOrigin(t *testing.T) {
	root := newRepo(t, "", "")
	git(t, root, "remote", "remove", "origin")
	if got, origin, err := LocalDefault(root); err != nil || got != "main" || origin {
		t.Fatalf("❌ LocalDefault without origin = %q, %v, %v; want main", got, origin, err)
	}
	git(t, root, "checkout", "-q", "-b", "work")
	commit(t, root, "a")
	if n, err := Unpushed(root, "HEAD", "main", false); err != nil || n != 1 {
		t.Errorf("❌ Unpushed without origin = %d, %v; want 1 (not in main)", n, err)
	}
	git(t, root, "checkout", "-q", "main")
	git(t, root, "merge", "-q", "--ff-only", "work")
	if n, err := Unpushed(root, "work", "main", false); err != nil || n != 0 {
		t.Errorf("❌ Unpushed without origin after merge = %d, %v; want 0", n, err)
	}
	git(t, root, "checkout", "-q", "--detach")
	if _, _, err := LocalDefault(root); err == nil || !strings.Contains(err.Error(), "no branch checked out") {
		t.Errorf("❌ LocalDefault detached without origin err = %v; want no branch checked out", err)
	}
}

// An origin only the worktree's own config has doesn't change the count: LocalDefault, at the main checkout, decides.
func TestUnpushedWorktreeOrigin(t *testing.T) {
	root := newRepo(t, "", "")
	url := git(t, root, "remote", "get-url", "origin")
	git(t, root, "remote", "remove", "origin")
	wt := filepath.Join(root, ".claude", "worktrees", "w")
	git(t, root, "worktree", "add", "-q", "-b", "w", wt, "main")
	git(t, root, "config", "extensions.worktreeConfig", "true")
	git(t, wt, "config", "--worktree", "remote.origin.url", url)
	if _, err := OriginURL(wt); err != nil {
		t.Fatalf("❌ no origin in the worktree: %v", err)
	}
	base, origin, err := LocalDefault(root)
	if err != nil || base != "main" || origin {
		t.Fatalf("❌ LocalDefault = %q, %v, %v; want main without origin", base, origin, err)
	}
	commit(t, wt, "a")
	if n, err := Unpushed(wt, "HEAD", base, origin); err != nil || n != 1 {
		t.Errorf("❌ Unpushed = %d, %v; want 1 (not in main)", n, err)
	}
}

func TestGitDirsOutsideRepository(t *testing.T) {
	plain, broken := t.TempDir(), t.TempDir()
	if dirs, err := GitDirs(plain); dirs != nil || err != nil {
		t.Errorf("outside a repository: GitDirs = %q, %v; want none", dirs, err)
	}
	if err := os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: "+filepath.Join(plain, "gone")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if dirs, err := GitDirs(broken); err == nil {
		t.Errorf("a worktree whose git directory is gone: GitDirs = %q, want an error", dirs)
	}
}

// A close nobody asked for removes a worktree only by git's own word: whatever it holds that isn't committed stays.
func TestRemoveClean(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, root, wt string)
		want   string
	}{
		{"clean", func(*testing.T, string, string) {}, ""},
		{"tracked change", func(t *testing.T, _, wt string) { writeFile(t, filepath.Join(wt, "f"), "edited") }, "modified or untracked"},
		{"untracked file", func(t *testing.T, _, wt string) { writeFile(t, filepath.Join(wt, "late"), "late") }, "modified or untracked"},
		{"untracked file the user's git doesn't show", func(t *testing.T, root, wt string) {
			git(t, root, "config", "status.showUntrackedFiles", "no")
			writeFile(t, filepath.Join(wt, "late"), "late")
		}, "modified or untracked"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sandbox(t)
			root := newRepo(t, "", "")
			commit(t, root, "f")
			wt := filepath.Join(root, ".claude", "worktrees", "w")
			git(t, root, "worktree", "add", "-q", "-b", "w", wt)
			tt.change(t, root, wt)
			err := RemoveClean(noServer(), root, wt)
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("RemoveClean = %v, want %q", err, tt.want)
			}
			if exists(wt) != (tt.want != "") {
				t.Errorf("worktree there: %v", exists(wt))
			}
		})
	}
}

// A worktree git won't remove without force is known before its session is killed.
func TestHasSubmodules(t *testing.T) {
	sandbox(t)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	root, sub := newRepo(t, "", ""), newRepo(t, "", "")
	commit(t, sub, "f")
	git(t, root, "submodule", "--quiet", "add", sub, "sub")
	git(t, root, "commit", "-qm", "sub")
	wt := filepath.Join(root, ".claude", "worktrees", "w")
	git(t, root, "worktree", "add", "-q", "-b", "w", wt)
	for _, want := range []bool{false, true} {
		if got, err := HasSubmodules(wt); err != nil || got != want {
			t.Errorf("HasSubmodules = %v, %v; want %v", got, err, want)
		}
		git(t, wt, "submodule", "--quiet", "update", "--init")
	}
	if err := RemoveClean(noServer(), root, wt); err == nil || !strings.Contains(err.Error(), "submodules") {
		t.Errorf("RemoveClean = %v", err)
	}
}

// The branch goes only at the commit that was checked, and never while a worktree has it checked out.
func TestDeleteBranchAt(t *testing.T) {
	sandbox(t)
	root := newRepo(t, "", "")
	commit(t, root, "f")
	head := git(t, root, "rev-parse", "HEAD")
	git(t, root, "branch", "done")
	git(t, root, "branch", "moved")
	git(t, root, "update-ref", "refs/heads/moved", git(t, root, "commit-tree", "-m", "late", "HEAD^{tree}", "-p", "HEAD"))
	wt := filepath.Join(root, ".claude", "worktrees", "w")
	git(t, root, "worktree", "add", "-q", "-b", "used", wt)
	for _, tt := range []struct {
		branch string
		gone   bool
	}{{"done", true}, {"moved", false}, {"used", false}} {
		err := DeleteBranchAt(root, tt.branch, head)
		left := git(t, root, "branch", "--list", tt.branch)
		if (err == nil) != tt.gone || (left == "") != tt.gone {
			t.Errorf("%s: %v, left %q", tt.branch, err, left)
		}
	}
}

// An archived file leaves the worktree only with the text its copy has.
func TestMoveArchived(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, wt string)
		ok     bool
	}{
		{"same", func(*testing.T, string) {}, true},
		{"new text", func(t *testing.T, wt string) { writeFile(t, filepath.Join(wt, "RESULT.md"), "newer") }, false},
		{"another link", func(t *testing.T, wt string) {
			if err := errors.Join(os.Remove(filepath.Join(wt, "link")), os.Symlink("elsewhere", filepath.Join(wt, "link"))); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a file for the link", func(t *testing.T, wt string) {
			if err := os.Remove(filepath.Join(wt, "link")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(wt, "link"), "RESULT.md")
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wt, dir := t.TempDir(), t.TempDir()
			writeFile(t, filepath.Join(wt, "RESULT.md"), "result")
			if err := os.Symlink("RESULT.md", filepath.Join(wt, "link")); err != nil {
				t.Fatal(err)
			}
			files := []string{"RESULT.md", "link"}
			if err := Archive(wt, dir, files); err != nil {
				t.Fatal(err)
			}
			tt.change(t, wt)
			if err := MoveArchived(wt, dir, files); (err == nil) != tt.ok {
				t.Errorf("MoveArchived = %v", err)
			}
			left, err := os.ReadDir(wt)
			if err != nil || (len(left) == 0) != tt.ok {
				t.Errorf("left in the worktree: %v, %v", left, err)
			}
			if text, err := os.ReadFile(filepath.Join(dir, "RESULT.md")); err != nil || string(text) != "result" {
				t.Errorf("archived %q, %v", text, err)
			}
		})
	}
}
