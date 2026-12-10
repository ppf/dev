package todo

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Who decided an ask for the user (Decided.By).
const (
	DecidedManager = "manager" // the manager settled a boss's ask (Settle)
	DecidedBoss    = "boss"    // the list's boss settled it itself (Decide)
)

// NotObvious is a replace's Obvious that removes the mark (dev todo ask --replaces <n> --obvious -).
const NotObvious = "-"

// Decided is an ask settled for the user with its recommended option: by whom (DecidedManager or DecidedBoss), the
// option picked and the others it was picked over (as stored), why it was obvious or easy, and when, unix seconds.
type Decided struct {
	By   string   `json:"by"`
	Pick string   `json:"pick"`
	Over []string `json:"over,omitempty"`
	Why  string   `json:"why"`
	At   int64    `json:"at"`
	// Unmarked: the manager settled an ask its boss hadn't marked obvious; false for a boss's decision and for older manager decisions (all marked)
	Unmarked bool `json:"unmarked,omitempty"`
	// Rule: the approved rule (id + sha256) used when the manager settled the ask by rule (R3a+)
	Rule *RuleRef `json:"rule,omitempty"`
}

func (d Decided) kind() string {
	switch {
	case d.By == DecidedBoss:
		return TallyBoss
	case d.Unmarked:
		return TallyManagerUnmarked
	}
	return TallyManagerMarked
}

// OverLabels is the labels of the options d was picked over.
func (d Decided) OverLabels() []string {
	labels := make([]string, len(d.Over))
	for i, o := range d.Over {
		labels[i] = Split(o).Label
	}
	return labels
}

// CheckObvious refuses a why over MaxResult characters, or options without exactly one "(Recommended)": it is what
// gets picked. An empty why (not marked) passes.
func CheckObvious(why string, options []string) error {
	if why == "" {
		return nil
	}
	if n := utf8.RuneCountInString(why); n > MaxResult {
		return fmt.Errorf("the why of --obvious or --decided is %d characters, at most %d: one line", n, MaxResult)
	}
	if n := recommended(options); n != 1 {
		return fmt.Errorf("an ask marked --obvious or --decided needs exactly one option marked \"(Recommended)\", it has %d", n)
	}
	return nil
}

// recommended counts the options marked "(Recommended)".
func recommended(options []string) int {
	n := 0
	for _, o := range options {
		if Split(o).Recommended {
			n++
		}
	}
	return n
}

// decide ticks ask it with its one recommended option, decided for the user by by, ticked by doneBy.
func (it *Item) decide(by, doneBy, why string, at int64) error {
	if recommended(it.Options) != 1 {
		return fmt.Errorf("item %d has no one recommended option: the user answers it", it.ID)
	}
	i := slices.IndexFunc(it.Options, func(o string) bool { return Split(o).Recommended })
	d := &Decided{By: by, Pick: it.Options[i], Why: why, At: at}
	for j, o := range it.Options {
		if j != i {
			d.Over = append(d.Over, o)
		}
	}
	it.tick(at, doneBy)
	// Its why moves into Decided: a decided ask is no longer marked
	it.Answer, it.Decided, it.Obvious = answerOf(it.Options, it.Options[i]), d, ""
	return nil
}

// Settle ticks the user's own open ask id with its recommended option, decided for the user by the manager for its
// boss's obvious mark (Item.Obvious) or, unmarked, for why, and returns it.
func (s Store) Settle(id int, question, pick, why string, handOn func(Item) bool, now time.Time) (Item, error) {
	return s.SettleWithRule(id, question, pick, why, 0, handOn, now)
}

