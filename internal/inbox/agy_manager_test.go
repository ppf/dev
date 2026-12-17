package inbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

func TestReadManagerClaudeMDPreservesOriginalBytes(t *testing.T) {
	cfgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	mgrDir := filepath.Join(cfgRoot, "dev", "manager")
	if err := os.MkdirAll(mgrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(mgrDir, "CLAUDE.md")
	// Blank / whitespace-only file is skipped.
	if err := os.WriteFile(claudePath, []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readManagerClaudeMD(false); err != nil || got != "" {
		t.Fatalf("blank CLAUDE.md = %q, %v; want empty", got, err)
	}
	// Leading indentation and trailing whitespace are preserved verbatim.
	original := "    indented markdown block\n\tsecond line\ntrailing newline and spaces  \n"
	if err := os.WriteFile(claudePath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "[dev] Manager rules from " + claudePath + ":\n" + original
	for _, compacted := range []bool{false, true} {
		got, err := readManagerClaudeMD(compacted)
		if err != nil {
			t.Fatalf("compacted=%v: %v", compacted, err)
		}
		if got != want {
			t.Errorf("compacted=%v: got %q, want %q", compacted, got, want)
		}
	}
}

func TestManagerSwitchCarriesQueuedInboxNotes(t *testing.T) {
	now := time.Unix(1700000500, 0)

	newManagerTmux := func(sock, paneID, sessID, created, bossAgent, cmdName, promptFile string, initID *string) *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			if len(args) >= 4 && args[0] == "set-option" && args[len(args)-2] == OptAgyInit {
				if initID != nil {
					*initID = args[len(args)-1]
				}
				return "", nil
			}
			vInit := ""
			if initID != nil {
				vInit = *initID
			}
			vals := map[string]string{
				"#{pane_id}":              paneID,
				"#{window_index}":         "1",
				"#{session_id}":           sessID,
				"#{session_created}":      created,
				"#{session_name}":         Manager,
				"#{@dev_herd}":            "1",
				"#{@dev_boss_pane}":       "coordinator",
				"#{@dev_boss_agent}":      bossAgent,
				"#{pane_current_command}": cmdName,
				"#{pane_current_path}":    "/tmp",
				"#{pane_title}":           "t",
				"#{@agent_state}":         "idle",
				"#{@agent_cmd}":           cmdName,
				"#{@dev_agy_prompt}":      promptFile,
				"#{@dev_agy_init}":        vInit,
				"#{socket_path}":          sock,
			}
			expand := func(fmtStr string) string {
				sep := tmux.Sep
				if !strings.Contains(fmtStr, sep) && strings.Contains(fmtStr, "\t") {
					sep = "\t"
				}
				fields := strings.Split(strings.TrimSuffix(fmtStr, sep), sep)
				out := make([]string, len(fields))
				for i, f := range fields {
					out[i] = vals[f]
				}
				res := strings.Join(out, sep)
				if strings.HasSuffix(fmtStr, sep) {
					res += sep
				}
				return res + "\n"
			}
			switch args[0] {
			case "display-message":
				return expand(args[len(args)-1]), nil
			case "list-panes":
				if strings.Contains(args[len(args)-1], "version") {
					return "", nil
				}
				return expand(args[len(args)-1]), nil
			case "show-option":
				return "", nil
			}
			return "", nil
		})
	}

	t.Run("Claude to agy via BossClosing preserves notes and scopes provenance", func(t *testing.T) {
		cfgRoot := t.TempDir()
		stateRoot := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgRoot)
		t.Setenv("XDG_STATE_HOME", stateRoot)
		sock := "/tmp/tmux-test/carry-c2a"
		promptFile := filepath.Join(t.TempDir(), "manager.prompt")
		if err := os.WriteFile(promptFile, []byte("MANAGER_BASE"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Old Claude manager ($1-100) has a queued card answer, an unacknowledged in-flight note,
		// and session-scoped prompt/pick/go-spent state.
		oldBox, err := Open(sock, "$1-100")
		if err != nil {
			t.Fatal(err)
		}
		if err := oldBox.Arrived("ship it", now); err != nil {
			t.Fatal(err)
		}
		if err := oldBox.Picked([]agent.Pick{{Question: "Hand on to boss-dev?", Answer: "Hand it on"}}, now); err != nil {
			t.Fatal(err)
		}
		if err := oldBox.ClaimGo(Go{UUID: "go-old-1", Text: "ship it"}); err != nil {
			t.Fatal(err)
		}
		if _, err := oldBox.Add(Note{Kind: Message, Text: "boss-dev: in-flight before close", Key: "m-inflight"}, now); err != nil {
			t.Fatal(err)
		}
		if bt, _, err := oldBox.TakeForSend(now.Add(collectWindow), false); err != nil || len(bt.Notes) != 1 {
			t.Fatalf("TakeForSend = %+v, %v; want 1 in-flight note", bt.Notes, err)
		}
		if _, err := oldBox.Add(Answer(1, "Ship v1?", "Yes"), now); err != nil {
			t.Fatal(err)
		}

		// 2. Normal close via BossClosing carries undelivered notes to the pending queue.
		oldC := newManagerTmux(sock, "%1", "$1", "100", "", "claude", "", nil)
		undo, err := BossClosing(oldC, Manager, 100)
		if err != nil || undo == nil {
			t.Fatalf("BossClosing(manager): undo=%v err=%v", undo != nil, err)
		}

		// Old box keeps prompt provenance & spent-pick state, but undelivered notes were moved out.
		oldState, err := oldBox.locked()
		if err != nil {
			t.Fatal(err)
		}
		if len(oldState.Notes) != 0 || oldState.InFlight != nil {
			t.Fatalf("old box still holds undelivered notes: notes=%d inflight=%v", len(oldState.Notes), oldState.InFlight)
		}
		if oldState.Prompt == nil || oldState.Pick == nil || !slices.Contains(oldState.GoSpent, "go-old-1") {
			t.Fatalf("old box lost session-scoped provenance: prompt=%v pick=%v goSpent=%v", oldState.Prompt, oldState.Pick, oldState.GoSpent)
		}

		// 3. While manager is closed, another card is answered into the pending queue.
		if err := AddPendingNote(sock, Manager, Answer(2, "Deploy now?", "No")); err != nil {
			t.Fatal(err)
		}

		// 4. Replacement agy manager ($2-200) runs PreInvocation #0 and receives ALL carried + closed notes in order.
		var initID string
		newC := newManagerTmux(sock, "%2", "$2", "200", agent.Agy, agent.Agy, promptFile, &initID)
		ev := []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-new-agy","lastUserInput":"hi"}`)
		out, busy, err := AgyBossHook(newC, "%2", ev, nil)
		if err != nil || busy {
			t.Fatalf("replacement agy PreInvocation: busy=%v err=%v", busy, err)
		}
		msg := extractInjectedText(t, out)
		idxFlight := strings.Index(msg, "in-flight before close")
		idx1 := strings.Index(msg, `you answered #1 "Ship v1?": Yes`)
		idx2 := strings.Index(msg, `you answered #2 "Deploy now?": No`)
		if idxFlight < 0 || idx1 < 0 || idx2 < 0 || !(idxFlight < idx1 && idx1 < idx2) {
			t.Fatalf("replacement agy missed or reordered carried notes (flight=%d #1=%d #2=%d):\n%s", idxFlight, idx1, idx2, msg)
		}

		// Replacement box must not inherit the old session's pick or go-spent provenance.
		newBox, err := Open(sock, "$2-200")
		if err != nil {
			t.Fatal(err)
		}
		newState, err := newBox.locked()
		if err != nil {
			t.Fatal(err)
		}
		if newState.Pick != nil || len(newState.GoSpent) != 0 {
			t.Fatalf("replacement box leaked old session provenance: pick=%v goSpent=%v", newState.Pick, newState.GoSpent)
		}
	})

	t.Run("agy to Claude via BossClosing preserves notes", func(t *testing.T) {
		cfgRoot := t.TempDir()
		stateRoot := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgRoot)
		t.Setenv("XDG_STATE_HOME", stateRoot)
		sock := "/tmp/tmux-test/carry-a2c"

		oldBox, err := Open(sock, "$3-300")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := oldBox.Add(Answer(10, "Approve agy card?", "Yes"), now); err != nil {
			t.Fatal(err)
		}
		oldC := newManagerTmux(sock, "%3", "$3", "300", agent.Agy, agent.Agy, "", nil)
		if _, err := BossClosing(oldC, Manager, 300); err != nil {
			t.Fatalf("BossClosing(agy manager): %v", err)
		}
		if err := AddPendingNote(sock, Manager, Answer(11, "Closed card?", "Later")); err != nil {
			t.Fatal(err)
		}

		// Replacement Claude manager ($4-400) drains both notes on UserPromptSubmit.
		newC := newManagerTmux(sock, "%4", "$4", "400", "", "claude", "", nil)
		out, _, err := BossHook(newC, "%4", []byte(`{"hook_event_name":"UserPromptSubmit","session_id":"c-new","prompt":"hello"}`), nil)
		if err != nil {
			t.Fatalf("replacement Claude Hook: %v", err)
		}
		ctx := extractStartContext(out)
		idx10 := strings.Index(ctx, `you answered #10 "Approve agy card?": Yes`)
		idx11 := strings.Index(ctx, `you answered #11 "Closed card?": Later`)
		if idx10 < 0 || idx11 < 0 || idx10 >= idx11 {
			t.Fatalf("replacement Claude missed or reordered carried notes (#10=%d #11=%d):\n%s", idx10, idx11, ctx)
		}
	})

	t.Run("ungraceful close without BossClosing still carries prior manager notes", func(t *testing.T) {
		cfgRoot := t.TempDir()
		stateRoot := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgRoot)
		t.Setenv("XDG_STATE_HOME", stateRoot)
		sock := "/tmp/tmux-test/carry-raw-kill"
		promptFile := filepath.Join(t.TempDir(), "manager.prompt")
		if err := os.WriteFile(promptFile, []byte("MANAGER_BASE"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Live old manager ($5-500) receives a note via Self/v.boss(), then dies without BossClosing.
		oldC := newManagerTmux(sock, "%5", "$5", "500", "", "claude", "", nil)
		oldBoss, ok, err := Self(oldC, "%5")
		if err != nil || !ok {
			t.Fatalf("Self(old): ok=%v err=%v", ok, err)
		}
		if _, err := oldBoss.Box.Add(Answer(20, "Pre-kill card?", "Yes"), now); err != nil {
			t.Fatal(err)
		}
		if err := AddPendingNote(sock, Manager, Answer(21, "While-dead card?", "Yes")); err != nil {
			t.Fatal(err)
		}

		var initID string
		newC := newManagerTmux(sock, "%6", "$6", "600", agent.Agy, agent.Agy, promptFile, &initID)
		ev := []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-after-kill","lastUserInput":"hi"}`)
		out, _, err := AgyBossHook(newC, "%6", ev, nil)
		if err != nil {
			t.Fatalf("AgyBossHook after raw kill: %v", err)
		}
		msg := extractInjectedText(t, out)
		idx20 := strings.Index(msg, `you answered #20 "Pre-kill card?": Yes`)
		idx21 := strings.Index(msg, `you answered #21 "While-dead card?": Yes`)
		if idx20 < 0 || idx21 < 0 || idx20 >= idx21 {
			t.Fatalf("raw kill missed or reordered notes (#20=%d #21=%d):\n%s", idx20, idx21, msg)
		}
	})

	t.Run("BossClosing undo restores notes if kill fails", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/tmux-test/carry-undo"
		box, err := Open(sock, "$7-700")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := box.Add(Answer(30, "Undo card?", "Yes"), now); err != nil {
			t.Fatal(err)
		}
		c := newManagerTmux(sock, "%7", "$7", "700", "", "claude", "", nil)
		undo, err := BossClosing(c, Manager, 700)
		if err != nil || undo == nil {
			t.Fatalf("BossClosing: undo=%v err=%v", undo != nil, err)
		}
		if err := undo(); err != nil {
			t.Fatalf("undo: %v", err)
		}
		// Pending queue is empty again, and the note is back in box.
		var pending []Note
		if err := DrainPending(sock, Manager, func(ns []Note) error { pending = ns; return nil }); err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("pending after undo = %v, want empty", pending)
		}
		bt, err := box.Take()
		if err != nil || len(bt.Notes) != 1 || !strings.Contains(bt.Notes[0].String(), "#30") {
			t.Fatalf("box after undo = %+v (%v), want #30 restored", bt.Notes, err)
		}
	})

	t.Run("agyBossStop drains pending queue", func(t *testing.T) {
		cfgRoot := t.TempDir()
		stateRoot := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgRoot)
		t.Setenv("XDG_STATE_HOME", stateRoot)
		sock := "/tmp/tmux-test/carry-stop"
		if err := AddPendingNote(sock, Manager, Answer(40, "Late pending?", "Yes")); err != nil {
			t.Fatal(err)
		}
		c := newManagerTmux(sock, "%8", "$8", "800", agent.Agy, agent.Agy, "", nil)
		out, busy, err := AgyBossHook(c, "%8", []byte(`{"hookEventName":"Stop","conversationId":"conv-stop","terminationReason":"NO_TOOL_CALL"}`), nil)
		if err != nil || !busy || !strings.Contains(out, "#40") {
			t.Fatalf("Stop pending drain = %q, busy=%v, err=%v; want busy=true with #40", out, busy, err)
		}
	})

	t.Run("closing agy Stop cannot reclaim notes carried for replacement", func(t *testing.T) {
		cfgRoot := t.TempDir()
		stateRoot := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfgRoot)
		t.Setenv("XDG_STATE_HOME", stateRoot)
		sock := "/tmp/tmux-test/carry-stop-race"
		promptFile := filepath.Join(t.TempDir(), "manager.prompt")
		if err := os.WriteFile(promptFile, []byte("MANAGER_BASE"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Old agy manager ($9-900) has an undelivered card answer; BossClosing runs before tmux kills it.
		oldBox, err := Open(sock, "$9-900")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := oldBox.Add(Answer(50, "Approve race card?", "Yes"), now); err != nil {
			t.Fatal(err)
		}
		var oldInit = "conv-old-agy"
		oldC := newManagerTmux(sock, "%9", "$9", "900", agent.Agy, agent.Agy, promptFile, &oldInit)
		if _, err := BossClosing(oldC, Manager, 900); err != nil {
			t.Fatalf("BossClosing: %v", err)
		}

		// 2. Old agy manager's Stop (and PreInvocation) fires during the gap before tmux kill-session.
		stopOut, stopBusy, stopErr := AgyBossHook(oldC, "%9", []byte(`{"hookEventName":"Stop","conversationId":"conv-old-agy","terminationReason":"NO_TOOL_CALL"}`), nil)
		if stopErr != nil || stopBusy || stopOut != "" {
			t.Fatalf("closing agy Stop reclaimed carried note: out=%q busy=%v err=%v", stopOut, stopBusy, stopErr)
		}
		preOut, preBusy, preErr := AgyBossHook(oldC, "%9", []byte(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"conv-old-agy","lastUserInput":"hi"}`), nil)
		if preErr != nil || preBusy || preOut != "" {
			t.Fatalf("closing agy PreInvocation reclaimed carried note: out=%q busy=%v err=%v", preOut, preBusy, preErr)
		}

		// 3. Replacement manager ($10-1000) starts and receives #50 intact.
		var newInit string
		newC := newManagerTmux(sock, "%10", "$10", "1000", agent.Agy, agent.Agy, promptFile, &newInit)
		out, _, err := AgyBossHook(newC, "%10", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-new-agy","lastUserInput":"hi"}`), nil)
		if err != nil {
			t.Fatalf("replacement agy PreInvocation: %v", err)
		}
		if msg := extractInjectedText(t, out); !strings.Contains(msg, `you answered #50 "Approve race card?": Yes`) {
			t.Fatalf("replacement agy missed #50 after closing Stop race:\n%s", msg)
		}
	})

	t.Run("migrated UserOn note keeps semantic doingKey for stale withdrawal", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		sock := "/tmp/tmux-test/carry-doing-key"

		oldBox, err := Open(sock, "$11-1100")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := oldBox.Add(UserDoing("boss-dev", 7, "Ship fix", "on it", false, false), now); err != nil {
			t.Fatal(err)
		}
		oldC := newManagerTmux(sock, "%11", "$11", "1100", "", "claude", "", nil)
		if _, err := BossClosing(oldC, Manager, 1100); err != nil {
			t.Fatalf("BossClosing: %v", err)
		}

		newBox, err := Open(sock, "$12-1200")
		if err != nil {
			t.Fatal(err)
		}
		if err := newBox.drainPending(sock, Manager, now); err != nil {
			t.Fatalf("newBox.drainPending: %v", err)
		}
		st, err := newBox.locked()
		if err != nil || len(st.Notes) != 1 {
			t.Fatalf("migrated notes = %+v (%v), want 1", st.Notes, err)
		}
		if boss, id, ok := doingKey(st.Notes[0]); !ok || boss != "boss-dev" || id != 7 {
			t.Fatalf("doingKey(%q) = (%q, %d, %v), want (boss-dev, 7, true)", st.Notes[0].Key, boss, id, ok)
		}
		lookups := 0
		if err := newBox.WithdrawTicked(func(boss string, id int) (bool, bool, error) {
			lookups++
			if boss != "boss-dev" || id != 7 {
				t.Errorf("unexpected lookup (%q, %d)", boss, id)
			}
			return false, false, nil // item closed
		}); err != nil {
			t.Fatalf("WithdrawTicked: %v", err)
		}
		if lookups != 1 {
			t.Fatalf("WithdrawTicked lookups = %d, want 1", lookups)
		}
		bt, err := newBox.Take()
		if err != nil || len(bt.Notes) != 0 {
			t.Fatalf("stale migrated UserOn note survived WithdrawTicked: %+v (%v)", bt.Notes, err)
		}
	})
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
