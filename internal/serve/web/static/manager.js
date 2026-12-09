'use strict';

const POLL_MS = 5000;
const QUIET_MS = 40000;
const TIMEOUT_MS = 6000;
const LIMITS_MS = 60000;
const LIMITS_SOON_MS = 8000; // the Mac has asked Codex and agy by then
const LIMITS_OLD_MS = 15 * 60000; // a figure older than this says so
const MSG_PLACEHOLDER = 'Ask Manager anything, give instructions, or reply…';

const ui = {
  paired: true,
  reachable: true,
  view: 'chat', // 'chat' | 'board'
  boardLoaded: false,
  managerState: null,
  board: null,
  dialogs: null, // null: not read yet
  dialogsDenied: false,
  pairOpen: false, // the pair card, opened on a paired device to pair it again
  messages: [],
  drawn: 0, // how many of messages the feed already shows
  unreadBelow: false,
  followBottom: true,
  savedScrollTop: null,
  pendingScrollBottom: false,
  seenIDs: new Set(),
  cursor: '',
  hasMore: false,
  sessionID: '',
  pendingAnswer: new Set(),
  pendingStop: new Set(),
  policyBusy: false,
  customDrafts: {},
  pendingMsgID: '',
  pendingMsgText: '',
  sending: false,
  sseOpen: false,
  lastManagerTick: '',
  es: null,
  quietTimer: 0,
  retryTimer: 0,
  retries: 0,
  limits: null, // per pool, as dev limits --json; null: not read yet, refused or failed
  limitsFailed: false,
  limitsTimer: 0,
  limitRows: [], // the table's, kept over a redraw with their focus and open details
  clear: { open: false, check: null, error: '', startError: '', starting: false, drawn: '', timer: 0 },
};

function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (k === 'class') e.className = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (v !== false && v != null) e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat(Infinity)) if (k != null && k !== false) e.append(k);
  return e;
}

const byId = id => document.getElementById(id);

function pad2(n) { return String(n).padStart(2, '0'); }
function formatTime(unix) {
  if (!unix) return '';
  const d = new Date(unix * 1000);
  return pad2(d.getHours()) + ':' + pad2(d.getMinutes());
}

function makeMsgId() {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  return 'm-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
}

async function api(method, path, body) {
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), TIMEOUT_MS);
  try {
    const headers = { 'X-Dev-Page': '1' };
    if (body) headers['Content-Type'] = 'application/json';
    const res = await fetch(path, {
      method,
      headers,
      body: body ? JSON.stringify(body) : undefined,
      cache: 'no-store',
      credentials: 'same-origin',
      signal: ctl.signal,
    });
    const txt = await res.text();
    let data = null;
    try { data = JSON.parse(txt); } catch {}
    return { status: res.status, ok: res.ok, data };
  } finally {
    clearTimeout(timer);
  }
}

function splitOption(o) {
  if (typeof o !== 'string') return { label: o.label || '', detail: o.detail || '', rec: !!o.recommended, raw: String(o.label || '') };
  const cutRec = s => {
    const m = s.match(/\s*\(recommended\)$/i);
    return m ? [s.slice(0, m.index).trim(), true] : [s, false];
  };
  const [rest, rec] = cutRec(o);
  const padded = ' ' + rest + ' ';
  const idx = padded.indexOf(' | ');
  const [label, recLabel] = cutRec(idx < 0 ? rest : padded.slice(0, idx).trim());
  return { label, detail: idx < 0 ? '' : padded.slice(idx + 3).trim(), rec: rec || recLabel, raw: o };
}

function parseChoices(rawOpts) {
  const os = (rawOpts || []).map(splitOption);
  return os.map(o => ({ ...o, value: os.filter(p => p.label === o.label).length > 1 ? o.raw : o.label }));
}

function setLine(text, down = false) {
  const line = byId('line');
  line.textContent = text;
  line.classList.toggle('down', down);
}

function collectQuestions() {
  const out = [];
  for (const list of (ui.board?.lists || [])) {
    for (const it of (list.items || [])) {
      if (it.done || !it.options?.length) continue;
      out.push({ boss: list.boss, item: it });
    }
  }
  out.sort((a, b) => {
    const score = x => (x.item.hand_on ? 0 : x.boss === 'manager' ? 1 : 2);
    return score(a) - score(b);
  });
  return out;
}

function renderSidebarNav(qs) {
  const nav = byId('nav-decisions');
  nav.replaceChildren();
  const dialogs = ui.dialogs || [];
  // "Nothing open" is said only of a board and dialogs this pairing has read
  const none = ui.paired && !!ui.board && !!ui.dialogs && !ui.dialogsDenied && !dialogs.length && !qs.length;
  byId('nav-empty').hidden = !none;
  byId('decisions-pill').hidden = !none && !dialogs.length && !qs.length;
  byId('inbox-empty').hidden = !none || ui.messages.length > 0;

  dialogs.forEach((d, idx) => {
    const label = `${d.session}: ${d.title || d.tool || 'Terminal dialog'}`;
    nav.append(el('button', {
      type: 'button',
      class: 'nav-dec-item',
      onclick: () => jumpToCard(`card-dialog-${idx}`),
    }, el('span', { class: 'nav-dot urgent' }), el('span', null, label)));
  });

  qs.forEach(({ boss, item }) => {
    const prefix = item.hand_on ? `Hand-on → ${item.hand_on.target_boss}` : `#${item.id}`;
    nav.append(el('button', {
      type: 'button',
      class: 'nav-dec-item',
      onclick: () => jumpToCard(`card-ask-${boss}-${item.id}`),
    }, el('span', { class: 'nav-dot' }), el('span', null, `${prefix}: ${item.text}`)));
  });
}

function setView(nextView) {
  const wasBoard = ui.view === 'board';
  ui.view = nextView === 'board' ? 'board' : 'chat';
  const showBoard = ui.view === 'board';
  const lane = byId('scroll-lane');
  if (!wasBoard && showBoard) {
    ui.followBottom = isNearBottom(lane);
    ui.savedScrollTop = lane.scrollTop;
  }
  byId('board-pane').hidden = !showBoard;
  lane.hidden = showBoard;
  byId('composer-dock').hidden = showBoard;

  const toggle = byId('board-toggle');
  toggle.setAttribute('aria-pressed', String(showBoard));
  toggle.textContent = showBoard ? 'Chat' : 'Board';
  byId('nav-view-chat').classList.toggle('is-active', !showBoard);
  byId('nav-view-board').classList.toggle('is-active', showBoard);
  byId('shell').classList.remove('mobile-open');
  byId('scrim').hidden = true;

  if (showBoard && !ui.boardLoaded) {
    byId('board-frame').src = '/?embed=1';
    ui.boardLoaded = true;
  }
  if (wasBoard && !showBoard) {
    if (ui.pendingScrollBottom) {
      ui.pendingScrollBottom = false;
      scrollToBottomNow();
    } else {
      if (ui.savedScrollTop != null) lane.scrollTop = ui.savedScrollTop;
      updateScrollBottomBtn();
    }
  }
}

