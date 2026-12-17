package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

type managerContext struct {
	ready  *os.File
	thread string
}

// Replace before pane lookup. A same-thread compact consumes SessionStart even if tmux is down.
func managerReadyPath(launch string, invalidate bool) (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("manager-context-%x", sha256.Sum256([]byte(launch))))
	if invalidate {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return path, nil
}

var errManagerInvalidation = errors.New("cannot invalidate manager readiness")
var errManagerStale = errors.New("manager readiness may be stale")

// confirmedManagerThread is the thread whose SessionStart completed for launch, "" for none.
func confirmedManagerThread(launch string) (string, error) {
	path, err := managerReadyPath(launch, false)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSuffix(string(data), "\n"), err
}

// A thread the model or /new opened starts with source "startup" too, and one left unconfirmed can compact: only the
// launch's first thread may start, and only the confirmed one compact. /clear and /resume are the user's.
var errManagerSecond = errors.New("another Codex thread already is this manager")

func managerGate(launch, event string, input []byte) (managerContext, error) {
	if source := agent.ParseHook(input).Source; event == "SessionStart" && (source == "startup" || source == "compact") {
		confirmed, err := confirmedManagerThread(launch)
		if err != nil {
			return managerContext{}, fmt.Errorf("%w: %w", errManagerInvalidation, err)
		}
		if thread := agent.HookSession(input).ID; confirmed != "" && thread != confirmed {
			return managerContext{thread: thread}, errManagerSecond
		}
	}
	path, err := managerReadyPath(launch, event == "SessionStart")
	if err != nil {
		if event == "SessionStart" {
			err = fmt.Errorf("%w: %w", errManagerInvalidation, err)
		}
		return managerContext{}, err
	}
	g := managerContext{thread: agent.HookSession(input).ID}
	if g.thread == "" {
		return g, errors.New("missing manager thread")
	}
	if event == "SessionStart" {
		g.ready, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		return g, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return g, err
	}
	if confirmed := strings.TrimSuffix(string(data), "\n"); confirmed != "" && confirmed != g.thread {
		return g, errManagerSecond
	} else if confirmed == "" {
		return g, errors.New("manager context unconfirmed for this thread")
	}
	return g, nil
}

// The launch mark requires verification. It cannot authorize a cwd fallback or a different pane.
func managerPane(c *tmux.Client, launch, pane, event string, input []byte) (managerContext, error) {
	gate, gateErr := managerGate(launch, event, input)
	paneErr := verifyManagerPane(c, launch, pane, input)
	if gateErr != nil && event == "SessionStart" && !errors.Is(gateErr, errManagerSecond) {
		if paneErr == nil {
			paneErr = inbox.BlockManagerContext(c, pane)
		}
		if errors.Is(gateErr, errManagerInvalidation) && paneErr != nil {
			return gate, errors.Join(errManagerStale, gateErr, paneErr)
		}
	}
	return gate, errors.Join(gateErr, paneErr)
}

func verifyManagerPane(c *tmux.Client, launch, pane string, input []byte) error {
	if pane == "" || os.Getenv("TMUX") == "" {
		return errors.New("missing manager pane")
	}
	got, ok, err := agent.CodexPane(c, input, pane)
	if err != nil {
		return err
	}
	if !ok || got != pane {
		return errors.New("unverified manager pane")
	}
	return managerOwner(c, launch, pane)
}

func managerOwner(c *tmux.Client, launch, pane string) error {
	type owner struct {
		Pane string `tmux:"pane_id"`
		PID  string `tmux:"pane_pid"`
		Name string `tmux:"session_name"`
		Kind string `tmux:"@dev_boss_agent"`
		Role string `tmux:"@dev_boss_pane"`
		Herd string `tmux:"@dev_herd"`
	}
	v, err := tmux.Display[owner](c, pane)
	if err != nil {
		return err
	}
	_, binding, _ := strings.Cut(launch, ":")
	if v.Pane != pane || v.PID == "" || binding != v.PID+":"+pane+":"+os.Getenv("TMUX") ||
		v.Name != herd.Manager || v.Kind != agent.Codex || v.Role != herd.RoleCoordinator || v.Herd == "" {
		return errors.New("unconfirmed Codex manager owner")
	}
	return nil
}

// Malformed hook input has no reliable cwd. Only a verified parent can latch a refusal on its own pane.
func invalidateManagerStart(c *tmux.Client, launch, pane string) error {
	_, err := managerReadyPath(launch, true)
	if err == nil {
		return nil
	}
	if blockErr := blockManagerParent(c, launch, pane); blockErr != nil {
		return errors.Join(errManagerStale, err, blockErr)
	}
	return err
}

func blockManagerParent(c *tmux.Client, launch, pane string) error {
	if pane == "" || os.Getenv("TMUX") == "" {
		return errors.New("missing manager pane")
	}
	below, err := agent.CodexBelow(c, pane)
	if err != nil {
		return err
	}
	if !below {
		return errors.New("unverified manager parent")
	}
	if err := managerOwner(c, launch, pane); err != nil {
		return err
	}
	return inbox.BlockManagerContext(c, pane)
}

func refuseManager(cmd *cobra.Command, event string, cause error) {
	reason := "dev: manager context unverified. Check the coordinator pane."
	second := errors.Is(cause, errManagerSecond)
	if event == "UserPromptSubmit" && !second {
		reason += " If restoration failed, follow the original stop instructions before acting."
	}
	if second {
		reason = "dev: the manager already runs in another thread of this Codex, which stays the manager. Go back to it, or use /clear instead of /new."
	} else if errors.Is(cause, errManagerStale) {
		reason = "dev: failed to invalidate manager readiness and confirm a pane block. Readiness may be stale. Do not retry or reconnect to this launch. Keep work stopped until confirmed teardown, a fresh verified launch and a successful SessionStart."
	} else if event == "SessionStart" {
		reason += inbox.ManagerReload
	}
	if cause != nil && !second {
		reason += " Cause: " + cause.Error()
	}
	reply := map[string]any{"continue": false, "stopReason": reason}
	if event == "UserPromptSubmit" {
		reply = map[string]any{"decision": "block", "reason": reason}
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(reply); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
	}
}

func validManagerInput(state string, input []byte) bool {
	var h agent.Hook
	if json.Unmarshal(input, &h) != nil {
		return false
	}
	switch h.Event {
	case "SessionStart":
		switch h.Source {
		case "startup", "clear", "resume", "compact":
			return state == agent.Idle
		}
	case "Stop":
		return state == agent.Idle
	case "UserPromptSubmit":
		_, ok, err := agent.Resolve(state, input)
		return state == agent.Working && ok && err == nil
	}
	return false
}

func (g managerContext) start(cmd *cobra.Command, c *tmux.Client, pane string, hook agent.Hook) {
	hint := func(s todo.Store) string { return takeOverHint(cmd, s, pane, "", time.Now()) }
	delivered, err := inbox.WriteCodexManagerStart(cmd.OutOrStdout(), c, pane, hook.Source, g.thread, herd.CodexManagerPrompt, hint)
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
	}
	if !delivered {
		return
	}
	if _, err := fmt.Fprintln(g.ready, g.thread); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
	}
	if hook.Source != "compact" {
		if err := agent.Record(c, pane, agent.Idle, agent.Session{}, hook); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
		}
	}
}
