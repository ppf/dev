package todo

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/sidebar"
)

// RequiredStreak is the number of consecutive matching user answers or 'agree'-rated decisions
// required before proposing a new rule, custom kind, or rule broadening (#708 / #730).
const RequiredStreak = 5

const (
	// EvidenceSourceUserAnswer marks an evidence item from the user's own answer.
	EvidenceSourceUserAnswer = "user_answer"
	// EvidenceSourceAgreeRating marks an evidence item from a settled decision the user rated "agree".
	EvidenceSourceAgreeRating = "agree_rating"
)

// EvidenceItem is one qualifying decision or user answer in a 5-in-a-row streak.
type EvidenceItem struct {
	Project  string    `json:"project"`
	Seq      uint64    `json:"seq"`
	At       time.Time `json:"at"`
	Source   string    `json:"source"` // EvidenceSourceUserAnswer or EvidenceSourceAgreeRating
	Question string    `json:"question"`
	Pick     string    `json:"pick"`
	Type     string    `json:"type,omitempty"`
}

// StreakReset records the most recent event that reset a streak to zero.
type StreakReset struct {
	Project string    `json:"project"`
	Seq     uint64    `json:"seq"`
	At      time.Time `json:"at"`
	Reason  string    `json:"reason"` // "disagree", "overrule", "different_pick"
}

// StreakReport summarizes a 5-in-a-row evidence streak with an explicit breakdown of
// user answers vs user 'agree' ratings.
type StreakReport struct {
	Total          int            `json:"total"`
	Required       int            `json:"required"`
	Met            bool           `json:"met"`
	UserAnswers    int            `json:"user_answers"`
	AgreeRatings   int            `json:"agree_ratings"`
	SkippedUnrated int            `json:"skipped_unrated"`
	Items          []EvidenceItem `json:"items,omitempty"`
	LastReset      *StreakReset   `json:"last_reset,omitempty"`
}

// Breakdown returns a human-readable summary showing total progress and the split
// between user answers and 'agree' ratings.
func (r StreakReport) Breakdown() string {
	req := r.Required
	if req <= 0 {
		req = RequiredStreak
	}
	ansWord := "user answers"
	if r.UserAnswers == 1 {
		ansWord = "user answer"
	}
	agreeWord := "agree ratings"
	if r.AgreeRatings == 1 {
		agreeWord = "agree rating"
	}
	return fmt.Sprintf("%d/%d (%d %s + %d %s)", r.Total, req, r.UserAnswers, ansWord, r.AgreeRatings, agreeWord)
}

// Refs returns "<project>:<seq>" strings for every qualifying item in the current unbroken streak.
func (r StreakReport) Refs() []string {
	out := make([]string, len(r.Items))
	for i, it := range r.Items {
		out[i] = fmt.Sprintf("%s:%d", it.Project, it.Seq)
	}
	return out
}

// StreakOptions controls how EvaluateStreak filters and matches picks.
type StreakOptions struct {
	Project  string   // when non-empty, only evaluate records from this project
	Projects []string // when non-empty, only evaluate records from these projects (or "_all")
	Type     string   // when non-empty, only evaluate records with this decision type
	// OutsideExistingKinds restricts evaluation to cases outside existing specific kinds
	// (untyped "" or generic "other"), used when proposing a new custom question kind.
	OutsideExistingKinds bool
	// Pick controls what counts as a matching pick:
	// "" or "recommended" matches the ask's single "(Recommended)" option;
	// any other non-empty string matches that option label case-insensitively.
	Pick string
}

func recordMatchesStreakOptions(rec DecisionRecord, opts StreakOptions) bool {
	if opts.Project != "" && rec.Project != opts.Project {
		return false
	}
	if len(opts.Projects) > 0 && !slices.Contains(opts.Projects, "_all") && !slices.Contains(opts.Projects, rec.Project) {
		return false
	}
	if opts.OutsideExistingKinds {
		return rec.Type == "" || rec.Type == "other"
	}
	if opts.Type != "" && rec.Type != opts.Type {
		return false
	}
	return true
}

// streakEventOrder returns the timestamp and sequence at which rec's effective streak event
// was recorded: for decisions with user feedback (overrule or rating), this is the feedback's
// own timestamp and sequence so late feedback resets or advances the streak when recorded.
func streakEventOrder(rec DecisionRecord) (time.Time, uint64) {
	if rec.Kind == "decision" {
		if rec.Overrule != nil {
			at := rec.Overrule.At
			if at.IsZero() {
				at = rec.At
			}
			seq := rec.Overrule.Seq
			if seq == 0 {
				seq = rec.Seq
			}
			return at, seq
		}
		if rec.Rating.IsPersonal() {
			at := rec.Rating.At
			if at.IsZero() {
				at = rec.At
			}
			seq := rec.Rating.Seq
			if seq == 0 {
				seq = rec.Seq
			}
			return at, seq
		}
	}
	return rec.At, rec.Seq
}

