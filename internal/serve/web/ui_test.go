package web

import (
	"os/exec"
	"strings"
	"testing"
)

func runJS(t *testing.T, script string) {
	t.Helper()
	out, err := exec.Command(node(t), "-e", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("%v\n%s", err, out)
	}
}

func extractFunction(t *testing.T, src, sig string) string {
	t.Helper()
	start := strings.Index(src, sig)
	if start < 0 {
		t.Fatalf("missing %q", sig)
	}
	brace := strings.IndexByte(src[start:], '{')
	if brace < 0 {
		t.Fatalf("missing brace for %q", sig)
	}
	depth := 0
	for i := start + brace; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : i+1]
			}
		}
	}
	t.Fatalf("unterminated %q", sig)
	return ""
}

// fetchBoth reads the board and the prompts at once, as a full refresh does.
const fetchBoth = `
const TIMEOUT_MS = 1;
const fetchBoardAndDialogs = () => Promise.all([fetchDialogs(), fetchBoard()]).then(([d]) => d);
`

func TestManagerFetchBoardAndDialogs403(t *testing.T) {
	raw, err := static.ReadFile("static/manager.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fnFetch := extractFunction(t, src, "async function fetchBoard()") + extractFunction(t, src, "async function fetchDialogs()") + fetchBoth

	script := `
const pairErr = { textContent: '', hidden: true };
const byId = id => (id === 'pair-err' ? pairErr : null);
const ui = {
  paired: true,
  board: { lists: [] },
  boardDenied: false,
  dialogs: null,
  dialogsDenied: false,
  dialogsSeq: 0,
  boardSeq: 0,
  boardEtag: '',
  boardRead: 0,
  dialogsRead: 0,
  pairOpen: false,
};
let responses = {}, asked = {};
const api = async (_method, path, _body, _timeout, headers) => { asked[path] = headers; return responses[path]; };
` + fnFetch + `
(async () => {
  const assert = (cond, msg) => { if (!cond) console.error('FAIL:', msg); };

  // 1. /v1/board 403 must NOT unpair a manager,dialogs device.
  responses = {
    '/v1/board': { ok: false, status: 403, data: { error: 'missing board scope' } },
    '/v1/manager/dialogs': { ok: true, status: 200, data: [{ session: 'boss-a', pane: '%1' }] },
  };
  await fetchBoardAndDialogs();
  assert(ui.paired === true, 'board 403 should keep ui.paired=true');
  assert(ui.board === null, 'board 403 should clear ui.board');
  assert(ui.boardDenied === true, 'board 403 should set ui.boardDenied=true');
  assert(pairErr.hidden === true && pairErr.textContent === '', 'board 403 must not touch pair-err');
  assert(Array.isArray(ui.dialogs) && ui.dialogs.length === 1, 'dialogs should still load on board 403');
  assert(ui.dialogsDenied === false, 'dialogsDenied should be false');

  // 2. /v1/board 200 clears boardDenied.
  responses = {
    '/v1/board': { ok: true, status: 200, data: { lists: [{ boss: 'boss-a', items: [] }] } },
    '/v1/manager/dialogs': { ok: true, status: 200, data: [] },
  };
  await fetchBoardAndDialogs();
  assert(ui.boardDenied === false && ui.board !== null, 'board 200 should clear boardDenied');
  assert(!asked['/v1/board'], 'no board shown: asked without If-None-Match');

  // 2b. The board's ETag is asked with; 304 keeps the board shown.
  responses['/v1/board'] = { ok: true, status: 200, data: { lists: [{ boss: 'boss-b', items: [] }] }, etag: 'W/"b1"' };
  await fetchBoardAndDialogs();
  responses['/v1/board'] = { ok: false, status: 304, data: null, etag: 'W/"b1"' };
  ui.boardFailed = true;
  await fetchBoardAndDialogs();
  assert(asked['/v1/board']?.['If-None-Match'] === 'W/"b1"', 'asked with the ETag of the board shown');
  assert(ui.board.lists[0].boss === 'boss-b' && ui.boardFailed === false, '304 keeps the board and clears the error');

  // 2c. 304 with no board shown (none could have been asked for) is an error, not an empty board.
  ui.board = null;
  await fetchBoard();
  assert(ui.board === null && ui.boardFailed === true, '304 without a board is an error');

  // 3. /v1/board 401 unpairs.
  responses = {
    '/v1/board': { ok: false, status: 401, data: {} },
    '/v1/manager/dialogs': { ok: true, status: 200, data: [] },
  };
  await fetchBoardAndDialogs();
  assert(ui.paired === false, 'board 401 should unpair');

  // 4. /v1/manager/dialogs 401 unpairs.
  ui.paired = true;
  responses = {
    '/v1/board': { ok: true, status: 200, data: { lists: [] } },
    '/v1/manager/dialogs': { ok: false, status: 401, data: {} },
  };
  await fetchBoardAndDialogs();
  assert(ui.paired === false, 'dialogs 401 should unpair');
})().catch(e => { console.error(e); process.exit(1); });
`
	runJS(t, script)
}

func TestManagerFetchBoardAndDialogsOverlap(t *testing.T) {
	raw, err := static.ReadFile("static/manager.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fnFetch := extractFunction(t, src, "async function fetchBoard()") + extractFunction(t, src, "async function fetchDialogs()") + fetchBoth

	script := `
const ui = {
  paired: true,
  board: null,
  boardDenied: false,
  dialogs: [],
  dialogsDenied: false,
  dialogsSeq: 0,
  boardSeq: 0,
  boardEtag: '',
  boardRead: 0,
  dialogsRead: 0,
  pairOpen: false,
};
const defer = () => {
  let resolve;
  const promise = new Promise(r => { resolve = r; });
  return { promise, resolve };
};
const queue = [];
const api = (_method, path) => {
  const next = queue.shift();
  if (!next || next.path !== path) throw new Error('unexpected api call: ' + path);
  return next.promise;
};
` + fnFetch + `
(async () => {
  const assert = (cond, msg) => { if (!cond) console.error('FAIL:', msg); };
  const startFetch = () => {
    const b = defer(), d = defer();
    queue.push(
      { path: '/v1/manager/dialogs', promise: d.promise },
      { path: '/v1/board', promise: b.promise },
    );
    return { b, d, done: fetchBoardAndDialogs() };
  };

  // 1. Earlier (board 403, dialogs 200 with new prompt) finishes after later (board 403, dialogs 500).
  const r1 = startFetch(), r2 = startFetch();
  r2.b.resolve({ ok: false, status: 403, data: { error: 'no board' } });
  r2.d.resolve({ ok: false, status: 500, data: { error: 'boom' } });
  await r2.done;
  assert(ui.boardDenied === true && ui.board === null, 'case 1: later board 403 applied');
  assert(ui.dialogs.length === 0, 'case 1: dialogs 500 keeps previous dialogs');

  r1.b.resolve({ ok: false, status: 403, data: { error: 'no board' } });
  r1.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'n1' }] });
  await r1.done;
  assert(ui.dialogs.length === 1 && ui.dialogs[0].nonce === 'n1', 'case 1: earlier dialogs 200 must not be discarded after later board 403 + dialogs 500');
  assert(ui.dialogsDenied === false, 'case 1: dialogsDenied stays false');

  // 2. Earlier (board 200 with updated items, dialogs 200 stale) finishes after later (board 500, dialogs 200 newer).
  ui.board = { lists: [{ boss: 'old', items: [] }] };
  ui.boardDenied = false;
  const r3 = startFetch(), r4 = startFetch();
  r4.b.resolve({ ok: false, status: 500, data: { error: 'boom' } });
  r4.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'newer' }] });
  await r4.done;
  assert(ui.board.lists[0].boss === 'old', 'case 2: board 500 keeps old board');
  assert(ui.dialogs.length === 1 && ui.dialogs[0].nonce === 'newer', 'case 2: later dialogs 200 applied');

  r3.b.resolve({ ok: true, status: 200, data: { lists: [{ boss: 'updated', items: [{ id: '1' }] }] } });
  r3.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'stale' }] });
  await r3.done;
  assert(ui.board.lists[0].boss === 'updated', 'case 2: earlier board 200 must not be discarded after later board 500 + dialogs 200');
  assert(ui.dialogs.length === 1 && ui.dialogs[0].nonce === 'newer', 'case 2: earlier stale dialogs must not overwrite newer dialogs');

  // 3. Later 401 drops earlier in-flight board and dialogs responses.
  const r5 = startFetch(), r6 = startFetch();
  r6.b.resolve({ ok: false, status: 401, data: {} });
  r6.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'after-401' }] });
  await r6.done;
  r5.b.resolve({ ok: true, status: 200, data: { lists: [{ boss: 'leaked', items: [] }] } });
  r5.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'leaked' }] });
  await r5.done;
  assert(ui.paired === false, 'case 3: 401 unpairs');
  assert(ui.board.lists[0].boss === 'updated', 'case 3: earlier board dropped after 401');
  assert(ui.dialogs[0].nonce === 'newer', 'case 3: earlier dialogs dropped after 401');

  // 3b. A 401 on the prompts alone drops the earlier board too.
  ui.paired = true;
  const r5b = startFetch(), r6b = startFetch();
  r6b.d.resolve({ ok: false, status: 401, data: {} });
  r6b.b.resolve({ ok: false, status: 500, data: {} });
  await r6b.done;
  r5b.b.resolve({ ok: true, status: 200, data: { lists: [{ boss: 'leaked-b', items: [] }] } });
  r5b.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'leaked-b' }] });
  await r5b.done;
  assert(ui.paired === false && ui.board.lists[0].boss === 'updated' && ui.dialogs[0].nonce === 'newer', 'case 3b: dialogs 401 drops both earlier reads');

  // 4. Post-reply invalidation (ui.dialogsRead = ui.dialogsSeq) drops stale dialogs from in-flight fetch.
  ui.paired = true;
  const r7 = startFetch();
  ui.dialogsRead = ui.dialogsSeq;
  ui.dialogs = [];
  r7.b.resolve({ ok: true, status: 200, data: { lists: [{ boss: 'post-reply-board', items: [] }] } });
  r7.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'answered-prompt' }] });
  await r7.done;
  assert(ui.dialogs.length === 0, 'case 4: post-reply invalidation keeps answered prompt gone');
  assert(ui.board.lists[0].boss === 'post-reply-board', 'case 4: board update still applies');

  // 5. Earlier stale board 200 is blocked after later board 403 succeeds.
  const r8 = startFetch(), r9 = startFetch();
  r9.b.resolve({ ok: false, status: 403, data: { error: 'no board' } });
  r9.d.resolve({ ok: false, status: 500, data: { error: 'boom' } });
  await r9.done;
  r8.b.resolve({ ok: true, status: 200, data: { lists: [{ boss: 'stale-board', items: [] }] } });
  r8.d.resolve({ ok: true, status: 200, data: [{ session: 'boss-a', nonce: 'n2' }] });
  await r8.done;
  assert(ui.boardDenied === true && ui.board === null, 'case 5: stale board 200 must not overwrite newer board 403');
  assert(ui.dialogs.length === 1 && ui.dialogs[0].nonce === 'n2', 'case 5: earlier dialogs 200 still applies when later dialogs failed');
})().catch(e => { console.error(e); process.exit(1); });
`
	runJS(t, script)
}

func TestManagerClearViewMissingReason(t *testing.T) {
	raw, err := static.ReadFile("static/manager.js")
	if err != nil {
		t.Fatal(err)
	}
	fnClearView := extractFunction(t, string(raw), "function clearView()")

	script := `
const ui = {
  clear: { open: false, check: null, error: '', startError: '', starting: false },
  managerState: { running: true, clear: null, clear_error: '' },
};
const clearing = () => null;
const clearSeen = () => '';
const formatTime = s => s;
const since = () => '1m';
const byId = () => ({ value: '', focus() {} });
const el = (tag, attrs, ...children) => ({ tag, attrs, children });
const button = (label) => ({ tag: 'button', label });
const openClear = () => {};
const closeClear = () => {};
const closeEnd = () => {};
const startClear = () => {};
const renderComposerState = () => {};
` + fnClearView + `
const assert = (cond, msg) => { if (!cond) console.error('FAIL:', msg); };

for (const reason of [undefined, null, '']) {
  ui.managerState.clear = { started: '2026-12-17T10:00:00Z', state: 'failed', step: 'handoff', reason };
  const v = clearView();
  assert(v && typeof v.title === 'string', 'clearView should return view for reason=' + String(reason));
  const errs = v.body.filter(Boolean).filter(n => n.attrs?.class === 'err');
  assert(errs.length === 0, 'empty/missing reason should not render err paragraph');
}

ui.managerState.clear = { started: '2026-12-17T10:00:00Z', state: 'failed', step: 'proof', reason: 'pane closed' };
const v = clearView();
const errs = v.body.filter(Boolean).filter(n => n.attrs?.class === 'err');
assert(errs.length === 1 && errs[0].children[0] === 'Pane closed', 'non-empty reason should be capitalized');
`
	runJS(t, script)
}

func TestAppLinkRowScheme(t *testing.T) {
	raw, err := static.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "const linkRow = ") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("missing linkRow in app.js")
	}
	script := `
const el = (tag, attrs, ...children) => ({ tag, attrs, children });
` + line + `
const assert = (cond, msg) => { if (!cond) console.error('FAIL:', msg); };

for (const okURL of ['https://example.com/a', 'http://example.com', 'HTTPS://EXAMPLE.COM/path?q=1']) {
  const [, val] = linkRow(okURL);
  assert(val && val.tag === 'a' && val.attrs.href === okURL, 'should link ' + okURL);
}
for (const badURL of ['https:foo', 'http:bar', 'javascript:alert(1)', '//example.com', 'example.com']) {
  const [, val] = linkRow(badURL);
  assert(val === badURL, 'should keep plain text for ' + badURL);
}
`
	runJS(t, script)
}

