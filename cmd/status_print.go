package cmd

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/closelist"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/selector"
)

// statusWide is the least width with a row's cells side by side; under it each row takes a few lines.
const statusWide = 100

// closeReasons are closelist's reasons in Polish, after "otwarty, bo "; "" for one that stands alone.
var closeReasons = map[string]string{
	"working":                              "właśnie zaczął pracować",
	"has workers":                          "ma workerów",
	"open ask":                             "na jego liście czeka pytanie do Ciebie",
	"open thread":                          "jego wątek jest niezamknięty",
	"undelivered note":                     "czeka niedoręczona notatka",
	"unanswered question":                  "jego pytanie jest bez odpowiedzi",
	"open prompt or decision":              "czeka na decyzję",
	"planned wait":                         "ma zaplanowane czekanie",
	"resume scheduled":                     "ma zaplanowane wznowienie",
	"usage limit":                          "zatrzymał go limit",
	"user attached":                        "masz go otwartego na ekranie",
	"typed text":                           "w polu wpisywania jest tekst",
	"menu or unreadable input box":         "nie widać pustego pola wpisywania",
	"background task or monitor":           "działa zadanie w tle",
	"background task":                      "działa zadanie w tle",
	"background count unknown":             "nie wiadomo, czy działa coś w tle",
	"last turn failed":                     "ostatnia tura skończyła się błędem",
	"open PR":                              "jego PR jest otwarty",
	"uncommitted changes":                  "ma niezapisane zmiany",
	"uncommitted files":                    "ma niezapisane pliki",
	"unsaved ignored RESULT.md":            "jego RESULT.md nie jest zapisany",
	"shared worktree":                      "jego worktree używa inna sesja",
	"idle less than 30 minutes":            "bezczynny krócej niż 30 min",
	"started outside tmux":                 "uruchomiono go spoza tmux",
	"supervision switched off":             "nadzór jest wyłączony",
	"no supervising manager":               "nie ma nad nim managera",
	"no live supervising boss":             "nie działa boss, który go uruchomił",
	"supervising boss exited":              "nie działa boss, który go uruchomił",
	"no trusted hook state":                "jego stan jest niepewny",
	"changed during check":                 "zmienił się podczas sprawdzania",
	"branch or HEAD changed":               "zmienił się podczas sprawdzania",
	"started by hand":                      "uruchomiono go ręcznie",
	"no worktree":                          "nie ma własnego worktree",
	"agent exited":                         "jego agent zakończył pracę",
	"tmux server inside worktree":          "w jego worktree działa serwer tmux",
	"no origin to verify delivery":         "nie ma zdalnego repozytorium do porównania",
	"no linked item in the last day":       "nie ma powiązanej pozycji z ostatniej doby",
	"need a second check of the same rest": "czeka na drugie sprawdzenie",
	"commits outside default branch and no matching merged PR": "ma commity bez scalonego PR",
	"cannot check linked PR":                                   "nie odczytano PR z GitHuba",
	"cannot check open PRs":                                    "nie odczytano PR z GitHuba",
	"cannot check PRs for HEAD":                                "nie odczytano PR z GitHuba",
	"cannot fetch or verify origin HEAD":                       "nie pobrano zmian ze zdalnego repozytorium",
	"last prompt time unknown":                                 "nie wiadomo, kiedy dostał ostatnie polecenie",
	"prompted after its last item was ticked":                  "dostał polecenie po odhaczeniu pozycji",
	"conversation id unknown":                                  "nie wiadomo, jak wznowić jego rozmowę",
	"something sent to it not taken yet":                       "nie odebrał jeszcze tego, co do niego wysłano",
	"its items changed during check":                           "jego pozycje zmieniły się podczas sprawdzania",
	"detached HEAD":                                            "jego worktree nie jest na żadnym branchu",
	"worktree with submodules":                                 "jego worktree ma submoduły",
	"cannot check submodules":                                  "nie sprawdzono submodułów",
	"a window or pane that isn't dev's own":                    "ma okno lub panel, którego nie otworzył dev",
	"a job in one of its shells":                               "w jego terminalu coś działa",
	"opened before: its editor or shells may hold work":        "był już otwierany, w jego edytorze lub terminalu może być praca",
}