// EvaluateStreak computes the current unbroken streak across records in chronological order.
//
// Rules per contract (#708 & #730):
//   - User's own answers (Kind == "answer", Who == "user") matching the target pick add +1 UserAnswers.
//   - Settled decisions (Kind == "decision") rated "agree" by the user (and not overruled) matching the
//     target pick add +1 AgreeRatings.
//   - Answers the manager passed on never count and never reset the streak, rated or not.
//   - Unrated decisions (Rating == nil && Overrule == nil) and unverified chat-batch ratings (!Rating.IsPersonal()) do not count and do not reset the streak.
//   - Overrules, "disagree" ratings, and different picks reset the streak to 0 at the time the
//     feedback or answer was recorded.
func EvaluateStreak(records []DecisionRecord, opts StreakOptions) StreakReport {
	type orderedRecord struct {
		rec DecisionRecord
		at  time.Time
		seq uint64
	}
	filtered := make([]orderedRecord, 0, len(records))
	for _, rec := range records {
		if !recordMatchesStreakOptions(rec, opts) {
			continue
		}
		at, seq := streakEventOrder(rec)
		filtered = append(filtered, orderedRecord{rec: rec, at: at, seq: seq})
	}

	// Sort chronologically (oldest first) by effective event time so late feedback resets apply in true order.
	slices.SortFunc(filtered, func(a, b orderedRecord) int {
		return cmp.Or(
			a.at.Compare(b.at),
			cmp.Compare(a.seq, b.seq),
			strings.Compare(a.rec.Project, b.rec.Project),
			cmp.Compare(a.rec.Seq, b.rec.Seq),
		)
	})

	rep := StreakReport{
		Required: RequiredStreak,
	}
	reset := func(item orderedRecord, reason string) {
		rep.UserAnswers = 0
		rep.AgreeRatings = 0
		rep.Total = 0
		rep.Items = nil
		rep.LastReset = &StreakReset{
			Project: item.rec.Project,
			Seq:     item.seq,
			At:      item.at,
			Reason:  reason,
		}
	}

	for _, item := range filtered {
		rec := item.rec
		switch rec.Kind {
		case "answer":
			if rec.Who != "user" {
				continue
			}
			if !matchesTargetPick(rec, opts.Pick) {
				reset(item, "different_pick")
				continue
			}
			rep.UserAnswers++
			rep.Items = append(rep.Items, EvidenceItem{
				Project:  rec.Project,
				Seq:      rec.Seq,
				At:       rec.At,
				Source:   EvidenceSourceUserAnswer,
				Question: rec.Question,
				Pick:     rec.Pick,
				Type:     rec.Type,
			})

		case "decision":
			if rec.Overrule != nil {
				reset(item, "overrule")
				continue
			}
			if !rec.Rating.IsPersonal() {
				rep.SkippedUnrated++
				continue
			}
			switch rec.Rating.Verdict {
			case "disagree":
				reset(item, "disagree")
			case "agree":
				if !matchesTargetPick(rec, opts.Pick) {
					reset(item, "different_pick")
					continue
				}
				rep.AgreeRatings++
				rep.Items = append(rep.Items, EvidenceItem{
					Project:  rec.Project,
					Seq:      rec.Seq,
					At:       rec.At,
					Source:   EvidenceSourceAgreeRating,
					Question: rec.Question,
					Pick:     rec.Pick,
					Type:     rec.Type,
				})
			default:
				rep.SkippedUnrated++
			}
		}
	}

	rep.Total = rep.UserAnswers + rep.AgreeRatings
	rep.Met = rep.Total >= rep.Required
	return rep
}

