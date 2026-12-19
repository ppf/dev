package inbox

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

// MemoryWriter is who a dev memory command runs for. Kind is the Codex, agy or OpenCode in front in its pane, in Session
// of Project, which CheckSave and CheckOwn limit; "" for Claude and the user, who change any memory.
type MemoryWriter struct{ Kind, Session, Project string }

// closedKinds are the agent kinds MemoryWriter limits.
var closedKinds = []string{agent.Codex, agent.Agy, agent.OpenCode}

// CurrentMemoryWriter reads the writer from pane ($TMUX_PANE, "" outside tmux). agent.MarkerEnv never lifts what the
// pane says, only closes what it leaves open; a pane that can't be read is an error.
func CurrentMemoryWriter(c *tmux.Client, pane string) (MemoryWriter, error) {
	if os.Getenv(agent.CodexManagerEnv) != "" {
		return MemoryWriter{Kind: agent.Codex, Session: Manager, Project: Manager}, nil
	}
	marked := os.Getenv(agent.MarkerEnv)
	if !slices.Contains(closedKinds, marked) {
		marked = ""
	}
	if pane == "" {
		if marked != "" {
			return MemoryWriter{}, fmt.Errorf("can't tell which project this %s works on: no TMUX_PANE, so its memory stays closed", marked)
		}
		return MemoryWriter{}, nil
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{pane_current_command}\t#{session_name}\t#{@project}\t#{@dev_boss_pane}\t#{@dev_boss_agent}")
	f := strings.Split(strings.TrimSuffix(out, "\n"), "\t")
	if err == nil && (len(f) != 5 || f[0] == "") {
		err = errors.New("no such pane")
	}
	if err != nil {
		return MemoryWriter{}, fmt.Errorf("can't read tmux pane %s, so memory stays closed (in an agent's sandbox: run dev outside it): %w", pane, err)
	}
	command, session, project, role, boss := f[0], f[1], f[2], f[3], f[4]
	w := MemoryWriter{Kind: marked, Session: session, Project: project}
	switch {
	case agent.CodexCommand(command):
		w.Kind = agent.Codex
	case agent.AgyCommand(command):
		w.Kind = agent.Agy
	case agent.OpenCodeCommand(command):
		w.Kind = agent.OpenCode
	case role == "coordinator" && slices.Contains(closedKinds, boss):
		w.Kind = boss
	}
	if w.Kind == "" {
		return MemoryWriter{}, nil
	}
	if session == Manager {
		w.Project = Manager
	}
	return w, nil
}

// codexNever is the project whose memory Codex never gets, by the user's agreement with its client.
const codexNever = agent.CodexNoSaveProject

// CheckSave refuses a save to scope that w may not make: Codex saves to every project in projects.toml but codexNever
// and to the shared memory, agy and OpenCode as CheckOwn. A Codex working on agent.CodexNoSaveProject saves nowhere.
func (w MemoryWriter) CheckSave(scope string) error {
	// Registering no save server alone would leave dev memory set open
	if err := w.CheckNoSave(); err != nil {
		return err
	}
	if w.Kind != agent.Codex {
		return w.CheckOwn(scope)
	}
	if scope == codexNever {
		return fmt.Errorf("codex never saves to %s's memory", scope)
	}
	if scope != memory.GlobalScope {
		dir, _, err := projectShare(scope)
		if err != nil {
			return err
		}
		if scope == memory.ManagerScope || dir == "" {
			return fmt.Errorf("codex saves to a project in projects.toml or to %s, not to %s", memory.GlobalScope, scope)
		}
	}
	return notLinked(scope)
}

// IsCodexManager reports whether w is the manager running on Codex.
func (w MemoryWriter) IsCodexManager() bool {
	return w.Kind == agent.Codex && (w.Project == Manager || w.Session == Manager)
}

// CheckNoSave refuses every save by a Codex working on agent.CodexNoSaveProject or in the manager.
func (w MemoryWriter) CheckNoSave() error {
	if w.Kind != agent.Codex {
		return nil
	}
	// Its boss by name too: @project may have failed to set
	if w.Project == agent.CodexNoSaveProject || w.Session == "boss-"+agent.CodexNoSaveProject {
		return fmt.Errorf("codex in %s saves no memory", agent.CodexNoSaveProject)
	}
	if w.IsCodexManager() {
		return errors.New("codex in manager saves no memory")
	}
	return nil
}

// CheckOwn refuses scope to a Codex, agy or OpenCode unless it is its own project's, with share_memory.
func (w MemoryWriter) CheckOwn(scope string) error {
	if w.Kind == "" {
		return nil
	}
	if err := w.CheckNoSave(); err != nil {
		return err
	}
	if scope == memory.ManagerScope {
		// Unlike reading, where projectShare lets the manager on agy have its own
		return fmt.Errorf("the manager's memory is closed to %s: ask the user, or a Claude session", w.Kind)
	}
	if scope != w.Project || scope == memory.GlobalScope || w.Kind == agent.Codex && scope == codexNever {
		return fmt.Errorf("%s may change only its own project's memory (%s), not %s's", w.Kind, cmp.Or(w.Project, "none here"), scope)
	}
	_, shared, err := projectShare(scope)
	if err != nil {
		return err
	}
	if !shared {
		return fmt.Errorf("%s can't change %s's memory: share_memory isn't on for it in projects.toml", w.Kind, scope)
	}
	return notLinked(scope)
}

// notLinked refuses a scope whose folder is a link: it may lead to another's memory.
func notLinked(scope string) error {
	root, err := config.MemoryDir()
	if err != nil {
		return err
	}
	dir, err := memory.ScopeDir(root, scope)
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s's memory folder is a link, so it stays closed to other agents than Claude", scope)
	}
	return nil
}