function jumpToCard(id) {
  if (ui.view !== 'chat') setView('chat');
  byId('shell').classList.remove('mobile-open');
  byId('scrim').hidden = true;
  document.getElementById(id)?.scrollIntoView({ behavior: 'smooth', block: 'center' });
}

function renderHeader() {
  const st = ui.managerState;
  const isTest = !!(st?.test_mode || ui.board?.test_mode);
  const tb = byId('test-banner');
  if (tb) tb.hidden = !isTest;
  const badge = byId('test-badge');
  if (badge) badge.hidden = !isTest;
  document.title = isTest ? '[TEST] Manager — dev' : 'Manager — dev';
  const pill = byId('state-pill');
  const mode = st?.running ? (st.state || 'idle') : 'offline';
  pill.textContent = mode.replace(/_/g, ' ');
  pill.className = 'state-badge state-' + mode;

  const agentLabel = [st?.agent, st?.model].filter(Boolean).join(' · ');
  const agentMeta = byId('agent-meta');
  if (agentLabel) {
    agentMeta.hidden = false;
    agentMeta.textContent = agentLabel;
  } else {
    agentMeta.hidden = true;
  }
  byId('composer-meta').textContent = agentLabel ? `${agentLabel} · ${mode.replace(/_/g, ' ')}` : mode.replace(/_/g, ' ');

  const qs = collectQuestions();
  const openDecisions = qs.length + (ui.dialogs?.length || 0);
  byId('bosses-pill').textContent = `${st?.active_bosses || 0} active bosses`;

  const dec = byId('decisions-pill');
  dec.textContent = `${openDecisions} decisions`;
  dec.classList.toggle('hot', openDecisions > 0);

  const chip = byId('inbox-count-chip');
  chip.hidden = openDecisions === 0;
  chip.textContent = `${openDecisions} open`;

  if (!ui.paired) byId('limits').hidden = true;
  renderClear();
  renderHandoffs();
  byId('pair-toggle').hidden = ui.paired;
  byId('pair-card').hidden = ui.paired && !(ui.dialogsDenied && ui.pairOpen);
  renderSidebarNav(qs);
}

function limitClock(iso) {
  const d = new Date(iso);
  const day = d.toDateString() === new Date().toDateString() ? '' : d.toLocaleDateString('en-US', { month: 'short', day: 'numeric' }) + ' ';
  return day + formatTime(d / 1000);
}

function limitAge(iso) {
  const min = Math.floor((Date.now() - new Date(iso)) / 60000);
  if (min < 1) return 'just now';
  if (min < 60) return `${min}m ago`;
  return min < 48 * 60 ? `${Math.floor(min / 60)}h ago` : `${Math.floor(min / 1440)}d ago`;
}
const limitOld = iso => Date.now() - new Date(iso) > LIMITS_OLD_MS;
// A figure is a window's, or a pool's being out: {source, at}
const limitOldest = figures => figures.filter(f => f.at).sort((a, b) => new Date(a.at) - new Date(b.at))[0];
// Claude's at is when the figure last changed, however often it was read since
const limitVerb = f => ({ 'claude-statusline': 'changed', 'selector.jsonl:rate_limit': 'hit' })[f.source] || 'read';
const limitRead = f => f?.at && limitOld(f.at) ? `${limitVerb(f)} ${limitAge(f.at)}` : '';

const limitSources = {
  'claude-statusline': 'status line',
  'codex-live': 'Codex',
  'codex-rollout': 'Codex session file',
  'agy-usage': 'agy usage',
  'selector.jsonl:rate_limit': 'limit hit',
};
const limitFrom = (source, at) => `${limitSources[source] || source}, ${limitAge(at)}`;
const limitHas = l => l.remaining_pct != null;
// Rounded down: neither 0% with some left nor the threshold itself on a low one
const limitPct = l => (l.remaining_pct > 0 && l.remaining_pct < 1 ? '<1%' : Math.floor(l.remaining_pct) + '%') + (l.state === 'low' ? ' low' : '');
const limitTone = l => ({ out: 'hot', low: 'wait' })[l.state] || '';
const limitOut = until => 'out' + (until ? ' until ' + limitClock(until) : ', reset unknown');

const limitOutFigure = p => ({ source: p.out_source, at: p.out_at });

// limitShort is a pool's [text, tone, figure] on the closed line: out, else its tighter window.
function limitShort(p) {
  if (p.out) return [limitOut(p.out_until), 'hot', limitOutFigure(p)];
  const [l] = [p.five_hour, p.week].filter(limitHas).sort((a, b) => a.remaining_pct - b.remaining_pct);
  if (!l) return ['no data', ''];
  return [limitPct(l) + (l.state === 'low' ? ', ' : ' ') + (l === p.week ? 'week' : '5h'), limitTone(l), l];
}

function limitCell(label, l) {
  let body;
  if (l.state === 'out') body = el('span', { class: 'limits-say hot' }, limitOut(l.reset_at));
  else if (!limitHas(l)) body = el('span', { class: 'limits-say limits-quiet' }, l.state === 'reset' ? 'no data since the reset, ' + limitClock(l.reset_at) : 'no data');
  else {
    const left = el('i');
    left.style.width = l.remaining_pct + '%'; // the page's CSP refuses a style attribute
    body = [
      el('span', { class: ('limits-bar ' + limitTone(l)).trim(), 'aria-hidden': 'true' }, left),
      el('span', { class: limitTone(l) }, limitPct(l)),
      el('span', { class: 'limits-quiet' }, l.reset_at ? 'resets ' + limitClock(l.reset_at) : l.state === 'ok' ? 'not running' : ''),
    ];
  }
  return el('div', { class: 'limits-win' }, el('span', { class: 'limits-label' }, label), body);
}

function limitWhy(l, other, others) {
  if (l.state === 'not_reported') return 'not reported by Claude now';
  if (l.state === 'disabled') return other.state === 'out' ? `agy gives no figure while the ${others} out` : 'agy gives no figure, it has this limit disabled';
  if (!l.at || !l.source) return 'no source gave a figure';
  return (l.state === 'unknown' ? 'last reading too old, ' : '') + limitFrom(l.source, l.at);
}

// limitOutside: no window says that the pool is out.
const limitOutside = p => p.out && p.five_hour.state !== 'out' && p.week.state !== 'out';

// limitDetails is a pool's [text, tone] lines.
function limitDetails(p) {
  const five = limitWhy(p.five_hour, p.week, 'week is'), week = limitWhy(p.week, p.five_hour, '5 hours are');
  const lines = five === week ? [[five.replace(/^(?!agy)./, c => c.toUpperCase())]] : [['5 hours: ' + five], ['Week: ' + week]];
  if (limitOutside(p) && p.out_at) lines.push(['Out: ' + limitFrom(p.out_source, p.out_at)]);
  if (p.error) lines.push(['⚠ ' + p.error, 'wait']);
  return lines;
}

