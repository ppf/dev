package todo

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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
	Project string // when non-empty, only evaluate records from this project
	Type    string // when non-empty, only evaluate records with this decision type
	// Pick controls what counts as a matching pick:
	// "" or "recommended" matches the ask's single "(Recommended)" option;
	// any other non-empty string matches that option label case-insensitively.
	Pick string
}

// EvaluateStreak computes the current unbroken streak across records in chronological order.
//
// Rules per contract (#708 & #730):
//   - User's own answers (Kind == "answer", Who == "user") matching the target pick add +1 UserAnswers.
//   - Settled decisions (Kind == "decision") rated "agree" by the user (and not overruled) matching the
//     target pick add +1 AgreeRatings.
//   - Unrated decisions (Rating == nil && Overrule == nil) do not count and do not reset the streak.
//   - Overrules, "disagree" ratings, and different picks reset the streak to 0.
func EvaluateStreak(records []DecisionRecord, opts StreakOptions) StreakReport {
	filtered := make([]DecisionRecord, 0, len(records))
	for _, rec := range records {
		if opts.Project != "" && rec.Project != opts.Project {
			continue
		}
		if opts.Type != "" && rec.Type != opts.Type {
			continue
		}
		filtered = append(filtered, rec)
	}

	// Sort chronologically (oldest first) so resets apply in true event order.
	slices.SortFunc(filtered, func(a, b DecisionRecord) int {
		return cmp.Or(
			a.At.Compare(b.At),
			cmp.Compare(a.Seq, b.Seq),
			strings.Compare(a.Project, b.Project),
		)
	})

	rep := StreakReport{
		Required: RequiredStreak,
	}
	reset := func(rec DecisionRecord, reason string) {
		rep.UserAnswers = 0
		rep.AgreeRatings = 0
		rep.Total = 0
		rep.Items = nil
		rep.LastReset = &StreakReset{
			Project: rec.Project,
			Seq:     rec.Seq,
			At:      rec.At,
			Reason:  reason,
		}
	}

	for _, rec := range filtered {
		switch rec.Kind {
		case "answer":
			if rec.Who != "user" {
				continue
			}
			if !matchesTargetPick(rec, opts.Pick) {
				reset(rec, "different_pick")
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
				reset(rec, "overrule")
				continue
			}
			if rec.Rating == nil {
				rep.SkippedUnrated++
				continue
			}
			switch rec.Rating.Verdict {
			case "disagree":
				reset(rec, "disagree")
			case "agree":
				if !matchesTargetPick(rec, opts.Pick) {
					reset(rec, "different_pick")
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

// VerifyEvidenceRefs resolves each ref in refs against records (failing on missing, duplicate,
// or out-of-filter refs) and evaluates the chronological streak across those resolved records.
func VerifyEvidenceRefs(records []DecisionRecord, refs []DecisionRef, opts StreakOptions) (StreakReport, error) {
	if len(refs) == 0 {
		return StreakReport{}, errors.New("at least one decision reference (<project>:<seq>) is required")
	}
	index := make(map[DecisionRef]DecisionRecord, len(records))
	for _, rec := range records {
		index[DecisionRef{Project: rec.Project, Seq: rec.Seq}] = rec
	}

	seen := make(map[DecisionRef]bool, len(refs))
	selected := make([]DecisionRecord, 0, len(refs))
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
		if opts.Type != "" && rec.Type != opts.Type {
			return StreakReport{}, fmt.Errorf("decision reference %s:%d has type %q, want %q", ref.Project, ref.Seq, rec.Type, opts.Type)
		}
		selected = append(selected, rec)
	}
	return EvaluateStreak(selected, opts), nil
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
