package cmd

import (
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/serve"
)

// managerRules is the page's reading of the rules: dev rules [--project] for the list, dev rules show for each rule.
func managerRules(project string) (serve.ManagerRulesResponse, error) {
	store, err := rules.DefaultStore()
	if err != nil {
		return serve.ManagerRulesResponse{}, err
	}
	return managerRulesFrom(store, project)
}

func managerRulesFrom(store *rules.Store, project string) (serve.ManagerRulesResponse, error) {
	if project != "" {
		if err := rules.ValidateScope(project); err != nil {
			return serve.ManagerRulesResponse{}, serve.Refused{Code: http.StatusBadRequest, Err: errors.New("invalid project name")}
		}
	}
	res := serve.ManagerRulesResponse{}
	// Damaged approvals still come with the rules, those they cover invalid: the page says so and still names them
	list := func(scope string) ([]rules.Rule, error) {
		found, err := store.List(scope)
		if errors.Is(err, rules.ErrApprovals) {
			res.Damaged = true
			return found, nil
		}
		return found, err
	}
	all, err := list("")
	if err != nil {
		return serve.ManagerRulesResponse{}, err
	}
	for _, r := range all {
		if _, unseen := herd.MarkUnseen(r.Scope); r.Scope != rules.AllScope && !unseen && rules.ValidateScope(r.Scope) == nil && !slices.Contains(res.Projects, r.Scope) {
			res.Projects = append(res.Projects, r.Scope)
		}
	}
	slices.Sort(res.Projects)
	shown := all
	if project != "" {
		if shown, err = list(project); err != nil {
			return serve.ManagerRulesResponse{}, err
		}
	}
	// The page's reader is the user's paired device, who reads every reason, as the user does in a terminal
	scope := feedbackScope{all: true}
	scrub := homeScrubber()
	for _, r := range shown {
		res.Rules = append(res.Rules, managerRule(scope.rule(r), scrub))
	}
	return res, nil
}

// managerRule is r for the page: the text dev rules show prints for its state, each character a reader can't see
// written out as a code.
func managerRule(r rules.Rule, scrub func(string) string) serve.ManagerRule {
	out := serve.ManagerRule{
		State:        string(r.State),
		ApprovedAt:   r.ApprovedAt,
		WithdrawnAt:  r.WithdrawnAt,
		PausedAt:     r.PausedAt,
		PausedByKind: r.PausedVia == rules.PausedByKind,
	}
	if r.Number > 0 {
		out.Number = strconv.Itoa(r.Number)
	}
	mark := func(s string) string {
		s, found := herd.MarkUnseen(strings.ReplaceAll(s, "\r\n", "\n"))
		out.Unseen = out.Unseen || found
		return s
	}
	out.Scope = mark(r.Scope)
	out.Name = mark(r.Name)
	if r.Name == "" && r.Path != "" {
		out.Name = mark(filepath.Base(r.Path))
	}
	out.Type = mark(r.Type)
	out.Pick = mark(r.Pick)
	out.Summary = mark(r.Summary)
	out.Reason = mark(scrub(r.Reason))
	// The store's reason for approvals it can't read names their file, wherever the state is kept, and says that no
	// rule is active, which is not so when only the kinds' approvals are damaged
	if r.State == rules.StateInvalid && strings.HasPrefix(r.Reason, rules.ErrApprovals.Error()) {
		out.Reason = "its approvals can't be read"
	}
	if r.Proposal != nil {
		out.Proposed = mark(r.Proposal.Direction)
	}
	out.ApprovedVia = mark(r.ApprovedVia)
	// A scope the page can't send back as it is leaves the withdrawal to the terminal
	if r.State == rules.StateActive && out.Scope == r.Scope {
		out.ApprovedSHA256 = r.ApprovedSHA256
	}
	out.WithdrawnVia = mark(r.WithdrawnVia)
	out.PausedReason = mark(r.PausedReason)
	switch r.State {
	case rules.StateChanged:
		out.Diff = mark(rules.Diff(r.ApprovedText, r.Text))
		out.Text = mark(r.Text)
	case rules.StateDeleted:
		out.Text = mark(r.ApprovedText)
	default:
		out.Text = mark(r.Text)
	}
	return out
}

// errRuleMoved is what the page hears when the rule is no longer what it showed: nothing was written.
var errRuleMoved = serve.Refused{Code: http.StatusConflict, Err: errors.New("the rule is no longer active with the approved text the page showed: nothing was withdrawn")}

var errRuleInvalid = serve.Refused{Code: http.StatusBadRequest, Err: errors.New("invalid rule")}

// managerWithdrawRule is dev rules withdraw --scope from the page, but only of the active rule with the digest the page
// showed; the route's guard checks the rates right.
func managerWithdrawRule(scope, number, approvedSHA256 string, device *openbot.Device) error {
	store, err := rules.DefaultStore()
	if err != nil {
		return err
	}
	return managerWithdrawRuleFrom(store, scope, number, approvedSHA256, device)
}

func managerWithdrawRuleFrom(store *rules.Store, scope, digits, approvedSHA256 string, device *openbot.Device) error {
	if device == nil || (strings.TrimSpace(device.ID) == "" && strings.TrimSpace(device.Label) == "") {
		return serve.Refused{Code: http.StatusForbidden, Err: errors.New("only the user withdraws a rule")}
	}
	number, err := rules.ParseNumberString(digits)
	// An empty digest would withdraw whatever is approved now
	if err != nil || rules.ValidateScope(scope) != nil || approvedSHA256 == "" {
		return errRuleInvalid
	}
	found, err := store.Find(number)
	if err != nil {
		return err
	}
	// Only the rule the page showed: a rule changed, deleted, paused or withdrawn since is left as it is
	shown := slices.ContainsFunc(found, func(r rules.Rule) bool {
		return r.Scope == scope && r.State == rules.StateActive && r.ApprovedSHA256 == approvedSHA256
	})
	if !shown {
		return errRuleMoved
	}
	_, err = store.Withdraw(scope, number, approvedSHA256, "web")
	switch {
	case errors.Is(err, rules.ErrChanged), errors.Is(err, rules.ErrNotApproved):
		return errRuleMoved
	case errors.Is(err, rules.ErrInvalid):
		return errRuleInvalid
	}
	return err
}
