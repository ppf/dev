package serve

import (
	"log"
	"net/http"
	"strings"
	"time"
)

type withdrawRuleReq struct {
	Scope          string `json:"scope"`
	Number         string `json:"number"`
	ApprovedSHA256 string `json:"approved_sha256"`
}

func (req *withdrawRuleReq) check() string {
	if req.Scope == "" || req.Number == "" || req.ApprovedSHA256 == "" {
		return `send {"scope":"dev","number":"1","approved_sha256":"..."} as the page showed the rule`
	}
	return ""
}

// withdrawRuleRes confirms a withdrawal to the page with the record's own time.
type withdrawRuleRes struct {
	WithdrawnAt time.Time `json:"withdrawn_at"`
}

// ManagerRule is one decision rule as the page shows it: what dev rules show prints, less the paused decision and the
// proposal's text.
type ManagerRule struct {
	// Number is the rule's number in digits, none for a file without one: a JSON number loses digits past 2^53.
	Number      string     `json:"number,omitempty"`
	Scope       string     `json:"scope"`
	Name        string     `json:"name,omitempty"`
	Type        string     `json:"type,omitempty"`
	Pick        string     `json:"pick,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	Text        string     `json:"text,omitempty"`
	Diff        string     `json:"diff,omitempty"`
	ApprovedAt  *time.Time `json:"approved_at,omitempty"`
	ApprovedVia string     `json:"approved_via,omitempty"`
	// ApprovedSHA256 is the digest of the approved text, of an active rule only: a withdrawal from the page names it.
	ApprovedSHA256 string     `json:"approved_sha256,omitempty"`
	WithdrawnAt    *time.Time `json:"withdrawn_at,omitempty"`
	WithdrawnVia   string     `json:"withdrawn_via,omitempty"`
	PausedAt       *time.Time `json:"paused_at,omitempty"`
	PausedByKind   bool       `json:"paused_by_kind,omitempty"`
	PausedReason   string     `json:"paused_reason,omitempty"`
	// Proposed is the direction of a proposed revision that waits: dev rules approve then approves it, not Text.
	Proposed string `json:"proposed,omitempty"`
	// Unseen is whether a text above had characters a reader can't see, written out as codes.
	Unseen bool `json:"unseen,omitempty"`
}

// ManagerRulesResponse is the rules of one project and of all projects, or every rule.
type ManagerRulesResponse struct {
	Rules []ManagerRule `json:"rules"`
	// Projects are the projects that have rules, whatever the filter: only names the filter takes and a reader sees whole.
	Projects []string `json:"projects"`
	// Damaged is whether the rules' or the kinds' approvals can't be read: the rules they cover are then invalid.
	Damaged bool `json:"damaged,omitempty"`
}

func (cfg Config) managerRules(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerRules == nil {
		writeError(w, http.StatusNotImplemented, "rules are not configured")
		return
	}
	res, err := cfg.ManagerRules(strings.TrimSpace(r.URL.Query().Get("project")))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager rules: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the rules")
		return
	}
	if res.Rules == nil {
		res.Rules = []ManagerRule{}
	}
	if res.Projects == nil {
		res.Projects = []string{}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, res)
}

// managerWithdrawRule is the page's only write to a rule: it switches one off. No route approves a rule.
func (cfg Config) managerWithdrawRule(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerWithdrawRule == nil {
		writeError(w, http.StatusNotImplemented, "withdrawing a rule is not configured")
		return
	}
	var req withdrawRuleReq
	if !decode(w, r, &req, req.check) {
		return
	}
	at, err := cfg.ManagerWithdrawRule(req.Scope, req.Number, req.ApprovedSHA256, pairedDevice(r))
	if err != nil {
		act(w, err)
		return
	}
	writeJSON(w, http.StatusOK, withdrawRuleRes{WithdrawnAt: at})
}
