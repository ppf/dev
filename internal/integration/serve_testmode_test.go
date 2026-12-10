//go:build integration

package integration

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// TestServeTestMode verifies every contract requirement and review regression end-to-end:
//   - works without pairing: card shown, answered, saved in test list; new card arrives live via SSE + refreshed board
//   - never sets cookies on any read or mutation; normal dev serve returns 401 without cookie, with test jar, or with forged token
//   - refuses port 8417, non-loopback addresses, and live data dir (direct, symlink, XDG_STATE_HOME, case alias) before creating anything
//   - private panes exec sleep directly with zero shell startup hooks (.zshenv / BASH_ENV) and zero leaked XDG_* env vars
//   - valid answer, manager answer, and start queue notes into the exact private socket-and-session inbox,
//     never touching another tmux server's recognized manager, lists, logs, inbox, or handoff dir, and launching no clear/agent/notifier
//   - dev serve pair stays refused in an agent's session; no discovery records (neither addr/ nor legacy addr.json) written; health omits ok:true
//   - cross-origin requests are refused (403)
//   - cleanup uses fd-anchored removal, safe against both TMPDIR symlink retargeting and actual scratch entry replacement
func TestServeTestMode(t *testing.T) {
	tmp := t.TempDir()
	liveState := filepath.Join(tmp, "live-state")
	liveConfig := filepath.Join(tmp, "live-config")
	if err := os.MkdirAll(filepath.Join(liveState, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(liveConfig, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Set up a separate "live" tmux server with a recognized idle manager and boss-test + a normal dev serve.
	other := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n",
		"XDG_STATE_HOME="+liveState, "XDG_CONFIG_HOME="+liveConfig)
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	otherMgrLog := filepath.Join(tmp, "other-mgr.log")
	otherBossLog := filepath.Join(tmp, "other-boss.log")
	other.T("new-session", "-d", "-s", "manager", "bash", script, "", otherMgrLog)
	other.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	otherMgrPane := other.T("display", "-t", "=manager:", "-p", "#{pane_id}")
	other.T("set-option", "-p", "-t", otherMgrPane, "@dev_boss_pane", "coordinator")
	other.T("new-session", "-d", "-s", "boss-test", "bash", script, "", otherBossLog)
	other.T("set-option", "-t", "=boss-test:", "@dev_herd", "1")
	otherBossPane := other.T("display", "-t", "=boss-test:", "-p", "#{pane_id}")

	runOtherDevStdin := func(stdin string, env []string, argv ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = other.scriptEnv(env...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("other dev %v: %v\n%s", argv, err, out)
		}
		return string(out)
	}
	runOtherDev := func(env []string, argv ...string) string {
		t.Helper()
		return runOtherDevStdin("", env, argv...)
	}

	// Register other's manager as a recognized, genuinely clearable idle agent so a wrong-server /v1/manager/send or /clear WOULD reach it.
	otherMgrTranscript := filepath.Join(tmp, "other-mgr.jsonl")
	writeFile(t, otherMgrTranscript, "{\"type\":\"assistant\"}\n")
	runOtherDevStdin(`{"hook_event_name":"SessionStart","session_id":"live-mgr-0","transcript_path":"`+otherMgrTranscript+`"}`,
		[]string{"TMUX_PANE=" + otherMgrPane, "CLAUDECODE=1"}, "state", "idle")
	other.T("set-option", "-p", "-t", otherMgrPane, "@agent_cmd", "bash")
	other.T("set-option", "-p", "-t", otherMgrPane, "@agent_command", "claude")
	other.T("set-option", "-p", "-t", otherMgrPane, "@agent_context", "45")
	resolvedMgr, err := control.Resolve(other.tmux, "manager")
	if err != nil || resolvedMgr.Pane != otherMgrPane {
		t.Fatalf("other manager should be a recognized idle agent: resolved=%+v err=%v", resolvedMgr, err)
	}
	t.Setenv("XDG_STATE_HOME", liveState)
	if _, reasons, berr := bossclear.Blocked(other.tmux, resolvedMgr, time.Now()); berr != nil || len(reasons) != 0 {
		t.Fatalf("other manager should be unblocked for clear: reasons=%v err=%v", reasons, berr)
	}

	otherBossEnv := []string{"TMUX_PANE=" + otherBossPane, "CLAUDECODE=1"}
	runOtherDev(otherBossEnv, "todo", "ask", "LIVE question?", "--option", "Keep (Recommended)", "--option", "Drop")
	runOtherDev(otherBossEnv, "todo", "add", "--no-details", "LIVE task")

	normalURL, _ := runServe(t, other, "TMUX_PANE=", "CLAUDECODE=")

	// Snapshot live server logs, pane, inbox, and handoff directories before exercising the test server.
	origBossLog, _ := os.ReadFile(otherBossLog)
	origMgrLog, _ := os.ReadFile(otherMgrLog)
	origMgrPane := other.T("capture-pane", "-p", "-t", otherMgrPane)
	origLiveInbox := listDirFiles(t, filepath.Join(liveState, "dev", "inbox"))
	origLiveHandoff := listDirFiles(t, filepath.Join(liveState, "dev", "handoff"))

	// 2. Verify CLI refusals: port 8417, non-loopback, live data dir (direct, symlink, XDG_STATE_HOME, case alias).
	linkLive := filepath.Join(tmp, "link-live-state")
	if err := os.Symlink(filepath.Join(liveState, "dev"), linkLive); err != nil {
		t.Fatal(err)
	}
	refusalCases := []struct {
		name string
		env  []string
		args []string
	}{
		{"port 8417", nil, []string{"serve", "--test", "--addr", "127.0.0.1:8417"}},
		{"non-loopback LAN", nil, []string{"serve", "--test", "--addr", "192.168.1.9:9431"}},
		{"non-loopback tailnet", nil, []string{"serve", "--test", "--addr", "100.64.0.9:9431"}},
		{"TMPDIR is XDG_STATE_HOME/dev", []string{"XDG_STATE_HOME=" + liveState, "TMPDIR=" + filepath.Join(liveState, "dev")}, []string{"serve", "--test"}},
		{"TMPDIR is symlink to live state", []string{"XDG_STATE_HOME=" + liveState, "TMPDIR=" + linkLive}, []string{"serve", "--test"}},
	}
	upperLiveDev := filepath.Join(tmp, "LIVE-STATE", "DEV")
	if sameDirPath(filepath.Join(liveState, "dev"), upperLiveDev) {
		refusalCases = append(refusalCases, struct {
			name string
			env  []string
			args []string
		}{
			"TMPDIR is case alias of live state",
			[]string{"XDG_STATE_HOME=" + liveState, "TMPDIR=" + upperLiveDev},
			[]string{"serve", "--test"},
		})
	}
	beforeLiveDev := listDirFiles(t, filepath.Join(liveState, "dev"))
	for _, tc := range refusalCases {
		cmd := exec.Command(devBin, tc.args...)
		cmd.Env = other.scriptEnv(tc.env...)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("%s: expected refusal, got success:\n%s", tc.name, out)
		}
	}
	if afterLiveDev := listDirFiles(t, filepath.Join(liveState, "dev")); afterLiveDev != beforeLiveDev {
		t.Fatalf("refused starts modified liveState/dev: before=%q after=%q", beforeLiveDev, afterLiveDev)
	}

	// 3. Prepare shell-startup trap (.zshenv + BASH_ENV), agent/notifier launch sentinel PATH, and mutable TMPDIR symlink.
	trapDir := filepath.Join(tmp, "shell-trap")
	sentinelBin := filepath.Join(tmp, "sentinel-bin")
	if err := os.MkdirAll(trapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sentinelBin, 0o700); err != nil {
		t.Fatal(err)
	}
	zshMarker := filepath.Join(trapDir, "zshenv-ran")
	bashMarker := filepath.Join(trapDir, "bashenv-ran")
	launchSentinel := filepath.Join(trapDir, "forbidden-launch.log")
	writeFile(t, filepath.Join(trapDir, ".zshenv"), "touch "+tmux.ShellJoin(zshMarker)+"\n")
	bashEnvFile := filepath.Join(trapDir, "bashenv.sh")
	writeFile(t, bashEnvFile, "touch "+tmux.ShellJoin(bashMarker)+"\n")
	for _, tool := range []string{"claude", "codex", "agy", "terminal-notifier"} {
		p := filepath.Join(sentinelBin, tool)
		writeFile(t, p, "#!/bin/sh\necho "+tool+" \"$@\" >> "+tmux.ShellJoin(launchSentinel)+"\nexit 1\n")
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	callerShell := "/bin/sh"
	if zsh, err := exec.LookPath("zsh"); err == nil {
		callerShell = zsh
	}

	parentA := filepath.Join(tmp, "parent-a")
	parentB := filepath.Join(tmp, "parent-b")
	for _, d := range []string{parentA, parentB} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mutableTmp := filepath.Join(tmp, "mutable-tmp")
	if err := os.Symlink(parentA, mutableTmp); err != nil {
		t.Fatal(err)
	}

	// 4. Start dev serve --test with poisoned caller env (TMUX, TMUX_TMPDIR, XDG_*, ZDOTDIR, BASH_ENV, CLAUDECODE=1, mutable TMPDIR).
	otherSock := other.socketPath()
	otherTmuxVal := otherSock + ",99999,0"
	srv := exec.Command(devBin, "serve", "--test")
	srv.Env = other.scriptEnv(
		"PATH="+sentinelBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMUX="+otherTmuxVal,
		"TMUX_TMPDIR="+filepath.Dir(otherSock),
		"XDG_STATE_HOME="+liveState,
		"XDG_CONFIG_HOME="+liveConfig,
		"XDG_CONFIG_DIRS=/caller/etc/xdg",
		"XDG_DATA_DIRS=/caller/share",
		"XDG_SESSION_ID=caller-sid-99",
		"XDG_CUSTOM_LEAK=caller-leak",
		"SHELL="+callerShell,
		"ZDOTDIR="+trapDir,
		"BASH_ENV="+bashEnvFile,
		"TMPDIR="+mutableTmp,
		"CLAUDECODE=1",
	)
	var stderr strings.Builder
	srv.Stderr = &stderr
	stdout, err := srv.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			_ = srv.Process.Signal(syscall.SIGTERM)
			_ = srv.Wait()
		}
	})

	rd := bufio.NewReader(stdout)
	var lines []string
	for range 5 {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("reading dev serve --test output (%v): %v; stderr: %s", lines, err, stderr.String())
		}
		lines = append(lines, strings.TrimSpace(line))
	}
	go func() { _, _ = io.Copy(io.Discard, rd) }()

	urlMatch := regexp.MustCompile(`http://127\.0\.0\.1:(\d+)/manager`).FindStringSubmatch(lines[0])
	if urlMatch == nil {
		t.Fatalf("unexpected line 1: %q", lines[0])
	}
	testBase := "http://127.0.0.1:" + urlMatch[1]
	parsedTestURL, err := url.Parse(testBase)
	if err != nil {
		t.Fatal(err)
	}
	ap := netip.MustParseAddrPort("127.0.0.1:" + urlMatch[1])
	if !ap.Addr().IsLoopback() || ap.Port() == serve.DefaultPort {
		t.Fatalf("disallowed test addr: %s", ap)
	}

	rootMatch := regexp.MustCompile(`isolated data in (\S+)`).FindStringSubmatch(lines[1])
	if rootMatch == nil {
		t.Fatalf("unexpected line 2: %q", lines[1])
	}
	testRoot := rootMatch[1]
	resolvedParentA, err := filepath.EvalSymlinks(parentA)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(testRoot, resolvedParentA+string(filepath.Separator)) {
		t.Fatalf("testRoot %s not bound to canonical parentA %s", testRoot, resolvedParentA)
	}
	if strings.HasPrefix(testRoot, liveState) || strings.HasPrefix(testRoot, liveConfig) {
		t.Fatalf("testRoot %s overlaps live dir", testRoot)
	}

	envLine := strings.TrimPrefix(lines[2], "env: ")
	if !strings.HasPrefix(envLine, "env ") || !strings.Contains(envLine, "TMUX=") || !strings.Contains(envLine, "XDG_STATE_HOME="+filepath.Join(testRoot, "state")) {
		t.Fatalf("unexpected env line: %q", lines[2])
	}
	tmuxMatch := regexp.MustCompile(`TMUX=([^\s,]+),`).FindStringSubmatch(envLine)
	if tmuxMatch == nil {
		t.Fatalf("no TMUX socket in env line: %q", envLine)
	}
	testSockPath := tmuxMatch[1]
	if testSockPath == otherSock {
		t.Fatalf("test server reused caller's tmux socket %s", otherSock)
	}
	testSockName := filepath.Base(testSockPath)

	// 5. Verify no shell startup hooks ran and no caller XDG_* or ZDOTDIR leaked into the private tmux server.
	for _, marker := range []string{zshMarker, bashMarker} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("caller shell startup hook executed inside private pane: %s exists", marker)
		}
	}
	privateTmux := tmux.NewIsolated(testSockName, "/dev/null")
	tmuxEnv, err := privateTmux.Run("show-environment", "-g")
	if err != nil {
		t.Fatalf("show-environment on private tmux: %v", err)
	}
	for _, forbidden := range []string{"XDG_CONFIG_DIRS=", "XDG_DATA_DIRS=", "XDG_SESSION_ID=", "XDG_CUSTOM_LEAK=", "ZDOTDIR=", "BASH_ENV="} {
		if strings.Contains(tmuxEnv, forbidden) {
			t.Errorf("caller env %q leaked into private tmux environment:\n%s", forbidden, tmuxEnv)
		}
	}
	paneCmds, err := privateTmux.Run("list-panes", "-a", "-F", "#{pane_current_command}")
	if err != nil {
		t.Fatalf("list-panes on private tmux: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(paneCmds), "\n") {
		if strings.TrimSpace(line) != "sleep" {
			t.Errorf("private stand-in pane runs %q, want direct sleep", line)
		}
	}

	// Helper to run dev todo using the exact env printed by dev serve --test.
	runTestTodo := func(argv ...string) string {
		t.Helper()
		full := envLine + " " + tmux.ShellJoin(append([]string{devBin, "todo"}, argv...)...)
		cmd := exec.Command("/bin/sh", "-c", full)
		cmd.Env = append(os.Environ(),
			"PATH="+sentinelBin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"CLAUDECODE=1", "TMUX="+otherTmuxVal, "XDG_STATE_HOME="+liveState,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("test dev todo %v: %v\n%s", argv, err, out)
		}
		return string(out)
	}

	// 6. Test page works without pairing and NEVER sets cookies; card shown, answered, started; new card arrives live.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	doReq := func(c *http.Client, method, u, body string, headers ...string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, u, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(b)
	}

	resp, body := doReq(client, http.MethodGet, testBase+"/v1/health", "")
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 0 {
		t.Fatalf("/v1/health: %d cookies=%v body=%s", resp.StatusCode, resp.Cookies(), body)
	}
	var healthJSON struct {
		OK       bool   `json:"ok"`
		TestMode bool   `json:"test_mode"`
		Version  string `json:"version"`
	}
	if err := json.Unmarshal([]byte(body), &healthJSON); err != nil || healthJSON.OK || !healthJSON.TestMode || healthJSON.Version == "" {
		t.Fatalf("/v1/health decoded=%+v err=%v body=%s", healthJSON, err, body)
	}

	resp, body = doReq(client, http.MethodGet, testBase+"/manager", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `id="test-banner"`) || len(resp.Cookies()) != 0 {
		t.Fatalf("/manager: %d cookies=%v", resp.StatusCode, resp.Cookies())
	}
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/board", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"test_mode": true`) || strings.Contains(body, "LIVE question?") || len(resp.Cookies()) != 0 {
		t.Fatalf("/v1/board initial: %d cookies=%v body=%s", resp.StatusCode, resp.Cookies(), body)
	}
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/manager/state", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"test_mode": true`) || len(resp.Cookies()) != 0 {
		t.Fatalf("/v1/manager/state: %d cookies=%v body=%s", resp.StatusCode, resp.Cookies(), body)
	}
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/manager/limits", "")
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 0 {
		t.Fatalf("/v1/manager/limits: %d cookies=%v body=%s", resp.StatusCode, resp.Cookies(), body)
	}

	// Add ask card to boss-test and manager, plus a plain task to boss-test.
	runTestTodo("--boss", "boss-test", "ask", "TEST Q1?", "--option", "Ship (Recommended)", "--option", "Hold")
	runTestTodo("--boss", "boss-test", "add", "--no-details", "TEST task")
	runTestTodo("--boss", "manager", "ask", "TEST M1?", "--option", "Go (Recommended)", "--option", "Stop")
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/board", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"TEST Q1?"`) || len(resp.Cookies()) != 0 {
		t.Fatalf("/v1/board missing TEST Q1?: %d cookies=%v %s", resp.StatusCode, resp.Cookies(), body)
	}

	// Open SSE stream /v1/events (unpaired) and verify a newly added card arrives live and shows on refreshed /v1/board.
	evResp, err := client.Get(testBase + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = evResp.Body.Close() }()
	if evResp.StatusCode != http.StatusOK || len(evResp.Cookies()) != 0 {
		t.Fatalf("/v1/events: %d cookies=%v", evResp.StatusCode, evResp.Cookies())
	}
	evCh := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(evResp.Body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data: ") {
				evCh <- strings.TrimPrefix(sc.Text(), "data: ")
			}
		}
		close(evCh)
	}()
	var firstTag string
	select {
	case firstTag = <-evCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first SSE board event")
	}
	runTestTodo("--boss", "boss-test", "ask", "TEST Q2 live?", "--option", "Yes (Recommended)", "--option", "No")
	var liveTag string
	deadline := time.After(6 * time.Second)
	for liveTag == "" {
		select {
		case tag, ok := <-evCh:
			if !ok {
				t.Fatal("SSE stream closed before live update")
			}
			if tag != "" && tag != firstTag {
				liveTag = tag
			}
		case <-deadline:
			t.Fatal("timed out waiting for live SSE update after adding TEST Q2 live?")
		}
	}
	_ = evResp.Body.Close()
	// Fetch the board right after the SSE signal and assert it actually contains the newly added card.
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/board", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"TEST Q2 live?"`) || len(resp.Cookies()) != 0 {
		t.Fatalf("board after SSE update (%s) missing TEST Q2 live?: %d cookies=%v\n%s", liveTag, resp.StatusCode, resp.Cookies(), body)
	}

	// Exercise valid answer, valid manager answer, and valid start on the private fixture (all without pairing or cookies).
	resp, body = doReq(client, http.MethodPost, testBase+"/v1/answer",
		`{"boss":"boss-test","id":1,"question":"TEST Q1?","option":"Ship"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1")
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 0 {
		t.Fatalf("POST /v1/answer on test server: %d cookies=%v %s", resp.StatusCode, resp.Cookies(), body)
	}
	resp, body = doReq(client, http.MethodPost, testBase+"/v1/manager/answer",
		`{"boss":"manager","id":1,"question":"TEST M1?","option":"Go"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1")
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 0 {
		t.Fatalf("POST /v1/manager/answer on test server: %d cookies=%v %s", resp.StatusCode, resp.Cookies(), body)
	}
	resp, body = doReq(client, http.MethodPost, testBase+"/v1/start",
		`{"boss":"boss-test","id":2,"text":"TEST task"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1")
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 0 {
		t.Fatalf("POST /v1/start on test server: %d cookies=%v %s", resp.StatusCode, resp.Cookies(), body)
	}

	if out := runTestTodo("--boss", "boss-test", "--json"); !strings.Contains(out, `"answer": "Ship"`) || !strings.Contains(out, `"started"`) {
		t.Fatalf("answered/started items not saved in test boss-test list:\n%s", out)
	}
	if out := runTestTodo("--boss", "manager", "--json"); !strings.Contains(out, `"answer": "Go"`) {
		t.Fatalf("answered item not saved in test manager list:\n%s", out)
	}

	// Assert each delivered note landed in the EXACT private socket-and-session inbox file (never under otherSock's key).
	bossInboxPath := sessionInboxPath(t, privateTmux, testRoot, testSockPath, "boss-test")
	bossInboxData, err := os.ReadFile(bossInboxPath)
	if err != nil {
		t.Fatalf("read exact private boss-test inbox %s: %v (dir=%q)", bossInboxPath, err, listDirFiles(t, filepath.Join(testRoot, "state", "dev", "inbox")))
	}
	if !strings.Contains(string(bossInboxData), "TEST Q1?") || !strings.Contains(string(bossInboxData), "Ship") || !strings.Contains(string(bossInboxData), "TEST task") {
		t.Fatalf("private boss-test inbox %s missing expected notes:\n%s", bossInboxPath, bossInboxData)
	}
	mgrInboxPath := sessionInboxPath(t, privateTmux, testRoot, testSockPath, "manager")
	mgrInboxData, err := os.ReadFile(mgrInboxPath)
	if err != nil {
		t.Fatalf("read exact private manager inbox %s: %v", mgrInboxPath, err)
	}
	if !strings.Contains(string(mgrInboxData), "TEST M1?") || !strings.Contains(string(mgrInboxData), "Go") {
		t.Fatalf("private manager inbox %s missing expected note:\n%s", mgrInboxPath, mgrInboxData)
	}
	if privateInboxFiles := listDirFiles(t, filepath.Join(testRoot, "state", "dev", "inbox")); strings.Contains(privateInboxFiles, config.ServerKey(otherSock)) {
		t.Fatalf("private inbox directory contains files keyed to other socket %s: %q", otherSock, privateInboxFiles)
	}

	// Confirm cookie jar stayed completely empty after every read and mutation.
	if cookies := jar.Cookies(parsedTestURL); len(cookies) != 0 {
		t.Fatalf("test server set cookies in browser jar: %v", cookies)
	}

	// 7. Cross-origin requests refused (403); POST /v1/pair refused (403) and sets no cookie.
	for _, h := range [][]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}} {
		if r, b := doReq(client, http.MethodGet, testBase+"/v1/board", "", h...); r.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin /v1/board %v: %d %s, want 403", h, r.StatusCode, b)
		}
		if r, b := doReq(client, http.MethodGet, testBase+"/v1/manager/state", "", h...); r.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin /v1/manager/state %v: %d %s, want 403", h, r.StatusCode, b)
		}
	}
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/pair", `{"code":"12345678","device":"agent"}`, "Content-Type", "application/json"); r.StatusCode != http.StatusForbidden || len(r.Cookies()) != 0 {
		t.Fatalf("POST /v1/pair on test server: %d cookies=%v body=%s", r.StatusCode, r.Cookies(), b)
	}

	// 8. Request without a cookie, with test server jar, or with forged token gets 401 from normal dev serve.
	for name, c := range map[string]*http.Client{
		"no cookie":       {},
		"test server jar": client,
	} {
		for _, p := range []string{"v1/board", "v1/events", "v1/manager/state"} {
			if r, b := doReq(c, http.MethodGet, normalURL+p, ""); r.StatusCode != http.StatusUnauthorized {
				t.Fatalf("normal dev serve /%s (%s): %d %s, want 401", p, name, r.StatusCode, b)
			}
		}
	}
	if r, b := doReq(&http.Client{}, http.MethodGet, normalURL+"v1/board", "", "Authorization", "Bearer test"); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("normal dev serve /v1/board (forged bearer): %d %s, want 401", r.StatusCode, b)
	}

	// 9. Isolation: message, live-item answer/start, and clear never reach `other`'s recognized manager, lists, logs, inbox, or handoff dir.
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/manager/send",
		`{"client_msg_id":"m1","text":"hello live?"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1"); r.StatusCode != http.StatusOK || !strings.Contains(b, `"state": "queued"`) || !strings.Contains(b, `"wait_reason": "offline"`) {
		t.Fatalf("POST /v1/manager/send: %d %s, want 200 queued offline (must not resolve other's recognized manager)", r.StatusCode, b)
	}
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/answer",
		`{"boss":"boss-test","id":1,"question":"LIVE question?","option":"Keep"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1"); r.StatusCode == http.StatusOK {
		t.Fatalf("POST /v1/answer for LIVE question unexpectedly succeeded: %d %s", r.StatusCode, b)
	}
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/start",
		`{"boss":"boss-test","id":2,"text":"LIVE task"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1"); r.StatusCode == http.StatusOK {
		t.Fatalf("POST /v1/start for LIVE task unexpectedly succeeded: %d %s", r.StatusCode, b)
	}
	if r, b := doReq(client, http.MethodGet, testBase+"/v1/manager/clear", ""); r.StatusCode != http.StatusOK || !strings.Contains(b, "test server runs no real agent") {
		t.Fatalf("GET /v1/manager/clear: %d %s, want 200 with test-server reason", r.StatusCode, b)
	}
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/manager/clear", "", "X-Dev-Page", "1"); r.StatusCode != http.StatusConflict {
		t.Fatalf("POST /v1/manager/clear: %d %s, want 409", r.StatusCode, b)
	}

	// Verify no real agent, notifier, or clear launcher ran (lock/status/clear.log stay absent in both state dirs),
	// and other's unblocked manager pane/logs/inbox/handoff are untouched.
	if got, err := os.ReadFile(launchSentinel); err == nil {
		t.Fatalf("forbidden agent/notifier was launched:\n%s", got)
	}
	if got, _ := os.ReadFile(otherBossLog); string(got) != string(origBossLog) {
		t.Fatalf("other server boss-test log changed:\nbefore: %q\nafter:  %q", origBossLog, got)
	}
	if got, _ := os.ReadFile(otherMgrLog); string(got) != string(origMgrLog) {
		t.Fatalf("other server manager log changed:\nbefore: %q\nafter:  %q", origMgrLog, got)
	}
	if got := other.T("capture-pane", "-p", "-t", otherMgrPane); got != origMgrPane {
		t.Fatalf("other server manager pane changed:\nbefore:\n%s\nafter:\n%s", origMgrPane, got)
	}
	if got := listDirFiles(t, filepath.Join(liveState, "dev", "inbox")); got != origLiveInbox {
		t.Fatalf("other server inbox changed: before=%q after=%q", origLiveInbox, got)
	}
	if got := listDirFiles(t, filepath.Join(liveState, "dev", "handoff")); got != origLiveHandoff {
		t.Fatalf("other server handoff dir changed: before=%q after=%q", origLiveHandoff, got)
	}
	if got := listDirFiles(t, filepath.Join(testRoot, "state", "dev", "handoff")); got != "" {
		t.Fatalf("test server launched clear / wrote handoff files: %q", got)
	}

	// Verify other server's lists are completely untouched too.
	otherListJSON := runOtherDev([]string{"TMUX_PANE=", "CLAUDECODE="}, "todo", "--all", "--json")
	var otherLists []struct {
		Boss  string `json:"boss"`
		Items []struct {
			Text    string `json:"text"`
			Done    bool   `json:"done"`
			Answer  string `json:"answer"`
			Started any    `json:"started"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(otherListJSON), &otherLists); err != nil {
		t.Fatalf("decode other lists: %v\n%s", err, otherListJSON)
	}
	foundLiveQ, foundLiveTask := false, false
	for _, l := range otherLists {
		for _, it := range l.Items {
			switch it.Text {
			case "LIVE question?":
				foundLiveQ = true
				if it.Done || it.Answer != "" {
					t.Fatalf("LIVE question? was modified on other server: %+v", it)
				}
			case "LIVE task":
				foundLiveTask = true
				if it.Done || it.Started != nil {
					t.Fatalf("LIVE task was modified on other server: %+v", it)
				}
			}
		}
	}
	if !foundLiveQ || !foundLiveTask {
		t.Fatalf("expected LIVE items intact on other server: q=%v task=%v\n%s", foundLiveQ, foundLiveTask, otherListJSON)
	}

	// 10. dev serve pair stays refused in an agent's session; NO discovery/auth artifacts (including legacy addr.json) written.
	pairCmd := exec.Command(devBin, "serve", "pair")
	pairCmd.Env = other.scriptEnv("CLAUDECODE=1", "XDG_STATE_HOME="+filepath.Join(testRoot, "state"))
	if out, err := pairCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "refused in an agent's session") {
		t.Fatalf("dev serve pair under CLAUDECODE=1: err=%v out=%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(testRoot, "state", "dev", "serve")); !os.IsNotExist(err) {
		t.Fatalf("test server created serve auth/discovery dir: %v", listDirFiles(t, filepath.Join(testRoot, "state", "dev", "serve")))
	}
	if _, err := os.Stat(filepath.Join(liveState, "dev", "serve", "addr.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected legacy live serve/addr.json exists (err=%v)", err)
	}
	liveAddrFiles := listDirFiles(t, filepath.Join(liveState, "dev", "serve", "addr"))
	if strings.Contains(liveAddrFiles, ap.String()) {
		t.Fatalf("test server %s wrote address record into live dir: %q", ap, liveAddrFiles)
	}
	if got, err := serve.Served(filepath.Join(testRoot, "state", "dev", "serve"), func(netip.Addr) bool { return true }, time.Second); !errors.Is(err, serve.ErrNotRunning) || len(got) != 0 {
		t.Fatalf("Served(testState) = (%v, %v), want ErrNotRunning", got, err)
	}
	if got, err := serve.Served(filepath.Join(liveState, "dev", "serve"), func(netip.Addr) bool { return true }, time.Second); err == nil {
		for _, r := range got {
			if r.Addr == ap {
				t.Fatalf("test server %s appeared in live Served() list %v", ap, got)
			}
		}
	}

	// 11. Repoint the caller's TMPDIR symlink to parentB with a same-named decoy directory, then stop with SIGTERM.
	// Cleanup must remove only the original canonical directory in parentA and leave parentB's decoy intact.
	decoyDir := filepath.Join(parentB, filepath.Base(testRoot))
	decoyFile := filepath.Join(decoyDir, "decoy.txt")
	if err := os.MkdirAll(decoyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, decoyFile, "must not be deleted\n")
	if err := os.Remove(mutableTmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parentB, mutableTmp); err != nil {
		t.Fatal(err)
	}

	if err := srv.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := srv.Wait(); err != nil {
		t.Fatalf("dev serve --test exit on SIGTERM: %v; stderr: %s", err, stderr.String())
	}
	stopped = true

	if _, err := privateTmux.Run("has-session"); err == nil {
		t.Fatalf("private tmux server %s still running after SIGTERM", testSockName)
	}
	if _, err := os.Stat(testRoot); !os.IsNotExist(err) {
		t.Fatalf("testRoot %s still exists after SIGTERM (err=%v)", testRoot, err)
	}
	if got, err := os.ReadFile(decoyFile); err != nil || string(got) != "must not be deleted\n" {
		t.Fatalf("cleanup followed repointed parent symlink and damaged decoy: %q err=%v", got, err)
	}
	// Live dir and other tmux server are still intact.
	if _, err := os.Stat(filepath.Join(liveState, "dev")); err != nil {
		t.Fatalf("liveState was damaged: %v", err)
	}
	other.T("has-session", "-t", "=boss-test:")

	// 12. Verify cleanup safety when the ACTUAL scratch directory entry itself is replaced with a symlink to a victim dir.
	victimDir := filepath.Join(tmp, "victim-dir")
	if err := os.MkdirAll(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	victimFile := filepath.Join(victimDir, "keep.txt")
	writeFile(t, victimFile, "victim must survive\n")

	srv2 := exec.Command(devBin, "serve", "--test")
	srv2.Env = other.scriptEnv("TMPDIR=" + parentA)
	stdout2, err := srv2.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv2.Start(); err != nil {
		t.Fatal(err)
	}
	stopped2 := false
	var testSock2 string
	t.Cleanup(func() {
		if !stopped2 {
			_ = srv2.Process.Signal(syscall.SIGTERM)
			_ = srv2.Wait()
		}
		if testSock2 != "" {
			_, _ = tmux.NewIsolated(testSock2, "/dev/null").Run("kill-server")
		}
	})
	rd2 := bufio.NewReader(stdout2)
	var lines2 []string
	for range 5 {
		l, err := rd2.ReadString('\n')
		if err != nil {
			t.Fatalf("reading second dev serve --test output: %v", err)
		}
		lines2 = append(lines2, strings.TrimSpace(l))
	}
	go func() { _, _ = io.Copy(io.Discard, rd2) }()
	m2 := regexp.MustCompile(`isolated data in (\S+)`).FindStringSubmatch(lines2[1])
	if m2 == nil {
		t.Fatalf("unexpected second server line 2: %q", lines2[1])
	}
	testRoot2 := m2[1]
	tMatch2 := regexp.MustCompile(`TMUX=([^\s,]+),`).FindStringSubmatch(lines2[2])
	if tMatch2 == nil {
		t.Fatalf("unexpected second server env line: %q", lines2[2])
	}
	testSock2 = filepath.Base(tMatch2[1])

	// Move the actual scratch directory aside and put a symlink to victimDir at its exact path.
	moved2 := filepath.Join(tmp, "moved-testroot-2")
	if err := os.Rename(testRoot2, moved2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, testRoot2); err != nil {
		t.Fatal(err)
	}

	if err := srv2.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := srv2.Wait(); err != nil {
		t.Fatalf("second dev serve --test exit on SIGTERM: %v", err)
	}
	stopped2 = true
	if _, err := tmux.NewIsolated(testSock2, "/dev/null").Run("has-session"); err == nil {
		t.Fatalf("second private tmux server %s still running after SIGTERM", testSock2)
	}
	if got, err := os.ReadFile(victimFile); err != nil || string(got) != "victim must survive\n" {
		t.Fatalf("cleanup followed replaced scratch entry symlink and damaged victim: %q err=%v", got, err)
	}
	if got := listDirFiles(t, moved2); got != "" {
		t.Fatalf("original scratch inode at %s was not emptied via rootFD: %q", moved2, got)
	}
}

func sameDirPath(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

func sessionInboxPath(t *testing.T, tm *tmux.Client, testRoot, sockPath, session string) string {
	t.Helper()
	out, err := tm.Run("display-message", "-p", "-t", tmux.SessionTarget(session), "#{session_id}-#{session_created}")
	if err != nil {
		t.Fatalf("session id for %s: %v", session, err)
	}
	sessKey := regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(strings.TrimSpace(out), "_")
	name := strings.Trim(config.ServerKey(sockPath)+"-"+sessKey, "_") + ".json"
	return filepath.Join(testRoot, "state", "dev", "inbox", name)
}

func listDirFiles(t *testing.T, dir string) string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		names = append(names, rel)
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return strings.Join(names, ",")
}
