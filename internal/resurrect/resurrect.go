// Package resurrect keeps what tmux-resurrect doesn't restore — each dev session's @project, its
// sidebar, the boss that started it and the model and effort its Claude started with, each boss, and each agent pane's conversation — in a .dev file next to every snapshot, and rebuilds them
// after a restore (dev-resurrect.sh). Each function runs as a resurrect hook; every failure is warned in
// tmux before it is returned.
package resurrect

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/ptywrap"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// Save writes <snapshot>.dev: a "session<TAB>project<TAB>window.pane" line per session with a @project or
// a boss, the position empty while its sidebar is hidden, then a startedByPrefix line per worker a boss
// started, a startedWithPrefix line per session whose Claude started with a model or effort, a bossPrefix
// line per boss with role-marked panes and an agentPrefix line per live agent pane with a recorded session, then
// a waitPrefix line when that pane holds a planned wait.
// A snapshot identical to the last one is deleted by save.sh, so its state goes to the last one's .dev instead. A failure keeps the previous file. It runs in every save, so it also keeps a save from
// leaving last dangling or on an older snapshot (see settle).
func Save(c *tmux.Client, snapshot string) error {
	if info, err := os.Stat(snapshot); err != nil || !info.Mode().IsRegular() {
		return fail(c, "snapshot '"+snapshot+"' missing, dev state not saved", err)
	}
	// Inside Snapshot's save.sh the lock is Snapshot's: taking it again would deadlock until snapshotTimeout
	if os.Getenv(snapshotGuard) == "" {
		lock, err := lockSnapshots()
		if err != nil {
			return fail(c, err.Error()+", dev state not saved", nil)
		}
		defer func() { _ = lock.Close() }()
	}
	superseded, err := settle(snapshot)
	if err != nil {
		return fail(c, "cannot settle "+snapshot+" with last, dev state not saved", err)
	}
	if superseded {
		return nil
	}
	sessions, err := tmux.Query[struct {
		Name      string `tmux:"session_name"`
		Project   string `tmux:"@project"`
		Sidebar   string `tmux:"@sidebar_pane"`
		ID        string `tmux:"session_id"`
		StartedBy string `tmux:"@dev_started_by"`
		Herd      string `tmux:"@dev_herd"`
		Outside   string `tmux:"@dev_started_outside"`
		Model     string `tmux:"@dev_model"`
		Effort    string `tmux:"@dev_effort"`
		Agent     string `tmux:"@dev_boss_agent"`
	}](c, "list-sessions")
	if err != nil {
		return fail(c, "list-sessions failed, dev state not saved", err)
	}
	type pane struct {
		Session     string `tmux:"session_name"`
		ID          string `tmux:"pane_id"`
		Window      string `tmux:"window_index"`
		Index       string `tmux:"pane_index"`
		Command     string `tmux:"pane_current_command"`
		Path        string `tmux:"pane_current_path"`
		AgentCmd    string `tmux:"@agent_cmd"`
		AgentID     string `tmux:"@agent_session"`
		Transcript  string `tmux:"@agent_transcript"`
		AgyStarted  string `tmux:"@dev_agy_mem_init"`
		BossPane    string `tmux:"@dev_boss_pane"`
		WaitUntil   string `tmux:"@dev_wait_until"`
		WaitReason  string `tmux:"@dev_wait_reason"`
		CodexThread string `tmux:"@dev_codex_thread"`
		CodexFile   string `tmux:"@dev_codex_transcript"`
		CodexHome   string `tmux:"@dev_codex_home"`
		CodexBin    string `tmux:"@dev_codex_bin"`
		CodexSaved  string `tmux:"@dev_codex_saved"`
	}
	panes, err := tmux.Query[pane](c, "list-panes", "-a")
	// With no session left (the sidebar closed the last one) list-panes -a fails, and there's nothing to save
	if err != nil && len(sessions) > 0 {
		return fail(c, "list-panes failed, dev state not saved", err)
	}
	// Keyed by session too: a window linked into another session lists its panes there at another index
	type sessionPane struct{ session, id string }
	pos := map[sessionPane]string{}
	type sessionRole struct{ session, role string }
	roles := map[sessionRole]pane{}
	for _, p := range panes {
		pos[sessionPane{p.Session, p.ID}] = p.Window + "." + p.Index
		if p.BossPane != "" {
			roles[sessionRole{p.Session, p.BossPane}] = p
		}
	}
	var b strings.Builder
	for _, s := range sessions {
		if s.Project == "" && s.Herd == "" {
			continue
		}
		// A stale id means the sidebar is gone, which is the same as hidden
		fmt.Fprintf(&b, "%s\t%s\t%s\n", s.Name, s.Project, pos[sessionPane{s.Name, s.Sidebar}])
	}
	bosses := map[string]string{} // id → name
	herds := map[string]bool{}    // by name
	for _, s := range sessions {
		if s.Herd != "" {
			bosses[s.ID] = s.Name
			herds[s.Name] = true
		}
	}
	for _, s := range sessions {
		// A session id means nothing after a restart: an older version's id of a live boss becomes its name
		boss := s.StartedBy
		if sidebar.IsSessionID(boss) {
			boss = bosses[boss]
		}
		if boss == "" {
			continue
		}
		fmt.Fprintf(&b, "%s\t%s\t%s", startedByPrefix, s.Name, boss)
		if s.Outside != "" {
			fmt.Fprint(&b, "\t"+outsideMark)
		}
		fmt.Fprintln(&b)
	}
	for _, s := range sessions {
		if s.Model != "" || s.Effort != "" {
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", startedWithPrefix, s.Name, s.Model, s.Effort)
		}
	}
	for _, s := range sessions {
		coordinator, previews := roles[sessionRole{s.Name, herd.RoleCoordinator}], roles[sessionRole{s.Name, herd.RolePreviews}]
		if s.Herd == "" || coordinator.ID == "" || previews.ID == "" {
			continue
		}
		fields := []string{bossPrefix, s.Name, coordinator.Window + "." + coordinator.Index, previews.Window + "." + previews.Index}
		if s.Agent != "" {
			fields = append(fields, s.Agent)
		}
		if s.Agent == agent.Codex {
			// Codex's hook records its binary even when it uses the default home.
			if coordinator.CodexBin != "" {
				fields = append(fields, codexFields(coordinator.CodexThread, coordinator.CodexFile, coordinator.Path, coordinator.CodexHome))
			} else if saved, err := strconv.Unquote(coordinator.CodexSaved); err == nil {
				fields = append(fields, saved)
			}
		}
		fmt.Fprintln(&b, strings.Join(fields, "\t"))
	}
	// A coordinator's line goes under its boss, which restores it, wherever else its window is linked
	coordinatorOf := map[string]string{} // pane id → boss
	for _, p := range panes {
		if p.BossPane == herd.RoleCoordinator && herds[p.Session] {
			coordinatorOf[p.ID] = p.Session
		}
	}
	saved := map[string]bool{}
	for _, p := range panes {
		// Once per pane, under the first session listing a linked window; a crash's leftover isn't live. Both Claude
		// and agy panes record their conversations.
		boss, ok := coordinatorOf[p.ID]
		var kind string
		switch {
		case agent.ClaudeCommand(p.Command):
			kind = agent.Claude
		case agent.AgyCommand(p.Command):
			kind = agent.Agy
		}
		if p.AgentID == "" || p.Command != p.AgentCmd || kind == "" || saved[p.ID] || ok && boss != p.Session {
			continue
		}
		saved[p.ID] = true
		fmt.Fprintf(&b, "%s\t%s\t%s.%s\t%s\t%s\t%s\t%s", agentPrefix, p.Session, p.Window, p.Index,
			kind, p.AgentID, p.Transcript, p.Path)
		if kind == agent.Agy && p.AgyStarted != "" {
			fmt.Fprint(&b, "\t"+p.AgyStarted)
		}
		fmt.Fprintln(&b)
		if p.WaitUntil != "" {
			fmt.Fprintf(&b, "%s\t%s\t%s.%s\t%s\t%s\n", waitPrefix, p.Session, p.Window, p.Index, p.WaitUntil, p.WaitReason)
		}
	}
	dev := devPath(snapshot)
	err = os.WriteFile(dev+".tmp", []byte(b.String()), 0o644)
	if err == nil {
		err = os.Rename(dev+".tmp", dev)
	}
	if err != nil {
		return fail(c, "writing "+dev+" failed", err)
	}
	return nil
}

