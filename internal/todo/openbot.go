package todo

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

type askRef struct {
	Key      string `json:"key"`
	Rev      uint64 `json:"rev"`
	Decision uint64 `json:"decision,omitempty"`
}

type journalState struct {
	openbot.Outbox
	Legacy map[string]askRef `json:"legacy,omitempty"`
}

type askOption struct {
	Label       string `json:"label"`
	Detail      string `json:"detail"`
	Recommended bool   `json:"recommended"`
}

type askSnapshot struct {
	Question     string      `json:"question"`
	Options      []askOption `json:"options"`
	Context      []string    `json:"context"`
	Details      string      `json:"details"`
	Obvious      string      `json:"obvious"`
	Link         string      `json:"link"`
	DecisionType *string     `json:"decision_type"`
	State        string      `json:"state"`
	HandOn       bool        `json:"hand_on,omitempty"`
}

type decisionData struct {
	Pick     string      `json:"pick"`
	Reason   *string     `json:"reason"`
	Kind     string      `json:"kind"`
	Snapshot askSnapshot `json:"snapshot"`
	Baseline bool        `json:"baseline,omitempty"`
}

func snapshot(it Item, state string) askSnapshot {
	options := make([]askOption, 0, len(it.Options))
	for _, option := range it.Options {
		options = append(options, askOption(Split(option)))
	}
	link := it.Link
	if u, err := url.Parse(link); err == nil && u.User != nil {
		u.User = nil
		link = u.String()
	}
	return askSnapshot{Question: it.Text, Options: options, Context: append([]string{}, it.Context...),
		Details: it.Details, Obvious: it.Obvious, Link: link, State: state, HandOn: it.HandOn != nil}
}

func openAsk(it Item, boss string) bool {
	return !it.Quiet && it.Done == 0 && len(it.Options) != 0 && Own(it.On, it.Session, boss)
}

func optionalText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func journalPick(it Item, pick string) string {
	want := Split(pick)
	match, count := "", 0
	for _, o := range it.Options {
		option := Split(o)
		if strings.EqualFold(want.Label, option.Label) && (want.Detail == "" || strings.EqualFold(want.Detail, option.Detail)) {
			match, count = option.Label, count+1
		}
	}
	if count == 1 {
		return match
	}
	return pick
}

func (s Store) WithJournalActor(actor, via string) Store {
	s.journalActor, s.journalVia = actor, via
	return s
}

type journalHooks struct {
	bossTick func() bool
	fault    func(string) error
}

func (s Store) WithBossTick(check func() bool) Store {
	s.journalHooks = &journalHooks{bossTick: check}
	return s
}

func (s Store) journalFault(phase string) error {
	if s.journalHooks != nil && s.journalHooks.fault != nil {
		return s.journalHooks.fault(phase)
	}
	return nil
}

func (s Store) WithProject(project string) Store {
	s.journalProject = project
	return s
}

func (s Store) botProject() string {
	project, ok := strings.CutPrefix(s.boss, "boss-")
	if ok {
		return project
	}
	return s.journalProject
}

