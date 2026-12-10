//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
)

const stubManagerScript = `stty -echo 2>/dev/null || true
rule=$(printf '─%.0s' $(seq 40))
last_mode=""
draw() {
  mode="$1"
  printf '\033[2J\033[H'
  printf '\033[38;5;244m%s\033[39m\n' "$rule"
  case "$mode" in
    draft)
      printf '❯\302\240user draft in terminal\n'
      printf '\033[38;5;244m%s\033[39m\n' "$rule"
      ;;
    working)
      printf '❯\302\240\033[2mTry "fix it"\033[0m\n'
      printf '\033[38;5;244m%s\033[39m\n' "$rule"
      printf '  esc to interrupt\n'
      ;;
    *)
      printf '❯\302\240\033[2mTry "fix it"\033[0m\n'
      printf '\033[38;5;244m%s\033[39m\n' "$rule"
      ;;
  esac
}
while true; do
  mode=$(cat "$1" 2>/dev/null || echo idle)
  if [ "$mode" != "$last_mode" ]; then
    draw "$mode"
    last_mode="$mode"
  fi
  if IFS= read -r -t 1 line; then
    printf 'working' > "$1"
    draw "working"
    last_mode="working"
    printf '{"hook_event_name":"UserPromptSubmit"}' | "$3" state working >/dev/null 2>&1 || true
    msg="$line"
    while IFS= read -r -t 1 extra; do
      msg="${msg}"$'\n'"${extra}"
    done
    printf '===MSG===\n%s\n===END===\n' "$msg" >> "$2"
  fi
done
`

