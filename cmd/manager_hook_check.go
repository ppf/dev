package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

// systemCodexDir is Codex's system-wide configuration directory; tests override it.
var systemCodexDir = "/etc/codex"

// Ask Codex to resolve layered configuration and verify current hashes in the launch directory.
func checkManagerHooks(c *tmux.Client, dir, codexHome string) error {
	if err := managerhome.Check(codexHome); err != nil {
		return err
	}
	if err := checkManagerPolicyFiles(codexHome, dir); err != nil {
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
	if err := managerInventory(ctx, cancel, cmd, dir, codexHome); err != nil {
		return err
	}
	_, err = checkManagerTools(func(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
		launch := "cd " + tmux.ShellJoin(dir) + ` && exec env -i "PATH=$PATH" ` + tmux.ShellJoin(slices.Concat(env, []string{"codex"}, args)...)
		login := exec.CommandContext(ctx, shell, "-l", "-i", "-c", launch)
		login.Env = cmd.Env
		return login
	})
	return err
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
	if err := checkManagerPolicyFiles(home, dir); err != nil {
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
	realPaneDir, err := filepath.EvalSymlinks(v.Dir)
	if err != nil {
		return errors.New("unverified Codex manager pane or profile")
	}
	if v.Pane != pane || v.Name != herd.Manager || v.Kind != agent.Codex || v.Role != herd.RoleCoordinator || v.Herd == "" || v.Home != home || realPaneDir != dir {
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
	raw, err := call(3, `{"id":3,"method":"config/read","params":{"includeLayers":true,"cwd":`+string(cwd)+`}}`)
	if err != nil {
		return fmt.Errorf("config/read failed: %w; check codex --version and install a compatible Codex CLI", err)
	}
	if err := checkManagerConfigRead(raw, home); err != nil {
		return err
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

type managerConfigWidening struct {
	Store                         string              `toml:"cli_auth_credentials_store" json:"cli_auth_credentials_store"`
	Policy                        *managerShellPolicy `toml:"shell_environment_policy" json:"shell_environment_policy"`
	SandboxMode                   string              `toml:"sandbox_mode" json:"sandbox_mode"`
	DefaultPermissions            string              `toml:"default_permissions" json:"default_permissions"`
	Permissions                   map[string]any      `toml:"permissions" json:"permissions"`
	MCPServers                    map[string]any      `toml:"mcp_servers" json:"mcp_servers"`
	ApprovalPolicy                json.RawMessage     `toml:"-" json:"approval_policy"`
	ApprovalPolicyTOML            any                 `toml:"approval_policy" json:"-"`
	ApprovalsReviewer             string              `toml:"approvals_reviewer" json:"approvals_reviewer"`
	SandboxWorkspaceWrite         any                 `toml:"sandbox_workspace_write" json:"sandbox_workspace_write"`
	WebSearch                     string              `toml:"web_search" json:"web_search"`
	Plugins                       map[string]any      `toml:"plugins" json:"plugins"`
	Profiles                      map[string]any      `toml:"profiles" json:"profiles"`
	Profile                       string              `toml:"profile" json:"profile"`
	Notify                        any                 `toml:"notify" json:"notify"`
	Apps                          any                 `toml:"apps" json:"apps"`
	Agents                        any                 `toml:"agents" json:"agents"`
	Tools                         any                 `toml:"tools" json:"tools"`
	Instructions                  string              `toml:"instructions" json:"instructions"`
	DeveloperInstructions         string              `toml:"developer_instructions" json:"developer_instructions"`
	ModelInstructionsFile         string              `toml:"model_instructions_file" json:"model_instructions_file"`
	ExperimentalInstrFile         string              `toml:"experimental_instructions_file" json:"experimental_instructions_file"`
	CompactPrompt                 string              `toml:"compact_prompt" json:"compact_prompt"`
	ExperimentalCompactPromptFile string              `toml:"experimental_compact_prompt_file" json:"experimental_compact_prompt_file"`
	ExperimentalUnifiedExec       any                 `toml:"experimental_use_unified_exec_tool" json:"experimental_use_unified_exec_tool"`
	BrowserUse                    any                 `toml:"browser_use" json:"browser_use"`
	ComputerUse                   any                 `toml:"computer_use" json:"computer_use"`
	Goals                         any                 `toml:"goals" json:"goals"`
	CodeMode                      any                 `toml:"code_mode" json:"code_mode"`
	Skills                        any                 `toml:"skills" json:"skills"`
	Marketplaces                  any                 `toml:"marketplaces" json:"marketplaces"`
	Orchestrator                  any                 `toml:"orchestrator" json:"orchestrator"`
	Cloud                         any                 `toml:"cloud" json:"cloud"`
	JSReplNodePath                string              `toml:"js_repl_node_path" json:"js_repl_node_path"`
	JSReplModuleDirs              any                 `toml:"js_repl_node_module_dirs" json:"js_repl_node_module_dirs"`
	ProjectRootMarkers            []string            `toml:"project_root_markers" json:"project_root_markers"`
	AllowSymlinkedCodexHome       any                 `toml:"allow_symlinked_codex_home" json:"allow_symlinked_codex_home"`
	ModelProviders                map[string]any      `toml:"model_providers" json:"model_providers"`
	OpenAIBaseURL                 string              `toml:"openai_base_url" json:"openai_base_url"`
	Features                      map[string]any      `toml:"features" json:"features"`
}

// managerConfigKeys are the only top-level keys config.toml may hold: what dev writes, what Codex records about the
// user's own choices, and settings checkWideningFields limits.
var managerConfigKeys = []string{
	"approval_policy", "approvals_reviewer", "check_for_update_on_startup", "cli_auth_credentials_store", "features", "hooks",
	"model", "model_reasoning_effort", "model_reasoning_summary", "model_verbosity", "notice", "personality",
	"plan_mode_reasoning_effort", "projects", "sandbox_mode", "service_tier", "shell_environment_policy", "tui", "web_search",
}

func checkConfigKeys[V any](cfg map[string]V, source string) error {
	for _, key := range slices.Sorted(maps.Keys(cfg)) {
		if !slices.Contains(managerConfigKeys, key) {
			return fmt.Errorf("Codex manager profile (%s): setting %q is not allowed; remove it", source, key)
		}
	}
	return nil
}

func checkManagerConfigRead(raw []byte, home string) error {
	var r struct {
		Config managerConfigWidening `json:"config"`
		Layers []struct {
			Name struct {
				Type string `json:"type"`
				File string `json:"file"`
			} `json:"name"`
			Config map[string]json.RawMessage `json:"config"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("cannot verify effective Codex manager configuration: %w", err)
	}
	if r.Config.Policy == nil {
		return errors.New("cannot verify effective Codex manager shell policy")
	}
	if err := r.Config.Policy.check("effective config"); err != nil {
		return err
	}
	if r.Config.Store != "keyring" {
		return errors.New("restore cli_auth_credentials_store = \"keyring\" in the effective manager configuration")
	}
	if err := checkWideningFields(r.Config, "effective config", false); err != nil {
		return err
	}
	if len(r.Layers) == 0 {
		return errors.New("cannot verify Codex manager configuration layers")
	}
	wantCfg, err := filepath.EvalSymlinks(filepath.Join(home, "config.toml"))
	if err != nil {
		return fmt.Errorf("cannot verify Codex manager config path: %w", err)
	}
	seenUserLayer := false
	for _, layer := range r.Layers {
		if len(layer.Config) == 0 {
			continue
		}
		layerFile, err := filepath.EvalSymlinks(layer.Name.File)
		if err != nil {
			return fmt.Errorf("cannot verify Codex manager config layer %s (%s): %w", layer.Name.Type, layer.Name.File, err)
		}
		if layer.Name.Type != "user" || layerFile != wantCfg {
			return fmt.Errorf("unexpected Codex manager config layer %s (%s)", layer.Name.Type, layer.Name.File)
		}
		seenUserLayer = true
		layerBytes, err := json.Marshal(layer.Config)
		if err != nil {
			return err
		}
		var lc managerConfigWidening
		if err := json.Unmarshal(layerBytes, &lc); err != nil {
			return fmt.Errorf("cannot verify Codex manager config layer %s: %w", layer.Name.File, err)
		}
		if err := checkWideningFields(lc, layer.Name.File, true); err != nil {
			return err
		}
		if err := checkConfigKeys(layer.Config, layer.Name.File); err != nil {
			return err
		}
	}
	if !seenUserLayer {
		return errors.New("cannot verify Codex manager user configuration layer")
	}
	return nil
}

func checkWideningFields(cfg managerConfigWidening, source string, checkLayer bool) error {
	if cfg.SandboxMode != "" && cfg.SandboxMode != "read-only" {
		return fmt.Errorf("Codex manager profile (%s): sandbox_mode %q widens access", source, cfg.SandboxMode)
	}
	if cfg.DefaultPermissions != "" {
		return fmt.Errorf("Codex manager profile (%s): default_permissions %q is not allowed", source, cfg.DefaultPermissions)
	}
	if len(cfg.Permissions) > 0 {
		return fmt.Errorf("Codex manager profile (%s): custom permissions profiles are not allowed", source)
	}
	if len(cfg.MCPServers) > 0 {
		return fmt.Errorf("Codex manager profile (%s): mcp_servers in config are not allowed", source)
	}
	if err := checkApprovalPolicy(cfg.ApprovalPolicy, cfg.ApprovalPolicyTOML, source); err != nil {
		return err
	}
	if cfg.ApprovalsReviewer != "" && cfg.ApprovalsReviewer != "user" {
		return fmt.Errorf("Codex manager profile (%s): approvals_reviewer %q is not allowed", source, cfg.ApprovalsReviewer)
	}
	if !isEmptyValue(cfg.SandboxWorkspaceWrite) {
		return fmt.Errorf("Codex manager profile (%s): sandbox_workspace_write is not allowed", source)
	}
	if cfg.WebSearch != "" && cfg.WebSearch != "disabled" {
		return fmt.Errorf("Codex manager profile (%s): web_search %q is not allowed", source, cfg.WebSearch)
	}
	if len(cfg.Plugins) > 0 {
		return fmt.Errorf("Codex manager profile (%s): plugins in config are not allowed", source)
	}
	if len(cfg.Profiles) > 0 || cfg.Profile != "" {
		return fmt.Errorf("Codex manager profile (%s): config profiles are not allowed", source)
	}
	if !isEmptyValue(cfg.Notify) {
		return fmt.Errorf("Codex manager profile (%s): notify command is not allowed", source)
	}
	if !isEmptyValue(cfg.Apps) {
		return fmt.Errorf("Codex manager profile (%s): apps config is not allowed", source)
	}
	if !isEmptyValue(cfg.Agents) {
		return fmt.Errorf("Codex manager profile (%s): agents config is not allowed", source)
	}
	if !isEmptyValue(cfg.Tools) {
		return fmt.Errorf("Codex manager profile (%s): tools config is not allowed", source)
	}
	if cfg.Instructions != "" || cfg.DeveloperInstructions != "" || cfg.ModelInstructionsFile != "" || cfg.ExperimentalInstrFile != "" || cfg.CompactPrompt != "" || cfg.ExperimentalCompactPromptFile != "" {
		return fmt.Errorf("Codex manager profile (%s): custom instructions in config are not allowed", source)
	}
	if !isEmptyValue(cfg.ExperimentalUnifiedExec) || !isEmptyValue(cfg.BrowserUse) || !isEmptyValue(cfg.ComputerUse) || !isEmptyValue(cfg.Goals) || !isEmptyValue(cfg.CodeMode) || !isEmptyValue(cfg.Skills) || !isEmptyValue(cfg.Marketplaces) || !isEmptyValue(cfg.Orchestrator) || !isEmptyValue(cfg.Cloud) || cfg.JSReplNodePath != "" || !isEmptyValue(cfg.JSReplModuleDirs) || !isEmptyValue(cfg.AllowSymlinkedCodexHome) {
		return fmt.Errorf("Codex manager profile (%s): widening execution or runtime setting is not allowed", source)
	}
	if len(cfg.ModelProviders) > 0 || cfg.OpenAIBaseURL != "" {
		return fmt.Errorf("Codex manager profile (%s): custom model provider or base URL is not allowed", source)
	}
	if checkLayer && len(cfg.ProjectRootMarkers) > 0 || !checkLayer && len(cfg.ProjectRootMarkers) > 0 && (len(cfg.ProjectRootMarkers) != 1 || cfg.ProjectRootMarkers[0] != ".git") {
		return fmt.Errorf("Codex manager profile (%s): project_root_markers override is not allowed", source)
	}
	if checkLayer {
		for k, v := range cfg.Features {
			if enabled, ok := v.(bool); !ok || enabled {
				return fmt.Errorf("Codex manager profile (%s): features.%s cannot be enabled", source, k)
			}
		}
	}
	return nil
}

func checkApprovalPolicy(raw json.RawMessage, tomlVal any, source string) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return fmt.Errorf("Codex manager profile (%s): approval_policy must be unset, \"on-request\", or \"untrusted\"", source)
		}
		if s != "" && s != "on-request" && s != "untrusted" {
			return fmt.Errorf("Codex manager profile (%s): approval_policy %q is not allowed", source, s)
		}
	}
	if tomlVal != nil {
		s, ok := tomlVal.(string)
		if !ok || (s != "" && s != "on-request" && s != "untrusted") {
			return fmt.Errorf("Codex manager profile (%s): approval_policy %v is not allowed", source, tomlVal)
		}
	}
	return nil
}

func isEmptyValue(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case map[string]any:
		for _, val := range x {
			if !isEmptyValue(val) {
				return false
			}
		}
		return true
	case []any:
		return len(x) == 0
	case string:
		return x == ""
	}
	return false
}

func checkManagerPolicyFiles(codexHomeDir, dir string) error {
	if err := checkManagerShellPolicyAt(codexHomeDir, dir); err != nil {
		return err
	}
	if dir != "" {
		if err := managerhome.CheckNoGit(dir); err != nil {
			return fmt.Errorf("Codex manager directory: %w", err)
		}
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return fmt.Errorf("Codex manager directory: %w", err)
		}
		if err := rejectManagerDotCodex(filepath.Join(realDir, ".codex")); err != nil {
			return err
		}
	}
	if codexHomeDir != "" {
		if err := rejectRulesEntries(codexHomeDir); err != nil {
			return err
		}
		if err := checkConfigFileWidening(filepath.Join(codexHomeDir, "config.toml")); err != nil {
			return err
		}
	}
	if systemCodexDir != "" {
		if err := rejectSystemCodex(systemCodexDir); err != nil {
			return err
		}
	}
	return nil
}

func checkConfigFileWidening(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("Codex manager profile: read %s: %w", path, err)
	}
	var cfg managerConfigWidening
	if _, err := toml.Decode(string(raw), &cfg); err != nil {
		return fmt.Errorf("Codex manager profile: parse %s: %w", path, err)
	}
	if err := checkWideningFields(cfg, path, true); err != nil {
		return err
	}
	var keys map[string]any
	if _, err := toml.Decode(string(raw), &keys); err != nil {
		return fmt.Errorf("Codex manager profile: parse %s: %w", path, err)
	}
	return checkConfigKeys(keys, path)
}

func rejectRulesEntries(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, "rules")); err == nil {
		return fmt.Errorf("Codex manager profile: unexpected rules directory in %s", dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".rules") {
			return fmt.Errorf("Codex manager profile: unexpected rules file %s", filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

func rejectManagerDotCodex(dotCodex string) error {
	if _, err := os.Lstat(dotCodex); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("Codex manager profile: unexpected %s in manager directory", dotCodex)
}

func rejectSystemCodex(sysDir string) error {
	for _, name := range []string{"config.toml", "requirements.toml", "managed_config.toml"} {
		p := filepath.Join(sysDir, name)
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 0 {
			return fmt.Errorf("Codex manager profile: unexpected system Codex file %s", p)
		}
	}
	return rejectRulesEntries(sysDir)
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
