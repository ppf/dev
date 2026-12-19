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
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/serve/web"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"golang.org/x/sys/unix"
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

	scratch, err := createOwnedScratchDir(resolvedParent, origHome, origXDGState, origXDGConfig)
	if err != nil {
		return err
	}
	defer scratch.Cleanup()

	if err := scratch.initSubdirs(); err != nil {
		return err
	}

	root := scratch.path
	homeDir := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	configDir := filepath.Join(root, "config")
	resurrectDir := filepath.Join(root, "resurrect")
	codexDir := filepath.Join(homeDir, ".codex")
	claudeDir := filepath.Join(homeDir, ".claude")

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
	cfg := serveTestConfig(tm, stderr)
	// The notifications row shows once the test data has the switch on; a test device can't subscribe
	if dir, err := authDir(); err == nil {
		cfg.PushGuard, cfg.PushDir = serve.TestGuard, dir
	}
	if cfg.ManagerTranscribe != nil {
		defer cfg.ManagerTranscribe.Close()
	}
	_, _, err = listenAndServe(ctx, stop, ln, cfg, &actions, nil, nil)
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

// ownedScratchDir binds a freshly created scratch directory to open directory descriptors
// (parentFD and rootFD) so creation and cleanup never follow symlinks or delete a replaced directory's contents.
type ownedScratchDir struct {
	path       string
	name       string
	parentFD   int
	rootFD     int
	parentStat unix.Stat_t
	stat       unix.Stat_t
}

func createOwnedScratchDir(resolvedParent, origHome, origXDGState, origXDGConfig string) (*ownedScratchDir, error) {
	parentFD, err := unix.Open(resolvedParent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open temp parent %s: %w", resolvedParent, err)
	}
	var parentStat unix.Stat_t
	if err := unix.Fstat(parentFD, &parentStat); err != nil {
		_ = unix.Close(parentFD)
		return nil, fmt.Errorf("stat temp parent %s: %w", resolvedParent, err)
	}
	var name, rootPath string
	for range 64 {
		cand := "dev-serve-test-" + randomHex(8)
		candPath := filepath.Join(resolvedParent, cand)
		// Validate the target path before creating anything on disk.
		if err := serve.CheckTestDir(candPath, origHome, origXDGState, origXDGConfig); err != nil {
			_ = unix.Close(parentFD)
			return nil, err
		}
		err = unix.Mkdirat(parentFD, cand, 0o700)
		if err == nil {
			name = cand
			rootPath = candPath
			break
		}
		if !errors.Is(err, unix.EEXIST) {
			_ = unix.Close(parentFD)
			return nil, fmt.Errorf("create test directory: %w", err)
		}
	}
	if name == "" {
		_ = unix.Close(parentFD)
		return nil, errors.New("create test directory: exhausted random names")
	}

	rootFD, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = unix.Close(parentFD)
		return nil, fmt.Errorf("open test directory: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(rootFD, &st); err != nil {
		_ = unix.Close(rootFD)
		_ = unix.Close(parentFD)
		return nil, fmt.Errorf("stat test directory: %w", err)
	}
	var dotdot unix.Stat_t
	if err := unix.Fstatat(rootFD, "..", &dotdot, 0); err != nil {
		_ = unix.Close(rootFD)
		_ = unix.Close(parentFD)
		return nil, fmt.Errorf("stat test directory parent: %w", err)
	}
	if st.Uid != uint32(os.Geteuid()) ||
		st.Mode&unix.S_IFMT != unix.S_IFDIR ||
		st.Mode&0o077 != 0 ||
		dotdot.Dev != parentStat.Dev || dotdot.Ino != parentStat.Ino {
		_ = unix.Close(rootFD)
		_ = unix.Close(parentFD)
		return nil, errors.New("test directory identity check failed during creation")
	}
	if empty, err := isEmptyFD(rootFD); err != nil || !empty {
		_ = unix.Close(rootFD)
		_ = unix.Close(parentFD)
		return nil, errors.New("test directory was modified during creation")
	}
	d := &ownedScratchDir{
		path:       rootPath,
		name:       name,
		parentFD:   parentFD,
		rootFD:     rootFD,
		parentStat: parentStat,
		stat:       st,
	}
	// Normalize to 0700 via rootFD so restrictive caller umasks (e.g. 0200/0222) do not break subdir creation.
	if err := unix.Fchmod(rootFD, 0o700); err != nil {
		d.removeEmptyOnly()
		return nil, fmt.Errorf("chmod test directory: %w", err)
	}
	return d, nil
}

