// Package tmux runs tmux commands and parses their formatted output.
package tmux

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ErrNoSocket is returned when a test binary tries to reach the user's default tmux server.
var ErrNoSocket = errors.New("tmux: socket override (-L) required under test")

// Error is a failed tmux invocation with its full argv, stdout and stderr.
type Error struct {
	Args   []string
	Stdout string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("tmux %s: %v", strings.Join(e.Args, " "), e.Err)
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// IsNoServer reports a failed tmux call to a server that isn't running (no socket, or nothing listening).
func IsNoServer(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && (strings.Contains(e.Stderr, "no server running") ||
		strings.Contains(e.Stderr, "error connecting") && strings.Contains(e.Stderr, "No such file or directory"))
}

// IsDuplicateSession reports a failed new-session whose name another call took first.
func IsDuplicateSession(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && strings.Contains(e.Stderr, "duplicate session")
}

// IsNoTarget reports a failed tmux call whose -t target names no session or window.
func IsNoTarget(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && (strings.Contains(e.Stderr, "can't find session") || strings.Contains(e.Stderr, "can't find window"))
}

// IsNoSession reports a failed tmux call needing a current target on a server with no session (one still reading
// its config, or kept up by exit-empty off): list-sessions answers it empty, list-panes -a fails.
func IsNoSession(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && strings.Contains(e.Stderr, "no current target")
}

// TimedOut reports a tmux call killed at the client's time limit (WithTimeout): its exit status says nothing of the
// server, least of all that a session is gone.
func TimedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

type runner func(args, env []string, dir string) (stdout, stderr []byte, err error)

// Client runs tmux commands against one server.
type Client struct {
	socket  string
	config  string
	env     []string
	run     runner
	fake    bool // run is a test double: no tmux process starts, so no socket is needed
	timeout time.Duration
}

// WithTimeout returns a shallow copy of c whose tmux subprocess calls are bounded by d.
func (c *Client) WithTimeout(d time.Duration) *Client {
	if c == nil {
		return nil
	}
	cp := *c
	cp.timeout = d
	return &cp
}

// Timeout returns the per-command timeout configured on c (0 means unbounded).
func (c *Client) Timeout() time.Duration {
	if c == nil {
		return 0
	}
	return c.timeout
}

// New returns a client for the server tmux itself picks (TMUX env, else default socket).
func New() *Client {
	return &Client{run: execTmux}
}

// DefaultSocket resolves tmux's target from the environment without contacting the server.
func DefaultSocket() (string, error) {
	if env := os.Getenv("TMUX"); env != "" {
		path, _, _ := strings.Cut(env, ",")
		return path, nil
	}
	dir, err := filepath.EvalSymlinks(cmp.Or(os.Getenv("TMUX_TMPDIR"), "/tmp"))
	if err != nil { // tmux takes /tmp then
		dir, err = filepath.EvalSymlinks("/tmp")
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("tmux-%d", os.Getuid()), "default"), nil
}

// NewIsolated returns a client for the server on socket name (-L), started with config (-f) if non-empty.
// Its child processes never inherit TMUX or TMUX_PANE, so nothing they spawn reaches another server;
// env entries are added on top.
func NewIsolated(socket, config string, env ...string) *Client {
	return &Client{socket: socket, config: config, env: append(environWithoutTmux(), env...), run: execTmux}
}

// NewFake returns a client whose commands go to run instead of tmux, for unit tests in other packages.
// run gets the command's arguments and returns its stdout or an error; an *Error it returns stands for
// tmux printing its Stderr and failing with its Err. Pane options missing at a row's end read as unset, as tmux prints
// them, so a new last one (never one amid the others) needs no change to the rows tests write. Interactive is refused under test.
func NewFake(run func(args []string) (string, error)) *Client {
	return &Client{fake: true, run: func(args, _ []string, _ string) ([]byte, []byte, error) {
		out, err := run(args)
		if e, ok := errors.AsType[*Error](err); ok {
			return []byte(out), []byte(e.Stderr), e.Err
		}
		return []byte(unsetOptions(args, out)), nil, err
	}}
}

// unsetOptions ends out's short rows with the empty values of the options they miss, when args end in a Format.
func unsetOptions(args []string, out string) string {
	if len(args) == 0 || !strings.HasSuffix(args[len(args)-1], "}"+Sep) || !strings.HasSuffix(out, rowEnd) {
		return out
	}
	names := strings.Split(strings.TrimSuffix(args[len(args)-1], Sep), Sep)
	rows := strings.Split(strings.TrimSuffix(out, rowEnd), rowEnd)
	for i, row := range rows {
		missing := names[min(strings.Count(row, Sep)+1, len(names)):]
		if !slices.ContainsFunc(missing, func(name string) bool { return !strings.HasPrefix(name, "#{@") }) {
			rows[i] += strings.Repeat(Sep, len(missing))
		}
	}
	return strings.Join(rows, rowEnd) + rowEnd
}

// Env returns the environment of an isolated client's child processes (nil for New: they inherit).
func (c *Client) Env() []string {
	return slices.Clone(c.env)
}

// Run executes one tmux command (or a ";"-chained list) and returns its stdout.
func (c *Client) Run(args ...string) (string, error) {
	return c.runIn("", c.env, args)
}

// ToolMarkers are the variables Codex and Antigravity set in the shells of their tool calls (agent.ToolMarkers).
var ToolMarkers = []string{"CODEX_THREAD_ID", "CODEX_SANDBOX", "ANTIGRAVITY_AGENT"}

// IsToolMarker reports kv, a KEY=value of an environment, setting one of ToolMarkers.
func IsToolMarker(kv string) bool {
	k, _, _ := strings.Cut(kv, "=")
	return slices.Contains(ToolMarkers, k)
}

// RunFromHome is Run from the home directory, for commands that may start the server: it keeps the starting
// client's directory, and once that is removed tmux 3.8 starts every pane in it, whatever -c says. It keeps the
// client's environment too, so ToolMarkers are left out: else each of the user's own panes would count as an agent's.
func (c *Client) RunFromHome(args ...string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	env := c.env
	if env == nil {
		env = os.Environ()
	}
	return c.runIn(home, slices.DeleteFunc(slices.Clone(env), IsToolMarker), args)
}

// ServerDir returns the tmux server's working directory: where it was started, or a pane's directory tmux 3.8
// stayed in when starting that pane failed (fork: no pty, EAGAIN).
func (c *Client) ServerDir() (string, error) {
	pid, err := c.Run("display-message", "-p", "#{pid}")
	if err != nil {
		return "", err
	}
	pid = strings.TrimSpace(pid)
	// lsof -p "" lists every process
	if _, err := strconv.Atoi(pid); err != nil {
		return "", fmt.Errorf("tmux server pid %q: %w", pid, err)
	}
	if runtime.GOOS == "linux" {
		return os.Readlink("/proc/" + pid + "/cwd")
	}
	// Absolute: popups and run-shell get the tmux server's PATH
	ctx := context.Background()
	if c.timeout > 0 {
		// lsof waits on a dead mount as tmux does on a hung server
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-a", "-p", pid, "-d", "cwd", "-Fn").Output()
	if err != nil {
		if e, ok := errors.AsType[*exec.ExitError](err); ok {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(e.Stderr)))
		}
		return "", fmt.Errorf("lsof on the tmux server (pid %s): %w", pid, err)
	}
	for line := range strings.Lines(string(out)) {
		if name, ok := strings.CutPrefix(line, "n"); ok {
			return strings.TrimSuffix(name, "\n"), nil
		}
	}
	return "", fmt.Errorf("lsof on the tmux server (pid %s): no cwd in %q", pid, out)
}

