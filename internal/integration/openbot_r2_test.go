//go:build integration

package integration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/openbot"
)

func readJournalFile(t *testing.T, path string) []openbot.Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open journal %s: %v", path, err)
	}
	defer f.Close()
	var rows []openbot.Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var e openbot.Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("unmarshal journal row: %v (%s)", err, sc.Text())
		}
		rows = append(rows, e)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan journal: %v", err)
	}
	return rows
}

func TestRecordPrivateTmuxBotOff(t *testing.T) {
	dir := t.TempDir()
	state, cfg := filepath.Join(dir, "state"), filepath.Join(dir, "config")
	// No bot key anywhere in projects.toml.
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"),
		fmt.Sprintf("[[project]]\nname = \"trial\"\npath = %q\n", filepath.Join(dir, "trial")))

	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+shellQuote(filepath.Join(dir, "resurrect"))+"\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+cfg)
	claudeBin := sleeper(t, "claude")

	startBoss := func(name, model string) string {
		t.Helper()
		s.T("new-session", "-d", "-s", name, claudeBin, "600")
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		if model != "" {
			s.T("set-option", "-t", "="+name+":", "@dev_model", model)
		}
		pane := s.T("display", "-p", "-t", "="+name+":", "#{pane_id}")
		s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
		return pane
	}

	bossPane := startBoss("boss-trial", "sonnet")
	mgrPane := startBoss("manager", "opus")
	s.T("set-option", "-t", "=boss-trial:", "@dev_started_by", "manager")

	run := func(bin, pane string, args ...string) string {
		t.Helper()
		claude := ""
		if pane != "" {
			claude = "1"
		}
		cmd := exec.Command(bin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE="+claude, "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
		if len(args) > 0 && args[0] == "state" {
			cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart","source":"startup"}`)
		}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %v: %v\nstdout: %s\nstderr: %s", filepath.Base(bin), args, err, out, stderr.String())
		}
		return string(out)
	}

	run(devBin, bossPane, "state", "idle")
	run(devBin, mgrPane, "state", "idle")

	// 1. Boss asks, manager settles (--recommended --via manager).
	run(devBin, bossPane, "todo", "ask", "Re-run unit tests?", "--type", "local_check",
		"--option", "Re-run (Recommended)", "--option", "Skip", "--obvious", "known flake")
	run(devBin, mgrPane, "todo", "answer", "boss-trial", "1", "Re-run", "--via", "manager", "--recommended",
		"--question", "Re-run unit tests?",
		"--knew", "single CI timeout", "--why", "known flake", "--basis", "agreed CI retry", "--unless", "fails twice")

	// 2. Boss decides itself (--decided), user overrules it.
	run(devBin, bossPane, "todo", "ask", "Run lint?", "--type", "local_check",
		"--option", "Lint (Recommended)", "--option", "Skip",
		"--knew", "2 files changed", "--decided", "quick local check", "--basis", "dev rules", "--unless", "linter broken")
	run(devBin, "", "todo", "overrule", "boss-trial", "2", "Skip", "--question", "Run lint?", "--why", "already ran")

	// 3. Boss asks, user answers directly.
	run(devBin, bossPane, "todo", "ask", "Merge PR?", "--option", "Merge (Recommended)", "--option", "Hold")
	run(devBin, "", "todo", "answer", "boss-trial", "3", "Merge", "--question", "Merge PR?", "--why", "CI green")

	// 4. Manager decides on its own list (--decided) and user overrules manager's decision.
	run(devBin, mgrPane, "todo", "ask", "Start nightly build?", "--type", "local_check",
		"--option", "Start (Recommended)", "--option", "Wait",
		"--knew", "window open", "--decided", "scheduled window", "--basis", "nightly plan", "--unless", "release blocked")
	run(devBin, "", "todo", "overrule", "manager", "1", "Wait", "--question", "Start nightly build?", "--why", "hold for fix")

	// 5. Restart both boss-trial and manager, and verify journals survive intact.
	s.T("kill-session", "-t", "=boss-trial:")
	s.T("kill-session", "-t", "=manager:")
	bossPane = startBoss("boss-trial", "sonnet")
	mgrPane = startBoss("manager", "opus")
	run(devBin, bossPane, "state", "idle")
	run(devBin, mgrPane, "state", "idle")

	trialRows := readJournalFile(t, filepath.Join(state, "dev", "openbot", "trial", "events.jsonl"))
	var trialTypes []string
	for _, r := range trialRows {
		trialTypes = append(trialTypes, r.Type)
	}
	wantTrial := []string{"ask", "settle", "settle", "overrule", "ask", "answer"}
	if !slices.Equal(trialTypes, wantTrial) {
		t.Fatalf("trial journal types = %v, want %v", trialTypes, wantTrial)
	}
	if trialRows[1].Actor != "manager" || !strings.Contains(string(trialRows[1].Data), `"agent":"claude"`) ||
		!strings.Contains(string(trialRows[1].Data), `"model":"opus"`) {
		t.Fatalf("manager settle row: %+v %s", trialRows[1], trialRows[1].Data)
	}
	if trialRows[2].Actor != "boss:boss-trial" || !strings.Contains(string(trialRows[2].Data), `"agent":"claude"`) ||
		!strings.Contains(string(trialRows[2].Data), `"model":"sonnet"`) {
		t.Fatalf("boss settle row: %+v %s", trialRows[2], trialRows[2].Data)
	}
	if !strings.Contains(string(trialRows[3].Data), `"decision_seq":3`) {
		t.Fatalf("boss overrule row: %s", trialRows[3].Data)
	}
	if !strings.Contains(string(trialRows[5].Data), `"snapshot":{`) || !strings.Contains(string(trialRows[5].Data), `"question":"Merge PR?"`) ||
		!strings.Contains(string(trialRows[5].Data), `"reason":"CI green"`) {
		t.Fatalf("user answer row: %s", trialRows[5].Data)
	}

	mgrRows := readJournalFile(t, filepath.Join(state, "dev", "openbot", "manager", "events.jsonl"))
	var mgrTypes []string
	for _, r := range mgrRows {
		mgrTypes = append(mgrTypes, r.Type)
	}
	if !slices.Equal(mgrTypes, []string{"settle", "overrule"}) {
		t.Fatalf("manager journal types = %v, want [settle overrule]", mgrTypes)
	}
	if mgrRows[0].Actor != "manager" || mgrRows[0].Project != "manager" ||
		!strings.Contains(string(mgrRows[0].Data), `"agent":"claude"`) ||
		!strings.Contains(string(mgrRows[0].Data), `"model":"opus"`) {
		t.Fatalf("manager own settle row: %+v %s", mgrRows[0], mgrRows[0].Data)
	}
	if !strings.Contains(string(mgrRows[1].Data), `"decision_seq":1`) {
		t.Fatalf("manager overrule row: %s", mgrRows[1].Data)
	}

	// 6. Real v0.123.0 binary interop when DEV_OLD_BIN is provided.
	if oldBin := os.Getenv("DEV_OLD_BIN"); oldBin != "" {
		// Old binary writes a boss decision, an ask, and a user answer (dropping openbot from list).
		run(oldBin, bossPane, "todo", "ask", "Old binary decide?",
			"--option", "Yes (Recommended)", "--option", "No", "--decided", "old dev decision")
		run(oldBin, bossPane, "todo", "ask", "Old binary ask?",
			"--option", "A (Recommended)", "--option", "B")
		// Old binary answers ask #5.
		run(oldBin, "", "todo", "answer", "boss-trial", "5", "B", "--question", "Old binary ask?")
		// New binary writes a plain work item, triggering catch-up of both old-binary rows.
		run(devBin, bossPane, "todo", "add", "Catch up trigger", "--no-details")
		// Old binary rewrites list again (dropping openbot), then new binary overrules the old binary decision (#4).
		run(oldBin, bossPane, "todo", "add", "Old binary work", "--no-details")
		run(devBin, "", "todo", "overrule", "boss-trial", "4", "No", "--question", "Old binary decide?", "--why", "changed mind")
		// Another new binary write must not double anything.
		run(devBin, bossPane, "todo", "add", "After overrule", "--no-details")

		// New binary records a decision, then REAL v0.123.0 overrules it, then new binary writes a work item.
		run(devBin, bossPane, "todo", "ask", "Launch now?", "--type", "local_check",
			"--option", "Launch (Recommended)", "--option", "Wait",
			"--knew", "checks green", "--decided", "ready", "--basis", "launch plan", "--unless", "regression")
		run(oldBin, "", "todo", "overrule", "boss-trial", "9", "Wait", "--question", "Launch now?")
		run(devBin, bossPane, "todo", "add", "After old-binary overrule", "--no-details")

		// Real v0.123.0 overrule with a reused item number and two identical-question settlements.
		run(devBin, bossPane, "todo", "clear")
		run(devBin, bossPane, "todo", "ask", "Repeat check?", "--type", "local_check",
			"--option", "Run (Recommended)", "--option", "Skip",
			"--knew", "first run", "--decided", "first", "--basis", "check plan", "--unless", "blocked")
		run(devBin, bossPane, "todo", "ask", "Repeat check?", "--type", "local_check",
			"--option", "Run (Recommended)", "--option", "Skip",
			"--knew", "second run", "--decided", "second", "--basis", "check plan", "--unless", "blocked")
		// Clear moves both #1 and #2 into done/ so the next item reuses #1.
		run(devBin, bossPane, "todo", "clear")
		run(devBin, bossPane, "todo", "add", "Occupies slot 1", "--no-details")
		// Real v0.123.0 overrules original #1; since #1 is occupied, v0.123.0 assigns replacement #2!
		run(oldBin, "", "todo", "overrule", "boss-trial", "1", "Skip", "--question", "Repeat check?")
		run(devBin, bossPane, "todo", "add", "After renumbered overrule", "--no-details")

		rows := readJournalFile(t, filepath.Join(state, "dev", "openbot", "trial", "events.jsonl"))
		settleCount, oldAnsCount, oldOverruleCount := 0, 0, 0
		launchSettleCount, launchOverruleCount, launchAnswerCount := 0, 0, 0
		var repeatSettleSeqs []uint64
		var repeatSettleKeys []string
		repeatOverruleCount := 0
		var oldDecSeq, launchDecSeq uint64
		var launchKey string
		for _, r := range rows {
			data := string(r.Data)
			if r.Type == "settle" && strings.Contains(data, `"question":"Old binary decide?"`) {
				settleCount++
				oldDecSeq = r.Seq
			}
			if r.Type == "answer" && strings.Contains(data, `"question":"Old binary ask?"`) {
				oldAnsCount++
			}
			if r.Type == "overrule" && strings.Contains(data, `"was":"Yes"`) && strings.Contains(data, `"pick":"No"`) {
				oldOverruleCount++
				if !strings.Contains(data, fmt.Sprintf(`"decision_seq":%d`, oldDecSeq)) {
					t.Fatalf("overrule of old binary decision pointed to wrong seq (want %d): %s", oldDecSeq, data)
				}
			}
			if r.Type == "settle" && strings.Contains(data, `"question":"Launch now?"`) {
				launchSettleCount++
				launchDecSeq = r.Seq
				launchKey = r.AskKey
			}
			if r.Type == "answer" && strings.Contains(data, `"question":"Launch now?"`) {
				launchAnswerCount++
			}
			if r.Type == "overrule" && strings.Contains(data, `"question":"Launch now?"`) {
				launchOverruleCount++
				if r.AskKey != launchKey || !strings.Contains(data, fmt.Sprintf(`"decision_seq":%d`, launchDecSeq)) ||
					!strings.Contains(data, `"was":"Launch"`) || !strings.Contains(data, `"pick":"Wait"`) {
					t.Fatalf("v0.123.0 overrule did not link original Launch now? settle #%d: %+v %s", launchDecSeq, r, data)
				}
			}
			if r.Type == "settle" && strings.Contains(data, `"question":"Repeat check?"`) {
				repeatSettleSeqs = append(repeatSettleSeqs, r.Seq)
				repeatSettleKeys = append(repeatSettleKeys, r.AskKey)
			}
			if r.Type == "overrule" && strings.Contains(data, `"question":"Repeat check?"`) {
				repeatOverruleCount++
				if len(repeatSettleSeqs) != 2 || r.AskKey != repeatSettleKeys[0] ||
					!strings.Contains(data, fmt.Sprintf(`"decision_seq":%d`, repeatSettleSeqs[0])) ||
					!strings.Contains(data, `"former_item":1`) {
					t.Fatalf("renumbered v0.123.0 overrule linked to wrong Repeat check? settle (want seq %d key %s): %+v %s",
						repeatSettleSeqs[0], repeatSettleKeys[0], r, data)
				}
			}
		}
		if settleCount != 1 || oldAnsCount != 1 || oldOverruleCount != 1 {
			t.Fatalf("v0.123.0 interop counts: settle=%d answer=%d overrule=%d (want 1, 1, 1); rows=%+v",
				settleCount, oldAnsCount, oldOverruleCount, rows)
		}
		if launchSettleCount != 1 || launchOverruleCount != 1 || launchAnswerCount != 0 {
			t.Fatalf("v0.123.0 overrule counts: settle=%d overrule=%d answer=%d (want 1, 1, 0); rows=%+v",
				launchSettleCount, launchOverruleCount, launchAnswerCount, rows)
		}
		if len(repeatSettleSeqs) != 2 || repeatOverruleCount != 1 {
			t.Fatalf("v0.123.0 renumbered overrule counts: settles=%d overrule=%d (want 2, 1)", len(repeatSettleSeqs), repeatOverruleCount)
		}
		t.Logf("private tmux + v0.123.0 interop (including old-binary and renumbered overrule) verified: %d trial rows, %d manager rows, zero lost or doubled", len(rows), len(mgrRows))
	}
}
