package sidebar

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/picker"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

// focusContent selects the first non-sidebar pane of session's active window (focus_content).
func focusContent(c *tmux.Client, client, session string) error {
	pane, err := firstContentPane(c, session)
	if err != nil {
		return err
	}
	if pane != "" {
		_, err = c.Run("select-pane", "-t", pane)
	}
	resetKeyTable(c, client)
	return err
}

// OpenPicker opens the dev picker in an 80%×60% rounded popup on client, "" meaning tmux's current
// client (open_new_popup): the sidebar's d/+ and `dev new`.
func OpenPicker(c *tmux.Client, client string) error {
	resetKeyTable(c, client)
	cmd, err := selfCommand()
	if err != nil {
		return err
	}
	args := append([]string{"display-popup"}, clientFlag("-c", client)...)
	_, err = c.Run(append(args, "-E", "-w", "80%", "-h", "60%", "-b", "rounded", "-e", picker.PopupGuard+"=1", "--", cmd)...)
	// display-popup exits with the picker's status, and the picker showed its own error in the popup;
	// its output goes to the popup, so stderr is tmux's own (e.g. a client gone since the snapshot).
	if e, ok := errors.AsType[*tmux.Error](err); ok && e.Stderr == "" {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil
		}
	}
	return err
}

// OpenItem opens item id of boss's list in its popup on client (dev todo show), refused unless it still reads text;
// it returns once the popup closes.
func OpenItem(client, boss string, id int, text string) error {
	return runDev("todo", "show", "--client", client, "--question", text, "--", boss, strconv.Itoa(id))
}

// OpenBoard opens the to do board in its popup on client (dev todo board), of bosses' lists or, with none, every
// boss's; it returns once the popup closes.
func OpenBoard(client string, bosses []string) error {
	return runDev(append([]string{"todo", "board", "--client", client, "--"}, bosses...)...)
}

// userEnv removes the agent markers that agent.InAgent checks so UI-triggered dev commands act as the user even when
// the tmux server inherited an agent's environment.
func userEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, "CLAUDECODE=") ||
			strings.HasPrefix(kv, agent.MarkerEnv+"=") ||
			strings.HasPrefix(kv, agent.OpenBotMarkerEnv+"=") ||
			strings.HasPrefix(kv, agent.BotMarkerEnv+"=") ||
			agent.IsToolMarker(kv)
	})
}

