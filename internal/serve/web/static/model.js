'use strict';
// The board's model, pure: the cards, where each sits, its marks, the filters and the tally. Columns and assignees
// come from the Mac (todo.Owner.place): the page reads them, it never works them out.

// sidebar.Columns, in board order
const COLUMNS = [
  { key: 'todo', title: 'To do' },
  { key: 'progress', title: 'In progress' },
  { key: 'waiting', title: 'Waiting' },
  { key: 'review', title: 'Review' },
  { key: 'done', title: 'Done' },
];
const ME = ':me'; // the user, as an assignee filter's key: no session name holds a colon
const WORKER_WORDS = ['working', 'idle', 'waiting'];
// How the boards say a status (sidebar.StatusWord): asks as "asks its boss", the others as they are
const wordOf = s => s === 'asks' ? 'asks its boss' : s;
// workingLabel is a resting boss's working status with its working workers (sidebar.WorkingLabel): "working · 2 workers".
const workingLabel = n => 'working · ' + n + (n === 1 ? ' worker' : ' workers');
const itemStatusWord = it => it.status === 'working' && it.workers_working > 0 ? workingLabel(it.workers_working) : wordOf(it.status || 'no status');

// The project is the boss's name without boss-: the board has no project of its own.
const project = l => l.boss.startsWith('local_') ? 'desktop' : l.boss.replace(/^boss-/, '');
// groupOf is list l's project's group (projects.toml's group, sidebar.ProjectGroups) on board, '' for none.
const groupOf = (board, l) => Object.hasOwn(board?.project_groups || {}, project(l)) ? board.project_groups[project(l)] : '';
// groupKey is a group's Project filter: no project ends in ':', since no tmux session name holds one.
const groupKey = g => g + ':';
// subLabel is project p as its group g shows it (sidebar.SubLabel): less "<g>-", else whole.
const subLabel = (p, g) => g && p.startsWith(g + '-') && p.length > g.length + 1 ? p.slice(g.length + 1) : p;
// inProject is whether card x is in the Project filter's p: all, its project, or its project's group.
const inProject = (x, p) => !p || project(x.list) === p || !!x.group && groupKey(x.group) === p;

