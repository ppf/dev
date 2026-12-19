package todo

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/rules"
)

// Reason field length limits, in runes (characters).
const (
	MaxKnew   = 200
	MaxBasis  = 150
	MaxUnless = 200
	MaxWhyNot = 500
)

// DecisionRef points to an earlier settled decision or user answer in a project's journal.
type DecisionRef struct {
	Project string `json:"project"`
	Seq     uint64 `json:"seq"`
}

// DecisionReason holds the four structured reason fields required when deciding or settling an ask,
// plus an optional reference to an earlier decision or answer.
type DecisionReason struct {
	Knew     string
	Why      string
	Basis    string
	Unless   string
	BasisRef *DecisionRef
}

// ParseBasisRef parses "<project>:<seq>" into a DecisionRef. Empty input returns nil, nil.
func ParseBasisRef(raw string) (*DecisionRef, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	i := strings.LastIndex(raw, ":")
	if i <= 0 || i == len(raw)-1 {
		return nil, errors.New("--basis-ref must be <project>:<seq>")
	}
	project := strings.TrimSpace(raw[:i])
	seqStr := strings.TrimSpace(raw[i+1:])
	if !openbot.ValidProjectName(project) {
		return nil, fmt.Errorf("--basis-ref: invalid project name %q", project)
	}
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil || seq == 0 {
		return nil, fmt.Errorf("--basis-ref: seq must be a positive integer")
	}
	return &DecisionRef{Project: project, Seq: seq}, nil
}

// CheckDecisionReason cleans and validates all four reason fields (and optional --type / rule: prefix / BasisRef).
// whyFlag is "--decided" for a boss's Decide or "--why" for the manager's Settle.
// Returns one combined error naming every missing flag and any length/format problem.
func CheckDecisionReason(r DecisionReason, whyFlag string, ruleNum int, needType bool, decisionType string) (DecisionReason, error) {
	r.Knew = Clean(r.Knew)
	r.Why = Clean(r.Why)
	r.Basis = Clean(r.Basis)
	r.Unless = Clean(r.Unless)

	var missing []string
	if r.Knew == "" {
		missing = append(missing, "--knew")
	}
	if r.Why == "" {
		missing = append(missing, whyFlag)
	}
	if r.Basis == "" {
		missing = append(missing, "--basis")
	}
	if r.Unless == "" {
		missing = append(missing, "--unless")
	}
	if needType && decisionType == "" {
		missing = append(missing, "--type")
	}

	var problems []string
	if len(missing) > 0 {
		problems = append(problems, fmt.Sprintf("missing %s (required: --knew <=%d, %s <=%d, --basis <=%d, --unless <=%d)",
			strings.Join(missing, ", "), MaxKnew, whyFlag, MaxResult, MaxBasis, MaxUnless))
	}
	if n := utf8.RuneCountInString(r.Knew); n > MaxKnew {
		problems = append(problems, fmt.Sprintf("--knew is %d characters, at most %d: one line", n, MaxKnew))
	}
	if n := utf8.RuneCountInString(r.Why); n > MaxResult {
		problems = append(problems, fmt.Sprintf("%s is %d characters, at most %d: one line", whyFlag, n, MaxResult))
	}
	if n := utf8.RuneCountInString(r.Basis); n > MaxBasis {
		problems = append(problems, fmt.Sprintf("--basis is %d characters, at most %d: one line", n, MaxBasis))
	}
	if n := utf8.RuneCountInString(r.Unless); n > MaxUnless {
		problems = append(problems, fmt.Sprintf("--unless is %d characters, at most %d: one line", n, MaxUnless))
	}
	if r.Basis != "" && strings.HasPrefix(strings.ToLower(r.Basis), "rule:") {
		if ruleNum == 0 {
			problems = append(problems, `--basis starting with "rule:" is refused without an active approved --rule <n>`)
		} else {
			rest := r.Basis[len("rule:"):]
			end := 0
			for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
				end++
			}
			n, err := strconv.Atoi(rest[:end])
			if err != nil || n != ruleNum {
				problems = append(problems, fmt.Sprintf("--basis rule reference must match --rule %d", ruleNum))
			}
		}
	}
	if r.BasisRef != nil {
		if !openbot.ValidProjectName(r.BasisRef.Project) || r.BasisRef.Seq == 0 {
			problems = append(problems, "--basis-ref must be <project>:<seq> with a valid project name and seq >= 1")
		}
	}
	if len(problems) > 0 {
		return r, errors.New(strings.Join(problems, "; "))
	}
	return r, nil
}

