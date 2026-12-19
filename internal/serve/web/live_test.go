package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/sidebar"
)

// node is the node binary; without one the test skips, but not in CI, where it must run.
func node(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node not found: CI runs the page's JS tests")
		}
		t.Skip("node not found")
	}
	return bin
}

// The page's scripts parse.
func TestScriptsParse(t *testing.T) {
	bin := node(t)
	for _, f := range []string{"static/device.js", "static/live.js", "static/model.js", "static/app.js", "static/markdown.js", "static/manager.js", "static/rules.js", "static/push.js", "static/sw.js"} {
		if out, err := exec.Command(bin, "--check", f).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", f, err, out)
		}
	}
}

// The page on a stub DOM: stream, reads per event and ping, a mid-read change, version reload, 401 to Pair and back, a long text's sheet.
func TestPageLive(t *testing.T) {
	if out, err := exec.Command(node(t), "testdata/page.js", "static").CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("%v\n%s", err, out)
	}
}

// The manager page on a stub DOM: the line for a device without the dialogs scope, pairing it again, and none with the scope.
func TestManagerPage(t *testing.T) {
	for _, host := range []string{"100.64.0.1:8417", "127.0.0.1:8417"} {
		if out, err := exec.Command(node(t), "testdata/manager.js", "static", host).CombinedOutput(); err != nil || len(out) > 0 {
			t.Errorf("%s: %v\n%s", host, err, out)
		}
	}
}

