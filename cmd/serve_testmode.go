package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/serve/web"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const testBossSession = "boss-test"

var errTestNoAgent = serve.Refused{
	Code: http.StatusConflict,
	Err:  errors.New("not cleared: test server runs no real agent"),
}

// testServeBeforeListen is a test seam invoked after the private tmux server is ready and before net.Listen.
var testServeBeforeListen func(root, sockName string)

// runServeTest runs dev serve --test: fresh scratch dir, private tmux server with stand-in boss sessions,
// loopback-only listener (never port 8417), no pairing, no self-reload, no real agents, no notifications.
// Stopping it kills only its private tmux server and removes only the directory it created.
func runServeTest(parent context.Context, addr string, out, stderr io.Writer) error {
	ap, err := serve.CheckTestAddr(addr)
	if err != nil {
		return err
	}
	origHome, _ := os.UserHomeDir()
	origXDGState := os.Getenv("XDG_STATE_HOME")
	origXDGConfig := os.Getenv("XDG_CONFIG_HOME")

	// Validate the temp parent before creating anything on disk.
	resolvedParent, err := serve.CheckTestParent(os.TempDir(), origHome, origXDGState, origXDGConfig)
	if err != nil {
		return err
	}

	// Install signal handling before allocating the scratch directory or starting tmux
	// so SIGINT/SIGTERM during startup still runs every deferred cleanup.
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if ctx.Err() != nil {
		return nil
	}

	rawRoot, err := os.MkdirTemp(resolvedParent, "dev-serve-test-*")
	if err != nil {
		return fmt.Errorf("create test directory: %w", err)
	}
	root, err := filepath.EvalSymlinks(rawRoot)
	if err != nil {
		_ = os.Remove(rawRoot)
		return fmt.Errorf("resolve test directory: %w", err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		_ = os.Remove(rawRoot)
		return fmt.Errorf("abs test directory: %w", err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		_ = os.Remove(root)
		return fmt.Errorf("stat test directory: %w", err)
	}
	if err := serve.CheckTestDir(root, origHome, origXDGState, origXDGConfig); err != nil {
		_ = os.Remove(root)
		return err
	}
	defer func() {
		if cur, err := os.Stat(root); err == nil && os.SameFile(rootInfo, cur) {
			_ = os.RemoveAll(root)
		}
	}()

	homeDir := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	configDir := filepath.Join(root, "config")
	resurrectDir := filepath.Join(root, "resurrect")
	codexDir := filepath.Join(homeDir, ".codex")
	claudeDir := filepath.Join(homeDir, ".claude")
	for _, d := range []string{homeDir, stateDir, configDir, resurrectDir, codexDir, claudeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %s: %w", d, err)
		}
	}

	if err := isolateTestEnv(homeDir, stateDir, configDir, codexDir, claudeDir); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}

	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		sleepBin = "/bin/sleep"
	}

	sockName := fmt.Sprintf("dev-serve-test-%d-%s", os.Getpid(), randomHex(4))
	tm := tmux.NewIsolated(sockName, "/dev/null")
	// Pass sleepBin and its argument separately so tmux execs sleep directly without invoking any user shell.
	if _, err := tm.Run("new-session", "-d", "-s", sidebar.Manager, "-c", homeDir, sleepBin, "2147483647"); err != nil {
		return fmt.Errorf("start private tmux server: %w", err)
	}
	var sockPath string
	defer func() {
		_, _ = tm.Run("kill-server")
		if sockPath != "" {
			_ = os.Remove(sockPath)
		}
	}()
	for _, args := range [][]string{
		{"set-option", "-g", "@dev_notify", "off"},
		{"set-option", "-g", "@resurrect-dir", resurrectDir},
		{"set-option", "-t", tmux.SessionTarget(sidebar.Manager), sidebar.OptHerd, "1"},
		{"new-session", "-d", "-s", testBossSession, "-c", homeDir, sleepBin, "2147483647"},
		{"set-option", "-t", tmux.SessionTarget(testBossSession), sidebar.OptHerd, "1"},
	} {
		if _, err := tm.Run(args...); err != nil {
			return fmt.Errorf("configure private tmux server: %w", err)
		}
	}

	tmuxVal, err := tm.Run("display-message", "-p", "#{socket_path},#{pid},0")
	if err != nil {
		return fmt.Errorf("read private tmux socket: %w", err)
	}
	tmuxVal = strings.TrimSpace(tmuxVal)
	sockPath, _, _ = strings.Cut(tmuxVal, ",")
	if sockPath == "" || filepath.Base(sockPath) != sockName {
		return fmt.Errorf("private tmux socket mismatch: got %q, want %s", sockPath, sockName)
	}
	if err := os.Setenv("TMUX", tmuxVal); err != nil {
		return err
	}
	if testServeBeforeListen != nil {
		testServeBeforeListen(root, sockName)
	}
	if ctx.Err() != nil {
		return nil
	}

	ln, err := net.Listen("tcp", ap.String())
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	bound := ln.Addr().(*net.TCPAddr).AddrPort()
	if !bound.Addr().IsLoopback() || bound.Port() == serve.DefaultPort {
		return fmt.Errorf("--test bound disallowed address %s", bound)
	}

	baseURL := "http://" + bound.String()
	envLine := testEnvLine(tmuxVal, stateDir, configDir, homeDir)
	fmt.Fprintf(out, "dev serve --test: open %s/manager (board: %s/)\n", baseURL, baseURL)
	fmt.Fprintf(out, "test server: isolated data in %s (no pairing; Ctrl-C or SIGTERM stops it and removes this directory)\n", root)
	fmt.Fprintf(out, "env: %s\n", envLine)
	fmt.Fprintf(out, "add cards: %s dev todo --boss %s ask \"Test question?\" --option \"Yes (Recommended)\" --option \"No\"\n", envLine, testBossSession)
	fmt.Fprintf(out, "bosses: %s, %s\n", sidebar.Manager, testBossSession)

	var actions atomic.Int64
	_, _, err = listenAndServe(ctx, stop, ln, serveTestConfig(tm, stderr), &actions, nil, nil)
	return err
}