// Who decided an ask for the user (Decided.By).
const (
	DecidedManager = "manager" // the manager settled a boss's ask (Settle)
	DecidedBoss    = "boss"    // the list's boss settled it itself (Decide)
	DecidedBot     = "bot"     // an Auto Mode bot settled an open ask (AutoDecide)
)

// NotObvious is a replace's Obvious that removes the mark (dev todo ask --replaces <n> --obvious -).
const NotObvious = "-"

// Decided is an ask settled for the user with its recommended option: by whom (DecidedManager or DecidedBoss), the
// option picked and the others it was picked over (as stored), why it was obvious or easy, and when, unix seconds.
type Decided struct {
	By        string       `json:"by"`
	DecidedBy string       `json:"decided_by,omitempty"`
	Request   string       `json:"request,omitempty"` // AutoDecision.RequestID
	Commit    string       `json:"commit,omitempty"`  // AutoDecision.Commit
	Pick      string       `json:"pick"`
	Over      []string     `json:"over,omitempty"`
	Why       string       `json:"why"`
	Knew      string       `json:"knew,omitempty"`
	Basis     string       `json:"basis,omitempty"`
	Unless    string       `json:"unless,omitempty"`
	BasisRef  *DecisionRef `json:"basis_ref,omitempty"`
	At        int64        `json:"at"`
	// Unmarked: the manager settled an ask its boss hadn't marked obvious; false for a boss's decision and for older manager decisions (all marked)
	Unmarked bool `json:"unmarked,omitempty"`
	// Agent, Model: what the decider ran on, for its journal row, also one written later
	Agent string `json:"agent,omitempty"`
	Model string `json:"model,omitempty"`
	// Rule: the approved rule (id + sha256) used when the manager settled the ask by rule (R3a+)
	Rule *RuleRef `json:"rule,omitempty"`
}

