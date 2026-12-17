//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
)

// TestManagerWakeConcurrentRaceAndDeliverOnce verifies that two concurrent `dev manager wake`
// calls spawn at most one auto-started manager session, mark it with @dev_auto_started_manager,
// and deliver the pending urgent note exactly once.
func TestManagerWakeConcurrentRaceAndDeliverOnce(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	// Claude stub that registers idle via SessionStart, draws Claude's exact empty box, and logs pasted lines.
	mgrLog := filepath.Join(d.tmp, "manager-inbox.log")
	writeFile(t, filepath.Join(stubs, "claude"), `#!/bin/sh
`+devBin+` state idle <<'EOF'
{"hook_event_name":"SessionStart","source":"startup","session_id":"mgr-s1","transcript_path":"`+filepath.Join(d.tmp, "mgr.jsonl")+`"}
EOF
rule=$(printf '─%.0s' $(seq 40))
printf '\033[38;5;244m%s\033[39m\n' "$rule"
printf '❯\302\240\033[2mTry "fix it"\033[0m\n'
printf '\033[38;5;244m%s\033[39m\n' "$rule"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "`+mgrLog+`"
done
`)
	if err := os.Chmod(filepath.Join(stubs, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d.tmp, "mgr.jsonl"), "")

	cfg := tempDir(t)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "manager_auto_start = true\n[[project]]\nname = \"app\"\npath = \""+tempDir(t)+"\"\n")
	stateDir := filepath.Join(d.tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)

	// Queue an urgent note for the closed manager.
	sock := d.T("display-message", "-p", "#{socket_path}")
	note := inbox.Note{
		Kind:       inbox.Triage,
		Key:        "triage:tb-race:r1",
		DeliveryID: "triage:tb-race:r1",
		Text:       "Czyściciel handed you uncertain cards: batch tb-race (1 cards)",
	}
	if err := inbox.AddPendingNote(sock, inbox.Manager, note); err != nil {
		t.Fatalf("AddPendingNote: %v", err)
	}

	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "DEV_MANAGER_AUTO_START=1"), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	var wg sync.WaitGroup
	results := make([]managerwake.Result, 2)
	statuses := make([]string, 2)
	errOuts := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out, eOut, st := runDev(env, "", "manager", "wake", "--json", "--timeout", "30s")
			statuses[idx], errOuts[idx] = st, eOut
			_ = json.Unmarshal([]byte(out), &results[idx])
		}(i)
	}
	wg.Wait()

	startedCount := 0
	otherOK := 0
	for i := range 2 {
		if statuses[i] != "0" {
			t.Fatalf("wake[%d] exit %s: %s (res=%+v)", i, statuses[i], errOuts[i], results[i])
		}
		switch results[i].Outcome {
		case managerwake.OutcomeStarted:
			startedCount++
		case managerwake.OutcomeLocked, managerwake.OutcomeAlreadyRunning:
			otherOK++
		default:
			t.Fatalf("wake[%d] unexpected outcome: %+v", i, results[i])
		}
	}
	if startedCount != 1 || otherOK != 1 {
		t.Fatalf("concurrent wakes = %+v, want 1 started and 1 locked/already_running", results)
	}

	// Exactly one manager session exists and carries its immutable auto-started mark.
	sessions := strings.Fields(d.T("list-sessions", "-F", "#{session_name}"))
	mgrSessions := 0
	for _, s := range sessions {
		if s == "manager" {
			mgrSessions++
		}
	}
	if mgrSessions != 1 {
		t.Fatalf("manager session count = %d (%v), want 1", mgrSessions, sessions)
	}
	wantMark := d.T("display", "-t", "=manager:", "-p", "#{session_id}-#{session_created}")
	gotMark := d.T("show-option", "-qv", "-t", "=manager:", control.OptAutoStartedManager)
	check(t, "auto-started manager mark", gotMark, wantMark)

	// Pending note is delivered to the manager's pane once and not duplicated.
	waitFor(t, "pending triage note delivered", func() bool {
		data, _ := os.ReadFile(mgrLog)
		return strings.Contains(string(data), "batch tb-race")
	})
	time.Sleep(1500 * time.Millisecond)
	data, _ := os.ReadFile(mgrLog)
	if n := strings.Count(string(data), "batch tb-race"); n != 1 {
		t.Fatalf("pending note delivered %d times, want 1\nlog:\n%s", n, string(data))
	}
}

