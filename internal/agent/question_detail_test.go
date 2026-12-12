package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHookQuestionDetailPreservesLongCommand(t *testing.T) {
	now := time.Unix(1796800000, 0)
	longCmd := "rm -rf \\\n  \"/Users/storm/project/tmp/old snapshots\" \\\n  && " + strings.Repeat("echo 'hello   world' && ", 20) + "true"
	if len([]rune(longCmd)) <= maxDetail {
		t.Fatalf("expected longCmd > %d runes, got %d", maxDetail, len([]rune(longCmd)))
	}
	payload, err := json.Marshal(map[string]any{
		"hook_event_name": "PermissionRequest",
		"tool_name":       "Bash",
		"tool_use_id":     "tu_long_1",
		"permission_mode": "auto",
		"tool_input": map[string]any{
			"command":     longCmd,
			"description": "Clean snapshots and run checks",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d, ok := HookQuestionDetail(payload, now)
	if !ok {
		t.Fatal("HookQuestionDetail returned ok=false")
	}
	if d.Command != longCmd {
		t.Fatalf("Command was altered:\ngot:  %q\nwant: %q", d.Command, longCmd)
	}
	wantSum := sha256.Sum256([]byte(longCmd))
	if d.CommandSHA256 != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("CommandSHA256 = %q, want %q", d.CommandSHA256, hex.EncodeToString(wantSum[:]))
	}
	if d.OpenedAt != now.Unix() {
		t.Fatalf("OpenedAt = %d, want %d", d.OpenedAt, now.Unix())
	}
	// Non-AskUserQuestion PreToolUse must be ignored.
	payloadPre, _ := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "ls"},
	})
	if _, ok := HookQuestionDetail(payloadPre, now); ok {
		t.Fatal("PreToolUse Bash should be ignored")
	}
}

