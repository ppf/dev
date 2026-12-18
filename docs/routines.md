# Routine definitions

Use one `[[routine]]` table per task in `~/.config/dev/routines.toml` (under
`$XDG_CONFIG_HOME/dev` when set). See the [Thursday example](../internal/routines/testdata/thursday.toml).
Thursday at 09:00 and USD 5 per run are examples only. Nothing is installed or run.

- Give each routine a unique `id` (duplicates differing only in case are rejected).
  Set `schedule` to `daily` or a three-letter
  weekday (`Mon` through `Sun`), a space and local 24-hour `HH:MM`.
  Local means the Mac's time zone at run time. A zone change can repeat or skip a time.
- Use `target = "manager"` without a project, or pair `project = "demo"`
  with `target = "boss-demo"`.
- Choose `agent` (`claude`, `codex` or `agy`) and a `model`. Names start with
  an ASCII letter or digit and may also contain dots, underscores and hyphens.
  Approval checks the project's existence and allowed agents, plus any
  model restrictions in `projects.toml`. Project lists override global lists
  for that agent. Manager routines use the global model restrictions.
- Optional `effort` for Claude and Codex accepts `low`, `medium`, `high`, `xhigh`
  or `max`. Codex also accepts `ultra`. Omit it for agy.
- Write the literal task in `task` and completion criteria in `done`. Both
  accept multiple lines with at most two consecutive blank lines. Invisible
  characters and variation selectors are rejected. Use a positive integer for `cost_cap_usd_cents`.

The review prefixes each displayed task, completion and diff row with `  | `.
Tabs display as eight spaces. The prompt counts wrapped rows at the current
terminal width (80 columns if unavailable). The stored text stays unchanged.

`dev routines list` shows definitions, configured channels with their check
intervals, and matching filenames in `~/Library/LaunchAgents` (plists starting
with `dev.` or containing `.dev-`). It neither reads plist contents nor checks
whether launchd loaded them.

Use `dev routines show thursday` to inspect the definition. In a plain terminal,
run `dev routines approve thursday`, check the displayed fields and type `yes`.
Approval binds the SHA-256 of that routine's parsed fields, including whitespace
in task text. Comments and other routines do not affect it. A changed definition
is unapproved. Restoring the approved fields restores the match unless you
withdrew approval with `dev routines withdraw thursday`. Withdrawal also works
after removing the definition. Both commands refuse recognized agent sessions.
Everything runs under one user account. This stops mistakes and accidental edits,
not a program that modifies the approvals file or strips its agent markers on purpose.

Approval history lives in `$XDG_STATE_HOME/dev/routines/approvals.json`
(default `~/.local/state/dev/routines/approvals.json`). It records hashes,
IDs, actions, timestamps and the full approved definitions, including task
and completion text. Withdrawal retains that history. Keep secrets out of
definitions. Re-approval shows changes from the last saved definition.
If the journal is damaged, moving it aside returns every routine to `waiting`.
Restoring an old journal can restore approvals you later withdrew. Check
the current definitions and approvals after restoring a backup.