// Save writes t to scope's memory and records it, when CheckSave lets w. An error with a path: the note is
// written, its index line or record not. warnLines as memory.SetTopicWithOptions.
func (w MemoryWriter) Save(scope string, t memory.Topic, opts memory.SetOptions, now time.Time) (path string, warnLines int, err error) {
	if err := w.CheckSave(scope); err != nil {
		return "", 0, err
	}
	root, err := config.MemoryDir()
	if err != nil {
		return "", 0, err
	}
	path, warnLines, err = memory.SetTopicWithOptions(root, scope, t, opts, now)
	if path != "" {
		id := strings.TrimSuffix(filepath.Base(path), ".md")
		if err != nil {
			err = fmt.Errorf("%s/%s is saved, but its line in %s is not: %w", scope, id, memory.IndexFile, err)
		}
		if rerr := w.Record(scope, id, now); rerr != nil {
			err = errors.Join(err, fmt.Errorf("%s/%s is saved, but not recorded for the user's review: %w", scope, id, rerr))
		}
	}
	return path, warnLines, err
}

// MemorySaves is the file in dev's state directory with a line for each save by Codex, agy or OpenCode, for the user's review.
const MemorySaves = "memory-saves.jsonl"

// Record adds w's save of note to scope to MemorySaves; nothing for Claude and the user.
func (w MemoryWriter) Record(scope, note string, now time.Time) error {
	if w.Kind == "" {
		return nil
	}
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	line, err := json.Marshal(struct {
		Time    string `json:"time"`
		Agent   string `json:"agent"`
		Session string `json:"session"`
		Project string `json:"project"` // whose memory
		Note    string `json:"note"`
	}{now.Format(time.RFC3339), w.Kind, w.Session, scope, note})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, MemorySaves), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}

// memoryClosed is why a tool call naming the memory folder is refused.
const memoryClosed = "The shared memory folder is closed to your tools: read it with dev memory show or search, save to your own " +
	"project's with dev memory set <topic> (it checks for secrets). To only mention the folder, write its path in a file's text, not in a command or path."

// AgyMemoryDeny is agy's PreToolUse decision refusing a tool call that names the memory folder, "" for any other event.
func AgyMemoryDeny(input []byte) (string, error) {
	var e struct {
		Event string `json:"hookEventName"`
		Cwd   string `json:"cwd"`
		Tool  struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"toolCall"`
	}
	// Input that isn't JSON is AgyHook's to report
	if json.Unmarshal(input, &e) != nil || e.Event != "PreToolUse" || len(e.Tool.Args) == 0 {
		return "", nil
	}
	root, err := config.MemoryDir()
	if err != nil || !memory.ToolNamesRoot(root, e.Tool.Name, e.Tool.Args, e.Cwd) {
		return "", err
	}
	data, err := json.Marshal(map[string]string{"decision": "deny", "reason": memoryClosed})
	return string(data), err
}
