/** A pull request the app tracks for a worker. */
export type PR = { number: number; url: string; state: string }

/** A health note on a worker; `key` stays the same while its condition holds. */
export type Note = { key: string; kind: string; text: string }

/** A step of a worker's task list (its update_plan calls replayed). */
export type Step = { content: string; status: 'completed' | 'in_progress' | 'pending' }

/** A worker's status, finer than its state; the first that holds (`internal/desktop/status.go`). */
export type Status = 'needs you' | 'rate-limited' | 'stuck' | 'working' | 'waiting' | 'blocked' | 'review ready' | 'idle' | 'stopped'

/** One of an AskUserQuestion's questions; `description` may be empty. */
export type Question = { question: string; header: string; options: { label: string; description: string }[]; multiSelect: boolean }

/**
 * The question a busy worker waits on: from its mod's file (`answerable` from the board), else its transcript (its own dialog only);
 * or the wrap_up ask its last turn ended on (`reply`: answered by a message, its options the reply buttons; `listening` while the worker's mod takes the reply as its next prompt; both absent from a dev older than this mod).
 */
export type Ask = { toolUseId: string; questions: Question[]; askedAt: number; answerable: boolean; reply?: boolean; listening?: boolean }

/** The person's picks on a worker's question, by question text; `isSent` once `dev desktop answer` (for a reply, the worker's reply file or the boss) took them, `sentAt` (the clock's ms) when it went to the reply file. */
export type Picks = { toolUseId: string; picks: Record<string, string[]>; isSent: boolean; sentAt?: number }

/** One object of `dev desktop board --json`. */
export type Worker = {
  id: string
  name: string
  title: string
  branch: string
  worktree: string
  prs: PR[]
  state: 'busy' | 'blocked' | 'idle' | 'stopped'
  createdAt: number
  lastActivityAt: number
  verdict: string
  detail: string
  needsAction: string
  lastLines: string[]
  tool: string
  /** What the tool call says it does (its input's description); absent from a dev older than this mod. */
  toolDescription?: string
  context: number | null
  /** The model's family (opus, sonnet, haiku, fable) or else its id, and its effort level; "" when unknown, absent from a dev older than this mod. */
  model?: string
  effort?: string
  notes: Note[]
  status: Status
  statusText: string
  since: string
  plan: Step[]
  /** Absent from a dev older than this mod. */
  ask?: Ask | null
  /** Its last turn's newest wrap_up recap, "" for none; absent from a dev older than this mod. */
  recap?: string
  /** Its planned wait (dev agent wait-until): until when (RFC 3339) and why; absent for none or from a dev older than this mod. */
  wait?: { until: string; reason: string }
}

/** The last poll: its workers, or why it failed or did not run; warnings are its stderr. */
export type Board = { workers: Worker[]; error: string; warnings: string }

/** One CI check of a PR, as `gh pr checks --json name,bucket` has it. */
export type Check = { name: string; bucket: string }

/** A PR's checks as last read (`at`, the clock's ms), or why they could not be. */
export type Checks = { at: number; checks: Check[]; error: string }

/** A to do PR link's state as `gh pr view` last said (`at`, the clock's ms); '' when it could not be read. */
export type LinkState = { at: number; state: string }

/** Whether `dev delivered` last passed (`at`, the clock's ms) for a worker's worktree, else why not. */
export type Delivered = { at: number; isDelivered: boolean; why: string }

/** The pane's own state: the worker a message is being typed for, rows whose detail the person opened (true) or closed, the text of a message not sent by worker id (drawn back into its field), whether the idle line is open. */
export type View = { composing: string; details: Record<string, boolean>; unsent: Record<string, string>; idleOpen: boolean }

/** One item of `dev todo --json`: `on` who does it when not the person, `session` the worker `on` named when added (its `local_…` id or tmux session name, and name), `link` e.g. its PR; `done` true for a ticked item still listed. */
export type TodoItem = { id: number; text: string; on?: string; session?: { id: string; name: string }; link?: string; done: boolean; options?: string[]; context?: string[]; answer?: string; status?: string; status_on?: string; quiet?: boolean }

/** An item waiting on the person on a tmux boss's list (`dev todo --all --json`): `options` set for an ask ("label | detail"), `context` its lines under the question, `answer` once answered (`done`), `statusOn` whom a start went to, `startedAt` when (unix seconds), `startLate` once no one took it up (`start_late`). */
export type FleetItem = { boss: string; id: number; text: string; done: boolean; options: string[]; context: string[]; answer?: string; status?: string; statusOn?: string; startedAt?: number; startLate?: boolean }

/** A tmux boss (`isBoss`), or a worker waiting on a prompt, from `dev agent list --json`. */
export type FleetAgent = { session: string; project: string; isBoss: boolean; state: string; workersWorking: number; model: string; effort: string; cost?: number; closed?: number; costError?: string }

/** An open message thread between bosses (`dev agent messages --json`), oldest message first; `at` unix seconds. */
export type FleetThread = { id: string; messages: { id: string; from: string; to: string; text: string; at: number }[] }

/** The all-projects reads: what waits on the person, the bosses, the open threads. */
export type Fleet = { asks: FleetItem[]; agents: FleetAgent[]; threads: FleetThread[] }

/** The boss's to do list as last read: its items in dev's order (the person's first, then those on others), how long ago it changed (`12m`), whether it is stale (unchanged an hour). */
export type Todo = { items: TodoItem[]; age: string; stale: boolean }

/** The boss session's own line: its latest chapter title and its task list's current step, each '' for none. */
export type BossLine = { goal: string; step: string }

declare module 'claude-code' {
  interface PluginState {
    'dev-board': {
      board: Shaped<Board | null>
      sent: Shaped<string[]>
      checks: Shaped<Record<string, Checks>>
      delivered: Shaped<Record<string, Delivered>>
      view: Shaped<View>
      bossAsked: Shaped<boolean>
      picks: Shaped<Record<string, Picks>>
      replyTo: Shaped<string>
      todo: Shaped<Todo | null>
      linkStates: Shaped<Record<string, LinkState>>
      bossLine: Shaped<BossLine | null>
      fleet: Shaped<Fleet | null>
    }
  }
}
