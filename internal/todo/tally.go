package todo

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
)

// The kinds of event the tally log keeps (Event.Kind, Event.Of).
const (
	TallyAnswered        = "answered"         // an ask was answered with the user's pick, whichever way it reached dev
	TallyBoss            = "boss"             // a boss settled its own ask (Decide)
	TallyManagerMarked   = "manager-marked"   // the manager settled an ask its boss marked obvious
	TallyManagerUnmarked = "manager-unmarked" // the manager settled an unmarked ask, for a why
	TallyOverruled       = "overruled"        // the user overruled a settled ask; Of is the kind it was
	TallyBotAdded        = "bot-added"        // a bot added an item
	TallyBotDone         = "bot-done"         // an item with non-nil Origin was ticked done
	TallyBotClosed       = "bot-closed"       // a bot ticked an item (dev bot todo done); Origin is the bot, Reason why
	TallyBotRemoved      = "bot-removed"      // Set or Clear dropped an open bot item
	TallyBotStarted      = "bot-started"      // a bot started an existing item (dev bot todo start); Origin is the starting bot
	TallyAuto            = "auto"             // an Auto Mode bot settled an open ask
)

// Event is one line of the tally log: when (unix seconds), whose list, the item's number and text hash, what happened
// (Of: for an overrule, the kind of the decision overruled).
type Event struct {
	UID       string  `json:"uid,omitempty"`
	DoneBy    string  `json:"done_by,omitempty"`
	Result    string  `json:"result,omitempty"`
	At        int64   `json:"at"`
	Boss      string  `json:"boss"`
	ID        int     `json:"id"`
	Hash      string  `json:"hash"`
	Kind      string  `json:"kind"`
	Of        string  `json:"of,omitempty"`
	Channel   string  `json:"channel,omitempty"`
	Origin    *Origin `json:"origin,omitempty"`
	Reason    string  `json:"reason,omitempty"`
	RequestID string  `json:"request_id,omitempty"`
}

// tallyPath is the append-only log of every list's events, beside the lists.
func tallyPath() (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "todo", "tally.jsonl"), nil
}

// note queues an event for it on s's list, written with the list (write); not for a test item
// except bot provenance events, which are always recorded.
func (f *file) note(s Store, it Item, kind, of string, now time.Time) {
	f.noteBoss(cmp.Or(s.boss, s.name), it, kind, of, now)
}

// TextHash identifies the title without storing it in the tally.
func TextHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:6])
}

func (f *file) noteBoss(boss string, it Item, kind, of string, now time.Time) {
	if it.Quiet && kind != TallyBotAdded && kind != TallyBotDone && kind != TallyBotClosed && kind != TallyBotRemoved && kind != TallyBotStarted {
		return
	}
	e := Event{At: now.Unix(), Boss: boss, ID: it.ID, UID: it.UID, Hash: TextHash(it.Text), Kind: kind, Of: of, Channel: it.ViaChannel, Origin: it.Origin.clone()}
	if kind == TallyBotClosed || kind == TallyBotDone {
		e.DoneBy, e.Result = it.DoneBy, it.Result
	}
	if kind == TallyBotClosed {
		e.Origin, e.Reason = it.ClosedBy.clone(), it.Result
	}
	if kind == TallyBotStarted && it.Started != nil && it.Started.Via == ViaBot {
		e.Origin = &Origin{Kind: "bot", Name: it.Started.By}
		e.RequestID = it.Started.RequestID
	}
	f.events = append(f.events, e)
}

// RecordBotStarted appends a single TallyBotStarted event to tally.jsonl after a bot start commits.
func (s Store) RecordBotStarted(it Item, now time.Time) error {
	var f file
	f.note(s, it, TallyBotStarted, "", now)
	return appendEvents(f.events)
}

// appendEvents appends events to the tally log, one line each, in one write.
// If the log already ends mid-line without a newline, it prepends one under an
// exclusive lock so existing bytes stay intact and the new record starts on a new line.
func appendEvents(events []Event) error {
	if len(events) == 0 {
		return nil
	}
	path, err := tallyPath()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteByte('\n')
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return errors.Join(err, f.Close())
	}
	// Deduplicate TallyBotStarted events by RequestID under the tally flock so crash retries never double-log.
	needDedupe := slices.ContainsFunc(events, func(e Event) bool {
		return e.Kind == TallyBotStarted && e.RequestID != ""
	})
	if needDedupe {
		seen := map[string]bool{}
		if _, err := f.Seek(0, 0); err != nil {
			return errors.Join(err, f.Close())
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var existing struct {
				Kind      string `json:"kind"`
				RequestID string `json:"request_id"`
			}
			if json.Unmarshal(line, &existing) == nil && existing.Kind == TallyBotStarted && existing.RequestID != "" {
				seen[existing.RequestID] = true
			}
		}
		if err := sc.Err(); err != nil {
			return errors.Join(err, f.Close())
		}
		buf.Reset()
		buf.WriteByte('\n')
		kept := 0
		for _, e := range events {
			if e.Kind == TallyBotStarted && e.RequestID != "" {
				if seen[e.RequestID] {
					continue
				}
				seen[e.RequestID] = true
			}
			line, err := json.Marshal(e)
			if err != nil {
				return errors.Join(err, f.Close())
			}
			buf.Write(line)
			buf.WriteByte('\n')
			kept++
		}
		if kept == 0 {
			return f.Close()
		}
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	out := buf.Bytes()[1:]
	if info.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
			return errors.Join(err, f.Close())
		}
		if last[0] != '\n' {
			out = buf.Bytes()
		}
	}
	if _, err := f.Write(out); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