func pairManagerClient(t *testing.T, stateDir, url string) *http.Client {
	t.Helper()
	code, err := serve.NewScopedCode(filepath.Join(stateDir, "dev", "serve"), []string{serve.ScopeBoard, serve.ScopeManager}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	resp, err := c.Post(url+"v1/pair", "application/json", strings.NewReader(`{"code":"`+code+`","device":"mgr-test"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair manager client: %d", resp.StatusCode)
	}
	return c
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func readStubMessages(logPath string) []string {
	data, err := os.ReadFile(logPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, block := range strings.Split(string(data), "===MSG===\n")[1:] {
		body, _, ok := strings.Cut(block, "\n===END===")
		if !ok {
			continue
		}
		body = strings.ReplaceAll(body, "\x1b[200~", "")
		body = strings.ReplaceAll(body, "\x1b[201~", "")
		out = append(out, strings.TrimSpace(body))
	}
	return out
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func TestManagerQueuePrivateTmuxFIFO(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @dev_restored 1\n", "XDG_STATE_HOME="+stateDir)

	modeFile := filepath.Join(tmp, "mode")
	logFile := filepath.Join(tmp, "manager.log")
	script := filepath.Join(tmp, "mgr.sh")
	writeFile(t, modeFile, "working")
	writeFile(t, script, stubManagerScript)

	s.T("new-session", "-d", "-s", sidebar.Manager, "bash", script, modeFile, logFile, devBin)
	s.T("set-option", "-t", "="+sidebar.Manager+":", "@dev_herd", "1")
	pane := s.T("display", "-t", "="+sidebar.Manager+":", "-p", "#{pane_id}")

	setState := func(status, event string) {
		t.Helper()
		cmd := exec.Command(devBin, "state", status)
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"` + event + `"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dev state %s (%s): %v %s", status, event, err, out)
		}
	}
	setState("idle", "SessionStart")
	setState("working", "UserPromptSubmit")

	waitForCondition(t, 5*time.Second, "stub pane draws working screen", func() bool {
		capOut, _ := s.Try("capture-pane", "-p", "-t", pane)
		return strings.Contains(capOut, "esc to interrupt")
	})

	url, _ := runServe(t, s, "TMUX_PANE=", "CLAUDECODE=")
	client := pairManagerClient(t, stateDir, url)

	getState := func() (serve.ManagerState, string) {
		t.Helper()
		resp, err := client.Get(url + "v1/manager/state")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/manager/state = %d %s", resp.StatusCode, body)
		}
		var st serve.ManagerState
		if err := json.Unmarshal(body, &st); err != nil {
			t.Fatal(err)
		}
		return st, string(body)
	}

	// 1. Send message #1 (text) while manager is working -> queued at pos 1.
	req1, _ := http.NewRequest(http.MethodPost, url+"v1/manager/send", strings.NewReader(`{"client_msg_id":"it-fifo-1","text":"first queued task"}`))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("X-Dev-Page", "1")
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	var res1 serve.ManagerSendResult
	_ = json.NewDecoder(resp1.Body).Decode(&res1)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || res1.State != "queued" || res1.QueuePosition != 1 || res1.WaitReason != "working" {
		t.Fatalf("send #1 = %d %+v, want 200 queued pos 1 working", resp1.StatusCode, res1)
	}

	// 2. Send message #2 (text + PNG image via multipart) while manager is working -> queued at pos 2.
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	_ = mw.WriteField("client_msg_id", "it-fifo-2")
	_ = mw.WriteField("text", "second task with shot")
	fw, err := mw.CreateFormFile("images", "shot.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(tinyPNG(t))
	_ = mw.Close()

	req2, _ := http.NewRequest(http.MethodPost, url+"v1/manager/send", &bodyBuf)
	req2.Header.Set("Content-Type", mw.FormDataContentType())
	req2.Header.Set("X-Dev-Page", "1")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var res2 serve.ManagerSendResult
	_ = json.NewDecoder(resp2.Body).Decode(&res2)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || res2.State != "queued" || res2.QueuePosition != 2 || res2.WaitReason != "working" {
		t.Fatalf("send #2 = %d %+v, want 200 queued pos 2 working", resp2.StatusCode, res2)
	}

	// Verify /v1/manager/state exposes both queued items with NO local path leaks.
	st, rawState := getState()
	if len(st.Queue) != 2 || st.QueueWaitReason != "working" || st.Queue[0].ImageCount != 0 || st.Queue[1].ImageCount != 1 {
		t.Fatalf("manager state queue = %+v, wait_reason=%q", st.Queue, st.QueueWaitReason)
	}
	if strings.Contains(rawState, stateDir) || strings.Contains(rawState, "screenshots/") {
		t.Fatalf("/v1/manager/state leaked local image path: %s", rawState)
	}

	// 3. Switch manager pane to idle -> ONLY message #1 drains first; #2 stays queued while manager works on #1!
	writeFile(t, modeFile, "idle")
	setState("idle", "Stop")

	waitForCondition(t, 8*time.Second, "message #1 drained to manager pane", func() bool {
		msgs := readStubMessages(logFile)
		return len(msgs) >= 1 && strings.Contains(msgs[0], "first queued task")
	})

	// Wait briefly and confirm strict 1-by-1 FIFO: message #2 has NOT been delivered while #1 is working.
	time.Sleep(1500 * time.Millisecond)
	msgs := readStubMessages(logFile)
	if len(msgs) != 1 {
		t.Fatalf("strict 1-by-1 FIFO violated: got %d messages before turn #1 ended: %q", len(msgs), msgs)
	}
	st, _ = getState()
	if len(st.Queue) != 1 || st.Queue[0].ClientMsgID != "it-fifo-2" || st.QueueWaitReason != "working" {
		t.Fatalf("expected only #2 queued while #1 works, got queue=%+v wait=%q", st.Queue, st.QueueWaitReason)
	}

	// 4. Switch manager pane back to idle -> message #2 (text + saved screenshot path) drains next!
	writeFile(t, modeFile, "idle")
	setState("idle", "Stop")

	waitForCondition(t, 8*time.Second, "message #2 drained and queue emptied", func() bool {
		m := readStubMessages(logFile)
		s2, _ := getState()
		return len(m) == 2 && len(s2.Queue) == 0
	})
	msgs = readStubMessages(logFile)
	if !strings.Contains(msgs[0], "first queued task") || !strings.Contains(msgs[1], "second task with shot") || !strings.Contains(msgs[1], ".png") {
		t.Fatalf("FIFO delivered messages = %q", msgs)
	}
}

func TestManagerQueuePrivateTmuxTerminalDraftPreserved(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @dev_restored 1\n", "XDG_STATE_HOME="+stateDir)

	modeFile := filepath.Join(tmp, "mode")
	logFile := filepath.Join(tmp, "manager.log")
	script := filepath.Join(tmp, "mgr.sh")
	writeFile(t, modeFile, "draft")
	writeFile(t, script, stubManagerScript)

	s.T("new-session", "-d", "-s", sidebar.Manager, "bash", script, modeFile, logFile, devBin)
	s.T("set-option", "-t", "="+sidebar.Manager+":", "@dev_herd", "1")
	pane := s.T("display", "-t", "="+sidebar.Manager+":", "-p", "#{pane_id}")

	cmd := exec.Command(devBin, "state", "idle")
	cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart"}`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("SessionStart: %v %s", err, out)
	}
	waitForCondition(t, 5*time.Second, "stub pane draws terminal draft", func() bool {
		capOut, _ := s.Try("capture-pane", "-p", "-t", pane)
		return strings.Contains(capOut, "user draft in terminal")
	})

	url, _ := runServe(t, s, "TMUX_PANE=", "CLAUDECODE=")
	client := pairManagerClient(t, stateDir, url)

	// Send while terminal has an unsent user draft -> queues with wait_reason=terminal_draft!
	req, _ := http.NewRequest(http.MethodPost, url+"v1/manager/send", strings.NewReader(`{"client_msg_id":"it-draft-1","text":"wait for clear terminal"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dev-Page", "1")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var res serve.ManagerSendResult
	_ = json.NewDecoder(resp.Body).Decode(&res)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || res.State != "queued" || res.WaitReason != "terminal_draft" {
		t.Fatalf("send during draft = %d %+v, want 200 queued terminal_draft", resp.StatusCode, res)
	}

	// Verify over 1.5s that the draft is NEVER overwritten and nothing is pasted into the pane.
	time.Sleep(1500 * time.Millisecond)
	if msgs := readStubMessages(logFile); len(msgs) != 0 {
		t.Fatalf("drainer overwrote terminal draft! received: %q", msgs)
	}
	capOut := s.T("capture-pane", "-p", "-t", pane)
	if !strings.Contains(capOut, "user draft in terminal") {
		t.Fatalf("terminal draft disappeared from pane:\n%s", capOut)
	}

	// Clear the draft -> queued message drains automatically!
	writeFile(t, modeFile, "idle")
	waitForCondition(t, 8*time.Second, "message drains once draft is cleared", func() bool {
		msgs := readStubMessages(logFile)
		return len(msgs) == 1 && strings.Contains(msgs[0], "wait for clear terminal")
	})
}

func TestManagerQueuePrivateTmuxSurvivesServerRestart(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @dev_restored 1\n", "XDG_STATE_HOME="+stateDir)

	modeFile := filepath.Join(tmp, "mode")
	logFile := filepath.Join(tmp, "manager.log")
	script := filepath.Join(tmp, "mgr.sh")
	writeFile(t, modeFile, "working")
	writeFile(t, script, stubManagerScript)

	s.T("new-session", "-d", "-s", sidebar.Manager, "bash", script, modeFile, logFile, devBin)
	s.T("set-option", "-t", "="+sidebar.Manager+":", "@dev_herd", "1")
	pane := s.T("display", "-t", "="+sidebar.Manager+":", "-p", "#{pane_id}")

	setState := func(status, event string) {
		t.Helper()
		cmd := exec.Command(devBin, "state", status)
		cmd.Env = s.scriptEnv("TMUX_PANE=" + pane)
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"` + event + `"}`)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dev state %s: %v %s", status, err, out)
		}
	}
	setState("idle", "SessionStart")
	setState("working", "UserPromptSubmit")

	waitForCondition(t, 5*time.Second, "stub pane draws working screen", func() bool {
		capOut, _ := s.Try("capture-pane", "-p", "-t", pane)
		return strings.Contains(capOut, "esc to interrupt")
	})

	// Start server instance #1 and enqueue a message while working.
	url1, srv1 := runServe(t, s, "TMUX_PANE=", "CLAUDECODE=")
	client1 := pairManagerClient(t, stateDir, url1)

	req, _ := http.NewRequest(http.MethodPost, url1+"v1/manager/send", strings.NewReader(`{"client_msg_id":"it-restart-1","text":"survive restart"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dev-Page", "1")
	resp, err := client1.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var res serve.ManagerSendResult
	_ = json.NewDecoder(resp.Body).Decode(&res)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || res.State != "queued" {
		t.Fatalf("send before restart = %d %+v", resp.StatusCode, res)
	}

	// Kill server instance #1 completely.
	_ = srv1.Process.Kill()
	_ = srv1.Wait()

	// Switch manager to idle while server is down, then start server instance #2 on the same stateDir & tmux server!
	writeFile(t, modeFile, "idle")
	setState("idle", "Stop")

	url2, _ := runServe(t, s, "TMUX_PANE=", "CLAUDECODE=")
	client2 := pairManagerClient(t, stateDir, url2)

	// Server #2 must load the persisted queue from disk and auto-drain immediately without any browser request!
	waitForCondition(t, 8*time.Second, "restarted server auto-drains persisted message", func() bool {
		msgs := readStubMessages(logFile)
		return len(msgs) == 1 && strings.Contains(msgs[0], "survive restart")
	})

	respSt, err := client2.Get(url2 + "v1/manager/state")
	if err != nil {
		t.Fatal(err)
	}
	var st serve.ManagerState
	_ = json.NewDecoder(respSt.Body).Decode(&st)
	_ = respSt.Body.Close()
	if len(st.Queue) != 0 {
		t.Fatalf("queue after restart auto-drain = %+v, want empty", st.Queue)
	}
}
