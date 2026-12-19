package todo

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
)

type ratingData struct {
	DecisionSeq   uint64 `json:"decision_seq"`
	Verdict       string `json:"verdict"`
	WhyNot        string `json:"why_not,omitempty"`
	Pick          string `json:"pick,omitempty"`
	Unverified    bool   `json:"unverified,omitempty"`
	SourceLabel   string `json:"source_label,omitempty"`
	BatchID       string `json:"batch_id,omitempty"`
	BatchHash     string `json:"batch_hash,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Bot           string `json:"bot,omitempty"`
	ProposedBy    string `json:"proposed_by,omitempty"`
	Proposed      string `json:"proposed,omitempty"`
	UserQuote     string `json:"user_quote,omitempty"`
	ConfirmQuote  string `json:"confirm_quote,omitempty"`
	UndoesBatchID string `json:"undoes_batch_id,omitempty"`
	UndoesSeq     uint64 `json:"undoes_seq,omitempty"`
	UndoReason    string `json:"undo_reason,omitempty"`
}

// DecisionOption is one option shown in a decision record.
type DecisionOption struct {
	Label       string `json:"label"`
	Detail      string `json:"detail,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// DecisionOverrule is the user's overrule of a settled decision.
type DecisionOverrule struct {
	Seq    uint64    `json:"seq"`
	At     time.Time `json:"at"`
	Pick   string    `json:"pick"`
	Reason string    `json:"reason,omitempty"`
}

// DecisionRating is the effective rating of a settled decision (last explicit rating, or derived from overrule).
type DecisionRating struct {
	Seq          uint64    `json:"seq"`
	At           time.Time `json:"at"`
	Verdict      string    `json:"verdict"`
	WhyNot       string    `json:"why_not,omitempty"`
	Pick         string    `json:"pick,omitempty"`
	Actor        string    `json:"actor,omitempty"`
	Via          string    `json:"via,omitempty"`
	Derived      bool      `json:"derived,omitempty"`
	Unverified   bool      `json:"unverified,omitempty"`
	SourceLabel  string    `json:"source_label,omitempty"`
	BatchID      string    `json:"batch_id,omitempty"`
	Mode         string    `json:"mode,omitempty"`
	Bot          string    `json:"bot,omitempty"`
	ProposedBy   string    `json:"proposed_by,omitempty"`
	UserQuote    string    `json:"user_quote,omitempty"`
	ConfirmQuote string    `json:"confirm_quote,omitempty"`
}

// IsPersonal reports whether r is a confirmed personal user rating (not an unverified chat-batch rating).
func (r *DecisionRating) IsPersonal() bool {
	if r == nil {
		return false
	}
	if r.Unverified || r.Via == ViaOpenBotChat || r.BatchID != "" || r.Verdict == "cleared" {
		return false
	}
	return r.Actor == "" || r.Actor == "user"
}

// DecisionRecord is one settled decision, answer the manager passed on, or (when requested) other answer, projected from a project's journal.
type DecisionRecord struct {
	Project        string            `json:"project"`
	Seq            uint64            `json:"seq"`
	At             time.Time         `json:"at"`
	Kind           string            `json:"kind"` // "decision" or "answer"
	Item           int               `json:"item,omitempty"`
	Question       string            `json:"question"`
	Options        []DecisionOption  `json:"options,omitempty"`
	Pick           string            `json:"pick"`
	Who            string            `json:"who"`
	DecidedBy      string            `json:"decided_by,omitempty"`
	OnBehalfOf     string            `json:"on_behalf_of,omitempty"`
	Via            string            `json:"via,omitempty"`
	Agent          string            `json:"agent,omitempty"`
	Model          string            `json:"model,omitempty"`
	Type           string            `json:"type,omitempty"`
	Obvious        string            `json:"obvious,omitempty"`
	Knew           string            `json:"knew,omitempty"`
	Why            string            `json:"why,omitempty"`
	Quote          string            `json:"quote,omitempty"` // the user's words a passed on answer rests on
	Basis          string            `json:"basis,omitempty"`
	Unless         string            `json:"unless,omitempty"`
	BasisRef       *DecisionRef      `json:"basis_ref,omitempty"`
	Rule           *RuleRef          `json:"rule,omitempty"`
	Baseline       bool              `json:"baseline,omitempty"`
	Imported       bool              `json:"imported,omitempty"`
	Superseded     bool              `json:"superseded,omitempty"`
	Overrule       *DecisionOverrule `json:"overrule,omitempty"`
	Rating         *DecisionRating   `json:"rating,omitempty"`
	TakenBack      bool              `json:"taken_back,omitempty"` // a passed on answer whose ask was opened again
	Overrulable    bool              `json:"overrulable"`
	NotOverrulable string            `json:"not_overrulable_reason,omitempty"`
}

// Rateable reports whether the user rates r: a settled decision, or an answer the manager passed on for them and they didn't take back.
func (r DecisionRecord) Rateable() bool {
	return r.Kind == "decision" || r.Kind == "answer" && passedOn(r.Who, r.OnBehalfOf) && !r.TakenBack
}

// passedOn reports whether an answer row is one the manager passed on for the user.
func passedOn(actor, onBehalfOf string) bool {
	return actor == sidebar.Manager && onBehalfOf == behalfOfUser
}

// rateableEvent is Rateable for a journal row, whether or not its answer was taken back.
func rateableEvent(ev openbot.Event) bool {
	if ev.Type == "settle" {
		return true
	}
	var a answerData
	return ev.Type == "answer" && json.Unmarshal(ev.Data, &a) == nil && passedOn(ev.Actor, a.OnBehalfOf)
}

// DecisionReadOptions controls filtering and live overrulability checks when reading decision history.
type DecisionReadOptions struct {
	Days           int
	Unrated        bool
	IncludeAnswers bool
	BossRunning    func(project string) bool
}

// DecisionStore resolves the store for project ("manager" or a project name -> "boss-<project>") on socket,
// whether or not its boss is currently running.
func DecisionStore(project, socket string) (Store, error) {
	if !openbot.ValidProjectName(project) {
		return Store{}, fmt.Errorf("invalid project name %q", project)
	}
	if project == sidebar.Manager {
		s, err := open(config.ServerKey(socket) + "-" + sessionKey(sidebar.Manager))
		s.boss, s.name = sidebar.Manager, sidebar.Manager
		return s, err
	}
	return BotStore(project, socket)
}

// HiddenJournal is a project's decision journal ListJournalProjects can't offer, and why.
type HiddenJournal struct {
	Project string `json:"project"`
	Why     string `json:"why"`
}

func (h HiddenJournal) String() string {
	return fmt.Sprintf("decisions of %q not shown: %s", h.Project, h.Why)
}

// ListJournalProjects returns the sorted names of projects that have a decision journal bound to socket's tmux server,
// and the journals it can't offer. A folder without journal rows or binding is no journal. Creates no files or directories.
func ListJournalProjects(socket string) ([]string, []HiddenJournal, error) {
	stateDir, err := config.StateDir()
	if err != nil {
		return nil, nil, err
	}
	return listJournalProjectsIn(stateDir, config.ServerKey(socket))
}

func listJournalProjectsIn(stateDir, serverKey string) ([]string, []HiddenJournal, error) {
	openbotRoot := filepath.Join(stateDir, "openbot")
	entries, err := os.ReadDir(openbotRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var projects []string
	var hidden []HiddenJournal
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") || !openbot.ValidProjectName(name) {
			continue
		}
		stored, err := os.ReadFile(filepath.Join(openbotRoot, name, "source"))
		if errors.Is(err, fs.ErrNotExist) {
			has, herr := openbot.HasJournal(stateDir, name)
			if !has && herr == nil {
				continue
			}
			err = cmp.Or(herr, errors.New("its journal has rows but no source file"))
		}
		if err != nil {
			hidden = append(hidden, HiddenJournal{Project: name, Why: err.Error()})
			continue
		}
		want := serverKey + "-" + sessionKey("boss-"+name) + ".json"
		if name == sidebar.Manager {
			want = serverKey + "-" + sessionKey(sidebar.Manager) + ".json"
		}
		if string(stored) == want {
			projects = append(projects, name)
		} else {
			hidden = append(hidden, HiddenJournal{Project: name, Why: fmt.Sprintf("its journal belongs to list %s, not %s (another tmux server?)", stored, want)})
		}
	}
	slices.Sort(projects)
	return projects, hidden, nil
}

