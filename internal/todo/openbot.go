package todo

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
)

type askRef struct {
	Key      string `json:"key"`
	Rev      uint64 `json:"rev"`
	Decision uint64 `json:"decision,omitempty"`
	Project  string `json:"project,omitempty"`
}

type journalState struct {
	openbot.Outbox
	Legacy   map[string]askRef     `json:"legacy,omitempty"`
	Asks     map[string]journalAsk `json:"asks,omitempty"`
	Unbased  bool                  `json:"unbased,omitempty"`
	Baseline []Item                `json:"baseline,omitempty"`
	Relays   map[string]relay      `json:"relays,omitempty"` // the user's answers through the bot, by askRevision
}

type journalAsk struct {
	Rev              uint64         `json:"rev"`
	Open             *openbot.Event `json:"open,omitempty"`
	DecisionRev      uint64         `json:"decision_rev,omitempty"`
	DecisionSeq      uint64         `json:"decision_seq,omitempty"`
	DecisionDeferred bool           `json:"decision_deferred,omitempty"`
}

func (b *journalState) remember(rows []openbot.Event, deferredStart uint64) {
	for i, row := range rows {
		if row.AskKey == "" {
			continue
		}
		if b.Asks == nil {
			b.Asks = make(map[string]journalAsk)
		}
		ask := b.Asks[row.AskKey]
		ask.Rev = max(ask.Rev, row.Rev)
		switch row.Type {
		case "ask", "ask_changed":
			var data askSnapshot
			if json.Unmarshal(row.Data, &data) == nil && data.State == "open" {
				ask.Open = &row
			} else {
				ask.Open = nil
			}
		case "settle":
			ask.DecisionRev, ask.DecisionSeq = row.Rev, row.Seq
			ask.DecisionDeferred = deferredStart != 0
			if ask.DecisionDeferred {
				ask.DecisionSeq = deferredStart + uint64(i)
			}
			ask.Open = nil
		case "answer", "overrule":
			ask.Open = nil
		}
		b.Asks[row.AskKey] = ask
	}
}

func (b *journalState) stage(project string, after uint64, rows []openbot.Event) {
	openbot.StageAfter(project, &b.Outbox, after, rows)
	b.remember(rows, 0)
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
	Reason       *string     `json:"reason,omitempty"`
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
	if u, err := url.Parse(link); err == nil && u.Host != "" {
		changed := u.User != nil || u.Fragment != ""
		u.User = nil
		u.Fragment = ""
		u.RawFragment = ""
		query := u.Query()
		for key := range query {
			switch strings.ToLower(key) {
			case "token", "access_token", "auth", "password", "key", "api_key", "sig", "signature", "client_secret",
				"x-amz-signature", "x-amz-credential", "x-amz-security-token":
				query.Del(key)
				changed = true
			}
		}
		if changed {
			u.RawQuery = query.Encode()
			link = u.String()
		}
	}
	return askSnapshot{Question: it.Text, Options: options, Context: append([]string{}, it.Context...),
		Details: it.Details, Obvious: it.Obvious, Link: link, DecisionType: optionalText(it.Type), State: state, HandOn: it.HandOn != nil}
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
	var option askOption
	count := 0
	for _, o := range it.Options {
		parts := Split(o)
		if strings.EqualFold(want.Label, parts.Label) {
			option, count = askOption(parts), count+1
		}
	}
	if count == 1 && (want.Detail == "" || strings.EqualFold(want.Detail, option.Detail)) {
		return option.Label
	}
	return pick
}

func (s Store) WithJournalActor(actor, via string) Store {
	s.journalActor, s.journalVia = actor, via
	s.journalCaller = nil
	return s
}

func (s Store) WithJournalCaller(actor func() (string, error)) Store {
	s.journalCaller = &actor
	return s
}

func (s Store) WithJournalDevice(device *openbot.Device) Store {
	s.journalDevice = device
	return s
}

type journalHooks struct {
	bossTick func() (bool, error)
	fault    func(string) error
}

func (s Store) WithBossTick(check func() (bool, error)) Store {
	s.journalHooks = &journalHooks{bossTick: check}
	return s
}

