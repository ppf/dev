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
	CheckItem func(Item) error
}

// AutoDecisionResult is returned after an Auto Mode decision is durably written to the list and events.jsonl.
type AutoDecisionResult struct {
	Item   Item
	Seq    uint64
	AskKey string
	Rev    uint64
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
// ticks it as decided by Auto Mode, and commits the decision event to events.jsonl (via: "auto", actor: "bot").
func (s Store) AutoDecide(in AutoDecision, now time.Time) (AutoDecisionResult, error) {
	if in.ItemID < 1 {
		return AutoDecisionResult{}, errors.New("item id must be positive")
	}
	if in.Rev == 0 {
		return AutoDecisionResult{}, errors.New("rev is required")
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
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		f.prune(now, s.boss)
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
		case in.AskKey != "" && ItemAskKey(*p) != in.AskKey:
			return Refused{ErrStaleAsk}
		case ItemRev(*p) != in.Rev:
			return Refused{ErrStaleAsk}
		}
		if in.CheckItem != nil {
			if err := in.CheckItem(*p); err != nil {
				return err
			}
		}
		if err := p.droppedPick(in.Pick); err != nil {
			return Refused{err}
		}
		answer, err := Pick(p.Options, in.Pick)
		if err != nil {
			return Refused{err}
		}
		pickedRaw := answer
		var over []string
		matched := false
		for _, o := range p.Options {
			if !matched && (strings.EqualFold(Split(o).Label, answer) || answerOf(p.Options, o) == answer) {
				pickedRaw = o
				matched = true
			} else {
				over = append(over, o)
			}
		}
		p.tick(now.Unix(), DecidedBot)
		p.Answer = answer
		p.Via = ViaAuto
		p.Earlier = nil
		p.Obvious = ""
		p.Decided = &Decided{
			By:        DecidedBot,
			DecidedBy: decidedBy,
			Pick:      pickedRaw,
			Over:      over,
			Why:       reason,
			At:        now.Unix(),
			Unmarked:  true,
			Agent:     "bot",
		}
		f.note(s, *p, TallyAuto, "", now)
		if p.Origin != nil {
			f.note(s, *p, TallyBotDone, "", now)
		}
		f.requireJournal = true
		f.Updated = now.Unix()
		f.journalTime = now
		if err := s.write(f); err != nil {
			return err
		}
		committed, err := s.read()
		if err != nil {
			return err
		}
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
		res.Item = *p
		return nil
	})
	return res, err
}
