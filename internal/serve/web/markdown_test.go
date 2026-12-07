package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runMarkdown runs cases after markdown.js in node; each line they print is a failed check.
func runMarkdown(t *testing.T, cases string) {
	t.Helper()
	src, err := static.ReadFile("static/markdown.js")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node(t), "-e", string(src)+mdHarness+cases).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
}

const mdHarness = `
const BT = String.fromCharCode(96);
function el(tag, attrs, ...kids) {
  const n = { tag, attrs: {}, children: [] };
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v !== false && v != null) n.attrs[k] = v === true ? '' : String(v);
  }
  for (const k of kids.flat(Infinity)) if (k != null && k !== false) n.children.push(k);
  return n;
}
function textOf(n) {
  if (typeof n === 'string') return n;
  if (Array.isArray(n)) return n.map(textOf).join('');
  if (!n || typeof n !== 'object') return '';
  return n.children.map(textOf).join('');
}
function walk(n, fn) {
  if (Array.isArray(n)) { for (const x of n) walk(x, fn); return; }
  if (!n || typeof n !== 'object') return;
  fn(n);
  for (const c of n.children) walk(c, fn);
}
function findAll(n, tag) {
  const out = [];
  walk(n, x => { if (x.tag === tag) out.push(x); });
  return out;
}
const html = n => Array.isArray(n) ? n.map(html).join('') : typeof n === 'string' ? n : '<' + n.tag + '>' + html(n.children) + '</' + n.tag + '>';
const ok = (name, cond) => { if (!cond) console.log('FAIL: ' + name); };
const eq = (name, got, want) => {
  if (JSON.stringify(got) !== JSON.stringify(want)) console.log('FAIL: ' + name + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
};
`

func TestMarkdownFormats(t *testing.T) {
	runMarkdown(t, `
// Bold, italic, bold+italic, strikethrough, intraword underscores
{
  const dom = renderMarkdown('Hello **bold** and *italic* and _under_ and ***both*** and ~~old~~ and foo_bar_baz.', el);
  eq('strong', findAll(dom, 'strong').map(textOf), ['bold', 'both']);
  eq('em', findAll(dom, 'em').map(textOf), ['italic', 'under', 'both']);
  eq('del', findAll(dom, 'del').map(textOf), ['old']);
  ok('intraword underscore stays plain text', textOf(dom).includes('foo_bar_baz'));
}

// Headings h1-h6 and trailing hashes
{
  const dom = renderMarkdown('# One\n## Two ##\n### Three\n#### Four\n##### Five\n###### Six', el);
  for (let i = 1; i <= 6; i++) eq('h' + i, findAll(dom, 'h' + i).length, 1);
  eq('h2 strips trailing hashes', textOf(findAll(dom, 'h2')[0]), 'Two');
}

// Horizontal rules
{
  const dom = renderMarkdown('above\n\n---\n\n***\n\n___\n\nbelow', el);
  eq('three rules', findAll(dom, 'hr').length, 3);
}

// Quotes (multi-line and nested)
{
  const dom = renderMarkdown('> first line\n> second line\n>> nested **quote**', el);
  const qs = findAll(dom, 'blockquote');
  eq('nested blockquotes', qs.length, 2);
  eq('bold inside nested quote', findAll(qs[1], 'strong').map(textOf), ['quote']);
}

// Unordered, ordered, and nested lists
{
  const md = [
    '- alpha',
    '  - beta',
    '    1. gamma',
    '    2. delta',
    '- epsilon',
    '',
    '3. third',
    '4. fourth',
  ].join('\n');
  const dom = renderMarkdown(md, el);
  eq('two ul levels', findAll(dom, 'ul').length, 2);
  eq('two ol lists', findAll(dom, 'ol').length, 2);
  eq('list starts at its number', findAll(dom, 'ol')[1].children.map(li => li.attrs.value), ['3', undefined]);
  eq('nested li count', findAll(dom, 'li').length, 7);
}

// Tables with alignment, inline code pipes, escaped pipes, and extra body cells
{
  const md = [
    '| Name | Status | Count |',
    '| :--- | :---: | ---: |',
    '| **api** | ' + BT + 'a | b' + BT + ' | 42 |',
    '| web \\| ui | [docs](https://example.com/d) | 7 | extra |',
  ].join('\n');
  const dom = renderMarkdown(md, el);
  eq('table wrapped for horizontal scroll', findAll(dom, 'div').filter(d => d.attrs.class === 'md-table-wrap').length, 1);
  eq('header cells', findAll(dom, 'th').map(textOf), ['Name', 'Status', 'Count']);
  eq('header alignments', findAll(dom, 'th').map(n => n.attrs.class || ''), ['md-align-left', 'md-align-center', 'md-align-right']);
  const tds = findAll(dom, 'td');
  eq('body cell count keeps extra cell', tds.length, 7);
  eq('pipe inside code cell', textOf(tds[1]), 'a | b');
  eq('escaped pipe cell', textOf(tds[3]), 'web | ui');
  eq('extra cell preserved', textOf(tds[6]), 'extra');
}

// Inline code and fenced code blocks
{
  const md = 'Use ' + BT + 'dev serve' + BT + ' or ' + BT + BT + 'a ' + BT + 'b' + BT + ' c' + BT + BT + '.\n\n' + BT + BT + BT + 'go\nfmt.Println("hi")\n' + BT + BT + BT + '\n\n~~~\nplain\n~~~';
  const dom = renderMarkdown(md, el);
  eq('inline code', findAll(dom, 'code').filter(c => c.attrs.class === 'md-inline-code').map(textOf), ['dev serve', 'a ' + BT + 'b' + BT + ' c']);
  eq('fenced code blocks', findAll(dom, 'pre').length, 2);
  eq('code lang label', findAll(dom, 'div').filter(d => d.attrs.class === 'md-code-lang').map(textOf), ['go']);
  eq('code text preserved', textOf(findAll(dom, 'pre')[0]), 'fmt.Println("hi")');
}

// Links: http/https, rel, target, title when text differs, bare URLs and angle autolinks
{
  const md = '[Read docs](https://example.com/docs) and [https://example.com](https://example.com) and <http://localhost:8417/manager> and https://example.com/Wiki_(page).';
  const dom = renderMarkdown(md, el);
  const as = findAll(dom, 'a');
  eq('four safe links', as.length, 4);
  for (const a of as) {
    eq('target blank', a.attrs.target, '_blank');
    eq('rel noopener noreferrer', a.attrs.rel, 'noopener noreferrer');
  }
  eq('title set when text differs', as[0].attrs.title, 'https://example.com/docs');
  eq('title omitted when text matches href', as[1].attrs.title, undefined);
  eq('http allowed', as[2].attrs.href, 'http://localhost:8417/manager');
  eq('bare url keeps balanced parens and trims period', as[3].attrs.href, 'https://example.com/Wiki_(page)');
}
`)
}

