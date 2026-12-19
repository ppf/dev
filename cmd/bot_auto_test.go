package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func setFakeClosedBossTmux(t *testing.T) {
	t.Helper()
	orig := todoTmux
	todoTmux = func() *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			return "", errors.New("can't find session")
		})
	}
	t.Cleanup(func() { todoTmux = orig })
}

// gitHubProject is a repository whose origin is repo on github.com.
func gitHubProject(t *testing.T, repo string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:" + repo + ".git"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	return dir
}

// fakeGitHub answers for example/alpha's pull requests: mergeable, its required check green or not.
func fakeGitHub(t *testing.T) *atomic.Bool {
	t.Helper()
	var green atomic.Bool
	orig := auto.RunGH
	auto.RunGH = func(string, ...string) ([]byte, error) {
		conclusion, merge := "SUCCESS", "CLEAN"
		if !green.Load() {
			conclusion, merge = "FAILURE", "BLOCKED"
		}
		head := strings.Repeat("a", 40)
		return []byte(`{"data":{"repository":{"nameWithOwner":"example/alpha","pullRequest":{"state":"OPEN","mergeable":"MERGEABLE","mergeStateStatus":"` + merge +
			`","headRefOid":"` + head + `","commits":{"nodes":[{"commit":{"oid":"` + head + `","statusCheckRollup":{"contexts":{"nodes":[{"name":"test","status":"COMPLETED","conclusion":"` +
			conclusion + `","isRequired":true}]}}}}]}}}}}`), nil
	}
	t.Cleanup(func() { auto.RunGH = orig })
	return &green
}

