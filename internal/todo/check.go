package todo

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// LookupTTL is how long an item's PR lookup holds before the inbox watcher looks it up again; lookupFailing how long
// its lookups fail before the item says so.
const (
	LookupTTL     = 10 * time.Minute
	lookupFailing = 2 * LookupTTL
)

// prSeen is a linked PR as a lookup saw it; At, ReviewAt and ChecksAt are when its state, review and checks were first
// seen so (At: when it merged or closed, for those).
type prSeen struct {
	State    string `json:"state"`
	Review   string `json:"review,omitempty"`
	Checks   string `json:"checks,omitempty"`
	At       int64  `json:"at"`
	ReviewAt int64  `json:"review_at,omitempty"`
	ChecksAt int64  `json:"checks_at,omitempty"`
}

// since keeps old's times for what p sees as old did.
func (p prSeen) since(old prSeen) prSeen {
	if p.State == old.State {
		p.At = old.At
	}
	if p.Review == old.Review {
		p.ReviewAt = old.ReviewAt
	}
	if p.Checks == old.Checks {
		p.ChecksAt = old.ChecksAt
	}
	return p
}

var githubPR = regexp.MustCompile(`^https://github\.com/[^/]+/[^/]+/pull/(\d+)(?:[/?#]|$)`)

// lookedUp is the number of the GitHub PR link names, which gh looks up; 0 for another link (a GitLab MR's too).
func lookedUp(link string) int {
	m := githubPR.FindStringSubmatch(link)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// fact is what lookups found of an item's PR: First is its state at the first lookup after the item was added or
// replaced, Last the latest; Checked when it was last looked up, Err why that failed, Failing since when its
// lookups fail (0 while they don't). Told is when its boss was last told each reason (Nudges).
type fact struct {
	Link    string           `json:"link"`
	First   prSeen           `json:"first"`
	Last    prSeen           `json:"last"`
	Checked int64            `json:"checked"`
	Err     string           `json:"err,omitempty"`
	Failing int64            `json:"failing,omitempty"`
	Told    map[string]int64 `json:"told,omitempty"`
}

// key is the item's facts key: its id and when it was added, so a replaced item starts its PR's baseline afresh.
func (it Item) key() string { return strconv.Itoa(it.ID) + ":" + strconv.FormatInt(it.Added, 10) }

// checksPath is the file of the list's facts: beside the lists, not among them, so it is never read as a list.
func (s Store) checksPath() string {
	return filepath.Join(filepath.Dir(s.path), "checks", filepath.Base(s.path))
}

// readChecks treats invalid JSON as an empty cache unless s.strictChecks is set (which fails closed without
// deleting the file). Outside disk-only and strict reads it also drops the bad file.
func (s Store) readChecks() (map[string]fact, error) {
	path := s.checksPath()
	if s.strictBoss {
		if err := checkExactRegularFile(path); err != nil {
			return nil, err
		}
	}
	facts := map[string]fact{}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return facts, nil
	case err != nil:
		return nil, err
	}
	if s.strictChecks {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
			return nil, fmt.Errorf("todo checks %s: %w", path, cmp.Or(err, errors.New("expected JSON object, got null")))
		}
		for k, v := range raw {
			var f fact
			if trimmed := bytes.TrimSpace(v); len(trimmed) == 0 || trimmed[0] != '{' {
				return nil, fmt.Errorf("todo checks %s: entry %q must be a JSON object", path, k)
			} else if err := json.Unmarshal(trimmed, &f); err != nil {
				return nil, fmt.Errorf("todo checks %s: entry %q: %w", path, k, err)
			}
			facts[k] = f
		}
		return facts, nil
	}
	if err := json.Unmarshal(data, &facts); err != nil {
		if s.diskOnly {
			return map[string]fact{}, nil
		}
		return map[string]fact{}, ignoreMissing(os.Remove(path))
	}
	return facts, nil
}