// WithFault is s failing at fault's phases, for tests.
func (s Store) WithFault(fault func(phase string) error) Store {
	s.journalHooks = &journalHooks{fault: fault}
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
	ps, err := BotProjects()
	if err != nil {
		return p, false, err
	}
	p, configured = config.Find(ps, project)
	return p, configured, nil
}

// BotProjects loads projects.toml for its OpenBot switches. A file with no projects is an error: it may be mid-rewrite,
// and reading it as off would withdraw open asks.
func BotProjects() ([]config.Project, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	ps, err := config.Load(path, nil)
	if err == nil && len(ps) == 0 {
		err = fmt.Errorf("config: %s has no projects", path)
	}
	return ps, err
}

func (f file) botEnrolled() bool { return f.OpenBot != nil && f.OpenBot.Enabled }

func (f file) botOn(p config.Project, configErr error) bool {
	if configErr != nil {
		return f.botEnrolled()
	}
	return p.BotEnabled()
}

func (s Store) writeJournal(f file) error {
	project := s.botProject()
	if !strings.HasPrefix(s.boss, "boss-") {
		return s.writeList(f, false)
	}
	p, _, configErr := projectSwitch(project)
	if !f.botOn(p, configErr) {
		return s.writeBotOff(f)
	}
	if configErr != nil {
		s.logJournal("switch not read; list stays on", configErr)
	}
	old, err := s.read()
	if err != nil {
		return err
	}
	if s.journalCaller != nil {
		once := sync.OnceValues(*s.journalCaller)
		s.journalCaller = &once
	}
	if asksChanged(old, f, s.boss) {
		if actor, err := s.caller(); err != nil {
			return err
		} else if actor == "manager" {
			return Refused{ErrBotAsk}
		}
	}
	now := f.journalTime
	if now.IsZero() {
		now = time.Now()
	}
	write := func(j *openbot.Journal) error {
		pending, err := s.commitJournal(j, old, &f, now)
		if pending != nil {
			s.logJournal("list committed; journal recovery pending", pending)
		}
		if errors.As(err, new(openbot.Renamed)) {
			// The next recovery must sync the source before it publishes.
			s.logJournal("list rename not synced; journal recovery pending", err)
			return nil
		}
		return err
	}
	entered := false
	err = s.withJournal(project, old, true, func(j *openbot.Journal) error {
		entered = true
		if err := s.recoverJournal(j, &old); err != nil {
			s.logJournal("journal recovery pending", err)
			return write(nil)
		}
		return write(j)
	})
	if !entered && err != nil {
		s.logJournal("journal unavailable", err)
		if errors.Is(err, openbot.ErrSource) && configErr == nil {
			return s.writeBotOff(f)
		}
		return write(nil)
	}
	return err
}

// commitJournal writes f with the rows of its changes since old, in one snapshot, and publishes them to j (nil: they
// stay pending). unpublished is a failed publish of the committed change, which the next write or reader recovers.
func (s Store) commitJournal(j *openbot.Journal, old file, f *file, now time.Time) (unpublished, err error) {
	if s.journalActor, err = s.caller(); err != nil {
		return nil, err
	}
	if j == nil && old.OpenBot == nil {
		decisions, err := s.recentDecisions(old, now)
		if err != nil {
			return nil, err
		}
		old.OpenBot = &journalState{Unbased: true}
		old.OpenBot.Baseline = decisions
	}
	capture := journalCapture{s: s, now: now, box: old.OpenBot}
	if j != nil {
		capture.after = j.Tail()
	} else {
		capture.deferred = !old.OpenBot.Unbased
	}
	if err := capture.baseline(&old); err != nil {
		return nil, err
	}
	f.OpenBot = capture.box
	f.dropRelay()
	if err := capture.changes(old, f); err != nil {
		return nil, err
	}
	if capture.deferred {
		f.OpenBot.remember(capture.rows, uint64(len(f.OpenBot.Unnumbered))+1)
		f.OpenBot.Unnumbered = append(f.OpenBot.Unnumbered, capture.rows...)
	} else {
		f.OpenBot.stage(s.botProject(), capture.after, capture.rows)
	}
	if f.relay != nil {
		f.OpenBot.addRelay(*f.relay)
	}
	if err := s.journalFault("list"); err != nil {
		return nil, err
	}
	if err := s.writeList(*f, true); err != nil {
		return nil, err
	}
	// Committed: existing answer callers can complete their delivery whatever becomes of the rows.
	if j != nil {
		return s.recoverJournal(j, f), nil
	}
	return nil, nil
}

