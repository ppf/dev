package control

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

// Closed is what Close did, as `dev agent close --json` reports it.
type Closed struct {
	Session  string `json:"session"`
	Worktree string `json:"worktree,omitempty"` // "" for a boss
	Branch   string `json:"branch,omitempty"`   // deleted branch; "" for a detached HEAD or the default branch
	// Results is where the worktree's untracked files were copied; omitted when it had none.
	Results string   `json:"results,omitempty"`
	Files   []string `json:"files,omitempty"`
	// Unpushed is how many commits on no remote a --local --force close lost.
	Unpushed int `json:"unpushed,omitempty"`
	// OpenThreads are a closed boss's open message threads, "m9 with boss-b: <first line>".
	OpenThreads []string `json:"open_threads,omitempty"`
	// Killed is a worker close that killed the session, also when a later step failed.
	Killed bool `json:"-"`
	// PR is the PR/MR the worker's HEAD was found in; 0 when it is in the default branch, and for a local close.
	PR int `json:"-"`
	// Record is its archive record's directory, "" when it wasn't killed.
	Record string `json:"-"`
}

// restedNote is in the sidebar record of a session dev closed by itself (CloseRested, CloseBossRested).
const restedNote = "closed by dev itself: idle and finished"

// Close closes worker a for the coordinator in pane ("" for a plain terminal, which may close only a worker nobody
// started, or whose starter is closed: starterClosed), archiving its untracked files. It refuses a worker another
// session started, and unless a is idle (or waiting only because it sat idle) or Exited and a's worktree (under .claude/worktrees, used by no other session) has no
// tracked changes and its HEAD is in origin's default branch (without origin, the main checkout's branch), or is the head of a PR/MR that is open (into any branch), or merged into that branch.
//
// With local (origin unreachable) it skips the fetch and the PR lookup: a worker with commits on no remote branch
// (without an origin remote, not in the main checkout's branch) is refused unless force, which loses them.
// finished is the caller's own refusal, checked with the rest before and after the canary wait.
func Close(c *tmux.Client, pane string, a Agent, local, force bool, finished func() error) (Closed, error) {
	return closeWorker(c, pane, a, local, force, nil, finished)
}

// Rest is the rest a close nobody asked for was decided in: session ID made at Created, at rest since Since
// (@agent_since) after Prompts prompts (@agent_prompts), the last thing dev gave it at Sent (OptSent), Layout open in it
// (RestPanes).
type Rest struct{ ID, Created, Since, Prompts, Sent, Layout string }

var (
	restValue  = regexp.MustCompile(`^[0-9]+$`)
	restLayout = regexp.MustCompile(`^[0-9A-Za-z/._+ -]+$`)
)

// guard kills only while a's pane still shows r with no client attached, in one tmux command: nothing comes in between.
func (r Rest) guard(a Agent) (*sidebar.Guard, error) {
	// As a name tmux would look it up among the sessions' names
	if id, ok := strings.CutPrefix(r.ID, "$"); !ok || !restValue.MatchString(id) {
		return nil, fmt.Errorf("%s: %q is no tmux session id: not closed", a.Session, r.ID)
	}
	// No prompt yet leaves its count unset, none from dev its time
	for _, v := range []string{r.Created, r.Since, cmp.Or(r.Prompts, "0"), cmp.Or(r.Sent, "0")} {
		if !restValue.MatchString(v) {
			return nil, fmt.Errorf("%s: its rest (%q) is no number: not closed", a.Session, v)
		}
	}
	if !restLayout.MatchString(r.Layout) {
		return nil, fmt.Errorf("%s: its panes (%q) can't be compared: not closed", a.Session, r.Layout)
	}
	all := []string{
		"#{==:" + channelMarkFormat + "," + r.ID + "-" + r.Created + "}",
		"#{==:#{session_attached},0}",
		"#{==:" + layoutFormat + "," + r.Layout + "}",
		"#{==:#{@agent_prompts}," + r.Prompts + "}",
		"#{==:#{@agent_since}," + r.Since + "}",
		// A prompt or notes dev gave it since, which the agent's hook hasn't counted yet
		"#{==:#{" + OptSent + "}," + r.Sent + "}",
	}
	cond := all[len(all)-1]
	for _, c := range slices.Backward(all[:len(all)-1]) {
		cond = "#{&&:" + c + "," + cond + "}"
	}
	return &sidebar.Guard{Pane: a.Pane, If: cond, Session: r.ID}, nil
}

// Unasked is what a close by dev itself needs over one somebody asked for.
type Unasked struct {
	Rest Rest // the kill runs only in it
	// Last runs the kill it is given, or refuses it: the caller's own last look, with what must not change meanwhile held.
	Last func(kill func() error) error
}

// CloseRested is Close by dev itself for the coordinator in pane, never local or forced. It can lose no work, also when
// something reaches a between the last look and the kill: the worktree goes only by git's own check, the branch only at
// the commit that was found delivered, and what keeps them is in the error.
func CloseRested(c *tmux.Client, pane string, a Agent, u Unasked, finished func() error) (Closed, error) {
	return closeWorker(c, pane, a, false, false, &u, finished)
}

