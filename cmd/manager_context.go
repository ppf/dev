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

func managerGate(launch, event string, input []byte) (managerContext, error) {
	path, err := managerReadyPath(launch, event == "SessionStart")
	if err != nil {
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
	if string(data) != g.thread+"\n" {
		return g, errors.New("manager context unconfirmed for this thread")
	}
	return g, nil
}

// The launch mark requires verification. It cannot authorize a cwd fallback or a different pane.
func managerPane(c *tmux.Client, launch, pane, event string, input []byte) (managerContext, error) {
	gate, gateErr := managerGate(launch, event, input)
	if pane == "" || os.Getenv("TMUX") == "" {
		return gate, errors.New("missing manager pane")
	}
	got, ok, err := agent.CodexPane(c, input, pane)
	if err != nil {
		return gate, err
	}
	if !ok || got != pane {
		return gate, errors.New("unverified manager pane")
	}
	if err := managerOwner(c, launch, pane); err != nil {
		return gate, err
	}
	if gateErr != nil && event == "SessionStart" {
		gateErr = errors.Join(gateErr, inbox.BlockManagerContext(c, pane))
	}
	return gate, gateErr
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
	if err == nil || pane == "" || os.Getenv("TMUX") == "" {
		return err
	}
	below, lookupErr := agent.CodexBelow(c, pane)
	if lookupErr != nil || !below {
		return errors.Join(err, lookupErr)
	}
	if ownerErr := managerOwner(c, launch, pane); ownerErr != nil {
		return errors.Join(err, ownerErr)
	}
	return errors.Join(err, inbox.BlockManagerContext(c, pane))
}

func refuseManager(cmd *cobra.Command, event string) {
	if event == "UserPromptSubmit" {
		fmt.Fprintln(cmd.OutOrStdout(), `{"decision":"block","reason":"dev: manager context unverified. Resume before acting."}`)
	} else {
		fmt.Fprintln(cmd.OutOrStdout(), `{"continue":false,"stopReason":"dev: manager context unverified. Check the coordinator pane and resume before acting."}`)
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
