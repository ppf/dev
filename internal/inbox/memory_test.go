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
	"github.com/ppf/dev/internal/todo"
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
		wOut, _ := WorkerContext(cCodexWorker, "%2", agent.Codex)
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
		if out, err := AgyWorkerHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreToolUse","conversationId":"c1"}`)); err != nil || out != "" {
			t.Errorf("Agy worker PreToolUse = %q, %v", out, err)
		}
		if out, err := AgyWorkerHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreInvocation","conversationId":""}`)); err != nil || out != "" {
			t.Errorf("Agy worker empty conv = %q, %v", out, err)
		}
		awOut, err := AgyWorkerHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"c1"}`))
		if err != nil {
			t.Fatalf("AgyWorkerHook err = %v", err)
		}
		if got := strings.Contains(awOut, "shared architecture note"); got != share {
			t.Errorf("Agy worker (share=%v) inject=%v, want %v", share, got, share)
		}
		if repeatOut, err := AgyWorkerHook(cAgyWorker, "%2", []byte(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"c1"}`)); err != nil || repeatOut != "" {
			t.Errorf("Agy worker second PreInvocation repeated: %q, %v", repeatOut, err)
		}
		// Coordinator pane is skipped by AgyWorkerHook
		if coordOut, err := AgyWorkerHook(cAgyBoss, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"c2"}`)); err != nil || coordOut != "" {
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
		if wOut, _ := WorkerContext(cClaudeWorker, "%2", agent.Claude); strings.Contains(wOut, "shared architecture note") != wantInject {
			t.Errorf("Claude worker (linked=%v) inject=%v, want %v (out=%q)", linked, strings.Contains(wOut, "shared architecture note"), wantInject, wOut)
		}
		// Coordinator pane must never receive WorkerContext directly
		if cwOut, _ := WorkerContext(cClaudeBoss, "%1", agent.Claude); cwOut != "" {
			t.Errorf("WorkerContext ran on coordinator pane: %q", cwOut)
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

	// 4. Agy boss soft error still stamps @dev_agy_init (no repeat loop) + unregistered coordinator pane skipped by AgyWorkerHook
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

	// Unregistered coordinator (no @dev_boss_inbox yet, only @dev_boss_pane=coordinator) must still be skipped by AgyWorkerHook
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
	if out, err := AgyWorkerHook(cEarlyCoord, "%1", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"conv-early"}`)); err != nil || out != "" {
		t.Errorf("AgyWorkerHook ran on early coordinator pane: %q, %v", out, err)
	}
}

func fakeStartedBy(base *tmux.Client, mark string, err error) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		if args[len(args)-1] == "#{@dev_started_by}\t#{@dev_herd}" {
			return mark, err
		}
		return base.Run(args...)
	})
}

