package todo

import (
	"bufio"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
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
	BotLeads  bool                  `json:"bot_leads,omitempty"`
	BotPaused bool                  `json:"bot_paused,omitempty"`
	Legacy    map[string]askRef     `json:"legacy,omitempty"`
	Asks      map[string]journalAsk `json:"asks,omitempty"`
	Unbased   bool                  `json:"unbased,omitempty"`
	Baseline  []Item                `json:"baseline,omitempty"`
	Relays    map[string]relay      `json:"relays,omitempty"` // the user's answers through the bot, by askRevision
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
			b.rememberIdentity(row, ask.DecisionSeq)
		case "answer", "overrule":
			ask.Open = nil
			b.rememberIdentity(row, 0)
		}
		b.Asks[row.AskKey] = ask
	}
}

func (b *journalState) rememberIdentity(row openbot.Event, decisionSeq uint64) {
	key, ref, ok := eventIdentity(row, decisionSeq)
	if !ok {
		return
	}
	if b.Legacy == nil {
		b.Legacy = make(map[string]askRef)
	}
	b.Legacy[key] = ref
}

func (b *journalState) pruneLegacy(now time.Time) {
	if len(b.Legacy) == 0 || now.IsZero() {
		return
	}
	for k := range b.Legacy {
		if done := legacyKeyDone(k); done > 0 && now.Sub(time.Unix(done, 0)) >= 2*KeptFor {
			delete(b.Legacy, k)
		}
	}
}