// TestManagerWakeLowQuotaFallbackAndOptOut verifies:
//   - claude quota <10% -> falls back to agy and marks auto-started
//   - both claude and agy <10% -> returns quota_low, starts nothing, preserves pending
//   - manager_auto_start = false -> returns disabled, starts nothing
func TestManagerWakeLowQuotaFallbackAndOptOut(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	// Compiled agy stub (so tmux pane_current_command is literally "agy") that answers `agy usage`
	// and `agy models`, and immediately draws agy's idle input box.
	agySrc := t.TempDir()
	writeFile(t, filepath.Join(agySrc, "main.go"), `package main
import (
	"fmt"
	"os"
	"strings"
	"time"
)
func main() {
	if len(os.Args) > 1 && os.Args[1] == "usage" {
		fmt.Print("Gemini Models\nFive Hour Limit Remaining: 80%\nWeekly Limit Remaining: 85%\nClaude & GPT Models\nFive Hour Limit Remaining: 70%\nWeekly Limit Remaining: 75%\n")
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "models" {
		fmt.Print("gemini-4-neon-medium\tGemini 4 Neon (Medium)\nclaude-opus-5-5-medium\tClaude Opus 5.5 (Medium)\n")
		return
	}
	rule := strings.Repeat("─", 40)
	fmt.Printf("%s\n>\n%s\n? for shortcuts\n", rule, rule)
	time.Sleep(time.Hour)
}
`)
	if out, err := buildGoStub(agySrc, filepath.Join(stubs, "agy")); err != nil {
		t.Fatalf("build agy stub: %v\n%s", err, out)
	}

	cfg := tempDir(t)
	mgrDir := filepath.Join(cfg, "dev", "manager")
	writeFile(t, filepath.Join(mgrDir, ".agents/hooks.json"),
		`{"dev":{"PreInvocation":[{"type":"command","command":"dev state --agy working"}],"Stop":[{"type":"command","command":"dev state --agy idle"}],"PreToolUse":[{"type":"command","command":"dev state --agy working"}]}}`)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "manager_auto_start = true\nmanager_auto_start_agents = [\"claude\", \"agy\"]\n[[project]]\nname = \"app\"\npath = \""+tempDir(t)+"\"\n")

	stateDir := filepath.Join(d.tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)
	devState := filepath.Join(stateDir, "dev")
	if err := os.MkdirAll(devState, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	reset := now.Add(4 * time.Hour)
	// Record Claude week quota at 4% (<10%) via claude-limits.json.
	writeFile(t, filepath.Join(devState, "claude-limits.json"), fmt.Sprintf(`{"":{"five_hour":{"remaining_pct":50,"reset_at":%q,"at":%q,"source":"claude-statusline"},"week":{"remaining_pct":4,"reset_at":%q,"at":%q,"source":"claude-statusline"}}}`,
		reset.Format(time.RFC3339), now.Format(time.RFC3339), reset.Format(time.RFC3339), now.Format(time.RFC3339)))

	// Queue an urgent note for the closed manager.
	sock := d.T("display-message", "-p", "#{socket_path}")
	urgent := inbox.Note{Kind: inbox.Failed, Worker: "boss-app", Key: "fail:1", DeliveryID: "fail:1", Text: "worker crashed"}
	if err := inbox.AddPendingNote(sock, inbox.Manager, urgent); err != nil {
		t.Fatalf("AddPendingNote: %v", err)
	}

	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "DEV_MANAGER_AUTO_START=1", "CLAUDE_CONFIG_DIR="), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))
	out, errOut, st := runDev(env, "", "manager", "wake", "--json", "--timeout", "30s")
	if st != "0" {
		t.Fatalf("wake fallback exit %s: %s (out=%s)", st, errOut, out)
	}
	var res managerwake.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if res.Outcome != managerwake.OutcomeStarted || res.Agent != agent.Agy {
		t.Fatalf("low-claude wake = %+v, want started/agy", res)
	}
	check(t, "fallback agent option", d.T("show-option", "-qv", "-t", "=manager:", "@dev_boss_agent"), agent.Agy)
	check(t, "fallback auto-started mark", d.T("show-option", "-qv", "-t", "=manager:", control.OptAutoStartedManager),
		d.T("display", "-t", "=manager:", "-p", "#{session_id}-#{session_created}"))

	// Kill manager and deplete agy too (cached 3% in quota-cache.json) -> quota_low, no start, pending preserved.
	d.T("kill-session", "-t", "=manager")
	urgent2 := inbox.Note{Kind: inbox.Failed, Worker: "boss-app", Key: "fail:2", DeliveryID: "fail:2", Text: "still broken"}
	if err := inbox.AddPendingNote(sock, inbox.Manager, urgent2); err != nil {
		t.Fatalf("AddPendingNote 2: %v", err)
	}
	lowSnap := selector.QuotaSnapshot{
		FetchedAt: now,
		Pools: map[string]selector.PoolQuota{
			"agy-gemini": {Known: true, RemainingPct: 3, ResetAt: &reset, At: now, Source: selector.SourceAgy,
				FiveHour: &selector.Window{RemainingPct: 3, ResetAt: &reset, At: now, Source: selector.SourceAgy},
				Week:     &selector.Window{RemainingPct: 3, ResetAt: &reset, At: now, Source: selector.SourceAgy}},
			"agy-claude": {Known: true, RemainingPct: 2, ResetAt: &reset, At: now, Source: selector.SourceAgy,
				FiveHour: &selector.Window{RemainingPct: 2, ResetAt: &reset, At: now, Source: selector.SourceAgy},
				Week:     &selector.Window{RemainingPct: 2, ResetAt: &reset, At: now, Source: selector.SourceAgy}},
		},
	}
	snapBytes, _ := json.Marshal(lowSnap)
	writeFile(t, filepath.Join(devState, "quota-cache.json"), string(snapBytes))

	out, errOut, st = runDev(env, "", "manager", "wake", "--json", "--timeout", "15s")
	if st != "0" {
		t.Fatalf("both-low wake exit %s: %s (out=%s)", st, errOut, out)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Outcome != managerwake.OutcomeQuotaLow {
		t.Fatalf("both-low wake = (%+v, %v), want quota_low", res, err)
	}
	if _, err := d.Try("has-session", "-t", "=manager:"); err == nil {
		t.Fatal("manager started despite both pools being depleted")
	}
	sum, err := inbox.ManagerPending(sock, time.Now())
	if err != nil || sum.Urgent < 1 {
		t.Fatalf("pending note not preserved after quota_low: %+v (%v)", sum, err)
	}

	// Opt-out in projects.toml -> OutcomeDisabled.
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "manager_auto_start = false\n[[project]]\nname = \"app\"\npath = \""+tempDir(t)+"\"\n")
	out, errOut, st = runDev(env, "", "manager", "wake", "--json", "--force")
	if st != "0" {
		t.Fatalf("opt-out wake exit %s: %s", st, errOut)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Outcome != managerwake.OutcomeDisabled {
		t.Fatalf("opt-out wake = (%+v, %v), want disabled", res, err)
	}
}

