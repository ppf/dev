package todo

import (
	"cmp"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
)

// BotCard is one bot's own submission. Only the list and its recent history have the title.
type BotCard struct {
	UID      string  `json:"uid"`
	List     string  `json:"list,omitempty"`
	ID       int     `json:"id,omitempty"`
	Hash     string  `json:"hash,omitempty"`
	Match    string  `json:"match,omitempty"`
	State    string  `json:"state"`
	AddedAt  int64   `json:"added_at,omitempty"`
	DoneAt   int64   `json:"done_at,omitempty"`
	DoneBy   string  `json:"done_by,omitempty"`
	Result   string  `json:"result,omitempty"`
	ClosedBy *Origin `json:"closed_by"`
	Text     string  `json:"text,omitempty"`
	Source   string  `json:"source,omitempty"`
}

type cardKey struct {
	uid, list, hash string
	id              int
}

func (c BotCard) key() cardKey {
	if c.UID != "" {
		return cardKey{uid: c.UID}
	}
	return cardKey{list: c.List, id: c.ID, hash: c.Hash}
}

// BotCards are by's cards as dev todo --all shows them, and the full history of the lists history takes (nil: none):
// the tally, finished items that outlived their list, and desktop app lists. It reads the tally first, then overlays
// finished and open cards. A reopen or takeover can change the number, title and list while keeping the uid.
func BotCards(socket, by string, history func(list string) (bool, error), now time.Time) ([]BotCard, int64, error) {
	var events []Event
	var since int64
	if history == nil {
		history = func(string) (bool, error) { return false, nil }
	} else {
		var err error
		if events, since, err = readEvents(history); err != nil {
			return nil, 0, err
		}
	}
	cards := tallyCards(events, by)
	legacy := legacyAdds(cards)
	lists, err := botLists(socket, true)
	if err != nil {
		return nil, 0, err
	}
	for _, bl := range lists {
		full, err := history(bl.Name)
		if err != nil {
			return nil, 0, err
		}
		if !full && (bl.Kind == KindDesktop || bl.doneOnly) {
			continue
		}
		l, err := bl.Store.readCardList(now)
		if err != nil {
			return nil, 0, err
		}
		put := func(it Shown, added, done int64, source string) {
			if it.Origin == nil || it.Origin.Name != by {
				return
			}
			c := BotCard{UID: it.UID, List: bl.Name, ID: it.ID, Hash: TextHash(it.Text), Text: it.Text, Source: source, State: "open", AddedAt: added}
			k := c.key()
			old := cards[k]
			c.AddedAt = cmp.Or(added, old.AddedAt)
			if c.UID == "" {
				prev := legacy[legacyAdd{c.AddedAt, c.Hash}]
				if prev != k && cards[prev].Source == "tally" {
					delete(cards, prev)
				}
			}
			if it.Done {
				if old.State == "open" || old.Source == "finished" && old.DoneAt >= done {
					return
				}
				c.State, c.DoneAt, c.DoneBy, c.Result, c.ClosedBy = "done", done, it.DoneBy, it.Result, it.ClosedBy
				if it.ClosedBy != nil {
					c.State = "closed_by_bot"
				}
			}
			cards[k] = c
		}
		for _, it := range l.Finished {
			added := it.Created
			if !full {
				added = 0 // dev todo --all doesn't show it
			}
			put(it.Shown(), added, it.DoneAt, "finished")
		}
		for _, it := range l.Items {
			put(it, cmp.Or(it.Created, it.Added), it.DoneAt, "list")
		}
	}
	out := make([]BotCard, 0, len(cards))
	for _, c := range cards {
		c.Match = "uid"
		if c.UID == "" {
			c.Match = "id+hash"
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b BotCard) int {
		return cmp.Or(cmp.Compare(b.AddedAt, a.AddedAt), cmp.Compare(a.List, b.List), cmp.Compare(a.ID, b.ID), cmp.Compare(a.UID, b.UID), cmp.Compare(a.Hash, b.Hash))
	})
	return out, since, nil
}

// A tick publishes history before dropping the listed card. A reopen
// publishes the list before removing history. Both replace the list by
// rename, so retry if the two reads straddled a different list version.
func (s Store) readCardList(now time.Time) (List, error) {
	for range 3 {
		// Pin the inode so two quick replacements cannot reuse it.
		f, err := os.Open(s.path)
		if ignoreMissing(err) != nil {
			return List{}, err
		}
		var before os.FileInfo
		if f != nil {
			defer func() { _ = f.Close() }()
			before, err = f.Stat()
			if err != nil {
				return List{}, err
			}
		}
		l, err := s.readList(now, true)
		if err != nil {
			return List{}, err
		}
		after, err := os.Stat(s.path)
		if ignoreMissing(err) != nil {
			return List{}, err
		}
		if before == nil && after == nil || os.SameFile(before, after) {
			return l, nil
		}
	}
	return List{}, errors.New("todo list kept changing while reading bot cards")
}

type legacyAdd struct {
	at   int64
	hash string
}

// Reopen and takeover can renumber a legacy card. Use the bot's original
// add second and title hash only when they identify a single tally entry.
func legacyAdds(cards map[cardKey]BotCard) map[legacyAdd]cardKey {
	adds := map[legacyAdd]cardKey{}
	for k, c := range cards {
		if c.UID != "" || c.AddedAt == 0 || c.Hash == "" {
			continue
		}
		id := legacyAdd{c.AddedAt, c.Hash}
		if _, exists := adds[id]; exists || c.State == "removed" {
			k = cardKey{}
		}
		adds[id] = k
	}
	return adds
}

func tallyCards(events []Event, by string) map[cardKey]BotCard {
	cards := make(map[cardKey]BotCard)
	for i, e := range events {
		if !(strings.HasPrefix(e.Boss, "boss-") || strings.HasPrefix(e.Boss, "local_")) {
			continue
		}
		c := BotCard{UID: e.UID, List: e.Boss, ID: e.ID, Hash: e.Hash, Source: "tally"}
		k := c.key()
		old, known := cards[k]
		// bot-closed names the closer, never proof of ownership. DoneBot appends
		// it immediately before the owner's bot-done, including on legacy cards.
		if e.Kind == TallyBotClosed {
			if known && e.UID != "" {
				c.AddedAt, c.State, c.DoneAt, c.DoneBy, c.Result, c.ClosedBy = old.AddedAt, "closed_by_bot", e.At, e.DoneBy, cmp.Or(e.Result, e.Reason), e.Origin
				cards[k] = c
			}
			continue
		}
		if e.Origin == nil || e.Origin.Name != by {
			continue
		}
		switch e.Kind {
		case TallyBotAdded:
			c.AddedAt, c.State = e.At, "unknown"
		case TallyBotDone, TallyBotRemoved:
			c.AddedAt, c.DoneAt, c.DoneBy, c.Result = old.AddedAt, e.At, e.DoneBy, e.Result
			c.State = "done"
			if e.Kind == TallyBotRemoved {
				c.State = "removed"
			} else if i > 0 {
				prev := events[i-1]
				if prev.Kind == TallyBotClosed && prev.At == e.At && prev.UID == e.UID && prev.ID == e.ID && prev.Hash == e.Hash && prev.Boss == e.Boss {
					c.State, c.ClosedBy, c.Result = "closed_by_bot", prev.Origin, cmp.Or(prev.Result, prev.Reason, e.Result)
				}
			}
		default:
			continue
		}
		cards[k] = c
	}
	return cards
}