const limitTipOpen = tip => tip.matches(':popover-open');
const hideLimitTip = tip => { if (limitTipOpen(tip)) tip.hidePopover(); };
const hideLimitTips = () => ui.limitRows.forEach(row => hideLimitTip(row.tip));

// limitRow is a pool's row: its name opens the details, in the top layer as the panel scrolls and would cut them off.
function limitRow(name) {
  const tip = el('div', { class: 'limits-tip', popover: 'auto' });
  let leaving = 0, tapped = false;
  const show = () => {
    clearTimeout(leaving);
    if (limitTipOpen(tip)) return;
    tip.showPopover();
    const at = button.getBoundingClientRect(), size = tip.getBoundingClientRect();
    const below = at.bottom + 6;
    tip.style.left = Math.max(8, Math.min(at.left, innerWidth - size.width - 8)) + 'px';
    tip.style.top = (below + size.height > innerHeight - 8 ? Math.max(8, at.top - 6 - size.height) : below) + 'px';
  };
  const hide = () => hideLimitTip(tip);
  // A second press closes them, but for the mouse, whose pointing opened them. A tap has closed them by its click
  const down = ev => { tapped = ev.pointerType !== 'mouse' && limitTipOpen(tip); };
  const click = ev => { if (ev.detail === 0 ? limitTipOpen(tip) : tapped) hide(); else show(); };
  const enter = ev => { if (ev.pointerType === 'mouse') show(); };
  // Time to move onto the details
  const leave = ev => { if (ev.pointerType === 'mouse') leaving = setTimeout(hide, 120); };
  const blur = ev => { if (ev.relatedTarget) hide(); }; // they would cover the next name; null: a press on them
  const button = el('button', { type: 'button', 'aria-expanded': 'false', onclick: click, onpointerdown: down, onpointerenter: enter, onpointerleave: leave, onblur: blur }, name);
  tip.addEventListener('pointerenter', enter);
  tip.addEventListener('pointerleave', leave);
  tip.addEventListener('toggle', ev => button.setAttribute('aria-expanded', String(ev.newState === 'open')));
  const notes = el('span'), five = el('td', { role: 'cell' }), week = el('td', { role: 'cell' });
  const tr = el('tr', { role: 'row' }, el('th', { class: 'limits-pool', role: 'rowheader' }, button, tip, notes), five, week);
  return { name, tip, notes, five, week, tr };
}

const limitWarn = p => p.error && el('span', { class: 'wait' }, ' ⚠', el('span', { class: 'sr-only' }, p.error));

function renderLimits() {
  byId('limits').hidden = !ui.paired || (!ui.limits && !ui.limitsFailed);
  byId('limits-table').hidden = ui.limitsFailed;
  byId('limits-read').className = ui.limitsFailed ? 'wait' : '';
  if (ui.limitsFailed) {
    byId('limits-line').replaceChildren(el('span', { class: 'wait' }, 'Usage limits can’t be read now'));
    byId('limits-read').textContent = 'can’t be read now';
    byId('limits-rows').replaceChildren();
    ui.limitRows = [];
    return;
  }
  const pools = ui.limits || [];
  byId('limits-line').replaceChildren(...pools.map(p => {
    const [text, tone, figure] = limitShort(p), read = limitRead(figure);
    return el('span', null, p.name + ' ', el('b', { class: tone }, text), read && ', ' + read, limitWarn(p));
  }));
  if (ui.limitRows.map(r => r.name).join('\n') !== pools.map(p => p.name).join('\n')) {
    ui.limitRows = pools.map(p => limitRow(p.name));
    byId('limits-rows').replaceChildren(...ui.limitRows.map(r => r.tr));
  }
  const fresh = [];
  pools.forEach((p, i) => {
    const row = ui.limitRows[i], figures = [p.five_hour, p.week].filter(limitHas);
    if (limitOutside(p)) figures.push(limitOutFigure(p));
    fresh.push(...figures.filter(f => limitVerb(f) === 'read' && !limitOld(f.at)));
    const read = limitRead(limitOldest(figures));
    row.notes.replaceChildren(...[
      limitWarn(p),
      read && el('span', { class: 'limits-age' }, read),
      limitOutside(p) && el('span', { class: 'limits-age hot' }, limitOut(p.out_until)),
    ].filter(Boolean));
    row.tip.replaceChildren(...limitDetails(p).map(([text, tone]) => el('span', { class: tone || '' }, text)));
    row.five.replaceChildren(limitCell('5 hours', p.five_hour));
    row.week.replaceChildren(limitCell('Week', p.week));
  });
  const oldest = limitOldest(fresh);
  byId('limits-read').textContent = oldest ? 'read ' + limitAge(oldest.at) : '';
}

// fetchLimits has its own timer: the events don't tell of limits, and only a page in view may have the Mac ask for them.
async function fetchLimits(next = LIMITS_MS) {
  clearTimeout(ui.limitsTimer);
  if (document.visibilityState !== 'visible') return;
  ui.limitsTimer = setTimeout(fetchLimits, next);
  if (ui.paired) {
    try {
      const res = await api('GET', '/v1/manager/limits');
      ui.limits = res.ok && Array.isArray(res.data) ? res.data : null;
      ui.limitsFailed = !ui.limits && res.status !== 401 && res.status !== 403;
    } catch {
      ui.limitsFailed = !ui.limits; // offline: the last figures stay, with their age
    }
  }
  renderLimits();
}

function setInboxBanner(msg, tone = '') {
  const b = byId('inbox-banner');
  if (!msg) {
    b.hidden = true;
    b.textContent = '';
    return;
  }
  b.hidden = false;
  b.className = 'banner' + (tone ? ' ' + tone : '');
  b.textContent = msg;
}

async function submitAnswer(boss, item, option, text) {
  const k = `${boss}/${item.id}`;
  if (ui.pendingAnswer.has(k)) return;
  ui.pendingAnswer.add(k);
  setInboxBanner('');
  renderInbox();
  try {
    const payload = {
      boss,
      id: item.id,
      question: item.text,
      option: option || undefined,
      text: text || undefined,
    };
    if (item.hand_on) {
      payload.hand_on_revision = item.hand_on.revision || 1;
      payload.hand_on_sha256 = item.hand_on.brief_sha256 || '';
    }
    const res = await api('POST', '/v1/manager/answer', payload);
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setInboxBanner(res.data?.error || 'Session not authorized for Manager decisions.', 'err');
      return;
    }
    if (!res.ok) {
      setInboxBanner(res.data?.error || `Could not submit answer (${res.status}).`, 'err');
      return;
    }
    delete ui.customDrafts[k];
    await refreshAll();
  } catch {
    setInboxBanner('Mac did not respond in time. Refresh before retrying.', 'warn');
  } finally {
    ui.pendingAnswer.delete(k);
    renderInbox();
  }
}

