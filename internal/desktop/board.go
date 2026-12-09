// Package desktop reads what the Claude desktop app keeps of a boss session's workers: the app's session
// records, Claude's live session files, the workers' transcripts and Claude Code's model catalog. All are
// private, undocumented formats, read leniently: unknown fields are ignored, a file that fails to parse is
// reported (the boss's own record must parse).
package desktop

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/wait"
)

// Paths are the directories the board reads.
type Paths struct {
	// Records holds the app's session records, <account>/<org>/local_*.json.
	Records string
	// Live holds Claude's live session files, <pid>.json.
	Live string
	// Projects holds the transcripts, <cwd-slug>/<session id>.jsonl.
	Projects string
	// Models holds Claude Code's model catalog, *.json, for the models' context windows.
	Models string
	// Hooks holds the sessions' hook files (Hook), <session id>.json; "" for none.
	Hooks string
	// Questions holds the open questions the sessions' mods write (Pending), <app session id>.json; "" for none.
	Questions string
	// Mod is the dev-board mod's folder (ModDir); "" for none.
	Mod string
}

// ModDir is the dev-board mod's folder among Claude's plugin folders (CLAUDE_CODE_PLUGIN_DIRS, list-separated);
// "" for none, or when the session watches them (CLAUDE_CODE_PLUGIN_DIR_WATCH): it reloads a changed mod itself.
func ModDir(pluginDirs string, isWatched bool) string {
	if isWatched {
		return ""
	}
	for _, dir := range filepath.SplitList(pluginDirs) {
		if filepath.Base(filepath.Clean(dir)) == "dev-board" {
			return dir
		}
	}
	return ""
}

// DefaultPaths are the macOS locations under home and Claude's config directory (~/.claude when "").
func DefaultPaths(home, config string) Paths {
	if config == "" {
		config = filepath.Join(home, ".claude")
	}
	return Paths{
		Records:  filepath.Join(home, "Library", "Application Support", "Claude", "claude-code-sessions"),
		Live:     filepath.Join(config, "sessions"),
		Projects: filepath.Join(config, "projects"),
		Models:   filepath.Join(config, "cache", "model-catalog"),
	}
}

// liveWaiting is a live session's status while a dialog waits on the person (a question, a permission prompt).
const liveWaiting = "waiting"

// Worker states, the first that holds: busy runs a turn, blocked ended its last turn waiting on the person
// (running or not), idle runs between turns, stopped has no live Claude.
const (
	StateBusy    = "busy"
	StateBlocked = "blocked"
	StateIdle    = "idle"
	StateStopped = "stopped"
)

// PR is a pull request the app tracks for a worker.
type PR struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	State  string `json:"state"`
}

