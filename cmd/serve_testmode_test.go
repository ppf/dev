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
	"syscall"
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

	cases := []struct {
		name   string
		tmpdir string
	}{
		{"live state dir", liveState},
		{"symlink to live state dir", linkLive},
		{"XDG_STATE_HOME/dev", xdgDev},
		{"XDG_STATE_HOME", xdgState},
	}
	upperLive := filepath.Join(home, ".LOCAL", "STATE", "DEV")
	if sameDir(liveState, upperLive) {
		cases = append(cases, struct{ name, tmpdir string }{"case alias live state", upperLive})
	}
	upperXDG := filepath.Join(base, "XDG-STATE", "DEV")
	if sameDir(xdgDev, upperXDG) {
		cases = append(cases, struct{ name, tmpdir string }{"case alias XDG_STATE_HOME/dev", upperXDG})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", tc.tmpdir)
			var out, errOut bytes.Buffer
			err := runServeTest(context.Background(), "127.0.0.1:0", &out, &errOut)
			if err == nil || !strings.Contains(err.Error(), "overlaps live directory") {
				t.Fatalf("runServeTest with TMPDIR=%s: err=%v, want live-dir refusal", tc.tmpdir, err)
			}
			// Nothing was created inside the forbidden directories before refusal.
			for _, d := range []string{liveState, xdgDev} {
				entries, rerr := os.ReadDir(d)
				if rerr != nil || len(entries) != 0 {
					t.Errorf("forbidden dir %s modified: entries=%v err=%v", d, entries, rerr)
				}
			}
		})
	}
}

