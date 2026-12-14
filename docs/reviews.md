# Regular reviews

The rules of the recurring reviews of how `dev` is used and built, for the dev boss, its workers and an OpenBot bot. Commands, local paths, check files, client rules and one-off additions are in a local annex that is not in this repository. The Thursday run needs both this file and the annex and stops if either is missing. The annex is not for bots.

| Review | When | Who | Result |
|---|---|---|---|
| [Sessions and cooperation](#1-sessions-and-cooperation) | weekly, Thursday | dev boss run, Claude only | report, asks |
| [Model fit](#2-model-fit) | same run | the same worker | model-fit report |
| [Spend](#3-spend) | same run | Claude only | report sections, short summary |
| [Code](#4-code) | same run | Claude readers | code gaps, asks |
| [Memory and rules](#5-memory-and-rules) | same run; weekly repeat proposed | Claude | findings, each with a fix |
| [Stale cards and old decisions](#6-stale-cards-and-old-decisions) | proposed weekly, Wednesday; off until verified | a light reviewer bot | up to 3 parked cards |

## Rules for every review

**Action gates**
- Report only. No repository edit, rule change, memory change or ticked item before the user's pick.
- Never prompt, message, close or clear a session for a review. Sessions still running are read as they are, and the report states the cut-off time.
- A review grants no new permission and changes no gate. If it needs one, that is a separate question to the user.
- A source that can't be read is skipped and named as a gap, unless a section says the review stops. No workaround.

**Privacy**
- No model reads raw transcripts: only the digest script does, and it redacts key-shaped strings and mail addresses. If it reports one left, fix the redaction first and read nothing before. From raw files a model gets only counts, timestamps and fixed type values that local commands produce, never text.
- Session digests hold client data: their readers are Claude only. Digests stay in the session's scratch directory and are not copied anywhere shared.
- No client names, person names, mail text or keys in a report, ask or card. Client-project sessions go by neutral labels; the mapping stays local.
- A project marked as restricted: of its memory, from any source including the save log, only file names and dates reach an eligible Claude reader, and that project's boss checks the content. Its memory, files and session content go to no other provider; the one accepted exception is what the list in [section 6](#6-stale-cards-and-old-decisions) says about it.

**Quota and agents**
- All reviews share the same subscription limits; moving a review to another agent saves nothing by itself.
- The Claude run starts only with subscription limit left, otherwise after the reset. A missed week is covered by the next run. A bug that breaks bosses is fixed at once and does not wait for a review.
- One review worker. Its readers are in-process subagents, never separate sessions; no ultracode, no workflow.

**Asks**
- Check the open list first: no ask or card for something already open there. In these reviews a bot reads it only as [section 6](#6-stale-cards-and-old-decisions) allows.
- An ask carries the question, the finding with its count, a reference into the report, options with cost and effect with the recommended one first, and details: what, why, size, done when.
- Sizes are wall-clock: XS up to 30 minutes, up to L for a day or more.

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

## Light weekly review

### 6. Stale cards and old decisions

A proposal for an existing OpenBot bot of the `dev` project. It is off until the checks below pass; the parked re-check in [Code](#4-code) covers old items meanwhile.

- **Checks:** only rows marked open (`☐`) or waiting (`◌`); ticked rows (`☑`) are left out. Items and asks that their own text shows as overtaken or no longer needed, and items that contradict each other. The plain list has no full details and no dates of adding: age is claimed only where a row shows it, a row that can't be judged from the list is skipped, and a card says that only the list was read.
- **Sources:** `dev todo list --boss boss-dev` as plain text, without `--json` or `--all`; `--disk` only without tmux. The user accepts that this list can mention other projects, restricted ones too: the bot does not quote, summarise or report those items and queries no other project. No files, saved state, memory, rules, transcripts or digests. Memory and rules stay with Claude.
- **Cadence:** proposed weekly, Wednesday, before the Claude run.
- **Who:** the bot on `gpt-6.3-astra`, medium, with no fallback model and no new permission. It runs `dev limits`, that list read and `dev bot todo add`, nothing else. `dev` checks the kind of caller, not this whole role. In this run it adds its parked cards without asking about each one first.
- **Each run:** it starts only with a reliable weekly reading of the bot's pool in `dev limits`: state `ok`, and the remaining share above any weekly pause the user set for the current work. No 5-hour reading is required. A missing reading or a failed list read ends the run with no card; a list with no open row is a successful run with nothing found.
- **Turning it on:** the user confirms the bot's trial card, runs the review once by hand, then sets up the schedule and checks the first unattended run. It stays on only if that run is verified as successful; a stall, failure or unknown outcome turns it off. An add with an error or unknown outcome is not repeated.
- **Output:** at most 3 new parked cards a run, none for something already open on the list or covered by an open cleanup or audit card. Nothing found: no card, one line saying so.
- **Done:** the run named what it read and what it skipped. Cards change nothing until the user or the boss acts on them.
