package auto

import (
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
)

const (
	testHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testBase = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// cardFor is a card that passes the gate for action, GitHub's answer aside.
func cardFor(action string) todo.Item {
	it := todo.Item{ID: 1, Text: "Start the next work item?", Options: []string{"Start (Recommended)", "Wait"}, Type: "work_order", Added: 1, Action: action}
	switch action {
	case ActionMergeGreenPR:
		it.Text, it.Options, it.Link = "Merge PR #10?", []string{"Merge (Recommended)", "Wait"}, "https://github.com/example/alpha/pull/10"
	case ActionRelease:
		it.Text, it.Options, it.Link = "Release v1.2.0?", []string{"Release (Recommended)", "Wait"}, "https://github.com/example/alpha/commit/"+testHead
	case ActionMailSelfOnly:
		it.Text = "Send the summary mail to me@example.com?"
	case ActionMailAnalysis:
		it.Text = "Analyse the new mails of this week?"
	case ActionDiagramUpdate:
		it.Text = "Update the architecture diagram?"
	case ActionDraftPrepare:
		it.Text, it.Type = "Prepare a draft reply to the mail about the workshop?", "draft"
	}
	return it
}

func requestFor(it todo.Item, p config.Project, now time.Time) DecideRequest {
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "1", Reason: "ok", BotID: "b", Action: it.Action, RequestID: "r"}
	if it.Action == ActionMailSelfOnly {
		req.Mail.To = "me@example.com"
	}
	req.GitHub = ProveCard(p, it, now)
	return req
}

func decideErr(p config.Project, it todo.Item, now time.Time) error {
	st := State{Enabled: true, Until: now.Add(time.Hour)}
	if err := CheckPendingGate(st, p, it, now); err != nil {
		return err
	}
	req := requestFor(it, p, now)
	if err := CheckDecisionGate(st, p, req, now); err != nil {
		return err
	}
	return CheckCardDecision(p, it, req, now)
}

