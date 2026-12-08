package herd

// agyRules follow coordinatorPrompt for a coordinator running on agy (Antigravity CLI).
const agyRules = `You run on agy (Antigravity CLI), not Claude Code: where these rules name AskUserQuestion, ` +
	`put the question with dev todo ask` + relayInPane + `/clear and Claude's hooks don't apply — dev's own PreInvocation and ` +
	`Stop hooks inject these rules, your open to do list, and worker inbox updates automatically.`
