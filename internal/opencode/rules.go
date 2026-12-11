package opencode

import (
	_ "embed"
	"encoding/json"
)

// Rule is an OpenCode permission rule: the last rule matching a tool call's action and resource decides it.
type Rule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// rulesJSON is dev's rule file for its OpenCode workers: OpenCode's own default allows every tool call, so a worker's
// session asks for anything but reading and searching the project, a few read-only commands and plain go
// build|vet|test ./... (which run the project's code); the asks at its end override those for words that write a file,
// run another program or show a secret.
//
//go:embed rules.json
var rulesJSON []byte

// Rules are the permission rules of a worker's session.
func Rules() []Rule {
	var rules []Rule
	if err := json.Unmarshal(rulesJSON, &rules); err != nil {
		panic(err) // embedded, checked by a test
	}
	return rules
}

// WorkerModel is the model a worker's session runs: Google AI Ultra plan's, so a changed TUI default can't move a
// worker to another provider.
var WorkerModel = Model{ID: "gemini-4-hydrogen", ProviderID: "google-ai-plan"}