// gitHubProject is project alpha allowing actions, its origin at repo, with gh answering answer.
func gitHubProject(t *testing.T, actions []string, repo string, answer func() string) config.Project {
	t.Helper()
	p := testProject("alpha", actions, []string{"me@example.com"}, 5)
	p.Path = t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:" + repo + ".git"}} {
		if out, err := exec.Command("git", append([]string{"-C", p.Path}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	gh, retry := RunGH, gitHubRetry
	gitHubRetry = 0
	RunGH = func(_ string, args ...string) ([]byte, error) {
		if a := answer(); a != "" {
			return []byte(a), nil
		}
		return nil, errors.New("offline")
	}
	t.Cleanup(func() { RunGH, gitHubRetry = gh, retry })
	return p
}

const greenPR = `{"data":{"repository":{"nameWithOwner":"Example/Alpha","pullRequest":{"state":"OPEN","isDraft":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefOid":"` + testHead + `",
"commits":{"nodes":[{"commit":{"oid":"` + testHead + `","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[
{"name":"test","status":"COMPLETED","conclusion":"SUCCESS","isRequired":true},{"context":"ci/lint","state":"SUCCESS","isRequired":true},
{"name":"optional","status":"COMPLETED","conclusion":"FAILURE","isRequired":false}]}}}}]}}}}}`

const greenCommit = `{"data":{"repository":{"nameWithOwner":"example/alpha","defaultBranchRef":{"compare":{"status":"BEHIND"}},
"object":{"oid":"` + testHead + `","statusCheckRollup":{"state":"SUCCESS"},"checkSuites":{"pageInfo":{"hasNextPage":false},"nodes":[{"status":"COMPLETED","checkRuns":{"totalCount":3}},{"status":"QUEUED","checkRuns":{"totalCount":0}}]}},"ref":null}}}`

func TestEachCardActionPassesOnlyWhenListed(t *testing.T) {
	now := time.Now()
	var card todo.Item
	p := gitHubProject(t, nil, "example/alpha", func() string {
		if card.Action == ActionRelease {
			return greenCommit
		}
		return greenPR
	})
	for _, action := range config.KnownAutoModeActions {
		card = cardFor(action)
		p.AutoMode.AllowActions = []string{action}
		if err := decideErr(p, card, now); err != nil {
			t.Errorf("%s, listed: %v", action, err)
		}
		p.AutoMode.AllowActions = slices.DeleteFunc(slices.Clone(config.KnownAutoModeActions), func(a string) bool { return a == action })
		if err := decideErr(p, card, now); gateCode(err) != GateActionNotAllowed {
			t.Errorf("%s, the only one not listed: %v, want %s", action, err, GateActionNotAllowed)
		}
	}
}

func TestCardWithoutActionWaits(t *testing.T) {
	it := cardFor(ActionWorkOrder)
	it.Action = ""
	p := testProject("alpha", config.KnownAutoModeActions, nil, 5)
	if err := decideErr(p, it, time.Now()); gateCode(err) != GateNoAction {
		t.Fatalf("got %v, want %s", err, GateNoAction)
	}
}

// The types only the user decides stay shut also in a project whose list was filled past the config's own check.
func TestNeverTypesStopWhateverIsListed(t *testing.T) {
	never := []string{"money", "access_secrets", "irreversible", "new_scope", "people", "taste", "permission", "custom_kind", ""}
	p := testProject("alpha", slices.Concat(config.KnownAutoModeActions, never), []string{"me@example.com"}, 5)
	for _, kind := range never {
		for _, action := range append(slices.Clone(config.KnownAutoModeActions), kind) {
			it := cardFor(action)
			it.Type = kind
			if code := gateCode(decideErr(p, it, time.Now())); code != GateRestrictedType && (action != "" || code != GateNoAction) {
				t.Errorf("type %q as %q: %q, want %s", kind, action, code, GateRestrictedType)
			}
		}
	}
	for _, action := range config.KnownAutoModeActions {
		handOn, clearOffer, spoken := cardFor(action), cardFor(action), cardFor(action)
		handOn.HandOn = &todo.HandOnSpec{TargetBoss: "boss-beta", Brief: "x"}
		clearOffer.ClearOffer = true
		spoken.Text, spoken.Options = "Hand on to boss-beta: the new page?", []string{"Hand it on (Recommended)", "Drop it"}
		if err := decideErr(p, handOn, time.Now()); gateCode(err) != GateHandOn {
			t.Errorf("hand-on as %s: %v", action, err)
		}
		if err := decideErr(p, spoken, time.Now()); gateCode(err) != GateHandOn {
			t.Errorf("hand-on by its words as %s: %v", action, err)
		}
		if err := decideErr(p, clearOffer, time.Now()); gateCode(err) != GateClearOffer {
			t.Errorf("clear card as %s: %v", action, err)
		}
	}
}

func TestDraftIsPreparedNeverConfirmedOrSent(t *testing.T) {
	p := testProject("alpha", config.KnownAutoModeActions, []string{"me@example.com"}, 5)
	for _, action := range config.KnownAutoModeActions {
		it := cardFor(action)
		it.Type = "draft"
		if err := decideErr(p, it, time.Now()); (err == nil) != (action == ActionDraftPrepare) {
			t.Errorf("draft as %s: %v", action, err)
		}
	}
	for _, change := range []func(*todo.Item){
		func(it *todo.Item) { it.Text = "Send the draft?" },
		func(it *todo.Item) { it.Text = "Wysłać szkic do klienta?" },
		func(it *todo.Item) { it.Text = "Wys\u0142ac\u0301 szkic?" }, // the accent on its own
		func(it *todo.Item) { it.Text = "Approve the draft?" },
		func(it *todo.Item) { it.Text = "Zatwierdzić szkic?" },
		func(it *todo.Item) { it.Options[0] = "Prepare | and forward it (Recommended)" },
		func(it *todo.Item) { it.Context = []string{"on yes I send it at once"} },
		func(it *todo.Item) { it.Details = "Po zgodzie wysyłam odpowiedź." },
	} {
		for _, kind := range []string{"draft", "work_order"} {
			it := cardFor(ActionDraftPrepare)
			it.Type = kind
			change(&it)
			if err := decideErr(p, it, time.Now()); gateCode(err) != GateActionUnclear {
				t.Errorf("%s %q %q %q %q: %v, want %s", kind, it.Text, it.Options, it.Context, it.Details, err, GateActionUnclear)
			}
		}
	}
}

func TestWordsOnlyStopACard(t *testing.T) {
	p := testProject("alpha", config.KnownAutoModeActions, []string{"me@example.com"}, 5)
	for _, tc := range []struct{ action, text string }{
		{ActionWorkOrder, "Send the mail to the client?"},
		{ActionWorkOrder, "Wysłać mail?"},
		{ActionWorkOrder, "Write to anna@example.org?"},
		{ActionWorkOrder, "Merge PR #4?"},
		{ActionWorkOrder, "Deploy to production?"},
		{ActionWorkOrder, "Wydać nową wersję?"},
		{ActionDiagramUpdate, "Merge the diagram's pull request?"},
		{ActionMailAnalysis, "Forward the new mails?"},
		{ActionMailAnalysis, "Reply to the new mails?"},
		{ActionMergeGreenPR, "Merge PR #10 and release it?"},
	} {
		it := cardFor(tc.action)
		it.Text = tc.text
		if err := decideErr(p, it, time.Now()); gateCode(err) != GateActionUnclear {
			t.Errorf("%s %q: %v, want %s", tc.action, tc.text, err, GateActionUnclear)
		}
	}
	// The right words under an action the project doesn't list, or under none, grant nothing.
	only := testProject("alpha", []string{ActionWorkOrder}, nil, 5)
	if err := decideErr(only, cardFor(ActionMergeGreenPR), time.Now()); gateCode(err) != GateActionNotAllowed {
		t.Errorf("merge card: %v", err)
	}
}

func TestMergeNeedsGitHubsYes(t *testing.T) {
	now := time.Now()
	answer := greenPR
	p := gitHubProject(t, []string{ActionMergeGreenPR}, "example/alpha", func() string { return answer })
	if err := decideErr(p, cardFor(ActionMergeGreenPR), now); err != nil {
		t.Fatalf("green pull request: %v", err)
	}
	for name, change := range map[string][2]string{
		"closed":                 {`"state":"OPEN"`, `"state":"MERGED"`},
		"draft":                  {`"isDraft":false`, `"isDraft":true`},
		"conflict":               {`"MERGEABLE"`, `"CONFLICTING"`},
		"mergeable unknown":      {`"MERGEABLE"`, `"UNKNOWN"`},
		"check missing":          {`"CLEAN"`, `"BLOCKED"`},
		"behind":                 {`"CLEAN"`, `"BEHIND"`},
		"state unknown":          {`"CLEAN"`, `"UNKNOWN"`},
		"required red":           {`"conclusion":"SUCCESS"`, `"conclusion":"FAILURE"`},
		"required running":       {`"status":"COMPLETED","conclusion":"SUCCESS"`, `"status":"IN_PROGRESS","conclusion":null`},
		"required status red":    {`"state":"SUCCESS"`, `"state":"PENDING"`},
		"none required":          {`"isRequired":true`, `"isRequired":false`},
		"checks of older commit": {`"headRefOid":"` + testHead, `"headRefOid":"` + testBase},
		"too many checks":        {`"hasNextPage":false`, `"hasNextPage":true`},
		"another repository":     {`Example/Alpha`, `example/renamed`},
		"unknown number":         {`"pullRequest":{`, `"pullRequest":null,"x":{`},
		"errors":                 {`{"data"`, `{"errors":[{"message":"x"}],"data"`},
		"not JSON":               {`{"data"`, `<html>`},
	} {
		if answer = strings.ReplaceAll(greenPR, change[0], change[1]); answer == greenPR {
			t.Fatalf("%s changes nothing", name)
		}
		if err := decideErr(p, cardFor(ActionMergeGreenPR), now); gateCode(err) != GateGitHub {
			t.Errorf("%s: %v, want %s", name, err, GateGitHub)
		}
	}
	answer = ""
	if err := decideErr(p, cardFor(ActionMergeGreenPR), now); gateCode(err) != GateGitHub {
		t.Errorf("no answer: %v", err)
	}
	answer = greenPR

	for link, want := range map[string]string{
		"": GateGitHub,
		"https://github.com/example/alpha/pull/10/files":      GateGitHub,
		"https://github.com/example/alpha/issues/10":          GateGitHub,
		"https://github.com.evil.example/example/a/pull/10":   GateGitHub,
		"http://github.com/example/alpha/pull/10":             GateGitHub,
		"https://github.com/example/other/pull/10":            GateGitHub, // not this project's
		"https://github.com/example/alpha/pull/11":            GateActionUnclear,
		"https://github.com/example/alpha/commit/" + testHead: GateGitHub,
	} {
		it := cardFor(ActionMergeGreenPR)
		it.Link = link
		if err := decideErr(p, it, now); gateCode(err) != want {
			t.Errorf("link %q: %v, want %s", link, err, want)
		}
	}

	// The answer is for one card's link, and not for long; without one nothing passes.
	it := cardFor(ActionMergeGreenPR)
	req := requestFor(it, p, now)
	if err := CheckCardDecision(p, it, req, now.Add(gitHubFresh+time.Second)); gateCode(err) != GateGitHub {
		t.Errorf("old answer: %v", err)
	}
	it.Link, it.Text = "https://github.com/example/alpha/pull/11", "Merge it?"
	if err := CheckCardDecision(p, it, req, now); gateCode(err) != GateGitHub {
		t.Errorf("another card's answer: %v", err)
	}
	req.GitHub = nil
	if err := CheckCardDecision(p, it, req, now); gateCode(err) != GateGitHub {
		t.Errorf("no answer asked for: %v", err)
	}
}

func TestMergeAsksAgainWhileGitHubWorksItOut(t *testing.T) {
	asked := 0
	p := gitHubProject(t, []string{ActionMergeGreenPR}, "example/alpha", func() string {
		if asked++; asked == 1 {
			return strings.NewReplacer(`"MERGEABLE"`, `"UNKNOWN"`, `"CLEAN"`, `"UNKNOWN"`).Replace(greenPR)
		}
		return greenPR
	})
	if err := decideErr(p, cardFor(ActionMergeGreenPR), time.Now()); err != nil || asked != 2 {
		t.Fatalf("asked %d times: %v", asked, err)
	}
}

func TestReleaseNeedsAGreenCommitOfTheDefaultBranch(t *testing.T) {
	answer := greenCommit
	p := gitHubProject(t, []string{ActionRelease}, "example/alpha", func() string { return answer })
	if err := decideErr(p, cardFor(ActionRelease), time.Now()); err != nil {
		t.Fatalf("green commit: %v", err)
	}
	for name, change := range map[string][2]string{
		"red":                   {`"state":"SUCCESS"`, `"state":"FAILURE"`},
		"no checks":             {`"statusCheckRollup":{"state":"SUCCESS"}`, `"statusCheckRollup":null`},
		"running":               {`"status":"COMPLETED"`, `"status":"IN_PROGRESS"`},
		"not on default branch": {`"BEHIND"`, `"DIVERGED"`},
		"ahead of it":           {`"BEHIND"`, `"AHEAD"`},
		"no default branch":     {`"defaultBranchRef":{"compare":{"status":"BEHIND"}}`, `"defaultBranchRef":null`},
		"unknown commit":        {`"object":{`, `"object":null,"x":{`},
	} {
		if answer = strings.ReplaceAll(greenCommit, change[0], change[1]); answer == greenCommit {
			t.Fatalf("%s changes nothing", name)
		}
		if err := decideErr(p, cardFor(ActionRelease), time.Now()); gateCode(err) != GateGitHub {
			t.Errorf("%s: %v, want %s", name, err, GateGitHub)
		}
	}
	answer = ""
	if err := decideErr(p, cardFor(ActionRelease), time.Now()); gateCode(err) != GateGitHub {
		t.Errorf("no answer: %v", err)
	}
	for _, link := range []string{"", "https://github.com/example/alpha/commit/abc1234", "https://github.com/example/alpha/pull/10", "https://github.com/example/alpha/releases/tag/v1"} {
		it := cardFor(ActionRelease)
		it.Link = link
		if err := decideErr(p, it, time.Now()); gateCode(err) != GateGitHub {
			t.Errorf("link %q: %v, want %s", link, err, GateGitHub)
		}
	}
}

// Who calls is checked in one place, and passing it decides nothing about what.
func TestCallerCheckIsApartFromTheGate(t *testing.T) {
	s, now := OpenDir(t.TempDir()), time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	p := testProject("alpha", []string{ActionWorkOrder}, nil, 5)
	if _, err := s.Enable(time.Hour, "right", "terminal", now); err != nil {
		t.Fatal(err)
	}
	commit := func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		it := cardFor(ActionWorkOrder)
		return todo.AutoDecisionResult{Item: it, Seq: 1}, check(it)
	}
	req := DecideRequest{ItemID: 1, AskKey: "k", Rev: 1, Pick: "1", Reason: "ok", BotID: "wrong", Action: ActionWorkOrder, RequestID: "r1"}
	if _, err := s.Decide(p, req, commit, now); gateCode(err) != GateBotMismatch {
		t.Fatalf("wrong caller: %v", err)
	}
	req.BotID, req.Action = "right", ActionDiagramUpdate
	if _, err := s.Decide(p, req, commit, now); gateCode(err) != GateActionNotAllowed {
		t.Fatalf("right caller, action not listed: %v", err)
	}
	req.Action = ActionWorkOrder
	if _, err := s.Decide(p, req, commit, now); err != nil {
		t.Fatalf("right caller, listed action: %v", err)
	}
}

func TestAuditNamesActionAndCheckedCommit(t *testing.T) {
	now := time.Now()
	p := gitHubProject(t, []string{ActionMergeGreenPR}, "example/alpha", func() string { return greenPR })
	s := OpenDir(t.TempDir())
	if _, err := s.Enable(time.Hour, "", "terminal", now); err != nil {
		t.Fatal(err)
	}
	it := cardFor(ActionMergeGreenPR)
	if _, err := s.Decide(p, requestFor(it, p, now), func(_ string, check func(todo.Item) error) (todo.AutoDecisionResult, error) {
		return todo.AutoDecisionResult{Item: it, Seq: 1}, check(it)
	}, now); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.ReadAudit("decided", 0)
	if err != nil || len(got) != 1 || got[0].Action != ActionMergeGreenPR || got[0].Commit != testHead {
		t.Fatalf("audit = %+v, %v", got, err)
	}
}
