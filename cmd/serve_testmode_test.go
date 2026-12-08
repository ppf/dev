package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

func TestServeTestFlagsRefused(t *testing.T) {
	cases := [][]string{
		{"--test", "--install"},
		{"--test", "--uninstall"},
		{"--test", "--addr", "127.0.0.1:8417"},
		{"--test", "--addr", "[::1]:8417"},
		{"--test", "--addr", "192.168.1.5:9431"},
		{"--test", "--addr", "100.64.0.1:9431"},
		{"--test", "--addr", "0.0.0.0:9431"},
		{"--test", "--addr", "8.8.8.8:9431"},
	}
	for _, args := range cases {
		cmd := newServeCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("dev serve %v succeeded, want error", args)
		}
	}
}

func TestServeTestRefusesLiveDirViaTmpdir(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	liveState := filepath.Join(home, ".local", "state", "dev")
	xdgState := filepath.Join(base, "xdg-state")
	xdgDev := filepath.Join(xdgState, "dev")
	for _, d := range []string{liveState, xdgDev} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	linkLive := filepath.Join(base, "link-live")
	if err := os.Symlink(liveState, linkLive); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", xdgState)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-config"))

	for _, tc := range []struct {
		name   string
		tmpdir string
	}{
		{"live state dir", liveState},
		{"symlink to live state dir", linkLive},
		{"XDG_STATE_HOME/dev", xdgDev},
		{"XDG_STATE_HOME", xdgState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", tc.tmpdir)
			var out, errOut bytes.Buffer
			err := runServeTest(context.Background(), "127.0.0.1:0", &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), "overlaps live directory") {
				t.Fatalf("runServeTest with TMPDIR=%s: err=%v, want live-dir refusal", tc.tmpdir, err)
			}
		})
	}
}

func TestServeTestConfigNoAgentOrLimitsExec(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", filepath.Join(tmp, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmp, "home", ".claude"))
	// Empty PATH proves ManagerLimits never shells out to codex, agy, or claude.
	t.Setenv("PATH", "")

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions", "list-panes":
			return "", nil
		case "has-session":
			return "", &tmux.Error{Args: args, Stderr: "can't find session"}
		}
		return "", nil
	})
	var stderr bytes.Buffer
	cfg := serveTestConfig(c, &stderr)
	if !cfg.TestMode {
		t.Fatal("serveTestConfig.TestMode = false, want true")
	}
	h := serve.Handler(cfg)

	// ClearCheck returns 200 with a reason; ManagerClear refuses with 409 without spawning anything.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9431/v1/manager/clear", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "test server runs no real agent") {
		t.Fatalf("GET /v1/manager/clear: %d %s", w.Code, w.Body)
	}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9431/v1/manager/clear", nil)
	req.Header.Set("X-Dev-Page", "1")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "test server runs no real agent") {
		t.Fatalf("POST /v1/manager/clear: %d %s", w.Code, w.Body)
	}

	// ManagerLimits returns 200 from cache only even with empty PATH (no codex/agy/claude spawned).
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9431/v1/manager/limits", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/manager/limits: %d %s", w.Code, w.Body)
	}
	var pools []any
	if err := json.Unmarshal(w.Body.Bytes(), &pools); err != nil || len(pools) == 0 {
		t.Fatalf("GET /v1/manager/limits body = %s, err = %v", w.Body, err)
	}

	// Sanity check: testPageLimits respects synthetic cache files placed in test state dir.
	stateDev := filepath.Join(tmp, "state", "dev")
	if err := os.MkdirAll(stateDev, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	claudeLimits := map[string]any{
		"": map[string]any{
			"five_hour": map[string]any{
				"remaining_pct": 77,
				"reset_at":      now.Add(2 * time.Hour).Format(time.RFC3339),
				"at":            now.Format(time.RFC3339),
				"source":        "claude-statusline",
			},
		},
	}
	b, _ := json.Marshal(claudeLimits)
	if err := os.WriteFile(filepath.Join(stateDev, "claude-limits.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9431/v1/manager/limits", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "77") {
		t.Fatalf("GET /v1/manager/limits with cache: %d %s", w.Code, w.Body)
	}
}
