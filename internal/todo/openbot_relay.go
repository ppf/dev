package todo

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

// ErrStaleAsk refuses a relay for an ask that isn't open at the revision the user answered.
var ErrStaleAsk = errors.New("stale ask")

// Relay is the user's answer to the ask with Key at Rev as OpenBot passes it on: their pick, their exact words, and why
// when they said so.
type Relay struct {
	Key              string
	Rev              uint64
	Pick, Quote, Why string
}

// RelayReceipt is a committed relay: its journal row, and ID, its stable key. Known is false for one whose delivery
// state an older dev dropped from the list; Waits reports its boss not told yet. Item is the ask as this call ticked it,
// zero for a repeat.
type RelayReceipt struct {
	ID           string
	Seq          uint64
	Known, Waits bool
	Item         Item
}

// RelayNote is a committed relay, or an Auto Mode decision of bot Auto, its boss wasn't told of yet. Box is the inbox a delivery chose, "" before one did.
type RelayNote struct {
	Item   int    `json:"item"`
	Text   string `json:"text"`
	Answer string `json:"answer"`
	Quote  string `json:"quote"`
	Auto   string `json:"auto,omitempty"`
	Commit string `json:"commit,omitempty"` // with Auto: AutoDecision.Commit
	Box    string `json:"box,omitempty"`
}

// relay is a committed relay in the list: Note until it is in its boss's inbox.
type relay struct {
	Seq  uint64     `json:"seq"`
	Note *RelayNote `json:"note,omitempty"`
}

func askRevision(key string, rev uint64) string { return key + "/" + strconv.FormatUint(rev, 10) }

// addRelay keeps note with its answer's row, staged in the same write.
func (b *journalState) addRelay(note RelayNote) {
	kind := "answer"
	if note.Auto != "" {
		kind = "settle"
	}
	i := len(b.Pending) - 1
	for b.Pending[i].Type != kind || b.Pending[i].Item != note.Item {
		i--
	}
	b.Relays = maps.Clone(b.Relays)
	if b.Relays == nil {
		b.Relays = map[string]relay{}
	}
	b.Relays[askRevision(b.Pending[i].AskKey, b.Pending[i].Rev)] = relay{b.Pending[i].Seq, &note}
}

// dropRelay drops the undelivered note of the answer a reopen takes back.
func (f *file) dropRelay() {
	if f.reopened == nil || f.reopened.OpenBot == nil {
		return
	}
	id := askRevision(f.reopened.OpenBot.Key, f.reopened.OpenBot.Rev)
	if r, ok := f.OpenBot.Relays[id]; ok {
		f.OpenBot.Relays[id] = relay{Seq: r.Seq}
	}
}

