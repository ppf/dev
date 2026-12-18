package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/todo"
)

// runModel runs cases after model.js in node; each line they print is a failed check.
func runModel(t *testing.T, cases string) {
	t.Helper()
	src, err := static.ReadFile("static/model.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node(t), "-e", string(src)+cases).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

// The board's lists as /v1/board gives them for each row of the placement table (todo.Owner.place), one card each.
const rows = `
const now = 1700000000 * 1000, t = 1700000000;
const live = { boss: 'boss-dev' }, closed = { boss: 'boss-shop', closed: true };
const you = { kind: 'you' }, boss = { kind: 'boss', name: 'boss-dev', running: true }, shut = { kind: 'boss', name: 'boss-shop' };
const worker = (name, running = true) => ({ kind: 'worker', name, running });
const row = (name, list, it) => ({ name, list, it: { id: 1, text: name, added: t - 60, ...it } });
const ROWS = [
  row('0 ticked', live, { done: true, column: 'done', assignee: you }),
  row('1 started', live, { status: 'starting', started: { at: t, to: 'boss-dev' }, column: 'progress', assignee: boss }),
  row('1 start late', live, { status: 'starting', started: { at: t - 900, to: 'boss-dev' }, start_late: true, column: 'progress', assignee: boss, needs_you: true }),
  row('2a closed, PR moved', closed, { status: 'check', check: { kind: 'merged', pr: 18, since: t - 120 }, column: 'review', assignee: you, needs_you: true }),
  row('2b closed, own', closed, { status: 'boss closed', column: 'todo', assignee: you }),
  row('2c closed, on a session', closed, { status: 'boss closed', on: 'shop-fix', session: { name: 'shop-fix' }, column: 'todo', assignee: shut }),
  row('2d closed, on a person', closed, { status: 'boss closed', on: 'Carl', column: 'waiting', assignee: shut, waiting_for: 'Carl' }),
  row('3a ask', live, { status: 'decide', options: ['Yes', 'No'], column: 'todo', assignee: you, needs_you: true }),
  row('3b own, doing', live, { status: 'yours', doing: { text: 'sending the cert', at: t }, column: 'progress', assignee: you }),
  row('3c own, PR moved', live, { status: 'check', check: { kind: 'approved', pr: 243, since: t - 60 }, column: 'review', assignee: you, needs_you: true }),
  row('3d own', live, { status: 'yours', column: 'todo', assignee: you }),
  row('4a boss, PR moved', live, { status: 'check', on: 'boss', check: { kind: 'merged', pr: 7 }, column: 'review', assignee: boss }),
  row('4b boss, doing', live, { status: 'working', on: 'boss', doing: { text: 'writing notes', at: t }, column: 'progress', assignee: boss }),
  row('4c boss', live, { status: 'parked', on: 'boss', column: 'todo', assignee: boss, parked: true }),
  row('5a unread, session', live, { on: 'dev-x', session: { name: 'dev-x' }, column: 'progress', assignee: worker('dev-x', false) }),
  row('5b unread, no session', live, { on: 'Carl', column: 'waiting', assignee: { ...boss, running: false }, waiting_for: 'Carl' }),
  row('6 gone', live, { status: 'gone', on: 'dev-ios', session: { name: 'dev-ios' }, column: 'todo', assignee: boss }),
  row('7 blocked', live, { status: 'blocked', on: 'dev-pop', session: { name: 'dev-pop' }, column: 'progress', assignee: worker('dev-pop'), needs_you: true }),
  row('7 asks its boss', live, { status: 'asks', on: 'dev-ask', session: { name: 'dev-ask' }, now: 'A or B?', column: 'progress', assignee: worker('dev-ask') }),
  row('8 PR moved', live, { status: 'check', on: 'dev-y', check: { kind: 'changes requested', pr: 9 }, column: 'review', assignee: worker('dev-y') }),
  row('9 on a person', live, { status: 'waiting', on: 'Carl', column: 'waiting', assignee: boss, waiting_for: 'Carl' }),
  row('10a working', live, { status: 'working', on: 'dev-web', now: 'Edit app.js', column: 'progress', assignee: worker('dev-web') }),
  row('10b planned wait', live, { status: 'waiting', on: 'dev-api', column: 'waiting', assignee: worker('dev-api') }),
  row('10c idle, PR open', live, { status: 'idle', on: 'dev-ssl', pr_state: 'open', column: 'review', assignee: worker('dev-ssl') }),
  row('10d idle', live, { status: 'idle', on: 'dev-ssl', column: 'progress', assignee: worker('dev-ssl') }),
];
const card = name => { const r = ROWS.find(r => r.name === name); return { list: r.list, it: r.it, done: !!r.it.done }; };
const say = (name, got, want) => { if (JSON.stringify(got) !== JSON.stringify(want)) console.log(name + ': ' + JSON.stringify(got) + ', want ' + JSON.stringify(want)); };
`

// Each row of the placement table lands in its column, with its assignee and marks.
func TestModelRows(t *testing.T) {
	runModel(t, rows+`
const WANT = {
  '0 ticked': ['done', ME, null, '', [], '', false],
  '1 started': ['progress', 'boss-dev', ['starting · boss-dev', 'blue'], '', [], '', false],
  '1 start late': ['progress', 'boss-dev', ['start not picked up', 'red'], '', [], '', true],
  '2a closed, PR moved': ['review', ME, ['PR #18 merged 2m', 'green'], '', [['needs you', 'red'], ['boss closed', '']], '', true],
  '2b closed, own': ['todo', ME, null, '', [['boss closed', '']], '', false],
  '2c closed, on a session': ['todo', 'boss-shop', null, '', [['boss closed', '']], '', false],
  '2d closed, on a person': ['waiting', 'boss-shop', null, '', [['waiting for Carl · no one follows up', 'amber'], ['boss closed', '']], '', false],
  '3a ask': ['todo', ME, null, '', [['decide', 'red']], '', true],
  '3b own, doing': ['progress', ME, null, '', [], 'sending the cert', false],
  '3c own, PR moved': ['review', ME, ['PR #243 approved 1m', 'green'], '', [['needs you', 'red']], '', true],
  '3d own': ['todo', ME, null, '', [], '', false],
  '4a boss, PR moved': ['review', 'boss-dev', ['PR #7 merged', 'green'], '', [], '', false],
  '4b boss, doing': ['progress', 'boss-dev', null, '', [], 'writing notes', false],
  '4c boss': ['todo', 'boss-dev', null, '', [], '', false],
  '5a unread, session': ['progress', 'dev-x', null, '?', [], '', false],
  '5b unread, no session': ['waiting', 'boss-dev', null, '?', [['waiting for Carl', 'amber']], '', false],
  '6 gone': ['todo', 'boss-dev', ['worker dev-ios gone', 'soft-red'], '', [], '', false],
  '7 blocked': ['progress', 'dev-pop', ['blocked · needs you', 'red'], '', [], '', true],
  '7 asks its boss': ['progress', 'dev-ask', null, '', [['asks its boss', 'amber']], 'A or B?', false],
  '8 PR moved': ['review', 'dev-y', ['PR #9 changes requested', 'soft-red'], '', [], '', false],
  '9 on a person': ['waiting', 'boss-dev', null, '', [['waiting for Carl', 'amber']], '', false],
  '10a working': ['progress', 'dev-web', null, 'working', [], 'Edit app.js', false],
  '10b planned wait': ['waiting', 'dev-api', null, 'waiting', [], '', false],
  '10c idle, PR open': ['review', 'dev-ssl', null, 'idle', [], '', false],
  '10d idle': ['progress', 'dev-ssl', null, 'idle', [], '', false],
};
for (const r of ROWS) {
  const x = card(r.name), m = marks(x, now);
  say(r.name, [columnOf(x), whoOf(x), m.band, m.word, m.chips, m.line, m.red], WANT[r.name]);
  say(r.name + ': parked', m.parked, r.name === '4c boss');
}
say('every row has a want', ROWS.length, Object.keys(WANT).length);
say('unchanged 2 days on a check item: its band', marks({ list: live, it: { id: 1, status: 'check', check: { kind: 'unchanged', since: t - 3 * 86400 }, column: 'todo', assignee: you } }, now).band, ['unchanged 3d', 'amber']);
say('unchanged on another item: no band', marks({ list: live, it: { id: 1, status: 'working', check: { kind: 'unchanged', since: t - 3 * 86400 }, column: 'progress', assignee: worker('w') } }, now).band, null);
say('a resting boss whose workers work: its label', marks({ list: live, it: { id: 1, status: 'working', on: 'boss-sub', workers_working: 2, column: 'progress', assignee: worker('boss-sub') } }, now).word, 'working · 2 workers');
say('one worker: singular', marks({ list: live, it: { id: 1, status: 'working', on: 'boss-sub', workers_working: 1, column: 'progress', assignee: worker('boss-sub') } }, now).word, 'working · 1 worker');
say('no column named: In progress', columnOf({ list: live, it: { id: 1, status: 'working' }, done: false }), 'progress');
say('an unknown column: In progress', columnOf({ list: live, it: { id: 1, column: 'later' }, done: false }), 'progress');
const fin = { boss: 'boss-dev', items: [{ id: 1, text: 'open #1', column: 'todo', assignee: you }],
  finished: [{ id: 1, text: 'finished #1', on: 'dev-web', assignee: worker('dev-web'), done_at: t - 30 }] };
const xs = cards({ lists: [fin] });
say('finished: a done card beside an open one of the same id', xs.map(x => [x.it.text, x.done, columnOf(x), whoOf(x)]),
  [['open #1', false, 'todo', ME], ['finished #1', true, 'done', 'dev-web']]);
say('asked in the manager now: its line', marks({ list: live, it: { id: 1, status: 'decide', asking: true, options: ['A', 'B'], column: 'todo', assignee: you } }, now).line, 'asked in manager now');
say('finished: no marks', marks(xs[1], now), { band: null, word: '', chips: [], line: '', red: false, parked: false });
say('no lists: no cards', cards({}), []);
`)
}

// The Project and Assignee filters, alone and together; what needs the user; the tally; the assignee chips' order; lanes.
func TestModelFilters(t *testing.T) {
	runModel(t, rows+`
const all = ROWS.map(r => card(r.name));
const names = f => all.filter(x => matches(x, { project: '', who: [], needs: false, ...f })).map(x => x.it.text);
say('no filter: all', names({}).length, ROWS.length);
say('project shop', names({ project: 'shop' }), ['2a closed, PR moved', '2b closed, own', '2c closed, on a session', '2d closed, on a person']);
say('Me', names({ who: [ME] }), ['0 ticked', '2a closed, PR moved', '2b closed, own', '3a ask', '3b own, doing', '3c own, PR moved', '3d own']);
say('Me and dev-ssl', names({ who: [ME, 'dev-ssl'] }).length, 9);
say('project shop and Me', names({ project: 'shop', who: [ME] }), ['2a closed, PR moved', '2b closed, own']);
say('project dev and boss-shop: none', names({ project: 'dev', who: ['boss-shop'] }), []);
say('needs you', names({ needs: true }), ['1 start late', '2a closed, PR moved', '3a ask', '3c own, PR moved', '7 blocked']);
say('needs you and Me', names({ needs: true, who: [ME] }), ['2a closed, PR moved', '3a ask', '3c own, PR moved']);
const quiet = { list: live, it: { id: 9, text: 'test', quiet: true, column: 'todo', assignee: you, needs_you: true }, done: false };
say('tally: done and test items left out', tally([...all, quiet]), { need: 5, mine: 6, open: ROWS.length - 1, overdue: 0, scheduled: 0 });
say('tally: needs you is what the needs filter shows', tally(all).need, names({ needs: true }).length);
const opens = ws => ws.reduce((a, [, n]) => a + n, 0);
say('whos: open count, Me first, then by count, then by name', whos(all).slice(0, 5), [[ME, 6], ['boss-dev', 8], ['boss-shop', 2], ['dev-ssl', 2], ['dev-api', 1]]);
say('whos: the counts add up to the tally\'s open', opens(whos(all)), tally(all).open);
say('whos: follows the Project filter', whos(all, 'shop').filter(([, n]) => n).map(([w]) => w), [ME, 'boss-shop']);
say('whos: the Project filter keeps every chip', whos(all, 'shop').length, whos(all).length);
say('whos: Me with no card of its own', whos([card('10a working')]), [[ME, 0], ['dev-web', 1]]);
const mix = [{ list: live, it: { id: 1, assignee: worker('dev-a'), done_at: t }, done: true }, { list: live, it: { id: 2, assignee: worker('dev-b'), column: 'todo' }, done: false },
  { list: live, it: { id: 3, assignee: worker('dev-b'), quiet: true }, done: false }, { list: live, it: { id: 4, assignee: worker('dev-c'), column: 'todo' }, done: false }];
say('whos: done and test items out, a 0 chip stays and sorts last', whos(mix), [[ME, 0], ['dev-b', 1], ['dev-c', 1], ['dev-a', 0]]);
const ls = lanes(all);
say('lanes: the five columns in order', ls.map(l => l.key), ['todo', 'progress', 'waiting', 'review', 'done']);
say('To do: needs you, then mine, then sessions\'', ls[0].xs.map(x => x.it.text), ['3a ask', '2b closed, own', '3d own', '2c closed, on a session', '4c boss', '6 gone']);
say('In progress: needs you first', ls[1].xs.slice(0, 2).map(x => x.it.text), ['1 start late', '7 blocked']);
const done = lanes([{ list: live, it: { id: 1, text: 'older', done_at: t - 99 }, done: true }, { list: live, it: { id: 2, text: 'newer', done_at: t - 9 }, done: true }]);
say('Done: newest first', done[4].xs.map(x => x.it.text), ['newer', 'older']);
const ticked = lanes([{ list: live, it: { id: 1, text: 'older', done_at: t - 99 }, done: true }, { list: live, it: { id: 3, text: 'just ticked', done: true }, done: true }]);
say('Done: one ticked under 5 s ago (no done_at yet) first', ticked[4].xs.map(x => x.it.text), ['just ticked', 'older']);
say('a session named me is no user', whoOf({ list: live, it: { id: 1, assignee: worker('me') }, done: false }), 'me');
const bot = { kind: 'bot', name: 'Planista' };
const made = [{ list: live, it: { id: 70, text: 'bot open', origin: bot, column: 'todo', assignee: boss }, done: false },
  { list: live, it: { id: 71, text: 'bot done', origin: bot, done_at: t }, done: true },
  { list: live, it: { id: 72, text: 'other bot', origin: { name: 'Zwiadowca' }, column: 'todo', assignee: boss }, done: false }];
say('originOf: kind and name', originOf(made[0].it), 'bot · Planista');
say('originOf: kind defaults to bot', originOf(made[2].it), 'bot · Zwiadowca');
say('originOf: none for the usual', originOf(card('3d own').it), '');
say('originsOf: each once, sorted', originsOf([...all, ...made]), ['bot · Planista', 'bot · Zwiadowca']);
say('originsOf: none on the usual board', originsOf(all), []);
say('closedByOf: the closing bot', closedByOf({ closed_by: { kind: 'bot', name: 'Czyściciel' } }), 'bot · Czyściciel');
say('closedByOf: none', closedByOf({}), '');
say('origin filter: open and done', [...all, ...made].filter(x => matches(x, { project: '', who: [], needs: false, origin: 'bot · Planista' })).map(x => x.it.text), ['bot open', 'bot done']);
say('origin filter off: all', names({ origin: '' }).length, ROWS.length);
say('origin filter: the done card lands in Done', lanes(made.slice(0, 2))[4].xs.map(x => x.it.text), ['bot done']);

// #696 urgency sorting, priority filter, and tally counts (overdue & scheduled).
const sched = [
  { list: live, it: { id: 1, text: 'future high', column: 'todo', assignee: boss, priority: 'high', start_at: t + 86400 * 5, added: t - 500 }, done: false },
  { list: live, it: { id: 2, text: 'future sooner', column: 'todo', assignee: you, start_at: t + 86400 * 2, added: t - 100 }, done: false },
  { list: live, it: { id: 3, text: 'low', column: 'todo', assignee: you, priority: 'low', added: t - 900 }, done: false },
  { list: live, it: { id: 4, text: 'normal undated', column: 'todo', assignee: boss, added: t - 800 }, done: false },
  { list: live, it: { id: 5, text: 'normal due', column: 'todo', assignee: boss, due: t + 7200, added: t - 200 }, done: false },
  { list: live, it: { id: 6, text: 'high undated', column: 'todo', assignee: boss, priority: 'high', added: t - 300 }, done: false },
  { list: live, it: { id: 7, text: 'high due', column: 'todo', assignee: boss, priority: 'high', due: t + 3600, added: t - 100 }, done: false },
  { list: live, it: { id: 8, text: 'overdue boss', column: 'todo', assignee: boss, due: t - 3600, overdue: true, added: t - 400 }, done: false },
  { list: live, it: { id: 9, text: 'decide ask', column: 'todo', assignee: you, needs_you: true, status: 'decide', added: t - 50 }, done: false },
];
say('lanes #696: To do urgency order', lanes(sched, now)[0].xs.map(x => x.it.text),
  ['decide ask', 'overdue boss', 'high due', 'normal due', 'low', 'normal undated', 'high undated', 'future sooner', 'future high']);
// One order for the board's lanes and the waiting panel: decisions, overdue, due today, the rest; nearest date, then oldest.
const wat = (h, m = 0) => new Date(now).setHours(h, m, 0, 0) / 1000;
const wmix = [
  { id: 1, text: 'old undated', added: t - 900 },
  { id: 2, text: 'new undated', added: t - 10 },
  { id: 3, text: 'tomorrow', due: wat(24, 5), added: t - 800 },
  { id: 4, text: 'today late', due: wat(23, 59), added: t - 700 },
  { id: 5, text: 'overdue recent', due: t - 60, overdue: true, added: t - 600 },
  { id: 6, text: 'overdue old', due: t - 7200, overdue: true, added: t - 500 },
  { id: 7, text: 'decision new', options: ['a', 'b'], added: t - 20 },
  { id: 8, text: 'decision old', options: ['a', 'b'], added: t - 30 },
  { id: 9, text: 'hand-on', hand_on: {}, added: t - 5 },
].map(it => ({ list: live, it }));
const sorted = f => [...wmix].sort(f).map(x => x.it.text);
const lane = lanes([{ list: live, it: { id: 1, text: 'blocked worker', column: 'progress', needs_you: true, waiting: true, added: t - 10 } }, { list: live, it: { id: 2, text: 'late task', column: 'progress', waiting: true, due: t - 60, overdue: true, added: t - 5 } }]);
say('lane and panel order agree on needs_you vs overdue', lane[1].xs.map(x => x.it.text), ['late task', 'blocked worker']);
say('waitOrder', sorted((a, b) => waitOrder(a.it, b.it, now)), ['decision old', 'decision new', 'hand-on', 'overdue old', 'overdue recent', 'today late', 'tomorrow', 'old undated', 'new undated']);

say('tally #696: overdue and scheduled counted', tally(sched, now), { need: 1, mine: 3, open: 9, overdue: 1, scheduled: 2 });
say('priority filter: overdue', sched.filter(x => matches(x, { project: '', who: [], needs: false, origin: '', priority: 'overdue' }, now)).map(x => x.it.text), ['overdue boss']);
say('priority filter: high', sched.filter(x => matches(x, { project: '', who: [], needs: false, origin: '', priority: 'high' }, now)).map(x => x.it.text), ['future high', 'high undated', 'high due']);
say('priority filter: low', sched.filter(x => matches(x, { project: '', who: [], needs: false, origin: '', priority: 'low' }, now)).map(x => x.it.text), ['low']);
`)
}

// A group of projects (projects.toml's group): its filter takes its projects, the choices list it before them, sorted as
// one under its name.
func TestModelProjectGroups(t *testing.T) {
	runModel(t, `
const say = (name, got, want) => { if (JSON.stringify(got) !== JSON.stringify(want)) console.log(name + ': ' + JSON.stringify(got) + ', want ' + JSON.stringify(want)); };
const item = (id, text) => ({ id, text, column: 'todo', assignee: { kind: 'you' } });
const board = { project_groups: { 'shop-agent-platform': 'shop-agent', 'shop-agent-business': 'shop-agent' }, lists: [
  { boss: 'boss-shop-agent-platform', items: [item(1, 'cart')] }, { boss: 'boss-dev', items: [item(2, 'board')] },
  { boss: 'boss-shop-agent-business', items: [item(3, 'prices')] }, { boss: 'boss-shop-agent', items: [item(4, 'same name')] },
  { boss: 'boss-zeta', items: [item(5, 'z')] }] };
const all = cards(board);
say('cards: their group', all.map(x => x.group), ['shop-agent', '', 'shop-agent', '', '']);
say('choices', projectsOf(all).map(c => [c.key, c.label, c.project, c.group]), [['dev', 'dev', 'dev', ''], ['shop-agent', 'shop-agent', 'shop-agent', ''],
  ['shop-agent:', 'All of shop-agent', 'shop-agent-platform', 'shop-agent'], ['shop-agent-business', 'business', 'shop-agent-business', 'shop-agent'],
  ['shop-agent-platform', 'platform', 'shop-agent-platform', 'shop-agent'], ['zeta', 'zeta', 'zeta', '']]);
const names = p => all.filter(x => matches(x, { project: p, who: [], needs: false })).map(x => x.it.text);
say('the group', names('shop-agent:'), ['cart', 'prices']);
say('a project of the group', names('shop-agent-business'), ['prices']);
say('a project named as the group', names('shop-agent'), ['same name']);
say('whos: follows the group', whos(all, 'shop-agent:'), [[ME, 2]]);
say('subLabel', [subLabel('shop-agent-platform', 'shop-agent'), subLabel('storefront', 'shop'), subLabel('shop-', 'shop'), subLabel('dev', '')],
  ['platform', 'storefront', 'shop-', 'dev']);
say('an older server: no groups', cards({ lists: board.lists }).map(x => x.group), ['', '', '', '', '']);
`)
}

// The sheet's Start and a drop on In progress agree, on what todo.Start takes: a To do card or a late start, no ask.
func TestStartable(t *testing.T) {
	runModel(t, rows+`
for (const runs of [true, false]) {
  const starts = ROWS.filter(r => startable(r.list, r.it, runs)).map(r => r.name);
  say('startable, manager runs ' + runs, starts, runs ? ['1 start late', '2b closed, own', '2c closed, on a session', '3d own', '4c boss', '6 gone'] : ['1 start late', '3d own', '4c boss', '6 gone']);
  for (const r of ROWS) {
    const x = card(r.name), v = verdict(x, columnOf(x), 'progress', runs);
    // Own To do cards are marked doing by a drop: Start stays a button
    if (v?.act === 'start' && !startable(r.list, r.it, runs) || startable(r.list, r.it, runs) && !doable(r.list, r.it) && columnOf(x) === 'todo' && v?.act !== 'start') {
      console.log(r.name + ': drop ' + JSON.stringify(v) + ', startable ' + startable(r.list, r.it, runs));
    }
  }
}
say('the manager\'s own list: the user\'s only', [startable({ boss: 'manager' }, { status: 'idle', on: 'boss', column: 'todo' }, true), startable({ boss: 'manager' }, { status: 'yours', column: 'todo' }, true)], [false, true]);
`)
}

// The page's model reads /v1/board as the Go side writes it (cmd's TestBoardGolden): a renamed or dropped field there
// lands a card in the wrong column, with the wrong assignee or marks.
func TestModelReadsGolden(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("..", "testdata", "board.json"))
	if err != nil {
		t.Fatal(err)
	}
	runModel(t, `
const board = `+string(golden)+`;
const got = cards(board).map(x => [x.it.text, columnOf(x), whoOf(x), marks(x).red, x.done]);
const want = [
  ['Merge #148 now or after the release?', 'todo', ME, true, false],
  ['Read the plan', 'todo', ME, false, false],
  ["Start the phone's Done now?", 'todo', ME, true, false],
  ['Re-run CI?', 'done', ME, false, true],
  ['Send the invoice', 'waiting', 'boss-a', false, false],
  ['Fix the login', 'progress', 'a-fix', false, false],
  ['Pick the layout', 'progress', 'a-ask', false, false],
  ["Parked: the phone's Done", 'todo', 'boss-a', false, false],
  ['Ship the notes', 'done', ME, false, true],
];
if (JSON.stringify(got) !== JSON.stringify(want)) console.log('golden board: ' + JSON.stringify(got));
const sent = cards(board).find(x => x.it.text === 'Send the invoice');
if (marks(sent).chips[0]?.[0] !== 'waiting for alice') console.log('waiting_for not read: ' + JSON.stringify(marks(sent)));
if (!marks(cards(board).find(x => x.it.on === 'boss')).parked) console.log('parked not read');
if (tally(cards(board)).need !== 2) console.log('an asks card counted as needing you: ' + tally(cards(board)).need);
const parkedCard = cards(board).find(x => x.it.on === 'boss');
if (parkedCard.it.waits_on?.id !== 7 || parkedCard.it.waits_on.text !== "Start the phone's Done now?" || parkedCard.it.waits_on.options.length !== 2) console.log('waits_on not read: ' + JSON.stringify(parkedCard.it.waits_on));
if (lanes(cards(board))[4].xs.find(x => x.it.text === 'Ship the notes')?.it.done_at !== 1699999940) console.log('done_at not read');
if (cards(board).find(x => x.it.text === 'Re-run CI?').it.decided?.by !== 'boss') console.log('decided not read');
const chips = whos(cards(board)), openSum = chips.reduce((n, [, c]) => n + c, 0);
if (openSum !== tally(cards(board)).open || openSum !== 7) console.log('chip counts ' + JSON.stringify(chips) + ' do not add up to the tally: ' + tally(cards(board)).open);
`)
}

// A drop's verdict, one case per row of the move rules: the call a button makes, or why it is refused.
func TestVerdict(t *testing.T) {
	runModel(t, `
const live = { boss: 'boss-dev' }, closed = { boss: 'boss-shop', closed: true };
const you = { kind: 'you' }, boss = { kind: 'boss', name: 'boss-dev', running: true };
const c = (list, it, done = false) => ({ list, it: { id: 1, text: 'x', ...it }, done });
const yours = c(live, { status: 'yours', column: 'todo', assignee: you });
const ask = c(live, { status: 'decide', options: ['a', 'b'], column: 'todo', assignee: you, needs_you: true });
const parked = c(live, { status: 'idle', on: 'boss', column: 'todo', assignee: boss });
const shut = c(closed, { status: 'boss closed', on: 'shop-fix', session: { name: 'shop-fix' }, column: 'todo', assignee: { kind: 'boss', name: 'boss-shop' } });
const doing = c(live, { status: 'yours', doing: { text: '', at: 1 }, column: 'progress', assignee: you });
const working = c(live, { status: 'working', on: 'dev-x', session: { name: 'dev-x' }, column: 'progress', assignee: { kind: 'worker', name: 'dev-x', running: true } });
const started = c(live, { status: 'starting', started: { at: 1, to: 'boss-dev' }, column: 'progress', assignee: boss });
const review = c(live, { status: 'check', column: 'review', assignee: you, needs_you: true });
const waiting = c(live, { status: 'waiting', on: 'Carl', column: 'waiting', assignee: boss, waiting_for: 'Carl' });
const done = c(live, { column: 'done', assignee: you }, true);
const desk = c({ boss: 'local_1' }, { status: 'yours', column: 'todo', assignee: you });
const botDone = (list, reopenable = true) => c(list, { on: 'dev-x', column: 'done', done_at: Date.now() / 1000 - 60, reopenable, closed_by: { kind: 'bot', name: 'Czyściciel' }, assignee: { kind: 'worker', name: 'dev-x' } }, true);
const mgr = c({ boss: 'manager' }, { status: 'idle', on: 'boss', column: 'todo', assignee: { kind: 'boss', name: 'manager' } });
const v = (x, to, runs = true) => JSON.stringify(verdict(x, columnOf(x), to, runs));
const got = [
  ['1 own To do → In progress: on it', v(yours, 'progress'), "doing"],
  ['1 a boss\'s To do → In progress: Start', v(parked, 'progress'), 'start'],
  ['1 a closed boss\'s session card, manager runs: Start', v(shut, 'progress'), 'start'],
  ['1 the same, no manager', v(shut, 'progress', false), 'boss-shop is closed and no manager runs to start it'],
  ['1 an ask → In progress', v(ask, 'progress'), 'answer it: open the card'],
  ['1 the manager\'s own card', v(mgr, 'progress'), "the manager's own card: ask the manager in its session"],
  ['2 own, doing → To do: stop', v(doing, 'todo'), 'stop'],
  ['2 a session\'s card → To do', v(working, 'todo'), 'dev-x is working on it'],
  ['2 a started card → To do', v(started, 'todo'), 'boss-dev was asked to start it'],
  ['3 own To do → Done: tick', v(yours, 'done'), 'tick'],
  ['3 own Review → Done: tick', v(review, 'done'), 'tick'],
  ['3 own, doing → Done: tick', v(doing, 'done'), 'tick'],
  ['3 an ask → Done', v(ask, 'done'), 'answer it instead'],
  ['3 a session\'s card → Done', v(working, 'done'), 'boss-dev ticks it'],
  ['3 a boss\'s card → Done', v(parked, 'done'), 'boss-dev ticks it'],
  ['4 → Waiting', v(yours, 'waiting'), 'set by the session'],
  ['4 → Review', v(doing, 'review'), 'set by the PR'],
  ['4 out of Waiting', v(waiting, 'todo'), 'the session moves it out of Waiting'],
  ['4 out of Review', v(review, 'progress'), 'the PR moves it out of Review'],
  ['5 own Done → To do: reopen', v(done, 'todo'), 'reopen'],
  ['5 own Done → In progress', v(done, 'progress'), 'reopen it to To do'],
  ['5 a session\'s Done → To do', v(c(live, { on: 'dev-x', column: 'done', assignee: { kind: 'worker', name: 'dev-x' } }, true), 'todo'), 'only your own card reopens'],
  ['5 a desktop app list\'s Done', v(c({ boss: 'local_1' }, { column: 'done', assignee: you }, true), 'todo'), "a desktop app boss's card: change it in its chat"],
  ['5 a bot\'s close on a session\'s card → To do: reopen', v(botDone(live), 'todo'), 'reopen'],
  ['5 a bot\'s close on a desktop app list → To do: reopen', v(botDone({ boss: 'local_1' }), 'todo'), 'reopen'],
  ['5 a bot\'s close → In progress', v(botDone(live), 'progress'), 'reopen it to To do'],
  ['5 a bot\'s close the server no longer reopens', v(botDone(live, false), 'todo'), "a bot's close reopens within a day of it"],
  ['5 a bot\'s close whose day ran out on an open page', v(c(live, { ...botDone(live).it, done_at: Date.now() / 1000 - 86400 }, true), 'todo'), "a bot's close reopens within a day of it"],
  ['6 the same column: nothing', v(yours, 'todo'), 'null'],
  ['a desktop app list', v(desk, 'progress'), "a desktop app boss's card: change it in its chat"],
  ['a desktop app list → Done', v(desk, 'done'), "a desktop app boss's card: change it in its chat"],
  ['2 own, in progress, not doing → To do', v(c(live, { status: 'yours', column: 'progress', assignee: you }), 'todo'), 'you are working on it'],
  ['3 own, on its boss by name → Done', v(c(live, { status: 'yours', on: 'boss-dev', column: 'todo', assignee: you }), 'done'), 'not tickable from the page'],
];
for (const [name, out, want] of got) {
  const o = JSON.parse(out), is = o === null ? 'null' : o.act || o.why;
  if (is !== want) console.log(name + ': ' + out + ', want ' + want);
  if (o?.act && !o.hint) console.log(name + ': no hint');
}
`)
}

// sections reads details as todo.Sections does, with its labels: both pass todo's case table.
func TestSections(t *testing.T) {
	cases, err := os.ReadFile(filepath.Join("..", "..", "todo", "testdata", "sections.json"))
	if err != nil {
		t.Fatal(err)
	}
	labels, err := json.Marshal(todo.SectionLabels)
	if err != nil {
		t.Fatal(err)
	}
	runModel(t, `
for (const c of `+string(cases)+`) {
  const got = JSON.stringify(sections(c.in)), want = JSON.stringify(c.want || []);
  if (got !== want) console.log(c.name + ': ' + got + ', want ' + want);
}
if (JSON.stringify(SECTION_LABELS) !== '`+string(labels)+`') console.log('SECTION_LABELS: ' + JSON.stringify(SECTION_LABELS) + ', want todo.SectionLabels');`)
}

func TestProgressAndTopics(t *testing.T) {
	runModel(t, `
const now = 1700001000 * 1000, t = 1700001000;
const say = (name, got, want) => { if (JSON.stringify(got) !== JSON.stringify(want)) console.log(name + ': ' + JSON.stringify(got) + ', want ' + JSON.stringify(want)); };
say('no progress', progressOf({ id: 1 }, now), null);
const fresh = progressOf({ id: 1, now: 'Edit a.md', progress: { done: ['a'], now: 'drafting', next: ['b'], count: '4 filed', of: [4, 12], at: t - 300 } }, now);
say('fresh pct/now/stale', [fresh.pct, fresh.now, fresh.stale, fresh.count], [33, 'drafting', false, '4 filed']);
const stale = progressOf({ id: 1, now: 'Edit a.md', progress: { now: 'old', of: [4, 12], at: t - 900 } }, now);
say('stale fallback', [stale.pct, stale.now, stale.stale], [33, 'Edit a.md', true]);

const list = {
  boss: 'boss-vitay',
  items: [
    { id: 727, key: 'k-new', text: 'New Batch' },
    { id: 731, text: 'Firewall', from: 727, from_key: 'k-new' },
    { id: 723, text: 'Invoice', updated_from: 727, updated_from_key: 'k-new' },
    { id: 735, text: 'Other' },
  ],
  finished: [
    { id: 727, key: 'k-old', text: 'Old Batch', done_at: t - 20 },
    { id: 732, text: 'Old VPN', from: 727, from_key: 'k-old', done_at: t - 10 },
  ],
};
say('topicsOf new batch ignores old reused-id topic', topicsOf(list, list.items[0]).map(x => [x.it.id, x.done, x.updated]), [[731, false, false], [723, false, true]]);
say('topicsOf old finished batch gets only old topic', topicsOf(list, list.finished[0]).map(x => [x.it.id, x.done, x.updated]), [[732, true, false]]);
say('topicsOf keyless new batch with reused id gets none of keyed old topics', topicsOf(list, { id: 727, text: 'Brand new' }), []);

// Legacy number-only provenance (no keys) with reused item number #1
const legacy = {
  boss: 'boss-vitay',
  items: [
    { id: 1, text: 'New unkeyed #1' },
  ],
  finished: [
    { id: 1, text: 'Old unkeyed batch #1', done_at: t - 100 },
    { id: 2, text: 'Old unkeyed topic', from: 1, done_at: t - 90 },
  ],
};
say('legacy new unkeyed #1 does not list old finished topic', topicsOf(legacy, legacy.items[0]), []);
say('legacy old finished batch #1 lists old finished topic', topicsOf(legacy, legacy.finished[0]).map(x => x.it.id), [2]);
say('legacy old finished topic resolves From to old finished batch, not new #1', resolveBatch(legacy, 1, '', legacy.finished[1], true, false)?.it.text, 'Old unkeyed batch #1');

// Once the reused legacy batch #1 is itself ticked (newest first in finished), old topic still stays on old batch #1
const legacyBothTicked = {
  boss: 'boss-vitay',
  items: [],
  finished: [
    { id: 1, text: 'Newer ticked batch #1', done_at: t - 50 },
    { id: 2, text: 'Old unkeyed topic', from: 1, done_at: t - 90 },
    { id: 1, text: 'Old unkeyed batch #1', done_at: t - 100 },
  ],
};
say('ticked reused legacy batch #1 does not inherit old topic', topicsOf(legacyBothTicked, legacyBothTicked.finished[0]), []);
say('old finished legacy batch #1 keeps old topic after newer batch ticks', topicsOf(legacyBothTicked, legacyBothTicked.finished[2]).map(x => x.it.id), [2]);
say('old topic resolves From to old batch #1 even after newer #1 ticks', resolveBatch(legacyBothTicked, 1, '', legacyBothTicked.finished[1], true, false)?.it.text, 'Old unkeyed batch #1');

// Ticking a newer legacy batch #1 (both just-ticked and archived) keeps its own open topic on the newer batch, not the older #1
const legacyReplJustTicked = {
  boss: 'boss-vitay',
  items: [
    { id: 1, text: 'Replacement batch #1', done: true, created: 160, added: 160 },
    { id: 2, text: 'Replacement open topic', from: 1, created: 175, added: 175 },
  ],
  finished: [
    { id: 1, text: 'Old batch #1', done_at: 100 },
    { id: 3, text: 'Old topic', from: 1, done_at: 110 },
  ],
};
say('just-ticked replacement batch keeps its own open topic', topicsOf(legacyReplJustTicked, legacyReplJustTicked.items[0]).map(x => x.it.id), [2]);
say('old batch does not steal open topic of just-ticked replacement', topicsOf(legacyReplJustTicked, legacyReplJustTicked.finished[0]).map(x => x.it.id), [3]);
say('open topic resolves From to just-ticked replacement', resolveBatch(legacyReplJustTicked, 1, '', legacyReplJustTicked.items[1], false, false)?.it.text, 'Replacement batch #1');

const legacyReplArchived = {
  boss: 'boss-vitay',
  items: [
    { id: 2, text: 'Replacement open topic', from: 1, created: 175, added: 175 },
  ],
  finished: [
    { id: 1, text: 'Replacement batch #1', done_at: 200 },
    { id: 3, text: 'Old topic', from: 1, done_at: 110 },
    { id: 1, text: 'Old batch #1', done_at: 100 },
  ],
};
say('archived replacement batch keeps its own open topic', topicsOf(legacyReplArchived, legacyReplArchived.finished[0]).map(x => x.it.id), [2]);
say('old batch keeps only old topic after replacement archives', topicsOf(legacyReplArchived, legacyReplArchived.finished[2]).map(x => x.it.id), [3]);
say('open topic resolves From to archived replacement, not old batch', resolveBatch(legacyReplArchived, 1, '', legacyReplArchived.items[0], false, false)?.it.text, 'Replacement batch #1');

// Reopened legacy topic updated from old batch #1 (added advanced to 175 on reopen, no updated_at):
// stays on old batch #1 when replacement #1 is just ticked or archived, while an explicit updated_at=175 stays on replacement.
const reopenedLegacyTicked = {
  boss: 'boss-vitay',
  items: [
    { id: 1, text: 'Replacement batch #1', done: true, created: 160, added: 160 },
    { id: 2, text: 'Reopened legacy topic', updated_from: 1, created: 80, added: 175 },
    { id: 3, text: 'Explicitly updated topic', updated_from: 1, updated_at: 175, created: 80, added: 190 },
  ],
  finished: [
    { id: 1, text: 'Old batch #1', done_at: 100 },
  ],
};
say('reopened legacy updated_from stays on old batch when replacement just ticked', resolveBatch(reopenedLegacyTicked, 1, '', reopenedLegacyTicked.items[1], false, true)?.it.text, 'Old batch #1');
say('explicit updated_at=175 stays on just-ticked replacement', resolveBatch(reopenedLegacyTicked, 1, '', reopenedLegacyTicked.items[2], false, true)?.it.text, 'Replacement batch #1');
say('old batch lists reopened legacy topic, not explicitly updated one', topicsOf(reopenedLegacyTicked, reopenedLegacyTicked.finished[0]).map(x => x.it.id), [2]);
say('just-ticked replacement lists only explicitly updated topic', topicsOf(reopenedLegacyTicked, reopenedLegacyTicked.items[0]).map(x => x.it.id), [3]);

const reopenedLegacyArchived = {
  boss: 'boss-vitay',
  items: [
    { id: 2, text: 'Reopened legacy topic', updated_from: 1, created: 80, added: 175 },
    { id: 3, text: 'Late reopened legacy topic', updated_from: 1, created: 80, added: 250 },
    { id: 4, text: 'Explicitly updated topic', updated_from: 1, updated_at: 175, created: 80, added: 250 },
  ],
  finished: [
    { id: 1, text: 'Replacement batch #1', done_at: 200 },
    { id: 1, text: 'Old batch #1', done_at: 100 },
  ],
};
say('reopened legacy updated_from stays on old batch after replacement archives', resolveBatch(reopenedLegacyArchived, 1, '', reopenedLegacyArchived.items[0], false, true)?.it.text, 'Old batch #1');
say('late-reopened legacy updated_from (added > replacement done_at) stays on old batch', resolveBatch(reopenedLegacyArchived, 1, '', reopenedLegacyArchived.items[1], false, true)?.it.text, 'Old batch #1');
say('explicit updated_at=175 stays on archived replacement even after later reopen/edit', resolveBatch(reopenedLegacyArchived, 1, '', reopenedLegacyArchived.items[2], false, true)?.it.text, 'Replacement batch #1');
say('archived replacement lists only explicitly updated topic', topicsOf(reopenedLegacyArchived, reopenedLegacyArchived.finished[0]).map(x => x.it.id), [4]);
say('old batch keeps reopened legacy topics after replacement archives', topicsOf(reopenedLegacyArchived, reopenedLegacyArchived.finished[1]).map(x => x.it.id), [2, 3]);
`)
}
