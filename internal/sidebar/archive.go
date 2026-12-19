package sidebar

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/spent"
	"github.com/ppf/dev/internal/tmux"
)

// Ended is the archive record of a session closed for good: $XDG_STATE_HOME/dev/archive/<session>[.N]/session.json.
type Ended struct {
	Session string `json:"session"`
	Project string `json:"project,omitempty"`
	Boss    bool   `json:"boss,omitempty"` // a dev boss session
	Agent   string `json:"agent,omitempty"`
	Path    string `json:"path,omitempty"`
	// Conversation is the agent's last conversation or the Codex manager's thread.
	Conversation    string `json:"conversation,omitempty"`
	CodexHome       string `json:"codex_home,omitempty"`
	Transcript      string `json:"transcript,omitempty"`
	Worktree        string `json:"worktree,omitempty"`
	WorktreeRemoved bool   `json:"worktree_removed,omitempty"`
	Note            string `json:"note,omitempty"`
	// StartedBy is the boss or manager that started it, by name (its session id when that session was gone); StartedAt
	// when its tmux session was made
	StartedBy string    `json:"started_by,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
	At        time.Time `json:"ended_at"`
	// ClosedBy is the coordinator that closed it as a boss (dev agent close), by name, on the tmux server at Socket
	ClosedBy string `json:"closed_by,omitempty"`
	Socket   string `json:"socket,omitempty"`
	// Guard, when set, makes the kill conditional (CloseUnasked)
	Guard *Guard `json:"-"`
	// NeedsFile refuses the close of a boss whose last-session file can't be written (BossEnding), which else is only noted.
	NeedsFile bool `json:"-"`
	log       bool // write a worker's close to the selector log (logClose): not for dev agent close, which writes its own
}

// Guard kills session Session (its tmux id) only while If, a tmux format condition evaluated at Pane, holds, both in
// one tmux command: nothing changes the session between the check and the kill.
type Guard struct {
	Pane, If, Session string
	// Last, when set, runs the kill it is given or refuses it. What it locks is held for the kill alone: the record and a
	// boss's last-session file, which take a to-do list's lock, are written before
	Last func(kill func() error) error
}

// BossEnding, when set, writes a boss's last-session file before the kill closing it, returning undo for a kill that
// fails; its record notes a failure. Set by package cmd: inbox, which writes it, imports this package.
var BossEnding func(c *tmux.Client, session string, created int64) (undo func() error, err error)

const recordFile = "session.json"

// archive writes e for session, completed from its panes, into a new archive directory, which it returns.
func archive(c *tmux.Client, session string, e Ended) (dir string, undo func() error, err error) {
	panes, err := tmux.Query[struct {
		Project         string `tmux:"@project"`
		Path            string `tmux:"session_path"`
		ID              string `tmux:"@agent_session"`
		Transcript      string `tmux:"@agent_transcript"`
		EndedID         string `tmux:"@agent_ended_session"`
		EndedTranscript string `tmux:"@agent_ended_transcript"`
		Cost            string `tmux:"@agent_cost"`
		Socket          string `tmux:"socket_path"`
		SessionID       string `tmux:"session_id"`
		Created         string `tmux:"session_created"`
		StartedBy       string `tmux:"@dev_started_by"`
		Herd            string `tmux:"@dev_herd"`
		BossAgent       string `tmux:"@dev_boss_agent"`
		Role            string `tmux:"@dev_boss_pane"`
		Thread          string `tmux:"@dev_codex_thread"`
		CodexSession    string `tmux:"@agent_codex_session"`
		Rollout         string `tmux:"@dev_codex_transcript"`
		CodexHome       string `tmux:"@dev_codex_home"`
		Command         string `tmux:"pane_current_command"`
	}](c, "list-panes", "-s", "-t", tmux.SessionTarget(session))
	if err != nil {
		return "", nil, err
	}
	live := spent.Ledger{}
	for _, p := range panes {
		if cost, ok := agent.ParseCost(p.Cost); ok && p.ID != "" {
			live[p.ID] = cost
		}
	}
	e.Session, e.At = session, time.Now()
	var endedID, endedTranscript string
	for _, p := range panes {
		e.Project, e.Path, e.Socket = p.Project, p.Path, p.Socket
		if e.Agent == "" {
			switch {
			case p.BossAgent != "":
				e.Agent = p.BossAgent
			case agent.AgyCommand(p.Command):
				e.Agent = agent.Agy
			case agent.CodexCommand(p.Command):
				e.Agent = agent.Codex
			}
		}
		if session == Manager && e.Agent == agent.Codex {
			if p.Role == "coordinator" {
				e.CodexHome = p.CodexHome
				e.Conversation, e.Transcript = p.Thread, p.Rollout
				endedID, endedTranscript = p.EndedID, p.EndedTranscript
			}
			continue
		}
		if e.Conversation == "" && p.ID != "" {
			e.Conversation, e.Transcript = p.ID, p.Transcript
		}
		if e.Conversation == "" && e.Agent == agent.Codex {
			// Its hooks give no @agent_session: a boss's thread, else what codex resume takes
			e.Conversation, e.Transcript = cmp.Or(p.Thread, p.CodexSession), p.Rollout
		}
		if endedID == "" && p.EndedID != "" {
			endedID, endedTranscript = p.EndedID, p.EndedTranscript
		}
	}
	// No live conversation: the one its agent's exit cleared
	if e.Conversation == "" {
		e.Conversation, e.Transcript = endedID, endedTranscript
	}
	if len(panes) > 0 {
		p := panes[0]
		e.Boss = p.Herd != ""
		// Its starter and creation time only describe it: their failure doesn't stop the close
		var created int64
		if p.Created != "" {
			if created, err = strconv.ParseInt(p.Created, 10, 64); err != nil {
				e.addNote(fmt.Sprintf("its creation time %q: %v", p.Created, err))
			} else {
				e.StartedAt = time.Unix(created, 0)
			}
		}
		if e.StartedBy, err = starterName(c, p.StartedBy); err != nil {
			e.StartedBy = p.StartedBy
			e.addNote("its starter's name: " + err.Error())
		}
		if BossEnding != nil && p.Herd != "" {
			if undo, err = BossEnding(c, session, created); err != nil {
				if e.NeedsFile {
					return "", undo, fmt.Errorf("its last-session file isn't written: %w", err)
				}
				e.addNote("its last-session file isn't written: " + err.Error())
			}
		} else if e.NeedsFile && p.Herd != "" {
			return "", nil, errors.New("nothing writes its last-session file")
		}
	}
	if dir, err = config.StateDir(); err != nil {
		return "", undo, err
	}
	// A session name may hold a /, which would nest the directory
	if dir, err = config.NewDir(filepath.Join(dir, "archive"), strings.ReplaceAll(session, "/", "_")); err != nil {
		return "", undo, err
	}
	if err := writeRecord(dir, e); err != nil || len(panes) == 0 {
		return dir, undo, err
	}
	// Last, so a close that fails before keeps its ledger; one this fails still closes, its record saying so
	p := panes[0]
	if err := spent.Closing(c, p.Socket, p.SessionID, p.Created, p.StartedBy, live); err != nil {
		e.addNote("its cost isn't kept: " + err.Error())
		return dir, undo, writeRecord(dir, e)
	}
	return dir, undo, nil
}

// addNote adds note to e's.
func (e *Ended) addNote(note string) {
	e.Note = strings.TrimPrefix(e.Note+"; ", "; ") + note
}

// starterName is the name of the session the @dev_started_by value v names (a session id, or a boss's name); v itself
// when no session has that id, "" for none.
func starterName(c *tmux.Client, v string) (string, error) {
	if !IsSessionID(v) {
		return v, nil
	}
	name, err := c.Run("display-message", "-p", "-t", v, "#{session_name}")
	if err != nil {
		if _, gone := c.Run("has-session", "-t", v); gone != nil {
			return v, nil
		}
		return "", err
	}
	return strings.TrimSpace(name), nil
}

// BadRecord is an archive record Records couldn't read; At is when its file was written, zero when unknown.
type BadRecord struct {
	Path string
	At   time.Time
	Err  error
}

func (b *BadRecord) Error() string { return b.Path + ": " + b.Err.Error() }

func (b *BadRecord) Unwrap() error { return b.Err }

// Records are the archive records of the sessions closed for good, in no order; bad names those it couldn't read.
func Records() (records []Ended, bad error, err error) {
	dir, err := config.StateDir()
	if err != nil {
		return nil, nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "archive", "*", recordFile))
	if err != nil {
		return nil, nil, err
	}
	var unread []error
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			// Removed since the glob: a close that failed
			continue
		}
		var e Ended
		if err == nil {
			err = json.Unmarshal(data, &e)
		}
		if err != nil {
			r := &BadRecord{Path: p, Err: err}
			if info, serr := os.Stat(p); serr == nil {
				r.At = info.ModTime()
			}
			unread = append(unread, r)
			continue
		}
		records = append(records, e)
	}
	return records, errors.Join(unread...), nil
}

// MarkRemoved records in dir's record that the session's worktree was removed.
func MarkRemoved(dir string) error {
	e, err := readRecord(dir)
	if err != nil {
		return err
	}
	e.WorktreeRemoved = true
	return writeRecord(dir, e)
}

func readRecord(dir string) (Ended, error) {
	var e Ended
	data, err := os.ReadFile(filepath.Join(dir, recordFile))
	if err != nil {
		return e, err
	}
	err = json.Unmarshal(data, &e)
	return e, err
}

func writeRecord(dir string, e Ended) error {
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}
	// Renamed into place: Records may read it meanwhile
	path := filepath.Join(dir, recordFile)
	if err := os.WriteFile(path+".tmp", append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// bossStartPath is the file holding when dev last started boss on the tmux server at socket.
func bossStartPath(socket, boss string) (string, error) {
	dir, err := config.StateDir()
	return filepath.Join(dir, "boss-starts", url.PathEscape(socket+" "+boss)), err
}

// MarkBossStart records that dev starts or restores boss, a session on c's server, now: its earlier closes no longer
// say it is closed. Not its list's session start: the manager has none, a take-over drops it, a resume keeps the old one.
func MarkBossStart(c *tmux.Client, boss string) error {
	socket, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(boss), "#{socket_path}")
	if err != nil {
		return err
	}
	path, err := bossStartPath(strings.TrimSpace(socket), boss)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", []byte(time.Now().Format(time.RFC3339Nano)), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// BossStart is when dev last started or restored boss on the tmux server at socket (MarkBossStart), zero for unknown.
func BossStart(socket, boss string) (time.Time, error) {
	path, err := bossStartPath(socket, boss)
	if err != nil {
		return time.Time{}, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	at, err := time.Parse(time.RFC3339Nano, string(data))
	if err != nil {
		return at, fmt.Errorf("%s: %w", path, err)
	}
	return at, nil
}

// Exited closes target's session (target: a pane or session id) for good once its agent exited cleanly, as
// the sidebar's × does: a worktree session asks about its worktree on a client attached to it. With no
// client to ask, it closes and keeps the worktree, and the record says so.
func Exited(c *tmux.Client, target string) error {
	session, err := c.Run("display-message", "-p", "-t", target, "#{session_name}")
	if err != nil {
		return err
	}
	session = strings.TrimSuffix(session, "\n")
	clients, err := c.Run("list-clients", "-t", tmux.SessionTarget(session), "-F", "#{client_name}")
	if err != nil {
		return err
	}
	if client, _, _ := strings.Cut(clients, "\n"); client != "" {
		return Close(c, client, session, session)
	}
	e := Ended{log: true}
	_, wt, ok, err := sessionWorktree(c, session)
	if err != nil {
		return err
	}
	if ok {
		e.Worktree, e.Note = wt, "worktree kept: no client attached to ask about it"
	}
	_, err = CloseUnasked(c, session, e)
	return err
}

// CloseUnasked closes session for good with e as its record, asking nothing and switching no client, and
// returns the record's directory.
func CloseUnasked(c *tmux.Client, session string, e Ended) (string, error) {
	// The sidebars' selection stays where it is, unless on session
	selected, err := c.Run("show-option", "-gqv", optSelected)
	if err != nil {
		return "", err
	}
	if selected = strings.TrimSuffix(selected, "\n"); selected == session {
		selected = ""
	}
	killed, record, err := killNow(c, "", selected, session, e)
	if err == nil && !killed {
		err = fmt.Errorf("%s is still there after kill-session", session)
	}
	return record, err
}
