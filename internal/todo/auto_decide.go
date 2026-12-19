package todo

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AutoDecision holds the validated inputs for committing an Auto Mode decision on an open ask.
type AutoDecision struct {
	ItemID    int
	AskKey    string
	Rev       uint64
	Pick      string
	Reason    string
	DecidedBy string
	// RequestID finds the decision again on a repeat.
	RequestID string
	CheckItem func(Item) error
}

// AutoDecisionResult is returned after an Auto Mode decision is durably written to the list and events.jsonl.
type AutoDecisionResult struct {
	Item   Item
	Seq    uint64
	AskKey string
	Rev    uint64
	// Repeat: this request settled the ask before; nothing was written now.
	Repeat bool
}

// ItemRev returns the card's journal revision when available, else its asked/added timestamp.
func ItemRev(it Item) uint64 {
	if it.OpenBot != nil && it.OpenBot.Rev > 0 {
		return it.OpenBot.Rev
	}
	return uint64(max(cmp.Or(it.Asked, it.Added), 0))
}

// ItemAskKey returns the card's journal ask key, or "" if not yet assigned.
func ItemAskKey(it Item) string {
	if it.OpenBot != nil {
		return it.OpenBot.Key
	}
	return ""
}

// BotView is it as a bot reads it: credentials and sensitive URL parameters removed, as in the OpenBot journal.
func BotView(it Item) Item {
	context := make([]string, len(it.Context))
	for i, line := range it.Context {
		context[i] = sanitizeText(line)
	}
	it.Context, it.Details, it.Link = context, sanitizeText(it.Details), sanitizeLink(it.Link)
	return it
}

// OpenAskItems returns raw open asks waiting on the user, ensuring journal ask keys/revisions exist first.
func (s Store) OpenAskItems(now time.Time) ([]Item, error) {
	if _, err := s.ReadJournal(now); err != nil {
		return nil, err
	}
	var out []Item
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		if f.MovedTo != "" {
			return nil
		}
		f.prune(now, s.boss)
		for _, it := range f.Items {
			if openAsk(it, s.boss) {
				out = append(out, it)
			}
		}
		return nil
	})
	return out, err
}