func closeWorker(c *tmux.Client, pane string, a Agent, local, force bool, unasked *Unasked, finished func() error) (Closed, error) {
	done := Closed{Session: a.Session}
	own := ""
	if pane != "" {
		out, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
		if err != nil {
			return done, err
		}
		own = strings.TrimSpace(out)
	}
	if own == a.Session {
		return done, fmt.Errorf("%s is this session: close it from another", a.Session)
	}
	if err := starterClosed(c, a); err != nil {
		return done, err
	}
	if a.StartedBy != "" && a.StartedBy != own {
		return done, fmt.Errorf("%s was started by %q, not by this session (%s): close only your own workers or ones nobody running started", a.Session, a.StartedBy, own)
	}
	mainRoot, wt, ok := worktree.SessionWorktree(a.Path)
	if !ok {
		return done, fmt.Errorf("%s isn't in a .claude/worktrees worktree (%s)", a.Session, a.Path)
	}
	// A restored pane starts where its shell was saved, maybe in another worker's worktree
	if name := strings.TrimPrefix(wt, mainRoot+"/.claude/worktrees/"); a.Exited && sidebar.SessionName(a.Project, name) != a.Session {
		return done, fmt.Errorf("%s's agent has exited and its pane was started in %s, not the session's own worktree: leave it to the user (× on its sidebar row)", a.Session, wt)
	}
	done.Worktree = wt
	var base, head string
	var origin bool  // false: no origin remote, base is the main checkout's branch
	var unpushed int // commits a --local close loses, counted for head
	var err error
	if local {
		if base, origin, err = worktree.LocalDefault(mainRoot); err != nil {
			return done, err
		}
		if head, unpushed, err = localHead(wt, base, origin, force); err != nil {
			return done, err
		}
	} else {
		// Slow step first, so the checks after it run as close to the kill as possible
		if base, origin, err = worktree.FetchDefault(mainRoot); err != nil {
			return done, fmt.Errorf("can't check %s's commits: %w", a.Session, err)
		}
		// Slow too (gh/glab): before the checks, which then only need its HEAD unchanged
		var pr change
		if head, pr, err = delivered(wt, base); err != nil {
			return done, err
		}
		done.PR = pr.Number
	}
	check := func() error {
		if err := closable(c, a, wt, head); err != nil {
			return err
		}
		return finished()
	}
	if err := check(); err != nil {
		return done, err
	}
	if err := selfreload.WaitCanary(c, a.Session, sayErr); err != nil {
		return done, err
	}
	// Before the kill: the worktree would have to stay anyway
	if err := worktree.ServerOutside(c, wt); err != nil {
		return done, err
	}
	branch, err := worktree.Branch(wt)
	if err != nil {
		return done, err
	}

	files, err := worktree.Untracked(wt)
	if err != nil {
		return done, err
	}
	if err := resultSaved(wt, a.Session); err != nil {
		return done, err
	}
	if len(files) > 0 {
		dir, err := config.StateDir()
		if err != nil {
			return done, err
		}
		if dir, err = config.NewDir(filepath.Join(dir, "results"), a.Session); err != nil {
			return done, err
		}
		if err := worktree.Archive(wt, dir, files); err != nil {
			return done, fmt.Errorf("copying untracked files to %s: %w", dir, err)
		}
		done.Results, done.Files = dir, files
	}
	// Again: the worker may have taken a prompt since, or its boss started again
	if err := check(); err != nil {
		return done, err
	}
	if err := starterClosed(c, a); err != nil {
		return done, err
	}
	record := sidebar.Ended{Worktree: wt}
	if done.Results != "" {
		record.Note = "untracked files copied to " + done.Results
	}
	kill := func() (err error) {
		done.Record, done.Killed, err = killWorker(c, a.Session, own, record)
		return err
	}
	remove, deleteBranch := worktree.Remove, worktree.DeleteBranch
	if unasked != nil {
		if record.Guard, err = unasked.Rest.guard(a); err != nil {
			return done, err
		}
		record.Note = strings.TrimSuffix(restedNote+"; "+record.Note, "; ")
		err = unasked.Last(kill)
		remove = func(c *tmux.Client, mainRoot, wt string) error {
			if err := untouched(wt, branch, head, a.Session, files); err != nil {
				return err
			}
			if err := worktree.MoveArchived(wt, done.Results, files); err != nil {
				return err
			}
			return worktree.RemoveClean(c, mainRoot, wt)
		}
		deleteBranch = func(root, name string) error { return worktree.DeleteBranchAt(root, name, head) }
	} else {
		err = kill()
	}
	if err != nil {
		return done, err
	}
	// Only now: panes inside the worktree would block its removal
	if err := remove(c, mainRoot, wt); err != nil {
		return done, fmt.Errorf("killed %s, but removing %s failed, so it and branch %q remain: %w", a.Session, wt, branch, err)
	}
	// Never delete the default branch, even if the worker switched to it
	ref := branch
	if origin {
		ref = "origin/" + branch
	}
	keeps := branch != "" && ref == base
	if branch != "" && !keeps {
		if err := deleteBranch(mainRoot, branch); err != nil {
			return done, fmt.Errorf("removed %s, but deleting branch %s failed: %w", wt, branch, err)
		}
		done.Branch = branch
	}
	if !keeps {
		done.Unpushed = unpushed
	}
	if err := sidebar.MarkRemoved(done.Record); err != nil {
		return done, fmt.Errorf("closed %s, but its archive record %s: %w", a.Session, done.Record, err)
	}
	return done, nil
}

