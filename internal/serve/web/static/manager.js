'use strict';

const POLL_MS = 5000;
const QUIET_MS = 40000;
const TIMEOUT_MS = 6000;
const REPLY_TIMEOUT_MS = 15000; // the Mac waits for the prompt to take the key
const SEND_IMAGES_TIMEOUT_MS = 60000;
const LIMITS_MS = 60000;
const LIMITS_SOON_MS = 8000; // the Mac has asked Codex and agy by then
const LIMITS_OLD_MS = 15 * 60000; // a figure older than this says so
const UNDO_MS = 5 * 60000; // how long a task's card offers to take its button back
const MAX_IMAGES = 4;
const MAX_IMAGE_BYTES = 5 * 1024 * 1024;
const MAX_IMAGE_LONG_SIDE = 2576;
const ALLOWED_IMAGE_MIME = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);
const WEB_IMAGE_ID_RE = /^web-[0-9a-f]{32}-[1-4]\.(?:png|jpg|webp|gif)$/;
const MSG_PLACEHOLDER = 'Ask Manager anything, paste (⌘V) or drop images…';
const DEFAULT_DECISIONS_LIMIT = 4;
const MAX_RATING_WHY_NOT = 500;
const MAX_VOICE_SECONDS = 300;
const TRANSCRIBE_TIMEOUT_MS = 180000;
const VOICE_MIME_CANDIDATES = ['audio/mp4', 'audio/webm;codecs=opus', 'audio/webm'];
const QUEUE_REASON_LABELS = {
  working: 'Manager pracuje — wyśle się automatycznie',
  terminal_draft: 'Czeka na puste pole w terminalu',
  dialog: 'Czeka na zamknięcie dialogu w terminalu',
  clearing: 'Trwa czyszczenie kontekstu — wyśle się po nim',
  offline: 'Manager zamknięty — wyśle się po uruchomieniu',
};

const ui = {
  paired: true,
  reachable: true,
  view: 'chat', // 'chat' | 'board' | 'rules'
  boardLoaded: false,
  managerState: null,
  board: null,
  boardDenied: false,
  boardFailed: false, // the Mac's last answer was an error
  dialogs: null, // null: not read yet
  dialogsDenied: false,
  dialogsFailed: false,
  dialogsSeq: 0, // the last list of prompts asked for
  boardSeq: 0,
  boardEtag: '', // ui.board's
  dialogsKey: null, // the state's prompts and decisions versions the lists shown were read at
  decisionsKey: null,
  refreshing: null, // the refresh running, and the one queued after it: one at a time
  refreshNext: null,
  boardRead: 0, // board snapshots up to this one are out of date
  dialogsRead: 0, // lists up to this one are out of date
  confirming: null, // { id, num }: the option asked about once more
  pendingReply: new Set(),
  dialogResults: [],
  askDrafts: new Map(), // by dialogID: the answers picked and typed, not sent yet; kept off the list too: a reload of dev serve brings a question back
  askSwitching: false,
  dialogsLaid: '', // what the dialogs' list shows
  cardsLaidAt: 0, // since when the inbox's cards lie where they do
  pairOpen: false, // the pair card, opened on a paired device to pair it again
  messages: [],
  drawn: 0, // how many of messages the feed already shows
  unreadBelow: false,
  followBottom: true, // the reader is at the lane's end: new messages are followed
  place: [], // messages in view and where they were, to put them back when something above them changes
  laneTop: 0, // where the page itself last scrolled to
  laneHeight: 0, // the lane's scrollHeight then
  savedScrollTop: null,
  drawerSavedScrollTop: null,
  drawerTriggerEl: null,
  pendingScrollBottom: false, // a message came while the board covered the lane
  inboxOpener: null, // what opened the inbox drawer
  receipt: '', // the last answer sent from the inbox
  seenIDs: new Set(),
  cursor: '',
  hasMore: false,
  sessionID: '',
  sentDraft: '', // the draft being sent, or the last one sent
  draftReplaced: false,
  pendingAnswer: new Set(),
  taskBusy: new Map(), // a task's key → the button being sent
  taskErrors: new Map(), // a task's key → why its button wasn't taken
  acted: new Map(), // a task's key → the last board read that may not know of its button yet
  undos: [], // the strips left by tasks' buttons, see taskAct
  undoTimer: 0,
  pendingStop: new Set(),
  pendingRate: new Set(),
  pendingQueueCancel: new Set(),
  queueThumbs: new Map(), // queued item's id → its thumbnails
  queueClearingAll: false,
  statusTimer: 0,
  pendingRateVerdict: {},
  pendingOverrule: new Set(),
  expandedDecisions: new Set(),
  expandedCmds: new Set(),
  nowrapCmds: new Set(),
  bossesDrawn: '',
  bossesOpen: new Set(),
  workerOpen: '', // the workerKey of the worker whose details show
  addressee: '', // the last one referTo put in the draft
  putDraft: '', // the draft when all of it was put there by a worker's button
  disagreeOpen: new Set(),
  disagreeDrafts: {},
  disagreePickDrafts: {},
  overruleOpen: new Set(),
  overruleDrafts: {},
  decisionsFilter: 'unrated', // 'unrated' | 'all' | 'auto'
  autoAuditFilter: 'all', // 'all' | 'decided' | 'stopped'
  autoAudit: [],
  autoAuditTotal: 0,
  autoAuditSeq: 0,
  autoModeKey: null,
  autoModeBusy: false,
  autoModeTimer: null,
  decisionsError: '',
  decisions: [],
  decisionsTotal: 0,
  decisionsHasMore: false,
  hiddenJournals: [], // projects whose decision journal the server couldn't offer: [{ project, why }]
  decisionsLimit: 100,
  decisionsSeq: 0,
  decisionsAt: 0, // when they were read, seconds
  handoffsLimit: 100,
  loadingMoreHandoffs: false,
  stateSeq: 0,
  policyBusy: false,
  customDrafts: {},
  pendingMsgID: '',
  pendingMsgKey: '',
  attachments: [], // { id, name, type, blob, sizeBytes, resized, bitmap }
  nextAttachID: 1,
  attachPending: 0,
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
  voice: { state: 'idle', starting: false, seconds: 0, startedAt: 0, timer: 0, recorder: null, stream: null, chunks: [], mimeType: '' },
  lightbox: { open: false, items: [], index: 0, triggerEl: null },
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
function formatDateTime(unix) {
  if (!unix) return '';
  const d = new Date(unix * 1000);
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

function makeMsgId() {
  if (globalThis.crypto?.randomUUID) return globalThis.crypto.randomUUID();
  return 'm-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2, 10);
}

async function api(method, path, body, timeoutMs = TIMEOUT_MS, extraHeaders = null) {
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), timeoutMs);
  try {
    const headers = { 'X-Dev-Page': '1', ...extraHeaders };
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
    return { status: res.status, ok: res.ok, data, unread: res.headers?.get('X-Dev-Unread') === '1', etag: res.headers?.get('ETag') || '' };
  } finally {
    clearTimeout(timer);
  }
}