// clearing is the manager's clear while one runs, else null.
function clearing() {
  const s = ui.managerState?.clear;
  return s?.state === 'running' ? s : null;
}

// What the user closed stays closed, also after a reload: the start time of the clear whose end they saw
const CLEAR_SEEN = 'dev-clear-seen';
function clearSeen() {
  try { return Number(localStorage.getItem(CLEAR_SEEN)) || 0; } catch { return ui.clear.seen || 0; }
}
function closeEnd() {
  const s = ui.managerState.clear;
  ui.clear.seen = s.started;
  try { localStorage.setItem(CLEAR_SEEN, String(s.started)); } catch {}
  renderClear();
}

function closeClear() {
  clearTimeout(ui.clear.timer);
  Object.assign(ui.clear, { open: false, check: null, error: '', startError: '' });
  renderClear();
}

// openClear opens the panel and reads what is in the clear's way, again every 10 s while it is open.
async function openClear() {
  closeClear();
  ui.clear.open = true;
  renderClear();
  await checkClear();
}

async function checkClear() {
  const c = ui.clear;
  clearTimeout(c.timer);
  if (!c.open || clearing()) return;
  if (document.visibilityState === 'visible' && !c.starting) {
    try {
      const res = await api('GET', '/v1/manager/clear');
      if (res.ok && res.data) Object.assign(c, { check: res.data, error: '' });
      else c.error = res.data?.error || `Could not check (${res.status}).`;
    } catch {
      c.error = 'No reply from your Mac.';
    }
  }
  if (!c.open) return;
  clearTimeout(c.timer);
  c.timer = setTimeout(checkClear, 10000);
  renderClear();
}

async function startClear() {
  const c = ui.clear;
  if (c.starting) return;
  Object.assign(c, { starting: true, startError: '' });
  renderClear();
  let error = '';
  try {
    const res = await api('POST', '/v1/manager/clear');
    if (!res.ok) error = res.data?.error || `Could not start (${res.status}).`;
  } catch {
    error = 'No reply from your Mac. Look here again before you retry.';
  }
  await refreshAll(false);
  c.starting = false;
  if (!error) c.open = false; // its state shows now, also one that ended at once
  else if (!clearing()) {
    c.startError = error; // stays over the next checks
    await checkClear();
  }
  renderInbox();
}

const CLEAR_STEPS = [
  ['check', 'Check that nothing is in the way'],
  ['save', 'Save its list, notes and a handoff'],
  ['clear', 'Start a new conversation'],
  ['proof', 'Prove it knows the key facts'],
];

function since(unix) {
  const s = Math.max(0, Math.round(Date.now() / 1000 - unix));
  return s < 60 ? 'now' : `for ${Math.floor(s / 60)} min`;
}

// clearView is what the panel shows: {title, body, actions}, null for nothing.
function clearView() {
  const s = ui.managerState?.clear, c = ui.clear;
  const p = text => el('p', null, text);
  const button = (text, onclick, primary, disabled) => el('button', { type: 'button', class: 'btn small' + (primary ? ' primary' : ''), onclick, disabled }, text);
  const close = button('Close', closeClear);
  if (clearing()) {
    const at = CLEAR_STEPS.findIndex(([k]) => k === s.step);
    return {
      title: 'Clearing the manager’s context',
      body: [
        el('ol', null, CLEAR_STEPS.map(([, text], i) => el('li', null, `${text}: ${i < at ? 'done' : i > at ? 'next' : since(s.step_at)}`))),
        s.miss && p('Sent back once to fix: ' + s.miss),
        p(`Started at ${formatTime(s.started)}. You can close this page, it goes on. You can’t write to the manager until it ends` +
          (s.step === 'proof' ? '. Answers to asks reach it then.' : ', or answer asks until the new conversation starts.')),
      ],
      actions: [],
    };
  }
  if (c.open) {
    const why = [c.startError, c.error].filter(Boolean).join(' ');
    const error = why && el('p', { class: 'err' }, why);
    if (!c.check) {
      return { title: c.error ? 'Can’t check the manager now' : 'Checking if the manager can be cleared…', body: [error], actions: [close] };
    }
    if (c.check.reasons.length) {
      return {
        title: 'Can’t clear the manager now',
        body: [el('ul', null, c.check.reasons.map(r => el('li', null, r))), p('This checks again by itself while it is open.'), error],
        actions: [button('Clear it', startClear, true, true), close],
      };
    }
    return {
      title: 'Clear the manager’s context?',
      body: [
        p(`Its context is ${c.check.context}% full and nothing is in the way. It saves a handoff, starts a new conversation and proves it knows the key facts.`),
        p('This takes a few minutes. Until it ends you can’t write to it or stop it from here.'),
        error,
      ],
      actions: [button(c.starting ? 'Starting…' : 'Clear it', startClear, true, c.starting), button('Not now', closeClear, false, c.starting)],
    };
  }
  const unread = ui.managerState?.clear_error;
  if (unread) return { title: 'Can’t read how the last clear went', body: [el('p', { class: 'err' }, unread), p('The next clear writes it anew.')], actions: [] };
  if (!s || s.started === clearSeen()) return null;
  const seen = button('Close', closeEnd);
  const path = (label, value) => value && el('div', { class: 'clear-path' }, el('span', null, `${label}: ${value}`), button('Copy', async ev => {
    const btn = ev.currentTarget;
    try {
      await navigator.clipboard.writeText(value);
      btn.textContent = 'Copied';
    } catch {
      btn.textContent = 'Not copied';
    }
  }));
  if (s.state === 'passed') {
    return {
      title: 'The manager’s context is cleared',
      body: [
        p(`It restated ${s.facts === 1 ? 'its key fact' : `all ${s.facts} key facts`}. Done at ${formatTime(s.ended)}. dev checks the form, not the meaning: compare the two files if it matters.`),
        path('Handoff', s.handoff), path('Proof', s.proof),
      ],
      actions: [seen],
    };
  }
  const reason = el('p', { class: 'err' }, s.reason.charAt(0).toUpperCase() + s.reason.slice(1));
  const gone = !ui.managerState.running;
  const left = text => p(gone ? 'The manager isn’t running any more. These files stay on your Mac.' : 'Left to do: ' + text);
  const again = button('Try again', openClear, false, gone);
  const fill = button('Put the proof prompt in the box', () => {
    const input = byId('msg-input');
    input.value = input.value.trim() ? input.value.trimEnd() + '\n\n' + s.prompt : s.prompt;
    input.focus();
  }, false, gone);
  if (s.step === 'proof') {
    return {
      title: 'Cleared, but its proof failed',
      body: [reason, left('send it the proof prompt again, then compare the proof with the handoff. dev doesn’t check it this time.'),
        path('Handoff', s.handoff), path('Proof', s.proof), path('Old transcript', s.transcript)],
      actions: [fill, seen],
    };
  }
  if (s.step === 'clear') {
    return {
      title: 'Not sure if the manager was cleared',
      body: [reason, left('look at its terminal on your Mac. If it shows a new conversation, send it the proof prompt. If not, nothing was lost: try again.'),
        path('Handoff', s.handoff), path('Old transcript', s.transcript)],
      actions: [fill, again, seen],
    };
  }
  return { title: gone ? 'Not cleared, and the manager isn’t running' : 'Not cleared, the manager keeps its context', body: [reason, path('Handoff', s.handoff)], actions: [again, seen] };
}

