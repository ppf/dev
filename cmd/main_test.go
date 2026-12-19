package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

var (
	cmdTestRoot         string
	cmdTestTrapBin      string
	cmdTestTmuxDir      string
	cmdTestGoModCache   string
	cmdTestGoCache      string
	cmdTestClearedMarks = []string{
		"CLAUDECODE", "DEV_AGENT", "DEV_CODEX_MANAGER", "OPENBOT_AGENT_PROCESS", "DEV_BOT_PROCESS",
		"TMUX", "TMUX_PANE",
		"CLAUDE_CODE_HOST_SESSION_ID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_ENTRYPOINT",
		"CLAUDE_PID", "CODEX_THREAD_ID", "CODEX_SANDBOX", "ANTIGRAVITY_AGENT", "GROK_HOOK_EVENT",
		"DEV_PROOF", "DEV_INBOX_COLLECT", "DEV_MANAGER_COLLECT",
	}
)

func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func resolveVerifiedGoCache(key string) string {
	out, err := exec.Command("go", "env", key).Output()
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(out))
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	p = filepath.Clean(p)
	fi, err := os.Stat(p)
	if err != nil || !fi.IsDir() {
		return ""
	}
	return p
}

// TestMain keeps the user's HOME, XDG dirs, provider homes, live tmux socket dir, agent/tmux session marks, and real
// agent CLIs out of the tests: a test that wants a config or fake provider writes its own.
func TestMain(m *testing.M) {
	// The coordinator calls its own executable for the final profile check, whose Codex starts it as the MCP server.
	if len(os.Args) >= 3 && os.Args[1] == "manager" && (os.Args[2] == "check-profile" || os.Args[2] == "mcp") {
		Execute()
		return
	}
	// A run from an agent's or tmux session is none of a test's: each sets the marks it needs
	for _, mark := range cmdTestClearedMarks {
		if err := os.Unsetenv(mark); err != nil {
			panic(err)
		}
	}
	dir, err := os.MkdirTemp("", "dev-cmd-test-")
	if err != nil {
		panic(err)
	}
	// Short path under /tmp keeps private tmux sockets within macOS's 104-byte sun_path limit.
	tmuxDir, err := os.MkdirTemp("/tmp", "dt-")
	if err != nil {
		panic(err)
	}
	home := filepath.Join(dir, "home")
	trapBin := filepath.Join(dir, "bin")
	for _, d := range []string{home, trapBin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			panic(err)
		}
	}
	cmdTestGoModCache = resolveVerifiedGoCache("GOMODCACHE")
	cmdTestGoCache = resolveVerifiedGoCache("GOCACHE")
	for k, v := range map[string]string{
		"HOME":              home,
		"TMUX_TMPDIR":       tmuxDir,
		"XDG_CONFIG_HOME":   filepath.Join(dir, "config"),
		"XDG_STATE_HOME":    filepath.Join(dir, "state"),
		"XDG_DATA_HOME":     filepath.Join(dir, "data"),
		"XDG_CACHE_HOME":    filepath.Join(dir, "cache"),
		"CLAUDE_CONFIG_DIR": filepath.Join(dir, "claude"),
		"CODEX_HOME":        filepath.Join(dir, "codex"),
		"GEMINI_CLI_HOME":   filepath.Join(dir, "gemini"),
	} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	trapLog := filepath.Join(dir, "agent-trap.log")
	quotedLog := shSingleQuote(trapLog)
	for _, bin := range []string{"agy", "claude", "codex", "opencode"} {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %q \"$*\" >> %s\nprintf 'unexpected real %s call in cmd test: %%s\\n' \"$*\" >&2\nexit 97\n", bin, quotedLog, bin)
		if err := os.WriteFile(filepath.Join(trapBin, bin), []byte(script), 0o700); err != nil {
			panic(err)
		}
	}
	cmdTestRoot = dir
	cmdTestTrapBin = trapBin
	cmdTestTmuxDir = tmuxDir
	pathVal := trapBin
	if orig := os.Getenv("PATH"); orig != "" {
		pathVal += string(os.PathListSeparator) + orig
	}
	if err := os.Setenv("PATH", pathVal); err != nil {
		panic(err)
	}
	// Nor the live server's Codex workers
	listRunningAgents = func(*tmux.Client) ([]control.Agent, error) { return nil, nil }
	code := m.Run()
	if raw, err := os.ReadFile(trapLog); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "reading cmd test agent trap log: %v\n", err)
		if code == 0 {
			code = 1
		}
	} else if len(bytes.TrimSpace(raw)) > 0 {
		fmt.Fprintf(os.Stderr, "cmd tests invoked unstubbed agent CLI(s):\n%s", raw)
		if code == 0 {
			code = 1
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		panic(err)
	}
	if err := os.RemoveAll(tmuxDir); err != nil {
		panic(err)
	}
	os.Exit(code)
}

func TestCmdTestEnvIsolated(t *testing.T) {
	for _, k := range []string{
		"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CLI_HOME",
	} {
		v := os.Getenv(k)
		if v == "" {
			t.Errorf("%s is empty, want scratch dir under %s", k, cmdTestRoot)
			continue
		}
		if rel, err := filepath.Rel(cmdTestRoot, v); err != nil || rel == "." || !filepath.IsLocal(rel) {
			t.Errorf("%s = %s, want subdir under %s", k, v, cmdTestRoot)
		}
	}
	if got := os.Getenv("TMUX_TMPDIR"); got != cmdTestTmuxDir {
		t.Errorf("TMUX_TMPDIR = %q, want %q", got, cmdTestTmuxDir)
	}
	for _, bin := range []string{"agy", "claude", "codex", "opencode"} {
		got, err := exec.LookPath(bin)
		if err != nil {
			t.Errorf("LookPath(%q) error: %v", bin, err)
			continue
		}
		want := filepath.Join(cmdTestTrapBin, bin)
		if got != want {
			t.Errorf("LookPath(%q) = %s, want sentinel trap %s", bin, got, want)
		}
	}
	for _, mark := range cmdTestClearedMarks {
		if v, ok := os.LookupEnv(mark); ok {
			t.Errorf("%s is set to %q, want unset", mark, v)
		}
	}
}
