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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// TestServeTestMode verifies every contract requirement end-to-end:
// - works without pairing: card shown, answered, saved in test list; new card arrives live via SSE
// - normal dev serve returns 401 without cookie and with anything the test server gave out
// - refuses port 8417, non-loopback addresses, and the live data directory (also via symlink or XDG_STATE_HOME)
// - isolated from caller's TMUX, TMUX_TMPDIR, and XDG_* (message, answer, start, clear never reach another server)
// - dev serve pair stays refused in an agent's session and never finds the test server
// - cross-origin requests are refused (403)
// - stopping ends only its private tmux server and removes only the directory it created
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
	other.T("new-session", "-d", "-s", "manager", "bash", script, "", filepath.Join(tmp, "other-mgr.log"))
	other.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	other.T("new-session", "-d", "-s", "boss-test", "bash", script, "", filepath.Join(tmp, "other-boss.log"))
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

	// 2. Verify CLI refusals: port 8417, non-loopback, live data dir (direct, symlink, XDG_STATE_HOME).
	linkLive := filepath.Join(tmp, "link-live-state")
	if err := os.Symlink(filepath.Join(liveState, "dev"), linkLive); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		env  []string
		args []string
	}{
		{"port 8417", nil, []string{"serve", "--test", "--addr", "127.0.0.1:8417"}},
		{"non-loopback LAN", nil, []string{"serve", "--test", "--addr", "192.168.1.9:9431"}},
		{"non-loopback tailnet", nil, []string{"serve", "--test", "--addr", "100.64.0.9:9431"}},
		{"TMPDIR is XDG_STATE_HOME/dev", []string{"XDG_STATE_HOME=" + liveState, "TMPDIR=" + filepath.Join(liveState, "dev")}, []string{"serve", "--test"}},
		{"TMPDIR is symlink to live state", []string{"XDG_STATE_HOME=" + liveState, "TMPDIR=" + linkLive}, []string{"serve", "--test"}},
	} {
		cmd := exec.Command(devBin, tc.args...)
		cmd.Env = other.scriptEnv(tc.env...)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("%s: expected refusal, got success:\n%s", tc.name, out)
		}
	}

	// 3. Start dev serve --test with poisoned caller env (pointing TMUX, TMUX_TMPDIR, XDG_* at other + CLAUDECODE=1).
	otherSock := other.socketPath()
	otherTmuxVal := otherSock + ",99999,0"
	srv := exec.Command(devBin, "serve", "--test")
	srv.Env = other.scriptEnv(
		"TMUX="+otherTmuxVal,
		"TMUX_TMPDIR="+filepath.Dir(otherSock),
		"XDG_STATE_HOME="+liveState,
		"XDG_CONFIG_HOME="+liveConfig,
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
	ap := netip.MustParseAddrPort("127.0.0.1:" + urlMatch[1])
	if !ap.Addr().IsLoopback() || ap.Port() == serve.DefaultPort {
		t.Fatalf("disallowed test addr: %s", ap)
	}

	rootMatch := regexp.MustCompile(`isolated data in (\S+)`).FindStringSubmatch(lines[1])
	if rootMatch == nil {
		t.Fatalf("unexpected line 2: %q", lines[1])
	}
	testRoot := rootMatch[1]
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

	// 4. Test page works without pairing; card shown, answered, saved in test list; new card arrives live.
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
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"test_mode": true`) || len(resp.Cookies()) != 0 {
		t.Fatalf("/v1/health: %d cookies=%v body=%s", resp.StatusCode, resp.Cookies(), body)
	}
	resp, body = doReq(client, http.MethodGet, testBase+"/manager", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `id="test-banner"`) || len(resp.Cookies()) != 0 {
		t.Fatalf("/manager: %d cookies=%v", resp.StatusCode, resp.Cookies())
	}
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/board", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"test_mode": true`) || strings.Contains(body, "LIVE question?") {
		t.Fatalf("/v1/board initial: %d body=%s", resp.StatusCode, body)
	}

	// Add ask card to test server and verify it shows on /v1/board.
	runTestTodo("--boss", "boss-test", "ask", "TEST Q1?", "--option", "Ship (Recommended)", "--option", "Hold")
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/board", "")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"TEST Q1?"`) {
		t.Fatalf("/v1/board missing TEST Q1?: %d %s", resp.StatusCode, body)
	}

	// Open SSE stream /v1/events (unpaired) and verify a newly added card arrives live.
	evResp, err := client.Get(testBase + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = evResp.Body.Close() }()
	if evResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/events: %d", evResp.StatusCode)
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
	gotLiveUpdate := false
	deadline := time.After(6 * time.Second)
	for !gotLiveUpdate {
		select {
		case tag, ok := <-evCh:
			if !ok {
				t.Fatal("SSE stream closed before live update")
			}
			if tag != "" && tag != firstTag {
				gotLiveUpdate = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for live SSE update after adding TEST Q2 live?")
		}
	}
	_ = evResp.Body.Close()

	// Answer TEST Q1? without pairing and confirm it is saved in the test list.
	resp, body = doReq(client, http.MethodPost, testBase+"/v1/answer",
		`{"boss":"boss-test","id":1,"question":"TEST Q1?","option":"Ship"}`,
		"Content-Type", "application/json", "X-Dev-Page", "1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/answer on test server: %d %s", resp.StatusCode, body)
	}
	resp, body = doReq(client, http.MethodGet, testBase+"/v1/board", "")
	if !strings.Contains(body, `"answer": "Ship"`) {
		t.Fatalf("answered card not saved in test board:\n%s", body)
	}
	if out := runTestTodo("--boss", "boss-test", "--json"); !strings.Contains(out, `"answer": "Ship"`) {
		t.Fatalf("answered card not saved in test todo list:\n%s", out)
	}

	// 5. Cross-origin requests refused (403); POST /v1/pair refused (403) and sets no cookie.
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

	// 6. Request without a cookie, and with the client/jar from the test server, gets 401 from normal dev serve.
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

	// 7. Isolation: message, answer, start, and clear on test server never reach `other` tmux server or its lists.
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

	// Confirm `other`'s list is completely untouched: LIVE question? still open, LIVE task not started.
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

	// 8. dev serve pair is still refused in an agent's session and never finds the test server.
	pairCmd := exec.Command(devBin, "serve", "pair")
	pairCmd.Env = other.scriptEnv("CLAUDECODE=1", "XDG_STATE_HOME="+filepath.Join(testRoot, "state"))
	if out, err := pairCmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "refused in an agent's session") {
		t.Fatalf("dev serve pair under CLAUDECODE=1: err=%v out=%s", err, out)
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

	// 9. Stopping ends its private tmux server and removes only the directory it made.
	if err := srv.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := srv.Wait(); err != nil {
		t.Fatalf("dev serve --test exit on SIGTERM: %v; stderr: %s", err, stderr.String())
	}
	stopped = true

	if _, err := tmux.NewIsolated(testSockName, "/dev/null").Run("has-session"); err == nil {
		t.Fatalf("private tmux server %s still running after SIGTERM", testSockName)
	}
	if _, err := os.Stat(testRoot); !os.IsNotExist(err) {
		t.Fatalf("testRoot %s still exists after SIGTERM (err=%v)", testRoot, err)
	}
	// Live dir and other tmux server are still intact.
	if _, err := os.Stat(filepath.Join(liveState, "dev")); err != nil {
		t.Fatalf("liveState was damaged: %v", err)
	}
	other.T("has-session", "-t", "=boss-test:")
}