function renderClear() {
  const st = ui.managerState, run = clearing();
  const there = ui.paired && !!st?.running;
  if (run || !there) Object.assign(ui.clear, { open: false, check: null, error: '', startError: '' }); // so its end shows
  const btn = byId('clear-btn');
  btn.hidden = !there;
  btn.disabled = !!run;
  btn.textContent = run ? 'Clearing…' : st?.context != null ? `Clear context · ${st.context}%` : 'Clear context';

  const input = byId('msg-input');
  input.disabled = !!run;
  input.placeholder = run ? 'You can write again when the clear ends' : MSG_PLACEHOLDER;
  byId('send-btn').disabled = !!run || ui.sending;

  const v = ui.paired ? clearView() : null; // also how a clear ended that the manager didn't outlive
  // Redrawn only on a change: a button keeps its focus, a reader isn't told twice
  const sig = JSON.stringify([v?.title, there, run && since(run.step_at), st?.clear, st?.clear_error, ui.clear.check, ui.clear.error, ui.clear.startError, ui.clear.starting]);
  if (sig === ui.clear.drawn) return;
  ui.clear.drawn = sig;
  const panel = byId('clear-panel');
  panel.hidden = !v;
  panel.replaceChildren();
  if (v) panel.append(el('p', { class: 'clear-title' }, v.title), ...v.body.filter(Boolean), v.actions.length ? el('div', { class: 'dialog-actions' }, v.actions) : '');
}

const pairCommand = 'dev serve pair --scope all';
byId('pair-device').value = deviceName(navigator.userAgent, navigator.maxTouchPoints, location.host);

function togglePairCard() {
  ui.pairOpen = !ui.pairOpen;
  byId('pair-err').hidden = true;
  renderInbox();
  if (!ui.pairOpen) return;
  byId('pair-card').scrollIntoView({ block: 'center' });
  byId('pair-code').focus();
}

function renderDialogs() {
  const box = byId('dialogs-list');
  box.replaceChildren();
  if (ui.dialogsDenied && ui.paired) {
    box.append(el('p', { class: 'hint' },
      'This device can’t show permission prompts. Pair it again with ',
      el('code', null, pairCommand),
      ' ',
      el('button', { type: 'button', class: 'btn small subtle', onclick: togglePairCard }, ui.pairOpen ? 'Close' : 'Enter code')));
    return;
  }
  (ui.dialogs || []).forEach((d, idx) => {
    const card = el('article', { id: `card-dialog-${idx}`, class: 'qcard urgent' },
      el('div', { class: 'qhead' },
        el('span', { class: 'tag hot' }, d.tool || 'Terminal dialog'),
        d.project && el('span', { class: 'tag' }, d.project),
        el('span', { class: 'tag' }, d.session),
        d.truncated && el('span', { class: 'tag wait' }, 'Truncated — inspect in terminal'),
        d.has_dont_ask_again && el('span', { class: 'tag hot' }, 'Has permanent option — terminal only')
      ),
      d.title && el('p', { class: 'qtitle' }, d.title),
      d.what && el('p', { class: 'qctx' }, d.what),
      d.command && el('pre', { class: 'brief-box' }, d.command),
      d.file && el('p', { class: 'hint' }, 'File: ' + d.file),
      d.url && el('p', { class: 'hint' }, 'URL: ' + d.url),
      d.options?.length && el('ol', { class: 'dialog-ro-opts' },
        d.options.map(o => el('li', null, o.label + (o.desc ? ' — ' + o.desc : '')))
      ),
      el('div', { class: 'dialog-actions' },
        el('code', { class: 'goto-code' }, d.goto_cmd || ('dev goto ' + d.session)),
        el('button', {
          type: 'button',
          class: 'btn small subtle',
          onclick: async ev => {
            const btn = ev.currentTarget;
            const cmd = d.goto_cmd || ('dev goto ' + d.session);
            try {
              await navigator.clipboard?.writeText(cmd);
              btn.textContent = 'Copied';
              setTimeout(() => { btn.textContent = 'Copy command'; }, 1500);
            } catch {}
          }
        }, 'Copy command')
      )
    );
    box.append(card);
  });
}

function renderQuestions() {
  const box = byId('questions-list');
  const activeEl = document.activeElement;
  const activeKey = activeEl?.dataset?.askKey || '';
  const selStart = typeof activeEl?.selectionStart === 'number' ? activeEl.selectionStart : null;
  const selEnd = typeof activeEl?.selectionEnd === 'number' ? activeEl.selectionEnd : null;

  box.replaceChildren();
  const qs = collectQuestions();
  const run = clearing();
  let refocusInput = null;
  for (const { boss, item } of qs) {
    const k = `${boss}/${item.id}`;
    const picked = run && item.clear_offer && run.offer === item.id;
    // Until the /clear the handoff would miss an answer, and the clear's end settles dev's offer: the Mac refuses both
    const busy = ui.pendingAnswer.has(k) || !!run && (item.clear_offer || run.step !== 'proof');
    const ho = item.hand_on;
    const opts = parseChoices(item.options);
    const input = el('input', {
      type: 'text',
      placeholder: 'Custom answer…',
      disabled: busy,
      'data-ask-key': k,
      oninput: ev => { ui.customDrafts[k] = ev.currentTarget.value; },
    });
    if (ui.customDrafts[k]) input.value = ui.customDrafts[k];
    if (k === activeKey) refocusInput = input;
    const customForm = el('form', {
      class: 'custom-reply',
      onsubmit: ev => {
        ev.preventDefault();
        const v = input.value.trim();
        if (v) submitAnswer(boss, item, '', v);
      }
    }, input, el('button', { type: 'submit', class: 'btn small', disabled: busy }, 'Reply'));

    const card = el('article', { id: `card-ask-${boss}-${item.id}`, class: 'qcard' + (ho ? ' handon' : '') },
      el('div', { class: 'qhead' },
        el('span', { class: 'tag ' + (ho ? 'act' : boss === 'manager' ? 'ok' : '') },
          ho ? `Hand-on → ${ho.target_boss}` : boss === 'manager' ? 'Manager ask' : boss),
        el('span', { class: 'tag' }, `#${item.id}`),
        ho && el('span', { class: 'tag' }, `rev ${ho.revision || 1}`),
        ho?.approval_id && el('span', { class: 'tag ok' }, 'Approved'),
        picked && el('span', { class: 'tag wait' }, 'Clearing')
      ),
      el('p', { class: 'qtitle' }, item.text),
      item.context?.length && el('p', { class: 'qctx' }, Array.isArray(item.context) ? item.context.join('\n') : item.context),
      ho?.brief && el('pre', { class: 'brief-box' }, ho.brief),
      el('div', { class: 'opt-list' },
        opts.map(o => el('button', {
          type: 'button',
          class: 'opt-btn',
          disabled: busy,
          onclick: () => submitAnswer(boss, item, o.value, ''),
        },
        el('span', { class: 'opt-top' }, o.label, o.rec && el('span', { class: 'tag ok' }, 'Recommended')),
        o.detail && el('span', { class: 'opt-desc' }, o.detail)))
      ),
      picked && el('p', { class: 'hint' }, `You picked “Clear it” at ${formatTime(run.started)}. This card goes away once the manager is cleared. If it isn’t, the card stays with the reason.`),
      customForm
    );
    box.append(card);
  }
  if (refocusInput) {
    refocusInput.focus({ preventScroll: true });
    if (selStart !== null && selEnd !== null) {
      try { refocusInput.setSelectionRange(selStart, selEnd); } catch {}
    }
  }
}

