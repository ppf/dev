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

func TestManagerFetchBoardAndDialogs403(t *testing.T) {
	raw, err := static.ReadFile("static/manager.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	fnFetch := extractFunction(t, src, "async function fetchBoardAndDialogs()")
	fnTake := extractFunction(t, src, "function takeNewCards()")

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
  dialogsRead: 0,
  pairOpen: false,
  cardKeys: null,
  hold: '',
};
let cardNodesList = [{ dataset: { key: 'dialog:1' } }];
const cardNodes = () => cardNodesList;
const cardsOpen = () => cardNodesList.length > 0;
let responses = {};
const api = async (_method, path) => responses[path];
` + fnFetch + "\n" + fnTake + `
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
  // takeNewCards still initializes and detects new dialog cards when board is denied.
  assert(takeNewCards().length === 0, 'first takeNewCards seeds known cards');
  cardNodesList.push({ dataset: { key: 'dialog:2' } });
  const news = takeNewCards();
  assert(news.length === 1 && news[0] === 'dialog:2', 'takeNewCards should track new dialog cards when boardDenied');

  // 2. /v1/board 200 clears boardDenied.
  responses = {
    '/v1/board': { ok: true, status: 200, data: { lists: [{ boss: 'boss-a', items: [] }] } },
    '/v1/manager/dialogs': { ok: true, status: 200, data: [] },
  };
  await fetchBoardAndDialogs();
  assert(ui.boardDenied === false && ui.board !== null, 'board 200 should clear boardDenied');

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
