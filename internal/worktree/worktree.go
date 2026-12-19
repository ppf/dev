// Package worktree manages <repo>/.claude/worktrees/<name> git worktrees, the layout `claude --worktree` uses.
package worktree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// Root returns the repo top level of path; ok=false when path is not in a git repo.
func Root(path string) (root string, ok bool) {
	root, err := gitOutput(path, "rev-parse", "--show-toplevel")
	return root, err == nil
}

// GitDirs are the git directories a commit in dir writes: the repository's, and a linked worktree's own below it;
// none outside a repository.
func GitDirs(dir string) ([]string, error) {
	// Codex's sandbox keeps a worktree's own one read-only unless it is named itself
	cmd, cancel := gitQuery(dir, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir")
	defer cancel()
	cmd.Env = append(os.Environ(), "LC_ALL=C") // its message read below
	out, err := cmd.Output()
	if e, ok := errors.AsType[*exec.ExitError](err); ok {
		// Not a worktree whose git directory is gone ("not a git repository: <path>")
		if strings.Contains(string(e.Stderr), "not a git repository (or any") {
			return nil, nil
		}
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(e.Stderr)))
	}
	if err != nil {
		return nil, fmt.Errorf("git directory of %s: %w", dir, err)
	}
	return slices.Compact(strings.Split(strings.TrimSpace(string(out)), "\n")), nil
}

// List returns worktree names under root/.claude/worktrees/ from `git worktree list --porcelain`
// (nested names like feature/one included), in git's order.
func List(root string) ([]string, error) {
	out, err := gitOutput(root, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	prefix := "worktree " + root + "/.claude/worktrees/"
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if name, ok := strings.CutPrefix(line, prefix); ok {
			names = append(names, name)
		}
	}
	return names, nil
}

// Sanitize keeps only A-Za-z0-9._/- bytes.
func Sanitize(name string) string {
	// Byte-wise like `LC_ALL=C tr -cd`: popup input can carry stray non-UTF-8 bytes that poison the branch ref
	b := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("._/-", c) >= 0 {
			b = append(b, c)
		}
	}
	return string(b)
}

// Ensure returns the path of worktree name for the repo at repoPath, creating it when it isn't
// registered: prune first; an existing branch is checked out as-is; otherwise fetch origin, set
// origin/HEAD, branch from it (falling back to HEAD). A fresh worktree gets the gitignored files
// matching .worktreeinclude; if that copy fails the worktree is removed, and the branch too if it
// was just created. Warnings and notices go to notify.
func Ensure(repoPath, name string, notify func(msg string)) (string, error) {
	root, ok := Root(repoPath)
	if !ok {
		return "", errors.New("Not a git repo: " + repoPath)
	}
	wt := root + "/.claude/worktrees/" + name

	// Clears worktrees whose directory was deleted — otherwise git refuses to re-add them
	if err := gitCmd(root, "worktree", "prune").Run(); err != nil {
		return "", fmt.Errorf("git worktree prune: %w", err)
	}
	registered, err := isRegistered(root, wt)
	if err != nil {
		return "", err
	}
	if registered {
		return wt, nil
	}

	created := false
	if gitCmd(root, "show-ref", "--quiet", "--verify", "refs/heads/"+name).Run() == nil {
		notify("ℹ  Branch " + name + " exists — checking it out as-is")
		if gitCmd(root, "worktree", "add", wt, name).Run() != nil {
			return "", fmt.Errorf("Failed to check out %s at %s", name, wt)
		}
	} else {
		base := baseRef(root, notify)
		if gitCmd(root, "worktree", "add", "-b", name, wt, base).Run() != nil {
			return "", fmt.Errorf("Failed to create worktree %s from %s", wt, base)
		}
		created = true
	}

	// Same convention as `claude --worktree`: copy gitignored files matching .worktreeinclude
	if fi, err := os.Stat(filepath.Join(root, ".worktreeinclude")); err == nil && fi.Mode().IsRegular() && !copyIncluded(root, wt) {
		// A half-set-up worktree is removed so a retry starts clean; cleanup failures surface on stderr, as in bash
		_ = gitCmd(root, "worktree", "remove", "--force", wt).Run()
		if created {
			_ = gitCmd(root, "branch", "-D", name).Run()
		}
		return "", fmt.Errorf("Copying .worktreeinclude files into %s failed — worktree removed", wt)
	}
	return wt, nil
}

