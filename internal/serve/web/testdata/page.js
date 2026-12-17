'use strict';
// node page.js <static dir>: runs live.js and app.js on a stub DOM, fetch and EventSource; prints one line per failed check.
const fs = require('node:fs'), path = require('node:path'), vm = require('node:vm');

// The clock starts at noon: a time an hour back is today's at whatever hour the test runs, one a day back is not
const RealDate = Date, toNoon = new RealDate().setHours(12, 0, 0, 0) - RealDate.now();
globalThis.Date = class extends RealDate {
  constructor(...a) { super(...(a.length ? a : [RealDate.now() + toNoon])); }
  static now() { return RealDate.now() + toNoon; }
};

function node() {
  let className = '';
  const n = { children: [], dataset: {}, style: { setProperty(k, v) { this[k] = v; } }, hidden: false, inert: false, scrollTop: 0, textContent: '',
    get className() { return className; }, set className(v) { className = String(v); },
    classList: { set: new Set(), toggle(c, on) { on ? this.set.add(c) : this.set.delete(c); }, contains(c) { return this.set.has(c); } },
    attrs: {}, setAttribute(k, v) { n.attrs[k] = v; }, getAttribute() { return null; }, on: {}, addEventListener(k, f) { n.on[k] = f; }, focus() {},
    contains() { return false; }, append(...k) { for (const c of k) if (typeof c === 'object') c.parent = n; n.children.push(...k); },
    remove() { if (n.parent) n.parent.children = n.parent.children.filter(c => c !== n); }, replaceChildren(...k) { n.children = k; },
    querySelectorAll() { return []; }, querySelector() { return null; } };
  return n;
}
const els = {};
let version = 'v1', tag = 'A', status = 200, text = '', lists = null, postStatus = 200, held = null, postHeld = null, mayRate = false;
// The server's project colours (sidebar.ProjectColourOf) of the bosses here
const pc = { a: { light: '#4246c0', dark: '#9a9cf0' }, x: { light: '#086a85', dark: '#5cc8e0' } };
const board = () => {
  const ls = lists || [{ boss: 'boss-a', items: [{ id: 1, text: text || 'item ' + tag, done: false, status: 'yours' }] }];
  // Each list's project a colour, as the server gives one to every list
  const project_colours = { ...pc, ...Object.fromEntries(ls.map(l => l.boss.startsWith('local_') ? 'desktop' : l.boss.replace(/^boss-/, '')).map(p => [p, pc[p] ?? pc.a])) };
  return { version, ...(mayRate ? { may_rate: true } : {}), statuses: [], counts: { decide: 0, yours: 0 }, manager_runs: false, generated: 1, project_colours, lists: ls };
};
const calls = [], posts = [], media = { matches: false, addEventListener() {} };
const ctx = {
  pc, console, Date, JSON, Math, Number, String, Object, Array, Set, Map, Promise, RegExp, Error, AbortController,
  setTimeout, clearTimeout, setInterval: () => 0,
  document: { visibilityState: 'visible', activeElement: null, documentElement: node(), getElementById: id => els[id] ||= node(),
    createElement: tag => Object.assign(node(), { tag, tagName: tag.toUpperCase() }), addEventListener(k, f) { (ctx.docOn[k] ||= []).push(f); }, querySelectorAll: sel => sel.startsWith('body > ') ? ctx.document.body.children.filter(c => ['refuse', 'toast'].includes(c.className)) : [], querySelector: () => null, body: node() },
  window: { addEventListener() {}, scrollTo() {} }, innerWidth: 1280, innerHeight: 800,
  navigator: { userAgent: 'Macintosh Chrome/1 Safari/1', maxTouchPoints: 0 },
  location: { host: '127.0.0.1:8417', hash: '#/', reloads: 0, reload() { this.reloads++; } },
  matchMedia: () => media,
  CSS: { escape: s => s },
  sessionStorage: { m: {}, getItem(k) { return this.m[k] ?? null; }, setItem(k, v) { this.m[k] = v; } },
  fetch: async (p, opts) => {
    calls.push(p);
    if (p === '/v1/health') return res(200, { ok: true, version: 'v1' });
    if (opts.method === 'POST') {
      posts.push([p, opts.body]);
      if (postHeld) await new Promise(ok => postHeld.push(ok));
      if (postStatus === 0) throw new Error('no reply');
      return postStatus === 200 ? res(200, { ok: true }) : res(postStatus, { error: 'refused by the Mac' });
    }
    if (status !== 200) return res(status, { error: 'no' });
    const etag = 'W/"' + tag + version + '"';
    const r = opts.headers['If-None-Match'] === etag ? res(304, null, etag) : res(200, board(), etag);
    // held: board reads answer, as read when asked, only once let go one by one
    return held ? new Promise(ok => held.push(() => ok(r))) : r;
  },
  EventSource: class {
    constructor(url) { this.url = url; this.on = {}; this.closed = false; ctx.streams.push(this); }
    addEventListener(k, f) { this.on[k] = f; }
    close() { this.closed = true; }
  },
  streams: [], docOn: {},
};
const res = (code, data, etag = '') => ({ status: code, ok: code >= 200 && code < 300, headers: { get: () => etag }, text: async () => data ? JSON.stringify(data) : '' });
ctx.globalThis = ctx;
vm.createContext(ctx);
for (const [, f] of fs.readFileSync(path.join(process.argv[2], 'index.html'), 'utf8').matchAll(/<script src="([^"]+)"/g)) vm.runInContext(fs.readFileSync(path.join(process.argv[2], f), 'utf8'), ctx, { filename: f });
const run = code => vm.runInContext(code, ctx);
const settle = () => new Promise(r => setTimeout(r, 20));
const boards = () => calls.filter(c => c === '/v1/board').length;
const check = (name, ok) => { if (!ok) console.log(name); };

