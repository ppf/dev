'use strict';

const POLL_MS = 5000;
const QUIET_MS = 40000;
const TIMEOUT_MS = 6000;
const LIMITS_MS = 60000;
const LIMITS_SOON_MS = 8000; // the Mac has asked Codex and agy by then

const ui = {
  paired: true,
  reachable: true,
  view: 'chat', // 'chat' | 'board'
  boardLoaded: false,
  managerState: null,
  board: null,
  dialogs: [],
  dialogsDenied: false,
  pairOpen: false, // the pair card, opened on a paired device to pair it again
  messages: [],
  drawn: 0, // how many of messages the feed already shows
  seenIDs: new Set(),
  cursor: '',
  hasMore: false,
  sessionID: '',
  pendingAnswer: new Set(),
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
  byId('nav-empty').hidden = dialogs.length > 0 || qs.length > 0 || (ui.dialogsDenied && ui.paired);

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
  ui.view = nextView === 'board' ? 'board' : 'chat';
  const showBoard = ui.view === 'board';
  byId('board-pane').hidden = !showBoard;
  byId('scroll-lane').hidden = showBoard;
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
}

function jumpToCard(id) {
  if (ui.view !== 'chat') setView('chat');
  byId('shell').classList.remove('mobile-open');
  byId('scrim').hidden = true;
  document.getElementById(id)?.scrollIntoView({ behavior: 'smooth', block: 'center' });
}

function renderHeader() {
  const st = ui.managerState;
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
  if (min < 60) return `${min}m`;
  return min < 48 * 60 ? `${Math.floor(min / 60)}h` : `${Math.floor(min / 1440)}d`;
}

const limitSources = {
  'claude-statusline': 'status line',
  'codex-live': 'codex',
  'codex-rollout': 'codex session file',
  'agy-usage': 'agy usage',
  'selector.jsonl:rate_limit': 'limit hit',
};
const limitFrom = (source, at) => `${limitSources[source] || source}, ${limitAge(at)}`;

// limitCell is a window's [text, line below, tone].
function limitCell(l) {
  const left = l.remaining_pct;
  // Rounded down: neither 0% with some left nor the threshold itself on a low one
  const pct = left > 0 && left < 1 ? '<1%' : Math.floor(left) + '%';
  switch (l.state) {
    case 'unknown': return ['unknown', '', ''];
    case 'not_reported': return ['not reported', 'by Claude now', ''];
    case 'reset': return ['reset', `at ${limitClock(l.reset_at)}, no figure since`, ''];
    case 'out': return ['out', l.reset_at ? 'until ' + limitClock(l.reset_at) : 'reset unknown', 'hot'];
    case 'low': return [pct + ' low', l.reset_at ? 'resets ' + limitClock(l.reset_at) : '', 'wait'];
  }
  return [pct, l.reset_at ? 'resets ' + limitClock(l.reset_at) : 'not running', ''];
}

const limitOut = p => 'out' + (p.out_until ? ' until ' + limitClock(p.out_until) : ', reset unknown');

// limitShort is a pool's [text, tone] on the closed line: out, else its tighter window.
function limitShort(p) {
  const outs = [p.five_hour, p.week].filter(l => l.state === 'out');
  if (p.out || outs.length) {
    const last = outs.map(l => l.reset_at).filter(Boolean).sort((a, b) => new Date(b) - new Date(a))[0];
    return [limitOut({ out_until: p.out_until || last }), 'hot'];
  }
  const known = [p.five_hour, p.week].filter(l => l.remaining_pct != null).sort((a, b) => a.remaining_pct - b.remaining_pct);
  if (!known.length) return [[p.five_hour, p.week].some(l => l.state === 'reset') ? 'reset' : 'unknown', ''];
  const [text, , tone] = limitCell(known[0]);
  return [text, tone];
}

