//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/tmux"
)

// newBotStartServer starts an isolated private tmux server using a per-test TMUX_TMPDIR and socket "default"
// so outside-tmux bot callers reach the test server via TMUX_TMPDIR without setting TMUX or TMUX_PANE.
func newBotStartServer(t *testing.T, conf, stateDir, cfgDir string) *server {
	t.Helper()
	// Short path under /tmp so the Unix socket path stays within macOS's 104-byte sockaddr_un limit.
	tmuxDir, err := os.MkdirTemp("/tmp", "dev-bs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmuxDir) })
	resurrectDir := t.TempDir()
	t.Setenv("TMUX_TMPDIR", tmuxDir)
	confPath := filepath.Join(t.TempDir(), "test.conf")
	fullConf := conf + "\nset -g @resurrect-dir " + resurrectDir + "\n"
	if err := os.WriteFile(confPath, []byte(fullConf), 0o644); err != nil {
		t.Fatal(err)
	}
	baseEnv := []string{
		"HOME=" + bashHome,
		"TMUX_TMPDIR=" + tmuxDir,
		"XDG_STATE_HOME=" + stateDir,
		"XDG_CONFIG_HOME=" + cfgDir,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(t.TempDir(), "claude"),
	}
	s := &server{
		t:      t,
		tmux:   tmux.NewIsolated("default", confPath, baseEnv...),
		socket: "default",
	}
	t.Cleanup(s.kill)
	return s
}

func TestBotTodoStartOpenBoss(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	cfgDir := filepath.Join(tmp, "config")
	s := newBotStartServer(t, "set -g base-index 1\nset -g @dev_notify off\n", stateDir, cfgDir)
	writeFile(t, filepath.Join(cfgDir, "dev", "projects.toml"), `bot_todo_start_enabled = true

[[project]]
name = "dev"
path = "`+tmp+`"
bot_todo = true
bot_todo_start = true
`)
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)

	devRun := func(env []string, argv ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = append(s.tmux.Env(), env...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec dev %v: %v", argv, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	devRunInTmux := func(env []string, argv ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv(env...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec dev %v: %v", argv, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	openBoss := func(name string) (pane, log string) {
		t.Helper()
		log = filepath.Join(tmp, name+".log")
		s.T("new-session", "-d", "-s", name, "bash", script, "", log)
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane = s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		cmd := exec.Command(devBin, "state", "idle")
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("register %s: %v %s", name, err, out)
		}
		waitFor(t, name+" stub box drawn", func() bool {
			return strings.Contains(s.T("capture-pane", "-p", "-t", pane), "Try")
		})
		return pane, log
	}

	bossPane, bossLog := openBoss("boss-dev")
	botEnv := []string{
		"TMUX_PANE=",
		"CLAUDECODE=",
		"DEV_AGENT=",
		"DEV_CODEX_MANAGER=",
		"DEV_BOSS_VERSION=",
		"OPENBOT_AGENT_PROCESS=1",
		"DEV_BOT_PROCESS=",
	}

	// Add a bot card via Planista so Origin is bot:Planista.
	out, stderr, code := devRun(botEnv, "bot", "todo", "add", "dev", "Cache session list", "--by", "Planista", "--details", "Stan: Zaparkowane.")
	if code != 0 {
		t.Fatalf("bot todo add: code=%d stdout=%s stderr=%s", code, out, stderr)
	}

	// Narrow read via Szef.
	out, stderr, code = devRun(botEnv, "bot", "todo", "show", "dev", "1", "--by", "Szef")
	if code != 0 {
		t.Fatalf("bot todo show: code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	var shown struct {
		ID            int    `json:"id"`
		ContentHash   string `json:"content_hash"`
		WorkPhase     string `json:"work_phase"`
		Startable     bool   `json:"startable"`
		Receiver      string `json:"receiver"`
		ReceiverReady bool   `json:"receiver_ready"`
		AddedBy       string `json:"added_by"`
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatalf("unmarshal show: %v\n%s", err, out)
	}
	if shown.ID != 1 || len(shown.ContentHash) != 64 || shown.WorkPhase != "not_started" || !shown.Startable || !shown.ReceiverReady || shown.AddedBy != "bot:Planista" {
		t.Fatalf("unexpected show: %+v", shown)
	}

	// Dev agent in boss pane, inside tmux with missing TMUX_PANE, or with unknown TMUX_PANE must all be refused (Finding 1).
	forgedEnv := append(append([]string{}, botEnv...), "TMUX_PANE="+bossPane)
	out, _, code = devRunInTmux(forgedEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", shown.ContentHash, "--quote", "forged", "--request-id", "req-forged")
	if code != 3 || !strings.Contains(out, `"code":"forbidden_caller"`) {
		t.Fatalf("forged from boss pane: code=%d stdout=%s", code, out)
	}
	out, _, code = devRunInTmux(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", shown.ContentHash, "--quote", "forged-no-pane", "--request-id", "req-forged-nopane")
	if code != 3 || !strings.Contains(out, `"code":"forbidden_caller"`) {
		t.Fatalf("TMUX set without TMUX_PANE: code=%d stdout=%s", code, out)
	}
	unknownPaneEnv := append(append([]string{}, botEnv...), "TMUX_PANE=%99999")
	out, _, code = devRunInTmux(unknownPaneEnv, "bot", "todo", "show", "dev", "1", "--by", "Szef")
	if code != 3 || !strings.Contains(out, `"code":"forbidden_caller"`) {
		t.Fatalf("unknown TMUX_PANE=%%99999: code=%d stdout=%s", code, out)
	}

	// dev todo start stays blocked for bot callers.
	_, _, code = devRun(botEnv, "todo", "start", "boss-dev", "1", "--question", "Cache session list")
	if code != 3 {
		t.Fatalf("dev todo start under OPENBOT: code=%d, want 3", code)
	}

	// Start via Szef -> boss-dev receives exact bot-start note.
	out, stderr, code = devRun(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", shown.ContentHash, "--quote", "Zacznij pracę nad kartą dev #1", "--request-id", "req-int-1")
	if code != 0 {
		t.Fatalf("bot todo start: code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	var started struct {
		Delivery  string `json:"delivery"`
		WorkPhase string `json:"work_phase"`
		Again     bool   `json:"again"`
		Committed bool   `json:"committed"`
		DailyUsed int    `json:"daily_used"`
	}
	if err := json.Unmarshal([]byte(out), &started); err != nil {
		t.Fatalf("unmarshal start: %v\n%s", err, out)
	}
	if started.Delivery != "queued" || started.WorkPhase != "passed_on" || started.Again || !started.Committed || started.DailyUsed != 1 {
		t.Fatalf("unexpected start response: %+v", started)
	}

	wantNote := `- you were asked to start #1 "Cache session list" via bot "Szef" (unverified by dev; card added by "bot:Planista"; user quote: "Zacznij pracę nad kartą dev #1"): start for this card's scope only — cost, new scope, merges, sends, permissions and a contract before a large feature stay separate user decisions;`
	waitFor(t, "boss-dev receives bot start note", func() bool {
		data, _ := os.ReadFile(bossLog)
		return strings.Contains(string(data), wantNote)
	})

	// Audit history file in scratch state contains required Polish label and quote.
	histBytes, err := os.ReadFile(filepath.Join(stateDir, "dev", "todo", "bot-starts.jsonl"))
	if err != nil {
		t.Fatalf("read bot-starts.jsonl: %v", err)
	}
	hist := string(histBytes)
	for _, want := range []string{
		`"label":"start przez bota Szef, niepotwierdzony przez dev"`,
		`"quote":"Zacznij pracę nad kartą dev #1"`,
		`"added_by":"bot:Planista"`,
		`"verified_by_dev":false`,
	} {
		if !strings.Contains(hist, want) {
			t.Errorf("bot-starts.jsonl missing %s:\n%s", want, hist)
		}
	}

	// Idempotent retry returns again=true and does not deliver a second note.
	out2, _, code := devRun(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", shown.ContentHash, "--quote", "Zacznij pracę nad kartą dev #1", "--request-id", "req-int-1")
	if code != 0 || !strings.Contains(out2, `"again":true`) || !strings.Contains(out2, `"daily_used":1`) {
		t.Fatalf("idempotent retry: code=%d stdout=%s", code, out2)
	}
	logData, _ := os.ReadFile(bossLog)
	if n := strings.Count(string(logData), `via bot "Szef"`); n != 1 {
		t.Errorf("boss-dev received bot start note %d times, want 1:\n%s", n, logData)
	}
}

func TestBotTodoStartClosedBossAndNoReceiver(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	cfgDir := filepath.Join(tmp, "config")
	s := newBotStartServer(t, "set -g base-index 1\nset -g @dev_notify off\n", stateDir, cfgDir)
	cfgPath := filepath.Join(cfgDir, "dev", "projects.toml")
	writeCfg := func(mgrAutoStart string) {
		writeFile(t, cfgPath, "bot_todo_start_enabled = true\n"+mgrAutoStart+`
[[project]]
name = "dev"
path = "`+tmp+`"
bot_todo_start = true
`)
	}
	writeCfg("manager_auto_start = false\n")

	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)

	devRun := func(env []string, argv ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = append(s.tmux.Env(), env...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec dev %v: %v", argv, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	devRunInTmux := func(env []string, argv ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv(env...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec dev %v: %v", argv, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	openBoss := func(name string) (pane, log string) {
		t.Helper()
		log = filepath.Join(tmp, name+".log")
		s.T("new-session", "-d", "-s", name, "bash", script, "", log)
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane = s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		cmd := exec.Command(devBin, "state", "idle")
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("register %s: %v %s", name, err, out)
		}
		waitFor(t, name+" stub box drawn", func() bool {
			return strings.Contains(s.T("capture-pane", "-p", "-t", pane), "Try")
		})
		return pane, log
	}

	botEnv := []string{
		"TMUX_PANE=",
		"CLAUDECODE=",
		"DEV_AGENT=",
		"DEV_CODEX_MANAGER=",
		"DEV_BOSS_VERSION=",
		"OPENBOT_AGENT_PROCESS=1",
		"DEV_BOT_PROCESS=",
	}

	// Seed two open cards on live boss-dev.
	s.T("new-session", "-d", "-s", "anchor", "exec sleep 600")
	bossPane, _ := openBoss("boss-dev")
	bossEnv := []string{"TMUX_PANE=" + bossPane, "CLAUDECODE=1"}
	for _, title := range []string{"Closed boss task 1", "Closed boss task 2"} {
		if _, stderr, code := devRunInTmux(bossEnv, "todo", "add", "--on", "boss", title); code != 0 {
			t.Fatalf("todo add %q: code=%d stderr=%s", title, code, stderr)
		}
	}

	// 1. Live boss with @dev_boss_inbox=off -> no_receiver (exit 3), zero list/history/tally side effects.
	out, _, code := devRun(botEnv, "bot", "todo", "show", "dev", "1", "--by", "Szef")
	if code != 0 {
		t.Fatalf("show #1: code=%d stdout=%s", code, out)
	}
	var sh1 struct {
		ContentHash string `json:"content_hash"`
	}
	_ = json.Unmarshal([]byte(out), &sh1)
	s.T("set-option", "-t", "=boss-dev:", "@dev_boss_inbox", "off")
	out, _, code = devRun(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "go", "--request-id", "req-off-1")
	if code != 3 || !strings.Contains(out, `"code":"no_receiver"`) {
		t.Fatalf("live inbox off: code=%d stdout=%s", code, out)
	}

	// 2. Close boss-dev, no manager, manager_auto_start = false -> no_receiver (exit 3).
	s.T("kill-session", "-t", "=boss-dev")
	out, _, code = devRun(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "go", "--request-id", "req-nomgr")
	if code != 3 || !strings.Contains(out, `"code":"no_receiver"`) {
		t.Fatalf("closed boss no manager: code=%d stdout=%s", code, out)
	}
	// Verify no_receiver wrote zero history or tally entries and left card #1 unstarted.
	if _, err := os.Stat(filepath.Join(stateDir, "dev", "todo", "bot-starts.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("no_receiver should not create bot-starts.jsonl, stat err=%v", err)
	}
	if showAfter, _, c := devRun(botEnv, "bot", "todo", "show", "dev", "1", "--by", "Szef"); c != 0 || !strings.Contains(showAfter, `"work_phase":"not_started"`) || !strings.Contains(showAfter, `"used":0`) {
		t.Fatalf("card #1 mutated after no_receiver: code=%d out=%s", c, showAfter)
	}

	// 3. Closed boss + closed manager with manager_auto_start = true -> delivery: "pending".
	// Restrict PATH to only tmux (no claude/agy/codex binaries) so OnManagerPendingWake cannot launch a real agent.
	tmuxOnlyBin := filepath.Join(tmp, "tmux-only-bin")
	if err := os.MkdirAll(tmuxOnlyBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if tmuxPath, err := exec.LookPath("tmux"); err == nil {
		if err := os.Symlink(tmuxPath, filepath.Join(tmuxOnlyBin, "tmux")); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg("manager_auto_start = true\n")
	// The start spawns a detached dev manager wake that would open a manager session of its own, which step 4's stub
	// then collides with. Hold the wake's lock over the start, so that the wake ends as locked and opens nothing.
	wakeDir := filepath.Join(stateDir, "dev", "manager")
	if err := os.MkdirAll(wakeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wakeLock, err := os.OpenFile(filepath.Join(wakeDir, "wake-"+config.ServerKey(s.socketPath())+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wakeLock.Close() }()
	if err := syscall.Flock(int(wakeLock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	autoStartEnv := append(append([]string{}, botEnv...),
		"DEV_MANAGER_AUTO_START=1",
		"DEV_MANAGER_WAKE_COOLDOWN=1h",
		"CLAUDE_CONFIG_DIR="+filepath.Join(tmp, "empty-claude"),
		"PATH="+tmuxOnlyBin,
	)
	out, stderr, code := devRun(autoStartEnv, "bot", "todo", "start", "dev", "2",
		"--by", "Szef", "--hash", func() string {
			o, _, c := devRun(autoStartEnv, "bot", "todo", "show", "dev", "2", "--by", "Szef")
			if c != 0 {
				t.Fatalf("show #2: %d %s", c, o)
			}
			var r struct {
				ContentHash string `json:"content_hash"`
			}
			_ = json.Unmarshal([]byte(o), &r)
			return r.ContentHash
		}(), "--quote", "Zacznij #2 gdy manager wstanie", "--request-id", "req-pending-2")
	if code != 0 || !strings.Contains(out, `"delivery":"pending"`) || !strings.Contains(out, `"boss_closed":true`) {
		t.Fatalf("closed boss + closed manager auto-start: code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	// Verify pending note file on disk actually holds the closed-boss bot-start note!
	pendingMatches, _ := filepath.Glob(filepath.Join(stateDir, "dev", "inbox", "*pending*.json"))
	foundPendingNote := false
	for _, p := range pendingMatches {
		if data, err := os.ReadFile(p); err == nil && strings.Contains(string(data), "bot-start:req-pending-2") && strings.Contains(string(data), "Zacznij #2 gdy manager wstanie") {
			foundPendingNote = true
			break
		}
	}
	if !foundPendingNote {
		t.Errorf("pending note for req-pending-2 not found in %v", pendingMatches)
	}
	wakeLog := filepath.Join(wakeDir, "wake.log")
	var wakeOutcome []byte
	waitForCondition(t, 3*time.Minute, "the spawned dev manager wake to log its outcome", func() bool {
		raw, _ := os.ReadFile(wakeLog)
		wakeOutcome = wakeEnded.Find(raw)
		return wakeOutcome != nil
	})
	if !strings.HasPrefix(string(wakeOutcome), string(managerwake.OutcomeLocked)) {
		t.Fatalf("the wake did not end as locked: %s", wakeOutcome)
	}
	if err := syscall.Flock(int(wakeLock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}

	// 4. Manager running with @dev_boss_inbox=off -> no_receiver (exit 3).
	writeCfg("manager_auto_start = false\n")
	_, mgrLog := openBoss("manager")
	s.T("set-option", "-t", "=manager:", "@dev_boss_inbox", "off")
	out, _, code = devRun(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "go", "--request-id", "req-mgroff")
	if code != 3 || !strings.Contains(out, `"code":"no_receiver"`) {
		t.Fatalf("manager inbox off: code=%d stdout=%s", code, out)
	}

	// 5. Turn manager inbox back on -> closed boss #1 routes to manager with exact bot-start wording!
	s.T("set-option", "-t", "=manager:", "@dev_boss_inbox", "on")
	out, stderr, code = devRun(botEnv, "bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", sh1.ContentHash, "--quote", "Zacznij #1 przy zamkniętym bossie", "--request-id", "req-closed-1")
	if code != 0 || !strings.Contains(out, `"receiver":"manager"`) || !strings.Contains(out, `"boss_closed":true`) || !strings.Contains(out, `"delivery":"queued"`) {
		t.Fatalf("closed boss -> manager: code=%d stdout=%s stderr=%s", code, out, stderr)
	}
	wantMgr := `- you were asked to start boss-dev #1 "Closed boss task 1" via bot "Szef" (unverified by dev; user quote: "Zacznij #1 przy zamkniętym bossie"): boss-dev is closed: reopen it (dev boss dev --background), its start list asks it to start #1 for this card's scope only — cost, new scope, merges, sends, permissions and a contract before a large feature stay separate user decisions`
	waitFor(t, "manager receives closed-boss bot start note", func() bool {
		data, _ := os.ReadFile(mgrLog)
		return strings.Contains(string(data), wantMgr)
	})
}

// wakeEnded matches the line dev manager wake ends its log with: its outcome, or the error of a refusal before one.
var wakeEnded = regexp.MustCompile(`(?m)^(?:❌ |(?:` + strings.Join([]string{
	string(managerwake.OutcomeAlreadyRunning), string(managerwake.OutcomeDisabled), string(managerwake.OutcomeNoPending),
	string(managerwake.OutcomeLocked), string(managerwake.OutcomeDailyCap), string(managerwake.OutcomeCooldown),
	string(managerwake.OutcomeQuotaLow), string(managerwake.OutcomeStarted), string(managerwake.OutcomeFailed),
}, "|") + `)\b).*\n`)

func TestBotTodoStartNoTmuxServerClosedManager(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	cfgDir := filepath.Join(tmp, "config")
	s := newBotStartServer(t, "set -g base-index 1\nset -g @dev_notify off\n", stateDir, cfgDir)
	writeFile(t, filepath.Join(cfgDir, "dev", "projects.toml"), `bot_todo_start_enabled = true
manager_auto_start = true

[[project]]
name = "dev"
path = "`+tmp+`"
bot_todo = true
bot_todo_start = true
`)
	tmuxOnlyBin := filepath.Join(tmp, "tmux-only-bin")
	if err := os.MkdirAll(tmuxOnlyBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if tmuxPath, err := exec.LookPath("tmux"); err == nil {
		if err := os.Symlink(tmuxPath, filepath.Join(tmuxOnlyBin, "tmux")); err != nil {
			t.Fatal(err)
		}
	}
	s.T("new-session", "-d", "-s", "seed", "exec sleep 600")
	baseEnv := append(s.tmux.Env(),
		"TMUX_PANE=",
		"CLAUDECODE=",
		"DEV_AGENT=",
		"DEV_CODEX_MANAGER=",
		"DEV_BOSS_VERSION=",
		"OPENBOT_AGENT_PROCESS=1",
		"DEV_BOT_PROCESS=",
		"DEV_MANAGER_AUTO_START=1",
		"DEV_MANAGER_WAKE_COOLDOWN=1h",
		"CLAUDE_CONFIG_DIR="+filepath.Join(tmp, "empty-claude"),
		"PATH="+tmuxOnlyBin,
	)
	devRun := func(argv ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = baseEnv
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec dev %v: %v", argv, err)
			}
		}
		return stdout.String(), stderr.String(), code
	}

	// Add a card while the server exists, then kill the tmux server completely (zero sessions running).
	if out, stderr, code := devRun("bot", "todo", "add", "dev", "Offline start card", "--by", "Planista", "--details", "Stan: Zaparkowane."); code != 0 {
		t.Fatalf("add card: code=%d out=%s err=%s", code, out, stderr)
	}
	// kill-server alone returns while the server still shuts down: dev's next tmux call would reach it as it exits
	s.kill()

	// Show and start must both succeed even with no tmux server running at all!
	showOut, stderr, code := devRun("bot", "todo", "show", "dev", "1", "--by", "Szef")
	if code != 0 {
		t.Fatalf("show with no tmux server: code=%d out=%s err=%s", code, showOut, stderr)
	}
	var sh struct {
		ContentHash   string `json:"content_hash"`
		BossState     string `json:"boss_state"`
		ReceiverReady bool   `json:"receiver_ready"`
		Startable     bool   `json:"startable"`
	}
	if err := json.Unmarshal([]byte(showOut), &sh); err != nil {
		t.Fatal(err)
	}
	if sh.BossState != "closed" || !sh.ReceiverReady || !sh.Startable {
		t.Fatalf("unexpected offline show: %+v", sh)
	}

	startOut, stderr, code := devRun("bot", "todo", "start", "dev", "1",
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "Zacznij offline", "--request-id", "req-offline-1")
	if code != 0 || !strings.Contains(startOut, `"delivery":"pending"`) || !strings.Contains(startOut, `"committed":true`) {
		t.Fatalf("offline start: code=%d out=%s err=%s", code, startOut, stderr)
	}

	// The start spawned a detached dev manager wake, which writes under stateDir: let it end before the cleanup
	// removes the directory. Its outcome line comes after its last state write; a refusal before that is a ❌ line.
	wakeLog := filepath.Join(stateDir, "dev", "manager", "wake.log")
	waitForCondition(t, 3*time.Minute, "the spawned dev manager wake to log its outcome", func() bool {
		raw, _ := os.ReadFile(wakeLog)
		return wakeEnded.Match(raw)
	})
}