// The name suggested to pair under: no Mac browser's is the phone's or another's on this Mac, which pairing would unpair.
func TestDeviceName(t *testing.T) {
	const cases = `
const mac = 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) ';
const chrome = mac + 'AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36';
const safari = mac + 'AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/605.1.15';
const got = [
  [chrome, 0, '127.0.0.1:8417', 'Chrome on Mac (127.0.0.1:8417)'],
  [chrome, 0, '100.64.0.1', 'Chrome on Mac (100.64.0.1)'],
  [safari, 0, '127.0.0.1', 'Safari on Mac (127.0.0.1)'],
  [chrome + ' Edg/140.0', 0, 'localhost', 'Edge on Mac (localhost)'],
  [mac + 'Gecko/20100101 Firefox/140.0', 0, '127.0.0.1', 'Firefox on Mac (127.0.0.1)'],
  [mac + 'Claude/1.0 Chrome/140.0.0.0 Electron/38.0 Safari/537.36', 0, '127.0.0.1', 'Desktop app on Mac (127.0.0.1)'],
  ['Mozilla/5.0 (iPhone; CPU iPhone OS 18_7 like Mac OS X) Version/26.0 Mobile/15E148 Safari/604.1', 5, '100.64.0.1', 'iPhone'],
  [safari, 5, '100.64.0.1', 'iPad'],
  ['Mozilla/5.0 (Linux; Android 16) Chrome/140.0.0.0 Mobile Safari/537.36', 5, '100.64.0.1', 'Android'],
  ['curl/8', 0, '127.0.0.1', 'Browser (127.0.0.1)'],
];
for (const [ua, touch, host, want] of got) if (deviceName(ua, touch, host) !== want) console.log(deviceName(ua, touch, host) + ', want ' + want);
`
	src, err := static.ReadFile("static/device.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node(t), "-e", string(src)+cases).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

// A new version reloads the page once; typed words or a pick, or a reload of its own a minute ago, offer it instead.
func TestVersionStep(t *testing.T) {
	const cases = `
const now = 1e9, gap = RELOAD_GAP_MS;
const got = [
  ['first board', versionStep('', 'v2', false, 0, now), 'keep'],
  ['same version', versionStep('v1', 'v1', true, 0, now), 'keep'],
  ['new version', versionStep('v1', 'v2', false, 0, now), 'reload'],
  ['busy', versionStep('v1', 'v2', true, 0, now), 'offer'],
  ['reloaded just now', versionStep('v1', 'v2', false, now - 1000, now), 'offer'],
  ['reloaded a while ago', versionStep('v1', 'v2', false, now - gap - 1, now), 'reload'],
];
for (const [name, step, want] of got) if (step !== want) console.log(name + ': ' + step + ', want ' + want);
`
	src, err := static.ReadFile("static/live.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node(t), "-e", string(src)+cases).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

// A sheet's title: its first line, a short text whole, else the text to a sentence or clause end 20 to 120 characters in.
func TestLead(t *testing.T) {
	const cases = `
const long = s => s + ' ' + 'and more words after it '.repeat(6).trim();
const got = [
  ['short', 'Read the plan', ['Read the plan', '']],
  ['first line', 'Ship it?\nThe notes are in notes/release.md.', ['Ship it?', 'The notes are in notes/release.md.']],
  ['a blank line after the first', 'Ship it?\r\n\r\nThe notes.\n', ['Ship it?', 'The notes.']],
  ['a first line too long', 'a'.repeat(121) + '\nnext. more', ['', 'a'.repeat(121) + '\nnext. more']],
  ['120 characters whole', 'a'.repeat(120), ['a'.repeat(120), '']],
  ['a question first', long('Ship the sheet fix tonight?  Then'), ['Ship the sheet fix tonight?', long('Then')]],
  ['first sentence', long('Fix the sheet so it reads well. Then'), ['Fix the sheet so it reads well.', long('Then')]],
  ['dots inside words and dates', long('Moduł faktur v0.71.0 z 19.11 (wersja B2). 19.11 16:10'), ['Moduł faktur v0.71.0 z 19.11 (wersja B2).', long('19.11 16:10')]],
  ['a sentence ending in a bracket', long('Ask the accountant (the October one.) Then'), ['Ask the accountant (the October one.)', long('Then')]],
  ['too short a sentence: a clause', long('Ok. Restart the board and the manager, then test v0.71.0: live'), ['Ok. Restart the board and the manager, then test v0.71.0:', long('live')]],
  ['an abbreviation is no sentence end', long('Use the new flag, e.g. the one we added: then'), ['Use the new flag, e.g. the one we added:', long('then')]],
  ['no cut inside brackets or quotes', long('Do pt 27.11 (termin na piśmie: mail) — usuń mail „FW: Faktura” z skrzynki; potem'), ['Do pt 27.11 (termin na piśmie: mail) — usuń mail „FW: Faktura” z skrzynki;', long('potem')]],
  ['nor inside straight quotes', long('Forward the message titled "Release notes: Final draft" to the team; then'), ['Forward the message titled "Release notes: Final draft" to the team;', long('then')]],
  ['e.g. before a capital', long('Run the smoke tests on a supported browser, e.g. Safari on an iPhone. Then'), ['Run the smoke tests on a supported browser, e.g. Safari on an iPhone.', long('Then')]],
  ['a 120-character first line before CRLF', 'a'.repeat(120) + '\r\nnext', ['a'.repeat(120), 'next']],
  ['blank lines first', '\n\nShip it?\nNotes', ['Ship it?', 'Notes']],
  ['121 characters, no break', 'a'.repeat(121), ['', 'a'.repeat(121)]],
  ['no break within the limit', 'word '.repeat(40).trim(), ['', 'word '.repeat(40).trim()]],
  ['first sentence too long', 'word '.repeat(30) + 'end. ' + long('Then'), ['', 'word '.repeat(30) + 'end. ' + long('Then')]],
];
for (const [name, text, want] of got) {
  const [title, rest] = lead(text);
  if (title !== want[0] || rest !== want[1]) console.log(name + ': ' + JSON.stringify([title, rest]) + ', want ' + JSON.stringify(want));
}
`
	src, err := static.ReadFile("static/live.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node(t), "-e", string(src)+cases).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

// The page test's invented board keeps the colours the server gives its projects.
func TestFixtureProjectColours(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "board.json"))
	if err != nil {
		t.Fatal(err)
	}
	var board struct {
		ProjectColours map[string]sidebar.ProjectColour `json:"project_colours"`
		Lists          []struct{ Boss string }          `json:"lists"`
	}
	if err := json.Unmarshal(b, &board); err != nil {
		t.Fatal(err)
	}
	want := map[string]sidebar.ProjectColour{}
	for _, l := range board.Lists {
		p := sidebar.BoardProject(l.Boss)
		want[p] = sidebar.ProjectColourOf(p)
	}
	if !reflect.DeepEqual(board.ProjectColours, want) {
		t.Errorf("project_colours %v, want %v", board.ProjectColours, want)
	}
}

// Overdue items render as an overdue tag on cards (both when overdue is set and when the clock passed until) and in facts.
func TestDueOverdue(t *testing.T) {
	app, err := static.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	model, err := static.ReadFile("static/model.js")
	if err != nil {
		t.Fatal(err)
	}
	script := `
const appSrc = ` + string(mustJSON(t, string(app))) + `;
new Function(appSrc);
const m = appSrc.match(/function dueTag\(it\) \{[\s\S]*?\n\}/);
if (!m) throw new Error('dueTag() not found');
const DAY = 86400;
const pad = n => String(n).padStart(2, '0');
const hhmm = d => pad(d.getHours()) + ':' + pad(d.getMinutes());
const ymd = d => d.getFullYear() + '-' + pad(d.getMonth() + 1) + '-' + pad(d.getDate());
const isMidnight = d => d.getHours() === 0 && d.getMinutes() === 0 && d.getSeconds() === 0;
const when = () => 'today 10:00';
const el = (tag, attrs, ...kids) => ({ tag, cls: attrs?.class || '', text: kids.join('') });
` + string(model) + `
const dueTag = eval('(' + m[0] + ')');
const now = Math.floor(Date.now() / 1000);
const past = dueTag({ until: now - 7200, overdue: true });
if (past.cls !== 'tag overdue' || !past.text.includes('overdue 2h')) throw new Error('past: ' + JSON.stringify(past));
const pastDue = dueTag({ due: now - 3600, overdue: true });
if (pastDue.cls !== 'tag overdue' || !pastDue.text.includes('overdue 1h')) throw new Error('pastDue: ' + JSON.stringify(pastDue));
const flag = dueTag({ until: now + 10, overdue: true });
if (flag.cls !== 'tag overdue' || !flag.text.includes('overdue')) throw new Error('flag: ' + JSON.stringify(flag));
const future = dueTag({ until: now + 3600, overdue: false });
if (future.cls !== 'tag due-neutral' || future.text.includes('overdue')) throw new Error('future: ' + JSON.stringify(future));
const futureDue = dueTag({ due: now + 86400 * 3, overdue: false });
if (futureDue.cls !== 'tag due-neutral' || futureDue.text.includes('overdue')) throw new Error('futureDue: ' + JSON.stringify(futureDue));
if (!appSrc.includes('dueTag(it)')) throw new Error('card missing dueTag(it)');
if (!appSrc.includes("el('span', { class: 'tag overdue' }, 'overdue")) throw new Error('facts missing overdue tag');
`
	if out, err := exec.Command(node(t), "-e", script).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

func mustJSON(t *testing.T, s string) []byte {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