function renderHandoffs() {
  const bar = byId('handoffs-bar');
  if (!bar) return;
  const lane = byId('scroll-lane');
  const wasAtBottom = !!lane && !lane.hidden && isNearBottom(lane);
  const st = ui.managerState;
  const recent = st?.recent_handoffs || [];
  const policy = st?.hand_on_policy || null;
  const show = ui.paired && (recent.length > 0 || policy != null);
  bar.hidden = !show;
  bar.replaceChildren();
  if (!show) {
    updateScrollBottomBtn();
    return;
  }

  const req = !!policy?.require_cards;
  const headText = req
    ? `Karty hand-on wymagane${policy?.reason ? ' · ' + policy.reason : ''}`
    : 'Przekazania bez karty';
  const toggleBtn = el('button', {
    type: 'button',
    class: 'btn small subtle',
    disabled: ui.policyBusy,
    onclick: () => setHandOnPolicy(!req),
  }, req ? 'Włącz tryb selektywny' : 'Wymagaj kart');

  bar.append(el('div', { class: 'handoffs-head' },
    el('span', { class: 'handoffs-title' + (req ? ' warn' : '') }, headText),
    toggleBtn
  ));

  for (const h of recent) {
    const busy = ui.pendingStop.has(h.id);
    const meta = [h.source ? `via ${h.source}` : '', formatTime(h.at)].filter(Boolean).join(' · ');
    const cs = h.cancel_state || '';
    const isComplete = h.false_start && (cs === '' || cs === 'confirmed' || cs === 'inactive');
    let action;
    if (isComplete) {
      action = el('span', { class: 'tag hot' }, cs === 'inactive' ? 'Zatrzymano (nieaktywne)' : 'Zatrzymano');
    } else if (h.false_start) {
      const label = cs === 'unverified' ? 'Niezweryfikowane' : 'Przerwanie nieukończone';
      action = el('span', { class: 'handoff-actions' },
        el('span', { class: 'tag wait' }, label),
        el('button', {
          type: 'button',
          class: 'btn small danger',
          disabled: busy,
          onclick: () => stopHandoff(h.id),
        }, busy ? 'Zatrzymywanie…' : 'Ponów zatrzymanie')
      );
    } else {
      action = el('button', {
        type: 'button',
        class: 'btn small danger',
        disabled: busy,
        onclick: () => stopHandoff(h.id),
      }, busy ? 'Zatrzymywanie…' : 'Zatrzymaj');
    }
    bar.append(el('div', { class: 'handoff-row' + (isComplete ? ' stopped' : '') },
      el('div', { class: 'handoff-main' },
        el('span', { class: 'tag' }, `#${h.id}`),
        el('strong', null, `→ ${h.boss}`),
        el('span', { class: 'handoff-line' }, h.line),
        meta && el('span', { class: 'handoff-meta' }, meta)
      ),
      action
    ));
  }
  if (wasAtBottom) {
    lane.scrollTop = lane.scrollHeight;
  } else if (lane && lane.hidden && ui.followBottom) {
    ui.pendingScrollBottom = true;
  }
  updateScrollBottomBtn();
}

async function stopHandoff(id) {
  if (!id || ui.pendingStop.has(id)) return;
  ui.pendingStop.add(id);
  setSendBanner('');
  renderHandoffs();
  try {
    const res = await api('POST', '/v1/manager/handoffs/stop', { id });
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to stop handoffs.');
      return;
    }
    if (!res.ok) {
      setSendBanner(res.data?.error || `Could not stop #${id} (${res.status}).`);
      return;
    }
    if (res.data?.message) byId('send-status').textContent = res.data.message;
    await refreshAll(false);
  } catch {
    setSendBanner('No reply from your Mac while stopping handoff.');
  } finally {
    ui.pendingStop.delete(id);
    renderHandoffs();
  }
}

async function setHandOnPolicy(requireCards) {
  if (ui.policyBusy) return;
  ui.policyBusy = true;
  setSendBanner('');
  renderHandoffs();
  try {
    const res = await api('POST', '/v1/manager/handoffs/policy', { require_cards: !!requireCards });
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to change hand-on policy.');
      return;
    }
    if (!res.ok) {
      setSendBanner(res.data?.error || `Could not update card policy (${res.status}).`);
      return;
    }
    await refreshAll(false);
  } catch {
    setSendBanner('No reply from your Mac while updating card policy.');
  } finally {
    ui.policyBusy = false;
    renderHandoffs();
  }
}

function renderInbox() {
  renderDialogs();
  renderQuestions();
  renderHeader();
}

function mergeFeedMessages(msgs, replace = false) {
  if (replace) {
    ui.messages = [];
    ui.drawn = 0;
    ui.seenIDs.clear();
  }
  for (const m of (msgs || [])) {
    if (!m.id || ui.seenIDs.has(m.id)) continue;
    ui.seenIDs.add(m.id);
    ui.messages.push(m);
  }
}

const SCROLL_BOTTOM_TOLERANCE = 4;

function isNearBottom(lane = byId('scroll-lane')) {
  return lane.scrollHeight - lane.scrollTop - lane.clientHeight <= SCROLL_BOTTOM_TOLERANCE;
}

function updateScrollBottomBtn() {
  const lane = byId('scroll-lane');
  const btn = byId('scroll-bottom-btn');
  if (!btn || lane.hidden) return;
  const near = isNearBottom(lane);
  ui.followBottom = near;
  if (near) ui.unreadBelow = false;
  btn.hidden = near;
  const dot = byId('scroll-bottom-dot');
  if (dot) dot.hidden = !ui.unreadBelow;
  btn.setAttribute('aria-label', ui.unreadBelow ? 'Jump to new messages' : 'Scroll to bottom');
}

