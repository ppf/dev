package inbox

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/tmux"
)

// OptAgyMemInit is the pane option recording what got its start text on an agy worker: agyStarted's value.
const OptAgyMemInit = "@dev_agy_mem_init"

func coordinatorKind(c *tmux.Client, pane string) string {
	out, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_boss_agent}")
	if err != nil {
		// Fail closed: unknown agent kind must never bypass non-Claude privacy checks.
		return ""
	}
	switch strings.TrimSpace(out) {
	case "", agent.Claude:
		return agent.Claude
	case agent.Codex:
		return agent.Codex
	case agent.Agy:
		return agent.Agy
	default:
		return ""
	}
}

func isCoordinatorPane(c *tmux.Client, pane string) (bool, error) {
	role, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_boss_pane}")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(role) == "coordinator" {
		return true, nil
	}
	_, isCoord, cerr := Coordinator(c, pane)
	return isCoord, cerr
}

// projectShareAllowed is projectShare, a config that can't be read sharing nothing.
func projectShareAllowed(scope string) (projectDir string, shareMemory bool) {
	dir, share, err := projectShare(scope)
	if err != nil {
		return "", false
	}
	return dir, share
}

// projectShare is scope's project directory, "" for none in projects.toml, and whether its memory goes to other agents than Claude.
func projectShare(scope string) (projectDir string, shareMemory bool, err error) {
	if scope == Manager {
		// Manager on agy is an explicit opt-in (dev boss --agent agy) and manager is reserved in projects.toml.
		dir, err := config.ManagerDir()
		return dir, true, err
	}
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return "", false, err
	}
	projects, err := config.Load(cfgPath, nil)
	if err != nil {
		return "", false, err
	}
	p, ok := config.Find(projects, scope)
	if !ok {
		return "", false, nil
	}
	dir, err := p.Dir()
	return dir, p.ShareMemory, err
}

// memorySave tells agentKind how to save to scope, its own, and agy how to read too; "" for dev memory set as it is.
func memorySave(agentKind, scope string) string {
	switch {
	// One the user starts has no save tool
	case agentKind == agent.Codex && os.Getenv(agent.MarkerEnv) == agent.Codex:
		return "save with the save tool of the " + agent.CodexMemoryServer + " MCP server"
	case agentKind == agent.Agy && scope == Manager:
		return "closed to you for writing"
	case agentKind == agent.Agy:
		return fmt.Sprintf("save with `dev memory set %s <topic> --desc <line> --body <text>`, to this project only; run that and dev memory show, list and search with BypassSandbox:true at once", scope)
	}
	return ""
}

func memoryContextForPane(c *tmux.Client, pane, agentKind string) string {
	return memoryContextForPaneRole(c, pane, agentKind, false)
}

func isWorkerPane(c *tmux.Client, pane string) bool {
	out, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_started_by}\t#{@dev_herd}")
	if err != nil {
		return false
	}
	by, boss, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t")
	return by != "" && boss == ""
}

func memoryContextForPaneRole(c *tmux.Client, pane, agentKind string, codexWorker bool) string {
	if agentKind == "" {
		// Fail closed: unknown agent kind must never bypass share_memory checks.
		return ""
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}\t#{@project}")
	if err != nil {
		return ""
	}
	sessionName, project, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t")
	sessionName = strings.TrimSpace(sessionName)
	project = strings.TrimSpace(project)

	scope := project
	if sessionName == Manager {
		scope = Manager
	} else if scope == "" && strings.HasPrefix(sessionName, "boss-") {
		scope = strings.TrimPrefix(sessionName, "boss-")
	}
	if scope == "" || memory.ValidateScope(scope) != nil {
		return ""
	}

	memRoot, err := config.MemoryDir()
	if err != nil {
		return ""
	}
	projectDir, shareMemory := projectShareAllowed(scope)
	// Privacy gate: only send shared memory to OpenAI (Codex) or Google (agy) when explicitly enabled for the project.
	if agentKind != agent.Claude && !shareMemory || agentKind == agent.Codex && scope == codexNever {
		return ""
	}
	if agentKind != agent.Claude {
		if err := memory.CheckScopeContained(memRoot, scope); err != nil {
			return ""
		}
	}

	linkedClaude := false
	if agentKind == agent.Claude && projectDir != "" {
		if claudeDir, err := config.ClaudeConfigDir(); err == nil {
			linkedClaude = memory.IsClaudeLinked(claudeDir, projectDir, memRoot, scope)
		}
	}

	opts := memory.ContextOptions{
		IncludeGlobal: !codexWorker,
		LinkedClaude:  linkedClaude,
		Save:          memorySave(agentKind, scope),
	}
	if codexWorker {
		opts.Read = "inspect with the list, show and search tools of the " + agent.CodexMemoryServer + " MCP server"
		opts.ReadMore = "use the list or search tool of the " + agent.CodexMemoryServer + " MCP server"
	}
	text, err := memory.RenderContext(memRoot, scope, opts)
	if err != nil {
		return ""
	}
	return text
}