// untouched refuses wt unless it is as session's close last saw it: no tracked change, branch at head, files its
// untracked ones, no RESULT.md that only an ignored file holds. Git's own check follows (worktree.RemoveClean): this one
// also sees what git doesn't ask about, and keeps the files in place when the worktree stays.
func untouched(wt, branch, head, session string, files []string) error {
	if now, err := worktree.Branch(wt); err != nil || now != branch {
		return cmp.Or(err, fmt.Errorf("%s left its branch after the last check", wt))
	}
	if dirty, err := worktree.Dirty(wt); err != nil || dirty {
		return cmp.Or(err, fmt.Errorf("%s got uncommitted changes after the last check", wt))
	}
	if now, err := worktree.Head(wt); err != nil || now != head {
		return cmp.Or(err, fmt.Errorf("%s got a commit after the last check", wt))
	}
	if now, err := worktree.Untracked(wt); err != nil || !slices.Equal(now, files) {
		return cmp.Or(err, fmt.Errorf("%s got untracked files after the last check", wt))
	}
	return resultSaved(wt, session)
}

// starterClosed refuses a worker with a.starter unless that starter is surely closed, not only missing: a session id no
// session has (ids outlive a rename, and a restore writes none), or a boss's name no session has, dev having recorded
// its close since its last start, and no renamed boss running (it may be that one). One from outside tmux is always refused.
func starterClosed(c *tmux.Client, a Agent) error {
	if a.starter == "" {
		return nil
	}
	type session struct {
		Name    string `tmux:"session_name"`
		ID      string `tmux:"session_id"`
		Project string `tmux:"@project"`
		Herd    string `tmux:"@dev_herd"`
		Socket  string `tmux:"socket_path"`
	}
	sessions, err := tmux.Query[session](c, "list-sessions")
	if err != nil {
		return err
	}
	for _, s := range sessions {
		// By name also one that isn't a boss (yet): a restore marks it last
		if s.ID == a.starter || s.Name == a.starter {
			return fmt.Errorf("%s was started by %s, which runs: leave it to that session", a.Session, s.Name)
		}
	}
	if a.Outside {
		return fmt.Errorf("%s was started by a coordinator outside tmux as %s, which isn't running: that coordinator starts it again and closes the worker with --boss %s",
			a.Session, a.starter, a.starter)
	}
	if sidebar.IsSessionID(a.starter) {
		return nil
	}
	var socket string
	for _, s := range sessions {
		if s.Herd != "" && s.Name != sidebar.Manager && s.Name != "boss-"+s.Project {
			return fmt.Errorf("%s was started by %s, which may be the renamed boss %s: not closable while that one runs", a.Session, a.starter, s.Name)
		}
		socket = s.Socket
	}
	start, err := sidebar.BossStart(socket, a.starter)
	if err != nil {
		return fmt.Errorf("can't tell whether %s, which started %s, is closed: %w", a.starter, a.Session, err)
	}
	if start.IsZero() {
		return fmt.Errorf("%s was started by %s, which isn't running, but dev has no record of when it last started: it may come back, so start it again to close this worker from it",
			a.Session, a.starter)
	}
	records, unread, err := sidebar.Records()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(records, func(r sidebar.Ended) bool {
		return r.Boss && r.Session == a.starter && r.Socket == socket && r.At.After(start)
	}) {
		return nil
	}
	return errors.Join(fmt.Errorf("%s was started by %s, which isn't running, but dev has no record of its close since its last start: it may come back, so start it again to close this worker from it",
		a.Session, a.starter), unread)
}

// localHead returns wt's HEAD for a --local close and how many of its commits are on no remote (without an origin remote,
// not in base, the main checkout's branch), refused unless force.
func localHead(wt, base string, origin, force bool) (string, int, error) {
	// HEAD first: the count is for the commit closable then holds fixed
	head, err := worktree.Head(wt)
	if err != nil {
		return "", 0, err
	}
	n, err := worktree.Unpushed(wt, head, base, origin)
	if err != nil {
		return "", 0, err
	}
	if n > 0 && !force && !origin {
		return "", 0, fmt.Errorf("%s has %d commit(s) not in %s (no origin remote), which closing loses: merge them into it, or add --force to lose them", wt, n, base)
	}
	if n > 0 && !force {
		return "", 0, fmt.Errorf("%s has %d commit(s) on no remote branch (as of the last fetch), which closing loses: push them, or add --force to lose them", wt, n)
	}
	return head, n, nil
}

const resultFile = "RESULT.md"

var errUnsavedResult = errors.New("holds a RESULT.md that git ignores")