function scrollToBottomNow() {
  const lane = byId('scroll-lane');
  lane.scrollTop = lane.scrollHeight;
  ui.followBottom = true;
  ui.pendingScrollBottom = false;
  ui.unreadBelow = false;
  updateScrollBottomBtn();
}

function renderFeed(scrollToBottom = false, markUnread = true) {
  const lane = byId('scroll-lane');
  const nearBottom = scrollToBottom || (lane.hidden ? ui.followBottom : isNearBottom(lane));
  const feed = byId('feed');
  if (!ui.drawn) feed.replaceChildren();
  byId('load-older').hidden = !ui.hasMore || !ui.sessionID;

  if (!ui.messages.length) {
    feed.append(el('p', { class: 'quiet' },
      !ui.paired ? 'Pair this device to read the Manager stream.'
        : ui.managerState?.state === 'working' ? 'The Manager is working. Its messages show here.'
          : 'No Manager transcript messages in this session yet.'));
    updateScrollBottomBtn();
    return;
  }

  const prevDrawn = ui.drawn;

  // Messages already shown stay: a redraw would lose a selection and a table's scroll position
  for (const m of ui.messages.slice(ui.drawn)) {
    if (m.kind === 'divider') {
      feed.append(el('div', { class: 'msg-divider' }, m.text || 'New conversation'));
      continue;
    }
    if (m.kind === 'inbox_pill') {
      feed.append(el('details', { class: 'inbox-pill' },
        el('summary', null, `▸ Boss inbox updates · ${formatTime(m.timestamp)}`),
        el('pre', null, m.text)
      ));
      continue;
    }
    if (m.role === 'user') {
      const meta = [formatTime(m.timestamp), m.via ? `via ${m.via}` : ''].filter(Boolean).join(' · ');
      feed.append(el('div', { class: 'msg-row user' },
        el('div', { class: 'msg-user-pill' }, m.text),
        meta && el('div', { class: 'msg-foot' }, meta)
      ));
      continue;
    }
    const meta = [m.role === 'system' ? 'System' : 'Manager', formatTime(m.timestamp), m.tool_summary || ''].filter(Boolean).join(' · ');
    feed.append(el('article', { class: 'msg-row manager' },
      el('div', { class: 'msg-prose' }, renderMarkdown(m.text, el)),
      el('div', { class: 'msg-foot' },
        el('span', null, meta),
        el('button', {
          type: 'button',
          class: 'msg-copy',
          onclick: async ev => {
            const btn = ev.currentTarget;
            try {
              await navigator.clipboard?.writeText(m.text);
              btn.textContent = 'Copied';
              setTimeout(() => { btn.textContent = 'Copy'; }, 1200);
            } catch {}
          }
        }, 'Copy')
      )
    ));
  }

  ui.drawn = ui.messages.length;
  if (nearBottom) {
    if (lane.hidden) {
      ui.pendingScrollBottom = true;
    } else {
      lane.scrollTop = lane.scrollHeight;
    }
    ui.followBottom = true;
    ui.unreadBelow = false;
  } else if (markUnread && ui.messages.length > prevDrawn) {
    ui.unreadBelow = true;
  }
  updateScrollBottomBtn();
}

async function fetchState() {
  const res = await api('GET', '/v1/manager/state');
  if (res.status === 401 || res.status === 403) {
    ui.paired = false;
    const err = byId('pair-err');
    if (res.status === 403 && res.data?.error) {
      err.hidden = false;
      err.textContent = res.data.error;
    } else if (res.status === 401) {
      err.hidden = true;
      err.textContent = '';
    }
    return false;
  }
  if (res.ok && res.data) {
    if (!ui.paired) byId('pair-err').hidden = true; // a paired device's wrong code stays shown
    ui.paired = true;
    ui.managerState = res.data;
  }
  return res.ok;
}

async function fetchBoardAndDialogs() {
  const [bRes, dRes] = await Promise.all([
    api('GET', '/v1/board'),
    api('GET', '/v1/manager/dialogs'),
  ]);
  if (bRes.status === 401 || dRes.status === 401 || bRes.status === 403) {
    ui.paired = false;
    if (bRes.status === 403 && bRes.data?.error) {
      byId('pair-err').textContent = bRes.data.error;
      byId('pair-err').hidden = false;
    }
    return;
  }
  if (bRes.ok && bRes.data) ui.board = bRes.data;
  if (dRes.status === 403) {
    ui.dialogs = [];
    ui.dialogsDenied = true;
    return;
  }
  if (dRes.ok && Array.isArray(dRes.data)) {
    ui.dialogs = dRes.data;
    ui.dialogsDenied = ui.pairOpen = false;
  }
}

async function fetchMessages(reset = false) {
  let firstLoad = reset || !ui.cursor;
  for (let round = 0; round < 5; round++) {
    const q = firstLoad
      ? '/v1/manager/messages?limit=80'
      : '/v1/manager/messages?cursor=' + encodeURIComponent(ui.cursor) + '&limit=200';
    const res = await api('GET', q);
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      return;
    }
    if (!res.ok || !res.data) return;
    ui.cursor = res.data.next_cursor || ui.cursor;
    if (firstLoad) ui.hasMore = !!res.data.has_more;
    ui.sessionID = res.data.session_id || ui.sessionID;
    mergeFeedMessages(res.data.messages, firstLoad);
    renderFeed(firstLoad);
    if (firstLoad || !res.data.has_more) break;
    firstLoad = false;
  }
}

async function refreshAll(resetFeed = false) {
  try {
    await fetchState();
    if (ui.paired) {
      await Promise.all([fetchBoardAndDialogs(), fetchMessages(resetFeed)]);
      ui.reachable = true;
    }
    if (ui.paired) setLine(ui.sseOpen ? 'Live' : 'Connected');
    else setLine('Pairing required', true); // the board may have refused it only now
  } catch {
    ui.reachable = false;
    setLine('Offline — retrying', true);
  }
  renderInbox();
  renderHeader();
}

function resetQuiet() {
  clearTimeout(ui.quietTimer);
  ui.quietTimer = setTimeout(() => {
    disconnectSSE();
    scheduleReconnect();
  }, QUIET_MS);
}

function disconnectSSE() {
  clearTimeout(ui.quietTimer);
  clearTimeout(ui.retryTimer);
  ui.sseOpen = false;
  if (ui.es) {
    ui.es.close();
    ui.es = null;
  }
}

function scheduleReconnect() {
  if (document.visibilityState !== 'visible') return;
  const delay = Math.min(15000, 1000 * Math.pow(1.6, Math.min(ui.retries++, 6)));
  clearTimeout(ui.retryTimer);
  ui.retryTimer = setTimeout(connectSSE, delay);
}

