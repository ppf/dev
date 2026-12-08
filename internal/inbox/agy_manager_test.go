package inbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func extractInjectedText(t *testing.T, out string) string {
	t.Helper()
	if out == "" {
		return ""
	}
	var injected struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(out), &injected); err != nil {
		t.Fatalf("unmarshal injectSteps: %v (out=%q)", err, out)
	}
	if len(injected.InjectSteps) != 1 {
		t.Fatalf("expected 1 injectStep, got %d (out=%q)", len(injected.InjectSteps), out)
	}
	return injected.InjectSteps[0].SystemMessage.SystemMessage
}

func TestAgyManagerStartupRulesClaudeMDMemoryAndCompaction(t *testing.T) {
	base := t.TempDir()
	cfgRoot := filepath.Join(base, "xdg-cfg")
	stateRoot := filepath.Join(base, "xdg-state")
	sock := filepath.Join(base, "tmux-sock")
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	t.Setenv("XDG_STATE_HOME", stateRoot)

	mgrDir := filepath.Join(cfgRoot, "dev", "manager")
	if err := os.MkdirAll(mgrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Large CLAUDE.md (~12 KB) to prove full injection without truncation from the single source file.
	startSentinel := "START_SENTINEL_MANAGER_CLAUDE_MD"
	midSentinel := "MID_SENTINEL_MANAGER_CLAUDE_MD"
	endSentinel := "END_SENTINEL_MANAGER_CLAUDE_MD"
	claudeMD := startSentinel + "\n" + strings.Repeat("Rule line for parity testing.\n", 200) +
		midSentinel + "\n" + strings.Repeat("More manager policy text.\n", 200) + endSentinel + "\n"
	if err := os.WriteFile(filepath.Join(mgrDir, "CLAUDE.md"), []byte(claudeMD), 0o600); err != nil {
		t.Fatal(err)
	}

	memRoot := filepath.Join(cfgRoot, "dev", "memory")
	now := time.Now()
	if _, _, err := memory.SetTopic(memRoot, Manager, memory.Topic{
		ID:          "manager_pref",
		Description: "user prefers Polish replies",
		Body:        "Always answer in Polish.",
	}, now); err != nil {
		t.Fatal(err)
	}

	promptFile := filepath.Join(base, "manager-agy.md")
	if err := os.WriteFile(promptFile, []byte("MANAGER_PROMPT_BASE\nAGY_MANAGER_RULES"), 0o600); err != nil {
		t.Fatal(err)
	}

	initID := ""
	baseTmux := fakeMemoryTmux(sock, Manager, Manager, "coordinator", agent.Agy, &initID, nil, &promptFile)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{socket_path}" {
			return sock + "\n", nil
		}
		return baseTmux.Run(args...)
	})

	// Add an open to-do item, a note, and an unconsumed hand-on approval so compaction re-injects all of them.
	store, err := todo.ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(todo.Item{Text: "Check boss-dev release"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddNote(todo.Note{Kind: todo.NoteDecided, Text: "Keep Claude as default manager"}, now); err != nil {
		t.Fatal(err)
	}
	handoffs, err := OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	appr, err := handoffs.IssueApproval("boss-dev", "Ship item #763", 42, 1, "page", now)
	if err != nil {
		t.Fatal(err)
	}

	transcript := filepath.Join(base, "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. First PreInvocation injects managerPrompt + full CLAUDE.md + manager memory + list + notes.
	pre0, _ := json.Marshal(map[string]any{
		"hookEventName":  "PreInvocation",
		"invocationNum":  0,
		"conversationId": "conv-mgr-1",
		"transcriptPath": transcript,
		"lastUserInput":  "hi",
	})
	out, busy, err := AgyBossHook(c, "%1", pre0, nil)
	if err != nil || busy {
		t.Fatalf("PreInvocation #0: busy=%v err=%v", busy, err)
	}
	msg := extractInjectedText(t, out)
	for _, want := range []string{
		"MANAGER_PROMPT_BASE",
		"AGY_MANAGER_RULES",
		startSentinel,
		midSentinel,
		endSentinel,
		"manager_pref",
		"user prefers Polish replies",
		"Check boss-dev release",
		"Keep Claude as default manager",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("initial PreInvocation missing %q", want)
		}
	}
	if initID != "conv-mgr-1" {
		t.Fatalf("initID = %q, want conv-mgr-1", initID)
	}

	// 2. Second PreInvocation without compaction returns nothing.
	pre1, _ := json.Marshal(map[string]any{
		"hookEventName":  "PreInvocation",
		"invocationNum":  1,
		"conversationId": "conv-mgr-1",
		"transcriptPath": transcript,
		"lastUserInput":  "hi",
	})
	if out1, busy1, err1 := AgyBossHook(c, "%1", pre1, nil); err1 != nil || busy1 || out1 != "" {
		t.Fatalf("PreInvocation #1 = %q, %v, %v; want empty", out1, busy1, err1)
	}

	// 3. After agy compaction (CHECKPOINT step), next PreInvocation re-injects rules, CLAUDE.md, memory, list, notes, and owed approval.
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":5,"source":"SYSTEM","type":"CHECKPOINT","content":"# Compacted"}` + "\n")
	_ = f.Close()

	preCompact, _ := json.Marshal(map[string]any{
		"hookEventName":  "PreInvocation",
		"invocationNum":  0,
		"conversationId": "conv-mgr-1",
		"transcriptPath": transcript,
		"lastUserInput":  "continue",
	})
	outC, busyC, errC := AgyBossHook(c, "%1", preCompact, nil)
	if errC != nil || busyC {
		t.Fatalf("post-compaction PreInvocation: busy=%v err=%v", busyC, errC)
	}
	msgC := extractInjectedText(t, outC)
	for _, want := range []string{
		"MANAGER_PROMPT_BASE",
		startSentinel,
		endSentinel,
		"manager_pref",
		"Check boss-dev release",
		"Keep Claude as default manager",
		owedHead,
		appr.ID,
	} {
		if !strings.Contains(msgC, want) {
			t.Errorf("post-compaction PreInvocation missing %q", want)
		}
	}
	if initID != "conv-mgr-1 1" {
		t.Fatalf("initID after compaction = %q, want %q", initID, "conv-mgr-1 1")
	}

	// 4. Subsequent PreInvocation at same compaction count does not repeat.
	if out2, busy2, err2 := AgyBossHook(c, "%1", pre1, nil); err2 != nil || busy2 || out2 != "" {
		t.Fatalf("post-compaction follow-up = %q, %v, %v; want empty", out2, busy2, err2)
	}

	// 5. Stop continues cleanly when a "you answered" note arrives in manager's inbox.
	box, err := Open(sock, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	if added, err := box.Add(Note{Kind: Answered, Text: "#42 Hand it on [approval:" + appr.ID + " target:boss-dev]", Key: "ans-42"}, now); err != nil || !added {
		t.Fatalf("box.Add: added=%v err=%v", added, err)
	}
	stopEv := `{"hookEventName":"Stop","conversationId":"conv-mgr-1","terminationReason":"NO_TOOL_CALL"}`
	stopOut, stopBusy, stopErr := AgyBossHook(c, "%1", []byte(stopEv), nil)
	if stopErr != nil || !stopBusy || !strings.Contains(stopOut, appr.ID) {
		t.Fatalf("Stop continue = %q, busy=%v, err=%v; want busy=true with approval id", stopOut, stopBusy, stopErr)
	}
}

func TestReadManagerClaudeMDSkipsSymlinkDuplicateOnStartup(t *testing.T) {
	cfgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	mgrDir := filepath.Join(cfgRoot, "dev", "manager")
	if err := os.MkdirAll(mgrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(mgrDir, "CLAUDE.md")
	if err := os.WriteFile(claudePath, []byte("SINGLE_SOURCE_RULE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(claudePath, filepath.Join(mgrDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if got, err := readManagerClaudeMD(false); err != nil || got != "" {
		t.Fatalf("startup with symlinked AGENTS.md = %q, %v; want empty", got, err)
	}
	if got, err := readManagerClaudeMD(true); err != nil || !strings.Contains(got, "SINGLE_SOURCE_RULE") {
		t.Fatalf("compaction with symlinked AGENTS.md = %q, %v; want SINGLE_SOURCE_RULE", got, err)
	}
}

func TestIsAgyManagerPane(t *testing.T) {
	for _, tt := range []struct {
		name, reply string
		want        bool
	}{
		{"agy manager by @dev_boss_agent", "manager\tagy\tzsh\n", true},
		{"agy manager by command", "manager\t\tagy\n", true},
		{"claude manager", "manager\t\tclaude\n", false},
		{"agy project boss", "boss-dev\tagy\tagy\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(agent.MarkerEnv, "")
			c := tmux.NewFake(func(args []string) (string, error) {
				return tt.reply, nil
			})
			if got := IsAgyManagerPane(c, "%1"); got != tt.want {
				t.Errorf("IsAgyManagerPane = %v, want %v", got, tt.want)
			}
		})
	}
}