func (s Store) writeBotOff(f file) error {
	if f.OpenBot != nil {
		f.OpenBot.Enabled = false
		f.dropRelay()
	}
	// Committed pending operations stay with the source while disabled.
	err := s.writeList(f, f.OpenBot != nil)
	if errors.As(err, new(openbot.Renamed)) {
		s.logJournal("list saved; directory sync failed", err)
		return nil
	}
	return err
}

func (s Store) logJournal(message string, err error) {
	path := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", s.botProject(), "events.jsonl")
	log.Printf("dev OpenBot %s (%s): %s: %v", s.botProject(), path, message, err)
}

func (s Store) withJournal(project string, f file, create bool, fn func(*openbot.Journal) error) error {
	// List lock, then journal lock. Inbox delivery runs after both are released, but for DeliverRelays, which takes
	// the inbox lock under the list lock: never the other way round.
	return openbot.WithJournal(filepath.Dir(filepath.Dir(s.path)), project, filepath.Base(s.path), f.OpenBot != nil && !f.OpenBot.Unbased, create, fn)
}

func (s Store) messageOutbox() (string, *openbot.Outbox, error) {
	server, ok := strings.CutSuffix(filepath.Base(s.path), "-"+sessionKey(s.boss)+".json")
	if !ok {
		return "", nil, nil
	}
	path := openbot.MessagePath(filepath.Dir(filepath.Dir(s.path)), server)
	box, err := openbot.MessageOutbox(path, s.botProject())
	return path, box, err
}

func (s Store) recoverJournal(j *openbot.Journal, f *file) error {
	messagePath, messages, err := s.messageOutbox()
	if err != nil {
		return err
	}
	j.Messages = messagePath
	if f.OpenBot == nil {
		if err := j.Recover(nil, messages); err != nil {
			return err
		}
		if j.Tail() != 0 {
			f.OpenBot = &journalState{}
			j.Acknowledge(&f.OpenBot.Outbox)
			f.OpenBot.remember(j.Events(0, int(j.Tail())), 0)
		}
		return nil
	}
	if f.OpenBot.Unbased {
		if err := s.basePending(j, f, messages); err != nil {
			return err
		}
	}
	if len(f.OpenBot.Pending) != 0 {
		if err := s.journalFault("append"); err != nil {
			return err
		}
		if err := openbot.SyncDir(filepath.Dir(s.path)); err != nil {
			return err
		}
	}
	if err := j.Recover(&f.OpenBot.Outbox, messages); err != nil {
		return err
	}
	if len(f.OpenBot.Unnumbered) != 0 {
		if err := s.numberListRows(j, f); err != nil {
			return err
		}
		if err := j.Recover(&f.OpenBot.Outbox); err != nil {
			return err
		}
	}
	if messages != nil && len(messages.Unnumbered) != 0 {
		var err error
		messages, err = j.NumberMessages(messagePath)
		if err != nil {
			return err
		}
		if err := j.Recover(messages); err != nil {
			return err
		}
	}
	if f.OpenBot.Asks == nil {
		f.OpenBot.remember(j.Events(0, int(j.Tail())), 0)
	}
	if len(f.OpenBot.Pending) == 0 && f.OpenBot.Ack == j.Tail() {
		return nil
	}
	if err := s.journalFault("ack"); err != nil {
		return err
	}
	next := *f.OpenBot
	j.Acknowledge(&next.Outbox)
	return s.saveJournalState(f, &next)
}

func (s Store) numberListRows(j *openbot.Journal, f *file) error {
	next := *f.OpenBot
	next.Asks = maps.Clone(next.Asks)
	rows := slices.Clone(next.Unnumbered)
	for i := range rows {
		if err := rebaseDecision(&rows[i], j.Tail(), true); err != nil {
			return err
		}
	}
	j.Acknowledge(&next.Outbox)
	next.Unnumbered = nil
	next.stage(s.botProject(), j.Tail(), rows)
	return s.saveJournalState(f, &next)
}