async function apiFormData(method, path, formData, timeoutMs = SEND_IMAGES_TIMEOUT_MS) {
  const ctl = new AbortController();
  const timer = setTimeout(() => ctl.abort(), timeoutMs);
  try {
    const res = await fetch(path, {
      method,
      headers: { 'X-Dev-Page': '1' },
      body: formData,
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

const isDecision = item => !!item.options?.length;

// waitingItems are the open items that wait on the user, by the mark the server set (todo.Shown.WaitsOnUser).
function waitingItems() {
  const out = [];
  for (const list of (ui.board?.lists || [])) {
    for (const it of (list.items || [])) {
      const k = `${list.boss}/${it.id}`;
      if (it.waiting && !(ui.acted.get(k) >= ui.boardRead)) out.push({ boss: list.boss, closed: !!list.closed, item: it });
    }
  }
  const now = Date.now();
  return out.sort((a, b) => waitOrder(a.item, b.item, now));
}

function plural(n, one, few, many) {
  return `${n} ${n === 1 ? one : n % 10 > 1 && n % 10 < 5 && !(n % 100 > 11 && n % 100 < 15) ? few : many}`;
}

// promptHolds: item waits on the user by prompt d, so the two are one matter, as in dev todo --all --waiting (itemHolds).
function promptHolds(d, item) {
  return item.status === 'blocked' && item.status_on === d.session
    || !!item.asking && d.session === 'manager' && d.tool === 'AskUserQuestion';
}

function waitingCount() {
  const items = waitingItems();
  return items.length + (ui.dialogs || []).filter(d => !items.some(x => promptHolds(d, x.item))).length;
}

// collectQuestions are the waiting items with a card of their own: a worker's prompt shows its item itself.
function collectQuestions() {
  return waitingItems().filter(({ item }) => item.status !== 'blocked' || !(ui.dialogs || []).some(d => promptHolds(d, item)));
}

// unreadLists names the bosses whose list or workers the Mac couldn't read: something there may wait too.
function unreadLists() {
  return (ui.board?.lists || []).filter(l => l.error || (l.items || []).some(it => !it.done && !it.quiet && !it.status)).map(l => l.boss);
}

// unreadNote says what of the inbox couldn't be read, so that a missing card isn't taken for nothing waiting; '' for none.
function unreadNote() {
  if (!ui.paired) return '';
  const lists = unreadLists();
  return [
    lists.length && `Nie odczytano wszystkiego z: ${lists.join(', ')}. Coś jeszcze może tam czekać.`,
    ui.boardDenied && 'To urządzenie nie ma dostępu do list bossów.',
    ui.boardFailed && 'Mac nie odczytał list bossów. Widać ostatnie znane.',
    ui.dialogsFailed && 'Mac nie odczytał wszystkich pytań z terminala. Coś jeszcze może tam czekać.',
  ].filter(Boolean).join(' ');
}

function renderSidebarNav(qs) {
  const nav = byId('nav-decisions');
  nav.replaceChildren();
  const dialogs = ui.dialogs || [];
  const unread = unreadNote();
  // "Nothing waits" is said only of a board and dialogs this pairing has read
  const none = ui.paired && !!ui.board && !!ui.dialogs && !ui.dialogsDenied && !unread && !dialogs.length && !qs.length;
  byId('nav-empty').hidden = !none;
  byId('inbox-empty').hidden = !none || ui.undos.length > 0;

  const entry = (dot, label, key) => nav.append(el('button', {
    type: 'button',
    class: 'nav-dec-item',
    onclick: () => openInbox(byId('sidebar-open'), key),
  }, el('span', { class: 'nav-dot' + dot, 'aria-hidden': 'true' }), el('span', null, label)));
  if (unread) entry(' urgent', 'Nie odczytano wszystkiego', '');
  if (ui.paired && ui.dialogsDenied) entry(' urgent', 'Pytania z terminala: brak dostępu', '');
  for (const d of dialogs) entry(' urgent', `${d.session}: ${d.title || d.tool || 'pytanie z terminala'}`, 'dialog:' + dialogKey(d));
  for (const { boss, item } of qs) {
    entry('', `${item.hand_on ? `Przekazanie → ${item.hand_on.target_boss}` : `${boss} #${item.id}`}: ${item.text}`, `ask:${boss}/${item.id}`);
  }
}

function setView(nextView) {
  closeInbox(false);
  const wasAway = ui.view !== 'chat'; // the board or the rules took the chat's place
  ui.view = ['board', 'rules'].includes(nextView) ? nextView : 'chat';
  const away = ui.view !== 'chat', showBoard = ui.view === 'board', showRulesPane = ui.view === 'rules';
  const lane = byId('scroll-lane');
  if (!wasAway && away) {
    if (isMobileDrawerOpen() && ui.drawerSavedScrollTop != null) {
      lane.scrollTop = ui.drawerSavedScrollTop;
      ui.laneTop = lane.scrollTop;
      notePlace();
    } else {
      onLaneScroll();
    }
    ui.savedScrollTop = lane.scrollTop;
  }
  byId('board-pane').hidden = !showBoard;
  byId('rules-pane').hidden = !showRulesPane;
  byId('crumb-rules').hidden = !showRulesPane;
  lane.hidden = away;
  byId('composer-dock').hidden = away;

  const toggle = byId('board-toggle');
  toggle.setAttribute('aria-pressed', String(showBoard));
  toggle.textContent = showBoard ? 'Czat' : 'Tablica';
  byId('nav-view-chat').classList.toggle('is-active', !away);
  byId('nav-view-board').classList.toggle('is-active', showBoard);
  byId('nav-view-rules').classList.toggle('is-active', showRulesPane);
  closeMobileDrawer({ restoreScroll: !away && !wasAway });

  if (showBoard && !ui.boardLoaded) {
    byId('board-frame').src = '/?embed=1';
    ui.boardLoaded = true;
  }
  if (showRulesPane) showRules(); // rules.js
  if (wasAway && !away) {
    markCutCommands();
    if (ui.pendingScrollBottom) {
      scrollToBottomNow();
    } else {
      if (ui.savedScrollTop != null) lane.scrollTop = ui.savedScrollTop;
      keepPlace();
      updateScrollBottomBtn();
    }
  }
}

function renderHeader() {
  const st = ui.managerState;
  const isTest = !!(st?.test_mode || ui.board?.test_mode);
  const tb = byId('test-banner');
  if (tb) tb.hidden = !isTest;
  const badge = byId('test-badge');
  if (badge) badge.hidden = !isTest;
  const waits = ui.paired ? waitingCount() : 0;
  document.title = (isTest ? '[TEST] ' : '') + (waits ? `(${waits}) ` : '') + 'Manager — dev';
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
  renderBosses();
  byId('waiting-count').textContent = waits || '';
  const text = waits ? 'Czeka na Ciebie: ' + waits : 'Czeka na Ciebie';
  byId('inbox-title').textContent = text;
  const tasks = qs.filter(({ item }) => !isDecision(item)).length, decisions = waits - tasks;
  const split = byId('inbox-split');
  split.hidden = !waits;
  split.textContent = !waits ? '' : [
    decisions && plural(decisions, 'decyzja', 'decyzje', 'decyzji'),
    tasks && plural(tasks, 'zadanie', 'zadania', 'zadań'),
  ].filter(Boolean).join(' · ');
  const later = ui.paired ? putOff() : 0;
  byId('inbox-foot').hidden = !later;
  byId('inbox-foot').textContent = later ? `Odłożone: ${later}. ${later === 1 ? 'Wróci' : 'Wrócą'} tu w swoim dniu.` : '';
  const unread = !!unreadNote();
  // The panel must be in reach to turn notifications on or off, with nothing waiting too
  const quiet = !waits && !unread && !ui.undos.length;
  const pushText = pushBar();
  byId('inbox-bar').hidden = quiet && !pushText;
  byId('inbox-bar').classList.toggle('calm', quiet); // nothing waits: no alarm colour
  byId('inbox-bar-text').textContent = quiet ? pushText : waits || !unread ? text : 'Nie odczytano wszystkiego';

  if (!ui.paired) byId('limits').hidden = true;
  renderClear();
  renderQueue();
  renderAutoMode();
  renderDecisionsInbox();
  byId('pair-toggle').hidden = ui.paired;
  byId('pair-card').hidden = ui.paired && !(ui.dialogsDenied && ui.pairOpen);
  renderSidebarNav(qs);
}

function formatAutoUntilHHMM(iso) {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

function renderAutoMode() {
  if (ui.autoModeTimer) {
    clearTimeout(ui.autoModeTimer);
    ui.autoModeTimer = null;
  }
  const st = ui.managerState;
  const am = st?.auto_mode || null;
  const untilMs = am?.until ? Date.parse(am.until) : NaN;
  const expired = Number.isFinite(untilMs) && Date.now() >= untilMs;
  const active = !!(ui.paired && am && am.active && !expired);
  const banner = byId('auto-mode-banner');
  const bannerText = byId('auto-mode-banner-text');
  const offBtn = byId('auto-mode-off-btn');
  if (banner) {
    banner.hidden = !active;
    if (active && bannerText) {
      const hhmm = formatAutoUntilHHMM(am.until);
      const parts = [hhmm ? `Auto Mode (do ${hhmm})` : 'Auto Mode'];
      if (am.bot_id) parts.push(am.bot_id);
      if (am.consecutive > 0) parts.push(`${am.consecutive} kolejnych`);
      bannerText.textContent = parts.join(' · ');
    }
    if (offBtn) offBtn.disabled = !!ui.autoModeBusy;
  }
  const enableRow = byId('auto-mode-enable-row');
  const onBtn = byId('auto-mode-on-btn');
  if (enableRow) {
    enableRow.hidden = !(ui.paired && !active && !!st?.may_enable_auto_mode);
    if (onBtn) onBtn.disabled = !!ui.autoModeBusy;
  }
  if (active && Number.isFinite(untilMs)) {
    const delay = Math.min(Math.max(0, untilMs - Date.now()) + 250, 2147483647);
    ui.autoModeTimer = setTimeout(() => {
      ui.autoModeTimer = null;
      renderAutoMode();
      if (ui.paired && typeof refreshManager === 'function') refreshManager();
    }, delay);
  }
}

async function disableAutoMode() {
  if (ui.autoModeBusy) return;
  ui.autoModeBusy = true;
  renderAutoMode();
  try {
    const res = await api('POST', '/v1/manager/auto-mode/off', {});
    if (res.ok && res.data && ui.managerState) {
      ui.managerState.auto_mode = res.data;
    } else if (!res.ok) {
      setSendBanner(res.data?.error || 'Nie udało się wyłączyć Auto Mode.');
    }
  } catch {
    setSendBanner('Brak odpowiedzi z Maca podczas wyłączania Auto Mode.');
  } finally {
    ui.autoModeBusy = false;
    renderAutoMode();
    refreshManager();
  }
}

async function enableAutoMode() {
  if (ui.autoModeBusy) return;
  ui.autoModeBusy = true;
  renderAutoMode();
  try {
    const sel = byId('auto-mode-duration');
    const duration = sel?.value || '1h';
    const res = await api('POST', '/v1/manager/auto-mode/on', { duration });
    if (res.ok && res.data && ui.managerState) {
      ui.managerState.auto_mode = res.data;
    } else if (!res.ok) {
      setSendBanner(res.data?.error || 'Nie udało się włączyć Auto Mode.');
    }
  } catch {
    setSendBanner('Brak odpowiedzi z Maca podczas włączania Auto Mode.');
  } finally {
    ui.autoModeBusy = false;
    renderAutoMode();
    refreshManager();
  }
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
// The panel leaves out what has no figure to show, dev limits still lists it
const limitSays = l => l.state === 'out' || limitHas(l);
const limitPool = p => p.out || p.error || limitSays(p.five_hour) || limitSays(p.week);
// Rounded down: neither 0% with some left nor the threshold itself on a low one
const limitNumber = l => l.remaining_pct > 0 && l.remaining_pct < 1 ? '<1%' : Math.floor(l.remaining_pct) + '%';
const limitPct = l => limitNumber(l) + (l.state === 'low' ? ' low' : '');
const limitTone = l => ({ out: 'hot', low: 'wait' })[l.state] || '';
const limitOut = until => 'out' + (until ? ' until ' + limitClock(until) : ', reset unknown');

const limitOutFigure = p => ({ source: p.out_source, at: p.out_at });

// limitShort is a pool's [text, tone, figure] on the closed line: out, else its tighter window.
function limitShort(p) {
  if (p.out) return [limitOut(p.out_until), 'hot', limitOutFigure(p)];
  const [l] = [p.five_hour, p.week].filter(limitHas).sort((a, b) => a.remaining_pct - b.remaining_pct);
  if (!l) return ['', ''];
  return [limitPct(l) + (l.state === 'low' ? ', ' : ' ') + (l === p.week ? 'week' : '5h'), limitTone(l), l];
}

function limitCell(label, l) {
  let body;
  if (l.state === 'out') body = el('span', { class: 'limits-say hot' }, limitOut(l.reset_at));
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
  if (l.state === 'reset') return 'no figure since the reset, ' + limitClock(l.reset_at);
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

function compactLimits(pools) {
  return [['claude', 'Claude'], ['codex', 'Codex'], ['agy-gemini', 'Gemini']].map(([pool, name], i) => {
    const p = pools.find(p => p.pool === pool);
    const [, tone, figure] = p ? limitShort(p) : [];
    const read = limitRead(figure);
    const value = p?.out ? 'out' : figure ? limitNumber(figure) : '—';
    const status = !figure ? ' unknown' : tone === 'wait' ? ' low' : '';
    return el('span', null, (i ? ' · ' : '') + name + ' ',
      el('b', { class: tone, title: read || null }, value),
      el('span', { class: 'sr-only' }, status, read && ', ' + read),
      p && limitWarn(p));
  });
}

function renderLimits() {
  const pools = (ui.limits || []).filter(p => p.pool !== 'opencode' && p.pool !== 'agy-claude' && limitPool(p));
  byId('limits').hidden = !ui.paired || (!pools.length && !ui.limitsFailed);
  byId('limits-table').hidden = ui.limitsFailed;
  byId('limits-read').className = ui.limitsFailed ? 'wait' : '';
  if (ui.limitsFailed) {
    byId('limits-line').replaceChildren(el('span', { class: 'wait' }, 'Usage limits can’t be read now'));
    byId('limits-read').textContent = 'can’t be read now';
    byId('limits-rows').replaceChildren();
    ui.limitRows = [];
    return;
  }
  const line = narrow.matches ? compactLimits(pools) : pools.map(p => {
    const [text, tone, figure] = limitShort(p), read = limitRead(figure);
    return el('span', null, p.name + ' ', el('b', { class: tone }, text), read && ', ' + read, limitWarn(p));
  });
  byId('limits-line').replaceChildren(...line);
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
    row.five.replaceChildren(...(limitSays(p.five_hour) ? [limitCell('5 hours', p.five_hour)] : []));
    row.week.replaceChildren(...(limitSays(p.week) ? [limitCell('Week', p.week)] : []));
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
  if (b.textContent !== msg) ui.cardsLaidAt = Date.now(); // it moves the cards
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
  ui.receipt = '';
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
      setInboxBanner(res.data?.error || 'To urządzenie nie ma prawa odpowiadać.', 'err');
      return;
    }
    if (!res.ok) {
      setInboxBanner(res.data?.error || `Nie wysłano odpowiedzi (${res.status}).`, 'err');
      return;
    }
    delete ui.customDrafts[k];
    ui.receipt = `Wysłano do ${boss}: „${option || text}”`;
    await refreshAll();
    if (inboxShown() && (!document.activeElement || document.activeElement === document.body)) byId('inbox-title').focus({ preventScroll: true }); // its card is gone
  } catch {
    setInboxBanner('Mac nie odpowiedział na czas. Odśwież, zanim spróbujesz ponownie.', 'warn');
  } finally {
    ui.pendingAnswer.delete(k);
    renderInbox();
  }
}

// putOff counts the user's own items whose start date is still to come.
function putOff() {
  const now = Date.now() / 1000;
  return (ui.board?.lists || []).flatMap(l => l.items || []).filter(it => !it.done && !it.quiet && !it.waiting && it.assignee?.kind === 'you' && it.start_at > now).length;
}

function tomorrow() {
  const d = new Date();
  return new Date(d.getFullYear(), d.getMonth(), d.getDate() + 1);
}

// taskButtons are the buttons of the user's own task: the Mac refuses a start date past its deadline, and starts only a
// To do card. None for an item that only waits on the user, or of a desktop app boss.
function taskButtons(boss, item) {
  if (isDecision(item) || item.assignee?.kind !== 'you' || boss.startsWith('local_')) return [];
  const ends = Math.min(item.due || Infinity, item.until || Infinity);
  return ['done', ends > tomorrow() / 1000 && 'later', item.column === 'todo' && 'back'].filter(Boolean);
}

const toManager = t => t.boss === 'manager' || t.closed;
const taskLabel = (act, t) => ({ done: 'Zrobione', later: 'Odłóż', back: toManager(t) ? 'Oddaj managerowi' : 'Oddaj bossowi' })[act];

// refusal is why the Mac didn't take a task's button, in Polish where its words are known.
function refusal(res, boss) {
  const why = res.data?.error || '';
  if (/already taken up/.test(why)) return `${boss} już to wziął.`;
  if (/ now, not "|changed while it was read|again since|changed since|^no (open|ticked) item/.test(why)) return 'pozycja zmieniła się na Macu.';
  if (/being cleared/.test(why)) return 'manager jest właśnie czyszczony. Spróbuj za chwilę.';
  if (/no manager takes it|manager is closed/.test(why)) return 'manager jest zamknięty, nie ma kto tego wziąć.';
  if (/^no list for /.test(why)) return `lista ${boss} jest niedostępna na Macu.`;
  if (/^not done: see dev serve/.test(why)) return 'błąd na Macu, szczegóły są w logu dev serve.';
  return why || `błąd ${res.status}.`;
}

const NO_REPLY = 'Mac nie odpowiedział na czas. Sprawdź, czy zapisał, zanim spróbujesz ponownie.';

// postTask posts a task's button or its undo; '' when the Mac took it, else why not. final: trying again won't help.
async function postTask(path, { boss, item }, extra, failed) {
  let res;
  try {
    res = await api('POST', path, { boss, id: item.id, text: item.text, ...extra }, REPLY_TIMEOUT_MS);
  } catch {
    return { error: NO_REPLY };
  }
  if (res.ok) return { error: '', data: res.data };
  if (res.status === 401 || res.status === 403) {
    ui.paired = false;
    setInboxBanner(res.data?.error || 'To urządzenie nie ma prawa zmieniać zadań.', 'err');
  }
  return { error: `${failed}: ${refusal(res, boss)}`, final: res.status === 404 || res.status === 409 };
}

function focusTask(k) {
  if (!inboxShown() || document.activeElement && document.activeElement !== document.body) return;
  const btn = [...byId('tasks-list').querySelectorAll('[data-task-btn]')].find(b => b.dataset.taskBtn === k && !b.disabled);
  (btn || byId('inbox-title')).focus({ preventScroll: true });
}

// clearInboxNotes ends what the inbox said of the last button.
function clearInboxNotes() {
  ui.receipt = '';
  setInboxBanner('');
}

// taskAct sends button act of task t. Taken, the card becomes a strip that offers to undo it: t, the act, when the strip
// ends, the start it made, and the cards that lay before it, the nearest first.
async function taskAct(t, act) {
  const k = `${t.boss}/${t.item.id}`;
  if (ui.taskBusy.has(k)) return;
  ui.taskBusy.set(k, act);
  ui.taskErrors.delete(k);
  clearInboxNotes();
  renderInbox();
  const startAt = tomorrow() / 1000;
  const [path, extra] = {
    done: ['/v1/done'],
    later: ['/v1/schedule', { start_at: startAt }],
    back: ['/v1/start'],
  }[act];
  const { error, data } = await postTask(path, t, extra, 'Nie zapisano');
  ui.taskBusy.delete(k);
  if (error) ui.taskErrors.set(k, error);
  else {
    const keys = [...byId('tasks-list').children].map(c => c.dataset.key);
    ui.acted.set(k, ui.boardSeq);
    ui.undos = ui.undos.filter(u => u.k !== k);
    ui.undos.push({ ...t, k, act, startedAt: data?.started_at, startAt, until: Date.now() + UNDO_MS, before: keys.slice(0, Math.max(0, keys.indexOf('ask:' + k))).reverse(), busy: false, error: '', final: false });
  }
  renderInbox();
  focusTask(k);
  if (ui.paired) await boardOnTick();
}

async function undoTask(u) {
  if (u.busy) return;
  u.busy = true;
  u.error = '';
  clearInboxNotes();
  renderInbox();
  const [path, extra] = {
    done: ['/v1/reopen'],
    later: ['/v1/schedule', { start_at: u.item.start_at || 0, start_from: u.startAt }],
    back: ['/v1/unstart', { started_at: u.startedAt }],
  }[u.act];
  const { error, final, data } = await postTask(path, u, extra, 'Nie cofnięto');
  if (data?.untold) ui.receipt = `Cofnięto #${u.item.id}, ale ${data.untold} nie dostał o tym notatki. Daj mu znać.`;
  if (ui.paired) await boardOnTick(); // the strip stays until its card is back
  u.busy = false;
  if (error) [u.error, u.final] = [error, !!final];
  else ui.undos = ui.undos.filter(x => x !== u);
  renderInbox();
  focusTask(u.k);
}

// dropUndos ends the strips whose time is up, and those whose task waits again, and the errors of tasks gone since.
function dropUndos() {
  for (const [k, seq] of ui.acted) if (ui.boardRead > seq) ui.acted.delete(k);
  const waits = new Set(waitingItems().map(x => `${x.boss}/${x.item.id}`));
  ui.undos = ui.undos.filter(u => u.busy || u.until > Date.now() && !waits.has(u.k));
  const unread = unreadLists();
  for (const [k, error] of ui.taskErrors) {
    if (!ui.board || waits.has(k) || unread.some(boss => k.startsWith(boss + '/'))) continue;
    ui.taskErrors.delete(k);
    if (error === NO_REPLY) ui.receipt = `${k.replace('/', ' #')} już na Ciebie nie czeka, choć Mac nie odpowiedział na czas. Sprawdź na tablicy.`;
  }
  clearTimeout(ui.undoTimer);
  if (ui.undos.length) ui.undoTimer = setTimeout(renderInbox, Math.max(1000, Math.min(...ui.undos.map(u => u.until)) - Date.now()));
}

function undoStrip(u) {
  const [title, hint] = {
    done: ['Zrobione', `${toManager(u) ? 'Manager' : u.boss} dostanie notatkę.`],
    later: ['Odłożone do jutra', 'Jutro wróci tutaj. Nikt nie dostał notatki.'],
    back: [toManager(u) ? 'Oddane managerowi' : 'Oddane bossowi', 'Jeśli nikt nie weźmie tego w 10 minut, wróci tutaj.'],
  }[u.act];
  return el('article', { class: 'qcard undo', role: 'status', 'data-key': 'ask:' + u.k },
    el('div', { class: 'undo-text' },
      el('p', { class: 'qtitle' }, title),
      el('p', { class: 'qctx' }, `#${u.item.id} ${u.item.text}`),
      el('p', { class: 'hint' }, u.error || hint)),
    !u.final && el('button', {
      type: 'button', class: 'btn', disabled: u.busy, 'data-task-btn': u.k, 'aria-label': 'Cofnij: ' + u.item.text, onclick: settled(() => undoTask(u)),
    }, u.busy ? 'Cofam…' : 'Cofnij'));
}

// placeStrips puts the strips among the tasks' cards, each where its card was.
function placeStrips(rows, previous) {
  for (const u of ui.undos) {
    const state = JSON.stringify([u.act, u.until, u.busy, u.error]);
    let strip = previous.get('ask:' + u.k);
    if (cardState.get(strip) !== state) {
      strip = undoStrip(u);
      cardState.set(strip, state);
      ui.cardsLaidAt = Date.now();
    }
    const at = u.before.map(key => rows.findIndex(r => r.dataset.key === key)).find(i => i >= 0) ?? -1;
    const same = rows.findIndex(r => r.dataset.key === 'ask:' + u.k); // only while its undo is on its way
    if (same >= 0) rows.splice(same, 1, strip);
    else rows.splice(at + 1, 0, strip);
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
        p(`Started at ${formatTime(s.started)}. You can close this page, it goes on. Messages you send now queue automatically` +
          (s.step === 'proof' ? '. Answers to asks reach it now.' : '; asks can be answered once the new conversation starts.')),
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
        p('This takes a few minutes. Messages you send while it runs will queue automatically.'),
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
  const reasonText = String(s.reason || '');
  const reason = reasonText && el('p', { class: 'err' }, reasonText.charAt(0).toUpperCase() + reasonText.slice(1));
  const gone = !ui.managerState.running;
  const left = text => p(gone ? 'The manager isn’t running any more. These files stay on your Mac.' : 'Left to do: ' + text);
  const again = button('Try again', openClear, false, gone);
  const fill = button('Put the proof prompt in the box', () => {
    const input = byId('msg-input');
    input.value = input.value.trim() ? input.value.trimEnd() + '\n\n' + s.prompt : s.prompt;
    renderComposerState();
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
  input.disabled = false;
  input.placeholder = MSG_PLACEHOLDER;
  renderComposerState();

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
  if (ui.view !== 'chat') setView('chat');
  closeInbox(false);
  byId('pair-card').scrollIntoView({ block: 'center' });
  byId('pair-code').focus();
}

const BOSS_STATES = new Set(['idle', 'working', 'waiting', 'limit', 'rate_limited', 'error', 'offline']);

function normalizeBossState(raw) {
  const s = String(raw || '').trim();
  return BOSS_STATES.has(s) ? s : 'idle';
}

function renderBosses() {
  const st = ui.managerState;
  const bosses = Array.isArray(st?.bosses) ? st.bosses : [];
  const count = bosses.length > 0 ? bosses.length : (st?.active_bosses || 0);
  const pill = byId('bosses-pill');
  if (pill) pill.textContent = `${count} active ${count === 1 ? 'boss' : 'bosses'}`;

  const box = byId('bosses-box');
  const listEl = byId('bosses-list');
  const emptyEl = byId('bosses-empty');
  const countEl = byId('bosses-count');
  if (!box || !listEl || !emptyEl) return;

  if (!ui.paired || !st) {
    box.hidden = true;
    ui.bossesDrawn = '';
    return;
  }
  box.hidden = false;
  if (countEl) countEl.textContent = String(bosses.length);

  const all = bosses.flatMap(b => (b?.workers || []).map(w => [workerKey(b.name, w), w]));
  if (!all.some(([key]) => key === ui.workerOpen)) ui.workerOpen = '';
  const sig = JSON.stringify([bosses, ui.workerOpen, all.map(([key, w]) => workerTimes(w, key === ui.workerOpen))], (k, v) => k === 'active_at' ? undefined : v);
  if (sig === ui.bossesDrawn) return;
  ui.bossesDrawn = sig;

  for (const name of ui.bossesOpen) if (!bosses.some(b => b?.name === name)) ui.bossesOpen.delete(name);
  const focused = document.activeElement?.getAttribute?.('data-boss');
  const scrollEl = narrow.matches ? (byId('sidebar-scroll') || listEl) : listEl;
  const scrolled = scrollEl && typeof scrollEl.scrollTop === 'number' ? scrollEl.scrollTop : null;
  listEl.replaceChildren();
  if (bosses.length === 0) {
    listEl.hidden = true;
    emptyEl.hidden = false;
    if (scrolled !== null && scrollEl) scrollEl.scrollTop = scrolled;
    return;
  }

  listEl.hidden = false;
  emptyEl.hidden = true;
  listEl.append(...bosses.map(bossRow));
  if (focused) {
    const buttons = [...listEl.querySelectorAll('[data-boss]')];
    const at = k => buttons.find(n => n.getAttribute('data-boss') === k);
    // A worker's button that went leaves the focus on the worker
    (at(focused) || at(focused.split('\n', 2).join('\n')))?.focus({ preventScroll: true });
  }
  if (scrolled !== null && scrollEl) scrollEl.scrollTop = scrolled;
}

const WORKER_STATES = { working: 'Pracuje', idle: 'Bezczynny', waiting: 'Czeka', limit: 'Limit', error: 'Błąd', stuck: 'Utknął' };
const workerShown = w => w.stuck_since ? 'stuck' : w.state;
const workerKey = (boss, w) => boss + '\n' + w.name;
const minutesSince = at => Math.max(0, Math.floor(Date.now() / 60000 - at / 60));

function timeSpan(min) {
  if (min < 60) return `${min} min`;
  const h = Math.floor(min / 60);
  return h < 24 ? `${h} godz. ${min % 60} min` : `${Math.floor(h / 24)} d. ${h % 24} godz.`;
}

// workerTimes is what a worker's row says by the clock: how long it is stuck, and in its details its last activity
function workerTimes(w, open) {
  const stuck = w.stuck_since ? timeSpan(minutesSince(w.stuck_since)) : '';
  const at = w.stuck_since || w.active_at;
  if (!open) return { stuck, active: '' };
  if (!at) return { stuck, active: 'nieznana' };
  const min = minutesSince(at);
  return { stuck, active: min < 1 ? 'przed chwilą' : timeSpan(min) + ' temu' };
}

function workerRow(boss, w) {
  const key = workerKey(boss, w), open = ui.workerOpen === key, state = workerShown(w), times = workerTimes(w, open);
  const more = [times.stuck && times.stuck + ' bez aktywności', w.steps && `${w.steps_done || 0} z ${w.steps}`].filter(Boolean).join(' · ');
  return el('li', { class: 'sb-worker', 'data-state': state },
    bossButton(key, { class: 'worker-btn', 'aria-expanded': String(open), 'aria-controls': open && 'worker-details', onclick: () => openWorker(open ? '' : key) },
      el('span', { class: 'sb-worker-state' }, WORKER_STATES[state] || 'Nieznany'),
      el('span', { class: 'sb-worker-name' }, w.name),
      el('span', null, agentName(w)),
      w.task && el('span', { class: 'sb-worker-task' }, w.task),
      more && el('span', { class: 'sb-worker-more' }, more)),
    open && workerDetails(boss, key, w, state, times));
}

const agentName = w => w.agent === 'Agy' ? 'Antigravity' : w.agent;

function workerDetails(boss, key, w, state, times) {
  const fact = (name, value) => [el('dt', null, name), el('dd', null, value)];
  return el('div', { id: 'worker-details', class: 'worker-details' },
    el('dl', null,
      fact('Zadanie', w.task || 'brak na liście bossa'),
      fact('Stan', el('span', { class: state === 'stuck' ? 'is-stuck' : '' }, WORKER_STATES[state] || 'Nieznany')),
      fact('Ostatnia aktywność', times.active),
      fact('Model przy starcie', w.model || 'nie podano'),
      fact('Effort przy starcie', w.effort || 'nie podano')),
    state === 'stuck' && bossButton(key + '\nask', { class: 'btn primary', onclick: () => askAbout(boss, w) }, 'Wstaw prośbę o sprawdzenie'),
    bossButton(key + '\nrefer', { class: 'btn', onclick: () => referTo(boss, w) }, 'Odnieś się w czacie'),
    el('p', { class: 'hint' }, 'Tekst trafi do pola czatu. Wysyłasz Ty.'));
}

// bossButton is a button of the bosses' list, whose focus renderBosses keeps by its key
function bossButton(key, attrs, ...children) {
  return el('button', { type: 'button', 'data-boss': key, ...attrs }, ...children);
}

function openWorker(key) {
  ui.workerOpen = key;
  renderBosses();
  if (!key) return;
  byId('worker-details')?.scrollIntoView({ block: 'nearest' });
  refreshAll(false); // its last activity comes with no tick of its own
}

// referTo puts the worker's address before the draft, in place of the one put there before
function referTo(boss, w) {
  const to = `Do ${w.name} (${boss}): `, draft = ownDraft();
  const rest = ui.addressee && draft.startsWith(ui.addressee) ? draft.slice(ui.addressee.length) : draft;
  ui.addressee = to;
  putDraft(to + rest, 'Adresat jest w polu, nic nie wysłano');
  byId('msg-input').scrollTop = 0; // the address shows above a long draft
}

function askAbout(boss, w) {
  const text = `Sprawdź workera ${w.name} (${boss}): od ${timeSpan(minutesSince(w.stuck_since))} nie ma aktywności. Napisz, co go blokuje i co radzisz.`;
  const draft = ownDraft().trimEnd();
  putDraft(draft.includes(text) ? draft : draft ? draft + '\n' + text : text, 'Tekst jest w polu, nic nie wysłano');
}

// ownDraft is the draft without a text only putDraft wrote
function ownDraft() {
  const draft = byId('msg-input').value;
  return draft === ui.putDraft ? '' : draft;
}

function putDraft(text, note) {
  const input = byId('msg-input');
  ui.putDraft = ownDraft().trim() ? '' : text;
  ui.draftReplaced = true;
  input.value = text;
  renderComposerState();
  setView('chat'); // closes the menu's drawer too
  input.focus();
  input.setSelectionRange(text.length, text.length);
  flashSendStatus(note, 6000);
}

// Keep workers visible. A tap reveals full titles, including the boss's own work.
function bossRow(b) {
  const name = String(b?.name || '');
  const state = normalizeBossState(b?.state);
  const workers = [...(b?.workers || [])].sort((a, b) => Number(b.state === 'working') - Number(a.state === 'working'));
  const workerList = workers.length > 0 && el('ul', { class: 'sb-workers' }, workers.map(w => workerRow(name, w)));
  const covered = b?.line?.kind === 'working' && b.line.titles?.every(t => workers.some(w => w.state === 'working' && w.task === t));
  const line = covered ? null : b?.line || (state === 'idle' ? null : { kind: 'state', text: String(b?.label || state) });
  const titles = line?.titles || [];
  const head = [
    el('span', { class: 'sb-boss-name' }, name),
    el('span', { class: 'state-badge state-' + state }, state.replace(/_/g, ' ')),
    line && bossLine(line, state),
  ];
  if (!titles.length && !workers.some(w => w.task)) {
    return el('li', { class: 'sb-boss-item' }, el('div', { class: 'sb-boss-head' }, head), workerList);
  }

  const full = titles.length > 0 && el('ul', { class: 'sb-boss-full' }, titles.map(t => el('li', null, t)));
  const button = bossButton(name, { class: 'sb-boss-head' }, head);
  const show = () => {
    const open = ui.bossesOpen.has(name);
    if (full) full.hidden = !open;
    button.setAttribute('aria-expanded', String(open));
  };
  button.addEventListener('click', () => {
    if (!ui.bossesOpen.delete(name)) ui.bossesOpen.add(name);
    show();
  });
  show();
  return el('li', { class: 'sb-boss-item' }, button, full, workerList);
}

function bossLine(line, state) {
  const inline = (line.kind === 'working' || line.kind === 'done') && line.titles?.[0];
  const tone = line.kind === 'asks' || line.kind === 'limit' ? ' is-wait' : state === 'error' ? ' is-error' : '';
  return el('span', { class: 'sb-boss-line' + (line.kind === 'working' ? ' is-title' : '') },
    line.text && el('span', { class: 'sb-boss-text' + tone }, line.text),
    line.text && inline && el('span', { class: 'sb-boss-cut sb-boss-text' }, ' · '),
    inline && el('span', { class: 'sb-boss-cut sb-boss-title' }, inline),
    line.more > 0 && el('span', { class: 'sb-boss-cut sb-boss-text' }, ` · +${line.more}`));
}

function dialogKey(d) {
  return d.nonce || d.key || `${d.session || ''}:${d.tool || ''}`;
}

function formatPolishLines(n) {
  if (n === 1) return 'wiersz';
  const mod10 = n % 10;
  const mod100 = n % 100;
  if (mod10 >= 2 && mod10 <= 4 && (mod100 < 12 || mod100 > 14)) return 'wiersze';
  return 'wierszy';
}

// optionText is a permission prompt's option whole: desc is the rest of a label the worker's screen wrapped. Its lines
// stay apart: a space would change a path cut there
function optionText(o) {
  return o.label + (o.desc ? '\n' + o.desc : '');
}

const DONT_ASK = /don[’']t\s+ask\s+again/i;
const REDRAWN_MS = 600; // a second tap meant for what a button replaced does nothing for this long

function dialogID(d) {
  return `${d.session}\n${d.nonce}\n${d.key}\n${d.command_sha256 || ''}`;
}

// alwaysWords is the second question for option o, which allows more than the one call: no more than dev knows of it.
function alwaysWords(d, o) {
  const project = d.project ? `projekt ${d.project}` : 'cały projekt';
  switch (o.keeps) {
    case 'project': {
      const how = `Na stałe i na ${project}, także w innych worktree. Cofniesz to w .claude/settings.local.json projektu.`;
      if (DONT_ASK.test(optionText(o))) return { title: 'Nie pytać więcej?', how, yes: 'Tak, nie pytaj więcej' };
      return { title: 'Pozwalać na to zawsze?', how, yes: 'Tak, zawsze pozwalaj' };
    }
    case 'session':
      return { title: 'Pozwalać na to do końca sesji?', how: 'Do końca tej sesji workera.', yes: 'Tak, do końca sesji' };
    case 'mode':
      return { title: 'Zmienić tryb tej sesji?', how: 'W tej sesji workera, do kolejnej zmiany trybu.', yes: 'Tak, zmień tryb' };
    default:
      return { title: 'Pozwolić na więcej niż ten jeden raz?', how: 'dev tego nie wie. Być może na stałe.', yes: 'Tak, pozwól' };
  }
}

function dialogWho(d, asks) {
  return el('p', { class: 'ask-who' }, asks && 'Pyta ', el('b', null, d.session), d.boss && [', worker bossa ', el('b', null, d.boss)]);
}

function copyButton(text, label, cls) {
  return el('button', {
    type: 'button',
    class: cls,
    onclick: async ev => {
      const btn = ev.currentTarget;
      try {
        await navigator.clipboard.writeText(text);
        btn.textContent = 'Skopiowano';
      } catch {
        btn.textContent = 'Nie skopiowano';
      }
      setTimeout(() => { btn.textContent = label; }, 1500);
    },
  }, label);
}

function dialogText(d, key) {
  const whole = !d.read_only; // a prompt with buttons is open from the start, and only what the worker's screen says
  const text = whole ? d.body : d.command || d.body;
  if (!text) return null;
  const lines = text.split('\n').length;
  const nowrap = ui.nowrapCmds.has(key);
  const toggle = set => () => {
    if (!set.delete(key)) set.add(key);
    renderDialogs();
  };
  const name = d.command ? (d.truncated ? 'Podgląd (obcięto)' : 'Pełna treść') : whole || d.no_right || d.answered || d.held ? 'Pełna treść' : 'Z ekranu';
  const pre = el('pre', { class: 'cmd-pre' + (whole || ui.expandedCmds.has(key) ? ' is-expanded' : '') + (nowrap ? ' is-nowrap' : '') }, text);
  const more = el('button', { type: 'button', class: 'cmd-more', hidden: true, onclick: toggle(ui.expandedCmds) }, 'Widać tylko początek. Pokaż całość');
  cmdBoxes.push({ pre, more });
  return el('div', { class: 'cmd-block' },
    el('div', { class: 'cmd-bar' },
      el('div', { class: 'cmd-bar-left' },
        el('strong', null, name),
        el('span', { class: 'cmd-bar-meta' }, `${lines} ${formatPolishLines(lines)} · ${text.length} znaków`)
      ),
      el('div', { class: 'cmd-bar-actions' },
        !whole && ui.expandedCmds.has(key) && el('button', { type: 'button', class: 'cmd-mini-btn', onclick: toggle(ui.expandedCmds) }, 'Zwiń'),
        el('button', { type: 'button', class: 'cmd-mini-btn', onclick: toggle(ui.nowrapCmds) }, nowrap ? 'Zawijaj' : 'Bez zawijania'),
        (d.command || lines === 1) && copyButton(text, 'Kopiuj', 'cmd-mini-btn') // the screen's wraps would cut a command in two
      )
    ),
    pre,
    more
  );
}

let cmdBoxes = [];

function markCutCommands() {
  cmdBoxes = cmdBoxes.filter(({ pre }) => pre.isConnected);
  for (const { pre, more } of cmdBoxes) more.hidden = pre.scrollHeight - pre.clientHeight <= 1;
}

function dialogTerminal(d) {
  const why = d.answered ? 'Wysłane, ale prompt nadal wisi. Sprawdź w terminalu:'
    : d.cut ? 'dev nie widzi całego pytania, odpowiedz w terminalu:'
    : d.no_right ? 'Stąd nie odpowiesz. Zrób to na urządzeniu, które ma to prawo, albo w terminalu:'
    : 'Na to odpowiesz tylko w terminalu:';
  return [
    d.options?.length && el('ol', { class: 'dialog-ro-opts' }, d.options.map(o => el('li', o.num > 0 ? { value: String(o.num) } : null, o.label + (o.desc ? ' · ' + o.desc : '')))),
    el('p', { class: 'ro-line' }, why),
    el('div', { class: 'ro-cmd' },
      el('code', { class: 'goto-code' }, d.goto_cmd),
      copyButton(d.goto_cmd, 'Kopiuj komendę', 'btn small subtle')
    ),
  ];
}

function heldTerminal(d) {
  return el('div', { class: 'card-acts' }, dialogButton(d, 'terminal', { class: 'btn subtle' }, () => replyDialog(d, null), 'Odpowiem w terminalu'));
}

// heldReadOnly is the end of a card that waits on the page and has no buttons here: the terminal shows no prompt yet.
function heldReadOnly(d) {
  const opts = d.options?.length && el('ol', { class: 'dialog-ro-opts' }, d.options.map(o => el('li', o.num > 0 ? { value: String(o.num) } : null, o.label)));
  if (d.answered) return [opts, el('p', { class: 'ro-line' }, `Wysłane, ale ${d.agent} jeszcze nie potwierdził. Sprawdź w terminalu.`)];
  if (!d.no_right) return [opts, el('p', { class: 'ro-line' }, 'Na to nie odpowiesz ze strony. Oddaj to do terminala i odpowiedz tam.'), heldTerminal(d)];
  return [opts,
    el('p', { class: 'ro-line' }, 'Czeka na stronie, ale to urządzenie nie może na to odpowiedzieć. Odpowiedz na tym, które ma to prawo, albo nadaj je w zwykłym terminalu:'),
    el('div', { class: 'ro-cmd' }, el('code', { class: 'goto-code' }, 'dev serve answers'), copyButton('dev serve answers', 'Kopiuj komendę', 'btn small subtle'))];
}

// settled runs act once the cards have lain where they do long enough to have been read
const settled = act => () => { if (Date.now() - ui.cardsLaidAt >= REDRAWN_MS) act(); };

function dialogButton(d, name, attrs, act, ...kids) {
  const id = dialogID(d);
  return el('button', {
    type: 'button',
    'data-dialog-btn': id + '\n' + name,
    disabled: ui.pendingReply.has(id),
    ...attrs,
    onclick: settled(act),
  }, ...kids);
}

function askAgain(d, num) {
  ui.confirming = num ? { id: dialogID(d), num } : null;
  renderInbox();
}

function dialogOptions(d) {
  return el('div', { class: 'opt-list' }, d.options.map(o =>
    dialogButton(d, o.num, { class: 'opt-btn' }, () => {
      if (!o.permanent) return replyDialog(d, o);
      askAgain(d, o.num);
      byId('dialog-confirm')?.focus({ preventScroll: true });
    },
      el('span', { class: 'opt-label' }, `${o.num}. ${optionText(o)}`),
      o.permanent && el('span', { class: 'opt-desc' }, 'Zanim wyślę, zapytam jeszcze raz'))));
}

function dialogConfirm(d, o) {
  const words = alwaysWords(d, o);
  const row = (name, ...what) => el('div', null, el('dt', null, name), el('dd', null, what));
  return el('div', { class: 'confirm' },
    el('p', { id: 'dialog-confirm', class: 'qtitle', tabindex: '-1' }, words.title),
    el('dl', null,
      row('Na co pozwalasz', optionText(o)),
      row('Na jak długo', words.how)
    ),
    el('p', { class: 'ro-line' }, 'To coś więcej niż zgoda na ten jeden raz.'),
    el('div', { class: 'confirm-actions' },
      dialogButton(d, 'yes', { class: 'btn primary' }, () => replyDialog(d, o), words.yes),
      dialogButton(d, 'back', { class: 'btn' }, () => {
        askAgain(d, 0);
        focusDialogButton(dialogID(d) + '\n' + o.num);
      }, 'Wróć')
    )
  );
}

function focusDialogButton(id) {
  const find = n => n?.dataset?.dialogBtn === id ? n : [...(n?.children || [])].reduce((hit, c) => hit || find(c), null);
  find(byId('dialogs-list'))?.focus({ preventScroll: true });
}

const REPLY_RESULTS = {
  sent: { tag: 'Wysłane', tone: ' ok' },
  changed: { tag: 'Nie wysłane', tone: ' wait', text: 'Worker pyta już o coś innego niż to, na co odpowiadasz. Nowe pytanie jest niżej.' },
  gone: { tag: 'Nie wysłane', tone: '', text: 'Tego pytania już nie ma: ktoś odpowiedział w terminalu albo worker je zamknął.' },
  denied: { tag: 'Nie wysłane', tone: '', text: 'Tego pytania już nie ma: minął czas, po którym Claude sam odmawia. Jeśli nikt nie odpowiedział w terminalu, Claude odmówił.' },
  refused: { tag: 'Nie wysłane', tone: ' wait' },
  unknown: { tag: 'Nie wiadomo, czy wysłane', tone: ' wait', text: 'Mac nie potwierdził. Sprawdź w terminalu, zanim odpowiesz jeszcze raz.' },
};

function dialogResult(r) {
  const { tag, tone, text } = (r.dialog.questions || r.dialog.held ? ASK_RESULTS : REPLY_RESULTS)[r.result];
  return el('article', { class: 'qcard', 'data-key': 'reply:' + r.id, role: 'status' },
    el('div', { class: 'qhead' },
      el('span', { class: 'tag' + tone }, tag),
      el('span', { class: 'qhead-spacer' }),
      el('button', { type: 'button', class: 'cmd-mini-btn', onclick: () => {
        ui.dialogResults = ui.dialogResults.filter(x => x !== r);
        renderInbox();
      } }, 'Zamknij')
    ),
    dialogWho(r.dialog, false),
    el('p', { class: 'qctx' }, text || r.text)
  );
}

// replyDialog sends option o for the prompt d as it was shown: the Mac sends nothing when the prompt is another by now.
// Without o it hands d, which waits on the page, to the terminal.
async function replyDialog(d, o) {
  const id = dialogID(d);
  if (ui.pendingReply.has(id)) return;
  ui.pendingReply.add(id);
  ui.dialogResults = [];
  renderInbox();
  let result = 'unknown', text = '';
  try {
    const res = await api('POST', '/v1/manager/dialogs/reply', {
      session: d.session, nonce: d.nonce, key: d.key, command_sha256: d.command_sha256 || '', ...(o ? { option: o.num, confirmed: !!o.permanent } : { terminal: true }),
    }, REPLY_TIMEOUT_MS);
    if (res.data?.result) [result, text] = [res.data.counted_out ? 'denied' : res.data.result, o ? optionText(o) : ''];
    else if (res.status >= 400 && res.status < 500) [result, text] = ['refused', res.data?.error || `Mac odmówił (${res.status}).`];
  } catch {} // no answer: unknown
  if (result === 'terminal' && o) result = 'late';
  ui.pendingReply.delete(id);
  ui.dialogsRead = ui.dialogsSeq; // a list asked for before this has the prompt still open
  if (ui.confirming?.id === id) ui.confirming = null;
  const shown = () => (ui.dialogs || []).find(x => dialogID(x) === id); // a refresh may have replaced d
  if (result === 'open') {
    if (shown()) shown().answered = shown().read_only = true; // the card itself says it
  } else ui.dialogResults.push({ id, dialog: d, result, text });
  if (['sent', 'gone', 'denied', 'changed', 'terminal', 'late', 'taken'].includes(result)) ui.dialogs = (ui.dialogs || []).filter(x => dialogID(x) !== id);
  renderInbox();
  await refreshAll(false);
  if (result === 'open' && !shown()) {
    ui.dialogResults.push({ id, dialog: d, result: 'sent', text });
    renderInbox();
  }
}

const ASK_RESULTS = {
  sent: REPLY_RESULTS.sent,
  terminal: { tag: 'Oddane do terminala', tone: '', text: 'Pytanie otworzyło się w terminalu na Macu. Tu już na nie nie odpowiesz.' },
  late: { tag: 'Nie wysłane', tone: ' wait', text: 'Pytanie otworzyło się wcześniej w terminalu na Macu. Odpowiedz tam.' },
  taken: { tag: 'Nie wysłane', tone: ' wait', text: 'Na to pytanie poszła już wcześniejsza odpowiedź. Liczy się tamta.' },
  changed: { tag: 'Nie wysłane', tone: ' wait', text: 'Pytanie jest już inne niż to, na które odpowiadasz. Przeczytaj je jeszcze raz.' },
  gone: { tag: 'Nie wysłane', tone: '', text: 'Tego pytania już nie ma: zamknięto je w terminalu albo tam się otworzyło.' },
  refused: REPLY_RESULTS.refused,
  unknown: REPLY_RESULTS.unknown,
};

// askDraft is what the user has picked and typed so far for d's questions, kept over redraws.
function askDraft(d) {
  const id = dialogID(d);
  if (!ui.askDrafts.has(id)) ui.askDrafts.set(id, d.questions.map(() => ({ options: [], text: '' })));
  return ui.askDrafts.get(id);
}

function askLeft(draft) {
  return draft.filter(a => !a.options.length && !a.text.trim()).length;
}

function askHint(left, n) {
  if (!left) return '';
  return n > 1 ? `Bez odpowiedzi: ${left} z ${n}` : 'Wybierz odpowiedź albo wpisz własną.';
}

function askOptionText(o) {
  return [
    el('span', { class: 'opt-top' }, el('span', { class: 'ask-text' }, o.label), o.recommended && el('span', { class: 'tag ok' }, 'Polecane')),
    o.desc && el('span', { class: 'opt-desc ask-text' }, o.desc),
    o.preview && el('pre', { class: 'ask-preview' }, o.preview),
  ];
}

// askTitle is question q with its header: two questions may differ by that alone.
function askTitle(q) {
  return [q.header && el('span', { class: 'ask-head' }, q.header + ': '), q.question];
}

// askSet is question i of d with its options and a field for the user's own answer; changed runs after each change.
function askSet(d, i, pending, changed) {
  const q = d.questions[i], a = askDraft(d)[i], id = dialogID(d);
  const field = name => ({ 'data-dialog-btn': `${id}\n${i}.${name}`, 'data-dialog-answer': '', disabled: pending });
  const own = el('input', { type: 'text', placeholder: 'Własna odpowiedź…', 'aria-label': 'Własna odpowiedź: ' + [q.header, q.question].filter(Boolean).join(': '), maxlength: 4000, ...field('own'),
    oninput: () => {
      a.text = own.value;
      if (!q.multi && a.text.trim()) {
        a.options = [];
        for (const b of boxes) b.checked = false;
      }
      changed();
    } });
  own.value = a.text;
  const boxes = (q.options || []).map((o, n) => {
    const box = el('input', { type: q.multi ? 'checkbox' : 'radio', name: `${id}\n${i}`, ...field(n), onchange: () => {
      a.options = boxes.flatMap((b, k) => b.checked ? [k] : []);
      if (!q.multi) own.value = a.text = '';
      changed();
    } });
    box.checked = a.options.includes(n);
    return box;
  });
  return el('fieldset', { class: 'qset' },
    el('legend', { class: 'qtitle ask-text' }, askTitle(q)),
    q.multi && el('p', { class: 'opt-desc' }, 'Możesz wybrać kilka'),
    boxes.map((box, n) => el('label', { class: 'pick' }, box, el('span', null, askOptionText(q.options[n])))),
    !q.no_text && el('div', { class: 'custom-reply' }, own));
}

function askForm(d, pending) {
  const n = d.questions.length;
  const hint = el('p', { class: 'opt-desc ask-hint', role: 'status' });
  const send = dialogButton(d, 'send', { class: 'btn primary' }, () => { if (!askLeft(askDraft(d))) replyQuestions(d, false); }, n > 1 ? `Wyślij ${plural(n, 'odpowiedź', 'odpowiedzi', 'odpowiedzi')}` : 'Wyślij');
  const check = () => {
    const left = askLeft(askDraft(d));
    send.disabled = pending || left > 0;
    hint.hidden = !left;
    hint.textContent = askHint(left, n);
  };
  const sets = d.questions.map((_, i) => askSet(d, i, pending, check));
  check();
  // An OpenCode worker's question is open in its terminal all along: nothing to hand over
  return [sets, hint, el('div', { class: 'card-acts' }, send,
    d.agent !== 'OpenCode' && dialogButton(d, 'terminal', { class: 'btn subtle' }, () => replyQuestions(d, true), 'Odpowiem w terminalu'))];
}

function askReadOnly(d) {
  return [
    d.questions.map(q => el('div', { class: 'qset' },
      el('p', { class: 'qtitle ask-text' }, askTitle(q)),
      q.options?.length && el('ul', { class: 'ask-ro' }, q.options.map(o => el('li', null, askOptionText(o)))))),
    askReadOnlyNote(d),
  ];
}

function askReadOnlyNote(d) {
  if (d.no_right) {
    return [el('p', { class: 'ro-line' }, 'Pytanie czeka na stronie, ale to urządzenie nie może na nie odpowiedzieć. Odpowiedz na tym, które ma to prawo, albo nadaj je w zwykłym terminalu:'),
      el('div', { class: 'ro-cmd' }, el('code', { class: 'goto-code' }, 'dev serve questions'), copyButton('dev serve questions', 'Kopiuj komendę', 'btn small subtle'))];
  }
  if (d.answered && d.agent !== 'OpenCode') return el('p', { class: 'ro-line' }, 'Wysłane, ale Claude jeszcze nie potwierdził. Sprawdź w terminalu.');
  return dialogTerminal(d);
}

function askCard(d, pending) {
  return [
    d.unseen && el('p', { class: 'banner warn' }, 'W pytaniu są niewidoczne znaki. Pokazuję je jako kody, na przykład [U+202E].'),
    d.head && el('p', { class: 'qctx' }, 'Formularz: ', d.head),
    d.read_only !== false ? askReadOnly(d) : askForm(d, pending),
  ];
}

function askPicked(d, draft) {
  return 'Wybrane: ' + draft.map((a, i) => [...a.options.map(n => d.questions[i].options[n].label), a.text.trim()].filter(Boolean).join(', ')).join(' · ');
}

// replyQuestions sends the answers to d as it was shown, or hands it to the terminal: the Mac sends nothing when the
// question is another by now.
async function replyQuestions(d, terminal) {
  const id = dialogID(d), draft = askDraft(d);
  if (ui.pendingReply.has(id)) return;
  ui.pendingReply.add(id);
  ui.dialogResults = [];
  renderInbox();
  let result = 'unknown', text = '';
  try {
    const res = await api('POST', '/v1/manager/questions/reply', {
      session: d.session, nonce: d.nonce, key: d.key, ...(terminal ? { terminal } : { picks: draft.map(a => ({ options: a.options, text: a.text.trim() })) }),
    }, REPLY_TIMEOUT_MS);
    if (res.data?.result) [result, text] = [res.data.result, askPicked(d, draft)];
    else if (res.status >= 400 && res.status < 500) [result, text] = ['refused', res.data?.error || `Mac odmówił (${res.status}).`];
  } catch {} // no answer: unknown
  if (result === 'terminal' && !terminal) result = 'late';
  ui.pendingReply.delete(id);
  ui.dialogsRead = ui.dialogsSeq; // a list asked for before this has the question still open
  ui.dialogResults.push({ id, dialog: d, result, text });
  if (result !== 'refused' && result !== 'unknown') {
    ui.dialogs = (ui.dialogs || []).filter(x => dialogID(x) !== id);
    ui.askDrafts.delete(id);
  }
  renderInbox();
  await refreshAll(false);
}

// asksOff is whether all this device's switch turns is off already: one that answers Codex approvals too turns both.
const asksOff = st => !!st.questions_off && (!st.answers_prompts || !!st.approvals_off);

function askSwitchText(st) {
  const asks = st.questions_off ? 'Pytania Claude otwierają się w terminalu' : 'Na pytania Claude odpowiadasz na tej stronie';
  if (!st.answers_prompts || !st.approvals_off === !st.questions_off) return asks + '.';
  return asks + (st.approvals_off ? ', zgody Codeksa otwierają się w terminalu.' : ', na zgody Codeksa odpowiadasz na tej stronie.');
}

function renderAskSwitch() {
  const row = byId('ask-switch'), st = ui.managerState;
  row.hidden = !ui.paired || !st?.answers_questions;
  if (row.hidden) return;
  byId('ask-switch-text').textContent = askSwitchText(st);
  const btn = byId('ask-switch-btn');
  btn.textContent = asksOff(st) ? 'Włącz na stronie' : 'Wyłącz';
  btn.disabled = ui.askSwitching;
}

async function switchAsks() {
  if (ui.askSwitching) return;
  ui.askSwitching = true;
  renderAskSwitch();
  let error = 'Mac nie potwierdził zmiany. Sprawdź, czy działa.';
  try {
    const res = await api('POST', '/v1/manager/questions/switch', { on: asksOff(ui.managerState) }, REPLY_TIMEOUT_MS);
    error = res.ok ? '' : res.data?.error || error;
  } catch {}
  ui.askSwitching = false;
  if (error) setInboxBanner(error, 'warn');
  await refreshAll(false);
}

// Compare the data that built a card, not the live controls the reader is editing.
const cardState = new WeakMap();

function previousCards(box) {
  return new Map(Array.from(box.children, row => [row.dataset.key || row.dataset.decisionKey, row]));
}

function placeCards(box, rows) {
  // Remove obsolete rows first so replacing a sibling never detaches a focused card.
  const keep = new Set(rows);
  for (const row of Array.from(box.children)) if (!keep.has(row)) row.remove();
  rows.forEach((row, i) => {
    if (box.children[i] !== row) box.insertBefore(row, box.children[i] || null);
  });
}

function renderDialogs() {
  const box = byId('dialogs-list');
  const focused = document.activeElement?.dataset?.dialogBtn || '';
  const onConfirm = document.activeElement?.id === 'dialog-confirm';
  const asked = ui.confirming && (ui.dialogs || []).find(d => dialogID(d) === ui.confirming.id);
  if (!asked || asked.read_only || !asked.options?.some(o => o.num === ui.confirming.num)) ui.confirming = null;
  // A tap may be meant for what was there before a card came, went or changed above
  const laid = JSON.stringify([ui.dialogResults.map(r => [r.id, r.result]), (ui.dialogs || []).map(d => [dialogID(d), d.read_only]), ui.confirming, [...ui.pendingReply]]);
  if (laid !== ui.dialogsLaid) [ui.dialogsLaid, ui.cardsLaidAt] = [laid, Date.now()];
  if (ui.dialogsDenied && ui.paired) {
    box.replaceChildren(el('p', { class: 'hint' },
      'To urządzenie nie może pokazać pytań o zgodę z terminala. Sparuj je ponownie przez ',
      el('code', null, pairCommand),
      ' ',
      el('button', { type: 'button', class: 'btn small subtle', onclick: togglePairCard }, ui.pairOpen ? 'Zamknij' : 'Wpisz kod')));
    return;
  }
  const activeKeys = new Set();
  const previous = previousCards(box);
  const rows = ui.dialogResults.map(r => {
    const old = previous.get('reply:' + r.id);
    if (cardState.get(old) === r) return old;
    const card = dialogResult(r);
    cardState.set(card, r);
    return card;
  });
  (ui.dialogs || []).forEach((d, idx) => {
    const key = dialogKey(d);
    const id = dialogID(d);
    activeKeys.add(key);
    const picked = ui.confirming?.id === id && d.options?.find(o => o.num === ui.confirming.num);
    const pending = ui.pendingReply.has(id);
    // All of d: a kept card's buttons answer the d it was built from
    const held = waitingItems().filter(x => x.item.status === 'blocked' && promptHolds(d, x.item)).map(x => `${x.boss} #${x.item.id}: ${x.item.text}`);
    const state = JSON.stringify([d, ui.expandedCmds.has(key), ui.nowrapCmds.has(key), picked?.num, pending, held]);
    const old = previous.get('dialog:' + key);
    if (cardState.get(old) === state) {
      const cardID = 'card-dialog-' + idx;
      if (old.getAttribute('id') !== cardID) old.setAttribute('id', cardID);
      rows.push(old);
      return;
    }
    const card = el('article', { id: `card-dialog-${idx}`, class: 'qcard urgent', 'data-key': 'dialog:' + key },
      !d.questions && el('div', { class: 'qhead' },
        el('span', { class: 'tag hot' }, d.tool || 'Pytanie z terminala'),
        d.agent && el('span', { class: 'tag' }, d.agent),
        d.project && el('span', { class: 'tag' }, d.project)
      ),
      dialogWho(d, true),
      held.map(t => el('p', { class: 'qctx' }, 'Zadanie: ', t)),
      d.questions && askCard(d, pending),
      !d.questions && !picked && d.title && el('p', { class: 'qtitle' }, d.title),
      !d.questions && d.unseen && el('p', { class: 'banner warn' }, 'W poleceniu są niewidoczne znaki. Pokazuję je jako kody, na przykład [U+202E].'),
      !d.questions && d.head && el('p', { class: 'qctx' }, d.head),
      d.cwd && el('p', { class: 'qctx' }, 'Folder: ', el('code', null, d.cwd)),
      d.file && el('p', { class: 'qctx' }, 'Plik: ', el('code', null, d.file)),
      d.url && el('p', { class: 'qctx' }, 'URL: ', el('code', null, d.url)),
      dialogText(d, key),
      d.note && el('p', { class: 'qctx' }, d.note),
      d.denies_at && el('p', { class: 'qctx' }, `Claude sam odmówi około ${new Date(d.denies_at * 1000).toLocaleTimeString('pl-PL')}, jeśli nikt nie odpowie.`),
      d.questions ? null : picked ? dialogConfirm(d, picked) : d.read_only !== false ? (d.held ? heldReadOnly(d) : dialogTerminal(d)) : [dialogOptions(d), d.held && heldTerminal(d)],
      pending && el('p', { class: 'ro-line', role: 'status' }, 'Wysyłam…')
    );
    cardState.set(card, state);
    if (old) ui.cardsLaidAt = Date.now(); // its options may have moved within it
    rows.push(card);
  });
  placeCards(box, rows);
  for (const k of Array.from(ui.expandedCmds)) if (!activeKeys.has(k)) ui.expandedCmds.delete(k);
  for (const k of Array.from(ui.nowrapCmds)) if (!activeKeys.has(k)) ui.nowrapCmds.delete(k);
  markCutCommands();
  if (focused) focusDialogButton(focused);
  else if (onConfirm && ui.confirming) byId('dialog-confirm')?.focus({ preventScroll: true });
}

const EFFECT = 'Co się stanie, gdy zatwierdzisz';

// draftText is a draft card's context and details, with the line its boss wrote about what approving does apart; none is
// made up. The draft itself is often only a file on the Mac, which the context names.
function draftText(item) {
  let effect = '';
  const rest = text => [text || []].flat().join('\n').split('\n').filter(l => {
    if (!l.startsWith(EFFECT + ':')) return true;
    effect = l.slice(EFFECT.length + 1).trim();
    return false;
  }).join('\n').trim();
  return { context: rest(item.context), details: rest(item.details), effect };
}

function whyWaits(item) {
  if (item.status === 'blocked') return `Worker ${item.status_on} czeka na Ciebie.`;
  if (item.start_late) return 'Start nieodebrany: boss jeszcze się tym nie zajął.';
  return item.doing ? 'To robisz Ty.' : 'To Twoje zadanie.';
}

// answeringCard is the key of the card the user is answering, '' for none.
function answeringCard() {
  const on = document.activeElement?.dataset, key = on?.askKey || on?.taskBtn;
  if (key) return 'ask:' + key;
  if (on?.dialogAnswer !== undefined) {
    const open = (ui.dialogs || []).find(x => on.dialogBtn.startsWith(dialogID(x) + '\n'));
    if (open) return 'dialog:' + dialogKey(open);
  }
  const d = ui.confirming && (ui.dialogs || []).find(x => dialogID(x) === ui.confirming.id);
  return d ? 'dialog:' + dialogKey(d) : '';
}

function inboxCards() {
  return ['dialogs-list', 'questions-list', 'tasks-list'].flatMap(id => [...byId(id).children]).filter(c => c.dataset.key);
}

// renderCards redraws the inbox with the card being read or answered left in place: browsers differ in scroll anchoring.
function renderCards() {
  const body = byId('inbox-body');
  const tops = () => {
    const { top, bottom } = body.getBoundingClientRect();
    return new Map(inboxCards().map(c => [c.dataset.key, c.getBoundingClientRect()]).filter(([, r]) => r.bottom > top && r.top < bottom).map(([k, r]) => [k, r.top]));
  };
  const before = tops();
  const answering = answeringCard();
  const hold = before.has(answering) ? answering : body.scrollTop > 0 ? [...before.keys()] : [];
  dropUndos();
  renderDialogs();
  renderQuestions();
  byId('inbox-decisions').hidden = !byId('dialogs-list').children.length && !byId('questions-list').children.length;
  byId('inbox-tasks').hidden = !byId('tasks-list').children.length;
  renderAskSwitch();
  renderPushRow();
  const receipt = byId('inbox-receipt');
  receipt.hidden = !ui.receipt;
  if (receipt.textContent !== ui.receipt) receipt.textContent = ui.receipt;
  const warn = byId('inbox-unread'), unread = unreadNote();
  warn.hidden = !unread;
  if (warn.textContent !== unread) warn.textContent = unread;
  const key = [hold].flat().find(k => inboxCards().some(c => c.dataset.key === k));
  if (key) {
    const moved = inboxCards().find(c => c.dataset.key === key).getBoundingClientRect().top - before.get(key);
    if (Math.abs(moved) >= 1) body.scrollTop += moved;
  }
  // A tap may be meant for what was there before
  if ([...tops()].some(([k, top]) => !(Math.abs(before.get(k) - top) < 1))) ui.cardsLaidAt = Date.now();
}

function renderQuestions() {
  const box = byId('questions-list'), taskBox = byId('tasks-list');
  const activeEl = document.activeElement;
  const activeKey = activeEl?.dataset?.askKey || '';
  const selStart = typeof activeEl?.selectionStart === 'number' ? activeEl.selectionStart : null;
  const selEnd = typeof activeEl?.selectionEnd === 'number' ? activeEl.selectionEnd : null;

  const previous = new Map([...previousCards(box), ...previousCards(taskBox)]);
  const decisionRows = [], taskRows = [];
  const qs = collectQuestions();
  const run = clearing();
  let refocusInput = activeKey ? activeEl : null; // a kept card that moves loses the focus
  for (const t of qs) {
    const { boss, closed, item } = t;
    const k = `${boss}/${item.id}`;
    const rows = isDecision(item) ? decisionRows : taskRows;
    const acts = taskButtons(boss, item), sending = ui.taskBusy.get(k), error = ui.taskErrors.get(k);
    const held = !!run && (boss === 'manager' || closed && run.step !== 'proof'); // the Mac refuses a change of these lists
    const picked = run && item.clear_offer && run.offer === item.id;
    // Until the /clear the handoff would miss an answer, and the clear's end settles dev's offer: the Mac refuses both
    const busy = ui.pendingAnswer.has(k) || !!run && (item.clear_offer || run.step !== 'proof');
    const state = JSON.stringify([item, closed, busy, picked && run.started, acts, sending, error, held]);
    const old = previous.get('ask:' + k);
    if (cardState.get(old) === state) {
      rows.push(old);
      continue;
    }
    const ho = item.hand_on;
    const opts = parseChoices(item.options);
    const draft = item.type === 'draft';
    const { context, details, effect } = draft ? draftText(item) : { context: [item.context || []].flat().join('\n') };
    const input = el('input', {
      type: 'text',
      placeholder: draft ? 'Co zmienić?' : 'Własna odpowiedź…',
      'aria-label': 'Własna odpowiedź: ' + item.text,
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
      },
    }, input, el('button', { type: 'submit', class: 'btn', disabled: busy }, 'Wyślij'));

    const card = el('article', { id: `card-ask-${boss}-${item.id}`, class: 'qcard' + (ho ? ' handon' : ''), 'data-key': 'ask:' + k },
      el('div', { class: 'qhead' },
        el('span', { class: 'tag ' + (ho ? 'act' : '') }, ho ? `Przekazanie → ${ho.target_boss}` : boss),
        el('span', { class: 'tag' }, `#${item.id}`),
        item.overdue && el('span', { class: 'tag wait' }, 'Po terminie'),
        closed && el('span', { class: 'tag' }, boss === 'manager' ? 'Manager zamknięty' : 'Boss zamknięty'),
        ho && el('span', { class: 'tag' }, `wersja ${ho.revision || 1}`),
        ho?.approval_id && el('span', { class: 'tag ok' }, 'Zatwierdzone'),
        draft && el('span', { class: 'tag wait' }, 'Szkic, nie wysłano'),
        picked && el('span', { class: 'tag wait' }, 'Czyszczenie')
      ),
      el('p', { class: 'qtitle' }, item.text),
      context && el('p', { class: 'qctx' }, context),
      details && el('pre', { class: 'brief-box' }, details),
      effect && el('p', { class: 'effect' }, el('b', null, EFFECT), effect),
      ho?.brief && el('pre', { class: 'brief-box' }, ho.brief),
      opts.length > 0 && el('div', { class: 'opt-list' },
        opts.map(o => el('button', {
          type: 'button',
          class: 'opt-btn',
          disabled: busy,
          onclick: settled(() => submitAnswer(boss, item, o.value, '')),
        },
        el('span', { class: 'opt-top' }, o.label, o.rec && el('span', { class: 'tag ok' }, 'Polecane')),
        o.detail && el('span', { class: 'opt-desc' }, o.detail)))
      ),
      picked && el('p', { class: 'hint' }, `Wybrano czyszczenie o ${formatTime(run.started)}. Karta zniknie, gdy manager będzie wyczyszczony. Jeśli się nie uda, zostanie z powodem.`),
      opts.length > 0 ? customForm : acts.length > 0 ? [
        item.doing && el('p', { class: 'qctx' }, whyWaits(item)),
        closed && boss !== 'manager' && acts.includes('back') && el('p', { class: 'qctx' }, 'Po oddaniu manager otworzy tego bossa na nowo.'),
        error && el('p', { class: 'banner err', role: 'alert' }, error),
        el('div', { class: 'task-acts' }, acts.map(act => el('button', {
          type: 'button',
          class: 'btn',
          disabled: !!sending || held,
          'data-task-btn': k,
          'aria-label': `${taskLabel(act, t)}: ${item.text}`,
          onclick: settled(() => taskAct(t, act)),
        }, sending === act ? 'Zapisuję…' : taskLabel(act, t)))),
      ] : [
        el('p', { class: 'qctx' }, whyWaits(item)),
        el('button', { type: 'button', class: 'btn', onclick: () => setView('board') }, 'Otwórz tablicę'),
      ]
    );
    cardState.set(card, state);
    if (old) ui.cardsLaidAt = Date.now(); // its options may have moved within it
    rows.push(card);
  }
  placeStrips(taskRows, previous);
  placeCards(box, decisionRows);
  placeCards(taskBox, taskRows);
  if (refocusInput?.isConnected && refocusInput !== document.activeElement) {
    refocusInput.focus({ preventScroll: true });
    if (selStart !== null && selEnd !== null) {
      try { refocusInput.setSelectionRange(selStart, selEnd); } catch {}
    }
  }
}

function setDecisionsBanner(msg) {
  ui.decisionsError = msg || '';
  const b = byId('decisions-inbox-banner');
  if (!b) return;
  b.hidden = !ui.decisionsError;
  b.textContent = ui.decisionsError;
}

function setDecisionsFilter(next) {
  ui.decisionsFilter = next === 'all' ? 'all' : next === 'auto' ? 'auto' : 'unrated';
  if (ui.decisionsFilter === 'auto') {
    fetchAutoAudit().then(renderDecisionsInbox);
  }
  renderDecisionsInbox();
}

function setAutoAuditFilter(next) {
  ui.autoAuditFilter = next === 'decided' ? 'decided' : next === 'stopped' ? 'stopped' : 'all';
  fetchAutoAudit().then(renderDecisionsInbox);
  renderDecisionsInbox();
}

function parseDecisionUnix(at) {
  if (!at) return 0;
  if (typeof at === 'number') return at > 1e12 ? Math.floor(at / 1000) : Math.floor(at);
  const ms = Date.parse(String(at));
  return Number.isFinite(ms) ? Math.floor(ms / 1000) : 0;
}

// collectDecisionInboxItems normalizes items for the unified left-side Decisions inbox,
// combining no-card handoffs (Etap 1) and R2 decision history records (Etap 2), newest first.
function collectDecisionInboxItems() {
  const recent = ui.managerState?.recent_handoffs || [];
  const handoffItems = recent.map((h, idx) => {
    const id = String(h?.id || '').trim();
    const cs = String(h?.cancel_state || '');
    const falseStart = !!h?.false_start;
    const stoppable = !!id && (!!h?.stoppable || (falseStart && cs === 'requested'));
    return {
      kind: 'handoff',
      key: id ? `handoff:${id}` : `handoff:legacy:${h?.at || 0}:${idx}`,
      id,
      seq: 0,
      handoffKind: String(h?.kind || '').trim(),
      target: h?.boss || '',
      title: h?.line || '',
      brief: h?.brief || '',
      go: h?.go || '',
      why: h?.why || '',
      source: h?.source || '',
      delivery: String(h?.delivery || '').trim(),
      at: h?.at || 0,
      stoppable,
      falseStart,
      cancelState: cs,
      rating: h?.rating || null,
      raw: h,
    };
  });

  const decisionItems = (ui.decisions || []).map(d => {
    const project = String(d?.project || '').trim();
    const seq = Number(d?.seq) || 0;
    const key = `decision:${project}:${seq}`;
    const rating = d?.rating ? {
      ...d.rating,
      at: parseDecisionUnix(d.rating.at),
    } : null;
    const overrule = d?.overrule ? {
      ...d.overrule,
      at: parseDecisionUnix(d.overrule.at),
    } : null;
    return {
      kind: 'decision',
      key,
      project,
      seq,
      item: Number(d?.item) || 0,
      recordKind: String(d?.kind || 'decision'),
      // An answer the manager passed on for the user: rated as a decision is
      relayed: d?.kind === 'answer' && d?.who === 'manager' && d?.on_behalf_of === 'user',
      oldEntry: !!(d?.baseline || d?.imported),
      quote: String(d?.quote || ''),
      question: String(d?.question || ''),
      options: Array.isArray(d?.options) ? d.options : [],
      pick: String(d?.pick || ''),
      who: String(d?.who || ''),
      decidedBy: String(d?.decided_by || ''),
      via: String(d?.via || ''),
      agent: String(d?.agent || ''),
      model: String(d?.model || ''),
      decisionType: String(d?.type || ''),
      knew: String(d?.knew || ''),
      why: String(d?.why || d?.reason || ''),
      basis: String(d?.basis || ''),
      unless: String(d?.unless || ''),
      basisRef: d?.basis_ref || null,
      rule: d?.rule || null,
      overrule,
      overrulable: !!d?.overrulable,
      notOverrulable: String(d?.not_overrulable_reason || ''),
      rating,
      at: parseDecisionUnix(d?.at),
      raw: d,
    };
  });

  if (decisionItems.length === 0) return handoffItems;
  if (handoffItems.length === 0) return decisionItems;
  const combined = [...handoffItems, ...decisionItems];
  combined.sort((a, b) => {
    if ((b.at || 0) !== (a.at || 0)) return (b.at || 0) - (a.at || 0);
    if ((b.seq || 0) !== (a.seq || 0)) return (b.seq || 0) - (a.seq || 0);
    return String(a.key).localeCompare(String(b.key));
  });
  return combined;
}

function formatHandoffDelivery(delivery) {
  switch (delivery) {
    case 'prompt': return 'prompt (bezpośrednio)';
    case 'prompt_queued': return 'prompt_queued (w kolejce)';
    case 'message': return 'message (skrzynka)';
    default: return delivery || '';
  }
}

function formatNotOverrulable(reason) {
  switch (reason) {
    case 'already overruled': return 'już zmieniono';
    case 'older than 24 hours': return 'starsza niż 24 godz.';
    case 'boss closed': return 'boss zamknięty';
    case "user's own answer": return 'Twoja odpowiedź';
    default: return reason || '';
  }
}

function toggleDecisionDetails(key) {
  if (!key) return;
  if (ui.expandedDecisions.has(key)) ui.expandedDecisions.delete(key);
  else ui.expandedDecisions.add(key);
  renderDecisionsInbox();
}

function toggleDisagreeForm(id) {
  if (!id) return;
  if (ui.disagreeOpen.has(id)) {
    ui.disagreeOpen.delete(id);
  } else {
    ui.overruleOpen.delete(id);
    ui.disagreeOpen.add(id);
  }
  renderDecisionsInbox();
}

function toggleOverruleForm(key) {
  if (!key) return;
  if (ui.overruleOpen.has(key)) {
    ui.overruleOpen.delete(key);
  } else {
    ui.disagreeOpen.delete(key);
    ui.overruleOpen.add(key);
  }
  renderDecisionsInbox();
}

function mayRate() {
  return !!ui.managerState?.may_rate;
}

function isRateable(item) {
  return item.recordKind !== 'answer' || item.relayed;
}

// missingReasonFields names the reason fields a settled decision lacks; none for an answer or a row written later from the list.
function missingReasonFields(item) {
  if (item.recordKind === 'answer' || item.oldEntry || item.via === 'auto') return [];
  return [
    !item.knew && 'co było wiadomo',
    !item.why && 'dlaczego ta opcja',
    !(item.basis || item.basisRef) && 'na jakiej podstawie',
    !item.unless && 'kiedy inaczej',
  ].filter(Boolean);
}

function isDefaultDecisionItem(item) {
  if (item.kind === 'decision') {
    return isRateable(item) && !item.rating && !item.overrule;
  }
  if (item.falseStart) return (item.cancelState === 'requested' || (item.cancelState === 'unverified' && item.stoppable)) && !!item.id;
  return !!item.id && !item.rating;
}

function isChatUnverifiedRating(r) {
  return !!(r && (r.unverified || r.via === 'openbot_chat' || r.batch_id));
}

function renderChatRatingProvenanceBlock(rating) {
  if (!isChatUnverifiedRating(rating)) return null;
  const parts = [rating.source_label || 'z czatu, niepotwierdzone przez dev'];
  if (rating.batch_id) parts.push(`paczka ${rating.batch_id}`);
  if (rating.bot) parts.push(rating.bot);
  const lines = [parts.join(' · ')];
  if (rating.user_quote) lines.push(`Cytat z czatu: „${rating.user_quote}”`);
  return el('div', { class: 'decision-detail-block', 'data-rating-provenance': 'chat' },
    el('div', { class: 'decision-detail-label' }, 'Źródło oceny'),
    el('div', { class: 'decision-detail-val' }, lines.join(' — '))
  );
}

function renderDecisionDetails(item) {
  const fields = [];
  const chatProv = renderChatRatingProvenanceBlock(item.rating);
  if (chatProv) fields.push(chatProv);
  if (item.brief) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Pełny brief'),
      el('pre', { class: 'decision-brief', 'data-decision-scroll': 'brief' }, item.brief)
    ));
  } else {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Pełny brief'),
      el('div', { class: 'decision-brief-empty' }, 'Brak zapisanego pełnego briefu (starszy wpis).')
    ));
  }
  if (item.why) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Uzasadnienie managera'),
      el('div', { class: 'decision-detail-val' }, item.why)
    ));
  }
  if (item.go) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Cytat użytkownika'),
      el('div', { class: 'decision-detail-val' }, `„${item.go}”`)
    ));
  }
  const facts = [];
  if (item.handoffKind) facts.push(`Tryb: ${item.handoffKind}`);
  if (item.delivery) facts.push(`Dostarczenie: ${formatHandoffDelivery(item.delivery)}`);
  if (item.source) facts.push(`Źródło: ${item.source}`);
  if (item.at) facts.push(`Czas: ${formatDateTime(item.at)}`);
  if (facts.length > 0) {
    fields.push(el('div', { class: 'decision-detail-facts' }, facts.join(' · ')));
  }
  if (item.rating?.verdict === 'disagree' && item.rating?.why_not) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Powód oceny „Nie zgadzam się”'),
      el('div', { class: 'decision-detail-val' }, item.rating.why_not)
    ));
  }
  return el('div', { class: 'decision-details' }, fields);
}