// resultSaved refuses a RESULT.md in wt that git ignores, so Close wouldn't archive it, unless results/<session>/
// holds the same text: removing the worktree would lose it.
func resultSaved(wt, session string) error {
	if ignored, err := worktree.Ignored(wt, resultFile); err != nil || !ignored {
		return err
	}
	text, err := os.ReadFile(filepath.Join(wt, resultFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	state, err := config.StateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "results", session)
	saved, err := os.ReadFile(filepath.Join(dir, resultFile))
	switch {
	case err == nil && bytes.Equal(saved, text):
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return fmt.Errorf("%s %w and %s lacks: save it there first (mkdir -p %s && cp %s %s), then close again",
		wt, errUnsavedResult, dir, dir, filepath.Join(wt, resultFile), filepath.Join(dir, resultFile))
}

// closable refuses a working, deciding or hookless worker, one with typed text in its input box (noDraft), or a shared or
// dirty worktree, or one whose HEAD moved from head, the one delivered checked.
func closable(c *tmux.Client, a Agent, wt, head string) error {
	if err := takeable(c, a, wt); err != nil {
		return err
	}
	if err := noDraft(c, a); err != nil {
		return err
	}
	if dirty, err := worktree.Dirty(wt); err != nil || dirty {
		return cmp.Or(err, fmt.Errorf("%s has uncommitted changes to tracked files", wt))
	}
	if now, err := worktree.Head(wt); err != nil || now != head {
		return cmp.Or(err, fmt.Errorf("%s got new commits while closing", wt))
	}
	return nil
}

// takeable refuses a working, deciding or hookless worker, or one whose worktree wt another session has a pane in.
func takeable(c *tmux.Client, a Agent, wt string) error {
	if err := settled(c, a); err != nil {
		return err
	}
	if shared, err := sidebar.WorktreeShared(c, a.Session, wt); err != nil || shared {
		return cmp.Or(err, fmt.Errorf("another session has a pane in %s", wt))
	}
	return nil
}

// settled refuses a working, deciding or hookless agent, or one that came back since it was resolved Exited.
func settled(c *tmux.Client, a Agent) error {
	if a.Exited {
		if b, err := ResolveExited(c, a.Session); err != nil || !b.Exited {
			return cmp.Or(err, fmt.Errorf("an agent runs in %s again: wait for it first", a.Session))
		}
		return nil
	}
	st, err := ReadChecked(c, a.Pane)
	if err != nil {
		return err
	}
	switch state := st.Trusted(); {
	case state == "":
		return fmt.Errorf("%s has no hook state (Codex without its hooks, or its agent exited), so it may still be working", a.Session)
	case state == agent.Working:
		return fmt.Errorf("%s is working: wait for it first", a.Session)
	case agent.Deciding(state, st.WaitingFor):
		return fmt.Errorf("%s is waiting for a decision (%s): answer it first", a.Session, cmp.Or(st.WaitingFor, "unknown"))
	}
	return nil
}

// CloseBoss closes boss a for the coordinator in pane as the sidebar's × does, asking nothing: refused unless
// pane's session started (or adopted) a, a is idle with an empty input box and no session a started is left, or
// when free (nil: none) refuses it, all but the first checked again after the canary wait.
// Its list stays, open asks too, for a boss reopened under its name.
func CloseBoss(c *tmux.Client, pane string, a Agent, free func() error) error {
	_, err := closeBoss(c, pane, a, nil, free)
	return err
}

// CloseBossRested is CloseBoss by dev itself for the manager in pane; it returns the archive record's directory.
func CloseBossRested(c *tmux.Client, pane string, a Agent, u Unasked, free func() error) (string, error) {
	return closeBoss(c, pane, a, &u, free)
}

func closeBoss(c *tmux.Client, pane string, a Agent, unasked *Unasked, free func() error) (string, error) {
	own, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		return "", err
	}
	own = strings.TrimSpace(own)
	autoAdopted := own == sidebar.Manager && a.Session != sidebar.Manager && a.StartedBy == ""
	if autoAdopted {
		off, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(a.Session), "#{@dev_boss_inbox}")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(off) == "off" {
			return "", fmt.Errorf("%s has @dev_boss_inbox=off (opted out of manager supervision): close it with × on its sidebar row", a.Session)
		}
	} else if a.StartedBy != own {
		return "", fmt.Errorf("%s wasn't started or adopted by this session (%s), but by %q: close only your own bosses", a.Session, own, a.StartedBy)
	}
	closable := func() error {
		if autoAdopted {
			att, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(a.Session), "#{session_attached}")
			if err != nil {
				return err
			}
			if strings.TrimSpace(att) != "0" {
				return fmt.Errorf("%s has a client attached (user-opened boss): close it with × on its sidebar row or once detached", a.Session)
			}
		}
		if free != nil {
			if err := free(); err != nil {
				return err
			}
		}
		return bossClosable(c, a)
	}
	if err := closable(); err != nil {
		return "", err
	}
	if err := selfreload.WaitCanary(c, a.Session, sayErr); err != nil {
		return "", err
	}
	// Again: the boss may have taken a prompt during the wait
	if err := closable(); err != nil {
		return "", err
	}
	record := sidebar.Ended{ClosedBy: own}
	if unasked == nil {
		return kill(c, a.Session, own, record)
	}
	if record.Guard, err = unasked.Rest.guard(a); err != nil {
		return "", err
	}
	record.Note, record.NeedsFile = restedNote, true
	var dir string
	err = unasked.Last(func() (err error) {
		dir, err = kill(c, a.Session, own, record)
		return err
	})
	return dir, err
}