// devPath is where snapshot's state goes: next to it, or next to the last snapshot when save.sh will
// delete snapshot as identical to that one (it compares them right after this hook).
func devPath(snapshot string) string {
	target, ok := lastTarget(snapshot)
	if !ok {
		return snapshot + ".dev"
	}
	a, errA := os.ReadFile(snapshot)
	b, errB := os.ReadFile(target)
	// Like save.sh's cmp, an unreadable file counts as different
	if target == snapshot || errA != nil || errB != nil || !bytes.Equal(a, b) {
		return snapshot + ".dev"
	}
	return target + ".dev"
}

// lastTarget returns the file the last link next to snapshot points to (which may be gone), if last is a link.
func lastTarget(snapshot string) (string, bool) {
	last := filepath.Join(filepath.Dir(snapshot), "last")
	target, err := os.Readlink(last)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(last), target)
	}
	return filepath.Clean(target), true
}

// settle readies snapshot for save.sh's compare with last, right after this hook. save.sh names snapshots by the
// second, so a save in an earlier one's second rewrites its file, finds it identical to last (itself) and deletes
// it: settle removes such a last, so save.sh links it again as on a first save. A save that waited for a dev
// snapshot is superseded when last points to a later snapshot, or that snapshot's save.sh deleted this second's
// file as identical: snapshot becomes a hard link of last's file, so save.sh deletes it rather than putting last
// back on an older layout, and the dev state stays that snapshot's.
func settle(snapshot string) (superseded bool, err error) {
	target, ok := lastTarget(snapshot)
	if !ok {
		return false, nil
	}
	snapshot = filepath.Clean(snapshot)
	if target == snapshot {
		// Gone already: another save's ln -fs replaced it after the check
		if err := os.Remove(filepath.Join(filepath.Dir(snapshot), "last")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		return false, nil
	}
	_, err = os.Stat(snapshot)
	gone := errors.Is(err, fs.ErrNotExist)
	if err != nil && !gone {
		return false, err
	}
	// A dangling last is left for save.sh to link to snapshot
	if _, err := os.Stat(target); err != nil || !gone && filepath.Base(target) <= filepath.Base(snapshot) {
		return false, nil
	}
	if !gone {
		if err := os.Remove(snapshot); err != nil {
			return false, err
		}
	}
	return true, os.Link(target, snapshot)
}

// Prune deletes .dev files whose snapshot is gone (save.sh deletes one identical to the last).
func Prune(c *tmux.Client) error {
	if err := prune(); err != nil {
		warn(c, "prune: "+err.Error())
		return fmt.Errorf("resurrect: prune: %w", err)
	}
	return nil
}

func prune() error {
	dir, err := helper("resurrect_dir")
	if err != nil {
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".dev") {
			continue
		}
		state := filepath.Join(dir, f.Name())
		_, err := os.Stat(strings.TrimSuffix(state, ".dev"))
		if errors.Is(err, fs.ErrNotExist) {
			err = os.Remove(state)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// PreRestore records the live sessions, which Restore must leave alone.
func PreRestore(c *tmux.Client) error {
	live, err := livePath()
	if err != nil {
		return fail(c, "state dir unknown, sidebars will not be rebuilt", err)
	}
	if err := os.MkdirAll(filepath.Dir(live), 0o755); err != nil {
		return fail(c, "cannot create "+filepath.Dir(live), err)
	}
	sessions, err := c.Run("list-sessions", "-F", "#{session_name}")
	if err != nil {
		return fail(c, "list-sessions failed, sidebars will not be rebuilt", err)
	}
	if err := os.WriteFile(live, []byte(sessions), 0o644); err != nil {
		return fail(c, "writing "+live+" failed", err)
	}
	return nil
}

// Restore restarts the bosses, records again who started each session, and restarts the agents, then sets @project, undoes
// restored zooms and rebuilds the sidebar of each session in the last snapshot's .dev file that the restore created,
// preserving its active window and focus, and records again the model and effort its agent started with.
func Restore(c *tmux.Client) error {
	return restore(c, nil)
}

func restore(c *tmux.Client, checkManager managerPreflight) error {
	last, err := helper("last_resurrect_file")
	if err != nil {
		return fail(c, "last snapshot unknown, sidebars not rebuilt", err)
	}
	link, err := os.Readlink(last)
	if err != nil {
		// Like bash's readlink: no snapshot link, so no dev state to restore
		return nil
	}
	if !filepath.IsAbs(link) {
		link = filepath.Join(filepath.Dir(last), link)
	}
	state := link + ".dev"
	// Snapshots taken before these hooks existed have no dev state
	if info, err := os.Stat(state); errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(state)
	if err != nil {
		return fail(c, "reading "+state+" failed", err)
	}
	live, err := livePath()
	if err != nil {
		return fail(c, "state dir unknown, sidebars not rebuilt", err)
	}
	liveData, err := os.ReadFile(live)
	if err != nil {
		return fail(c, "pre-restore hook did not run, sidebars not rebuilt", err)
	}
	shell, err := c.Run("show-option", "-gv", "default-shell")
	if err != nil {
		return fail(c, "default-shell unknown, sidebars not rebuilt", err)
	}
	shell = filepath.Base(strings.TrimSpace(shell))

	liveSessions := strings.Split(string(liveData), "\n")
	entries, agents, startedBy, bosses, starts, waits := parseState(string(data))
	var errs []error
	if !slices.Contains(liveSessions, herd.Manager) && hasCodexManager(bosses) {
		// A refused or competing manager must also be left alone by every later pass.
		liveSessions = append(liveSessions, herd.Manager)
		if err := restoreManager(c, bosses, entries, starts[herd.Manager], shell, checkManager); err != nil {
			warn(c, herd.Manager+": "+err.Error())
			errs = append(errs, err)
		}
	}
	// First: rebuilding a sidebar renumbers its window's panes, and agents and bosses are saved by position.
	// A coordinator restarts with its boss, or as a plain agent when the saved agent can resume on its own.
	type slot struct{ session, pos string }
	adopted := map[slot]bool{}
	for _, b := range bosses {
		if slices.Contains(liveSessions, b.Session) {
			continue
		}
		tried, err := restoreBoss(c, b, agents, starts[b.Session], shell)
		if err != nil {
			warn(c, b.Session+": "+err.Error())
			errs = append(errs, err)
		}
		adopted[slot{b.Session, b.Coordinator}] = tried
	}
	agents = slices.DeleteFunc(agents, func(a agentEntry) bool { return adopted[slot{a.Session, a.Pos}] })
	// Before its agent starts: a fresh one's first hook reads it
	for _, w := range startedBy {
		if slices.Contains(liveSessions, w.Session) {
			continue
		}
		if _, err := c.Run("has-session", "-t", "="+w.Session); err != nil {
			continue
		}
		set := []string{"set-option", "-t", tmux.SessionTarget(w.Session), herd.OptStartedBy, w.Boss}
		if w.Outside {
			set = append(set, ";", "set-option", "-t", tmux.SessionTarget(w.Session), herd.OptStartedOutside, "1")
		}
		if _, err := c.Run(set...); err != nil {
			warn(c, w.Session+": @dev_started_by not set")
			errs = append(errs, err)
		}
	}
	if err := resumeAgents(c, agents, entries, startedBy, starts, liveSessions, shell); err != nil {
		errs = append(errs, err)
	}
	// By position too, before a sidebar's rebuild renumbers the panes; without @agent_prompts to compare, as the
	// resumed agent counts its own
	for _, w := range waits {
		if slices.Contains(liveSessions, w.Session) {
			continue
		}
		target := tmux.SessionTarget(w.Session) + w.Pos
		if _, err := c.Run("set-option", "-p", "-t", target, wait.OptUntil, w.Until, ";", "set-option", "-p", "-t", target, wait.OptReason, w.Reason); err != nil {
			warn(c, w.Session+":"+w.Pos+": planned wait not restored")
			errs = append(errs, err)
		}
	}
	for _, e := range entries {
		// Sessions that were live before the restore are untouched by it — leave them alone
		if slices.Contains(liveSessions, e.Session) {
			continue
		}
		if err := restoreSession(c, e, shell, shellIdentity{}); err != nil {
			warn(c, e.Session+": "+err.Error())
			errs = append(errs, err)
		}
	}
	for _, session := range slices.Sorted(maps.Keys(starts)) {
		if slices.Contains(liveSessions, session) {
			continue
		}
		if _, err := c.Run("has-session", "-t", "="+session); err != nil {
			continue
		}
		if _, err := c.Run(starts[session].SetOptions(tmux.SessionTarget(session))...); err != nil {
			warn(c, session+": "+agent.OptModel+" and "+agent.OptEffort+" not set")
			errs = append(errs, err)
		}
	}
	if err := os.Remove(live); err != nil {
		warn(c, err.Error())
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("resurrect: %w", err)
	}
	return nil
}

// restoreSession sets e's @project, undoes its zooms and rebuilds its sidebar. The problems bash
// warned about are warned here; it returns the tmux failures bash didn't check.
func restoreSession(c *tmux.Client, e entry, shell string, expected shellIdentity) error {
	target := tmux.SessionTarget(e.Session)
	// Resurrect didn't create it (it existed or failed to restore): nothing to rebuild
	if _, err := c.Run("has-session", "-t", "="+e.Session); err != nil {
		return nil
	}
	if e.Project != "" {
		if _, err := c.Run("set-option", "-t", target, "@project", e.Project); err != nil {
			warn(c, e.Session+": @project not set")
			return nil
		}
	}
	windows, err := tmux.Query[struct {
		Index  string `tmux:"window_index"`
		Zoomed bool   `tmux:"window_zoomed_flag"`
	}](c, "list-windows", "-t", target)
	if err != nil {
		return &stepError{"list-windows", err}
	}
	// Zooms come back unmarked (compact mode would never undo them); the next client decides again
	for _, w := range windows {
		if !w.Zoomed {
			continue
		}
		if _, err := c.Run("resize-pane", "-Z", "-t", target+w.Index); err != nil {
			return &stepError{"unzoom " + target + w.Index, err}
		}
	}
	if e.Pos == "" {
		return nil
	}
	return rebuildSidebar(c, e, shell, expected)
}

// rebuildSidebar replaces the bare shell resurrect restored in e's sidebar slot with a live sidebar.
func rebuildSidebar(c *tmux.Client, e entry, shell string, expected shellIdentity) error {
	target := tmux.SessionTarget(e.Session)
	index, _, _ := strings.Cut(e.Pos, ".")
	window, slot := target+index, target+e.Pos
	out, err := display(c, slot, "#{pane_current_command}"+tmux.Sep+"#{pane_id}")
	command, slotID, _ := strings.Cut(out, tmux.Sep)
	if err != nil || command != shell {
		warn(c, e.Session+":"+e.Pos+" is not the old sidebar's bare shell, sidebar not rebuilt")
		return nil
	}
	active, err := display(c, target, "#{window_index}")
	if err != nil {
		return &stepError{"active window", err}
	}
	focus, err := display(c, window, "#{pane_id}")
	if err != nil {
		return &stepError{"active pane of " + window, err}
	}
	if focus == slotID {
		focus = ""
	}
	if expected.id != "" {
		current, err := display(c, slot, "#{pane_id}"+tmux.Sep+"#{pane_pid}"+tmux.Sep+"#{pane_current_command}")
		if err != nil || current != expected.id+tmux.Sep+expected.pid+tmux.Sep+shell {
			return errors.New("sidebar shell changed during manager restore")
		}
		slot = expected.id
	}
	if _, err := c.Run("kill-pane", "-t", slot); err != nil {
		return &stepError{"kill-pane " + slot, err}
	}
	// Ensure splits the current window and focuses the new sidebar
	if _, err := c.Run("select-window", "-t", window); err != nil {
		return &stepError{"select-window " + window, err}
	}
	from, err := resolveOrigin(c, "")
	if err != nil {
		// Like bash's display-message 2>/dev/null: no origin, so focus isn't given back to one
		from = sidebar.Origin{}
	}
	if err := ensureSidebar(c, e.Session, from); err != nil {
		warn(c, e.Session+": sidebar not created")
	}
	if focus != "" {
		if _, err := c.Run("select-pane", "-t", focus); err != nil {
			return &stepError{"select-pane " + focus, err}
		}
	}
	if _, err := c.Run("select-window", "-t", target+active); err != nil {
		return &stepError{"select-window " + target + active, err}
	}
	return nil
}

// stagger spaces agent restarts, so many agents don't start at once.
var stagger = 100 * time.Millisecond

var (
	processEntry = regexp.MustCompile(`"[^"]*"|'[^']*'|\S+`)
	namesClaude  = regexp.MustCompile(`\bclaude([^\w-]|$)`)
)

// restartsClaude reports whether resurrect restarts claude itself under procs, its process list: ":all:",
// or an entry whose match part (before "->") names claude.
func restartsClaude(procs string) bool {
	for _, e := range processEntry.FindAllString(procs, -1) {
		e = strings.Trim(e, `"'`)
		match, _, _ := strings.Cut(e, "->")
		if e == ":all:" || namesClaude.MatchString(match) {
			return true
		}
	}
	return false
}

// workerFable is the claude_on_fable state by the figure dev last kept (a restore asks claude nothing), nil when off.
func workerFable(c *tmux.Client) *selector.Fable {
	path, err := config.DefaultPath()
	var cfg config.SelectorConfig
	if err == nil {
		cfg, err = config.Selector(path)
	}
	var fable *selector.Fable
	if err == nil {
		fable, err = selector.ConfiguredFable(context.Background(), cfg, time.Now(), false)
	}
	if err != nil {
		warn(c, "claude_on_fable skipped, workers' subagents stay on "+agent.SonnetSubagentModel+": "+err.Error())
	}
	return fable
}

func workerTrimpathRoots(c *tmux.Client, entries []entry) map[string]string {
	path, err := config.DefaultPath()
	var projects []config.Project
	if err == nil {
		projects, err = config.Load(path, nil)
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			warn(c, "worker Go flags skipped: "+err.Error())
		}
		return nil
	}
	roots := make(map[string]string)
	for _, e := range entries {
		p, ok := config.Find(projects, e.Project)
		// A boss started by the manager also has startedBy when it falls back to a plain agent.
		if !ok || !p.WorkerGoTrimpath || e.Session == herd.SessionName(e.Project) {
			continue
		}
		dir, err := p.Dir()
		if err != nil {
			warn(c, e.Session+": worker Go flags skipped: "+err.Error())
			continue
		}
		roots[e.Session] = filepath.Clean(dir)
	}
	return roots
}

// resumeAgents types each saved agent's resume command (as agent.Typed has it) into its restored pane, in a session the restore
// created; a pane back in another directory gets a fresh agent, as its conversation is stored by directory.
// Nothing is restarted while resurrect restarts claude itself: two commands would be typed into one pane.
// A worker (in startedBy) resumes without Remote Control, as it started, and each agent with its Start's args
// (starts, by session: only --effort when resumed); a clean exit closes the session, as at its start.
func resumeAgents(c *tmux.Client, agents []agentEntry, entries []entry, startedBy []startedByEntry, starts map[string]agent.Start, live []string, shell string) error {
	if len(agents) == 0 {
		return nil
	}
	// Resurrect restarts both lists
	procs, err := c.Run("show-option", "-gqv", "@resurrect-default-processes", ";", "show-option", "-gqv", "@resurrect-processes")
	if err != nil {
		warn(c, "@resurrect-processes unknown, agents not restarted")
		return &stepError{"show-option @resurrect-processes", err}
	}
	if restartsClaude(procs) {
		warn(c, "@resurrect-processes restarts claude, agents not resumed: remove its claude entry")
		return nil
	}
	argv, err := ptywrap.ClosingArgv()
	if err != nil {
		warn(c, "dev executable unknown, agents not restarted")
		return &stepError{"dev pty-wrap", err}
	}
	wrap := tmux.ShellJoin(argv...)
	exe, err := os.Executable()
	if err != nil {
		warn(c, "dev executable unknown, agents not restarted")
		return &stepError{"dev executable", err}
	}
	var roots map[string]string
	var fable *selector.Fable
	if len(startedBy) > 0 {
		roots = workerTrimpathRoots(c, entries)
		fable = workerFable(c)
	}
	var errs []error
	started := false
	for _, a := range agents {
		if slices.Contains(live, a.Session) {
			continue
		}
		pane, path, ok := bareShell(c, tmux.SessionTarget(a.Session)+a.Pos, shell)
		if !ok {
			warn(c, a.Session+":"+a.Pos+" is not the agent's bare shell, agent not restarted")
			continue
		}
		id := a.ID
		if path != a.Path {
			id = ""
		}
		workerExe := ""
		if slices.ContainsFunc(startedBy, func(w startedByEntry) bool { return w.Session == a.Session }) {
			workerExe = exe
		}
		cmd, resumed, err := agent.ResumeCommand(a.Kind, id, a.Transcript, a.Session, path, workerExe, fable.Subagent(starts[a.Session].Model), starts[a.Session])
		if err != nil {
			warn(c, a.Session+":"+a.Pos+": "+err.Error()+", conversation "+a.ID+" not restarted")
			continue
		}
		if !resumed {
			warn(c, a.Session+":"+a.Pos+": conversation "+a.ID+" not resumed (directory changed or transcript gone), fresh agent")
		}
		if resumed && a.AgyStarted != "" {
			// Its conversation has that start text already
			if _, err := c.Run("set-option", "-p", "-t", pane, inbox.OptAgyMemInit, a.AgyStarted); err != nil {
				warn(c, a.Session+":"+a.Pos+": "+inbox.OptAgyMemInit+" not set, its start text comes again: "+err.Error())
			}
		}
		if started {
			time.Sleep(stagger)
		}
		started = true
		if a.Kind == agent.Claude {
			cmd = wrap + " " + cmd
		}
		root, optedIn := roots[a.Session]
		trimpath := workerExe != "" && optedIn && (path == root || strings.HasPrefix(path, root+"/"))
		line, remove, err := agent.Typed(config.StateDir, agent.Marked(a.Kind, cmd, trimpath))
		if err != nil {
			err = &stepError{"start file " + a.Session + ":" + a.Pos, err}
			warn(c, err.Error())
			errs = append(errs, err)
			continue
		}
		if _, err := c.Run("send-keys", "-t", pane, "-l", line, ";", "send-keys", "-t", pane, "Enter"); err != nil {
			err = &stepError{"send-keys " + a.Session + ":" + a.Pos, errors.Join(err, remove())}
			warn(c, err.Error())
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// restoreBoss makes b's session a boss again when its coordinator and previews panes came back as bare
// shells: the coordinator resumes its saved conversation (Codex's in b, else agents, by position) when it can, else
// starts fresh, either way with start's args. tried reports that its coordinator isn't to be resumed as a plain agent.
func restoreBoss(c *tmux.Client, b bossEntry, agents []agentEntry, start agent.Start, shell string) (tried bool, err error) {
	target := tmux.SessionTarget(b.Session)
	if _, err := c.Run("has-session", "-t", "="+b.Session); err != nil {
		return false, nil
	}
	kind := cmp.Or(b.Agent, agent.Claude)
	if kind != agent.Claude && kind != agent.Agy && kind != agent.Codex {
		project := strings.TrimPrefix(b.Session, "boss-")
		warn(c, b.Session+": a "+b.Agent+" boss, not restarted: kill the session, then dev boss "+project+" --agent "+b.Agent)
		return true, nil
	}
	var panes, paths [2]string
	for i, pos := range []string{b.Coordinator, b.Previews} {
		var ok bool
		if panes[i], paths[i], ok = bareShell(c, target+pos, shell); !ok {
			warn(c, b.Session+":"+pos+" is not the boss's bare shell, boss not restored")
			return kind == agent.Codex, nil
		}
	}
	if kind == agent.Codex {
		var args []string
		var thread, file string
		// codex resume exits on a thread it can't find, which would close the coordinator's pane
		if b.CodexPath == paths[0] && agent.ResumeArgs(b.CodexThread, b.CodexFile) != nil {
			thread, file = b.CodexThread, b.CodexFile
			args = []string{"resume", thread}
		} else if b.CodexThread != "" {
			warn(c, b.Session+":"+b.Coordinator+": conversation "+b.CodexThread+" not resumed (directory changed or transcript gone), fresh coordinator")
		}
		if err := adoptBoss(c, b.Session, panes[0], panes[1], kind, append(args, start.CodexArgs()...), b.CodexHome); err != nil {
			return true, &stepError{"boss", err}
		}
		if b.CodexHome != nil {
			if _, err := c.Run("set-option", "-p", "-t", panes[0], inbox.OptCodexSaved, strconv.Quote(codexFields(thread, file, paths[0], *b.CodexHome))); err != nil {
				warn(c, b.Session+": "+inbox.OptCodexSaved+" not set: "+err.Error())
			}
		}
		return true, nil
	}
	var resume []string
	var resumedID string
	for _, a := range agents {
		if a.Session != b.Session || a.Pos != b.Coordinator {
			continue
		}
		if a.Kind == kind && a.Path == paths[0] {
			resume = agent.ResumeArgs(a.ID, a.Transcript)
			if resume != nil {
				resumedID = a.ID
			}
		}
		if resume == nil {
			warn(c, b.Session+":"+a.Pos+": conversation "+a.ID+" not resumed (directory changed or transcript gone), fresh coordinator")
		}
	}
	args := append(resume, start.Args(kind == agent.Claude && resume != nil)...)
	if err := adoptBoss(c, b.Session, panes[0], panes[1], kind, args, nil); err != nil {
		return true, &stepError{"boss", err}
	}
	if kind == agent.Agy && resumedID != "" {
		if _, err := c.Run("set-option", "-p", "-t", panes[0], inbox.OptAgyInit, "resumed:"+resumedID); err != nil {
			warn(c, b.Session+": @dev_agy_init not marked resumed: "+err.Error())
		}
	}
	return true, nil
}

// bareShell returns slot's pane id and directory when it runs shell, as resurrect leaves a pane whose
// process it doesn't restart.
func bareShell(c *tmux.Client, slot, shell string) (pane, path string, ok bool) {
	out, err := display(c, slot, "#{pane_current_command}"+tmux.Sep+"#{pane_id}"+tmux.Sep+"#{pane_current_path}")
	fields := strings.Split(out, tmux.Sep)
	if err != nil || len(fields) != 3 || fields[0] != shell {
		return "", "", false
	}
	return fields[1], fields[2], true
}

// stepError is a tmux step of restoreSession that failed. Its text is Restore's warning, so it gives
// what tmux printed rather than the argv (a Query's argv carries a format of \x1f-separated #{…}).
type stepError struct {
	step string
	err  error
}

func (e *stepError) Error() string {
	detail := e.err.Error()
	if te, ok := errors.AsType[*tmux.Error](e.err); ok {
		detail = te.Stderr
		if detail == "" {
			detail = te.Err.Error()
		}
	}
	return e.step + " failed: " + detail
}

func (e *stepError) Unwrap() error { return e.err }

// display returns format expanded for target.
func display(c *tmux.Client, target, format string) (string, error) {
	out, err := c.Run("display-message", "-t", target, "-p", format)
	return strings.TrimSuffix(out, "\n"), err
}

// entry is one line of a .dev file.
type entry struct {
	Session string
	Project string
	Pos     string // window.pane of the sidebar; "" while hidden
}

// agentPrefix starts an agent line of a .dev file: "<prefix><TAB>session<TAB>window.pane<TAB>kind<TAB>id
// <TAB>transcript<TAB>path", an agy's with <TAB> and its inbox.OptAgyMemInit once set. tmux session names can't contain ":", so older parsers take it for a session
// that doesn't exist and skip it.
const agentPrefix = ":agent"

// startedByPrefix starts a "<prefix><TAB>session<TAB>boss[<TAB>outside]" line of a .dev file: the boss (by
// name) whose coordinator started session, or a coordinator outside tmux acting as it (outsideMark).
const startedByPrefix = ":started_by"

// outsideMark ends a started-by line of a worker marked herd.OptStartedOutside.
const outsideMark = "outside"

// startedWithPrefix starts a "<prefix><TAB>session<TAB>model<TAB>effort" line of a .dev file: the agent.Start of
// session's Claude, one of the two maybe empty.
const startedWithPrefix = ":started_with"

// waitPrefix starts a "<prefix><TAB>session<TAB>window.pane<TAB>until<TAB>reason" line of a .dev file: the planned
// wait (wait.OptUntil, wait.OptReason) of the agent pane there.
const waitPrefix = ":wait"

// waitEntry is one wait line of a .dev file.
type waitEntry struct{ Session, Pos, Until, Reason string }

// bossPrefix starts a boss line with its coordinator and previews positions, optional agent kind,
// and, for Codex after a hook reports, its thread, rollout file, directory and quoted CODEX_HOME.
const bossPrefix = ":boss"

// codexFields are the last fields of a Codex boss's line.
func codexFields(thread, file, path, home string) string {
	return strings.Join([]string{thread, file, path, strconv.Quote(home)}, "\t")
}

// bossEntry is one boss line of a .dev file; Agent is its coordinator's when not Claude's (herd.OptAgent).
type bossEntry struct {
	Session, Coordinator, Previews, Agent string
	CodexThread, CodexFile, CodexPath     string
	CodexHome                             *string
}

// startedByEntry is one started-by line of a .dev file.
type startedByEntry struct {
	Session, Boss string
	Outside       bool
}

// agentEntry is one agent line of a .dev file.
type agentEntry struct {
	Session, Pos, Kind, ID, Transcript, Path string
	AgyStarted                               string // inbox.OptAgyMemInit of an agy pane
}

// parseState reads a .dev file's session, agent, started-by, boss, started-with (by session) and wait lines.
func parseState(data string) ([]entry, []agentEntry, []startedByEntry, []bossEntry, map[string]agent.Start, []waitEntry) {
	var entries []entry
	var agents []agentEntry
	var startedBy []startedByEntry
	var bosses []bossEntry
	starts := map[string]agent.Start{}
	var waits []waitEntry
	for _, line := range strings.Split(data, "\n") {
		session, rest, _ := strings.Cut(line, "\t")
		if session == waitPrefix {
			if f := strings.Split(rest, "\t"); len(f) == 4 && f[0] != "" && f[1] != "" && f[2] != "" {
				waits = append(waits, waitEntry{f[0], f[1], f[2], f[3]})
			}
			continue
		}
		if session == bossPrefix {
			f := strings.Split(rest, "\t")
			// Keep malformed Codex manager records from falling through to plain agent restore.
			manager := len(f) >= 4 && f[0] == herd.Manager && f[3] == agent.Codex
			if manager || (len(f) == 3 || len(f) == 4 || len(f) == 8) && f[0] != "" && f[1] != "" && f[2] != "" {
				b := bossEntry{Session: f[0], Coordinator: f[1], Previews: f[2]}
				if len(f) >= 4 {
					b.Agent = f[3]
				}
				if len(f) == 8 {
					home, err := strconv.Unquote(f[7])
					if b.Agent == agent.Codex && err == nil {
						b.CodexThread, b.CodexFile, b.CodexPath, b.CodexHome = f[4], f[5], f[6], &home
					} else if !manager {
						continue
					}
				}
				bosses = append(bosses, b)
			}
			continue
		}
		if session == startedWithPrefix {
			if f := strings.Split(rest, "\t"); len(f) >= 3 && f[0] != "" && (f[1] != "" || f[2] != "") {
				starts[f[0]] = agent.Start{Model: f[1], Effort: f[2]}
			}
			continue
		}
		if session == startedByPrefix {
			if f := strings.Split(rest, "\t"); len(f) >= 2 && f[0] != "" && f[1] != "" {
				startedBy = append(startedBy, startedByEntry{f[0], f[1], len(f) > 2 && f[2] == outsideMark})
			}
			continue
		}
		if session == agentPrefix {
			f := strings.Split(rest, "\t")
			if len(f) == 6 || len(f) == 7 {
				a := agentEntry{Session: f[0], Pos: f[1], Kind: f[2], ID: f[3], Transcript: f[4], Path: f[5]}
				if len(f) == 7 {
					a.AgyStarted = f[6]
				}
				agents = append(agents, a)
			}
			continue
		}
		if session == "" {
			continue
		}
		project, pos, _ := strings.Cut(rest, "\t")
		entries = append(entries, entry{Session: session, Project: project, Pos: pos})
	}
	return entries, agents, startedBy, bosses, starts, waits
}

var snapshotTimeout = time.Minute

// snapshotPaneTimeout is added to snapshotTimeout per pane: save.sh runs a ps per pane, 0.6-0.9 s each with
// about 1600 processes running.
const snapshotPaneTimeout = 3 * time.Second

// Snapshot runs tmux-resurrect's save.sh after dev closed a session for good, one at a time, each in its own
// second: save.sh names a snapshot by its second, so a save started in the second of another still writing would
// write that file too. A save that isn't dev's has written its file by its Save hook, which waits for this lock so
// that it sees the last link this one made. snapshotTimeout keeps a hung save from holding the last session's
// server up; it grows with the pane count, as save.sh's time does.
func Snapshot(c *tmux.Client) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(c, "home unknown, snapshot not saved", err)
	}
	save := filepath.Join(home, ".tmux", "plugins", "tmux-resurrect", "scripts", "save.sh")
	if _, err := os.Stat(save); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	// Before the lock, so a stalled tmux can't hold it. With no session left (the sidebar closed the last one)
	// list-panes -a fails: no pane to wait for
	panes, panesErr := c.Run("list-panes", "-a", "-F", "#{pane_id}")
	timeout := snapshotTimeout + time.Duration(strings.Count(panes, "\n"))*snapshotPaneTimeout
	lock, err := lockSnapshots()
	if err != nil {
		return fail(c, err.Error()+", snapshot not saved", nil)
	}
	defer func() { _ = lock.Close() }()
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	// The server's exit SIGTERMs its run-shell job: that kills save.sh's group too, which in its own group would
	// outlive dev and the lock, saving a server that is gone
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, save, "quiet")
	cmd.Env = append(os.Environ(), snapshotGuard+"=1")
	// The timeout or SIGTERM kills save.sh's whole group: a pane dump left behind would keep writing a cut snapshot
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// A child left holding the output after save.sh exited would keep CombinedOutput waiting
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	// Any child left (held the output past WaitDelay, or outlived a failed save.sh) goes before the lock does; SIGTERM
	// before the fork leaves no process
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// save.sh exited 0 (at the deadline, or a child held the output): its snapshot is written
	if cmd.ProcessState != nil && cmd.ProcessState.Success() {
		return nil
	}
	// Killed for SIGTERM, not failed on its own: the server is going, no tmux left to warn in
	if errors.Is(ctx.Err(), context.Canceled) && (cmd.ProcessState == nil || !cmd.ProcessState.Exited()) {
		return fmt.Errorf("save.sh stopped by SIGTERM: %w", err)
	}
	what := "failed (" + err.Error() + ")"
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		what = "timed out after " + timeout.String()
		if panesErr != nil {
			what += " (no pane count: " + panesErr.Error() + ")"
		}
	}
	return fail(c, strings.TrimSpace("save.sh "+what+": "+strings.TrimSpace(string(out))), err)
}

// snapshotGuard is set (=1) in the save.sh Snapshot runs: Snapshot holds the lock through it, so its Save hook
// doesn't take it.
const snapshotGuard = "DEV_SNAPSHOT"

// lockSnapshots waits for $XDG_STATE_HOME/dev/snapshot.lock. Closing the file releases it, also when this process
// dies. Its error's text says which step failed.
func lockSnapshots() (*os.File, error) {
	dir, err := config.StateDir()
	if err != nil {
		return nil, fmt.Errorf("state dir unknown: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("cannot create %s: %w", dir, err)
	}
	path := filepath.Join(dir, "snapshot.lock")
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot open the snapshot lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("cannot lock %s: %w", path, err)
	}
	return lock, nil
}

// livePath is $XDG_STATE_HOME/dev/live-before-restore, XDG_STATE_HOME defaulting to ~/.local/state.
func livePath() (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "live-before-restore"), nil
}

