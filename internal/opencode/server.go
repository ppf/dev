package opencode

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/config"
)

// PasswordEnv gives OpenCode's server its password, and its TUI the one of the --server it connects to.
const PasswordEnv = "OPENCODE_PASSWORD"

// serverWait is how long StartServer waits for the server to say where it listens, listWait how long SignedIn does
// for it to list the plan's provider, both polled every serverPoll.
const (
	serverWait = 30 * time.Second
	listWait   = 15 * time.Second
	// stopWait is how long Stop gives the server to end by itself
	stopWait   = 5 * time.Second
	serverPoll = 50 * time.Millisecond
)

// Env is env for a worker's server, which keeps its files in dir, without the user's global files: no ~/.claude
// (CLAUDE.md, skills), and dir's config for ~/.config/opencode (AGENTS.md, instructions). The switch drops a project's
// CLAUDE.md too, so the config names it: a relative name is looked up in the project only. Its own database, as the
// user's background server resumes every unfinished turn it finds in its own when it starts, global files and all.
// OpenCode reads these in its server, not its TUI.
func Env(env []string, dir string) []string {
	return append(slices.Clip(env),
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_DISABLE_CLAUDE_CODE_PROMPT=1",
		"OPENCODE_CONFIG_DIR="+filepath.Join(dir, "config"),
		"OPENCODE_CONFIG=",
		`OPENCODE_CONFIG_CONTENT={"instructions":["CLAUDE.md"]}`,
		dbEnv+"="+filepath.Join(dir, dbFile),
	)
}

// dbEnv names OpenCode's database, dbFile the workers' in stateDir: their sessions and the plan's sign-in.
const (
	dbEnv  = "OPENCODE_DB"
	dbFile = "opencode.db"
)

// stateDir is dev's directory for its OpenCode servers, made private to the user.
func stateDir() (string, error) {
	state, err := config.StateDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(state, "opencode")
	return dir, os.MkdirAll(dir, 0o700)
}

// SignedIn reports, as nil, that the workers' database holds a sign-in to WorkerModel's provider; the error of one
// without names the command that makes it. dir is the worker's directory.
func (c *Client) SignedIn(dir string) error {
	path := "/api/integration?location%5Bdirectory%5D=" + url.QueryEscape(dir)
	for start := time.Now(); ; time.Sleep(serverPoll) {
		var all []struct {
			ID          string            `json:"id"`
			Connections []json.RawMessage `json:"connections"`
		}
		if err := c.call(http.MethodGet, path, nil, &all); err != nil {
			return err
		}
		for _, i := range all {
			if i.ID != WorkerModel.ProviderID {
				continue
			}
			if len(i.Connections) > 0 {
				return nil
			}
			state, err := stateDir()
			if err != nil {
				return err
			}
			return fmt.Errorf("opencode: dev's workers aren't signed in to %s (their database is apart from yours): run once in a plain terminal: %s='%s' %s --standalone auth login %s",
				i.ID, dbEnv, filepath.Join(state, dbFile), Command, i.ID)
		}
		// A server just started lists none at first
		if time.Since(start) > listWait {
			return fmt.Errorf("opencode: the server lists no %s within %s", WorkerModel.ProviderID, listWait)
		}
	}
}

// LockLocalStart serializes the slot check through registration of the new worker.
func LockLocalStart(ctx context.Context) (func(), error) {
	return lockFile(ctx, "local-start.lock")
}

// lockFile waits, until ctx ends, for the lock called name in stateDir and returns what frees it.
func lockFile(ctx context.Context, name string) (unlock func(), err error) {
	dir, err := stateDir()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := ctx.Err()
		if err == nil {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		}
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.Join(err, f.Close())
		}
		select {
		case <-ctx.Done():
		case <-time.After(serverPoll):
		}
	}
}

var listening = regexp.MustCompile(`(?m)^server listening on (http://\S+)\n`)

// StartServer starts an OpenCode server (the binary at path) of one worker's own, with Env, in its own process
// session, and returns it once it listens, or ends it with ctx: the user's shared background server runs with
// whatever environment started it, and can't be asked which files it loads.
func StartServer(ctx context.Context, path string) (Service, error) {
	return StartWorkerServer(ctx, path, nil)
}

