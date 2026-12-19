'use strict';
// The notifications row of the panel "Czeka na Ciebie", below the questions switch. Loaded before manager.js, which calls it
// from its first render on; its functions use manager.js's api, byId, ui, renderHeader and setInboxBanner. The Mac shows the
// row only after dev serve push on.

const PUSH_RECHECK_MS = 60000; // how soon the page sees dev serve push on or off
const push = { server: null, local: false, at: 0, loading: false, busy: '', failed: false };

// An iPhone or iPad gives notifications only to a page opened from its Home Screen icon.
function pushCan() {
  return navigator.standalone === true && 'serviceWorker' in navigator && typeof PushManager !== 'undefined' && typeof Notification !== 'undefined';
}

// pushRow is what the row shows: its text, and the button 'on' (turn on), 'off' or '' for none.
function pushRow({ paired, server, can, permission, local, busy, failed }) {
  if (!paired || !server?.on) return { hidden: true };
  if (!can) return { text: 'Powiadomienia działają na iPhonie i iPadzie, po otwarciu z ikony na ekranie początkowym.', button: '' };
  if (permission === 'denied') return { text: 'Powiadomienia są zablokowane. Włącz je w Ustawieniach → Powiadomienia → dev manager.', button: '' };
  if (busy === 'on') return { text: 'Włączam powiadomienia…', button: 'on', disabled: true };
  if (server.subscribed && local) return { text: 'To urządzenie daje znać, gdy coś czeka.', button: 'off', disabled: busy === 'off' };
  if (failed) return { text: 'Mac nie zapisał zgody. Sprawdź, czy działa, i spróbuj ponownie.', button: 'on' };
  return { text: 'To urządzenie nie daje znać, gdy coś czeka.', button: 'on' };
}

function pushRowNow() {
  const can = pushCan();
  return pushRow({ ...push, paired: ui.paired, can, permission: can ? Notification.permission : '' });
}

// pushBar is what the narrow page's bar says when nothing waits, '' for no bar: the row's button, to turn notifications on
// or off, is in the panel that only the bar opens then.
function pushBar() {
  switch (pushRowNow().button) {
    case 'on': return 'Powiadomienia są wyłączone';
    case 'off': return 'Powiadomienia są włączone';
    default: return '';
  }
}

function renderPushRow() {
  if (ui.paired && !push.loading && Date.now() - push.at > PUSH_RECHECK_MS) loadPush();
  const row = pushRowNow();
  byId('push-row').hidden = !!row.hidden;
  if (row.hidden) return;
  byId('push-text').textContent = row.text;
  const btn = byId('push-btn');
  btn.hidden = !row.button;
  btn.textContent = row.button === 'off' ? 'Wyłącz' : 'Włącz powiadomienia';
  btn.className = row.button === 'on' ? 'btn small primary' : 'btn small';
  btn.disabled = !!row.disabled;
}

// The bar that opens the panel on a narrow page follows the row.
function pushChanged() {
  renderPushRow();
  renderHeader();
}

async function pushSubscription() {
  const reg = await navigator.serviceWorker.getRegistration('/');
  return reg ? reg.pushManager.getSubscription() : null;
}

async function loadPush() {
  push.loading = true;
  push.at = Date.now();
  try {
    const res = await api('GET', '/v1/manager/push');
    push.server = res.ok ? res.data : null;
    const sub = push.server?.on && pushCan() ? await pushSubscription() : null;
    push.local = !!sub && pushSameKey(sub, push.server.key);
  } catch {} // no answer: the row stays as it was
  push.loading = false;
  pushChanged();
}

function pushKeyBytes(key) {
  return Uint8Array.from(atob(key.replace(/-/g, '+').replace(/_/g, '/')), c => c.charCodeAt(0));
}

// A subscription made for a key the Mac lost since delivers nothing: the row then offers to turn on anew. A browser that
// doesn't tell the key can't be checked.
function pushSameKey(sub, key) {
  const made = sub.options?.applicationServerKey;
  if (!made) return true;
  const a = new Uint8Array(made), b = pushKeyBytes(key);
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

async function pushTurnOn() {
  // The system asks only from the tap itself, so nothing waits before this call
  const asked = Notification.requestPermission();
  push.busy = 'on';
  push.failed = false;
  renderPushRow();
  try {
    if (await asked === 'granted') {
      const reg = await navigator.serviceWorker.register('sw.js', { scope: '/' });
      await navigator.serviceWorker.ready;
      const key = pushKeyBytes(push.server.key);
      // A subscription the browser kept may be one the push service dropped, or made for a key the Mac lost
      await (await reg.pushManager.getSubscription())?.unsubscribe();
      const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
      const res = await api('POST', '/v1/manager/push/subscribe', sub.toJSON(), REPLY_TIMEOUT_MS);
      if (res.ok) {
        push.server.subscribed = true;
        push.local = true;
      } else {
        push.failed = true;
      }
    }
  } catch {
    push.failed = true;
  }
  push.busy = '';
  pushChanged();
}

async function pushTurnOff() {
  push.busy = 'off';
  renderPushRow();
  let ok = false;
  try {
    ok = (await api('POST', '/v1/manager/push/unsubscribe', null, REPLY_TIMEOUT_MS)).ok;
  } catch {} // no answer: said below
  if (ok) {
    if (push.server) push.server.subscribed = false; // a read refused meanwhile took it away
    push.local = false;
    try { await (await pushSubscription())?.unsubscribe(); } catch {} // the Mac no longer sends, whatever the browser kept
  } else {
    setInboxBanner('Mac nie potwierdził zmiany. Sprawdź, czy działa.', 'warn');
  }
  push.busy = '';
  pushChanged();
}

document.getElementById('push-btn').addEventListener('click', () => {
  if (push.busy) return;
  if (push.server?.subscribed && push.local) pushTurnOff();
  else pushTurnOn();
});