// TestManagerWakeErrorCooldown verifies that a failed start with a live-but-unready agent
// cleans up the stranded auto-started session without test-side cleanup, preserves closed-manager
// queueing, enters cooldown, and does not retry until the cooldown expires.
func TestManagerWakeErrorCooldown(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	// Live-but-unready claude stub: stays alive at a trust/setup prompt without registering state.
	writeFile(t, filepath.Join(stubs, "claude"), "#!/bin/sh\nprintf 'Do you trust this folder? [y/N]\\n'\nsleep 600\n")
	if err := os.Chmod(filepath.Join(stubs, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := tempDir(t)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "manager_auto_start = true\nmanager_auto_start_agents = [\"claude\"]\n[[project]]\nname = \"app\"\npath = \""+tempDir(t)+"\"\n")
	stateDir := filepath.Join(d.tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)

	sock := d.T("display-message", "-p", "#{socket_path}")
	if err := inbox.AddPendingNote(sock, inbox.Manager, inbox.Note{Kind: inbox.Stuck, Worker: "boss-app", Key: "stuck:1", Text: "stuck"}); err != nil {
		t.Fatal(err)
	}

	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "DEV_MANAGER_AUTO_START=1", "DEV_MANAGER_WAKE_COOLDOWN=5m"), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))
	out, _, st := runDev(env, "", "manager", "wake", "--json", "--timeout", "2s")
	if st == "0" {
		t.Fatalf("expected first wake to fail on unready claude stub, got exit 0: %s", out)
	}
	var res managerwake.Result
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Outcome != managerwake.OutcomeFailed {
		t.Fatalf("first wake = (%+v, %v), want failed", res, err)
	}

	// Failed auto-start must have cleaned up its unready manager session automatically (no test-side kill-session).
	if _, err := d.Try("has-session", "-t", "=manager:"); err == nil {
		t.Fatal("stranded unready manager session was not cleaned up after readiness timeout")
	}

	out, errOut, st := runDev(env, "", "manager", "wake", "--json", "--timeout", "2s")
	if st != "0" {
		t.Fatalf("second wake exit %s: %s (out=%s)", st, errOut, out)
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Outcome != managerwake.OutcomeCooldown {
		t.Fatalf("second wake = (%+v, %v), want cooldown", res, err)
	}
}