function renderDecisionHandoffRow(item) {
  const stopBusy = !!item.id && ui.pendingStop.has(item.id);
  const rateBusy = !!item.id && ui.pendingRate.has(item.id);
  const busy = stopBusy || rateBusy;
  const cs = item.cancelState;
  const verdict = item.rating?.verdict || '';
  const unverified = isChatUnverifiedRating(item.rating);
  const expanded = ui.expandedDecisions.has(item.key);
  const canRate = mayRate();
  const showDisagreeForm = canRate && !!item.id && !item.falseStart && (verdict !== 'disagree' || unverified) && ui.disagreeOpen.has(item.id);

  let statusTag = null;
  if (item.falseStart) {
    if (cs === '' || cs === 'confirmed') statusTag = el('span', { class: 'tag hot' }, 'Zatrzymano');
    else if (cs === 'inactive') statusTag = el('span', { class: 'tag hot' }, 'Zatrzymano (nieaktywne)');
    else if (cs === 'unverified') statusTag = el('span', { class: 'tag wait' }, 'Niezweryfikowane');
    else statusTag = el('span', { class: 'tag wait' }, 'Przerwanie nieukończone');
  } else if (verdict === 'agree') {
    statusTag = el('span', { class: 'tag ok' }, 'Zgadzam się');
  } else if (verdict === 'disagree') {
    statusTag = el('span', { class: 'tag hot' }, 'Nie zgadzam się');
  } else if (!item.id) {
    statusTag = el('span', { class: 'tag' }, 'Archiwalne');
  } else if (item.stoppable) {
    statusTag = el('span', { class: 'tag act' }, 'Aktywne');
  } else {
    const sent = { prompt: 'Przekazano', prompt_queued: 'Dodano do kolejki', message: 'Wysłano do skrzynki' };
    statusTag = el('span', { class: 'tag' }, sent[item.delivery] || 'Brak danych o dostarczeniu');
  }

  const metaParts = [item.handoffKind || '', item.source ? `via ${item.source}` : '', formatTime(item.at)];
  if (item.rating?.at) metaParts.push(`oceniono ${formatTime(item.rating.at)}`);
  if (unverified && item.rating?.batch_id) metaParts.push(`paczka ${item.rating.batch_id}`);
  const meta = metaParts.filter(Boolean).join(' · ');

  const actions = [];
  actions.push(el('button', {
    type: 'button',
    class: 'btn small subtle',
    'data-decision-action': 'details',
    'aria-expanded': String(expanded),
    onclick: () => toggleDecisionDetails(item.key),
  }, expanded ? 'Ukryj szczegóły' : 'Szczegóły'));
  if (canRate && item.id && !item.falseStart && (verdict !== 'agree' || unverified)) {
    actions.push(el('button', {
      type: 'button',
      class: 'btn small good',
      'data-decision-action': 'rate-agree',
      disabled: busy,
      onclick: () => rateHandoff(item.id, 'agree'),
    }, rateBusy && ui.pendingRateVerdict[item.id] === 'agree' ? 'Zapisywanie…' : 'Zgadzam się'));
  }
  if (canRate && item.id && !item.falseStart && (verdict !== 'disagree' || unverified)) {
    actions.push(el('button', {
      type: 'button',
      class: 'btn small warn',
      'data-decision-action': 'rate-disagree',
      'aria-expanded': String(showDisagreeForm),
      disabled: busy,
      onclick: () => toggleDisagreeForm(item.id),
    }, 'Nie zgadzam się'));
  }
  if (item.id && item.stoppable) {
    const retry = item.falseStart && (cs === 'requested' || cs === 'unverified');
    actions.push(el('button', {
      type: 'button',
      class: 'btn small danger',
      'data-decision-action': 'stop',
      disabled: busy,
      onclick: () => stopHandoff(item.id),
    }, stopBusy ? 'Zatrzymywanie…' : retry ? 'Ponów zatrzymanie' : 'Zatrzymaj'));
  }

  let disagreeForm = null;
  if (showDisagreeForm) {
    const input = el('input', {
      type: 'text',
      class: 'decision-why-not-input',
      maxlength: String(MAX_RATING_WHY_NOT),
      placeholder: 'Opcjonalny powód (maks. 500 znaków)…',
      'aria-label': `Powód oceny Nie zgadzam się dla #${item.id}`,
      'data-decision-action': 'why-not-input',
      disabled: busy,
      oninput: ev => { ui.disagreeDrafts[item.id] = ev.currentTarget.value; },
      onkeydown: ev => {
        if (ev.key === 'Escape') {
          ev.preventDefault();
          ui.disagreeOpen.delete(item.id);
          renderDecisionsInbox();
        }
      },
    });
    input.value = ui.disagreeDrafts[item.id] ?? item.rating?.why_not ?? '';
    disagreeForm = el('form', {
      class: 'decision-disagree-form',
      onsubmit: ev => {
        ev.preventDefault();
        rateHandoff(item.id, 'disagree', input.value);
      },
    },
      input,
      el('div', { class: 'decision-disagree-actions' },
        el('button', {
          type: 'submit',
          class: 'btn small warn',
          'data-decision-action': 'disagree-submit',
          disabled: busy,
        }, rateBusy && ui.pendingRateVerdict[item.id] === 'disagree' ? 'Zapisywanie…' : 'Zapisz ocenę'),
        el('button', {
          type: 'button',
          class: 'btn small subtle',
          'data-decision-action': 'disagree-cancel',
          disabled: busy,
          onclick: () => {
            ui.disagreeOpen.delete(item.id);
            renderDecisionsInbox();
          },
        }, 'Anuluj')
      )
    );
  }

  let collapsedContext = null;
  if (!expanded) {
    if (item.why) {
      collapsedContext = el('div', { class: 'decision-context' },
        el('span', { class: 'decision-context-label' }, 'Dlaczego: '),
        item.why
      );
    } else if (item.go && item.go !== item.title) {
      collapsedContext = el('div', { class: 'decision-context' },
        el('span', { class: 'decision-context-label' }, 'Twoje słowa: '),
        `„${item.go}”`
      );
    }
  }

  const savedWhyNot = !expanded && verdict === 'disagree' && item.rating?.why_not
    ? el('div', { class: 'decision-rating-note' },
        el('span', { class: 'decision-context-label' }, 'Powód: '),
        item.rating.why_not)
    : null;

  const muted = (item.falseStart && !item.stoppable) || (!item.id && !item.stoppable) || (!unverified && (verdict === 'agree' || verdict === 'disagree') && !item.stoppable);
  return el('article', { class: 'decision-row' + (muted ? ' is-muted' : '') + (expanded ? ' is-expanded' : ''), 'data-decision-key': item.key },
    el('div', { class: 'decision-head' },
      item.id && el('span', { class: 'tag' }, `#${item.id}`),
      item.target && el('strong', { class: 'decision-target' }, `→ ${item.target}`),
      statusTag,
      unverified && el('span', { class: 'tag wait', 'data-rating-unverified': '1', title: item.rating?.source_label || 'z czatu, niepotwierdzone przez dev' }, 'Z czatu · niepotwierdzone')
    ),
    item.title && el('div', { class: 'decision-line' }, item.title),
    collapsedContext,
    savedWhyNot,
    expanded && renderDecisionDetails(item),
    meta && el('div', { class: 'decision-meta' }, meta),
    actions.length > 0 && el('div', { class: 'decision-actions' }, actions),
    disagreeForm
  );
}