// siblingStore opens the store for another project in the same state directory and tmux server as s.
func (s Store) siblingStore(project string) (Store, bool) {
	prefix, ok := openbot.SourceServerPrefix(filepath.Base(s.path))
	if !ok {
		return Store{}, false
	}
	boss := "boss-" + project
	if project == sidebar.Manager {
		boss = sidebar.Manager
	}
	path := filepath.Join(filepath.Dir(s.path), prefix+"-"+sessionKey(boss)+".json")
	return Store{path: path, boss: boss, name: boss}, true
}

func (s Store) validateBasisRef(ref *DecisionRef, canReadAll bool, now time.Time) error {
	if ref == nil {
		return nil
	}
	if !openbot.ValidProjectName(ref.Project) || ref.Seq == 0 {
		return errors.New("--basis-ref must be <project>:<seq> with a valid project name and seq >= 1")
	}
	if !canReadAll {
		ownProject, ok := s.recordProject()
		if !ok || ref.Project != ownProject {
			return fmt.Errorf("--basis-ref %s:%d: boss may reference only its own project", ref.Project, ref.Seq)
		}
	}
	target, ok := s.siblingStore(ref.Project)
	if !ok {
		return fmt.Errorf("--basis-ref %s:%d: cannot resolve project journal", ref.Project, ref.Seq)
	}
	events, err := target.ReadJournalReadOnly(now)
	if err != nil {
		return fmt.Errorf("--basis-ref %s:%d: cannot read journal: %w", ref.Project, ref.Seq, err)
	}
	for _, ev := range events {
		if ev.Seq != ref.Seq {
			continue
		}
		if ev.Type != "settle" && ev.Type != "answer" {
			return fmt.Errorf("--basis-ref %s:%d: row is %s, not a settle or answer", ref.Project, ref.Seq, ev.Type)
		}
		return nil
	}
	return fmt.Errorf("--basis-ref %s:%d: not found in journal", ref.Project, ref.Seq)
}