// RelayBot ticks the open ask with in's key and revision with the user's answer, given via OpenBot. The answer, its
// journal row and its undelivered note are one write (DeliverRelays); a broken journal refuses it before that. The same
// relay again gives the first receipt. ready runs right before a new answer is committed. committed is nil when the
// outcome isn't known; an error with true says the row isn't published yet.
func (s Store) RelayBot(in Relay, handOn func(Item) bool, ready func() error, now time.Time) (r RelayReceipt, committed *bool, err error) {
	s = s.WithReason(in.Why).WithJournalActor(openbot.MessagePeer, ViaBot)
	var unpublished error
	err = s.withBotJournal(now, false, nil, nil, func(j *openbot.Journal) error {
		committed = new(bool)
		old, err := s.read()
		if err != nil {
			return err
		}
		seq, err := s.relayed(j, in)
		if err != nil {
			return err
		}
		id := askRevision(in.Key, in.Rev)
		if seq != 0 {
			*committed = true
			was, known := old.OpenBot.Relays[id]
			r = RelayReceipt{ID: id, Seq: seq, Known: known, Waits: was.Note != nil}
			return nil
		}
		if err := s.refuseMoved(old); err != nil {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		f.prune(now, s.boss)
		p, err := s.relayAsk(&f, in, handOn)
		if err != nil {
			return Refused{err}
		}
		if err := p.droppedPick(in.Pick); err != nil {
			return Refused{err}
		}
		answer, err := Pick(p.Options, in.Pick)
		if err != nil {
			return Refused{err}
		}
		if err := ready(); err != nil {
			return err
		}
		p.tick(now.Unix(), DoneByYou)
		p.Answer, p.Via, p.Earlier = answer, ViaBot, nil
		f.answerQuote = in.Quote
		f.note(s, *p, TallyAnswered, "", now)
		if p.Origin != nil {
			f.note(s, *p, TallyBotDone, "", now)
		}
		f.Updated = now.Unix()
		f.relay = &RelayNote{Item: p.ID, Text: p.Text, Answer: answer, Quote: in.Quote}
		unpublished, err = s.commitJournal(j, old, &f, now)
		if errors.As(err, new(openbot.Renamed)) {
			committed = nil
		}
		if err != nil {
			return err
		}
		*committed = true
		r = RelayReceipt{id, f.OpenBot.Relays[id].Seq, true, true, *p}
		return nil
	})
	return r, committed, errors.Join(err, unpublished)
}

func (s Store) relayAsk(f *file, in Relay, handOn func(Item) bool) (*Item, error) {
	i := slices.IndexFunc(f.Items, func(it Item) bool { return it.OpenBot != nil && it.OpenBot.Key == in.Key })
	if i < 0 || f.Items[i].OpenBot.Rev != in.Rev || !openAsk(f.Items[i], s.boss) {
		return nil, ErrStaleAsk
	}
	p := &f.Items[i]
	switch {
	case p.HandOn != nil || handOn(*p):
		return nil, fmt.Errorf("item %d is a hand-on card: the user answers it on the board", p.ID)
	case p.ClearOffer:
		return nil, fmt.Errorf("item %d offers to clear the manager: the user answers it on the board", p.ID)
	}
	return p, nil
}

// relayed is the journal row of in's answer when OpenBot passed on the same one before, 0 for none.
func (s Store) relayed(j *openbot.Journal, in Relay) (uint64, error) {
	var asked Item
	for _, e := range j.Events(0, int(j.Tail())) {
		if e.AskKey != in.Key || e.Rev != in.Rev {
			continue
		}
		switch e.Type {
		case "ask", "ask_changed":
			var snap askSnapshot
			if err := json.Unmarshal(e.Data, &snap); err != nil {
				return 0, err
			}
			asked.Options = nil
			for _, o := range snap.Options {
				asked.Options = append(asked.Options, Choice(o).String())
			}
		case "answer":
			if e.Actor != openbot.MessagePeer {
				return 0, Refused{ErrStaleAsk}
			}
			var was answerData
			if err := json.Unmarshal(e.Data, &was); err != nil {
				return 0, err
			}
			pick, err := Pick(asked.Options, in.Pick)
			if err != nil || journalPick(asked, pick) != was.Pick || in.Quote != was.Quote ||
				!sameText(optionalText(s.reason), was.Reason) {
				return 0, Refused{errors.New("the ask was already answered through OpenBot with different input")}
			}
			return e.Seq, nil
		}
	}
	return 0, nil
}

func sameText(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// DeliverRelays puts each committed relay the list's boss wasn't told of in its inbox box, whatever the switch says now.
// enqueue adds note to inbox box under its stable id; had reports one that inbox took already. The inbox is saved in
// the list first, so a retry after a crash asks the same one, also once the boss has a new inbox.
func (s Store) DeliverRelays(box string, had func(box, id string) (bool, error), enqueue func(id string, note RelayNote) error) error {
	f, err := s.read()
	if err != nil || !f.relaysWait() {
		return err
	}
	return s.locked(func() error {
		f, err := s.read()
		if err != nil || !f.relaysWait() {
			return err
		}
		if err := openbot.SyncDir(filepath.Dir(s.path)); err != nil {
			return err
		}
		ids := slices.SortedFunc(maps.Keys(f.OpenBot.Relays), func(a, b string) int {
			return cmp.Compare(f.OpenBot.Relays[a].Seq, f.OpenBot.Relays[b].Seq)
		})
		for _, id := range ids {
			r := f.OpenBot.Relays[id]
			if r.Note == nil {
				continue
			}
			told := false
			if r.Note.Box != "" {
				if told, err = had(r.Note.Box, id); err != nil {
					return err
				}
			}
			if !told {
				if r.Note.Box != box {
					r.Note.Box = box
					if err := s.writeList(f, true); err != nil {
						return err
					}
				}
				if err := s.journalFault("inbox"); err != nil {
					return err
				}
				if err := enqueue(id, *r.Note); err != nil {
					return err
				}
			}
			if err := s.journalFault("delivered"); err != nil {
				return err
			}
			f.OpenBot.Relays[id] = relay{Seq: r.Seq}
			if err := s.writeList(f, true); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f file) relaysWait() bool {
	if f.OpenBot == nil {
		return false
	}
	for _, r := range f.OpenBot.Relays {
		if r.Note != nil {
			return true
		}
	}
	return false
}
