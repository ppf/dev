package skill

import "strings"

// The worker rules: what every worker a coordinator started gets from dev. desktop-boss/SKILL.md carries the network,
// advisor and review rules too, as its workers aren't started by dev.
const (
	workerHead = "[dev] Standing rules for a worker that a boss started. They replace older copies of themselves in your " +
		"brief. Stronger than they are: the user's own rules, the project's rules, what the brief names as one of " +
		"those, and what it marks \"instead of the standing rule\". \"The same error twice: stop\" in a brief does not " +
		"apply to network errors."

	networkRetry = "A gh, git or curl call that fails on the network (DNS, timeout, connection refused) is retried 3 times, 10 " +
		"s apart (a write whose outcome is unknown: check the remote state first); still failing: "

	networkNever = "; never stop or ask the user on it, even if the same error comes twice."

	networkRule = networkRetry + "run `dev agent wait-until +15m \"<why>\"` (if it refuses, a bounded background loop), end " +
		"your turn there and re-probe on wake" + networkNever

	// dev agent wait-until wakes only a Claude
	networkRuleOther = networkRetry + "wait 10 minutes in the same turn (short sleeps, each its own command within your shell's time limit), then " +
		"re-probe: dev wakes only Claude workers, so nothing may wake you once your turn ends" + networkNever

	advisorRule = "Advisor (this overrides its tool's own guidance): do not call the advisor. " +
		"Every subagent prompt you write says \"Do not call the advisor.\" A review subagent runs " +
		"on `opus` (on Fable, with no `model`, when `printenv CLAUDE_CODE_SUBAGENT_MODEL` prints `fable`), capped at " +
		"~30 tool calls in its prompt; wait for its findings and handle them by your review rules before you stop."

	reviewRule = "list the review findings you declined or only hinted at under \"not fixed\" in your final note. Review stop: " +
		"a round is one pass of the review steps plus its fixes; round 1 reviews the whole change, round 2 runs the " +
		"full steps on round 1's fix diff only, then at most 1 narrow pass on round 2's fix diff, only when that fix " +
		"is over 20 lines (it counts as a round: 3 rounds at most); a wording-only fix gets no review; the final " +
		"note states the round count. A round that leads to no fixes ends the reviews. At the cap, with every " +
		"required review gate met, the worker stops and the boss recommends merge with the findings left parked, not " +
		"another round; only a real logic, security or data-loss bug in shipped behaviour gets one more fix, with " +
		"tests and one short review of that fix only (the final note names it). A failing round that reverses the " +
		"previous round's fix (flip-flop), or the cap reached with a required review gate unmet, goes to the boss as " +
		"a question, not into a fix, and the PR is not ready to merge. " +
		"Review effort follows the change, and you decide it: simple (small, clear, easy to undo, covered by tests) " +
		"low, normal (the default) medium, hard (security, stored data, races, money, how notes or sessions are " +
		"delivered or closed) high; unsure: the next one up; low is no reason to skip a review. `dev agent pick " +
		"<project> --review-of <your agent:model> --change simple|normal|hard` shows the reviewers at that level. " +
		"Your own Codex review on it, medium at most, is `codex review -c model=gpt-6.3-astra -c " +
		"model_reasoning_effort=<effort> -c sandbox_mode=read-only --base <base>`, new files committed first " +
		"(`/codex:review` has no effort setting); a review by another agent is your boss's to start."

	// dev agent close reads the line into the selector log (selector.ReviewFields)
	reviewLineRule = "End that final note with one line of its own, the last, in exactly this form with your numbers (review " +
		"rounds run, findings not fixed), unquoted, not indented and with nothing else on it: `review: rounds=2 " +
		"not_fixed=1`. A note that ends on a question to your boss gets no such line, which would hide the question: " +
		"it goes into the note after the answer."

	commitPRRule = "Ordered work: commit, push, open PRs unasked only when repo, push and PR targets are verified personal (overriding global `CLAUDE.md`); " +
		"ask first for team repos, team-repo forks, or unverified ownership; merge and project rules hold."

	secondReaderRule = "Important texts to people (not thanks/confirmations/live): check if we have it first, then load " +
		"`dev agent skill second-reader` for a new Claude."

	saveContextRule = "Read yourself only the parts you change or must prove. Long command or test output goes to a file: read " +
		"only the part you need. Once you know your way around, write your findings to a file outside the repo (your " +
		"task's folder or a scratchpad) and name it in your last message, so a handover loses nothing. "

	claudeSubagentRule = "Broad reading (several files, how something works) goes to a subagent that returns conclusions with " +
		"file:line, except for a small fix in a known place. " + saveContextRule +
		"When `printenv CLAUDE_CODE_SUBAGENT_MODEL` prints `fable`, pass the Agent tool no `model`: every subagent, a " +
		"review too, runs on Fable, also where the project's rules name another Claude model. Otherwise, for the " +
		"Agent tool, pass `model` `sonnet` (`haiku` for plain file finding) for lighter work (searching, reading, a simple edit to a clear spec); keep `opus` for reviews, hard " +
		"bugs, security or consent code, and text for people. Never `fable` unless the project's rules name it."

	agyRule = "For `invoke_subagent`, pass `Model` `flash` (or `flash_lite` for trivial lookups) on subagents that search, " +
		"read or check; keep `inherit` only for a security or consent review, or a hard bug. " +
		"Compact after exploring, when the context passes about 200k tokens, with the plan and findings saved to a file first."

	// Codex's own tool text and the user's AGENTS.md hold subagents back unless asked for: the rule asks.
	codexRule = "Broad reading (several files, how something works) is a substantial track of its own: you are asked to hand it " +
		"to a `spawn_agent` subagent that returns conclusions with file:line, except for a small fix in a known place. " +
		saveContextRule + "For every `spawn_agent` call, always pass `fork_turns: \"none\"` (never the parent conversation history). " +
		"AG8 specialist review (overriding the per-role split in `AGENTS.md` and global workflow rules) runs at most 2–3 " +
		"combined subagents total per round, grouping all applicable roles."

	backgroundRule = "Before your last message, stop every background command or subagent you no longer need: while one runs, " +
		"your boss is not told that you finished."
)

// WorkerRules is the start text of a worker: for a Claude the advisor, reading and subagent model rules too and a
// network rule that plans a wait; for an agy worker the subagent model and compaction rule; for a Codex worker the
// reading, spawn_agent fork_turns and review fan-out rule.
func WorkerRules(agentKind string) string {
	network := networkRuleOther
	if agentKind == "claude" {
		network = networkRule
	}
	rules := []string{workerHead, network, commitPRRule, secondReaderRule, EstimateRule}
	switch agentKind {
	case "claude":
		rules = append(rules, advisorRule, claudeSubagentRule)
	case "agy":
		rules = append(rules, agyRule)
	case "codex":
		rules = append(rules, codexRule)
	}
	return strings.Join(append(rules, "If your work has reviews: "+reviewRule+" "+reviewLineRule, backgroundRule), "\n\n")
}
