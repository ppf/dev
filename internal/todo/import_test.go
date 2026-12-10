package todo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
)

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJournalEvents(t *testing.T, stateDir, project string) []openbot.Event {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "openbot", project, "events.jsonl"))
	if err != nil {
		t.Fatalf("read journal %s: %v", project, err)
	}
	var events []openbot.Event
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var ev openbot.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal event in %s: %v", project, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestImportHistoryCopiesComprehensive(t *testing.T) {
	stateRoot := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateRoot)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	stateDir := filepath.Join(stateRoot, "dev")

	socket := "/tmp/tmux-501/default"
	serverKey := config.ServerKey(socket)

	// Pre-populate alpha's journal with a NEWER live decision so we verify:
	// 1. Deduplication against existing journal rows
	// 2. Imported older rows get higher seq (write order) while ReadDecisions sorts by at (event order)
	alphaStore, err := DecisionStore("alpha", socket)
	if err != nil {
		t.Fatal(err)
	}
	liveTime := time.Unix(1_765_300_000, 0).UTC()
	if _, err := alphaStore.WithJournalDecider("claude", "opus").Decide(
		Item{Text: "Already live?", Options: []string{"Yes (Recommended)", "No"}, Type: "local_check"},
		DecisionReason{Knew: "k", Why: "w", Basis: "b", Unless: "u"},
		liveTime,
	); err != nil {
		t.Fatal(err)
	}
	// Also record a baseline decision in alpha that will overlap with copy 1.
	overlapAdded := int64(1_765_200_000)
	overlapDone := int64(1_765_200_100)
	overlapItem := Item{
		ID:      10,
		Text:    "Overlap question?",
		Options: []string{"Go (Recommended)", "Stop"},
		Added:   overlapAdded,
		Created: overlapAdded,
		Done:    overlapDone,
		DoneBy:  "boss-alpha",
		Answer:  "Go",
		Decided: &Decided{
			By:   DecidedBoss,
			Pick: "Go",
			Over: []string{"Stop"},
			Why:  "already in journal",
			At:   overlapDone,
		},
	}
	// Seed overlapItem directly into alpha's journal via a direct import from a tiny copy first?
	// Even better, append it via ReadJournal after writing it to alpha's done file, OR put it in the live list.
	// Let's seed it directly by putting a second live decision we'll also include in copy 1.
	liveEventsBefore := readJournalEvents(t, stateDir, "alpha")
	if len(liveEventsBefore) != 1 {
		t.Fatalf("expected 1 live event, got %d", len(liveEventsBefore))
	}
	var liveDec decisionData
	if err := json.Unmarshal(liveEventsBefore[0].Data, &liveDec); err != nil {
		t.Fatal(err)
	}
	liveOverlapItem := Item{
		ID:      liveEventsBefore[0].Item,
		Text:    liveDec.Snapshot.Question,
		Options: []string{"Yes (Recommended)", "No"},
		Added:   liveDec.ItemAdded,
		Created: liveDec.ItemAdded,
		Done:    liveDec.ItemDone,
		DoneBy:  "boss-alpha",
		Answer:  "Yes",
		Decided: &Decided{
			By:   DecidedBoss,
			Pick: "Yes",
			Over: []string{"No"},
			Why:  "w",
			At:   liveDec.ItemDone,
		},
	}

	copiesDir := t.TempDir()

	// Non-copy files and unfinished .part folder that MUST be skipped.
	if err := os.WriteFile(filepath.Join(copiesDir, "copy.log"), []byte("log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copiesDir, "copy.sh"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	partDir := filepath.Join(copiesDir, "20261208-0900.part")
	writeJSONFile(t, filepath.Join(partDir, serverKey+"-boss-partproj.json"), map[string]any{
		"boss": "boss-partproj",
		"items": []Item{{
			ID: 1, Text: "Should never import", Options: []string{"A", "B"},
			Added: 1_765_100_000, Done: 1_765_100_010, Answer: "A",
		}},
	})
	// Unrecognized directory name must also be skipped.
	writeJSONFile(t, filepath.Join(copiesDir, "random-dir", serverKey+"-boss-ignored.json"), map[string]any{
		"boss": "boss-ignored",
		"items": []Item{{
			ID: 1, Text: "Ignored dir", Options: []string{"A", "B"},
			Added: 1_765_100_000, Done: 1_765_100_010, Answer: "A",
		}},
	})

	// Copy 1: YYYYMMDD-HHMM format (v0.123.0 format: no openbot or type fields).
	copy1 := filepath.Join(copiesDir, "20261208-1100")
	// Noise files inside copy1 that MUST be ignored silently.
	if err := os.MkdirAll(filepath.Join(copy1, "checks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(copy1, "shown"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copy1, serverKey+"-boss-alpha.json.lock"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copy1, serverKey+"-boss-alpha.json.bad"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copy1, "tally.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Foreign servers, prefix collision (default2 and default-extra), desktop, t3 lists — MUST be skipped.
	foreignServer2 := config.ServerKey("/tmp/tmux-501/default2")
	foreignServerExtra := config.ServerKey("/tmp/tmux-501/default-extra")
	for _, foreign := range []struct {
		file string
		boss string
	}{
		{foreignServer2 + "-boss-foreign2.json", "boss-foreign2"},
		{foreignServerExtra + "-boss-foreignextra.json", "boss-foreignextra"},
		{"dev-it-12345-boss-testproj.json", "boss-testproj"},
		{"mtodo-boss-mtodoproj.json", "boss-mtodoproj"},
		{"w6proof-boss-w6proj.json", "boss-w6proj"},
		{"desktop-local_abc123.json", ""},
		{serverKey + "-t3-something.json", "t3-something"},
	} {
		writeJSONFile(t, filepath.Join(copy1, foreign.file), map[string]any{
			"boss": foreign.boss,
			"items": []Item{{
				ID: 1, Text: "Foreign item", Options: []string{"A", "B"},
				Added: 1_765_200_000, Done: 1_765_200_010, Answer: "A",
			}},
		})
	}

	// Alpha list in copy 1:
	// - overlapItem (decided, will also appear in copy 2 -> deduplicated between copies)
	// - liveOverlapItem (already in live journal -> deduplicated against journal)
	// - normalOpen (open in copy 1, ticked in copy 2 -> NOT superseded)
	// - undoneToOpen (ticked in copy 1, reopened and still open in copy 2 -> superseded=true)
	// - undoneToNewAnswer (ticked "Yes" in copy 1, reopened and answered "No" in copy 2 -> first superseded=true, second superseded=false)
	// - overruledDecision (decided "A" in copy 1, overruled to "B" in copy 2 -> settle superseded=true, answer superseded=false)
	t1 := int64(1_765_200_000)
	normalOpen := Item{
		ID: 20, Text: "Normal lifecycle?", Options: []string{"Ship", "Wait"},
		Added: t1 + 10, Created: t1 + 10, Done: 0,
	}
	undoneToOpen1 := Item{
		ID: 21, Text: "Reopened and left open?", Options: []string{"Yes", "No"},
		Added: t1 + 20, Created: t1 + 20, Done: t1 + 30, DoneBy: DoneByYou, Answer: "Yes",
	}
	undoneToNewAnswer1 := Item{
		ID: 22, Text: "Changed mind?", Options: []string{"Yes", "No"},
		Added: t1 + 40, Created: t1 + 40, Done: t1 + 50, DoneBy: DoneByYou, Answer: "Yes",
	}
	overruledDec1 := Item{
		ID: 23, Text: "Manager decided then overruled?", Options: []string{"A (Recommended)", "B"},
		Added: t1 + 60, Created: t1 + 60, Done: t1 + 70, DoneBy: "manager", Answer: "A",
		Decided: &Decided{By: DecidedManager, Pick: "A", Over: []string{"B"}, Why: "looked obvious", At: t1 + 70},
	}

	writeJSONFile(t, filepath.Join(copy1, serverKey+"-boss-alpha.json"), map[string]any{
		"boss":  "boss-alpha",
		"items": []Item{normalOpen, liveOverlapItem},
	})
	writeJSONFile(t, filepath.Join(copy1, "done", serverKey+"-boss-alpha.json"), []Item{
		overlapItem, undoneToOpen1, undoneToNewAnswer1, overruledDec1,
	})

	// Manager list in copy 1 (historical, no live list on disk).
	mgrItem := Item{
		ID: 1, Text: "Manager own decision?", Options: []string{"Proceed (Recommended)", "Hold"},
		Added: t1 + 80, Created: t1 + 80, Done: t1 + 90, DoneBy: "manager", Answer: "Proceed",
		Decided: &Decided{By: DecidedManager, Pick: "Proceed", Over: []string{"Hold"}, Why: "clear", Unmarked: true, At: t1 + 90},
	}
	writeJSONFile(t, filepath.Join(copy1, serverKey+"-manager.json"), map[string]any{
		"boss":  "manager",
		"items": []Item{mgrItem},
	})

	// Special project name with unsafe char ("app+api") using list's `boss` field.
	hashedName := expectedListFileName(serverKey, "boss-app+api")
	writeJSONFile(t, filepath.Join(copy1, hashedName), map[string]any{
		"boss": "boss-app+api",
		"items": []Item{{
			ID: 5, Text: "Hashed boss list?", Options: []string{"One", "Two"},
			Added: t1 + 100, Created: t1 + 100, Done: t1 + 110, DoneBy: DoneByYou, Answer: "One",
		}},
	})

	// Done-only file without hash -> MUST be imported.
	writeJSONFile(t, filepath.Join(copy1, "done", serverKey+"-boss-doneonly.json"), []Item{{
		ID: 7, Text: "Done only ask?", Options: []string{"Yes", "No"},
		Added: t1 + 120, Created: t1 + 120, Done: t1 + 130, DoneBy: DoneByYou, Answer: "No",
	}})

	// Done-only file WITH hash -> MUST be skipped (cannot map back without list's boss).
	writeJSONFile(t, filepath.Join(copy1, "done", serverKey+"-boss-ambig_name-deadbeef.json"), []Item{{
		ID: 8, Text: "Hashed done only?", Options: []string{"Yes", "No"},
		Added: t1 + 120, Created: t1 + 120, Done: t1 + 130, DoneBy: DoneByYou, Answer: "Yes",
	}})

	// Copy 2: YYYYMMDD-HHMMSS format (later timestamp).
	copy2 := filepath.Join(copiesDir, "20261208-111211")
	normalTicked := normalOpen
	normalTicked.Done = t1 + 500
	normalTicked.DoneBy = DoneByYou
	normalTicked.Answer = "Ship"

	undoneToOpen2 := Item{
		ID: 21, Text: "Reopened and left open?", Options: []string{"Yes", "No"},
		Added: t1 + 510, Created: t1 + 20, Done: 0,
	}
	// Reopened under a NEW ID (e.g., 99) and answered differently.
	undoneToNewAnswer2 := Item{
		ID: 99, Text: "Changed mind?", Options: []string{"Yes", "No"},
		Added: t1 + 520, Created: t1 + 40, Done: t1 + 530, DoneBy: DoneByYou, Answer: "No",
	}
	overruledAns2 := Item{
		ID: 23, Text: "Manager decided then overruled?", Options: []string{"A (Recommended)", "B"},
		Added: t1 + 540, Created: t1 + 60, Done: t1 + 540, DoneBy: DoneByYou, Answer: "B",
	}

	writeJSONFile(t, filepath.Join(copy2, serverKey+"-boss-alpha.json"), map[string]any{
		"boss":  "boss-alpha",
		"items": []Item{undoneToOpen2},
	})
	writeJSONFile(t, filepath.Join(copy2, "done", serverKey+"-boss-alpha.json"), []Item{
		overlapItem, normalTicked, undoneToNewAnswer2, overruledAns2,
	})

	// One broken list file with secret client text inside — must be reported & skipped without leaking the secret!
	brokenSecret := "TOP_SECRET_CLIENT_NAME_XYZ"
	if err := os.WriteFile(
		filepath.Join(copy2, serverKey+"-boss-broken.json"),
		[]byte(`{"boss":"boss-broken","items":[{"text":"`+brokenSecret+`"`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	// One broken done file for a valid project (doneonly) — must be reported & skipped without aborting!
	if err := os.WriteFile(
		filepath.Join(copy2, "done", serverKey+"-boss-doneonly.json"),
		[]byte(`[{"text":"`+brokenSecret+`"`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	// Run 1: import everything.
	report1, err := ImportHistoryCopies(copiesDir, socket)
	if err != nil {
		t.Fatalf("ImportHistoryCopies run 1: %v", err)
	}
	if report1.CopiesScanned != 2 {
		t.Fatalf("CopiesScanned = %d, want 2", report1.CopiesScanned)
	}
	// Verify 2 broken files were skipped and no client secret leaked.
	if len(report1.Skipped) != 2 {
		t.Fatalf("Skipped = %+v, want 2 broken files", report1.Skipped)
	}
	for _, sk := range report1.Skipped {
		if strings.Contains(sk.Reason, brokenSecret) || strings.Contains(sk.Path, brokenSecret) {
			t.Fatalf("skipped entry leaked client content: %+v", sk)
		}
	}

	// Verify foreign/part/hashed-done-only projects were NOT created.
	for _, forbidden := range []string{"partproj", "ignored", "foreign2", "foreignextra", "testproj", "mtodoproj", "w6proj", "ambig_name-deadbeef", "broken"} {
		if _, err := os.Stat(filepath.Join(stateDir, "openbot", forbidden)); !os.IsNotExist(err) {
			t.Errorf("unexpected journal created for %q", forbidden)
		}
	}

	// Verify alpha's journal rows:
	// 1 live row + 7 imported rows:
	// overlapItem (settle), undoneToOpen1 (answer, superseded), undoneToNewAnswer1 (answer, superseded),
	// overruledDec1 (settle, superseded), normalTicked (answer), undoneToNewAnswer2 (answer), overruledAns2 (answer)
	alphaEvents := readJournalEvents(t, stateDir, "alpha")
	if len(alphaEvents) != 8 {
		t.Fatalf("alpha events = %d, want 8", len(alphaEvents))
	}
	// Check imported & superseded flags on alpha's DecisionRecords (including answers).
	recs, err := alphaStore.ReadDecisions(DecisionReadOptions{IncludeAnswers: true}, liveTime.Add(time.Minute))
	if err != nil {
		t.Fatalf("ReadDecisions alpha: %v", err)
	}
	if len(recs) != 8 {
		t.Fatalf("alpha records = %d, want 8", len(recs))
	}
	// Newest first by `at`: live row (liveTime) MUST come first even though imported rows have higher seq!
	if recs[0].Question != "Already live?" || recs[0].Imported || recs[0].Seq != 1 {
		t.Fatalf("recs[0] = %+v, want live decision (seq 1) first by `at`", recs[0])
	}
	byQuestionPick := make(map[string]DecisionRecord)
	for _, r := range recs {
		byQuestionPick[r.Question+"|"+r.Pick] = r
	}
	checkRec := func(q, pick, wantKind string, wantImported, wantSuperseded bool) {
		t.Helper()
		r, ok := byQuestionPick[q+"|"+pick]
		if !ok {
			t.Fatalf("missing record %q pick %q", q, pick)
		}
		if r.Kind != wantKind || r.Imported != wantImported || r.Superseded != wantSuperseded || (wantImported && !r.Baseline) {
			t.Errorf("record %q|%q = kind:%s baseline:%v imported:%v superseded:%v, want kind:%s imported:%v superseded:%v",
				q, pick, r.Kind, r.Baseline, r.Imported, r.Superseded, wantKind, wantImported, wantSuperseded)
		}
	}
	checkRec("Overlap question?", "Go", "decision", true, false)
	checkRec("Normal lifecycle?", "Ship", "answer", true, false)
	checkRec("Reopened and left open?", "Yes", "answer", true, true)
	checkRec("Changed mind?", "Yes", "answer", true, true)
	checkRec("Changed mind?", "No", "answer", true, false)
	checkRec("Manager decided then overruled?", "A", "decision", true, true)
	checkRec("Manager decided then overruled?", "B", "answer", true, false)

	// Verify manager, app+api, and doneonly were imported.
	for _, proj := range []string{"manager", "app+api", "doneonly"} {
		evs := readJournalEvents(t, stateDir, proj)
		if len(evs) != 1 {
			t.Errorf("project %q events = %d, want 1", proj, len(evs))
		}
		// Verify permissions: dir 0700, files 0600.
		dirInfo, err := os.Stat(filepath.Join(stateDir, "openbot", proj))
		if err != nil {
			t.Fatalf("stat dir %s: %v", proj, err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0o700 {
			t.Errorf("dir %s perm = %o, want 0700", proj, perm)
		}
		for _, fname := range []string{"events.jsonl", "events.lock", "source"} {
			fi, err := os.Stat(filepath.Join(stateDir, "openbot", proj, fname))
			if err != nil {
				t.Fatalf("stat %s/%s: %v", proj, fname, err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("file %s/%s perm = %o, want 0600", proj, fname, perm)
			}
		}
	}

	// Capture exact journal bytes before Run 2 to prove strict idempotency.
	alphaBytes1, err := os.ReadFile(filepath.Join(stateDir, "openbot", "alpha", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	mgrBytes1, err := os.ReadFile(filepath.Join(stateDir, "openbot", "manager", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	// Run 2: repeat exact same import -> 0 new rows, identical bytes.
	report2, err := ImportHistoryCopies(copiesDir, socket)
	if err != nil {
		t.Fatalf("ImportHistoryCopies run 2: %v", err)
	}
	if report2.TotalImported() != 0 {
		t.Fatalf("run 2 TotalImported = %d, want 0 (idempotent)", report2.TotalImported())
	}
	if report2.TotalDuplicate() != 11 {
		t.Fatalf("run 2 TotalDuplicate = %d, want 11", report2.TotalDuplicate())
	}
	alphaBytes2, err := os.ReadFile(filepath.Join(stateDir, "openbot", "alpha", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(alphaBytes1) != string(alphaBytes2) {
		t.Fatalf("alpha events.jsonl changed on second import")
	}
	mgrBytes2, err := os.ReadFile(filepath.Join(stateDir, "openbot", "manager", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(mgrBytes1) != string(mgrBytes2) {
		t.Fatalf("manager events.jsonl changed on second import")
	}
}