func (s Store) saveJournalState(f *file, next *journalState) error {
	// Read back the committed list. The write caller's copy may still include
	// transient tally rows and already archived items.
	current, err := s.read()
	if err != nil {
		return err
	}
	current.OpenBot = next
	if err := s.writeList(current, true); err != nil {
		return err
	}
	f.OpenBot = next
	return nil
}

// basePending commits the sequence numbers before publishing any operations
// staged while the journal's tail was unknown.
func (s Store) basePending(j *openbot.Journal, f *file, messages *openbot.Outbox) error {
	if err := j.Recover(nil, messages); err != nil {
		return err
	}
	old := f.OpenBot
	next := &journalState{Legacy: maps.Clone(old.Legacy), Relays: old.Relays}
	next.Enabled = old.Enabled
	j.Acknowledge(&next.Outbox)
	next.remember(j.Events(0, int(j.Tail())), 0)
	previous := maps.Clone(next.Asks)
	pending := slices.Clone(old.Pending)
	present := make(map[string]bool)
	for i := range pending {
		row := &pending[i]
		present[row.AskKey] = true
		if err := rebaseDecision(row, j.Tail(), false); err != nil {
			return err
		}
	}
	next.stage(s.botProject(), j.Tail(), pending)
	capture := journalCapture{s: s, now: time.Now(), box: next}
	if err := capture.retireMissing(previous, present); err != nil {
		return err
	}
	if j.Tail() == 0 {
		capture.seedDecisions(old.Baseline)
	}
	next.stage(s.botProject(), capture.after, capture.rows)
	current := *f
	current.OpenBot = next
	if err := s.writeList(current, true); err != nil {
		return err
	}
	f.OpenBot = next
	return nil
}

func rebaseDecision(row *openbot.Event, offset uint64, onlyDeferred bool) error {
	if row.Type != "overrule" {
		return nil
	}
	var data overruleData
	if err := json.Unmarshal(row.Data, &data); err != nil {
		return err
	}
	if !onlyDeferred || data.DecisionDeferred {
		data.DecisionSeq += offset
		data.DecisionDeferred = false
		row.Data, _ = json.Marshal(data)
	}
	return nil
}

var ErrUnknownBotProject = errors.New("unknown OpenBot project")
var ErrBotDisabled = errors.New("OpenBot is off for this project")

// BotConfigError reports a failure to load the OpenBot switch from projects.toml.
type BotConfigError struct{ error }

func (e BotConfigError) Unwrap() error { return e.error }

func BotProject(project string) (config.Project, error) {
	p, ok, err := projectSwitch(project)
	if err != nil {
		return p, BotConfigError{err}
	}
	if !ok {
		return p, ErrUnknownBotProject
	}
	return p, nil
}

// BotStore resolves the same named list whether or not its boss has a live pane.
func BotStore(project, socket string) (Store, error) {
	boss := "boss-" + project
	s, err := open(config.ServerKey(socket) + "-" + sessionKey(boss))
	s.boss, s.name = boss, boss
	return s, err
}

// MigrateBotList lets a live boss move its earlier list before enrolment.
// Already named lists can be read even when the boss is gone.
func (s Store) MigrateBotList(c *tmux.Client) (Store, error) {
	if _, err := os.Stat(s.path); !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	target := tmux.SessionTarget(s.Boss())
	if _, err := c.Run("has-session", "-t", target); err != nil {
		// tmux reads a colon in the name as a window's
		if tmux.IsNoServer(err) || strings.Contains(err.Error(), "can't find session") || strings.Contains(err.Error(), "can't find window") {
			return s, nil
		}
		return s, err
	}
	return ForPane(c, target)
}

type BotPage struct {
	Enabled bool
	Empty   bool // no list or journal yet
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
	if p.BotEnabled() {
		create, err := s.canBindBotJournal(nil)
		if err != nil {
			return page, err
		}
		if !create {
			hasJournal, err := openbot.HasJournal(filepath.Dir(filepath.Dir(s.path)), p.Name)
			if err != nil {
				return page, err
			}
			if !hasJournal {
				return BotPage{Enabled: true, Empty: true, Events: []openbot.Event{}}, nil
			}
		}
	}
	err = s.withBotJournal(now, limit == 0, nil, nil, func(j *openbot.Journal) error {
		page = BotPage{Enabled: true, Tail: j.Tail(), Events: j.Events(after, limit)}
		return nil
	})
	return page, err
}