function connectSSE() {
  disconnectSSE();
  if (document.visibilityState !== 'visible') return;
  const es = new EventSource('/v1/events');
  ui.es = es;
  resetQuiet();

  es.addEventListener('open', () => {
    ui.sseOpen = true;
    ui.retries = 0;
    setLine('Live');
    resetQuiet();
  });
  es.addEventListener('ping', () => {
    ui.sseOpen = true;
    resetQuiet();
  });
  es.addEventListener('board', () => {
    resetQuiet();
    fetchBoardAndDialogs().then(renderInbox).catch(() => {});
  });
  es.addEventListener('manager', ev => {
    resetQuiet();
    if (ev.data && ev.data === ui.lastManagerTick) return;
    ui.lastManagerTick = ev.data || '';
    refreshAll(false);
  });
  es.onerror = () => {
    disconnectSSE();
    if (ui.paired) setLine('Reconnecting…', true); // unpaired, the stream is refused: the line says so
    scheduleReconnect();
  };
}

function setSendBanner(msg) {
  const b = byId('send-banner');
  b.hidden = !msg;
  b.textContent = msg || '';
}

function isCoarsePointer() {
  return typeof matchMedia === 'function' && matchMedia('(pointer: coarse)').matches;
}

function onMsgInputKeydown(ev) {
  if (ev.key !== 'Enter') return;
  if (ev.isComposing || ev.keyCode === 229) return;
  if (ev.shiftKey || ev.ctrlKey || ev.altKey || ev.metaKey) return;
  if (isCoarsePointer()) return;
  ev.preventDefault();
  if (!byId('send-btn').disabled && byId('msg-input').value.trim()) {
    sendMessage(ev);
  }
}

async function sendMessage(ev) {
  ev?.preventDefault();
  if (ui.sending || clearing()) return;
  const input = byId('msg-input');
  const text = input.value.trim();
  if (!text) return;

  ui.sending = true;
  byId('send-btn').disabled = true;
  setSendBanner('');
  byId('send-status').textContent = 'Sending…';
  if (!ui.pendingMsgID || ui.pendingMsgText !== text) {
    ui.pendingMsgID = makeMsgId();
    ui.pendingMsgText = text;
  }
  try {
    const res = await api('POST', '/v1/manager/send', {
      client_msg_id: ui.pendingMsgID,
      text,
    });
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized for sending to Manager.');
      byId('send-status').textContent = '';
      return;
    }
    if (res.status === 409) {
      setSendBanner(res.data?.error || 'Manager terminal has an unsent draft. Finish or clear it in tmux before sending.');
      byId('send-status').textContent = 'Blocked — draft preserved';
      return;
    }
    if (!res.ok) {
      setSendBanner(res.data?.error || `Delivery failed (${res.status}).`);
      byId('send-status').textContent = '';
      return;
    }
    ui.pendingMsgID = '';
    ui.pendingMsgText = '';
    input.value = '';
    byId('send-status').textContent = res.data?.message || (res.data?.state ? `Delivery: ${res.data.state}` : 'Sent');
    await refreshAll(false);
    scrollToBottomNow();
  } catch {
    setSendBanner('No reply from your Mac. Check Manager stream before retrying.');
    byId('send-status').textContent = '';
  } finally {
    ui.sending = false;
    byId('send-btn').disabled = !!clearing();
  }
}

async function submitPair(ev) {
  ev.preventDefault();
  const code = byId('pair-code').value.trim();
  const device = byId('pair-device').value.trim();
  const err = byId('pair-err');
  err.hidden = true;
  if (!code) return;
  let res;
  try {
    res = await api('POST', '/v1/pair', { code, device });
  } catch {
    err.hidden = false;
    err.textContent = `No reply from your Mac. If the code no longer works, run ${pairCommand} again.`;
    return;
  }
  if (!res.ok) {
    err.hidden = false;
    err.textContent = res.data?.error || `Pairing failed (${res.status}).`;
    return;
  }
  byId('pair-code').value = '';
  ui.paired = true;
  ui.dialogsDenied = ui.pairOpen = false; // a code without the scope brings the line back
  await refreshAll(true);
  fetchLimits(LIMITS_SOON_MS);
  connectSSE();
}

// The details stay where they opened
byId('limits').addEventListener('scroll', hideLimitTips);
byId('limits').addEventListener('toggle', hideLimitTips);
addEventListener('resize', hideLimitTips);

const narrow = matchMedia('(max-width: 860px)');
byId('sidebar-open').addEventListener('click', () => {
  const shell = byId('shell');
  if (narrow.matches) {
    const open = shell.classList.toggle('mobile-open');
    byId('scrim').hidden = !open;
  } else {
    shell.classList.toggle('collapsed');
  }
});
const closeMobileDrawer = () => {
  byId('shell').classList.remove('mobile-open');
  byId('scrim').hidden = true;
};
byId('sidebar-close').addEventListener('click', closeMobileDrawer);
byId('scrim').addEventListener('click', closeMobileDrawer);
byId('inbox-count-chip').addEventListener('click', () => {
  if (ui.view !== 'chat') setView('chat');
  byId('inbox-pane')?.scrollIntoView({ behavior: 'smooth', block: 'start' });
});
byId('board-toggle').addEventListener('click', () => {
  setView(ui.view === 'board' ? 'chat' : 'board');
});
byId('nav-view-chat').addEventListener('click', () => setView('chat'));
byId('nav-view-board').addEventListener('click', () => setView('board'));

byId('composer').addEventListener('submit', sendMessage);
byId('clear-btn').addEventListener('click', openClear);
byId('msg-input').addEventListener('keydown', onMsgInputKeydown);
byId('scroll-lane').addEventListener('scroll', updateScrollBottomBtn);
byId('scroll-bottom-btn').addEventListener('click', scrollToBottomNow);
byId('pair-form').addEventListener('submit', submitPair);
byId('pair-toggle').addEventListener('click', () => {
  byId('pair-card').hidden = !byId('pair-card').hidden;
});
byId('load-older').addEventListener('click', async () => {
  const res = await api('GET', '/v1/manager/messages?limit=200');
  if (res.ok && res.data) {
    ui.hasMore = false;
    ui.cursor = res.data.next_cursor || ui.cursor;
    ui.sessionID = res.data.session_id || ui.sessionID;
    const prevTailID = ui.messages.at(-1)?.id || '';
    mergeFeedMessages(res.data.messages, true);
    const tailIdx = prevTailID ? ui.messages.findIndex(m => m.id === prevTailID) : -1;
    const hasNewTail = ui.messages.length > 0 && (!prevTailID || tailIdx !== ui.messages.length - 1);
    renderFeed(false, hasNewTail);
  }
});
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible') {
    refreshAll(false);
    connectSSE();
    fetchLimits(LIMITS_SOON_MS);
  } else {
    clearTimeout(ui.limitsTimer);
    disconnectSSE();
  }
});
setInterval(() => {
  if (document.visibilityState === 'visible' && (!ui.sseOpen || !ui.reachable)) refreshAll(false);
}, POLL_MS);

setInterval(() => { if (clearing()) renderClear(); }, 15000); // its minutes

refreshAll(true).finally(() => {
  connectSSE();
  fetchLimits(LIMITS_SOON_MS);
});
