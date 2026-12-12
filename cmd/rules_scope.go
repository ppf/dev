package cmd

import (
	"slices"
	"strings"

	"github.com/ppf/dev/internal/rules"
)

// feedbackScope is whose feedback on rules the caller may read, as with the decision history it comes from: the user
// and the manager all of it, a boss its own project's, any other agent none.
type feedbackScope struct {
	all     bool
	project string
}

func rulesFeedbackScope() feedbackScope {
	all, project, err := rulesCallerScope(todoTmux())
	if err != nil {
		return feedbackScope{} // rules stay readable to every agent, without the feedback
	}
	return feedbackScope{all: all, project: project}
}

// reads reports whether the caller may read ref, "<project>:<seq>" or "<project>:#<item>"; never an unknown project's.
func (f feedbackScope) reads(ref string) bool {
	if f.all {
		return true
	}
	i := strings.LastIndex(ref, ":")
	return i > 0 && ref[:i] == f.project
}

// rule is r without the reasons and references the caller may not read: its text and state stay.
func (f feedbackScope) rule(r rules.Rule) rules.Rule {
	if r.PausedVia != rules.PausedByKind && !f.reads(r.PausedDecision) {
		r.PausedReason, r.PausedDecision = "", ""
	}
	if r.Proposal != nil {
		p := *r.Proposal
		if !f.reads(p.DecisionRef) {
			p.DecisionRef, p.WhyNot = "", ""
		}
		p.Evidence = f.evidence(p.Evidence)
		r.Proposal = &p
	}
	return r
}

// kind is k without the evidence references the caller may not read.
func (f feedbackScope) kind(k rules.Kind) rules.Kind {
	if k.Proposal != nil {
		p := *k.Proposal
		p.Evidence = f.evidence(p.Evidence)
		k.Proposal = &p
	}
	return k
}

func (f feedbackScope) evidence(e *rules.EvidenceSummary) *rules.EvidenceSummary {
	if e == nil {
		return nil
	}
	scoped := *e
	scoped.Refs = slices.DeleteFunc(slices.Clone(e.Refs), func(ref string) bool { return !f.reads(ref) })
	return &scoped
}
