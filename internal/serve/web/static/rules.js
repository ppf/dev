// The "Reguły" view of /manager: the decision rules as dev rules lists them and dev rules show prints them. Its one
// write withdraws an approval, on a device that may rate. It uses manager.js's el, byId, api, pad2, copyButton and
// mayRate; a rule's text reaches the page as text nodes only.
(() => {
  const STATES = {
    waiting: ['Czeka na zgodę', ' wait'],
    active: ['Aktywna', ' ok'],
    changed: ['Zmieniona po zgodzie', ' wait'],
    withdrawn: ['Wycofana', ''],
    paused: ['Wstrzymana', ''],
    deleted: ['Usunięta', ''],
    invalid: ['Błędna', ' hot'],
  };
  const TYPES = { local_check: 'sprawdzenie lokalne', work_order: 'zlecenie pracy', draft: 'szkic tekstu' };
  const DIRECTIONS = { narrow: 'zawężenie', broaden: 'poszerzenie' };
  const ALL_SCOPE = '_all';
  const APPROVE_ONLY = 'Agenci i ta strona nie mogą dać zgody.';

  // project is the filter asked for, shown the one view.data was read with; failed is why the last read gave no list
  // said is what the last withdrawal from this page came to: { id, how }, how one of ok, moved (the rule was no longer
  // what the page showed) or unknown (no answer, or an error after which the record may be written)
  const view = { project: '', shown: '', open: new Set(), data: null, failed: '', asked: 0, said: null };
  let lead, select, error, list; // the view's own nodes, once built

  const stateOf = r => STATES[r.state] || [r.state, ''];
  const projectName = r => r.scope === ALL_SCOPE ? 'wszystkie projekty' : r.scope;
  const typeName = r => (TYPES[r.type] || r.type || 'brak') + (r.type === 'work_order' && r.pick === 'recommended' ? ', wybiera opcję polecaną' : '');
  const via = v => v === 'cli' ? 'w terminalu' : v === 'web' ? 'z tej strony' : v ? 'przez ' + v : '';
  const keyOf = r => `${r.scope}/${r.number}/${r.name || ''}`;
  const idOf = r => `${r.scope}/${r.number}`;
  function when(iso) {
    const d = new Date(iso);
    return `${pad2(d.getDate())}.${pad2(d.getMonth() + 1)}.${d.getFullYear()} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  }
  const whenVia = (iso, v) => [when(iso), via(v)].filter(Boolean).join(', ');

  function build() {
    lead = el('p', { class: 'rl-lead' });
    select = el('select', { id: 'rules-project', onchange: () => { view.project = select.value; view.said = null; load(); } });
    error = el('p', { class: 'banner err', role: 'alert' });
    error.hidden = true;
    list = el('div');
    byId('rules-pane').append(el('div', { class: 'rl-lane' },
      el('h1', null, 'Reguły'),
      lead,
      el('div', { class: 'rl-toolbar' }, el('label', { for: 'rules-project' }, 'Projekt'), select),
      error,
      list));
  }

  async function load() {
    const asked = ++view.asked;
    let res = null;
    try {
      res = await api('GET', '/v1/manager/rules' + (view.project ? '?project=' + encodeURIComponent(view.project) : ''));
    } catch {} // no answer: res stays null
    if (asked !== view.asked) return;
    const denied = res?.status === 401 || res?.status === 403;
    if (denied) {
      ui.paired = false;
      renderHeader();
      // A device that may not read the rules keeps none of those it read before
      Object.assign(view, { project: '', shown: '', data: null });
      view.open.clear();
      select.replaceChildren();
    }
    view.failed = !res ? 'Mac nie odpowiada, więc nie odczytałem reguł.'
      : denied ? 'To urządzenie nie ma prawa czytać reguł: sparuj je ponownie.'
      : !res.ok || !Array.isArray(res.data?.rules) || !Array.isArray(res.data.projects) ? 'Nie udało się odczytać reguł. Sprawdź w terminalu: dev rules' : '';
    if (view.failed) view.project = view.shown; // the list kept below is that filter's
    else [view.data, view.shown] = [res.data, view.project];
    render();
  }

  function render() {
    const data = view.data;
    lead.textContent = mayRate() ? 'Tu czytasz reguły decyzji i wycofujesz zgodę. Zgodę dajesz tylko w terminalu: agenci i ta strona nie mogą jej dać.'
      : 'Tu czytasz reguły decyzji. Zgodę dajesz i wycofujesz tylko w terminalu: agenci i ta strona nie mogą tego zrobić.';
    // A list that can't be read is said so, and never drawn as an empty one
    // A rule that left the list can't say inside itself that nothing was withdrawn
    const lost = !view.failed && view.said?.how === 'moved' && !data.rules.some(r => idOf(r) === view.said.id);
    error.textContent = view.failed ? view.failed + (data?.rules.length ? ' Poniżej ostatnia odczytana lista.' : '')
      : lost ? 'Reguły, której zgodę chciałeś wycofać, nie ma już na liście, więc niczego nie zapisałem.'
      : data.damaged ? 'Zapisu zgód nie da się odczytać. Reguły, których dotyczy, nie działają i są poniżej oznaczone jako błędne. Sprawdź w terminalu: dev rules' : '';
    error.hidden = !error.textContent;
    if (!data) return list.replaceChildren();

    const projects = [...new Set([...data.projects, view.project].filter(Boolean))];
    select.replaceChildren(el('option', { value: '' }, 'Wszystkie'),
      ...projects.map(p => el('option', { value: p }, p + ' (i reguły wszystkich projektów)')));
    select.value = view.project;

    if (!data.rules.length) {
      if (data.damaged || view.failed) return list.replaceChildren(); // the error stands alone: nobody knows that there are no rules
      return list.replaceChildren(el('div', { class: 'rl-empty' },
        el('p', null, 'Nie ma jeszcze żadnych reguł.'),
        el('p', null, 'Gdy manager albo boss zapisze regułę, pojawi się tutaj ze stanem „Czeka na zgodę”.')));
    }
    list.replaceChildren(
      el('div', { class: 'rl-cols', 'aria-hidden': 'true' }, ['Nr', 'Reguła', 'Projekt', 'Stan', 'Zgoda', ''].map(c => el('span', null, c))),
      el('ul', { class: 'rl-rules' }, data.rules.map(rule)));
  }

  function rule(r) {
    const key = keyOf(r);
    if (view.said?.id === idOf(r)) view.open.add(key); // what the withdrawal came to is said inside the rule
    const open = view.open.has(key);
    const [label, tone] = stateOf(r);
    const detail = el('div', { class: 'rl-detail' }, open && detailOf(r));
    detail.hidden = !open;
    const li = el('li', { class: 'rl-rule' + (open ? ' open' : '') });
    const row = el('button', {
      type: 'button',
      class: 'rl-row',
      'aria-expanded': String(open),
      onclick: () => {
        const now = !view.open.has(key);
        now ? view.open.add(key) : view.open.delete(key);
        li.classList.toggle('open', now);
        row.setAttribute('aria-expanded', String(now));
        detail.replaceChildren(...(now ? detailOf(r) : []));
        detail.hidden = !now;
      },
    },
    el('span', { class: 'rl-num' }, r.number || '–'),
    el('span', { class: 'rl-title' },
      el('span', { class: 'rl-name' }, r.name || 'Reguła bez nazwy'),
      el('span', { class: 'rl-sum' }, r.state === 'invalid' && r.reason ? 'Błędna: ' + r.reason : r.summary || '')),
    el('span', { class: 'rl-proj' }, projectName(r)),
    el('span', { class: 'rl-state' }, el('span', { class: 'rl-tag' + tone }, label)),
    el('span', { class: 'rl-when' }, r.approved_at ? when(r.approved_at) : 'brak'),
    el('span', { class: 'rl-chev', 'aria-hidden': 'true' }, '›'));
    li.append(row, detail);
    return li;
  }

  function stateNote(r) {
    switch (r.state) {
      case 'changed': return ['Tekst zmienił się po Twojej zgodzie. Reguła nie działa, dopóki nie zatwierdzisz nowego tekstu.', ' wait'];
      case 'paused': return [r.paused_by_kind ? 'Wstrzymana: rodzaj pytań tej reguły jest wyłączony.' : 'Wstrzymana: nie zgodziłeś się z decyzją podjętą według tej reguły.', ''];
      case 'deleted': return ['Plik tej reguły zniknął z dysku. Reguła nie działa.', ''];
      case 'invalid': return ['Reguła jest błędna i nie działa' + (r.reason ? ': ' + r.reason : '.'), ' hot'];
      // A rule can wait on something else than its own approval, such as its kind's
      case 'waiting': return r.reason ? ['Reguła nie działa: ' + r.reason, ' wait'] : null;
    }
    return null;
  }

  function notesOf(r) {
    const proposed = r.proposed && [`Czeka propozycja zmiany tej reguły (${DIRECTIONS[r.proposed] || r.proposed}). Ta strona nie pokazuje jej tekstu: zobaczysz go w terminalu przez dev rules show ${r.number}.`, ' wait'];
    return [stateNote(r), proposed].filter(Boolean);
  }

  function approvalOf(r) {
    if (!r.approved_at) return 'brak';
    const at = whenVia(r.approved_at, r.approved_via);
    if (r.state === 'changed') return at + '. Dotyczy poprzedniego tekstu.';
    if (r.state === 'active') return at + '. dev zapisuje czas i drogę zgody, nie nazwisko: dać ją możesz tylko Ty.';
    return at + '.';
  }

  function detailOf(r) {
    const facts = [
      ['Stan', stateOf(r)[0]],
      ['Projekt', projectName(r)],
      ['Typ', typeName(r)],
      ['Zgoda', approvalOf(r)],
      r.state === 'active' && ['Od zgody', 'Tekst bez zmian.'],
      r.withdrawn_at && ['Wycofana', whenVia(r.withdrawn_at, r.withdrawn_via) + '.'],
      r.paused_at && ['Wstrzymana', when(r.paused_at) + '.'],
      r.paused_reason && ['Powód', r.paused_reason],
    ].filter(Boolean);
    const heading = r.state === 'changed' ? 'Obecny tekst' : r.state === 'deleted' ? 'Ostatni zatwierdzony tekst' : 'Cały tekst';
    return [
      r.unseen && el('p', { class: 'banner warn' }, 'W regule są niewidoczne znaki. Pokazuję je jako kody, na przykład [U+202E].'),
      notesOf(r).map(([text, tone]) => el('p', { class: 'rl-note' + tone }, text)),
      el('dl', { class: 'rl-facts' }, facts.map(([k, v]) => [el('dt', null, k), el('dd', null, v)])),
      r.diff && [el('h2', null, 'Co zmieniło się od zgody'), diffOf(r.diff)],
      r.text && [el('h2', null, heading), r.state === 'invalid' ? el('pre', { class: 'rl-raw' }, r.text) : textOf(r.text)],
      actsOf(r),
    ].flat(Infinity).filter(Boolean);
  }

  function diffOf(diff) {
    const lines = diff.replace(/\n$/, '').split('\n');
    const heads = { '--- approved': '--- zatwierdzony', '+++ current': '+++ obecny' };
    return el('pre', { class: 'rl-diff', 'aria-label': 'Różnica między tekstem zatwierdzonym a obecnym' }, lines.map((line, i) => {
      const head = i < 2 && heads[line];
      const cls = head || line.startsWith('@@') || line.startsWith('\\') ? 'hd' : line[0] === '+' ? 'add' : line[0] === '-' ? 'del' : null;
      return el('span', cls && { class: cls }, head || line || ' ');
    }));
  }

  // textOf draws a rule's file as the page reads it: the name, the summary and the sections, without the frontmatter
  // that the facts above already tell. Lines stay as they are in the file.
  function textOf(text) {
    let lines = text.split('\n');
    const end = lines[0] === '---' ? lines.indexOf('---', 1) : -1;
    if (end > 0) lines = lines.slice(end + 1);
    const out = el('div', { class: 'rl-text' });
    let para = [];
    const flush = () => {
      if (para.length) out.append(el('p', null, para.join('\n')));
      para = [];
    };
    for (const line of lines) {
      if (line.startsWith('## ')) { flush(); out.append(el('h3', null, line.slice(3))); }
      else if (line.startsWith('# ')) { flush(); out.append(el('p', { class: 'rl-text-title' }, line.slice(2))); }
      else if (!line.trim()) flush();
      else para.push(line);
    }
    flush();
    return out;
  }

  function actsOf(r) {
    if (!r.number) return null;
    const approve = how => ['Zatwierdzisz' + how + ' tylko w terminalu: dev pokaże ' + (r.proposed ? 'proponowaną zmianę' : r.state === 'changed' ? 'tę samą różnicę' : 'cały tekst') +
      ' i poprosi o wpisanie „yes”. ' + APPROVE_ONLY, 'approve ' + r.number];
    // The scope goes into the command only when a shell reads it as one plain word
    const scope = /^[\w.-]+$/.test(r.scope) ? ' --scope ' + r.scope : '';
    const acts = {
      active: ['Zgodę wycofasz w terminalu. Reguła przestanie wtedy działać od razu i wróci dopiero po nowej zgodzie.', `withdraw ${r.number}${scope}`],
      changed: approve(''),
      waiting: !r.reason && approve(''), // with a reason it waits on something that approving it doesn't change
      withdrawn: approve(' ją znów'),
    }[r.state];
    const said = view.said?.id === idOf(r) && saidOf(r, view.said.how);
    if (!acts) return said ? el('div', { class: 'rl-acts' }, said) : null;
    const cmd = 'dev rules ' + acts[1];
    const copy = () => [
      el('p', { class: 'ro-line' }, acts[0]),
      el('div', { class: 'ro-cmd' }, el('code', { class: 'goto-code' }, cmd), copyButton(cmd, 'Kopiuj komendę', 'btn'))];
    const box = el('div', { class: 'rl-acts' }, said);
    if (r.state === 'active' && r.approved_sha256 && mayRate()) withdrawOf(r, box, copy);
    else box.append(...copy());
    return box;
  }

  // saidOf says what the withdrawal came to, over r as the list has it now; that list is an old one while view.failed
  function saidOf(r, how) {
    const note = (text, tone) => el('p', { class: 'rl-note' + tone, role: 'status' }, text);
    const gone = r.state === 'withdrawn' && r.withdrawn_at;
    if (how === 'moved') {
      return note(gone ? 'Zgoda była już wycofana, więc niczego nie zapisałem.'
        : 'Reguła zmieniła się, zanim wycofałeś zgodę, więc niczego nie zapisałem.' + (view.failed ? '' : ' Poniżej jej obecny stan.'), ' wait');
    }
    if (gone) return el('p', { class: 'rl-said', role: 'status' }, `Zgoda wycofana ${whenVia(r.withdrawn_at, r.withdrawn_via)}.`);
    if (how === 'ok') return null;
    return note(view.failed ? 'Nie wiem, czy zgoda została wycofana. Sprawdź stan reguły, gdy Mac odpowie, albo wycofaj zgodę w terminalu.'
      : r.state === 'active' ? 'Nie udało się wycofać zgody: reguła nadal działa. Spróbuj jeszcze raz albo zrób to w terminalu.'
      : 'Nie udało się wycofać zgody. Poniżej obecny stan reguły.', ' hot');
  }

  // withdrawOf puts into box the button that withdraws r's approval, after one confirmation. The request names the
  // rule as this page showed it: its scope, its number and the digest of its approved text.
  function withdrawOf(r, box, copy) {
    const kept = [...box.children];
    const start = () => box.replaceChildren(...kept,
      el('button', { type: 'button', class: 'btn danger', onclick: ask }, 'Wycofaj zgodę'));
    const failed = text => box.replaceChildren(...kept, el('p', { class: 'rl-note hot', role: 'alert' }, text), ...copy());
    function ask() {
      const yes = el('button', { type: 'button', class: 'btn danger', onclick: () => send(yes, no) }, 'Wycofaj');
      const no = el('button', { type: 'button', class: 'btn', onclick: start }, 'Zostaw');
      box.replaceChildren(...kept,
        el('p', { class: 'ro-line' }, 'Reguła przestanie działać od razu. Wróci dopiero po nowej zgodzie w terminalu.'),
        el('div', { class: 'ro-cmd' }, yes, no));
    }
    async function send(yes, no) {
      if (yes.disabled) return;
      yes.disabled = no.disabled = true;
      let res = null;
      try {
        res = await api('POST', '/v1/manager/rules/withdraw', { scope: r.scope, number: r.number, approved_sha256: r.approved_sha256 });
      } catch {} // no answer: res stays null
      // Only a refusal before the store is known to have written nothing; anything else is told by the list read anew
      if (res && res.status >= 400 && res.status < 500 && res.status !== 409) {
        return failed(res.status === 401 || res.status === 403 ? 'To urządzenie nie ma prawa wycofać zgody. Zrobisz to w terminalu.'
          : 'Nie udało się wycofać zgody i niczego nie zapisałem. Spróbuj jeszcze raz albo zrób to w terminalu.');
      }
      view.said = { id: idOf(r), how: res?.ok ? 'ok' : res?.status === 409 ? 'moved' : 'unknown' };
      // The list may not be read again at once: until then the rule is shown as the answer left it
      if (res?.ok) Object.assign(r, { state: 'withdrawn', withdrawn_at: new Date().toISOString(), withdrawn_via: 'web' });
      if (view.said.how !== 'unknown') delete r.approved_sha256;
      load();
    }
    start();
  }

  globalThis.showRules = () => {
    if (!list) build();
    view.said = null;
    load();
  };
})();
