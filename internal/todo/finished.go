package todo

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/sidebar"
)

const (
	// KeptFor is how long a ticked item stays among its list's finished items once it left the list: Reopen finds it
	// that long.
	KeptFor = 24 * time.Hour
	// keptMax is the most finished items a list keeps, the newest.
	keptMax = 50
)

// Finished is a ticked item that left its list (List.Finished): Assignee whose it was when ticked, by its stored shape,
// never running; DoneAt when, unix seconds; DoneBy who ticked it (Item.DoneBy).
type Finished struct {
	UID            string   `json:"uid,omitempty"`
	Gen            string   `json:"gen,omitempty"`
	Created        int64    `json:"-"`
	ID             int      `json:"id"`
	Text           string   `json:"text"`
	Link           string   `json:"link,omitempty"`
	Answer         string   `json:"answer,omitempty"`
	ViaChannel     string   `json:"via_channel,omitempty"`
	Options        []string `json:"options,omitempty"`
	Context        []string `json:"context,omitempty"`
	Details        string   `json:"details,omitempty"`
	Result         string   `json:"result,omitempty"`
	DoneBy         string   `json:"done_by,omitempty"`
	On             string   `json:"on,omitempty"`
	Assignee       Assignee `json:"assignee"`
	DoneAt         int64    `json:"done_at"`
	Quiet          bool     `json:"quiet,omitempty"`
	Decided        *Decided `json:"decided,omitempty"`
	Key            string   `json:"key,omitempty"`
	From           int      `json:"from,omitempty"`
	FromKey        string   `json:"from_key,omitempty"`
	UpdatedFrom    int      `json:"updated_from,omitempty"`
	UpdatedFromKey string   `json:"updated_from_key,omitempty"`
	UpdatedAt      int64    `json:"updated_at,omitempty"`
	Origin         *Origin  `json:"origin,omitempty"`
	ClosedBy       *Origin  `json:"closed_by,omitempty"`
	Priority       string   `json:"priority,omitempty"`
	StartAt        int64    `json:"start_at,omitempty"`
	Due            int64    `json:"due,omitempty"`
	Reopenable     bool     `json:"reopenable,omitempty"` // dev serve's board only: Reopenable
}

// Reopenable is whether the user's Reopen takes a ticked item of boss's list at now: a bot's close on any list under a
// day after its tick at doneAt (0: still on the list), else the user's own (Own), never a desktop app boss's.
func Reopenable(boss string, own bool, closedBy *Origin, doneAt int64, now time.Time) bool {
	if closedBy != nil {
		return doneAt == 0 || now.Sub(time.Unix(doneAt, 0)) < KeptFor
	}
	return own && !strings.HasPrefix(boss, "local_")
}

// Shown is f as the boards show a ticked card: in Done, its assignee as stored.
func (f Finished) Shown() Shown {
	return Shown{UID: f.UID, Gen: f.Gen, ID: f.ID, Text: f.Text, Link: f.Link, Answer: f.Answer, ViaChannel: f.ViaChannel, Options: f.Options, On: f.On, Quiet: f.Quiet, Done: true,
		Context: f.Context, Details: f.Details, Result: f.Result, DoneBy: f.DoneBy, Decided: f.Decided,
		Key: f.Key, From: f.From, FromKey: f.FromKey, UpdatedFrom: f.UpdatedFrom, UpdatedFromKey: f.UpdatedFromKey, UpdatedAt: f.UpdatedAt, Origin: f.Origin.clone(), ClosedBy: f.ClosedBy.clone(),
		Priority: f.Priority, StartAt: f.StartAt, Due: f.Due,
		Placement: Placement{Column: sidebar.ColumnDone, Assignee: f.Assignee}}
}

// donePath is the file of the list's finished items: beside the lists, not among them, as checksPath is.
func (s Store) donePath() string {
	return filepath.Join(filepath.Dir(s.path), "done", filepath.Base(s.path))
}

// readDone loads the list's finished items as stored; none without a file, nor with one that isn't JSON, so a broken
// history stops no read or write of the list. With aside, its caller holding the list's lock, such a file is moved
// aside to <file>.<unix nanoseconds>.bad, kept.
func (s Store) readDone(aside bool) ([]Item, error) {
	return s.loadDone(aside, false)
}