func StartWorkerServer(ctx context.Context, path string, local *Local) (Service, error) {
	dir, err := stateDir()
	if err != nil {
		return Service{}, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o700); err != nil {
		return Service{}, err
	}
	// One start at a time: servers migrating the one database at once fail, all but the first
	unlock, err := lockFile(ctx, "start.lock")
	if err != nil {
		return Service{}, err
	}
	defer unlock()
	// A file, not a pipe: the server outlives this process
	out, err := os.CreateTemp(dir, "server-*.log")
	if err != nil {
		return Service{}, err
	}
	defer func() { _ = out.Close(); _ = os.Remove(out.Name()) }()
	password := rand.Text()
	cmd := exec.Command(path, "serve", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Env = append(Env(os.Environ(), dir), PasswordEnv+"="+password)
	if local != nil {
		settings, err := local.environment()
		if err != nil {
			return Service{}, err
		}
		cmd.Env = append(cmd.Env, settings...)
		cmd.Env = append(cmd.Env, dbEnv+"="+filepath.Join(dir, "local.db"))
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return Service{}, fmt.Errorf("opencode: server: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	timeout := time.After(serverWait)
	for {
		said, err := os.ReadFile(out.Name())
		if err != nil {
			return Service{}, errors.Join(err, cmd.Process.Kill())
		}
		if m := listening.FindSubmatch(said); m != nil {
			started, err := processStart(cmd.Process.Pid)
			if err == nil && started == "" {
				err = errors.New("opencode: the server ended as it started")
			}
			if err != nil {
				return Service{}, errors.Join(err, cmd.Process.Kill())
			}
			return Service{URL: string(m[1]), Password: password, PID: cmd.Process.Pid, Started: started}, nil
		}
		select {
		case err := <-exited:
			// Read again: it may have said why since
			said, _ = os.ReadFile(out.Name())
			return Service{}, fmt.Errorf("opencode: the server ended (%v): %s", err, strings.TrimSpace(string(said)))
		case <-ctx.Done():
			return Service{}, errors.Join(ctx.Err(), cmd.Process.Kill())
		case <-timeout:
			return Service{}, errors.Join(fmt.Errorf("opencode: the server didn't listen within %s: %s", serverWait, strings.TrimSpace(string(said))), cmd.Process.Kill())
		case <-time.After(serverPoll):
		}
	}
}

// Stop ends the server, one that hangs too; one gone already is no error.
func (s Service) Stop() error {
	if err := s.signal(syscall.SIGTERM); err != nil {
		return err
	}
	for start := time.Now(); time.Since(start) < stopWait; time.Sleep(serverPoll) {
		// An error doesn't say it ended: SIGKILL checks again
		if on, err := s.running(); err == nil && !on {
			return nil
		}
	}
	return s.signal(syscall.SIGKILL)
}

// signal sends sig to the server if it still runs.
func (s Service) signal(sig syscall.Signal) error {
	if on, err := s.running(); err != nil || !on {
		return err
	}
	if err := syscall.Kill(s.PID, sig); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// running reports that process PID still is the server: another one that got its number started at another time.
func (s Service) running() (bool, error) {
	if s.Started == "" {
		return false, fmt.Errorf("opencode: server process %d has no start time recorded", s.PID)
	}
	started, err := processStart(s.PID)
	return started != "" && started == s.Started, err
}

// processStart is when process pid started, as ps prints it; empty for one that is gone or a zombie.
func processStart(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("opencode: no server process: %d", pid)
	}
	cmd := exec.Command("ps", "-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	// Out of the terminal's reach: a ps that Ctrl-C ends says nothing about pid
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("opencode: server process %d: %w", pid, err)
	}
	stat, started, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if strings.HasPrefix(stat, "Z") {
		return "", nil
	}
	return strings.TrimSpace(started), nil
}

// recordLock guards the workers' records: Forget must not remove one that Save puts there after it looked.
const recordLock = "record.lock"

// serviceFile is the file naming the server of the worker whose session is id.
func serviceFile(id string) (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	if id == "" || id != filepath.Base(id) {
		return "", fmt.Errorf("opencode: no session id: %q", id)
	}
	return filepath.Join(dir, id+".json"), nil
}

// Save records s as the server of the worker whose session is id, readable by the user only.
func (s Service) Save(id string) error {
	path, err := serviceFile(id)
	if err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	unlock, err := lockFile(context.Background(), recordLock)
	if err != nil {
		return err
	}
	defer unlock()
	tmp := fmt.Sprintf("%s.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Forget removes the record of s as session id's server, unless a newer one took its place.
func (s Service) Forget(id string) error {
	path, err := serviceFile(id)
	if err != nil {
		return err
	}
	unlock, err := lockFile(context.Background(), recordLock)
	if err != nil {
		return err
	}
	defer unlock()
	if now, err := ReadService(id); err != nil || now != s {
		return nil
	}
	return os.Remove(path)
}

// ReadService reads the server of the worker whose session is id, as Save recorded it.
func ReadService(id string) (Service, error) {
	path, err := serviceFile(id)
	if err != nil {
		return Service{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Service{}, fmt.Errorf("opencode: the worker has no server of its own (its TUI exited, or an older dev started it: start it again): %w", err)
	}
	var s Service
	if err := json.Unmarshal(data, &s); err != nil {
		return Service{}, fmt.Errorf("opencode: %s: %w", path, err)
	}
	if s.URL == "" {
		return Service{}, fmt.Errorf("opencode: %s names no server URL", path)
	}
	return s, nil
}