// CheckJournalSources fails when the journal of one of projects (none: of any project) can't be tied to a tmux server:
// reads take it for absent, but a streak may be reset in it.
func CheckJournalSources(projects ...string) error {
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	if len(projects) == 0 {
		entries, err := os.ReadDir(filepath.Join(stateDir, "openbot"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() && !strings.HasPrefix(name, ".") && openbot.ValidProjectName(name) {
				projects = append(projects, name)
			}
		}
	}
	for _, project := range projects {
		if err := checkJournalSource(stateDir, project); err != nil {
			return fmt.Errorf("cannot tell which tmux server the journal of project %q belongs to: %w", project, err)
		}
	}
	return nil
}

func checkJournalSource(stateDir, project string) error {
	has, err := openbot.HasJournal(stateDir, project)
	if err != nil || !has {
		return err
	}
	source, err := os.ReadFile(filepath.Join(stateDir, "openbot", project, "source"))
	if err != nil {
		return err
	}
	boss := "boss-" + project
	if project == sidebar.Manager {
		boss = sidebar.Manager
	}
	if server, ok := strings.CutSuffix(string(source), "-"+sessionKey(boss)+".json"); !ok || server == "" {
		return fmt.Errorf("bad source %q", source)
	}
	return nil
}

// VerifyEvidenceRefs resolves each ref in refs against records (failing on missing, duplicate,
// or out-of-filter refs), evaluates the full chronological stream for opts, and verifies that
// every cited ref belongs to the current unbroken qualifying run (so cited refs cannot skip a reset).
func VerifyEvidenceRefs(records []DecisionRecord, refs []DecisionRef, opts StreakOptions) (StreakReport, error) {
	if len(refs) == 0 {
		return StreakReport{}, errors.New("at least one decision reference (<project>:<seq>) is required")
	}
	index := make(map[DecisionRef]DecisionRecord, len(records))
	for _, rec := range records {
		index[DecisionRef{Project: rec.Project, Seq: rec.Seq}] = rec
	}

	seen := make(map[DecisionRef]bool, len(refs))
	for _, ref := range refs {
		if seen[ref] {
			return StreakReport{}, fmt.Errorf("duplicate decision reference %s:%d", ref.Project, ref.Seq)
		}
		seen[ref] = true
		rec, ok := index[ref]
		if !ok {
			return StreakReport{}, fmt.Errorf("decision reference %s:%d not found in journal", ref.Project, ref.Seq)
		}
		if opts.Project != "" && rec.Project != opts.Project {
			return StreakReport{}, fmt.Errorf("decision reference %s:%d is in project %q, want %q", ref.Project, ref.Seq, rec.Project, opts.Project)
		}
		if len(opts.Projects) > 0 && !slices.Contains(opts.Projects, "_all") && !slices.Contains(opts.Projects, rec.Project) {
			return StreakReport{}, fmt.Errorf("decision reference %s:%d is in project %q, outside %s", ref.Project, ref.Seq, rec.Project, strings.Join(opts.Projects, ", "))
		}
		if opts.OutsideExistingKinds {
			if rec.Type != "" && rec.Type != "other" {
				return StreakReport{}, fmt.Errorf("decision reference %s:%d has existing type %q (new-kind evidence must be outside existing kinds)", ref.Project, ref.Seq, rec.Type)
			}
		} else if opts.Type != "" && rec.Type != opts.Type {
			return StreakReport{}, fmt.Errorf("decision reference %s:%d has type %q, want %q", ref.Project, ref.Seq, rec.Type, opts.Type)
		}
	}

	full := EvaluateStreak(records, opts)
	inRun := make(map[DecisionRef]bool, len(full.Items))
	for _, it := range full.Items {
		inRun[DecisionRef{Project: it.Project, Seq: it.Seq}] = true
	}
	for _, ref := range refs {
		if !inRun[ref] {
			if full.LastReset != nil {
				return StreakReport{}, fmt.Errorf("decision reference %s:%d is not in the current unbroken qualifying streak (reset by %s:%d: %s)",
					ref.Project, ref.Seq, full.LastReset.Project, full.LastReset.Seq, full.LastReset.Reason)
			}
			return StreakReport{}, fmt.Errorf("decision reference %s:%d is not a qualifying evidence item", ref.Project, ref.Seq)
		}
	}

	rep := StreakReport{
		Required:       RequiredStreak,
		SkippedUnrated: full.SkippedUnrated,
		LastReset:      full.LastReset,
	}
	for _, it := range full.Items {
		if !seen[DecisionRef{Project: it.Project, Seq: it.Seq}] {
			continue
		}
		switch it.Source {
		case EvidenceSourceUserAnswer:
			rep.UserAnswers++
		case EvidenceSourceAgreeRating:
			rep.AgreeRatings++
		}
		rep.Items = append(rep.Items, it)
	}
	rep.Total = rep.UserAnswers + rep.AgreeRatings
	rep.Met = rep.Total >= rep.Required
	return rep, nil
}

func matchesTargetPick(rec DecisionRecord, wantPick string) bool {
	want := strings.TrimSpace(wantPick)
	if want == "" || strings.EqualFold(want, "recommended") {
		recLabel, ok := singleRecommendedLabel(rec.Options)
		if !ok {
			return false
		}
		return strings.EqualFold(strings.TrimSpace(rec.Pick), recLabel)
	}
	return strings.EqualFold(strings.TrimSpace(rec.Pick), want)
}

func singleRecommendedLabel(opts []DecisionOption) (string, bool) {
	var label string
	count := 0
	for _, opt := range opts {
		if opt.Recommended {
			label = strings.TrimSpace(opt.Label)
			count++
		}
	}
	if count != 1 || label == "" {
		return "", false
	}
	return label, true
}