func (d Decided) kind() string {
	switch {
	case d.By == DecidedBoss:
		return TallyBoss
	case d.By == DecidedBot:
		return TallyAuto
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
func (it *Item) decide(by, doneBy string, reason DecisionReason, at int64) error {
	if recommended(it.Options) != 1 {
		return fmt.Errorf("item %d has no one recommended option: the user answers it", it.ID)
	}
	i := slices.IndexFunc(it.Options, func(o string) bool { return Split(o).Recommended })
	d := &Decided{
		By:       by,
		Pick:     it.Options[i],
		Why:      reason.Why,
		Knew:     reason.Knew,
		Basis:    reason.Basis,
		Unless:   reason.Unless,
		BasisRef: reason.BasisRef,
		At:       at,
	}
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

// Settle ticks the user's own open ask id with its recommended option, decided for the user by the manager with
// structured reason fields (both marked obvious and unmarked asks), and returns it.
func (s Store) Settle(id int, question, pick string, reason DecisionReason, handOn func(Item) bool, now time.Time) (Item, error) {
	return s.SettleWithRule(id, question, pick, reason, 0, handOn, now)
}

// SettleWithRule is Settle with an optional approved rule number (ruleNum > 0).
// Communication and preference asks (ManagerOnlyTypes: draft, people, taste) are always refused without an
// active approved rule matching project scope and type, and draft asks are capped at MaxDailyRuleDrafts per day.
func (s Store) SettleWithRule(id int, question, pick string, reason DecisionReason, ruleNum int, handOn func(Item) bool, now time.Time) (Item, error) {
	if question == "" {
		return Item{}, errors.New("settling an ask needs its text")
	}
	cleanReason, err := CheckDecisionReason(reason, "--why", ruleNum, false, "")
	if err != nil {
		return Item{}, err
	}
	if cleanReason.BasisRef != nil {
		if err := s.validateBasisRef(cleanReason.BasisRef, true, now); err != nil {
			return Item{}, err
		}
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
	run := func(rv *rules.ReadView) error {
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
			marked := p.Obvious != ""
			if ruleNum != 0 {
				r, err := s.validateRuleForSettle(f, *p, ruleNum, rv, now)
				if err != nil {
					return err
				}
				ruleRef = &RuleRef{ID: r.Number, SHA256: r.SHA256}
				f.requireJournal = true
			} else {
				switch {
				case IsBossRestrictedType(p.Type):
					return fmt.Errorf("item %d has --type %s: cannot be settled without an approved active rule (--rule <n>); leave it to the user", id, p.Type)
				case p.Type == "" && strings.HasPrefix(s.boss, "boss-"):
					return fmt.Errorf("item %d has no --type: cannot settle without a technical --type (local_check, work_order, other); leave it to the user", id)
				case !marked && len(p.Options) < 2:
					return fmt.Errorf("item %d has one option, none to overrule it with: the user answers it", id)
				}
			}

			want, err := Pick(p.Options, pick)
			if err != nil {
				return err
			}
			if i := slices.IndexFunc(p.Options, func(o string) bool { return Split(o).Recommended }); i >= 0 && answerOf(p.Options, p.Options[i]) != want {
				return fmt.Errorf("item %d's recommended option is %q now, not %q: look at the list again", id, answerOf(p.Options, p.Options[i]), want)
			}
			if err := p.decide(DecidedManager, DecidedManager, cleanReason, now.Unix()); err != nil {
				return err
			}
			p.Decided.Unmarked = !marked
			p.Decided.Agent, p.Decided.Model = s.journalDeciderAgent, s.journalDeciderMod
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
	if ruleNum != 0 {
		rs := s.rulesStore
		if rs == nil {
			var rerr error
			rs, rerr = rules.DefaultStore()
			if rerr != nil {
				return it, fmt.Errorf("cannot load rules store for --rule %d: %w", ruleNum, rerr)
			}
		}
		err = s.withRuleSettleLock(func() error {
			return rs.WithReadLock(func(rv *rules.ReadView) error {
				return run(rv)
			})
		})
	} else {
		err = run(nil)
	}
	if unread != nil {
		// A failed read of the finished items is no refusal
		return it, unread
	}
	return it, err
}

// Decide puts ask it on the list ticked at once with its one recommended option, decided by the list's boss itself
// with structured reason fields (an easy decision), and returns its number: it shows under Done, for the user to overrule.
func (s Store) Decide(it Item, reason DecisionReason, now time.Time) (int, error) {
	cleanReason, err := CheckDecisionReason(reason, "--decided", 0, !it.Quiet, it.Type)
	if err != nil {
		return 0, err
	}
	if err := CheckObvious(cleanReason.Why, it.Options); err != nil {
		return 0, err
	}
	if err := checkAsk(it); err != nil {
		return 0, err
	}
	if cleanReason.BasisRef != nil {
		if err := s.validateBasisRef(cleanReason.BasisRef, s.boss == ViaManager, now); err != nil {
			return 0, err
		}
	}
	if err := it.normalizeSchedule(); err != nil {
		return 0, err
	}
	var id int
	err = s.update(now, func(f *file) error {
		if err := s.checkType(f, it, true, true); err != nil {
			return err
		}
		if len(f.Items) == 0 {
			f.Next = 1
		}
		it.UID = ""
		it.ID, it.Added, it.Created, it.On, it.Session, it.For, it.Obvious = max(f.Next, 1), now.Unix(), now.Unix(), "", nil, 0, ""
		by := DecidedBoss
		if s.boss == ViaManager {
			by = DecidedManager
		}
		if err := it.decide(by, cmp.Or(s.boss, Boss), cleanReason, now.Unix()); err != nil {
			return err
		}
		if by == DecidedManager {
			it.Decided.Unmarked = true
		}
		it.Decided.Agent, it.Decided.Model = s.journalDeciderAgent, s.journalDeciderMod
		f.Items = append(f.Items, it)
		f.note(s, it, it.Decided.kind(), "", now)
		if it.Origin != nil {
			f.note(s, it, TallyBotDone, "", now)
		}
		f.Next, id = it.ID+1, it.ID
		return nil
	})
	return id, err
}