// SessionWorktree reports the main checkout and worktree path when panePath is inside a
// .claude/worktrees/<name> worktree.
func SessionWorktree(panePath string) (mainRoot, wtPath string, ok bool) {
	top, ok := Root(panePath)
	if !ok || !strings.Contains(top, "/.claude/worktrees/") {
		return "", "", false
	}
	return withMain(top)
}

// withMain is the main checkout of the worktree at top, with top.
func withMain(top string) (mainRoot, wtPath string, ok bool) {
	common, err := gitOutput(top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", false
	}
	return filepath.Dir(common), top, true
}

// Remove force-removes the worktree at wtPath from the repo at mainRoot, unless c's tmux server works in it:
// once that is gone every new pane starts in it, whatever -c says. A failed removal's text is git's output,
// which the sidebar shows as is.
func Remove(c *tmux.Client, mainRoot, wtPath string) error {
	if err := ServerOutside(c, wtPath); err != nil {
		return err
	}
	return removed(exec.Command("git", "-C", mainRoot, "worktree", "remove", "--force", wtPath))
}

// RemoveClean removes the worktree at wtPath as Remove does, but by git's own check and never forced: git refuses one
// with a changed or untracked file (an ignored one goes with it). For a close nobody asked for, stopped after fetchLimit:
// dev serve holds the lock its copies share meanwhile. Stopped, it may leave the worktree in part.
func RemoveClean(c *tmux.Client, mainRoot, wtPath string) error {
	if err := ServerOutside(c, wtPath); err != nil {
		return err
	}
	start := time.Now()
	// The user's status.showUntrackedFiles=no would hide an untracked file from git's check
	remove, cancel := gitFor(fetchLimit, mainRoot, "-c", "status.showUntrackedFiles=normal", "worktree", "remove", wtPath)
	defer cancel()
	err := removed(remove)
	if err != nil && time.Since(start) >= fetchLimit {
		return fmt.Errorf("stopped after %s: %w", fetchLimit, err)
	}
	return err
}

func removed(remove *exec.Cmd) error {
	out, err := remove.CombinedOutput()
	if err == nil {
		return nil
	}
	if msg := strings.TrimRight(string(out), "\n"); msg != "" {
		return errors.New(msg)
	}
	return err
}

var ErrServerInside = errors.New("the tmux server works in")