// check is why open item it may be out of date at now: its PR merged or closed, its lookups failing, its PR's move
// since its first lookup, in that order; else unchanged for two days, unless an ask or dated (Until to come); nil otherwise.
func check(it Item, f fact, boss string, now time.Time) *sidebar.Check {
	pr := lookedUp(it.Link)
	if pr != 0 && f.Link == it.Link {
		last, first := f.Last, f.First
		switch {
		case last.State == "MERGED":
			return &sidebar.Check{Kind: sidebar.CheckMerged, PR: pr, Since: last.At}
		case last.State == "CLOSED":
			return &sidebar.Check{Kind: sidebar.CheckClosed, PR: pr, Since: last.At}
		case f.Failing != 0 && f.Checked-f.Failing >= int64(lookupFailing/time.Second):
			return &sidebar.Check{Kind: sidebar.CheckLookupFailing, PR: pr, Since: f.Failing}
		case last.State == "":
		case last.Review != first.Review && last.Review == "APPROVED":
			return &sidebar.Check{Kind: sidebar.CheckApproved, PR: pr, Since: last.ReviewAt}
		case last.Review != first.Review && last.Review == "CHANGES_REQUESTED":
			return &sidebar.Check{Kind: sidebar.CheckChanges, PR: pr, Since: last.ReviewAt}
		case last.Checks != first.Checks && last.Checks == sidebar.CIPassed:
			return &sidebar.Check{Kind: sidebar.CheckGreen, PR: pr, Since: last.ChecksAt}
		case last.Checks != first.Checks && last.Checks == sidebar.CIFailed:
			return &sidebar.Check{Kind: sidebar.CheckFailing, PR: pr, Since: last.ChecksAt}
		}
	}
	if it.stale(now) {
		return &sidebar.Check{Kind: sidebar.CheckUnchanged, Since: max(it.Added, it.StartAt), Waiting: it.waitingFor(boss)}
	}
	return nil
}

// stale reports an open item unchanged for two days at now: not an ask, a dated item before its Until, a future-start
// item (StartAt > now, with age counted from max(Added, StartAt) once started), nor the boss's own while no one does it
// (OnBoss, not Doing; started too).
func (it Item) stale(now time.Time) bool {
	parked := OnBoss(it.On, it.Session) && it.Doing == nil
	if it.StartAt > now.Unix() {
		return false
	}
	since := max(it.Added, it.StartAt)
	return it.Added != 0 && now.Sub(time.Unix(since, 0)) >= unchanged && len(it.Options) == 0 && it.Until <= now.Unix() && !parked
}

// waitingFor reports an item that waits for a person (--waiting-for): on someone, no session of its own, not the
// boss's or, from an older dev, the user's (Own).
func (it Item) waitingFor(boss string) bool {
	return !Own(it.On, it.Session, boss) && !OnBoss(it.On, it.Session) && it.Session == nil && it.Added >= linked
}

// A linked PR's state as Shown.PRState gives it.
const (
	PROpen   = "open"
	PRMerged = "merged"
	PRClosed = "closed"
)

// prState is the state of the GitHub PR open item it links to, as its last lookup saw it (gh's OPEN, MERGED, CLOSED
// in lower case); "" before one, or for another link.
func prState(it Item, f fact) string {
	if lookedUp(it.Link) == 0 || f.Link != it.Link {
		return ""
	}
	return strings.ToLower(f.Last.State)
}