// Worker is one tile of the board.
type Worker struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Title    string `json:"title"`
	Branch   string `json:"branch"`
	Worktree string `json:"worktree"`
	PRs      []PR   `json:"prs"`
	State    string `json:"state"`
	// CreatedAt and LastActivityAt are the app's times, in milliseconds since the epoch.
	CreatedAt      int64 `json:"createdAt"`
	LastActivityAt int64 `json:"lastActivityAt"`
	// Verdict is the app's summary of the last finished turn, e.g. completed, blocked or review_ready; a blocked one
	// whose turn's end asks nothing (settled) is dropped with its Detail and NeedsAction, the worker idle (stopped
	// when not running).
	Verdict     string `json:"verdict"`
	Detail      string `json:"detail"`
	NeedsAction string `json:"needsAction"`
	// LastLines are the last lines of the newest assistant text, each cut to lineRunes.
	LastLines []string `json:"lastLines"`
	// Tool is the tool call in flight while busy; ToolDescription what that call says it does (Bash's, Agent's
	// description), "" for none or another tool.
	Tool            string `json:"tool"`
	ToolDescription string `json:"toolDescription"`
	// Context is the share of the model's context window in use, in whole percent; nil when unknown.
	Context *int `json:"context"`
	// Model is the app's model for the session, its family (opus, sonnet, haiku, fable) or else its id; Effort its
	// effort level, e.g. medium; "" when unknown.
	Model  string `json:"model"`
	Effort string `json:"effort"`
	// Notes are its health notes (stuck, unanswered decision, high context, rate-limited, resume due, wake due).
	Notes []Note `json:"notes"`
	// Background counts its background tasks still running (Bash commands, async agents) its Claude started; 0 when not running.
	Background int `json:"background"`
	// Status is finer than State (needs you, rate-limited, stuck, working, waiting, blocked, review ready,
	// idle, stopped); StatusText is what it says: the question, what its tool call does (else the tool; between
	// calls what it last said or did this turn, and its background tasks running), what it waits on.
	Status     string `json:"status"`
	StatusText string `json:"statusText"`
	// between is what a busy worker last said this turn (its text's first line), else what its last call did
	between string
	// running: its Claude process is live (Running)
	running bool
	// Since is how long it has been in its live state (busy, idle) or, not running, since the app's last
	// activity, e.g. 12m; "" when unknown.
	Since string `json:"since"`
	// Plan is its task list (update_plan), in order.
	Plan []Step `json:"plan"`
	// Ask is the question its open dialog asks, or its last turn's wrap_up ask; nil for none.
	Ask *Pending `json:"ask"`
	// Recap is its last turn's newest wrap_up recap; "" for none or a call the app rejected.
	Recap string `json:"recap"`
	// Wait is its planned wait (dev agent wait-until); omitted when none.
	Wait *wait.Wait `json:"wait,omitempty"`
	// Progress is its self-reported progress (dev agent progress); omitted when none.
	Progress *progress.Progress `json:"progress,omitempty"`
}

