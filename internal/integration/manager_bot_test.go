//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
)

// PR 1 (#714):
//   - A manually opened boss (no --adopt, no @dev_started_by) ticking a todo item (dev todo done --result) delivers a
//     WorkDone note to the manager via DeliverOnce, batched in the manager's collect window (DEV_MANAGER_COLLECT).
//   - An urgent note from that boss arrives immediately, taking any waiting WorkDone note along.
//   - With the manager closed, WorkDone is persisted in pending and delivered exactly once when the manager starts.
//   - Setting @dev_boss_inbox=off opts a boss out of ManagerOver and WorkDone delivery.
func TestManagerBotWorkDoneAndAutoSupervision(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+stateDir)

	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	mgrLog := filepath.Join(tmp, "manager.log")

	// Start manager and a manually opened boss-app (NO @dev_started_by).
	s.T("new-session", "-d", "-s", "manager", "bash", script, "", mgrLog)
	s.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	mgrPane := s.T("display", "-t", "=manager:", "-p", "#{pane_id}")

	s.T("new-session", "-d", "-s", "boss-app", "sleep 600")
	s.T("set-option", "-t", "=boss-app:", "@dev_herd", "1")
	appPane := s.T("display", "-t", "=boss-app:", "-p", "#{pane_id}")

	runDev := func(pane string, extraEnv []string, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		env := append([]string{"TMUX_PANE=" + pane}, extraEnv...)
		cmd.Env = s.scriptEnv(env...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("❌ dev %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	logOf := func() string { data, _ := os.ReadFile(mgrLog); return string(data) }

	// Initialize manager stub box as idle.
	runDev(mgrPane, []string{"DEV_MANAGER_COLLECT=3s"}, `{"hook_event_name":"SessionStart"}`, "state", "idle")
	waitFor(t, "manager stub box drawn", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", mgrPane), "Try") })

	// ManagerOver automatically supervises manually opened boss-app (no --adopt).
	if m, ok, err := inbox.ManagerOver(s.tmux, "boss-app"); err != nil || !ok || m.Name != inbox.Manager {
		t.Fatalf("ManagerOver(boss-app) = (%+v, %v, %v), want live manager", m, ok, err)
	}

	// Boss adds item #1 and ticks it with --result inside an agent context (CLAUDECODE=1 -> !byUser).
	agentEnv := []string{"CLAUDECODE=1", "DEV_MANAGER_COLLECT=3s"}
	runDev(appPane, agentEnv, "", "todo", "add", "Implement PR 1", "--on", "boss")
	runDev(appPane, agentEnv, "", "todo", "done", "1", "--result", "PR #714 ready")

	// WorkDone is non-urgent: must wait for DEV_MANAGER_COLLECT (3s), not deliver at 1s.
	time.Sleep(time.Second)
	check(t, "WorkDone waits for manager collect window", logOf(), "")

	// Urgent event from manually opened boss-app (needs a decision) delivers immediately, taking WorkDone along.
	runDev(appPane, []string{"DEV_MANAGER_COLLECT=3s"},
		`{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Allow Bash?"}`,
		"state", "waiting")
	waitFor(t, "urgent note delivers WorkDone + decision", func() bool {
		got := logOf()
		return strings.Contains(got, "boss-app work done: #1 Implement PR 1 — PR #714 ready") &&
			strings.Contains(got, "boss-app needs a decision: Allow Bash?")
	})

	// Opt out boss-app via @dev_boss_inbox=off: ManagerOver returns false and WorkDone is not sent.
	s.T("set-option", "-t", "=boss-app:", "@dev_boss_inbox", "off")
	if _, ok, err := inbox.ManagerOver(s.tmux, "boss-app"); err != nil || ok {
		t.Fatalf("ManagerOver(boss-app with inbox=off) = (%v, %v), want false", ok, err)
	}
	beforeOff := logOf()
	runDev(appPane, agentEnv, "", "todo", "add", "Opted out item", "--on", "boss")
	runDev(appPane, agentEnv, "", "todo", "done", "2", "--result", "should not reach manager")
	time.Sleep(500 * time.Millisecond)
	check(t, "opted-out boss sends no WorkDone", logOf(), beforeOff)
	s.T("set-option", "-u", "-t", "=boss-app:", "@dev_boss_inbox")

	// Kill manager; boss-app ticks item #3 while manager is closed -> queued in pending.
	s.T("kill-session", "-t", "=manager")
	runDev(appPane, agentEnv, "", "todo", "add", "While manager closed", "--on", "boss")
	runDev(appPane, agentEnv, "", "todo", "done", "3", "--result", "queued for restart")

	// Restart manager on a fresh log; Watch pulls pending and delivers WorkDone exactly once after window.
	mgrLog2 := filepath.Join(tmp, "manager2.log")
	s.T("new-session", "-d", "-s", "manager", "bash", script, "", mgrLog2)
	s.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	mgrPane2 := s.T("display", "-t", "=manager:", "-p", "#{pane_id}")
	runDev(mgrPane2, []string{"DEV_MANAGER_COLLECT=0s"}, `{"hook_event_name":"SessionStart"}`, "state", "idle")
	waitFor(t, "restarted manager stub box drawn", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", mgrPane2), "Try") })

	// In-process Watch delivers with clock past managerCollectWindow (10m).
	clk := control.Clock{Now: func() time.Time { return time.Now().Add(11 * time.Minute) }, Sleep: time.Sleep}
	if err := inbox.Watch(s.tmux, clk, mgrPane2); err != nil {
		t.Fatalf("Watch(restarted manager): %v", err)
	}
	waitFor(t, "restarted manager gets pending WorkDone", func() bool {
		data, _ := os.ReadFile(mgrLog2)
		return strings.Contains(string(data), "boss-app work done: #3 While manager closed — queued for restart")
	})
	// Second Watch round must not duplicate the WorkDone note.
	if err := inbox.Watch(s.tmux, clk, mgrPane2); err != nil {
		t.Fatalf("second Watch: %v", err)
	}
	data, _ := os.ReadFile(mgrLog2)
	if count := strings.Count(string(data), "boss-app work done: #3 While manager closed"); count != 1 {
		t.Errorf("WorkDone count after restart = %d, want 1\nlog:\n%s", count, data)
	}
}