function renderDecisionRecordDetails(item) {
  const fields = [];
  const chatProv = renderChatRatingProvenanceBlock(item.rating);
  if (chatProv) fields.push(chatProv);
  const hasAnyReason = !!(item.knew || item.why || item.basis || item.unless || item.basisRef);
  const missing = missingReasonFields(item);
  if (item.quote) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Twoje słowa'),
      el('div', { class: 'decision-detail-val' }, `„${item.quote}”`)
    ));
  }
  if (item.knew) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Co było wiadomo (knew)'),
      el('div', { class: 'decision-detail-val' }, item.knew)
    ));
  }
  if (item.why) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, item.relayed ? 'Skąd odpowiedź' : 'Dlaczego ta opcja (why)'),
      el('div', { class: 'decision-detail-val' }, item.why)
    ));
  }
  if (item.basis || item.basisRef) {
    const refText = item.basisRef ? `${item.basisRef.project}:${item.basisRef.seq}` : '';
    const basisText = [item.basis, refText ? `(ref: ${refText})` : ''].filter(Boolean).join(' ');
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Na jakiej podstawie (basis)'),
      el('div', { class: 'decision-detail-val' }, basisText)
    ));
  }
  if (item.unless) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Kiedy inaczej (unless)'),
      el('div', { class: 'decision-detail-val' }, item.unless)
    ));
  }
  if (missing.length > 0) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Brakujące pola powodu'),
      el('div', { class: 'decision-detail-val' }, missing.join(', '))
    ));
  } else if (!hasAnyReason) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Uzasadnienie'),
      el('div', { class: 'decision-brief-empty' }, 'Brak zapisanych pól uzasadnienia (starszy wpis).')
    ));
  }
  if (item.options.length > 0) {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Opcje'),
      el('ul', { class: 'decision-options-list' },
        item.options.map(opt => {
          const isPicked = opt.label === item.pick;
          const isOverruledTo = item.overrule && opt.label === item.overrule.pick;
          return el('li', { class: 'decision-option-item' + (isOverruledTo ? ' is-overruled' : isPicked ? ' is-picked' : '') },
            el('span', { class: 'decision-option-label' }, opt.label),
            opt.recommended && el('span', { class: 'tag ok' }, 'zalecana'),
            isPicked && el('span', { class: 'tag act' }, 'wybrano'),
            isOverruledTo && el('span', { class: 'tag hot' }, 'zmieniono na'),
            opt.detail && el('span', { class: 'decision-option-detail' }, ` — ${opt.detail}`)
          );
        })
      )
    ));
  }
  if (item.overrule) {
    const ovText = item.overrule.reason
      ? `${item.overrule.pick} — ${item.overrule.reason}`
      : item.overrule.pick;
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Zmiana decyzji (Overrule)'),
      el('div', { class: 'decision-detail-val' }, ovText)
    ));
  }
  if (!item.overrulable && item.notOverrulable && item.recordKind !== 'answer') {
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, 'Status zmiany'),
      el('div', { class: 'decision-brief-empty' }, `Nie można zmienić: ${formatNotOverrulable(item.notOverrulable)}`)
    ));
  }
  if (item.rating && (item.rating.why_not || item.rating.pick)) {
    const parts = [];
    if (item.rating.pick) parts.push(`Wybrałbym: ${item.rating.pick}`);
    if (item.rating.why_not) parts.push(item.rating.why_not);
    fields.push(el('div', { class: 'decision-detail-block' },
      el('div', { class: 'decision-detail-label' }, item.rating.derived ? 'Ocena (z Overrule)' : 'Powód oceny „Nie zgadzam się”'),
      el('div', { class: 'decision-detail-val' }, parts.join(' — '))
    ));
  }
  const facts = [];
  if (item.who) {
    const whoDetail = item.agent ? `${item.who} (${item.model ? `${item.agent}/${item.model}` : item.agent})` : item.who;
    facts.push(`Kto: ${whoDetail}`);
  }
  if (item.item > 0) facts.push(`Pozycja: #${item.item}`);
  if (item.decisionType) facts.push(`Typ: ${item.decisionType}`);
  if (item.rule?.id) facts.push(`Reguła: #${item.rule.id}`);
  if (item.rating?.via) facts.push(`Ocena via: ${item.rating.via}`);
  if (item.at) facts.push(`Czas: ${formatDateTime(item.at)}`);
  if (facts.length > 0) {
    fields.push(el('div', { class: 'decision-detail-facts' }, facts.join(' · ')));
  }
  return el('div', { class: 'decision-details decision-details-scroll', 'data-decision-scroll': 'details' }, fields);
}