// runDev runs this dev with args as the user, failing with what it printed to stderr.
func runDev(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd := exec.Command(exe, args...)
	cmd.Env = userEnv(os.Environ())
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return errors.New(cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return nil
}

// Close closes target for client for good, the one close of every path (the sidebar's x/×, the previews' x,
// an agent's exit); a worktree no other session uses is asked about in the 70×8 close-worktree popup, which
// owns the rest (kill_session_by_name).
func Close(c *tmux.Client, client, current, target string) error {
	if target == "" {
		return nil
	}
	order, err := LoadOrder(c)
	if err != nil || len(order) == 0 {
		return err
	}
	if !slices.Contains(order, target) {
		return setSelected(c, current)
	}
	mainRoot, wt, ok, err := sessionWorktree(c, target)
	if err != nil {
		return err
	}
	var e Ended
	if ok {
		// A worktree another session still uses is closed plainly.
		shared, err := WorktreeShared(c, target, wt)
		if err != nil {
			return err
		}
		if shared {
			ok = false
			e.Worktree, e.Note = wt, "worktree kept: another session uses it"
		}
	}
	if !ok {
		e.log = true
		_, _, err := killNow(c, client, current, target, e)
		return err
	}
	cmd, err := CloseArgs{Client: client, Current: current, Target: target, MainRoot: mainRoot, Worktree: wt}.command()
	if err != nil {
		return err
	}
	args := append([]string{"display-popup"}, clientFlag("-c", client)...)
	_, err = c.Run(append(args, "-E", "-w", "70", "-h", "8", "-b", "rounded", "--", cmd)...)
	return err
}

// killNow archives e as target's record, then kills target, first switching client to the first other
// session in Order when target is current, and moves the selection (kill_session_now). killed=false means
// target is still there, so its worktree mustn't be removed, and has no record. record is the record's
// directory; a record it can't write leaves target open.
func killNow(c *tmux.Client, client, current, target string, e Ended) (killed bool, record string, err error) {
	order, err := LoadOrder(c)
	if err != nil {
		return false, "", err
	}
	// Before the kill, which may take this process with it, and while its panes still say what it ran
	record, undo, err := archive(c, target, e)
	if undo != nil {
		// A boss left open keeps its session: its later close writes the file anew
		defer func() {
			if !killed {
				err = errors.Join(err, undo())
			}
		}()
	}
	if err != nil {
		return false, "", fmt.Errorf("archiving %s: %w", target, err)
	}
	defer func() {
		if !killed {
			err, record = errors.Join(err, os.RemoveAll(record)), ""
		}
	}()
	// Logged before the kill, which may take this process with it; a kill that fails leaves the line
	ran := false
	kill := func() error {
		if e.log {
			logClose(c, client, record)
		}
		run := func() error {
			ran = true
			return killSession(c, target, order, e.Guard)
		}
		if e.Guard != nil && e.Guard.Last != nil {
			return e.Guard.Last(run)
		}
		return run()
	}
	if isLast(order, target) {
		// No session left: nothing to switch to or select
		err = kill()
		if !ran {
			return false, record, err
		}
		// The kill may have hit the tmux command running it, in target's pane; a guarded one may not have killed
		if err != nil || e.Guard != nil {
			gone, unknown := Gone(c, target, e.Guard)
			if gone {
				err = nil
			} else if err = errors.Join(err, unknown); err == nil {
				return false, record, nil
			}
		}
		return err == nil, record, err
	}
	replacement := current
	if target == current {
		i := slices.IndexFunc(order, func(name string) bool { return name != target })
		if i < 0 {
			showMessage(c, client, "No replacement session available")
			return false, record, nil
		}
		replacement = order[i]
		// Like bash's `|| true`: kill-session below still runs and has-session reports the outcome.
		_, _ = c.Run(append(append([]string{"switch-client"}, clientFlag("-c", client)...), "-t", tmux.SessionTarget(replacement))...)
		resetKeyTable(c, client)
		// Now, because killing the sidebar's own session kills this process with it.
		if err := setSelected(c, replacement); err != nil {
			return false, record, err
		}
	}
	// has-session below decides whether it is gone; killErr matters only if not. A has-session killed at its time limit
	// (a hung server) says nothing: the session counts as open, its worktree must stay
	killErr := kill()
	if !ran {
		return false, record, killErr
	}
	if e.Guard != nil {
		// It may have refused: only tmux's own word says it is gone
		gone, unknown := Gone(c, target, e.Guard)
		if killed = gone; !killed && (killErr != nil || unknown != nil) {
			return false, record, errors.Join(killErr, unknown)
		}
	} else {
		_, err = c.Run("has-session", "-t", tmux.SessionTarget(target))
		if tmux.TimedOut(err) {
			return false, record, errors.Join(killErr, err)
		}
		if killed = err != nil; !killed && killErr != nil {
			return false, record, killErr
		}
	}

	if replacement != "" {
		if _, err := c.Run("has-session", "-t", tmux.SessionTarget(replacement)); err == nil {
			return killed, record, setSelected(c, replacement)
		}
	}
	order, err = LoadOrder(c)
	if err != nil || len(order) == 0 {
		return killed, record, err
	}
	return killed, record, setSelected(c, order[0])
}

var sessionID = regexp.MustCompile(`^\$[0-9]+$`)

// Gone asks tmux whether session is closed, after a kill that failed or may have refused. Any exit status says so but
// that of a call killed at its time limit; a tmux that didn't run says nothing. After a guarded kill, which nobody
// asked for, only tmux's own word does ("can't find session", no session at all, no server), for the guard's session
// id and for the name: a renamed session keeps its id, a restored one its name, and whatever else went wrong must not
// remove a live session's worktree. unknown is why a guarded kill's outcome can't be told, nil when it is still there.
func Gone(c *tmux.Client, session string, guard *Guard) (gone bool, unknown error) {
	if guard == nil {
		_, err := c.Run("has-session", "-t", tmux.SessionTarget(session))
		_, ok := errors.AsType[*exec.ExitError](err)
		return ok && !tmux.TimedOut(err), nil
	}
	if !sessionID.MatchString(guard.Session) {
		return false, fmt.Errorf("guarded kill of %s: %q is no tmux session id", session, guard.Session)
	}
	for _, target := range []string{guard.Session, tmux.SessionTarget(session)} {
		_, err := c.Run("has-session", "-t", target)
		if err == nil {
			return false, nil
		}
		if !tmux.IsNoTarget(err) && !tmux.IsNoSession(err) && !tmux.IsNoServer(err) {
			return false, fmt.Errorf("can't tell whether %s is gone: %w", session, err)
		}
	}
	return true, nil
}

// logClose writes the close of the worker in record to the selector log, as dev agent close does itself; none for a boss
// or a session no coordinator started. A failed write only warns on client.
func logClose(c *tmux.Client, client, record string) {
	e, err := readRecord(record)
	if err == nil && (e.Boss || e.StartedBy == "") {
		return
	}
	if err == nil {
		err = selector.Log(selector.Entry{Event: "close", Session: e.Session, Project: e.Project})
	}
	if err != nil {
		showMessage(c, client, "⚠ selector log: "+err.Error())
	}
}

func isLast(order []string, target string) bool {
	return len(order) == 1 && order[0] == target
}

// lastSave becomes the save in its arguments, so dev is the job's own process, the only one a server stopped meanwhile
// SIGTERMs. The loop left behind turns exit-empty back on once that process is gone, also when dev is gone from its path.
const lastSave = `p=$$; (while kill -0 $p; do sleep 0.2; done; tmux set-option -g exit-empty on) >/dev/null 2>&1 & exec "$@"`

// killSession closes session for good: `dev resurrect snapshot` saves once it is gone, so the next restore
// leaves it out. With exit-empty on (tmux's default), the last session's kill turns it off to hold the server up for
// that save, which records no sessions; lastSave turns it back on and the server exits. With guard, the kill is
// guard's (Guard).
func killSession(c *tmux.Client, session string, order []string, guard *Guard) error {
	save, err := selfCommand("resurrect", "snapshot")
	if err != nil {
		return err
	}
	var hold []string
	if isLast(order, session) {
		exitEmpty, err := c.Run("show-option", "-gv", "exit-empty")
		if err != nil {
			return err
		}
		if strings.TrimSpace(exitEmpty) == "on" {
			// After the kill, so a failed one changes nothing: the server looks for sessions only once the whole command ran
			hold = []string{"set-option", "-g", "exit-empty", "off", ";"}
			save = "exec " + tmux.ShellJoin("sh", "-c", lastSave) + " sh " + save
		}
	}
	// One command: the save is queued even when the kill takes this process with it (the sidebar's session)
	kill := []string{"kill-session", "-t", tmux.SessionTarget(session)}
	if guard != nil {
		if !sessionID.MatchString(guard.Session) {
			return fmt.Errorf("guarded kill of %s: %q is no tmux session id", session, guard.Session)
		}
		kill = []string{"if-shell", "-F", "-t", guard.Pane, guard.If, "kill-session -t '" + guard.Session + "'"}
	}
	args := append(append(kill, ";"), hold...)
	// run-shell expands formats: a # in a path stays literal as ##
	_, err = c.Run(append(args, "run-shell", "-b", strings.ReplaceAll(save, "#", "##"))...)
	return err
}

// sessionWorktree returns the main checkout and worktree of session's first content pane when it
// runs in a .claude/worktrees worktree (session_worktree).
func sessionWorktree(c *tmux.Client, session string) (mainRoot, wtPath string, ok bool, err error) {
	pane, err := firstContentPane(c, session)
	if err != nil || pane == "" {
		return "", "", false, err
	}
	path, err := c.Run("display-message", "-t", pane, "-p", "#{pane_current_path}")
	if err != nil {
		return "", "", false, err
	}
	mainRoot, wtPath, ok = worktree.SessionWorktree(strings.TrimSuffix(path, "\n"))
	return mainRoot, wtPath, ok, nil
}

// WorktreeShared reports whether a pane of another session runs in wtPath or below it.
func WorktreeShared(c *tmux.Client, session, wtPath string) (bool, error) {
	panes, err := tmux.Query[struct {
		Session string `tmux:"session_name"`
		Path    string `tmux:"pane_current_path"`
	}](c, "list-panes", "-a")
	if err != nil {
		return false, err
	}
	for _, p := range panes {
		if p.Session != session && (p.Path == wtPath || strings.HasPrefix(p.Path, wtPath+"/")) {
			return true, nil
		}
	}
	return false, nil
}

// rename opens client's command prompt, prefilled with target's name, to rename it (rename_selected_session).
// A boss keeps its name: its workers and dev boss find it by it.
func rename(c *tmux.Client, client, target string) error {
	if target == "" {
		return nil
	}
	boss, err := c.Run("show-option", "-qv", "-t", tmux.SessionTarget(target), OptHerd)
	if err != nil {
		return err
	}
	if strings.TrimSpace(boss) != "" {
		_, err := c.Run(append(append([]string{"display-message"}, clientFlag("-c", client)...),
			target+" is a boss: it keeps its name, which its workers and dev boss find it by")...)
		return err
	}
	args := append([]string{"command-prompt"}, clientFlag("-t", client)...)
	// The template is parsed as a tmux command, so the target is quoted for it; '' quoting nests in tmux as in sh.
	template := "rename-session -t " + tmux.ShellJoin(tmux.SessionTarget(target)) + " -- '%%'"
	_, err = c.Run(append(args, "-I", target, "-p", "Rename session:", template)...)
	return err
}

// clientFlag is flag client, or nothing when client is "" so tmux picks its current client.
func clientFlag(flag, client string) []string {
	if client == "" {
		return nil
	}
	return []string{flag, client}
}

// resetKeyTable puts client back in the root key table, as bash did after each action.
func resetKeyTable(c *tmux.Client, client string) {
	// Like bash's `|| true`: a client that detached meanwhile has no key table to reset.
	_, _ = c.Run(append(append([]string{"switch-client"}, clientFlag("-c", client)...), "-T", "root")...)
}