// OptChannelBoss is the session option of a boss dev channels poll made, its ChannelMark: nobody's, it closes itself
// when it rests with no manager running (CloseChannelBoss).
const OptChannelBoss = "@dev_channel_boss"

// ClosedByChannels is the sidebar record's ClosedBy of a boss CloseChannelBoss closed.
const ClosedByChannels = "dev channels"

// channelMarkFormat is a session's tmux id and creation time, which no other session (a replacing or restored one) has.
const channelMarkFormat = "#{session_id}-#{session_created}"

// ChannelMark is OptChannelBoss's value for session as it is now.
func ChannelMark(c *tmux.Client, session string) (string, error) {
	out, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(session), channelMarkFormat)
	return strings.TrimSpace(out), err
}

// ChannelOwned reports a session the channel's still: its mark (OptChannelBoss) is its own (id, created: session_id,
// session_created), no session started or adopted it (startedBy: @dev_started_by), and no client is or ever was
// attached (attached, lastAttached: session_attached, session_last_attached).
func ChannelOwned(mark, id, created, startedBy, attached, lastAttached string) bool {
	return mark != "" && mark == id+"-"+created && startedBy == "" && attached == "0" && (lastAttached == "" || lastAttached == "0")
}

// channelOwnedIf is ChannelOwned as a tmux condition on the session of the pane it runs at, for mark, the pane at rest
// since since (@agent_since).
func channelOwnedIf(mark, since string) string {
	all := []string{
		"#{==:" + channelMarkFormat + "," + mark + "}",
		"#{==:#{" + OptChannelBoss + "}," + mark + "}",
		"#{==:#{@dev_started_by},}",
		"#{==:#{session_attached},0}",
		"#{||:#{==:#{session_last_attached},},#{==:#{session_last_attached},0}}",
		"#{==:#{@agent_since}," + since + "}",
	}
	cond := all[len(all)-1]
	for _, c := range slices.Backward(all[:len(all)-1]) {
		cond = "#{&&:" + c + "," + cond + "}"
	}
	return cond
}

// CloseChannelBoss closes boss a, which dev channels poll made and no session started or adopted since, at rest since
// since (@agent_since), as CloseBoss does, free (nil: none) checked with it before and after the canary wait. The kill
// itself is one tmux command that kills only while a is still that session, the channel's (ChannelOwned), in the same
// rest: nothing attaches in between.
func CloseChannelBoss(c *tmux.Client, a Agent, since string, free func() error) error {
	if a.StartedBy != "" {
		return fmt.Errorf("%s was started or adopted by %q: not a channel's boss to close", a.Session, a.StartedBy)
	}
	v, err := tmux.Display[struct {
		Mark         string `tmux:"@dev_channel_boss"`
		ID           string `tmux:"session_id"`
		Created      string `tmux:"session_created"`
		StartedBy    string `tmux:"@dev_started_by"`
		Attached     string `tmux:"session_attached"`
		LastAttached string `tmux:"session_last_attached"`
	}](c, a.Pane)
	if err != nil {
		return err
	}
	if !ChannelOwned(v.Mark, v.ID, v.Created, v.StartedBy, v.Attached, v.LastAttached) {
		return fmt.Errorf("%s is no channel's boss now: not closed", a.Session)
	}
	closable := func() error {
		if free != nil {
			if err := free(); err != nil {
				return err
			}
		}
		return bossClosable(c, a)
	}
	if err := closable(); err != nil {
		return err
	}
	if err := selfreload.WaitCanary(c, a.Session, sayErr); err != nil {
		return err
	}
	if err := closable(); err != nil {
		return err
	}
	_, err = sidebar.CloseUnasked(c, a.Session, sidebar.Ended{ClosedBy: ClosedByChannels,
		Guard: &sidebar.Guard{Pane: a.Pane, If: channelOwnedIf(v.Mark, since), Session: v.ID}})
	return err
}

// OptAutoStartedManager is the session option of a manager dev manager wake started, its SessionIdentity mark
// ("<session_id>-<session_created>"): it closes itself when it rests idle with nobody attached, no open asks,
// no pending notes, and no active user conversation (CloseAutoManager).
const OptAutoStartedManager = "@dev_auto_started_manager"

// ClosedByAutoManager is the sidebar record's ClosedBy of an auto-started manager CloseAutoManager closed.
const ClosedByAutoManager = "dev manager auto-close"

// AutoManagerOwned reports a manager session still owned by auto-start: its mark (OptAutoStartedManager) matches
// its own (id, created), and no client is or ever was attached (attached, lastAttached).
func AutoManagerOwned(mark, id, created, attached, lastAttached string) bool {
	return mark != "" && mark == id+"-"+created && attached == "0" && (lastAttached == "" || lastAttached == "0")
}

