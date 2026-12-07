'use strict';
// node manager.js <static dir> <page's host>: runs manager.js on a stub DOM, fetch and EventSource; prints one line per failed check.
const fs = require('node:fs'), path = require('node:path'), vm = require('node:vm');

function node() {
  const n = {
    children: [], dataset: {}, hidden: false, disabled: false, scrollTop: 0, scrollHeight: 0, clientHeight: 0,
    className: '', textContent: '', value: '', attrs: {}, on: {},
    classList: { set: new Set(), toggle(c, on) { on ? this.set.add(c) : this.set.delete(c); }, remove(c) { this.set.delete(c); } },
    setAttribute(k, v) { n.attrs[k] = v; },
    addEventListener(k, f) { n.on[k] = f; },
    append(...k) { for (const c of k) n.children.push(c); },
    replaceChildren(...k) { n.children = k; },
    focus() {}, scrollIntoView() {},
  };
  return n;
}

function textOf(n) {
  if (typeof n === 'string') return n;
  if (!n || typeof n !== 'object') return '';
  return (n.textContent || '') + (n.children || []).map(textOf).join('');
}

const els = {};
let code = 'wrong'; // what /v1/pair makes of it: 'wrong', 'down', 'default' or 'all' scopes
let dialogsStatus = 403, dialogsBody = { error: 'session lacks "dialogs" scope: re-pair with dev serve pair --scope all' };
const ctx = {
  console, Date, JSON, Math, Number, String, Object, Array, Set, Map, Promise, RegExp, Error, URL, AbortController,
  encodeURIComponent, setTimeout, clearTimeout, setInterval: () => 0,
  document: {
    visibilityState: 'visible', activeElement: null,
    getElementById: id => els[id] ||= node(),
    createElement: tag => Object.assign(node(), { tag }),
    addEventListener() {},
  },
  navigator: { userAgent: 'Macintosh Chrome/1 Safari/1', maxTouchPoints: 0, clipboard: { copied: '', async writeText(s) { this.copied = s; } } },
  location: { host: process.argv[3] },
  matchMedia: () => ({ matches: false }),
  clear: undefined, reasons: [], posts: 0, lists: [],
  onStart: () => { ctx.clear = { state: 'running', step: 'save', started: 100, step_at: 100 }; return [200, { ok: true }]; },
  fetch: async (p, opts) => {
    if (p === '/v1/manager/state') return res(200, { running: !ctx.offline, state: 'idle', active_bosses: 0, context: 46, clear: ctx.clear, clear_error: ctx.clearError });
    if (p === '/v1/manager/clear' && opts.method === 'POST') { ctx.posts++; return res(...ctx.onStart()); }
    if (p === '/v1/manager/clear') return res(200, { reasons: ctx.reasons, context: 46 });
    if (p === '/v1/pair') {
      if (code === 'down') throw new TypeError('Failed to fetch');
      if (code === 'wrong') return res(401, { error: 'wrong code' });
      if (code === 'all') [dialogsStatus, dialogsBody] = [200, []];
      return res(200, { device: 'x' });
    }
    if (p === '/v1/board') return ctx.boardDenied ? res(403, { error: 'lacks board' }) : res(200, { lists: ctx.lists });
    if (p === '/v1/manager/dialogs') return res(dialogsStatus, dialogsBody);
    if (p.startsWith('/v1/manager/messages')) return res(200, { messages: [], has_more: false, next_cursor: 'c1', session_id: 's1' });
    return res(404, { error: 'not found' });
  },
  EventSource: class {
    constructor(url) { this.url = url; this.on = {}; this.closed = false; ctx.streams.push(this); }
    addEventListener(k, f) { this.on[k] = f; }
    close() { this.closed = true; }
  },
  streams: [],
};
const res = (code, data) => ({ status: code, ok: code >= 200 && code < 300, text: async () => JSON.stringify(data) });
ctx.globalThis = ctx;
vm.createContext(ctx);
for (const [, f] of fs.readFileSync(path.join(process.argv[2], 'manager.html'), 'utf8').matchAll(/<script src="([^"]+)"/g)) vm.runInContext(fs.readFileSync(path.join(process.argv[2], f), 'utf8'), ctx, { filename: f });
const run = code => vm.runInContext(code, ctx);
const settle = () => new Promise(r => setTimeout(r, 20));
const check = (name, ok) => { if (!ok) console.log(name); };

