# Routine definitions

Use one `[[routine]]` table per task in `~/.config/dev/routines.toml` (under
`$XDG_CONFIG_HOME/dev` when set). See the [Thursday example](../internal/routines/testdata/thursday.toml).
Thursday at 09:00 and USD 5 per run are examples only. Nothing runs until you approve a routine.

- Give each routine a unique `id` of at most 64 characters (duplicates differing only in case are rejected).
  Set `schedule` to `daily` or a three-letter
  weekday (`Mon` through `Sun`), a space and local 24-hour `HH:MM`.
  Local means the Mac's time zone at run time.
- Use `target = "manager"` without a project, or pair `project = "demo"`
  with `target = "boss-demo"`.
- Choose `agent` (`claude`, `codex` or `agy`) and a `model`. Names start with
  an ASCII letter or digit and may also contain dots, underscores and hyphens.
  Approval checks the project's existence and allowed agents, plus any
  model restrictions in `projects.toml`. Project lists override global lists
  for that agent. Manager routines use the global model restrictions.
- `effort` for Claude and Codex accepts `low`, `medium`, `high`, `xhigh`
  or `max`. Codex also accepts `ultra`. Approval needs it for both. Omit it for agy.
  The manager runs on Claude or agy only.
- Write the literal task in `task` and completion criteria in `done`. Both
  accept multiple lines with at most two consecutive blank lines. Invisible
  characters, variation selectors and conjoining Hangul letters are rejected, and both
  together take at most 6000 bytes: name a file for more. Use a positive integer for `cost_cap_usd_cents`.

The review prefixes each displayed task, completion and diff row with `  | `.
Tabs display as eight spaces. The prompt counts wrapped rows at the current
terminal width, every character outside Latin as two cells. `approve` needs a
readable width of at least 40 columns. The stored text stays unchanged.

`dev routines list` shows definitions with their next and last run, configured channels with their check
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

## Runs

`dev channels poll`, which launchd runs every minute after `dev channels install`,
starts `dev routines tick` as a process of its own once a routine was approved: before the first
approval nothing runs and no state folder is made.
The mail check and the routines can't stop or delay each other. dev never runs launchctl.

- **When:** a run is due once per routine and local date, when the Mac's clock reaches its
  time. The hour the spring change skips is due right after it, the one the autumn change
  repeats counts once, at the first. An approval or `dev routines on` at or after today's time waits
  for the next one.
- **Missed runs:** a run missed because the Mac slept, was off or a limit held it starts late
  the same day, once. After that day only its latest missed run is recorded as missed, and none is made up for,
  however many days passed.
- **Checks:** right before every start, every new try and again as the task is queued, dev looks the
  definition up and compares its approved hash. An approval or `dev routines on` newer than the time the run was
  due ends it too: switching off and on, or withdrawing and approving again, never lets a waiting run through.
  `projects.toml` is checked again for the project, agent and model. A routine that may not run is told once
  (notification and log), not every minute.
- **Start:** a closed boss or manager starts on the approved agent, model and effort, and closes
  itself after a rest like one started for a channel. An open one gets the task as
  it is. The run records the agent and model it runs on.
- **Delivery:** the task goes to the inbox once, word for word, with the completion text and cost cap.
  After a crash the next tick goes on where the last stopped. A failed start is tried 5 times, 10
  minutes apart.
- **End:** a run is finished once its session, with the workers it started for it, rests for a minute.
  dev doesn't judge the completion text. After 24 hours without that it failed. So it did when its session closed,
  unless the task is still unread: then the boss or manager is started again for it, 5 starts at most. Only dev
  routines starts a closed manager for a task. A run that ends takes its unread task back. While dev can't read
  whether the task was taken or read, the run stays open and is looked at again each minute, past the 24 hours too.
- **Limits:** a run doesn't begin while the limit of the agent doing the work is out or its weekly one is under
  10%, and a boss or the manager gets at most 6 routines a day. The agent's limit is asked before every
  start, a new try's and one for an unread task too; waiting for it uses up none of the 5 tries. Past the cost cap the session is told once to stop and
  you get a notification. dev doesn't kill it. The cap is the approved one: editing the file doesn't move it.
- **Cost:** what Claude reports for the session and its workers since the task, so an open boss's
  other work counts too. With Codex or agy in it the cost is `unknown`, and the cap covers only a known cost.

A task changes none of the boss's rules: it sends nothing to people by itself.

`dev routines history [id]` shows the latest 20 runs. They are kept in `runs.json` beside the
approvals, 200 per routine. If that file is damaged no routine runs: moving it aside
starts a new history. `tick.log` there holds warnings and errors.

`dev routines off` stops all routines at once, also for an agent. `dev routines on` needs your own
terminal. `withdraw` works while a run is due or starting. Both take back a task its closed boss or manager
hasn't read, within a minute, also from the inbox of a session opened by hand just as dev takes it back; one
already on its way to the agent stays, and its run is followed from then on. Neither takes back one an open session has, read or not: stop it there.
A `switch.json` that doesn't say clearly whether and when routines were switched counts as off. While that file or
another one there belongs to another user, nothing starts.
