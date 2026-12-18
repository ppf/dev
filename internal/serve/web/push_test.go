package web

import "testing"

// The notifications row on a stub page: its states, the permission asked from the tap itself, and what the Mac is sent.
func TestPushRow(t *testing.T) {
	runJS(t, `
const fs = require('node:fs'), vm = require('node:vm');
const fail = msg => console.log(msg);
const els = {};
const node = () => ({ hidden: false, disabled: false, textContent: '', className: '', on: {}, addEventListener(k, f) { this.on[k] = f; } });
const calls = [], banners = [];
let headers = 0;
let answers = {}, permission = 'default', granted = 'granted', subscribed = null;
const sub = { toJSON: () => ({ endpoint: 'e', keys: { p256dh: 'p', auth: 'a' } }), async unsubscribe() { calls.push('browser unsubscribe'); subscribed = null; } };
const reg = { pushManager: {
  async getSubscription() { return subscribed; },
  async subscribe(o) { calls.push('subscribe ' + o.userVisibleOnly + ' ' + o.applicationServerKey.length + ' ' + [...o.applicationServerKey.slice(0, 5)]); return subscribed = sub; },
} };
const ctx = {
  console, Date, Uint8Array, atob, REPLY_TIMEOUT_MS: 1, ui: { paired: true },
  byId: id => els[id] ||= node(),
  document: { getElementById: id => els[id] ||= node() },
  setInboxBanner: (msg, tone) => banners.push(tone + ': ' + msg),
  renderHeader: () => { headers++; },
  api: async (method, path, body) => {
    calls.push(method + ' ' + path + (body ? ' ' + JSON.stringify(body) : ''));
    const a = answers[path];
    if (!a) throw new Error('offline');
    return { ok: a[0] === 200, status: a[0], data: a[1] };
  },
  navigator: { standalone: true, serviceWorker: {
    async getRegistration(scope) { calls.push('registration ' + scope); return subscribed ? reg : undefined; },
    async register(file, o) { calls.push('register ' + file + ' ' + o.scope); return reg; },
    ready: Promise.resolve(reg),
  } },
  PushManager: class {},
  Notification: { get permission() { return permission; }, requestPermission() { calls.push('ask'); permission = granted; return Promise.resolve(granted); } },
};
vm.createContext(ctx);
vm.runInContext(fs.readFileSync('static/push.js', 'utf8'), ctx);
const run = code => vm.runInContext(code, ctx);
const settle = () => new Promise(r => setTimeout(r, 5));
const row = () => els['push-row'].hidden ? 'hidden' : els['push-text'].textContent + ' [' + (els['push-btn'].hidden ? '' : els['push-btn'].textContent + (els['push-btn'].disabled ? ', disabled' : '') + ', ' + els['push-btn'].className) + ']';
const want = (name, text) => { if (row() !== text) fail(name + ': ' + row() + '\nwant ' + text); };
const key = 'BPv_-' + 'A'.repeat(82); // 65 bytes: 4, 0xfb, 0xff, 0xf8, then zeros
const off = 'To urządzenie nie daje znać, gdy coś czeka. [Włącz powiadomienia, btn small primary]';
const on = 'To urządzenie daje znać, gdy coś czeka. [Wyłącz, btn small]';

(async () => {
  // Every state of the row, from what the Mac and the browser say
  const base = { paired: true, server: { on: true, key }, can: true, permission: 'default', local: false, busy: '', failed: false };
  for (const [name, over, text, button, disabled] of [
    ['not paired', { paired: false }],
    ['push off on the Mac', { server: { on: false } }],
    ['no answer yet', { server: null }],
    ['off', {}, 'nie daje znać', 'on', false],
    ['turning on', { busy: 'on' }, 'Włączam', 'on', true],
    ['on', { server: { on: true, subscribed: true }, local: true, permission: 'granted' }, 'To urządzenie daje znać', 'off', false],
    ['turning off', { server: { on: true, subscribed: true }, local: true, busy: 'off' }, 'To urządzenie daje znać', 'off', true],
    ['the Mac has it, the browser lost it', { server: { on: true, subscribed: true } }, 'nie daje znać', 'on', false],
    ['the browser has it, the Mac not', { local: true }, 'nie daje znać', 'on', false],
    ['blocked in the system', { permission: 'denied' }, 'zablokowane', '', false],
    ['Safari or a Mac', { can: false, permission: '' }, 'po otwarciu z ikony', '', false],
    ['the Mac did not store it', { failed: true }, 'Mac nie zapisał zgody', 'on', false],
  ]) {
    const got = ctx.pushRow({ ...base, ...over });
    if (!text ? !got.hidden : got.hidden || !got.text.includes(text) || got.button !== button || !!got.disabled !== disabled) fail(name + ': ' + JSON.stringify(got));
  }

  // Off on the Mac: one read, no row, and no second read within the minute
  answers = { '/v1/manager/push': [200, { on: false }] };
  run('renderPushRow()'); run('renderPushRow()');
  await settle();
  want('off on the Mac', 'hidden');
  if (calls.join() !== 'GET /v1/manager/push') fail('reads: ' + calls);

  // On: the tap asks the system before anything else, then registers, subscribes with the Mac's key and posts the result
  answers = { '/v1/manager/push': [200, { on: true, key, subscribed: false }], '/v1/manager/push/subscribe': [200, { ok: true }], '/v1/manager/push/unsubscribe': [200, { ok: true }] };
  run('push.at = 0; renderPushRow()');
  await settle();
  want('on, not subscribed', off);
  if (ctx.pushBar() !== 'Powiadomienia są wyłączone' || !headers) fail('not offered on the narrow page: ' + ctx.pushBar() + ', ' + headers + ' header renders');
  calls.length = 0;
  els['push-btn'].on.click();
  if (calls.join() !== 'ask') fail('the tap first did: ' + calls);
  want('turning on', 'Włączam powiadomienia… [Włącz powiadomienia, disabled, btn small primary]');
  els['push-btn'].on.click(); // a second tap while it works does nothing
  await settle();
  if (calls.join('; ') !== 'ask; register sw.js /; subscribe true 65 4,251,255,248,0; POST /v1/manager/push/subscribe {"endpoint":"e","keys":{"p256dh":"p","auth":"a"}}') fail('turning on did: ' + calls.join('; '));
  want('subscribed', on);
  if (ctx.pushBar() !== 'Powiadomienia są włączone') fail('once subscribed the narrow page has no way to the button that turns it off: ' + ctx.pushBar());

  // A reload reads both sides
  const reload = async () => { run('push.at = 0; push.local = false; push.server = null; renderPushRow()'); await settle(); };
  answers['/v1/manager/push'] = [200, { on: true, key, subscribed: true }];
  await reload();
  want('subscribed after a reload', on);

  // The Mac lost its key and made another: the browser's subscription is for the old one, and the tap makes a new one
  sub.options = { applicationServerKey: Uint8Array.from(atob(key.replace(/-/g, '+').replace(/_/g, '/')), c => c.charCodeAt(0)).buffer };
  await reload();
  want('subscribed for the key the Mac has', on);
  answers['/v1/manager/push'] = [200, { on: true, key: 'BA' + key.slice(2), subscribed: true }];
  await reload();
  want('subscribed for a key the Mac lost', off);
  calls.length = 0;
  els['push-btn'].on.click();
  await settle();
  if (!calls.join('; ').startsWith('ask; register sw.js /; browser unsubscribe; subscribe true 65 4,11,')) fail('subscribing for the new key did: ' + calls.join('; '));
  delete sub.options;
  answers['/v1/manager/push'] = [200, { on: true, key, subscribed: true }];
  await reload();

  // A subscription the browser kept from before is dropped for a new one
  run('push.server.subscribed = false');
  calls.length = 0;
  els['push-btn'].on.click();
  await settle();
  if (!calls.join('; ').startsWith('ask; register sw.js /; browser unsubscribe; subscribe true')) fail('subscribing anew did: ' + calls.join('; '));
  want('subscribed anew', on);

  // The Mac refuses the read (unpaired since, or its files broke): no row and no offer
  answers['/v1/manager/push'] = [403, { error: 'x' }];
  run('push.at = 0; renderPushRow()');
  await settle();
  want('a refused read', 'hidden');
  if (ctx.pushBar()) fail('a bar after a refused read: ' + ctx.pushBar());
  answers['/v1/manager/push'] = [200, { on: true, key, subscribed: true }];
  run('push.at = 0; renderPushRow()');
  await settle();
  want('read again', on);

  // Off: the Mac first, then the browser
  calls.length = 0;
  els['push-btn'].on.click();
  want('turning off', 'To urządzenie daje znać, gdy coś czeka. [Wyłącz, disabled, btn small]');
  await settle();
  if (calls.join('; ') !== 'POST /v1/manager/push/unsubscribe; registration /; browser unsubscribe') fail('turning off did: ' + calls.join('; '));
  want('unsubscribed', off);

  // The Mac refuses the address or doesn't answer: said in the row, and the button is back
  for (const answer of [[400, { error: 'no' }], undefined]) {
    answers['/v1/manager/push/subscribe'] = answer;
    els['push-btn'].on.click();
    await settle();
    want('refused ' + JSON.stringify(answer), 'Mac nie zapisał zgody. Sprawdź, czy działa, i spróbuj ponownie. [Włącz powiadomienia, btn small primary]');
  }
  // A read refused while turning off must not leave the button stuck
  answers['/v1/manager/push/subscribe'] = [200, { ok: true }];
  els['push-btn'].on.click();
  await settle();
  els['push-btn'].on.click();
  run('push.server = null');
  await settle();
  if (ctx.push?.busy || run('push.busy')) fail('turning off stayed busy after a refused read');
  run('push.at = 0; renderPushRow()');
  await settle();
  want('read again after turning off', off);

  // Turning off without an answer keeps the row and says so
  answers['/v1/manager/push/subscribe'] = [200, { ok: true }];
  els['push-btn'].on.click();
  await settle();
  delete answers['/v1/manager/push/unsubscribe'];
  els['push-btn'].on.click();
  await settle();
  want('off without an answer', on);
  if (banners.length !== 1 || !banners[0].startsWith('warn: Mac nie potwierdził')) fail('banners: ' + banners);

  // Refused in the system: no button, as the page can't ask twice; dismissed: the button stays
  subscribed = null;
  run('push.server.subscribed = false; push.local = false');
  [permission, granted] = ['default', 'default'];
  els['push-btn'].on.click();
  await settle();
  want('dismissed', off);
  granted = 'denied';
  calls.length = 0;
  els['push-btn'].on.click();
  await settle();
  want('denied', 'Powiadomienia są zablokowane. Włącz je w Ustawieniach → Powiadomienia → dev manager. []');
  if (calls.join() !== 'ask') fail('denied still did: ' + calls);

  // Not the installed app: no button and no permission read
  ctx.navigator.standalone = undefined;
  run('renderPushRow()');
  want('in a browser tab', 'Powiadomienia działają na iPhonie i iPadzie, po otwarciu z ikony na ekranie początkowym. []');
  if (ctx.pushBar()) fail('a bar where it cannot work: ' + ctx.pushBar());

  // Unpaired: gone
  ctx.ui.paired = false;
  run('renderPushRow()');
  want('unpaired', 'hidden');
})();
`)
}

