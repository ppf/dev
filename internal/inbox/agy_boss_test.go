package inbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestAgyBossHook(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	sock := filepath.Join(dir, "tmux-sock")
	promptFile := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptFile, []byte("Boss rules line."), 0o600); err != nil {
		t.Fatal(err)
	}

	initID := ""
	c := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && strings.Contains(joined, OptAgyInit):
			return initID + "\t" + promptFile + "\n", nil
		case args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == OptAgyInit:
			initID = args[len(args)-1]
			return "", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_pane"):
			return "coordinator\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", "boss-app", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "session_id"):
			return tmux.FormatRow(sock, "boss-app", "1", "$1", "100"), nil
		case args[0] == "list-panes":
			return tmux.FormatRow("boss-app", "1", "%1", dir, "t", "agy", "idle", "agy", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
			return "\t\n", nil
		case args[0] == "show-option" && strings.Contains(joined, "@agent_ended_session"):
			return "", nil
		case args[0] == "show-option" && strings.Contains(joined, "@dev_boss_todo"):
			return "", nil
		case args[0] == "set-option":
			return "", nil
		default:
			return "", nil
		}
	})

	box, err := Open(sock, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	if added, err := box.Add(Note{Worker: "app-w1", Kind: Finished, Text: "done first", Key: "k1"}, time.Now()); err != nil || !added {
		t.Fatalf("box.Add: added=%v err=%v", added, err)
	}

	// Non-PreInvocation/Stop events return empty output cleanly.
	if out, busy, err := AgyBossHook(c, "%1", []byte(`{"hookEventName":"PreToolUse"}`), nil); err != nil || busy || out != "" {
		t.Fatalf("PreToolUse = %q, %v, %v", out, busy, err)
	}

	// First PreInvocation injects rules + initial inbox note and marks @dev_agy_init.
	pre0 := `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-1","lastUserInput":"start"}`
	out, busy, err := AgyBossHook(c, "%1", []byte(pre0), nil)
	if err != nil || busy {
		t.Fatalf("PreInvocation #0 = %q, %v, %v", out, busy, err)
	}
	var injected struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(out), &injected); err != nil || len(injected.InjectSteps) != 1 {
		t.Fatalf("unmarshal injectSteps: %v, out=%q", err, out)
	}
	msg := injected.InjectSteps[0].SystemMessage.SystemMessage
	if !strings.Contains(msg, "Boss rules line.") || !strings.Contains(msg, "app-w1 finished: done first") {
		t.Fatalf("unexpected injected message: %q", msg)
	}
	if initID != "conv-1" {
		t.Fatalf("initID = %q, want conv-1", initID)
	}

	// Subsequent PreInvocation with empty inbox returns nothing (does not repeat prompt or notes).
	pre1 := `{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"conv-1","lastUserInput":"start"}`
	if out, busy, err := AgyBossHook(c, "%1", []byte(pre1), nil); err != nil || busy || out != "" {
		t.Fatalf("PreInvocation #1 empty = %q, %v, %v", out, busy, err)
	}

	// Stop with an awake inbox note continues cleanly (ignoring continuationActive:false).
	if added, err := box.Add(Note{Worker: "app-w2", Kind: Finished, Text: "done second", Key: "k2"}, time.Now()); err != nil || !added {
		t.Fatalf("box.Add: added=%v err=%v", added, err)
	}
	stopEv := `{"hookEventName":"Stop","conversationId":"conv-1","continuationActive":false,"terminationReason":"NO_TOOL_CALL"}`
	out, busy, err = AgyBossHook(c, "%1", []byte(stopEv), nil)
	if err != nil || !busy {
		t.Fatalf("Stop continue = %q, %v, %v; want busy=true", out, busy, err)
	}
	var cont struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(out), &cont); err != nil || cont.Decision != "continue" || !strings.Contains(cont.Reason, "app-w2 finished: done second") {
		t.Fatalf("unexpected Stop continue: %q (%v)", out, err)
	}

	// Next Stop with drained inbox returns empty stdout and busy=false.
	if out, busy, err := AgyBossHook(c, "%1", []byte(stopEv), nil); err != nil || busy || out != "" {
		t.Fatalf("Stop drained = %q, %v, %v", out, busy, err)
	}

	// Aborted Stop never continues even when awake notes exist.
	if added, err := box.Add(Note{Worker: "app-w3", Kind: Finished, Text: "queued", Key: "k3"}, time.Now()); err != nil || !added {
		t.Fatalf("box.Add: added=%v err=%v", added, err)
	}
	canceled := `{"hookEventName":"Stop","conversationId":"conv-1","terminationReason":"USER_CANCELED"}`
	if out, busy, err := AgyBossHook(c, "%1", []byte(canceled), nil); err != nil || busy || out != "" {
		t.Fatalf("Stop canceled = %q, %v, %v", out, busy, err)
	}

	// Missing rules file leaves @dev_agy_init unset so a subsequent PreInvocation can retry injecting rules.
	if err := os.Remove(promptFile); err != nil {
		t.Fatal(err)
	}
	initID = ""
	if _, _, err := AgyBossHook(c, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-retry","lastUserInput":"hi"}`), nil); err == nil {
		t.Fatal("expected error reading missing promptFile")
	}
	if initID != "" {
		t.Fatalf("initID updated to %q despite prompt read error, want empty", initID)
	}

	// Restored session marked "resumed:<id>" skips re-sending boss rules.
	initID = "resumed:conv-restored"
	out, _, err = AgyBossHook(c, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-restored","lastUserInput":"hi"}`), nil)
	if err != nil {
		t.Fatalf("resumed PreInvocation err: %v", err)
	}
	if strings.Contains(out, "Boss rules line.") {
		t.Fatalf("resumed session unexpectedly re-sent full rules: %q", out)
	}
	if initID != "conv-restored" {
		t.Fatalf("initID = %q, want conv-restored", initID)
	}
}