// SettleWithRule is Settle with an optional approved rule number (ruleNum > 0).
// Communication and preference asks (ManagerOnlyTypes: draft, people, taste) are always refused without an
// active approved rule matching project scope and type, and draft asks are capped at MaxDailyRuleDrafts per day.
func (s Store) SettleWithRule(id int, question, pick, why string, ruleNum int, handOn func(Item) bool, now time.Time) (Item, error) {
	if question == "" {
		return Item{}, errors.New("settling an ask needs its text")
	}
	var it Item
	var unread error
	// answered is the refusal for id once it left the list or its number went to a new item
	answered := func(f *file, other error) error {
		was, err := s.answeredItem(f, id, question, now)
		switch {
		case err != nil:
			unread = err
			return err
		case was != nil:
			return Answered{Item: *was}
		}
		return other
	}
	run := func() error {
		return s.update(now, refusing(func(f *file) error {
			if err := s.keepManagerOut(f); err != nil {
				return err
			}
			i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id })
			if i < 0 {
				return answered(f, fmt.Errorf("no open item %d", id))
			}
			p := &f.Items[i]
			switch {
			case p.Text != question:
				return answered(f, fmt.Errorf("item %d is %q now, not %q: look at the list again", id, p.Text, question))
			case p.Done != 0 && p.Answer != "":
				return Answered{Item: *p}
			case p.Done != 0:
				return fmt.Errorf("no open item %d", id)
			case len(p.Options) == 0:
				return fmt.Errorf("item %d is no question (dev todo ask)", id)
			case !Own(p.On, p.Session, s.boss):
				return fmt.Errorf("item %d is on %s, not the user's to answer", id, p.On)
			case handOn(*p):
				return fmt.Errorf("item %d is a hand-on question: the user answers it", id)
			case recommended(p.Options) != 1:
				return fmt.Errorf("item %d has no one recommended option: the user answers it", id)
			}

			var ruleRef *RuleRef
			var reason string
			marked := p.Obvious != ""
			if ruleNum != 0 {
				if why != "" && utf8.RuneCountInString(why) > MaxResult {
					return fmt.Errorf("--why is %d characters, at most %d: one line", utf8.RuneCountInString(why), MaxResult)
				}
				r, err := s.validateRuleForSettle(f, *p, ruleNum, now)
				if err != nil {
					return err
				}
				ruleRef = &RuleRef{ID: r.Number, SHA256: r.SHA256}
				reason = cmp.Or(why, p.Obvious, truncateRunes(fmt.Sprintf("rule #%d: %s", r.Number, r.Name), MaxResult))
				f.requireJournal = true
			} else {
				switch {
				case IsManagerOnlyType(p.Type):
					return fmt.Errorf("item %d has --type %s: cannot be settled without an approved active rule (--rule <n>); leave it to the user", id, p.Type)
				case p.Type == "" && strings.HasPrefix(s.boss, "boss-"):
					return fmt.Errorf("item %d has no --type: cannot settle without a technical --type (local_check, work_order, other); leave it to the user", id)
				case p.Obvious != "" && why != "":
					return fmt.Errorf("item %d is marked obvious by its boss (%s): leave out --why", id, p.Obvious)
				case p.Obvious != "":
					reason = p.Obvious
				case len(p.Options) < 2:
					return fmt.Errorf("item %d has one option, none to overrule it with: the user answers it", id)
				case why == "":
					return fmt.Errorf("item %d isn't marked obvious by its boss (dev todo ask --obvious): settle it with --why '<one line>' only when it is cheap, reversible and inside what the user agreed, else the user answers it", id)
				case utf8.RuneCountInString(why) > MaxResult:
					return fmt.Errorf("--why is %d characters, at most %d: one line", utf8.RuneCountInString(why), MaxResult)
				default:
					reason = why
				}
			}

			want, err := Pick(p.Options, pick)
			if err != nil {
				return err
			}
			if i := slices.IndexFunc(p.Options, func(o string) bool { return Split(o).Recommended }); i >= 0 && answerOf(p.Options, p.Options[i]) != want {
				return fmt.Errorf("item %d's recommended option is %q now, not %q: look at the list again", id, answerOf(p.Options, p.Options[i]), want)
			}
			if err := p.decide(DecidedManager, DecidedManager, reason, now.Unix()); err != nil {
				return err
			}
			p.Decided.Unmarked = !marked
			p.Decided.Rule = ruleRef
			f.note(s, *p, p.Decided.kind(), "", now)
			if p.Origin != nil {
				f.note(s, *p, TallyBotDone, "", now)
			}
			p.Via = ViaManager
			it = *p
			return nil
		}))
	}
	var err error
	if ruleNum != 0 {
		err = s.withRuleSettleLock(run)
	} else {
		err = run()
	}
	if unread != nil {
		// A failed read of the finished items is no refusal
		return it, unread
	}
	return it, err
}

// Decide puts ask it on the list ticked at once with its one recommended option, decided by the list's boss itself
// for why (an easy decision), and returns its number: it shows under Done, for the user to overrule.
func (s Store) Decide(it Item, why string, now time.Time) (int, error) {
	if why == "" {
		return 0, errors.New("deciding an ask needs why it is easy")
	}
	if err := CheckObvious(why, it.Options); err != nil {
		return 0, err
	}
	if err := checkAsk(it); err != nil {
		return 0, err
	}
	if err := it.normalizeSchedule(); err != nil {
		return 0, err
	}
	var id int
	err := s.update(now, func(f *file) error {
		if err := s.checkType(f, it, true, true); err != nil {
			return err
		}
		if len(f.Items) == 0 {
			f.Next = 1
		}
		it.ID, it.Added, it.Created, it.On, it.Session, it.For, it.Obvious = max(f.Next, 1), now.Unix(), now.Unix(), "", nil, 0, ""
		by := DecidedBoss
		if s.boss == ViaManager {
			by = DecidedManager
		}
		if err := it.decide(by, cmp.Or(s.boss, Boss), why, now.Unix()); err != nil {
			return err
		}
		if by == DecidedManager {
			it.Decided.Unmarked = true
		}
		f.Items = append(f.Items, it)
		f.note(s, it, it.Decided.kind(), "", now)
		f.Next, id = it.ID+1, it.ID
		return nil
	})
	return id, err
}