func TestManagerAutoModeUI(t *testing.T) {
	raw, err := static.ReadFile("static/manager.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fns := extractFunction(t, src, "function pad2(n)") +
		extractFunction(t, src, "function formatAutoUntilHHMM(iso)") +
		extractFunction(t, src, "function renderAutoMode()") +
		extractFunction(t, src, "function missingReasonFields(item)") +
		extractFunction(t, src, "function renderAutoAuditRow(entry)")

	script := `
const els = {
  'auto-mode-banner': { hidden: true },
  'auto-mode-banner-text': { textContent: '' },
  'auto-mode-off-btn': { disabled: false },
  'auto-mode-enable-row': { hidden: true },
  'auto-mode-on-btn': { disabled: false },
};
const byId = id => els[id] || null;
const el = (tag, attrs, ...children) => ({ tag, attrs, children: children.flat(Infinity).filter(Boolean) });
const parseDecisionUnix = s => (s ? Math.floor(Date.parse(s) / 1000) : 0);
const formatTime = () => '10:00';
const ui = {
  paired: true,
  autoModeBusy: false,
  autoModeTimer: null,
  managerState: {
    auto_mode: { enabled: true, active: true, until: new Date(Date.now() + 3600000).toISOString(), bot_id: 'bot-1', consecutive: 2 },
    may_enable_auto_mode: false,
  },
};
` + fns + `
const assert = (cond, msg) => { if (!cond) console.error('FAIL:', msg); };

// 1. Active banner shows "Auto Mode (do HH:MM)" + bot id; enable row hidden when active; expiry timer armed.
renderAutoMode();
assert(els['auto-mode-banner'].hidden === false, 'active banner should be visible');
assert(/^Auto Mode \(do \d{2}:\d{2}\)/.test(els['auto-mode-banner-text'].textContent), 'banner text should match Auto Mode (do HH:MM): ' + els['auto-mode-banner-text'].textContent);
assert(els['auto-mode-banner-text'].textContent.includes('bot-1'), 'banner text should include bot_id');
assert(els['auto-mode-enable-row'].hidden === true, 'enable row must stay hidden while active');
assert(ui.autoModeTimer !== null, 'expiry timer should be armed while active');

// 1b. Past until hides active banner even if server snapshot still had active=true.
ui.managerState.auto_mode = { enabled: true, active: true, until: new Date(Date.now() - 1000).toISOString(), bot_id: 'bot-1', consecutive: 1 };
renderAutoMode();
assert(els['auto-mode-banner'].hidden === true, 'expired banner must be hidden immediately');
assert(ui.autoModeTimer === null, 'expiry timer must be cleared when expired');

// 2. Inactive + may_enable_auto_mode=false (Mac) hides both banner and enable row.
ui.managerState.auto_mode = { enabled: false, active: false };
renderAutoMode();
assert(els['auto-mode-banner'].hidden === true, 'inactive banner should be hidden');
assert(els['auto-mode-enable-row'].hidden === true, 'enable row must be hidden on Mac');

// 3. Inactive + may_enable_auto_mode=true (off-Mac phone) shows enable row.
ui.managerState.may_enable_auto_mode = true;
renderAutoMode();
assert(els['auto-mode-enable-row'].hidden === false, 'enable row should be visible for allowed off-Mac device');

// 4. Auto decisions have no missing reason fields warning.
assert(missingReasonFields({ recordKind: 'decision', via: 'auto', why: 'CI green' }).length === 0, 'auto decision should not report missing reason fields');

// 5. Audit rows distinguish decided vs stopped.
const textOf = n => typeof n === 'string' ? n : (n?.children || []).map(textOf).join(' ');
const decRow = renderAutoAuditRow({ outcome: 'decided', project: 'alpha', item_id: 1, rev: 2, bot_id: 'bot-1', action: 'todo_answer', pick: 'Merge', reason: 'CI green', at: '2026-12-19T10:00:00Z' });
assert(textOf(decRow).includes('AUTO (bot-1)') && textOf(decRow).includes('Podjęta') && textOf(decRow).includes('CI green'), 'decided audit row: ' + textOf(decRow));
const stopRow = renderAutoAuditRow({ outcome: 'stopped', project: 'alpha', item_id: 2, rev: 1, bot_id: 'bot-1', gate_code: 'hand_on', reason: 'hand-on blocked', at: '2026-12-19T10:01:00Z' });
assert(textOf(stopRow).includes('Zatrzymana') && textOf(stopRow).includes('hand_on'), 'stopped audit row: ' + textOf(stopRow));
`
	runJS(t, script)
}
