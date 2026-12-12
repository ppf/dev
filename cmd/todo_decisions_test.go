package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/todo"
)

func TestTodoDecisionsAndRateCLI(t *testing.T) {
	stateDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("DEV_AGENT", "")

	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-10 * time.Minute)
	alpha, err := todo.DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	beta, err := todo.DecisionStore("beta", socket)
	if err != nil {
		t.Fatal(err)
	}
	opts := []string{"Run (Recommended)", "Skip"}
	if _, err := alpha.WithJournalDecider("claude", "opus").Decide(
		todo.Item{Text: "Run tests?", Options: opts, Type: "local_check"},
		todo.DecisionReason{Knew: "1 test changed", Why: "fast local check", Basis: "agreed test rule", Unless: "takes >5m"},
		now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := beta.WithJournalDecider("codex", "gpt-5").Decide(
		todo.Item{Text: "Lint beta?", Options: []string{"Lint (Recommended)", "Later"}, Type: "work_order"},
		todo.DecisionReason{Knew: "2 files touched", Why: "catches style issues", Basis: "beta plan", Unless: "linter down"},
		now.Add(time.Minute),
	); err != nil {
		t.Fatal(err)
	}

	// Reading a project with no journal creates no journal directory.
	gotEmpty, _, err := execute(t, "", "todo", "decisions", "nonexistent", "--json")
	if err != nil {
		t.Fatalf("decisions nonexistent: %v", err)
	}
	if strings.TrimSpace(gotEmpty) != "[]" {
		t.Fatalf("decisions nonexistent = %q, want []", gotEmpty)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "dev", "openbot", "nonexistent")); !os.IsNotExist(err) {
		t.Fatalf("decisions created journal dir for nonexistent project")
	}

	// User reads all projects via --json (newest first: beta then alpha).
	gotJSON, _, err := execute(t, "", "todo", "decisions", "--all", "--json")
	if err != nil {
		t.Fatalf("decisions --all --json: %v", err)
	}
	var recs []todo.DecisionRecord
	if err := json.Unmarshal([]byte(gotJSON), &recs); err != nil {
		t.Fatalf("unmarshal decisions JSON: %v\n%s", err, gotJSON)
	}
	if len(recs) != 2 || recs[0].Project != "beta" || recs[1].Project != "alpha" {
		t.Fatalf("decisions = %+v", recs)
	}
	if recs[1].Knew != "1 test changed" || recs[1].Why != "fast local check" || recs[1].Basis != "agreed test rule" || recs[1].Unless != "takes >5m" {
		t.Fatalf("alpha reason fields = %+v", recs[1])
	}
	// Boss is not running in this unit test, so overrulable must be false with "boss closed".
	if recs[1].Overrulable || recs[1].NotOverrulable != "boss closed" {
		t.Fatalf("alpha overrulable = %v (%q), want false (boss closed)", recs[1].Overrulable, recs[1].NotOverrulable)
	}

	// Agent cannot rate a decision.
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, "", "todo", "rate", "alpha", "1", "agree"); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
		t.Fatalf("agent rate: got %v, want agent refusal", err)
	}
	// Agent without coordinator pane cannot read decisions.
	if _, _, err := execute(t, "", "todo", "decisions", "alpha"); err == nil || !strings.Contains(err.Error(), "only the user, the manager, or a project's own boss") {
		t.Fatalf("plain agent decisions: got %v, want permission refusal", err)
	}
	t.Setenv("CLAUDECODE", "")

	// User rating refusals.
	for _, args := range [][]string{
		{"todo", "rate", "alpha", "1", "agree", "--why-not", "nope"},
		{"todo", "rate", "alpha", "1", "agree", "--pick", "Skip"},
		{"todo", "rate", "alpha", "1", "maybe"},
		{"todo", "rate", "alpha", "0", "agree"},
		{"todo", "rate", "alpha", "1", "agree", "--boss", "boss-alpha"},
	} {
		if _, _, err := execute(t, "", args...); err == nil {
			t.Errorf("dev %s unexpectedly passed", strings.Join(args, " "))
		}
	}

	// User rates alpha:1 disagree with --why-not and --pick.
	out, _, err := execute(t, "", "todo", "rate", "alpha", "1", "disagree", "--why-not", "wanted to skip", "--pick", "skip")
	if err != nil {
		t.Fatalf("rate disagree: %v", err)
	}
	if !strings.Contains(out, "rated alpha:1 disagree") {
		t.Errorf("rate output = %q", out)
	}

	// Text output shows the 4 fields and the normalized rating.
	textOut, _, err := execute(t, "", "todo", "decisions", "alpha")
	if err != nil {
		t.Fatalf("decisions alpha text: %v", err)
	}
	for _, want := range []string{"Run tests?", "knew: 1 test changed", "why: fast local check", "basis: agreed test rule", "unless: takes >5m", "rating: disagree · pick: Skip · why not: wanted to skip"} {
		if !strings.Contains(textOut, want) {
			t.Errorf("decisions text output missing %q:\n%s", want, textOut)
		}
	}

	// --unrated now returns only beta (alpha is rated).
	unratedJSON, _, err := execute(t, "", "todo", "decisions", "--all", "--unrated", "--json")
	if err != nil {
		t.Fatalf("decisions --unrated: %v", err)
	}
	var unrated []todo.DecisionRecord
	if err := json.Unmarshal([]byte(unratedJSON), &unrated); err != nil {
		t.Fatal(err)
	}
	if len(unrated) != 1 || unrated[0].Project != "beta" {
		t.Fatalf("unrated = %+v, want only beta", unrated)
	}
}