// initSubdirs creates every scratch subdirectory via open directory descriptors and normalizes each to 0700
// so state/config/home writes still work under restrictive caller umasks (e.g. 0200/0222).
func (d *ownedScratchDir) initSubdirs() error {
	homeFD := -1
	defer func() {
		if homeFD >= 0 {
			_ = unix.Close(homeFD)
		}
	}()
	for _, sub := range []string{"home", "state", "config", "resurrect"} {
		fd, err := mkdirNormalized0700(d.rootFD, sub)
		if err != nil {
			return fmt.Errorf("create %s: %w", sub, err)
		}
		if sub == "home" {
			homeFD = fd
		} else {
			_ = unix.Close(fd)
		}
	}
	for _, sub := range []string{".codex", ".claude"} {
		fd, err := mkdirNormalized0700(homeFD, sub)
		if err != nil {
			return fmt.Errorf("create home/%s: %w", sub, err)
		}
		_ = unix.Close(fd)
	}
	return nil
}

func mkdirNormalized0700(parentFD int, name string) (int, error) {
	if err := unix.Mkdirat(parentFD, name, 0o700); err != nil {
		return -1, err
	}
	fd, err := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// removeEmptyOnly removes the outer directory entry only if it is still our empty directory inode,
// without recursing into any contents, while keeping rootFD open to pin the inode.
func (d *ownedScratchDir) removeEmptyOnly() {
	if d == nil {
		return
	}
	defer func() {
		if d.rootFD >= 0 {
			_ = unix.Close(d.rootFD)
			d.rootFD = -1
		}
		if d.parentFD >= 0 {
			_ = unix.Close(d.parentFD)
			d.parentFD = -1
		}
	}()
	if d.rootFD >= 0 && d.parentFD >= 0 {
		var dotdot unix.Stat_t
		if err := unix.Fstatat(d.rootFD, "..", &dotdot, 0); err == nil &&
			dotdot.Dev == d.parentStat.Dev && dotdot.Ino == d.parentStat.Ino {
			// POSIX has no unlinkat-by-inode; keeping rootFD open pins the inode across check+AT_REMOVEDIR
			// (which never follows symlinks and refuses non-empty directories).
			var cur unix.Stat_t
			if err := unix.Fstatat(d.parentFD, d.name, &cur, unix.AT_SYMLINK_NOFOLLOW); err == nil &&
				cur.Dev == d.stat.Dev && cur.Ino == d.stat.Ino {
				_ = unix.Unlinkat(d.parentFD, d.name, unix.AT_REMOVEDIR)
			}
		}
	}
}

// Cleanup empties only the exact directory inode opened at creation (via fd-relative syscalls with O_NOFOLLOW),
// then removes the empty directory entry from parentFD while rootFD remains open to pin the inode.
func (d *ownedScratchDir) Cleanup() {
	if d == nil {
		return
	}
	if d.rootFD >= 0 {
		removeDirContentsFD(d.rootFD)
	}
	d.removeEmptyOnly()
}

func isEmptyFD(dirFD int) (bool, error) {
	listFD, err := unix.Openat(dirFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(listFD), ".")
	names, err := f.Readdirnames(1)
	_ = f.Close()
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return len(names) == 0, err
}

func removeDirContentsFD(dirFD int) {
	listFD, err := unix.Openat(dirFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	f := os.NewFile(uintptr(listFD), ".")
	names, _ := f.Readdirnames(-1)
	_ = f.Close()

	for _, name := range names {
		if name == "." || name == ".." {
			continue
		}
		err := unix.Unlinkat(dirFD, name, 0)
		if err == nil || errors.Is(err, unix.ENOENT) {
			continue
		}
		if !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM) {
			continue
		}
		childFD, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				_ = unix.Unlinkat(dirFD, name, 0)
			}
			continue
		}
		removeDirContentsFD(childFD)
		_ = unix.Close(childFD)
		_ = unix.Unlinkat(dirFD, name, unix.AT_REMOVEDIR)
	}
}