// WithBotMessageJournal runs under the list and journal locks. An onFault
// callback may save a boss's message while the journal is unavailable.
func (s Store) WithBotMessageJournal(now time.Time, authorize func() error, onFault func(error) error, run func(*openbot.Journal) error) error {
	return s.withBotJournal(now, false, authorize, onFault, run)
}

func (s Store) withBotJournal(now time.Time, status bool, authorize func() error, onFault func(error) error, run func(*openbot.Journal) error) error {
	p, err := BotProject(s.botProject())
	if err != nil {
		return err
	}
	if !p.BotEnabled() {
		if _, err := os.Stat(s.path); errors.Is(err, fs.ErrNotExist) {
			if !status {
				return ErrBotDisabled
			}
			return nil
		}
	}
	return s.locked(func() error {
		project := s.botProject()
		p, err := BotProject(project)
		if err != nil {
			return err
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
			if !status {
				return ErrBotDisabled
			}
			return nil
		}
		create, err := s.canBindBotJournal(authorize)
		if err != nil {
			return err
		}
		fault := func(err error) error {
			if onFault == nil || errors.Is(err, openbot.ErrSource) {
				return err
			}
			return onFault(err)
		}
		entered := false
		err = s.withJournal(project, f, create, func(j *openbot.Journal) error {
			entered = true
			if err := s.recoverJournal(j, &f); err != nil {
				return fault(err)
			}
			if f.OpenBot == nil || !f.OpenBot.Enabled {
				capture := journalCapture{s: s, now: now, box: f.OpenBot, after: j.Tail()}
				if err := capture.baseline(&f); err != nil {
					return err
				}
				f.OpenBot = capture.box
				f.OpenBot.stage(project, capture.after, capture.rows)
				if err := s.writeList(f, true); err != nil {
					return err
				}
				if err := s.recoverJournal(j, &f); err != nil {
					return fault(err)
				}
			}
			return run(j)
		})
		if !entered && err != nil {
			return fault(err)
		}
		return err
	})
}

func (s Store) canBindBotJournal(authorize func() error) (bool, error) {
	if _, err := os.Stat(s.path); !errors.Is(err, fs.ErrNotExist) {
		return err == nil, err
	}
	_, messages, err := s.messageOutbox()
	if err != nil || messages != nil {
		return messages != nil, err
	}
	if authorize == nil {
		return false, nil
	}
	return true, authorize()
}

type journalCapture struct {
	s        Store
	now      time.Time
	box      *journalState
	rows     []openbot.Event
	after    uint64
	deferred bool
}

func (c *journalCapture) sequenceBase() uint64 {
	if c.deferred {
		return uint64(len(c.box.Unnumbered))
	}
	return max(c.after, c.box.ReservedTail())
}

func (c *journalCapture) bossActor() string { return "boss:" + c.s.boss }

func (c *journalCapture) add(kind, actor, via string, it Item, at time.Time, data any) uint64 {
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err) // All payloads here are JSON-native fields.
	}
	event := openbot.Event{At: at.UTC(), Type: kind, Actor: actor, Via: via, Item: it.ID, Data: raw}
	if via == ViaPage {
		event.Device = c.s.journalDevice
	}
	if it.OpenBot != nil {
		event.AskKey, event.Rev = it.OpenBot.Key, it.OpenBot.Rev
	}
	c.rows = append(c.rows, event)
	return c.sequenceBase() + uint64(len(c.rows))
}

func newAskRef() *askRef {
	return &askRef{Key: rand.Text(), Rev: 1}
}

func (c *journalCapture) advance(ref *askRef) *askRef {
	if ref == nil {
		return newAskRef()
	}
	return &askRef{Key: ref.Key, Rev: max(ref.Rev, c.revision(ref.Key)) + 1}
}

func (c *journalCapture) revision(key string) uint64 {
	rev := c.box.Asks[key].Rev
	for _, row := range c.rows {
		if row.AskKey == key {
			rev = max(rev, row.Rev)
		}
	}
	return rev
}