func TestMarkdownAttacks(t *testing.T) {
	runMarkdown(t, `
const ALLOWED_TAGS = new Set([
  'p', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'hr', 'blockquote',
  'div', 'pre', 'code', 'ul', 'ol', 'li',
  'table', 'thead', 'tbody', 'tr', 'th', 'td',
  'strong', 'em', 'del', 'a', 'br',
]);

const attacks = [
  ['script tag', '<script>alert(1)</script>'],
  ['upper script', '<SCRIPT SRC="https://evil.test/x.js"></SCRIPT>'],
  ['img onerror', '<img src=x onerror=alert(1)>'],
  ['svg onload', '<svg onload=alert(1)>'],
  ['event attr', '<div onmouseover="alert(1)">hover</div>'],
  ['markdown image http', '![tracker](https://evil.test/pixel.png)'],
  ['markdown image js', '![x](javascript:alert(1))'],
  ['js link', '[click](javascript:alert(1))'],
  ['js link odd case', '[click](JaVaScRiPt:alert(1))'],
  ['js link spaces', '[click](   javascript:alert(1))'],
  ['js link tab', '[click](java\tscript:alert(1))'],
  ['js link newline', '[click](java\nscript:alert(1))'],
  ['js link entity', '[click](&#106;avascript:alert(1))'],
  ['js link colon entity', '[click](javascript&#58;alert(1))'],
  ['js autolink', '<javascript:alert(1)>'],
  ['data link', '[click](data:text/html,<script>alert(1)</script>)'],
  ['file link', '[click](file:///etc/passwd)'],
  ['vbscript link', '[click](vbscript:msgbox(1))'],
  ['protocol-relative link', '[click](//evil.test/x)'],
  ['relative path link', '[click](/v1/manager/answer)'],
  ['user and password', '[click](https://user:pass@evil.test/)'],
  ['host as user name', 'https://github.com@evil.test/x'],
  ['backslash before @', '[click](https://github.com\\@evil.test)'],
  ['look-alike letter', '[click](https://g\u0456thub.com/)'],
  ['zero-width space', '[click](https://git\u200bhub.com/)'],
  ['text direction', '[click](https://evil.test/\u202egnp.exe)'],
  ['encoded host', '[click](https://%67ithub.com/)'],
  ['control character', '[click](https://evil.test/\u0001)'],
  ['one slash', '[click](https:/evil.test)'],
  ['relative file link', '[click](secret.txt)'],
  ['anchor link', '[click](#top)'],
  ['markdown in rejected link', '[click](javascript:alert("**bold**"))'],
];

for (const [name, input] of attacks) {
  const dom = renderMarkdown(input, el);
  const links = findAll(dom, 'a');
  eq(name + ': no link created', links.length, 0);
  walk(dom, n => {
    ok(name + ': allowed tag ' + n.tag, ALLOWED_TAGS.has(n.tag));
    for (const k of Object.keys(n.attrs)) {
      ok(name + ': no event/style attr ' + k, !k.toLowerCase().startsWith('on') && k.toLowerCase() !== 'style');
    }
  });
  eq(name + ': text preserved', textOf(dom), input);
}

// A link text that names another address doesn't hide the real one
for (const [md, want] of [
  ['[https://github.com/x](https://evil.test/x)', 'https://github.com/x (evil.test)'],
  ['[github.com](https://github.com.evil.test)', 'github.com (github.com.evil.test)'],
  ['[github.com/ppf](https://github.com/ppf/dev)', 'github.com/ppf'],
  ['[PR 403](https://github.com/ppf/dev/pull/403)', 'PR 403'],
  ['https://e.com:443/x', 'https://e.com:443/x'],
  ['[github\u3002com](https://evil.test)', 'github\u3002com (evil.test)'],
  ['[\u200b](https://evil.test/)', 'https://evil.test/'],
]) eq('shown address of ' + md, textOf(renderMarkdown(md, el)), want);

// Markdown inside a valid https link address stays part of the URL, never rendered as strong/code
{
  const u = 'https://example.com/**bold**/' + BT + 'code' + BT;
  const dom = renderMarkdown('[go](' + u + ')', el);
  const links = findAll(dom, 'a');
  eq('valid link with markdown in url', links.length, 1);
  eq('href keeps literal markdown chars', links[0].attrs.href, u);
  eq('no strong leaked from url', findAll(dom, 'strong').length, 0);
  eq('no code leaked from url', findAll(dom, 'code').length, 0);
}
`)
}

