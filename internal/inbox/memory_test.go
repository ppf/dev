package inbox

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

func setupMemoryHookEnv(t *testing.T, shareMemory, linkClaude bool) (cfgRoot, projDir, claudeDir, sock string) {
	t.Helper()
	base := t.TempDir()
	cfgRoot = filepath.Join(base, "xdg-cfg")
	stateRoot := filepath.Join(base, "xdg-state")
	claudeDir = filepath.Join(base, "claude")
	projDir = filepath.Join(base, "proj-app")
	sock = filepath.Join(base, "tmux-sock")
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	t.Setenv("XDG_STATE_HOME", stateRoot)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	for _, d := range []string{filepath.Join(cfgRoot, "dev"), projDir, filepath.Join(claudeDir, "projects")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	toml := fmt.Sprintf("[[project]]\nname = \"app\"\npath = %q\nshare_memory = %t\n", projDir, shareMemory)
	if err := os.WriteFile(filepath.Join(cfgRoot, "dev", "projects.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	memRoot := filepath.Join(cfgRoot, "dev", "memory")
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if _, _, err := memory.SetTopic(memRoot, "app", memory.Topic{
		ID:          "shared_note",
		Description: "shared architecture note",
		Body:        "cross-model fact",
	}, now); err != nil {
		t.Fatal(err)
	}
	if linkClaude {
		slugDir := filepath.Join(claudeDir, "projects", memory.ClaudeSlug(projDir))
		if err := os.MkdirAll(slugDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(memRoot, "app"), filepath.Join(slugDir, "memory")); err != nil {
			t.Fatal(err)
		}
	}
	return cfgRoot, projDir, claudeDir, sock
}

func fakeMemoryTmux(sock, sessionName, project, role, bossAgent string, initID, memInitID, promptPath *string) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		joined := strings.Join(args, " ")
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == "#{@dev_boss_agent}":
			return bossAgent + "\n", nil
		case args[0] == "display-message" && last == "#{session_name}\t#{@project}":
			return sessionName + "\t" + project + "\n", nil
		case args[0] == "display-message" && last == "#{@dev_boss_pane}":
			return role + "\n", nil
		case args[0] == "display-message" && last == "#{session_name}":
			return sessionName + "\n", nil
		case args[0] == "display-message" && strings.Contains(last, OptAgyInit):
			iv := ""
			if initID != nil {
				iv = *initID
			}
			pv := ""
			if promptPath != nil {
				pv = *promptPath
			}
			return iv + "\t" + pv + "\n", nil
		case args[0] == "display-message" && last == "#{"+OptAgyMemInit+"}":
			mv := ""
			if memInitID != nil {
				mv = *memInitID
			}
			return mv + "\n", nil
		case args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == OptAgyInit && initID != nil:
			*initID = last
			return "", nil
		case args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == OptAgyMemInit && memInitID != nil:
			*memInitID = last
			return "", nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", sessionName, "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(joined, "session_id"):
			return tmux.FormatRow(sock, sessionName, "1", "$1", "100"), nil
		case args[0] == "display-message" && strings.Contains(joined, "@dev_clear_id"):
			return "\t\n", nil
		case args[0] == "show-option" && strings.Contains(joined, "@agent_ended_session"):
			return "", nil
		case args[0] == "show-option" && strings.Contains(joined, "@dev_boss_todo"):
			return "", nil
		case args[0] == "list-panes" && strings.Contains(last, "version"):
			return "", nil
		case args[0] == "list-panes":
			return tmux.FormatRow(sessionName, "1", "%1", "/tmp", "t", bossAgent, "idle", bossAgent, "", "", "", "$1", "", "1", "", "", "", "", "", "", "", "", "", "", "", "", ""), nil
		default:
			return "", nil
		}
	})
}