function limitNotes(p) {
  const [five, week] = [p.five_hour, p.week].map(l => l.at && l.source ? limitFrom(l.source, l.at) : '');
  const notes = [];
  if (five && week && five !== week) notes.push(['5 hours: ' + five], ['week: ' + week]);
  else if (five || week) notes.push([five || week]);
  // Else the window that is out says it
  if (p.out && p.five_hour.state !== 'out' && p.week.state !== 'out') {
    notes.push([limitOut(p) + (p.out_at ? ` (${limitFrom(p.out_source, p.out_at)})` : ''), 'hot']);
  }
  if (p.error) notes.push(['⚠ ' + p.error, 'wait']);
  return notes;
}

function renderLimits() {
  byId('limits').hidden = !ui.paired || (!ui.limits && !ui.limitsFailed);
  if (ui.limitsFailed) {
    byId('limits-line').replaceChildren(el('span', { class: 'wait' }, 'Usage limits can’t be read now'));
    byId('limits-rows').replaceChildren();
    return;
  }
  const pools = ui.limits || [];
  const sub = (text, tone) => text ? el('span', { class: ('limits-sub ' + (tone || '')).trim() }, text) : null;
  byId('limits-line').replaceChildren(...pools.map(p => {
    const [text, tone] = limitShort(p);
    return el('span', null, p.name + ' ', el('b', { class: tone }, text),
      p.error && el('span', { class: 'wait' }, ' ⚠', el('span', { class: 'sr-only' }, p.error)));
  }));
  byId('limits-rows').replaceChildren(...pools.map(p => el('tr', null,
    el('th', { scope: 'row' }, p.name, limitNotes(p).map(n => sub(...n))),
    [p.five_hour, p.week].map(l => {
      const [text, below, tone] = limitCell(l);
      return el('td', null, el('span', { class: tone }, text), sub(below));
    }))));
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
  let refocusInput = null;
  for (const { boss, item } of qs) {
    const k = `${boss}/${item.id}`;
    const busy = ui.pendingAnswer.has(k);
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
        ho?.approval_id && el('span', { class: 'tag ok' }, 'Approved')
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

function renderInbox() {
  renderDialogs();
  renderQuestions();
  const hasAny = (ui.dialogs?.length || 0) > 0 || collectQuestions().length > 0;
  byId('inbox-empty').hidden = hasAny || (ui.dialogsDenied && ui.paired) || ui.messages.length > 0;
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

function renderFeed(scrollToBottom = false) {
  const lane = byId('scroll-lane');
  const nearBottom = scrollToBottom || (lane.scrollHeight - lane.scrollTop - lane.clientHeight < 80);
  const feed = byId('feed');
  if (!ui.drawn) feed.replaceChildren();
  byId('load-older').hidden = !ui.hasMore || !ui.sessionID;

  if (!ui.messages.length) {
    feed.append(el('p', { class: 'quiet' },
      !ui.paired ? 'Pair this device to read the Manager stream.'
        : ui.managerState?.state === 'working' ? 'The Manager is working. Its messages show here.'
          : 'No Manager transcript messages in this session yet.'));
    return;
  }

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
  if (nearBottom) lane.scrollTop = lane.scrollHeight;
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

async function sendMessage(ev) {
  ev?.preventDefault();
  if (ui.sending) return;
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
    byId('send-status').textContent = res.data?.state ? `Delivery: ${res.data.state}` : 'Sent';
    await refreshAll(false);
    byId('scroll-lane').scrollTop = byId('scroll-lane').scrollHeight;
  } catch {
    setSendBanner('No reply from your Mac. Check Manager stream before retrying.');
    byId('send-status').textContent = '';
  } finally {
    ui.sending = false;
    byId('send-btn').disabled = false;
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
byId('msg-input').addEventListener('keydown', ev => {
  if (ev.key === 'Enter' && (ev.metaKey || ev.ctrlKey)) sendMessage(ev);
});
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
    mergeFeedMessages(res.data.messages, true);
    renderFeed(false);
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

refreshAll(true).finally(() => {
  connectSSE();
  fetchLimits(LIMITS_SOON_MS);
});
