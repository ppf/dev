package auto

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/worktree"
)

// gitHubFresh is how long GitHub's answer holds: the write it is for follows at once.
const gitHubFresh = 30 * time.Second

// Target is the pull request or the commit a decision acts on.
type Target struct {
	Repo   string // owner/name, lower case
	PR     int
	Commit string // 40 hex digits; of a PR, the head a command pins
	Tag    string // the tag a release command makes, "" for a card
}

func (t Target) String() string {
	if t.PR != 0 {
		return fmt.Sprintf("%s#%d", t.Repo, t.PR)
	}
	return t.Repo + "@" + t.Commit
}

var (
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repoPartRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	numberedRe = regexp.MustCompile(`(?:\b(?:prs?|pull\s+requests?)\s*#?|/pull/|#)(\d+)`)
)

// ParseTarget reads a GitHub link to a pull request or to a commit by its full id.
func ParseTarget(link string) (Target, error) {
	unclear := GateError{Code: GateGitHub, Message: "no link to a GitHub pull request (https://github.com/<owner>/<repo>/pull/<n>) or commit (.../commit/<full id>)"}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.RawQuery != "" || u.Fragment != "" {
		return Target{}, unclear
	}
	part := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(part) != 4 || !repoPartRe.MatchString(part[0]) || !repoPartRe.MatchString(part[1]) {
		return Target{}, unclear
	}
	t := Target{Repo: strings.ToLower(part[0] + "/" + part[1])}
	switch {
	case part[2] == "pull":
		if t.PR, err = strconv.Atoi(part[3]); err != nil || t.PR < 1 || strconv.Itoa(t.PR) != part[3] {
			return Target{}, unclear
		}
	case part[2] == "commit" && commitRe.MatchString(part[3]):
		t.Commit = part[3]
	default:
		return Target{}, unclear
	}
	return t, nil
}

// cardTarget is the one pull request or commit card it links, as its action needs.
func cardTarget(it todo.Item) (Target, error) {
	t, err := ParseTarget(it.Link)
	if err != nil {
		return Target{}, err
	}
	if it.Action == ActionRelease {
		if t.Commit == "" {
			return Target{}, GateError{Code: GateGitHub, Message: "a release card links the commit to release (.../commit/<full id>)"}
		}
		return t, nil
	}
	if t.PR == 0 {
		return Target{}, GateError{Code: GateGitHub, Message: "a merge card links the pull request to merge (.../pull/<n>)"}
	}
	for _, s := range decidedText(it) {
		for _, m := range numberedRe.FindAllStringSubmatch(strings.ToLower(s), -1) {
			if m[1] != strconv.Itoa(t.PR) {
				return Target{}, GateError{Code: GateActionUnclear, Message: fmt.Sprintf("card names #%s but links pull request %d", m[1], t.PR)}
			}
		}
	}
	return t, nil
}

// GitHubProof is what GitHub said about a Target. Only AskGitHub makes one that passes.
type GitHubProof struct {
	target Target
	commit string
	at     time.Time
	err    error
}

// Commit is the commit GitHub answered for, "" without an answer.
func (g *GitHubProof) Commit() string {
	if g == nil {
		return ""
	}
	return g.commit
}

func (g *GitHubProof) check(t Target, now time.Time) error {
	switch {
	case g == nil:
		return GateError{Code: GateGitHub, Message: "GitHub wasn't asked about " + t.String()}
	case g.err != nil:
		return GateError{Code: GateGitHub, Message: g.err.Error()}
	case g.target != t:
		return GateError{Code: GateGitHub, Message: "GitHub was asked about " + g.target.String() + ", not " + t.String()}
	case now.Sub(g.at) > gitHubFresh || g.at.Sub(now) > gitHubFresh:
		return GateError{Code: GateGitHub, Message: "GitHub's answer about " + t.String() + " is too old"}
	}
	return nil
}

// RunGH runs gh for AskGitHub; tests replace it.
var RunGH = sidebar.RunGH

var gitHubRetry = 2 * time.Second

// ProveCard asks GitHub about the pull request or commit of card it, nil when its action needs no answer or is not allowed.
func ProveCard(p config.Project, it todo.Item, now time.Time) *GitHubProof {
	if it.Action != ActionMergeGreenPR && it.Action != ActionRelease || p.AutoMode == nil || CheckCardItem(it) != nil || CheckCardForProject(p, it) != nil {
		return nil
	}
	t, err := cardTarget(it)
	if err != nil {
		return nil
	}
	return AskGitHub(p, t, now)
}