// closeReason is closelist's reason in Polish, its own words when there are none.
func closeReason(reason string) string {
	var id int
	if n, _ := fmt.Sscanf(reason, "item #%d still open", &id); n == 1 {
		return fmt.Sprintf("pozycja #%d jest nieodhaczona", id)
	}
	return cmp.Or(closeReasons[reason], plain(reason))
}

// ofSession is session's name after "do" or "odpowiedź".
func ofSession(session string) string {
	if session == inbox.Manager {
		return "managera"
	}
	if name, ok := strings.CutPrefix(session, "boss-"); ok {
		return "bossa " + name
	}
	return session
}

// counted is n with its Polish plural form.
func counted(n int, one, few, many string) string {
	form := many
	switch {
	case n == 1:
		form = one
	case n%10 >= 2 && n%10 <= 4 && (n%100 < 12 || n%100 > 14):
		form = few
	}
	return fmt.Sprintf("%d %s", n, form)
}

func whyOpen(c *statusClose) string {
	switch {
	case c == nil:
		return ""
	case c.Verdict == closelist.WouldClose:
		return "można zamknąć"
	case c.With != "" && c.Awaits:
		return "otwarty, bo czeka na odpowiedź " + ofSession(c.With) + " (wątek " + c.Detail + ")"
	case c.With != "":
		return "otwarty, bo wątek " + c.Detail + " do " + ofSession(c.With) + " jest niezamknięty"
	}
	return "otwarty, bo " + closeReason(c.Reason)
}

// statusText builds the text: rows of cells in columns, or stacked when narrow. Width 0 wraps nothing.
type statusText struct {
	strings.Builder
	width  int
	colour bool
}

// line writes text after indent, wrapped with its next lines at hang.
func (t *statusText) line(indent, hang int, text string) {
	if t.width > 0 {
		text = wrapWords(text, max(t.width-max(indent, hang), 20), "\n"+strings.Repeat(" ", hang))
	}
	t.WriteString(strings.Repeat(" ", indent) + text + "\n")
}

// wrapWords breaks text at spaces only, so a session name with hyphens stays whole.
func wrapWords(text string, room int, newline string) string {
	var b strings.Builder
	at := 0
	for i, word := range strings.Split(text, " ") {
		w := ansi.StringWidth(word)
		switch {
		case i == 0:
		case at+1+w > room && w > 0:
			b.WriteString(newline)
			at = 0
		default:
			b.WriteString(" ")
			at++
		}
		b.WriteString(word)
		at += w
	}
	return b.String()
}

func (t *statusText) wide() bool { return t.width == 0 || t.width >= statusWide }

func (t *statusText) red(s string) string {
	if !t.colour {
		return s
	}
	return "\x1b[31m" + s + "\x1b[0m"
}

func (t *statusText) heading(s string) {
	if t.colour {
		s = "\x1b[1m" + s + "\x1b[0m"
	}
	t.line(0, 2, s)
}

func pad(s string, width int) string {
	return s + strings.Repeat(" ", max(width-ansi.StringWidth(s), 0))
}

// widest is the width of the widest of rows' cells, with the gap to the next.
func widest[T any](rows []T, cell func(T) string) int {
	w := 0
	for _, r := range rows {
		w = max(w, ansi.StringWidth(cell(r)))
	}
	return w + 2
}

func printStatus(r statusReport, width int, colour bool) string {
	t := &statusText{width: width, colour: colour}
	t.heading("Status z " + clock(r.At) + " · " + needsHead(r.NeedsYou))
	if r.NeedsYou != nil && r.NeedsYou.Total > 0 {
		t.needs(*r.NeedsYou, r.At)
	}
	t.bosses(r)
	if r.Limits != nil {
		var pools []string
		for _, p := range r.Limits {
			// The same pools as dev limits' text
			if p.Pool != "opencode" && p.Pool != "agy-claude" {
				pools = append(pools, statusPool(p, r.At))
			}
		}
		t.WriteString("\n")
		t.line(0, 2, "Zostało limitu: "+strings.Join(pools, " · "))
	}
	for _, e := range r.Errors {
		t.line(0, 2, "⚠ "+e)
	}
	return t.String()
}

