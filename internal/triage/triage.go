// Package triage keeps batches of uncertain To Do cards a bot hands the manager to check with their bosses, and the
// manager's verdict on each card (dev bot triage, dev agent triage).
package triage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

// Statuses of a batch; expired is one dropped after the bot read its verdicts, as a retry of its request gets it.
const (
	StatusPending  = "pending"
	StatusAnswered = "answered"
	StatusExpired  = "expired"
)

// Verdicts on a card.
const (
	Stale = "nieaktualne" // no longer needed: the bot may close it
	Keep  = "zostaje"     // still needed: left open
)

// Limits of a batch and its fields, in characters.
const (
	MaxCards     = 50
	maxRequestID = 80
	maxShort     = 200  // project, list, created_at, due
	maxTitle     = 300  // as todo.MaxResult
	maxLong      = 1000 // done_when, why_uncertain
	maxNote      = 300
	// keptFor is how long an answered batch stays once the bot read its verdicts.
	keptFor = 14 * 24 * time.Hour
)

// Card is one uncertain card: its project, list (boss-<project> or local_…), number and title on it, when it was made,
// its due date ("" for none), what done looks like, and why the bot isn't sure it is still needed.
type Card struct {
	Project      string `json:"project"`
	List         string `json:"list"`
	ID           int    `json:"id"`
	Title        string `json:"title"`
	CreatedAt    string `json:"created_at"`
	Due          string `json:"due"`
	DoneWhen     string `json:"done_when"`
	WhyUncertain string `json:"why_uncertain"`
}

// Verdict is the manager's word on the card List #ID, with an optional note.
type Verdict struct {
	List    string `json:"list"`
	ID      int    `json:"id"`
	Verdict string `json:"verdict"`
	Note    string `json:"note,omitempty"`
}

// Batch is one bot's hand-over of cards: pending until the manager gave a verdict on each (answered); ReadAt when the
// bot first read those (Collect).
type Batch struct {
	ID         string    `json:"id"`
	RequestID  string    `json:"request_id"`
	By         string    `json:"by"`
	CreatedAt  int64     `json:"created_at"`
	Status     string    `json:"status"`
	AnsweredAt int64     `json:"answered_at,omitempty"`
	ReadAt     int64     `json:"read_at,omitempty"`
	Cards      []Card    `json:"cards"`
	Verdicts   []Verdict `json:"verdicts,omitempty"`
}

// sent is a dropped batch's request: its id, the batch it made and its bot and cards' sum, so a late retry makes none.
type sent struct {
	RequestID string `json:"request_id"`
	BatchID   string `json:"batch_id"`
	Sum       string `json:"sum"`
}

type file struct {
	Next    int     `json:"next"`
	Batches []Batch `json:"batches"`
	Sent    []sent  `json:"sent,omitempty"`
}

// sum is a request's bot and cards, hashed.
func sum(by string, cards []Card) string {
	data, _ := json.Marshal(struct {
		By    string `json:"by"`
		Cards []Card `json:"cards"`
	}{by, cards})
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Store is the batches file of one tmux server.
type Store struct{ path string }

// Open is the store of the tmux server at socket: $XDG_STATE_HOME/dev/triage/<server key>.json.
func Open(socket string) (Store, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Store{}, err
	}
	return Store{path: filepath.Join(dir, "triage", config.ServerKey(socket)+".json")}, nil
}

// Refused is a change refused for what it asks, not a failure to read or write.
type Refused struct{ error }

func (e Refused) Unwrap() error { return e.error }

// ErrNoBatch is a batch id the store doesn't have.
var ErrNoBatch = errors.New("no triage batch")

func (s Store) read() (file, error) {
	var f file
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return f, fmt.Errorf("triage %s: %w", s.path, err)
	}
	return f, nil
}

