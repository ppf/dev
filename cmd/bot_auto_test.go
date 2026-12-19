package cmd

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/todo"
)

func TestBotAutoPendingDecideEscalateAndAudit(t *testing.T) {
	socket, _ := setupBotDecisionsCLI(t, `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
todo = true
allow_actions = ["todo_answer", "mail_self_only"]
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
		Type:    "local_check",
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
		Options: []string{"Yes", "No"},
		Type:    "local_check",
	}, now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	idEsc, err := alphaStore.WithJournalActor("boss:boss-alpha", "cli").Add(todo.Item{
		Text:    "Uncertain question?",
		Options: []string{"Option A", "Option B"},
		Type:    "other",
	}, now.Add(4*time.Second))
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

	// Escalate idEsc -> disappears from pending.
	out, _, err = runRootCLI("", "bot", "auto", "escalate", "alpha", "5", "--rev", "1", "--bot", "bot-1", "--reason", "needs human judgment")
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

	// Decide on idNormal with invalid request-id -> exit 2.
	if _, _, err := runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "bad id!", "--bot", "bot-1"); err == nil {
		t.Fatal("invalid request-id should fail")
	}

	// Decide on idNormal succeeds and writes events.jsonl with via=auto, actor=bot, decided_by=bot-1, reason.
	out, _, err = runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "auto-req-1", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("bot auto decide: %v (%s)", err, out)
	}
	var decResp struct {
		OK          bool   `json:"ok"`
		Idempotent  bool   `json:"idempotent"`
		DecisionSeq uint64 `json:"decision_seq"`
		Pick        string `json:"pick"`
	}
	if err := json.Unmarshal([]byte(out), &decResp); err != nil {
		t.Fatalf("unmarshal decide: %v (%s)", err, out)
	}
	if !decResp.OK || decResp.Idempotent || decResp.DecisionSeq == 0 || decResp.Pick != "Merge" {
		t.Fatalf("decide response = %+v", decResp)
	}

	// Idempotent retry returns same decision_seq with idempotent=true.
	out, _, err = runRootCLI("", "bot", "auto", "decide", "alpha", "1",
		"--rev", "1", "--pick", "Merge", "--reason", "CI green", "--request-id", "auto-req-1", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("idempotent decide: %v (%s)", err, out)
	}
	decResp = struct {
		OK          bool   `json:"ok"`
		Idempotent  bool   `json:"idempotent"`
		DecisionSeq uint64 `json:"decision_seq"`
		Pick        string `json:"pick"`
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
