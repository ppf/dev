# Second reader for important texts to people

Use this when a worker or boss prepares an important text to a person. A **new Claude** (fresh subagent) reads it before the user sees it. No other company's model is used in this version. Stricter project rules win. Sending to a person still needs the user's explicit "send" on the final version.

## Which texts get a second reader

- **Yes:** an important text to a person — it holds a request, an agreement, a date, or a document goes with it. An analysis or document gets the same kind of reader in the one review it already has (no extra review).
- **No:** short thanks and confirmations (including a short "I'll let you know" or confirming a date the other person gave; a new request or new commitment does get one), live answers during a call, or a "do not send" notice to the user.

## Before asking a person for a file, information, or access

- Check, for each item separately, that we do not have it and cannot get it ourselves (search the repo and links in the thread).
- Exempt: questions about the addressee's own decision, opinion, or plan. (A fact or file that may already be written down somewhere is not exempt.)
- What only the user can check (systems agents cannot enter) goes to the user as one short question before the text is written. An item we have drops out of the request; nothing left means no text.

## What the reviewer gets and does not get

| Gets | Does not get |
|---|---|
| The finished text, pasted in full | Author's notes or fact list for the text |
| The thread, up to its last message | Earlier drafts |
| The source records behind the facts (or cited passages) | Topic state summaries, git history |
| Attachments that go with the text | Author's reasoning or conclusions |
| Question to the user about systems only they can check, and answer, verbatim | |

## Prompt template for the new Claude subagent

```text
Check a message that <user> is about to send to <role of the addressee>, channel: <chat / mail / comment>.
Text: <pasted in full>
Thread: <path or pasted messages with time and author / none, the user starts it>. Attachments: <paths / none>.
Sources: <paths or pasted passages>.
Question to the user about systems only they can check, and the answer: <verbatim, day and time / not applicable>.
Do not open, and exclude from search: <author's notes, drafts, topic summaries, result files>. Do not read git history.
Answer every question with evidence (path and quote):
1. Is this request needed? What happens if we do not send it?
2. Do we have it ourselves? Search the repo (content and file names) and public links in the thread.
   Do not open one-time links, links to keys, <systems that are off limits> or any mailbox.
   A request for a decision, an opinion, a plan or an OK: "not applicable".
3. Does the addressee already know this, or have they already answered it?
4. Does every fact, number, name and date match the source, and is none stated more strongly than the source?
5. Does the text promise anything (a date, work, a decision) that is not in the sources?
6. Does the text answer what the addressee asks in the last message? No thread: "not applicable".
Do not edit the text, do not write a new one, no remarks on style. At most about 30 tool calls.
Return a list of remarks (sentence -> what -> evidence) or "0 remarks".
```

For an analysis or document, ask instead: do the conclusions follow from the sources, do the facts match them, what is missing, does it promise anything, are its questions to people needed, and do we have the answers ourselves.

## Who judges the remarks

- A remark is a hypothesis: check each one at the source (`confirmed` / `not confirmed` / `cannot be settled`). Unconfirmed remarks are not applied.
- The boss decides. Only what cannot be settled goes to the user as a short question before the text.
- The reviewer never edits; fixes go through the normal way of writing the text.
- A second pass runs only if the request itself changed (at most 2 passes, then report to the boss).
