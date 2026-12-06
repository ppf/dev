package inbox

import (
	"encoding/json"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

// OptAgyMemInit is the pane option recording the last conversationId that received shared memory on an agy worker.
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

func projectShareAllowed(scope string) (projectDir string, shareMemory bool) {
	if scope == Manager {
		dir, err := config.ManagerDir()
		if err != nil {
			return "", false
		}
		return dir, false
	}
	cfgPath, err := config.DefaultPath()
	if err != nil {
		return "", false
	}
	projects, err := config.Load(cfgPath, nil)
	if err != nil {
		return "", false
	}
	p, ok := config.Find(projects, scope)
	if !ok {
		return "", false
	}
	dir, err := p.Dir()
	if err != nil {
		return "", false
	}
	return dir, p.ShareMemory
}

func memoryContextForPane(c *tmux.Client, pane, agentKind string) string {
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
	if agentKind != agent.Claude && !shareMemory {
		return ""
	}

	linkedClaude := false
	if agentKind == agent.Claude && projectDir != "" {
		if claudeDir, err := config.ClaudeConfigDir(); err == nil {
			linkedClaude = memory.IsClaudeLinked(claudeDir, projectDir, memRoot, scope)
		}
	}

	text, err := memory.RenderContext(memRoot, scope, memory.ContextOptions{
		IncludeGlobal: true,
		LinkedClaude:  linkedClaude,
	})
	if err != nil {
		return ""
	}
	return text
}

// WorkerMemoryContext returns a SessionStart additionalContext JSON payload of shared memory for a non-boss pane
// running agentKind (or "" if empty, coordinator pane, disabled, or linked Claude).
func WorkerMemoryContext(c *tmux.Client, pane, agentKind string) string {
	if isCoord, err := isCoordinatorPane(c, pane); isCoord || err != nil {
		return ""
	}
	text := memoryContextForPane(c, pane, agentKind)
	if text == "" {
		return ""
	}
	data, err := json.Marshal(hookContext("SessionStart", text))
	if err != nil {
		return ""
	}
	return string(data)
}

// AgyWorkerMemoryHook injects shared project memory once per conversationId on a non-boss agy pane's PreInvocation.
// Coordinators receive memory via AgyBossHook and startListFor instead.
func AgyWorkerMemoryHook(c *tmux.Client, pane string, input []byte) (string, error) {
	var e agyBossEvent
	if json.Unmarshal(input, &e) != nil {
		return "", nil
	}
	if e.Event != "PreInvocation" || e.Conversation == "" {
		return "", nil
	}
	if isCoord, err := isCoordinatorPane(c, pane); isCoord || err != nil {
		return "", err
	}
	prev, err := c.Run("display-message", "-p", "-t", pane, "#{"+OptAgyMemInit+"}")
	if err == nil && strings.TrimSpace(prev) == e.Conversation {
		return "", nil
	}
	text := memoryContextForPane(c, pane, agent.Agy)
	if text == "" {
		return "", nil
	}
	if _, err := c.Run("set-option", "-p", "-t", pane, OptAgyMemInit, e.Conversation); err != nil {
		return "", err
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
	if err != nil {
		return "", err
	}
	return string(data), nil
}