// Only an agent dev started as a coordinator's worker gets the standing rules, once per start, clear and compaction,
// whatever its project shares.
func TestWorkerRules(t *testing.T) {
	const (
		rules        = "[dev] Standing rules for a worker that a boss started."
		advisor      = "Advisor (this overrides"
		commitPR     = "verified personal"
		secondReader = "dev agent skill second-reader"
		memo         = "shared architecture note"
	)
	for _, share := range []bool{false, true} {
		_, _, _, sock := setupMemoryHookEnv(t, share, true)
		for _, tt := range []struct {
			name, kind, marker, mark, role string
			want                           bool
		}{
			{"Claude worker", agent.Claude, agent.Claude, "boss-app\t\n", "", true},
			{"plain session's worker", agent.Claude, agent.Claude, "$3\t\n", "", true},
			{"agy worker", agent.Agy, agent.Agy, "boss-app\t\n", "", true},
			{"Codex worker: in its developer_instructions", agent.Codex, agent.Codex, "boss-app\t\n", "", false},
			{"the user's session", agent.Claude, agent.Claude, "\t\n", "", false},
			{"the user's claude in a worker's session", agent.Claude, "", "boss-app\t\n", "", false},
			{"a claude a Codex worker runs", agent.Claude, agent.Codex, "boss-app\t\n", "", false},
			{"boss of the manager", agent.Claude, agent.Claude, "manager\t1\n", "coordinator", false},
			{"another pane of that boss", agent.Claude, agent.Claude, "manager\t1\n", "", false},
		} {
			t.Setenv(agent.MarkerEnv, tt.marker)
			started := ""
			c := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", tt.role, tt.kind, nil, &started, nil), tt.mark, nil)
			var out string
			var err error
			if tt.kind == agent.Agy {
				out, err = AgyWorkerHook(c, "%2", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"c1"}`))
			} else {
				out, err = WorkerContext(c, "%2", tt.kind)
			}
			want := 0
			if tt.want {
				want = 1
			}
			if err != nil || strings.Count(out, rules) != want {
				t.Errorf("%s (share=%v): rules %d times, %v, want %d: %s", tt.name, share, strings.Count(out, rules), err, want, out)
			}
			for _, sub := range []string{commitPR, secondReader} {
				if got := strings.Count(out, sub); got != want {
					t.Errorf("%s (share=%v): %q %d times, want %d", tt.name, share, sub, got, want)
				}
			}
			for _, sub := range []string{advisor, "Agent tool"} {
				if got := strings.Contains(out, sub); got != (tt.want && tt.kind == agent.Claude) {
					t.Errorf("%s (share=%v): claude rule %q = %v", tt.name, share, sub, got)
				}
			}
			for _, sub := range []string{"invoke_subagent", "200k tokens"} {
				if got := strings.Contains(out, sub); got != (tt.want && tt.kind == agent.Agy) {
					t.Errorf("%s (share=%v): agy rule %q = %v", tt.name, share, sub, got)
				}
			}
			for _, sub := range []string{"spawn_agent", "fork_turns"} {
				if strings.Contains(out, sub) {
					t.Errorf("%s (share=%v): unexpected codex rule %q in hook output", tt.name, share, sub)
				}
			}
			if got := strings.Contains(out, memo); tt.kind == agent.Agy && got != share {
				t.Errorf("%s (share=%v): memory %v", tt.name, share, got)
			}
		}
	}
}

// agy drops what hooks injected when it compacts, in the same conversation: its start text comes again, once each time.
func TestAgyWorkerCompaction(t *testing.T) {
	_, _, _, sock := setupMemoryHookEnv(t, false, false)
	t.Setenv(agent.MarkerEnv, agent.Agy)
	started := "c1" // an older dev's value
	c := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Agy, nil, &started, nil), "boss-app\t\n", nil)
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	step := `{"step_index":1,"source":"SYSTEM","type":"CHECKPOINT","content":"# Resuming"}` + "\n"
	quoted := `{"step_index":2,"type":"GENERIC","content":"{\"type\":\"CHECKPOINT\"}"}` + "\n"
	for i, tt := range []struct {
		conversation, log string
		want              bool
		started           string
	}{
		{"c1", "", false, "c1"},
		{"c1", quoted, false, "c1"},
		{"c1", quoted + step, true, "c1 1"},
		{"c1", quoted + step, false, "c1 1"},
		{"c1", step + quoted + strings.TrimSuffix(step, "\n"), true, "c1 2"},
		{"c2", "", true, "c2 0"},
	} {
		if err := os.WriteFile(transcript, []byte(tt.log), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := AgyWorkerHook(c, "%2", fmt.Appendf(nil, `{"hookEventName":"PreInvocation","invocationNum":3,"conversationId":%q,"transcriptPath":%q}`, tt.conversation, transcript))
		if got := strings.Contains(out, "Standing rules"); err != nil || got != tt.want || started != tt.started {
			t.Errorf("step %d: rules %v, recorded %q, %v; want %v, %q", i, got, started, err, tt.want, tt.started)
		}
		if tt.want && (!strings.Contains(out, "invoke_subagent") || !strings.Contains(out, "200k tokens")) {
			t.Errorf("step %d: reinjected agy rules missing invoke_subagent or 200k tokens:\n%s", i, out)
		}
	}
}

// A worker whose mark can't be read is an error, not a silent start without rules; an agy one tries again.
func TestWorkerRulesUnread(t *testing.T) {
	_, _, _, sock := setupMemoryHookEnv(t, true, false)
	t.Setenv(agent.MarkerEnv, agent.Claude)
	started := ""
	c := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Agy, nil, &started, nil), "", fmt.Errorf("tmux error"))
	if out, err := WorkerContext(c, "%2", agent.Claude); err == nil || !strings.Contains(out, "shared architecture note") {
		t.Errorf("WorkerContext = %q, %v; want the memory and an error", out, err)
	}
	t.Setenv(agent.MarkerEnv, agent.Agy)
	if out, err := AgyWorkerHook(c, "%2", []byte(`{"hookEventName":"PreInvocation","conversationId":"c1"}`)); err == nil || out != "" || started != "" {
		t.Errorf("AgyWorkerHook = %q, %v, recorded %q; want an error, nothing recorded", out, err, started)
	}
}

func TestAgyWorkerSessionStartNoDuplicate(t *testing.T) {
	_, _, _, sock := setupMemoryHookEnv(t, true, false)
	t.Setenv(agent.MarkerEnv, agent.Agy)
	started := ""
	c := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Agy, nil, &started, nil), "boss-app\t\n", nil)

	out, err := AgyWorkerHook(c, "%2", []byte(`{"hookEventName":"SessionStart","conversationId":"c-ss"}`))
	if err != nil {
		t.Fatalf("SessionStart err: %v", err)
	}
	if !strings.Contains(out, "Standing rules") || !strings.Contains(out, "shared architecture note") {
		t.Fatalf("SessionStart output = %q; want standing rules and shared memory", out)
	}
	if started != "c-ss 0" {
		t.Fatalf("OptAgyMemInit = %q, want c-ss 0", started)
	}

	// First PreInvocation for the same conversation does not duplicate injection.
	out, err = AgyWorkerHook(c, "%2", []byte(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"c-ss"}`))
	if err != nil || out != "" {
		t.Fatalf("PreInvocation #0 after SessionStart = %q, %v; want empty", out, err)
	}
}

func TestCodexManagerUnreadableIndex(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Join(cfg, "dev", "memory")
	if err := os.MkdirAll(filepath.Join(dir, Manager, memory.IndexFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, memory.GlobalScope), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, memory.GlobalScope, memory.IndexFile), []byte("healthy global index"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := fakeMemoryTmux(filepath.Join(cfg, "sock"), Manager, Manager, "coordinator", agent.Codex, nil, nil, nil)
	s, err := todo.ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "healthy list item"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out, _, err := BossHookFor(c, "%1", agent.Codex, []byte(`{"hook_event_name":"SessionStart","source":"startup"}`), noHint)
	if err == nil || !strings.Contains(err.Error(), memory.IndexFile) {
		t.Fatalf("missing index error: %v", err)
	}
	if !strings.Contains(out, `"continue":false`) || !strings.Contains(out, "incomplete") || strings.Contains(out, "additionalContext") {
		t.Errorf("expected refusal without partial snapshot: %q", out)
	}
}

func TestCodexManagerContextRefusesSymlinkedAllowedScopes(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(cfg, "dev", "manager"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "dev", "manager", "CLAUDE.md"), []byte("rules"), 0o600); err != nil {
		t.Fatal(err)
	}
	memRoot := filepath.Join(cfg, "dev", "memory")
	privDir := filepath.Join(memRoot, "privateproject")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(privDir, memory.IndexFile), []byte("PRIVATE_INDEX_SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(privDir, filepath.Join(memRoot, Manager)); err != nil {
		t.Fatal(err)
	}
	globDir := filepath.Join(memRoot, memory.GlobalScope)
	if err := os.MkdirAll(globDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(privDir, memory.IndexFile), filepath.Join(globDir, memory.IndexFile)); err != nil {
		t.Fatal(err)
	}
	got, err := codexManagerContext()
	if err == nil {
		t.Fatalf("codexManagerContext = nil error, want symlink containment refusal")
	}
	if strings.Contains(got, "PRIVATE_INDEX_SENTINEL") {
		t.Fatalf("codexManagerContext leaked PRIVATE_INDEX_SENTINEL: %q", got)
	}
}

func TestCodexWorkerContextUsesMCPRead(t *testing.T) {
	cfgRoot, _, _, sock := setupMemoryHookEnv(t, true, false)
	if _, _, err := memory.SetTopic(filepath.Join(cfgRoot, "dev", "memory"), memory.GlobalScope, memory.Topic{
		ID:          "global_rule",
		Description: "global note",
		Body:        "global body",
	}, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(agent.MarkerEnv, agent.Codex)

	// Boss-started Codex worker gets dev_memory MCP read instructions and no _global CLI tail.
	workerTmux := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Codex, nil, nil, nil), "boss-app\t\n", nil)
	wOut, err := WorkerContext(workerTmux, "%2", agent.Codex)
	if err != nil {
		t.Fatalf("WorkerContext(worker) err = %v", err)
	}
	if !strings.Contains(wOut, "list, show and search tools of the dev_memory MCP server") {
		t.Errorf("Codex worker context missing MCP read instruction: %q", wOut)
	}
	if strings.Contains(wOut, "dev memory show") || strings.Contains(wOut, "Global memory") {
		t.Errorf("Codex worker context leaked CLI read or _global tail: %q", wOut)
	}

	// Plain Codex session (no @dev_started_by) keeps CLI read instructions.
	plainTmux := fakeStartedBy(fakeMemoryTmux(sock, "app", "app", "", agent.Codex, nil, nil, nil), "\t\n", nil)
	pOut, err := WorkerContext(plainTmux, "%2", agent.Codex)
	if err != nil {
		t.Fatalf("WorkerContext(plain) err = %v", err)
	}
	if strings.Contains(pOut, "list, show and search tools of the dev_memory MCP server") {
		t.Errorf("plain Codex session got worker MCP read instruction: %q", pOut)
	}
	if !strings.Contains(pOut, "dev memory show") {
		t.Errorf("plain Codex session missing CLI read instruction: %q", pOut)
	}
}

