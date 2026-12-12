package herd

// agyRules follow coordinatorPrompt for a coordinator running on agy (Antigravity CLI).
const agyRules = `You run on agy (Antigravity CLI), not Claude Code: where these rules name AskUserQuestion, ` +
	`put the question with dev todo ask; /clear and Claude's hooks don't apply — dev's own PreInvocation and ` +
	`Stop hooks inject these rules, your open to do list, and worker inbox updates automatically.`

// managerAgyRules follow managerPrompt for the manager running on agy (Antigravity CLI).
const managerAgyRules = `You run on agy (Antigravity CLI), not Claude Code: dev's own PreInvocation and ` +
	`Stop hooks inject these rules, your open to do list, and boss inbox updates automatically. ` +
	`Never use ask_question or AskUserQuestion to relay boss items: leave them for the user to answer on the board or /manager web page, ` +
	`or settle obvious/easy boss asks directly with dev todo answer <boss> <n> "<recommended>" --recommended --question "<item text>" --via manager. ` +
	`Never use --go, --command, or --screenshot on agy: for any gated --kind work send, always ask with a non-blocking hand-on approval card ` +
	`(dev todo ask --hand-on --boss manager ...) and send with --approval <id> once the user approves it. ` +
	`For clearing your context, the user runs dev agent clear manager --force (agy reports no context percent, and dev sends agy's /clear). ` +
	`Claude-only flags (manager_autocompact, disableClaudeAiConnectors) do not apply on agy.`