func TestMarkdownResilience(t *testing.T) {
	runMarkdown(t, `
// Word preservation across a realistic manager message with mixed formats, unknown syntax, and attack text
{
  const msg = [
    '## Status summary',
    '',
    'Worker **dev-web** finished *item #634* with ' + BT + 'go test ./...' + BT + '.',
    '',
    '| Project | State | Link |',
    '| --- | --- | --- |',
    '| dev | ready | [PR](https://example.com/pr/1) |',
    '',
    '- Checked <script>alert(1)</script> safety',
    '  - Nested item with [bad](javascript:alert(1)) link',
    '',
    '> Quoted note with **emphasis**',
    '',
    '---',
    '',
    BT + BT + BT + 'js',
    'const answer = 42;',
    BT + BT + BT,
  ].join('\n');
  const dom = renderMarkdown(msg, el);
  const out = textOf(dom);
  for (const word of ['Status', 'summary', 'Worker', 'dev-web', 'finished', 'item', '#634', 'go', 'test', 'Project', 'State', 'Link', 'ready', 'PR', 'Checked', 'safety', 'Nested', 'Quoted', 'emphasis', 'const', 'answer', '42', '<script>alert(1)</script>', '[bad](javascript:alert(1))']) {
    ok('preserves word ' + word, out.includes(word));
  }
}

// Unclosed code block does not hang and preserves all lines
{
  const dom = renderMarkdown('Before\n' + BT + BT + BT + 'go\nfunc main() {\n  println("still here")\n}', el);
  eq('unclosed fence makes code block', findAll(dom, 'pre').length, 1);
  eq('unclosed fence keeps content', textOf(findAll(dom, 'pre')), 'func main() {\n  println("still here")\n}');
}

for (const s of [
  'snake_case_name, gęś_jaźń_ść, __init__.py',
  'internal/*/web/*.go and cmd/*.go, pkg/*.go',
  '*.go,*.js, src/**/a/**/b, **/a/** and dev-*, boss-*',
  '5*3*2 = 30, 2 * 3 * 4, 2**3**4, f(*args, **kwargs)',
  'f(**kwargs) and g(**opts)',
  'x**2 + y**2 = z, x**n + y**m',
  '(x)**2 + a[0]**3',
  'f(**a,**b)',
  '**key=**value',
  '*** a, ***/a/*',
  'src/**_test.go, pkg/**_test.go',
  'src/**/*_test.go, cmd/*_test.go and **/*_gen.go',
  'rm -rf build/*/*_old tmp/*',
  'boss-*a, dev-*b* and **/a/**/b',
  'src/**, a/** and **/*.go,**/*.js',
  '#628 done, PR #403, <worker>, ~/x ~5',
  'a | b in a sentence\nnext | line',
  'col1    col2\n  indented',
  '[1] and [x] and a[0](b c)',
  BT + 'unclosed',
]) {
  const dom = renderMarkdown(s, el);
  eq('look-alike stays text', textOf(dom), s);
  eq('look-alike is one paragraph: ' + s, dom.map(n => n.tag + n.children.length), ['p1']);
}
// Marks beside a slash, in each other and after an escape
for (const [md, want] of [
  ['**web**/**api**, then **merge**', '<strong>web</strong>/<strong>api</strong>, then <strong>merge</strong>'],
  ['**web**/api 12/**15** *yes*/*no*', '<strong>web</strong>/api 12/<strong>15</strong> <em>yes</em>/<em>no</em>'],
  ['**/manager** and **src/**', '<strong>/manager</strong> and <strong>src/</strong>'],
  ['_yes_/_no_ **a**/**b**/**c**', '<em>yes</em>/<em>no</em> <strong>a</strong>/<strong>b</strong>/<strong>c</strong>'],
  ['**dev**2 and **Codex:** tak', '<strong>dev</strong>2 and <strong>Codex:</strong> tak'],
  ['**bold**, (**bold**). **Done!** **a (b)**: x', '<strong>bold</strong>, (<strong>bold</strong>). <strong>Done!</strong> <strong>a (b)</strong>: x'],
  ['nie**zwykły** foo**bar**baz', 'nie<strong>zwykły</strong> foo<strong>bar</strong>baz'],
  ['a *** NOTE: **do not** **** x', 'a *** NOTE: <strong>do not</strong> **** x'],
  ['~~foo~~~', '<del>foo</del>~'],
  ['**bold *it***', '<strong>bold <em>it</em></strong>'],
  ['*it **b***', '<em>it <strong>b</strong></em>'],
  ['***b** it*', '<em><strong>b</strong> it</em>'],
  ['***i* b**', '<strong><em>i</em> b</strong>'],
  ['\\*not em\\*', '*not em*'],
  ['[a [b](https://b.test) c](https://a.test)', '<a>a [b](https://b.test) c</a> (a.test)'],
]) eq('marks in ' + md, html(renderMarkdown(md, el)), '<p>' + want + '</p>');
eq('no link in a link', findAll(renderMarkdown('[x **https://b.test**](https://a.test)', el), 'a').map(a => a.attrs.href), ['https://a.test']);

// Items of several lines, tab indents, code in items and deep nesting keep all their text
{
  const F = BT + BT + BT;
  for (const [md, want] of [
    ['- a\n  cont\n\n  second\n\n- b\nlazy', '<ul><li><p>a\ncont</p><p>second</p></li><li><p>b\nlazy</p></li></ul>'],
    ['- a\n\t- b\n\t- c', '<ul><li><p>a</p><ul><li><p>b</p></li><li><p>c</p></li></ul></li></ul>'],
    ['1. a\n\n\t' + F + '\n\tx\n\t' + F + '\n2. b', '<ol><li><p>a</p><div><pre><code>x</code></pre></div></li><li><p>b</p></li></ol>'],
    ['10. x\n   ' + F + '\n   if:\n       y\n   ' + F, '<ol><li><p>x</p><div><pre><code>if:\n    y</code></pre></div></li></ol>'],
    [F + 'make\nall:\n\tgo build\n' + F, '<div><div>make</div><pre><code>all:\n\tgo build</code></pre></div>'],
    [F + BT + '\n' + F + '\na\n' + F + '\n' + F + BT + '\nafter', '<div><pre><code>' + F + '\na\n' + F + '</code></pre></div><p>after</p>'],
    [F + '\n- step\n    ' + F + 'sh\n    ls\n    ' + F + '\n' + F + '\nafter', '<div><pre><code>- step\n    ' + F + 'sh\n    ls\n    ' + F + '</code></pre></div><p>after</p>'],
    ['- ' + F + '\n  all:\n  \tgo\n  ' + F, '<ul><li><div><pre><code>all:\n\tgo</code></pre></div></li></ul>'],
    ['- a\n\t' + F + '\n\tall:\n\t\tgo\n\t' + F, '<ul><li><p>a</p><div><pre><code>all:\n\tgo</code></pre></div></li></ul>'],
    ['1. a\n  - b\n\n   para', '<ol><li><p>a</p><ul><li><p>b</p></li></ul><p>para</p></li></ol>'],
    ['~~~\n' + F + '\n~~~', '<div><pre><code>' + F + '</code></pre></div>'],
  ]) eq('blocks of ' + md, html(renderMarkdown(md, el)), want);
  eq('windows line ends', findAll(renderMarkdown('|a|b|\r\n|-|-|\r\n|1|2|\r\n', el), 'td').map(textOf), ['1', '2']);
  for (const mark of ['> ', '+ ']) ok('deep text is kept: ' + mark, textOf(renderMarkdown(mark.repeat(20) + 'deepword', el)).includes('deepword'));
}

eq('Polish ending after bold', textOf(findAll(renderMarkdown('**worker**ów i **Żółć:** tak', el), 'strong')), 'workerŻółć:');

// What markdown would drop is kept: a fence's whole info line, a link's title, skipped numbers
{
  const fence = renderMarkdown(BT + BT + BT + 'go title=x.go\na\n' + BT + BT + BT, el);
  eq('fence info', textOf(fence), 'go title=x.goa');
  const link = renderMarkdown('[d](https://example.com "a title")', el);
  eq('link title', textOf(link), '[d](https://example.com "a title")');
  eq('its address is a link', findAll(link, 'a').length, 1);
  const values = md => findAll(renderMarkdown(md, el), 'li').map(li => li.attrs.value);
  eq('numbers as written', values('4. a\n5. b\n9. c\n7. d'), ['4', undefined, '9', '7']);
  eq('a number too long for a list stays text', textOf(renderMarkdown('20261207. a', el)), '20261207. a');
  eq('room for long numbers', findAll(renderMarkdown('2026. a', el), 'ol')[0].attrs.class, 'md-wide-numbers');
  eq('repeated numbers count on', values('1. a\n1. b\n1. c'), [undefined, undefined, undefined]);
  const rows = findAll(renderMarkdown('|a|b|\n|-|-|\n| ' + BT + 'x \\| y' + BT + ' | z |\n- item | x', el), 'td').map(textOf);
  eq('escaped pipe in a code cell, list after the table', rows, ['x | y', 'z']);
}

// Every input must take time linear in its length: a quadratic scan takes seconds on one of these
{
  const N = 99000;
  const r = (s, n = N) => s.repeat(Math.floor(n / s.length));
  const half = N / 2;
  const tickRuns = Array.from({ length: 400 }, (_, i) => '*a' + BT.repeat(i + 1)).join(' ');
  for (const [name, text] of Object.entries({
    lines: r('- item **bold**\nline plain\n'), angles: r('<') , anglesClosed: r('<', N - 1) + '>', angleLinks: r('<https://'),
    images: r('!['), imageLinks: r('![a]('), brackets: r('['), nestedBrackets: r('[', half) + r(']', half), openLinks: r('[a]('),
    urlParens: 'https://e.com/' + r(')', N - 20), urlBrackets: 'https://e.com/' + r(']', N - 20), badUrls: r('(https://('),
    headingSpaces: '# a' + r(' ', N - 10) + 'b', headingHashes: '# a' + r(' #', N - 10) + 'b', blankLines: '- a\n' + r('\n', N - 10) + '  b',
    stars: 'a ' + r('*', N - 10), starsAround: 'a' + r('*', half - 10) + 'b' + r('*', half - 10) + 'c', starRuns: r('***a** b* '), nestedStars: r('*a ', half) + r('a* ', half), nestedBold: r('**a ', half) + r('a** ', half),
    crossed: r('*a _b ', half) + r('c* d_ ', half), lonelyCloses: r('**a ', half) + r('b* c_ ', half), inWords: r('a**b c '), openStars: r('**word '), mixedMarks: r('*a _b ~~c **d __e '), slashStars: r('**/ ', N - 10) + 'x/**',
    ticks: r(BT + 'a '), tickRuns, deepQuote: r('> '), deepList: Array.from({ length: 400 }, (_, i) => ' '.repeat(i) + '- x').join('\n'),
    cells: '|a|b|\n|-|-|\n' + r('|1|2|\n', N - 20), wideHead: r('|a', 33000) + '\n' + r('|-', 33000) + '\n' + r('|a\n', 32000),
  })) {
    ok(name + ' is under the plain-text limit', text.length <= MD_MAX_CHARS);
    const t0 = Date.now();
    renderMarkdown(text, el);
    const ms = Date.now() - t0;
    ok(name + ' took ' + ms + ' ms', ms < 1500);
  }
  const long = r('**a** ', MD_MAX_CHARS + 6);
  eq('a longer message is plain text', renderMarkdown(long, el).map(n => [n.tag, textOf(n) === long]), [['p', true]]);
}
`)
}