func needsHead(n *statusNeeds) string {
	switch {
	case n == nil:
		return "nie wiadomo, co na Ciebie czeka"
	case n.Total == 0 && n.Incomplete:
		return "nie wszystko odczytano, coś może na Ciebie czekać"
	case n.Total == 0:
		return "nic na Ciebie nie czeka"
	}
	var parts []string
	for _, p := range []struct {
		n              int
		one, few, many string
	}{
		{n.Overdue, "po terminie", "po terminie", "po terminie"},
		{n.Decisions, "decyzja", "decyzje", "decyzji"},
		{n.Today, "na dziś", "na dziś", "na dziś"},
		{n.Prompts, "pytanie z terminala", "pytania z terminala", "pytań z terminala"},
		{n.Questions, "pytanie na stronie managera", "pytania na stronie managera", "pytań na stronie managera"},
		{n.Workers, "czekający worker", "czekający workerzy", "czekających workerów"},
		{n.StartLate, "nieodebrany start", "nieodebrane starty", "nieodebranych startów"},
		{n.OpenBot, "w OpenBot", "w OpenBot", "w OpenBot"},
		{n.Later, "bez terminu na dziś", "bez terminu na dziś", "bez terminu na dziś"},
	} {
		if p.n > 0 {
			parts = append(parts, counted(p.n, p.one, p.few, p.many))
		}
	}
	return fmt.Sprintf("czeka na Ciebie: %d (%s)", n.Total, strings.Join(parts, ", "))
}

func (t *statusText) needs(n statusNeeds, now time.Time) {
	t.WriteString("\n")
	t.heading("Dla Ciebie")
	when := func(x statusNeed) string {
		switch x.Kind {
		case needOverdue:
			return "po terminie od " + dayOrClock(*x.Deadline, now)
		case needPrompt:
			return "pytanie z terminala"
		case needQuestion:
			return "pytanie na stronie"
		case needWorker:
			return "czeka worker " + x.Session
		case needDecision:
			if x.Deadline != nil && endsToday(x.Deadline.Unix(), now) {
				return "decyzja, " + dueToday(*x.Deadline, now)
			}
			return "decyzja"
		case needStartLate:
			return "start nieodebrany"
		}
		return dueToday(*x.Deadline, now)
	}
	source := func(x statusNeed) string {
		if x.Kind == needPrompt || x.Kind == needQuestion {
			return x.Session
		}
		return fmt.Sprintf("%s #%d", x.Boss, x.ID)
	}
	first, second := widest(n.Items, when), widest(n.Items, source)
	for _, x := range n.Items {
		mark, closed := when(x), ""
		if x.BossClosed {
			closed = " (boss zamknięty)"
		}
		paint := func(s string) string {
			if x.Kind == needOverdue {
				return strings.Replace(s, mark, t.red(mark), 1)
			}
			return s
		}
		if t.wide() {
			t.line(2, 2+first+second, paint(pad(mark, first))+pad(source(x), second)+x.Text+closed)
			continue
		}
		t.line(2, 4, paint(mark)+" · "+source(x)+closed)
		t.line(4, 4, x.Text)
	}
	if n.OpenBot > 0 {
		t.line(2, 4, "+ "+counted(n.OpenBot, "pytanie", "pytania", "pytań")+" w OpenBot")
	}
	if n.Later > 0 {
		t.line(2, 4, fmt.Sprintf("+ %d bez terminu na dziś: dev todo --all --waiting", n.Later))
	}
}

func (t *statusText) bosses(r statusReport) {
	// Closed ones nothing is due on share one line
	var rows []statusBoss
	var closed []string
	rest := " Nic na dziś."
	// Said only when every source was read
	calm := len(r.Errors) == 0 && r.NeedsYou != nil && r.NeedsYou.Total == 0 && len(r.WithoutBoss) == 0
	for _, b := range r.Bosses {
		if b.State == stateClosed && len(b.Dates) == 0 {
			closed = append(closed, fmt.Sprintf("%s (%d)", b.Session, b.OpenItems))
			if r.NeedsYou != nil && slices.ContainsFunc(r.NeedsYou.Items, func(x statusNeed) bool { return x.Boss == b.Session }) {
				rest = " Poza listą wyżej nic na dziś."
			}
			continue
		}
		calm = calm && b.State == agent.Idle && len(b.Workers) == 0 && len(b.Dates) == 0
		rows = append(rows, b)
	}
	switch {
	case calm:
		t.calm(rows, r.At)
	case len(rows) > 0:
		t.WriteString("\n")
		t.heading("Bossowie")
		name := widest(rows, func(b statusBoss) string { return b.Session })
		for _, b := range rows {
			t.boss(b, name, r.At)
		}
	}
	if len(r.WithoutBoss) > 0 {
		t.WriteString("\n")
		t.heading("Bez bossa")
		t.workers(r.WithoutBoss, 2, r.At)
	}
	if len(closed) > 0 {
		if !calm {
			t.WriteString("\n")
		}
		t.line(0, 2, "Zamknięci z otwartymi pozycjami: "+strings.Join(closed, ", ")+"."+rest)
	}
}