func projectSwitch(project string) (p config.Project, configured bool, err error) {
	if project == "" {
		return p, false, nil
	}
	path, err := config.DefaultPath()
	if err != nil {
		return p, false, err
	}
	ps, err := config.Load(path, nil)
	if errors.Is(err, fs.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	p, configured = config.Find(ps, project)
	return p, configured, nil
}

func (s Store) writeJournal(f file) error {
	project := s.botProject()
	if !strings.HasPrefix(s.boss, "boss-") || strings.EqualFold(project, "vitay") {
		return s.writeList(f, false)
	}
	p, _, configErr := projectSwitch(project)
	if configErr != nil && f.OpenBot != nil && f.OpenBot.Enabled {
		return configErr
	}
	if !p.BotEnabled() {
		if f.OpenBot != nil {
			f.OpenBot.Enabled = false
		}
		// Pending operations belong to the source even while disabled.
		return s.writeList(f, f.OpenBot != nil)
	}
	old, err := s.read()
	if err != nil {
		return err
	}
	now := time.Now()
	if f.Updated != 0 {
		now = time.Unix(f.Updated, 0)
	}
	return s.withJournal(project, old, func(j *openbot.Journal) error {
		if err := s.recoverJournal(j, &old); err != nil {
			return err
		}
		capture := journalCapture{s: s, now: now, box: old.OpenBot}
		if err := capture.baseline(j, &old); err != nil {
			return err
		}
		f.OpenBot = capture.box
		capture.changes(old, &f)
		j.Stage(&f.OpenBot.Outbox, capture.rows)
		if err := s.journalFault("list"); err != nil {
			return err
		}
		if err := s.writeList(f, true); err != nil {
			if errors.As(err, new(openbot.Renamed)) {
				// The next recovery must sync the source before it publishes.
				return nil
			}
			return err
		}
		// The mutation is committed. A failed drain is recovered by the next
		// write or reader. Existing answer callers can complete their delivery.
		_ = s.recoverJournal(j, &f)
		return nil
	})
}

func (s Store) withJournal(project string, f file, fn func(*openbot.Journal) error) error {
	return openbot.WithJournal(filepath.Dir(filepath.Dir(s.path)), project, filepath.Base(s.path), f.OpenBot != nil, fn)
}

func (s Store) recoverJournal(j *openbot.Journal, f *file) error {
	if f.OpenBot == nil {
		return j.Recover(nil)
	}
	if len(f.OpenBot.Pending) != 0 {
		if err := s.journalFault("append"); err != nil {
			return err
		}
		if err := openbot.SyncDir(filepath.Dir(s.path)); err != nil {
			return err
		}
	}
	if err := j.Recover(&f.OpenBot.Outbox); err != nil {
		return err
	}
	if len(f.OpenBot.Pending) == 0 {
		return nil
	}
	if err := s.journalFault("ack"); err != nil {
		return err
	}
	j.Acknowledge(&f.OpenBot.Outbox)
	// Read back the committed list. The write caller's copy may still include
	// transient tally rows and already archived items.
	current, err := s.read()
	if err != nil {
		return err
	}
	current.OpenBot = f.OpenBot
	return s.writeList(current, true)
}

var ErrUnknownBotProject = errors.New("unknown OpenBot project")
var ErrBotDisabled = errors.New("OpenBot is off for this project")

func BotProject(project string) (config.Project, error) {
	p, ok, err := projectSwitch(project)
	if err == nil && !ok {
		err = ErrUnknownBotProject
	}
	return p, err
}

// BotStore resolves the same named list whether or not its boss has a live pane.
func BotStore(project, socket string) (Store, error) {
	boss := "boss-" + project
	s, err := open(config.ServerKey(socket) + "-" + sessionKey(boss))
	s.boss, s.name = boss, boss
	return s, err
}

type BotPage struct {
	Enabled bool
	Tail    uint64
	Events  []openbot.Event
}

// BotRead recovers committed rows and captures the baseline under the source lock.
// A limit of zero reads status only.
func (s Store) BotRead(after uint64, limit int, now time.Time) (page BotPage, err error) {
	p, err := BotProject(s.botProject())
	if err != nil {
		return page, err
	}
	if !p.BotEnabled() {
		if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
			if limit != 0 {
				err = ErrBotDisabled
			} else {
				err = nil
			}
			return page, err
		}
	}
	err = s.locked(func() error {
		project := s.botProject()
		p, ok, err := projectSwitch(project)
		if err != nil {
			return err
		}
		if !ok {
			return ErrUnknownBotProject
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		if !p.BotEnabled() {
			if f.OpenBot != nil && f.OpenBot.Enabled {
				f.OpenBot.Enabled = false
				if err := s.writeList(f, true); err != nil {
					return err
				}
			}
			if limit != 0 {
				return ErrBotDisabled
			}
			return nil
		}
		return s.withJournal(project, f, func(j *openbot.Journal) error {
			if err := s.recoverJournal(j, &f); err != nil {
				return err
			}
			if f.OpenBot == nil || !f.OpenBot.Enabled {
				capture := journalCapture{s: s, now: now, box: f.OpenBot}
				if err := capture.baseline(j, &f); err != nil {
					return err
				}
				f.OpenBot = capture.box
				j.Stage(&f.OpenBot.Outbox, capture.rows)
				if err := s.writeList(f, true); err != nil {
					return err
				}
				if err := s.recoverJournal(j, &f); err != nil {
					return err
				}
			}
			page = BotPage{Enabled: true, Tail: j.Tail(), Events: j.Events(after, limit)}
			return nil
		})
	})
	return page, err
}

type journalCapture struct {
	s    Store
	now  time.Time
	box  *journalState
	rows []openbot.Event
}

func (c *journalCapture) bossActor() string { return "boss:" + c.s.boss }

func (c *journalCapture) add(kind, actor, via string, it Item, at time.Time, data any) uint64 {
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err) // All payloads here are JSON-native fields.
	}
	event := openbot.Event{At: at.UTC(), Type: kind, Actor: actor, Via: via, Item: it.ID, Data: raw}
	if it.OpenBot != nil {
		event.AskKey, event.Rev = it.OpenBot.Key, it.OpenBot.Rev
	}
	c.rows = append(c.rows, event)
	return c.box.Ack + uint64(len(c.rows))
}