// ReadEvents is the tally log's events; none without a log.
func ReadEvents() ([]Event, error) {
	events, _, err := readEvents(nil)
	return events, err
}

// readEvents is the events of allowed lists (nil: all) and the time of the first of them, 0 for none: another list's
// gives nothing away. A line with no readable header is still an error.
func readEvents(allowed func(list string) bool) ([]Event, int64, error) {
	path, err := tallyPath()
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, ignoreMissing(err)
	}
	defer func() { _ = f.Close() }()
	var events []Event
	var since int64
	sc := bufio.NewScanner(f)
	n := 1
	for ; sc.Scan(); n++ {
		if allowed != nil {
			var header struct {
				Boss string `json:"boss"`
				At   int64  `json:"at"`
			}
			if err := json.Unmarshal(sc.Bytes(), &header); err != nil {
				return nil, 0, fmt.Errorf("%s line %d: %w", path, n, err)
			}
			if !allowed(header.Boss) {
				continue
			}
		}
		var e Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, 0, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		if len(events) == 0 {
			since = e.At
		}
		events = append(events, e)
	}
	if err := sc.Err(); err != nil {
		return nil, 0, fmt.Errorf("%s line %d: %w", path, n, err)
	}
	return events, since, nil
}

// Count is one list's tally: asks the user answered, settled by the boss itself, settled by the manager (marked
// obvious, unmarked), overruled by the user of each of the three kinds, and the asks open now.
type Count struct {
	Answered        int `json:"answered"`
	BossSettled     int `json:"boss_settled"`
	ManagerMarked   int `json:"manager_marked"`
	ManagerUnmarked int `json:"manager_unmarked"`
	AutoSettled     int `json:"auto_settled,omitempty"`
	OverruledBoss   int `json:"overruled_boss"`
	OverruledMarked int `json:"overruled_manager_marked"`
	OverruledUnmark int `json:"overruled_manager_unmarked"`
	OverruledAuto   int `json:"overruled_auto,omitempty"`
	Open            int `json:"open"`
}

func (c *Count) add(o Count) {
	c.Answered += o.Answered
	c.BossSettled += o.BossSettled
	c.ManagerMarked += o.ManagerMarked
	c.ManagerUnmarked += o.ManagerUnmarked
	c.AutoSettled += o.AutoSettled
	c.OverruledBoss += o.OverruledBoss
	c.OverruledMarked += o.OverruledMarked
	c.OverruledUnmark += o.OverruledUnmark
	c.OverruledAuto += o.OverruledAuto
	c.Open += o.Open
}

type ListCount struct {
	Boss string `json:"boss"`
	Count
}

// Tally is the tally of the events at or after since (unix seconds), one row per list in name order, with open asks
// per list (open) added, and the total of all of them.
func Tally(events []Event, open map[string]int, since int64) (rows []ListCount, total Count) {
	by := map[string]*Count{}
	row := func(boss string) *Count {
		if by[boss] == nil {
			by[boss] = &Count{}
		}
		return by[boss]
	}
	for _, e := range events {
		if e.At < since {
			continue
		}
		switch e.Kind {
		case TallyAnswered:
			row(e.Boss).Answered++
		case TallyBoss:
			row(e.Boss).BossSettled++
		case TallyManagerMarked:
			row(e.Boss).ManagerMarked++
		case TallyManagerUnmarked:
			row(e.Boss).ManagerUnmarked++
		case TallyAuto:
			row(e.Boss).AutoSettled++
		case TallyOverruled:
			switch e.Of {
			case TallyBoss:
				row(e.Boss).OverruledBoss++
			case TallyManagerMarked:
				row(e.Boss).OverruledMarked++
			case TallyManagerUnmarked:
				row(e.Boss).OverruledUnmark++
			case TallyAuto:
				row(e.Boss).OverruledAuto++
			}
		}
	}
	for boss, n := range open {
		row(boss).Open = n
	}
	for boss, c := range by {
		rows = append(rows, ListCount{Boss: boss, Count: *c})
		total.add(*c)
	}
	slices.SortFunc(rows, func(a, b ListCount) int { return cmp.Compare(a.Boss, b.Boss) })
	return rows, total
}

// OpenAsks counts the user's open asks on a list (not a test item's).
func (l List) OpenAsks(boss string) int {
	n := 0
	for _, it := range l.Items {
		if it.OpenAsk(boss) {
			n++
		}
	}
	return n
}

// OpenAsk reports it, on boss's list, an open ask of the user's (not a test item's).
func (it Shown) OpenAsk(boss string) bool {
	return !it.Done && len(it.Options) > 0 && !it.Quiet && Own(it.On, it.Session, boss)
}