function renderDecisionRecordRow(item) {
  const rateBusy = ui.pendingRate.has(item.key);
  const overruleBusy = ui.pendingOverrule.has(item.key);
  const busy = rateBusy || overruleBusy;
  const verdict = item.rating?.verdict || '';
  const unverified = isChatUnverifiedRating(item.rating);
  const expanded = ui.expandedDecisions.has(item.key);
  const altOptions = item.options.filter(o => o?.label && o.label !== item.pick);
  const rateable = isRateable(item);
  const canRate = rateable && mayRate();
  const missing = missingReasonFields(item);
  const canOverrule = canRate && item.overrulable && item.item > 0 && altOptions.length > 0;
  const showDisagreeForm = canRate && !item.overrule && ui.disagreeOpen.has(item.key);
  const showOverruleForm = canOverrule && ui.overruleOpen.has(item.key);

  let statusTag = null;
  if (item.overrule) {
    statusTag = el('span', { class: 'tag hot' }, 'Zmieniono');
  } else if (verdict === 'agree') {
    statusTag = el('span', { class: 'tag ok' }, 'Zgadzam się');
  } else if (verdict === 'disagree') {
    statusTag = el('span', { class: 'tag hot' }, 'Nie zgadzam się');
  } else if (!rateable) {
    statusTag = el('span', { class: 'tag' }, 'Twoja odpowiedź');
  } else {
    statusTag = el('span', { class: 'tag act' }, 'Do oceny');
  }

  const metaParts = [item.who || '', formatTime(item.at)];
  if (item.rating?.at) metaParts.push(`oceniono ${formatTime(item.rating.at)}`);
  if (unverified && item.rating?.batch_id) metaParts.push(`paczka ${item.rating.batch_id}`);
  const meta = metaParts.filter(Boolean).join(' · ');

  const actions = [];
  actions.push(el('button', {
    type: 'button',
    class: 'btn small subtle',
    'data-decision-action': 'details',
    'aria-expanded': String(expanded),
    onclick: () => toggleDecisionDetails(item.key),
  }, expanded ? 'Ukryj szczegóły' : 'Szczegóły'));

  if (canRate && !item.overrule && (verdict !== 'agree' || unverified)) {
    actions.push(el('button', {
      type: 'button',
      class: 'btn small good',
      'data-decision-action': 'rate-agree',
      disabled: busy,
      onclick: () => rateDecision(item.project, item.seq, 'agree'),
    }, rateBusy && ui.pendingRateVerdict[item.key] === 'agree' ? 'Zapisywanie…' : 'Zgadzam się'));
  }
  if (canRate && !item.overrule && (verdict !== 'disagree' || unverified || !item.rating?.why_not)) {
    actions.push(el('button', {
      type: 'button',
      class: 'btn small warn',
      'data-decision-action': 'rate-disagree',
      'aria-expanded': String(showDisagreeForm),
      disabled: busy,
      onclick: () => toggleDisagreeForm(item.key),
    }, !unverified && verdict === 'disagree' ? 'Dodaj „Dlaczego nie”' : 'Nie zgadzam się'));
  }
  if (canOverrule) {
    actions.push(el('button', {
      type: 'button',
      class: 'btn small danger',
      'data-decision-action': 'overrule',
      'aria-expanded': String(showOverruleForm),
      disabled: busy,
      onclick: () => toggleOverruleForm(item.key),
    }, overruleBusy ? 'Zmienianie…' : 'Zmień (Overrule)'));
  }

  let disagreeForm = null;
  if (showDisagreeForm) {
    const draftVal = ui.disagreeDrafts[item.key] ?? item.rating?.why_not ?? '';
    const countEl = el('span', { class: 'decision-why-not-count' }, `${[...draftVal].length}/${MAX_RATING_WHY_NOT}`);
    const textarea = el('textarea', {
      class: 'decision-why-not-input decision-why-not-textarea',
      rows: '2',
      maxlength: String(MAX_RATING_WHY_NOT),
      placeholder: 'Dlaczego nie? (opcjonalnie, maks. 500 znaków)…',
      'aria-label': `Dlaczego nie dla ${item.project}:${item.seq}`,
      'data-decision-action': 'why-not-input',
      disabled: busy,
      oninput: ev => {
        const val = ev.currentTarget.value;
        ui.disagreeDrafts[item.key] = val;
        countEl.textContent = `${[...val].length}/${MAX_RATING_WHY_NOT}`;
      },
      onkeydown: ev => {
        if (ev.key === 'Escape') {
          ev.preventDefault();
          ui.disagreeOpen.delete(item.key);
          renderDecisionsInbox();
        }
      },
    });
    textarea.value = draftVal;

    let pickSelect = null;
    if (altOptions.length > 0) {
      const savedPick = ui.disagreePickDrafts[item.key] ?? item.rating?.pick ?? '';
      pickSelect = el('select', {
        class: 'decision-pick-select',
        'aria-label': `Opcja, którą wybrałbyś dla ${item.project}:${item.seq}`,
        'data-decision-action': 'why-not-pick',
        disabled: busy,
        onchange: ev => { ui.disagreePickDrafts[item.key] = ev.currentTarget.value; },
      },
        el('option', { value: '' }, 'Inna opcja (opcjonalnie)…'),
        altOptions.map(o => el('option', { value: o.label, selected: o.label === savedPick }, o.label))
      );
      pickSelect.value = savedPick;
    }

    disagreeForm = el('form', {
      class: 'decision-disagree-form',
      onsubmit: ev => {
        ev.preventDefault();
        rateDecision(item.project, item.seq, 'disagree', textarea.value, pickSelect ? pickSelect.value : '');
      },
    },
      textarea,
      pickSelect,
      el('div', { class: 'decision-disagree-actions' },
        el('button', {
          type: 'submit',
          class: 'btn small warn',
          'data-decision-action': 'disagree-submit',
          disabled: busy,
        }, rateBusy && ui.pendingRateVerdict[item.key] === 'disagree' ? 'Zapisywanie…' : 'Zapisz ocenę'),
        el('button', {
          type: 'button',
          class: 'btn small subtle',
          'data-decision-action': 'disagree-cancel',
          disabled: busy,
          onclick: () => {
            ui.disagreeOpen.delete(item.key);
            renderDecisionsInbox();
          },
        }, 'Anuluj'),
        countEl
      )
    );
  }

  let overruleForm = null;
  if (showOverruleForm) {
    const reasonInput = el('input', {
      type: 'text',
      class: 'decision-why-not-input',
      maxlength: String(MAX_RATING_WHY_NOT),
      placeholder: 'Opcjonalny powód zmiany…',
      'aria-label': `Powód zmiany decyzji ${item.project}:${item.seq}`,
      'data-decision-action': 'overrule-reason',
      disabled: busy,
      oninput: ev => { ui.overruleDrafts[item.key] = ev.currentTarget.value; },
      onkeydown: ev => {
        if (ev.key === 'Escape') {
          ev.preventDefault();
          ui.overruleOpen.delete(item.key);
          renderDecisionsInbox();
        }
      },
    });
    if (ui.overruleDrafts[item.key]) reasonInput.value = ui.overruleDrafts[item.key];
    overruleForm = el('div', { class: 'decision-overrule-form' },
      reasonInput,
      el('div', { class: 'decision-overrule-opts' },
        altOptions.map(o => el('button', {
          type: 'button',
          class: 'btn small danger',
          'data-decision-action': 'overrule-opt',
          disabled: busy,
          onclick: () => overruleDecision(item, o.label, reasonInput.value),
        }, o.label))
      ),
      el('div', { class: 'decision-disagree-actions' },
        el('button', {
          type: 'button',
          class: 'btn small subtle',
          'data-decision-action': 'overrule-cancel',
          disabled: busy,
          onclick: () => {
            ui.overruleOpen.delete(item.key);
            renderDecisionsInbox();
          },
        }, 'Anuluj')
      )
    );
  }

  const pickLine = item.pick
    ? el('div', { class: 'decision-pick' },
        el('span', { class: 'decision-context-label' }, 'Wybrano: '),
        el('strong', null, item.pick),
        item.overrule && el('span', { class: 'decision-overruled-arrow' }, ' → '),
        item.overrule && el('strong', { class: 'decision-overruled-pick' }, item.overrule.pick)
      )
    : null;

  const contextText = item.relayed ? (item.quote && `„${item.quote}”`) : item.why;
  const collapsedContext = !expanded && contextText
    ? el('div', { class: 'decision-context' },
        el('span', { class: 'decision-context-label' }, item.relayed ? 'Twoje słowa: ' : 'Dlaczego: '),
        contextText)
    : null;

  const savedWhyNotParts = [];
  if (!expanded && verdict === 'disagree' && !item.overrule) {
    if (item.rating?.pick) savedWhyNotParts.push(`Wybrałbym: ${item.rating.pick}`);
    if (item.rating?.why_not) savedWhyNotParts.push(`Powód: ${item.rating.why_not}`);
  }
  const savedWhyNot = savedWhyNotParts.length > 0
    ? el('div', { class: 'decision-rating-note' }, savedWhyNotParts.join(' · '))
    : null;

  const isAuto = item.via === 'auto';
  const autoBadgeText = item.decidedBy ? `AUTO (${item.decidedBy})` : 'AUTO';
  const muted = !!item.overrule || (!unverified && (verdict === 'agree' || verdict === 'disagree')) || !rateable;
  return el('article', {
    class: 'decision-row decision-row-r2' + (muted ? ' is-muted' : '') + (expanded ? ' is-expanded' : ''),
    'data-decision-key': item.key,
  },
    el('div', { class: 'decision-head' },
      el('span', { class: 'tag' }, `${item.project}:${item.seq}`),
      isAuto && el('span', { class: 'tag auto', 'data-auto-badge': '1' }, autoBadgeText),
      item.decisionType && el('span', { class: 'tag' }, item.decisionType),
      item.relayed && el('span', { class: 'tag' }, 'Przekazana przez managera'),
      missing.length > 0 && el('span', { class: 'tag wait' }, 'Niepełny powód'),
      statusTag,
      unverified && el('span', { class: 'tag wait', 'data-rating-unverified': '1', title: item.rating?.source_label || 'z czatu, niepotwierdzone przez dev' }, 'Z czatu · niepotwierdzone')
    ),
    item.question && el('div', { class: 'decision-line' }, item.question),
    pickLine,
    collapsedContext,
    savedWhyNot,
    expanded && renderDecisionRecordDetails(item),
    meta && el('div', { class: 'decision-meta' }, meta),
    actions.length > 0 && el('div', { class: 'decision-actions' }, actions),
    disagreeForm,
    overruleForm
  );
}

function renderDecisionInboxRow(item) {
  return item.kind === 'decision' ? renderDecisionRecordRow(item) : renderDecisionHandoffRow(item);
}

function renderAutoAuditRow(entry) {
  const stopped = entry.outcome === 'stopped' || entry.outcome === 'escalated';
  const decided = !stopped;
  const escalated = entry.outcome === 'escalated';
  const outcomeTag = decided
    ? el('span', { class: entry.outcome === 'decided' ? 'tag ok' : 'tag wait' }, entry.outcome === 'decided' ? 'Podjęta' : 'Niepotwierdzona')
    : el('span', { class: escalated ? 'tag wait' : 'tag hot' }, escalated ? 'Eskalowana' : 'Zatrzymana');
  const botBadge = entry.bot_id ? `AUTO (${entry.bot_id})` : 'AUTO';
  const target = [entry.project, entry.item_id ? `#${entry.item_id}` : '', entry.rev ? `rev ${entry.rev}` : '', entry.session, entry.tool].filter(Boolean).join(' ');
  const detail = decided
    ? [entry.action, entry.pick ? `Wybrano: ${entry.pick}` : '', entry.reason, entry.error].filter(Boolean).join(' · ')
    : [entry.gate_code, entry.reason].filter(Boolean).join(' · ');
  const atUnix = parseDecisionUnix(entry.at);
  return el('article', { class: 'decision-row decision-row-r2', 'data-auto-audit': entry.outcome || '' },
    el('div', { class: 'decision-head' },
      el('span', { class: 'tag auto' }, botBadge),
      outcomeTag,
      target && el('span', { class: 'tag' }, target)
    ),
    detail && el('div', { class: 'decision-context' }, detail),
    atUnix > 0 && el('div', { class: 'decision-meta' }, formatTime(atUnix))
  );
}

function renderDecisionsInbox() {
  const panel = byId('decisions-inbox');
  const list = byId('decisions-inbox-list');
  const countEl = byId('decisions-inbox-count');
  const emptyEl = byId('decisions-inbox-empty');
  const showAllBtn = byId('decisions-show-all');
  const policyEl = byId('decisions-policy');
  const chip = byId('decisions-inbox-chip');
  const fUnrated = byId('decisions-filter-unrated');
  const fAll = byId('decisions-filter-all');
  const fAuto = byId('decisions-filter-auto');
  const autoFilters = byId('auto-audit-filters');
  if (!panel || !list) return;

  const st = ui.managerState;
  const policy = st?.hand_on_policy || null;
  const items = collectDecisionInboxItems();
  const defaultItems = items.filter(isDefaultDecisionItem);
  const hiddenJournals = ui.hiddenJournals || [];
  const hasAuto = (ui.autoAudit || []).length > 0 || !!st?.auto_mode?.active || ui.decisionsFilter === 'auto';
  const show = ui.paired && (items.length > 0 || policy != null || hiddenJournals.length > 0 || hasAuto);

  panel.hidden = !show;
  const hiddenEl = byId('decisions-hidden');
  hiddenEl.hidden = hiddenJournals.length === 0;
  hiddenEl.textContent = hiddenJournals.length > 0
    ? `Bez decyzji z: ${hiddenJournals.map(h => h.project).join(', ')}. Ich dzienników nie da się tu odczytać, zwykle po zmianie serwera tmux.`
    : '';
  hiddenEl.title = hiddenJournals.map(h => `${h.project}: ${h.why}`).join('\n');
  if (chip) {
    chip.hidden = !show;
    if (show) {
      chip.textContent = defaultItems.length > 0 ? `${defaultItems.length} do oceny` : 'Do oceny';
      chip.className = 'crumb-chip decisions-chip' + (defaultItems.length > 0 ? ' has-pending' : '');
    }
  }
  if (!show) {
    list.replaceChildren();
    if (policyEl) { policyEl.hidden = true; policyEl.replaceChildren(); }
    if (countEl) countEl.hidden = true;
    if (emptyEl) emptyEl.hidden = true;
    if (showAllBtn) showAllBtn.hidden = true;
    setDecisionsBanner('');
    return;
  }

  if (countEl) {
    countEl.hidden = items.length === 0;
    if (defaultItems.length > 0) {
      countEl.textContent = `${defaultItems.length} do oceny`;
      countEl.className = 'sb-count hot';
    } else if (items.length > 0) {
      countEl.textContent = 'Ocenione';
      countEl.className = 'sb-count';
    }
  }

  const isAll = ui.decisionsFilter === 'all';
  const isAutoTab = ui.decisionsFilter === 'auto';
  const handoffTotal = Math.max((st?.recent_handoffs || []).length, Number(st?.recent_handoffs_total) || 0);
  const decisionTotal = Math.max((ui.decisions || []).length, Number(ui.decisionsTotal) || 0);
  const totalCount = Math.max(items.length, handoffTotal + decisionTotal);
  const hasMoreHistory = !!st?.handoffs_has_more || !!ui.decisionsHasMore || totalCount > items.length;
  if (fUnrated) {
    fUnrated.classList.toggle('is-active', !isAll && !isAutoTab);
    fUnrated.setAttribute('aria-selected', String(!isAll && !isAutoTab));
    fUnrated.textContent = defaultItems.length > 0 ? `Do oceny (${defaultItems.length})` : 'Do oceny';
  }
  if (fAll) {
    fAll.classList.toggle('is-active', isAll);
    fAll.setAttribute('aria-selected', String(isAll));
    fAll.textContent = totalCount > 0 ? `Historia (${totalCount})` : 'Historia';
  }
  if (fAuto) {
    fAuto.classList.toggle('is-active', isAutoTab);
    fAuto.setAttribute('aria-selected', String(isAutoTab));
    const autoCount = Math.max((ui.autoAudit || []).length, Number(ui.autoAuditTotal) || 0);
    fAuto.textContent = autoCount > 0 ? `Auto audyt (${autoCount})` : 'Auto audyt';
  }
  if (autoFilters) {
    autoFilters.hidden = !isAutoTab;
    byId('auto-audit-all')?.classList.toggle('is-active', ui.autoAuditFilter === 'all');
    byId('auto-audit-decided')?.classList.toggle('is-active', ui.autoAuditFilter === 'decided');
    byId('auto-audit-stopped')?.classList.toggle('is-active', ui.autoAuditFilter === 'stopped');
  }
  if (isAutoTab) {
    const entries = (ui.autoAudit || []).filter(e => {
      if (ui.autoAuditFilter === 'decided') return e.outcome !== 'stopped' && e.outcome !== 'escalated';
      if (ui.autoAuditFilter === 'stopped') return e.outcome === 'stopped' || e.outcome === 'escalated';
      return true;
    });
    list.replaceChildren(...entries.map(renderAutoAuditRow));
    if (emptyEl) {
      emptyEl.hidden = entries.length > 0;
      emptyEl.textContent = entries.length > 0 ? '' : 'Brak wpisów w audycie Auto Mode dla tego filtra.';
    }
    if (showAllBtn) showAllBtn.hidden = true;
    setDecisionsBanner(ui.decisionsError);
    return;
  }

  let focusKey = null;
  let focusAction = null;
  let focusPolicy = false;
  let focusSelStart = null;
  let focusSelEnd = null;
  const activeEl = document.activeElement;
  if (activeEl && typeof activeEl.getAttribute === 'function') {
    const act = activeEl.getAttribute('data-decision-action');
    if (act === 'policy') {
      focusPolicy = true;
    } else if (act) {
      let cur = activeEl.parentNode;
      while (cur && cur !== list) {
        const k = cur.getAttribute?.('data-decision-key');
        if (k) {
          focusKey = k;
          focusAction = act;
          if (typeof activeEl.selectionStart === 'number') {
            focusSelStart = activeEl.selectionStart;
            focusSelEnd = activeEl.selectionEnd;
          }
          break;
        }
        cur = cur.parentNode;
      }
    }
  }

  if (policyEl) {
    policyEl.replaceChildren();
    policyEl.hidden = policy == null;
    if (policy != null) {
      const req = !!policy.require_cards;
      const label = req
        ? `Karty hand-on wymagane${policy.reason ? ' · ' + policy.reason : ''}`
        : 'Przekazania bez karty';
      const policyBtn = el('button', {
        type: 'button',
        class: 'btn small subtle',
        'data-decision-action': 'policy',
        disabled: ui.policyBusy,
        onclick: () => setHandOnPolicy(!req),
      }, req ? 'Włącz tryb selektywny' : 'Wymagaj kart');
      policyEl.append(
        el('span', { class: 'decisions-policy-label' + (req ? ' warn' : '') }, label),
        policyBtn
      );
      if (focusPolicy && !ui.policyBusy) {
        policyBtn.focus?.({ preventScroll: true });
      }
    }
  }

  setDecisionsBanner(ui.decisionsError);

  const sbScrollEl = narrow.matches ? (byId('sidebar-scroll') || panel.parentNode) : panel.parentNode;
  const savedSidebarScroll = sbScrollEl && typeof sbScrollEl.scrollTop === 'number' ? sbScrollEl.scrollTop : null;

  const findDecisionScrollEl = node => {
    if (!node || typeof node !== 'object') return null;
    if (node.getAttribute?.('data-decision-scroll')) return node;
    for (const child of (node.children || [])) {
      const found = findDecisionScrollEl(child);
      if (found) return found;
    }
    return null;
  };
  const briefScroll = new Map();
  for (const existingRow of (list.children || [])) {
    const key = existingRow?.getAttribute?.('data-decision-key');
    if (!key) continue;
    const scrollEl = findDecisionScrollEl(existingRow);
    if (scrollEl && typeof scrollEl.scrollTop === 'number' && scrollEl.scrollTop > 0) {
      briefScroll.set(key, scrollEl.scrollTop);
    }
  }

  const visible = isAll ? items : defaultItems.slice(0, DEFAULT_DECISIONS_LIMIT);
  const previous = previousCards(list);
  const rows = visible.map(item => {
    const id = item.kind === 'handoff' ? item.id : item.key;
    const state = JSON.stringify([item.raw, mayRate(), ui.expandedDecisions.has(item.key), ui.disagreeOpen.has(id),
      ui.overruleOpen.has(item.key), ui.pendingStop.has(id), ui.pendingRate.has(id),
      ui.pendingRateVerdict[id], ui.pendingOverrule.has(item.key)]);
    const old = previous.get(item.key);
    if (cardState.get(old) === state) return old;
    const row = renderDecisionInboxRow(item);
    cardState.set(row, state);
    return row;
  });
  placeCards(list, rows);

  if (briefScroll.size > 0) {
    for (const row of rows) {
      const key = row?.getAttribute?.('data-decision-key');
      if (!key || !briefScroll.has(key)) continue;
      const scrollEl = findDecisionScrollEl(row);
      if (scrollEl) {
        scrollEl.scrollTop = briefScroll.get(key);
      }
    }
  }
  if (savedSidebarScroll !== null && sbScrollEl) {
    sbScrollEl.scrollTop = savedSidebarScroll;
  }

  if (focusKey && focusAction) {
    const findActionBtn = node => {
      if (!node || typeof node !== 'object') return null;
      if (node.getAttribute?.('data-decision-action') === focusAction) return node;
      for (const child of (node.children || [])) {
        const found = findActionBtn(child);
        if (found) return found;
      }
      return null;
    };
    const matchRow = rows.find(r => r.getAttribute?.('data-decision-key') === focusKey);
    const matchBtn = matchRow ? findActionBtn(matchRow) : null;
    if (matchBtn && matchBtn !== document.activeElement && !matchBtn.disabled) {
      matchBtn.focus?.({ preventScroll: true });
      if (focusSelStart !== null && focusSelEnd !== null && typeof matchBtn.setSelectionRange === 'function') {
        try { matchBtn.setSelectionRange(focusSelStart, focusSelEnd); } catch {}
      }
    }
  }

  if (emptyEl) {
    emptyEl.hidden = visible.length > 0;
    if (visible.length === 0) {
      emptyEl.textContent = items.length === 0 ? 'Brak przekazanych decyzji.' : 'Wszystkie ostatnie decyzje ocenione.';
    }
  }

  if (showAllBtn) {
    if (!isAll) {
      const hasMoreToShow = totalCount > visible.length;
      showAllBtn.hidden = !hasMoreToShow;
      showAllBtn.disabled = false;
      if (hasMoreToShow) {
        showAllBtn.textContent = `Historia (${totalCount})`;
      }
    } else {
      showAllBtn.hidden = !hasMoreHistory;
      showAllBtn.disabled = ui.loadingMoreHandoffs;
      if (hasMoreHistory) {
        showAllBtn.textContent = ui.loadingMoreHandoffs
          ? 'Ładowanie…'
          : `Pokaż więcej (${items.length}/${totalCount})`;
      }
    }
  }
}

async function loadMoreHandoffs() {
  if (ui.loadingMoreHandoffs) return;
  ui.loadingMoreHandoffs = true;
  if (ui.managerState?.handoffs_has_more) {
    ui.handoffsLimit = ui.handoffsLimit > 0 ? ui.handoffsLimit + 100 : 0;
  }
  if (ui.decisionsHasMore) {
    ui.decisionsLimit = ui.decisionsLimit > 0 ? ui.decisionsLimit + 100 : 0;
  }
  renderDecisionsInbox();
  try {
    await Promise.all([fetchState(), fetchDecisions()]);
  } catch {
    setDecisionsBanner('No reply from your Mac while loading older decisions.');
  } finally {
    ui.loadingMoreHandoffs = false;
    renderDecisionsInbox();
  }
}

async function rateDecision(project, seq, verdict = 'agree', whyNot = '', pick = '') {
  const key = `decision:${project}:${seq}`;
  if (!project || !seq || ui.pendingRate.has(key)) return;
  const cleanWhyNot = verdict === 'disagree' ? String(whyNot || '').trim() : '';
  const cleanPick = verdict === 'disagree' ? String(pick || '').trim() : '';
  if ([...cleanWhyNot].length > MAX_RATING_WHY_NOT) {
    setDecisionsBanner(`Powód może mieć maksymalnie ${MAX_RATING_WHY_NOT} znaków.`);
    return;
  }
  ui.pendingRate.add(key);
  ui.pendingRateVerdict[key] = verdict;
  setDecisionsBanner('');
  renderDecisionsInbox();
  try {
    const payload = { project, seq, verdict };
    if (cleanWhyNot) payload.why_not = cleanWhyNot;
    if (cleanPick) payload.pick = cleanPick;
    const res = await api('POST', '/v1/manager/decisions/rate', payload);
    if (res.status === 401) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to rate decisions.');
      return;
    }
    if (res.status === 403) {
      setDecisionsBanner(res.data?.error || 'Session not authorized to rate decisions.');
      return;
    }
    if (!res.ok) {
      setDecisionsBanner(res.data?.error || `Could not rate ${project}:${seq} (${res.status}).`);
      return;
    }
    ui.decisionsSeq++;
    ui.disagreeOpen.delete(key);
    delete ui.disagreeDrafts[key];
    delete ui.disagreePickDrafts[key];
    const rating = res.data?.rating || {
      verdict,
      ...(cleanWhyNot ? { why_not: cleanWhyNot } : {}),
      ...(cleanPick ? { pick: cleanPick } : {}),
      via: 'web',
      at: new Date().toISOString(),
    };
    ui.decisions = (ui.decisions || []).map(d =>
      d.project === project && Number(d.seq) === Number(seq) ? { ...d, rating } : d
    );
    if (res.data?.message) byId('send-status').textContent = res.data.message;
    renderDecisionsInbox();
    await refreshAll(false);
  } catch {
    setDecisionsBanner('No reply from your Mac while saving rating.');
  } finally {
    ui.pendingRate.delete(key);
    delete ui.pendingRateVerdict[key];
    renderDecisionsInbox();
  }
}

