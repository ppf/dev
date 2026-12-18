package cmd

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/closelist"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// How long dev status waits for a source. The close check may ask GitHub, the limits Codex and agy (5 s each).
var (
	statusReadLimit  = 5 * time.Second
	statusCloseLimit = 15 * time.Second
	statusQuotaLimit = 8 * time.Second
)

// Kinds of what waits on the user, in the order dev status prints them.
const (
	needOverdue   = "overdue"
	needPrompt    = "prompt"   // a terminal prompt
	needQuestion  = "question" // a question held on the manager page
	needWorker    = "worker"   // a worker waits on the user with no prompt open: its turn failed, or ended on a question
	needDecision  = "decision"
	needStartLate = "start_late"
	needToday     = "today"
)

var needOrder = []string{needOverdue, needPrompt, needQuestion, needWorker, needDecision, needStartLate, needToday}

// States of a session in dev status, besides agent.Working and agent.Idle.
const (
	stateNeedsYou = "needs_you"
	stateOnWorker = "workers_working"
	stateWaiting  = "waiting" // a planned wait
	stateLimit    = "limit"
	stateError    = "error"
	stateNoAgent  = "no_agent"
	stateUnknown  = "unknown"
	stateClosed   = "closed"
)

type statusReport struct {
	At time.Time `json:"at"`
	// NeedsYou is null when the lists couldn't be read; Errors names what else wasn't
	NeedsYou    *statusNeeds          `json:"needs_you"`
	Bosses      []statusBoss          `json:"bosses"`
	WithoutBoss []statusSession       `json:"without_boss,omitempty"`
	Limits      []selector.PoolLimits `json:"limits"`
	Errors      []string              `json:"errors"`
}

type statusNeeds struct {
	Total     int `json:"total"` // as dev todo --all --waiting counts
	Overdue   int `json:"overdue"`
	Prompts   int `json:"prompts"`
	Questions int `json:"questions,omitempty"`
	Workers   int `json:"workers"`
	Decisions int `json:"decisions"`
	StartLate int `json:"start_late"`
	Today     int `json:"today"`
	Later     int `json:"later"`
	// OpenBot counts asks the manager doesn't see (withoutBotAsks)
	OpenBot int `json:"openbot,omitempty"`
	// Incomplete: something wasn't read, so more may wait
	Incomplete bool         `json:"incomplete,omitempty"`
	Items      []statusNeed `json:"items"` // all but the later and OpenBot ones
}

type statusNeed struct {
	Kind       string     `json:"kind"`
	Boss       string     `json:"boss,omitempty"`
	BossClosed bool       `json:"boss_closed,omitempty"`
	ID         int        `json:"id,omitempty"`
	Session    string     `json:"session,omitempty"`
	Text       string     `json:"text"`
	Deadline   *time.Time `json:"deadline,omitempty"`
}

type statusSession struct {
	Session string     `json:"session"`
	State   string     `json:"state"`
	Since   *time.Time `json:"since,omitempty"`
	Until   *time.Time `json:"until,omitempty"` // a planned wait's or a limit's end
	// Close is why a resting session is still open
	Close  *statusClose `json:"close,omitempty"`
	Items  []statusItem `json:"items,omitempty"` // a worker's open ones
	Agent  string       `json:"agent,omitempty"`
	Model  string       `json:"model,omitempty"`
	Effort string       `json:"effort,omitempty"`
}

type statusItem struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type statusClose struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	Detail  string `json:"detail,omitempty"` // the open thread, With its other side, Awaits: that side is to answer
	With    string `json:"with,omitempty"`
	Awaits  bool   `json:"awaits,omitempty"`
}

type statusBoss struct {
	statusSession
	WorkersWorking int `json:"workers_working,omitempty"`
	OpenItems      int `json:"open_items"` // 0 too when its list wasn't read (Errors)
	// OwnNotPutOff counts its own open items not marked as put off: a hint, not why it is open
	OwnNotPutOff int             `json:"own_not_put_off"`
	Dates        []statusDate    `json:"dates,omitempty"`
	Workers      []statusSession `json:"workers"`
}

// statusDate is an item not the user's with a deadline passed or today, or one that ticks by itself today.
type statusDate struct {
	ID   int       `json:"id"`
	Kind string    `json:"kind"` // overdue, today or ticks
	At   time.Time `json:"at"`
}

const dateTicks = "ticks"