func TestAgyManagerClearAndAskHooks(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	sock := filepath.Join(dir, "tmux-sock")
	promptFile := filepath.Join(dir, "manager-agy.md")
	if err := os.WriteFile(promptFile, []byte("Manager agy rules."), 0o600); err != nil {
		t.Fatal(err)
	}
	handoffPath := filepath.Join(dir, "handoff.md")
	initID := "conv-old"
	endedID := ""
	endedTr := ""
	handoffHold := ClearValue("conv-old", handoffPath, time.Now().Add(time.Hour))

	c := tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		switch {
		case args[0] == "display-message" && strings.Contains(joined, OptAgyInit):
			return initID + "\t" + promptFile + "\t/tmp/conv-old.jsonl\n", nil
		case args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == OptAgyInit:
			initID = args[len(args)-1]
			return "", nil
		case args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == "@agent_ended_session":
			endedID = args[len(args)-1]
			return "", nil
		case args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == "@agent_ended_transcript":
			endedTr = args[len(args)-1]
			return "", nil
		case args[0] == "display-message" && strings.Contains(joined, OptHandoff):
			return handoffHold + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@agent_ended_session"):
			return endedID + "\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_pane"):
			return "coordinator\n", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", Manager, "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "session_id"):
			return tmux.FormatRow(sock, Manager, "1", "$1", "100"), nil
		case args[0] == "list-panes":
			return tmux.FormatRow(Manager, "1", "%1", dir, "t", "agy", "idle", "agy", "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
			return "\t\n", nil
		default:
			return "", nil
		}
	})

	box, err := Open(sock, "$1-100")
	if err != nil {
		t.Fatal(err)
	}
	if err := box.SetAsking([]Asking{{Boss: "boss-app", ID: 1, Text: "Deploy?", At: time.Now().Unix()}}); err != nil {
		t.Fatal(err)
	}
	if err := box.Arrived("old prompt", time.Now()); err != nil {
		t.Fatal(err)
	}

	// PostToolUse of ask_question on Manager clears asking marks without stdout.
	out, busy, err := AgyBossHook(c, "%1", []byte(`{"hookEventName":"PostToolUse","toolCall":{"name":"ask_question"},"conversationId":"conv-old"}`), nil)
	if err != nil || busy || out != "" {
		t.Fatalf("PostToolUse(ask_question) = %q, %v, %v", out, busy, err)
	}
	if asking, err := box.Asking(time.Now()); err != nil || len(asking) != 0 {
		t.Fatalf("Asking after PostToolUse = %+v, %v; want empty", asking, err)
	}

	// New conversationId after /clear records @agent_ended_session=conv-old, forgets prompt, and injects handoff.
	preNew := `{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-new","lastUserInput":"proof"}`
	out, busy, err = AgyBossHook(c, "%1", []byte(preNew), nil)
	if err != nil || busy {
		t.Fatalf("PreInvocation after clear = %q, %v, %v", out, busy, err)
	}
	if endedID != "conv-old" {
		t.Fatalf("endedID = %q, want conv-old", endedID)
	}
	if endedTr != "/tmp/conv-old.jsonl" {
		t.Fatalf("endedTr = %q, want /tmp/conv-old.jsonl", endedTr)
	}
	if initID != "conv-new" {
		t.Fatalf("initID = %q, want conv-new", initID)
	}
	if p, err := box.UserPrompt(); err != nil || p == nil || p.Text != "proof" {
		t.Fatalf("UserPrompt after clear = %+v, %v; want Text=proof (old prompt forgotten)", p, err)
	}
	if !strings.Contains(out, "Manager agy rules.") || !strings.Contains(out, "Your handoff from before this /clear: "+handoffPath) {
		t.Fatalf("PreInvocation after clear missing rules or handoff: %q", out)
	}
}