// AskGitHub reads t from GitHub: it must belong to project p's origin repository; a pull request must be open, without
// conflict and with its required checks green on its head; a commit must be on the default branch with all its checks
// green. Anything else, or no answer, is in the proof's check.
func AskGitHub(p config.Project, t Target, now time.Time) *GitHubProof {
	g := &GitHubProof{target: t}
	started := time.Now()
	g.err = g.ask(p)
	if now.IsZero() {
		g.at = started
	} else {
		g.at = now
	}
	return g
}

func (g *GitHubProof) ask(p config.Project) error {
	dir, err := p.Dir()
	if err != nil {
		return err
	}
	origin, err := worktree.OriginURL(dir)
	if err != nil {
		return fmt.Errorf("project %q: %w", p.Name, err)
	}
	if own := originRepo(origin); own == "" || own != g.target.Repo {
		return fmt.Errorf("%s is not in the project's origin repository", g.target)
	}
	if g.target.PR != 0 {
		return g.askPR(dir)
	}
	return g.askCommit(dir)
}

var originRe = regexp.MustCompile(`^(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// originRepo is the owner/name of a github.com remote URL in lower case, "" for any other.
func originRepo(remote string) string {
	m := originRe.FindStringSubmatch(strings.TrimSpace(remote))
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1])
}

const prQuery = `query($owner:String!,$name:String!,$n:Int!){repository(owner:$owner,name:$name){nameWithOwner pullRequest(number:$n){
state isDraft mergeable mergeStateStatus headRefOid commits(last:1){nodes{commit{oid statusCheckRollup{contexts(first:100){pageInfo{hasNextPage} nodes{
... on CheckRun{name status conclusion isRequired(pullRequestNumber:$n)} ... on StatusContext{context state isRequired(pullRequestNumber:$n)}}}}}}}}}}`

const commitQuery = `query($owner:String!,$name:String!,$sha:GitObjectID!,$ref:String!,$tag:String!){repository(owner:$owner,name:$name){nameWithOwner
defaultBranchRef{compare(headRef:$ref){status}} object(oid:$sha){... on Commit{oid statusCheckRollup{state}
checkSuites(first:100){pageInfo{hasNextPage} nodes{status checkRuns(first:1){totalCount}}}}} ref(qualifiedName:$tag){name}}}`

type gitHubCheck struct {
	Name, Status, Conclusion string // a CheckRun's
	Context, State           string // a StatusContext's
	IsRequired               bool
}

func (c gitHubCheck) green() bool {
	if c.Context != "" {
		return c.State == "SUCCESS"
	}
	return c.Status == "COMPLETED" && (c.Conclusion == "SUCCESS" || c.Conclusion == "NEUTRAL" || c.Conclusion == "SKIPPED")
}

type gitHubRepo struct {
	NameWithOwner string
	PullRequest   *struct {
		State, Mergeable, MergeStateStatus, HeadRefOid string
		IsDraft                                        bool
		Commits                                        struct {
			Nodes []struct {
				Commit struct {
					Oid               string
					StatusCheckRollup *struct {
						Contexts struct {
							PageInfo struct{ HasNextPage bool }
							Nodes    []gitHubCheck
						}
					}
				}
			}
		}
	}
	DefaultBranchRef *struct {
		Compare *struct{ Status string }
	}
	Object *struct {
		Oid               string
		StatusCheckRollup *struct{ State string }
		CheckSuites       struct {
			PageInfo struct{ HasNextPage bool }
			Nodes    []struct {
				Status    string
				CheckRuns struct{ TotalCount int }
			}
		}
	}
	Ref *struct{ Name string }
}

func (g *GitHubProof) query(dir, query string, args ...string) (gitHubRepo, error) {
	owner, name, _ := strings.Cut(g.target.Repo, "/")
	call := append([]string{"api", "graphql", "-f", "query=" + query, "-f", "owner=" + owner, "-f", "name=" + name}, args...)
	out, err := RunGH(dir, call...)
	if err != nil {
		return gitHubRepo{}, fmt.Errorf("no answer from GitHub about %s", g.target)
	}
	var v struct {
		Data   struct{ Repository *gitHubRepo }
		Errors []json.RawMessage
	}
	if err := json.Unmarshal(out, &v); err != nil || len(v.Errors) > 0 || v.Data.Repository == nil {
		return gitHubRepo{}, fmt.Errorf("unclear answer from GitHub about %s", g.target)
	}
	// A renamed repository answers under its new name
	if !strings.EqualFold(v.Data.Repository.NameWithOwner, g.target.Repo) {
		return gitHubRepo{}, fmt.Errorf("GitHub answered for another repository than %s", g.target.Repo)
	}
	return *v.Data.Repository, nil
}

func (g *GitHubProof) askPR(dir string) error {
	for try := 0; ; try++ {
		r, err := g.query(dir, prQuery, "-F", "n="+strconv.Itoa(g.target.PR))
		if err != nil {
			return err
		}
		// GitHub works out a pull request's state only once asked
		if pr := r.PullRequest; try < 2 && pr != nil && pr.State == "OPEN" && (pr.Mergeable == "UNKNOWN" || pr.MergeStateStatus == "UNKNOWN") {
			time.Sleep(gitHubRetry)
			continue
		}
		return g.readPR(r)
	}
}

func (g *GitHubProof) readPR(r gitHubRepo) error {
	pr := r.PullRequest
	switch {
	case pr == nil:
		return fmt.Errorf("GitHub knows no pull request %s", g.target)
	case pr.State != "OPEN" || pr.IsDraft:
		return fmt.Errorf("%s is not open for merging", g.target)
	case pr.Mergeable != "MERGEABLE":
		return fmt.Errorf("%s has a conflict, or GitHub can't tell", g.target)
	case !commitRe.MatchString(pr.HeadRefOid) || len(pr.Commits.Nodes) != 1 || pr.Commits.Nodes[0].Commit.Oid != pr.HeadRefOid:
		return fmt.Errorf("GitHub's answer about the head commit of %s is unclear", g.target)
	case g.target.Commit != "" && g.target.Commit != pr.HeadRefOid:
		return fmt.Errorf("the head of %s is %s, not %s", g.target, pr.HeadRefOid, g.target.Commit)
	}
	// BLOCKED also covers a required check that has not reported yet, which the list of checks leaves out
	if s := pr.MergeStateStatus; s != "CLEAN" && s != "UNSTABLE" && s != "HAS_HOOKS" {
		return fmt.Errorf("GitHub holds the merge of %s (%s)", g.target, strings.ToLower(s))
	}
	checks := pr.Commits.Nodes[0].Commit.StatusCheckRollup
	if checks == nil || checks.Contexts.PageInfo.HasNextPage {
		return fmt.Errorf("the checks of %s can't be read in full", g.target)
	}
	required := 0
	for _, c := range checks.Contexts.Nodes {
		if !c.IsRequired {
			continue
		}
		if !c.green() {
			return fmt.Errorf("required check %q of %s is not green", c.Name+c.Context, g.target)
		}
		required++
	}
	if required == 0 {
		return fmt.Errorf("%s has no required check", g.target)
	}
	g.commit = pr.HeadRefOid
	return nil
}

func (g *GitHubProof) askCommit(dir string) error {
	tag := g.target.Tag
	if tag == "" {
		tag = "-" // no tag has this name
	}
	r, err := g.query(dir, commitQuery, "-f", "sha="+g.target.Commit, "-f", "ref="+g.target.Commit, "-f", "tag=refs/tags/"+tag)
	if err != nil {
		return err
	}
	switch {
	case r.Object == nil || r.Object.Oid != g.target.Commit:
		return fmt.Errorf("GitHub knows no commit %s", g.target)
	case r.DefaultBranchRef == nil || r.DefaultBranchRef.Compare == nil:
		return fmt.Errorf("GitHub can't tell whether %s is on the default branch", g.target)
	case r.DefaultBranchRef.Compare.Status != "IDENTICAL" && r.DefaultBranchRef.Compare.Status != "BEHIND":
		return fmt.Errorf("%s is not on the default branch", g.target)
	case r.Object.StatusCheckRollup == nil || r.Object.StatusCheckRollup.State != "SUCCESS":
		return fmt.Errorf("the checks of %s are not all green", g.target)
	case r.Object.CheckSuites.PageInfo.HasNextPage:
		return fmt.Errorf("the checks of %s can't be read in full", g.target)
	case r.Ref != nil:
		return fmt.Errorf("tag %s exists already", g.target.Tag)
	}
	for _, suite := range r.Object.CheckSuites.Nodes {
		// A job that waits for others shows up only once they end; a suite without runs is an app that checks nothing here
		if suite.Status != "COMPLETED" && suite.CheckRuns.TotalCount > 0 {
			return fmt.Errorf("the checks of %s are still running", g.target)
		}
	}
	g.commit = g.target.Commit
	return nil
}