// AutoDecide atomically re-verifies the open ask's revision and gate under the list lock,
// ticks it as decided by Auto Mode, and commits the decision event to events.jsonl (via: "auto", actor: "bot") with the
// note its boss gets (DeliverRelays). CheckItem runs last, right before the write.
func (s Store) AutoDecide(in AutoDecision, now time.Time) (AutoDecisionResult, error) {
	if in.ItemID < 1 {
		return AutoDecisionResult{}, errors.New("item id must be positive")
	}
	if in.Rev == 0 {
		return AutoDecisionResult{}, errors.New("rev is required")
	}
	if in.AskKey == "" {
		return AutoDecisionResult{}, errors.New("ask key is required")
	}
	reason := Clean(in.Reason)
	if reason == "" {
		return AutoDecisionResult{}, errors.New("reason is required")
	}
	decidedBy := strings.TrimSpace(in.DecidedBy)
	if decidedBy == "" {
		return AutoDecisionResult{}, errors.New("decided_by is required")
	}
	s = s.WithJournalActor("bot", ViaAuto)

	var res AutoDecisionResult
	err := s.locked(func() error {
		ts := now
		if ts.IsZero() {
			ts = time.Now()
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		finished, err := s.readDone(false)
		if err != nil {
			return err
		}
		for _, it := range slices.Concat(f.Items, finished) {
			if in.settled(it, decidedBy) {
				res = AutoDecisionResult{Item: it, Seq: it.OpenBot.Decision, AskKey: in.AskKey, Rev: in.Rev, Repeat: true}
				return nil
			}
		}
		f.prune(ts, s.boss)
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == in.ItemID })
		if i < 0 {
			return Refused{fmt.Errorf("no open item %d", in.ItemID)}
		}
		p := &f.Items[i]
		switch {
		case p.Done != 0:
			return Refused{ErrStaleAsk}
		case p.Quiet || len(p.Options) == 0 || !Own(p.On, p.Session, s.boss):
			return Refused{fmt.Errorf("item %d is not an open user question", in.ItemID)}
		case ItemAskKey(*p) != in.AskKey:
			return Refused{ErrStaleAsk}
		case ItemRev(*p) != in.Rev:
			return Refused{ErrStaleAsk}
		}
		switch {
		case IsBossRestrictedType(p.Type):
			return Refused{fmt.Errorf("item %d has --type %s: cannot be settled by Auto Mode; leave it to the user", in.ItemID, p.Type)}
		case p.Type == "":
			return Refused{fmt.Errorf("item %d has no --type: cannot settle without a technical --type; leave it to the user", in.ItemID)}
		case recommended(p.Options) != 1:
			return Refused{fmt.Errorf("item %d has no one recommended option: the user answers it", in.ItemID)}
		case p.Obvious == "" && len(p.Options) < 2:
			return Refused{fmt.Errorf("item %d has one option, none to overrule it with: the user answers it", in.ItemID)}
		}
		if err := p.droppedPick(in.Pick); err != nil {
			return Refused{err}
		}
		answer, err := Pick(p.Options, in.Pick)
		if err != nil {
			return Refused{err}
		}
		recIdx := slices.IndexFunc(p.Options, func(o string) bool { return Split(o).Recommended })
		recAnswer := answerOf(p.Options, p.Options[recIdx])
		matchedIdx := -1
		for idx, o := range p.Options {
			if strings.EqualFold(answerOf(p.Options, o), answer) {
				matchedIdx = idx
				break
			}
		}
		if matchedIdx < 0 {
			return Refused{fmt.Errorf("item %d has no option matching %q", in.ItemID, in.Pick)}
		}
		if matchedIdx != recIdx {
			return Refused{fmt.Errorf("item %d's recommended option is %q, not %q", in.ItemID, recAnswer, answer)}
		}
		if in.CheckItem != nil {
			if err := in.CheckItem(*p); err != nil {
				return err
			}
		}
		pickedRaw := p.Options[recIdx]
		var over []string
		for idx, o := range p.Options {
			if idx != recIdx {
				over = append(over, o)
			}
		}
		marked := p.Obvious != ""
		p.tick(ts.Unix(), DecidedBot)
		p.Answer = recAnswer
		p.Via = ViaAuto
		p.Earlier = nil
		p.Obvious = ""
		p.Decided = &Decided{
			By:        DecidedBot,
			DecidedBy: decidedBy,
			Request:   in.RequestID,
			Pick:      pickedRaw,
			Over:      over,
			Why:       reason,
			At:        ts.Unix(),
			Unmarked:  !marked,
			Agent:     "bot",
		}
		f.note(s, *p, TallyAuto, "", ts)
		if p.Origin != nil {
			f.note(s, *p, TallyBotDone, "", ts)
		}
		f.requireJournal = true
		f.relay = &RelayNote{Item: p.ID, Text: p.Text, Answer: recAnswer, Auto: decidedBy}
		f.Updated = ts.Unix()
		f.journalTime = ts
		if err := s.write(f); err != nil {
			return err
		}
		if committed, err := s.read(); err == nil {
			for _, it := range committed.Items {
				if it.ID == p.ID && it.Done == p.Done && it.Answer == p.Answer {
					res.Item = it
					if it.OpenBot != nil {
						res.Seq = it.OpenBot.Decision
						res.AskKey = it.OpenBot.Key
						res.Rev = it.OpenBot.Rev
					}
					return nil
				}
			}
		}
		res.Item = *p
		res.AskKey = ItemAskKey(*p)
		res.Rev = ItemRev(*p)
		if p.OpenBot != nil {
			res.Seq = p.OpenBot.Decision
		}
		return nil
	})
	return res, err
}

// settled reports it as the ask in names, settled by the same request before.
func (in AutoDecision) settled(it Item, decidedBy string) bool {
	if in.RequestID == "" || it.Done == 0 || it.ID != in.ItemID || it.OpenBot == nil || it.OpenBot.Key != in.AskKey || it.OpenBot.Rev != in.Rev ||
		it.Decided == nil || it.Decided.By != DecidedBot || it.Decided.DecidedBy != decidedBy || it.Decided.Request != in.RequestID {
		return false
	}
	answer, err := Pick(it.Options, in.Pick)
	return err == nil && strings.EqualFold(answer, it.Answer)
}