// The suggestions are those of Claude Code 2.1.346's real prompts.
func TestHookQuestionDetailAlways(t *testing.T) {
	for _, tt := range []struct {
		name, suggestions string
		want              *Always
	}{
		{"for good", `[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"mkdir -p a"},{"toolName":"Bash","ruleContent":"touch a/x"}],"behavior":"allow","destination":"localSettings"}]`,
			&Always{Destination: AlwaysProject, Rules: []string{"Bash(mkdir -p a)", "Bash(touch a/x)"}}},
		{"this session", `[{"type":"addRules","rules":[{"toolName":"Read","ruleContent":"//tmp/outside/**"}],"behavior":"allow","destination":"session"}]`,
			&Always{Destination: AlwaysSession, Rules: []string{"Read(//tmp/outside/**)"}}},
		{"a whole tool", `[{"type":"addRules","rules":[{"toolName":"WebSearch"}],"behavior":"allow","destination":"localSettings"}]`,
			&Always{Destination: AlwaysProject, Rules: []string{"WebSearch"}}},
		{"a mode", `[{"type":"setMode","mode":"acceptEdits","destination":"session"}]`, nil},
		{"two places", `[{"type":"addRules","rules":[{"toolName":"A"}],"behavior":"allow","destination":"session"},{"type":"addRules","rules":[{"toolName":"B"}],"behavior":"allow","destination":"localSettings"}]`, nil},
		{"none", `[]`, nil},
	} {
		d, ok := HookQuestionDetail([]byte(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","permission_suggestions":`+tt.suggestions+`}`), time.Now())
		if !ok || !reflect.DeepEqual(d.Always, tt.want) {
			t.Errorf("%s: ok %v, always %+v, want %+v", tt.name, ok, d.Always, tt.want)
		}
	}
}

func TestQuestionDetailFileModeAndPrune(t *testing.T) {
	dir := t.TempDir()
	sockA := "/tmp/tmux-501/default"
	sockB := "/tmp/tmux-501/other"

	d1 := QuestionDetail{Tool: "Bash", Nonce: "n1", Command: "echo   'one'\necho   'two'", CommandSHA256: "abc", OpenedAt: 100}
	d2 := QuestionDetail{Tool: "Bash", Nonce: "n2", Command: "rm -rf /tmp/x", CommandSHA256: "def", OpenedAt: 101}
	dOther := QuestionDetail{Tool: "Bash", Nonce: "n3", Command: "keep me", CommandSHA256: "ghi", OpenedAt: 102}

	if err := WriteQuestionDetail(dir, sockA, "%1", d1); err != nil {
		t.Fatalf("WriteQuestionDetail d1: %v", err)
	}
	if err := WriteQuestionDetail(dir, sockA, "%2", d2); err != nil {
		t.Fatalf("WriteQuestionDetail d2: %v", err)
	}
	if err := WriteQuestionDetail(dir, sockB, "%1", dOther); err != nil {
		t.Fatalf("WriteQuestionDetail dOther: %v", err)
	}

	p1 := detailFilePath(dir, sockA, "%1")
	info, err := os.Stat(p1)
	if err != nil {
		t.Fatalf("stat %s: %v", p1, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file perm = %04o, want 0600", perm)
	}

	got, ok := ReadQuestionDetail(dir, sockA, "%1")
	if !ok || got.Command != d1.Command || got.Nonce != "n1" {
		t.Fatalf("ReadQuestionDetail = (%+v, %v), want %+v", got, ok, d1)
	}

	// Prune sockA keeping only %1 with matching nonce "n1" -> %2 must be deleted, sockB %1 must remain.
	if err := PruneQuestionDetails(dir, sockA, map[string]string{"%1": "n1"}); err != nil {
		t.Fatalf("PruneQuestionDetails: %v", err)
	}
	if _, ok := ReadQuestionDetail(dir, sockA, "%1"); !ok {
		t.Fatal("active %1 should remain after prune")
	}
	if _, ok := ReadQuestionDetail(dir, sockA, "%2"); ok {
		t.Fatal("closed %2 should be deleted after prune")
	}
	if _, ok := ReadQuestionDetail(dir, sockB, "%1"); !ok {
		t.Fatal("other socket %1 should not be pruned")
	}

	// Nonce mismatch on %1 should also delete %1.
	if err := PruneQuestionDetails(dir, sockA, map[string]string{"%1": "different-nonce"}); err != nil {
		t.Fatalf("PruneQuestionDetails mismatch: %v", err)
	}
	if _, ok := ReadQuestionDetail(dir, sockA, "%1"); ok {
		t.Fatal("mismatched nonce %1 should be deleted after prune")
	}
}

func TestPruneQuestionDetailsGracePeriod(t *testing.T) {
	dir := t.TempDir()
	sock := "/tmp/tmux-501/default"
	now := time.Now()

	fresh := QuestionDetail{
		Tool:          "Bash",
		Nonce:         "n-fresh",
		Command:       "echo fresh",
		CommandSHA256: "aaa",
		OpenedAt:      now.Add(-5 * time.Second).Unix(),
	}
	stale := QuestionDetail{
		Tool:          "Bash",
		Nonce:         "n-stale",
		Command:       "echo stale",
		CommandSHA256: "bbb",
		OpenedAt:      now.Add(-QuestionDetailPruneGrace - time.Second).Unix(),
	}

	if err := WriteQuestionDetail(dir, sock, "%10", fresh); err != nil {
		t.Fatalf("WriteQuestionDetail fresh: %v", err)
	}
	if err := WriteQuestionDetail(dir, sock, "%11", stale); err != nil {
		t.Fatalf("WriteQuestionDetail stale: %v", err)
	}

	// Prune with no active dialogs: fresh detail must survive the grace period, stale detail must be deleted.
	if err := PruneQuestionDetails(dir, sock, nil); err != nil {
		t.Fatalf("PruneQuestionDetails: %v", err)
	}
	if _, ok := ReadQuestionDetail(dir, sock, "%10"); !ok {
		t.Fatal("fresh detail within grace period should survive prune")
	}
	if _, ok := ReadQuestionDetail(dir, sock, "%11"); ok {
		t.Fatal("stale detail past grace period should be deleted by prune")
	}
}