func TestIsolateTestEnvScrubsAllXDGAndShellStartup(t *testing.T) {
	tmp := t.TempDir()
	leaked := map[string]string{
		"XDG_CONFIG_DIRS":             "/caller/etc/xdg",
		"XDG_DATA_DIRS":               "/caller/share",
		"XDG_SESSION_ID":              "caller-session-42",
		"XDG_CUSTOM_VAR":              "caller-custom",
		"ZDOTDIR":                     "/caller/zsh",
		"BASH_ENV":                    "/caller/bashenv",
		"ENV":                         "/caller/shinit",
		"ZSHENV":                      "/caller/zshenv",
		"TMUX":                        "/tmp/tmux-0/other,123,0",
		"TMUX_PANE":                   "%9",
		"TMUX_TMPDIR":                 "/caller/tmux-tmp",
		"CLAUDE_CODE_HOST_SESSION_ID": "local_caller",
		"SHELL":                       "/bin/zsh",
	}
	for k, v := range leaked {
		t.Setenv(k, v)
	}
	t.Setenv("HOME", filepath.Join(tmp, "orig-home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "orig-state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "orig-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "orig-data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "orig-cache"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "orig-codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmp, "orig-claude"))
	t.Setenv("DEV_PROOF", "")
	t.Setenv("DEV_NO_RELOAD", "")
	t.Setenv("DEV_NO_SERVE", "")

	homeDir := filepath.Join(tmp, "home")
	stateDir := filepath.Join(tmp, "state")
	configDir := filepath.Join(tmp, "config")
	codexDir := filepath.Join(homeDir, ".codex")
	claudeDir := filepath.Join(homeDir, ".claude")
	if err := isolateTestEnv(homeDir, stateDir, configDir, codexDir, claudeDir); err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{
		"XDG_CONFIG_DIRS", "XDG_DATA_DIRS", "XDG_SESSION_ID", "XDG_CUSTOM_VAR",
		"ZDOTDIR", "BASH_ENV", "ENV", "ZSHENV",
		"TMUX", "TMUX_PANE", "TMUX_TMPDIR", "CLAUDE_CODE_HOST_SESSION_ID",
	} {
		if _, exists := os.LookupEnv(k); exists {
			t.Errorf("env %s survived isolateTestEnv", k)
		}
	}
	if got := os.Getenv("SHELL"); got != "/bin/sh" {
		t.Errorf("SHELL = %q, want /bin/sh", got)
	}
	if got := os.Getenv("XDG_STATE_HOME"); got != stateDir {
		t.Errorf("XDG_STATE_HOME = %q, want %q", got, stateDir)
	}
	if got := os.Getenv("XDG_CONFIG_HOME"); got != configDir {
		t.Errorf("XDG_CONFIG_HOME = %q, want %q", got, configDir)
	}
}

// TestServeTestEarlySIGTERM verifies that SIGTERM arriving after tmux starts but before HTTP serves
// still runs deferred cleanup: kills the private tmux server and removes the scratch directory.
func TestServeTestEarlySIGTERM(t *testing.T) {
	origEnv := os.Environ()
	t.Cleanup(func() {
		// Restore process environment mutated by isolateTestEnv.
		os.Clearenv()
		for _, kv := range origEnv {
			k, v, _ := strings.Cut(kv, "=")
			_ = os.Setenv(k, v)
		}
	})

	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "live-state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "live-config"))
	scratchTmp := filepath.Join(base, "tmp")
	if err := os.MkdirAll(scratchTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", scratchTmp)

	var createdRoot, createdSock string
	prevHook := testServeBeforeListen
	testServeBeforeListen = func(root, sockName string) {
		createdRoot = root
		createdSock = sockName
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		// Wait briefly for the signal goroutine to cancel ctx before runServeTest checks ctx.Err().
		time.Sleep(50 * time.Millisecond)
	}
	t.Cleanup(func() { testServeBeforeListen = prevHook })

	var out, errOut bytes.Buffer
	if err := runServeTest(context.Background(), "127.0.0.1:0", &out, &errOut); err != nil {
		t.Fatalf("runServeTest on early SIGTERM: %v (stderr: %s)", err, errOut.String())
	}
	if createdRoot == "" || createdSock == "" {
		t.Fatalf("startup hook did not run: root=%q sock=%q", createdRoot, createdSock)
	}
	if out.Len() != 0 {
		t.Errorf("HTTP startup output printed despite early SIGTERM: %s", out.String())
	}
	if _, err := os.Stat(createdRoot); !os.IsNotExist(err) {
		t.Errorf("scratch dir %s still exists after early SIGTERM (err=%v)", createdRoot, err)
	}
	if _, err := tmux.NewIsolated(createdSock, "/dev/null").Run("has-session"); err == nil {
		t.Errorf("private tmux server %s still running after early SIGTERM", createdSock)
	}
}

func sameDir(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
}

func TestOwnedScratchDirReplacementSafety(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	parent := filepath.Join(base, "parent")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	resolvedParent, err := serve.CheckTestParent(parent, home, "", "")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("normal cleanup does not follow inner symlink", func(t *testing.T) {
		victim := filepath.Join(base, "victim-inner")
		if err := os.MkdirAll(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(victim, "keep.txt")
		if err := os.WriteFile(keep, []byte("safe"), 0o600); err != nil {
			t.Fatal(err)
		}
		d, err := createOwnedScratchDir(resolvedParent, home, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(d.path, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.path, "sub", "a.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(d.path, "link")); err != nil {
			t.Fatal(err)
		}
		d.Cleanup()
		if _, err := os.Stat(d.path); !os.IsNotExist(err) {
			t.Fatalf("scratch dir %s still exists (err=%v)", d.path, err)
		}
		if got, err := os.ReadFile(keep); err != nil || string(got) != "safe" {
			t.Fatalf("victim file damaged: %q err=%v", got, err)
		}
	})

	t.Run("entry replaced with symlink to victim", func(t *testing.T) {
		victim := filepath.Join(base, "victim-symlink")
		if err := os.MkdirAll(victim, 0o700); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(victim, "keep.txt")
		if err := os.WriteFile(keep, []byte("safe"), 0o600); err != nil {
			t.Fatal(err)
		}
		d, err := createOwnedScratchDir(resolvedParent, home, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.path, "owned.txt"), []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(base, "moved-symlink-case")
		if err := os.Rename(d.path, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, d.path); err != nil {
			t.Fatal(err)
		}
		d.Cleanup()
		if got, err := os.ReadFile(keep); err != nil || string(got) != "safe" {
			t.Fatalf("victim dir damaged after entry replaced by symlink: %q err=%v", got, err)
		}
		if _, err := os.Stat(filepath.Join(moved, "owned.txt")); !os.IsNotExist(err) {
			t.Fatalf("original owned file was not emptied via rootFD (err=%v)", err)
		}
	})

	t.Run("entry replaced with different directory", func(t *testing.T) {
		d, err := createOwnedScratchDir(resolvedParent, home, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.path, "owned.txt"), []byte("mine"), 0o600); err != nil {
			t.Fatal(err)
		}
		moved := filepath.Join(base, "moved-dir-case")
		if err := os.Rename(d.path, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(d.path, 0o700); err != nil {
			t.Fatal(err)
		}
		otherFile := filepath.Join(d.path, "other.txt")
		if err := os.WriteFile(otherFile, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}
		d.Cleanup()
		if got, err := os.ReadFile(otherFile); err != nil || string(got) != "keep-me" {
			t.Fatalf("replacement directory was damaged: %q err=%v", got, err)
		}
		if _, err := os.Stat(filepath.Join(moved, "owned.txt")); !os.IsNotExist(err) {
			t.Fatalf("original owned file was not emptied via rootFD (err=%v)", err)
		}
	})

	t.Run("restrictive umasks normalize root and subdirs to 0700 without leaking", func(t *testing.T) {
		for _, mask := range []int{0o020, 0o200, 0o222} {
			old := syscall.Umask(mask)
			d, err := createOwnedScratchDir(resolvedParent, home, "", "")
			var initErr, stateWriteErr error
			if err == nil {
				initErr = d.initSubdirs()
				if initErr == nil {
					// Keep the restrictive umask active while verifying state/dev creation works.
					stateWriteErr = os.Mkdir(filepath.Join(d.path, "state", "dev"), 0o700)
				}
			}
			syscall.Umask(old)
			if err != nil {
				t.Fatalf("createOwnedScratchDir under umask %04o: %v", mask, err)
			}
			if initErr != nil {
				d.Cleanup()
				t.Fatalf("initSubdirs under umask %04o: %v", mask, initErr)
			}
			if stateWriteErr != nil {
				d.Cleanup()
				t.Fatalf("mkdir state/dev under umask %04o: %v", mask, stateWriteErr)
			}
			for _, rel := range []string{"", "home", "state", "config", "resurrect", filepath.Join("home", ".codex"), filepath.Join("home", ".claude")} {
				p := filepath.Join(d.path, rel)
				fi, err := os.Stat(p)
				if err != nil {
					d.Cleanup()
					t.Fatalf("stat %s under umask %04o: %v", p, mask, err)
				}
				if got := fi.Mode().Perm(); got != 0o700 {
					d.Cleanup()
					t.Fatalf("mode %s under umask %04o = %04o, want 0700", p, mask, got)
				}
			}
			d.Cleanup()
			if _, err := os.Stat(d.path); !os.IsNotExist(err) {
				t.Fatalf("scratch dir leaked under umask %04o (err=%v)", mask, err)
			}
		}
	})

	t.Run("empty-only rollback removes empty root and preserves non-empty root", func(t *testing.T) {
		emptyDir, err := createOwnedScratchDir(resolvedParent, home, "", "")
		if err != nil {
			t.Fatal(err)
		}
		emptyDir.removeEmptyOnly()
		if _, err := os.Stat(emptyDir.path); !os.IsNotExist(err) {
			t.Fatalf("empty root %s was not removed by removeEmptyOnly (err=%v)", emptyDir.path, err)
		}

		nonEmpty, err := createOwnedScratchDir(resolvedParent, home, "", "")
		if err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(nonEmpty.path, "keep.txt")
		if err := os.WriteFile(keep, []byte("survive"), 0o600); err != nil {
			nonEmpty.Cleanup()
			t.Fatal(err)
		}
		nonEmpty.removeEmptyOnly()
		if got, err := os.ReadFile(keep); err != nil || string(got) != "survive" {
			t.Fatalf("removeEmptyOnly deleted non-empty content: %q err=%v", got, err)
		}
		_ = os.RemoveAll(nonEmpty.path)
	})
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

	// Nobody answers a permission prompt on a test server.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9431/v1/manager/dialogs/reply", strings.NewReader(replyBody))
	req.Header.Set("X-Dev-Page", "1")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || cfg.ManagerDialogReply != nil || cfg.MayAnswerDialogs != nil {
		t.Fatalf("POST /v1/manager/dialogs/reply: %d %s", w.Code, w.Body)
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