// calm is the bosses when nothing waits and no one works.
func (t *statusText) calm(rows []statusBoss, now time.Time) {
	t.WriteString("\n")
	if len(rows) == 0 {
		t.line(0, 2, "Spokojnie: żaden boss nie działa.")
		return
	}
	var names []string
	for _, b := range rows {
		names = append(names, b.Session)
	}
	who, last := names[len(names)-1]+" bezczynny", len(names)-1
	if last > 0 {
		who = strings.Join(names[:last], ", ") + " i " + names[last] + " bezczynni"
	}
	t.line(0, 2, "Spokojnie: "+who+", nikt nie pracuje.")
	for _, b := range rows {
		if why := whyOpen(b.Close); why != "" {
			if b.Close.Reason == closelist.IdleShort && b.Since != nil {
				why += " (od " + statusClock(*b.Since, now) + ")"
			}
			t.line(0, 2, b.Session+": "+why+".")
		}
		if hint := notPutOff(b); hint != "" {
			t.line(2, 4, hint)
		}
	}
}

// notPutOff is an idle boss's hint, on a line of its own: it is not why the boss is open.
func notPutOff(b statusBoss) string {
	if b.State != agent.Idle || b.OwnNotPutOff == 0 || b.Session == inbox.Manager {
		return ""
	}
	return counted(b.OwnNotPutOff, "własna nieodłożona pozycja", "własne nieodłożone pozycje", "własnych nieodłożonych pozycji")
}

func (t *statusText) boss(b statusBoss, name int, now time.Time) {
	state, why := stateText(b.statusSession, now), whyOpen(b.Close)
	var dates, more []string
	for _, d := range b.Dates {
		dates = append(dates, dateText(d, now))
	}
	onDates := strings.Join(dates, ", ")
	switch b.State {
	case stateOnWorker:
		state = fmt.Sprintf("workerzy pracują: %d", b.WorkersWorking)
	case stateClosed:
		why = counted(b.OpenItems, "otwarta pozycja", "otwarte pozycje", "otwartych pozycji") + "; " + onDates
		onDates = ""
	}
	if onDates != "" {
		more = append(more, onDates)
	}
	if hint := notPutOff(b); hint != "" {
		more = append(more, hint)
	}
	indent := 4
	if t.wide() {
		indent = 2 + name
		if why != "" {
			state += " · " + why
		}
		t.line(2, indent, pad(b.Session, name)+state)
	} else {
		t.line(2, 4, b.Session+" · "+state)
		if why != "" {
			t.line(4, 4, why)
		}
	}
	for _, m := range more {
		t.line(indent, indent, m)
	}
	t.workers(b.Workers, 4, now)
}

func (t *statusText) workers(ws []statusSession, indent int, now time.Time) {
	state := func(w statusSession) string { return stateText(w, now) }
	name, second := widest(ws, func(w statusSession) string { return w.Session }), widest(ws, state)
	for _, w := range ws {
		var items []string
		for _, it := range w.Items {
			items = append(items, fmt.Sprintf("#%d %s", it.ID, it.Text))
		}
		model := strings.TrimSpace(cmp.Or(w.Model, w.Agent) + " " + w.Effort)
		task := strings.Join(append(items, model), ", ")
		at := indent + 2
		if t.wide() {
			at = indent + name + second
			t.line(indent, at, pad(w.Session, name)+pad(state(w), second)+task)
		} else {
			t.line(indent, at, w.Session+" · "+state(w))
			t.line(at, at, task)
		}
		if why := whyOpen(w.Close); why != "" {
			t.line(at, at, why)
		}
	}
}