// serveTestConfig wires an isolated test serve.Config backed by c: no pairing, SameOrigin enforced,
// test-marked device, cache-only limits (never spawns Codex/agy/Claude), and clear refused (never spawns an agent).
func serveTestConfig(c *tmux.Client, stderr io.Writer) serve.Config {
	listsFn := boardLists(c, &unrepeated{w: stderr, now: time.Now}, time.Now)
	dialogsFn := newDialogs(c, "").list // no reply: nobody answers on a test server
	drainer := newManagerDrainer(c)
	stateWithLimitFn := managerStateWithLimitAndDrainerFn(c, listsFn, dialogsFn, drainer)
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
		Start: func(boss string, id int, text string) (int64, error) {
			return pageStartWith(c, stderr, boss, id, text)
		},
		Unstart: func(boss string, id int, text string, at int64) (string, error) {
			return pageUnstartWith(c, stderr, boss, id, text, at)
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
		Schedule: func(boss string, id int, text, priority string, startAt, due int64, from *int64) error {
			return pageScheduleWith(c, stderr, boss, id, text, priority, startAt, due, from)
		},
		ManagerState:          func() (serve.ManagerState, error) { return stateWithLimitFn(100) },
		ManagerStateWithLimit: stateWithLimitFn,
		ManagerFeed:           managerFeedFn(c),
		ManagerDialogs:        dialogsFn,
		ManagerSend:           drainer.Send,
		ManagerQueueRemove:    drainer.Remove,
		ManagerQueueClear:     drainer.Clear,
		ManagerDrainer:        drainer.Run,
		ManagerTranscribe:     serve.NewTranscriber(serve.TranscribeConfig{}),
		ManagerStopHandoff: func(id string, device *openbot.Device) (serve.ManagerStopResult, error) {
			return pageManagerStopHandoffWith(c, time.Now, id, device)
		},
		ManagerRateHandoff: func(id, verdict, whyNot string, device *openbot.Device) (serve.ManagerRateResult, error) {
			return pageManagerRateHandoffWith(c, time.Now, id, verdict, whyNot, device)
		},
		ManagerDecisions: managerDecisionsFn(c),
		ManagerRateDecision: func(project string, seq uint64, verdict, whyNot, pick string, device *openbot.Device) (serve.ManagerDecisionRateResult, error) {
			return pageManagerRateDecisionWith(c, time.Now, project, seq, verdict, whyNot, pick, device)
		},
		ManagerSetPolicy: func(requireCards bool, device *openbot.Device) (serve.ManagerHandOnPolicy, error) {
			return pageManagerSetPolicyWith(c, time.Now, requireCards, device)
		},
		ManagerLimits:       testPageLimits(time.Now),
		ManagerRules:        managerRules,
		ManagerWithdrawRule: managerWithdrawRule,
		ManagerClear:        func() error { return errTestNoAgent },
		ClearCheck: func() (serve.ClearCheck, error) {
			return serve.ClearCheck{Reasons: []string{"test server runs no real agent"}}, nil
		},
		ClearPick:        testClearPick(c, time.Now),
		Guard:            serve.TestGuard,
		ManagerGuard:     serve.TestGuard,
		DialogsGuard:     serve.TestGuard,
		AnswersGuard:     serve.TestGuard,
		ManagerSendGuard: serve.TestGuard,
		ManagerRateGuard: serve.TestGuard,
		MayRate:          func(*http.Request) bool { return true },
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
