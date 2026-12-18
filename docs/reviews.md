# Regular reviews

The rules of the recurring reviews of how `dev` is used and built, for the manager, the bosses and their workers. Commands, local paths, check files, client rules and one-off additions are in a local annex that is not in this repository. The Thursday run needs both this file and the annex and stops if either is missing.

| Review | When | Who | Result |
|---|---|---|---|
| [Sessions and cooperation](#1-sessions-and-cooperation) | weekly, Thursday | dev boss run, Claude only | report, asks |
| [Model fit](#2-model-fit) | same run | the same worker | model-fit report |
| [Spend](#3-spend) | same run | Claude only | report sections, short summary |
| [Code](#4-code) | same run | Claude readers | code gaps, asks |
| [Memory and rules](#5-memory-and-rules) | same run; weekly repeat proposed | Claude | findings, each with a fix |
| [Stale cards and old decisions](#6-stale-cards-and-old-decisions) | weekly, Thursday, per project | a short Claude worker of each project's boss | sure items closed with proof, one ask for the rest |

## Rules for every review

**Action gates**
- Report only. No repository edit, rule change, memory change or ticked item before the user's pick. One exception, by the user's decision of 2026-12-17: in [section 6](#6-stale-cards-and-old-decisions) a boss closes the sure items of its own list and notes mistakes in its project's memory topic `list-cleaner`.
- Never prompt, message, close or clear a session for a review. Section 6 is the exception: the manager hands it to each boss, and the boss starts and closes its own worker. Sessions still running are read as they are, and the report states the cut-off time.
- A review grants no new permission and changes no gate. If it needs one, that is a separate question to the user.
- A source that can't be read is skipped and named as a gap, unless a section says the review stops. No workaround.

**Privacy**
- No model reads raw transcripts: only the digest script does, and it redacts key-shaped strings and mail addresses. If it reports one left, fix the redaction first and read nothing before. From raw files a model gets only counts, timestamps and fixed type values that local commands produce, never text.
- Session digests hold client data: their readers are Claude only. Digests stay in the session's scratch directory and are not copied anywhere shared.
- No client names, person names, mail text or keys in a report, ask or card. Client-project sessions go by neutral labels; the mapping stays local.
- A project marked as restricted: of its memory, from any source including the save log, only file names and dates reach an eligible Claude reader, and that project's boss checks the content; the worker of section 6, inside that project, reads it too. Its memory, files and session content go to no other provider; the one accepted exception is what the dev boss's list says about it to bots that read that list ([section 6](#6-stale-cards-and-old-decisions)).

**Quota and agents**
- All reviews share the same subscription limits; moving a review to another agent saves nothing by itself.
- The Claude run starts only with subscription limit left, otherwise after the reset. A missed week is covered by the next run. A bug that breaks bosses is fixed at once and does not wait for a review.
- One review worker, and for section 6 one per project. Its readers are in-process subagents, never separate sessions; no ultracode, no workflow.

**Asks**
- Check the open list first: no ask or card for something already open there.
- An ask carries the question, the finding with its count, a reference into the report, options with cost and effect with the recommended one first, and details: what, why, size, done when.
- A size is a time estimate by `dev`'s estimate rule (`EstimateRule` in `internal/skill/embed.go`).

## Weekly Claude run

The manager hands the run to the dev boss with the period: from the previous report's cut-off to the run. A period not yet analysed is finished first, including the rest of a partly read day. The boss starts one worker (Opus, medium effort). Reviews 1 to 5 run on Thursday and cover that period unless a section names another scope; all of them only report.

### 1. Sessions and cooperation

- **Checks:** where work or information was lost, doubled or delayed between manager, bosses and workers (hand-ons, relays, asks answered twice or never, waits, retries, denied actions, unread queued prompts). The manager's judgement: each hand-on, assessment, settled-or-asked decision and relayed fact as right, wrong or unverified. Which earlier fixes held, from the previous report's proposals and the releases since. After each compaction: did the session forget an open ask, item, pick or running worker, repeat finished work, or claim something the lines before don't show.
- **Sources:** redacted digests of the period's transcripts, `dev`'s state cut to the period (sessions, messages, hand-offs, lists), the previous report. State that `dev` keeps only for a while is named as a limit.
- **Scope:** every session of the period. A session without a transcript is named as missing.
- **Who:** Sonnet readers, at most 8 at once and 8 per analysed day; small sessions share a reader. Manager and boss digests are read in full, large worker digests in part, and the report says what was cut. Aim at 1–3 million tokens a run.
- **Output:** a short report: inventory (sessions, model and effort, times, cost, restarts and compactions, token use of the run), ranked cooperation findings with their cause in `dev`, the manager judgement table, fixes held or regressed, ranked proposals with sizes (only new ones or changed status), compaction cases with their proof lines. Each proposal is filed as an ask.
- **Done:** all parts are there, the token use is stated, the key and name checks of the annex print nothing, capitalised words were checked by eye for names, asks are filed, and the dev boss got one line per part with the report's path and the ask numbers.

### 2. Model fit

- **Checks:** whether each session's model and effort suited its task, by the model table of the `dev-agents` skill, and the cost per finished task and per request by model.
- **Sources:** the signals the fit script counts from the digest: errors, failed checks, review runs and findings, take-overs, restarts with another model or effort, corrections by the user. Codex sessions are rated from their digest rows; a session with no data is marked so.
- **Scope and who:** every session of the period, rated by the review worker itself from the digest, without readers.
- **Trouble signal:** taken over or raised once, corrected by the user once, 2 failed checks, or 5 findings.
- **Verdict**, one per session, first that holds:
  1. *under*: a trouble signal on Sonnet or Haiku, or a model below its task's row;
  2. *right, watch*: a trouble signal on the task's own model (try one effort up next);
  3. *over*: a model or effort above the row and no trouble signal (note when it ran no check);
  4. *no signal*: under 15 requests with no review and no failed check, or the task's shape is unclear;
  5. *right*: the rest.
- Coordinators are outside the table: cost, effort and corrections, "no signal" unless a trouble signal holds.
- **Output:** a report with a table per group, counts per verdict and model, one line for each over or under row with the signal that decided it, and what the table should change if this holds on more days. No table change from one day.
- **Done:** every session has a verdict.

### 3. Spend

- **Checks:** needless requests and messages between manager, bosses and workers; cost per role and project; boss inbox deliveries (per coordinator, day, sender and kind, own turn or folded into a running one, cost, how many changed nothing, how many came within 2 minutes of the previous one); advisor calls and their share, and whether to limit the advisor to some roles; turns started by plugins or hooks.
- **Sources:** the same digests and readers, so Claude only; counts and timestamps from raw files, by local commands, where the digest doesn't show a delivery. Codex and agy rows come from the digest's metadata only.
- **Scope and who:** all sessions of the period, by the session readers and the review worker.
- **Measure:** share of the weekly subscription limit, not money. With no limit reading, give shares of the week's estimated total and say so.
- **Output:** the findings and proposals of the session report, plus a short summary with the top 5 cuts.
- **Done:** each cut has a count, an estimated saving and a size, compared with the previous run's cuts and the open items.

### 4. Code

- **Checks:** gaps in this repository: bugs, unhandled cases and error paths, security holes, races, CLI behaviour that contradicts the prompt rules or skill texts, and drift between them. Not style. Parked findings are re-checked: still holds, fixed (with evidence) or changed.
- **Sources:** the repository; tests only where a gap needs them; the open list for duplicates.
- **Scope:** the whole repository on the first run, then the files changed since the last report, the areas the session analysis flags and the parked findings.
- **Who:** Opus readers, split by package or area, at most 8 at once. They have their own budget, estimated at 2–4 million fresh tokens for a full pass; the report gives the code step's use apart from the session part.
- **Output:** a ranked table (area, `file:line`, gap, failure scenario, fix, size, duplicate of) and the parked re-check table. Asks are grouped by area, at most about 8 a run; the rest stay in the report. Ticking stays with the boss.
- **Done:** each listed gap was checked against the code, not taken on a reader's word; the key and name checks pass.
- With the weekly limit short, this step waits for the next run before the session part is cut, and the report says so.

### 5. Memory and rules

- **Checks:** entries in the wrong project, duplicates, contradictions, outdated facts and anything that looks like a password (name the file, never the value).
- **Sources:** what changed since the last report in the [shared memory](../README.md#shared-memory-and-rules-dev-memory) of every project and the global rules, the rule files, and the log of memory saves by Codex and Antigravity. Restricted projects as above.
- **Cadence:** the first run is agreed; repeating it every week is proposed until the user confirms.
- **Who:** the Claude run. Giving any part to a bot is a new decision of the user, who first needs confirmed access and no other standing check covering it.
- **Output:** findings, each with a proposed fix. No second report of what another standing check or an open card already covers.
- **Done:** every changed file was looked at or named as skipped; changes wait for the user's pick.

## Weekly check of each list

### 6. Stale cards and old decisions

Replaces the earlier proposal of a weekly bot review. The worker's whole text is `dev agent skill list-cleaner` ([source](../internal/skill/list-cleaner.md)), the same for every project; this section only says how it fits the other reviews.

- **Checks:** which open items of a project's list are done, outdated or part of another item, each with proof from a source: code, a PR that was read, a release, a log, the live state. A title, a link to a merged PR or a version that has passed is no proof.
- **Sources:** the project's list with details, its code, PRs, rules and memory, and its own additions in the memory topic `list-cleaner`. An item about another project stays open, named by number only and not looked up.
- **Scope:** the first run takes the whole list. After that items that changed, have a new PR state or were last checked 4 weeks ago, the longest unchecked first, at most 40 a project. A list with no open item is skipped.
- **Who:** Claude only, in every project. The manager hands the run to each project's boss together with the session analysis; the boss starts one short worker, which only reads and reports. The manager checks its own list itself. A project's data stays in that project's run.
- **Closing:** the boss checks that the proof holds and, right before each tick, that the item is unchanged, then ticks the sure ones with the proof in `--result`. Never closed this way: the user's items, asks, items waiting on a person or an open ask, items someone works on. They go with the doubtful ones and the merges in one ask for the user; its answer covers only what that run proposed.
- **Mistakes:** a wrong close, a reopened item or "still needed" as an answer goes at once into that memory topic. The same kind in two projects, or twice in one: the session analysis proposes a change of the text.
- **Output:** `result.md`, `close.tsv` and `ask.tsv` of the run, and `checked.tsv` with the last check of each item, under `~/.local/state/dev/list-cleaner/<project>/`; the cost of the run in `result.md`.
- **Done:** every item taken has a verdict with evidence, every closed one has its proof in `--result`, and there is at most one ask.

Bots that close stale cards (`dev bot todo done`, `dev bot triage`) are no part of this review. What they may do is each project's `bot_todo_done` in `projects.toml`, off by default and the same for every bot. The user accepts that the dev boss's list, which any bot can read, can mention other projects, restricted ones too.