// Lookup looks up the PRs the open items link to, those not looked up within ttl, at most limit of them (0: all),
// with view, and keeps what it finds beside the list, not in it, then ticks the --done-on items whose PR it finds so
// (Ticked): the list's Updated stays the boss's last change. A failed lookup is kept as the item's Err and tried again after ttl; a lookup older than one kept meanwhile is
// dropped; err is a file it couldn't read or write.
func (s Store) Lookup(now time.Time, ttl time.Duration, limit int, view func(url string) (sidebar.PRView, error)) error {
	var due []Item
	err := s.locked(func() error {
		f, facts, err := s.readBoth(now)
		if err != nil {
			return err
		}
		for _, it := range f.Items {
			if it.Done != 0 || lookedUp(it.Link) == 0 {
				continue
			}
			fc, ok := facts[it.key()]
			expired := !ok || fc.Link != it.Link || now.Sub(time.Unix(fc.Checked, 0)) >= ttl
			if expired && (limit == 0 || len(due) < limit) {
				due = append(due, it)
			}
		}
		return nil
	})
	if err != nil || len(due) == 0 {
		return err
	}
	began := time.Now()
	// gh runs outside the lock: a slow one mustn't hold up the list's other readers
	got := map[string]fact{}
	for _, it := range due {
		p, err := view(it.Link)
		fc := fact{Link: it.Link, Checked: now.Unix()}
		if err != nil {
			fc.Err, fc.Failing = err.Error(), now.Unix()
		} else {
			fc.Last = prSeen{State: p.State, Review: p.Review, Checks: p.Checks, At: now.Unix(), ReviewAt: now.Unix(), ChecksAt: now.Unix()}
			if !p.Ended.IsZero() {
				fc.Last.At = p.Ended.Unix()
			}
		}
		got[it.key()] = fc
	}
	return s.locked(func() error {
		// The list as it is now: an item added meanwhile keeps the facts another Lookup wrote for it
		f, facts, err := s.readBoth(now)
		if err != nil {
			return err
		}
		open := map[string]bool{}
		for _, it := range f.Items {
			if it.Done == 0 {
				open[it.key()] = true
			}
		}
		for k := range facts {
			if !open[k] {
				delete(facts, k)
			}
		}
		for k, fc := range got {
			old, ok := facts[k]
			switch {
			case !open[k], ok && old.Checked > fc.Checked:
				continue
			case fc.Err != "" && ok && old.Link == fc.Link:
				old.Checked, old.Err, old.Failing = fc.Checked, fc.Err, cmp.Or(old.Failing, fc.Failing)
				fc = old
			case fc.Err != "":
			case !ok || old.Link != fc.Link || old.First.State == "":
				fc.First = fc.Last
			default:
				fc.First, fc.Last = old.First, fc.Last.since(old.Last)
			}
			if ok {
				fc.Told = old.Told
			}
			facts[k] = fc
		}
		ticked := false
		for i, it := range f.Items {
			fc := facts[it.key()]
			if it.Done == 0 && it.DoneOn != "" && fc.Link == it.Link && reached(it.DoneOn, fc.Last) {
				// Ticked as written, after the lookups: its doneShown starts there
				tickAt := now.Add(time.Since(began))
				f.Items[i].tick(tickAt.Unix(), DoneByPR)
				if f.Items[i].Origin != nil {
					f.note(s, f.Items[i], TallyBotDone, "", tickAt)
				}
				ticked = true
				f.tell(Ticked{ID: it.ID, Text: it.Text, PR: lookedUp(it.Link), On: it.DoneOn})
			}
		}
		if ticked {
			// Not the boss's change: Updated stays
			f.journalTime = now
			if err := s.write(f); err != nil {
				return err
			}
		}
		return s.writeChecks(facts)
	})
}

// The PR states --done-on names: an item ticks by itself once a lookup finds its PR so.
const (
	OnMerged   = "merged"
	OnApproved = "approved"
	OnGreen    = "green"
)

// DoneOns are the --done-on states.
var DoneOns = []string{OnMerged, OnApproved, OnGreen}

// reached reports p, a PR as a lookup saw it, in the state on: approved or its checks passed while open; merged ticks
// any.
func reached(on string, p prSeen) bool {
	switch {
	case p.State == "MERGED":
		// Past approved and green, whatever its review or checks say
		return true
	case p.State != "OPEN":
		return false
	case on == OnApproved:
		return p.Review == "APPROVED"
	case on == OnGreen:
		return p.Checks == sidebar.CIPassed
	}
	return false
}