func (s Store) loadDone(aside, strict bool) ([]Item, error) {
	path := s.donePath()
	if s.strictBoss {
		if err := checkExactRegularFile(path); err != nil {
			return nil, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ignoreMissing(err)
	}
	var items []Item
	if err := json.Unmarshal(data, &items); err != nil {
		if strict {
			return nil, fmt.Errorf("todo %s: %w", path, err)
		}
		if aside {
			return nil, os.Rename(path, path+"."+strconv.FormatInt(time.Now().UnixNano(), 10)+".bad")
		}
		return nil, nil
	}
	loadUntil(items, s.boss)
	return items, nil
}

// keepDone adds items, ticked items its list dropped at now, to the list's finished items; its caller holds the
// list's lock. None left removes the file.
func (s Store) keepDone(items []Item, now time.Time) error {
	old, err := s.readDone(true)
	if err != nil {
		return err
	}
	return s.saveDone(finished(append(old, items...), now))
}

// saveDone writes kept as the list's finished items; its caller holds the list's lock. None left removes the file.
func (s Store) saveDone(kept []Item) error {
	path := s.donePath()
	if len(kept) == 0 {
		return ignoreMissing(os.Remove(path))
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// finished is items ticked within KeptFor of now, each once (ids restart: by id, added, done and text), newest first,
// at most keptMax besides those a bot closed: the user may undo each of those all day.
func finished(items []Item, now time.Time) []Item {
	items = slices.DeleteFunc(items, func(it Item) bool { return now.Sub(time.Unix(it.Done, 0)) >= KeptFor })
	slices.SortFunc(items, func(a, b Item) int {
		return cmp.Or(cmp.Compare(b.Done, a.Done), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Added, b.Added), strings.Compare(a.Text, b.Text), strings.Compare(a.UID, b.UID))
	})
	items = slices.CompactFunc(items, sameItem)
	ordinary := 0
	return slices.DeleteFunc(items, func(it Item) bool {
		if it.ClosedBy != nil {
			return false
		}
		ordinary++
		return ordinary > keptMax
	})
}

// sameItem reports a and b one item ticked once.
func sameItem(a, b Item) bool {
	return a.UID == b.UID && a.Gen == b.Gen && a.ID == b.ID && a.Added == b.Added && a.Done == b.Done && a.Text == b.Text
}

// resetItems keeps ticks still on display and records open bot cards lost to Set or Clear.
func (f *file) resetItems(s Store, of string, now time.Time) {
	f.pruned = now
	for _, it := range f.Items {
		if it.Done != 0 {
			f.dropped = append(f.dropped, it)
		} else if it.Origin != nil {
			f.note(s, it, TallyBotRemoved, of, now)
		}
	}
}

// shownFinished is items as boards show them, on boss's list: each assignee as a live card's by its stored shape
// (Owner.stored), read as unread so none is running.
func shownFinished(items []Item, boss string) []Finished {
	o := Owner{Name: boss, Unread: true}
	out := make([]Finished, 0, len(items))
	for _, it := range items {
		by := o.stored(Shown{On: it.On, Session: it.Session}, Own(it.On, it.Session, boss)).Assignee
		out = append(out, Finished{UID: it.UID, Gen: it.Gen, Created: cmp.Or(it.Created, it.Added), ID: it.ID, Text: it.Text, Link: it.Link, Answer: it.Answer, ViaChannel: it.ViaChannel, Options: it.Options, Context: it.Context, Details: it.Details, Result: it.Result, DoneBy: it.DoneBy, On: it.On, Assignee: by, DoneAt: it.Done, Quiet: it.Quiet, Decided: it.Decided, Key: it.Key, From: it.From, FromKey: it.FromKey, UpdatedFrom: it.UpdatedFrom, UpdatedFromKey: it.UpdatedFromKey, UpdatedAt: it.UpdatedAt, Origin: it.Origin.clone(), ClosedBy: it.ClosedBy.clone(), Priority: it.Priority, StartAt: it.StartAt, Due: it.Due})
	}
	return out
}

// Reopen puts the user's ticked item id back on the list as an open item, only while it reads text: one still shown
// (ticked under doneShown ago), else the newest finished one. It keeps its number when no item has it (numbers restart),
// else gets the next one, and its fields but those that would tick it again or no longer hold: a passed Until, DoneOn,
// the answer, its doer, start and other half. It returns the item as reopened. The list is written before the
// finished items, so a failure between keeps it twice, never none.
func (s Store) Reopen(id int, text string, now time.Time) (Item, error) {
	return s.ReopenWith(id, text, now, nil)
}

// ReopenWith calls reopened with the original item after writing the open item, under the same list lock.
func (s Store) ReopenWith(id int, text string, now time.Time, reopened func(Item)) (Item, error) {
	return s.reopen(id, text, nil, nil, reopened, now)
}

// ReopenAnswer rolls back the answer that failed to reach its recipient, while that answer is still current.
func (s Store) ReopenAnswer(answered Item, now time.Time, reopened func(Item)) (Item, error) {
	return s.reopen(answered.ID, answered.Text, &answered, nil, reopened, now)
}

// AnswerCurrent reports whether answered is still the current ticked answer on s (neither reopened nor overruled since).
func (s Store) AnswerCurrent(answered Item, now time.Time) (bool, error) {
	var current bool
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		kept, err := s.readDone(false)
		if err != nil {
			return err
		}
		matches := func(x Item) bool {
			if !sameItem(x, answered) || x.Answer != answered.Answer {
				return false
			}
			if (x.Decided == nil) != (answered.Decided == nil) {
				return false
			}
			if x.Decided != nil && (x.Decided.By != answered.Decided.By || x.Decided.Pick != answered.Decided.Pick) {
				return false
			}
			return true
		}
		if slices.ContainsFunc(f.Items, matches) {
			current = true
			return nil
		}
		if !slices.ContainsFunc(kept, matches) {
			return nil
		}
		// Guard against StillDone: Reopen/Overrule wrote the newer item into f.Items before saveDone failed.
		origCreated := cmp.Or(answered.Created, answered.Added)
		superseded := slices.ContainsFunc(f.Items, func(y Item) bool {
			return y.Text == answered.Text && y.Added > answered.Added && (y.ID == answered.ID || cmp.Or(y.Created, y.Added) == origCreated)
		})
		current = !superseded
		return nil
	})
	return current, err
}