func TestBotAutoPendingDecideEscalateAndAudit(t *testing.T) {
	setFakeClosedBossTmux(t)
	socket, _ := setupBotDecisionsCLI(t, `
[[project]]
name = "alpha"
path = "`+gitHubProject(t, "example/alpha")+`"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["work_order", "merge_green_pr", "mail_self_only"]
self_emails = ["me@example.com"]
max_consecutive = 5

[[project]]
name = "restricted-proj"
path = "/tmp/restricted-proj"
`)
	// Seed open asks on alpha and restricted-proj.
	now := time.Now().Add(-time.Minute)
	alphaStore, err := todo.BotStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	idNormal, err := alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Merge green PR #5?",
		Options: []string{"Merge (Recommended)", "Hold"},
		Type:    "local_check", Action: "merge_green_pr", Link: "https://github.com/example/alpha/pull/5",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Hand on brief?",
		Options: []string{"Hand it on", "Drop"},
		HandOn:  &todo.HandOnSpec{TargetBoss: "boss-alpha", Brief: "secret brief", BriefSHA256: "abc", Revision: 1},
		Type:    "work_order",
	}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:       "Clear manager?",
		Options:    []string{"Clear it", "Keep"},
		ClearOffer: true,
	}, now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Sneaky\u202equestion?",
		Options: []string{"Yes (Recommended)", "No"},
		Type:    "local_check", Action: "work_order",
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	idEsc, err := alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Uncertain question?",
		Options: []string{"Option A (Recommended)", "Option B"},
		Type:    "other", Action: "work_order",
	}, now.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// Restricted type (draft) and card without recommended option must be filtered out.
	_, err = alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Send draft reply?",
		Options: []string{"Send (Recommended)", "Edit"},
		Type:    "draft",
	}, now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	_, err = alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "No recommendation here?",
		Options: []string{"Option A", "Option B"},
		Type:    "local_check", Action: "work_order",
	}, now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}

	// Restricted project ask must never leak into pending or audit.
	restStore, err := todo.BotStore("restricted-proj", socket)
	if err != nil {
		t.Fatal(err)
	}
	_, err = restStore.WithJournalActor("boss:boss-restricted-proj", "cli").Add(todo.Item{
		Text:    "RESTRICTED_SECRET_CARD_999",
		Options: []string{"Yes", "No"},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Enable Auto Mode.
	autoStore, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := autoStore.Enable(time.Hour, "bot-1", "terminal", time.Now()); err != nil {
		t.Fatal(err)
	}

	// Non-bot caller refused.
	if _, _, err := runRootCLI("", "bot", "auto", "pending", "--bot", "bot-1"); err == nil {
		t.Fatal("pending without bot env should fail")
	}

	// Set OpenBot caller env.
	t.Setenv(agent.OpenBotMarkerEnv, "1")

	// Pending returns only the 2 safe open asks (idNormal and idEsc); filters out HandOn, ClearOffer, invisible, and restricted-proj.
	out, _, err := runRootCLI("", "bot", "auto", "pending", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("bot auto pending: %v (%s)", err, out)
	}
	var pend struct {
		Active bool              `json:"active"`
		Items  []botAutoPendItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &pend); err != nil {
		t.Fatalf("unmarshal pending: %v (%s)", err, out)
	}
	if !pend.Active || len(pend.Items) != 2 {
		t.Fatalf("pending = %+v, want active with 2 items", pend)
	}

	var normItem, escItem botAutoPendItem
	for _, it := range pend.Items {
		switch it.ItemID {
		case idNormal:
			normItem = it
		case idEsc:
			escItem = it
		}
	}
	if normItem.ItemID == 0 || escItem.ItemID == 0 {
		t.Fatalf("missing expected items in %+v", pend.Items)
	}
	if normItem.Action != auto.ActionMergeGreenPR || escItem.Action != auto.ActionWorkOrder {
		t.Fatalf("unexpected pending actions: norm=%q esc=%q", normItem.Action, escItem.Action)
	}

	// Escalate without --bot when bot_id pin is set must be refused.
	if _, _, err := runRootCLI("", "bot", "auto", "escalate", "alpha", "5", "--ask", escItem.AskKey, "--rev", "1", "--reason", "missing bot"); err == nil {
		t.Fatal("escalate without --bot when pinned should fail")
	}

	// Escalate idEsc -> disappears from pending.
	out, _, err = runRootCLI("", "bot", "auto", "escalate", "alpha", "5", "--ask", escItem.AskKey, "--rev", "1", "--bot", "bot-1", "--reason", "needs human judgment")
	if err != nil {
		t.Fatalf("bot auto escalate: %v (%s)", err, out)
	}
	out, _, err = runRootCLI("", "bot", "auto", "pending", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("pending after escalate: %v", err)
	}
	pend.Items = nil
	if err := json.Unmarshal([]byte(out), &pend); err != nil {
		t.Fatal(err)
	}
	if len(pend.Items) != 1 || pend.Items[0].ItemID != idNormal {
		t.Fatalf("pending after escalate = %+v, want only item %d", pend.Items, idNormal)
	}

	// Decide on PR merge card with wrong action (work_order) must be refused.
	if _, _, err := runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--ask", normItem.AskKey, "--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "wrong-act-1", "--bot", "bot-1", "--action", "work_order"); err == nil {
		t.Fatal("work_order on PR merge card should be refused")
	}

	// Decide on idNormal with invalid request-id -> exit 2.
	if _, _, err := runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--ask", normItem.AskKey, "--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "bad id!", "--bot", "bot-1", "--action", "merge_green_pr"); err == nil {
		t.Fatal("invalid request-id should fail")
	}

	// A red required check stops it, with the same card and the same words.
	green := fakeGitHub(t)
	green.Store(false)
	if out, _, err := runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--ask", normItem.AskKey, "--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "red-1", "--bot", "bot-1", "--action", "merge_green_pr"); err == nil || !strings.Contains(out, auto.GateGitHub) {
		t.Fatalf("merge on a red check = %v (%s), want %s", err, out, auto.GateGitHub)
	}
	green.Store(true)

	// Decide on idNormal succeeds with action=merge_green_pr and writes events.jsonl + Auto Mode boss note.
	out, _, err = runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--ask", normItem.AskKey, "--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "auto-req-1", "--bot", "bot-1", "--action", "merge_green_pr")
	if err != nil {
		t.Fatalf("bot auto decide: %v (%s)", err, out)
	}
	var decResp struct {
		OK          bool   `json:"ok"`
		Idempotent  bool   `json:"idempotent"`
		DecisionSeq uint64 `json:"decision_seq"`
		Pick        string `json:"pick"`
		Delivery    string `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(out), &decResp); err != nil {
		t.Fatalf("unmarshal decide: %v (%s)", err, out)
	}
	if !decResp.OK || decResp.Idempotent || decResp.DecisionSeq == 0 || decResp.Pick != "Merge" || decResp.Delivery != "pending" {
		t.Fatalf("decide response = %+v", decResp)
	}

	// The closed boss gets the note at its next start, once, in Auto Mode's words and not the manager's or the user's.
	box, err := inbox.Open(socket, "$1-1")
	if err != nil {
		t.Fatal(err)
	}
	boss := inbox.Boss{Name: "boss-alpha", Box: box}
	for range 2 {
		if err := boss.DeliverRelays(alphaStore, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	bt, err := box.Take()
	if err != nil || len(bt.Notes) != 1 {
		t.Fatalf("boss notes = %+v, %v, want one", bt.Notes, err)
	}
	if got := bt.Notes[0].Text; got != `#1 "Merge green PR #5?" settled by Auto Mode with your recommended option: Merge (bot: bot-1) · only for this commit (gh pr merge --match-head-commit): `+strings.Repeat("a", 40) {
		t.Fatalf("boss note = %q", got)
	}

	// Idempotent retry returns same decision_seq with idempotent=true.
	out, _, err = runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--ask", normItem.AskKey, "--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "auto-req-1", "--bot", "bot-1", "--action", "merge_green_pr")
	if err != nil {
		t.Fatalf("idempotent decide: %v (%s)", err, out)
	}
	decResp = struct {
		OK          bool   `json:"ok"`
		Idempotent  bool   `json:"idempotent"`
		DecisionSeq uint64 `json:"decision_seq"`
		Pick        string `json:"pick"`
		Delivery    string `json:"delivery"`
	}{}
	if err := json.Unmarshal([]byte(out), &decResp); err != nil {
		t.Fatal(err)
	}
	if !decResp.OK || !decResp.Idempotent {
		t.Fatalf("expected idempotent=true, got %+v", decResp)
	}

	// Verify events.jsonl entry.
	recs, err := alphaStore.ReadDecisions(todo.DecisionReadOptions{}, time.Now())
	if err != nil {
		t.Fatalf("ReadDecisions: %v", err)
	}
	if fresh, ok, err := alphaStore.AnsweredItem(idNormal, "Merge green PR #5?", time.Now()); err != nil || !ok || fresh.Decided == nil || fresh.Decided.Commit != strings.Repeat("a", 40) {
		t.Fatalf("decided card = %+v, %v, %v, want the checked commit", fresh.Decided, ok, err)
	}
	if len(recs) != 1 || recs[0].Via != todo.ViaAuto || recs[0].Who != "bot" || recs[0].DecidedBy != "bot-1" || recs[0].Why != "CI green" {
		t.Fatalf("DecisionRecords = %+v", recs)
	}

	// Verify restricted-proj explicit query logs stop without leaking card text.
	if _, _, err := runRootCLI("", "bot", "auto", "pending", "--project", "restricted-proj", "--bot", "bot-1"); err == nil {
		t.Fatal("pending on restricted-proj should be refused")
	}
	auditBytes, err := os.ReadFile(autoStore.AuditPath())
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	if strings.Contains(string(auditBytes), "RESTRICTED_SECRET_CARD_999") {
		t.Fatalf("audit log leaked restricted card content: %s", string(auditBytes))
	}
}