func stateText(s statusSession, now time.Time) string {
	since, until := "", ""
	if s.Since != nil {
		since = " od " + statusClock(*s.Since, now)
	}
	if s.Until != nil {
		until = " do " + statusClock(*s.Until, now)
	}
	switch s.State {
	case agent.Working:
		return "pracuje" + since
	case agent.Idle:
		return "bezczynny" + since
	case stateNeedsYou:
		return "czeka na Ciebie" + since
	case stateWaiting:
		return "ma zaplanowane czekanie" + until
	case stateLimit:
		return "stoi na limicie" + until
	case stateError:
		return "błąd" + since
	case stateClosed:
		return "zamknięty" + since
	case stateNoAgent:
		return "sesja otwarta, agent nie działa"
	case stateOnWorker:
		return "czeka na swoich workerów"
	}
	return "stan nieznany"
}

func dateText(d statusDate, now time.Time) string {
	switch d.Kind {
	case needOverdue:
		return fmt.Sprintf("#%d po terminie od %s", d.ID, dayOrClock(d.At, now))
	case dateTicks:
		return fmt.Sprintf("#%d odhaczy się sama %s", d.ID, strings.Replace(dueToday(d.At, now), "do", "o", 1))
	}
	return fmt.Sprintf("#%d na %s", d.ID, dueToday(d.At, now))
}

func clock(t time.Time) string { return fmt.Sprintf("%d:%02d", t.Hour(), t.Minute()) }

// statusClock is t's time, with the day unless it's today.
func statusClock(t, now time.Time) string {
	t = t.In(now.Location())
	switch t.Format(time.DateOnly) {
	case now.Format(time.DateOnly):
		return clock(t)
	case now.AddDate(0, 0, -1).Format(time.DateOnly):
		return "wczoraj " + clock(t)
	case now.AddDate(0, 0, 1).Format(time.DateOnly):
		return "jutro " + clock(t)
	}
	return t.Format("2.01 ") + clock(t)
}

// dateOnly reports a deadline given as a day: kept as the midnight that ends it.
func dateOnly(at time.Time) bool { return at.Hour() == 0 && at.Minute() == 0 && at.Second() == 0 }

func dueToday(at, now time.Time) string {
	if at = at.In(now.Location()); dateOnly(at) {
		return "dziś"
	}
	return "dziś do " + clock(at)
}

// dayOrClock is a passed deadline: its day, or its time when that is today.
func dayOrClock(at, now time.Time) string {
	at = at.In(now.Location())
	if dateOnly(at) {
		at = at.Add(-time.Second)
	}
	switch at.Format(time.DateOnly) {
	case now.Format(time.DateOnly):
		return clock(at)
	case now.AddDate(0, 0, -1).Format(time.DateOnly):
		return "wczoraj"
	}
	return at.Format("2.01")
}

// statusPool is one pool's limits: a window the agent doesn't give is left out, one dev couldn't read is said.
func statusPool(p selector.PoolLimits, now time.Time) string {
	var windows []string
	var oldest *time.Time
	for _, w := range []struct {
		name string
		l    selector.Limit
	}{{"5 h", p.FiveHour}, {"tydzień", p.Week}} {
		text := ""
		switch w.l.State {
		case selector.LimitNotReported, selector.LimitDisabled:
			continue
		case selector.LimitReset:
			text = "odnowiony, brak nowego odczytu"
		case selector.LimitOK, selector.LimitLow, selector.LimitOut:
			text = fmt.Sprintf("%.0f%%", math.Floor(*w.l.RemainingPct))
			if w.l.State == selector.LimitLow {
				text += ", mało"
			}
			if w.l.State != selector.LimitOK && w.l.ResetAt != nil {
				text += ", odnowi się " + statusClock(*w.l.ResetAt, now)
			}
			if w.l.At != nil && (oldest == nil || w.l.At.Before(*oldest)) {
				oldest = w.l.At
			}
		default:
			text = "brak danych"
		}
		windows = append(windows, w.name+" "+text)
	}
	if len(windows) == 0 {
		windows = []string{"brak danych"}
	}
	text := strings.TrimSuffix(plain(p.Name), " (agy)") + " " + strings.Join(windows, ", ")
	if p.Out && !slices.Contains([]string{p.FiveHour.State, p.Week.State}, selector.LimitOut) {
		text += ", limit osiągnięty"
		if p.OutUntil != nil {
			text += " do " + statusClock(*p.OutUntil, now)
		}
	}
	if oldest != nil && now.Sub(*oldest) >= 15*time.Minute {
		text += " (stan z " + statusClock(*oldest, now) + ")"
	}
	if p.Error != "" {
		text += " ⚠ " + plain(p.Error)
	}
	return text
}
