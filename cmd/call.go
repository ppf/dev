package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/worktree"
)

func newCallCmd() *cobra.Command {
	var kind, topic, details string
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "call <project> --agent <claude|codex|agy> --topic <type> [--details <file>]",
		Short: "Start a private call worker under the active project boss",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManager(tmux.New(), "dev call"); err != nil {
				return err
			}
			if !callAgent(kind) || strings.TrimSpace(topic) == "" {
				return errors.New("call requires --agent claude, codex or agy and an explicit --topic")
			}
			if timeout <= 0 {
				return errors.New("--timeout must be positive")
			}
			if cmd.Flags().Changed("details") && details == "" {
				return errors.New("empty --details path")
			}
			return runCall(cmd, args[0], kind, topic, details, timeout)
		},
	}
	cmd.Flags().StringVar(&kind, "agent", "", "agent named in the project's topic list")
	cmd.Flags().StringVar(&topic, "topic", "", "exact top-level key in .dev/call/topics.toml")
	cmd.Flags().StringVar(&details, "details", "", "private Markdown file outside the repository")
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Minute, "time to wait for startup and the first reply")
	return cmd
}

type callOwner struct {
	Session      string `tmux:"session_id"`
	Pane         string `tmux:"pane_id"`
	PID          string `tmux:"pane_pid"`
	Dead         bool   `tmux:"pane_dead"`
	Conversation string `tmux:"@agent_session"`
	Inbox        string `tmux:"@dev_boss_inbox"`
}

func activeCallOwner(c *tmux.Client, project string) (callOwner, error) {
	if err := refuseCodexManager(c, "dev call"); err != nil {
		return callOwner{}, err
	}
	boss := herd.SessionName(project)
	a, err := control.Resolve(c, boss)
	if err != nil || !a.Boss || a.Project != project || a.State == "" {
		return callOwner{}, fmt.Errorf("no active project boss, run dev boss %s", project)
	}
	if pane := os.Getenv("TMUX_PANE"); pane != a.Pane {
		denied := fmt.Errorf("only the user or %s can start this call", boss)
		if agent.InAgent() {
			return callOwner{}, denied
		}
		if pane != "" {
			caller, err := tmux.Display[struct {
				ID    string `tmux:"pane_id"`
				State string `tmux:"@agent_state"`
			}](c, pane)
			if err != nil || caller.ID != pane || caller.State != "" {
				return callOwner{}, denied
			}
		}
	}
	owner, err := tmux.Display[callOwner](c, a.Pane)
	if err != nil || owner.Pane != a.Pane || owner.Session == "" || owner.PID == "" || owner.Dead || owner.Inbox == "off" {
		return callOwner{}, fmt.Errorf("%s coordinator or inbox unavailable", boss)
	}
	return owner, nil
}

func runCall(cmd *cobra.Command, project, kind, topic, details string, timeout time.Duration) error {
	ctx, err := loadSelectorContext(cmd, project, false)
	if err != nil {
		return err
	}
	c := tmux.New()
	owner, err := activeCallOwner(c, project)
	if err != nil {
		return err
	}
	dir, err := ctx.project.Dir()
	if err != nil {
		return err
	}
	root, ok := worktree.Root(dir)
	if !ok {
		return errors.New("call requires a Git project")
	}
	input, err := callInput(root, topic, kind, details)
	if err != nil {
		return err
	}
	state, err := config.StateDir()
	if err != nil {
		return err
	}
	start, err := callStart(cmd, ctx, kind, state)
	if err != nil {
		return err
	}
	base := filepath.Join(state, "calls")
	if !filepath.IsAbs(base) || strings.ContainsFunc(base, unicode.IsControl) {
		return errors.New("invalid call state directory")
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(root, base); err != nil || filepath.IsLocal(rel) {
		return errors.New("call notes must be outside the project")
	}
	notes, err := os.MkdirTemp(base, "call-")
	if err != nil {
		return err
	}
	wt := filepath.Base(notes)
	note := filepath.Join(notes, "notes.md")
	if err := os.WriteFile(note, nil, 0600); err != nil {
		return err
	}
	session := sidebar.SessionName(project, wt)
	boss := herd.SessionName(project)
	sameOwner := func() error {
		now, err := activeCallOwner(c, project)
		if err != nil || now != owner {
			return fmt.Errorf("%s coordinator changed or disappeared", boss)
		}
		return nil
	}
	opts := open.Options{Name: project, Path: dir, Worktree: wt, Agent: kind, Start: start, Detach: true, Boss: boss,
		Mark: func(name string) error {
			if err := sameOwner(); err != nil {
				return err
			}
			if err := herd.MarkStartedBy(c, name, owner.Pane, false); err != nil {
				return err
			}
			_, err := c.Run("set-option", "-t", tmux.SessionTarget(name), "@dev_call", "1")
			return err
		},
		WorkerGoTrimpath: ctx.project.WorkerGoTrimpath,
		CodexRules:       func(path string) (string, error) { return codexSessionRules(c, cmd.ErrOrStderr(), path, project) },
		CodexWriteDirs:   []string{notes},
	}
	if err := openCall(c, root, opts, cmd.ErrOrStderr(), timeout); err != nil {
		if _, gone := c.Run("has-session", "-t", tmux.SessionTarget(session)); gone == nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Check dev goto %s before retrying\n", session)
		}
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "%s\ndev goto %s\n", session, session)
	if details == "" {
		fmt.Fprintln(out, noCallDetails)
	}
	prompt := input + "\n\nTemat sesji: " + topic + "\nNotatka sesji: " + note +
		"\nCzytaj i zapisuj wyłącznie swoją notatkę pod tą ścieżką, także gdy opis podaje inną. Nie czytaj notatek innych sesji. Odpowiedz dokładnie: " + inbox.CallReady
	err = callTurn(c, session, boss, kind, prompt, sameOwner, timeout)
	phoneBoard(out, cmd.ErrOrStderr())
	if err != nil {
		return fmt.Errorf("%w — dev goto %s (inspect before retrying)", err, session)
	}
	fmt.Fprintln(out, inbox.CallReady)
	return nil
}