func TestCodexWorkerContextRefusesSymlinkedScopeAndIndex(t *testing.T) {
	t.Run("symlinked scope dir", func(t *testing.T) {
		cfgRoot, _, _, sock := setupMemoryHookEnv(t, true, false)
		memRoot := filepath.Join(cfgRoot, "dev", "memory")
		otherDir := filepath.Join(memRoot, "other")
		if _, _, err := memory.SetTopic(memRoot, "other", memory.Topic{
			ID:          "secret",
			Description: "OTHER_SCOPE_SECRET",
			Body:        "secret body",
		}, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(memRoot, "app")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(otherDir, filepath.Join(memRoot, "app")); err != nil {
			t.Fatal(err)
		}
		t.Setenv(agent.MarkerEnv, agent.Codex)
		workerTmux := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Codex, nil, nil, nil), "boss-app\t\n", nil)
		out, err := WorkerContext(workerTmux, "%2", agent.Codex)
		if err != nil {
			t.Fatalf("WorkerContext err = %v", err)
		}
		if out != "" || strings.Contains(out, "OTHER_SCOPE_SECRET") {
			t.Errorf("WorkerContext leaked symlinked scope: %q", out)
		}
	})

	t.Run("symlinked MEMORY.md index", func(t *testing.T) {
		cfgRoot, _, _, sock := setupMemoryHookEnv(t, true, false)
		memRoot := filepath.Join(cfgRoot, "dev", "memory")
		if _, _, err := memory.SetTopic(memRoot, "other", memory.Topic{
			ID:          "secret",
			Description: "OTHER_INDEX_SECRET",
			Body:        "secret body",
		}, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		appIdx := filepath.Join(memRoot, "app", memory.IndexFile)
		if err := os.Remove(appIdx); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(memRoot, "other", memory.IndexFile), appIdx); err != nil {
			t.Fatal(err)
		}
		t.Setenv(agent.MarkerEnv, agent.Codex)
		workerTmux := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Codex, nil, nil, nil), "boss-app\t\n", nil)
		out, err := WorkerContext(workerTmux, "%2", agent.Codex)
		if err != nil {
			t.Fatalf("WorkerContext err = %v", err)
		}
		if out != "" || strings.Contains(out, "OTHER_INDEX_SECRET") {
			t.Errorf("WorkerContext leaked symlinked MEMORY.md: %q", out)
		}
	})

	t.Run("symlinked memory root", func(t *testing.T) {
		cfgRoot, _, _, sock := setupMemoryHookEnv(t, true, false)
		memRoot := filepath.Join(cfgRoot, "dev", "memory")
		realRoot := filepath.Join(cfgRoot, "real-memory")
		if err := os.Rename(memRoot, realRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realRoot, memRoot); err != nil {
			t.Fatal(err)
		}
		t.Setenv(agent.MarkerEnv, agent.Codex)
		workerTmux := fakeStartedBy(fakeMemoryTmux(sock, "app-w1", "app", "", agent.Codex, nil, nil, nil), "boss-app\t\n", nil)
		out, err := WorkerContext(workerTmux, "%2", agent.Codex)
		if err != nil {
			t.Fatalf("WorkerContext err = %v", err)
		}
		if out != "" {
			t.Errorf("WorkerContext leaked through symlinked memory root: %q", out)
		}
	})
}
