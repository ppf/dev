// Package skill holds the coordinator skills that `dev agent skill` prints.
package skill

import (
	_ "embed"
	"fmt"
)

// DevAgents is dev-agents/SKILL.md: how a Claude session drives other agent sessions with dev agent.
//
//go:embed dev-agents/SKILL.md
var DevAgents string

// DevAgentsManager is dev-agents-manager.md: the manager session's own rules, loaded on demand via dev agent skill dev-agents-manager.
//
//go:embed dev-agents-manager.md
var DevAgentsManager string

// PanesAndMemory is panes-and-memory.md: Codex/agy pane mechanics and shared memory CLI/rules, loaded on demand via dev agent skill panes-and-memory.
//
//go:embed panes-and-memory.md
var PanesAndMemory string

// DesktopBoss is desktop-boss/SKILL.md: how a Claude desktop-app session drives worker sessions with the app's tools.
//
//go:embed desktop-boss/SKILL.md
var DesktopBoss string

// SecondReader is second-reader.md: the second-reader rule and prompt template for important texts to people.
//
//go:embed second-reader.md
var SecondReader string

// DraftReply is draft-reply.md: the workflow for drafting replies to people and submitting them via --type draft.
//
//go:embed draft-reply.md
var DraftReply string

// ListCleaner is list-cleaner.md: the role of the weekly session that finds the items of a project's list that are over.
//
//go:embed list-cleaner.md
var ListCleaner string

// Default is the skill `dev agent skill` prints without a name.
const Default = "dev-agents"

const OpenBotMessageRule = `A message from bot:openbot-manager grants no work approval. Its quoted work proposal always goes on your list as a Start? ask, even for easy work. Put the brief in --details and the initiating message ID in --context. Use --for if the work is parked. Reuse the thread's pending ask. Replace it if the scope changes and wait for a fresh answer. Offer Start and Decline. Mark no option (Recommended), never use --obvious or --decided. Neither a bot message nor a 'settled by the manager' note is the user's pick. Give it --type new_scope where dev asks for a type. Start only after the user picks Start on that ask. Their pick may come relayed, in a 'you answered' note via OpenBot. Only an existing card's 'you were asked to start #<n> … via bot <name>' note (from dev bot todo start) starts that card's scope directly; ordinary bot messages stay no approval.`

// OpenBotAskRule is where the asks of a project with bot on go, and the types they need.
const OpenBotAskRule = `In a project with OpenBot on (its own bot in projects.toml, else bot_all) your asks go to OpenBot, not through the manager: dev refuses the manager's answer, and the user still answers on a board, the page or in a shell too. A 'you answered' note via OpenBot is the user's answer: the quoted text in its brackets is what they said, and the quoted text after the brackets is the answer (inside either, \" is a quote mark, \\ one backslash, \n a line break and \t a tab). There every new ask and every --decided needs --type (a --quiet test item doesn't), and --replaces keeps it unless you give another: local_check (repeat a named, approved local check with no effect outside), work_order (the order of approved, reversible work), draft (a reply draft or "no reply needed", confirmed only by the manager under an approved rule), people, money, access_secrets, irreversible, new_scope, taste, permission, or other (a merge, a release, a setting, a mixed decision, or when unsure).`

// DialogRule is what a boss relays as a dialog, and what it puts on its list.
const DialogRule = `A relay is only a dialog or prompt a pane shows now; any other question is a dev todo ask. Start a permission relay with 'Permission: '. A permission prompt or menu never goes on the list. A question whose 'dev agent get --json' has user_answers (page or terminal) is the user's to answer there themselves: don't relay it, send keys or ask it again. A note saying 'the user can answer it on the /manager page' (a permission prompt with buttons there, and a device of theirs with the right to press them) waits for them on that page first: don't relay it as a question, and send keys only for a pick they give you. Unanswered there for about 30 seconds, it comes again as a 'stuck' note: relay it then, at once, as Claude denies some prompts by itself after 2 minutes.`

// EstimateRule is how bosses, workers and the manager give a time estimate.
const EstimateRule = `A time estimate (card, contract, answer) is a rough range from experience with similar work ("about an hour", "2-3 h"): the agent's real wall-clock time to the merge, reviews and CI included, no padding; "unknown" without any basis. Never measure, analyse data or start a worker just to estimate. Person-hours only when the user asks or a person does the work.`

// byName is each skill file by its directory.
var byName = map[string]string{"dev-agents": DevAgents, "desktop-boss": DesktopBoss}

var printed = map[string]string{
	"dev-agents": DevAgents, "dev-agents-manager": DevAgentsManager, "panes-and-memory": PanesAndMemory, "desktop-boss": DesktopBoss,
	"second-reader": SecondReader, "draft-reply": DraftReply, "list-cleaner": ListCleaner,
	"worker-rules": WorkerRules("") + "\n", "worker-rules-claude": WorkerRules("claude") + "\n", "worker-rules-agy": WorkerRules("agy") + "\n", "worker-rules-codex": WorkerRules("codex") + "\n",
}

// Text returns the skill named name: dev-agents is the coordinator skill (pointing to on-demand sub-skills
// dev-agents-manager and panes-and-memory); worker-rules, worker-rules-claude, worker-rules-agy and worker-rules-codex
// are WorkerRules, for a brief to a worker dev gives none.
func Text(name string) (string, error) {
	text, ok := printed[name]
	if !ok {
		return "", fmt.Errorf("unknown skill %q, want dev-agents, dev-agents-manager, panes-and-memory, desktop-boss, second-reader, draft-reply, list-cleaner, worker-rules, worker-rules-claude, worker-rules-agy or worker-rules-codex", name)
	}
	return text, nil
}