// CheckRating cleans and validates the rating verdict, why_not, and pick.
func CheckRating(verdict, whyNot, pick string) (cleanWhyNot, cleanPick string, err error) {
	if verdict != "agree" && verdict != "disagree" {
		return "", "", fmt.Errorf("verdict must be agree or disagree")
	}
	cleanWhyNot = Clean(whyNot)
	cleanPick = Clean(pick)
	if verdict == "agree" && (cleanWhyNot != "" || cleanPick != "") {
		return "", "", errors.New("--why-not and --pick are only allowed with disagree")
	}
	if n := utf8.RuneCountInString(cleanWhyNot); n > MaxWhyNot {
		return "", "", fmt.Errorf("--why-not is %d characters, at most %d: one line", n, MaxWhyNot)
	}
	if n := utf8.RuneCountInString(cleanPick); n > MaxResult {
		return "", "", fmt.Errorf("--pick is %d characters, at most %d: one line", n, MaxResult)
	}
	return cleanWhyNot, cleanPick, nil
}

// Rate appends a user rating row pointing at published Rateable row decisionSeq in s's project journal.
// Takes the list lock, then the journal lock. Refuses pending and other rows and returns an error if saving fails.
func (s Store) Rate(decisionSeq uint64, verdict, whyNot, pick, via string, device *openbot.Device, now time.Time) (openbot.Event, error) {
	if decisionSeq == 0 {
		return openbot.Event{}, errors.New("decision seq must be 1 or more")
	}
	cleanWhyNot, cleanPick, err := CheckRating(verdict, whyNot, pick)
	if err != nil {
		return openbot.Event{}, err
	}
	project, ok := s.recordProject()
	if !ok {
		return openbot.Event{}, errors.New("this list has no decision journal")
	}
	if !openbot.ValidProjectName(project) {
		return openbot.Event{}, fmt.Errorf("invalid project name %q", project)
	}
	if now.IsZero() {
		now = time.Now()
	}

	var written openbot.Event
	var targetRule *RuleRef
	doRate := func() error {
		if err := s.locked(func() error {
			stateDir := filepath.Dir(filepath.Dir(s.path))
			hasJournal, err := openbot.HasJournal(stateDir, project)
			if err != nil {
				return err
			}
			if !hasJournal {
				return fmt.Errorf("no decision journal for project %q", project)
			}
			hasList, err := s.hasListFiles()
			if err != nil {
				return err
			}
			f, err := s.read()
			if err != nil {
				return err
			}
			return s.withJournal(project, f, false, func(j *openbot.Journal) error {
				if err := s.recoverJournal(j, &f, false); err != nil {
					return err
				}
				var target *openbot.Event
				for _, ev := range j.Events(0, int(j.Tail())) {
					if ev.Seq == decisionSeq {
						e := ev
						target = &e
						break
					}
				}
				if target == nil {
					return fmt.Errorf("decision %s:%d not found", project, decisionSeq)
				}
				if !rateableEvent(*target) {
					return fmt.Errorf("row %s:%d is %s, not a settled decision or an answer the manager passed on", project, decisionSeq, target.Type)
				}

				var dec decisionData
				if json.Unmarshal(target.Data, &dec) == nil {
					if dec.Rule != nil {
						cp := *dec.Rule
						targetRule = &cp
					}
					// Normalize pick to the snapshot option's exact label if it matches case-insensitively.
					if cleanPick != "" {
						for _, opt := range dec.Snapshot.Options {
							if strings.EqualFold(opt.Label, cleanPick) {
								cleanPick = opt.Label
								break
							}
						}
					}
				}

				raw, err := json.Marshal(ratingData{
					DecisionSeq: target.Seq,
					Verdict:     verdict,
					WhyNot:      cleanWhyNot,
					Pick:        cleanPick,
				})
				if err != nil {
					return err
				}
				ev := openbot.Event{
					At:      now.UTC(),
					Type:    "rating",
					Project: project,
					Actor:   "user",
					Via:     cmp.Or(via, "cli"),
					Device:  device,
					AskKey:  target.AskKey,
					Rev:     target.Rev,
					Item:    target.Item,
					Data:    raw,
				}

				if hasList {
					if f.OpenBot == nil {
						f.OpenBot = &journalState{}
						j.Acknowledge(&f.OpenBot.Outbox)
					}
					f.OpenBot.stage(project, j.Tail(), []openbot.Event{ev})
					staged := f.OpenBot.Pending[len(f.OpenBot.Pending)-1]
					if err := s.writeList(f, true); err != nil {
						return err
					}
					if err := s.recoverJournal(j, &f, false); err != nil {
						return err
					}
					written = staged
					return nil
				}
				written, err = j.Append(ev)
				return err
			})
		}); err != nil {
			return err
		}
		if verdict == "disagree" && targetRule != nil {
			if err := s.pauseRuleOnFeedback(targetRule, "rating", cleanWhyNot, fmt.Sprintf("%s:%d", project, decisionSeq)); err != nil {
				return StillDone{err}
			}
		}
		return nil
	}
	if verdict == "disagree" {
		err = s.withRuleSettleLock(doRate)
	} else {
		err = doRate()
	}
	return written, err
}

