package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// RemoteMerged checks head against origin's current default branch. Fetch
// missing objects into scratch space, never updating refs, tags or FETCH_HEAD
// in the checkout the list is inspecting.
func RemoteMerged(wt, head string) (branch string, merged bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir, cmd.Env = wt, env
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	refs, err := run("ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", false, fmt.Errorf("reading origin HEAD: %w", err)
	}
	fields := strings.Fields(refs)
	if len(fields) != 5 || fields[0] != "ref:" || !strings.HasPrefix(fields[1], "refs/heads/") || fields[2] != "HEAD" || fields[4] != "HEAD" {
		return "", false, errors.New("unknown default branch")
	}
	branch = strings.TrimPrefix(fields[1], "refs/heads/")
	base := fields[3]
	if _, err := run("cat-file", "-e", base+"^{commit}"); err != nil {
		objects, err := run("rev-parse", "--path-format=absolute", "--git-path", "objects")
		if err != nil {
			return "", false, err
		}
		scratch, err := os.MkdirTemp("", "dev-close-list-")
		if err != nil {
			return "", false, err
		}
		defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
		if err := os.Mkdir(filepath.Join(scratch, "info"), 0700); err != nil {
			return "", false, err
		}
		if err := os.WriteFile(filepath.Join(scratch, "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
			return "", false, err
		}
		env = append(env, "GIT_OBJECT_DIRECTORY="+scratch)
		if _, err := run("fetch", "--no-write-fetch-head", "--no-auto-maintenance", "--no-tags", "--no-recurse-submodules", "--refmap=", "origin", base); err != nil {
			return "", false, fmt.Errorf("git fetch: %w", err)
		}
	}
	_, err = run("merge-base", "--is-ancestor", head, base)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return branch, false, nil
	}
	return branch, err == nil, err
}