func newAskRef() *askRef {
	var key [16]byte
	rand.Read(key[:])
	return &askRef{Key: hex.EncodeToString(key[:]), Rev: 1}
}

func advance(ref *askRef) *askRef {
	if ref == nil {
		return newAskRef()
	}
	return &askRef{Key: ref.Key, Rev: ref.Rev + 1}
}

func legacyDecision(it Item) string {
	return fmt.Sprintf("%d:%d:%d:%s", it.ID, it.Done, it.Added, it.Text)
}

func (c *journalCapture) settle(it *Item, obvious string, baseline bool) {
	if it.OpenBot == nil {
		it.OpenBot = newAskRef()
	}
	ref := *it.OpenBot
	d := it.Decided
	at := time.Unix(cmp.Or(d.At, it.Done), 0)
	actor, via, kind := "manager", "manager", "settle"
	if d.By == DecidedBoss {
		actor, via, kind = c.bossActor(), "cli", "decide"
	} else if baseline && it.Via == "" {
		via = "baseline"
	}
	snap := snapshot(*it, "open")
	snap.Obvious = obvious
	if baseline && !d.Unmarked && d.By == DecidedManager {
		snap.Obvious = d.Why
	}
	ref.Decision = c.add("settle", actor, via, *it, at, decisionData{
		Pick: journalPick(*it, it.Answer), Reason: optionalText(d.Why), Kind: kind, Snapshot: snap, Baseline: baseline})
	it.OpenBot = &ref
}

func (c *journalCapture) baseline(j *openbot.Journal, f *file) error {
	if c.box != nil && c.box.Enabled {
		return nil
	}
	first := c.box == nil
	if first {
		c.box = &journalState{}
	}
	c.box.Enabled = true
	previous := map[string]openbot.Event{}
	var order []string
	if !first {
		for _, e := range j.Events(0, int(j.Tail())) {
			switch e.Type {
			case "ask", "ask_changed":
				var snap askSnapshot
				if err := json.Unmarshal(e.Data, &snap); err != nil {
					return err
				}
				if snap.State == "open" {
					if _, seen := previous[e.AskKey]; !seen {
						order = append(order, e.AskKey)
					}
					previous[e.AskKey] = e
				} else {
					delete(previous, e.AskKey)
				}
			case "answer", "settle", "overrule":
				delete(previous, e.AskKey)
			}
		}
	}
	for i := range f.Items {
		it := &f.Items[i]
		if !openAsk(*it, c.s.boss) {
			continue
		}
		kind := "ask"
		if it.OpenBot != nil {
			delete(previous, it.OpenBot.Key)
			kind = "ask_changed"
		}
		it.OpenBot = advance(it.OpenBot)
		c.add(kind, c.bossActor(), "baseline", *it, c.now, snapshot(*it, "open"))
	}
	for _, key := range order {
		e, ok := previous[key]
		if !ok {
			continue
		}
		delete(previous, key)
		var snap askSnapshot
		if err := json.Unmarshal(e.Data, &snap); err != nil {
			return err
		}
		snap.State = "withdrawn"
		c.add("ask_changed", "dev", "baseline", Item{ID: e.Item, OpenBot: &askRef{Key: key, Rev: e.Rev + 1}}, c.now, snap)
	}
	if !first {
		return nil
	}
	archived, err := c.s.readDone(false)
	if err != nil {
		return err
	}
	for _, it := range finished(append(slices.Clone(f.Items), archived...), c.now) {
		if it.Done == 0 || it.Decided == nil || it.Quiet {
			continue
		}
		c.settle(&it, it.Obvious, true)
		if c.box.Legacy == nil {
			c.box.Legacy = make(map[string]askRef)
		}
		c.box.Legacy[legacyDecision(it)] = *it.OpenBot
	}
	return nil
}