// ReadJournalReadOnly reads events from s's project journal without ever creating a journal.
// Returns nil, nil if the project has no journal yet.
func (s Store) ReadJournalReadOnly(now time.Time) ([]openbot.Event, error) {
	project, ok := s.recordProject()
	if !ok {
		return nil, nil
	}
	if !openbot.ValidProjectName(project) {
		return nil, fmt.Errorf("invalid project name %q", project)
	}
	stateDir := filepath.Dir(filepath.Dir(s.path))
	hasJournal, err := openbot.HasJournal(stateDir, project)
	if err != nil || !hasJournal {
		return nil, err
	}
	var events []openbot.Event
	err = s.locked(func() error {
		hasJournal, err := openbot.HasJournal(stateDir, project)
		if err != nil || !hasJournal {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		return s.withJournal(project, f, false, func(j *openbot.Journal) error {
			if err := s.recoverJournal(j, &f, false); err != nil {
				return err
			}
			events = j.Events(0, int(j.Tail()))
			return nil
		})
	})
	if errors.Is(err, openbot.ErrNoSource) {
		return nil, nil
	}
	return events, err
}

// ReadDecisions reads and projects decisions (and optionally user answers) from s's project journal without creating a journal.
func (s Store) ReadDecisions(opts DecisionReadOptions, now time.Time) ([]DecisionRecord, error) {
	events, err := s.ReadJournalReadOnly(now)
	if err != nil {
		return nil, err
	}
	return BuildDecisionRecords(events, opts, now), nil
}

// BuildDecisionRecords projects raw journal events into sorted DecisionRecords, deriving ratings from overrules,
// applying the last explicit rating, ignoring unknown row types, and computing live overrulable status. Without
// IncludeAnswers the only answers are those the manager passed on and the user didn't take back.
func BuildDecisionRecords(events []openbot.Event, opts DecisionReadOptions, now time.Time) []DecisionRecord {
	if now.IsZero() {
		now = time.Now()
	}
	type entry struct {
		rec DecisionRecord
	}
	var all []*entry
	// relayed is the latest answer the manager passed on, by ask
	relayed := make(map[string]*entry)
	byProjSeq := make(map[string]map[uint64]*entry)
	put := func(proj string, seq uint64, e *entry) {
		if byProjSeq[proj] == nil {
			byProjSeq[proj] = make(map[uint64]*entry)
		}
		byProjSeq[proj][seq] = e
	}
	get := func(proj string, seq uint64) *entry {
		if m := byProjSeq[proj]; m != nil {
			return m[seq]
		}
		return nil
	}

	for _, ev := range events {
		switch ev.Type {
		case "settle":
			var d decisionData
			if json.Unmarshal(ev.Data, &d) != nil {
				continue
			}
			e := &entry{
				rec: DecisionRecord{
					Project:    ev.Project,
					Seq:        ev.Seq,
					At:         ev.At,
					Kind:       "decision",
					Item:       ev.Item,
					Question:   d.Snapshot.Question,
					Options:    convertOptions(d.Snapshot.Options),
					Pick:       d.Pick,
					Who:        ev.Actor,
					DecidedBy:  d.DecidedBy,
					OnBehalfOf: cmp.Or(d.OnBehalfOf, behalfOfUser),
					Via:        ev.Via,
					Agent:      d.Agent,
					Model:      d.Model,
					Type:       derefStr(d.Snapshot.DecisionType),
					Obvious:    d.Snapshot.Obvious,
					Knew:       derefStr(d.Knew),
					Why:        derefStr(d.Reason),
					Basis:      derefStr(d.Basis),
					Unless:     derefStr(d.Unless),
					BasisRef:   d.BasisRef,
					Rule:       d.Rule,
					Baseline:   d.Baseline,
					Imported:   d.Imported,
					Superseded: d.Superseded,
				},
			}
			all = append(all, e)
			put(ev.Project, ev.Seq, e)

		case "answer":
			var a answerData
			if json.Unmarshal(ev.Data, &a) != nil {
				continue
			}
			relay := passedOn(ev.Actor, a.OnBehalfOf)
			if !relay && !opts.IncludeAnswers {
				continue
			}
			notOverrulable := "user's own answer"
			if relay {
				notOverrulable = "user's answer, passed on by the manager"
			}
			e := &entry{
				rec: DecisionRecord{
					Project:        ev.Project,
					Seq:            ev.Seq,
					At:             ev.At,
					Kind:           "answer",
					Item:           ev.Item,
					Question:       a.Snapshot.Question,
					Options:        convertOptions(a.Snapshot.Options),
					Pick:           a.Pick,
					Who:            ev.Actor,
					OnBehalfOf:     a.OnBehalfOf,
					Via:            ev.Via,
					Agent:          a.Agent,
					Model:          a.Model,
					Type:           derefStr(a.Snapshot.DecisionType),
					Obvious:        a.Snapshot.Obvious,
					Why:            derefStr(a.Reason),
					Quote:          a.Quote,
					Baseline:       a.Baseline,
					Imported:       a.Imported,
					Superseded:     a.Superseded,
					TakenBack:      relay && a.Superseded,
					Overrulable:    false,
					NotOverrulable: notOverrulable,
				},
			}
			all = append(all, e)
			if relay {
				put(ev.Project, ev.Seq, e)
				relayed[ev.AskKey] = e
			}

		case "ask", "ask_changed":
			if e := relayed[ev.AskKey]; e != nil && ev.AskKey != "" {
				e.rec.TakenBack = true
			}

		case "overrule":
			var ov overruleData
			if json.Unmarshal(ev.Data, &ov) != nil || ov.DecisionSeq == 0 {
				continue
			}
			e := get(ev.Project, ov.DecisionSeq)
			if e == nil {
				continue
			}
			reason := derefStr(ov.Reason)
			e.rec.Overrule = &DecisionOverrule{
				Seq:    ev.Seq,
				At:     ev.At,
				Pick:   ov.Pick,
				Reason: reason,
			}
			// An overrule counts as a disagreement unless superseded by a later explicit personal rating.
			// An overrule always beats an unverified chat-batch rating regardless of timestamp.
			if e.rec.Rating == nil || e.rec.Rating.Derived || !e.rec.Rating.IsPersonal() || !e.rec.Rating.At.After(ev.At) {
				e.rec.Rating = &DecisionRating{
					Seq:     ev.Seq,
					At:      ev.At,
					Verdict: "disagree",
					WhyNot:  reason,
					Pick:    ov.Pick,
					Actor:   "user",
					Via:     ev.Via,
					Derived: true,
				}
			}

		case "rating":
			var rt ratingData
			if json.Unmarshal(ev.Data, &rt) != nil || rt.DecisionSeq == 0 {
				continue
			}
			e := get(ev.Project, rt.DecisionSeq)
			if e == nil {
				continue
			}
			if rt.Verdict == "cleared" {
				if ev.Actor == "user" && rt.UndoesBatchID != "" &&
					e.rec.Rating != nil && !e.rec.Rating.IsPersonal() && e.rec.Rating.BatchID == rt.UndoesBatchID {
					e.rec.Rating = nil
				}
				continue
			}
			if rt.Verdict != "agree" && rt.Verdict != "disagree" {
				continue
			}
			isPersonal := ev.Actor == "user" && !rt.Unverified && ev.Via != ViaOpenBotChat && rt.BatchID == ""
			if isPersonal {
				e.rec.Rating = &DecisionRating{
					Seq:     ev.Seq,
					At:      ev.At,
					Verdict: rt.Verdict,
					WhyNot:  rt.WhyNot,
					Pick:    rt.Pick,
					Actor:   ev.Actor,
					Via:     ev.Via,
					Derived: false,
				}
				continue
			}
			// Unverified chat-batch ratings never overwrite a personal rating or an overrule.
			if e.rec.Overrule != nil || e.rec.Rating.IsPersonal() {
				continue
			}
			e.rec.Rating = &DecisionRating{
				Seq:          ev.Seq,
				At:           ev.At,
				Verdict:      rt.Verdict,
				WhyNot:       rt.WhyNot,
				Pick:         rt.Pick,
				Actor:        ev.Actor,
				Via:          ev.Via,
				Derived:      false,
				Unverified:   true,
				SourceLabel:  ChatUnverifiedLabelPL,
				BatchID:      rt.BatchID,
				Mode:         rt.Mode,
				Bot:          rt.Bot,
				ProposedBy:   rt.ProposedBy,
				UserQuote:    rt.UserQuote,
				ConfirmQuote: rt.ConfirmQuote,
			}
		}
	}

	var cutoff time.Time
	if opts.Days > 0 {
		cutoff = now.Add(-time.Duration(opts.Days) * 24 * time.Hour)
	}

	out := make([]DecisionRecord, 0, len(all))
	for _, e := range all {
		rec := e.rec
		if rec.Kind == "decision" {
			switch {
			case rec.Overrule != nil:
				rec.Overrulable = false
				rec.NotOverrulable = "already overruled"
			case now.Sub(rec.At) >= KeptFor:
				rec.Overrulable = false
				rec.NotOverrulable = "older than 24 hours"
			case opts.BossRunning != nil && !opts.BossRunning(rec.Project):
				rec.Overrulable = false
				rec.NotOverrulable = "boss closed"
			default:
				rec.Overrulable = true
				rec.NotOverrulable = ""
			}
		}
		if !cutoff.IsZero() && rec.At.Before(cutoff) {
			continue
		}
		if rec.TakenBack && !opts.IncludeAnswers {
			continue
		}
		if opts.Unrated && (!rec.Rateable() || rec.Rating != nil) {
			continue
		}
		out = append(out, rec)
	}

	slices.SortFunc(out, func(a, b DecisionRecord) int {
		return cmp.Or(
			b.At.Compare(a.At),
			cmp.Compare(b.Seq, a.Seq),
			strings.Compare(a.Project, b.Project),
		)
	})
	return out
}

func convertOptions(opts []askOption) []DecisionOption {
	if len(opts) == 0 {
		return nil
	}
	out := make([]DecisionOption, len(opts))
	for i, o := range opts {
		out[i] = DecisionOption(o)
	}
	return out
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