// Codex receives the manager's local rules and both complete indexes only at startup.
func codexManagerContext() (string, error) {
	rules, readErr := readManagerClaudeMD(true)
	root, err := config.MemoryDir()
	if err != nil {
		return rules, errors.Join(readErr, err)
	}
	parts := []string{rules}
	for _, scope := range []string{Manager, memory.GlobalScope} {
		if cerr := memory.CheckScopeContained(root, scope); cerr != nil {
			readErr = errors.Join(readErr, cerr)
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, scope, memory.IndexFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			readErr = errors.Join(readErr, err)
			continue
		}
		parts = append(parts, "[dev] Read-only memory index ("+scope+"):\n"+string(data))
	}
	return strings.Join(parts, "\n\n"), readErr
}

// workerRules is the standing rules for pane's agent when dev started it (agent.MarkerEnv) as a coordinator's worker
// (@dev_started_by, set before the agent starts), else "": a boss the manager started has that mark too.
func workerRules(c *tmux.Client, pane, agentKind string) (string, error) {
	// Another kind's is a claude or agy the worker runs itself
	if os.Getenv(agent.MarkerEnv) != agentKind {
		return "", nil
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{@dev_started_by}\t#{@dev_herd}")
	if err != nil {
		return "", err
	}
	if by, boss, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\t"); by == "" || boss != "" {
		return "", nil
	}
	return skill.WorkerRules(agentKind == agent.Claude), nil
}

// workerStart is the start text of a non-boss pane running agentKind: its standing rules (a Codex worker has them as
// developer_instructions, see cmd's codexWorkerRules), then shared memory; "" for none. With err it holds the rest.
func workerStart(c *tmux.Client, pane, agentKind string) (string, error) {
	var rules string
	var err error
	if agentKind != agent.Codex {
		rules, err = workerRules(c, pane, agentKind)
	}
	codexWorker := agentKind == agent.Codex && os.Getenv(agent.MarkerEnv) == agent.Codex && isWorkerPane(c, pane)
	return strings.TrimSpace(rules + "\n\n" + memoryContextForPaneRole(c, pane, agentKind, codexWorker)), err
}

// WorkerContext returns a SessionStart additionalContext JSON payload of workerStart for a non-boss pane running
// agentKind ("" when empty or a coordinator pane); with err it holds what dev could still give.
func WorkerContext(c *tmux.Client, pane, agentKind string) (string, error) {
	if isCoord, err := isCoordinatorPane(c, pane); isCoord || err != nil {
		return "", err
	}
	text, err := workerStart(c, pane, agentKind)
	if text == "" {
		return "", err
	}
	data, jerr := json.Marshal(hookContext("SessionStart", text))
	return string(data), errors.Join(err, jerr)
}

// agyStarted is OptAgyMemInit's value once conversation got its start text: its id and how often it was compacted.
func agyStarted(conversation string, compactions int) string {
	return conversation + " " + strconv.Itoa(compactions)
}

// agyCompactions counts the compactions in an agy transcript: agy keeps the conversationId and fires no hook for one,
// but logs a CHECKPOINT step, whose summary drops what hooks injected before it. 0 for no transcript yet.
func agyCompactions(transcript string) (int, error) {
	if transcript == "" {
		return 0, nil
	}
	f, err := os.Open(transcript)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	n := 0
	for r := bufio.NewReader(f); ; {
		line, err := r.ReadBytes('\n')
		// Quotes inside a step's text are escaped, so this is the step's own type
		if bytes.Contains(line, []byte(`"type":"CHECKPOINT"`)) {
			n++
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

// AgyWorkerHook injects workerStart on a non-boss agy pane's SessionStart or PreInvocation: once per conversationId,
// and again after each compaction. Coordinators get theirs via AgyBossHook.
func AgyWorkerHook(c *tmux.Client, pane string, input []byte) (string, error) {
	var e struct {
		agyBossEvent
		Transcript string `json:"transcriptPath"`
	}
	if json.Unmarshal(input, &e) != nil {
		return "", nil
	}
	if (e.Event != "SessionStart" && e.Event != "PreInvocation") || e.Conversation == "" {
		return "", nil
	}
	if isCoord, err := isCoordinatorPane(c, pane); isCoord || err != nil {
		return "", err
	}
	compactions, cerr := agyCompactions(e.Transcript)
	prev, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptAgyMemInit+"}")
	if err != nil {
		return "", errors.Join(cerr, err)
	}
	// An older dev's value has no count
	if id, count, _ := strings.Cut(strings.TrimSpace(prev), " "); id == e.Conversation {
		if seen, _ := strconv.Atoi(count); compactions <= seen {
			return "", cerr
		}
	}
	text, terr := workerStart(c, pane, agent.Agy)
	if text == "" || terr != nil {
		// Not recorded: the next invocation tries again
		return "", errors.Join(cerr, terr)
	}
	if _, err := c.Run("set-option", "-p", "-t", pane, OptAgyMemInit, agyStarted(e.Conversation, compactions)); err != nil {
		return "", errors.Join(cerr, err)
	}
	data, err := json.Marshal(map[string]any{
		"injectSteps": []any{
			map[string]any{
				"systemMessage": map[string]string{
					"systemMessage": text,
				},
			},
		},
	})
	return string(data), errors.Join(cerr, err)
}

// WorkerStart is workerStart as plain text, for an agent taking it through no hook (OpenCode): "" for a coordinator pane.
func WorkerStart(c *tmux.Client, pane, agentKind string) (string, error) {
	if isCoord, err := isCoordinatorPane(c, pane); isCoord || err != nil {
		return "", err
	}
	return workerStart(c, pane, agentKind)
}