async function overruleDecision(item, option, reason = '') {
  if (!item || !option || ui.pendingOverrule.has(item.key)) return;
  const cleanReason = String(reason || '').trim();
  const boss = item.project === 'manager' ? 'manager' : `boss-${item.project}`;
  ui.pendingOverrule.add(item.key);
  setDecisionsBanner('');
  renderDecisionsInbox();
  try {
    const payload = {
      boss,
      id: item.item,
      text: item.question,
      option,
      ...(cleanReason ? { reason: cleanReason } : {}),
    };
    const res = await api('POST', '/v1/overrule', payload);
    if (res.status === 401) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to overrule decisions.');
      return;
    }
    if (res.status === 403) {
      setDecisionsBanner(res.data?.error || 'Session not authorized to overrule decisions.');
      return;
    }
    if (!res.ok) {
      setDecisionsBanner(res.data?.error || `Could not overrule ${item.project}:${item.seq} (${res.status}).`);
      return;
    }
    ui.decisionsSeq++;
    ui.overruleOpen.delete(item.key);
    delete ui.overruleDrafts[item.key];
    const nowIso = new Date().toISOString();
    ui.decisions = (ui.decisions || []).map(d => {
      if (d.project !== item.project || Number(d.seq) !== Number(item.seq)) return d;
      return {
        ...d,
        overrulable: false,
        not_overrulable_reason: 'already overruled',
        overrule: { at: nowIso, pick: option, reason: cleanReason },
        rating: { at: nowIso, verdict: 'disagree', why_not: cleanReason, pick: option, via: 'page', derived: true },
      };
    });
    byId('send-status').textContent = `Zmieniono decyzję ${item.project}:${item.seq} na „${option}”.`;
    renderDecisionsInbox();
    await refreshAll(false);
  } catch {
    setDecisionsBanner('No reply from your Mac while overruling decision.');
  } finally {
    ui.pendingOverrule.delete(item.key);
    renderDecisionsInbox();
  }
}

async function rateHandoff(id, verdict = 'agree', whyNot = '') {
  if (!id || ui.pendingRate.has(id)) return;
  const cleanWhyNot = verdict === 'disagree' ? String(whyNot || '').trim() : '';
  if ([...cleanWhyNot].length > MAX_RATING_WHY_NOT) {
    setDecisionsBanner(`Powód może mieć maksymalnie ${MAX_RATING_WHY_NOT} znaków.`);
    return;
  }
  ui.pendingRate.add(id);
  ui.pendingRateVerdict[id] = verdict;
  setDecisionsBanner('');
  renderDecisionsInbox();
  try {
    const payload = { id, verdict };
    if (cleanWhyNot) payload.why_not = cleanWhyNot;
    const res = await api('POST', '/v1/manager/handoffs/rate', payload);
    if (res.status === 401) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to rate decisions.');
      return;
    }
    if (res.status === 403) {
      setDecisionsBanner(res.data?.error || 'Session not authorized to rate decisions.');
      return;
    }
    if (!res.ok) {
      setDecisionsBanner(res.data?.error || `Could not rate #${id} (${res.status}).`);
      return;
    }
    ui.stateSeq++;
    ui.disagreeOpen.delete(id);
    delete ui.disagreeDrafts[id];
    const rating = res.data?.rating || { verdict, ...(cleanWhyNot ? { why_not: cleanWhyNot } : {}), actor: 'user', via: 'page', at: Math.floor(Date.now() / 1000) };
    if (Array.isArray(ui.managerState?.recent_handoffs)) {
      ui.managerState.recent_handoffs = ui.managerState.recent_handoffs.map(h =>
        String(h?.id || '').trim().toUpperCase() === id.toUpperCase() ? { ...h, rating } : h
      );
    }
    if (res.data?.message) byId('send-status').textContent = res.data.message;
    renderDecisionsInbox();
    await refreshAll(false);
  } catch {
    setDecisionsBanner('No reply from your Mac while saving rating.');
  } finally {
    ui.pendingRate.delete(id);
    delete ui.pendingRateVerdict[id];
    renderDecisionsInbox();
  }
}

async function stopHandoff(id) {
  if (!id || ui.pendingStop.has(id)) return;
  ui.pendingStop.add(id);
  setDecisionsBanner('');
  setSendBanner('');
  renderDecisionsInbox();
  try {
    const res = await api('POST', '/v1/manager/handoffs/stop', { id });
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to stop handoffs.');
      return;
    }
    if (!res.ok) {
      setDecisionsBanner(res.data?.error || `Could not stop #${id} (${res.status}).`);
      return;
    }
    ui.stateSeq++;
    if (res.data?.message) byId('send-status').textContent = res.data.message;
    await refreshAll(false);
  } catch {
    setDecisionsBanner('No reply from your Mac while stopping handoff.');
  } finally {
    ui.pendingStop.delete(id);
    renderDecisionsInbox();
  }
}

async function setHandOnPolicy(requireCards) {
  if (ui.policyBusy) return;
  ui.policyBusy = true;
  setDecisionsBanner('');
  setSendBanner('');
  renderDecisionsInbox();
  try {
    const res = await api('POST', '/v1/manager/handoffs/policy', { require_cards: !!requireCards });
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to change hand-on policy.');
      return;
    }
    if (!res.ok) {
      setDecisionsBanner(res.data?.error || `Could not update card policy (${res.status}).`);
      return;
    }
    ui.stateSeq++;
    await refreshAll(false);
  } catch {
    setDecisionsBanner('No reply from your Mac while updating card policy.');
  } finally {
    ui.policyBusy = false;
    renderDecisionsInbox();
  }
}

function renderInbox() {
  const lane = byId('scroll-lane');
  onLaneScroll(); // a scroll whose event is still to come
  const follow = ui.followBottom || (!lane.hidden && isNearBottom(lane));
  renderCards();
  renderHeader();
  if (!lane.hidden) {
    if (follow && !readerBusy()) scrollToEnd();
    else keepPlace();
  }
  updateScrollBottomBtn();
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

// rowOf finds a message by its key: a redraw makes new nodes
function rowOf(key) {
  return [...byId('feed').children].find(n => n.dataset.key === key);
}

// Selecting text, the reader is taken nowhere
function readerBusy() {
  const lane = byId('scroll-lane');
  if (lane.hidden) return false;
  const sel = getSelection();
  return !sel.isCollapsed && lane.contains(sel.anchorNode);
}

function notePlace() {
  const lane = byId('scroll-lane');
  const { top, bottom } = lane.getBoundingClientRect();
  ui.laneHeight = lane.scrollHeight;
  ui.place = [];
  for (const node of byId('feed').children) {
    const r = node.getBoundingClientRect();
    if (r.bottom <= top) continue;
    if (r.top >= bottom) break;
    ui.place.push({ key: node.dataset.key, top: r.top - top });
  }
  // A picture in a message cut off at the top pushes the next ones down
  if (ui.place[0]?.top < 0 && ui.place[1]) ui.place.shift();
}

// keepPlace undoes what a change above the messages in view did to them. The lane has overflow-anchor: none, as
// browsers differ in it.
function keepPlace() {
  const lane = byId('scroll-lane');
  const p = ui.place.find(p => p.key && rowOf(p.key));
  if (p) moveLane(lane.scrollTop + rowOf(p.key).getBoundingClientRect().top - lane.getBoundingClientRect().top - p.top);
  else notePlace();
  if (isNearBottom(lane)) ui.followBottom = true;
  else if (readerBusy()) ui.followBottom = false; // the end moved away from them
}

function moveLane(top) {
  const lane = byId('scroll-lane');
  if (Math.abs(lane.scrollTop - top) >= 1) lane.scrollTop = top; // setting it stops a touch scroll under way
  ui.laneTop = lane.scrollTop;
  if (ui.drawerSavedScrollTop != null) ui.drawerSavedScrollTop = lane.scrollTop;
  notePlace();
}

// noteReader reads from the lane's position whether the reader is at its end.
function noteReader() {
  ui.followBottom = isNearBottom();
  notePlace();
}

function onLaneScroll() {
  const lane = byId('scroll-lane');
  if (lane.hidden || (narrow.matches && isMobileDrawerOpen())) return;
  if (lane.scrollTop !== ui.laneTop) {
    ui.laneTop = lane.scrollTop;
    noteReader();
  }
  updateScrollBottomBtn();
}

// What the reader opens or closes in the lane moves its end without a scroll
function onLaneToggle() {
  const lane = byId('scroll-lane');
  if (lane.hidden || lane.scrollHeight === ui.laneHeight) return;
  noteReader();
  updateScrollBottomBtn();
}

// A late image, a growing message box, a smaller window
function onLaneSizes() {
  const lane = byId('scroll-lane');
  if (lane.hidden) return;
  if (!isNearBottom(lane)) onLaneScroll(); // at the end it may be the browser's clamping
  if (ui.followBottom && !readerBusy()) scrollToEnd();
  else keepPlace();
  updateScrollBottomBtn();
}

function scrollToEnd() {
  const lane = byId('scroll-lane');
  moveLane(lane.scrollHeight - lane.clientHeight);
  ui.followBottom = true;
}

const cardSizes = new ResizeObserver(markCutCommands);
const laneSizes = new ResizeObserver(onLaneSizes);

function updateScrollBottomBtn() {
  const lane = byId('scroll-lane');
  const btn = byId('scroll-bottom-btn');
  if (!btn || lane.hidden) return;
  const near = isNearBottom(lane);
  if (near) ui.unreadBelow = false;
  btn.hidden = near;
  const dot = byId('scroll-bottom-dot');
  if (dot) dot.hidden = !ui.unreadBelow;
  btn.setAttribute('aria-label', ui.unreadBelow ? 'Przejdź do nowych wiadomości' : 'Przewiń na dół');
}

function scrollToBottomNow() {
  scrollToEnd();
  ui.pendingScrollBottom = false;
  updateScrollBottomBtn();
}

function renderFeed(scrollToBottom = false, markUnread = true) {
  const lane = byId('scroll-lane');
  onLaneScroll();
  const follow = scrollToBottom || (!readerBusy() && (ui.followBottom || (!lane.hidden && isNearBottom(lane))));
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
      const meta = [formatTime(m.timestamp), m.via ? `via ${m.via}` : '', m.note || ''].filter(Boolean).join(' · ');
      const imgGrid = renderChatImageGrid(m.images, m.text);
      const pill = imgGrid
        ? el('div', { class: 'msg-user-pill has-images' },
            imgGrid,
            String(m.text || '').trim() && el('div', { class: 'msg-user-text' }, renderUserPillContent(m.text))
          )
        : el('div', { class: 'msg-user-pill' }, renderUserPillContent(m.text));
      feed.append(el('div', { class: 'msg-row user' },
        pill,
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

  ui.messages.slice(prevDrawn).forEach((m, i) => { feed.children[prevDrawn + i].dataset.key = m.id; });
  ui.drawn = ui.messages.length;
  const added = ui.drawn > prevDrawn;
  if (added && lane.hidden) {
    if (follow && markUnread) ui.pendingScrollBottom = true;
    else ui.unreadBelow ||= markUnread;
  } else if (added && follow && markUnread) {
    scrollToEnd();
    ui.unreadBelow = false;
  } else if (added) {
    keepPlace();
    if (markUnread) {
      noteReader();
      ui.unreadBelow = !isNearBottom(lane);
    }
  }
  updateScrollBottomBtn();
}

async function fetchState() {
  const seq = ++ui.stateSeq;
  const path = ui.handoffsLimit === 0
    ? '/v1/manager/state?handoffs_limit=all'
    : ui.handoffsLimit > 100
      ? `/v1/manager/state?handoffs_limit=${ui.handoffsLimit}`
      : '/v1/manager/state';
  const res = await api('GET', path);
  if (seq !== ui.stateSeq) return false;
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
    const could = ui.managerState?.answers_prompts, can = res.data.answers_prompts;
    if (ui.managerState && !could !== !can) {
      setInboxBanner(can ? 'Z tego urządzenia możesz teraz odpowiadać na prompty o uprawnienia.' : 'To urządzenie nie może już odpowiadać na prompty o uprawnienia.', can ? '' : 'warn');
    }
    if (!res.data.may_rate) {
      ui.disagreeOpen.clear();
      ui.overruleOpen.clear();
    }
    ui.managerState = res.data;
  }
  return res.ok;
}

// fetchBoard asks with the ETag of the board shown: an unchanged one answers 304, with no body.
async function fetchBoard() {
  const seq = ++ui.boardSeq, dialogsAsked = ui.dialogsSeq, asked = ui.board ? ui.boardEtag : '';
  const res = await api('GET', '/v1/board', null, TIMEOUT_MS, asked ? { 'If-None-Match': asked } : null);
  if (res.status === 401) {
    ui.paired = ui.boardFailed = false;
    ui.boardRead = Math.max(ui.boardRead, seq);
    ui.dialogsRead = Math.max(ui.dialogsRead, dialogsAsked); // asked for before it: the same session's
    return;
  }
  if (seq <= ui.boardRead) return;
  if (res.status === 403) {
    ui.boardRead = seq;
    ui.board = null;
    ui.boardEtag = '';
    ui.boardDenied = true;
    ui.boardFailed = false;
  } else if (res.status === 304 && asked && asked === ui.boardEtag) {
    ui.boardRead = seq;
    ui.boardFailed = false;
  } else if (res.status === 304 && asked) {
    boardOnTick(); // another board came meanwhile, and the one this 304 confirms isn't shown
  } else if (res.ok && res.data) {
    ui.boardRead = seq;
    ui.board = res.data;
    ui.boardEtag = res.etag;
    ui.boardDenied = ui.boardFailed = false;
  } else ui.boardFailed = true;
}

// boardOnTick reads the board one read at a time: a tick during one gets a single read after it.
let boardReading = null, boardReadNext = null;

function readBoard() {
  const read = fetchBoard(), seq = ui.boardSeq;
  boardReading = read.catch(() => { if (ui.boardRead < seq) ui.boardFailed = true; }).then(renderInbox).catch(() => {}).finally(() => { boardReading = null; });
  return boardReading;
}

function boardOnTick() {
  if (boardReadNext) return boardReadNext;
  if (!boardReading) return readBoard();
  boardReadNext = boardReading.then(() => {
    boardReadNext = null;
    return readBoard();
  });
  return boardReadNext;
}

// fetchDialogs is whether it read the whole list.
async function fetchDialogs() {
  const seq = ++ui.dialogsSeq, boardAsked = ui.boardSeq;
  const res = await api('GET', '/v1/manager/dialogs');
  if (res.status === 401) {
    ui.paired = ui.dialogsFailed = false;
    ui.dialogsRead = Math.max(ui.dialogsRead, seq); // not a later one: it may be a new pairing's
    ui.boardRead = Math.max(ui.boardRead, boardAsked);
    return false;
  }
  if (seq <= ui.dialogsRead) return false;
  if (res.status === 403) {
    ui.dialogsRead = seq;
    ui.dialogs = [];
    ui.dialogsDenied = true;
    ui.dialogsFailed = false;
    return true;
  }
  if (res.ok && Array.isArray(res.data)) {
    ui.dialogsRead = seq;
    ui.dialogs = res.data;
    ui.dialogsDenied = ui.pairOpen = false;
    ui.dialogsFailed = !!res.unread;
    return !res.unread;
  }
  ui.dialogsFailed = true;
  return false;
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

// overruleEnded: a decision shown as overrulable has passed its 24 hours, which changes no journal.
function overruleEnded() {
  const now = Date.now() / 1000, ends = d => parseDecisionUnix(d.at) + 24 * 3600;
  return ui.decisions.some(d => d.overrulable && ends(d) > ui.decisionsAt && ends(d) <= now); // once: a skewed clock would ask every tick
}

// fetchDecisions is whether it read them.
async function fetchDecisions() {
  const seq = ++ui.decisionsSeq;
  const path = ui.decisionsLimit === 0
    ? '/v1/manager/decisions?limit=all'
    : ui.decisionsLimit > 100
      ? `/v1/manager/decisions?limit=${ui.decisionsLimit}`
      : '/v1/manager/decisions';
  try {
    const res = await api('GET', path);
    if (seq !== ui.decisionsSeq) return;
    if (res.status === 401) {
      ui.paired = false;
      return;
    }
    if (res.ok && res.data && Array.isArray(res.data.decisions)) {
      ui.decisions = res.data.decisions;
      ui.decisionsTotal = Number(res.data.total) || res.data.decisions.length;
      ui.decisionsHasMore = !!res.data.has_more;
      ui.hiddenJournals = Array.isArray(res.data.hidden_journals) ? res.data.hidden_journals : [];
      ui.decisionsAt = Date.now() / 1000;
      return true;
    }
  } catch {
    // Keep last loaded R2 decisions on transient error.
  }
  return false;
}

async function fetchAutoAudit() {
  const seq = ++ui.autoAuditSeq;
  const path = `/v1/manager/auto-mode/audit?filter=${encodeURIComponent(ui.autoAuditFilter || 'all')}&limit=100`;
  try {
    const res = await api('GET', path);
    if (seq !== ui.autoAuditSeq) return false;
    if (res.ok && res.data && Array.isArray(res.data.entries)) {
      ui.autoAudit = res.data.entries;
      ui.autoAuditTotal = Number(res.data.total) || res.data.entries.length;
      return true;
    }
  } catch {
    // Keep last loaded auto audit on transient error.
  }
  return false;
}

function refreshAll(resetFeed = false) {
  return queueRefresh(true, resetFeed);
}

// refreshManager is for a manager tick: the state and messages, the prompts and decisions only when the state says they changed.
function refreshManager() {
  return queueRefresh(false, false);
}

// queueRefresh runs one refresh at a time: asked for during one, a single one more runs after it, all it was asked for.
function queueRefresh(full, resetFeed) {
  const queued = ui.refreshNext;
  if (queued) {
    queued.full ||= full;
    queued.resetFeed ||= resetFeed;
    return queued.done;
  }
  if (!ui.refreshing) return startRefresh(full, resetFeed);
  const next = ui.refreshNext = { full, resetFeed };
  next.done = ui.refreshing.catch(() => {}).then(() => {
    ui.refreshNext = null;
    return startRefresh(next.full, next.resetFeed);
  });
  return next.done;
}

function startRefresh(full, resetFeed) {
  const p = runRefresh(full, resetFeed).finally(() => {
    if (ui.refreshing === p) ui.refreshing = null;
  });
  ui.refreshing = p;
  return p;
}

async function runRefresh(full, resetFeed) {
  try {
    await fetchState();
    if (ui.paired) {
      const st = ui.managerState || {};
      const dialogsKey = `${st.dialogs_version}${st.answers_prompts}${st.answers_questions}`;
      const decisionsKey = `${st.decisions_version}${st.may_rate}`;
      const autoModeKey = `${st.auto_mode_version || ''}`;
      const reads = [fetchMessages(resetFeed)];
      if (full || dialogsKey !== ui.dialogsKey) reads.push(fetchDialogs().then(ok => { ui.dialogsKey = ok ? dialogsKey : null; }));
      if (full || decisionsKey !== ui.decisionsKey || overruleEnded()) reads.push(fetchDecisions().then(ok => { ui.decisionsKey = ok ? decisionsKey : null; }));
      if (ui.decisionsFilter === 'auto' || (autoModeKey && (full || autoModeKey !== ui.autoModeKey))) {
        reads.push(fetchAutoAudit().then(ok => { ui.autoModeKey = ok ? autoModeKey : null; }));
      }
      if (full) reads.push(fetchBoard()); // after the prompts: a 401 on it drops them too
      else if (ui.boardFailed) reads.push(boardOnTick()); // a failed read has no tick of its own to retry it
      await Promise.all(reads);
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
  es.addEventListener('board', ev => {
    resetQuiet();
    if (ui.board && ev.data && ev.data === ui.boardEtag && ui.boardRead === ui.boardSeq) return; // none on the way to replace it
    boardOnTick();
  });
  es.addEventListener('manager', ev => {
    resetQuiet();
    if (ev.data && ev.data === ui.lastManagerTick) return;
    ui.lastManagerTick = ev.data || '';
    refreshManager();
  });
  es.onerror = () => {
    disconnectSSE();
    if (ui.paired) setLine('Reconnecting…', true); // unpaired, the stream is refused: the line says so
    scheduleReconnect();
  };
}

function fmtBytes(n) {
  if (n >= 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + ' MB';
  return Math.max(1, Math.round(n / 1024)) + ' KB';
}

function cloneSvgTemplate(id) {
  const tpl = byId(id);
  if (!tpl?.cloneNode) return null;
  const icon = tpl.cloneNode(true);
  icon.removeAttribute?.('id');
  icon.removeAttribute?.('hidden');
  icon.hidden = false;
  return icon;
}

function cloneImageIconSvg() {
  return cloneSvgTemplate('img-marker-svg');
}

function makeImageMarkerEl() {
  const span = el('span', { class: 'msg-img-marker' });
  const icon = cloneImageIconSvg();
  if (icon) span.append(icon);
  span.append('[image]');
  return span;
}

function validWebImageID(id) {
  return typeof id === 'string' && WEB_IMAGE_ID_RE.test(id);
}

function managerImageURL(id, thumb = false) {
  return `/v1/manager/images/${encodeURIComponent(id)}${thumb ? '?thumb=1' : ''}`;
}

function replaceNode(oldNode, newNode) {
  if (!oldNode) return;
  if (typeof oldNode.replaceWith === 'function') {
    oldNode.replaceWith(newNode);
    return;
  }
  const parent = oldNode.parentNode;
  if (!parent) return;
  if (typeof parent.replaceChild === 'function') {
    parent.replaceChild(newNode, oldNode);
    return;
  }
  const idx = (parent.children || []).indexOf(oldNode);
  if (idx >= 0) {
    newNode.parentNode = parent;
    parent.children[idx] = newNode;
  }
}

function makeExpiredImageTile(id) {
  const pill = el('span', { class: 'msg-img-expired-pill' },
    cloneSvgTemplate('img-expired-svg'),
    el('span', null, 'Obraz wygasł')
  );
  return el('div', {
    class: 'msg-img-expired',
    role: 'status',
    title: id ? `Obraz ${id} wygasł lub został usunięty` : 'Obraz wygasł',
  }, pill);
}

function makeExpiredQueuePill(id) {
  return el('span', {
    class: 'queue-thumb-expired',
    role: 'status',
    title: id ? `Obraz ${id} wygasł lub został usunięty` : 'Obraz wygasł',
  }, cloneSvgTemplate('img-expired-svg'), el('span', null, 'Obraz wygasł'));
}

function renderChatImageGrid(rawImages, captionText = '') {
  const valid = (Array.isArray(rawImages) ? rawImages : [])
    .map(im => String(im?.id || '').trim())
    .filter(validWebImageID);
  if (valid.length === 0) return null;

  const caption = String(captionText || '').replace(/\s+/g, ' ').trim();
  const entries = valid.map((id, i) => ({
    id,
    title: valid.length > 1 ? `Załączony obraz ${i + 1} z ${valid.length}` : 'Załączony obraz',
    caption,
    expired: false,
  }));

  const countAttr = String(Math.min(entries.length, 4));
  const grid = el('div', { class: 'msg-img-grid', 'data-count': countAttr });
  if (grid.dataset) grid.dataset.count = countAttr;

  entries.forEach((entry, idx) => {
    const btn = el('button', {
      type: 'button',
      class: 'msg-thumb',
      'data-image-id': entry.id,
      'aria-label': `Powiększ obraz ${idx + 1} z ${entries.length}`,
      onclick: () => {
        const live = entries.filter(e => !e.expired);
        const liveIdx = live.indexOf(entry);
        if (liveIdx >= 0) openLightbox(live, liveIdx, btn);
      },
    });
    const imgEl = el('img', {
      src: managerImageURL(entry.id, true),
      alt: entry.title,
      loading: 'lazy',
      decoding: 'async',
      onerror: () => {
        if (entry.expired) return;
        entry.expired = true;
        replaceNode(btn, makeExpiredImageTile(entry.id));
      },
    });
    const zoomHint = el('span', { class: 'msg-thumb-zoom', 'aria-hidden': 'true' }, cloneSvgTemplate('img-zoom-svg'));
    btn.append(imgEl, zoomHint);
    laneSizes.observe(btn);
    grid.append(btn);
  });

  return grid;
}

// queueThumbnails keeps an item's thumbnails over the bar's redraws: new <img> nodes would ask the server for each one again.
function queueThumbnails(item, pos, preview) {
  const key = JSON.stringify([pos, preview, item?.images]);
  const kept = ui.queueThumbs.get(item?.id);
  if (kept?.key === key) return kept.node;
  const node = renderQueueThumbnails(item?.images, pos, preview, () => ui.queueThumbs.delete(item?.id));
  ui.queueThumbs.set(item?.id, { key, node });
  return node;
}

function renderQueueThumbnails(rawImages, pos, previewText, onExpired) {
  const valid = (Array.isArray(rawImages) ? rawImages : [])
    .map(im => String(im?.id || '').trim())
    .filter(validWebImageID);
  if (valid.length === 0) return null;

  const caption = String(previewText || '').trim();
  const entries = valid.map((id, i) => ({
    id,
    title: `Załącznik ${i + 1} z kolejki #${pos}`,
    caption: caption || `Kolejka #${pos}`,
    expired: false,
  }));

  const wrap = el('div', {
    class: 'queue-thumbs',
    'aria-label': `Załączone obrazy (${entries.length})`,
  });

  entries.forEach((entry, idx) => {
    const tBtn = el('button', {
      type: 'button',
      class: 'queue-thumb',
      'data-image-id': entry.id,
      'aria-label': `Podgląd załącznika ${idx + 1} z kolejki #${pos}`,
      title: entry.title,
      onclick: () => {
        const live = entries.filter(e => !e.expired);
        const liveIdx = live.indexOf(entry);
        if (liveIdx >= 0) openLightbox(live, liveIdx, tBtn);
      },
    });
    const imgEl = el('img', {
      src: managerImageURL(entry.id, true),
      alt: entry.title,
      loading: 'lazy',
      decoding: 'async',
      onerror: () => {
        if (entry.expired) return;
        entry.expired = true;
        replaceNode(tBtn, makeExpiredQueuePill(entry.id));
        onExpired(); // the next redraw asks again
      },
    });
    tBtn.append(imgEl);
    wrap.append(tBtn);
  });

  return wrap;
}

function updateLightboxView() {
  const lb = ui.lightbox;
  const item = lb.items[lb.index];
  if (!item) return;

  const lbImg = byId('lb-img');
  const lbErr = byId('lb-error');
  const lbTitle = byId('lb-title');
  const lbCounter = byId('lb-counter');
  const lbCaption = byId('lb-caption');
  const lbId = byId('lb-id');
  const lbPrev = byId('lb-prev');
  const lbNext = byId('lb-next');

  if (lbErr) lbErr.hidden = true;
  if (lbImg) {
    lbImg.hidden = false;
    const fullSrc = managerImageURL(item.id, false);
    lbImg.src = fullSrc;
    lbImg.setAttribute?.('src', fullSrc);
    lbImg.alt = item.title || 'Podgląd obrazka';
    lbImg.setAttribute?.('alt', item.title || 'Podgląd obrazka');
  }
  if (lbTitle) lbTitle.textContent = item.title || 'Podgląd obrazka';
  if (lbCaption) lbCaption.textContent = item.caption || '';
  if (lbId) lbId.textContent = item.id || '';

  const total = lb.items.length;
  if (total > 1) {
    if (lbCounter) {
      lbCounter.hidden = false;
      lbCounter.textContent = `${lb.index + 1} / ${total}`;
    }
    if (lbPrev) {
      lbPrev.hidden = false;
      lbPrev.disabled = lb.index === 0;
    }
    if (lbNext) {
      lbNext.hidden = false;
      lbNext.disabled = lb.index === total - 1;
    }
  } else {
    if (lbCounter) lbCounter.hidden = true;
    if (lbPrev) lbPrev.hidden = true;
    if (lbNext) lbNext.hidden = true;
  }
}

function openLightbox(items, index = 0, triggerEl = null) {
  const list = (Array.isArray(items) ? items : []).filter(it => it && validWebImageID(it.id) && !it.expired);
  if (list.length === 0) return;
  const lbEl = byId('lightbox');
  if (!lbEl) return;

  ui.lightbox.open = true;
  ui.lightbox.items = list;
  ui.lightbox.index = Math.max(0, Math.min(Number(index) || 0, list.length - 1));
  ui.lightbox.triggerEl = triggerEl || null;

  updateLightboxView();
  byId('scroll-lane')?.classList?.add('is-locked');
  document.body?.classList?.add('lb-open');
  lbEl.hidden = false;
  lbEl.classList?.add('is-open');
  byId('lb-close')?.focus?.();
}

function closeLightbox() {
  if (!ui.lightbox.open) return;
  const trigger = ui.lightbox.triggerEl;
  ui.lightbox.open = false;
  ui.lightbox.items = [];
  ui.lightbox.index = 0;
  ui.lightbox.triggerEl = null;

  const lbEl = byId('lightbox');
  if (lbEl) {
    lbEl.classList?.remove('is-open');
    lbEl.hidden = true;
  }
  const lbImg = byId('lb-img');
  if (lbImg) {
    lbImg.removeAttribute?.('src');
    lbImg.src = '';
    lbImg.hidden = false;
  }
  const lbErr = byId('lb-error');
  if (lbErr) lbErr.hidden = true;

  byId('scroll-lane')?.classList?.remove('is-locked');
  document.body?.classList?.remove('lb-open');
  if (trigger && typeof trigger.focus === 'function') {
    trigger.focus();
  }
}

function stepLightbox(delta) {
  if (!ui.lightbox.open || ui.lightbox.items.length <= 1) return;
  const next = ui.lightbox.index + delta;
  if (next >= 0 && next < ui.lightbox.items.length) {
    ui.lightbox.index = next;
    updateLightboxView();
  }
}

function flashSendStatus(text, clearAfterMs = 0) {
  clearTimeout(ui.statusTimer);
  ui.statusTimer = 0;
  const statusEl = byId('send-status');
  if (!statusEl) return;
  const msg = text || '';
  statusEl.textContent = msg;
  if (msg && clearAfterMs > 0) {
    ui.statusTimer = setTimeout(() => {
      ui.statusTimer = 0;
      if (statusEl.textContent === msg) statusEl.textContent = '';
    }, clearAfterMs);
  }
}

function formatQueueAge(unix) {
  if (!unix) return '';
  const sec = Math.max(0, Math.floor(Date.now() / 1000 - unix));
  if (sec < 5) return 'teraz';
  if (sec < 60) return `${sec}s`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m`;
  const hr = Math.floor(min / 60);
  return `${hr}h`;
}

function queueWaitInfo(rawReason) {
  const reason = String(rawReason || '').trim();
  if (Object.prototype.hasOwnProperty.call(QUEUE_REASON_LABELS, reason)) {
    return { reason, label: QUEUE_REASON_LABELS[reason] };
  }
  if (!reason) {
    return { reason: 'working', label: 'Wysyłanie kolejnej wiadomości…' };
  }
  return { reason, label: reason };
}

function renderQueue(enteringId = '') {
  const bar = byId('queue-bar');
  const countEl = byId('queue-count');
  const reasonEl = byId('queue-reason');
  const clearAllBtn = byId('queue-clear-all');
  const listEl = byId('queue-list');
  if (!bar || !listEl) return;

  const items = ui.paired && Array.isArray(ui.managerState?.queue) ? ui.managerState.queue : [];
  const count = items.length;
  if (count === 0) {
    bar.hidden = true;
    bar.removeAttribute?.('data-reason');
    if (bar.dataset) delete bar.dataset.reason;
    if (clearAllBtn) clearAllBtn.hidden = true;
    ui.queueThumbs.clear();
    listEl.replaceChildren();
    return;
  }

  let focusCancelId = '';
  const activeEl = document.activeElement;
  if (activeEl && typeof activeEl.getAttribute === 'function') {
    focusCancelId = activeEl.getAttribute('data-queue-cancel') || '';
  }

  const { reason, label } = queueWaitInfo(ui.managerState?.queue_wait_reason);
  bar.hidden = false;
  if (bar.dataset) bar.dataset.reason = reason;
  bar.setAttribute?.('data-reason', reason);
  if (countEl) countEl.textContent = `Kolejka · ${count}`;
  if (reasonEl) reasonEl.textContent = label;
  if (clearAllBtn) {
    clearAllBtn.hidden = count < 2;
    clearAllBtn.disabled = ui.queueClearingAll;
    clearAllBtn.textContent = ui.queueClearingAll ? 'Anulowanie…' : 'Anuluj wszystkie';
  }

  const rows = [];
  let refocusBtn = null;
  items.forEach((item, idx) => {
    const pos = Number(item?.position) > 0 ? Number(item.position) : (idx + 1);
    const id = String(item?.id || '');
    const preview = String(item?.text_preview || '').trim();
    const imgCount = Number(item?.image_count) || 0;
    const busy = ui.queueClearingAll || (!!id && ui.pendingQueueCancel.has(id));

    const thumbsEl = queueThumbnails(item, pos, preview);

    const textEl = el('span', {
      class: 'queue-text' + (!preview ? ' is-img-only' : ''),
      title: preview || 'Wiadomość zawierająca tylko obrazki',
    }, preview || 'Tylko obrazki');

    let badgeEl = null;
    const thumbCount = (Array.isArray(item?.images) ? item.images : []).filter(im => validWebImageID(String(im?.id || '').trim())).length;
    if (imgCount > thumbCount) {
      const label = thumbCount ? `[+${imgCount - thumbCount} obr.]` : `[${imgCount} obr.]`;
      badgeEl = el('span', { class: 'queue-img-badge' }, cloneImageIconSvg(), el('span', null, label));
    }

    const ageText = formatQueueAge(item?.enqueued_at);
    const ageEl = ageText ? el('span', { class: 'queue-age' }, ageText) : null;

    const cancelBtn = el('button', {
      type: 'button',
      class: 'queue-cancel',
      disabled: busy,
      'data-queue-cancel': id,
      'aria-label': `Anuluj wiadomość #${pos}`,
      title: `Anuluj wiadomość #${pos}`,
      onclick: () => cancelQueuedItem(id, pos),
    }, '×');
    if (focusCancelId && id === focusCancelId && !busy) refocusBtn = cancelBtn;

    rows.push(el('li', {
      class: 'queue-item' + (enteringId && id === enteringId ? ' is-entering' : ''),
      'data-id': id,
    },
      el('span', { class: 'queue-pos' }, `#${pos}`),
      thumbsEl,
      textEl,
      badgeEl,
      ageEl,
      cancelBtn
    ));
  });
  listEl.replaceChildren(...rows);
  if (refocusBtn) refocusBtn.focus?.({ preventScroll: true });
}

async function cancelQueuedItem(id, pos) {
  if (!id || ui.pendingQueueCancel.has(id) || ui.queueClearingAll) return;
  ui.pendingQueueCancel.add(id);
  setSendBanner('');
  renderQueue();
  try {
    const res = await api('DELETE', '/v1/manager/queue/' + encodeURIComponent(id));
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to cancel queued messages.', 'err');
      return;
    }
    if (!res.ok && res.status !== 404) {
      setSendBanner(res.data?.error || `Nie udało się anulować wiadomości (${res.status}).`, 'err');
      return;
    }
    ui.stateSeq++;
    let remaining = 0;
    if (Array.isArray(ui.managerState?.queue)) {
      const next = ui.managerState.queue
        .filter(it => it?.id !== id)
        .map((it, i) => ({ ...it, position: i + 1 }));
      ui.managerState = {
        ...ui.managerState,
        queue: next,
        ...(next.length === 0 ? { queue_wait_reason: '' } : {}),
      };
      remaining = next.length;
    }
    renderQueue();
    if (res.ok) {
      flashSendStatus(remaining === 0 ? 'Kolejka pusta' : `Anulowano wpis #${pos}`, 3500);
    } else {
      // 404: the drainer sent it, or another tab cancelled it
      setSendBanner(`Wiadomości #${pos} nie ma już w kolejce (wysłana lub anulowana gdzie indziej).`, 'warn');
    }
    await refreshAll(false);
  } catch {
    setSendBanner('Brak odpowiedzi z Maca podczas anulowania wiadomości.', 'warn');
  } finally {
    ui.pendingQueueCancel.delete(id);
    renderQueue();
  }
}

async function cancelAllQueued() {
  if (ui.queueClearingAll) return;
  ui.queueClearingAll = true;
  const shown = ui.managerState?.queue?.length || 0;
  setSendBanner('');
  renderQueue();
  try {
    const res = await api('DELETE', '/v1/manager/queue');
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized to clear message queue.', 'err');
      return;
    }
    if (!res.ok) {
      setSendBanner(res.data?.error || `Nie udało się wyczyścić kolejki (${res.status}).`, 'err');
      return;
    }
    ui.stateSeq++;
    if (ui.managerState) {
      ui.managerState = { ...ui.managerState, queue: [], queue_wait_reason: '' };
    }
    renderQueue();
    const removed = Number(res.data?.removed);
    if (Number.isFinite(removed) && removed < shown) {
      setSendBanner(`Anulowano ${removed} z ${shown} — pozostałe zostały już wysłane do Managera.`, 'warn');
    } else {
      flashSendStatus('Anulowano wszystkie wpisy', 3500);
    }
    await refreshAll(false);
  } catch {
    setSendBanner('Brak odpowiedzi z Maca podczas czyszczenia kolejki.', 'warn');
  } finally {
    ui.queueClearingAll = false;
    renderQueue();
  }
}