// isolateTestEnv scrubs every caller XDG_* variable, tmux pointer, and shell startup hook,
// then points state/config/home variables at the isolated test root.
func isolateTestEnv(homeDir, stateDir, configDir, codexDir, claudeDir string) error {
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "XDG_") {
			if err := os.Unsetenv(k); err != nil {
				return err
			}
		}
	}
	for _, k := range []string{
		"TMUX", "TMUX_PANE", "TMUX_TMPDIR",
		"CLAUDE_CODE_HOST_SESSION_ID",
		"ZDOTDIR", "ENV", "BASH_ENV", "ZSHENV", "SHELLOPTS", "BASHOPTS",
		"DEV_SERVE_ADDR", "DEV_SERVE_REEXEC", "DEV_SERVE_START_FD",
	} {
		if err := os.Unsetenv(k); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{
		"HOME":              homeDir,
		"SHELL":             "/bin/sh",
		"XDG_STATE_HOME":    stateDir,
		"XDG_CONFIG_HOME":   configDir,
		"CODEX_HOME":        codexDir,
		"CLAUDE_CONFIG_DIR": claudeDir,
		"DEV_PROOF":         "1",
		"DEV_NO_RELOAD":     "1",
		"DEV_NO_SERVE":      "1",
	} {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}

// testEnvLine formats the exact shell env prefix for running dev todo against the test server.
func testEnvLine(tmuxVal, stateDir, configDir, homeDir string) string {
	parts := []string{
		"env",
		shellEnvPair("TMUX", tmuxVal),
		"TMUX_PANE=",
		"TMUX_TMPDIR=",
		shellEnvPair("XDG_STATE_HOME", stateDir),
		shellEnvPair("XDG_CONFIG_HOME", configDir),
		shellEnvPair("HOME", homeDir),
		"DEV_PROOF=1",
	}
	return strings.Join(parts, " ")
}

func shellEnvPair(k, v string) string {
	if v == "" || isSafeShellValue(v) {
		return k + "=" + v
	}
	return k + "='" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func isSafeShellValue(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '_' || c == '-' || c == ',' || c == ':' || c == '+'
		if !ok {
			return false
		}
	}
	return true
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// serveTestConfig wires an isolated test serve.Config backed by c: no pairing, SameOrigin enforced,
// test-marked device, cache-only limits (never spawns Codex/agy/Claude), and clear refused (never spawns an agent).
func serveTestConfig(c *tmux.Client, stderr io.Writer) serve.Config {
	listsFn := boardLists(c, &unrepeated{w: stderr, now: time.Now}, time.Now)
	dialogsFn := managerDialogs(c)
	return serve.Config{
		Version:     selfreload.Version(),
		TestMode:    true,
		Now:         time.Now,
		Lists:       listsFn,
		ManagerRuns: func() bool { return running(c, sidebar.Manager) },
		Groups:      sidebar.ProjectGroups,
		Answer: func(boss string, id int, question, answer, reason string, device *openbot.Device) error {
			return answerPageWith(c, boss, id, question, answer, reason, nil, device)
		},
		HasManagerScope: func(*http.Request) bool { return true },
		ManagerAnswer: func(boss string, id int, question, answer string, handOnRev int, handOnSHA, reason string, device *openbot.Device) error {
			return answerPageWith(c, boss, id, question, answer, reason, &todo.HandOnExpect{Revision: handOnRev, BriefSHA256: handOnSHA}, device)
		},
		Done: func(boss string, id int, text string) error {
			return pageDoneWith(c, stderr, boss, id, text)
		},
		Start: func(boss string, id int, text string) error {
			return pageStartWith(c, stderr, boss, id, text)
		},
		Doing: func(boss string, id int, text string, seen todo.Seen, doing string, stop bool) error {
			return pageDoingWith(c, stderr, boss, id, text, seen, doing, stop)
		},
		Reopen: func(boss string, id int, text string, device *openbot.Device) error {
			return pageReopenWith(c, stderr, boss, id, text, device)
		},
		Overrule: func(boss string, id int, text, option, reason string, device *openbot.Device) error {
			return pageOverruleWith(c, stderr, boss, id, text, option, reason, device)
		},
		ManagerState:   managerStateFn(c, listsFn, dialogsFn),
		ManagerFeed:    managerFeedFn(c),
		ManagerDialogs: dialogsFn,
		ManagerSend: func(clientMsgID, text string) (serve.ManagerSendResult, error) {
			return pageManagerSendWith(c, control.RealClock, control.Resolve, control.Prompt, clientMsgID, text)
		},
		ManagerLimits: testPageLimits(time.Now),
		ManagerClear:  func() error { return errTestNoAgent },
		ClearCheck: func() (serve.ClearCheck, error) {
			return serve.ClearCheck{Reasons: []string{"test server runs no real agent"}}, nil
		},
		ClearPick:        testClearPick(c, time.Now),
		Guard:            serve.TestGuard,
		ManagerGuard:     serve.TestGuard,
		DialogsGuard:     serve.TestGuard,
		ManagerSendGuard: serve.TestGuard,
		Pair:             serve.TestPairRefused(),
		Page:             web.Handler(),
	}
}

// testPageLimits reads only cached limit files from the test state dir, never running Codex, agy, or Claude.
func testPageLimits(now func() time.Time) func() ([]selector.PoolLimits, error) {
	return func() ([]selector.PoolLimits, error) {
		r, err := limitsReader()
		if err != nil {
			return nil, err
		}
		r.Now = now().Round(0)
		r.CacheOnly = true
		snap, err := selector.ReadQuota(context.Background(), r)
		if err != nil {
			return nil, err
		}
		return snap.Limits(r.MinRemainingPct, r.Now), nil
	}
}

// testClearPick refuses clear offers on the test server without spawning dev agent clear.
func testClearPick(c *tmux.Client, now func() time.Time) func(boss string, id int, question, answer string, may bool) (bool, error) {
	return func(boss string, id int, question, answer string, _ bool) (bool, error) {
		if boss != sidebar.Manager || !running(c, boss) {
			return false, nil
		}
		a, err := answerStore(c, boss)
		if err != nil {
			return false, err
		}
		l, err := a.store.Read(now())
		if err != nil {
			return false, err
		}
		i := slices.IndexFunc(l.Items, func(it todo.Shown) bool {
			return it.ID == id && it.Text == question && !it.Done && it.ClearOffer
		})
		if i < 0 || !bossclear.PicksClear(l.Items[i], answer) {
			return false, nil
		}
		return true, errTestNoAgent
	}
}