(async () => {
  await settle();
  check('the pair card suggests a name of this browser and address', els['pair-device'].value === 'Chrome on Mac (' + process.argv[3] + ')');
  const dlgText = textOf(els['dialogs-list']);
  check('403 dialogs shows permission prompts notice', /permission prompts/i.test(dlgText));
  check('403 dialogs names pairing command', dlgText.includes('again with ' + 'dev serve pair --scope all' + ' Enter code'));
  check('403 dialogs uses existing hint class', els['dialogs-list'].children.length === 1 && els['dialogs-list'].children[0].className === 'hint');
  check('403 dialogs hides contradictory inbox-empty', els['inbox-empty'].hidden === true);
  check('403 dialogs: sidebar not all clear', els['nav-empty'].hidden === true);
  check('one stream, with the manager events', ctx.streams.length === 1 && ctx.streams[0].url === '/v1/events');

  // Pairing the paired device again: a wrong code's error stays over a refresh
  check('pair card closed at first', els['pair-card'].hidden === true);
  const enterCode = () => els['dialogs-list'].children[0].children.find(c => c.tag === 'button').on.click();
  const submit = async c => {
    code = c;
    els['pair-code'].value = '1';
    await run('submitPair({ preventDefault() {} })');
    await settle();
  };
  enterCode();
  enterCode();
  check('a second click closes the pair card', els['pair-card'].hidden === true);
  enterCode();
  await submit('down');
  check('no reply is said', els['pair-err'].hidden === false && els['pair-err'].textContent.includes('run ' + 'dev serve pair --scope all' + ' again'));
  await submit('wrong');
  await run('refreshAll(false)');
  check('pair card stays open with its error', els['pair-card'].hidden === false && els['pair-err'].hidden === false);
  check('the button closes the open card', textOf(els['dialogs-list']).endsWith('Close'));
  enterCode();
  enterCode();
  check('reopened without the old error', els['pair-card'].hidden === false && els['pair-err'].hidden === true);
  await submit('default');
  check('paired without dialogs again: card closed, notice kept', els['pair-card'].hidden === true && els['dialogs-list'].children.length === 1);
  enterCode();
  await submit('all');
  check('paired with dialogs: card closed', els['pair-card'].hidden === true);

  check('200 empty dialogs shows no notice', els['dialogs-list'].children.length === 0);
  check('200 empty dialogs restores inbox-empty when no messages', els['inbox-empty'].hidden === false);

  // Manager messages render formatted markdown, Copy keeps raw text, user and inbox_pill stay plain text
  const rawMgr = 'See **bold** and [docs](https://example.com/a)\n\n| A | B |\n| --- | --- |\n| 1 | 2 |';
  const rawUser = '**not bold** from user';
  const rawInbox = '**not bold** inbox note';
  run(`mergeFeedMessages(${JSON.stringify([
    { id: 'u1', role: 'user', text: rawUser, timestamp: 1700000000 },
    { id: 'i1', kind: 'inbox_pill', text: rawInbox, timestamp: 1700000001 },
    { id: 'm1', role: 'assistant', text: rawMgr, timestamp: 1700000002 },
  ])}, true); renderFeed(false);`);
  const feedKids = els['feed'].children;
  const hasTag = (n, tag) => !!n && typeof n === 'object' && (n.tag === tag || (n.children || []).some(c => hasTag(c, tag)));
  check('user message stays plain text', !hasTag(feedKids[0], 'strong') && textOf(feedKids[0]).includes(rawUser));
  check('inbox_pill stays plain text', !hasTag(feedKids[1], 'strong') && textOf(feedKids[1]).includes(rawInbox));
  check('manager message formats strong, link, table', hasTag(feedKids[2], 'strong') && hasTag(feedKids[2], 'a') && hasTag(feedKids[2], 'table'));
  const copyBtn = feedKids[2].children[1].children.find(c => c.tag === 'button');
  await copyBtn.on.click({ currentTarget: copyBtn });
  check('copy button copies original raw text', ctx.navigator.clipboard.copied === rawMgr);

  const shown = [...feedKids];
  const same = () => shown.every((n, i) => els['feed'].children[i] === n);
  run(`renderFeed(false);`);
  check('no news: the feed is not redrawn', els['feed'].children.length === 3 && same());
  run(`mergeFeedMessages([{ id: 'm2', role: 'assistant', text: 'next' }]); renderFeed(false);`);
  check('a new message is added, the others stay', els['feed'].children.length === 4 && same());
  run(`mergeFeedMessages([{ id: 'm3', role: 'assistant', text: 'fresh' }], true); renderFeed(false);`);
  check('a replaced feed is redrawn', els['feed'].children.length === 1 && textOf(els['feed'].children[0]).includes('fresh'));
  run(`mergeFeedMessages([], true); renderFeed(false); renderFeed(false);`);
  check('an emptied feed shows one quiet line', els['feed'].children.length === 1 && textOf(els['feed']).includes('No Manager transcript messages'));
  run(`ui.managerState.state = 'working'; renderFeed(false);`);
  check('no message yet: says that the manager works', els['feed'].children.length === 1 && textOf(els['feed']).includes('The Manager is working'));
  run(`mergeFeedMessages([{ id: 'm4', role: 'manager', text: 'first', tool_summary: '1 tool call' }]); renderFeed(false);`);
  check('the first message takes its place', els['feed'].children.length === 1 && /first.*1 tool call/.test(textOf(els['feed'])));

  // The clear: what is in its way, its steps, its end, and the box and cards off meanwhile
  const panel = els['clear-panel'], panelText = () => textOf(panel);
  const press = async text => {
    const find = n => n?.tag === 'button' && textOf(n) === text ? n : (n?.children || []).map(find).find(Boolean);
    const b = find(panel);
    check('the panel has ' + text, !!b && !b.attrs.disabled && b.attrs.disabled !== '');
    b?.on.click({ currentTarget: b });
    await settle();
  };
  const offer = { id: 7, text: 'Clear the manager?', options: ['Clear it', 'Not now'], clear_offer: true };
  ctx.lists = [{ boss: 'manager', items: [offer] }, { boss: 'boss-a', items: [{ id: 1, text: 'Merge?', options: ['Yes'] }] }];
  await run('refreshAll(false)');
  const card = i => els['questions-list'].children[i];
  const off = i => card(i).children.find(c => c.className === 'opt-list').children.every(b => 'disabled' in b.attrs);
  check('the button names the share', els['clear-btn'].hidden === false && els['clear-btn'].textContent === 'Clear context · 46%');
  check('nothing shows before a press', panel.hidden === true && !off(0));
  ctx.reasons = ['boss-atlas is working.', 'Notes wait in its inbox. It has to read them first.'];
  els['clear-btn'].on.click();
  check('a press checks first', panelText().includes('Checking if'));
  await settle();
  check('every reason shows', ctx.reasons.every(r => panelText().includes(r)) && panelText().includes('Can’t clear'));
  ctx.reasons = [];
  await run('checkClear()');
  check('it asks before it runs', panelText().includes('Its context is 46% full and nothing is in the way') && ctx.posts === 0);
  const started = ctx.onStart;
  ctx.onStart = () => [423, { error: 'Not cleared: boss-b is working.' }];
  await press('Clear it');
  await run('checkClear()');
  check('a refused start says why, over the next check too', panelText().includes('Not cleared: boss-b is working.'));
  ctx.onStart = started;
  await press('Clear it');
  check('running shows its steps', ctx.posts === 2 && panelText().includes('Save its list, notes and a handoff: for ') && panelText().includes('Start a new conversation: next'));
  check('no writing and no answers while it saves', els['msg-input'].disabled && els['send-btn'].disabled && els['clear-btn'].disabled && off(0) && off(1));
  ctx.clear = { ...ctx.clear, step: 'proof', offer: 7, miss: 'key fact 4 not restated' };
  await run('refreshAll(false)');
  check('after the /clear other asks are on, the picked one not', off(0) && !off(1) && textOf(card(0)).includes('You picked “Clear it”') && panelText().includes('key fact 4'));
  ctx.clear = { ...ctx.clear, offer: 0 };
  await run('refreshAll(false)');
  check('dev’s offer is off too when the button started it', off(0) && !off(1));
  ctx.clear = { state: 'passed', step: 'proof', started: 100, ended: 400, facts: 12, handoff: '~/h.md', proof: '~/p.md' };
  await run('refreshAll(false)');
  check('its end shows with the paths', panelText().includes('It restated all 12 key facts') && panelText().includes('Proof: ~/p.md') && !els['msg-input'].disabled);
  await press('Close');
  await run('refreshAll(false)');
  check('closed, it stays closed', panel.hidden === true);
  ctx.clear = { state: 'failed', step: 'save', started: 500, ended: 600, reason: 'handoff still misses open item 28' };
  await run('refreshAll(false)');
  check('failed before the /clear', panelText().includes('Not cleared, the manager keeps its context') && panelText().includes('open item 28'));
  await press('Try again');
  check('try again checks again', panelText().includes('Clear the manager’s context?') && ctx.posts === 2);
  await press('Not now');
  check('not now keeps the last end', panelText().includes('open item 28'));
  for (const [step, title] of [['clear', 'Not sure if the manager was cleared'], ['proof', 'Cleared, but its proof failed']]) {
    ctx.clear = { state: 'failed', step, started: ctx.clear.started + 1, ended: 600, reason: 'x', prompt: 'PROVE ' + step };
    await run('refreshAll(false)');
    check('failed at ' + step, panelText().includes(title));
    els['msg-input'].value = 'my draft';
    await press('Put the proof prompt in the box');
    check('the prompt goes after the draft', els['msg-input'].value === 'my draft\n\nPROVE ' + step);
  }
  ctx.offline = true;
  await run('refreshAll(false)');
  check('its end shows with the manager gone', panel.hidden === false && panelText().includes('Cleared, but its proof failed') && panelText().includes('isn’t running any more') && els['clear-btn'].hidden === true);
  ctx.clear = { ...ctx.clear, step: 'save' };
  await run('refreshAll(false)');
  check('failed at the save with the manager gone', panelText().includes('Not cleared, and the manager isn’t running'));
  ctx.offline = false;
  ctx.clear = undefined;
  await run('refreshAll(false)');
  els['clear-btn'].on.click();
  await settle();
  check('a press opens the question', panelText().includes('nothing is in the way'));
  ctx.offline = true;
  await run('refreshAll(false)');
  check('an open question goes with the manager', panel.hidden === true);
  ctx.offline = false;
  ctx.clear = undefined;
  ctx.clearError = 'status.json: unexpected end';
  await run('refreshAll(false)');
  check('an unreadable status says so and leaves the button', panelText().includes('unexpected end') && els['clear-btn'].hidden === false && !els['clear-btn'].disabled);
  ctx.clearError = undefined;
  ctx.lists = [];

  ctx.boardDenied = true;
  await run('refreshAll(false)');
  check('a board refusal says why on the pair card', els['pair-card'].hidden === false && els['pair-err'].hidden === false && els['pair-err'].textContent === 'lacks board');
  check('a board refusal is on the line', els['line'].textContent === 'Pairing required');
  ctx.streams.at(-1).onerror();
  check('unpaired, a refused stream leaves the line', els['line'].textContent === 'Pairing required');
  ctx.boardDenied = false;
  await run('refreshAll(false)');
  run('connectSSE()');
  ctx.streams.at(-1).onerror();
  check('paired, a dropped stream says so', els['line'].textContent === 'Reconnecting…');
  process.exit(0);
})().catch(e => { console.log('threw: ' + e.stack); process.exit(0); });