// TestManagerAutoCloseAndManualStaysOpen verifies user pick #806 (Option A):
//   - An auto-started manager closes itself after DEV_MANAGER_AUTO_CLOSE_IDLE when unattached and free.
//   - An auto-started manager that a user attaches to loses its auto-started mark and stays open.
//   - A manually started manager (no mark) stays open even when idle past the limit.
func TestManagerAutoCloseAndManualStaysOpen(t *testing.T) {
	for _, tt := range []struct {
		name              string
		autoStart, attach bool
		wantClosed        bool
	}{
		{"auto-started unattached closes itself", true, false, true},
		{"auto-started attached becomes manual and stays open", true, true, false},
		{"manually started stays open", false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(tmp, "state")
			t.Setenv("XDG_STATE_HOME", stateDir)
			s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n",
				"XDG_STATE_HOME="+stateDir,
				"DEV_MANAGER_AUTO_CLOSE_IDLE=2s")
			stub := clearStub(t, filepath.Join(tmp, "bin"))
			s.T("new-session", "-d", "-s", "other", "sleep 600")
			s.T("new-session", "-d", "-s", "manager", "-e", "STUB_DIR="+tmp, stub)
			s.T("set-option", "-t", "=manager:", "@dev_herd", "1")
			mgr := s.T("display", "-t", "=manager:", "-p", "#{pane_id}")
			s.T("set-option", "-p", "-t", mgr, "@dev_boss_pane", "coordinator")
			waitFor(t, "manager registered", func() bool { return s.T("display", "-t", mgr, "-p", "#{@agent_session}") == "s0" })

			if tt.autoStart {
				mark := s.T("display", "-t", "=manager:", "-p", "#{session_id}-#{session_created}")
				s.T("set-option", "-t", "=manager:", control.OptAutoStartedManager, mark)
			}
			if tt.attach {
				out := newServer(t, "")
				out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
				out.T("send-keys", "-t", "out", "TMUX= tmux -L "+s.socket+" attach -t manager", "Enter")
				waitFor(t, "client attached", func() bool {
					c, _ := s.Try("list-clients", "-F", "#{client_session}")
					return strings.Contains(c, "manager")
				})
				s.T("detach-client", "-s", "=manager:")
				waitFor(t, "client detached", func() bool { return s.T("display", "-t", mgr, "-p", "#{session_attached}") == "0" })
			}

			s.T("set-option", "-p", "-t", mgr, "@agent_since", strconv.FormatInt(time.Now().Add(-bossclear.IdleLimit-time.Minute).Unix(), 10))
			previews := s.T("split-window", "-d", "-t", mgr, "-h", "-l", "60", "-PF", "#{pane_id}", devBin+" boss --previews")
			s.T("set-option", "-p", "-t", previews, "@dev_boss_pane", "previews")

			if !tt.wantClosed {
				if tt.attach {
					waitFor(t, "auto-started mark cleared after attach", func() bool {
						return s.T("show-option", "-qv", "-t", "=manager:", control.OptAutoStartedManager) == ""
					})
				}
				time.Sleep(2500 * time.Millisecond)
				if _, err := s.Try("has-session", "-t", "=manager:"); err != nil {
					t.Fatalf("❌ %s: manager was closed unexpectedly", tt.name)
				}
				return
			}

			waitFor(t, "auto-started manager closed itself", func() bool {
				_, err := s.Try("has-session", "-t", "=manager:")
				return err != nil
			})
			records, _, err := sidebar.Records()
			records = slices.DeleteFunc(records, func(r sidebar.Ended) bool { return r.Session != "manager" })
			if err != nil || len(records) != 1 || records[0].ClosedBy != control.ClosedByAutoManager {
				t.Fatalf("❌ manager archive record = (%v, %+v), want ClosedBy=%q", err, records, control.ClosedByAutoManager)
			}
		})
	}
}

