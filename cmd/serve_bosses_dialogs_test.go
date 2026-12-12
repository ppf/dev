package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

func TestRunningBossesFromAgentsAllStatesAndOrder(t *testing.T) {
	resetAt := time.Date(2026, 12, 10, 9, 0, 0, 0, time.Local)
	heldWait := &wait.Wait{Until: time.Now().Add(10 * time.Minute), Reason: "ci"}

	agents := []control.Agent{
		{Session: sidebar.Manager, Boss: true, State: agent.Idle}, // excluded
		{Session: "worker-1", Boss: false, State: agent.Working},  // excluded
		{Session: "boss-z-error", Boss: true, State: agent.Idle, Note: "failed: exit 1"},
		{Session: "boss-a-workers", Boss: true, State: agent.Idle, AllWorking: 3},
		{Session: "boss-b-workers-wait", Boss: true, State: agent.Waiting, AllWorking: 1}, // idle reminder + worker working => working
		{Session: "boss-c-working", Boss: true, State: agent.Working},
		{Session: "boss-d-deciding", Boss: true, State: agent.Waiting, Deciding: true},
		{Session: "boss-e-wait", Boss: true, State: agent.Idle, Wait: heldWait},
		{Session: "boss-f-limit", Boss: true, State: agent.Idle, ResumeAt: strconv.FormatInt(resetAt.Unix(), 10)},
		{Session: "boss-g-idle", Boss: true, State: agent.Idle},
	}

	got := runningBossesFromAgents(agents, resetAt.Add(-time.Hour))
	if len(got) != 8 {
		t.Fatalf("len(bosses) = %d, want 8: %+v", len(got), got)
	}

	want := []struct {
		name           string
		state          string
		label          string
		workersWorking int
	}{
		{"boss-a-workers", "working", "working · 3 workers", 3},
		{"boss-b-workers-wait", "working", "working · 1 worker", 1},
		{"boss-c-working", "working", "working", 0},
		{"boss-d-deciding", "waiting", "waiting · prompt", 0},
		{"boss-e-wait", "waiting", "waiting", 0},
		{"boss-f-limit", "limit", "limit · reset 09:00", 0},
		{"boss-g-idle", "idle", "idle", 0},
		{"boss-z-error", "error", "error", 0},
	}
	for i, w := range want {
		b := got[i]
		if b.Name != w.name || b.State != w.state || b.Label != w.label || b.WorkersWorking != w.workersWorking {
			t.Errorf("boss[%d] = %+v, want {Name:%q State:%q Label:%q WorkersWorking:%d}", i, b, w.name, w.state, w.label, w.workersWorking)
		}
	}
}

func TestManagerDialogsFullCommandAndCleanupOnClose(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	detailDir := filepath.Join(stateHome, "dev", "question-details")
	sock := "/tmp/tmux-test/serve-dialogs"

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	longCmd := "rm -rf \\\n  \"" + filepath.Join(home, "work", "old snapshots") + "\" \\\n  && " + strings.Repeat("echo 'preserve   spaces' && ", 16) + "go test ./..."
	if len([]rune(longCmd)) <= 300 {
		t.Fatalf("test command must exceed 300 runes, got %d", len([]rune(longCmd)))
	}
	wantScrubbed := strings.ReplaceAll(longCmd, filepath.Clean(home), "~")
	rawSum := sha256.Sum256([]byte(longCmd))
	wantSHA := hex.EncodeToString(rawSum[:])

	qJSON, _ := json.Marshal(agent.Question{
		Tool:      "Bash",
		Nonce:     "nonce-656",
		Truncated: true,
		Command:   longCmd[:299] + "…",
	})
	now := time.Now().Add(-agent.QuestionDetailPruneGrace - time.Second).Unix()
	if err := agent.WriteQuestionDetail(detailDir, sock, "%9", agent.QuestionDetail{
		Tool:           "Bash",
		Nonce:          "nonce-656",
		Event:          "PermissionRequest",
		PermissionMode: "auto",
		Command:        longCmd,
		CommandSHA256:  wantSHA,
		OpenedAt:       now,
	}); err != nil {
		t.Fatalf("WriteQuestionDetail: %v", err)
	}

	capture := strings.Join([]string{
		"Bash command",
		longCmd,
		"Do you want to proceed?",
		"❯ 1. Yes",
		"  2. No",
		"Esc to cancel",
	}, "\n")

	dialogOpen := true
	fake := tmux.NewFake(func(args []string) (string, error) {
		if i := slices.Index(args, ";"); args[0] == "list-panes" || args[0] == "display-message" {
			qVal := ""
			if dialogOpen {
				qVal = string(qJSON)
			}
			fmtStr, screen := args[len(args)-1], ""
			if i > 0 { // capture-pane after it
				fmtStr, screen = args[i-1], capture
			}
			vals := map[string]string{
				"#{pane_in_mode}":         "0",
				"#{session_name}":         "boss-dev",
				"#{pane_id}":              "%9",
				"#{@project}":             "dev",
				"#{@agent_question}":      qVal,
				"#{socket_path}":          sock,
				"#{@agent_mode}":          "auto",
				"#{pane_current_command}": "claude",
			}
			fields := strings.Split(fmtStr, tmux.Sep)
			var out []string
			for _, f := range fields {
				if f == "" {
					continue
				}
				out = append(out, vals[f])
			}
			return tmux.FormatRow(out...) + screen, nil
		}
		return "", nil
	})

	dlgsFn := newDialogs(fake, "").list
	dlgs, err := dlgsFn()
	if err != nil {
		t.Fatalf("managerDialogs open: %v", err)
	}
	if len(dlgs) != 1 {
		t.Fatalf("len(dlgs) = %d, want 1", len(dlgs))
	}
	d := dlgs[0]
	if d.Truncated {
		t.Errorf("expected Truncated=false when full detail file exists")
	}
	if d.Command != wantScrubbed {
		t.Errorf("Command mismatch:\ngot:  %q\nwant: %q", d.Command, wantScrubbed)
	}
	if d.CommandSHA256 != wantSHA {
		t.Errorf("CommandSHA256 = %q, want %q", d.CommandSHA256, wantSHA)
	}
	if d.OpenedAt != now {
		t.Errorf("OpenedAt = %d, want %d", d.OpenedAt, now)
	}
	if d.Agent != "Claude Code" || !d.ReadOnly {
		t.Errorf("Agent=%q ReadOnly=%v, want Claude Code / true", d.Agent, d.ReadOnly)
	}

	// Dialog closes (past prune grace period) -> next managerDialogs call must prune the 0600 file.
	dialogOpen = false
	dlgs2, err := dlgsFn()
	if err != nil {
		t.Fatalf("managerDialogs closed: %v", err)
	}
	if len(dlgs2) != 0 {
		t.Fatalf("len(dlgs2) = %d, want 0", len(dlgs2))
	}
	if _, ok := agent.ReadQuestionDetail(detailDir, sock, "%9"); ok {
		t.Fatal("0600 question detail file was not deleted when dialog closed")
	}
}
