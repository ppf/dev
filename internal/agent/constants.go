package agent

import "cmp"

// ClaudeSubagentModelEnv is the environment variable that sets which model Claude's subagents use.
const ClaudeSubagentModelEnv = "CLAUDE_CODE_SUBAGENT_MODEL"

// SonnetSubagentModel is a worker's ClaudeSubagentModelEnv unless another model is given (SubagentEnv).
const SonnetSubagentModel = "sonnet"

// SubagentEnv is what a Claude worker's command starts with: its subagents' model, SonnetSubagentModel for "".
func SubagentEnv(model string) string {
	return ClaudeSubagentModelEnv + "=" + cmp.Or(model, SonnetSubagentModel) + " "
}