// Overrule reopens the user's ticked item id, an ask decided for them (Decided), while it reads text, and answers it
// with pick, one of the options it was picked over (its label, or its number in the ask), in the same write: it stays
// ticked, by the user, with no Decided. It returns the item as answered and what was decided; via is where (Item.Via).
// Refused, changing nothing, for an item Reopen refuses (not the user's, ticked over a day ago), one not decided for the
// user, or a pick not among the others. A StillDone error says it is answered all the same.
func (s Store) Overrule(id int, text, pick, via string, now time.Time) (it Item, was Decided, err error) {
	lockErr := s.withRuleSettleLock(func() error {
		it, err = s.reopen(id, text, nil, func(p *Item, orig Item) (string, error) {
			if orig.Decided == nil {
				return "", Refused{fmt.Errorf("item %d wasn't decided for the user: reopen it to answer it again", id)}
			}
			was = *orig.Decided
			want := Split(Clean(pick))
			names := func(o string) bool {
				c := Split(o)
				return strings.EqualFold(c.Label, want.Label) && (want.Detail == "" || strings.EqualFold(c.Detail, want.Detail))
			}
			// As Pick reads it: an option's label, else its number in the ask, as its keys are
			if n, err := strconv.Atoi(want.Label); !slices.ContainsFunc(p.Options, names) && err == nil && n >= 1 && n <= len(p.Options) {
				want = Split(p.Options[n-1])
			}
			i := slices.IndexFunc(was.Over, names)
			if i < 0 {
				return "", Refused{fmt.Errorf("item %d's other options are %s, not %q", id, strings.Join(quoted(was.OverLabels()), ", "), pick)}
			}
			p.tick(now.Unix(), DoneByYou)
			p.Answer, p.Via = answerOf(p.Options, was.Over[i]), via
			return was.kind(), nil
		}, nil, now)
		if (err == nil || errors.As(err, new(StillDone))) && was.Rule != nil {
			decRef := ""
			if proj, ok := s.recordProject(); ok {
				decRef = fmt.Sprintf("%s:#%d", proj, id)
				if events, jerr := s.ReadJournalReadOnly(now); jerr == nil {
					for idx := len(events) - 1; idx >= 0; idx-- {
						if events[idx].Type == "overrule" && events[idx].Item == id {
							var ov overruleData
							if json.Unmarshal(events[idx].Data, &ov) == nil && ov.DecisionSeq > 0 {
								decRef = fmt.Sprintf("%s:%d", proj, ov.DecisionSeq)
								break
							}
						}
					}
				}
			}
			if perr := s.pauseRuleOnFeedback(was.Rule, "overrule", s.reason, decRef); perr != nil {
				err = StillDone{errors.Join(err, perr)}
			}
		}
		return nil
	})
	if lockErr != nil {
		return Item{}, Decided{}, lockErr
	}
	return it, was, err
}

// StillDone is a reopen's failure once the list is written: the item is reopened (or overruled), and still shows among
// the finished items too.
type StillDone struct{ error }

func (e StillDone) Unwrap() error { return e.error }

// quoted is each of ss in double quotes.
func quoted(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strconv.Quote(s)
	}
	return out
}