func (c *journalCapture) changes(before file, after *file) {
	actor, via := cmp.Or(c.s.journalActor, c.bossActor()), cmp.Or(c.s.journalVia, "cli")
	open := make(map[int]Item)
	for _, it := range before.Items {
		if openAsk(it, c.s.boss) {
			open[it.ID] = it
		}
	}
	for i := range after.Items {
		it := &after.Items[i]
		old, wasOpen := open[it.ID]
		isOpen := openAsk(*it, c.s.boss)
		if after.reopened != nil && i == len(after.Items)-1 && len(it.Options) != 0 && !it.Quiet {
			c.reopen(it, *after.reopened, via)
			continue
		}
		if wasOpen && (it.OpenBot != nil || len(it.Options) != 0) {
			delete(open, it.ID)
			it.OpenBot = old.OpenBot
		} else {
			wasOpen = false
		}
		switch {
		case it.Quiet:
			if wasOpen {
				c.withdraw(old, actor, via)
			}
		case it.Decided != nil && (wasOpen || it.Decided.By == DecidedBoss && it.Done != 0 && !hasItem(before.Items, *it)):
			c.settle(it, old.Obvious, false)
		case wasOpen && it.Done != 0 && it.Answer != "":
			via := cmp.Or(it.Via, "cli")
			actor, behalf := "user", ""
			if via == ViaManager {
				actor, behalf = "manager", "user"
			}
			c.add("answer", actor, via, *it, c.now, struct {
				Pick       string  `json:"pick"`
				Reason     *string `json:"reason"`
				OnBehalfOf string  `json:"on_behalf_of,omitempty"`
			}{journalPick(*it, it.Answer), nil, behalf})
		case wasOpen && !isOpen:
			it.OpenBot = c.withdraw(old, actor, via)
		case isOpen && !wasOpen:
			kind := "ask"
			if it.OpenBot != nil {
				kind = "ask_changed"
			}
			it.OpenBot = advance(it.OpenBot)
			c.add(kind, actor, via, *it, c.now, snapshot(*it, "open"))
		case wasOpen && askEdited(old, *it):
			it.OpenBot = advance(old.OpenBot)
			c.add("ask_changed", actor, via, *it, c.now, snapshot(*it, "open"))
		}
	}
	for _, it := range before.Items {
		if old, ok := open[it.ID]; ok {
			c.withdraw(old, actor, via)
		}
	}
	if len(after.workTicks) != 0 && c.s.journalHooks.bossTick() {
		for _, id := range after.workTicks {
			i := slices.IndexFunc(after.Items, func(it Item) bool { return it.ID == id })
			it := after.Items[i]
			if it.Quiet || len(it.Options) != 0 {
				continue
			}
			it.OpenBot = nil
			c.add("done", c.bossActor(), "cli", it, c.now, struct {
				Text   string  `json:"text"`
				Result *string `json:"result"`
			}{it.Text, optionalText(it.Result)})
		}
	}
}

func hasItem(items []Item, want Item) bool {
	return slices.ContainsFunc(items, func(it Item) bool { return sameItem(it, want) })
}

func askEdited(a, b Item) bool {
	if a.For != b.For || a.On != b.On || a.ClearOffer != b.ClearOffer ||
		!reflect.DeepEqual(snapshot(a, "open"), snapshot(b, "open")) {
		return true
	}
	return a.HandOn != nil && b.HandOn != nil &&
		(a.HandOn.TargetBoss != b.HandOn.TargetBoss || a.HandOn.BriefSHA256 != b.HandOn.BriefSHA256)
}

func (c *journalCapture) withdraw(it Item, actor, via string) *askRef {
	it.OpenBot = advance(it.OpenBot)
	c.add("ask_changed", actor, via, it, c.now, snapshot(it, "withdrawn"))
	return it.OpenBot
}

func (c *journalCapture) reopen(it *Item, orig Item, via string) {
	if orig.OpenBot == nil {
		if legacy, ok := c.box.Legacy[legacyDecision(orig)]; ok {
			orig.OpenBot = &legacy
		}
	}
	if it.Answer == "" {
		it.OpenBot = advance(orig.OpenBot)
		c.add("ask_changed", "user", via, *it, c.now, snapshot(*it, "open"))
		return
	}
	if orig.OpenBot == nil || orig.OpenBot.Decision == 0 {
		c.settle(&orig, orig.Obvious, true)
	}
	it.OpenBot = orig.OpenBot
	c.add("overrule", "user", cmp.Or(it.Via, via), *it, c.now, struct {
		DecisionSeq uint64  `json:"decision_seq"`
		FormerItem  int     `json:"former_item"`
		Was         string  `json:"was"`
		Pick        string  `json:"pick"`
		Reason      *string `json:"reason"`
	}{orig.OpenBot.Decision, orig.ID, journalPick(orig, orig.Answer), journalPick(*it, it.Answer), nil})
}