func (s Store) update(fn func(*file) error) error {
	lock, err := openbot.LockSnapshot(s.path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	f, err := s.read()
	if err != nil {
		return err
	}
	if err := fn(&f); err != nil {
		return err
	}
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return openbot.WriteSnapshot(s.path, data, nil)
}

// List is every batch kept, oldest first.
func (s Store) List() ([]Batch, error) {
	f, err := s.read()
	return f.Batches, err
}

// Pending are the batches waiting for verdicts, oldest first.
func (s Store) Pending() ([]Batch, error) {
	all, err := s.List()
	return slices.DeleteFunc(all, func(b Batch) bool { return b.Status != StatusPending }), err
}

// Get is batch id.
func (s Store) Get(id string) (Batch, error) {
	all, err := s.List()
	if err != nil {
		return Batch{}, err
	}
	if i := slices.IndexFunc(all, func(b Batch) bool { return b.ID == id }); i >= 0 {
		return all[i], nil
	}
	return Batch{}, fmt.Errorf("%w %q", ErrNoBatch, id)
}

// Send keeps cards from bot by as a pending batch under requestID, once: the same request again returns the batch it
// made (again true), expired once dropped; one with other cards or another bot is refused. Answered batches whose
// verdicts the bot read keptFor ago go, their requests kept.
func (s Store) Send(requestID, by string, cards []Card, now time.Time) (b Batch, again bool, err error) {
	if err := CheckRequestID(requestID); err != nil {
		return Batch{}, false, Refused{err}
	}
	if err := CheckCards(cards); err != nil {
		return Batch{}, false, Refused{err}
	}
	err = s.update(func(f *file) error {
		if i := slices.IndexFunc(f.Batches, func(x Batch) bool { return x.RequestID == requestID }); i >= 0 {
			if f.Batches[i].By != by || !slices.Equal(f.Batches[i].Cards, cards) {
				return Refused{fmt.Errorf("request id %q was sent with other cards as %s", requestID, f.Batches[i].ID)}
			}
			b, again = f.Batches[i], true
			return nil
		}
		if i := slices.IndexFunc(f.Sent, func(x sent) bool { return x.RequestID == requestID }); i >= 0 {
			if f.Sent[i].Sum != sum(by, cards) {
				return Refused{fmt.Errorf("request id %q was sent with other cards as %s", requestID, f.Sent[i].BatchID)}
			}
			b, again = Batch{ID: f.Sent[i].BatchID, RequestID: requestID, By: by, Status: StatusExpired}, true
			return nil
		}
		f.Batches = slices.DeleteFunc(f.Batches, func(x Batch) bool {
			gone := x.Status == StatusAnswered && x.ReadAt != 0 && now.Sub(time.Unix(x.ReadAt, 0)) >= keptFor
			if gone {
				f.Sent = append(f.Sent, sent{RequestID: x.RequestID, BatchID: x.ID, Sum: sum(x.By, x.Cards)})
			}
			return gone
		})
		f.Next = max(f.Next, 1)
		b = Batch{ID: "tb" + strconv.Itoa(f.Next), RequestID: requestID, By: by, CreatedAt: now.Unix(), Status: StatusPending, Cards: cards}
		f.Next++
		f.Batches = append(f.Batches, b)
		return nil
	})
	return b, again, err
}

// Collect is batch id for its bot: an answered one is marked read (ReadAt) the first time, from then on kept keptFor.
func (s Store) Collect(id string, now time.Time) (b Batch, err error) {
	err = s.update(func(f *file) error {
		i := slices.IndexFunc(f.Batches, func(x Batch) bool { return x.ID == id })
		if i < 0 {
			return fmt.Errorf("%w %q", ErrNoBatch, id)
		}
		if p := &f.Batches[i]; p.Status == StatusAnswered && p.ReadAt == 0 {
			p.ReadAt = now.Unix()
		}
		b = f.Batches[i]
		return nil
	})
	return b, err
}

// Answer records verdicts on pending batch id: one on each of its cards, Stale or Keep, nothing else; the batch is
// answered. The same verdicts again on an answered batch change nothing; others are refused.
func (s Store) Answer(id string, verdicts []Verdict, now time.Time) (b Batch, err error) {
	err = s.update(func(f *file) error {
		i := slices.IndexFunc(f.Batches, func(x Batch) bool { return x.ID == id })
		if i < 0 {
			return Refused{fmt.Errorf("%w %q", ErrNoBatch, id)}
		}
		p := &f.Batches[i]
		if err := checkVerdicts(p.Cards, verdicts); err != nil {
			return Refused{err}
		}
		ordered := inCardOrder(p.Cards, verdicts)
		if p.Status == StatusAnswered {
			if !slices.Equal(p.Verdicts, ordered) {
				return Refused{fmt.Errorf("%s was answered already, with other verdicts", id)}
			}
			b = *p
			return nil
		}
		p.Verdicts, p.Status, p.AnsweredAt = ordered, StatusAnswered, now.Unix()
		b = *p
		return nil
	})
	return b, err
}

// CheckRequestID refuses an empty or over-long request id, or one with other than letters, digits and ._:-.
func CheckRequestID(id string) error {
	switch {
	case id == "":
		return errors.New("--request-id is required")
	case len(id) > maxRequestID:
		return fmt.Errorf("--request-id is %d characters, at most %d", len(id), maxRequestID)
	case strings.ContainsFunc(id, func(r rune) bool {
		return !(r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._:-", r)))
	}):
		return fmt.Errorf("--request-id %q: only letters, digits and . _ : -", id)
	}
	return nil
}

// CheckCards refuses no cards, more than MaxCards, a card twice (by list and number), or a card with a field missing,
// too long or holding control characters (a newline only in done_when and why_uncertain). Every field but due and
// done_when must say something.
func CheckCards(cards []Card) error {
	if len(cards) == 0 || len(cards) > MaxCards {
		return fmt.Errorf("a batch has 1 to %d cards, not %d", MaxCards, len(cards))
	}
	seen := map[string]bool{}
	for n, c := range cards {
		key := c.List + "#" + strconv.Itoa(c.ID)
		if seen[key] {
			return fmt.Errorf("card %d: %s is in the batch twice", n+1, key)
		}
		seen[key] = true
		if c.ID < 1 {
			return fmt.Errorf("card %d: id %d: want the item's number on its list", n+1, c.ID)
		}
		for _, f := range []struct {
			name, value string
			max         int
			empty, nl   bool
		}{
			{"project", c.Project, maxShort, false, false},
			{"list", c.List, maxShort, false, false},
			{"title", c.Title, maxTitle, false, false},
			{"created_at", c.CreatedAt, maxShort, false, false},
			{"due", c.Due, maxShort, true, false},
			{"done_when", c.DoneWhen, maxLong, true, true},
			{"why_uncertain", c.WhyUncertain, maxLong, false, true},
		} {
			if err := checkField(f.name, f.value, f.max, f.empty, f.nl); err != nil {
				return fmt.Errorf("card %d (%s): %w", n+1, key, err)
			}
		}
	}
	return nil
}

func checkField(name, value string, max int, empty, newlines bool) error {
	switch n := utf8.RuneCountInString(value); {
	case strings.TrimSpace(value) == "" && !empty:
		return fmt.Errorf("%s is empty", name)
	case n > max:
		return fmt.Errorf("%s is %d characters, at most %d", name, n, max)
	case strings.ContainsFunc(value, func(r rune) bool { return unicode.IsControl(r) && !(newlines && r == '\n') }):
		return fmt.Errorf("%s holds a control character", name)
	}
	return nil
}

// checkVerdicts refuses verdicts unless each card has exactly one, Stale or Keep, and none names another card.
func checkVerdicts(cards []Card, verdicts []Verdict) error {
	want := map[string]bool{}
	for _, c := range cards {
		want[c.List+"#"+strconv.Itoa(c.ID)] = true
	}
	got := map[string]bool{}
	for _, v := range verdicts {
		key := v.List + "#" + strconv.Itoa(v.ID)
		switch {
		case !want[key]:
			return fmt.Errorf("%s is no card of the batch", key)
		case got[key]:
			return fmt.Errorf("%s has two verdicts", key)
		case v.Verdict != Stale && v.Verdict != Keep:
			return fmt.Errorf("%s: verdict %q: want %s or %s", key, v.Verdict, Stale, Keep)
		}
		if err := checkField("note", v.Note, maxNote, true, false); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		got[key] = true
	}
	for _, c := range cards {
		if key := c.List + "#" + strconv.Itoa(c.ID); !got[key] {
			return fmt.Errorf("%s has no verdict: give one for every card", key)
		}
	}
	return nil
}

// inCardOrder is verdicts in the order of the cards they are on.
func inCardOrder(cards []Card, verdicts []Verdict) []Verdict {
	out := make([]Verdict, 0, len(verdicts))
	for _, c := range cards {
		i := slices.IndexFunc(verdicts, func(v Verdict) bool { return v.List == c.List && v.ID == c.ID })
		out = append(out, verdicts[i])
	}
	return out
}

// ParseCards reads a JSON array of cards, each with all eight fields given (due and done_when may be ""), no others.
func ParseCards(data []byte) ([]Card, error) {
	var raw []struct {
		Project      *string `json:"project"`
		List         *string `json:"list"`
		ID           *int    `json:"id"`
		Title        *string `json:"title"`
		CreatedAt    *string `json:"created_at"`
		Due          *string `json:"due"`
		DoneWhen     *string `json:"done_when"`
		WhyUncertain *string `json:"why_uncertain"`
	}
	if err := decodeStrict(data, &raw); err != nil {
		return nil, err
	}
	cards := make([]Card, len(raw))
	for n, r := range raw {
		for _, f := range []struct {
			name string
			set  bool
		}{{"project", r.Project != nil}, {"list", r.List != nil}, {"id", r.ID != nil}, {"title", r.Title != nil},
			{"created_at", r.CreatedAt != nil}, {"due", r.Due != nil}, {"done_when", r.DoneWhen != nil}, {"why_uncertain", r.WhyUncertain != nil}} {
			if !f.set {
				return nil, fmt.Errorf("card %d: %s is missing", n+1, f.name)
			}
		}
		cards[n] = Card{Project: *r.Project, List: *r.List, ID: *r.ID, Title: *r.Title, CreatedAt: *r.CreatedAt, Due: *r.Due,
			DoneWhen: *r.DoneWhen, WhyUncertain: *r.WhyUncertain}
	}
	return cards, nil
}

// ParseVerdicts reads a JSON array of verdicts: list, id and verdict each, a note optional, no other field.
func ParseVerdicts(data []byte) ([]Verdict, error) {
	var raw []struct {
		List    *string `json:"list"`
		ID      *int    `json:"id"`
		Verdict *string `json:"verdict"`
		Note    string  `json:"note"`
	}
	if err := decodeStrict(data, &raw); err != nil {
		return nil, err
	}
	out := make([]Verdict, len(raw))
	for n, r := range raw {
		if r.List == nil || r.ID == nil || r.Verdict == nil {
			return nil, fmt.Errorf("verdict %d: list, id and verdict are required", n+1)
		}
		out[n] = Verdict{List: *r.List, ID: *r.ID, Verdict: *r.Verdict, Note: strings.TrimSpace(r.Note)}
	}
	return out, nil
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("input: %w", err)
	}
	if dec.More() {
		return errors.New("input: one JSON array only")
	}
	return nil
}