// TestManagerWakeTriggersTriageAndChannelsPoll verifies end-to-end trigger paths:
//   - dev bot triage send with closed manager queues Triage and wakes manager in background
//   - dev channels poll with mature WorkDone in pending wakes manager and delivers once
func TestManagerWakeTriggersTriageAndChannelsPoll(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	mgrLog := filepath.Join(d.tmp, "mgr-triggers.log")
	writeFile(t, filepath.Join(stubs, "claude"), `#!/bin/sh
`+devBin+` state idle <<'EOF'
{"hook_event_name":"SessionStart","source":"startup","session_id":"mgr-trig","transcript_path":"`+filepath.Join(d.tmp, "mgr-trig.jsonl")+`"}
EOF
rule=$(printf '─%.0s' $(seq 40))
printf '\033[38;5;244m%s\033[39m\n' "$rule"
printf '❯\302\240\033[2mTry "fix it"\033[0m\n'
printf '\033[38;5;244m%s\033[39m\n' "$rule"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "`+mgrLog+`"
done
`)
	if err := os.Chmod(filepath.Join(stubs, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d.tmp, "mgr-trig.jsonl"), "")

	cfg := tempDir(t)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"),
		"bot_todo_done_agents = [\"Czyściciel\"]\nmanager_auto_start = true\n[[project]]\nname = \"dev\"\npath = \""+tempDir(t)+"\"\n")
	stateDir := filepath.Join(d.tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)

	// 1. Trigger from `dev bot triage send` (even when running with DEV_OPENBOT=1!).
	botEnv := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "DEV_MANAGER_AUTO_START=1", agent.OpenBotMarkerEnv+"=1"), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))
	cards := `[{"project":"dev","list":"boss-dev","id":4,"title":"Stale card","created_at":"2026-11-28","due":"","done_when":"PR merged","why_uncertain":"old"}]`
	out, errOut, st := runDev(botEnv, cards, "bot", "triage", "send", "--by", "Czyściciel", "--request-id", "req-wake-1", "--input", "-")
	if st != "0" || !strings.Contains(out, `"delivery":"pending"`) {
		t.Fatalf("bot triage send = exit %s out=%q err=%q", st, out, errOut)
	}
	waitFor(t, "manager woken by triage send and received batch", func() bool {
		data, _ := os.ReadFile(mgrLog)
		return strings.Contains(string(data), "dev agent triage show tb1")
	})

	// 2. Kill manager, queue a mature WorkDone note (older than managerCollectWindow), run `dev channels poll`.
	d.T("kill-session", "-t", "=manager")
	sock := d.T("display-message", "-p", "#{socket_path}")
	matureWD := inbox.WorkDoneNote("boss-dev", 9, "Finish PR 2", "merged", "wd:mature:9")
	matureWD.At = time.Now().Add(-15 * time.Minute).Unix()
	if err := inbox.AddPendingNote(sock, inbox.Manager, matureWD); err != nil {
		t.Fatalf("AddPendingNote(WorkDone): %v", err)
	}
	pollEnv := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "DEV_MANAGER_AUTO_START=1"), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))
	_, errOut, st = runDev(pollEnv, "", "channels", "poll")
	if st != "0" {
		t.Fatalf("channels poll exit %s: %s", st, errOut)
	}
	waitFor(t, "manager woken by channels poll and received mature WorkDone", func() bool {
		data, _ := os.ReadFile(mgrLog)
		return strings.Contains(string(data), "boss-dev work done: #9 Finish PR 2 — merged")
	})
}