// statusData is what dev status read; a source that failed is nil with a line in errs.
type statusData struct {
	lists      []bossList // as the caller may see them (withoutBotAsks)
	hidden     int        // waiting asks it may not
	dialogs    []serve.LiveDialog
	listsOK    bool
	incomplete bool
	agents     []control.Agent
	agentsOK   bool
	closing    []closelist.Result
	unchecked  string // why closing lacks sessions
	limits     []selector.PoolLimits
	closedAt   map[string]time.Time
	errs       []string
}

func newStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show what waits on you, every boss and worker with why an idle one is open, and the limits",
		Long: `Show, in Polish and without asking a model, what waits on you (overdue, terminal prompts, workers waiting,
decisions, late starts, due today; the rest counted, dev todo --all --waiting lists it), each dev boss with its state,
workers and their items, why an idle session isn't closed (dev agent close-list's reason), closed bosses with open items, and what is left of the limits.
The count of a boss's own items not put off (no future start date, no title starting with "Odłożone" or "Parked") is
a hint, not a reason it is open. Desktop app bosses aren't in it. It closes nothing and sends no notes. A source that
fails or takes too long is named at the end, never shown as empty.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			now := time.Now()
			r := buildStatus(readStatus(cmd.Context(), todoTmux(), now), now)
			if asJSON {
				return printJSON(cmd.OutOrStdout(), r)
			}
			width, colour := 0, false
			if f, ok := cmd.OutOrStdout().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
				width, _, _ = term.GetSize(int(f.Fd()))
				colour = os.Getenv("NO_COLOR") == ""
			}
			_, err := io.WriteString(cmd.OutOrStdout(), printStatus(r, width, colour))
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON object")
	return cmd
}

// within runs read in the background and gives it up after limit: no source may hold up the others.
func within[T any](limit time.Duration, read func() (T, error)) func() (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	timer := time.NewTimer(limit)
	go func() {
		v, err := read()
		done <- result{v, err}
	}()
	return func() (T, error) {
		defer timer.Stop()
		select {
		case r := <-done:
			return r.v, r.err
		case <-timer.C:
			// Awaited after another source: the read may have ended long before
			select {
			case r := <-done:
				return r.v, r.err
			default:
			}
			var none T
			return none, fmt.Errorf("brak odpowiedzi po %v", limit)
		}
	}
}

type statusLists struct {
	all, shown []bossList
	closedAt   map[string]time.Time
	warnings   string
}

func readStatus(ctx context.Context, c *tmux.Client, now time.Time) statusData {
	c = c.WithTimeout(statusReadLimit)
	lists := within(statusReadLimit, func() (statusLists, error) {
		var stderr bytes.Buffer
		all, err := todoAll(c, &stderr, now, true, false, false)
		if err != nil {
			return statusLists{}, err
		}
		shown, err := withoutBotAsks(c, all)
		if err != nil {
			return statusLists{}, err
		}
		return statusLists{all, shown, closedTimes(c, all), stderr.String()}, nil
	})
	dialogs := within(statusReadLimit, func() ([]serve.LiveDialog, error) { return newHeldDialogs(c).list() })
	agents := within(statusReadLimit, func() ([]control.Agent, error) {
		as, err := control.ListFast(c)
		if tmux.IsNoServer(err) {
			return nil, nil
		}
		for i := range as {
			if err := as[i].ReadSince(c); err != nil && !strings.Contains(err.Error(), "can't find pane") {
				return nil, err
			}
		}
		return as, err
	})
	var mu sync.Mutex
	var checked []closelist.Result
	closing := within(statusCloseLimit, func() (struct{}, error) {
		return struct{}{}, closelist.Each(c, now, func(r closelist.Result) {
			mu.Lock()
			defer mu.Unlock()
			checked = append(checked, r)
		})
	})
	limits := within(statusQuotaLimit, func() ([]selector.PoolLimits, error) {
		r, err := limitsReader()
		if err != nil {
			return nil, err
		}
		r.Windows = true
		// Each pool's Error says what failed
		snap, _ := selector.ReadQuota(ctx, r)
		return snap.Limits(r.MinRemainingPct, now), nil
	})

	var d statusData
	failed := func(what string, err error) { d.errs = append(d.errs, what+" ("+plain(err.Error())+")") }
	l, err := lists()
	if d.listsOK = err == nil; !d.listsOK {
		failed("nie odczytano list bossów, coś może czekać na Ciebie", err)
	}
	d.lists, d.closedAt = l.shown, l.closedAt
	for _, bl := range l.all {
		d.hidden += len(waitingItems(bl, now))
		if bl.Error != "" {
			d.incomplete = true
			d.errs = append(d.errs, bl.Boss+": nie odczytano listy ("+plain(bl.Error)+")")
		} else if workersUnread(bl) {
			d.incomplete = true
			d.errs = append(d.errs, bl.Boss+": nie odczytano stanu workerów, któryś może czekać na Ciebie")
		}
	}
	for _, bl := range l.shown {
		d.hidden -= len(waitingItems(bl, now))
	}
	if len(l.all) > 0 && l.all[0].Source == "disk" {
		d.errs = append(d.errs, "tmux nie działa: listy z plików, wszyscy bossowie pokazani jako zamknięci")
	} else {
		for line := range strings.Lines(l.warnings) {
			d.errs = append(d.errs, strings.TrimPrefix(plain(line), "⚠ "))
		}
	}
	if d.dialogs, err = dialogs(); err != nil {
		d.incomplete = true
		failed("nie odczytano pytań z terminala, któreś może czekać na Ciebie", err)
	}
	// A dialog an ask hidden from the caller stands for is counted with it
	d.dialogs = loosePromptsKept(l, d.dialogs, now)
	d.agents, err = agents()
	if d.agentsOK = err == nil; !d.agentsOK {
		failed("nie odczytano stanu sesji", err)
	}
	if _, err = closing(); err != nil {
		d.unchecked = plain(err.Error())
	}
	mu.Lock()
	d.closing = slices.Clone(checked)
	mu.Unlock()
	if d.limits, err = limits(); err != nil {
		failed("nie odczytano limitów", err)
	}
	return d
}

// loosePromptsKept is dialogs without those only an item of l hidden from the caller stands for.
func loosePromptsKept(l statusLists, dialogs []serve.LiveDialog, now time.Time) []serve.LiveDialog {
	loose := loosePrompts(l.all, dialogs, now)
	held := loosePrompts(l.shown, dialogs, now)
	return slices.DeleteFunc(slices.Clone(dialogs), func(d serve.LiveDialog) bool {
		same := func(o serve.LiveDialog) bool { return o.Session == d.Session && o.Nonce == d.Nonce }
		return slices.ContainsFunc(held, same) && !slices.ContainsFunc(loose, same)
	})
}

// closedTimes is when each closed boss of lists closed, by its last-session file; none when dev doesn't know.
func closedTimes(c *tmux.Client, lists []bossList) map[string]time.Time {
	socket, err := inbox.Socket(c)
	if err != nil || socket == "" {
		if socket, err = tmuxEnvSocket(); err != nil {
			return nil
		}
	}
	at := map[string]time.Time{}
	for _, bl := range lists {
		if !bl.Closed || bl.Boss == inbox.Manager {
			continue
		}
		path, err := inbox.LastSessionPath(socket, bl.Boss)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		text, err := inbox.ReadLastSession(socket, bl.Boss)
		if err != nil || strings.Contains(text, "its end time isn't known") {
			continue
		}
		// Started again since: the file is an earlier session's
		if start, err := sidebar.BossStart(socket, bl.Boss); err != nil || start.After(info.ModTime()) {
			continue
		}
		at[bl.Boss] = info.ModTime()
	}
	return at
}

// plain is s safe to print: one line, no escapes, control or bidi characters.
func plain(s string) string { return sanitizeTerminal(oneLine(s)) }

// putOff matches the titles bosses give what can't be done now.
var putOff = regexp.MustCompile(`(?i)^\W*(od[łl]o[żz]on[eyao]|parked)(\W|$)`)

func buildStatus(d statusData, now time.Time) statusReport {
	r := statusReport{At: now, Limits: d.limits, Errors: append([]string{}, d.errs...)}
	if d.listsOK {
		r.NeedsYou = statusNeedsOf(d, now)
	}
	closing := map[string]closelist.Result{}
	for _, c := range d.closing {
		closing[c.Session] = c
		if c.Verdict == closelist.CheckFailed {
			r.Errors = append(r.Errors, plain(c.Session)+": nie sprawdzono, czy można zamknąć ("+closeReason(c.Reason)+")")
		}
	}
	if d.unchecked != "" {
		r.Errors = append(r.Errors, uncheckedLine(d, closing, now))
	}
	lists := map[string]bossList{}
	for _, bl := range d.lists {
		lists[bl.Boss] = bl
	}
	workers := map[string][]statusSession{}
	running := map[string]bool{}
	bosses := []statusBoss{}
	for _, a := range d.agents {
		running[a.Session] = true
		s := statusSessionOf(a, closing, now)
		if a.Boss {
			b := statusBoss{statusSession: s}
			if b.State == stateOnWorker {
				b.WorkersWorking = a.AllWorking
			}
			if b.Session == inbox.Manager {
				b.Close = nil // it has rules of its own
			}
			bosses = append(bosses, b)
			continue
		}
		s.Agent, s.Model, s.Effort = plain(a.Label), plain(a.Model), plain(a.Effort)
		for _, it := range lists[a.StartedBy].Items {
			if !it.Done && (it.Session != nil && it.Session.ID == a.Session) {
				s.Items = append(s.Items, statusItem{it.ID, plain(it.Text)})
			}
		}
		workers[a.StartedBy] = append(workers[a.StartedBy], s)
	}
	for _, bl := range d.lists {
		if running[bl.Boss] {
			continue
		}
		s := statusSession{Session: plain(bl.Boss), State: stateNoAgent}
		switch {
		case bl.Closed:
			s.State = stateClosed
			if at, ok := d.closedAt[bl.Boss]; ok {
				s.Since = &at
			}
		case !d.agentsOK:
			s.State = stateUnknown
		}
		bosses = append(bosses, statusBoss{statusSession: s})
	}
	for i := range bosses {
		b := &bosses[i]
		b.Workers = append([]statusSession{}, workers[b.Session]...)
		delete(workers, b.Session)
		for _, it := range lists[b.Session].Items {
			if it.Done || it.Quiet {
				continue
			}
			b.OpenItems++
			if todo.OnBoss(it.On, it.Session) && !it.Scheduled(now) && !putOff.MatchString(it.Text) {
				b.OwnNotPutOff++
			}
			if !it.WaitsOnUser(now) {
				if date, ok := statusDateOf(it, now); ok {
					b.Dates = append(b.Dates, date)
				}
			}
		}
	}
	// A closed boss with nothing open has nothing to say
	r.Bosses = slices.DeleteFunc(bosses, func(b statusBoss) bool { return b.State == stateClosed && b.OpenItems == 0 })
	slices.SortStableFunc(r.Bosses, func(a, b statusBoss) int {
		return cmp.Or(cmp.Compare(bossRank(a), bossRank(b)), strings.Compare(a.Session, b.Session))
	})
	for _, name := range slices.Sorted(maps.Keys(workers)) {
		r.WithoutBoss = append(r.WithoutBoss, workers[name]...)
	}
	for _, c := range d.closing {
		// Its agent ended: no agent row names it
		if d.agentsOK && !running[c.Session] && c.Reason == closelist.NoAgent {
			r.Errors = append(r.Errors, plain(c.Session)+": sesja otwarta, ale agent zakończył pracę albo go nie widać")
		}
	}
	return r
}

// uncheckedLine names the resting sessions the close check didn't get to.
func uncheckedLine(d statusData, closing map[string]closelist.Result, now time.Time) string {
	var names []string
	for _, a := range d.agents {
		if _, ok := closing[a.Session]; !ok && a.Session != inbox.Manager && statusSessionOf(a, nil, now).State == agent.Idle {
			names = append(names, plain(a.Session))
		}
	}
	if len(names) == 0 {
		return "nie sprawdzono wszystkich sesji, czy można je zamknąć (" + d.unchecked + ")"
	}
	return strings.Join(names, ", ") + ": nie sprawdzono, czy można zamknąć (" + d.unchecked + ")"
}

// bossRank puts the manager first and closed bosses last.
func bossRank(b statusBoss) int {
	switch {
	case b.Session == inbox.Manager:
		return 0
	case b.State == stateClosed:
		return 2
	}
	return 1
}

func statusSessionOf(a control.Agent, closing map[string]closelist.Result, now time.Time) statusSession {
	s := statusSession{Session: plain(a.Session)}
	if !a.Since.IsZero() {
		s.Since = &a.Since
	}
	reset, limited := limitOf(a)
	switch {
	case limited:
		s.State = stateLimit
		if !reset.IsZero() {
			s.Until = &reset
		}
	case a.State == "":
		s.State = stateUnknown
	case a.State == "error" || a.State != agent.Working && sidebar.NoteKind(a.Note) == sidebar.NoteFailed:
		s.State = stateError
	case a.Deciding:
		s.State = stateNeedsYou
	case a.State == agent.Working:
		s.State = agent.Working
	case a.AllWorking > 0:
		s.State = stateOnWorker
	case a.Wait != nil && a.Wait.Held():
		s.State, s.Until = stateWaiting, &a.Wait.Until
	default:
		s.State = agent.Idle
		if c, ok := closing[a.Session]; ok && c.Verdict != closelist.CheckFailed {
			s.Close = &statusClose{c.Verdict, plain(c.Reason), plain(c.Detail), plain(c.With), c.Awaits}
		}
	}
	return s
}

func promptKind(d serve.LiveDialog) string {
	if len(d.Questions) > 0 {
		return needQuestion
	}
	return needPrompt
}

func statusNeedsOf(d statusData, now time.Time) *statusNeeds {
	n := &statusNeeds{OpenBot: d.hidden, Total: d.hidden, Incomplete: d.incomplete, Items: []statusNeed{}}
	add := func(kind string, need statusNeed) {
		n.Total++
		switch kind {
		case needOverdue:
			n.Overdue++
		case needPrompt:
			n.Prompts++
		case needQuestion:
			n.Questions++
		case needWorker:
			n.Workers++
		case needDecision:
			n.Decisions++
		case needStartLate:
			n.StartLate++
		case needToday:
			n.Today++
		default:
			n.Later++
			return
		}
		need.Kind = kind
		n.Items = append(n.Items, need)
	}
	for _, bl := range d.lists {
		for _, it := range waitingItems(bl, now) {
			need := statusNeed{Boss: plain(bl.Boss), BossClosed: bl.Closed, ID: it.ID, Text: plain(it.Text)}
			if at := it.Deadline(); at != 0 {
				t := time.Unix(at, 0)
				need.Deadline = &t
			}
			kind := ""
			switch {
			case it.Overdue:
				kind = needOverdue
			case it.Status == todo.StatusBlocked:
				kind, need.Session = needWorker, plain(it.StatusOn)
				if i := slices.IndexFunc(d.dialogs, func(l serve.LiveDialog) bool { return l.Session == it.StatusOn }); i >= 0 {
					kind, need.Text = promptKind(d.dialogs[i]), plain(cmp.Or(d.dialogs[i].Title, it.Text))
				}
			case len(it.Options) > 0:
				kind = needDecision
			case it.StartLate:
				kind = needStartLate
			case endsToday(it.Deadline(), now):
				kind = needToday
			}
			add(kind, need)
		}
	}
	for _, dialog := range loosePrompts(d.lists, d.dialogs, now) {
		add(promptKind(dialog), statusNeed{Session: plain(dialog.Session), Text: plain(cmp.Or(dialog.Title, dialog.Tool))})
	}
	slices.SortStableFunc(n.Items, func(a, b statusNeed) int {
		at := func(x statusNeed) int64 {
			if x.Deadline == nil {
				return 0
			}
			return x.Deadline.Unix()
		}
		return cmp.Or(cmp.Compare(slices.Index(needOrder, a.Kind), slices.Index(needOrder, b.Kind)), cmp.Compare(at(a), at(b)))
	})
	return n
}

// endsToday reports a deadline ahead by the end of today, its midnight included (a date without a time ends then).
func endsToday(at int64, now time.Time) bool {
	midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location())
	return at > now.Unix() && at <= midnight.Unix()
}

func statusDateOf(it todo.Shown, now time.Time) (statusDate, bool) {
	switch {
	case it.Overdue:
		return statusDate{it.ID, needOverdue, time.Unix(it.Deadline(), 0)}, true
	case endsToday(it.Due, now) && it.Due == it.Deadline():
		return statusDate{it.ID, needToday, time.Unix(it.Due, 0)}, true
	case it.Assignee.Kind == sidebar.AssigneeYou: // starts later today
		return statusDate{it.ID, needToday, time.Unix(it.Deadline(), 0)}, endsToday(it.Deadline(), now)
	case endsToday(it.Until, now): // not the user's: it ticks by itself then
		return statusDate{it.ID, dateTicks, time.Unix(it.Until, 0)}, true
	}
	return statusDate{}, false
}