// ServerOutside refuses wt when the tmux server's working directory is in it.
func ServerOutside(c *tmux.Client, wt string) error {
	dir, err := c.ServerDir()
	// No session left (exit-empty off) means no pid to ask for: the close's own check ran before its kill
	if tmux.IsNoServer(err) || tmux.IsNoSession(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking the tmux server's directory: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(wt)
	if errors.Is(err, fs.ErrNotExist) {
		// Already gone: git only prunes its record
		return nil
	}
	if err != nil {
		return err
	}
	if dir == resolved || strings.HasPrefix(dir, resolved+string(filepath.Separator)) {
		return fmt.Errorf("%w %s (started there, or stayed after a pane failed to start): removing it breaks every new pane; restart tmux, then git worktree remove it", ErrServerInside, dir)
	}
	return nil
}

// Dirty reports whether wt has changes to tracked files, staged or not.
func Dirty(wt string) (bool, error) {
	// Submodule edits count even where .gitmodules says to ignore them
	out, err := gitOutput(wt, "--no-optional-locks", "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none")
	return out != "", err
}

// Changed lists wt's tracked files with changes, staged, unstaged or both, relative to wt.
func Changed(wt string) ([]string, error) {
	// Two diffs: against HEAD alone, a staged edit the working copy undid would cancel out
	staged, err := nulList(gitOutput(wt, "diff", "--cached", "--name-only", "-z", "--ignore-submodules=none"))
	if err != nil {
		return nil, err
	}
	unstaged, err := nulList(gitOutput(wt, "diff", "--name-only", "-z", "--ignore-submodules=none"))
	if err != nil {
		return nil, err
	}
	paths := append(staged, unstaged...)
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// Ahead counts the commits in wt's HEAD that aren't in ref.
func Ahead(wt, ref string) (int, error) {
	out, err := gitOutput(wt, "rev-list", "--count", ref+"..HEAD")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// Unpushed counts the commits of rev (in wt) that no origin remote-tracking branch has, as of the last fetch.
// Without an origin remote (origin=false, as LocalDefault returns it with base) it counts those that base, the main checkout's branch, lacks.
func Unpushed(wt, rev, base string, origin bool) (int, error) {
	exclude := "--remotes=origin"
	if !origin {
		exclude = "refs/heads/" + base
	}
	out, err := gitOutput(wt, "rev-list", "--count", rev, "--not", exclude)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// checkedOutBranch is the branch checked out at root, the default branch of a repo without an origin remote.
func checkedOutBranch(root string) (string, error) {
	branch, err := gitOutput(root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return "", fmt.Errorf("no origin remote, and %s has no branch checked out", root)
	}
	return branch, err
}

// LocalDefault is origin's default branch as last fetched (origin/HEAD), without a fetch, for an origin that can't be reached.
// Without an origin remote it returns the branch checked out at root and origin=false, as FetchDefault does.
func LocalDefault(root string) (base string, origin bool, err error) {
	_, err = OriginURL(root)
	switch {
	case errors.Is(err, ErrNoOrigin):
		base, err = checkedOutBranch(root)
		return base, false, err
	case err != nil:
		return "", false, err
	}
	ref, err := gitOutput(root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", true, fmt.Errorf("no origin/HEAD (git remote set-head origin <default branch> sets it): %w", err)
	}
	return ref, true, nil
}

// FetchDefault fetches origin into the repo at root and returns origin's default branch (origin/HEAD), e.g. origin/main.
// Without an origin remote it returns the branch checked out at root, which Ensure branches from then, and origin=false.
func FetchDefault(root string) (base string, origin bool, err error) {
	_, err = OriginURL(root)
	if errors.Is(err, ErrNoOrigin) {
		base, err = checkedOutBranch(root)
		return base, false, err
	}
	if err != nil {
		return "", false, err
	}
	// A credential prompt would hang the coordinator's call, a dead connection dev serve's close
	start := time.Now()
	fetch, cancel := gitFor(fetchLimit, root, "fetch", "--quiet", "origin")
	defer cancel()
	fetch.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := fetch.CombinedOutput(); err != nil {
		if time.Since(start) >= fetchLimit {
			err = fmt.Errorf("stopped after %s: %w", fetchLimit, err)
		}
		return "", true, fmt.Errorf("git fetch origin: %w: %s", err, strings.TrimSpace(string(out)))
	}
	// fetch leaves origin/HEAD where it was when the remote's default branch changed
	if _, err := gitOutput(root, "remote", "set-head", "--auto", "origin"); err != nil {
		return "", true, err
	}
	ref, err := gitOutput(root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", true, fmt.Errorf("no origin/HEAD (git remote set-head origin --auto sets it): %w", err)
	}
	return ref, true, nil
}

// Merged reports whether wt's HEAD is an ancestor of ref. merge-base, not branch -d: that one checks
// the branch's own upstream and refuses when its remote ref is stale.
func Merged(wt, ref string) (bool, error) {
	_, err := gitOutput(wt, "merge-base", "--is-ancestor", "HEAD", ref)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// Head is the commit checked out in wt.
func Head(wt string) (string, error) {
	return gitOutput(wt, "rev-parse", "HEAD")
}

// ErrNoOrigin is OriginURL's error for a repo without an origin remote.
var ErrNoOrigin = errors.New("no origin remote")

// OriginURL is the URL configured for wt's origin remote, without insteadOf rewrites.
func OriginURL(wt string) (string, error) {
	url, err := gitOutput(wt, "config", "--get", "remote.origin.url")
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return "", ErrNoOrigin
	}
	return url, err
}

// Branch is the branch checked out in wt, "" for a detached HEAD.
func Branch(wt string) (string, error) {
	return gitOutput(wt, "branch", "--show-current")
}

// DeleteBranch force-deletes branch name in the repo at root.
func DeleteBranch(root, name string) error {
	_, err := gitOutput(root, "branch", "-D", name)
	return err
}

// DeleteBranchAt deletes branch name in the repo at root only while it is at commit, checked by git in the same step, and
// no worktree has it checked out.
func DeleteBranchAt(root, name, commit string) error {
	ref := "refs/heads/" + name
	used, err := gitOutput(root, "for-each-ref", "--format=%(worktreepath)", ref)
	if err != nil {
		return err
	}
	if used != "" {
		return fmt.Errorf("branch %s is checked out in %s", name, used)
	}
	_, err = gitOutput(root, "update-ref", "--no-deref", "-d", ref, commit)
	return err
}

// HasSubmodules reports whether wt has a submodule set up, with which git removes a worktree only by force.
func HasSubmodules(wt string) (bool, error) {
	dir, err := gitOutput(wt, "rev-parse", "--path-format=absolute", "--git-path", "modules")
	if err != nil {
		return false, err
	}
	found, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return len(found) > 0, err
}

// Untracked lists wt's untracked files relative to wt, ignored ones left out; a nested repo is one
// entry ending in /.
func Untracked(wt string) ([]string, error) {
	return nulList(gitOutput(wt, "ls-files", "-z", "--others", "--exclude-standard"))
}

func Ignored(wt, path string) (bool, error) {
	cmd, cancel := gitQuery(wt, "check-ignore", "-q", "--", path)
	defer cancel()
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// nulList splits git's NUL-separated output into its paths.
func nulList(out string, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// Archive copies paths (relative to wt, as Untracked lists them) to the same paths under dir, keeping
// their modes and copying symlinks as links.
func Archive(wt, dir string, paths []string) error {
	for _, p := range paths {
		err := filepath.WalkDir(filepath.Join(wt, p), func(src string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(wt, src)
			if err != nil {
				return err
			}
			dst := filepath.Join(dir, rel)
			if d.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			switch {
			case d.Type()&fs.ModeSymlink != 0:
				link, err := os.Readlink(src)
				if err != nil {
					return err
				}
				if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
				return os.Symlink(link, dst)
			case d.Type().IsRegular():
				return copyFile(src, dst)
			}
			return fmt.Errorf("%s is not a file, directory or symlink", src)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// MoveArchived moves paths, which Archive copied from wt to dir, out of wt over their copies, so what a writer does to one
// at that moment is kept too. One that no longer is as its copy stays in wt, with those after it.
func MoveArchived(wt, dir string, paths []string) error {
	for _, p := range paths {
		src, dst := filepath.Join(wt, p), filepath.Join(dir, p)
		if same, err := sameFile(src, dst); err != nil || !same {
			return cmp.Or(err, fmt.Errorf("%s changed after it was copied to %s", src, dir))
		}
		err := os.Rename(src, dst)
		if errors.Is(err, syscall.EXDEV) {
			// The results are on another volume: the copy just compared is all there is to keep
			err = os.Remove(src)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// sameFile reports a and b being regular files of the same text, or symlinks to the same target.
func sameFile(a, b string) (bool, error) {
	var text [2]string
	var kind [2]fs.FileMode
	for i, p := range []string{a, b} {
		info, err := os.Lstat(p)
		if err != nil {
			return false, err
		}
		switch kind[i] = info.Mode().Type(); kind[i] {
		case 0:
			data, err := os.ReadFile(p)
			if err != nil {
				return false, err
			}
			text[i] = string(data)
		case fs.ModeSymlink:
			if text[i], err = os.Readlink(p); err != nil {
				return false, err
			}
		default:
			return false, fmt.Errorf("%s is no file or symlink", p)
		}
	}
	return kind[0] == kind[1] && text[0] == text[1], nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// isRegistered checks git rather than the directory: a stray dir would otherwise run every pane on the main checkout.
func isRegistered(root, wt string) (bool, error) {
	out, err := gitOutput(root, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "worktree "+wt {
			return true, nil
		}
	}
	return false, nil
}

// baseRef returns origin's default branch, refreshed from the remote when reachable, else HEAD.
func baseRef(root string, notify func(msg string)) string {
	// fetch alone leaves origin/HEAD stale, so ask the remote what its default branch is
	setHead := gitCmd(root, "remote", "set-head", "--auto", "origin")
	setHead.Stdout = nil
	if gitCmd(root, "fetch", "--quiet", "origin").Run() != nil || setHead.Run() != nil {
		notify("⚠  Could not reach origin — branching from local refs")
	}
	if base, err := gitOutput(root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && base != "" {
		return base
	}
	notify("⚠  No origin/HEAD — branching from current HEAD")
	return "HEAD"
}

// copyIncluded runs git ls-files | git check-ignore | rsync, reporting whether every stage succeeded.
func copyIncluded(root, wt string) bool {
	// --directory lists a wholly matching dir (vendor/) once instead of every file in it; -r copies it
	list := exec.Command("git", "-C", root, "ls-files", "-z", "--others", "--ignored", "--directory", "--exclude-from=.worktreeinclude")
	filter := exec.Command("git", "-C", root, "check-ignore", "-z", "--stdin")
	rsync := exec.Command("rsync", "-a", "-r", "--from0", "--files-from=-", root+"/", wt+"/")
	stages := []*exec.Cmd{list, filter, rsync}
	for _, c := range stages {
		c.Stderr = os.Stderr
	}
	rsync.Stdout = os.Stdout

	var ends []*os.File
	defer func() {
		for _, f := range ends {
			_ = f.Close()
		}
	}()
	for i := range len(stages) - 1 {
		r, w, err := os.Pipe()
		if err != nil {
			return false
		}
		stages[i].Stdout, stages[i+1].Stdin = w, r
		ends = append(ends, r, w)
	}

	started := make([]bool, len(stages))
	for i, c := range stages {
		started[i] = c.Start() == nil
	}
	// Children hold their own copies; closing ours lets EOF and EPIPE reach them if a neighbour died
	for _, f := range ends {
		_ = f.Close()
	}
	ends = nil

	ok := true
	for i, c := range stages {
		if !started[i] {
			ok = false
			continue
		}
		err := c.Wait()
		var exit *exec.ExitError
		// check-ignore exits 1 when nothing matched
		if err != nil && !(c == filter && errors.As(err, &exit) && exit.ExitCode() == 1) {
			ok = false
		}
	}
	return ok
}

// gitCmd returns git -C dir args wired to the caller's stdout and stderr, so git's own messages show as in bash.
func gitCmd(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd
}

// gitLimit is how long a git query may take: one that hangs (a stale lock, a dead mount) fails, not holds its caller.
var gitLimit = time.Minute

// fetchLimit is gitLimit for the slow ones: FetchDefault's fetch and RemoveClean.
var fetchLimit = 2 * time.Minute

// gitQuery is git -C dir args, stopped after gitLimit.
func gitQuery(dir string, args ...string) (*exec.Cmd, context.CancelFunc) {
	return gitFor(gitLimit, dir, args...)
}

// gitFor is git -C dir args, stopped after limit: asked to end first, so it removes its lock files, killed a second later.
func gitFor(limit time.Duration, dir string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	// Also for a child of git's that keeps its output open
	cmd.WaitDelay = time.Second
	return cmd, cancel
}

// gitOutput returns git's stdout without trailing newlines, like $(...); stderr goes into the error.
func gitOutput(dir string, args ...string) (string, error) {
	cmd, cancel := gitQuery(dir, args...)
	defer cancel()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return strings.TrimRight(string(out), "\n"), nil
}