func (c *journalCapture) introduce(it *Item, actor, via string) {
	kind := "ask"
	if it.OpenBot != nil && c.revision(it.OpenBot.Key) != 0 {
		kind = "ask_changed"
	}
	it.OpenBot = c.advance(it.OpenBot)
	c.add(kind, actor, via, *it, c.now, snapshot(*it, "open"))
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
	at := c.now
	if baseline {
		at = time.Unix(cmp.Or(d.At, it.Done), 0)
	}
	actor, via, kind := "manager", "manager", "settle"
	if d.By == DecidedBoss {
		actor, via, kind = c.bossActor(), "cli", "decide"
		if strings.HasPrefix(it.DoneBy, "boss-") {
			actor = "boss:" + it.DoneBy
		}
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
	ref.Project = c.s.botProject()
	it.OpenBot = &ref
}

func (c *journalCapture) baseline(f *file) error {
	if c.box != nil && c.box.Enabled {
		return nil
	}
	first := c.box == nil
	if first {
		c.box = &journalState{}
	}
	c.box.Enabled = true
	present := map[string]bool{}
	for i := range f.Items {
		it := &f.Items[i]
		if !openAsk(*it, c.s.boss) {
			continue
		}
		c.introduce(it, "dev", "baseline")
		present[it.OpenBot.Key] = true
	}
	if err := c.retireMissing(c.box.Asks, present); err != nil {
		return err
	}
	if first {
		decisions, err := c.s.recentDecisions(*f, c.now)
		if err != nil {
			return err
		}
		c.seedDecisions(decisions)
	}
	return nil
}

func (c *journalCapture) retireMissing(previous map[string]journalAsk, present map[string]bool) error {
	var missing []openbot.Event
	for key, ask := range previous {
		if ask.Open != nil && !present[key] {
			missing = append(missing, *ask.Open)
		}
	}
	slices.SortFunc(missing, func(a, b openbot.Event) int { return cmp.Compare(a.Seq, b.Seq) })
	for _, e := range missing {
		var snap askSnapshot
		if err := json.Unmarshal(e.Data, &snap); err != nil {
			return err
		}
		snap.State = "withdrawn"
		ref := c.advance(&askRef{Key: e.AskKey, Rev: e.Rev})
		c.add("ask_changed", "dev", "baseline", Item{ID: e.Item, OpenBot: ref}, c.now, snap)
	}
	return nil
}

func (s Store) recentDecisions(f file, now time.Time) ([]Item, error) {
	archived, err := s.readDone(false)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(finished(append(slices.Clone(f.Items), archived...), now),
		func(it Item) bool { return it.Done == 0 || it.Decided == nil || it.Quiet }), nil
}

func (c *journalCapture) seedDecisions(items []Item) {
	for _, it := range items {
		key := legacyDecision(it)
		if _, ok := c.box.Legacy[key]; ok {
			continue
		}
		c.settle(&it, it.Obvious, true)
		if c.box.Legacy == nil {
			c.box.Legacy = make(map[string]askRef)
		}
		c.box.Legacy[key] = *it.OpenBot
	}
}

func (c *journalCapture) changes(before file, after *file) error {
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
				c.withdraw(old, actor, via, "")
			}
		case it.Decided != nil && (wasOpen || it.Decided.By == DecidedBoss && it.Done != 0 && !hasItem(before.Items, *it)):
			c.settle(it, old.Obvious, false)
		case wasOpen && it.Done != 0 && it.Answer != "":
			via := cmp.Or(it.Via, "cli")
			actor, behalf := "user", ""
			switch via {
			case ViaManager:
				actor, behalf = "manager", "user"
			case ViaBot:
				actor, behalf = openbot.MessagePeer, "user"
			}
			c.add("answer", actor, via, *it, c.now, answerData{journalPick(*it, it.Answer), optionalText(c.s.reason), behalf, after.answerQuote})
		case wasOpen && !isOpen:
			if it.DoneBy == DoneByDev || it.DoneBy == DoneByUntil || it.DoneBy == DoneByPR {
				it.OpenBot = c.withdraw(old, "dev", "cli", it.Result)
			} else {
				it.OpenBot = c.withdraw(old, actor, via, it.Result)
			}
		case isOpen && !wasOpen:
			c.introduce(it, actor, via)
		case wasOpen && askEdited(old, *it, before.Items, after.Items):
			it.OpenBot = c.advance(old.OpenBot)
			c.add("ask_changed", actor, via, *it, c.now, snapshot(*it, "open"))
		}
	}
	for _, it := range before.Items {
		if old, ok := open[it.ID]; ok {
			c.withdraw(old, actor, via, "")
		}
	}
	if len(after.workTicks) != 0 {
		eligible, err := c.s.journalHooks.bossTick()
		if err != nil {
			return fmt.Errorf("cannot verify who ticked work for OpenBot: %w", err)
		}
		if !eligible {
			return nil
		}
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
	return nil
}