func TestHookMemoryMatrix(t *testing.T) {
	// 1. Codex & agy privacy gate (share_memory = false blocks injection; share_memory = true enables it)
	for _, share := range []bool{false, true} {
		_, _, _, sock := setupMemoryHookEnv(t, share, false)
		cCodexBoss := fakeMemoryTmux(sock, "boss-app", "app", "coordinator", agent.Codex, nil, nil, nil)
		for _, source := range []string{"startup", "clear", "compact", "resume"} {
			out, _, err := BossHook(cCodexBoss, "%1", []byte(`{"hook_event_name":"SessionStart","source":"`+source+`"}`), noHint)
			if err != nil {
				t.Fatalf("Codex boss %s (share=%v) err = %v", source, share, err)
			}
			wantInject := share && source != "resume"
			if got := strings.Contains(out, "shared architecture note"); got != wantInject {
				t.Errorf("Codex boss %s (share=%v) inject=%v, want %v (out=%q)", source, share, got, wantInject, out)
			}
			if wantInject {
				var parsed map[string]any
				if jerr := json.Unmarshal([]byte(out), &parsed); jerr != nil {
					t.Errorf("Codex boss invalid JSON (B4 empty list): %v\n%s", jerr, out)
				}
			}
		}

		cCodexWorker := fakeMemoryTmux(sock, "app-w1", "app", "", agent.Codex, nil, nil, nil)
		wOut := WorkerMemoryContext(cCodexWorker, "%2", agent.Codex)
		if got := strings.Contains(wOut, "shared architecture note"); got != share {
			t.Errorf("Codex worker (share=%v) inject=%v, want %v", share, got, share)
		}

		// agy boss on conversation change (even when initID was prior conv -> source="resume" inside AgyBossHook, B3!)
		priorConv := "conv-0"
		promptFile := filepath.Join(t.TempDir(), "boss-agy.md")
		_ = os.WriteFile(promptFile, []byte("agy boss rules"), 0o600)
		cAgyBoss := fakeMemoryTmux(sock, "boss-app", "app", "coordinator", agent.Agy, &priorConv, nil, &promptFile)
		agyOut, _, err := AgyBossHook(cAgyBoss, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-1","lastUserInput":"go"}`), nil)
		if err != nil {
			t.Fatalf("AgyBossHook err = %v", err)
		}
		if got := strings.Contains(agyOut, "shared architecture note"); got != share {
			t.Errorf("Agy boss (share=%v) inject=%v, want %v (out=%q)", share, got, share, agyOut)
		}

		// agy worker hook: injects once per conversationId, skips empty/PreToolUse/repeat/coordinator (B7)
		memConv := ""
		cAgyWorker := fakeMemoryTmux(sock, "app-w1", "app", "", agent.Agy, nil, &memConv, nil)
		if out, err := AgyWorkerMemoryHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreToolUse","conversationId":"c1"}`)); err != nil || out != "" {
			t.Errorf("Agy worker PreToolUse = %q, %v", out, err)
		}
		if out, err := AgyWorkerMemoryHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreInvocation","conversationId":""}`)); err != nil || out != "" {
			t.Errorf("Agy worker empty conv = %q, %v", out, err)
		}
		awOut, err := AgyWorkerMemoryHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"c1"}`))
		if err != nil {
			t.Fatalf("AgyWorkerMemoryHook err = %v", err)
		}
		if got := strings.Contains(awOut, "shared architecture note"); got != share {
			t.Errorf("Agy worker (share=%v) inject=%v, want %v", share, got, share)
		}
		if repeatOut, err := AgyWorkerMemoryHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"c1"}`)); err != nil || repeatOut != "" {
			t.Errorf("Agy worker second PreInvocation repeated: %q, %v", repeatOut, err)
		}
		// Coordinator pane is skipped by AgyWorkerMemoryHook
		if coordOut, err := AgyWorkerMemoryHook(cAgyBoss, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"c2"}`)); err != nil || coordOut != "" {
			t.Errorf("Agy worker hook ran on coordinator: %q, %v", coordOut, err)
		}
	}

	// 2. Claude boss & worker: unlinked gets compact summary; linked gets "" (no duplicate injection)
	for _, linked := range []bool{false, true} {
		_, _, _, sock := setupMemoryHookEnv(t, false, linked)
		cClaudeBoss := fakeMemoryTmux(sock, "boss-app", "app", "coordinator", agent.Claude, nil, nil, nil)
		out, _, err := BossHook(cClaudeBoss, "%1", []byte(`{"hook_event_name":"SessionStart","source":"startup"}`), noHint)
		if err != nil {
			t.Fatalf("Claude boss (linked=%v) err = %v", linked, err)
		}
		wantInject := !linked
		if got := strings.Contains(out, "shared architecture note"); got != wantInject {
			t.Errorf("Claude boss (linked=%v) inject=%v, want %v (out=%q)", linked, got, wantInject, out)
		}
		cClaudeWorker := fakeMemoryTmux(sock, "app-w1", "app", "", agent.Claude, nil, nil, nil)
		if wOut := WorkerMemoryContext(cClaudeWorker, "%2", agent.Claude); strings.Contains(wOut, "shared architecture note") != wantInject {
			t.Errorf("Claude worker (linked=%v) inject=%v, want %v (out=%q)", linked, strings.Contains(wOut, "shared architecture note"), wantInject, wOut)
		}
		// Coordinator pane must never receive WorkerMemoryContext directly
		if cwOut := WorkerMemoryContext(cClaudeBoss, "%1", agent.Claude); cwOut != "" {
			t.Errorf("WorkerMemoryContext ran on coordinator pane: %q", cwOut)
		}
	}

	// 3. Privacy gate fails closed when agent kind is unknown or tmux option lookup fails
	_, _, _, sock := setupMemoryHookEnv(t, false, false)
	cUnknownAgent := tmux.NewFake(func(args []string) (string, error) {
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == "#{@dev_boss_agent}":
			return "", fmt.Errorf("tmux error")
		case args[0] == "display-message" && last == "#{session_name}\t#{@project}":
			return "boss-app\tapp\n", nil
		case args[0] == "display-message" && last == "#{@dev_boss_pane}":
			return "coordinator\n", nil
		case args[0] == "display-message" && strings.Contains(last, "@dev_boss_inbox"):
			return tmux.FormatRow("$1", "100", "boss-app", "1", "", sock), nil
		case args[0] == "display-message" && strings.Contains(last, "session_id"):
			return tmux.FormatRow(sock, "boss-app", "1", "$1", "100"), nil
		case args[0] == "display-message" && strings.Contains(last, "@dev_clear_id"):
			return "\t\n", nil
		case args[0] == "show-option":
			return "", nil
		default:
			return "", nil
		}
	})
	if out, _, _ := BossHook(cUnknownAgent, "%1", []byte(`{"hook_event_name":"SessionStart","source":"startup"}`), noHint); strings.Contains(out, "shared architecture note") {
		t.Errorf("privacy gate failed open on tmux agent lookup error: %q", out)
	}

	// 4. Agy boss soft error still stamps @dev_agy_init (no repeat loop) + unregistered coordinator pane skipped by AgyWorkerMemoryHook
	_, _, _, sock2 := setupMemoryHookEnv(t, true, false)
	initID := ""
	promptFile := filepath.Join(t.TempDir(), "boss-agy.md")
	_ = os.WriteFile(promptFile, []byte("agy rules"), 0o600)
	baseAgy := fakeMemoryTmux(sock2, "boss-app", "app", "coordinator", agent.Agy, &initID, nil, &promptFile)
	cAgySoftErr := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "set-option" && len(args) >= 4 && args[len(args)-2] == "@dev_version" {
			return "", fmt.Errorf("soft set-option error")
		}
		return baseAgy.Run(args...)
	})
	firstOut, _, err := AgyBossHook(cAgySoftErr, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-soft","lastUserInput":"go"}`), nil)
	if err == nil {
		t.Fatal("expected soft error to be reported")
	}
	if !strings.Contains(firstOut, "agy rules") || initID != "conv-soft" {
		t.Fatalf("expected rules injected and initID=conv-soft even on soft error; initID=%q out=%q", initID, firstOut)
	}
	secondOut, _, _ := AgyBossHook(cAgySoftErr, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"conv-soft"}`), nil)
	if secondOut != "" {
		t.Errorf("second PreInvocation repeated startup despite stamped initID: %q", secondOut)
	}

	// Unregistered coordinator (no @dev_boss_inbox yet, only @dev_boss_pane=coordinator) must still be skipped by AgyWorkerMemoryHook
	cEarlyCoord := tmux.NewFake(func(args []string) (string, error) {
		last := args[len(args)-1]
		switch {
		case args[0] == "display-message" && last == "#{@dev_boss_pane}":
			return "coordinator\n", nil
		case args[0] == "display-message" && last == "#{session_name}\t#{@project}":
			return "boss-app\tapp\n", nil
		default:
			return "", nil
		}
	})
	if out, err := AgyWorkerMemoryHook(cEarlyCoord, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-early"}`)); err != nil || out != "" {
		t.Errorf("AgyWorkerMemoryHook ran on early coordinator pane: %q, %v", out, err)
	}
}