// checkDoneOn is why it can't have its DoneOn: not a DoneOns state, or no GitHub PR link to look up.
func (it Item) checkDoneOn() error {
	switch {
	case it.DoneOn == "":
		return nil
	case len(it.Options) > 0:
		return errors.New("done on: an ask waits on the user's answer, not a PR")
	case !slices.Contains(DoneOns, it.DoneOn):
		return fmt.Errorf("done on %q: want %s", it.DoneOn, strings.Join(DoneOns, ", "))
	case lookedUp(it.Link) == 0:
		return fmt.Errorf("done on %s: needs --link to a GitHub PR, which gh looks up", it.DoneOn)
	}
	return nil
}

// Ticked is an item that ticked by itself: on its PR's move (PR, On its --done-on), by dev's rule (Rule, its Result;
// Ends its --ends, "" for an offer dev withdrew), else at its --until time.
type Ticked struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
	PR   int    `json:"pr,omitempty"`
	On   string `json:"on,omitempty"`
	Ends string `json:"ends,omitempty"`
	Rule string `json:"rule,omitempty"`
}

// String is the tick as its boss is told it: `#8 "Second review of #415" ticked by itself: PR #415 approved (--done-on
// approved)`, `… ticked by itself: its --until time came`, or `#3 "Test v0.83.0" closed by dev: v0.93.0 replaced v0.83.0
// (#9) (--ends test:v0.83.0)`, or `#1 "Clear the manager's context?" withdrawn by dev: the manager worked on`.
func (t Ticked) String() string {
	why := "ticked by itself: its --until time came"
	switch {
	case t.Ends != "":
		why = fmt.Sprintf("%s (--ends %s)", t.Rule, t.Ends)
	case t.Rule != "":
		why = t.Rule
	case t.PR != 0:
		state := t.On
		if t.On == OnGreen {
			state = sidebar.CheckGreen
		}
		why = fmt.Sprintf("ticked by itself: PR #%d %s (--done-on %s)", t.PR, state, t.On)
	}
	if t.ID == 0 {
		// Its item left the list before a take-over renumbered it
		return fmt.Sprintf("%q %s", t.Text, why)
	}
	return fmt.Sprintf("#%d %q %s", t.ID, t.Text, why)
}

// tell keeps t for the boss to be told.
func (f *file) tell(t Ticked) { f.Ticked = append(f.Ticked, t) }

// tickedText is ticked as a reminder's lines, "" for none.
func tickedText(ticked []Ticked) string {
	if len(ticked) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[dev todo] Ticked by itself since you last heard:")
	for _, t := range ticked {
		b.WriteString("\n" + t.String())
	}
	b.WriteString("\nAdd what comes next, if anything.")
	return b.String()
}

// withTicked is reminder after ticked's lines (tickedText).
func withTicked(ticked []Ticked, reminder string) string {
	if t := tickedText(ticked); t != "" {
		return t + "\n" + reminder
	}
	return reminder
}

// TakeTicked removes and returns the items that ticked by themselves at now, those take accepts (nil: all), for their
// boss to be told once; with tell, only once tell took them.
func (s Store) TakeTicked(now time.Time, take func(Ticked) bool, tell func([]Ticked) error) ([]Ticked, error) {
	var taken []Ticked
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		f.prune(now, s.boss)
		var kept []Ticked
		for _, t := range f.Ticked {
			if take == nil || take(t) {
				taken = append(taken, t)
			} else {
				kept = append(kept, t)
			}
		}
		if len(taken) == 0 {
			return nil
		}
		if tell != nil {
			if err := tell(taken); err != nil {
				return err
			}
		}
		f.Ticked = kept
		// Not the boss's change: Updated stays
		return s.write(f)
	})
	return taken, err
}

// counter is a count in an item's text ("3 of 5"): one changing is no new item.
var counter = regexp.MustCompile(`\d+ of \d+`)

func sameBar(a, b string) bool {
	return counter.ReplaceAllString(a, "#") == counter.ReplaceAllString(b, "#")
}