func TestBotAutoPendingCollectsPerProjectErrors(t *testing.T) {
	setFakeClosedBossTmux(t)
	socket, _ := setupBotDecisionsCLI(t, `
[[project]]
name = "broken"
path = "/tmp/broken"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["work_order"]

[[project]]
name = "healthy"
path = "/tmp/healthy"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["work_order"]
`)
	// Corrupt broken project's todo file.
	brokenListPath := os.Getenv("XDG_STATE_HOME") + "/dev/todo/" + config.ServerKey(socket) + "-boss-broken.json"
	if err := os.MkdirAll(os.Getenv("XDG_STATE_HOME")+"/dev/todo", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brokenListPath, []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Seed one valid card in healthy project.
	healthyStore, err := todo.BotStore("healthy", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := healthyStore.WithJournalActor("boss:boss-healthy", "cli").Add(todo.Item{
		Text:    "Run lint?",
		Options: []string{"Run (Recommended)", "Skip"},
		Type:    "local_check", Action: "work_order",
	}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	autoStore, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := autoStore.Enable(time.Hour, "bot-1", "terminal", time.Now()); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agent.OpenBotMarkerEnv, "1")

	out, _, err := runRootCLI("", "bot", "auto", "pending", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("pending with one broken project should still succeed: %v (%s)", err, out)
	}
	var pend struct {
		Active bool               `json:"active"`
		Items  []botAutoPendItem  `json:"items"`
		Errors []botAutoPendError `json:"errors"`
	}
	if err := json.Unmarshal([]byte(out), &pend); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out)
	}
	if len(pend.Items) != 1 || pend.Items[0].Project != "healthy" {
		t.Fatalf("expected healthy item, got %+v", pend.Items)
	}
	if len(pend.Errors) != 1 || pend.Errors[0].Project != "broken" {
		t.Fatalf("expected broken project error, got %+v", pend.Errors)
	}
}

