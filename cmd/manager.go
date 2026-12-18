package cmd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
)

// managerAutoStartEnv disables automatic manager starts when set to "0" or "false" (e.g. in tests).
const managerAutoStartEnv = "DEV_MANAGER_AUTO_START"

// managerWakeTrigger is a test seam replacing the background spawn of `dev manager wake`.
var managerWakeTrigger func(socket string, force bool, reason string)

func newManagerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "manager",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		Short: "Manage the background manager session",
		Long:  `Commands for operating the manager session (e.g. waking a closed manager under flock and quota checks).`,
	}
	cmd.AddCommand(newManagerWakeCmd(), &cobra.Command{
		Use: "prepare-profile", Short: "Create the private Codex manager profile without signing in or trusting hooks", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseCodexManager(tmux.New(), "dev manager prepare-profile"); err != nil {
				return err
			}
			home, err := managerhome.Prepare()
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), home)
			return nil
		},
	}, &cobra.Command{
		Use: "check-profile", Short: "Verify Codex manager sign-in, hooks and tool list from the manager directory with CODEX_HOME set", Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := checkCurrentManagerProfile(true); err != nil {
				return err
			}
			models, err := checkManagerTools(pathCodex)
			if err != nil {
				return err
			}
			return managerhome.WriteModels(os.Getenv("CODEX_HOME"), models)
		},
	}, newManagerMCPCmd())
	return cmd
}

