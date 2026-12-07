package web

import (
	"os/exec"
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
  eq('ol start attribute', findAll(dom, 'ol')[1].attrs.start, '3');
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
  ok(name + ': text preserved', textOf(dom).trim().length > 0);
}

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
  for (const word of ['Status', 'summary', 'Worker', 'dev-web', 'finished', 'item', '#634', 'go', 'test', 'Project', 'State', 'Link', 'ready', 'PR', 'Checked', 'safety', 'Nested', 'Quoted', 'emphasis', 'const', 'answer', '42']) {
    ok('preserves word ' + word, out.includes(word));
  }
}

// Unclosed code block does not hang and preserves all lines
{
  const dom = renderMarkdown('Before\n' + BT + BT + BT + 'go\nfunc main() {\n  println("still here")\n}', el);
  eq('unclosed fence makes code block', findAll(dom, 'pre').length, 1);
  ok('unclosed fence keeps content', textOf(dom).includes('still here'));
}

// Thousands of lines and pathological unclosed markers finish quickly without hanging
{
  const t0 = Date.now();
  const manyLines = Array.from({ length: 4000 }, (_, i) => i % 5 === 0 ? '- item ' + i + ' with **bold**' : 'line ' + i + ' plain text').join('\n');
  const dom1 = renderMarkdown(manyLines, el);
  ok('4000 lines keeps last line', textOf(dom1).includes('line 3999'));

  const unclosedStars = '**word '.repeat(4000);
  const dom2 = renderMarkdown(unclosedStars, el);
  ok('unclosed stars preserves words', textOf(dom2).includes('word'));

  const unclosedTicks = (BT + 'tok ').repeat(4000);
  const dom3 = renderMarkdown(unclosedTicks, el);
  ok('unclosed ticks preserves words', textOf(dom3).includes('tok'));

  const unclosedBrackets = '[brk '.repeat(4000);
  const dom4 = renderMarkdown(unclosedBrackets, el);
  ok('unclosed brackets preserves words', textOf(dom4).includes('brk'));

  const deepQuote = '> '.repeat(120) + 'bottomquote';
  const dom5 = renderMarkdown(deepQuote, el);
  ok('deep quote preserves word', textOf(dom5).includes('bottomquote'));

  const deepList = Array.from({ length: 60 }, (_, i) => '  '.repeat(i) + '- level' + i).join('\n');
  const dom6 = renderMarkdown(deepList, el);
  ok('deep list preserves deepest item', textOf(dom6).includes('level59'));

  const elapsed = Date.now() - t0;
  ok('pathological inputs fast (' + elapsed + 'ms < 2000ms)', elapsed < 2000);
}
`)
}