// reopen is Reopen, running then (when not nil) on the reopened item before it is written: its refusal writes nothing,
// the tally kind of the decision it returns is noted as an overruled event.
func (s Store) reopen(id int, text string, answered *Item, then func(p *Item, orig Item) (overruled string, err error), reopened func(Item), now time.Time) (Item, error) {
	var it Item
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		f.prune(now, s.boss)
		kept, err := s.readDone(true)
		if err != nil {
			return err
		}
		done := finished(append(slices.Clone(kept), f.dropped...), now)
		was := func(x Item) bool { return x.ID == id && x.Done != 0 && x.Text == text }
		i, j := slices.IndexFunc(f.Items, was), slices.IndexFunc(done, was)
		switch {
		case i >= 0:
			it = f.Items[i]
			f.Items = slices.Delete(f.Items, i, i+1)
			// A link its other half stores to it goes too; one to a finished item went as it left (unlinkGone)
			f.unlink(it.ID)
		case j >= 0:
			it = done[j]
		default:
			return Refused{fmt.Errorf("no ticked item %d reading %q in the last day: look at the list again", id, text)}
		}
		// A bot's close is the user's to undo whoever the item was on; an answer or overrule stays the user's own only
		if !Own(it.On, it.Session, s.boss) && !(it.ClosedBy != nil && then == nil && answered == nil) {
			return Refused{fmt.Errorf("item %d was on %s, not the user's to reopen", id, it.On)}
		}
		if answered != nil && !sameItem(it, *answered) {
			return Refused{fmt.Errorf("item %d's answer changed before it could be taken back", id)}
		}
		orig := it
		f.reopened = &orig
		f.dropped = slices.DeleteFunc(f.dropped, func(x Item) bool { return sameItem(x, orig) })
		f.Ticked = slices.DeleteFunc(f.Ticked, func(t Ticked) bool { return t.ID == orig.ID && t.Text == orig.Text })
		if slices.ContainsFunc(f.Items, func(x Item) bool { return x.ID == it.ID }) {
			it.ID = max(f.Next, 1)
		}
		// If a batch item reopens under a new ID, point open topics referencing its Key at the new ID
		if it.Key != "" && it.ID != orig.ID {
			for i := range f.Items {
				if f.Items[i].FromKey == it.Key {
					f.Items[i].From = it.ID
				}
				if f.Items[i].UpdatedFromKey == it.Key {
					f.Items[i].UpdatedFrom = it.ID
				}
			}
		}
		// A new revision resets its checks.
		it.Done, it.DoneOn, it.Answer, it.Via, it.ViaChannel, it.Relayer, it.ChatDelivery, it.Doing, it.Started, it.PartOf, it.Added = 0, "", "", "", "", nil, nil, nil, nil, 0, max(now.Unix(), it.Added+1)
		if it.HandOn != nil && it.HandOn.ApprovalID != "" {
			// The approval of the answer taken back
			h := *it.HandOn
			h.ApprovalID = ""
			it.HandOn = &h
		}
		it.Asked, it.Dropped, it.For, it.Was, it.WasAsked, it.Earlier = 0, nil, 0, nil, nil, nil
		it.Created = cmp.Or(orig.Created, orig.Added)
		// Ticked by dev, the events it ticked on don't tick it again
		if orig.DoneBy == DoneByDev {
			it.Waived = now.Unix()
		}
		// Reopened, the user answers it: no one settles it again
		it.Action = ""
		it.Result, it.DoneBy, it.Obvious, it.Decided, it.ClosedBy = "", "", "", nil, nil
		it.Origin = orig.Origin.clone()
		if it.Until != 0 && now.Unix() >= it.Until {
			it.Until = 0
		}
		if then == nil {
			on := func(n Note, x Item) bool {
				return n.Item == x.ID && n.Added >= cmp.Or(x.Created, x.Added) && n.Added <= x.Done
			}
			for i, n := range f.Notes {
				// A taken-over list's finished item may have had the number at the same time: whose note it is isn't known
				other := slices.ContainsFunc(slices.Concat(done, f.Items), func(x Item) bool { return !sameItem(x, orig) && on(n, x) })
				if n.ItemDone && on(n, orig) && !other {
					f.Notes[i].Item, f.Notes[i].ItemDone = it.ID, false
				}
			}
		} else {
			of, err := then(&it, orig)
			if err != nil {
				return err
			}
			f.note(s, it, TallyOverruled, of, now)
			if it.Origin != nil {
				f.note(s, it, TallyBotDone, "", now)
			}
		}
		f.Items = append(f.Items, it)
		f.Next = max(f.Next, it.ID+1)
		if s.trial {
			return nil
		}
		f.Updated = now.Unix()
		f.journalTime = now
		if err := s.write(f); err != nil {
			return err
		}
		if reopened != nil {
			reopened(orig)
		}
		if !slices.ContainsFunc(kept, func(x Item) bool { return sameItem(x, orig) }) {
			return nil
		}
		// write added prune's dropped items to the file: read it again
		if kept, err = s.readDone(true); err == nil {
			err = s.saveDone(slices.DeleteFunc(kept, func(x Item) bool { return sameItem(x, orig) }))
		}
		if err != nil {
			return StillDone{fmt.Errorf("#%d reopened as #%d, but it still shows in Done: %w", orig.ID, it.ID, err)}
		}
		return nil
	})
	return it, err
}