// autoManagerOwnedIf is AutoManagerOwned as a tmux condition on the session of the pane it runs at, for mark,
// the pane at rest since since (@agent_since).
func autoManagerOwnedIf(mark, since string) string {
	all := []string{
		"#{==:" + channelMarkFormat + "," + mark + "}",
		"#{==:#{" + OptAutoStartedManager + "}," + mark + "}",
		"#{==:#{session_attached},0}",
		"#{||:#{==:#{session_last_attached},},#{==:#{session_last_attached},0}}",
		"#{==:#{@agent_since}," + since + "}",
	}
	cond := all[len(all)-1]
	for _, c := range slices.Backward(all[:len(all)-1]) {
		cond = "#{&&:" + c + "," + cond + "}"
	}
	return cond
}

// CloseAutoManager closes an auto-started manager session a, at rest since since (@agent_since), verifying
// AutoManagerOwned, free, settled, and an empty input box before and after the canary wait, then killing
// atomically via a tmux guard so nothing attaches or arrives in between. Unlike CloseBoss/CloseChannelBoss,
// independent project bosses running on the server do not block closing the manager.
func CloseAutoManager(c *tmux.Client, a Agent, since string, free func() error) error {
	if a.Session != sidebar.Manager {
		return fmt.Errorf("%s is not the manager session: not closed", a.Session)
	}
	v, err := tmux.Display[struct {
		Mark         string `tmux:"@dev_auto_started_manager"`
		ID           string `tmux:"session_id"`
		Created      string `tmux:"session_created"`
		Attached     string `tmux:"session_attached"`
		LastAttached string `tmux:"session_last_attached"`
		Socket       string `tmux:"socket_path"`
	}](c, a.Pane)
	if err != nil {
		return err
	}
	if !AutoManagerOwned(v.Mark, v.ID, v.Created, v.Attached, v.LastAttached) {
		return fmt.Errorf("%s is no auto-started manager now: not closed", a.Session)
	}
	closable := func() error {
		if free != nil {
			if err := free(); err != nil {
				return err
			}
		}
		if err := settled(c, a); err != nil {
			return err
		}
		return boxEmpty(c, a)
	}
	if err := closable(); err != nil {
		return err
	}
	if err := selfreload.WaitCanary(c, a.Session, sayErr); err != nil {
		return err
	}
	return managerwake.WithActivityLock(v.Socket, func() error {
		if err := closable(); err != nil {
			return err
		}
		_, err := sidebar.CloseUnasked(c, a.Session, sidebar.Ended{ClosedBy: ClosedByAutoManager,
			Guard: &sidebar.Guard{Pane: a.Pane, If: autoManagerOwnedIf(v.Mark, since), Session: v.ID}})
		return err
	})
}

// bossClosable refuses a working, deciding or hookless boss a, one whose input box isn't surely empty (boxEmpty), or
// one with a session it started left.
func bossClosable(c *tmux.Client, a Agent) error {
	if err := settled(c, a); err != nil {
		return err
	}
	if err := boxEmpty(c, a); err != nil {
		return err
	}
	return noWorkers(c, a)
}

// boxEmpty refuses boss a unless its screen shows its input box with no typed text (maybe the user's draft).
func boxEmpty(c *tmux.Client, a Agent) error {
	capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
	if err != nil || InputEmpty(a.Label, capture) {
		return err
	}
	if in, ok := screen.InputBox(capture); a.Label == "Claude" && ok && in.Text != "" || a.Label == "Agy" && screen.AgyIdle(capture) {
		return fmt.Errorf("%s's input box holds text, maybe the user's draft: leave it to them", a.Session)
	}
	return fmt.Errorf("%s shows no empty input box (a menu over it, or a draft dev can't read): look at it (dev agent read %s), "+
		"have the user close the menu or send or clear the text, then close again", a.Session, a.Session)
}

// noDraft refuses worker a when its screen shows its input box with typed text. One dev reads no box on passes: unlike a
// boss's (boxEmpty), its close is asked for by whoever gave it its work.
func noDraft(c *tmux.Client, a Agent) error {
	if a.Exited {
		return nil
	}
	capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
	if err != nil {
		return err
	}
	if draft(a.Label, capture) {
		return fmt.Errorf("%s's input box holds text, maybe the user's draft: send or clear it (look with dev agent read %s), then close again", a.Session, a.Session)
	}
	return nil
}

func draft(label, capture string) bool {
	var typed bool
	switch label {
	case "Codex":
		typed = screen.CodexBox(capture) && !screen.CodexInputEmpty(capture)
	case "Agy":
		typed = screen.AgyIdle(capture) && !screen.AgyInputEmpty(capture)
	case "Claude":
		in, ok := screen.InputBox(capture)
		typed = ok && in.Text != "" && !in.Suggestion
	}
	return typed
}

// InputEmpty reports whether the input box of an agent labelled label is readable in capture (capture-pane -p -e) and
// holds no typed text.
func InputEmpty(label, capture string) bool {
	switch label {
	case "Codex":
		return screen.CodexIdle(capture)
	case "Agy":
		return screen.AgyInputEmpty(capture)
	}
	in, ok := screen.InputBox(capture)
	return ok && (in.Suggestion || strings.TrimSpace(in.Text) == "")
}