function renderUserPillContent(text) {
  const raw = String(text || '');
  if (!raw.includes('[image]')) return raw;
  const parts = raw.split(/(\[image\])/);
  const out = [];
  for (const part of parts) {
    if (!part) continue;
    if (part === '[image]') out.push(makeImageMarkerEl());
    else out.push(part);
  }
  return out;
}

function setSendBanner(msg, tone = 'warn') {
  const b = byId('send-banner');
  const t = byId('send-banner-text');
  b.hidden = !msg;
  if (!msg) {
    if (t) t.textContent = '';
    else b.textContent = '';
    return;
  }
  b.className = 'banner' + (tone ? ' ' + tone : '');
  if (t) t.textContent = msg;
  else b.textContent = msg;
}

function releaseAttachments(list) {
  for (const item of (list || [])) {
    try { item.bitmap?.close?.(); } catch {}
  }
}

function renderAttachments() {
  const strip = byId('attach-strip');
  if (!strip) return;
  strip.replaceChildren();
  strip.hidden = ui.attachments.length === 0;
  const busy = ui.sending;
  for (const item of ui.attachments) {
    const tile = el('div', {
      class: 'attach-tile',
      title: `${item.name} · ${fmtBytes(item.sizeBytes)}${item.resized ? ' (resized to 2576px)' : ''}`,
    });
    const cv = el('canvas');
    cv.width = 128;
    cv.height = 128;
    const ctx = cv.getContext?.('2d');
    if (ctx && item.bitmap) {
      const s = Math.min(item.bitmap.width, item.bitmap.height);
      const sx = (item.bitmap.width - s) / 2;
      const sy = (item.bitmap.height - s) / 2;
      ctx.drawImage(item.bitmap, sx, sy, s, s, 0, 0, 128, 128);
    }
    tile.append(cv);
    tile.append(el('span', { class: 'attach-badge' }, item.resized ? '↓2576' : fmtBytes(item.sizeBytes)));
    const rm = el('button', {
      type: 'button',
      class: 'attach-remove',
      disabled: busy,
      'aria-label': `Remove ${item.name}`,
      onclick: () => {
        if (ui.sending) return;
        const removed = ui.attachments.filter(a => a.id === item.id);
        ui.attachments = ui.attachments.filter(a => a.id !== item.id);
        releaseAttachments(removed);
        setSendBanner('');
        renderAttachments();
        renderComposerState();
      },
    }, '×');
    tile.append(rm);
    strip.append(tile);
  }
}

function renderComposerState() {
  const input = byId('msg-input');
  const sendBtn = byId('send-btn');
  const attachBtn = byId('attach-btn');
  const attachCount = byId('attach-count');
  const busyAttach = ui.attachPending > 0;
  const n = ui.attachments.length;
  if (attachBtn) {
    attachBtn.classList.toggle('has-files', n > 0);
    attachBtn.disabled = ui.sending || busyAttach || n >= MAX_IMAGES;
  }
  if (attachCount) {
    attachCount.hidden = n === 0;
    attachCount.textContent = `${n}/${MAX_IMAGES}`;
  }
  const hasContent = (input?.value || '').trim().length > 0 || n > 0;
  const voiceBusy = ui.voice.state === 'recording' || ui.voice.state === 'transcribing';
  if (sendBtn) sendBtn.disabled = ui.sending || busyAttach || voiceBusy || !hasContent;
  renderVoiceState();
}

function isVoiceDictationSupported() {
  return !!globalThis.isSecureContext &&
    typeof navigator !== 'undefined' &&
    typeof navigator.mediaDevices?.getUserMedia === 'function' &&
    typeof globalThis.MediaRecorder !== 'undefined';
}

function pickVoiceMimeType(MR = globalThis.MediaRecorder) {
  if (typeof MR?.isTypeSupported !== 'function') return '';
  for (const mime of VOICE_MIME_CANDIDATES) {
    try {
      if (MR.isTypeSupported(mime)) return mime;
    } catch {}
  }
  return '';
}

function voiceFileName(mimeType) {
  const lower = String(mimeType || '').toLowerCase();
  if (lower.includes('mp4')) return 'dictation.m4a';
  if (lower.includes('webm')) return 'dictation.webm';
  if (lower.includes('ogg')) return 'dictation.ogg';
  return 'dictation.audio';
}

function formatVoiceDuration(sec) {
  const clamped = Math.max(0, Math.min(MAX_VOICE_SECONDS, Math.floor(sec)));
  const m = Math.floor(clamped / 60);
  const s = clamped % 60;
  return `${m}:${pad2(s)}`;
}

function stopVoiceTracks(stream) {
  try {
    const tracks = stream?.getTracks?.() || [];
    for (const t of tracks) {
      try { t.stop(); } catch {}
    }
  } catch {}
}

function clearVoiceTimer() {
  if (ui.voice.timer) {
    clearInterval(ui.voice.timer);
    ui.voice.timer = 0;
  }
}

function insertDictatedText(text, input = byId('msg-input')) {
  const clean = String(text || '').trim();
  if (!clean || !input) return;
  const val = String(input.value || '');
  let start = val.length;
  let end = val.length;
  if (typeof input.selectionStart === 'number' && typeof input.selectionEnd === 'number') {
    start = Math.max(0, Math.min(val.length, input.selectionStart));
    end = Math.max(start, Math.min(val.length, input.selectionEnd));
  }
  noteDraftEdit();
  const before = val.slice(0, start);
  const after = val.slice(end);
  const lead = before.length > 0 && !/\s$/.test(before) ? ' ' : '';
  const trail = after.length > 0 && !/^\s/.test(after) ? ' ' : '';
  input.value = before + lead + clean + trail + after;
  const caret = before.length + lead.length + clean.length;
  if (typeof input.setSelectionRange === 'function') {
    try { input.setSelectionRange(caret, caret); } catch {}
  } else {
    input.selectionStart = caret;
    input.selectionEnd = caret;
  }
  renderComposerState();
  input.focus?.();
}

function renderVoiceState() {
  const btn = byId('mic-btn');
  const label = byId('mic-label');
  if (!btn) return;
  const supported = isVoiceDictationSupported();
  const state = ui.voice.state;
  btn.hidden = !supported && state === 'idle';
  btn.classList.toggle('is-recording', state === 'recording');
  btn.classList.toggle('is-transcribing', state === 'transcribing');
  btn.setAttribute('aria-pressed', String(state === 'recording'));
  if (state === 'recording') {
    btn.disabled = false;
    btn.setAttribute('aria-label', 'Stop voice recording');
    if (label) {
      label.hidden = false;
      label.textContent = `${formatVoiceDuration(ui.voice.seconds)} / ${formatVoiceDuration(MAX_VOICE_SECONDS)}`;
    }
    return;
  }
  if (state === 'transcribing') {
    btn.disabled = true;
    btn.setAttribute('aria-label', 'Transcribing voice recording');
    if (label) {
      label.hidden = false;
      label.textContent = 'Transcribing…';
    }
    return;
  }
  btn.disabled = !supported || ui.voice.starting || ui.sending || !ui.paired;
  btn.setAttribute('aria-label', 'Voice dictation');
  if (label) {
    label.hidden = true;
    label.textContent = '';
  }
}

async function transcribeRecordedAudio(chunks, mimeType) {
  ui.voice.state = 'transcribing';
  renderComposerState();
  try {
    const type = mimeType || chunks[0]?.type || 'audio/mp4';
    const blob = typeof globalThis.Blob === 'function'
      ? new globalThis.Blob(chunks, { type })
      : { size: chunks.reduce((n, c) => n + (c?.size || 0), 0), type, chunks };
    if (!chunks.length || !blob.size) {
      setSendBanner('No audio recorded. Please try again.', 'warn');
      return;
    }
    const fd = new FormData();
    fd.append('audio', blob, voiceFileName(type));
    fd.append('lang', 'pl');
    const res = await apiFormData('POST', '/v1/manager/transcribe', fd, TRANSCRIBE_TIMEOUT_MS);
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized for voice dictation.', 'err');
      return;
    }
    if (!res.ok) {
      setSendBanner(res.data?.error || `Transcription failed (${res.status}).`, 'err');
      return;
    }
    const text = String(res.data?.text || '').trim();
    if (!text) {
      setSendBanner('No speech recognized in the recording.', 'warn');
      return;
    }
    setSendBanner('');
    insertDictatedText(text);
  } catch {
    setSendBanner('Transcription timed out or Mac did not respond.', 'warn');
  } finally {
    ui.voice.state = 'idle';
    ui.voice.seconds = 0;
    renderComposerState();
  }
}

function stopVoiceRecording() {
  clearVoiceTimer();
  const rec = ui.voice.recorder;
  const stream = ui.voice.stream;
  let stoppedRecorder = false;
  try {
    if (rec && rec.state !== 'inactive') {
      ui.voice.state = 'transcribing';
      renderComposerState();
      rec.stop();
      stoppedRecorder = true;
    }
  } catch {
    setSendBanner('Could not stop audio recording cleanly.', 'err');
  } finally {
    if (!stoppedRecorder) {
      stopVoiceTracks(stream);
      ui.voice.recorder = null;
      ui.voice.stream = null;
      ui.voice.chunks = [];
      ui.voice.state = 'idle';
      ui.voice.seconds = 0;
      renderComposerState();
    }
  }
}

async function startVoiceRecording() {
  if (ui.voice.starting || ui.voice.state !== 'idle' || ui.sending || !ui.paired) return;
  if (!globalThis.isSecureContext) {
    setSendBanner('Voice dictation requires a Secure Context (open /manager over Tailscale HTTPS).', 'warn');
    return;
  }
  if (!navigator.mediaDevices?.getUserMedia || typeof globalThis.MediaRecorder === 'undefined') {
    setSendBanner('Voice dictation is not supported in this browser.', 'warn');
    return;
  }
  setSendBanner('');
  ui.voice.starting = true;
  renderVoiceState();
  let stream = null;
  let started = false;
  try {
    stream = await navigator.mediaDevices.getUserMedia({ audio: true });
    if (ui.sending || !ui.paired) return;
    const MR = globalThis.MediaRecorder;
    const mimeType = pickVoiceMimeType(MR);
    const recorder = mimeType ? new MR(stream, { mimeType }) : new MR(stream);
    const chunks = [];
    ui.voice.state = 'recording';
    ui.voice.seconds = 0;
    ui.voice.startedAt = Date.now();
    ui.voice.recorder = recorder;
    ui.voice.stream = stream;
    ui.voice.chunks = chunks;
    ui.voice.mimeType = mimeType || recorder.mimeType || '';
    recorder.ondataavailable = ev => {
      if (ev?.data && ev.data.size > 0) chunks.push(ev.data);
    };
    recorder.onerror = () => {
      clearVoiceTimer();
      stopVoiceTracks(stream);
      ui.voice.recorder = null;
      ui.voice.stream = null;
      ui.voice.chunks = [];
      ui.voice.state = 'idle';
      ui.voice.seconds = 0;
      setSendBanner('Audio recording failed. Please try again.', 'err');
      renderComposerState();
    };
    recorder.onstop = () => {
      clearVoiceTimer();
      stopVoiceTracks(stream);
      const recChunks = chunks.slice();
      const recMime = recorder.mimeType || ui.voice.mimeType || '';
      ui.voice.recorder = null;
      ui.voice.stream = null;
      ui.voice.chunks = [];
      transcribeRecordedAudio(recChunks, recMime);
    };
    recorder.start();
    started = true;
    clearVoiceTimer();
    ui.voice.timer = setInterval(() => {
      if (ui.voice.state !== 'recording') {
        clearVoiceTimer();
        return;
      }
      const elapsed = Math.floor((Date.now() - ui.voice.startedAt) / 1000);
      ui.voice.seconds = Math.min(MAX_VOICE_SECONDS, Math.max(ui.voice.seconds + 1, elapsed));
      renderVoiceState();
      if (ui.voice.seconds >= MAX_VOICE_SECONDS) {
        stopVoiceRecording();
      }
    }, 1000);
    renderComposerState();
  } catch (err) {
    const name = err?.name || '';
    if (name === 'NotAllowedError' || name === 'PermissionDeniedError') {
      setSendBanner('Microphone permission denied. Allow microphone access for this site in browser settings.', 'err');
    } else if (name === 'NotFoundError' || name === 'DevicesNotFoundError') {
      setSendBanner('No microphone found on this device.', 'err');
    } else if (name === 'NotReadableError') {
      setSendBanner('Microphone is unavailable or in use by another app.', 'err');
    } else {
      setSendBanner(`Could not start voice recording: ${err?.message || 'unknown error'}`, 'err');
    }
  } finally {
    ui.voice.starting = false;
    if (!started) {
      clearVoiceTimer();
      stopVoiceTracks(stream);
      ui.voice.recorder = null;
      ui.voice.stream = null;
      ui.voice.chunks = [];
      ui.voice.state = 'idle';
      ui.voice.seconds = 0;
      renderComposerState();
    }
  }
}

function toggleVoiceDictation() {
  if (ui.voice.starting || ui.voice.state === 'transcribing') return;
  if (ui.voice.state === 'recording') {
    stopVoiceRecording();
    return;
  }
  return startVoiceRecording();
}