func TestMarkdownEmphasis(t *testing.T) {
	spec, err := os.ReadFile(filepath.Join("testdata", "emphasis.json"))
	if err != nil {
		t.Fatal(err)
	}
	runMarkdown(t, "const spec = "+string(spec)+`;
eq('spec examples', spec.same.length + spec.own.length, 129);
for (const [n, md, want] of [...spec.same, ...spec.own]) eq('CommonMark example ' + n + ' ' + md, html(renderMarkdown(md, el)), want);

// A lone mark never takes the mark of real bold or italic text in the same paragraph, item or cell
for (const [md, want] of [
  ['f(**kwargs) does **this** now', 'f(**kwargs) does <strong>this</strong> now'],
  ['f(**a,**b) and **Codex:** ok', 'f(**a,**b) and <strong>Codex:</strong> ok'],
  ['**key=**value and **bold** x', '**key=**value and <strong>bold</strong> x'],
  ['*args and *this* now, **kwargs and **that**', '*args and <em>this</em> now, **kwargs and <strong>that</strong>'],
  ['**bold** then f(**kwargs), *it* then *args', '<strong>bold</strong> then f(**kwargs), <em>it</em> then *args'],
  ['cmd/*.go and *it*, dev-* and **b**, 5*3*2 is *30*', 'cmd/*.go and <em>it</em>, dev-* and <strong>b</strong>, 5*3*2 is <em>30</em>'],
  ['x**2 + y**2 is **z**, src/**/*_test.go is **all**', 'x**2 + y**2 is <strong>z</strong>, src/**/*_test.go is <strong>all</strong>'],
  ['_private and _it_, snake_case and __b__', '_private and <em>it</em>, snake_case and <strong>b</strong>'],
  ['~~old and ~~gone~~ **b**', '~~old and <del>gone</del> <strong>b</strong>'],
  ['**see https://e.test/a** and *https://e.test/b_c*.', '<strong>see <a>https://e.test/a</a></strong> and <em><a>https://e.test/b_c</a></em>.'],
  ['**bad https://u@e.test/a** x', '<strong>bad https://u@e.test/a</strong> x'],
  // A lone mark inside bold, and a word's ending after bold code
  ['**delete build/* files** now, **char* p and int* q**', '<strong>delete build/* files</strong> now, <strong>char* p and int* q</strong>'],
  ['use **kwargs or log* here, *pre-* and *post-*', 'use **kwargs or log* here, <em>pre-</em> and <em>post-</em>'],
  ['**' + BT + 'worker' + BT + '**ów', '<strong><code>worker</code></strong>ów'],
  // Addresses in marks
  ['_https://e.test/a_ and ~~https://e.test/b~~ x', '<em><a>https://e.test/a</a></em> and <del><a>https://e.test/b</a></del> x'],
  ['**https://e.test/a**(note), **https://e.test/12**ów', '<strong><a>https://e.test/a</a></strong>(note), <strong><a>https://e.test/12</a></strong>ów'],
  ['**https://e.test/a**,**https://e.test/b**', '<strong><a>https://e.test/a</a></strong>,<strong><a>https://e.test/b</a></strong>'],
  ['https://e.test/foo_ x **https://e.test/*/a_b** y', '<a>https://e.test/foo_</a> x <strong><a>https://e.test/*/a_b</a></strong> y'],
  ['**See _private at https://e.test** x', '<strong>See _private at <a>https://e.test</a></strong> x'],
  ['foo**bar is at https://e.test/?q=a**b', 'foo**bar is at <a>https://e.test/?q=a**b</a>'],
  // A failed search for one kind of mark doesn't hide openings from another kind
  ['*a_ b* c', '<em>a_ b</em> c'],
  ['**/a b**/ c** d', '<strong>/a b**/ c</strong> d'],
  ['**/a/** b** c', '<strong>/a/** b</strong> c'],
  ['*"**:*,', '<em>"**:</em>,'],
  ['__._*_', '__._*_'],
  ['a )_b-__.__', 'a )<em>b-__.</em>_'],
  ['a **.a*_****', 'a <strong>.a*_</strong>**'],
  // An emoji is a symbol
  ['✅_done_ and 🚨**"x"** now', '✅<em>done</em> and 🚨<strong>"x"</strong> now'],
  ['**Uwaga!**🚨 x', '<strong>Uwaga!</strong>🚨 x'],
  // Paths, sums and names that have a partner
  ['cmd/*a* x, a.*b* c, 2**n** and 10**k**', 'cmd/*a* x, a.*b* c, 2**n** and 10**k**'],
  ['(x)**2** y, a[0]**2** y', '(x)**2** y, a[0]**2** y'],
  ['*a src/*/x b* c', '<em>a src/*/x b</em> c'],
  ['*a*/*b* and x*/*c*', '<em>a</em>/<em>b</em> and x*/*c*'],
  ['a/**"b"** a/**(c)** a/**_d_**', 'a/<strong>"b"</strong> a/<strong>(c)</strong> a/<strong><em>d</em></strong>'],
  ['a/**' + BT + 'b' + BT + '** a/**[c]**', 'a/<strong><code>b</code></strong> a/<strong>[c]</strong>'],
  ['__-v__ and __dev-__, *.go* and *-v*', '<strong>-v</strong> and <strong>dev-</strong>, *.go* and *-v*'],
  // Strikethrough
  ['~5 to 6~~ x, from ~~ a~~ b', '~5 to 6~~ x, from ~~ a~~ b'],
  ['~~x ~~y~~~ z', '~~x <del>y</del>~ z'],
  ['~~a b~~~~c', '<del>a b</del>~~c'],
  ['*a***b* c', '<em>a</em>*<em>b</em> c'],
  ['**a <script>x</script> *b* **c**', '**a <script>x</script> <em>b</em> <strong>c</strong>'],
]) {
  eq('in a paragraph: ' + md, html(renderMarkdown(md, el)), '<p>' + want + '</p>');
  eq('in an item: ' + md, html(renderMarkdown('- ' + md, el)), '<ul><li><p>' + want + '</p></li></ul>');
  eq('in a cell: ' + md, html(findAll(renderMarkdown('|a|b|\n|-|-|\n|' + md + '|**x**|', el), 'td')), '<td>' + want + '</td><td><strong>x</strong></td>');
}

// Each closing mark looks down the stack once, however many open marks it doesn't fit
{
  const fit = mdMarksFit;
  let calls = 0;
  mdMarksFit = (a, b) => { calls++; return fit(a, b); };
  for (const [open, close] of [['_a ', 'b* '], ['x**a ', 'b** '], ['**/a ', 'b/** '], ['**a ', 'b* ']]) {
    calls = 0;
    renderMarkdown(open.repeat(2000) + close.repeat(2000), el);
    ok(calls + ' looks for ' + open + close, calls > 0 && calls < 20000);
  }
  mdMarksFit = fit;
}

// Nesting has a limit; past it the marks stay as text
{
  const deep = '*a '.repeat(50) + 'b' + '* c'.repeat(50);
  const dom = renderMarkdown(deep, el);
  eq('deep emphasis keeps its words', textOf(dom).replace(/[*]/g, ''), deep.replace(/[*]/g, ''));
  eq('deep emphasis stops at the limit', findAll(dom, 'em').length, MD_MAX_INLINE_DEPTH);
}
`)
}