// helper returns the output of a tmux-resurrect helpers.sh function (resurrect_dir,
// last_resurrect_file); a var so unit tests never run bash.
var helper = runHelper

// runHelper sources ~/.tmux/plugins/tmux-resurrect/scripts/helpers.sh in bash and calls fn. helpers.sh
// runs plain tmux, which follows the inherited TMUX: the server whose hook runs dev.
func runHelper(fn string) (string, error) {
	if testing.Testing() {
		return "", errors.New("resurrect: helpers.sh would reach the default tmux server under test")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resurrect: %w", err)
	}
	script := filepath.Join(home, ".tmux", "plugins", "tmux-resurrect", "scripts", "helpers.sh")
	out, err := exec.Command("bash", "-c", `source "$1" && "$2"`, "bash", script, fn).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("resurrect: %s: %w", fn, err)
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// Restore rebuilds sidebars and bosses in-process; vars so unit tests stub them.
var (
	ensureSidebar = sidebar.Ensure
	resolveOrigin = sidebar.ResolveOrigin
	adoptBoss     = herd.Adopt
)

// warn shows msg in tmux and appends it to @dev_resurrect_warnings, which the first `dev` prints after
// a cold-start restore (resurrect discards hook output, and no client may be attached).
func warn(c *tmux.Client, msg string) {
	// Errors ignored: this is where failures are reported, there is nowhere left to report its own
	_, _ = c.Run("display-message", "⚠ dev resurrect: "+msg)
	_, _ = c.Run("set-option", "-ga", "@dev_resurrect_warnings", msg+"; ")
}

// fail warns msg and returns it as an error wrapping err (which may be nil).
func fail(c *tmux.Client, msg string, err error) error {
	warn(c, msg)
	if err == nil {
		return errors.New("resurrect: " + msg)
	}
	return fmt.Errorf("resurrect: %s: %w", msg, err)
}