// noWorkers refuses a while a session it started is left.
func noWorkers(c *tmux.Client, a Agent) error {
	id, err := c.Run("display-message", "-p", "-t", a.Pane, "#{session_id}")
	if err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	type session struct {
		Name      string `tmux:"session_name"`
		StartedBy string `tmux:"@dev_started_by"`
	}
	sessions, err := tmux.Query[session](c, "list-sessions")
	if err != nil {
		return err
	}
	var left []string
	for _, s := range sessions {
		if sidebar.Names(s.StartedBy, id, a.Session, a.Boss) {
			left = append(left, s.Name)
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("%s still has workers (%s): it closes them first", a.Session, strings.Join(left, ", "))
	}
	return nil
}

// Delivery is whether a worktree's work is delivered, as `dev delivered --json` reports it.
type Delivery struct {
	Delivered bool   `json:"delivered"`
	Head      string `json:"head,omitempty"`
	Reason    string `json:"reason"`       // how it is delivered, or why not
	PR        int    `json:"pr,omitempty"` // the PR/MR delivering it; 0 when HEAD is in the base branch or not delivered
}

// Delivered runs Close's non-tmux checks on the worktree at path (under .claude/worktrees).
func Delivered(path string) (Delivery, error) {
	var d Delivery
	mainRoot, wt, ok := worktree.SessionWorktree(path)
	if !ok {
		return d, d.refused(fmt.Errorf("%s isn't in a .claude/worktrees worktree", path))
	}
	base, _, err := worktree.FetchDefault(mainRoot)
	if err != nil {
		return d, d.refused(fmt.Errorf("can't check %s's commits: %w", wt, err))
	}
	head, pr, err := delivered(wt, base)
	d.Head = head
	if err != nil {
		return d, d.refused(err)
	}
	if dirty, err := worktree.Dirty(wt); err != nil || dirty {
		return d, d.refused(cmp.Or(err, fmt.Errorf("%s has uncommitted changes to tracked files", wt)))
	}
	if now, err := worktree.Head(wt); err != nil || now != head {
		return d, d.refused(cmp.Or(err, fmt.Errorf("%s got new commits while checking", wt)))
	}
	d.Delivered, d.Reason = true, "in "+base
	if pr.Number != 0 {
		d.PR, d.Reason = pr.Number, fmt.Sprintf("%s #%d %s", pr.Kind, pr.Number, pr.State)
	}
	return d, nil
}

// refused records err as d's reason and returns it.
func (d *Delivery) refused(err error) error {
	d.Reason = err.Error()
	return err
}

// delivered returns wt's HEAD (also on an error, once read) when it is in base, or is the head of an open or
// merged PR/MR (prDelivered), which it returns too; a zero change when HEAD is in base.
func delivered(wt, base string) (string, change, error) {
	// Read first: a HEAD moving on after it fails closable
	head, err := worktree.Head(wt)
	if err != nil {
		return "", change{}, err
	}
	merged, err := worktree.Merged(wt, base)
	if err != nil {
		return head, change{}, err
	}
	if merged {
		return head, change{}, nil
	}
	pr, err := prDelivered(wt, base, head)
	if err != nil {
		return head, change{}, fmt.Errorf("%s has commits that aren't in %s, and no PR/MR open or merged at its HEAD: %w", wt, base, err)
	}
	return head, pr, nil
}

// change is a PR or MR of a commit.
type change struct {
	Kind       string // PR or MR
	Number     int
	State      string // open, merged, closed or locked
	Head, Base string // head commit, base branch
}

// prDelivered returns the PR (gh) or MR (glab) with head as its head commit that is open, or merged into
// base's branch, as a squash or rebase merge leaves its commits out of base. Looked up by commit in origin's
// repository, so a PR from a fork to its upstream counts.
func prDelivered(wt, base, head string) (change, error) {
	kind, changes, err := changesOf(wt, head)
	if err != nil {
		return change{}, err
	}
	return matchingChange(kind, changes, base, head)
}

func matchingChange(kind string, changes []change, base, head string) (change, error) {
	branch := strings.TrimPrefix(base, "origin/")
	var why []string
	for _, c := range changes {
		switch {
		case c.Head != head:
			// HEAD behind the PR's head; an unpushed commit after it fails the lookup instead
			why = append(why, fmt.Sprintf("%s #%d is at %s, not at its HEAD %s", kind, c.Number, c.Head, head))
		case c.State == "open":
			return c, nil
		case c.State == "merged" && c.Base == branch:
			return c, nil
		case c.State == "merged":
			why = append(why, fmt.Sprintf("%s #%d was merged into %s", kind, c.Number, c.Base))
		default:
			why = append(why, fmt.Sprintf("%s #%d is %s", kind, c.Number, c.State))
		}
	}
	if len(why) == 0 {
		return change{}, fmt.Errorf("no %s has it", kind)
	}
	return change{}, errors.New(strings.Join(why, "; "))
}

// changesOf lists the PRs (gh, for github.com or a host gh is signed in to) or else MRs (glab) of origin's
// repository that contain commit head, returning "PR" or "MR" with them.
func changesOf(wt, head string) (string, []change, error) {
	remote, err := worktree.OriginURL(wt)
	if err != nil {
		return "", nil, err
	}
	host, repo, err := remoteRepo(remote)
	if err != nil {
		return "", nil, err
	}
	var changes []change
	if strings.EqualFold(host, "github.com") || ghHost(host) {
		out, err := sidebar.RunGH(wt, "api", "--hostname", host, "repos/"+repo+"/commits/"+head+"/pulls")
		if err != nil {
			return "", nil, err
		}
		var prs []struct {
			Number   int
			State    string  // open or closed
			MergedAt *string `json:"merged_at"`
			Head     struct {
				SHA  string
				Repo *ghRepo // nil once the head fork is deleted
			}
			Base struct {
				Ref  string
				Repo ghRepo
			}
		}
		if err := json.Unmarshal(out, &prs); err != nil {
			return "", nil, fmt.Errorf("gh api: %w", err)
		}
		for _, pr := range prs {
			// The commit's PRs in other forks of the network, e.g. one merged into another fork's main
			if !strings.EqualFold(pr.Base.Repo.FullName, repo) && (pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, repo)) {
				continue
			}
			if pr.MergedAt != nil {
				pr.State = "merged"
			}
			changes = append(changes, change{"PR", pr.Number, pr.State, pr.Head.SHA, pr.Base.Ref})
		}
		return "PR", changes, nil
	}
	out, err := sidebar.RunGLab(wt, "api", "--hostname", host, "projects/"+url.PathEscape(repo)+"/repository/commits/"+head+"/merge_requests")
	if err != nil {
		return "", nil, err
	}
	var mrs []struct {
		IID          int
		State        string // opened, merged, closed or locked
		SHA          string
		TargetBranch string `json:"target_branch"`
	}
	if err := json.Unmarshal(out, &mrs); err != nil {
		return "", nil, fmt.Errorf("glab api: %w", err)
	}
	for _, mr := range mrs {
		if mr.State == "opened" {
			mr.State = "open"
		}
		changes = append(changes, change{"MR", mr.IID, mr.State, mr.SHA, mr.TargetBranch})
	}
	return "MR", changes, nil
}

