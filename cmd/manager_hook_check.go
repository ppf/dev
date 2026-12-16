package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

// Ask Codex to resolve layered configuration and verify current hashes in the launch directory.
func checkManagerHooks(c *tmux.Client, dir, codexHome string) error {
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
	launchCmd := "cd " + tmux.ShellJoin(dir) + " && exec codex app-server --listen stdio://"
	if codexHome != "" {
		launchCmd = "cd " + tmux.ShellJoin(dir) + " && exec env " + tmux.ShellJoin("CODEX_HOME="+codexHome) + " codex app-server --listen stdio://"
	}
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", launchCmd)
	cmd.Dir = dir
	cmd.Env = []string{}
	for line := range strings.Lines(env) {
		if !strings.HasPrefix(line, "-") && strings.Contains(line, "=") {
			cmd.Env = append(cmd.Env, strings.TrimSuffix(line, "\n"))
		}
	}
	return managerInventory(ctx, cancel, cmd, dir)
}

// Launch and hooks run in the manager directory. Child commands can run elsewhere.
func checkCurrentManagerProfile(requireCWD bool) error {
	dir, err := config.ManagerDir()
	if err != nil {
		return err
	}
	home := os.Getenv("CODEX_HOME")
	if !filepath.IsAbs(home) {
		return errors.New("missing absolute manager CODEX_HOME")
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if requireCWD {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		real, err := filepath.EvalSymlinks(cwd)
		if err != nil {
			return err
		}
		if real != dir {
			return errors.New("unexpected Codex manager working directory")
		}
	} else if err := checkManagerShellPane(tmux.New(), dir, home); err != nil {
		return err
	}
	if err := checkManagerShellPolicyAt(home, dir); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--listen", "stdio://")
	cmd.Dir = dir
	return managerInventory(ctx, cancel, cmd, dir)
}

func checkManagerShellPane(c *tmux.Client, dir, home string) error {
	pane := os.Getenv("TMUX_PANE")
	v, err := tmux.Display[struct {
		Pane string `tmux:"pane_id"`
		Name string `tmux:"session_name"`
		Kind string `tmux:"@dev_boss_agent"`
		Role string `tmux:"@dev_boss_pane"`
		Herd string `tmux:"@dev_herd"`
		Home string `tmux:"@dev_codex_home"`
		Dir  string `tmux:"pane_current_path"`
	}](c, pane)
	if err != nil {
		return fmt.Errorf("cannot verify manager pane: %w", err)
	}
	if v.Pane != pane || v.Name != herd.Manager || v.Kind != agent.Codex || v.Role != herd.RoleCoordinator || v.Herd == "" || v.Home != home || v.Dir != dir {
		return errors.New("unverified Codex manager pane or profile")
	}
	return nil
}

func managerInventory(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, dir string) error {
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
	if err := checkManagerHookList(result, dir); err != nil {
		return err
	}
	cwd, err := json.Marshal(dir)
	if err != nil {
		return err
	}
	raw, err := call(3, `{"id":3,"method":"config/read","params":{"includeLayers":false,"cwd":`+string(cwd)+`}}`)
	if err != nil {
		return err
	}
	var r struct {
		Config struct {
			Policy *managerShellPolicy `json:"shell_environment_policy"`
		}
	}
	if json.Unmarshal(raw, &r) != nil || r.Config.Policy == nil {
		return errors.New("cannot verify effective Codex manager shell policy")
	}
	return r.Config.Policy.check("effective config")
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

// resolveManagerCodexHome reads CODEX_HOME from tmux's interactive login launch shell in dir, failing closed
// when the launch directory or environment cannot be verified.
func resolveManagerCodexHome(c *tmux.Client, dir string) (string, error) {
	if dir == "" {
		return "", errors.New("manager shell policy: missing manager launch directory")
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("manager shell policy: resolve launch directory %s: %w", dir, err)
	}
	out, err := c.RunFromHome("start-server", ";", "show-option", "-gv", "default-shell", ";", "show-environment", "-g")
	if err != nil {
		return "", fmt.Errorf("manager shell policy: reading tmux launch environment: %w", err)
	}
	shell, env, ok := strings.Cut(out, "\n")
	shell = strings.TrimSpace(shell)
	if !ok || !filepath.IsAbs(shell) {
		return "", errors.New("manager shell policy: missing manager launch shell")
	}
	var cmdEnv []string
	launchHome := ""
	for line := range strings.Lines(env) {
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, "-") || !strings.Contains(line, "=") {
			continue
		}
		cmdEnv = append(cmdEnv, line)
		if v, ok := strings.CutPrefix(line, "HOME="); ok {
			launchHome = v
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const mark = "<dev-codex-home>"
	ask := exec.CommandContext(ctx, shell, "-l", "-i", "-c", "cd "+tmux.ShellJoin(realDir)+` && printf '`+mark+`%s`+mark+`' "$CODEX_HOME"`)
	ask.Dir = realDir
	ask.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ask.WaitDelay = time.Second
	ask.Env = cmdEnv
	answer, err := ask.Output()
	parts := strings.Split(string(answer), mark)
	if len(parts) != 3 {
		if err == nil {
			err = errors.New("no answer")
		}
		return "", fmt.Errorf("manager shell policy: cannot verify CODEX_HOME from %s: %w", shell, err)
	}
	codexDir := parts[1]
	if codexDir != "" {
		if !filepath.IsAbs(codexDir) {
			return "", fmt.Errorf("manager shell policy: CODEX_HOME %q must be an absolute path", codexDir)
		}
		if real, serr := filepath.EvalSymlinks(codexDir); serr == nil {
			return real, nil
		}
		return codexDir, nil
	}
	if launchHome == "" {
		launchHome, err = os.UserHomeDir()
		if err != nil || launchHome == "" {
			return "", fmt.Errorf("manager shell policy: cannot resolve launch HOME: %w", err)
		}
	}
	if !filepath.IsAbs(launchHome) {
		return "", fmt.Errorf("manager shell policy: launch HOME %q must be an absolute path", launchHome)
	}
	return filepath.Join(launchHome, ".codex"), nil
}

// Bind the checked home to the launch so login files cannot select a different profile.
func checkManagerShellPolicy(c *tmux.Client, dir string) (string, error) {
	codexHomeDir, err := resolveManagerCodexHome(c, dir)
	if err != nil {
		return "", err
	}
	if err := checkManagerShellPolicyAt(codexHomeDir, dir); err != nil {
		return "", err
	}
	return codexHomeDir, nil
}

func checkManagerShellPolicyAt(codexHomeDir, dir string) error {
	var paths []string
	if codexHomeDir != "" {
		if !filepath.IsAbs(codexHomeDir) {
			return fmt.Errorf("manager shell policy: CODEX_HOME %q must be an absolute path", codexHomeDir)
		}
		paths = append(paths, filepath.Join(codexHomeDir, "config.toml"))
	}
	if dir != "" {
		if realDir, err := filepath.EvalSymlinks(dir); err == nil {
			dir = realDir
		}
		paths = append(paths, filepath.Join(dir, ".codex", "config.toml"))
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("manager shell policy: read %s: %w", p, err)
		}
		var cfg struct {
			ShellEnvPolicy managerShellPolicy `toml:"shell_environment_policy"`
		}
		if _, err := toml.Decode(string(raw), &cfg); err != nil {
			return fmt.Errorf("manager shell policy: parse %s: %w", p, err)
		}
		if err := cfg.ShellEnvPolicy.check(p); err != nil {
			return err
		}
	}
	return nil
}

type managerShellPolicy struct {
	Inherit                string            `toml:"inherit" json:"inherit"`
	Exclude                []string          `toml:"exclude" json:"exclude"`
	IncludeOnly            []string          `toml:"include_only" json:"include_only"`
	Set                    map[string]string `toml:"set" json:"set"`
	ExperimentalUseProfile bool              `toml:"experimental_use_profile" json:"experimental_use_profile"`
	Filters                any               `toml:"filters" json:"filters"`
}

func (policy managerShellPolicy) check(p string) error {
	if policy.ExperimentalUseProfile {
		return fmt.Errorf("manager shell policy (%s): experimental_use_profile may change manager identity", p)
	}
	if policy.Inherit != "" && policy.Inherit != "all" || policy.Filters != nil {
		return fmt.Errorf("manager shell policy (%s): cannot verify tmux inheritance", p)
	}
	inherited := []string{"TMUX", "TMUX_PANE", "CODEX_HOME", "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "PATH"}
	for _, key := range inherited {
		if _, ok := policy.Set[key]; ok {
			return fmt.Errorf("manager shell policy (%s): cannot override %s", p, key)
		}
	}
	markers := append([]string{agent.MarkerEnv, agent.CodexManagerEnv}, inherited...)
	for _, pat := range policy.Exclude {
		for _, m := range markers {
			matched, merr := filepath.Match(strings.ToUpper(pat), strings.ToUpper(m))
			if merr != nil || matched {
				return fmt.Errorf("manager shell policy (%s): shell_environment_policy.exclude %q strips %s", p, pat, m)
			}
		}
	}
	if len(policy.IncludeOnly) > 0 {
		for _, m := range markers {
			kept := false
			for _, pat := range policy.IncludeOnly {
				matched, merr := filepath.Match(strings.ToUpper(pat), strings.ToUpper(m))
				if merr != nil {
					return fmt.Errorf("manager shell policy (%s): invalid shell_environment_policy.include_only pattern %q: %w", p, pat, merr)
				}
				if matched {
					kept = true
					break
				}
			}
			if !kept {
				return fmt.Errorf("manager shell policy (%s): shell_environment_policy.include_only drops %s", p, m)
			}
		}
	}
	if v, ok := policy.Set[agent.MarkerEnv]; ok && v != agent.Codex {
		return fmt.Errorf("manager shell policy (%s): shell_environment_policy.set.%s overrides required %q", p, agent.MarkerEnv, agent.Codex)
	}
	if v, ok := policy.Set[agent.CodexManagerEnv]; ok && v != herd.Manager {
		return fmt.Errorf("manager shell policy (%s): shell_environment_policy.set.%s must be manager", p, agent.CodexManagerEnv)
	}
	return nil
}