// The service worker always shows a notification for a push, and a tap opens the message's link
func TestServiceWorker(t *testing.T) {
	runJS(t, `
const fs = require('node:fs'), vm = require('node:vm');
const on = {}, shown = [], opened = [];
const ctx = { self: {
  addEventListener(k, f) { on[k] = f; },
  registration: { showNotification: async (title, o) => shown.push(title + '|' + o.body + '|' + o.data) },
  clients: { openWindow: async url => opened.push(url) },
} };
vm.createContext(ctx);
vm.runInContext(fs.readFileSync('static/sw.js', 'utf8'), ctx);
if (Object.keys(on).sort().join() !== 'notificationclick,push') console.log('handlers: ' + Object.keys(on));
const waits = [];
const event = data => ({ data, waitUntil(p) { waits.push(p); } });
on.push(event({ json: () => ({ web_push: 8030, notification: { title: 'dev', body: 'Coś czeka na Ciebie', navigate: 'x/manager' } }) }));
on.push(event(null));
on.push(event({ json() { throw new Error('no JSON'); } }));
let closed = 0;
on.notificationclick({ notification: { data: 'x/manager', close() { closed++; } }, waitUntil(p) { waits.push(p); } });
Promise.all(waits).then(() => {
  if (shown.join(';') !== 'dev|Coś czeka na Ciebie|x/manager;dev||/manager;dev||/manager') console.log('shown: ' + shown.join(';'));
  if (closed !== 1 || opened.join() !== 'x/manager') console.log('tap: closed ' + closed + ', opened ' + opened);
  if (waits.length !== 4) console.log(waits.length + ' waits, want one per event');
});
`)
}