func TestBotAutoDecideSurfacesBossDeliveryFailure(t *testing.T) {
	socket, _ := setupBotDecisionsCLI(t, `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["work_order"]
`)
	alphaStore, err := todo.BotStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Run lint?",
		Options: []string{"Run (Recommended)", "Skip"},
		Type:    "local_check", Action: "work_order",
	}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	autoStore, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := autoStore.Enable(time.Hour, "bot-1", "terminal", time.Now()); err != nil {
		t.Fatal(err)
	}
	items, err := alphaStore.OpenAskItems(time.Now())
	if err != nil || len(items) != 1 {
		t.Fatalf("open asks = %+v, %v", items, err)
	}
	ask := todo.ItemAskKey(items[0])
	c := fakeBossTmux(t.TempDir(), socket, "boss-alpha", "$1", "100", "%1", "", true)
	origTmux := todoTmux
	todoTmux = func() *tmux.Client { return c }
	t.Cleanup(func() { todoTmux = origTmux })
	box, ok, err := inbox.BossBox(c, "boss-alpha")
	if err != nil || !ok {
		t.Fatalf("BossBox: %v, %v", ok, err)
	}
	// A directory in place of the boss's inbox fails the delivery.
	boxPath := filepath.Join(filepath.Dir(mustPendingPath(t, socket)), box.Base())
	if err := os.MkdirAll(boxPath, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agent.OpenBotMarkerEnv, "1")

	out, _, err := runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--ask", ask, "--rev", "1", "--pick", "Run", "--reason", "clean", "--request-id", "deliv-fail-1", "--bot", "bot-1", "--action", "work_order")
	if err == nil {
		t.Fatalf("expected non-zero exit on boss delivery failure, got out=%s", out)
	}
	var resp struct {
		OK            bool   `json:"ok"`
		Committed     bool   `json:"committed"`
		Delivery      string `json:"delivery"`
		DeliveryError string `json:"delivery_error"`
	}
	if uerr := json.Unmarshal([]byte(out), &resp); uerr != nil {
		t.Fatalf("unmarshal response: %v (%s)", uerr, out)
	}
	if resp.OK || !resp.Committed || resp.Delivery != "failed" || resp.DeliveryError == "" {
		t.Fatalf("unexpected delivery failure response: %+v", resp)
	}

	// The same request again delivers it, once, and decides nothing more.
	if err := os.Remove(boxPath); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		out, _, err = runRootCLI("", "bot", "auto", "decide", "alpha", "1",
			"--ask", ask, "--rev", "1", "--pick", "Run", "--reason", "clean", "--request-id", "deliv-fail-1", "--bot", "bot-1", "--action", "work_order")
		if err != nil || !strings.Contains(out, `"delivery":"queued"`) || !strings.Contains(out, `"idempotent":true`) {
			t.Fatalf("retry = %s, %v", out, err)
		}
	}
	bt, err := box.Take()
	if err != nil || len(bt.Notes) != 1 || !strings.Contains(bt.Notes[0].Text, "settled by Auto Mode") {
		t.Fatalf("boss notes = %+v, %v, want one", bt.Notes, err)
	}
}

func mustPendingPath(t *testing.T, socket string) string {
	t.Helper()
	p, err := inbox.PendingPath(socket, "boss-alpha")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBotAutoPendingRedactsAndPinsLimits(t *testing.T) {
	setFakeClosedBossTmux(t)
	project := `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["work_order"]
`
	socket, cfgPath := setupBotDecisionsCLI(t, project)
	store, err := todo.BotStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Run lint?",
		Options: []string{"Run (Recommended)", "Skip"},
		Link:    "https://example.com/run?token=abc123secretvalue",
		Type:    "local_check", Action: "work_order",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	autoStore, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := autoStore.Enable(time.Hour, "bot-1", "terminal", time.Time{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	out, _, err := runRootCLI("", "bot", "auto", "pending", "--bot", "bot-1")
	if err != nil || !strings.Contains(out, "Run lint?") || strings.Contains(out, "abc123secretvalue") {
		t.Fatalf("pending = %s, %v", out, err)
	}

	// A bot that raises its own limits stops itself until the user turns Auto Mode on again.
	if err := os.WriteFile(cfgPath, []byte(project+"max_consecutive = 500\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _, err = runRootCLI("", "bot", "auto", "pending", "--bot", "bot-1"); err != nil || strings.Contains(out, "Run lint?") {
		t.Fatalf("pending with changed limits = %s, %v", out, err)
	}
	stopped, _, err := autoStore.ReadAudit("stopped", 0)
	if err != nil || len(stopped) != 1 || stopped[0].GateCode != auto.GateLimitsChanged {
		t.Fatalf("audit = %+v, %v", stopped, err)
	}
}