func TestTodoDecisionsImportCLI(t *testing.T) {
	stateDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("DEV_AGENT", "")

	socket, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	listBase := config.ServerKey(socket) + "-boss-histproj.json"

	copiesDir := t.TempDir()
	copy1 := filepath.Join(copiesDir, "20261208-1100")
	if err := os.MkdirAll(copy1, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := `{"boss":"boss-histproj","items":[{"id":1,"text":"Old choice?","options":["A (Recommended)","B"],"added":1765200000,"done":1765200060,"done_by":"you","answer":"A"}]}`
	if err := os.WriteFile(filepath.Join(copy1, listBase), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}

	// Agent sessions are refused.
	t.Setenv("CLAUDECODE", "1")
	if _, _, err := execute(t, "", "todo", "decisions", "import", copiesDir); err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
		t.Fatalf("agent import = %v, want agent refusal", err)
	}
	t.Setenv("CLAUDECODE", "")

	// --boss flag is refused.
	if _, _, err := execute(t, "", "todo", "decisions", "import", copiesDir, "--boss", "boss-histproj"); err == nil || !strings.Contains(err.Error(), "leave out --boss") {
		t.Fatalf("import with --boss = %v, want refusal", err)
	}

	// User import succeeds.
	out1, _, err := execute(t, "", "todo", "decisions", "import", copiesDir)
	if err != nil {
		t.Fatalf("decisions import run 1: %v", err)
	}
	if !strings.Contains(out1, "imported 1 rows across 1 projects") {
		t.Errorf("import run 1 output = %q", out1)
	}

	// Second import is idempotent (0 new rows, 1 duplicate).
	out2, _, err := execute(t, "", "todo", "decisions", "import", copiesDir)
	if err != nil {
		t.Fatalf("decisions import run 2: %v", err)
	}
	if !strings.Contains(out2, "imported 0 rows across 1 projects (1 already in journal") {
		t.Errorf("import run 2 output = %q", out2)
	}

	// decisions --answers --json reads the imported row.
	gotJSON, _, err := execute(t, "", "todo", "decisions", "histproj", "--answers", "--json")
	if err != nil {
		t.Fatalf("decisions histproj --answers --json: %v", err)
	}
	var recs []todo.DecisionRecord
	if err := json.Unmarshal([]byte(gotJSON), &recs); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, gotJSON)
	}
	if len(recs) != 1 || recs[0].Question != "Old choice?" || !recs[0].Baseline || !recs[0].Imported || recs[0].Superseded {
		t.Fatalf("recs = %+v", recs)
	}
}

func TestPrintDecisionRecordPassedOnAnswer(t *testing.T) {
	rec := todo.DecisionRecord{Project: "alpha", Seq: 3, Kind: "answer", Who: "manager", OnBehalfOf: "user", Agent: "claude", Model: "opus", Pick: "Merge", Quote: "merge it"}
	print := func() string {
		var out strings.Builder
		printDecisionRecord(&out, rec)
		return out.String()
	}
	if got := print(); !strings.Contains(got, "[answer]  by manager (claude/opus) for the user") || !strings.Contains(got, "quote: merge it") {
		t.Errorf("passed on answer:\n%s", got)
	}
	rec.TakenBack = true
	if got := print(); !strings.Contains(got, "[answer, taken back]  by manager (claude/opus) for the user") {
		t.Errorf("taken back answer:\n%s", got)
	}
}
