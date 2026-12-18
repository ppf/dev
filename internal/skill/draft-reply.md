# Drafting replies to people (`--type draft`)

General workflow for preparing a reply draft in any project. Stricter project rules win.
**Only the user sends messages to other people.**

## Flow
1. **Check whether a reply is due.**
   - Open chat or mail thread passed on by the user: prepare a reply draft (or a short interim reply without a date if the full answer needs longer work).
   - "No reply needed": only when the user is just in copy and nobody asks them anything — submit it through the same `dev todo ask --type draft` step.
   - Live answers during a call go to the user at once.
2. **Verify facts at the source before drafting.**
   - Gather verbatim request, channel, length, facts with their sources, what stays out, what must not be promised, and the latest message of the thread.
   - Check every fact against repo docs or project records, never from a summary.
   - For important texts (request, agreement, date, document; not thanks, confirmations, live answers): first check whether we already have or can get what is asked, then run `dev agent skill second-reader` with a fresh Claude before asking for confirmation.
3. **Ask for confirmation (`dev todo ask --type draft`).**
   - Put the full draft, the message it answers, sources, and any doubts in a file whose path is the last `--context` line.
   - Offer at least two options with exactly one marked `(Recommended)` (e.g. save to drafts place vs escalate to the user).
   - Never use `--decided` or `--obvious` on boss-restricted types (`--type draft`, `--type people`, `--type taste`, or any custom question kind).
   - In projects with OpenBot enabled (`bot = true`, or `bot_all` unless the project sets `bot = false`, in `projects.toml`), asks route to OpenBot (`dev` refuses manager answers). Otherwise, in `dev boss`, the manager reviews the context file: if it returns remarks once, fix the draft and update the same ask with `dev todo ask --replaces <n>`.
   - To settle under an active approved rule (`--rule <id>`), the manager must still pass `--knew`, `--why`, `--basis`, and `--unless`; rule-settled `--type draft` asks are capped at 5 per day across all projects (and auto-paused on overrule/disagree). Without an active approved rule, at the daily cap, or if the draft touches anything reserved for the user, the ask stays open for the user.
4. **Save confirmed draft to the project's drafts place.**
   - Re-read the last message of the thread right before saving. If something new arrived, do not save — report it instead.
   - Place one clean, paste-ready final text (and any needed checked diagram/file) in the project's drafts place, addressed only to the user. Never send to the addressee, chat, or thread.
   - If the project has no configured drafts place, keep the draft in the item's `--details` (`Stan: Draft ready, not sent`).
   - Keep one list item for the user to send: to whom, which thread, where the draft is saved, what to attach, and anything left out because only the user knows it.

## Always stays with the user
- Sending to any person,
- Dates, hours, scope, money, contracts, and accepting a date someone proposed,
- Access, secrets, and hard-to-undo steps,
- Facts only the user knows (leave them out and note what is missing, or ask the user first).
