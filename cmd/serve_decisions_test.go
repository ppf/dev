package cmd

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestManagerDecisionsReadRateAndStreamVersion(t *testing.T) {
	stateDir := t.TempDir()
	cfgDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", homeDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")

	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	alpha, err := todo.DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(homeDir, "secret.txt")
	if _, err := alpha.WithJournalDecider("claude", "opus").Decide(
		todo.Item{
			Text:    "Ship release now?",
			Options: []string{"Ship (Recommended)", "Hold"},
			Type:    "local_check",
		},
		todo.DecisionReason{
			Knew:   "checked " + secretPath,
			Why:    "all tests pass",
			Basis:  "release checklist",
			Unless: "CI fails",
		},
		now.Add(-5*time.Minute),
	); err != nil {
		t.Fatal(err)
	}

	// Read decisions via readManagerDecisionsWith (no tmux server running -> boss closed).
	c := tmux.NewIsolated("nonexistent-serve-decisions-test", "/dev/null")
	resp, err := readManagerDecisionsWith(c, socket, serve.ManagerDecisionsQuery{Limit: 100}, now)
	if err != nil {
		t.Fatalf("readManagerDecisionsWith: %v", err)
	}
	if resp.Total != 1 || resp.Unrated != 1 || len(resp.Decisions) != 1 {
		t.Fatalf("unexpected response counts: %+v", resp)
	}
	rec := resp.Decisions[0]
	if rec.Project != "alpha" || rec.Seq == 0 || rec.Pick != "Ship" {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if strings.Contains(rec.Knew, homeDir) || !strings.Contains(rec.Knew, "~/secret.txt") {
		t.Fatalf("homeDir was not scrubbed in Knew: %q", rec.Knew)
	}
	if rec.Why != "all tests pass" || rec.Basis != "release checklist" || rec.Unless != "CI fails" {
		t.Fatalf("missing structured reason fields: %+v", rec)
	}
	if rec.Overrulable || rec.NotOverrulable != "boss closed" {
		t.Fatalf("overrulable=%v reason=%q, want false / 'boss closed'", rec.Overrulable, rec.NotOverrulable)
	}

	// Capture SSE stream version before rating.
	stampsBefore := decisionJournalStamps(c, socket)
	verBefore := serve.StreamVersionWithDecisions("base", stampsBefore)

	// Refuse nil/empty device (agent or unpaired caller).
	if _, err := pageManagerRateDecisionWith(c, func() time.Time { return now }, "alpha", rec.Seq, "agree", "", "", nil); err == nil {
		t.Fatal("expected nil device to be refused")
	} else if ref, ok := err.(serve.Refused); !ok || ref.Code != http.StatusForbidden {
		t.Fatalf("nil device err = %#v, want 403 Refused", err)
	}

	dev := &openbot.Device{ID: "pair-web-1", Label: "Mac Chrome"}

	// Enforce pick/why_not only on disagree (400).
	if _, err := pageManagerRateDecisionWith(c, func() time.Time { return now }, "alpha", rec.Seq, "agree", "nope", "", dev); err == nil {
		t.Fatal("expected why_not on agree to be refused")
	} else if ref, ok := err.(serve.Refused); !ok || ref.Code != http.StatusBadRequest {
		t.Fatalf("why_not on agree err = %#v, want 400 Refused", err)
	}

	// Enforce why_not <= 500 runes (400).
	tooLong := strings.Repeat("ą", 501)
	if _, err := pageManagerRateDecisionWith(c, func() time.Time { return now }, "alpha", rec.Seq, "disagree", tooLong, "", dev); err == nil {
		t.Fatal("expected >500 rune why_not to be refused")
	} else if ref, ok := err.(serve.Refused); !ok || ref.Code != http.StatusBadRequest {
		t.Fatalf(">500 rune err = %#v, want 400 Refused", err)
	}

	// Non-existent seq returns 404.
	if _, err := pageManagerRateDecisionWith(c, func() time.Time { return now }, "alpha", 999, "agree", "", "", dev); err == nil {
		t.Fatal("expected missing seq to return 404")
	} else if ref, ok := err.(serve.Refused); !ok || ref.Code != http.StatusNotFound {
		t.Fatalf("missing seq err = %#v, want 404 Refused", err)
	}

	// Valid disagree with why_not + case-insensitive pick persists with via="web" and device ID.
	res, err := pageManagerRateDecisionWith(c, func() time.Time { return now }, "alpha", rec.Seq, "disagree", "wait for QA", "hold", dev)
	if err != nil {
		t.Fatalf("pageManagerRateDecisionWith disagree: %v", err)
	}
	if !res.OK || res.Rating == nil || res.Rating.Verdict != "disagree" || res.Rating.WhyNot != "wait for QA" || res.Rating.Pick != "Hold" || res.Rating.Via != "web" {
		t.Fatalf("unexpected rate result: %+v", res)
	}

	// Verify journal row has via="web" and paired device ID, and SSE stream version updated.
	events, err := alpha.ReadJournalReadOnly(now)
	if err != nil {
		t.Fatalf("ReadJournalReadOnly: %v", err)
	}
	last := events[len(events)-1]
	if last.Type != "rating" || last.Actor != "user" || last.Via != "web" || last.Device == nil || last.Device.ID != "pair-web-1" {
		t.Fatalf("unexpected journal rating row: %+v", last)
	}
	stampsAfter := decisionJournalStamps(c, socket)
	verAfter := serve.StreamVersionWithDecisions("base", stampsAfter)
	if verAfter == verBefore {
		t.Fatalf("SSE stream version did not change after rating (%q)", verAfter)
	}

	// Rating a non-settle row (the rating row itself) returns 409 Conflict.
	if _, err := pageManagerRateDecisionWith(c, func() time.Time { return now }, "alpha", last.Seq, "agree", "", "", dev); err == nil {
		t.Fatal("expected rating a rating row to be refused")
	} else if ref, ok := err.(serve.Refused); !ok || ref.Code != http.StatusConflict {
		t.Fatalf("non-settle err = %#v, want 409 Refused", err)
	}

	// Re-reading decisions shows the persisted rating and unrated=0.
	respAfter, err := readManagerDecisionsWith(c, socket, serve.ManagerDecisionsQuery{Limit: 100}, now)
	if err != nil {
		t.Fatalf("readManagerDecisionsWith after rate: %v", err)
	}
	if respAfter.Unrated != 0 || respAfter.Decisions[0].Rating == nil || respAfter.Decisions[0].Rating.Pick != "Hold" {
		t.Fatalf("unexpected post-rate decisions: %+v", respAfter)
	}
}