func legacyKeyDone(key string) int64 {
	key = strings.TrimPrefix(key, "settle:")
	key = strings.TrimPrefix(key, "user:")
	_, rest, ok := strings.Cut(key, ":")
	if !ok {
		return 0
	}
	doneStr, _, ok := strings.Cut(rest, ":")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(doneStr, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func eventIdentity(row openbot.Event, decisionSeq uint64) (string, askRef, bool) {
	switch row.Type {
	case "settle":
		var data decisionData
		if json.Unmarshal(row.Data, &data) != nil || data.ItemDone == 0 {
			return "", askRef{}, false
		}
		seq := decisionSeq
		if seq == 0 {
			seq = row.Seq
		}
		key := fmt.Sprintf("settle:%d:%d:%d:%s", row.Item, data.ItemDone, data.ItemAdded, data.Snapshot.Question)
		return key, askRef{Key: row.AskKey, Rev: row.Rev, Decision: seq, Project: row.Project}, true
	case "answer":
		var data answerData
		if json.Unmarshal(row.Data, &data) != nil || data.ItemDone == 0 {
			return "", askRef{}, false
		}
		key := fmt.Sprintf("user:%d:%d:%d:%s", row.Item, data.ItemDone, data.ItemAdded, data.Snapshot.Question)
		return key, askRef{Key: row.AskKey, Rev: row.Rev, Project: row.Project}, true
	case "overrule":
		var data overruleData
		if json.Unmarshal(row.Data, &data) != nil || data.ItemDone == 0 {
			return "", askRef{}, false
		}
		key := fmt.Sprintf("user:%d:%d:%d:%s", row.Item, data.ItemDone, data.ItemAdded, data.Question)
		return key, askRef{Key: row.AskKey, Rev: row.Rev, Project: row.Project}, true
	}
	return "", askRef{}, false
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
	Pick       string       `json:"pick"`
	Reason     *string      `json:"reason"`
	DecidedBy  string       `json:"decided_by,omitempty"`
	OnBehalfOf string       `json:"on_behalf_of,omitempty"`
	Knew       *string      `json:"knew,omitempty"`
	Basis      *string      `json:"basis,omitempty"`
	Unless     *string      `json:"unless,omitempty"`
	BasisRef   *DecisionRef `json:"basis_ref,omitempty"`
	Kind       string       `json:"kind"`
	Snapshot   askSnapshot  `json:"snapshot"`
	ItemAdded  int64        `json:"item_added"`
	ItemDone   int64        `json:"item_done"`
	Agent      string       `json:"agent"`
	Model      string       `json:"model"`
	Rule       *RuleRef     `json:"rule,omitempty"`
	Baseline   bool         `json:"baseline,omitempty"`
	Imported   bool         `json:"imported,omitempty"`
	Superseded bool         `json:"superseded,omitempty"`
}

func snapshot(it Item, state string) askSnapshot {
	options := make([]askOption, 0, len(it.Options))
	for _, option := range it.Options {
		options = append(options, askOption(Split(option)))
	}
	context := make([]string, len(it.Context))
	for i, line := range it.Context {
		context[i] = sanitizeText(line)
	}
	return askSnapshot{
		Question:     it.Text,
		Options:      options,
		Context:      context,
		Details:      sanitizeText(it.Details),
		Obvious:      it.Obvious,
		Link:         sanitizeLink(it.Link),
		DecisionType: optionalText(it.Type),
		State:        state,
		HandOn:       it.HandOn != nil,
	}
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

func (s Store) WithJournalDecider(agentKind, model string) Store {
	s.journalDeciderAgent, s.journalDeciderMod = agentKind, model
	return s
}

func (s Store) relayer() *Relayer {
	if s.journalDeciderAgent == "" && s.journalDeciderMod == "" {
		return nil
	}
	return &Relayer{Agent: s.journalDeciderAgent, Model: s.journalDeciderMod}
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
	if s.boss == sidebar.Manager {
		return sidebar.Manager
	}
	project, ok := strings.CutPrefix(s.boss, "boss-")
	if ok {
		return project
	}
	return s.journalProject
}

func (s Store) recordProject() (string, bool) {
	if s.boss == sidebar.Manager {
		return sidebar.Manager, true
	}
	if project, ok := strings.CutPrefix(s.boss, "boss-"); ok && project != "" {
		return project, true
	}
	return "", false
}

func projectAlias(projects []config.Project, project string) string {
	for _, q := range projects {
		if q.Name != project && openbot.SameProjectDir(q.Name, project) {
			return q.Name
		}
	}
	return ""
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

func (f file) botEnrolled() bool { return f.OpenBot != nil && f.OpenBot.BotLeads }

func (f file) botOn(p config.Project, configErr error) bool {
	if configErr != nil {
		return f.botEnrolled()
	}
	return p.BotEnabled()
}

func (s Store) writeJournal(f file) error {
	project, ok := s.recordProject()
	if !ok {
		if f.requireJournal {
			return errors.New("cannot settle by rule: this list cannot record a decision journal")
		}
		return s.writeList(f, false)
	}
	var botLeads bool
	var configErr error
	var alias string
	if s.boss == sidebar.Manager {
		if ps, err := BotProjects(); err == nil {
			alias = projectAlias(ps, project)
		}
	} else {
		ps, err := BotProjects()
		configErr = err
		if err == nil {
			p, _ := config.Find(ps, project)
			botLeads = p.BotEnabled()
			alias = projectAlias(ps, project)
		} else {
			botLeads = f.botEnrolled()
		}
	}
	if botLeads && configErr != nil {
		s.logJournal("switch not read; list stays on", configErr)
	}
	if !botLeads {
		if !openbot.ValidProjectName(project) {
			if f.requireJournal {
				return fmt.Errorf("cannot settle by rule: invalid project name %q for decision journal", project)
			}
			s.logJournal("invalid project name; not recorded", fmt.Errorf("%q", project))
			return s.writeBotOff(f)
		}
		if alias != "" {
			if f.requireJournal {
				return fmt.Errorf("cannot settle by rule: project %q shares journal directory with %q", project, alias)
			}
			s.logJournal("project shares journal directory; not recorded", fmt.Errorf("%q and %q", project, alias))
			return s.writeBotOff(f)
		}
	}
	old, err := s.read()
	if err != nil {
		return err
	}
	if s.journalCaller != nil {
		once := sync.OnceValues(*s.journalCaller)
		s.journalCaller = &once
	}
	if botLeads && asksChanged(old, f, s.boss) {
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
		pending, err := s.commitJournalAs(j, old, &f, now, botLeads)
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
		if err := s.recoverJournal(j, &old, botLeads); err != nil {
			if f.requireJournal {
				return fmt.Errorf("cannot settle by rule: decision journal unavailable: %w", err)
			}
			s.logJournal("journal recovery pending", err)
			return write(nil)
		}
		if f.requireJournal {
			if err := checkJournalWritable(filepath.Dir(filepath.Dir(s.path)), project); err != nil {
				return fmt.Errorf("cannot settle by rule: %w", err)
			}
		}
		return write(j)
	})
	if !entered && err != nil {
		if f.requireJournal {
			return fmt.Errorf("cannot settle by rule: decision journal unavailable: %w", err)
		}
		s.logJournal("journal unavailable", err)
		if (errors.Is(err, openbot.ErrSource) || errors.Is(err, openbot.ErrAlias)) && (!botLeads || configErr == nil) {
			return s.writeBotOff(f)
		}
		return write(nil)
	}
	return err
}

// commitJournal writes f with the rows of its changes since old, in one snapshot, and publishes them to j (nil: they
// stay pending). unpublished is a failed publish of the committed change, which the next write or reader recovers.
func (s Store) commitJournal(j *openbot.Journal, old file, f *file, now time.Time) (unpublished, err error) {
	return s.commitJournalAs(j, old, f, now, true)
}

func (s Store) commitJournalAs(j *openbot.Journal, old file, f *file, now time.Time, botLeads bool) (unpublished, err error) {
	if s.journalActor, err = s.caller(); err != nil {
		if botLeads {
			return nil, err
		}
		s.logJournal("caller unknown; recording as unknown", err)
		s.journalActor = "unknown"
	}
	if j == nil && old.OpenBot == nil {
		items, err := s.recentTickedAsks(old, botLeads)
		if err != nil {
			return nil, err
		}
		old.OpenBot = &journalState{Unbased: true}
		old.OpenBot.Baseline = items
	}
	project, _ := s.recordProject()
	capture := journalCapture{s: s, project: project, now: now, box: old.OpenBot, botLeads: botLeads, journal: j}
	if j != nil {
		capture.after = j.Tail()
	} else {
		capture.deferred = !old.OpenBot.Unbased
	}
	if err := capture.baseline(&old); err != nil {
		return nil, err
	}
	if j != nil {
		if err := capture.catchUp(&old); err != nil {
			return nil, err
		}
	}
	capture.syncLeader(&old, botLeads)
	f.OpenBot = capture.box
	f.dropRelay()
	if err := capture.changes(old, f); err != nil {
		return nil, err
	}
	if capture.deferred {
		f.OpenBot.remember(capture.rows, uint64(len(f.OpenBot.Unnumbered))+1)
		f.OpenBot.Unnumbered = append(f.OpenBot.Unnumbered, capture.rows...)
	} else {
		f.OpenBot.stage(project, capture.after, capture.rows)
	}
	f.OpenBot.pruneLegacy(now)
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
		return s.recoverJournal(j, f, botLeads), nil
	}
	return nil, nil
}

func (s Store) writeBotOff(f file) error {
	if f.OpenBot != nil {
		f.OpenBot.Enabled = false
		if f.OpenBot.BotLeads {
			f.OpenBot.BotLeads = false
			f.OpenBot.BotPaused = true
		}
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
	if s.boss == sidebar.Manager {
		return "", nil, nil
	}
	server, ok := strings.CutSuffix(filepath.Base(s.path), "-"+sessionKey(s.boss)+".json")
	if !ok {
		return "", nil, nil
	}
	path := openbot.MessagePath(filepath.Dir(filepath.Dir(s.path)), server)
	box, err := openbot.MessageOutbox(path, s.botProject())
	return path, box, err
}

func (s Store) recoverJournal(j *openbot.Journal, f *file, botLeads bool) error {
	messagePath, messages, err := s.messageOutbox()
	if err != nil {
		if botLeads {
			return err
		}
		s.logJournal("message outbox unreadable; continuing without it", err)
		messagePath, messages = "", nil
	}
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
		if err := s.basePending(j, f, messages, botLeads); err != nil {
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
	rows, err := reconcilePendingRows(j, slices.Clone(next.Unnumbered), true)
	if err != nil {
		return err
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
func (s Store) basePending(j *openbot.Journal, f *file, messages *openbot.Outbox, botLeads bool) error {
	if err := j.Recover(nil, messages); err != nil {
		return err
	}
	old := f.OpenBot
	next := &journalState{
		BotLeads:  old.BotLeads,
		BotPaused: old.BotPaused,
		Legacy:    maps.Clone(old.Legacy),
		Relays:    old.Relays,
	}
	next.Enabled = old.Enabled
	j.Acknowledge(&next.Outbox)
	next.remember(j.Events(0, int(j.Tail())), 0)
	previous := maps.Clone(next.Asks)
	pending, err := reconcilePendingRows(j, slices.Clone(old.Pending), false)
	if err != nil {
		return err
	}
	present := make(map[string]bool)
	for _, row := range pending {
		present[row.AskKey] = true
	}
	project, _ := s.recordProject()
	next.stage(project, j.Tail(), pending)
	capture := journalCapture{s: s, project: project, now: time.Now(), box: next, botLeads: botLeads, journal: j}
	if err := capture.retireMissing(previous, present); err != nil {
		return err
	}
	capture.seedTickedAsks(old.Baseline)
	next.stage(project, capture.after, capture.rows)
	current := *f
	current.OpenBot = next
	if err := s.writeList(current, true); err != nil {
		return err
	}
	f.OpenBot = next
	return nil
}

// reconcilePendingRows drops baseline rows staged during an outage whose identity is already in j,
// and remaps pending overrules to either the original settlement in j or their post-compaction seq.
func reconcilePendingRows(j *openbot.Journal, rows []openbot.Event, onlyDeferred bool) ([]openbot.Event, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	wantItems := make(map[int]bool)
	for _, r := range rows {
		if r.Type == "settle" || r.Type == "answer" {
			wantItems[r.Item] = true
		}
	}
	existing := make(map[string]askRef)
	if len(wantItems) != 0 {
		for _, r := range j.Events(0, int(j.Tail())) {
			if !wantItems[r.Item] {
				continue
			}
			if key, ref, ok := eventIdentity(r, 0); ok {
				existing[key] = ref
			}
		}
	}
	remappedToExisting := make(map[uint64]askRef)
	oldToNewSeq := make(map[uint64]uint64)
	kept := make([]openbot.Event, 0, len(rows))
	for i, row := range rows {
		srcSeq := row.Seq
		if onlyDeferred {
			srcSeq = uint64(i + 1)
		}
		if row.Type == "settle" {
			var data decisionData
			if json.Unmarshal(row.Data, &data) == nil && data.Baseline {
				if key, _, ok := eventIdentity(row, 0); ok {
					if ref, exists := existing[key]; exists && ref.Decision != 0 {
						remappedToExisting[srcSeq] = ref
						continue
					}
				}
			}
		} else if row.Type == "answer" {
			var data answerData
			if json.Unmarshal(row.Data, &data) == nil && data.Baseline {
				if key, _, ok := eventIdentity(row, 0); ok {
					if _, exists := existing[key]; exists {
						continue
					}
				}
			}
		}
		newSeq := j.Tail() + uint64(len(kept)) + 1
		if srcSeq != 0 {
			oldToNewSeq[srcSeq] = newSeq
		}
		if row.Type == "overrule" {
			var data overruleData
			if err := json.Unmarshal(row.Data, &data); err != nil {
				return nil, err
			}
			if !onlyDeferred || data.DecisionDeferred {
				switch {
				case remappedToExisting[data.DecisionSeq].Decision != 0:
					ref := remappedToExisting[data.DecisionSeq]
					data.DecisionSeq = ref.Decision
					data.DecisionDeferred = false
					row.AskKey, row.Rev = ref.Key, ref.Rev
					row.Data, _ = json.Marshal(data)
				case oldToNewSeq[data.DecisionSeq] != 0:
					data.DecisionSeq = oldToNewSeq[data.DecisionSeq]
					data.DecisionDeferred = false
					row.Data, _ = json.Marshal(data)
				default:
					data.DecisionSeq += j.Tail()
					data.DecisionDeferred = false
					row.Data, _ = json.Marshal(data)
				}
			}
		}
		kept = append(kept, row)
	}
	return kept, nil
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
		if tmux.IsNoServer(err) || tmux.IsNoTarget(err) {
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
		evs, serr := sanitizeBotEvents(j.Events(after, limit))
		if serr != nil {
			return serr
		}
		page = BotPage{Enabled: true, Tail: j.Tail(), Events: evs}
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
			if f.OpenBot != nil && f.OpenBot.BotLeads {
				f.OpenBot.BotLeads = false
				f.OpenBot.BotPaused = true
				f.dropRelay()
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
			if onFault == nil || errors.Is(err, openbot.ErrSource) || errors.Is(err, openbot.ErrAlias) {
				return err
			}
			return onFault(err)
		}
		entered := false
		err = s.withJournal(project, f, create, func(j *openbot.Journal) error {
			entered = true
			if err := s.recoverJournal(j, &f, true); err != nil {
				return fault(err)
			}
			capture := journalCapture{s: s, project: project, now: now, box: f.OpenBot, after: j.Tail(), botLeads: true, journal: j}
			needSave := f.OpenBot == nil || !f.OpenBot.Enabled || !f.OpenBot.BotLeads
			if err := capture.baseline(&f); err != nil {
				return err
			}
			if err := capture.catchUp(&f); err != nil {
				return err
			}
			capture.syncLeader(&f, true)
			if needSave || len(capture.rows) != 0 {
				f.OpenBot = capture.box
				f.OpenBot.stage(project, capture.after, capture.rows)
				f.OpenBot.pruneLegacy(now)
				if err := s.writeList(f, true); err != nil {
					return err
				}
				if err := s.recoverJournal(j, &f, true); err != nil {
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

// ReadJournal recovers committed rows and catches up any ticked asks missed by an older dev,
// without requiring OpenBot to be enabled. Creates no journal when neither list nor journal exists.
func (s Store) ReadJournal(now time.Time) ([]openbot.Event, error) {
	project, ok := s.recordProject()
	if !ok {
		return nil, nil
	}
	if !openbot.ValidProjectName(project) {
		return nil, fmt.Errorf("invalid project name %q", project)
	}
	if ps, err := BotProjects(); err == nil {
		if alias := projectAlias(ps, project); alias != "" {
			return nil, fmt.Errorf("%w: %q and %q", openbot.ErrAlias, project, alias)
		}
	}
	var events []openbot.Event
	err := s.locked(func() error {
		hasList, err := s.hasListFiles()
		if err != nil {
			return err
		}
		if !hasList {
			hasJournal, err := openbot.HasJournal(filepath.Dir(filepath.Dir(s.path)), project)
			if err != nil || !hasJournal {
				return err
			}
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		return s.withJournal(project, f, hasList, func(j *openbot.Journal) error {
			if err := s.recoverJournal(j, &f, false); err != nil {
				return err
			}
			if hasList && f.MovedTo == "" {
				capture := journalCapture{s: s, project: project, now: now, box: f.OpenBot, after: j.Tail(), botLeads: false, journal: j}
				needSave := f.OpenBot == nil || !f.OpenBot.Enabled
				if err := capture.baseline(&f); err != nil {
					return err
				}
				if err := capture.catchUp(&f); err != nil {
					return err
				}
				if needSave || len(capture.rows) != 0 {
					f.OpenBot = capture.box
					f.OpenBot.stage(project, capture.after, capture.rows)
					f.OpenBot.pruneLegacy(now)
					if err := s.writeList(f, true); err != nil {
						return err
					}
					if err := s.recoverJournal(j, &f, false); err != nil {
						return err
					}
				}
			}
			events = j.Events(0, int(j.Tail()))
			return nil
		})
	})
	return events, err
}

func (s Store) hasListFiles() (bool, error) {
	for _, p := range []string{s.path, s.donePath()} {
		if _, err := os.Stat(p); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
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
	project  string
	now      time.Time
	box      *journalState
	rows     []openbot.Event
	after    uint64
	deferred bool
	botLeads bool
	journal  *openbot.Journal
}

func (c *journalCapture) sequenceBase() uint64 {
	if c.deferred {
		return uint64(len(c.box.Unnumbered))
	}
	return max(c.after, c.box.ReservedTail())
}

func (c *journalCapture) bossActor() string {
	if c.s.boss == sidebar.Manager {
		return sidebar.Manager
	}
	return "boss:" + c.s.boss
}

func (c *journalCapture) add(kind, actor, via string, it Item, at time.Time, data any) uint64 {
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err) // All payloads here are JSON-native fields.
	}
	event := openbot.Event{At: at.UTC(), Type: kind, Project: c.project, Actor: actor, Via: via, Item: it.ID, Data: raw}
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

func tickedIdentity(it Item) string {
	if it.Decided != nil {
		return "settle:" + legacyDecision(it)
	}
	return "user:" + legacyDecision(it)
}

func sameTickedAsk(a, b Item) bool {
	return sameItem(a, b) && (a.Decided != nil) == (b.Decided != nil) && a.Answer == b.Answer
}

func boolOrder(v bool) int {
	if v {
		return 1
	}
	return 0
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
	} else if d.By == DecidedBot {
		actor, via, kind = "bot", ViaAuto, "settle"
	} else if c.s.boss == sidebar.Manager {
		actor, via, kind = sidebar.Manager, "cli", "decide"
	} else if baseline && it.Via == "" {
		via = "baseline"
	}
	snap := snapshot(*it, "open")
	snap.Obvious = obvious
	if baseline && !d.Unmarked && d.By == DecidedManager {
		snap.Obvious = d.Why
	}
	ref.Decision = c.add("settle", actor, via, *it, at, decisionData{
		Pick:       journalPick(*it, it.Answer),
		Reason:     optionalText(d.Why),
		DecidedBy:  d.DecidedBy,
		OnBehalfOf: behalfOfUser,
		Knew:       optionalText(d.Knew),
		Basis:      optionalText(d.Basis),
		Unless:     optionalText(d.Unless),
		BasisRef:   d.BasisRef,
		Kind:       kind,
		Snapshot:   snap,
		ItemAdded:  it.Added,
		ItemDone:   it.Done,
		Agent:      d.Agent,
		Model:      d.Model,
		Rule:       d.Rule,
		Baseline:   baseline,
	})
	ref.Project = c.project
	it.OpenBot = &ref
}

func (c *journalCapture) answerBaseline(it *Item) {
	it.OpenBot = newAskRef()
	ref := *it.OpenBot
	via := cmp.Or(it.Via, "baseline")
	actor, data := answerRow(*it)
	data.Baseline = true
	c.add("answer", actor, via, *it, time.Unix(it.Done, 0), data)
	ref.Project = c.project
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
	c.box.BotPaused = false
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
	if first && c.journal == nil {
		items, err := c.s.recentTickedAsks(*f, c.botLeads)
		if err != nil {
			return err
		}
		c.seedTickedAsks(items)
	}
	return nil
}

func (c *journalCapture) syncLeader(f *file, botLeads bool) {
	if c.box == nil {
		return
	}
	if botLeads {
		if !c.box.BotLeads && c.box.BotPaused {
			for i := range f.Items {
				it := &f.Items[i]
				if !openAsk(*it, c.s.boss) {
					continue
				}
				c.introduce(it, "dev", "baseline")
			}
			c.box.BotPaused = false
		}
		c.box.BotLeads = true
		return
	}
	if c.box.BotLeads {
		c.box.BotLeads = false
		c.box.BotPaused = true
	}
}

func (c *journalCapture) catchUp(f *file) error {
	candidates, err := c.s.recentTickedAsks(*f, c.botLeads)
	if err != nil {
		return err
	}
	c.seedTickedAsks(candidates)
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

func (s Store) recentTickedAsks(f file, botLeads bool) ([]Item, error) {
	archived, err := s.readDone(false)
	if err != nil {
		if botLeads {
			return nil, err
		}
		s.logJournal("done file unreadable; skipping archived catch-up", err)
	}
	project, _ := s.recordProject()
	all := append(slices.Clone(f.Items), archived...)
	all = slices.DeleteFunc(all, func(it Item) bool {
		if it.Done == 0 || it.Quiet || len(it.Options) == 0 || (it.Decided == nil && it.Answer == "") {
			return true
		}
		// Preserve source attribution: ticked asks already recorded under another project stay in that project's journal.
		return it.OpenBot != nil && it.OpenBot.Project != "" && it.OpenBot.Project != project
	})
	slices.SortFunc(all, func(a, b Item) int {
		return cmp.Or(
			cmp.Compare(a.Done, b.Done),
			cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Added, b.Added),
			strings.Compare(a.Text, b.Text),
			cmp.Compare(boolOrder(a.Decided == nil), boolOrder(b.Decided == nil)),
			strings.Compare(a.Answer, b.Answer),
		)
	})
	return slices.CompactFunc(all, sameTickedAsk), nil
}

func (c *journalCapture) lookupJournalIdentities(wantItems map[int]bool) map[string]askRef {
	if len(wantItems) == 0 {
		return nil
	}
	found := make(map[string]askRef)
	scan := func(rows []openbot.Event) {
		for _, row := range rows {
			if !wantItems[row.Item] {
				continue
			}
			if key, ref, ok := eventIdentity(row, 0); ok {
				found[key] = ref
			}
		}
	}
	if c.journal != nil {
		scan(c.journal.Events(0, int(c.journal.Tail())))
	}
	if c.box != nil {
		scan(c.box.Pending)
		scan(c.box.Unnumbered)
	}
	scan(c.rows)
	return found
}

func (c *journalCapture) seedTickedAsks(items []Item) {
	if len(items) == 0 {
		return
	}
	var need []Item
	wantItems := make(map[int]bool)
	needTally := false
	for _, it := range items {
		key := tickedIdentity(it)
		if _, ok := c.box.Legacy[key]; ok {
			continue
		}
		need = append(need, it)
		wantItems[it.ID] = true
		if it.Decided == nil && it.Answer != "" {
			needTally = true
		}
	}
	if len(need) == 0 {
		return
	}
	known := c.lookupJournalIdentities(wantItems)
	var tally []Event
	var stillDecided map[string]bool
	if needTally {
		tally = c.s.readStoreTally()
		stillDecided = make(map[string]bool)
		for _, item := range items {
			if item.Decided != nil {
				stillDecided[tickedIdentity(item)] = true
			}
		}
	}
	claimed := make(map[uint64]bool)
	for _, it := range need {
		key := tickedIdentity(it)
		if ref, ok := known[key]; ok {
			if c.box.Legacy == nil {
				c.box.Legacy = make(map[string]askRef)
			}
			c.box.Legacy[key] = ref
			continue
		}
		if it.Decided != nil {
			c.settle(&it, it.Obvious, true)
		} else if origRow, origData, ok := c.findLegacyOverrule(it, tally, stillDecided, claimed); ok {
			claimed[origRow.Seq] = true
			c.overruleBaseline(&it, origRow, origData)
		} else {
			c.answerBaseline(&it)
		}
		if c.box.Legacy == nil {
			c.box.Legacy = make(map[string]askRef)
		}
		c.box.Legacy[key] = *it.OpenBot
	}
}

// stampRecordedItems restores OpenBot.Project on ticked asks of s whose identity is already
// recorded in s's own journal (e.g. after an older dev stripped openbot metadata from the list).
func (s Store) stampRecordedItems(items []Item) {
	project, ok := s.recordProject()
	if !ok || !openbot.ValidProjectName(project) {
		return
	}
	wantItems := make(map[int]bool)
	for _, it := range items {
		if it.Done != 0 && !it.Quiet && len(it.Options) != 0 && (it.Decided != nil || it.Answer != "") && it.OpenBot == nil {
			wantItems[it.ID] = true
		}
	}
	if len(wantItems) == 0 {
		return
	}
	dir := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot", project)
	stored, err := os.ReadFile(filepath.Join(dir, "source"))
	if err != nil || string(stored) != filepath.Base(s.path) {
		return
	}
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	known := make(map[string]askRef)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var row openbot.Event
		if json.Unmarshal(sc.Bytes(), &row) != nil || !wantItems[row.Item] {
			continue
		}
		if key, ref, ok := eventIdentity(row, 0); ok {
			ref.Project = project
			known[key] = ref
		}
	}
	for i := range items {
		it := &items[i]
		if it.Done == 0 || it.OpenBot != nil {
			continue
		}
		if ref, ok := known[tickedIdentity(*it)]; ok {
			it.OpenBot = &ref
		}
	}
}

func (c *journalCapture) overruleBaseline(it *Item, origRow openbot.Event, origData decisionData) {
	ref := askRef{Key: origRow.AskKey, Rev: origRow.Rev, Decision: origRow.Seq, Project: c.project}
	it.OpenBot = &ref
	c.add("overrule", "user", cmp.Or(it.Via, "baseline"), *it, time.Unix(it.Done, 0), overruleData{
		DecisionSeq: origRow.Seq,
		FormerItem:  origRow.Item,
		Was:         origData.Pick,
		Pick:        journalPick(*it, it.Answer),
		Reason:      nil,
		ItemAdded:   it.Added,
		ItemDone:    it.Done,
		Question:    it.Text,
		Baseline:    true,
	})
}

func (s Store) readStoreTally() []Event {
	path := filepath.Join(filepath.Dir(s.path), "tally.jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var events []Event
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e Event
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			events = append(events, e)
		}
	}
	return events
}

// findLegacyOverrule reconciles an unrecorded ticked ask written by an older dev (v0.123.0)
// against tally.jsonl and prior recorded settlements so an old-binary overrule is recorded as
// an overrule linked to its original settlement rather than an ordinary answer.
func (c *journalCapture) findLegacyOverrule(it Item, tally []Event, stillDecided map[string]bool, claimed map[uint64]bool) (openbot.Event, decisionData, bool) {
	if it.Decided != nil || it.Answer == "" || len(tally) == 0 {
		return openbot.Event{}, decisionData{}, false
	}
	boss := cmp.Or(c.s.boss, c.s.name)
	sum := sha256.Sum256([]byte(it.Text))
	hash := hex.EncodeToString(sum[:6])
	var tallyOf string
	matchedTally := false
	for _, e := range tally {
		if e.Kind == TallyOverruled && e.Boss == boss && e.ID == it.ID && e.At == it.Done && e.Hash == hash {
			matchedTally = true
			tallyOf = e.Of
			break
		}
	}
	if !matchedTally {
		return openbot.Event{}, decisionData{}, false
	}
	overruled := make(map[uint64]bool)
	var settles []struct {
		row  openbot.Event
		data decisionData
	}
	collect := func(rows []openbot.Event, baseSeq uint64) {
		for i, row := range rows {
			seq := row.Seq
			if seq == 0 && baseSeq != 0 {
				seq = baseSeq + uint64(i)
			}
			switch row.Type {
			case "overrule":
				var ov overruleData
				if json.Unmarshal(row.Data, &ov) == nil && ov.DecisionSeq != 0 {
					overruled[ov.DecisionSeq] = true
				}
			case "settle":
				var d decisionData
				if json.Unmarshal(row.Data, &d) == nil && d.Snapshot.Question == it.Text {
					r := row
					r.Seq = seq
					settles = append(settles, struct {
						row  openbot.Event
						data decisionData
					}{r, d})
				}
			}
		}
	}
	if c.journal != nil {
		collect(c.journal.Events(0, int(c.journal.Tail())), 0)
	}
	if c.box != nil {
		collect(c.box.Pending, 0)
		collect(c.box.Unnumbered, 0)
	}
	collect(c.rows, c.sequenceBase()+1)

	pick := journalPick(it, it.Answer)
	var best openbot.Event
	var bestData decisionData
	found := false
	for _, s := range settles {
		if s.row.Seq == 0 || overruled[s.row.Seq] || claimed[s.row.Seq] {
			continue
		}
		// Overrule removes the original decision from the list and done/, so any decision still present wasn't overruled.
		if s.data.ItemDone != 0 {
			settleKey := fmt.Sprintf("settle:%d:%d:%d:%s", s.row.Item, s.data.ItemDone, s.data.ItemAdded, s.data.Snapshot.Question)
			if stillDecided[settleKey] {
				continue
			}
		}
		if s.data.Pick == pick {
			continue
		}
		if s.data.ItemDone != 0 && (s.data.ItemDone > it.Done || it.Done-s.data.ItemDone >= int64(KeptFor/time.Second)) {
			continue
		}
		if it.Created != 0 && s.data.ItemAdded != 0 && s.data.ItemAdded < it.Created {
			continue
		}
		if tallyOf != "" && !matchesTallyOf(tallyOf, s.data, c.s.boss) {
			continue
		}
		if !found || betterOverruleTarget(it, s.row, s.data, best, bestData) {
			best, bestData, found = s.row, s.data, true
		}
	}
	return best, bestData, found
}

func betterOverruleTarget(it Item, row openbot.Event, data decisionData, best openbot.Event, bestData decisionData) bool {
	exactCreated := it.Created != 0 && data.ItemAdded == it.Created
	bestExactCreated := it.Created != 0 && bestData.ItemAdded == it.Created
	if exactCreated != bestExactCreated {
		return exactCreated
	}
	sameID := row.Item == it.ID
	bestSameID := best.Item == it.ID
	if sameID != bestSameID {
		return sameID
	}
	return row.Seq < best.Seq
}

func matchesTallyOf(of string, d decisionData, boss string) bool {
	switch of {
	case TallyBoss:
		return d.Kind == "decide" && boss != sidebar.Manager
	case TallyManagerMarked:
		return d.Kind == "settle" && d.Snapshot.Obvious != ""
	case TallyManagerUnmarked:
		return (d.Kind == "settle" && d.Snapshot.Obvious == "") || (d.Kind == "decide" && boss == sidebar.Manager)
	case TallyAuto:
		return d.Kind == "settle" && d.DecidedBy != ""
	}
	return true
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
		case it.Decided != nil && (wasOpen || it.Done != 0 && !hasItem(before.Items, *it)):
			c.settle(it, old.Obvious, false)
		case wasOpen && it.Done != 0 && it.Answer != "":
			via := cmp.Or(it.Via, "cli")
			actor, data := answerRow(*it)
			if c.s.reason != "" {
				data.Reason = &c.s.reason
			}
			data.Quote = after.answerQuote
			data.Snapshot.Obvious = cmp.Or(data.Snapshot.Obvious, old.Obvious)
			c.add("answer", actor, via, *it, c.now, data)
			if it.OpenBot != nil {
				ref := *it.OpenBot
				ref.Project = c.project
				it.OpenBot = &ref
			}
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
			if c.botLeads {
				return fmt.Errorf("cannot verify who ticked work for OpenBot: %w", err)
			}
			c.s.logJournal("skipping work tick rows", err)
			return nil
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

// behalfOfUser is the on_behalf_of of a row someone else wrote for the user.
const behalfOfUser = "user"

// answerRow is who answered ticked ask it, and its journal row as the item tells it.
func answerRow(it Item) (actor string, data answerData) {
	data = answerData{
		Pick:      journalPick(it, it.Answer),
		Snapshot:  snapshot(it, "open"),
		ItemAdded: it.Added,
		ItemDone:  it.Done,
	}
	switch it.Via {
	case ViaManager:
		actor, data.OnBehalfOf = "manager", behalfOfUser
		reason := "passed on the user's pick in the manager's dialog"
		if it.ViaChannel != "" {
			reason = "passed on the user's words in manager chat (" + it.ViaChannel + ")"
		}
		data.Reason = &reason
		if it.Relayer != nil {
			data.Agent, data.Model = it.Relayer.Agent, it.Relayer.Model
		}
	case ViaBot:
		actor, data.OnBehalfOf = openbot.MessagePeer, behalfOfUser
	default:
		actor = "user"
	}
	return actor, data
}

type answerData struct {
	Pick       string      `json:"pick"`
	Reason     *string     `json:"reason"`
	OnBehalfOf string      `json:"on_behalf_of,omitempty"`
	Agent      string      `json:"agent,omitempty"`
	Model      string      `json:"model,omitempty"`
	Quote      string      `json:"quote,omitempty"`
	Snapshot   askSnapshot `json:"snapshot"`
	ItemAdded  int64       `json:"item_added"`
	ItemDone   int64       `json:"item_done"`
	Baseline   bool        `json:"baseline,omitempty"`
	Imported   bool        `json:"imported,omitempty"`
	Superseded bool        `json:"superseded,omitempty"`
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
		if legacy, ok := c.box.Legacy[tickedIdentity(orig)]; ok {
			orig.OpenBot = &legacy
		} else if known := c.lookupJournalIdentities(map[int]bool{orig.ID: true}); len(known) != 0 {
			if ref, ok := known[tickedIdentity(orig)]; ok {
				orig.OpenBot = &ref
			}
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
		c.box.Legacy[tickedIdentity(orig)] = *orig.OpenBot
	}
	ref := *orig.OpenBot
	ref.Project = c.project
	it.OpenBot = &ref
	c.add("overrule", "user", cmp.Or(it.Via, via), *it, c.now,
		overruleData{
			DecisionSeq:      seq,
			FormerItem:       orig.ID,
			Was:              journalPick(orig, orig.Answer),
			Pick:             journalPick(*it, it.Answer),
			Reason:           optionalText(c.s.reason),
			ItemAdded:        it.Added,
			ItemDone:         it.Done,
			Question:         it.Text,
			DecisionDeferred: deferred,
		})
}

func (c *journalCapture) decisionSequence(ref *askRef) (uint64, bool) {
	if ref == nil || ref.Project != c.project {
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
	if ref.Decision != 0 {
		return ref.Decision, false
	}
	return 0, false
}

type overruleData struct {
	DecisionSeq      uint64  `json:"decision_seq"`
	FormerItem       int     `json:"former_item"`
	Was              string  `json:"was"`
	Pick             string  `json:"pick"`
	Reason           *string `json:"reason"`
	ItemAdded        int64   `json:"item_added,omitempty"`
	ItemDone         int64   `json:"item_done,omitempty"`
	Question         string  `json:"question,omitempty"`
	Baseline         bool    `json:"baseline,omitempty"`
	Imported         bool    `json:"imported,omitempty"`
	Superseded       bool    `json:"superseded,omitempty"`
	DecisionDeferred bool    `json:"decision_deferred,omitempty"`
}