func newManagerWakeCmd() *cobra.Command {
	var force, asJSON bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wake",
		Short: "Start the closed manager in the background when pending notes wait (flock, quota, cap, cooldown)",
		Long: `Start the closed manager session in the background (dev boss manager --background --agent <picked>) when
urgent notes or mature non-urgent notes wait in its pending queue (or unconditionally with --force).
Protected by a file lock (flock) against concurrent wake races, a daily wake cap, an error cooldown,
and a quota check across projects.toml's manager_auto_start_agents order (default: claude -> agy).
Marks a newly created manager as auto-started so it closes itself after 30 minutes idle when free.
Disabled when projects.toml sets manager_auto_start = false (or DEV_MANAGER_AUTO_START=0).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := tmux.New()
			if err := refuseCodexManager(c, "dev manager wake"); err != nil {
				return err
			}
			w, err := newManagerWaker(c, cmd.ErrOrStderr(), timeout, false)
			if err != nil {
				return err
			}
			res, wakeErr := w.Wake(cmd.Context(), force)
			if asJSON {
				return errors.Join(wakeErr, writeJSON(cmd.OutOrStdout(), res))
			}
			line := string(res.Outcome)
			if res.Agent != "" {
				line += " (" + res.Agent + ")"
			}
			if res.Reason != "" {
				line += ": " + res.Reason
			}
			_, perr := fmt.Fprintln(cmd.OutOrStdout(), line)
			return errors.Join(wakeErr, perr)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "wake even if no pending notes are waiting (still respects opt-out, flock, cap, cooldown and quota)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().DurationVar(&timeout, "timeout", bossStartTimeout, "timeout for starting the manager session")
	return cmd
}

// managerAutoStartConfig reads manager_auto_start / manager_auto_start_agents from projects.toml,
// respecting the DEV_MANAGER_AUTO_START=0|false quick opt-out env override.
func managerAutoStartConfig() (config.ManagerAutoStartConfig, error) {
	if env := strings.ToLower(strings.TrimSpace(os.Getenv(managerAutoStartEnv))); env == "0" || env == "false" || env == "off" {
		return config.ManagerAutoStartConfig{Enabled: false, Agents: slices.Clone(config.DefaultManagerAutoStartAgents)}, nil
	}
	path, err := config.DefaultPath()
	if err != nil {
		return config.ManagerAutoStartConfig{}, err
	}
	return config.ManagerAutoStart(path)
}

// managerAutoStartEnabled reports whether automatic manager starts are currently enabled.
func managerAutoStartEnabled() bool {
	cfg, err := managerAutoStartConfig()
	return err == nil && cfg.Enabled
}

func newManagerWaker(c *tmux.Client, warn io.Writer, timeout time.Duration, waitForLock bool) (*managerwake.Waker, error) {
	cfg, err := managerAutoStartConfig()
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return &managerwake.Waker{Enabled: false}, nil
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	socket, err := tmuxSocket(c)
	if err != nil {
		return nil, err
	}
	floor := managerwake.DefaultQuotaFloor
	if path, perr := config.DefaultPath(); perr == nil {
		if sc, serr := config.Selector(path); serr == nil && sc.MinRemainingPct != nil && *sc.MinRemainingPct > 0 {
			floor = *sc.MinRemainingPct
		}
	}
	dailyCap := managerwake.DefaultDailyCap
	if v := strings.TrimSpace(os.Getenv("DEV_MANAGER_WAKE_DAILY_CAP")); v != "" {
		if n, nerr := strconv.Atoi(v); nerr == nil && n > 0 {
			dailyCap = n
		}
	}
	cooldown := managerwake.DefaultErrorCooldown
	if v := strings.TrimSpace(os.Getenv("DEV_MANAGER_WAKE_COOLDOWN")); v != "" {
		if d, derr := time.ParseDuration(v); derr == nil && d > 0 {
			cooldown = d
		}
	}
	timeout = cmp.Or(timeout, bossStartTimeout)
	return &managerwake.Waker{
		Dir:           filepath.Join(stateDir, "manager"),
		ServerKey:     config.ServerKey(socket),
		Enabled:       cfg.Enabled,
		Agents:        cfg.Agents,
		QuotaFloor:    floor,
		DailyCap:      dailyCap,
		ErrorCooldown: cooldown,
		WaitForLock:   waitForLock,
		IsRunning: func() (bool, error) {
			return running(c, herd.Manager), nil
		},
		Pending: func(now time.Time) (managerwake.PendingStatus, error) {
			sum, err := inbox.ManagerPending(socket, now)
			if err != nil {
				return managerwake.PendingStatus{}, err
			}
			return managerwake.PendingStatus{Total: sum.Total, Urgent: sum.Urgent, Mature: sum.Mature}, nil
		},
		ReadQuota: func(ctx context.Context, agents []string, now time.Time) (*selector.QuotaSnapshot, error) {
			r, err := limitsReader()
			if err != nil {
				return nil, err
			}
			r.Allowed = agents
			r.Windows = true
			r.Now = now
			return selector.ReadQuota(ctx, r)
		},
		CanStartAgent: func(kind string) error {
			if err := managerwake.DefaultCanStartAgent(kind); err != nil {
				return err
			}
			return checkManagerStart(kind)
		},
		AgyModelForPool: func(ctx context.Context, pool string) (string, error) {
			return pickAgyManagerModel(ctx, pool, timeout)
		},
		Start: func(ctx context.Context, kind, model string) error {
			return startAutoManager(ctx, kind, model, timeout)
		},
		Warn: managerWarner(warn),
	}, nil
}

// pickAgyManagerModel selects an available agy model belonging to pool ("agy-gemini")
// from `agy models`, preferring coordinator-grade models first.
func pickAgyManagerModel(ctx context.Context, pool string, timeout time.Duration) (string, error) {
	t := min(cmp.Or(timeout, 15*time.Second), 15*time.Second)
	mctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	out, err := exec.CommandContext(mctx, agent.Agy, "models").Output()
	if err != nil {
		return "", err
	}
	models := agent.AgyModels(string(out))
	if len(models) == 0 {
		return "", errors.New("agy models listed no models")
	}
	return selectAgyModelForPool(models, pool)
}

func selectAgyModelForPool(models []string, pool string) (string, error) {
	if pool != "agy-gemini" {
		return "", fmt.Errorf("agy pool %s is not allowed (only agy-gemini)", pool)
	}
	var matching []string
	for _, m := range models {
		if selector.Pool(agent.Agy, m) == pool {
			matching = append(matching, m)
		}
	}
	if len(matching) == 0 {
		return "", fmt.Errorf("no agy model found for pool %s", pool)
	}
	preferred := []string{"gemini-4-neon-medium", "gemini-4-neon-high", "gemini-helium-high", "gemini-4-hydrogen-high"}
	for _, want := range preferred {
		if slices.Contains(matching, want) {
			return want, nil
		}
	}
	return matching[0], nil
}

// startAutoManager runs `dev boss manager --background --agent <kind> [--model <model>] --auto-started --no-serve`
// in a clean agent-free environment while preserving the tmux server target (TMUX / TMUX_TMPDIR).
func startAutoManager(ctx context.Context, kind, model string, timeout time.Duration) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	args := []string{"boss", herd.Manager, "--background", "--auto-started", "--no-serve", "--timeout", timeout.String()}
	if kind != "" {
		args = append(args, "--agent", kind)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	run := exec.CommandContext(ctx, exe, args...)
	run.Env = neutralWakeEnv(os.Environ(), "")
	var out bytes.Buffer
	run.Stdout, run.Stderr = &out, &out
	if err := run.Run(); err != nil {
		return fmt.Errorf("dev boss manager --background --agent %s: %w: %s", cmp.Or(kind, agent.Claude), err, strings.TrimSpace(out.String()))
	}
	return nil
}

// neutralWakeEnv strips agent/pane markers (TMUX_PANE, CLAUDECODE, DEV_AGENT, both bot markers, agent.ToolMarkers) so a
// wake spawned from inside a boss or a bot runs cleanly as a neutral background caller while
// keeping the tmux server target (setting TMUX=<socket>,0,-1 when socket is provided).
func neutralWakeEnv(base []string, socket string) []string {
	env := slices.DeleteFunc(slices.Clone(base), func(kv string) bool {
		return strings.HasPrefix(kv, "TMUX_PANE=") ||
			strings.HasPrefix(kv, "CLAUDECODE=") ||
			strings.HasPrefix(kv, agent.MarkerEnv+"=") ||
			strings.HasPrefix(kv, agent.CodexManagerEnv+"=") ||
			strings.HasPrefix(kv, agent.OpenBotMarkerEnv+"=") ||
			strings.HasPrefix(kv, agent.BotMarkerEnv+"=") ||
			agent.IsToolMarker(kv) ||
			(socket != "" && strings.HasPrefix(kv, "TMUX="))
	})
	if socket != "" {
		env = append(env, "TMUX="+socket+",0,-1")
	}
	return env
}

// triggerManagerWake launches a detached, non-blocking `dev manager wake` subprocess when auto-start
// is enabled and the manager is closed. Never blocks or fails the caller.
func triggerManagerWake(c *tmux.Client, socket string, force bool, reason string) {
	if managerWakeTrigger != nil {
		managerWakeTrigger(socket, force, reason)
		return
	}
	if testing.Testing() {
		return
	}
	if err := spawnManagerWake(c, socket, force); err != nil {
		managerWarner(os.Stderr)(fmt.Sprintf("wake (%s) not started: %v", reason, err))
	}
}

func spawnManagerWake(c *tmux.Client, socket string, force bool) error {
	cfg, err := managerAutoStartConfig()
	if err != nil || !cfg.Enabled {
		return err
	}
	if c != nil && running(c, herd.Manager) {
		return nil
	}
	if socket == "" && c != nil {
		if socket, err = tmuxSocket(c); err != nil {
			return err
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	stateDir, err := config.StateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(stateDir, "manager")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(dir, "wake.log")
	_ = trimServeLog(logPath)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()

	args := []string{"manager", "wake"}
	if force {
		args = append(args, "--force")
	}
	bg := exec.Command(exe, args...)
	bg.Env = neutralWakeEnv(os.Environ(), socket)
	bg.Stdout, bg.Stderr = logFile, logFile
	bg.Dir = "/"
	bg.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := bg.Start(); err != nil {
		return err
	}
	return bg.Process.Release()
}

// wakeManagerIfDue runs a bounded manager wake check from the periodic launchd tick (dev channels poll)
// so mature non-urgent notes or deferred urgent notes wake the closed manager automatically.
func wakeManagerIfDue(ctx context.Context, c *tmux.Client, stderr io.Writer) {
	if testing.Testing() {
		return
	}
	w, err := newManagerWaker(c, stderr, bossStartTimeout, false)
	if err != nil {
		fmt.Fprintf(stderr, "⚠ dev manager: wake config: %v\n", err)
		return
	}
	if _, err := w.Wake(ctx, false); err != nil {
		fmt.Fprintf(stderr, "⚠ dev manager: wake: %v\n", err)
	}
}

// managerWarner prints a manager wake warning to log and shows it with terminal-notifier when installed.
func managerWarner(log io.Writer) func(text string) {
	return func(text string) {
		if log != nil {
			fmt.Fprintf(log, "⚠ dev manager: %s\n", text)
		}
		bin, err := notify.Notifier()
		if err != nil {
			return
		}
		n := exec.Command(bin, "-title", "dev manager", "-message", text, "-group", "dev-manager-wake")
		n.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := n.Start(); err != nil {
			if log != nil {
				fmt.Fprintf(log, "⚠ dev manager: notification: %v\n", err)
			}
			return
		}
		_ = n.Process.Release()
	}
}
