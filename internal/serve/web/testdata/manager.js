'use strict';
// node manager.js <static dir>: runs manager.js on a stub DOM, fetch and EventSource; prints one line per failed check.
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
let dialogsStatus = 403, dialogsBody = { error: 'session lacks "dialogs" scope: re-pair with dev serve pair --scope all' };
const ctx = {
  console, Date, JSON, Math, Number, String, Object, Array, Set, Map, Promise, RegExp, Error, AbortController,
  encodeURIComponent, setTimeout, clearTimeout, setInterval: () => 0,
  document: {
    visibilityState: 'visible', activeElement: null,
    getElementById: id => els[id] ||= node(),
    createElement: tag => Object.assign(node(), { tag }),
    addEventListener() {},
  },
  matchMedia: () => ({ matches: false }),
  fetch: async p => {
    if (p === '/v1/manager/state') return res(200, { running: true, state: 'idle', active_bosses: 0 });
    if (p === '/v1/board') return res(200, { lists: [] });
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
vm.runInContext(fs.readFileSync(path.join(process.argv[2], 'manager.js'), 'utf8'), ctx, { filename: 'manager.js' });
const run = code => vm.runInContext(code, ctx);
const settle = () => new Promise(r => setTimeout(r, 20));
const check = (name, ok) => { if (!ok) console.log(name); };

(async () => {
  await settle();
  const dlgText = textOf(els['dialogs-list']);
  check('403 dialogs shows permission prompts notice', /permission prompts/i.test(dlgText));
  check('403 dialogs names pairing command', dlgText.includes('dev serve pair --scope all'));
  check('403 dialogs uses existing hint class', els['dialogs-list'].children.length === 1 && els['dialogs-list'].children[0].className === 'hint');
  check('403 dialogs hides contradictory inbox-empty', els['inbox-empty'].hidden === true);
  check('manager SSE requests manager=1', ctx.streams.length === 1 && ctx.streams[0].url === '/v1/events?manager=1');

  // With dialogs scope and no open dialog: no notice, page stays as before
  dialogsStatus = 200;
  dialogsBody = [];
  await run('refreshAll(false)');
  await settle();
  check('200 empty dialogs shows no notice', els['dialogs-list'].children.length === 0);
  check('200 empty dialogs restores inbox-empty when no messages', els['inbox-empty'].hidden === false);
  process.exit(0);
})().catch(e => { console.log('threw: ' + e.stack); process.exit(0); });