func buildGoStub(srcDir, outBin string) ([]byte, error) {
	cmd := exec.Command("go", "build", "-o", outBin, filepath.Join(srcDir, "main.go"))
	return cmd.CombinedOutput()
}

// TestClosedManagerGetsOpenAsksOnly: each next session of a closed manager gets the asks open by then: not a question
// replaced since, one told before again once it is changed back, and none the user answered, also on a closed boss's list.
func TestClosedManagerGetsOpenAsksOnly(t *testing.T) {
	r := newCardRig(t, "set -g @dev_notify off\n")
	ask := func(args ...string) {
		t.Helper()
		r.must("boss-dev", append(append([]string{"todo", "ask"}, args...), "--option", "Yes (Recommended)", "--option", "No", "--details", "x")...)
	}
	closeManager := func() { r.s.T("kill-session", "-t", "=manager:") }
	// start opens the manager and is all it is given until that has want
	start := func(want string) string {
		t.Helper()
		log := filepath.Join(r.tmp, "manager.log")
		writeFile(t, log, "")
		r.boss("manager", "")
		var given, pasted string
		waitFor(t, "the manager gets: "+want, func() bool {
			for _, h := range [][2]string{{stopped, "idle"}, {promptSubmit, "working"}} {
				out, _, _ := r.dev("manager", h[0], "state", h[1])
				given += out
			}
			data, _ := os.ReadFile(log)
			pasted = string(data)
			return strings.Contains(given+pasted, want)
		})
		return given + pasted
	}
	closeManager()
	ask("Ship it?")
	ask("Hold it?", "--replaces", "1")
	if got := start("Hold it?"); strings.Contains(got, "Ship it?") {
		t.Errorf("❌ the manager got a replaced question:\n%s", got)
	}
	closeManager()
	ask("Ship it?", "--replaces", "1")
	ask("Hold it?", "--replaces", "1")
	ask("Merge it?")
	ask("Last one?") // what came before it was given by then
	r.s.T("kill-session", "-t", "=boss-dev:")
	r.must("", "todo", "answer", "boss-dev", "2", "Yes", "--question", "Merge it?")
	got := start("Last one?")
	for question, want := range map[string]bool{"Hold it?": true, "Ship it?": false, "Merge it?": false} {
		if strings.Contains(got, question) != want {
			t.Errorf("❌ the manager got %q: %v, want %v:\n%s", question, !want, want, got)
		}
	}
}