// keepTold carries what old's boss was told (Nudges) over to it, which replaced it keeping its text (but for its
// "N of M" counter), link and who does it: a reason isn't told again; its PR's moves count from its next lookup, its age from now.
// With overdueOnly, one that changed those, only that it is overdue. A new Until is told anew.
func (s Store) keepTold(old, it Item, overdueOnly bool) error {
	if s.trial {
		return nil
	}
	facts, err := s.readChecks()
	if err != nil || facts[old.key()].Told == nil {
		return err
	}
	told := maps.Clone(facts[old.key()].Told)
	maps.DeleteFunc(told, func(reason string, _ int64) bool {
		if reason == toldOverdue {
			return it.Until != old.Until || it.Due != old.Due
		}
		return overdueOnly
	})
	if len(told) == 0 {
		return nil
	}
	facts[it.key()] = fact{Told: told}
	return s.writeChecks(facts)
}

// Nudge is an open item its boss is told once about: Why it may be out of date.
type Nudge struct {
	ID     int
	Text   string
	On     string
	OnBoss bool // the boss's own (OnBoss), not a worker named boss
	Why    string
}

// String is the nudge as its boss is told it: `#5 "Deploy the cache fix after #418 merges" (on Tomas): PR #418 merged 40m ago`.
func (n Nudge) String() string {
	on := ""
	switch {
	case n.OnBoss:
		on = " (yours, --on boss)"
	case n.On != "":
		on = " (on " + n.On + ")"
	}
	return fmt.Sprintf("#%d %q%s: %s", n.ID, n.Text, on, n.Why)
}

// userWaits is how long an item that waits on the user's pick goes before its boss is told it is unchanged, and again.
const userWaits = 7 * 24 * time.Hour

// waitsOnUser reports an item an open ask waits on (dev todo ask --for): the user's pick holds it.
func waitsOnUser(it Item, open []Item) bool {
	return slices.ContainsFunc(open, func(a Item) bool { return a.For == it.ID && len(a.Options) > 0 })
}

// Reasons an item's boss is told it may be out of date, besides its PR's moves (the sidebar.Check kinds).
const (
	toldGone      = "gone"
	toldUnchanged = sidebar.CheckUnchanged
	toldOverdue   = "overdue"
)

// Nudges are the open items to tell their boss about at now, each reason once, keeping that it was told: its PR
// merged, closed, approved, changes requested, checks green or failing since its first lookup; the worker it is on
// (Session) not among workers any more; unchanged for two days (as check, an ask and a dated item aside), told again
// after two more days (seven for one an open ask waits on) without a --replaces (an item waiting for a person, nothing else to check: once only, no news is no
// reason), never the user's own (Own); the user's own or an ask overdue, once per Until. workers is read only when an open item is on one; with tell, they count as told only once tell took them.
// The facts of items no longer open go.
func (s Store) Nudges(now time.Time, workers func() ([]Session, error), tell func([]Nudge) error) ([]Nudge, error) {
	var out []Nudge
	err := s.locked(func() error {
		f, facts, err := s.readBoth(now)
		if err != nil {
			return err
		}
		openItems := slices.DeleteFunc(slices.Clone(f.Items), func(it Item) bool { return it.Done != 0 })
		l := List{}
		for _, it := range openItems {
			l.Items = append(l.Items, Shown{ID: it.ID, Session: it.Session})
		}
		if err := l.MarkGone(workers); err != nil {
			return err
		}
		told := false
		boss := cmp.Or(s.boss, f.Boss)
		isOpen := map[string]bool{}
		for i, it := range openItems {
			isOpen[it.key()] = true
			fc := facts[it.key()]
			tell := func(reason, why string) {
				if fc.Told == nil {
					fc.Told = map[string]int64{}
				}
				fc.Told[reason], told = now.Unix(), true
				out = append(out, Nudge{ID: it.ID, Text: it.Text, On: it.On, OnBoss: OnBoss(it.On, it.Session), Why: why})
			}
			for _, c := range moves(it, fc) {
				if fc.Told[c.Kind] == 0 {
					tell(c.Kind, c.Long(now))
				}
			}
			if l.Items[i].Gone && fc.Told[toldGone] == 0 {
				tell(toldGone, "its session is gone")
			}
			if it.overdue(boss, now) && fc.Told[toldOverdue] == 0 {
				if it.dueOverdue(now) {
					tell(toldOverdue, "overdue since "+FormatDue(it.Due, now.Location()))
				} else {
					tell(toldOverdue, "overdue since "+time.Unix(it.Until, 0).Format(UntilLayout))
				}
			}
			// One waiting for a person is told once: no news since is no reason to tell again
			// Its PR's state is news, as check puts it first: only an unchanged check left needs no action
			c := check(it, fc, s.boss, now)
			waiting := c != nil && c.NoAction()
			// One that waits on the user's pick is told weekly, not after two days
			every := unchanged
			if waitsOnUser(it, openItems) {
				every = userWaits
			}
			since := max(it.Added, it.StartAt)
			age := now.Sub(time.Unix(since, 0))
			if it.stale(now) && !Own(it.On, it.Session, s.boss) && age >= every && now.Sub(time.Unix(fc.Told[toldUnchanged], 0)) >= every && !(waiting && fc.Told[toldUnchanged] != 0) {
				why := (&sidebar.Check{Kind: sidebar.CheckUnchanged, Since: since, Waiting: waiting}).Long(now)
				if !waiting && s.boss != "" {
					why = fmt.Sprintf("unchanged %s: dev todo show --print %s %d", sidebar.AgeSpan(age), tmux.ShellJoin(s.boss), it.ID)
				}
				tell(toldUnchanged, why)
			}
			if fc.Told != nil {
				facts[it.key()] = fc
			}
		}
		for k := range facts {
			if !isOpen[k] {
				delete(facts, k)
				told = true
			}
		}
		if !told {
			return nil
		}
		if len(out) > 0 && tell != nil {
			if err := tell(out); err != nil {
				return err
			}
		}
		return s.writeChecks(facts)
	})
	return out, err
}

