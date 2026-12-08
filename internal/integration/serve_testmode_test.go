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
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// TestServeTestMode verifies every contract requirement and review regression end-to-end:
// - works without pairing: card shown, answered, saved in test list; new card arrives live via SSE + refreshed board
// - never sets cookies on any read or mutation; normal dev serve returns 401 without cookie, with test jar, or with forged token
// - refuses port 8417, non-loopback addresses, and live data dir (direct, symlink, XDG_STATE_HOME, case alias) before creating anything
// - private panes exec sleep directly with zero shell startup hooks (.zshenv / BASH_ENV) and zero leaked XDG_* env vars
// - valid answer, manager answer, start, send, and clear never touch another tmux server's lists, logs, inbox, or handoff dir
// - dev serve pair stays refused in an agent's session; no discovery records written to either live or test state dirs; health omits ok:true
// - cross-origin requests are refused (403)
// - cleanup uses the canonical directory created on disk even if the caller's TMPDIR symlink is repointed while running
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

	// 1. Set up a separate "live" tmux server with a manager and boss-test + a normal dev serve.
	other := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n",
		"XDG_STATE_HOME="+liveState, "XDG_CONFIG_HOME="+liveConfig)
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	otherMgrLog := filepath.Join(tmp, "other-mgr.log")
	otherBossLog := filepath.Join(tmp, "other-boss.log")
	other.T("new-session", "-d", "-s", "manager", "bash", script, "", otherMgrLog)
	other.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	other.T("new-session", "-d", "-s", "boss-test", "bash", script, "", otherBossLog)
	other.T("set-option", "-t", "=boss-test:", "@dev_herd", "1")
	otherBossPane := other.T("display", "-t", "=boss-test:", "-p", "#{pane_id}")

	runOtherDev := func(env []string, argv ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = other.scriptEnv(env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("other dev %v: %v\n%s", argv, err, out)
		}
		return string(out)
	}
	otherBossEnv := []string{"TMUX_PANE=" + otherBossPane, "CLAUDECODE=1"}
	runOtherDev(otherBossEnv, "todo", "ask", "LIVE question?", "--option", "Keep (Recommended)", "--option", "Drop")
	runOtherDev(otherBossEnv, "todo", "add", "--no-details", "LIVE task")

	normalURL, _ := runServe(t, other, "TMUX_PANE=", "CLAUDECODE=")

	// Snapshot live server logs, inbox, and handoff directories before exercising the test server.
	origBossLog, _ := os.ReadFile(otherBossLog)
	origMgrLog, _ := os.ReadFile(otherMgrLog)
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
	if runtime.GOOS == "darwin" {
		refusalCases = append(refusalCases, struct {
			name string
			env  []string
			args []string
		}{
			"TMPDIR is case alias of live state",
			[]string{"XDG_STATE_HOME=" + liveState, "TMPDIR=" + filepath.Join(tmp, "LIVE-STATE", "DEV")},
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

	// 3. Prepare shell-startup trap (.zshenv + BASH_ENV) and mutable TMPDIR parent symlink.
	trapDir := filepath.Join(tmp, "shell-trap")
	if err := os.MkdirAll(trapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	zshMarker := filepath.Join(trapDir, "zshenv-ran")
	bashMarker := filepath.Join(trapDir, "bashenv-ran")
	writeFile(t, filepath.Join(trapDir, ".zshenv"), "touch "+tmux.ShellJoin(zshMarker)+"\n")
	bashEnvFile := filepath.Join(trapDir, "bashenv.sh")
	writeFile(t, bashEnvFile, "touch "+tmux.ShellJoin(bashMarker)+"\n")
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
		cmd.Env = append(os.Environ(), "CLAUDECODE=1", "TMUX="+otherTmuxVal, "XDG_STATE_HOME="+liveState)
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
	// Confirm delivery actually hit the private server's inbox.
	if privateInbox := listDirFiles(t, filepath.Join(testRoot, "state", "dev", "inbox")); privateInbox == "" {
		t.Fatalf("expected private inbox delivery files under %s", filepath.Join(testRoot, "state", "dev", "inbox"))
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

	// 9. Isolation: message, live-item answer/start, and clear never touch `other` server's lists, logs, inbox, or handoff dir.
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/manager/send",
		`{"client_msg_id":"m1","text":"hello live?"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1"); r.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /v1/manager/send: %d %s, want 404", r.StatusCode, b)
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
	if r, b := doReq(client, http.MethodPost, testBase+"/v1/manager/clear", "", "X-Dev-Page", "1"); r.StatusCode != http.StatusConflict {
		t.Fatalf("POST /v1/manager/clear: %d %s, want 409", r.StatusCode, b)
	}

	// Verify other server's pane logs, inbox, and handoff dir are completely untouched before querying other's lists,
	// and confirm no clear launched anywhere.
	if got, _ := os.ReadFile(otherBossLog); string(got) != string(origBossLog) {
		t.Fatalf("other server boss-test log changed:\nbefore: %q\nafter:  %q", origBossLog, got)
	}
	if got, _ := os.ReadFile(otherMgrLog); string(got) != string(origMgrLog) {
		t.Fatalf("other server manager log changed:\nbefore: %q\nafter:  %q", origMgrLog, got)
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

	// 10. dev serve pair stays refused in an agent's session; NO discovery/auth artifacts written to either directory.
	pairCmd := exec.Command(devBin, "serve", "pair")
	pairCmd.Env = other.scriptEnv("CLAUDECODE=1", "XDG_STATE_HOME="+filepath.Join(testRoot, "state"))
	if out, err := pairCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "refused in an agent's session") {
		t.Fatalf("dev serve pair under CLAUDECODE=1: err=%v out=%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(testRoot, "state", "dev", "serve")); !os.IsNotExist(err) {
		t.Fatalf("test server created serve auth/discovery dir: %v", listDirFiles(t, filepath.Join(testRoot, "state", "dev", "serve")))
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
