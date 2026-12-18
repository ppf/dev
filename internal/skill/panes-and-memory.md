## Codex panes

With its hooks (`dev state --codex`), a Codex pane has a state and works like Claude; an approval request shows as `waiting` and refuses prompts. Without its hooks (`state` is `""`), `wait` and `prompt --wait` refuse it: send with plain `prompt`, then poll `read` until its output stops changing. A menu no hook tells (an update, a trust question) refuses prompts too: `read` it, relay it to the user while the pane shows it (never on the list) and answer with `send-keys` per their pick. In the `workspace-write` sandbox a worker commits in its worktree without an approval. `dev agent wait-until` wakes only Claude. For Codex, agy and OpenCode, omit the planned-wait line and have the worker wait in the same turn.

## agy panes

An agy pane (`agent` is `Agy`) starts `idle` once its input box showed; with its hooks (`dev state --agy`) `prompt --wait`, `wait`, `read` and `close` work as for Claude, and a turn ended by Esc or a declined permission prompt settles to `idle` from its screen. Its permission prompts and questions show as `waiting` and reach you as "needs a decision" notes, as a Claude worker's do: a question with its options (also in `get --json` `questions`), a permission prompt as `allow <tool>: <command>`, read from its screen within seconds. Relay either as for Claude, while the pane shows it and never on the list: `read` the pane, ask the user with AskUserQuestion, then `send-keys` the pick: agy's lists take the option's digit alone (`1` runs the command, `4` cancels it; `2` picks a question's second option), no `enter`; `esc` cancels a permission prompt or skips a question. Without the hooks its start records no state and says so: use plain `prompt` and `read`. `prompt --wait /clear` is refused.

## Shared memory and rules

Project memory across Claude, Codex and `agy` lives in `~/.config/dev/memory/<project>/` (with `_global/` for cross-project entries and `manager/` for the manager):

```bash
dev memory list [scope] [--all] [--global]        # list topics
dev memory show [scope] <topic>                   # read one topic
dev memory search <query> [--project <p>] [--all] # search across topics
dev memory set [scope] <topic> --desc "..." --type feedback|project|user|reference --body "..."
dev memory context [scope]                        # bounded summary (used by hooks)
dev memory doctor [--project <p>]                 # check links, permissions, rules alignment
dev memory migrate [--apply --link-claude]        # preview by default; migrates ~/.claude memory
```

- **Opt-in cross-provider sharing:** Claude always reads/writes linked `~/.config/dev/memory/<project>/`; automatic hook injection into Codex and `agy` requires `share_memory = true` on that `[[project]]` in `projects.toml` (Codex never gets `vitay`'s).
- **Codex, `agy` and OpenCode:** `dev memory set`/`rm` in `agy` and OpenCode take only their own project, and only with `share_memory = true`; Codex in `vitay` must never save to any scope, including `_global` and other projects. Elsewhere Codex may save to `_global` and every configured project except `vitay` (never `manager`). Codex may remove only from its own shared project, never `vitay`. Each of these saves is recorded in `memory-saves.jsonl` in dev's state directory; `agy` runs it outside its sandbox (BypassSandbox), and its other tool calls naming the folder are refused. A Codex sandbox blocks shell writes there. In `vitay`, dev supplies no save server. Elsewhere, Codex sessions started by dev use the `save` tool of `dev_memory` without a prompt. Each way checks for secrets. This stops mistakes, not an agent that works around it.
- **Rules alignment:** keep global cross-model instructions in `~/.config/dev/memory/_global/AGENTS.md` imported via `@~/.config/dev/memory/_global/AGENTS.md` in `~/.claude/CLAUDE.md`, and repo rules in `AGENTS.md` (with `@AGENTS.md` or a symlink in `CLAUDE.md`).