type ghRepo struct {
	FullName string `json:"full_name"`
}

// ghHost reports whether gh is signed in to host, e.g. a GitHub Enterprise one.
func ghHost(host string) bool {
	_, err := sidebar.RunGH("", "auth", "status", "--hostname", host)
	return err == nil
}

// remoteRepo splits a remote URL (https://, ssh:// or scp-like git@host:path) into its host and repository path.
func remoteRepo(remote string) (host, repo string, err error) {
	u, err := url.Parse(remote)
	switch {
	case err == nil && u.Host != "":
		host, repo = u.Hostname(), u.Path
		if u.Scheme == "http" || u.Scheme == "https" {
			// An API port; an ssh:// one isn't
			host = u.Host
		}
	case err == nil && u.Opaque == "":
		// A path or file:// URL
	default:
		if user, path, ok := strings.Cut(remote, ":"); ok && !strings.Contains(user, "/") {
			host, repo = user[strings.LastIndex(user, "@")+1:], path
		}
	}
	repo = strings.TrimSuffix(strings.Trim(repo, "/"), ".git")
	if host == "" || !strings.Contains(repo, "/") {
		return "", "", fmt.Errorf("origin %s isn't a GitHub or GitLab repository", remote)
	}
	return host, repo, nil
}

// sayErr prints a line on stderr, out of the way of --json.
func sayErr(line string) { fmt.Fprintln(os.Stderr, line) }

// killWorker is kill for a worker's close, whose worktree goes next; killed is also a kill whose sidebar update failed after it.
func killWorker(c *tmux.Client, session, to string, record sidebar.Ended) (dir string, killed bool, err error) {
	dir, err = kill(c, session, to, record)
	if err == nil {
		return dir, true, nil
	}
	if gone, _ := sidebar.Gone(c, session, record.Guard); gone {
		return dir, true, fmt.Errorf("killed %s, but its worktree remains: %w", session, err)
	}
	return dir, false, fmt.Errorf("killing %s: %w", session, err)
}

// kill switches the clients attached to session over to to, so they aren't detached with it, then closes it
// for good with record (sidebar.CloseUnasked), returning the record's directory. A guarded kill moves no client: one
// attached since the last check is the user looking at it, which its guard refuses (Rest).
func kill(c *tmux.Client, session, to string, record sidebar.Ended) (string, error) {
	if record.Guard != nil {
		return sidebar.CloseUnasked(c, session, record)
	}
	clients, err := c.Run("list-clients", "-t", tmux.SessionTarget(session), "-F", "#{client_name}")
	if err != nil {
		return "", err
	}
	for _, client := range strings.Fields(clients) {
		if to == "" { // a plain terminal has no session to move them to
			if _, err := c.Run("detach-client", "-t", client); err != nil {
				return "", err
			}
			continue
		}
		if _, err := c.Run("switch-client", "-c", client, "-t", tmux.SessionTarget(to)); err != nil {
			return "", err
		}
	}
	return sidebar.CloseUnasked(c, session, record)
}