type record struct {
	SessionID      string `json:"sessionId"`
	CLISessionID   string `json:"cliSessionId"`
	Title          string `json:"title"`
	Branch         string `json:"branch"`
	WorktreePath   string `json:"worktreePath"`
	OriginCwd      string `json:"originCwd"`
	IsArchived     bool   `json:"isArchived"`
	CreatedAt      int64  `json:"createdAt"`
	LastActivityAt int64  `json:"lastActivityAt"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	SpawnedFrom    *struct {
		SessionID string `json:"sessionId"`
		Name      string `json:"name"`
		UserFork  bool   `json:"userFork"`
	} `json:"spawnedFrom"`
	// InterruptedAwaitingPerson marks a session the app quit on while a dialog waited on the person.
	InterruptedAwaitingPerson bool `json:"interruptedAwaitingPerson"`
	PRs                       []struct {
		Number int    `json:"prNumber"`
		URL    string `json:"url"`
		State  string `json:"state"`
	} `json:"prs"`
	Summary *struct {
		Category    string `json:"status_category"`
		Detail      string `json:"status_detail"`
		NeedsAction string `json:"needs_action"`
	} `json:"postTurnSummary"`
}

type live struct {
	PID           int    `json:"pid"`
	StartedAt     int64  `json:"startedAt"`
	Kind          string `json:"kind"`
	SessionID     string `json:"sessionId"`
	HostSessionID string `json:"hostSessionId"`
	Status        string `json:"status"`
	// StatusUpdatedAt is when Status last changed, in milliseconds since the epoch.
	StatusUpdatedAt int64 `json:"statusUpdatedAt"`
	// WaitingFor is what a waiting session waits for, e.g. input needed.
	WaitingFor string `json:"waitingFor"`
}

// Running reports its Claude process live, whatever its State (a blocked turn reads blocked either way).
func (w Worker) Running() bool { return w.running }

// Board lists boss's unarchived workers, oldest first, with their notes at now; warnings name files it could
// not read, err that boss has no readable app record.
func Board(p Paths, boss string, now time.Time) (workers []Worker, warnings []error, err error) {
	recs, warnings, err := records(p.Records, boss)
	if err != nil || len(recs) == 0 {
		return []Worker{}, warnings, err
	}
	lives, liveWarnings := liveSessions(p.Live)
	warnings = append(warnings, liveWarnings...)
	if err := staleMod(p.Mod, lives, boss); err != nil {
		warnings = append(warnings, err)
	}
	if p.Questions != "" {
		// Any session's, a boss's or the person's own too, once gone that long
		if err := prune(p.Questions, "*", now); err != nil {
			warnings = append(warnings, err)
		}
	}
	// A live file that failed to read may be a running worker's: no question file is removed on this read
	canPrune := len(liveWarnings) == 0
	windows, err := contextWindows(p.Models)
	if err != nil {
		warnings = append(warnings, err)
	}
	workers = make([]Worker, 0, len(recs))
	for _, r := range recs {
		w, err := worker(p, r, lives, windows, canPrune, now)
		if err != nil {
			warnings = append(warnings, err)
		}
		workers = append(workers, w)
	}
	slices.SortStableFunc(workers, func(a, b Worker) int { return cmp.Compare(a.CreatedAt, b.CreatedAt) })
	return workers, warnings, nil
}

// staleMod says when the files the mod loads from dir changed after boss's Claude started: it loads mods at its
// start, so it runs the older copy; nil when not, or dir or that start is unknown.
func staleMod(dir string, lives []live, boss string) error {
	i := slices.IndexFunc(lives, func(l live) bool { return l.HostSessionID == boss })
	if dir == "" || i < 0 || lives[i].StartedAt == 0 {
		return nil
	}
	started := time.UnixMilli(lives[i].StartedAt)
	var newest time.Time
	// Not .claude-plugin/types/: a session that watches the folder writes it on each load
	for _, sub := range []string{".claude-plugin/plugin.json", "hooks", "skills"} {
		err := filepath.WalkDir(filepath.Join(dir, sub), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				var info fs.FileInfo
				if info, err = d.Info(); err == nil && info.ModTime().After(newest) {
					newest = info.ModTime()
				}
			}
			// No such folder, or a file gone since it was listed (a save, a checkout): the rest is still read
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		})
		if err != nil {
			return fmt.Errorf("dev-board mod in %s not checked for changes: %w", dir, err)
		}
	}
	if !newest.After(started) {
		return nil
	}
	layout := "15:04"
	if newest.YearDay() != started.YearDay() || newest.Year() != started.Year() {
		layout = "Jan 2 15:04"
	}
	return fmt.Errorf("dev-board mod changed %s, after this session started %s: start a new session to load it", newest.Format(layout), started.Format(layout))
}

// records reads the app records spawned from boss and not archived; one that fails to read is a warning.
func records(dir, boss string) ([]record, []error, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*", "*", "local_*.json"))
	if err != nil {
		return nil, nil, err
	}
	bossAt, err := createdAt(dir, paths, boss)
	if err != nil {
		return nil, nil, err
	}
	id := []byte(boss)
	var recs []record
	var warnings []error
	for _, path := range paths {
		// Records run to 100+ MB in all, read every few seconds: a worker's was written after the boss
		// started, and only those naming the boss are parsed
		info, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				warnings = append(warnings, err)
			}
			continue
		}
		if info.ModTime().Before(bossAt) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			warnings = append(warnings, err)
			continue
		}
		if !bytes.Contains(data, id) {
			continue
		}
		var r record
		if err := json.Unmarshal(data, &r); err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", path, err))
			continue
		}
		// A fork the person made (/btw) is theirs, not a worker
		if r.SpawnedFrom != nil && r.SpawnedFrom.SessionID == boss && !r.SpawnedFrom.UserFork && !r.IsArchived {
			recs = append(recs, r)
		}
	}
	return recs, warnings, nil
}

// createdAt is when the app created boss's record, found among paths.
func createdAt(dir string, paths []string, boss string) (time.Time, error) {
	r, err := own(dir, paths, boss)
	return time.UnixMilli(r.CreatedAt), err
}

// own is session id's own app record among paths.
func own(dir string, paths []string, id string) (record, error) {
	for _, path := range paths {
		if filepath.Base(path) != id+".json" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return record{}, err
		}
		var r record
		if err := json.Unmarshal(data, &r); err != nil {
			return record{}, fmt.Errorf("%s: %w", path, err)
		}
		return r, nil
	}
	return record{}, fmt.Errorf("no app session record for %s in %s", id, dir)
}

// Named is a worker's app session id and the name its board shows: its spawn name, else its title, else its id.
type Named struct{ ID, Name string }

// Workers lists boss's unarchived workers by id and name; warnings name records it could not read.
func Workers(dir, boss string) ([]Named, []error, error) {
	recs, warnings, err := records(dir, boss)
	named := make([]Named, len(recs))
	for i, r := range recs {
		named[i] = Named{ID: r.SessionID, Name: cmp.Or(r.SpawnedFrom.Name, r.Title, r.SessionID)}
	}
	return named, warnings, err
}

// Spawned reports whether app session id is a worker another session started, not a user fork; no record in dir is an error.
func Spawned(dir, id string) (bool, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*", "*", "local_*.json"))
	if err != nil {
		return false, err
	}
	r, err := own(dir, paths, id)
	return r.SpawnedFrom != nil && !r.SpawnedFrom.UserFork, err
}

// Earlier tests which app sessions' boss lists running session id may take over: stopped ones in its project
// (originCwd). Fails closed: no record for id, unreadable live files or id not running is an error.
func Earlier(p Paths, id string) (func(other string) bool, error) {
	paths, err := filepath.Glob(filepath.Join(p.Records, "*", "*", "local_*.json"))
	if err != nil {
		return nil, err
	}
	r, err := own(p.Records, paths, id)
	if err != nil {
		return nil, err
	}
	// A live file it can't read would make a running boss look stopped, and its list taken
	lives, warnings := liveSessions(p.Live)
	if len(warnings) > 0 {
		return nil, errors.Join(warnings...)
	}
	if _, ok := findLive(lives, r); !ok {
		return nil, fmt.Errorf("%s isn't among the running sessions in %s", id, p.Live)
	}
	return func(other string) bool {
		o, err := own(p.Records, paths, other)
		if err != nil || other == id || r.OriginCwd == "" || o.OriginCwd != r.OriginCwd {
			return false
		}
		_, running := findLive(lives, o)
		return !running
	}, nil
}

// liveSessions reads the live session files whose Claude still runs (a crash leaves its file behind).
func liveSessions(dir string) ([]live, []error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, []error{err}
	}
	var lives []live
	var warnings []error
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			// Claude removes its file on exit
			if !errors.Is(err, os.ErrNotExist) {
				warnings = append(warnings, err)
			}
			continue
		}
		var l live
		if err := json.Unmarshal(data, &l); err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", path, err))
			continue
		}
		// Only a session's own Claude, not one it runs (claude -p inherits its host session id)
		if l.Kind != "" && l.Kind != "interactive" {
			continue
		}
		// Fields renamed: every worker would show the wrong state
		if l.PID <= 0 || l.SessionID == "" {
			warnings = append(warnings, fmt.Errorf("%s: unexpected live session (pid %d, session %q, status %q)",
				path, l.PID, l.SessionID, l.Status))
			continue
		}
		// Still running, so kept: worker shows it busy
		if l.Status != StateBusy && l.Status != StateIdle && l.Status != liveWaiting {
			warnings = append(warnings, fmt.Errorf("%s: live session %s has a status this board doesn't know (%q): %w",
				path, l.SessionID, l.Status, errShownBusy))
		}
		if alive(l) {
			lives = append(lives, l)
		}
	}
	return lives, warnings
}

// alive is whether l's Claude still runs: its pid does, and started by l's startedAt (a pid reused after a
// crash started later).
func alive(l live) bool {
	if err := syscall.Kill(l.PID, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	started, ok := ProcStart(l.PID)
	return !ok || l.StartedAt == 0 || started.Unix() <= l.StartedAt/1000
}

// worker joins r with its live session, transcript and hook file; the error is what it could not read of them.
func worker(p Paths, r record, lives []live, windows map[string]int, canPrune bool, now time.Time) (Worker, error) {
	w := Worker{
		ID:             r.SessionID,
		Name:           r.SpawnedFrom.Name,
		Title:          r.Title,
		Branch:         r.Branch,
		Worktree:       r.WorktreePath,
		PRs:            []PR{},
		CreatedAt:      r.CreatedAt,
		LastActivityAt: r.LastActivityAt,
		Model:          modelFamily(r.Model),
		Effort:         r.Effort,
		LastLines:      []string{},
		Notes:          []Note{},
		Plan:           []Step{},
	}
	for _, pr := range r.PRs {
		w.PRs = append(w.PRs, PR(pr))
	}
	if r.Summary != nil {
		w.Verdict, w.Detail, w.NeedsAction = r.Summary.Category, r.Summary.Detail, r.Summary.NeedsAction
	}
	cli := r.CLISessionID
	l, running := findLive(lives, r)
	w.running = running
	if running {
		// The record's id lags behind a /clear or /resume; the live file's is current
		cli = l.SessionID
	}
	switch {
	// Waiting on a dialog is still mid-turn; a status this board doesn't know is taken as one, so a running
	// worker never shows stopped (nor offers Archive)
	case running && l.Status != StateIdle:
		w.State = StateBusy
	case w.Verdict == StateBlocked:
		w.State = StateBlocked
	case running:
		w.State = StateIdle
	default:
		w.State = StateStopped
	}
	sinceAt := r.LastActivityAt
	if running {
		sinceAt = l.StatusUpdatedAt
	}
	if sinceAt > 0 {
		w.Since = inbox.Span(now.Sub(time.UnixMilli(sinceAt)))
	}
	var askErr error
	var asked Pending
	var hasAsked bool
	if p.Questions != "" {
		asked, hasAsked, askErr = readPending(p.Questions, w.ID)
		if hasAsked && !running && canPrune && writtenBefore(filepath.Join(p.Questions, w.ID+".json"), now.Add(-questionGrace)) {
			// A session gone mid-question left its file: no dialog waits on it
			askErr, hasAsked = removePending(p.Questions, w.ID, asked.ToolUseID), false
		}
	}
	if cli == "" {
		w.Status, w.StatusText = status(w, Hook{}, r.InterruptedAwaitingPerson, now)
		return w, askErr
	}
	var h Hook
	var hookErr error
	if p.Hooks != "" {
		path := filepath.Join(p.Hooks, cli+".json")
		h, hookErr = ReadHook(path)
		if _, err := os.Stat(path); running && errors.Is(err, os.ErrNotExist) {
			// Claude's hooks run a dev without desktop support (or none), or none ran since it was installed
			hookErr = fmt.Errorf("%s: no hook file for %s: its decision and rate-limit notes are missing until a dev state hook writes it", path, w.Title)
		}
	}
	if running && l.Status == liveWaiting {
		if !agent.Deciding(h.State, h.WaitingFor) {
			// The hook file lags or is missing: the live file says a dialog waits, since its status changed
			h.State, h.WaitingFor, h.Question, h.Since = agent.Waiting, "", "", cmp.Or(l.StatusUpdatedAt/1000, now.Unix())
		}
		h.Question = cmp.Or(h.Question, l.WaitingFor)
	}
	t, err := readTranscript(p.Projects, cli)
	for i, l := range t.lines {
		t.lines[i] = cut(l)
	}
	w.LastLines = t.lines
	w.Recap = t.recap
	if w.State == StateBlocked && settled(t) {
		// The app's summary mislabels a turn its wrap_up says asks nothing
		w.Verdict, w.Detail, w.NeedsAction = "", "", ""
		w.State = StateStopped
		if running {
			w.State = StateIdle
		}
	}
	if t.plan != nil {
		w.Plan = t.plan
	}
	if w.State == StateBusy {
		w.Tool, w.ToolDescription, w.between = t.tool, t.toolDescription, cmp.Or(t.said, t.did)
	}
	for _, at := range t.background {
		// Its tasks end with the Claude that started them, no notification queued
		if running && at.UnixMilli() >= l.StartedAt {
			w.Background++
		}
	}
	window := windows[t.model]
	if window > 0 && t.tokens > 0 {
		pct := min(100, (t.tokens*100+window/2)/window)
		w.Context = &pct
	}
	if err == nil && window == 0 && t.tokens > 0 && windows != nil {
		err = fmt.Errorf("no context window for model %s in the model catalog", t.model)
	}
	seen := t.written.Unix()
	if running {
		seen = max(seen, l.StatusUpdatedAt/1000)
	}
	w.Notes = notes(w, cli, h, seen, now)
	if h.Wait.Held() {
		w.Wait = &h.Wait
	}
	if h.Progress != nil && !h.Progress.Empty() {
		w.Progress = h.Progress
	}
	// Asked before its idle stretch began: that turn is over (a question asked since that read is the next poll's)
	endedSince := w.State != StateBusy && asked.AskedAt < l.StatusUpdatedAt
	switch {
	case hasAsked && w.State == StateBusy && !t.answered[asked.ToolUseID]:
		w.Ask = &asked
	case hasAsked && canPrune && (endedSince || t.answered[asked.ToolUseID]):
		// The mod's own cleanup never ran (a reload, a crash)
		askErr = errors.Join(askErr, removePending(p.Questions, w.ID, asked.ToolUseID))
	}
	if w.Ask == nil && w.State == StateBusy && t.ask != nil {
		w.Ask = t.ask
	}
	// Its turn over, the ask it ended on waits for a message
	if w.Ask == nil && w.State != StateBusy && t.wrapAsk != nil {
		w.Ask = t.wrapAsk
		w.Ask.Listening = running && p.Questions != "" && isListening(p.Questions, w.ID, w.Ask.ToolUseID, now)
	}
	w.Status, w.StatusText = status(w, h, r.InterruptedAwaitingPerson, now)
	return w, errors.Join(err, hookErr, askErr)
}

// settled is whether t's turn ended with nothing waiting on the person: its wrap_up has no ask, is not blocked
// and its recap asks nothing (no "?"), no reply of the turn ended on a question, and its last reply is the bare
// IDLE marker. No wrap_up leaves the app's verdict standing.
func settled(t transcript) bool {
	st, _, ok := Marker(t.lines)
	return t.wrapPlain && !strings.Contains(t.recap, "?") && !t.asked && len(t.lines) == 1 && ok && st == StatusIdle
}

// modelFamily is the family a model id names (claude-opus-5-5 is opus), else the id.
func modelFamily(id string) string {
	for _, family := range []string{"opus", "sonnet", "haiku", "fable"} {
		if strings.Contains(id, family) {
			return family
		}
	}
	return id
}

func findLive(lives []live, r record) (live, bool) {
	for _, l := range lives {
		if l.HostSessionID == r.SessionID {
			return l, true
		}
	}
	if r.CLISessionID == "" {
		return live{}, false
	}
	for _, l := range lives {
		if l.SessionID == r.CLISessionID {
			return l, true
		}
	}
	return live{}, false
}

// State is an app session's folder (originCwd, "" without a record) and whether its Claude runs.
type State struct {
	OriginCwd string
	Running   bool
}

// States are the states of app sessions ids, by id. Fails closed: an unreadable live file would make a running
// session look stopped, so it is an error; so is a record it can't read, or a live folder missing. An id with no record runs only when a live session names it.
func States(p Paths, ids []string) (map[string]State, error) {
	paths, err := filepath.Glob(filepath.Join(p.Records, "*", "*", "local_*.json"))
	if err != nil {
		return nil, err
	}
	// Glob hides a folder it can't read, and a missing one would make every session look stopped
	if _, err := os.ReadDir(p.Live); err != nil {
		return nil, err
	}
	lives, warnings := liveSessions(p.Live)
	// A status it doesn't know is still a live session's
	if warnings = slices.DeleteFunc(warnings, func(w error) bool { return errors.Is(w, errShownBusy) }); len(warnings) > 0 {
		return nil, errors.Join(warnings...)
	}
	states := map[string]State{}
	for _, id := range ids {
		r, err := own(p.Records, paths, id)
		switch {
		case err != nil && !slices.ContainsFunc(paths, func(path string) bool { return filepath.Base(path) == id+".json" }):
			r = record{SessionID: id}
		case err != nil:
			return nil, err
		}
		_, running := findLive(lives, r)
		states[id] = State{OriginCwd: r.OriginCwd, Running: running}
	}
	return states, nil
}

// errShownBusy ends the warning of a live session whose status the board doesn't know: kept, shown busy.
var errShownBusy = errors.New("shown busy")