// phoneBoard prints the tailnet board for the phone, if there is one.
func phoneBoard(out, errOut io.Writer) {
	if urls, err := boardURLs(); err != nil {
		fmt.Fprintln(errOut, "⚠ mobile board unavailable")
	} else if urls.Tailnet != "" {
		fmt.Fprintln(out, urls.Tailnet)
	}
}

// Concurrent git worktree add commands race to write the same branch configuration.
func openCall(c *tmux.Client, root string, opts open.Options, out io.Writer, timeout time.Duration) error {
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	for deadline := time.Now().Add(timeout); ; time.Sleep(50 * time.Millisecond) {
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("locking project for worktree creation: %w", err)
		}
		if time.Now().After(deadline) {
			return errors.New("timed out waiting to create the call worktree")
		}
	}
	return open.Run(c, opts, out)
}

func callTurn(c *tmux.Client, session, boss, kind, prompt string, sameOwner func() error, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	a, err := control.AwaitAgent(c, control.RealClock, session, timeout)
	if err != nil || !strings.EqualFold(a.Label, kind) {
		return errors.New("agent startup unconfirmed or timed out")
	}
	if a.State == "" {
		var left string
		switch kind {
		case agent.Codex:
			reason, e := codexUnhooked(c, io.Discard, a.Path, "UserPromptSubmit", "Stop")
			if e != nil || reason != "" {
				return errors.New("Codex state hooks unavailable")
			}
			left, err = control.CodexReady(c, control.RealClock, a.Pane, "", time.Until(deadline))
		case agent.Agy:
			hooked, e := agyHooked(a.Path)
			if e != nil || !hooked {
				return errors.New("agy state hooks unavailable")
			}
			left, err = control.AgyReady(c, control.RealClock, a.Pane, false, true, time.Until(deadline))
		}
		if err != nil || left != "" {
			return errors.New("agent startup blocked by a dialog or timeout")
		}
	}
	guard := func() error {
		worker, err := control.Resolve(c, session)
		if err != nil || worker.Pane != a.Pane || worker.StartedBy != boss || worker.Outside || worker.State != agent.Idle || worker.Label != a.Label || worker.Note != "" {
			return errors.New("worker changed or is not idle")
		}
		st, err := control.ReadStatus(c, a.Pane)
		if err != nil || st.Prompts != "" && st.Prompts != "0" {
			return errors.New("first turn already started or unavailable")
		}
		if time.Now().After(deadline) {
			return control.ErrTimeout
		}
		if err := sameOwner(); err != nil {
			return err
		}
		capture, err := c.Run("capture-pane", "-p", "-e", "-t", a.Pane)
		if err != nil || screen.ClassifyPanel(kind, st.Trusted(), st.WaitingFor, capture) != screen.PanelReady {
			return errors.New("agent input unavailable, dialog or draft")
		}
		return nil
	}
	remaining := time.Until(deadline)
	st, err := control.PromptWaitGuarded(c, control.RealClock, a.Pane, prompt, min(10*time.Second, remaining), remaining, func() {}, guard)
	if err != nil || st.Prompts != "1" || st.Trusted() != agent.Idle {
		reason := "first turn unconfirmed"
		switch {
		case errors.Is(err, control.ErrTimeout):
			reason = "first turn timed out"
		case errors.Is(err, control.ErrStalled):
			reason = "no prompt hook confirmation"
		case st.Trusted() == agent.Waiting:
			reason = "waiting for a decision"
		case control.NotSent(err):
			reason = "not sent, check owner, worker or dialog"
		}
		return fmt.Errorf("%s (state %s)", reason, cmp.Or(st.Trusted(), "unknown"))
	}
	// WorkerHook writes the Stop note after recording idle. A screen can echo the entire prompt.
	for time.Now().Before(deadline) {
		note, err := c.Run("show-options", "-pqv", "-t", a.Pane, inbox.OptNote)
		if err != nil {
			return errors.New("worker disappeared after first turn")
		}
		if note = strings.TrimSpace(note); note != "" {
			if note != inbox.Finished+": "+inbox.CallReady {
				return errors.New("idle without the expected reply")
			}
			current, err := control.ReadStatus(c, a.Pane)
			if err != nil || current.Prompts != "1" || current.Trusted() != agent.Idle {
				return errors.New("worker changed after the first turn")
			}
			return sameOwner()
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("idle, timed out waiting for the Stop reply")
}
