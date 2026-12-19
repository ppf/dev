//go:build integration

package integration

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
)

// dev serve's /v1/board on loopback needs a paired browser and refuses another site's request; its lists are what dev todo
// --all --json prints.
func TestServeBoard(t *testing.T) {
	tmp := t.TempDir()
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(tmp, "state"))
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	s.T("new-session", "-d", "-s", "boss-a", "bash", script, "", filepath.Join(tmp, "boss-a.log"))
	s.T("set-option", "-t", "=boss-a:", "@dev_herd", "1")
	pane := s.T("display", "-t", "=boss-a:", "-p", "#{pane_id}")
	dev := func(env []string, argv ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv(env...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("❌ dev %v: %v", argv, err)
		}
		return string(out)
	}
	boss := []string{"TMUX_PANE=" + pane, "CLAUDECODE=1"}
	dev(boss, "todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait")
	dev(boss, "todo", "add", "--no-details", "Read the plan")
	user := []string{"TMUX_PANE=", "CLAUDECODE="}

	url, page := startServe(t, s, user...)
	client := page
	do := func(req *http.Request) (*http.Response, string) {
		t.Helper()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(body)
	}
	boardReq := func(header ...string) *http.Request {
		req, _ := http.NewRequest(http.MethodGet, url+"v1/board", nil)
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		return req
	}
	for _, h := range [][]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}} {
		if resp, body := do(boardReq(h...)); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "another site's request") {
			t.Fatalf("❌ /v1/board with %v: %d %s, want 403", h, resp.StatusCode, body)
		}
	}
	client = &http.Client{}
	for _, path := range []string{"v1/board", "v1/events"} {
		req, _ := http.NewRequest(http.MethodGet, url+path, nil)
		if resp, body := do(req); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "dev serve pair") {
			t.Fatalf("❌ /%s unpaired: %d %s, want 401", path, resp.StatusCode, body)
		}
	}
	client = page
	events, err := page.Get(url + "v1/events") // headers and the first event
	if err != nil {
		t.Fatal(err)
	}
	first, _ := bufio.NewReader(events.Body).ReadString('\n')
	_ = events.Body.Close()
	if events.StatusCode != http.StatusOK || first != "event: board\n" {
		t.Fatalf("❌ /v1/events: %d %q", events.StatusCode, first)
	}
	resp, body := do(boardReq("Sec-Fetch-Site", "same-origin"))
	var board struct {
		Lists any `json:"lists"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &board) != nil {
		t.Fatalf("❌ /v1/board: %d %s", resp.StatusCode, body)
	}
	var want any
	if out := dev(user, "todo", "--all", "--json"); json.Unmarshal([]byte(out), &want) != nil {
		t.Fatalf("❌ --all --json: %s", out)
	}
	// The board's own mark, which the command's frozen JSON lacks: both items wait for the user
	waiting := 0
	lists, _ := board.Lists.([]any)
	for _, l := range lists {
		items, _ := l.(map[string]any)["items"].([]any)
		for _, it := range items {
			if m := it.(map[string]any); m["waiting"] == true {
				waiting++
				delete(m, "waiting")
			}
		}
	}
	if waiting != 2 {
		t.Errorf("❌ %d board items wait for the user, want 2:\n%s", waiting, body)
	}
	if !reflect.DeepEqual(board.Lists, want) {
		t.Errorf("❌ board lists differ from dev todo --all --json:\n%s", body)
	}
	if !strings.Contains(body, `"Merge #148?"`) || !strings.Contains(body, `"decide": 1`) {
		t.Errorf("❌ board lacks the ask:\n%s", body)
	}
}

// startServe runs dev serve on a loopback port of s, as the user: the URL it prints and a paired browser's client.
func startServe(t *testing.T, s *server, env ...string) (string, *http.Client) {
	t.Helper()
	url, srv := runServe(t, s, env...)
	return url, pairedClient(t, filepath.Join(envValue(srv.Env, "XDG_STATE_HOME"), "dev", "serve"), url)
}

// runServe is startServe with no browser paired: the URL and the process.
func runServe(t *testing.T, s *server, env ...string) (string, *exec.Cmd) {
	t.Helper()
	srv := exec.Command(devBin, "serve", "--addr", "127.0.0.1:0", "--awake=false")
	srv.Env = s.scriptEnv(env...)
	var stderr strings.Builder
	srv.Stderr = &stderr
	stdout, err := srv.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Process.Kill(); _ = srv.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("❌ dev serve's first line: %q, %v; stderr: %s", line, err, stderr.String())
	}
	url := strings.Fields(line)[3]
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("❌ dev serve printed %q", line)
	}
	return url, srv
}

func pairedClient(t *testing.T, dir, url string) *http.Client {
	t.Helper()
	code, err := serve.NewCode(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	resp, err := c.Post(url+"v1/pair", "application/json", strings.NewReader(`{"code":"`+code+`","device":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("❌ pair with %s: %d", url, resp.StatusCode)
	}
	return c
}
