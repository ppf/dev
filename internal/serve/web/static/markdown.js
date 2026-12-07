'use strict';
// Safe Markdown parser and DOM renderer for Manager messages: builds elements only through the page's el() helper
// and text nodes, never HTML strings, and allows only http/https links.

const MD_MAX_BLOCK_DEPTH = 16;
const MD_MAX_INLINE_DEPTH = 12;
const MD_COLON = ':';
const MD_SLASHES = '/' + '/';
const MD_ESCAPABLE = new Set('\\`*_{}[]()#+-.!|~<>');

function mdSafeHref(raw) {
  if (typeof raw !== 'string' || !raw || /[\s\x00-\x1f\x7f]/.test(raw)) return '';
  const cut = raw.indexOf(MD_COLON);
  if (cut <= 0) return '';
  const scheme = raw.slice(0, cut).toLowerCase();
  if (scheme !== 'http' && scheme !== 'https') return '';
  if (raw.slice(cut + 1, cut + 3) !== MD_SLASHES || raw[cut + 3] === '/') return '';
  try {
    const u = new URL(raw);
    if (u.protocol !== scheme + MD_COLON || !u.hostname) return '';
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
  return !!ch && /[A-Za-z0-9]/.test(ch);
}

function mdIsSpace(ch) {
  return !ch || /\s/.test(ch);
}

function mdFindClosingCode(text, start, ticks) {
  for (let i = start; i < text.length; i++) {
    if (text[i] !== '`') continue;
    let run = 0;
    while (i + run < text.length && text[i + run] === '`') run++;
    if (run === ticks) return i;
    i += run - 1;
  }
  return -1;
}

function mdFindClosingBracket(text, openPos) {
  let depth = 0;
  for (let i = openPos; i < text.length; i++) {
    const ch = text[i];
    if (ch === '\\' && i + 1 < text.length) { i++; continue; }
    if (ch === '`') {
      let run = 0;
      while (i + run < text.length && text[i + run] === '`') run++;
      const end = mdFindClosingCode(text, i + run, run);
      i = end >= 0 ? end + run - 1 : i + run - 1;
      continue;
    }
    if (ch === '[') depth++;
    else if (ch === ']') {
      depth--;
      if (depth === 0) return i;
    }
  }
  return -1;
}

function mdFindClosingParen(text, openPos) {
  let depth = 0;
  for (let i = openPos; i < text.length; i++) {
    const ch = text[i];
    if (ch === '\\' && i + 1 < text.length) { i++; continue; }
    if (ch === '(') depth++;
    else if (ch === ')') {
      depth--;
      if (depth === 0) return i;
    }
  }
  return -1;
}

// mdExtractLinkDest pulls the URL out of "(url)" or '(url "title")' without decoding entities or evaluating markdown.
function mdExtractLinkDest(rawInner) {
  const s = rawInner.trim();
  if (!s) return '';
  if (s[0] === '<') {
    const end = s.indexOf('>');
    return end > 1 ? s.slice(1, end) : '';
  }
  const sp = s.search(/\s/);
  if (sp < 0) return s;
  const rest = s.slice(sp).trim();
  // Allow an optional quoted title after whitespace; reject unquoted trailing junk.
  if ((rest[0] === '"' && rest.endsWith('"') && rest.length >= 2) ||
      (rest[0] === "'" && rest.endsWith("'") && rest.length >= 2)) {
    return s.slice(0, sp);
  }
  return '';
}

function mdFindClosingDelim(text, start, delim) {
  const isUnder = delim[0] === '_';
  const len = delim.length;
  for (let i = start; i <= text.length - len; i++) {
    const ch = text[i];
    if (ch === '\\' && i + 1 < text.length) { i++; continue; }
    if (ch === '`') {
      let run = 0;
      while (i + run < text.length && text[i + run] === '`') run++;
      const end = mdFindClosingCode(text, i + run, run);
      i = end >= 0 ? end + run - 1 : i + run - 1;
      continue;
    }
    if (text.startsWith(delim, i)) {
      if (i > start && !mdIsSpace(text[i - 1])) {
        if (isUnder && mdIsAlnum(text[i + len])) continue;
        // Avoid matching a longer run when looking for a single * or _
        if (len === 1 && text[i + 1] === delim[0]) {
          while (i + 1 < text.length && text[i + 1] === delim[0]) i++;
          continue;
        }
        return i;
      }
    }
  }
  return -1;
}

function mdTrimBareUrl(raw) {
  let s = raw;
  while (s.length > 0) {
    const last = s[s.length - 1];
    if ('.,;:!?'.includes(last)) {
      s = s.slice(0, -1);
      continue;
    }
    if (last === ')' && (s.split('(').length - 1) < (s.split(')').length - 1)) {
      s = s.slice(0, -1);
      continue;
    }
    if (last === ']' && (s.split('[').length - 1) < (s.split(']').length - 1)) {
      s = s.slice(0, -1);
      continue;
    }
    break;
  }
  return s;
}

function parseInline(text, depth = 0, inLink = false) {
  if (!text) return [];
  if (depth >= MD_MAX_INLINE_DEPTH) return [{ type: 'text', text }];
  const out = [];
  let buf = '';
  const flush = () => { if (buf) { out.push({ type: 'text', text: buf }); buf = ''; } };
  const noCloseTick = new Set();
  const noCloseDelim = new Set();
  let noCloseBracket = false;

  for (let i = 0; i < text.length;) {
    const ch = text[i];

    if (ch === '\n') {
      flush();
      out.push({ type: 'br' });
      i++;
      continue;
    }

    if (ch === '\\' && i + 1 < text.length && MD_ESCAPABLE.has(text[i + 1])) {
      buf += text[i + 1];
      i += 2;
      continue;
    }

    if (ch === '`') {
      let run = 0;
      while (i + run < text.length && text[i + run] === '`') run++;
      if (!noCloseTick.has(run)) {
        const end = mdFindClosingCode(text, i + run, run);
        if (end >= 0) {
          let code = text.slice(i + run, end);
          if (code.length >= 2 && code[0] === ' ' && code[code.length - 1] === ' ' && /[^ ]/.test(code)) {
            code = code.slice(1, -1);
          }
          flush();
          out.push({ type: 'code', text: code });
          i = end + run;
          continue;
        }
        noCloseTick.add(run);
      }
      buf += text.slice(i, i + run);
      i += run;
      continue;
    }

    // Images are never rendered as <img> (no network requests); keep verbatim as plain text.
    if (ch === '!' && text[i + 1] === '[') {
      const closeBracket = mdFindClosingBracket(text, i + 1);
      if (closeBracket >= 0 && text[closeBracket + 1] === '(') {
        const closeParen = mdFindClosingParen(text, closeBracket + 1);
        if (closeParen >= 0) {
          buf += text.slice(i, closeParen + 1);
          i = closeParen + 1;
          continue;
        }
      }
      buf += '![';
      i += 2;
      continue;
    }

    if (ch === '[' && !inLink && !noCloseBracket) {
      const closeBracket = mdFindClosingBracket(text, i);
      if (closeBracket < 0) {
        noCloseBracket = true;
      } else if (text[closeBracket + 1] === '(') {
        const closeParen = mdFindClosingParen(text, closeBracket + 1);
        if (closeParen >= 0) {
          const labelRaw = text.slice(i + 1, closeBracket);
          const destRaw = text.slice(closeBracket + 2, closeParen);
          const href = mdSafeHref(mdExtractLinkDest(destRaw));
          if (href) {
            flush();
            const kids = labelRaw ? parseInline(labelRaw, depth + 1, true) : [{ type: 'text', text: href }];
            out.push({ type: 'link', href, inlines: kids });
          } else {
            // Rejected URL stays verbatim plain text so markdown inside its address is never parsed.
            buf += text.slice(i, closeParen + 1);
          }
          i = closeParen + 1;
          continue;
        }
      }
    }

    if (ch === '<' && !inLink) {
      const close = text.indexOf('>', i + 1);
      if (close > i + 1) {
        const candidate = text.slice(i + 1, close);
        const href = mdSafeHref(candidate);
        if (href) {
          flush();
          out.push({ type: 'link', href, inlines: [{ type: 'text', text: href }] });
          i = close + 1;
          continue;
        }
      }
    }

    if (!inLink && (ch === 'h' || ch === 'H') && (i === 0 || /[\s([]/.test(text[i - 1])) && mdStartsWithScheme(text, i)) {
      let end = i;
      while (end < text.length && !/[\s<>"']/.test(text[end])) end++;
      const candidate = mdTrimBareUrl(text.slice(i, end));
      const href = mdSafeHref(candidate);
      if (href) {
        flush();
        out.push({ type: 'link', href, inlines: [{ type: 'text', text: href }] });
        i += candidate.length;
        continue;
      }
    }

    if (ch === '*' || ch === '_' || ch === '~') {
      let delim = '';
      if (ch === '~') {
        if (text[i + 1] === '~') delim = '~~';
      } else {
        if (text.startsWith(ch + ch + ch, i)) delim = ch + ch + ch;
        else if (text.startsWith(ch + ch, i)) delim = ch + ch;
        else delim = ch;
      }
      const underOk = ch !== '_' || !mdIsAlnum(text[i - 1]);
      if (delim && underOk && !noCloseDelim.has(delim) && !mdIsSpace(text[i + delim.length])) {
        const end = mdFindClosingDelim(text, i + delim.length, delim);
        if (end > i + delim.length) {
          const inner = parseInline(text.slice(i + delim.length, end), depth + 1, inLink);
          flush();
          if (delim.length === 3) {
            out.push({ type: 'strong', inlines: [{ type: 'em', inlines: inner }] });
          } else if (delim === '~~') {
            out.push({ type: 'del', inlines: inner });
          } else if (delim.length === 2) {
            out.push({ type: 'strong', inlines: inner });
          } else {
            out.push({ type: 'em', inlines: inner });
          }
          i = end + delim.length;
          continue;
        }
        if (end < 0) noCloseDelim.add(delim);
      }
    }

    buf += ch;
    i++;
  }

  flush();
  return out;
}

function mdSplitTableRow(line) {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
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
      let run = 0;
      while (i + run < s.length && s[i + run] === '`') run++;
      const end = mdFindClosingCode(s, i + run, run);
      if (end >= 0) {
        cur += s.slice(i, end + run);
        i = end + run - 1;
        continue;
      }
      cur += s.slice(i, i + run);
      i += run - 1;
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
  const m = line.match(/^ {0,3}(`{3,}|~{3,})(.*)$/);
  if (!m) return null;
  const marker = m[1];
  const info = m[2].trim();
  if (marker[0] === '`' && info.includes('`')) return null;
  return { ch: marker[0], len: marker.length, lang: info.split(/\s+/)[0] || '' };
}

function mdIsHr(line) {
  return /^ {0,3}(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$/.test(line);
}

function mdHeading(line) {
  const m = line.match(/^ {0,3}(#{1,6})[ \t]+(.+?)[ \t]*(?:[ \t]+#+[ \t]*)?$/);
  return m ? { level: m[1].length, text: m[2] } : null;
}

function mdListMatch(line) {
  const u = line.match(/^( *)([-*+])[ \t]+(.*)$/);
  if (u) return { indent: u[1].length, ordered: false, start: 1, contentIndent: u[1].length + 2, text: u[3] };
  const o = line.match(/^( *)(\d{1,9})([.)])[ \t]+(.*)$/);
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
        const close = lines[i].match(/^ {0,3}(`{3,}|~{3,})[ \t]*$/);
        if (close && close[1][0] === fence.ch && close[1].length >= fence.len) { i++; break; }
        codeLines.push(lines[i]);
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
        while (i < lines.length && !/^\s*$/.test(lines[i]) && lines[i].includes('|') && !mdFenceOpen(lines[i]) && !mdHeading(lines[i]) && !mdIsHr(lines[i]) && !/^ {0,3}>/.test(lines[i])) {
          const rawCells = mdSplitTableRow(lines[i]);
          while (rawCells.length < align.length) rawCells.push('');
          rows.push(rawCells.map(c => parseInline(c)));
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
      const start = listFirst.start;
      const items = [];
      while (i < lines.length) {
        const m = mdListMatch(lines[i]);
        if (!m || m.indent !== baseIndent || m.ordered !== ordered) break;
        const itemLines = [m.text];
        const contentIndent = m.contentIndent;
        i++;
        while (i < lines.length) {
          if (/^\s*$/.test(lines[i])) {
            let k = i + 1;
            while (k < lines.length && /^\s*$/.test(lines[k])) k++;
            if (k >= lines.length) break;
            const nextSpaces = lines[k].match(/^ */)[0].length;
            if (nextSpaces > baseIndent) {
              itemLines.push('');
              i++;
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
            const strip = Math.min(spaces, contentIndent);
            itemLines.push(lines[i].slice(strip));
            i++;
            continue;
          }
          if (mdIsBlockStart(lines, i)) break;
          itemLines.push(lines[i]);
          i++;
        }
        items.push(parseBlocks(itemLines, depth + 1));
      }
      blocks.push({ type: 'list', ordered, start, items });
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
  return parseBlocks(normalized.split('\n'), 0);
}

function mdPlainText(inlines) {
  let out = '';
  for (const n of inlines) {
    if (n.type === 'text' || n.type === 'code') out += n.text;
    else if (n.type === 'br') out += '\n';
    else if (n.inlines) out += mdPlainText(n.inlines);
  }
  return out;
}

function renderInlines(inlines, el) {
  const out = [];
  for (const n of inlines) {
    if (n.type === 'text') out.push(n.text);
    else if (n.type === 'br') out.push('\n', el('br', null));
    else if (n.type === 'code') out.push(el('code', { class: 'md-inline-code' }, n.text));
    else if (n.type === 'strong') out.push(el('strong', null, renderInlines(n.inlines, el)));
    else if (n.type === 'em') out.push(el('em', null, renderInlines(n.inlines, el)));
    else if (n.type === 'del') out.push(el('del', null, renderInlines(n.inlines, el)));
    else if (n.type === 'link') {
      const attrs = { href: n.href, target: '_blank', rel: 'noopener noreferrer' };
      const label = mdPlainText(n.inlines).trim();
      if (label !== n.href) attrs.title = n.href;
      out.push(el('a', attrs, renderInlines(n.inlines, el)));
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
      const attrs = b.ordered && b.start !== 1 ? { start: String(b.start) } : null;
      return el(b.ordered ? 'ol' : 'ul', attrs, b.items.map(itemBlocks =>
        el('li', null, renderBlocks(itemBlocks, el))
      ));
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
