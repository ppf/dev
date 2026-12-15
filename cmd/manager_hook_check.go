package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

// Ask Codex to resolve layered configuration and verify current hashes in the launch directory.
func checkManagerHooks(c *tmux.Client, dir string) error {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	out, err := c.RunFromHome("start-server", ";", "show-option", "-gv", "default-shell", ";", "show-environment", "-g")
	if err != nil {
		return err
	}
	shell, env, ok := strings.Cut(out, "\n")
	if !ok || !filepath.IsAbs(shell) {
		return errors.New("missing manager launch shell")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", "cd "+tmux.ShellJoin(dir)+" && exec codex app-server --listen stdio://")
	cmd.Dir = dir
	cmd.Env = []string{}
	for line := range strings.Lines(env) {
		if !strings.HasPrefix(line, "-") && strings.Contains(line, "=") {
			cmd.Env = append(cmd.Env, strings.TrimSuffix(line, "\n"))
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = stdout.Close() })()
	defer func() {
		_ = in.Close()
		defer time.AfterFunc(time.Second, cancel).Stop()
		_ = cmd.Wait()
	}()
	scan := bufio.NewScanner(stdout)
	scan.Buffer(nil, 4<<20)
	call := func(id int, request string) (json.RawMessage, error) {
		if _, err := fmt.Fprintln(in, request); err != nil {
			return nil, err
		}
		for scan.Scan() {
			var reply struct {
				ID     int
				Result json.RawMessage
				Error  json.RawMessage
			}
			if json.Unmarshal(scan.Bytes(), &reply) != nil || reply.ID != id {
				continue
			}
			if len(reply.Error) > 0 || len(reply.Result) == 0 {
				return nil, errors.New("Codex refused hook inventory")
			}
			return reply.Result, nil
		}
		return nil, errors.Join(errors.New("no Codex hook inventory"), ctx.Err(), scan.Err())
	}
	if _, err := call(1, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"dev","version":"1"},"capabilities":{"experimentalApi":true}}}`); err != nil {
		return err
	}
	result, err := call(2, `{"method":"initialized"}
{"id":2,"method":"hooks/list","params":{}}`)
	if err != nil {
		return err
	}
	return checkManagerHookList(result, dir)
}

type managerHook struct {
	EventName, HandlerType, Command, Matcher, TrustStatus string
	Enabled, Async                                        *bool
	AdditionalContextLimit                                int
}

func checkManagerHookList(raw []byte, dir string) error {
	var result struct {
		Data []struct {
			Cwd              string
			Hooks            []managerHook
			Warnings, Errors []json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if len(result.Data) != 1 || result.Data[0].Cwd != dir || len(result.Data[0].Errors)+len(result.Data[0].Warnings) > 0 {
		return errors.New("cannot verify effective Codex manager hooks")
	}
	sources := []string{"startup", "resume", "clear", "compact"}
	counts := map[string]int{}
	for _, h := range result.Data[0].Hooks {
		if h.Enabled == nil {
			return errors.New("missing Codex hook status")
		}
		if !*h.Enabled {
			continue
		}
		state := "idle"
		switch h.EventName {
		case "sessionStart", "stop":
		case "userPromptSubmit":
			state = "working"
		default:
			return errors.New("Codex manager allows enabled hooks only for SessionStart, UserPromptSubmit and Stop")
		}
		if h.HandlerType != "command" || h.Async == nil || *h.Async || h.TrustStatus != "trusted" || h.Command != "dev state --codex "+state {
			return fmt.Errorf("manager needs a trusted synchronous dev state --codex %s hook on %s", state, h.EventName)
		}
		if h.EventName != "sessionStart" {
			if h.Matcher != "" && h.Matcher != "*" {
				return fmt.Errorf("unexpected manager %s matcher", h.EventName)
			}
			counts[h.EventName]++
			continue
		}
		if h.AdditionalContextLimit != inbox.ManagerContextTokens {
			return fmt.Errorf("manager SessionStart needs additionalContextLimit %d", inbox.ManagerContextTokens)
		}
		pattern := h.Matcher
		if strings.HasPrefix(pattern, "^(") && strings.HasSuffix(pattern, ")$") {
			pattern = pattern[2 : len(pattern)-2]
		}
		if pattern == "" || pattern == "*" {
			return errors.New("manager SessionStart needs explicit sources")
		}
		for _, source := range strings.Split(pattern, "|") {
			if !slices.Contains(sources, source) {
				return errors.New("unsupported manager SessionStart matcher")
			}
			counts[source]++
		}
	}
	for _, key := range append(sources, "userPromptSubmit", "stop") {
		if counts[key] != 1 {
			return fmt.Errorf("manager requires exactly one SessionStart per source and one UserPromptSubmit and Stop hook (%s: %d)", key, counts[key])
		}
	}
	return nil
}