(async () => {
  await settle();
  const es = () => ctx.streams.at(-1);
  check('one stream after the first board', ctx.streams.length === 1 && boards() === 1);
  check('the stream leaves the manager state out', es().url === '/v1/events?manager=0');
  check('version from health', run('state.version') === 'v1');
  es().onopen();
  check('header live', run('state.reachable') && /^live · updated/.test(els.line.children[0] || ''));

  let n = boards();
  es().on.board({ data: run('state.etag') });
  await settle();
  check('an event naming the board shown reads nothing', boards() === n);
  tag = 'B';
  es().on.board({ data: 'W/"Bv1"' });
  await settle();
  check('an event naming another board reads it', boards() === n + 1 && run('state.etag') === 'W/"Bv1"');

  n = boards();
  es().on.ping();
  await settle();
  check('a ping checks the board', boards() === n + 1);

  // A read that ends after the stream named the board shown before: read again
  tag = 'C';
  es().on.board({ data: 'W/"Cv1"' });
  tag = 'B';
  es().on.board({ data: 'W/"Bv1"' });
  await settle();
  check('a board named back during a read is read again', run('state.etag') === 'W/"Bv1"');

  version = 'v2';
  run("state.note = 'Sent to boss-a: Merge'");
  es().on.board({ data: 'W/"Bv2"' });
  await settle();
  check('a shown note offers the reload', ctx.location.reloads === 0 && run('state.newVersion'));
  run("state.note = ''");
  es().on.ping();
  await settle();
  check('a held reload fires on a 304 ping once not busy', ctx.location.reloads === 1);
  tag = 'E';
  es().on.board({ data: 'W/"Ev2"' });
  await settle();
  check('no second reload within a minute', ctx.location.reloads === 1 && run('state.newVersion'));

  status = 401;
  es().onerror();
  await settle();
  check('a refused stream and 401 move to Pair', ctx.location.hash === '#/pair' && run('state.unpaired') && es().closed);
  const [step, , , , device] = run('pairScreen()');
  check('the pair screen names the step and this browser', step.children.join().includes('run dev serve pair') && device.attrs.value === 'Chrome on Mac (127.0.0.1:8417)');
  const streams = ctx.streams.length;
  status = 200;
  run('load()');
  await settle();
  check('paired again elsewhere reopens the stream', !run('state.unpaired') && ctx.streams.length === streams + 1 && !es().closed);

  text = 'Fix the sheet so it reads well. ' + 'The rest of it, read as body text. '.repeat(4).trim();
  tag = 'F';
  es().on.board({ data: 'W/"Fv2"' });
  await settle();
  ctx.location.hash = '#/item/boss-a/1';
  run('render()');
  const sheet = () => els.sheet.children.filter(c => /^sh-(text|body)$/.test(c.className)).map(c => [c.className, c.children[0], c.attrs.id || '']);
  check('a long text: its first sentence the title, the rest body text', JSON.stringify(sheet()) ===
    JSON.stringify([['sh-text', 'Fix the sheet so it reads well.', 'sheet-text'], ['sh-body', text.slice(32), '']]));
  text = 'word '.repeat(40).trim();
  tag = 'G';
  es().on.board({ data: 'W/"Gv2"' });
  await settle();
  run('render()');
  check('no break: body text only, naming the sheet', JSON.stringify(sheet()) === JSON.stringify([['sh-body', text, 'sheet-text']]));
  text = 'Read the plan';
  tag = 'H';
  es().on.board({ data: 'W/"Hv2"' });
  await settle();
  run('render()');
  check('a short text: a title only', JSON.stringify(sheet()) === JSON.stringify([['sh-text', text, 'sheet-text']]));
  run("state.board = { project_colours: pc, lists: [{ boss: 'boss-a', error: 'list not read: todo x: bad', items: [] }] }");
  const top = run('board()')[0];
  check('a list read error shows first, without the server prefix', top.className === 'err' && top.children.join('') === 'boss-a: its list could not be read: todo x: bad');
  const sheetText = () => run("item('boss-x', 4)")[1].children.join('');
  run("state.board = { project_colours: pc, lists: [{ boss: 'boss-x', error: 'invalid character' }] }");
  check('an item of an unreadable list says the list could not be read', /could not be read: invalid character/.test(sheetText()));
  run("state.board = { project_colours: pc, lists: [{ boss: 'boss-x', items: [] }] }");
  check('an item gone from a readable list is no longer open', /no longer open/.test(sheetText()));
  const drawn = () => els.sheet.children[1].children.join('');
  run("state.board = { project_colours: pc, lists: [{ boss: 'boss-x', error: 'invalid character' }] }; sheet({ name: 'item', boss: 'boss-x', id: 4 })");
  check('an open sheet shows the read error', /could not be read/.test(drawn()));
  run("state.board = { project_colours: pc, lists: [{ boss: 'boss-x', items: [] }] }; sheet({ name: 'item', boss: 'boss-x', id: 4 })");
  check('an open sheet redraws once the list reads again', /no longer open/.test(drawn()));

  // The fakeserve board, every kind of card, on the phone and the wide screen
  ctx.fixture = JSON.parse(fs.readFileSync(path.join(process.argv[2], '..', 'testdata', 'board.json'), 'utf8'));
  run('state.board = fixture; state.filter = { project: "", who: [], needs: false }');
  const walk = (n, f, out = []) => { if (n && typeof n === 'object') { if (f(n)) out.push(n); (n.children || []).forEach(c => walk(c, f, out)); } return out; };
  const drawnCards = () => run('board()').flatMap(n => walk(n, c => /^card\b/.test(c.className || '')));
  const lanes = () => run('board()').flatMap(n => walk(n, c => c.tag === 'section'));
  const cardCount = run('cards(state.board).length');
  const gardenDot = walk(drawnCards().find(c => walk(c, a => /^#\/item\/boss-garden\//.test(a.attrs?.href || '')).length), c => c.className === 'pdot')[0];
  check('a project dot takes the server\'s colours: ' + JSON.stringify(gardenDot?.style), gardenDot?.style['--hl'] === '#8f6ad8' && gardenDot?.style['--hd'] === '#c9b3f5');
  const todo = run("lanes(cards(state.board)).find(l => l.key === 'todo').xs");
  const shownTodo = () => walk(lanes().find(l => l.attrs['data-k'] === 'todo'), c => /^card\b/.test(c.className || ''));
  check('phone: five lanes in order', JSON.stringify(lanes().map(c => c.attrs['data-k'])) === JSON.stringify(['todo', 'progress', 'waiting', 'review', 'done']));
  check('To do shows its first ' + run('TODO_SHOWN') + ', what needs you among them', todo.length > run('TODO_SHOWN') && shownTodo().length === run('TODO_SHOWN')
    && todo.filter(x => run('needsYou')(x)).length <= run('TODO_SHOWN'));
  check('phone: every other card drawn', drawnCards().length === cardCount - todo.length + run('TODO_SHOWN'));
  run('state.more = true');
  check('phone: To do shown whole, every card drawn', drawnCards().length === cardCount);
  media.matches = true;
  check('wide: five columns in order', JSON.stringify(lanes().map(c => c.attrs['data-k'])) === JSON.stringify(['todo', 'progress', 'waiting', 'review', 'done']));
  check('wide: every card drawn', drawnCards().length === cardCount);
  check('wide: a finished card links to its read-only sheet', drawnCards().filter(c => /\bdone\b/.test(c.className)).every(c => walk(c, x => x.tag === 'a' && /^#\/done\/[^/]+\/\d+(\/\d+)?$/.test(x.attrs.href)).length === 1));
  run("state.filter.needs = true");
  check('needs you: only those cards, as many as the tally', drawnCards().length === run('tally(cards(state.board)).need'));
  run("state.filter = { project: '', who: ['gone-worker'], needs: false }; board()");
  check('a pressed assignee with no card left is dropped', run('state.filter.who.length') === 0 && drawnCards().length === cardCount);
  run("state.filter = { project: '', who: [], needs: false }");
  const needCards = drawnCards().filter(c => /\bneed\b/.test(c.className));
  check('a card that needs you is flagged, no red chip saying it again', needCards.length === run('tally(cards(state.board)).need') + run("cards(state.board).filter(x => needsYou(x) && x.it.quiet).length")
    && needCards.every(c => c.children[0].className === 'flag' && !walk(c, x => /\btag hot\b/.test(x.className || '') && /needs you|decide/.test(x.children.join(''))).length));
  const doable = run("cards(state.board).filter(x => !x.done && doable(x.list, x.it)).map(x => x.list.boss + '#' + x.it.id)");
  check("I'm on it: own To do cards, no ask, not desktop, not doing or starting: " + doable, JSON.stringify(doable) === JSON.stringify(['boss-garden#6', 'boss-garden#7', 'boss-kitchen#7', 'boss-shed#2']));
  const startable = run("cards(state.board).filter(x => !x.done && startable(x.list, x.it, state.board.manager_runs)).map(x => x.list.boss + '#' + x.it.id)");
  check('Start: To do cards (not the one marked doing in In progress): ' + startable, !startable.includes('boss-garden#12') && startable.includes('boss-garden#6'));
  const byHref = h => drawnCards().find(c => walk(c, x => x.attrs?.href === h).length);
  const textOf = n => (n.children || []).map(c => typeof c === 'string' ? c : textOf(c)).join('');
  check('the flag says why: blocked', textOf(byHref('#/item/boss-kitchen/2').children[0]) === 'Needs you · blocked');
  check('the flag says why: decide', textOf(byHref('#/item/boss-garden/4').children[0]) === 'Needs you · decide');
  check('a flagged card keeps its other tags (merged PR)', walk(byHref('#/item/boss-kitchen/5'), x => /\btag ok\b/.test(x.className || '')).length === 1);
  run("state.more = false");
  // To do of only asks past TODO_SHOWN: every one shown, no toggle
  const asks = n => ({ project_colours: pc, lists: [{ boss: 'boss-a', items: Array.from({ length: n }, (_, i) => ({ id: i + 1, text: 'ask ' + i, status: 'decide', needs_you: true, column: 'todo', options: ['a', 'b'], assignee: { kind: 'you' } }))
    .concat([{ id: 50, text: 'plain', status: 'yours', column: 'todo', assignee: { kind: 'you' } }]) }] });
  ctx.asks = asks(7);
  run('state.board = { lists: asks.lists }');
  check('a board without project colours (an older server) still draws its cards, dots grey', drawnCards().length === 7
    && walk(drawnCards()[0], c => c.className === 'pdot')[0]?.style['--hl'] === 'var(--meta)');

  run('state.board = asks');
  const toggle = () => drawnCards().length + ' ' + run('board()').flatMap(n => walk(n, c => c.className === 'more')).map(textOf).join();
  check('7 asks and a plain card: the asks shown, 1 more: ' + toggle(), toggle() === '7 Show 1 more');
  ctx.asks = asks(7).lists[0].items.slice(0, 7);
  run('state.board = { project_colours: pc, lists: [{ boss: "boss-a", items: asks }] }');
  check('only asks past TODO_SHOWN: all shown, no toggle: ' + toggle(), toggle() === '7 ');
  ctx.late = { project_colours: pc, lists: [{ boss: 'boss-a', items: [{ id: 1, text: 'late', status: 'starting', start_late: true, needs_you: true, column: 'progress', started: { at: 1, to: 'boss-a' }, assignee: { kind: 'boss', name: 'boss-a' } }] }] };
  run('state.board = late');
  check('the flag says why: a start not picked up', textOf(drawnCards()[0].children[0]) === 'Needs you · start not picked up');
  media.matches = false;

  // A drop: the button's request, the card shown in its target until a board read after it settles it; a refusal puts it back and says why
  const you = { kind: 'you' };
  const mine = (column, more) => ({ id: 1, text: 'Order the hoses', status: 'yours', column, assignee: you, ...more });
  const worker = { id: 2, text: 'Fit the hoses', status: 'working', on: 'dev-x', session: { name: 'dev-x' }, column: 'progress', assignee: { kind: 'worker', name: 'dev-x', running: true } };
  lists = [{ boss: 'boss-a', items: [mine('todo'), worker] }];
  tag = 'D1';
  es().on.board({ data: 'W/"D1v2"' });
  await settle();
  ctx.location.hash = '#/';
  run('render()');
  const laneOf = id => lanes().find(l => walk(l, c => /^card\b/.test(c.className || '') && walk(c, a => a.attrs?.href === '#/item/boss-a/' + id).length).length)?.attrs['data-k'];
  const cardFor = id => drawnCards().find(c => walk(c, a => a.attrs?.href === '#/item/boss-a/' + id).length);
  check('drop setup: #1 in To do', laneOf(1) === 'todo');
  posts.length = 0;
  lists = [{ boss: 'boss-a', items: [mine('progress', { doing: { text: '', at: 1 } }), worker] }]; // the Mac, once it took the call
  tag = 'D2';
  const moving = run("move(find('boss-a', 1), 'progress')");
  check('a drop shows the card in its target, pending: ' + laneOf(1), laneOf(1) === 'progress' && /\bmoving\b/.test(cardFor(1).className) && run("state.moves['boss-a/1'].to") === 'progress');
  check('a pending move shows the target column in the sheet header', textOf(run("item('boss-a', 1)[0]")).includes('In progress'));
  await moving;
  await settle();
  check('a drop on In progress sends what I\'m on it sends: ' + JSON.stringify(posts), posts.length === 1 && posts[0][0] === '/v1/doing'
    && posts[0][1] === JSON.stringify({ boss: 'boss-a', id: 1, text: 'Order the hoses', doing: '', seen: { doing: null, started: null } }));
  const last = cls => ctx.document.body.children.filter(c => c.className === cls).at(-1)?.children.join('');
  check('a drop says how it went at the foot, not in the note at the top: ' + last('toast') + ' / ' + run('state.note'), last('toast') === 'On it, in progress: Order the hoses' && run('state.note') === '');
  check('the board read after it settles the card', !Object.keys(run('state.moves')).length && laneOf(1) === 'progress' && !/\bmoving\b/.test(cardFor(1).className));
  const dropped = posts[0];
  lists = [{ boss: 'boss-a', items: [mine('todo'), worker] }];
  tag = 'D3';
  es().on.board({ data: 'W/"D3v2"' });
  await settle();
  posts.length = 0;
  await run("onIt(find('boss-a', 1).list, find('boss-a', 1).it)");
  await settle();
  check('the button sends the same', JSON.stringify(posts[0]) === JSON.stringify(dropped));

  lists = [{ boss: 'boss-a', items: [mine('progress', { doing: { text: '', at: 1 } }), worker] }];
  tag = 'D4';
  es().on.board({ data: 'W/"D4v2"' });
  await settle();
  posts.length = 0;
  postStatus = 409;
  await run("move(find('boss-a', 1), 'todo')");
  await settle();
  check('a drop on To do of a card you are on sends stop, with the doing line seen: ' + JSON.stringify(posts), posts.length === 1 && JSON.parse(posts[0][1]).stop === true
    && JSON.stringify(JSON.parse(posts[0][1]).seen) === JSON.stringify({ doing: { text: '', at: 1 }, started: null }));
  check('a 409 puts it back, with the reason once (the callout, not the top note): ' + laneOf(1) + ' ' + last('refuse') + ' / ' + run('state.note'), laneOf(1) === 'progress' && !Object.keys(run('state.moves')).length
    && last('refuse') === 'Already answered or changed on your Mac: refused by the Mac' && last('toast') === 'Not moved · #1 is in In progress' && !run('state.note').includes('refused'));
  postStatus = 200;
  posts.length = 0;
  await run("move(find('boss-a', 2), 'done')");
  check('a refused drop sends nothing, says why, leaves the card', !posts.length && last('refuse') === 'boss-a ticks it' && laneOf(2) === 'progress');
  await run("move(find('boss-a', 2), 'waiting')");
  check('Waiting refuses: set by the session', last('refuse') === 'set by the session' && !posts.length);

  // A board read asked before the call's reply doesn't settle the card: the one asked after it does
  const parked = { id: 3, text: 'Plan the beds', status: 'idle', on: 'boss', column: 'todo', assignee: { kind: 'boss', name: 'boss-a', running: true } };
  const show = async (items, t) => {
    lists = [{ boss: 'boss-a', items }];
    tag = t;
    es().on.board({ data: 'W/"' + t + 'v2"' });
    await settle();
  };
  await show([mine('todo'), worker, parked], 'E1');
  held = [];
  tag = 'E2';
  es().on.board({ data: 'W/"E2v2"' }); // read asked now, answering the board as it is
  await settle();
  lists = [{ boss: 'boss-a', items: [mine('todo', { done: true }), worker, parked] }];
  tag = 'E3';
  posts.length = 0;
  const ticking = run("move(find('boss-a', 1), 'done')");
  const doneCard = () => walk(lanes().find(l => l.attrs['data-k'] === 'done'), c => /\bmoving\b/.test(c.className || ''))[0];
  check('a drop on Done: pending as a done row, Ticking…', /^card done moving/.test(doneCard()?.className) && textOf(doneCard()).startsWith('Ticking…'));
  await ticking;
  await settle();
  check('a drop on Done sends the Tick button\'s request', posts.length === 1 && posts[0][0] === '/v1/done' && posts[0][1] === JSON.stringify({ boss: 'boss-a', id: 1, text: 'Order the hoses' }));
  held.shift()();
  await settle();
  check('a read asked before the reply leaves it pending', !!run("state.moves['boss-a/1']"));
  while (held.length) held.shift()();
  held = null;
  await settle();
  check('the read asked after it settles it', !run("state.moves['boss-a/1']") && !doneCard());
  const ticked = posts[0];
  await show([mine('todo'), worker, parked], 'E4');
  posts.length = 0;
  await run("tick(find('boss-a', 1).list, find('boss-a', 1).it)");
  check('the Tick button sends the same', JSON.stringify(posts[0]) === JSON.stringify(ticked));

  await show([mine('todo'), worker, parked], 'E5');
  posts.length = 0;
  await run("move(find('boss-a', 3), 'progress')");
  const started = posts[0];
  await show([mine('todo'), worker, parked], 'E6');
  posts.length = 0;
  await run("start(find('boss-a', 3).list, find('boss-a', 3).it)");
  check('a boss\'s card on In progress sends what Start sends: ' + JSON.stringify(started), started?.[0] === '/v1/start' && JSON.stringify(posts[0]) === JSON.stringify(started));

  await show([mine('todo'), worker, parked], 'E7');
  posts.length = 0;
  const first = run("move(find('boss-a', 1), 'progress')");
  await run("move(find('boss-a', 1), 'done')");
  check('a second drop while the first is on its way: refused, nothing sent', last('refuse') === 'already on its way to your Mac');
  await first;
  await settle();
  check('only the first call went', posts.length === 1);

  await show([mine('todo'), worker, parked], 'E8');
  posts.length = 0;
  postStatus = 0;
  await run("move(find('boss-a', 1), 'progress')");
  await settle();
  check('no reply: back in To do, says so', /^No reply from your Mac/.test(last('refuse')) && laneOf(1) === 'todo' && !Object.keys(run('state.moves')).length);
  postStatus = 200;
  posts.length = 0;
  run('state.reachable = false');
  await run("move(find('boss-a', 1), 'progress')");
  check('unreachable: refused, nothing sent', last('refuse') === 'your Mac is not reachable' && !posts.length);
  run('state.reachable = true');

  // Given to its boss on the Mac while lifted: the drop shown (I'm on it) isn't turned into a Start
  await show([mine('todo'), worker, parked], 'E9');
  run("globalThis.lifted = find('boss-a', 1)");
  await show([{ ...mine('todo'), on: 'boss', status: 'idle', assignee: { kind: 'boss', name: 'boss-a', running: true } }, worker, parked], 'E10');
  posts.length = 0;
  await run("move(lifted, 'progress')");
  check('changed on the Mac while lifted: refused, nothing sent', last('refuse') === 'it changed on your Mac meanwhile: look again' && !posts.length);
  await show([mine('todo'), worker, parked], 'E9b');
  run("globalThis.lifted = find('boss-a', 1)");
  await show([{ ...mine('todo'), text: 'Order the pump' }, worker, parked], 'E9c');
  await run("move(lifted, 'done')");
  await run("move(find('boss-a', 3), 'progress', null, { why: 'boss-a is closed and no manager runs to start it' })");
  check('shown refused at the lift, startable at the drop: refused, nothing sent', last('refuse') === 'it changed on your Mac meanwhile: look again' && !posts.length);
  check('reworded on the Mac while lifted: refused, nothing sent', last('refuse') === 'it changed on your Mac meanwhile: look again' && !posts.length);

  // Under "need you", a ticked Review card stays shown, Ticking…, until settled
  await show([mine('review', { status: 'check', needs_you: true }), worker], 'E11');
  run('state.filter.needs = true');
  held = [];
  const tickReview = run("move(find('boss-a', 1), 'done')");
  check('need you: a ticked card stays shown, Ticking…', !!doneCard());
  await tickReview;
  while (held.length) held.shift()();
  held = null;
  await settle();
  // A read before the reply has it ticked on the Mac: still shown under the filter until the reply's read settles it
  await show([mine('review', { status: 'check', needs_you: true }), worker], 'E12');
  postHeld = [];
  const tickLate = run("move(find('boss-a', 1), 'done')");
  await show([mine('review', { status: 'check', done: true }), worker], 'E13');
  const doneRows = () => walk(lanes().find(l => l.attrs['data-k'] === 'done'), c => /^card done/.test(c.className || '')).length;
  check('need you: ticked on the Mac before the reply, still shown: ' + doneRows(), doneRows() === 1);
  postHeld.shift()();
  postHeld = null;
  await tickLate;
  await show([mine('review', { status: 'check', done: true }), worker], 'E14');
  check('need you: gone once settled', doneRows() === 0);
  run('state.filter.needs = false');

  // A finished card of yours dropped on To do sends a reopen; one on In progress is refused
  const shipped = "({ list: find('boss-a', 2).list, it: { id: 7, text: 'Ship it', column: 'done', assignee: { kind: 'you' }, done_at: 1 }, done: true })";
  await show([worker], 'F1');
  posts.length = 0;
  await run('move(' + shipped + ", 'progress')");
  check('Done → In progress: refused, nothing sent', last('refuse') === 'reopen it to To do' && !posts.length);
  await run('move(' + shipped + ", 'todo')");
  await settle();
  check('Done → To do sends a reopen: ' + JSON.stringify(posts), posts.length === 1 && posts[0][0] === '/v1/reopen' && posts[0][1] === JSON.stringify({ boss: 'boss-a', id: 7, text: 'Ship it' }));

  // The panel's rows for an item waiting on a person: who it waits on and who follows up, not On: the boss; no Status
  // row (the sheet's header says the status, the live block the session on it)
  const rowsOf = async (boss, items, closed) => {
    lists = [{ boss, closed, items }];
    tag = 'G' + boss + items[0].id + (closed ? 'c' : '');
    es().on.board({ data: 'W/"' + tag + 'v2"' });
    await settle();
    return Object.fromEntries(walk(run("facts(find('" + boss + "', " + items[0].id + '))'), n => n.tag === 'div').map(d => [textOf(d.children[0]), textOf(d.children[1])]));
  };
  const person = (extra = {}) => ({ id: 19, text: 'Ask', status: 'waiting', status_on: 'Alicja Serafin', on: 'Alicja Serafin', waiting_for: 'Alicja Serafin', column: 'waiting',
    assignee: { kind: 'boss', name: 'boss-vitay' }, ...extra });
  const live = await rowsOf('boss-vitay', [person()], false);
  const waitHead = textOf(run("item('boss-vitay', 19)")[0]);
  check('the sheet header says a status the column says once: ' + waitHead, waitHead.endsWith('#19 ·waiting×'));
  check('waiting on a person, live boss: ' + JSON.stringify(live), !('Status' in live) && live['Waiting for'] === 'Alicja Serafin' && live['Follows up'] === 'boss-vitay' && !('On' in live) && live.List === 'boss-vitay');
  const shut = await rowsOf('boss-vitay', [person({ status: 'boss closed', check: { kind: 'boss closed' } })], true);
  check('waiting on a person, closed boss: ' + JSON.stringify(shut), !('Status' in shut) && shut['Waiting for'] === 'Alicja Serafin' && shut['Follows up'] === 'no one (boss-vitay is closed)' && !('On' in shut) && !('Check' in shut) && shut.List === 'boss-vitay (closed)');
  const onWorkerRows = await rowsOf('boss-a', [{ id: 5, text: 'Fix', status: 'working', status_on: 'dev-x', on: 'dev-x', column: 'progress', session: { name: 'dev-x' }, assignee: { kind: 'worker', name: 'dev-x', running: true } }], false);
  check('on a worker: ' + JSON.stringify(onWorkerRows), !('Status' in onWorkerRows) && onWorkerRows.On === 'dev-x' && !('Follows up' in onWorkerRows));
  const goneRows = await rowsOf('boss-a', [{ id: 7, text: 'Fix', status: 'gone', status_on: 'dev-x', on: 'dev-x', column: 'todo', session: { name: 'dev-x' }, assignee: { kind: 'boss', name: 'boss-a' } }], false);
  check('a worker gone: no Status row, its live block names it: ' + JSON.stringify(goneRows), !('Status' in goneRows) && textOf(run("liveBlock(find('boss-a', 7))")).includes('dev-x'));
  const closedPlain = await rowsOf('boss-shed', [{ id: 8, text: 'Plain', on: 'boss', status: 'boss closed', status_on: 'boss', column: 'todo', assignee: { kind: 'boss', name: 'boss-shed' }, check: { kind: 'boss closed' } }], true);
  check('closed boss, no wait: ' + JSON.stringify(closedPlain), !('Status' in closedPlain) && closedPlain.On === 'boss-shed' && closedPlain.List === 'boss-shed (closed)' && !('Check' in closedPlain) && !('Follows up' in closedPlain));
  check('closed list: the sheet header shows the column alone', textOf(run("item('boss-shed', 8)[0]")).endsWith('#8 ·To do×'));
  const closedLinked = await rowsOf('boss-shed', [{ id: 11, text: 'Linked', status: 'boss closed', status_on: 'dev-x', on: 'dev-x', column: 'todo', session: { name: 'dev-x' }, assignee: { kind: 'boss', name: 'boss-shed' } }], true);
  check('closed boss, linked to a worker: no Status row, its live block names it: ' + JSON.stringify(closedLinked), !('Status' in closedLinked) && textOf(run("liveBlock(find('boss-shed', 11))")).includes('dev-x'));
  const stillWaiting = await rowsOf('boss-vitay', [person({ status: 'blocked', status_on: 'boss-vitay' })], false);
  check('waiting on a person, status not waiting: ' + JSON.stringify(stillWaiting), !('Status' in stillWaiting) && stillWaiting['Waiting for'] === 'Alicja Serafin');
  const lateStart = await rowsOf('boss-a', [{ id: 9, text: 'Go', status: 'starting', status_on: 'boss-a', column: 'progress', start_late: true, assignee: { kind: 'boss', name: 'boss-a' } }], false);
  check('a start not picked up: ' + JSON.stringify(lateStart), !('Status' in lateStart));
  const head = textOf(run("item('boss-a', 9)")[0]);
  check('the sheet header says the column, then a status that adds to it: ' + head, head.endsWith('#9 ·In progress ·start not picked up×'));
  const closedStart = await rowsOf('boss-shed', [{ id: 12, text: 'Go', on: 'boss', status: 'boss closed', status_on: 'boss', column: 'progress', start_late: true, started: { at: 1, to: 'manager' }, assignee: { kind: 'boss', name: 'boss-shed' } }], true);
  check('a start sent to the manager says so: ' + JSON.stringify(closedStart), closedStart.Started?.startsWith('sent to manager'));
  const closedLate = textOf(run("item('boss-shed', 12)")[0]);
  check('a late start on a closed list keeps its word in the header: ' + closedLate, closedLate.endsWith('#12 ·In progress ·start not picked up×'));
  const waitsOnWorker = await rowsOf('boss-a', [{ id: 10, text: 'Fix', status: 'waiting', status_on: 'dev-x', waiting_for: 'Carl', column: 'progress', session: { name: 'dev-x' }, assignee: { kind: 'worker', name: 'dev-x', running: true } }], false);
  check('waiting_for on a worker keeps On: ' + JSON.stringify(waitsOnWorker), waitsOnWorker.On === 'dev-x' && !('Waiting for' in waitsOnWorker));
  const mineRows = await rowsOf('boss-a', [{ id: 6, text: 'Mine', status: 'yours', column: 'todo', assignee: { kind: 'you' }, check: { kind: 'merged', pr: 12 } }], false);
  check('the user\'s own: ' + JSON.stringify(mineRows), !('Status' in mineRows) && mineRows.On === 'you' && mineRows.Check === 'merged · PR #12' && !('Waiting for' in mineRows));

  // Details with labels: a row each, Stan first, plain text kept; with none, details as before
  const secs = run("detailsBlock('Po co: why\\n\\nStan: sent\\n\\nA question')");
  const secLabels = walk(secs, n => n.tag === 'dt').map(textOf);
  check('sections: ' + JSON.stringify(secLabels), secs.className === 'sections' && JSON.stringify(secLabels) === '["Stan","Po co"]'
    && walk(secs, n => n.className === 'details').length === 3);
  const drafted = run("detailsBlock('Draft ready, not sent\\nDear Jan\\n\\nStan: waiting')").children;
  check('sections: the first line stands apart after Stan moved up', drafted[0].tag === 'dl' && walk(drafted[1], n => n.tag === 'p').length === 2);
  check('sections: an empty label first is plain and stands apart', run("detailsBlock('Why:\\n\\nintro\\n\\nDue: Fri')").children[0].className === 'details lead');
  check('no label: details alone', run("detailsBlock('Sent.\\n\\nWhy: ')").className === 'details');
  const grouped = run("detailsBlock('Why: a\\nb\\n\\nDue: c\\n\\nplain\\nnext\\n\\nRecord: d')").children;
  check('sections: adjacent rows one list, plain text after it, labels in it plain: ' + grouped.map(c => c.tag + '.' + c.className),
    grouped.map(c => c.tag + '.' + c.className).join() === 'dl.secs,div.details' && walk(grouped[0], n => n.tag === 'dt').length === 2);
  check('sections: a section\'s lines one paragraph, the plain part\'s paragraphs as written', walk(walk(grouped[0], n => n.tag === 'dd')[0], n => n.tag === 'p').length === 1
    && walk(grouped[1], n => n.tag === 'p').length === 2);

  // A redraw between a press on a card's option and its release replaced the button: the tap took no click
  lists = [{ boss: 'boss-a', items: [{ id: 3, text: 'Pick', status: 'decide', needs_you: true, column: 'todo', options: ['a', 'b'], added: 5, assignee: { kind: 'you' } }] }];
  ctx.location.hash = '#/';
  tag = 'P';
  es().on.board({ data: 'W/"Pv2"' });
  await settle();
  const optB = () => walk(els.view, n => n.attrs?.['data-f'] === '#/item/boss-a/3/b')[0];
  const onBoard = { closest: s => s === '#view button, #view a' ? {} : null };
  const fire = (k, target = onBoard) => ctx.docOn[k].forEach(f => f({ pointerId: 1, pointerType: 'touch', button: 0, detail: 1, target }));
  const past = ms => new Promise(r => setTimeout(r, run(ms) + 100));
  const other = (id, t) => {
    lists[0].items = [lists[0].items[0], { id, text: 'other', status: 'yours', column: 'todo', assignee: { kind: 'you' } }]; // one more: To do shows a few
    tag = t;
    es().on.board({ data: 'W/"' + t + 'v2"' });
    return settle();
  };
  let pressed = optB();
  fire('pointerdown');
  await other(4, 'Q');
  check('a redraw between press and release keeps the pressed option drawn', !!pressed && optB() === pressed);
  fire('pointerup');
  await settle();
  check('a touch\'s click after the release finds the pressed option still drawn', optB() === pressed);
  fire('click');
  pressed.on.click();
  check('a redraw between press and release still picks', run("state.picks['boss-a/3']?.option") === 'b' && ctx.location.hash === '#/item/boss-a/3');
  await settle();
  check('the held redraw follows the click', optB() !== pressed && run('state.etag') === 'W/"Qv2"' && walk(els.view, n => n.attrs?.href === '#/item/boss-a/4').length === 1);
  ctx.location.hash = '#/';
  pressed = optB();
  fire('pointerdown');
  await other(8, 'U');
  fire('pointerup');
  fire('click');
  run('render()'); // a filter's or Show more's own render, in its click
  check('a click\'s own render redraws at once', optB() !== pressed && walk(els.view, n => n.attrs?.href === '#/item/boss-a/8').length === 1);
  await settle();
  pressed = optB();
  fire('pointerdown'); // never released
  await other(5, 'R');
  check('a press with no release holds the board', optB() === pressed);
  await past('HOLD_MS');
  check('… for a moment only', optB() !== pressed && walk(els.view, n => n.attrs?.href === '#/item/boss-a/5').length === 1);
  fire('pointerup');
  await past('RELEASE_MS');
  pressed = optB();
  fire('pointerdown');
  await other(6, 'S');
  fire('pointercancel'); // a swipe took the touch
  await past('RELEASE_MS');
  check('a cancelled press redraws soon', optB() !== pressed && walk(els.view, n => n.attrs?.href === '#/item/boss-a/6').length === 1);
  pressed = optB();
  fire('pointerdown', { closest: () => null }); // off the board: the header, the sheet
  await other(7, 'T');
  check('a press off the board holds nothing', optB() !== pressed && walk(els.view, n => n.attrs?.href === '#/item/boss-a/7').length === 1);
  pressed = optB();
  fire('pointerdown');
  lists[0].items[0].text = 'Pick again';
  tag = 'V';
  es().on.board({ data: 'W/"Vv2"' });
  await settle();
  fire('pointerup');
  fire('click');
  pressed.on.click();
  check('a pick from a card whose question changed during the press is dropped', !run("state.picks['boss-a/3']"));
  // The sheet in its three states: To do with details, In progress with its session's block, Done read-only
  const sheetOf = async (ls, call) => {
    lists = ls;
    tag = 'S' + Math.random();
    es().on.board({ data: 'W/"' + tag + 'v2"' });
    await settle();
    return run(call);
  };
  const cls = re => nodes => nodes.flatMap(n => walk(n, c => re.test(c.className || '')));
  const reopenBtns = nodes => nodes.flatMap(n => walk(n, c => c.tag === 'button' && c.children[0] === 'Reopen'));
  const draft = 'Draft ready, not sent\n\nHallo Frau Weber,\nanbei die Rechnung.\n\n- attach the PDF\n  - the March one\n- cc Jana';
  let s = await sheetOf([{ boss: 'boss-a', items: [{ id: 1, text: 'Send the reminder', status: 'yours', column: 'todo', assignee: { kind: 'you' }, details: draft, context: ['template: Mahnung 2'] }] }], "item('boss-a', 1)");
  check('your item: the sheet header shows the column and the facts say On you', textOf(s[0]).endsWith('#1 ·To do×') && textOf(cls(/^facts$/)(s)[0]).includes('Onyou'));
  const det = cls(/^details$/)(s)[0];
  check('To do: details under the title, before the context', !!det && s.indexOf(det) < s.findIndex(n => n.className === 'context') && !cls(/^live\b/)(s).length);
  check('details: the draft\'s state the first line, its own paragraph', textOf(det.children[0]) === 'Draft ready, not sent' && det.children[0].tag === 'p');
  check('details: a paragraph keeps its lines, a list its items, an indented one a sub-item', textOf(det.children[1]) === 'Hallo Frau Weber,\nanbei die Rechnung.'
    && det.children[2].tag === 'ul' && det.children[2].children.length === 3 && det.children[2].children[1].className === 'sub');
  s = await sheetOf([{ boss: 'boss-a', items: [{ id: 1, text: 'Send it', status: 'yours', column: 'todo', assignee: { kind: 'you' }, details: 'Draft ready, not sent\nHallo Frau Weber,\nanbei die Rechnung.' }] }], "item('boss-a', 1)");
  const tight = cls(/^details$/)(s)[0];
  check('details: the first line its own paragraph with no blank line after it', textOf(tight.children[0]) === 'Draft ready, not sent' && textOf(tight.children[1]) === 'Hallo Frau Weber,\nanbei die Rechnung.');
  const long = 'Sent today 12:40 to accounts@hartmann.example, Gmail\n\n' + 'Sehr geehrte Damen und Herren, '.repeat(130).trim();
  s = await sheetOf([{ boss: 'boss-a', items: [{ id: 1, text: 'Send it', status: 'yours', column: 'todo', assignee: { kind: 'you' }, details: long.slice(0, 4000) }] }], "item('boss-a', 1)");
  check('a 4000-character draft is drawn whole', textOf(cls(/^details$/)(s)[0]).replace(/\n/g, '').length === long.slice(0, 4000).replace(/\n/g, '').length);

  const fixing = { id: 5, text: 'Fix the login', status: 'working', status_on: 'dev-x', on: 'dev-x', column: 'progress', session: { id: '$2', name: 'dev-x' },
    assignee: { kind: 'worker', name: 'dev-x', running: true }, now: 'go test ./...', note: 'finished: PR #285 open, CI running', added: Math.floor(Date.now() / 1000) - 42 * 60,
    link: 'https://github.com/o/r/pull/285', check: { kind: 'checks failing', pr: 285 }, details: 'Only the token expiry.' };
  s = await sheetOf([{ boss: 'boss-a', items: [fixing] }], "item('boss-a', 5)");
  const lv = cls(/^live\b/)(s)[0], lvText = textOf(lv || {});
  check('In progress: the live block first, under the title, its state on data-st, not a text-colouring class: ' + lvText, !!lv && s.indexOf(lv) === 2 && s.indexOf(lv) < s.indexOf(cls(/^details$/)(s)[0]) && lv.className === 'live' && lv.attrs['data-st'] === 's-working');
  check('live block: state, how long, now, last note with its kind, PR and check', /dev-xworkingon it 42m/.test(lvText) && /Nowgo test/.test(lvText) && /Lastfinished: PR #285 open/.test(lvText)
    && /#285checks failing/.test(lvText) && walk(lv, c => c.tag === 'i')[0]?.children[0] === 'finished');
  check('In progress: Now left out of the facts, the block says it', !Object.keys(Object.fromEntries(walk(s.at(-1), n => n.tag === 'div').map(d => [textOf(d.children[0]), 1]))).includes('Now'));
  s = await sheetOf([{ boss: 'boss-a', items: [{ ...fixing, check: null, workers_working: 2 }] }], "item('boss-a', 5)");
  const workingLabelled = nodes => cls(/^st s-working$/)(nodes).some(n => textOf(n) === 'working · 2 workers');
  check('the sheet header and live block show the worker count in the working colour', workingLabelled([s[0]]) && workingLabelled(cls(/^live$/)(s)));
  check('the card still shows the worker count in the working colour', workingLabelled(drawnCards()));
  // An unlinked item with a moved PR has no live block: its On names the worker, on a closed list Waiting for
  for (const [closed, who, want] of [[false, { assignee: { kind: 'worker', name: 'dev-x' } }, 'On'], [true, { assignee: { kind: 'boss', name: 'boss-a' }, waiting_for: 'dev-x' }, 'Waiting for']]) {
    s = await sheetOf([{ boss: 'boss-a', closed, items: [{ ...fixing, status: 'check', session: null, column: 'review', ...who }] }], "item('boss-a', 5)");
    const checkFacts = Object.fromEntries(walk(cls(/^facts$/)(s)[0], n => n.tag === 'div').map(d => d.children.map(textOf)));
    check('an unlinked check names its worker: ' + JSON.stringify(checkFacts), !cls(/^live$/)(s).length && checkFacts[want] === 'dev-x');
  }
  s = await sheetOf([{ boss: 'boss-a', items: [{ ...fixing, status: 'blocked' }] }], "item('boss-a', 5)");
  s = await sheetOf([{ boss: 'boss-a', items: [{ ...fixing, status: 'gone', assignee: { kind: 'boss', name: 'boss-a' } }] }], "item('boss-a', 5)");
  check('a gone worker: the block names it, not the boss it went back to', /^dev-xsession gone/.test(textOf(cls(/^live\b/)(s)[0] || {}).replace(/^[A-Z]+/, '')));
  s = await sheetOf([{ boss: 'boss-a', items: [{ ...fixing, details: '- step one\n  more on step one\n- step two' }] }], "item('boss-a', 5)");
  const steps = cls(/^details$/)(s)[0];
  check('details: an indented line under a list item stays in it', steps.children.length === 1 && steps.children[0].children.length === 2 && textOf(steps.children[0].children[0]) === 'step one\nmore on step one');
  check('a check shown in the block is not a fact again', !/Check/.test(textOf(s.at(-1))));
  s = await sheetOf([{ boss: 'boss-a', items: [{ ...fixing, status: 'blocked' }] }], "item('boss-a', 5)");
  check('a worker asking you: needs you', cls(/^live\b/)(s)[0]?.attrs['data-st'] === 's-decide' && /needs you/.test(textOf(cls(/^live\b/)(s)[0])));
  s = await sheetOf([{ boss: 'boss-a', items: [{ ...fixing, status: 'asks', note: 'asks: A or B?' }] }], "item('boss-a', 5)");
  check('a worker asking its boss: no flag, its word, the boss answers', !cls(/^flag$/)(s).length && cls(/^live\b/)(s)[0]?.attrs['data-st'] === 's-asks'
    && /asks its boss/.test(textOf(cls(/^live\b/)(s)[0])) && /^boss-a answers\./.test(textOf(cls(/^hint$/)(s)[0] || {})));
  s = await sheetOf([{ boss: 'boss-a', items: [{ id: 8, text: 'Parked: the phone', status: 'parked', status_on: 'boss-a', on: 'boss', column: 'todo', parked: true,
    assignee: { kind: 'boss', name: 'boss-a', running: true }, added: Math.floor(Date.now() / 1000) - 60, created: Math.floor(Date.now() / 1000) - 2 * 86400 }] }], "item('boss-a', 8)");
  const parkedLv = textOf(cls(/^live\b/)(s)[0] || {});
  check("a parked item: its block says no one is on it: " + parkedLv, /boss-aparkedadded 2d agoNowno one on it: boss-a has not taken it up$/.test(parkedLv.replace(/^[A-Z]+/, ''))
    && /parked/.test(textOf(s[0])) && s.some(n => walk(n, c => c.tag === 'button' && c.children[0] === 'Start').length));
  const parkedCard = drawnCards()[0];
  check('a parked card: its own line where Now goes, Start kept', textOf(cls(/^now parked$/)([parkedCard])[0] || {}) === 'Parkedboss-a has not taken it up'
    && !cls(/^now$/)([parkedCard]).length && walk(parkedCard, c => c.tag === 'button' && c.children[0] === 'Start').length === 1);
  // An item waiting on an ask (waits_on): its card's line and the ask's options; its sheet the ask's form, sent as the ask's answer
  const theAsk = { id: 8, text: 'Start the worker for #7 now?', status: 'decide', column: 'todo', assignee: { kind: 'you' }, needs_you: true, for: 7,
    options: ['Start now | a worker on #7 (Recommended)', 'Later'], added: Math.floor(Date.now() / 1000) - 60 };
  const waiting = { id: 7, text: 'Contract: a question', status: 'parked', status_on: 'boss-a', on: 'boss', column: 'todo', parked: true,
    assignee: { kind: 'boss', name: 'boss-a', running: true }, waits_on: { id: 8, text: theAsk.text, options: theAsk.options } };
  s = await sheetOf([{ boss: 'boss-a', items: [theAsk, waiting] }], "item('boss-a', 7)");
  const waitCard = drawnCards().find(c => walk(c, x => x.tag === 'a' && x.attrs.href === '#/item/boss-a/7').length);
  check('a waiting card: its line names the ask, its options under it', textOf(cls(/^now waits$/)([waitCard])[0] || {}) === 'Nowwaits on your answer to #8'
    && !cls(/^now parked$/)([waitCard]).length && walk(cls(/^quick$/)([waitCard])[0] || {}, c => c.tag === 'button').length === 2);
  const form = cls(/^waits$/)(s)[0];
  check('its sheet: the ask and its form, sent to the ask: ' + textOf(form || {}), /^#8 · Start the worker for #7 now\?/.test(textOf(form || {}))
    && walk(form, c => c.tag === 'button' && c.children[0] === 'Send answer to #8').length === 1);
  run("state.errors['boss-a/8'] = 'Refused: changed'");
  check('the ask\'s refusal shows on the item\'s sheet', /Refused: changed/.test(textOf(cls(/^waits$/)(run("item('boss-a', 7)"))[0] || {})));
  run("delete state.errors['boss-a/8']");
  s = await sheetOf([{ boss: 'boss-a', closed: true, items: [theAsk, waiting] }], "item('boss-a', 7)");
  check('a closed boss\'s item: no ask to answer on its sheet or card', !cls(/^waits$/)(s).length
    && !drawnCards().some(c => cls(/^now waits$/)([c]).length));
  s = await sheetOf([{ boss: 'boss-a', items: [theAsk, waiting] }], "item('boss-a', 7)");
  walk(cls(/^quick$/)([drawnCards().find(c => walk(c, x => x.tag === 'a' && x.attrs.href === '#/item/boss-a/7').length)])[0], c => c.tag === 'button')[1].on.click();
  check('a card option picks for the ask, opening the item', run("state.picks['boss-a/8']?.option") === 'Later' && ctx.location.hash === '#/item/boss-a/7');
  posts.length = 0;
  run("send(find('boss-a', 8).list, find('boss-a', 8).it)");
  await settle();
  check('sent from the item\'s sheet, it closes: ' + ctx.location.hash, ctx.location.hash === '#/');
  check('sent as the ask\'s answer: ' + JSON.stringify(posts), posts.length === 1 && posts[0][0] === '/v1/answer' && JSON.parse(posts[0][1]).id === 8
    && JSON.parse(posts[0][1]).option === 'Later' && JSON.parse(posts[0][1]).question === theAsk.text);
  s = await sheetOf([{ boss: 'boss-a', items: [{ id: 6, text: 'Release v0.83.0', status: 'working', status_on: 'boss-a', on: 'boss', column: 'progress', assignee: { kind: 'boss', name: 'boss-a' },
    doing: { text: 'waiting on CI for #285', at: Math.floor(Date.now() / 1000) } }] }], "item('boss-a', 6)");
  const bossLv = textOf(cls(/^live\b/)(s)[0] || {});
  check("a boss's own item: only its doing line: " + bossLv, /boss-adoingsince \d\d:\d\dNowwaiting on CI for #285$/.test(bossLv));
  s = await sheetOf([{ boss: 'boss-a', items: [{ id: 7, text: 'Mine', status: 'yours', column: 'todo', assignee: { kind: 'you' } }] }], "item('boss-a', 7)");
  check('your own item: no live block', !cls(/^live\b/)(s).length);

  const at = Math.floor(Date.now() / 1000) - 3600;
  const mailed = { id: 117, text: 'Send the March invoice reminder', on: 'vitay-mail', assignee: { kind: 'worker', name: 'vitay-mail' }, done_at: at, done_by: 'boss-vitay',
    result: 'Mail sent 12:40 to accounts@hartmann.example, Gmail id 19ab3f0c2e', details: draft, context: ['template: Mahnung 2'], link: 'https://mail.example/1' };
  const asked = { id: 21, text: 'Release now or after #285?', assignee: { kind: 'you' }, answer: 'After #285', done_at: at - 60, done_by: 'you' };
  s = await sheetOf([{ boss: 'boss-vitay', items: [], finished: [mailed, asked] }], "item('boss-vitay', 117, " + at + ')');
  const res = cls(/^live result$/)(s)[0], doneText = s.map(textOf).join('|');
  check('Done: what was done under the title, when and by whom: ' + textOf(res || {}), s.indexOf(res) === 2 && /What was done.*by boss-vitay.*Mail sent 12:40/.test(textOf(res)));
  check('Done: details and context too, Done in its head', /Draft ready, not sent/.test(doneText) && /template: Mahnung 2/.test(doneText) && /#117 ·\|?Done/.test(textOf(s[0])));
  check('Done: a worker\'s item does not reopen, said why', !reopenBtns(s).length && /only your own card reopens/.test(doneText));
  check('Done: the 24-hour limit said', /Done keeps an item 24 hours/.test(doneText) && /Ticked.*by boss-vitay/.test(doneText) && /Was onvitay-mail/.test(doneText));
  s = await sheetOf([{ boss: 'boss-vitay', items: [], finished: [mailed, asked] }], "item('boss-vitay', 21, " + (at - 60) + ')');
  check('Done: your ask shows your answer and offers Reopen', /You answeredAfter #285/.test(s.map(textOf).join('')) && reopenBtns(s).length === 1);
  const settled = { id: 34, text: 'Re-run CI on #301?', assignee: { kind: 'you' }, answer: 'Re-run', done_at: at, done_by: 'manager',
    options: ['Re-run (Recommended)', 'Look first | a worker reads the log'],
    decided: { by: 'manager', pick: 'Re-run (Recommended)', over: ['Look first | a worker reads the log'], why: 'known flake', at } };
  mayRate = false;
  s = await sheetOf([{ boss: 'boss-a', items: [], finished: [settled] }], "item('boss-a', 34, " + at + ')');
  check('Done: without may_rate, Overrule controls are hidden and Reopen is not shown instead',
    cls(/^opt$/)(s).length === 0 && !reopenBtns(s).length && !/Overrule with/.test(s.map(textOf).join('')));
  mayRate = true;
  s = await sheetOf([{ boss: 'boss-a', items: [], finished: [settled] }], "item('boss-a', 34, " + at + ')');
  const dec = cls(/^live decided$/)(s)[0], overs = cls(/^opt$/)(s);
  check('Done: an ask decided for you: who and when, the pick over the others and why, not "You answered": ' + textOf(dec || {}),
    /^Decided for youtoday \d\d:\d\d · by managerPickedRe-run ★ recommendedOverLook firstWhyknown flake$/.test(textOf(dec || {})) && !/You answered/.test(s.map(textOf).join('')));
  check('Done: each other option an Overrule, in Reopen\'s place', overs.length === 1 && textOf(overs[0]) === 'Look firsta worker reads the log' && !reopenBtns(s).length
    && /Overrule with/.test(s.map(textOf).join('')) && /One tap: reopens #34 with this pick and tells boss-a\./.test(s.map(textOf).join('')));
  posts.length = 0;
  overs[0].on.click({ currentTarget: {} });
  await settle();
  check('Overrule sends the option as stored: ' + JSON.stringify(posts), posts.length === 1 && posts[0][0] === '/v1/overrule'
    && posts[0][1] === JSON.stringify({ boss: 'boss-a', id: 34, text: 'Re-run CI on #301?', option: 'Look first | a worker reads the log' }));
  mayRate = false;
  s = await sheetOf([{ boss: 'boss-a', items: [], finished: [settled] }], "item('boss-a', 34, " + at + ')');
  check('Done: revoking may_rate hides Overrule controls on update', cls(/^opt$/)(s).length === 0 && !reopenBtns(s).length);
  const card34 = run("doneRow(findDone('boss-a', 34, " + at + '))');
  check('Done card: "decided for you: manager" on a line of its own', /has-dec/.test(card34.className) && cls(/^tag dec$/)([card34]).map(textOf).join() === 'decided for you: manager');
  const devTicked = { id: 213, text: 'Check v0.83.0 on the iPad', assignee: { kind: 'you' }, done_at: at, done_by: 'dev', result: 'closed by dev: v0.93.0 replaced v0.83.0 (#310)' };
  const card213 = run("doneRow({ list: { boss: 'boss-a', items: [] }, it: " + JSON.stringify(devTicked) + ' })');
  check('Done card: dev\'s rule on the line of "decided for you"', /has-dec/.test(card213.className) && cls(/^tag dec$/)([card213]).map(textOf).join() === 'closed by dev: v0.93.0 replaced v0.83.0 (#310)');
  // A bot's close: its badge (text, never markup) and reason on the row; on the sheet who and why, and Reopen though the
  // card was a worker's, a desktop app list's too; none once the server says it no longer reopens
  const evil = '<img src=x onerror=alert(1)>' + 'x'.repeat(12);
  const botClosed = { id: 214, text: 'Old task', on: 'dev-x', assignee: { kind: 'worker', name: 'dev-x' }, done_at: at, done_by: 'bot:' + evil,
    result: 'stale: merged in #438', closed_by: { kind: 'bot', name: evil }, reopenable: true };
  const card214 = run("doneRow({ list: { boss: 'boss-a', items: [] }, it: " + JSON.stringify(botClosed) + ' })');
  const badge214 = cls(/^tag origin$/)([card214]);
  check('Done card: a bot\'s close badged as text, its reason on a line of its own', /has-dec/.test(card214.className) && badge214.length === 1
    && badge214[0].children.length === 1 && badge214[0].children[0] === 'closed by bot · ' + evil && cls(/^tag dec$/)([card214]).map(textOf).join() === 'stale: merged in #438'
    && card214.attrs['aria-label'].includes('closed by bot · ' + evil));
  for (const boss of ['boss-a', 'local_1']) {
    s = await sheetOf([{ boss, items: [], finished: [botClosed] }], "item('" + boss + "', 214, " + at + ')');
    const t214 = s.map(textOf).join('|');
    check(boss + ': Done sheet: a bot\'s close says who and why, Reopen offered: ' + t214, /closed by bot · <img/.test(t214) && /Why it was closed.*by bot · <img.*stale: merged in #438/.test(t214)
      && !/bot:</.test(t214) && reopenBtns(s).length === 1 && /Reopen undoes bot · <img[^|]*'s close/.test(t214));
  }
  posts.length = 0;
  reopenBtns(s)[0].on.click({ currentTarget: {} });
  await settle();
  check('Reopen of a bot\'s close calls reopen: ' + JSON.stringify(posts), posts.length === 1 && posts[0][0] === '/v1/reopen'
    && posts[0][1] === JSON.stringify({ boss: 'local_1', id: 214, text: 'Old task' }));
  s = await sheetOf([{ boss: 'boss-a', items: [], finished: [{ ...botClosed, done_at: at - 86400, reopenable: false }] }], "item('boss-a', 214, " + (at - 86400) + ')');
  check('Done: a bot\'s close past a day: no Reopen', !reopenBtns(s).length);
  const old = { ...settled, done_at: at - 86400 };
  s = await sheetOf([{ boss: 'boss-a', items: [], finished: [old] }], "item('boss-a', 34, " + (at - 86400) + ')');
  check('Done: past a day no Overrule, Reopen as before', !cls(/^opt$/)(s).length && reopenBtns(s).length === 1);
  const oldDec = textOf(cls(/^live decided$/)(s)[0] || {});
  check('Done: decided on another day, said with its date: ' + oldDec, /^Decided for you\w{3},? \d{1,2} \w{3,4} \d\d:\d\d · by manager/.test(oldDec));
  s = await sheetOf([{ boss: 'boss-a', closed: true, items: [], finished: [settled] }], "item('boss-a', 34, " + at + ')');
  check('Done: a closed boss\'s: no Overrule (no one to tell)', !cls(/^opt$/)(s).length && /Decided for you/.test(s.map(textOf).join('')));
  const own = { ...asked, id: 22 };
  check('Done card: your own pick has no label', !cls(/dec/)([run("doneRow({ list: { boss: 'boss-a', items: [] }, it: " + JSON.stringify(own) + ' })')]).length);
  const t2 = at - 7200;
  s = await sheetOf([{ boss: 'boss-a', items: [{ id: 9, text: 'Just ticked', done: true, assignee: { kind: 'you' } }],
    finished: [{ id: 5, text: 'Newer five', assignee: { kind: 'you' }, done_at: at }, { id: 5, text: 'Older five', assignee: { kind: 'you' }, done_at: t2 }] }], "item('boss-a', 5, " + t2 + ')');
  check('Done: two with one number: its tick time picks the older', /Older five/.test(s.map(textOf).join('')) && !/Newer five/.test(s.map(textOf).join('')));
  check('Done: and the newer', /Newer five/.test(run("item('boss-a', 5, " + at + ')').map(textOf).join('')));
  check('Done: one ticked moments ago (no time yet) has a hash without one', run("doneHash('boss-a', { id: 9 })") === '#/done/boss-a/9');
  ctx.location.hash = '#/done/boss-a/9';
  check('its route has at 0', run('route()').at === 0);
  check('and its sheet draws it, not gone', /Just ticked/.test(run("item('boss-a', 9, 0)").map(textOf).join('')) && !/no longer on the board/.test(run("item('boss-a', 9, 0)").map(textOf).join('')));
  ctx.location.hash = '#/';
  s = await sheetOf([{ boss: 'boss-vitay', items: [], finished: [mailed, asked] }], "item('boss-vitay', 117, " + at + ')');
  check('Done: one gone from the board says so', /no longer on the board/.test(run("item('boss-vitay', 117, 5)").map(textOf).join('')));

  // A Done card opens its sheet: its link's hash routes to it, the sheet draws it, Reopen calls reopen
  media.matches = true;
  await sheetOf([{ boss: 'boss-vitay', items: [], finished: [mailed, asked] }], 'render()');
  const doneLink = drawnCards().filter(c => /\bdone\b/.test(c.className)).flatMap(c => walk(c, x => x.tag === 'a')).find(a => /\/117\//.test(a.attrs.href));
  check('a Done card links to its sheet: ' + doneLink?.attrs.href, doneLink?.attrs.href === '#/done/boss-vitay/117/' + at && doneLink.attrs['data-f'] === doneLink.attrs.href);
  ctx.location.hash = doneLink.attrs.href;
  check('its route is the item sheet, with when it was ticked', JSON.stringify(run('route()')) === JSON.stringify({ name: 'item', boss: 'boss-vitay', id: 117, at }));
  run('render()');
  check('the sheet opens on it', els.sheet.classList.contains('on') && /What was done/.test(textOf(els.sheet)));
  lists = [{ boss: 'boss-vitay', items: [{ id: 3, text: 'Something new', status: 'yours', column: 'todo', assignee: { kind: 'you' } }], finished: [mailed, asked] }];
  tag = 'D' + Math.random();
  es().on.board({ data: 'W/"' + tag + 'v2"' });
  await settle();
  check('a board change keeps the Done sheet open', ctx.location.hash === doneLink.attrs.href && /What was done/.test(textOf(els.sheet)));
  ctx.location.hash = '#/done/boss-vitay/21/' + (at - 60);
  run('render()');
  run("state.errors[doneKey('boss-vitay', 21)] = 'item 21 is open again'; sheet(route())");
  check('a refused Reopen shows why on the Done sheet', /item 21 is open again/.test(textOf(els.sheet)));
  ctx.location.hash = '#/';
  run('state.errors = {}; render()');

  // A Done row's link is held as an option is: a redraw between a press on it and its release keeps it drawn
  ctx.location.hash = '#/';
  lists = [{ boss: 'boss-a', items: [], finished: [{ id: 30, text: 'Sent it', assignee: { kind: 'you' }, done_at: 1000 }] }];
  tag = 'DH';
  es().on.board({ data: 'W/"DHv2"' });
  await settle();
  const doneA = () => walk(els.view, n => n.attrs?.href === '#/done/boss-a/30/1000')[0];
  const link = doneA();
  fire('pointerdown');
  lists = [{ boss: 'boss-a', items: [{ id: 31, text: 'New', status: 'yours', column: 'todo', assignee: { kind: 'you' } }], finished: lists[0].finished }];
  tag = 'DI';
  es().on.board({ data: 'W/"DIv2"' });
  await settle();
  check('a redraw between a press on a Done row and its release keeps the row drawn', !!link && doneA() === link);
  fire('pointerup');
  fire('click');
  await past('RELEASE_MS');
  check('… and the board redraws after its click', doneA() !== link && walk(els.view, n => n.attrs?.href === '#/item/boss-a/31').length === 1);

  // A group of projects: a chip for it and its projects' after it, a rule apart; on the phone an optgroup; cards say both
  ctx.location.hash = '#/';
  const item = (id, text) => ({ id, text, status: 'yours', column: 'todo', assignee: { kind: 'you' } });
  run(`state.board = { project_colours: { 'shop-agent-platform': pc.x, 'shop-agent-business': pc.x, dev: pc.a },
    project_groups: { 'shop-agent-platform': 'shop-agent', 'shop-agent-business': 'shop-agent' },
    lists: [{ boss: 'boss-shop-agent-platform', items: [${JSON.stringify(item(1, 'Cart'))}] }, { boss: 'boss-dev', items: [${JSON.stringify(item(2, 'Board'))}] },
      { boss: 'boss-shop-agent-business', items: [${JSON.stringify(item(3, 'Prices'))}] }] }; state.filter = { project: '', who: [], needs: false }`);
  media.matches = true;
  const seg = run('board()').flatMap(n => walk(n, c => c.className === 'seg'))[0];
  const segText = (seg?.children || []).map(c => c.className === 'gsep' ? '|' : (c.className ? c.className + ':' : '') + textOf(c));
  check('wide: the group\'s chip, its projects after it: ' + JSON.stringify(segText), JSON.stringify(segText) === JSON.stringify(['All', 'dev', '|', 'shop-agent', 'sp:business', 'sp:platform']));
  check('a plain project chip has no null class', seg.children[1].className === '');
  run(`state.board.lists.push({ boss: 'boss-shop-agent', items: [${JSON.stringify(item(4, 'Same name'))}] })`);
  const sameNamedChips = run('board()').flatMap(n => walk(n, c => ['project:shop-agent', 'project:shop-agent:'].includes(c.attrs?.['data-f'])));
  check('wide: a group and a project with the same name have distinct chips', JSON.stringify(sameNamedChips.map(textOf)) === JSON.stringify(['shop-agent', 'All of shop-agent']));
  media.matches = false;
  const sameNamedOption = run('board()').flatMap(n => walk(n, c => c.tag === 'option' && c.attrs.value === 'shop-agent:')).map(textOf);
  check('phone: that group\'s choice: ' + sameNamedOption, sameNamedOption.join() === 'All of shop-agent');
  media.matches = true;
  run('state.board.lists.pop()');
  const groupDot = walk(seg?.children[3], c => c.className === 'pdot')[0];
  check('wide: the group\'s dot in its colour', groupDot?.style['--hl'] === pc.x.light);
  const cart = run('board()').flatMap(n => walk(n, c => /^card\b/.test(c.className || ''))).find(c => /Cart/.test(textOf(c)));
  check('a grouped card names its group, then its project', JSON.stringify(walk(cart, c => ['pn', 'pj'].includes(c.className)).map(textOf)) === JSON.stringify(['shop-agent', 'platform']));
  run("state.filter.project = 'shop-agent:'");
  check('the group\'s chip shows its projects\' cards', JSON.stringify(run('board()').flatMap(n => walk(n, c => /^card\b/.test(c.className || ''))).map(c => textOf(c).match(/Cart|Board|Prices/)?.[0]).sort()) === JSON.stringify(['Cart', 'Prices']));
  media.matches = false;
  const select = run('board()').flatMap(n => walk(n, c => c.tag === 'select'))[0];
  const opts = (select?.children || []).map(c => c.tag === 'optgroup' ? [c.attrs.label, c.children.map(o => textOf(o) + (o.attrs.selected === '' ? '*' : ''))] : textOf(c));
  check('phone: the group an optgroup, its whole first: ' + JSON.stringify(opts), JSON.stringify(opts) === JSON.stringify(['All projects', 'dev', ['shop-agent', ['All of shop-agent*', 'business', 'platform']]]));
  run("state.filter.project = 'shop-agent:'; delete state.board.project_groups; board()");
  check('the group gone (an older server, or no group left): its filter goes', run('state.filter.project') === '');
  run("state.board.groups_error = 'project groups not read: bad toml'");
  check('groups not read: why, first', textOf(run('board()')[0]) === 'project groups not read: bad toml');
  run("delete state.board.groups_error");
  run("state.board.project_groups = Object.create({ dev: 'inherited' }); board()");
  check('a group only by the board\'s own key', run("cards(state.board).every(x => x.group === '')"));
  run(`state.board.project_groups = { 'shop-agent-platform': 'shop-agent' }; state.board.lists[0].finished = [{ id: 9, text: 'Shipped', done_at: 1, assignee: { kind: 'you' } }]`);
  const doneLabel = run('board()').flatMap(n => walk(n, c => /^card done/.test(c.className || '')))[0]?.attrs['aria-label'] || '';
  check('a finished card names its group, then its project: ' + doneLabel, doneLabel.startsWith('shop-agent / platform #9'));
  run("state.filter = { project: '', who: [], needs: false }");

  // Progress bars use CSSOM --pct (CSP-safe, no inline style attr) for 0%, partial and 100%
  const tNow = Math.floor(Date.now() / 1000);
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a', items: [
    { id: 1, text: 'Zero', status: 'working', column: 'progress', on: 'w0', session: { id: 'w0', name: 'w0' }, assignee: { kind: 'worker', name: 'w0', running: true }, progress: { now: 'start', of: [0, 10], at: ${tNow - 60} } },
    { id: 2, text: 'Partial', status: 'working', column: 'progress', on: 'w1', session: { id: 'w1', name: 'w1' }, assignee: { kind: 'worker', name: 'w1', running: true }, now: 'Edit file', progress: { now: 'Planning', of: [4, 12], at: ${tNow - 60} } },
    { id: 3, text: 'Full', status: 'working', column: 'progress', on: 'w2', session: { id: 'w2', name: 'w2' }, assignee: { kind: 'worker', name: 'w2', running: true }, progress: { now: 'done', of: [12, 12], at: ${tNow - 60} } },
  ] }] }; state.filter = { project: '', who: [], needs: false }`);
  const bars = run('board()').flatMap(n => walk(n, c => c.className === 'bar')).map(b => b.children[0]);
  check('progress bar uses CSSOM --pct and no inline style attr (0%, 33%, 100%): ' + JSON.stringify(bars.map(b => [b?.attrs?.style, b?.style?.['--pct']])),
    bars.length === 3 && bars.every(b => !b.attrs.style) && JSON.stringify(bars.map(b => b.style['--pct'])) === JSON.stringify(['0%', '33%', '100%']));

  // Open sheet refreshes live block on progress expiry (>600s) while keeping typed answer intact
  run(`state.board.lists[0].items.push({ id: 4, text: 'With ask', status: 'working', column: 'progress', on: 'w4', session: { id: 'w4', name: 'w4' }, assignee: { kind: 'worker', name: 'w4', running: true }, now: 'Edit file', progress: { now: 'Planning', of: [4, 12], at: ${tNow - 60} }, waits_on: { id: 5 } },
    { id: 5, text: 'Ship it?', status: 'decide', column: 'todo', options: ['Yes | go', 'No | stop'], assignee: { kind: 'you' }, needs_you: true })`);
  ctx.location.hash = '#/item/boss-a/4';
  run('state.sheetSig = ""; sheet(route())');
  const liveBefore = walk(els.sheet, c => c.className === 'live')[0];
  const barInSheet = walk(liveBefore, c => c.className === 'bar')[0]?.children[0];
  check('sheet progress bar uses CSSOM --pct with no style attr', !!barInSheet && !barInSheet.attrs.style && barInSheet.style['--pct'] === '33%');
  check('sheet shows fresh progress Now before expiry', textOf(liveBefore).includes('Planning'));
  const textareaBefore = walk(els.sheet, c => c.tag === 'textarea')[0];
  run(`state.picks[key('boss-a', 5)].text = 'my draft answer'`);
  textareaBefore.value = 'my draft answer';
  // Advance Date.now by 601 seconds and call sheet(route()) with the exact same item
  const origDateNow = ctx.Date.now;
  ctx.Date.now = () => origDateNow() + 601 * 1000;
  run('sheet(route())');
  ctx.Date.now = origDateNow;
  const liveAfter = walk(els.sheet, c => c.className === 'live')[0];
  const textareaAfter = walk(els.sheet, c => c.tag === 'textarea')[0];
  check('sheet live block switches to tool call on expiry: ' + textOf(liveAfter), textOf(liveAfter).includes('Edit file'));
  check('sheet expiry preserves answer textarea element and text', textareaAfter === textareaBefore && textareaAfter.value === 'my draft answer');
  ctx.location.hash = '#/';
  run('sheet(route())');

  // Reused batch IDs distinguish old finished batch from new open batch, and old topic From links to finished batch
  const tUpd = tNow - 3600, tEdit = tNow - 60;
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a',
    items: [
      { id: 1, key: 'k-new', text: 'New batch #1', status: 'yours', column: 'todo', assignee: { kind: 'you' } },
      { id: 2, text: 'New topic', status: 'yours', column: 'todo', assignee: { kind: 'you' }, from: 1, from_key: 'k-new', updated_from: 1, updated_from_key: 'k-new', updated_at: ${tUpd}, added: ${tEdit}, created: ${tUpd - 7200} },
    ],
    finished: [
      { id: 1, key: 'k-old', text: 'Old batch #1', done_at: ${tNow - 120}, assignee: { kind: 'you' } },
      { id: 2, text: 'Old topic', done_at: ${tNow - 100}, assignee: { kind: 'you' }, from: 1, from_key: 'k-old' },
    ]
  }] }; state.filter = { project: '', who: [], needs: false }`);
  // Card & sheet use updated_at (not later ordinary edit added)
  const updTag = run('board()').flatMap(n => walk(n, c => c.className === 'tag-upd'))[0];
  const wantUpdTime = run(`when(${tUpd}).replace(/^today /, '')`);
  check('card updated tag uses updated_at, not later edit added: ' + textOf(updTag), textOf(updTag).includes(wantUpdTime));
  // New open batch #1 sheet shows ONLY New topic, not Old topic
  ctx.location.hash = '#/item/boss-a/1';
  run('state.sheetSig = ""; sheet(route())');
  const newTopicsTxt = textOf(walk(els.sheet, c => c.className === 'topics-box')[0]);
  check('new batch sheet lists only new topic: ' + newTopicsTxt, newTopicsTxt.includes('New topic') && !newTopicsTxt.includes('Old topic'));
  // Old finished batch #1 sheet shows ONLY Old topic, not New topic
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 120) + '/k-old';
  run('state.sheetSig = ""; sheet(route())');
  const oldTopicsTxt = textOf(walk(els.sheet, c => c.className === 'topics-box')[0]);
  check('old finished batch sheet lists only old topic: ' + oldTopicsTxt, oldTopicsTxt.includes('Old topic') && !oldTopicsTxt.includes('New topic'));
  // Old finished topic #2 From link points to finished old batch #/done/boss-a/1/<done_at>/k-old, NOT open #/item/boss-a/1
  ctx.location.hash = '#/done/boss-a/2/' + (tNow - 100);
  run('state.sheetSig = ""; sheet(route())');
  const fromLink = walk(els.sheet, c => c.tag === 'a' && textOf(c) === '#1')[0];
  check('old topic From link points to finished old batch with key: ' + fromLink?.attrs?.href, fromLink?.attrs?.href === '#/done/boss-a/1/' + (tNow - 120) + '/k-old');

  // Two finished batches with identical (id, done_at) and distinct keys resolve to the exact batch via key in Done URL
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a',
    items: [
      { id: 2, text: 'Moved topic', status: 'yours', column: 'todo', assignee: { kind: 'you' }, from: 1, from_key: 'k-src' },
    ],
    finished: [
      { id: 1, key: 'k-dst', text: 'Destination batch', done_at: ${tNow - 50}, assignee: { kind: 'you' } },
      { id: 1, key: 'k-src', text: 'Source batch', done_at: ${tNow - 50}, assignee: { kind: 'you' } },
    ]
  }] }; state.filter = { project: '', who: [], needs: false }`);
  ctx.location.hash = '#/item/boss-a/2';
  run('state.sheetSig = ""; sheet(route())');
  const movedFromHref = walk(els.sheet, c => c.tag === 'a' && textOf(c) === '#1')[0]?.attrs?.href;
  check('moved topic From link carries k-src: ' + movedFromHref, movedFromHref === '#/done/boss-a/1/' + (tNow - 50) + '/k-src');
  ctx.location.hash = movedFromHref;
  run('state.sheetSig = ""; sheet(route())');
  check('following moved topic From link opens Source batch, not Destination batch: ' + textOf(els.sheet), textOf(els.sheet).includes('Source batch') && !textOf(els.sheet).includes('Destination batch'));

  // Legacy number-only provenance (no keys) on reused ID #1: new unkeyed #1 does not inherit old topic, and old topic From links to finished old #1
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a',
    items: [
      { id: 1, text: 'New unkeyed batch', status: 'yours', column: 'todo', assignee: { kind: 'you' } },
    ],
    finished: [
      { id: 1, text: 'Old unkeyed batch', done_at: ${tNow - 200}, assignee: { kind: 'you' } },
      { id: 2, text: 'Old unkeyed topic', done_at: ${tNow - 190}, assignee: { kind: 'you' }, from: 1 },
    ]
  }] }; state.filter = { project: '', who: [], needs: false }`);
  ctx.location.hash = '#/item/boss-a/1';
  run('state.sheetSig = ""; sheet(route())');
  check('legacy new unkeyed #1 sheet has no topics-box', walk(els.sheet, c => c.className === 'topics-box').length === 0);
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 200);
  run('state.sheetSig = ""; sheet(route())');
  check('legacy finished batch #1 sheet lists Old unkeyed topic', textOf(walk(els.sheet, c => c.className === 'topics-box')[0]).includes('Old unkeyed topic'));
  ctx.location.hash = '#/done/boss-a/2/' + (tNow - 190);
  run('state.sheetSig = ""; sheet(route())');
  const legacyFromHref = walk(els.sheet, c => c.tag === 'a' && textOf(c) === '#1')[0]?.attrs?.href;
  check('legacy finished topic From link points to finished old batch: ' + legacyFromHref, legacyFromHref === '#/done/boss-a/1/' + (tNow - 200));

  // Once the reused legacy batch #1 is itself ticked (newest first), old topic stays on old batch #1, not the newer ticked batch #1
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a',
    items: [],
    finished: [
      { id: 1, text: 'Newer ticked batch', done_at: ${tNow - 50}, assignee: { kind: 'you' } },
      { id: 2, text: 'Old unkeyed topic', done_at: ${tNow - 190}, assignee: { kind: 'you' }, from: 1 },
      { id: 1, text: 'Old unkeyed batch', done_at: ${tNow - 200}, assignee: { kind: 'you' } },
    ]
  }] }; state.filter = { project: '', who: [], needs: false }`);
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 50);
  run('state.sheetSig = ""; sheet(route())');
  check('ticked reused legacy batch #1 sheet has no topics-box', walk(els.sheet, c => c.className === 'topics-box').length === 0);
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 200);
  run('state.sheetSig = ""; sheet(route())');
  check('old finished legacy batch #1 sheet keeps Old unkeyed topic', textOf(walk(els.sheet, c => c.className === 'topics-box')[0]).includes('Old unkeyed topic'));
  ctx.location.hash = '#/done/boss-a/2/' + (tNow - 190);
  run('state.sheetSig = ""; sheet(route())');
  const tickedLegacyFromHref = walk(els.sheet, c => c.tag === 'a' && textOf(c) === '#1')[0]?.attrs?.href;
  check('old topic From link still points to old batch after newer #1 ticks: ' + tickedLegacyFromHref, tickedLegacyFromHref === '#/done/boss-a/1/' + (tNow - 200));

  // Ticking and archiving a newer legacy batch #1 keeps its own open topic on the newer batch, not the older #1
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a',
    items: [
      { id: 2, text: 'Replacement open topic', status: 'yours', column: 'todo', assignee: { kind: 'you' }, from: 1, created: ${tNow - 125}, added: ${tNow - 125} },
    ],
    finished: [
      { id: 1, text: 'Replacement batch', done_at: ${tNow - 100}, assignee: { kind: 'you' } },
      { id: 3, text: 'Old topic', done_at: ${tNow - 190}, assignee: { kind: 'you' }, from: 1 },
      { id: 1, text: 'Old batch', done_at: ${tNow - 200}, assignee: { kind: 'you' } },
    ]
  }] }; state.filter = { project: '', who: [], needs: false }`);
  ctx.location.hash = '#/item/boss-a/2';
  run('state.sheetSig = ""; sheet(route())');
  const replTopicFromHref = walk(els.sheet, c => c.tag === 'a' && textOf(c) === '#1')[0]?.attrs?.href;
  check('replacement open topic From link points to archived replacement batch: ' + replTopicFromHref, replTopicFromHref === '#/done/boss-a/1/' + (tNow - 100));
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 100);
  run('state.sheetSig = ""; sheet(route())');
  const replTopicsTxt = textOf(walk(els.sheet, c => c.className === 'topics-box')[0]);
  check('archived replacement batch sheet lists only its own open topic: ' + replTopicsTxt, replTopicsTxt.includes('Replacement open topic') && !replTopicsTxt.includes('Old topic'));
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 200);
  run('state.sheetSig = ""; sheet(route())');
  const oldBatchTopicsTxt = textOf(walk(els.sheet, c => c.className === 'topics-box')[0]);
  check('old batch sheet lists only Old topic, not Replacement open topic: ' + oldBatchTopicsTxt, oldBatchTopicsTxt.includes('Old topic') && !oldBatchTopicsTxt.includes('Replacement open topic'));

  // Reopened legacy topic updated from old #1 (added advanced on reopen, no updated_at) keeps Updated link on old #1
  run(`state.board = { version: 'v1', project_colours: { a: pc.a }, lists: [{ boss: 'boss-a',
    items: [
      { id: 2, text: 'Reopened legacy topic', status: 'yours', column: 'todo', assignee: { kind: 'you' }, updated_from: 1, created: ${tNow - 220}, added: ${tNow - 125} },
    ],
    finished: [
      { id: 1, text: 'Replacement batch', done_at: ${tNow - 100}, assignee: { kind: 'you' } },
      { id: 1, text: 'Old batch', done_at: ${tNow - 200}, assignee: { kind: 'you' } },
    ]
  }] }; state.filter = { project: '', who: [], needs: false }`);
  ctx.location.hash = '#/item/boss-a/2';
  run('state.sheetSig = ""; sheet(route())');
  const reopenedUpdHref = walk(els.sheet, c => c.tag === 'a' && textOf(c) === '#1')[0]?.attrs?.href;
  check('reopened legacy topic Updated link stays on old batch: ' + reopenedUpdHref, reopenedUpdHref === '#/done/boss-a/1/' + (tNow - 200));
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 100);
  run('state.sheetSig = ""; sheet(route())');
  check('replacement batch sheet does not list reopened legacy topic', walk(els.sheet, c => c.className === 'topics-box').length === 0);
  ctx.location.hash = '#/done/boss-a/1/' + (tNow - 200);
  run('state.sheetSig = ""; sheet(route())');
  check('old batch sheet keeps reopened legacy topic', textOf(walk(els.sheet, c => c.className === 'topics-box')[0]).includes('Reopened legacy topic'));
  ctx.location.hash = '#/';
  run('sheet(route())');

  // The foot's callouts and toasts leave after FLASH_MS: wait it out, so the timer fires in the test, not after it
  await past('FLASH_MS');
  check('a callout and a toast leave the foot after FLASH_MS', !ctx.document.body.children.some(c => c.className === 'refuse' || c.className === 'toast'));
  lists = null;
  process.exit(0);
})().catch(e => { console.log('threw: ' + e.stack); process.exit(0); });