// moves are the moves of its PR since its first lookup: merged or closed, its review approved or changes requested,
// its checks green or failing.
func moves(it Item, f fact) []sidebar.Check {
	pr := lookedUp(it.Link)
	first, last := f.First, f.Last
	if pr == 0 || f.Link != it.Link || first.State == "" || last.State == "" {
		return nil
	}
	// A merge or close ends the PR: its review and checks are no news then
	if kind, ok := stateMoves[last.State]; ok && last.State != first.State {
		return []sidebar.Check{{Kind: kind, PR: pr, Since: last.At}}
	}
	var out []sidebar.Check
	if kind, ok := reviewMoves[last.Review]; ok && last.Review != first.Review {
		out = append(out, sidebar.Check{Kind: kind, PR: pr, Since: last.ReviewAt})
	}
	if kind, ok := checksMoves[last.Checks]; ok && last.Checks != first.Checks {
		out = append(out, sidebar.Check{Kind: kind, PR: pr, Since: last.ChecksAt})
	}
	return out
}

// The sidebar.Check kind of each PR state, review and checks a move ends in (moves).
var (
	stateMoves  = map[string]string{"MERGED": sidebar.CheckMerged, "CLOSED": sidebar.CheckClosed}
	reviewMoves = map[string]string{"APPROVED": sidebar.CheckApproved, "CHANGES_REQUESTED": sidebar.CheckChanges}
	checksMoves = map[string]string{sidebar.CIPassed: sidebar.CheckGreen, sidebar.CIFailed: sidebar.CheckFailing}
)

// readBoth reads the list, pruned at now, and its facts.
func (s Store) readBoth(now time.Time) (file, map[string]fact, error) {
	f, err := s.read()
	if err != nil {
		return f, nil, err
	}
	f.prune(now, s.boss)
	facts, err := s.readChecks()
	return f, facts, err
}

// writeChecks writes the list's facts; none left removes the file.
func (s Store) writeChecks(facts map[string]fact) error {
	path := s.checksPath()
	if len(facts) == 0 {
		return ignoreMissing(os.Remove(path))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
