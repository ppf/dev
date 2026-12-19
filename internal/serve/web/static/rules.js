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
  // sent is each withdrawal sent from this page, by scope, number and digest: { id, sha, name, how, at, earlier, seen }.
  // It has no how while it waits for its answer, and is not sent again then. Only how ok (at is the record's own time),
  // moved (the rule was no longer what the page showed), denied and refused are the server's word; unknown is any other
  // end: the record may be written, or still be on its way. earlier: the rule has had another approved text since.
  // seen: it was drawn in the open view, so the next visit or filter drops it
  const view = { project: '', shown: '', open: new Set(), data: null, failed: '', asked: 0, sent: new Map() };
  let lead, select, error, notice, list; // the view's own nodes, once built

  const stateOf = r => STATES[r.state] || [r.state, ''];
  const projectName = r => r.scope === ALL_SCOPE ? 'wszystkie projekty' : r.scope;
  const typeName = r => (TYPES[r.type] || r.type || 'brak') + (r.type === 'work_order' && r.pick === 'recommended' ? ', wybiera opcję polecaną' : '');
  const via = v => v === 'cli' ? 'w terminalu' : v === 'web' ? 'z tej strony' : v ? 'przez ' + v : '';
  const keyOf = r => `${r.scope}/${r.number}/${r.name || ''}`;
  const idOf = r => `${r.scope}/${r.number}`;
  const ended = () => [...view.sent.values()].filter(w => w.how);
  const see = w => { if (ui.view === 'rules') w.seen = true; };
  const dropSeen = id => view.sent.forEach((w, key) => { if (w.seen && (!id || w.id === id)) view.sent.delete(key); });
  function endsOf(r) {
    const own = [...view.sent.values()].filter(w => w.id === idOf(r));
    for (const w of own) if (r.approved_sha256 && r.approved_sha256 !== w.sha) w.earlier = true; // one on its way too
    return own.filter(w => w.how);
  }
  function when(iso) {
    const d = new Date(iso);
    return `${pad2(d.getDate())}.${pad2(d.getMonth() + 1)}.${d.getFullYear()} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  }
  const whenVia = (iso, v) => [when(iso), via(v)].filter(Boolean).join(', ');

  function build() {
    lead = el('p', { class: 'rl-lead' });
    select = el('select', { id: 'rules-project', onchange: () => { view.project = select.value; dropSeen(); load(); } });
    error = el('p', { class: 'banner err', role: 'alert' });
    error.hidden = true;
    notice = el('p', { class: 'banner warn', role: 'status' });
    notice.hidden = true;
    list = el('div');
    byId('rules-pane').append(el('div', { class: 'rl-lane' },
      el('h1', null, 'Reguły'),
      lead,
      el('div', { class: 'rl-toolbar' }, el('label', { for: 'rules-project' }, 'Projekt'), select),
      error,
      notice,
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
    error.textContent = view.failed ? view.failed + (data?.rules.length ? ' Poniżej ostatnia odczytana lista.' : '')
      : data.damaged ? 'Zapisu zgód nie da się odczytać. Reguły, których dotyczy, nie działają i są poniżej oznaczone jako błędne. Sprawdź w terminalu: dev rules' : '';
    error.hidden = !error.textContent;
    // A rule that is not on the list can't say inside itself what its withdrawal came to
    const unlisted = ended().filter(w => !data?.rules.some(r => idOf(r) === w.id));
    unlisted.forEach(see);
    notice.textContent = unlisted.map(w => `${w.name}: ${outcomeOf(w)}${view.failed ? '' : ' Nie ma jej teraz na tej liście.'}`).join(' ');
    notice.hidden = !notice.textContent;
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
    if (endsOf(r).length) view.open.add(key); // what the withdrawal came to is said inside the rule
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
        now ? view.open.add(key) : (view.open.delete(key), dropSeen(idOf(r))); // closing it dismisses what was said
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
    const ends = endsOf(r), said = ends.map(w => saidOf(r, w));
    ends.forEach(see);
    if (!acts) return said.length ? el('div', { class: 'rl-acts' }, said) : null;
    const cmd = 'dev rules ' + acts[1];
    const copy = () => [
      el('p', { class: 'ro-line' }, acts[0]),
      el('div', { class: 'ro-cmd' }, el('code', { class: 'goto-code' }, cmd), copyButton(cmd, 'Kopiuj komendę', 'btn'))];
    const box = el('div', { class: 'rl-acts' }, said);
    if (r.state === 'active' && r.approved_sha256 && mayRate() && !ends.some(w => w.how === 'denied' || (w.how === 'refused' && !w.earlier))) withdrawOf(r, box);
    else box.append(...copy());
    return box;
  }

  // outcomeOf says what a withdrawal came to, and no more than the server's answer told
  function outcomeOf({ how, at, earlier }) {
    return (earlier ? 'Dotyczy wcześniejszego tekstu tej reguły. ' : '') + {
      ok: `Zgoda wycofana ${whenVia(at, 'web')}.`,
      moved: 'Reguła nie jest już aktywna z tekstem, który widziałeś, więc tym razem niczego nie zapisałem.',
      denied: 'To urządzenie nie ma prawa wycofać zgody. Zrobisz to w terminalu.',
      refused: 'Nie udało się wycofać zgody i niczego nie zapisałem. Zrobisz to w terminalu.',
      unknown: 'Wynik nieznany: nie mam potwierdzenia, czy zgoda została wycofana.',
    }[how];
  }

  // saidOf is outcomeOf inside the rule, with what the list shows now; that list is an old one while view.failed
  function saidOf(r, end) {
    const note = (text, tone, role = 'status') => el('p', { class: 'rl-note' + tone, role }, text);
    const gone = r.state === 'withdrawn' && r.withdrawn_at;
    const said = outcomeOf(end);
    if (end.earlier && (end.how === 'moved' || end.how === 'unknown')) return note(said, ' wait'); // the list shows another text's state
    switch (end.how) {
      case 'ok': return el('p', { class: 'rl-said', role: 'status' }, said);
      case 'moved': return note(gone ? 'Zgoda była już wycofana, więc niczego nie zapisałem.' : said + (view.failed ? '' : ' Poniżej jej obecny stan.'), ' wait');
      case 'unknown': return note(said + (view.failed ? ' Sprawdź stan reguły, gdy Mac odpowie, albo w terminalu.'
        : gone ? ` Lista pokazuje teraz, że zgoda jest wycofana: ${whenVia(r.withdrawn_at, r.withdrawn_via)}.`
        : ` Lista pokazuje teraz stan „${stateOf(r)[0]}”.` + (r.state === 'active' ? ' Wycofanie może się jeszcze zapisać: otwórz Reguły ponownie za chwilę.' : '')), ' wait');
    }
    return note(said, ' hot', 'alert');
  }

  // withdrawOf puts into box the button that withdraws r's approval, after one confirmation. The request names the
  // rule as this page showed it: its scope, its number and the digest of its approved text.
  function withdrawOf(r, box) {
    const kept = [...box.children], id = idOf(r), sha = r.approved_sha256, approval = `${id}/${sha}`;
    const waiting = () => view.sent.has(approval) && !view.sent.get(approval).how;
    const wait = () => box.replaceChildren(...endsOf(r).map(w => saidOf(r, w)), el('p', { class: 'ro-line', role: 'status' }, 'Wysyłam wycofanie. Czekam na odpowiedź Maca.'));
    const start = () => box.replaceChildren(...kept,
      el('button', { type: 'button', class: 'btn danger', onclick: ask }, 'Wycofaj zgodę'));
    function ask() {
      const yes = el('button', { type: 'button', class: 'btn danger', onclick: send }, 'Wycofaj');
      const no = el('button', { type: 'button', class: 'btn', onclick: start }, 'Zostaw');
      box.replaceChildren(...kept,
        el('p', { class: 'ro-line' }, 'Reguła przestanie działać od razu. Wróci dopiero po nowej zgodzie w terminalu.'),
        el('div', { class: 'ro-cmd' }, yes, no));
    }
    async function send() {
      if (waiting()) return;
      for (const w of view.sent.values()) if (w.id === id && w.sha !== sha) w.earlier = true;
      const sent = { id, sha, name: `Reguła nr ${r.number} (${projectName(r)})` };
      view.sent.set(approval, sent);
      wait();
      let res = null;
      try {
        res = await api('POST', '/v1/manager/rules/withdraw', { scope: r.scope, number: r.number, approved_sha256: sha });
      } catch {} // no answer: res stays null
      const at = res?.ok && res.data?.withdrawn_at;
      const how = at ? 'ok' : { 400: 'refused', 401: 'denied', 403: 'denied', 409: 'moved' }[res?.status] || 'unknown';
      Object.assign(sent, { how, at });
      if (how === 'refused' || how === 'denied') return render(); // the list is as it was
      // The list may have been read again since the tap, and may not be read now: what the server confirmed goes into
      // the row that the page has for this approval, unless the rule has had another text since: the same one may be approved anew
      const row = !sent.earlier && view.data?.rules.find(x => idOf(x) === id && x.approved_sha256 === sha);
      if (row && how === 'ok') Object.assign(row, { state: 'withdrawn', withdrawn_at: at, withdrawn_via: 'web' });
      if (row && how !== 'unknown') delete row.approved_sha256;
      load();
    }
    waiting() ? wait() : start();
  }

  globalThis.showRules = () => {
    if (!list) build();
    dropSeen();
    load();
  };
})();
