package herd

import "github.com/ppf/dev/internal/inbox"

// agyRules follow coordinatorPrompt for a coordinator running on agy (Antigravity CLI).
const agyRules = `You run on agy (Antigravity CLI), not Claude Code: where these rules name AskUserQuestion, ` +
	`put the question with dev todo ask` + relayInPane + `/clear and Claude's hooks don't apply — dev's own PreInvocation and ` +
	`Stop hooks inject these rules, your open to do list, and worker inbox updates automatically.`

// agyManagerRules follow managerPrompt for the manager running on agy (Antigravity CLI).
const agyManagerRules = `You run on agy (Antigravity CLI), not Claude Code: where these rules name AskUserQuestion ` +
	`(only for relaying a live permission prompt or dialog), use ask_question (still starting each question with ` +
	`"` + inbox.PermissionRelay + `<project>, "), or send the user to the pane with dev goto <session>. ` +
	`--go, --command and --screenshot are refused on agy (Claude transcript provenance doesn't apply here): for every --kind work hand-on, ` +
	`always put up a hand-on card (dev todo ask --hand-on <boss> --brief-file <file>) and send with --kind work --approval <id> once approved. ` +
	`/clear and Claude's hooks don't apply — dev's own PreInvocation and Stop hooks inject these rules, ~/.config/dev/manager/CLAUDE.md, ` +
	`your manager memory, your open to do list, notes, and boss inbox updates automatically (and re-inject them after compaction). ` +
	`Invoke all dev CLI commands with BypassSandbox:true immediately without trying in the sandbox first — ` +
	`dev connects to the tmux unix socket and accesses ~/.config/dev and ~/.local/state/dev, which fail with EPERM in the agy terminal sandbox.`
