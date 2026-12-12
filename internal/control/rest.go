package control

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

// RestInput applies the worker draft test and the stricter boss check.
func RestInput(c *tmux.Client, a Agent) (string, error) {
	capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
	if err != nil {
		return "", err
	}
	if draft(a.Label, capture) {
		return "typed text", nil
	}
	if !InputEmpty(a.Label, capture) {
		return "menu or unreadable input box", nil
	}
	if a.Label == "Codex" && strings.Contains(capture, "background terminal") {
		return "background task", nil
	}
	return "", nil
}

// RestTree checks a worker without taking any of Close's actions. Only
// fixed reasons reach the log: command errors may contain private URLs.
func RestTree(c *tmux.Client, a Agent, wt string) (string, error) {
	shared, err := sidebar.WorktreeShared(c, a.Session, wt)
	if err != nil {
		return "", errors.New("cannot check shared panes")
	}
	if shared {
		return "shared worktree", nil
	}
	if err := worktree.ServerOutside(c, wt); errors.Is(err, worktree.ErrServerInside) {
		return "tmux server inside worktree", nil
	} else if err != nil {
		return "", errors.New("tmux server not confirmed outside worktree")
	}
	if err := resultSaved(wt, a.Session); errors.Is(err, errUnsavedResult) {
		return "unsaved ignored RESULT.md", nil
	} else if err != nil {
		return "", errors.New("cannot check RESULT.md")
	}
	head, err := worktree.Head(wt)
	if err != nil {
		return "", errors.New("cannot read HEAD")
	}
	branch, err := worktree.Branch(wt)
	if err != nil {
		return "", errors.New("cannot read branch")
	}
	_, err = worktree.OriginURL(wt)
	if errors.Is(err, worktree.ErrNoOrigin) {
		return "no origin to verify delivery", nil
	}
	if err != nil {
		return "", errors.New("cannot read origin")
	}
	base, merged, err := worktree.RemoteMerged(wt, head)
	if err != nil {
		return "", errors.New("cannot fetch or verify origin HEAD")
	}
	if branch != "" {
		open, err := branchOpen(wt, branch)
		if err != nil {
			return "", errors.New("cannot check open PRs")
		}
		if open {
			return "open PR", nil
		}
	}
	kind, changes, err := changesOf(wt, head)
	// GitHub's 422 for a commit never pushed: no PR has it
	if err != nil && !strings.Contains(err.Error(), "No commit found for SHA") {
		return "", errors.New("cannot check PRs for HEAD")
	}
	for _, pr := range changes {
		if pr.State == "open" {
			return "open PR", nil
		}
	}
	if !merged {
		if _, err := matchingChange(kind, changes, "origin/"+base, head); err != nil {
			return "commits outside default branch and no matching merged PR", nil
		}
	}
	dirty, err := worktree.Dirty(wt)
	if err != nil {
		return "", errors.New("cannot check uncommitted changes")
	}
	if dirty {
		return "uncommitted changes", nil
	}
	untracked, err := worktree.Untracked(wt)
	if err != nil {
		return "", errors.New("cannot check untracked files")
	}
	for _, name := range untracked {
		if name != resultFile {
			return "uncommitted files", nil
		}
	}
	now, err := worktree.Head(wt)
	if err != nil {
		return "", errors.New("cannot recheck HEAD")
	}
	current, err := worktree.Branch(wt)
	if err != nil {
		return "", errors.New("cannot recheck branch")
	}
	if head != now || current != branch {
		return "branch or HEAD changed", nil
	}
	return "", nil
}

// A branch can have an open PR even when its local HEAD is already in main.
func branchOpen(wt, branch string) (bool, error) {
	remote, err := worktree.OriginURL(wt)
	if err != nil {
		return false, err
	}
	host, repo, err := remoteRepo(remote)
	if err != nil {
		return false, err
	}
	var out []byte
	if strings.EqualFold(host, "github.com") || ghHost(host) {
		out, err = sidebar.RunGH(wt, "pr", "list", "--state", "open", "--head", branch, "--json", "number", "--limit", "1")
	} else {
		out, err = sidebar.RunGLab(wt, "api", "--hostname", host, "projects/"+url.PathEscape(repo)+"/merge_requests?state=opened&source_branch="+url.QueryEscape(branch))
	}
	if err != nil {
		return false, err
	}
	var prs []json.RawMessage
	if err := json.Unmarshal(out, &prs); err != nil || prs == nil {
		return false, errors.New("invalid PR list")
	}
	return len(prs) > 0, nil
}
