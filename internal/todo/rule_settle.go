package todo

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/rules"
)

// MaxDailyRuleDrafts is the daily cap on rule-settled asks of type "draft" across all projects.
const MaxDailyRuleDrafts = 5

// MaxDailyCustomKindDecisions is the daily cap on rule-settled asks per custom kind across all projects.
const MaxDailyCustomKindDecisions = rules.MaxDailyCustomKindDecisions

// RuleRef identifies the exact approved rule file used to settle an ask.
type RuleRef struct {
	ID     int    `json:"id"`
	SHA256 string `json:"sha256"`
}

// withRuleSettleLock serializes rule-based settles and negative feedback (disagree/overrule)
// across all boss lists so daily caps and rule pauses cannot race with settlement commits.
// Lock order: draft-rule.lock -> approvals.lock -> list.lock -> events.lock.
func (s Store) withRuleSettleLock(fn func() error) error {
	openbotRoot := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot")
	if err := os.MkdirAll(openbotRoot, 0o700); err != nil {
		return fmt.Errorf("cannot prepare rule settle lock: %w", err)
	}
	lockPath := filepath.Join(openbotRoot, "draft-rule.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open rule settle lock: %w", err)
	}
	defer func() { _ = lockFile.Close() }()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("cannot lock rule settle: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// checkJournalWritable verifies the project's events.jsonl can be opened for appending before committing a rule settle.
func checkJournalWritable(stateDir, project string) error {
	eventsPath := filepath.Join(stateDir, "openbot", project, "events.jsonl")
	f, err := os.OpenFile(eventsPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("journal %s is not writable: %w", eventsPath, err)
	}
	return f.Close()
}

func (s Store) validateRuleForSettle(f *file, p Item, ruleNum int, rv *rules.ReadView, now time.Time) (rules.Rule, error) {
	if ruleNum < 1 {
		return rules.Rule{}, fmt.Errorf("--rule %d: rule number must be 1 or more", ruleNum)
	}
	if len(p.Options) < 2 {
		return rules.Rule{}, fmt.Errorf("item %d has one option, none to overrule it with: the user answers it", p.ID)
	}
	if recommended(p.Options) != 1 {
		return rules.Rule{}, fmt.Errorf("item %d has no one recommended option: the user answers it", p.ID)
	}
	if p.Type == "" {
		return rules.Rule{}, fmt.Errorf("item %d has no --type: cannot settle with --rule %d (leave it to the user)", p.ID, ruleNum)
	}
	if rules.IsForbiddenCustomKind(p.Type) {
		return rules.Rule{}, fmt.Errorf("item %d has forbidden --type %q: always-user kinds and generic \"other\" cannot be settled by rule (leave it to the user)", p.ID, p.Type)
	}
	project, ok := strings.CutPrefix(s.boss, "boss-")
	if !ok || project == "" || !openbot.ValidProjectName(project) {
		return rules.Rule{}, fmt.Errorf("--rule %d settles only a project boss's ask (leave item %d to the user)", ruleNum, p.ID)
	}

	var matched []rules.Rule
	var err error
	if rv != nil {
		matched, err = rv.Find(ruleNum)
	} else {
		rs := s.rulesStore
		if rs == nil {
			rs, err = rules.DefaultStore()
			if err != nil {
				return rules.Rule{}, fmt.Errorf("cannot load rules store for --rule %d: %w", ruleNum, err)
			}
		}
		matched, err = rs.Find(ruleNum)
	}
	if err != nil {
		return rules.Rule{}, fmt.Errorf("cannot verify rule #%d: %w", ruleNum, err)
	}
	if len(matched) == 0 {
		return rules.Rule{}, fmt.Errorf("rule #%d not found: leave item %d to the user", ruleNum, p.ID)
	}
	if len(matched) > 1 {
		return rules.Rule{}, fmt.Errorf("rule #%d is duplicated across scopes and cannot be used: leave item %d to the user", ruleNum, p.ID)
	}
	r := matched[0]
	if !r.Usable() {
		return rules.Rule{}, fmt.Errorf("rule #%d (%s) is %s, not active: leave item %d to the user", r.Number, r.Scope, r.State, p.ID)
	}
	if r.Scope != rules.AllScope && r.Scope != project {
		return rules.Rule{}, fmt.Errorf("rule #%d applies to %q, not project %q: leave item %d to the user", r.Number, r.Scope, project, p.ID)
	}
	if r.Type != p.Type {
		return rules.Rule{}, fmt.Errorf("rule #%d is for type %q, not %q: leave item %d to the user", r.Number, r.Type, p.Type, p.ID)
	}
	if r.Pick != rules.PickRecommended {
		return rules.Rule{}, fmt.Errorf("rule #%d pick %q is not supported: leave item %d to the user", r.Number, r.Pick, p.ID)
	}
	if p.Type == "draft" {
		count, err := s.countDailyRuleDecisions(f, "draft", now)
		if err != nil {
			return rules.Rule{}, fmt.Errorf("cannot verify daily draft rule limit: %w", err)
		}
		if count >= MaxDailyRuleDrafts {
			return rules.Rule{}, fmt.Errorf("daily limit of %d rule-settled drafts reached (%d today): leave item %d to the user", MaxDailyRuleDrafts, count, p.ID)
		}
	} else if !rules.IsBuiltinType(p.Type) {
		var k rules.Kind
		var found bool
		var kerr error
		if rv != nil {
			k, found, kerr = rv.FindKind(p.Type)
		} else {
			rs := s.rulesStore
			if rs == nil {
				rs, kerr = rules.DefaultStore()
			}
			if kerr == nil {
				k, found, kerr = rs.FindKind(p.Type)
			}
		}
		if kerr != nil {
			return rules.Rule{}, fmt.Errorf("cannot verify custom kind %q: %w", p.Type, kerr)
		}
		if !found {
			return rules.Rule{}, fmt.Errorf("custom kind %q is not defined: leave item %d to the user", p.Type, p.ID)
		}
		if !k.Usable() {
			return rules.Rule{}, fmt.Errorf("custom kind %q is %s, not active: leave item %d to the user", k.Kind, k.State, p.ID)
		}
		if !k.AppliesTo(project) {
			return rules.Rule{}, fmt.Errorf("custom kind %q applies to %s, not project %q: leave item %d to the user", k.Kind, strings.Join(k.Projects, ", "), project, p.ID)
		}
		count, err := s.countDailyRuleDecisions(f, p.Type, now)
		if err != nil {
			return rules.Rule{}, fmt.Errorf("cannot verify daily custom kind limit for %q: %w", p.Type, err)
		}
		if count >= MaxDailyCustomKindDecisions {
			return rules.Rule{}, fmt.Errorf("daily limit of %d rule-settled decisions for custom kind %q reached (%d today): leave item %d to the user", MaxDailyCustomKindDecisions, p.Type, count, p.ID)
		}
	}
	if r.ApprovedAt != nil {
		paused, why, perr := s.hasRuleFeedbackPause(r.Number, r.SHA256, *r.ApprovedAt)
		if perr != nil {
			return rules.Rule{}, fmt.Errorf("cannot verify feedback history for rule #%d: %w", r.Number, perr)
		}
		if paused {
			return rules.Rule{}, fmt.Errorf("rule #%d (%s) is paused after negative user feedback (%s): leave item %d to the user", r.Number, r.Scope, why, p.ID)
		}
	}
	return r, nil
}

// pauseRuleOnFeedback immediately pauses the active rule referenced by ref after a user's
// "disagree" rating or overrule. No-op if the rule is not currently active with ref.SHA256.
func (s Store) pauseRuleOnFeedback(ref *RuleRef, via, reason, decisionRef string) error {
	if ref == nil || ref.ID < 1 {
		return nil
	}
	rs := s.rulesStore
	if rs == nil {
		var err error
		if rs, err = rules.DefaultStore(); err != nil {
			return fmt.Errorf("feedback saved, but rule #%d could not be paused: %w", ref.ID, err)
		}
	}
	if _, _, err := rs.PauseByNumber(ref.ID, ref.SHA256, via, reason, decisionRef); err != nil {
		return fmt.Errorf("feedback saved, but rule #%d could not be paused: %w", ref.ID, err)
	}
	return nil
}

// hasRuleFeedbackPause scans project journals for any overrule or effective "disagree" rating
// recorded after approvedAt against a decision settled with (ruleID, ruleSHA).
func (s Store) hasRuleFeedbackPause(ruleID int, ruleSHA string, approvedAt time.Time) (bool, string, error) {
	type projSeq struct {
		project string
		seq     uint64
	}
	openbotRoot := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot")
	entries, err := os.ReadDir(openbotRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, "", nil
		}
		return false, "", fmt.Errorf("read journal directory %s: %w", openbotRoot, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !entry.IsDir() {
			continue
		}
		projDir := filepath.Join(openbotRoot, name)
		matchedSettles := make(map[projSeq]bool)
		// A later "agree" re-rating does not lift a pause: only a fresh approval does, as with a recorded pause.
		var pauseWhy string
		err := scanProjectJournal(projDir, func(ev openbot.Event) error {
			if pauseWhy != "" {
				return nil
			}
			switch ev.Type {
			case "settle":
				var d decisionData
				if err := json.Unmarshal(ev.Data, &d); err != nil {
					return fmt.Errorf("corrupt settle row in journal %q: %w", ev.Project, err)
				}
				if d.Rule != nil && d.Rule.ID == ruleID && d.Rule.SHA256 == ruleSHA {
					matchedSettles[projSeq{project: ev.Project, seq: ev.Seq}] = true
				}
			case "overrule":
				var ov overruleData
				if err := json.Unmarshal(ev.Data, &ov); err != nil {
					return fmt.Errorf("corrupt overrule row in journal %q: %w", ev.Project, err)
				}
				if matchedSettles[projSeq{project: ev.Project, seq: ov.DecisionSeq}] && ev.At.After(approvedAt) {
					pauseWhy = "overrule"
				}
			case "rating":
				var rt ratingData
				if err := json.Unmarshal(ev.Data, &rt); err != nil {
					return fmt.Errorf("corrupt rating row in journal %q: %w", ev.Project, err)
				}
				// Unverified chat-batch ratings and undo rows never pause active rules.
				if ev.Actor != "user" || ev.Via == ViaOpenBotChat || rt.Unverified || rt.BatchID != "" || rt.Verdict == "cleared" {
					break
				}
				if rt.Verdict == "disagree" && matchedSettles[projSeq{project: ev.Project, seq: rt.DecisionSeq}] && ev.At.After(approvedAt) {
					pauseWhy = cmp.Or(rt.WhyNot, "disagree rating")
				}
			}
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if pauseWhy != "" {
			return true, pauseWhy, nil
		}
	}
	return false, "", nil
}

func sameLocalDay(a, b time.Time) bool {
	ay, am, ad := a.In(time.Local).Date()
	by, bm, bd := b.In(time.Local).Date()
	return ay == by && am == bm && ad == bd
}

type ruleEventKey struct {
	project string
	askKey  string
	rev     uint64
}

// countDailyRuleDecisions counts non-baseline rule-settled decisions of decisionType on now's local calendar day
// across all project R2 journals under the state directory, the outbox rows queued on f and those committed to another
// project's list but not yet in its journal. Fails closed on unreadable or damaged journal and list files.
func (s Store) countDailyRuleDecisions(f *file, decisionType string, now time.Time) (int, error) {
	seen := make(map[ruleEventKey]bool)
	count := 0

	consider := func(ev openbot.Event) error {
		if ev.Type != "settle" || !sameLocalDay(ev.At, now) {
			return nil
		}
		var data decisionData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return fmt.Errorf("corrupt settle row in journal %q: %w", ev.Project, err)
		}
		if data.Baseline || data.Rule == nil || data.Snapshot.DecisionType == nil || *data.Snapshot.DecisionType != decisionType {
			return nil
		}
		key := ruleEventKey{project: ev.Project, askKey: ev.AskKey, rev: ev.Rev}
		if key.askKey != "" && seen[key] {
			return nil
		}
		if key.askKey != "" {
			seen[key] = true
		}
		count++
		return nil
	}

	openbotRoot := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "openbot")
	entries, err := os.ReadDir(openbotRoot)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("read journal directory %s: %w", openbotRoot, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !entry.IsDir() {
			continue
		}
		projDir := filepath.Join(openbotRoot, name)
		// The list before the journal: a row published in between is then in the journal, never missed in both.
		pending, err := s.pendingRows(projDir)
		if err != nil {
			return 0, err
		}
		for _, ev := range pending {
			if err := consider(ev); err != nil {
				return 0, err
			}
		}
		if err := scanProjectJournal(projDir, consider); err != nil {
			return 0, err
		}
	}

	if f != nil && f.OpenBot != nil {
		for _, ev := range f.OpenBot.Pending {
			if err := consider(ev); err != nil {
				return 0, err
			}
		}
		for _, ev := range f.OpenBot.Unnumbered {
			if err := consider(ev); err != nil {
				return 0, err
			}
		}
	}
	return count, nil
}

// pendingRows reads the rows committed to projDir's list that its journal may not have yet; none for s's own list,
// which the caller holds. It takes no lock: a list is replaced by a rename, so the read is never torn.
func (s Store) pendingRows(projDir string) ([]openbot.Event, error) {
	source, err := os.ReadFile(filepath.Join(projDir, "source"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read journal source: %w", err)
	}
	path := filepath.Join(filepath.Dir(s.path), filepath.Base(string(source)))
	if path == s.path {
		return nil, nil
	}
	f, err := Store{path: path}.read()
	if err != nil {
		return nil, fmt.Errorf("read pending decisions: %w", err)
	}
	if f.OpenBot == nil {
		return nil, nil
	}
	return slices.Concat(f.OpenBot.Pending, f.OpenBot.Unnumbered), nil
}

func scanProjectJournal(projDir string, visit func(openbot.Event) error) error {
	lockPath := filepath.Join(projDir, "events.lock")
	if lockFile, err := os.Open(lockPath); err == nil {
		defer func() { _ = lockFile.Close() }()
		if ferr := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_SH); ferr != nil {
			return fmt.Errorf("lock journal %s: %w", lockPath, ferr)
		}
		defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("open journal lock %s: %w", lockPath, err)
	}

	eventsPath := filepath.Join(projDir, "events.jsonl")
	ef, err := os.Open(eventsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open journal %s: %w", eventsPath, err)
	}
	defer func() { _ = ef.Close() }()

	br := bufio.NewReader(ef)
	lineNum := 0
	for {
		line, rerr := br.ReadBytes('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return fmt.Errorf("read journal %s: %w", eventsPath, rerr)
		}
		if len(line) > 0 {
			lineNum++
			if rerr == io.EOF && line[len(line)-1] != '\n' {
				return fmt.Errorf("journal %s:%d: incomplete trailing line", eventsPath, lineNum)
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				if rerr == io.EOF {
					break
				}
				continue
			}
			var ev openbot.Event
			if err := json.Unmarshal(trimmed, &ev); err != nil {
				return fmt.Errorf("journal %s:%d: %w", eventsPath, lineNum, err)
			}
			if err := visit(ev); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
	}
	return nil
}