func (c *Client) runIn(dir string, env, args []string) (string, error) {
	if c.socket == "" && !c.fake && testing.Testing() {
		return "", ErrNoSocket
	}
	argv := c.argv(args)
	var stdout, stderr []byte
	var err error
	if !c.fake && c.timeout > 0 {
		stdout, stderr, err = execTmuxTimeout(c.timeout, argv, env, dir)
	} else {
		stdout, stderr, err = c.run(argv, env, dir)
	}
	if err != nil {
		return "", &Error{Args: argv, Stdout: string(stdout), Stderr: strings.TrimSpace(string(stderr)), Err: err}
	}
	return string(stdout), nil
}

func (c *Client) argv(args []string) []string {
	var argv []string
	if c.socket != "" {
		argv = append(argv, "-L", c.socket)
	}
	if c.config != "" {
		argv = append(argv, "-f", c.config)
	}
	return append(argv, args...)
}

// SessionTarget returns an exact-match target for session name, so "dev" never matches "dev-2".
func SessionTarget(name string) string {
	return "=" + name + ":"
}

func execTmux(args, env []string, dir string) ([]byte, []byte, error) {
	return execTmuxContext(context.Background(), args, env, dir)
}

func execTmuxTimeout(timeout time.Duration, args, env []string, dir string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return execTmuxContext(ctx, args, env, dir)
}

func execTmuxContext(ctx context.Context, args, env []string, dir string) ([]byte, []byte, error) {
	// -u: in a non-UTF-8 locale outside tmux the client prints control characters (Query's \x1f) as "_"
	cmd := exec.CommandContext(ctx, "tmux", append([]string{"-u"}, args...)...)
	if _, ok := ctx.Deadline(); ok {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 500 * time.Millisecond
	}
	cmd.Env, cmd.Dir = env, dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		err = errors.Join(ctx.Err(), err)
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

func environWithoutTmux() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TMUX=") && !strings.HasPrefix(kv, "TMUX_PANE=") {
			env = append(env, kv)
		}
	}
	return env
}

// startSettle is how long Start waits for tmux to fail fast (a client gone, a popup refused).
var startSettle = 300 * time.Millisecond

// Start runs a tmux command (a display-popup, blocking until closed) detached, holding no caller pipe open: its
// stderr goes to a file, read when it fails within startSettle; past that it counts as started. A fake runs it at once.
func (c *Client) Start(args ...string) error {
	switch {
	case c.fake:
		_, err := c.Run(args...)
		return err
	case c.socket == "" && testing.Testing():
		return ErrNoSocket
	}
	argv := c.argv(args)
	stderr, err := os.CreateTemp("", "dev-tmux-start-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(stderr.Name()) }()
	defer func() { _ = stderr.Close() }()
	cmd := exec.Command("tmux", append([]string{"-u"}, argv...)...)
	cmd.Env, cmd.Stderr = c.env, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return &Error{Args: argv, Err: err}
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			msg, readErr := os.ReadFile(stderr.Name())
			return &Error{Args: argv, Stderr: strings.TrimSpace(string(msg)), Err: errors.Join(err, readErr)}
		}
	case <-time.After(startSettle):
	}
	return nil
}

// Interactive runs a tmux command attached to this process's terminal (attach-session, popups).
func (c *Client) Interactive(args ...string) error {
	if c.socket == "" && testing.Testing() {
		return ErrNoSocket
	}
	argv := c.argv(args)
	cmd := exec.Command("tmux", argv...)
	cmd.Env = c.env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return &Error{Args: argv, Err: err}
	}
	return nil
}