func TestManagerRelayedAnswerRatedFromPageAndHiddenJournals(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	relay := func(project, socket string) {
		t.Helper()
		s, err := todo.DecisionStore(project, socket)
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.Add(todo.Item{Text: "Merge?", Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, now.Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.WithJournalDecider("claude", "opus").AnswerPick(id, "Merge?", "Merge", "Merge", todo.ViaManager, 0, now); err != nil {
			t.Fatal(err)
		}
	}
	relay("alpha", socket)
	relay("beta", "/tmp/some-other-server")

	c := tmux.NewIsolated("nonexistent-serve-decisions-test", "/dev/null")
	read := func() serve.ManagerDecisionsResponse {
		t.Helper()
		resp, err := readManagerDecisionsWith(c, socket, serve.ManagerDecisionsQuery{Limit: 100}, now)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := read()
	if resp.Unrated != 1 || len(resp.Decisions) != 1 || resp.Decisions[0].Kind != "answer" {
		t.Fatalf("response = %+v, want the relayed answer to rate", resp)
	}
	quoted := todo.DecisionRecord{Quote: "see " + os.Getenv("HOME") + "/notes"}
	if scrubDecisionRecord(&quoted, homeScrubber()); quoted.Quote != "see ~/notes" {
		t.Fatalf("home path not scrubbed in the quote: %q", quoted.Quote)
	}
	if len(resp.HiddenJournals) != 1 || resp.HiddenJournals[0].Project != "beta" {
		t.Fatalf("hidden journals = %+v, want beta", resp.HiddenJournals)
	}
	dev := &openbot.Device{ID: "pair-web-1"}
	if _, err := pageManagerRateDecisionWith(c, time.Now, "alpha", resp.Decisions[0].Seq, "agree", "", "", dev); err != nil {
		t.Fatalf("rating a relayed answer: %v", err)
	}
	if got := read(); got.Unrated != 0 || got.Decisions[0].Rating == nil {
		t.Fatalf("after rating = %+v", got)
	}

	var stderr strings.Builder
	if projects, err := listJournalProjects(socket, &stderr); err != nil || len(projects) != 1 || !strings.Contains(stderr.String(), `decisions of "beta" not shown`) {
		t.Fatalf("projects %v, stderr %q, %v", projects, stderr.String(), err)
	}
}

func TestDeciderMeta(t *testing.T) {
	dir := t.TempDir()
	write := func(name, line string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	claude := write("claude.jsonl", `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5"}}`)
	codex := write("codex.jsonl", `{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}`)
	for name, tc := range map[string]struct {
		out, agent, model string
		err               error
	}{
		"claude transcript":  {out: "claude\x1fsonnet\x1f" + claude + "\x1f", agent: agent.Claude, model: "claude-opus-5-5"},
		"codex transcript":   {out: "codex\x1fgpt-old\x1f" + claude + "\x1f" + codex, agent: agent.Codex, model: "gpt-6.2-sol"},
		"start option":       {out: "claude\x1fsonnet\x1f\x1f", agent: agent.Claude, model: "sonnet"},
		"no option set":      {out: "\x1f\x1f\x1f", agent: agent.Claude, model: unknownDecider},
		"tmux doesn't reply": {err: errors.New("no server"), agent: unknownDecider, model: unknownDecider},
	} {
		c := tmux.NewFake(func([]string) (string, error) { return tc.out + "\n", tc.err })
		if kind, model := deciderMeta(c, "%1"); kind != tc.agent || model != tc.model {
			t.Errorf("%s: %q %q, want %q %q", name, kind, model, tc.agent, tc.model)
		}
	}
}