type answerData struct {
	Pick       string  `json:"pick"`
	Reason     *string `json:"reason"`
	OnBehalfOf string  `json:"on_behalf_of,omitempty"`
	Quote      string  `json:"quote,omitempty"`
}

func hasItem(items []Item, want Item) bool {
	return slices.ContainsFunc(items, func(it Item) bool { return sameItem(it, want) })
}

// askEdited reports ask a of before edited to b of after. Its link cleared as the item it is for left (unlinkGone) is no edit.
func askEdited(a, b Item, before, after []Item) bool {
	if i := slices.IndexFunc(before, func(it Item) bool { return it.ID == a.For }); b.For == 0 && (i < 0 ||
		!slices.ContainsFunc(after, func(it Item) bool { return it.ID == a.For && it.Added == before[i].Added })) {
		a.For = 0
	}
	if a.For != b.For || a.On != b.On || a.ClearOffer != b.ClearOffer ||
		!reflect.DeepEqual(snapshot(a, "open"), snapshot(b, "open")) {
		return true
	}
	return a.HandOn != nil && b.HandOn != nil &&
		(a.HandOn.TargetBoss != b.HandOn.TargetBoss || a.HandOn.BriefSHA256 != b.HandOn.BriefSHA256)
}

func (c *journalCapture) withdraw(it Item, actor, via, reason string) *askRef {
	it.OpenBot = c.advance(it.OpenBot)
	snap := snapshot(it, "withdrawn")
	snap.Reason = optionalText(reason)
	c.add("ask_changed", actor, via, it, c.now, snap)
	return it.OpenBot
}

func (c *journalCapture) reopen(it *Item, orig Item, via string) {
	if orig.OpenBot == nil {
		if legacy, ok := c.box.Legacy[legacyDecision(orig)]; ok {
			orig.OpenBot = &legacy
		}
	}
	if it.Answer == "" {
		it.OpenBot = orig.OpenBot
		c.introduce(it, cmp.Or(c.s.journalActor, "user"), via)
		return
	}
	seq, deferred := c.decisionSequence(orig.OpenBot)
	if seq == 0 {
		c.settle(&orig, orig.Obvious, true)
		seq = orig.OpenBot.Decision
		deferred = c.deferred
		if c.box.Legacy == nil {
			c.box.Legacy = make(map[string]askRef)
		}
		c.box.Legacy[legacyDecision(orig)] = *orig.OpenBot
	}
	it.OpenBot = orig.OpenBot
	c.add("overrule", "user", cmp.Or(it.Via, via), *it, c.now,
		overruleData{DecisionSeq: seq, FormerItem: orig.ID, Was: journalPick(orig, orig.Answer), Pick: journalPick(*it, it.Answer), Reason: optionalText(c.s.reason), DecisionDeferred: deferred})
}

func (c *journalCapture) decisionSequence(ref *askRef) (uint64, bool) {
	if ref == nil || ref.Project != c.s.botProject() {
		return 0, false
	}
	for i, row := range c.rows {
		if row.Type == "settle" && row.AskKey == ref.Key && row.Rev == ref.Rev {
			return c.sequenceBase() + uint64(i+1), c.deferred
		}
	}
	ask := c.box.Asks[ref.Key]
	if ask.DecisionRev == ref.Rev {
		return ask.DecisionSeq, ask.DecisionDeferred
	}
	return 0, false
}

type overruleData struct {
	DecisionSeq      uint64  `json:"decision_seq"`
	FormerItem       int     `json:"former_item"`
	Was              string  `json:"was"`
	Pick             string  `json:"pick"`
	Reason           *string `json:"reason"`
	DecisionDeferred bool    `json:"decision_deferred,omitempty"`
}
