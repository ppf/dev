package opencode

import (
	_ "embed"
	"encoding/json"
	"strings"
)

// Rule is an OpenCode permission rule: the last rule matching a tool call's action and resource decides it.
type Rule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// rulesJSON is dev's rule file for its OpenCode workers (README: OpenCode workers): ask unless plainly read-only,
// and no skill, as a denied one isn't named to the model (~/.agents/skills has no switch).
//
//go:embed rules.json
var rulesJSON []byte

// localJSON is added for a local model's worker (README: OpenCode workers): every edit and shell command in its
// worktree runs unasked, but for what it denies. A guard against slips, no sandbox.
//
//go:embed rules-local.json
var localJSON []byte

// Rules are the permission rules of a worker's session.
func Rules() []Rule { return parseRules(rulesJSON) }

// RulesFor are the rules of a worker on model: for a local one ("local/<id>") Rules, then localJSON. Its denials
// come last, as the last match wins; a deny also holds against an approval OpenCode saved, an ask doesn't.
func RulesFor(model string) []Rule {
	if !strings.HasPrefix(model, "local/") {
		return Rules()
	}
	return append(Rules(), parseRules(localJSON)...)
}

func parseRules(data []byte) []Rule {
	var rules []Rule
	if err := json.Unmarshal(data, &rules); err != nil {
		panic(err) // embedded, checked by a test
	}
	return rules
}

// WorkerModel is the model a worker's session runs: Google AI Ultra plan's, so a changed TUI default can't move a
// worker to another provider.
var WorkerModel = Model{ID: "gemini-4-hydrogen", ProviderID: "google-ai-plan"}