async function detectImageMime(file) {
  const lower = (file?.name || '').toLowerCase();
  if (file?.type === 'image/heic' || file?.type === 'image/heif' || lower.endsWith('.heic') || lower.endsWith('.heif')) {
    return 'image/heic';
  }
  if (ALLOWED_IMAGE_MIME.has(file?.type)) return file.type;
  if (file?.slice) {
    try {
      const buf = new Uint8Array(await file.slice(0, 12).arrayBuffer());
      if (buf.length >= 12 && buf[4] === 0x66 && buf[5] === 0x74 && buf[6] === 0x79 && buf[7] === 0x70) {
        const brand = String.fromCharCode(buf[8], buf[9], buf[10], buf[11]);
        if (/^(hei[cxms]|hev[cxms]|m[is]f1)$/.test(brand)) return 'image/heic';
      }
      if (buf.length >= 8 && buf[0] === 0x89 && buf[1] === 0x50 && buf[2] === 0x4e && buf[3] === 0x47) return 'image/png';
      if (buf.length >= 3 && buf[0] === 0xff && buf[1] === 0xd8 && buf[2] === 0xff) return 'image/jpeg';
      if (buf.length >= 6 && buf[0] === 0x47 && buf[1] === 0x49 && buf[2] === 0x46) return 'image/gif';
      if (buf.length >= 12 && buf[0] === 0x52 && buf[1] === 0x49 && buf[2] === 0x46 && buf[3] === 0x46 &&
          buf[8] === 0x57 && buf[9] === 0x45 && buf[10] === 0x42 && buf[11] === 0x50) return 'image/webp';
    } catch {}
  }
  if (!file?.type) {
    if (lower.endsWith('.png')) return 'image/png';
    if (lower.endsWith('.jpg') || lower.endsWith('.jpeg')) return 'image/jpeg';
    if (lower.endsWith('.gif')) return 'image/gif';
    if (lower.endsWith('.webp')) return 'image/webp';
  }
  return file?.type || '';
}

function canvasToBlob(canvas, type, quality) {
  return new Promise(resolve => {
    if (typeof canvas.toBlob === 'function') {
      canvas.toBlob(blob => resolve(blob), type, quality);
    } else {
      resolve(null);
    }
  });
}

async function prepareImageFile(file, mime) {
  let bitmap = null;
  if (typeof createImageBitmap === 'function') {
    bitmap = await createImageBitmap(file);
  }
  let blob = file;
  let outType = mime;
  let resized = false;
  if (bitmap && mime !== 'image/gif' && Math.max(bitmap.width, bitmap.height) > MAX_IMAGE_LONG_SIDE) {
    const scale = MAX_IMAGE_LONG_SIDE / Math.max(bitmap.width, bitmap.height);
    const tw = Math.max(1, Math.round(bitmap.width * scale));
    const th = Math.max(1, Math.round(bitmap.height * scale));
    const off = document.createElement('canvas');
    off.width = tw;
    off.height = th;
    const octx = off.getContext?.('2d');
    if (octx) {
      octx.drawImage(bitmap, 0, 0, tw, th);
      const quality = mime === 'image/png' ? undefined : 0.88;
      let scaled = await canvasToBlob(off, mime, quality);
      if (scaled && scaled.size > MAX_IMAGE_BYTES && mime === 'image/png') {
        const jpg = await canvasToBlob(off, 'image/jpeg', 0.88);
        if (jpg && jpg.size < scaled.size) scaled = jpg;
      }
      if (scaled) {
        blob = scaled;
        outType = scaled.type || mime;
        resized = true;
      }
    }
  }
  const sizeBytes = typeof blob.size === 'number' ? blob.size : 0;
  if (sizeBytes > MAX_IMAGE_BYTES) {
    try { bitmap?.close?.(); } catch {}
    const err = new Error('size');
    err.sizeBytes = sizeBytes;
    throw err;
  }
  return {
    id: ui.nextAttachID++,
    name: file.name || ('image.' + (outType.split('/')[1] || 'png').replace('jpeg', 'jpg')),
    type: outType,
    blob,
    sizeBytes,
    resized,
    bitmap,
  };
}

let attachQueue = Promise.resolve();

function handleAttachFiles(fileList) {
  if (ui.sending) return Promise.resolve();
  const files = Array.from(fileList || []);
  if (!files.length) return Promise.resolve();
  ui.attachPending++;
  renderComposerState();
  const run = async () => {
    if (ui.sending) return;
    let lastErr = '';
    let added = 0;
    for (const f of files) {
      const name = f?.name || 'Image';
      const mime = await detectImageMime(f);
      if (mime === 'image/heic') {
        lastErr = `${name}: HEIC images aren’t supported by Claude. Convert to JPEG or PNG — your text and attached images are kept.`;
        continue;
      }
      if (!ALLOWED_IMAGE_MIME.has(mime)) {
        lastErr = `${name}: unsupported file type (${mime || 'unknown'}). Use PNG, JPEG, GIF, or WebP — your text and attached images are kept.`;
        continue;
      }
      if (ui.attachments.length >= MAX_IMAGES) {
        lastErr = `At most ${MAX_IMAGES} images per message — remove one before adding another. Nothing was lost.`;
        break;
      }
      try {
        const item = await prepareImageFile(f, mime);
        ui.attachments.push(item);
        added++;
      } catch (err) {
        if (err?.message === 'size') {
          lastErr = `${name} is ${fmtBytes(err.sizeBytes)} (max 5 MB per image) — your text and attached images are kept.`;
        } else {
          lastErr = `${name}: could not decode image — your text and attached images are kept.`;
        }
      }
    }
    if (lastErr) setSendBanner(lastErr, 'err');
    else if (added > 0) setSendBanner('');
    renderAttachments();
  };
  const next = attachQueue.then(run, run).finally(() => {
    ui.attachPending = Math.max(0, ui.attachPending - 1);
    renderComposerState();
  });
  attachQueue = next;
  return next;
}

// noteDraftEdit marks a draft edited inside the part being sent: its text alone can't tell a replacement from an append.
function noteDraftEdit() {
  const input = byId('msg-input');
  if (input.selectionStart < ui.sentDraft.length || !input.value.startsWith(ui.sentDraft)) ui.draftReplaced = true;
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
  if (!byId('send-btn').disabled && (byId('msg-input').value.trim() || ui.attachments.length > 0)) {
    sendMessage(ev);
  }
}

async function sendMessage(ev) {
  ev?.preventDefault();
  if (ui.sending || ui.attachPending > 0) return;
  const input = byId('msg-input');
  const text = input.value.trim();
  const submittedAttachments = ui.attachments.slice();
  const hasImages = submittedAttachments.length > 0;
  if (!text && !hasImages) return;

  ui.sending = true;
  ui.sentDraft = input.value.trimEnd();
  ui.draftReplaced = false;
  renderAttachments();
  renderComposerState();
  setSendBanner('');
  flashSendStatus(hasImages ? 'Uploading…' : 'Sending…');
  const msgKey = hasImages
    ? 'm:' + text + '|' + ui.attachments.map(a => a.id).join(',')
    : 't:' + text;
  if (!ui.pendingMsgID || ui.pendingMsgKey !== msgKey) {
    ui.pendingMsgID = makeMsgId();
    ui.pendingMsgKey = msgKey;
  }
  try {
    let res;
    if (hasImages) {
      const fd = new FormData();
      fd.append('client_msg_id', ui.pendingMsgID);
      if (text) fd.append('text', text);
      for (const a of ui.attachments) {
        fd.append('images', a.blob, a.name || 'image');
      }
      res = await apiFormData('POST', '/v1/manager/send', fd, SEND_IMAGES_TIMEOUT_MS);
    } else {
      res = await api('POST', '/v1/manager/send', {
        client_msg_id: ui.pendingMsgID,
        text,
      }, REPLY_TIMEOUT_MS);
    }
    if (res.status === 401 || res.status === 403) {
      ui.paired = false;
      renderHeader();
      setSendBanner(res.data?.error || 'Session not authorized for sending to Manager.', 'err');
      flashSendStatus('');
      return;
    }
    if (res.status === 429) {
      setSendBanner(res.data?.error || 'Kolejka wiadomości jest pełna. Twoja wiadomość została zachowana.', 'err');
      flashSendStatus('');
      return;
    }
    if (res.status === 409) {
      setSendBanner(res.data?.error || 'Nie wysłano. Tekst i obrazki zostały zachowane.', 'warn');
      flashSendStatus('Nie wysłano');
      return;
    }
    if (!res.ok) {
      setSendBanner(res.data?.error || `Delivery failed (${res.status}).`, 'err');
      flashSendStatus('');
      return;
    }
    if (res.status === 202 || res.data?.state === 'uncertain') {
      setSendBanner('Delivery is uncertain — check the Manager stream before retrying. Your text and images are kept.', 'warn');
      flashSendStatus('Delivery: uncertain');
      await refreshAll(false);
      return;
    }
    const sentClientID = ui.pendingMsgID;
    const sentImgCount = submittedAttachments.length;
    ui.pendingMsgID = '';
    ui.pendingMsgKey = '';
    if (!ui.draftReplaced && input.value.startsWith(ui.sentDraft)) {
      const typedAfter = input.value.slice(ui.sentDraft.length);
      if (!typedAfter || /^\s/.test(typedAfter)) input.value = typedAfter.trimStart();
    }
    if (hasImages) {
      const submittedIds = new Set(submittedAttachments.map(a => a.id));
      releaseAttachments(submittedAttachments);
      ui.attachments = ui.attachments.filter(a => !submittedIds.has(a.id));
    }
    renderAttachments();
    renderComposerState();
    if (res.data?.state === 'queued' && res.data.queue_id) {
      const qid = String(res.data.queue_id);
      const qpos = Number(res.data.queue_position) || 0;
      const wreason = typeof res.data.wait_reason === 'string' ? res.data.wait_reason : '';
      ui.stateSeq++;
      const curState = ui.managerState || { running: false, state: 'offline' };
      const existing = Array.isArray(curState.queue) ? curState.queue.slice() : [];
      if (!existing.some(it => it?.id === qid)) {
        existing.push({
          id: qid,
          client_msg_id: sentClientID,
          text_preview: text.replace(/\s+/g, ' ').trim(),
          image_count: sentImgCount,
          enqueued_at: Math.floor(Date.now() / 1000),
          position: qpos || (existing.length + 1),
        });
      }
      ui.managerState = {
        ...curState,
        queue: existing,
        queue_wait_reason: wreason || curState.queue_wait_reason || '',
      };
      renderQueue(qid);
      const displayPos = qpos || existing.length;
      flashSendStatus(`Dodano do kolejki (#${displayPos})`, 3500);
      await refreshAll(false);
      return;
    }
    flashSendStatus(res.data?.message || (res.data?.state ? `Delivery: ${res.data.state}` : 'Sent'), 3500);
    await refreshAll(false);
    if (!ui.followBottom) {
      scrollToEnd();
      updateScrollBottomBtn();
    }
  } catch {
    setSendBanner('No reply from your Mac. Check Manager stream before retrying.', 'warn');
    flashSendStatus('');
  } finally {
    ui.sending = false;
    renderAttachments();
    renderComposerState();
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
  ui.boardDenied = ui.dialogsDenied = ui.pairOpen = false; // a code without the scope brings the line back
  await refreshAll(true);
  fetchLimits(LIMITS_SOON_MS);
  connectSSE();
}

// The details stay where they opened
byId('limits').addEventListener('scroll', hideLimitTips);
byId('limits').addEventListener('toggle', hideLimitTips);
addEventListener('resize', hideLimitTips);

const narrow = matchMedia('(max-width: 860px)');
function isMobileDrawerOpen() { return byId('shell').classList.contains('mobile-open'); }
function syncSidebarExpanded() {
  const expanded = narrow.matches ? isMobileDrawerOpen() : !byId('shell').classList.contains('collapsed');
  byId('sidebar-open')?.setAttribute?.('aria-expanded', String(expanded));
}
function openMobileDrawer(triggerEl) {
  const shell = byId('shell');
  if (!narrow.matches || shell.classList.contains('mobile-open')) return;
  const lane = byId('scroll-lane');
  if (lane && !lane.hidden) {
    onLaneScroll();
    ui.drawerSavedScrollTop = lane.scrollTop;
  } else {
    ui.drawerSavedScrollTop = null;
  }
  ui.drawerTriggerEl = triggerEl || document.activeElement || null;
  shell.classList.add('mobile-open');
  syncPanels();
  syncSidebarExpanded();
  byId('sidebar-close')?.focus?.({ preventScroll: true });
}
function closeMobileDrawer({ restoreScroll = true, restoreFocus = false } = {}) {
  const shell = byId('shell');
  const wasOpen = shell.classList.contains('mobile-open');
  shell.classList.remove('mobile-open');
  syncPanels();
  syncSidebarExpanded();
  const saved = ui.drawerSavedScrollTop;
  ui.drawerSavedScrollTop = null;
  const trigger = ui.drawerTriggerEl;
  ui.drawerTriggerEl = null;
  if (wasOpen && restoreScroll && saved != null) {
    const lane = byId('scroll-lane');
    if (lane && !lane.hidden) {
      lane.scrollTop = saved;
      ui.laneTop = lane.scrollTop;
      notePlace();
      updateScrollBottomBtn();
    }
  }
  if (wasOpen && restoreFocus && trigger && typeof trigger.focus === 'function') {
    trigger.focus();
  }
}

// The inbox is a column from 1280 px, a drawer below it and while the board or the rules, which need the width, are shown
const wide = matchMedia('(min-width: 1280px)');
function isInboxColumn() { return wide.matches && ui.view === 'chat'; }
function isInboxOpen() { return byId('shell').classList.contains('inbox-open'); }
function inboxShown() { return isInboxColumn() || isInboxOpen(); }
// syncPanels keeps the keyboard in the drawer that is open
function syncPanels() {
  const menu = narrow.matches && isMobileDrawerOpen(), inbox = isInboxOpen();
  byId('main-col').inert = menu || inbox;
  byId('sidebar').inert = inbox || (narrow.matches && !menu);
  byId('shell').classList.toggle('inbox-drawer', !isInboxColumn());
  const side = byId('inbox');
  side.inert = !inboxShown();
  if (isInboxColumn()) for (const k of ['role', 'aria-modal']) side.removeAttribute(k);
  else {
    side.setAttribute('role', 'dialog');
    side.setAttribute('aria-modal', 'true');
  }
  byId('scrim').hidden = !menu && !inbox;
  byId('inbox-bar').setAttribute('aria-expanded', String(inbox));
  document.body?.classList?.toggle('drawer-open', menu || inbox);
}
function openInbox(opener, key = '') {
  closeMobileDrawer();
  if (!isInboxColumn()) {
    ui.inboxOpener = opener;
    ui.receipt = '';
    byId('shell').classList.add('inbox-open');
    syncPanels();
    byId('inbox-body').scrollTop = 0;
    renderCards();
    markCutCommands();
  }
  ui.cardsLaidAt = Date.now();
  const card = inboxCards().find(c => c.dataset.key === key);
  card?.scrollIntoView({ block: 'start' });
  byId('inbox-title').focus({ preventScroll: true });
}
function closeInbox(refocus = true) {
  if (!isInboxOpen()) return;
  byId('shell').classList.remove('inbox-open');
  syncPanels();
  const opener = ui.inboxOpener;
  ui.inboxOpener = null;
  // The bar goes with the last matter. Not the message box: it would bring up the phone's keyboard
  if (refocus) (opener?.hidden ? byId('sidebar-open') : opener)?.focus();
}
wide.addEventListener('change', () => {
  closeInbox(false);
  syncPanels();
});
syncSidebarExpanded();
syncPanels();
narrow.addEventListener('change', () => {
  renderLimits();
  if (!narrow.matches && isMobileDrawerOpen()) closeMobileDrawer();
  else syncSidebarExpanded();
  syncPanels();
});
byId('sidebar-open').addEventListener('click', () => {
  const shell = byId('shell');
  if (narrow.matches) {
    if (isMobileDrawerOpen()) closeMobileDrawer({ restoreFocus: true });
    else openMobileDrawer(byId('sidebar-open'));
  } else {
    shell.classList.toggle('collapsed');
    syncSidebarExpanded();
  }
});
byId('sidebar-close').addEventListener('click', () => closeMobileDrawer({ restoreFocus: true }));
byId('scrim').addEventListener('click', () => {
  closeInbox();
  closeMobileDrawer();
});

let drawerTouchY = null;
byId('sidebar')?.addEventListener('touchstart', ev => {
  drawerTouchY = isMobileDrawerOpen() && ev.touches?.length === 1 ? ev.touches[0].clientY : null;
}, { passive: true });
byId('sidebar')?.addEventListener('touchmove', ev => {
  if (!isMobileDrawerOpen() || ev.touches?.length !== 1) return;
  const y = ev.touches[0].clientY;
  const dy = drawerTouchY == null ? 0 : y - drawerTouchY;
  drawerTouchY = y;
  if (dy === 0) return;
  const sidebar = byId('sidebar');
  const sbScroll = byId('sidebar-scroll');
  if (!sbScroll) return;
  for (let node = ev.target; node && node !== sidebar; node = node.parentNode) {
    if (node !== sbScroll && node.tagName !== 'TEXTAREA' && !node.getAttribute?.('data-decision-scroll')) continue;
    const canScrollY = node.scrollHeight > node.clientHeight + 1;
    if (!canScrollY) continue;
    if (dy > 0 && node.scrollTop > 0) return;
    if (dy < 0 && node.scrollTop + node.clientHeight < node.scrollHeight - 1) return;
  }
  if (ev.cancelable !== false) ev.preventDefault?.();
}, { passive: false });
byId('sidebar')?.addEventListener('touchend', () => { drawerTouchY = null; }, { passive: true });
byId('sidebar')?.addEventListener('touchcancel', () => { drawerTouchY = null; }, { passive: true });
byId('scrim')?.addEventListener('touchmove', ev => {
  if ((isMobileDrawerOpen() || isInboxOpen()) && ev.cancelable !== false) ev.preventDefault?.();
}, { passive: false });
byId('decisions-filter-unrated').addEventListener('click', () => setDecisionsFilter('unrated'));
byId('decisions-filter-all').addEventListener('click', () => setDecisionsFilter('all'));
byId('decisions-filter-auto')?.addEventListener('click', () => setDecisionsFilter('auto'));
byId('auto-audit-all')?.addEventListener('click', () => setAutoAuditFilter('all'));
byId('auto-audit-decided')?.addEventListener('click', () => setAutoAuditFilter('decided'));
byId('auto-audit-stopped')?.addEventListener('click', () => setAutoAuditFilter('stopped'));
byId('auto-mode-off-btn')?.addEventListener('click', disableAutoMode);
byId('auto-mode-on-btn')?.addEventListener('click', enableAutoMode);
byId('decisions-show-all').addEventListener('click', () => {
  if (ui.decisionsFilter === 'all') loadMoreHandoffs();
  else setDecisionsFilter('all');
});
byId('decisions-inbox-chip').addEventListener('click', () => {
  const shell = byId('shell');
  if (narrow.matches) {
    openMobileDrawer(byId('decisions-inbox-chip'));
  } else {
    shell.classList.remove('collapsed');
    syncSidebarExpanded();
  }
  byId('decisions-inbox')?.scrollIntoView({ behavior: 'smooth', block: 'start' });
});
byId('inbox-bar').addEventListener('click', () => openInbox(byId('inbox-bar')));
byId('inbox-close').addEventListener('click', () => closeInbox());
byId('ask-switch-btn').addEventListener('click', switchAsks);
byId('board-toggle').addEventListener('click', () => {
  setView(ui.view === 'board' ? 'chat' : 'board');
});
byId('nav-view-chat').addEventListener('click', () => setView('chat'));
byId('nav-view-board').addEventListener('click', () => setView('board'));
byId('nav-view-rules').addEventListener('click', () => setView('rules'));

byId('composer').addEventListener('submit', sendMessage);
byId('queue-clear-all')?.addEventListener('click', cancelAllQueued);
byId('clear-btn').addEventListener('click', openClear);
byId('msg-input').addEventListener('beforeinput', noteDraftEdit);
byId('msg-input').addEventListener('input', () => {
  noteDraftEdit();
  renderComposerState();
});
byId('msg-input').addEventListener('keydown', onMsgInputKeydown);
byId('msg-input').addEventListener('paste', ev => {
  const items = Array.from(ev.clipboardData?.items || []);
  let files = items.filter(i => i.kind === 'file').map(i => i.getAsFile?.()).filter(Boolean);
  if (!files.length && ev.clipboardData?.files?.length) {
    files = Array.from(ev.clipboardData.files);
  }
  if (files.length) {
    ev.preventDefault();
    handleAttachFiles(files);
  }
});
byId('attach-btn').addEventListener('click', () => byId('file-input').click());
byId('mic-btn').addEventListener('click', () => { toggleVoiceDictation(); });
byId('file-input').addEventListener('change', ev => {
  handleAttachFiles(ev.target.files);
  ev.target.value = '';
});
byId('banner-close').addEventListener('click', () => setSendBanner(''));

byId('lb-close')?.addEventListener('click', closeLightbox);
byId('lb-prev')?.addEventListener('click', ev => { ev?.stopPropagation?.(); stepLightbox(-1); });
byId('lb-next')?.addEventListener('click', ev => { ev?.stopPropagation?.(); stepLightbox(1); });
byId('lb-img')?.addEventListener('error', () => {
  if (!ui.lightbox.open) return;
  const imgEl = byId('lb-img');
  const errEl = byId('lb-error');
  if (imgEl) imgEl.hidden = true;
  if (errEl) errEl.hidden = false;
});
byId('lightbox')?.addEventListener('click', ev => {
  const t = ev?.target;
  if (t === byId('lightbox') || t === byId('lb-stage') || t === byId('lb-img-wrap')) {
    closeLightbox();
  }
});
document.addEventListener('keydown', ev => {
  if (ui.lightbox.open) {
    if (ev.key === 'Escape') {
      ev.preventDefault?.();
      closeLightbox();
    } else if (ev.key === 'ArrowLeft') {
      ev.preventDefault?.();
      stepLightbox(-1);
    } else if (ev.key === 'ArrowRight') {
      ev.preventDefault?.();
      stepLightbox(1);
    }
    return;
  }
  if (ev.key !== 'Escape' || ev.defaultPrevented) return;
  if (isInboxOpen()) {
    ev.preventDefault?.();
    closeInbox();
  } else if (ui.workerOpen && document.activeElement?.getAttribute?.('data-boss')?.startsWith(ui.workerOpen)) {
    ev.preventDefault?.();
    openWorker('');
  } else if (isMobileDrawerOpen()) {
    ev.preventDefault?.();
    closeMobileDrawer({ restoreFocus: true });
  }
});

let composerDragDepth = 0;
const composerCard = byId('composer');
const hasDragFiles = ev => {
  const types = Array.from(ev.dataTransfer?.types || []);
  return types.length === 0 || types.includes('Files');
};
composerCard.addEventListener('dragenter', ev => {
  if (ui.sending || !hasDragFiles(ev)) return;
  ev.preventDefault();
  composerDragDepth++;
  composerCard.classList.add('is-dragover');
});
composerCard.addEventListener('dragover', ev => {
  if (ui.sending || !hasDragFiles(ev)) return;
  ev.preventDefault();
});
composerCard.addEventListener('dragleave', () => {
  composerDragDepth = Math.max(0, composerDragDepth - 1);
  if (composerDragDepth === 0) composerCard.classList.remove('is-dragover');
});
composerCard.addEventListener('drop', ev => {
  if (!hasDragFiles(ev)) return;
  ev.preventDefault();
  composerDragDepth = 0;
  composerCard.classList.remove('is-dragover');
  if (ui.sending) return;
  handleAttachFiles(ev.dataTransfer?.files);
});
byId('scroll-lane').addEventListener('scroll', onLaneScroll);
byId('scroll-lane').addEventListener('click', onLaneToggle);
byId('scroll-lane').addEventListener('toggle', onLaneToggle, true);
laneSizes.observe(byId('scroll-lane'));
cardSizes.observe(byId('inbox-body'));
document.fonts.addEventListener('loadingdone', onLaneSizes); // the text wraps anew
byId('scroll-bottom-btn').addEventListener('click', scrollToBottomNow);
byId('pair-form').addEventListener('submit', submitPair);
byId('pair-toggle').addEventListener('click', () => {
  const card = byId('pair-card'), away = ui.view !== 'chat';
  // The card is in the chat's lane: from the board or the rules the click goes there and opens it
  if (away) setView('chat');
  card.hidden = !away && !card.hidden;
  onLaneToggle();
  if (!away) return;
  card.scrollIntoView({ block: 'center' });
  byId('pair-code').focus();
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

setInterval(() => {
  if (clearing()) renderClear();
  if (ui.managerState?.queue?.length) renderQueue();
  renderBosses();
}, 15000); // its minutes & queue ages, the workers' too

setInterval(() => {
  if (ui.workerOpen && document.visibilityState === 'visible') refreshAll(false);
}, 60000); // the open worker's last activity

addEventListener('pagehide', () => {
  if (ui.voice.stream) {
    clearVoiceTimer();
    try {
      if (ui.voice.recorder && ui.voice.recorder.state !== 'inactive') {
        ui.voice.recorder.onstop = null;
        ui.voice.recorder.onerror = null;
        ui.voice.recorder.stop();
      }
    } catch {}
    stopVoiceTracks(ui.voice.stream);
    ui.voice.recorder = null;
    ui.voice.stream = null;
    ui.voice.chunks = [];
    ui.voice.state = 'idle';
  }
});

renderComposerState();
refreshAll(true).finally(() => {
  connectSSE();
  fetchLimits(LIMITS_SOON_MS);
});
