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
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

// Ask Codex to resolve layered configuration and verify current hashes in the launch directory.
func checkManagerHooks(c *tmux.Client, dir, codexHome string) error {
	if err := managerhome.Check(codexHome); err != nil {
		return err
	}
	if err := checkManagerShellPolicyAt(codexHome, dir); err != nil {
		return err
	}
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
	launchCmd := "cd " + tmux.ShellJoin(dir) + " && exec env " + tmux.ShellJoin("CODEX_HOME="+codexHome) + " codex app-server --listen stdio://"
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", launchCmd)
	cmd.Dir = dir
	cmd.Env = []string{}
	for line := range strings.Lines(env) {
		if !strings.HasPrefix(line, "-") && strings.Contains(line, "=") {
			cmd.Env = append(cmd.Env, strings.TrimSuffix(line, "\n"))
		}
	}
	return managerInventory(ctx, cancel, cmd, dir, codexHome)
}

// Launch and hooks run in the manager directory. Child commands can run elsewhere.
func checkCurrentManagerProfile(requireCWD bool) error {
	dir, err := config.ManagerDir()
	if err != nil {
		return err
	}
	home := os.Getenv("CODEX_HOME")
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
	if err := managerhome.Check(home); err != nil {
		return err
	}
	if err := checkManagerShellPolicyAt(home, dir); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--listen", "stdio://")
	cmd.Dir = dir
	return managerInventory(ctx, cancel, cmd, dir, home)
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

func managerInventory(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd, dir, home string) error {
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
				return nil, errors.New("Codex refused the request")
			}
			return reply.Result, nil
		}
		return nil, errors.Join(errors.New("no Codex response"), ctx.Err(), scan.Err())
	}
	init, err := call(1, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"dev","version":"1"},"capabilities":{"experimentalApi":true}}}`)
	var server struct{ CodexHome string }
	if err != nil || json.Unmarshal(init, &server) != nil || server.CodexHome != home {
		return errors.Join(errors.New("cannot verify manager CODEX_HOME; check Codex and unlock the OS keyring"), err)
	}
	result, err := call(2, `{"method":"initialized"}
{"id":2,"method":"hooks/list","params":{}}`)
	if err != nil {
		return fmt.Errorf("hooks/list failed: %w; check codex --version and install a compatible Codex CLI", err)
	}
	if err := checkManagerHookList(result, dir, home); err != nil {
		return fmt.Errorf("%w; inspect /hooks in the manager profile, including system and project hooks, and review only the three dev commands", err)
	}
	cwd, err := json.Marshal(dir)
	if err != nil {
		return err
	}
	raw, err := call(3, `{"id":3,"method":"config/read","params":{"includeLayers":false,"cwd":`+string(cwd)+`}}`)
	if err != nil {
		return fmt.Errorf("config/read failed: %w; check codex --version and install a compatible Codex CLI", err)
	}
	var r struct {
		Config struct {
			Store  string              `json:"cli_auth_credentials_store"`
			Policy *managerShellPolicy `json:"shell_environment_policy"`
		}
	}
	if json.Unmarshal(raw, &r) != nil || r.Config.Policy == nil {
		return errors.New("cannot verify effective Codex manager shell policy")
	}
	if err := r.Config.Policy.check("effective config"); err != nil {
		return err
	}
	if r.Config.Store != "keyring" {
		return errors.New("restore cli_auth_credentials_store = \"keyring\" in the effective manager configuration")
	}
	raw, err = call(4, `{"id":4,"method":"account/read","params":{"refreshToken":false}}`)
	var auth struct{ Account struct{ Type string } }
	if err != nil || json.Unmarshal(raw, &auth) != nil || auth.Account.Type != "chatgpt" {
		return fmt.Errorf("cannot verify Codex manager sign-in; enable or unlock the OS keyring and run %s", tmux.ShellJoin("env", "CODEX_HOME="+home, "codex", "login", "-c", `cli_auth_credentials_store="keyring"`))
	}
	return nil
}

type managerHook struct {
	Source, SourcePath                                    string
	EventName, HandlerType, Command, Matcher, TrustStatus string
	Enabled, Async                                        *bool
	AdditionalContextLimit                                int
}

func checkManagerHookList(raw []byte, dir, home string) error {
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
	counts := map[string]int{}
	for _, h := range result.Data[0].Hooks {
		if h.Enabled == nil {
			return errors.New("missing Codex hook status")
		}
		if !*h.Enabled {
			continue
		}
		if h.Source != "user" || h.SourcePath != filepath.Join(home, "hooks.json") {
			return errors.New("unexpected enabled hook outside the manager profile")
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
		if h.EventName == "sessionStart" {
			if h.Matcher != "^(startup|resume|clear|compact)$" || h.AdditionalContextLimit != inbox.ManagerContextTokens {
				return fmt.Errorf("manager SessionStart needs the four explicit sources and additionalContextLimit %d", inbox.ManagerContextTokens)
			}
		} else if h.Matcher != "" && h.Matcher != "*" {
			return fmt.Errorf("unexpected manager %s matcher", h.EventName)
		}
		counts[h.EventName]++
	}
	for _, key := range []string{"sessionStart", "userPromptSubmit", "stop"} {
		if counts[key] != 1 {
			return fmt.Errorf("manager requires one each of SessionStart, UserPromptSubmit and Stop (%s: %d)", key, counts[key])
		}
	}
	return nil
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
