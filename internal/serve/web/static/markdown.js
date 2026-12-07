'use strict';
// Safe Markdown parser and DOM renderer for Manager messages: builds elements only through the page's el() helper
// and text nodes, never HTML strings, and allows only http/https links. Every scan must stay linear in the text's length.

const MD_MAX_CHARS = 100000; // a longer message is shown as plain text
const MD_MAX_BLOCK_DEPTH = 16;
const MD_MAX_INLINE_DEPTH = 12;
const MD_COLON = ':';
const MD_SLASHES = '/' + '/';
const MD_ESCAPABLE = new Set('\\`*_{}[]()#+-.!|~<>');
// A plain host: no user:pass@, percent signs or look-alike letters.
const MD_HOST = /^(?:[a-z0-9._-]+|\[[0-9a-f:.]+\])(?::\d+)?$/i;

function mdSafeHref(raw) {
  // \p{C}: control, zero-width and text-direction characters
  if (!mdStartsWithScheme(raw, 0) || /[\s\p{C}]/u.test(raw)) return '';
  if (!MD_HOST.test(raw.split(/[/?#]/, 3)[2])) return '';
  try {
    new URL(raw);
    return raw;
  } catch {
    return '';
  }
}

function mdStartsWithScheme(text, pos) {
  const head = text.slice(pos, pos + 8).toLowerCase();
  return head.startsWith('http' + MD_COLON + MD_SLASHES) || head.startsWith('https' + MD_COLON + MD_SLASHES);
}

function mdIsAlnum(ch) {
  return !!ch && /[\p{L}\p{N}]/u.test(ch);
}

function mdIsSpace(ch) {
  return !ch || /\s/.test(ch);
}

// mdCodeEnds maps the start of each backtick run to the start of the next run of the same length.
function mdCodeEnds(text) {
  const ends = new Map();
  const open = new Map();
  for (const m of text.matchAll(/`+/g)) {
    const len = m[0].length;
    if (open.has(len)) ends.set(open.get(len), m.index);
    open.set(len, m.index);
  }
  return ends;
}

function mdTickRun(text, i) {
  let run = 0;
  while (text[i + run] === '`') run++;
  return run;
}

// mdSkipCode returns the last position of the code span (or of the unclosed backticks) at i.
function mdSkipCode(text, i, codeEnds) {
  const run = mdTickRun(text, i);
  return (codeEnds.get(i) ?? i) + run - 1;
}

// mdPairs maps each opening bracket to its closing one; brackets in code spans don't count when codeEnds is given.
function mdPairs(text, open, close, codeEnds) {
  const pairs = new Map();
  const stack = [];
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (ch === '\\') i++;
    else if (ch === '`' && codeEnds) i = mdSkipCode(text, i, codeEnds);
    else if (ch === open) stack.push(i);
    else if (ch === close && stack.length) pairs.set(stack.pop(), i);
  }
  return pairs;
}

// mdMarks reads the run of *, _ or ~ at i. Flanking is CommonMark's; on top of it the marks in globs, paths, names and sums
// (cmd/*.go, dev-*, 5*3*2, __init__.py) stay text. nested: right after an opening mark; afterMark: after formatted text and a slash, as in *yes*/*no*.
function mdMarks(text, i, nested, afterMark) {
  const ch = text[i];
  let end = i + 1;
  while (text[end] === ch) end++;
  const len = end - i;
  // Whole code points, so an emoji counts as a symbol
  const prev = /[\ud800-\udbff][\udc00-\udfff]$/.exec(text.slice(Math.max(0, i - 2), i))?.[0] || text[i - 1] || '';
  const next = end < text.length ? String.fromCodePoint(text.codePointAt(end)) : '';
  const punct = c => /[\p{P}\p{S}]/u.test(c);
  const left = !mdIsSpace(next) && (!punct(next) || mdIsSpace(prev) || punct(prev));
  const right = !mdIsSpace(prev) && (!punct(prev) || mdIsSpace(next) || punct(next));
  const m = {
    type: 'marks', ch, len, count: len, end, pos: i, depth: 0,
    both: left && right,
    slashBefore: prev === '/',
    slashAfter: next === '/',
    inWord: ch === '*' && mdIsAlnum(prev), // closes in the same word: fo**ob**ar, not x**n + y**m
  };
  if (ch === '~') {
    m.opens = len === 2 && !mdIsSpace(next);
    m.closes = len > 1 && !mdIsSpace(prev);
    return m;
  }
  m.opens = left && len < 4 && (ch === '*' || !right || punct(prev));
  m.closes = right && (ch === '*' || !left || punct(next)) && !(prev === '/' && next === '/');
  if (ch === '*' && len > 1) {
    if (prev === '`') m.closes = true; // a word's ending after bold code
    if (mdIsAlnum(prev) || /[)\]]/.test(prev)) m.opens &&= !/\p{N}/u.test(prev + next);
    else if (prev === '/') m.opens &&= /[\p{L}\p{N}`_["'(]/u.test(next);
    return m;
  }
  if (!nested && (mdIsAlnum(prev) || /[._*-]/.test(prev) || (prev === '/' && !afterMark))) m.opens = false;
  if (len === 1 && /[/.,;:!?)-]/.test(next)) m.opens = false;
  if (mdIsAlnum(next) || (next === '.' && mdIsAlnum(text[end + 1]))) m.closes = false;
  return m;
}

function mdMarksFit(open, close) {
  if (open.ch !== close.ch) return false;
  if (open.len === 2 && close.len === 1) return false; // **delete build/* files** stays bold
  if (close.slashBefore && (open.slashBefore || open.slashAfter)) return false;
  if (open.slashAfter && close.slashAfter) return false;
  // CommonMark's rule of three: *foo**bar* is one span
  return open.ch === '~' || !(open.both || close.both) || (open.len + close.len) % 3 !== 0 || open.len % 3 === 0;
}

// mdSettle turns the marks left without a partner into text and joins neighbouring texts.
function mdSettle(nodes) {
  const out = [];
  for (const n of nodes) {
    const text = n.type === 'marks' ? n.ch.repeat(n.count) : n.type === 'text' ? n.text : null;
    if (text === null) out.push(n);
    else if (out.at(-1)?.type === 'text') out.at(-1).text += text;
    else if (text) out.push({ type: 'text', text });
  }
  return out;
}

// mdFindOpen finds the nearest open marks that fit close: { at, depth }, at -1 for none. floor: up to where a search for such marks found none.
function mdFindOpen(close, stack, floor, lastSpace) {
  const key = [close.ch, close.both, close.len === 1, close.len % 3, close.slashBefore, close.slashAfter].join();
  const low = floor.get(key) ?? -1;
  let depth = 0;
  for (let at = stack.length - 1; at >= 0 && stack[at].pos > low; at--) {
    const open = stack[at];
    depth = Math.max(depth, open.depth);
    if (depth >= MD_MAX_INLINE_DEPTH) break;
    if (mdMarksFit(open, close) && !(open.inWord && lastSpace > open.pos)) return { at, depth };
  }
  floor.set(key, stack.at(-1)?.pos ?? -1);
  return { at: -1, depth };
}

// mdCloseMarks pairs close with the nearest open marks that fit, as CommonMark does.
function mdCloseMarks(close, out, stack, floor, lastSpace) {
  while (close.count > (close.ch === '~' ? 1 : 0)) {
    const { at, depth } = mdFindOpen(close, stack, floor, lastSpace);
    if (at < 0) return;
    const open = stack[at];
    const size = Math.min(open.count, close.count, 2);
    const inlines = mdSettle(out.splice(open.index + 1));
    out.push({ type: close.ch === '~' ? 'del' : size === 2 ? 'strong' : 'em', inlines });
    open.count -= size;
    close.count -= size;
    stack.length = open.count ? at + 1 : at;
    if (stack.length) stack.at(-1).depth = Math.max(stack.at(-1).depth, depth + 1);
  }
}

function mdTrimBareUrl(raw) {
  const extra = { ')': 0, ']': 0 }; // closing brackets without an opening one
  for (const ch of raw) {
    if (ch === '(') extra[')']--;
    else if (ch === '[') extra[']']--;
    else if (ch in extra) extra[ch]++;
  }
  let end = raw.length;
  for (; end > 0; end--) {
    const last = raw[end - 1];
    if (extra[last] > 0) extra[last]--;
    else if (!'.,;:!?'.includes(last)) break;
  }
  return raw.slice(0, end);
}

function parseInline(text, inLink = false) {
  const out = [];
  let buf = '';
  const flush = () => { if (buf) { out.push({ type: 'text', text: buf }); buf = ''; } };
  const codeEnds = mdCodeEnds(text);
  const brackets = mdPairs(text, '[', ']', codeEnds);
  const parens = mdPairs(text, '(', ')');
  const stack = [];
  const floor = new Map();
  let markEnd = -1; // where the last formatted text ended
  let lastSpace = -1;

  for (let i = 0; i < text.length;) {
    const ch = text[i];

    if (ch === '\\' && i + 1 < text.length && MD_ESCAPABLE.has(text[i + 1])) {
      buf += text[i + 1];
      i += 2;
      continue;
    }

    if (ch === '`') {
      const run = mdTickRun(text, i);
      const end = codeEnds.get(i);
      if (end === undefined) {
        buf += text.slice(i, i + run);
        i += run;
        continue;
      }
      let code = text.slice(i + run, end);
      if (code.length >= 2 && code[0] === ' ' && code[code.length - 1] === ' ' && /[^ ]/.test(code)) {
        code = code.slice(1, -1);
      }
      flush();
      out.push({ type: 'code', text: code });
      i = end + run;
      continue;
    }

    // Images are never rendered as <img> (no network requests); keep verbatim as plain text.
    const image = ch === '!' && text[i + 1] === '[';
    if (image || (ch === '[' && !inLink)) {
      const open = image ? i + 1 : i;
      const closeBracket = brackets.get(open);
      const closeParen = closeBracket === undefined ? undefined : parens.get(closeBracket + 1);
      if (closeParen !== undefined) {
        const dest = text.slice(closeBracket + 2, closeParen);
        const href = image ? '' : mdSafeHref(dest.replace(/^<([^<>]*)>$/, '$1'));
        if (href) {
          flush();
          out.push({ type: 'link', href, inlines: parseInline(text.slice(open + 1, closeBracket), true) });
        } else if (image || !/\s/.test(dest)) {
          // Rejected URL stays verbatim plain text so markdown inside its address is never parsed.
          buf += text.slice(i, closeParen + 1);
        }
        if (href || image || !/\s/.test(dest)) {
          i = closeParen + 1;
          continue;
        }
      }
      if (image) {
        buf += '![';
        i += 2;
        continue;
      }
    }

    const angled = ch === '<';
    if (!inLink && (angled || ((ch === 'h' || ch === 'H') && (i === 0 || /[\s([*_~]/.test(text[i - 1])))) && mdStartsWithScheme(text, angled ? i + 1 : i)) {
      const start = angled ? i + 1 : i;
      let end = start;
      while (end < text.length && !/[\s<>"']/.test(text[end])) {
        if (angled || !/[*_~]/.test(text[end])) { end++; continue; }
        // The address ends where the formatting around it does
        const marks = mdMarks(text, end, false, false);
        if (marks.closes && mdFindOpen(marks, stack, floor, lastSpace).at >= 0) break;
        end = marks.end;
      }
      const candidate = angled ? text.slice(start, end) : mdTrimBareUrl(text.slice(start, end));
      const href = angled && text[end] !== '>' ? '' : mdSafeHref(candidate);
      if (href) {
        flush();
        out.push({ type: 'link', href, inlines: [{ type: 'text', text: href }] });
        i = angled ? end + 1 : start + candidate.length;
      } else {
        buf += text.slice(i, start + candidate.length);
        i = start + candidate.length;
      }
      continue;
    }

    if (ch === '*' || ch === '_' || ch === '~') {
      flush();
      const nested = stack.length > 0 && stack.at(-1).end === i;
      const marks = mdMarks(text, i, nested, markEnd === i - 1);
      if (marks.closes) mdCloseMarks(marks, out, stack, floor, lastSpace);
      i = marks.end;
      if (!marks.count) markEnd = i;
      marks.index = out.length;
      out.push(marks);
      if (marks.count && marks.opens) stack.push(marks);
      continue;
    }

    if (mdIsSpace(ch)) lastSpace = i;
    buf += ch;
    i++;
  }

  flush();
  return mdSettle(out);
}

function mdSplitTableRow(line) {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  const codeEnds = mdCodeEnds(s);
  const cells = [];
  let cur = '';
  for (let i = 0; i < s.length; i++) {
    const ch = s[i];
    if (ch === '\\' && i + 1 < s.length) {
      cur += s[i + 1] === '|' ? '|' : '\\' + s[i + 1];
      i++;
      continue;
    }
    if (ch === '`') {
      const last = mdSkipCode(s, i, codeEnds);
      cur += s.slice(i, last + 1).replaceAll('\\|', '|');
      i = last;
      continue;
    }
    if (ch === '|') {
      cells.push(cur.trim());
      cur = '';
      continue;
    }
    cur += ch;
  }
  cells.push(cur.trim());
  return cells;
}

function mdParseTableAlign(line) {
  if (!line || !line.includes('|')) return null;
  const cells = mdSplitTableRow(line);
  if (!cells.length) return null;
  const align = [];
  for (const c of cells) {
    if (!/^:?-{1,}:?$/.test(c)) return null;
    const left = c.startsWith(':');
    const right = c.endsWith(':');
    align.push(left && right ? 'center' : right ? 'right' : left ? 'left' : '');
  }
  return align;
}

function mdFenceOpen(line) {
  const m = line.match(/^( *)(`{3,}|~{3,})(.*)$/);
  if (!m) return null;
  const marker = m[2];
  const info = m[3].trim();
  if (marker[0] === '`' && info.includes('`')) return null;
  return { indent: m[1].length, ch: marker[0], len: marker.length, lang: info };
}

function mdFenceCloses(line, fence) {
  const m = line.match(/^( *)(`{3,}|~{3,})[ \t]*$/);
  return !!m && m[1].length <= fence.indent + 3 && m[2][0] === fence.ch && m[2].length >= fence.len;
}

// mdExpandTabs turns tab indents into spaces; a code block's own tabs, after the block's indent, stay.
function mdExpandTabs(lines) {
  let fence = null;
  return lines.map(line => {
    const ws = line.match(/^[ \t]*/)[0];
    const spaced = ws.replaceAll('\t', '    ') + line.slice(ws.length);
    if (fence) {
      if (mdFenceCloses(spaced, fence)) {
        fence = null;
        return spaced;
      }
      let cut = 0;
      for (let width = 0; cut < ws.length && width < fence.indent; cut++) width += ws[cut] === '\t' ? 4 : 1;
      return ws.slice(0, cut).replaceAll('\t', '    ') + line.slice(cut);
    }
    const lead = spaced.match(/^ *(?:(?:[-*+]|\d{1,4}[.)]) +)*/)[0].length;
    fence = mdFenceOpen(spaced.slice(lead));
    if (fence) fence.indent = lead;
    return spaced;
  });
}

function mdIsHr(line) {
  return /^ {0,3}(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$/.test(line);
}

function mdHeading(line) {
  const m = line.match(/^ {0,3}(#{1,6})[ \t]+(\S.*)$/);
  return m ? { level: m[1].length, text: m[2].trimEnd().replace(/[ \t]#+$/, '').trimEnd() } : null;
}

function mdListMatch(line) {
  const u = line.match(/^( *)([-*+])[ \t]+(.*)$/);
  if (u) return { indent: u[1].length, ordered: false, start: 1, contentIndent: u[1].length + 2, text: u[3] };
  const o = line.match(/^( *)(\d{1,4})([.)])[ \t]+(.*)$/);
  if (o) return { indent: o[1].length, ordered: true, start: parseInt(o[2], 10), contentIndent: o[1].length + o[2].length + 2, text: o[4] };
  return null;
}

function mdIsBlockStart(lines, i) {
  const line = lines[i];
  if (mdFenceOpen(line) || mdHeading(line) || mdIsHr(line) || /^ {0,3}>/.test(line) || mdListMatch(line)) return true;
  if (i + 1 < lines.length && line.includes('|')) {
    const align = mdParseTableAlign(lines[i + 1]);
    if (align && mdSplitTableRow(line).length === align.length) return true;
  }
  return false;
}

function parseBlocks(lines, depth = 0) {
  const blocks = [];
  for (let i = 0; i < lines.length;) {
    const line = lines[i];
    if (/^\s*$/.test(line)) { i++; continue; }

    const fence = mdFenceOpen(line);
    if (fence) {
      const codeLines = [];
      i++;
      while (i < lines.length) {
        if (mdFenceCloses(lines[i], fence)) { i++; break; }
        codeLines.push(lines[i].slice(Math.min(fence.indent, lines[i].match(/^ */)[0].length)));
        i++;
      }
      blocks.push({ type: 'code', lang: fence.lang, text: codeLines.join('\n') });
      continue;
    }

    const head = mdHeading(line);
    if (head) {
      blocks.push({ type: 'heading', level: head.level, inlines: parseInline(head.text) });
      i++;
      continue;
    }

    if (mdIsHr(line)) {
      blocks.push({ type: 'hr' });
      i++;
      continue;
    }

    if (/^ {0,3}>/.test(line)) {
      const qLines = [];
      while (i < lines.length && /^ {0,3}>/.test(lines[i])) {
        qLines.push(lines[i].replace(/^ {0,3}> ?/, ''));
        i++;
      }
      if (depth < MD_MAX_BLOCK_DEPTH) {
        blocks.push({ type: 'quote', blocks: parseBlocks(qLines, depth + 1) });
      } else {
        blocks.push({ type: 'paragraph', inlines: parseInline(qLines.join('\n')) });
      }
      continue;
    }

    if (i + 1 < lines.length && line.includes('|')) {
      const align = mdParseTableAlign(lines[i + 1]);
      const headCells = align ? mdSplitTableRow(line) : null;
      if (align && headCells.length === align.length) {
        const rows = [];
        i += 2;
        while (i < lines.length && !/^\s*$/.test(lines[i]) && lines[i].includes('|') && !mdFenceOpen(lines[i]) && !mdHeading(lines[i]) && !mdIsHr(lines[i]) && !/^ {0,3}>/.test(lines[i]) && !mdListMatch(lines[i])) {
          rows.push(mdSplitTableRow(lines[i]).map(c => parseInline(c)));
          i++;
        }
        blocks.push({ type: 'table', align, head: headCells.map(c => parseInline(c)), rows });
        continue;
      }
    }

    const listFirst = mdListMatch(line);
    if (listFirst && depth < MD_MAX_BLOCK_DEPTH) {
      const baseIndent = listFirst.indent;
      const ordered = listFirst.ordered;
      const items = [];
      while (i < lines.length) {
        const m = mdListMatch(lines[i]);
        if (!m || m.indent !== baseIndent || m.ordered !== ordered) break;
        const itemLines = [m.text];
        let strip = m.contentIndent;
        let fence = mdFenceOpen(m.text); // the lines of a code block all lose the same indent
        i++;
        while (i < lines.length) {
          if (/^\s*$/.test(lines[i])) {
            let k = i + 1;
            while (k < lines.length && /^\s*$/.test(lines[k])) k++;
            if (k >= lines.length) break;
            const nextSpaces = lines[k].match(/^ */)[0].length;
            if (nextSpaces > baseIndent) {
              for (; i < k; i++) itemLines.push('');
              continue;
            }
            const nextM = mdListMatch(lines[k]);
            if (nextM && nextM.indent === baseIndent && nextM.ordered === ordered) {
              i = k;
            }
            break;
          }
          const spaces = lines[i].match(/^ */)[0].length;
          if (spaces > baseIndent) {
            if (!fence) strip = Math.min(spaces, m.contentIndent);
            const inner = lines[i].slice(Math.min(spaces, strip));
            if (!fence) fence = mdFenceOpen(inner);
            else if (mdFenceCloses(inner, fence)) fence = null;
            itemLines.push(inner);
            i++;
            continue;
          }
          if (mdIsBlockStart(lines, i)) break;
          itemLines.push(lines[i]);
          i++;
        }
        items.push({ number: m.start, blocks: parseBlocks(itemLines, depth + 1) });
      }
      blocks.push({ type: 'list', ordered, items });
      continue;
    }

    const paraLines = [line];
    i++;
    while (i < lines.length && !/^\s*$/.test(lines[i]) && !mdIsBlockStart(lines, i)) {
      paraLines.push(lines[i]);
      i++;
    }
    blocks.push({ type: 'paragraph', inlines: parseInline(paraLines.join('\n')) });
  }
  return blocks;
}

function parseMarkdown(text) {
  if (text == null || text === '') return [];
  const normalized = String(text).replace(/\r\n?/g, '\n');
  if (normalized.length > MD_MAX_CHARS) return [{ type: 'paragraph', inlines: [{ type: 'text', text: normalized }] }];
  return parseBlocks(mdExpandTabs(normalized.split('\n')), 0);
}

function mdPlainText(inlines) {
  let out = '';
  for (const n of inlines) {
    if (n.type === 'text' || n.type === 'code') out += n.text;
    else if (n.inlines) out += mdPlainText(n.inlines);
  }
  return out;
}

// mdHiddenHost returns the link's host when the link's text looks like another address: a phone shows no title.
function mdHiddenHost(label, href) {
  if (label === href || !/\S[.:\u2024\u3002\uff0e\uff61]\S/.test(label)) return '';
  const host = new URL(href).host;
  const shown = label.toLowerCase().replace(/^https?:[/]{2}/, '');
  return shown.startsWith(host) && !/^[^/?#]/.test(shown.slice(host.length)) ? '' : host;
}

function renderInlines(inlines, el) {
  const out = [];
  for (const n of inlines) {
    if (n.type === 'text') out.push(n.text);
    else if (n.type === 'code') out.push(el('code', { class: 'md-inline-code' }, n.text));
    else if (n.type === 'strong') out.push(el('strong', null, renderInlines(n.inlines, el)));
    else if (n.type === 'em') out.push(el('em', null, renderInlines(n.inlines, el)));
    else if (n.type === 'del') out.push(el('del', null, renderInlines(n.inlines, el)));
    else if (n.type === 'link') {
      const attrs = { href: n.href, target: '_blank', rel: 'noopener noreferrer' };
      const label = mdPlainText(n.inlines).replace(/[\s\p{C}]+/gu, ' ').trim();
      if (label !== n.href) attrs.title = n.href;
      out.push(el('a', attrs, label ? renderInlines(n.inlines, el) : n.href));
      const host = mdHiddenHost(label, n.href);
      if (host) out.push(' (' + host + ')');
    }
  }
  return out;
}

function renderBlocks(blocks, el) {
  return blocks.map(b => {
    if (b.type === 'paragraph') return el('p', null, renderInlines(b.inlines, el));
    if (b.type === 'heading') return el('h' + b.level, null, renderInlines(b.inlines, el));
    if (b.type === 'hr') return el('hr', null);
    if (b.type === 'quote') return el('blockquote', null, renderBlocks(b.blocks, el));
    if (b.type === 'code') {
      return el('div', { class: 'md-code-wrap' },
        b.lang && el('div', { class: 'md-code-lang' }, b.lang),
        el('pre', null, el('code', null, b.text))
      );
    }
    if (b.type === 'list') {
      // Numbers stay as written (4, 5, 9); only a repeated one (1, 1, 1) counts on.
      let count = 0;
      return el(b.ordered ? 'ol' : 'ul', b.items.some(item => item.number > 99) ? { class: 'md-wide-numbers' } : null, b.items.map((item, idx) => {
        const counted = !b.ordered || item.number === count + 1 || (idx > 0 && item.number === b.items[idx - 1].number);
        count = counted ? count + 1 : item.number;
        return el('li', counted ? null : { value: String(item.number) }, renderBlocks(item.blocks, el));
      }));
    }
    if (b.type === 'table') {
      const alignClass = idx => b.align[idx] ? { class: 'md-align-' + b.align[idx] } : null;
      return el('div', { class: 'md-table-wrap' },
        el('table', null,
          el('thead', null, el('tr', null, b.head.map((c, idx) => el('th', alignClass(idx), renderInlines(c, el))))),
          b.rows.length > 0 && el('tbody', null, b.rows.map(r =>
            el('tr', null, r.map((c, idx) => el('td', alignClass(idx), renderInlines(c, el))))
          ))
        )
      );
    }
    return '';
  });
}

function renderMarkdown(text, el) {
  return renderBlocks(parseMarkdown(text), el);
}