// projectsOf are the Project filter's choices for xs, each {key, label, project (one whose colour it shows), group (its
// group, for a group's own choice too)}: sorted by project, a group's projects sorted as one under its name, after its
// own choice and a project of that name.
function projectsOf(xs) {
  const out = new Map();
  for (const x of xs) {
    const p = project(x.list), g = x.group;
    if (g && !out.has(groupKey(g))) out.set(groupKey(g), { key: groupKey(g), label: g, project: p, group: g });
    if (!out.has(p)) out.set(p, { key: p, label: subLabel(p, g), project: p, group: g });
  }
  const top = c => c.group || c.key, own = c => c.key === groupKey(c.group);
  for (const c of out.values()) if (own(c) && out.has(c.group)) c.label = 'All of ' + c.group;
  return [...out.values()].sort((a, b) => top(a) < top(b) ? -1 : top(a) > top(b) ? 1
    : !!a.group - !!b.group || own(b) - own(a) || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
}

// age mirrors sidebar.AgeSpan: whole minutes under two days ("18h 19m"), whole days from there.
function age(unix, now = Date.now()) {
  const m = Math.floor(Math.max(0, now / 1000 - unix) / 60);
  if (m >= 2880) return Math.floor(m / 1440) + 'd';
  if (m < 60) return m + 'm';
  return Math.floor(m / 60) + 'h' + (m % 60 ? ' ' + (m % 60) + 'm' : '');
}

// cards are the board's open items and its finished ones (ticked: still in a list's items, or kept in its finished),
// each {list, it, done, group: its project's group, '' for none}. A finished card's id may be an open one's again: ids
// restart.
function cards(board) {
  const out = [];
  for (const l of board?.lists || []) {
    const group = groupOf(board, l);
    for (const it of l.items || []) out.push({ list: l, it, done: !!it.done, group });
    for (const it of l.finished || []) out.push({ list: l, it, done: true, group });
  }
  return out;
}

// columnOf is the card's column; one the Mac didn't name is In progress, as an unknown status is on the boards.
function columnOf(x) {
  if (x.done) return 'done';
  return COLUMNS.some(c => c.key === x.it.column) ? x.it.column : 'progress';
}

// whoOf is the card's assignee: ME, or a session's name.
function whoOf(x) {
  const a = x.it.assignee;
  if (!a) return x.it.on || ME;
  return a.kind === 'you' ? ME : a.name || 'boss';
}

const needsYou = x => !x.done && !!x.it.needs_you;
// waitsOnYou is what the waiting panel lists too (it.waiting) or the board marks red: first in a lane, in the shared order.
const waitsOnYou = x => needsYou(x) || (!x.done && !!x.it.waiting);

// ASKING is the line of an ask whose question the manager has up now (dev todo asking).
const ASKING = 'asked in manager now';

// marks are what a card shows beside its text: band [text, tone] across its top, word (its worker's state),
// chips [text, tone], line (what is done on it now), red (it needs the user) and parked (the boss's own, no one on it).
function marks(x, now = Date.now()) {
  const { list, it } = x, m = { band: null, word: '', chips: [], line: '', red: needsYou(x), parked: false };
  if (x.done) return m;
  if (it.start_late) m.band = ['start not picked up', 'red'];
  else if (it.started) m.band = ['starting · ' + it.started.to, 'blue'];
  else if (it.status === 'blocked') m.band = ['blocked · needs you', 'red'];
  else if (it.status === 'gone') m.band = ['worker ' + (it.session?.name || it.on) + ' gone', 'soft-red'];
  else m.band = checkBand(it, now);
  if (!it.status) m.word = '?'; // its boss's workers unread
  else if (it.assignee?.kind === 'worker' && WORKER_WORDS.includes(it.status)) m.word = itemStatusWord(it);
  if (it.status === 'decide') m.chips.push(['decide', 'red']);
  else if (it.status === 'asks') m.chips.push([wordOf(it.status), 'amber']);
  else if (m.red && !m.band?.[0].includes('needs you') && !it.start_late) m.chips.push(['needs you', 'red']);
  if (it.waiting_for) m.chips.push(['waiting for ' + it.waiting_for + (list.closed ? ' · no one follows up' : ''), 'amber']);
  if (list.closed) m.chips.push(['boss closed', '']);
  if (it.unchecked_by_manager) m.chips.push(['niesprawdzony przez managera', 'amber']);
  if (it.part_of) m.chips.push(['⇄ with #' + it.part_of, 'blue']);
  // The manager's question about it is up: the user answers there or here
  m.line = it.asking ? ASKING : it.doing?.text || it.now || '';
  m.parked = !!it.parked;
  return m;
}

// checkBand is a PR's or a stale item's band; unchanged is a check item's reason only: elsewhere the age says it.
function checkBand(it, now) {
  const c = it.check;
  if (!c || c.kind === 'boss closed' || (c.kind === 'unchanged' && it.status !== 'check')) return null;
  const text = (c.pr ? 'PR #' + c.pr + ' ' : '') + c.kind + (c.since ? ' ' + age(c.since, now) : '');
  if (['merged', 'approved', 'checks green'].includes(c.kind)) return [text, 'green'];
  return [text, c.kind === 'unchanged' ? 'amber' : 'soft-red'];
}

// originOf is who made item it, as its badge says it (todo.Origin.Badge): "bot · Planista"; '' for the usual.
const originOf = it => it.origin?.name ? (it.origin.kind || 'bot') + ' · ' + it.origin.name : '';

// closedByOf is the bot that ticked item it (dev bot todo done), as its badge says it: "bot · Czyściciel"; '' for none.
const closedByOf = it => originOf({ origin: it.closed_by });

// originsOf are the Origin filter's choices for xs: each origin a card has, sorted.
const originsOf = xs => [...new Set(xs.map(x => originOf(x.it)).filter(Boolean))].sort();

// isFutureStart reports an open item whose start_at is still in the future at now.
const isFutureStart = (it, now = Date.now()) => !it.done && !!it.start_at && it.start_at > now / 1000;
// deadlineOf is the item's earliest deadline between due and until (0 for none).
const deadlineOf = it => (it.due && it.until) ? Math.min(it.due, it.until) : (it.due || it.until || 0);
// isOverdue reports an open, non-future item that is overdue (from the Mac, or past its due deadline).
const isOverdue = (it, now = Date.now()) => !it.done && !isFutureStart(it, now) && (!!it.overdue || (!!it.due && it.due <= now / 1000));
// priorityOf normalizes item priority to 'high', 'normal', or 'low'.
const priorityOf = it => it.priority === 'high' || it.priority === 'low' ? it.priority : 'normal';

// matches is whether x passes filter f: {project, who: assignee keys (none: anyone), needs: only what needs the user, as
// the tally counts it, origin: only what that origin made ('' or none: anyone), priority: ''|'all'|'overdue'|'high'|'normal'|'low'}.
function matches(x, f, now = Date.now()) {
  if (!inProject(x, f.project)) return false;
  if (f.who.length && !f.who.includes(whoOf(x))) return false;
  if (f.needs && !(needsYou(x) && !x.it.quiet)) return false;
  if (f.origin && originOf(x.it) !== f.origin) return false;
  const p = f.priority || '';
  if (p === 'overdue') return !x.done && !x.it.quiet && isOverdue(x.it, now);
  if (p === 'high' || p === 'normal' || p === 'low') return !x.done && priorityOf(x.it) === p;
  return true;
}

// tally counts the open cards, test items left out: what needs the user, the user's, all, overdue, and scheduled.
function tally(xs, now = Date.now()) {
  const open = xs.filter(x => !x.done && !x.it.quiet);
  const scheduled = open.filter(x => isFutureStart(x.it, now)).length;
  const overdue = open.filter(x => isOverdue(x.it, now)).length;
  return { need: open.filter(needsYou).length, mine: open.filter(x => whoOf(x) === ME).length, open: open.length, overdue, scheduled };
}

// whos are the assignees with their open cards, as the tally counts them (done and test items left out) inside project
// (none: all): ME first, then by count, then by name. An assignee with only other cards stays, at 0.
function whos(xs, proj = '') {
  const n = new Map([[ME, 0]]);
  for (const x of xs) {
    const w = whoOf(x);
    n.set(w, (n.get(w) || 0) + (!x.done && !x.it.quiet && inProject(x, proj) ? 1 : 0));
  }
  return [...n].sort((a, b) => (b[0] === ME) - (a[0] === ME) || b[1] - a[1] || a[0].localeCompare(b[0]));
}

// lanes are xs by column, each in its order: Done newest first; the others what needs the user first, then (To do)
// future --start at the bottom, then urgency (decision -> overdue -> due today -> the rest, nearest deadline first), then (To do) the user's, then oldest.
function lanes(xs, now = Date.now()) {
  return COLUMNS.map(c => {
    const got = xs.filter(x => columnOf(x) === c.key);
    got.sort(c.key === 'done' ? (a, b) => doneAt(b) - doneAt(a)
      : (a, b) => {
          const ny = waitsOnYou(b) - waitsOnYou(a);
          if (ny) return ny;
          if (c.key === 'todo') {
            const fa = isFutureStart(a.it, now), fb = isFutureStart(b.it, now);
            if (fa !== fb) return fa - fb;
            if (fa && fb && a.it.start_at !== b.it.start_at) return a.it.start_at - b.it.start_at;
          }
          const u = urgency(a.it, b.it, now);
          if (u) return u;
          if (c.key === 'todo') {
            const m = (whoOf(b) === ME) - (whoOf(a) === ME);
            if (m) return m;
          }
          return (a.it.added || 0) - (b.it.added || 0);
        });
    return { ...c, xs: got };
  });
}

// doneAt is when a card was ticked; one still in its list's items (ticked under 5 s ago) has none yet: the newest.
const doneAt = x => x.it.done_at || Infinity;

// waitGroup ranks an item for the user: 0 a decision (an ask with options, or a hand-on), 1 overdue, 2 due today, 3 the rest.
function waitGroup(it, now = Date.now()) {
  if (it.options?.length || it.hand_on) return 0;
  if (isOverdue(it, now)) return 1;
  const dl = deadlineOf(it), end = new Date(now).setHours(24, 0, 0, 0) / 1000;
  return dl && dl <= end ? 2 : 3;
}

// urgency is the one order of what waits on the user, the board's lanes and the panel's list alike: group (waitGroup),
// then the nearest deadline first (undated after dated), then 0 (callers tie-break by oldest added).
function urgency(a, b, now = Date.now()) {
  const g = waitGroup(a, now) - waitGroup(b, now);
  if (g) return g;
  const da = deadlineOf(a), db = deadlineOf(b);
  if (!!da !== !!db) return !!db - !!da;
  return da - db;
}

// waitOrder is urgency, then the oldest added.
const waitOrder = (a, b, now = Date.now()) => urgency(a, b, now) || (a.added || 0) - (b.added || 0);

const TICKABLE = ['yours', 'starting', 'check', 'boss closed'];
// A desktop app boss's list is read here, never answered, ticked or started: the Mac refuses it.
const desktop = l => l.boss.startsWith('local_');
// own is whether the item is the user's, as todo.Own has it.
const own = (l, it) => !it.on || (!it.session && it.on.toLowerCase() === l.boss.toLowerCase());
const isHandOn = it => !!(it.hand_on || it.requires_manager);
const answerable = (l, it) => !desktop(l) && !isHandOn(it) && it.status === 'decide' && !!it.options?.length;
// startable is what todo.Start takes: a late start, else a To do card, no ask; on the manager's own list only the user's
// (dev todo start); a closed boss's only while the manager runs, as on the tmux boards.
const startable = (l, it, managerRuns) => !desktop(l) && (l.boss !== 'manager' || own(l, it)) && !it.options?.length && (!l.closed || !!managerRuns)
  && (!!it.start_late || it.column === 'todo');
const tickable = (l, it) => !desktop(l) && !it.on && TICKABLE.includes(it.status);
// The user marks their own item (the Mac's assignee: you), no ask, in progress (todo.SetDoing); the page offers it on To do
// cards only, not a desktop list's, nor one being started.
const doable = (l, it) => !desktop(l) && it.assignee?.kind === 'you' && !it.options?.length && it.column === 'todo' && !it.doing && !it.started;
const receiver = l => l.closed ? 'the manager' : l.boss;

// verdict is what dropping card x from column from on column to does: null for nothing (the same column), {act, hint}
// for the call to make (doing, start, tick: the sheet's buttons'; stop, reopen: a drop's only), or {why} when it is
// refused. Waiting and Review are set by a session or a PR, Done reopens the user's own card, or one a bot closed under
// a day ago, to To do; managerRuns: a closed boss's card starts only through the manager.
function verdict(x, from, to, managerRuns) {
  if (from === to) return null;
  const { list: l, it } = x, ask = !!it.options?.length, mine = whoOf(x) === ME;
  const no = why => ({ why });
  if (from === 'done') {
    // A bot's close the user undoes whoever's it was, a desktop list's too, while the server says so (todo.Reopenable)
    // and its day is not up since the page last read the board
    if (closedByOf(it)) {
      if (!it.reopenable || it.done_at && Date.now() / 1000 - it.done_at >= 86400) return no("a bot's close reopens within a day of it");
      return to === 'todo' ? { act: 'reopen', hint: 'back to To do: undoes ' + closedByOf(it) + "'s close" } : no('reopen it to To do');
    }
    if (desktop(l)) return no("a desktop app boss's card: change it in its chat");
    if (!mine) return no('only your own card reopens');
    if (to !== 'todo') return no('reopen it to To do');
    return { act: 'reopen', hint: 'back to To do' };
  }
  if (to === 'waiting') return no('set by the session');
  if (to === 'review') return no('set by the PR');
  if (desktop(l)) return no("a desktop app boss's card: change it in its chat");
  if (to === 'done') {
    if (ask) return no('answer it instead');
    if (tickable(l, it)) return { act: 'tick', hint: 'tick it as done' };
    return no(mine ? 'not tickable from the page' : l.boss + ' ticks it');
  }
  if (from === 'waiting') return no('the session moves it out of Waiting');
  if (from === 'review') return no('the PR moves it out of Review');
  if (to === 'progress') {
    if (ask) return no('answer it: open the card');
    if (doable(l, it)) return { act: 'doing', hint: "you're on it: no session starts" };
    if (l.boss === 'manager' && !own(l, it)) return no("the manager's own card: ask the manager in its session");
    if (l.closed && !managerRuns) return no(l.boss + ' is closed and no manager runs to start it');
    if (startable(l, it, managerRuns)) return { act: 'start', hint: receiver(l) + ' starts a worker on it' };
    return no('not startable from the page');
  }
  // In progress → To do
  if (mine && it.doing) return { act: 'stop', hint: "you're off it: To do, or Review if its PR moved" };
  if (it.started) return no(it.started.to + ' was asked to start it');
  return no((mine ? 'you are' : whoOf(x) + ' is') + ' working on it');
}

// todo.SectionLabels: a details paragraph starting "<Label>:" then a space or line end, with text after it, is a section
const SECTION_LABELS = ['Stan', 'Po co', 'Gotowe, gdy', 'Termin', 'Rekord', 'Status', 'Why', 'Done when', 'Due', 'Record'];

// sections mirrors todo.Sections: an unlabelled paragraph after a section ends the sections, an empty label stays plain.
// Stan (Status) comes first and adjacent plain paragraphs are joined.
function sections(details) {
  const stan = [], rest = [];
  let seen = false, plain = false, prevPlain = false;
  for (const p of paragraphs(details)) {
    let [label, text] = plain ? ['', p] : sectionLabel(p);
    plain = plain || seen && !label;
    if (!text) [label, text] = ['', p];
    seen = seen || !!label;
    if (label === 'Stan' || label === 'Status') stan.push({ label, text });
    else if (!label && prevPlain) rest.at(-1).text += '\n\n' + text;
    else rest.push({ label, text });
    prevPlain = !label;
  }
  return [...stan, ...rest];
}

// paragraphs are text's blank-line separated paragraphs, their line ends trimmed.
function paragraphs(text) {
  const trimmed = text.split('\n').map(l => l.replace(/[ \t\r]+$/, '')).join('\n');
  return trimmed.split(/\n{2,}/).map(p => p.replace(/^\n+|\n+$/g, '')).filter(Boolean);
}

// sectionLabel is paragraph p's label and the text after it; '' and p for one with none.
function sectionLabel(p) {
  for (const l of SECTION_LABELS) {
    if (!p.startsWith(l + ':')) continue;
    const rest = p.slice(l.length + 1);
    if (rest && !/^[ \n]/.test(rest)) continue;
    return [l, rest.replace(/^ */, '').replace(/^\n/, '')];
  }
  return ['', p];
}

// PROGRESS_STALE mirrors progress.StaleAfter (10 min): after that, now falls back to the worker's last tool call.
const PROGRESS_STALE = 600;

// progressOf returns structured progress for card/sheet rendering, or null when none.
function progressOf(it, now = Date.now()) {
  const p = it.progress;
  if (!p) return null;
  const stale = !!p.at && (now / 1000 - p.at) >= PROGRESS_STALE;
  const of = p.of && p.of.length === 2 && p.of[1] > 0 ? p.of : null;
  const pct = of ? Math.round(100 * Math.min(of[0], of[1]) / of[1]) : null;
  const nowText = (stale && it.now) ? it.now : (p.now || it.now || '');
  return {
    done: p.done || [],
    now: nowText,
    next: p.next || [],
    count: p.count || '',
    of,
    pct,
    at: p.at || 0,
    stale,
  };
}

// resolveBatch resolves a topic's batch reference (refId, refKey) on list to {it, done} or null.
// Keyed references match strictly by key. Legacy number-only references never bind to a keyed batch
// or to a newer open batch whose number was reused after the referenced batch finished.
function resolveBatch(list, refId, refKey, child = null, childDone = false, isUpdate = false) {
  if (!refId && !refKey) return null;
  const openItems = (list?.items || []).filter(t => !t.done);
  const doneItems = [...(list?.items || []).filter(t => t.done), ...(list?.finished || [])];
  if (refKey) {
    const open = openItems.find(t => t !== child && t.key === refKey);
    if (open) return { it: open, done: false };
    const fin = doneItems.find(t => t !== child && t.key === refKey);
    return fin ? { it: fin, done: true } : null;
  }
  const open = openItems.find(t => t !== child && t.id === refId && !t.key);
  const fins = doneItems.filter(t => t !== child && t.id === refId && !t.key);
  // For From: created (or added on an unedited legacy item) is the exact link time.
  // For UpdatedFrom: only updated_at is an exact link time; mutable added (e.g. after reopen or edit) is ignored.
  const exactLinkTime = child ? (isUpdate ? (child.updated_at || 0) : (child.created || child.added || 0)) : 0;
  const minTime = isUpdate ? (child?.created || 0) : 0;
  const childEnd = child?.done_at || 0;
  const openBirth = open ? (open.created || open.added || 0) : 0;
  const openValid = !!open &&
    !(openBirth > 0 && exactLinkTime > 0 && openBirth > exactLinkTime) &&
    !(openBirth > 0 && childEnd > 0 && openBirth > childEnd) &&
    !((childDone || (isUpdate && !exactLinkTime)) && fins.length > 0 && openBirth === 0);
  const fin = pickFinished(fins, exactLinkTime, minTime, childEnd);
  if (childDone || (isUpdate && !exactLinkTime)) {
    if (openValid && (!fin || (!isUpdate && openBirth > 0 && (exactLinkTime || childEnd) >= openBirth))) return { it: open, done: false };
    if (fin) return { it: fin, done: true };
    if (openValid) return { it: open, done: false };
    return null;
  }
  if (openValid) return { it: open, done: false };
  if (fin) return { it: fin, done: true };
  return null;
}

// pickFinished selects the matching legacy finished batch among fins (which may contain an older batch and a
// newer batch that reused the same ID and was later ticked). When exactLinkTime (From's created/added or
// UpdatedFrom's updated_at) is known, the parent batch had to be open then (birth <= exactLinkTime <= done_at);
// otherwise (archived finished topic or reopened legacy UpdatedFrom without updated_at), filters out batches
// closed before minTime or born after childEnd, preferring the latest valid batch closed by childEnd (or earliest if open).
function pickFinished(fins, exactLinkTime, minTime, childEnd) {
  if (!fins.length) return null;
  const chron = [...fins].sort((a, b) => (a.done_at || Infinity) - (b.done_at || Infinity));
  const valid = chron.filter(b => {
    const birth = b.created || b.added || 0;
    const end = b.done_at || Infinity;
    if (minTime > 0 && end < minTime) return false;
    return !(birth > 0 && ((exactLinkTime > 0 && birth > exactLinkTime) || (childEnd > 0 && birth > childEnd)));
  });
  if (!valid.length) return null;
  if (exactLinkTime > 0) {
    const live = valid.find(b => (b.done_at || Infinity) >= exactLinkTime);
    return live || valid[valid.length - 1];
  }
  if (!childEnd) return valid[0];
  let best = null;
  for (const b of valid) {
    if ((b.done_at || Infinity) <= childEnd) best = b;
    else if (!best) best = b;
  }
  return best;
}

// topicsOf returns open and finished items on list linked to batch item via from/updated_from.
function topicsOf(list, batch) {
  const target = typeof batch === 'object' && batch !== null
    ? batch
    : (list?.items || []).find(t => !t.done && t.id === batch) || (list?.finished || []).find(t => t.id === batch);
  if (!target) return [];
  const out = [];
  for (const it of list?.items || []) {
    if (it === target || it.done) continue;
    const f = !!it.from && resolveBatch(list, it.from, it.from_key || '', it, false, false)?.it === target;
    const u = !!it.updated_from && resolveBatch(list, it.updated_from, it.updated_from_key || '', it, false, true)?.it === target;
    if (f || u) out.push({ it, done: false, updated: u });
  }
  for (const it of list?.finished || []) {
    if (it === target) continue;
    const f = !!it.from && resolveBatch(list, it.from, it.from_key || '', it, true, false)?.it === target;
    const u = !!it.updated_from && resolveBatch(list, it.updated_from, it.updated_from_key || '', it, true, true)?.it === target;
    if (f || u) out.push({ it, done: true, updated: u });
  }
  return out;
}
