package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

const closedModel = "gpt-6.3-astra"

var errClosedWorker = errors.New("closed project requires a fresh Codex worker: dev agent start with --agent codex from a coordinator")

func closedDirectory(p config.Project) (string, error) {
	if !p.ClosedCodex || !slices.Contains(p.Agents, agent.Codex) {
		return "", errors.New("closed project requires closed_codex and codex in agents")
	}
	if p.ShareMemory {
		return "", errors.New("closed project cannot use share_memory")
	}
	dir, err := p.Dir()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("closed project requires an absolute path")
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if dir == "/" {
		return "", errors.New("closed project cannot be the filesystem root")
	}
	for d := dir; ; d = filepath.Dir(d) {
		_, err := os.Lstat(filepath.Join(d, ".git"))
		if err == nil {
			return "", errors.New("closed project has .git in or above its directory")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	// Trusted project configuration can take precedence over command-line settings.
	for _, name := range []string{"config.toml", "hooks.json"} {
		_, err := os.Lstat(filepath.Join(dir, ".codex", name))
		if err == nil {
			return "", fmt.Errorf("closed project cannot load .codex/%s", name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return dir, nil
}

// closedStart is start with the model and effort a closed project's Codex always runs, where none is given.
func closedStart(cmd *cobra.Command, project string, start agent.Start) (agent.Start, error) {
	projects, _, err := loadProjects(cmd)
	if err != nil {
		return start, err
	}
	if p, _ := config.Find(projects, project); p.ClosedCodex {
		start.Model, start.Effort = cmp.Or(start.Model, closedModel), cmp.Or(start.Effort, "medium")
	}
	return start, nil
}

func checkClosedPane(c *tmux.Client, pane, name string) error {
	if pane == "" {
		return errClosedWorker
	}
	state, err := tmux.Display[struct {
		Session string `tmux:"session_name"`
		Project string `tmux:"@project"`
		Starter string `tmux:"@dev_started_by"`
		Herd    string `tmux:"@dev_herd"`
	}](c, pane)
	if err != nil {
		return fmt.Errorf("closed project: cannot verify worker pane: %w", err)
	}
	if state.Session != name || state.Project != name || state.Starter == "" || state.Herd != "" {
		return errClosedWorker
	}
	return nil
}

// Run inside the pane: the probe and TUI use the same executable, cwd, environment
// and overrides. Neither shell aliases nor the ordinary worker flags participate.
func newClosedCodexCmd() *cobra.Command {
	return &cobra.Command{Use: "closed-codex-run <project>", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkClosedPane(tmux.New(), os.Getenv("TMUX_PANE"), args[0]); err != nil {
			return err
		}
		projects, _, err := loadProjects(cmd)
		if err != nil {
			return err
		}
		p, _ := config.Find(projects, args[0])
		dir, err := closedDirectory(p)
		if err != nil {
			return err
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(cwd); err != nil || real != dir {
			return errors.New("closed project: worker directory does not match projects.toml")
		}
		bin, err := exec.LookPath(agent.Codex)
		if err != nil {
			return err
		}
		argv, err := closedArgs(dir)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
		defer cancel()
		if err := probeClosed(ctx, bin, dir, argv); err != nil {
			return fmt.Errorf("closed project: cannot verify Codex profile: %w", err)
		}
		// In particular, a server added during the probe has no disable flag.
		again, err := closedArgs(dir)
		if err != nil || !slices.Equal(argv, again) {
			return errors.New("closed project: Codex configuration changed during verification")
		}
		if _, err := closedDirectory(p); err != nil {
			return err
		}
		// dev's prompts and keys to this pane must not leave the profile (control.OptClosed)
		if _, err := tmux.New().Run("set-option", "-p", "-t", os.Getenv("TMUX_PANE"), control.OptClosed, "1"); err != nil {
			return err
		}
		return syscall.Exec(bin, append([]string{bin, "--no-daemon"}, argv...), os.Environ())
	}}
}

var closedFeatures = []string{"apps", "plugins", "remote_plugin", "memories", "multi_agent", "remote_control", "image_generation"}

func closedArgs(dir string) ([]string, error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		home = filepath.Join(user, ".codex")
	}
	cfg, err := readCodexConfig(filepath.Join(home, "config.toml"))
	if err != nil {
		return nil, errors.New("closed project: cannot read Codex configuration")
	}
	if cfg.Projects[dir].TrustLevel != "trusted" {
		return nil, errors.New("closed project needs explicit Codex trust for its directory")
	}
	settings := []string{
		`model="` + closedModel + `"`, `model_reasoning_effort="medium"`, `approval_policy="never"`, `web_search="disabled"`,
		`notify=[]`, `shell_environment_policy.inherit="none"`, "shell_environment_policy.set." + agent.MarkerEnv + "=codex",
		`shell_environment_policy.set.PATH="/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"`,
		// The system's temporary directories are denied
		"shell_environment_policy.set.TMPDIR=" + strconv.Quote(dir), "shell_environment_policy.set.TMPPREFIX=" + strconv.Quote(filepath.Join(dir, ".zsh")),
		// The deny rules also keep Codex's allow rules (*.rules) inside the sandbox: without one, an allowed command leaves it
		`default_permissions="dev-closed"`,
		`permissions.dev-closed={filesystem={":minimal"="read","/opt/homebrew"="read","/private/tmp"="deny",":tmpdir"="deny",":workspace_roots"={"."="write",".codex"="read","AGENTS.md"="read","AGENTS.override.md"="read"}},network={enabled=false}}`,
	}
	for _, key := range closedFeatures {
		settings = append(settings, "features."+key+"=false")
	}
	var servers []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Servers)) {
		key, _ := json.Marshal(name)
		servers = append(servers, string(key)+"={enabled=false}")
	}
	settings = append(settings, "mcp_servers={"+strings.Join(servers, ",")+"}")
	var args []string
	for _, s := range settings {
		args = append(args, "-c", s)
	}
	return args, nil
}

// config/read exposes the merged rules, thread/start the profile actually
// selected (a legacy sandbox override can silently deselect it). No turn/start.
func probeClosed(ctx context.Context, bin, dir string, args []string) error {
	proc := exec.CommandContext(ctx, bin, append([]string{"app-server"}, args...)...)
	proc.Dir = dir
	in, err := proc.StdinPipe()
	if err != nil {
		return err
	}
	out, err := proc.StdoutPipe()
	if err != nil {
		return err
	}
	if err = proc.Start(); err != nil {
		return err
	}
	defer func() { _ = in.Close(); _ = proc.Process.Kill(); _ = proc.Wait() }()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	call := func(id int, method string, params map[string]any, result any) error {
		if err := enc.Encode(map[string]any{"method": method, "id": id, "params": params}); err != nil {
			return err
		}
		for {
			var reply struct {
				ID     *int
				Result json.RawMessage
				Error  json.RawMessage
			}
			if err := dec.Decode(&reply); err != nil {
				return fmt.Errorf("%s: %w", method, err)
			}
			if reply.ID == nil {
				continue
			}
			if *reply.ID != id || reply.Error != nil || json.Unmarshal(reply.Result, result) != nil {
				return fmt.Errorf("%s failed or returned an unknown response", method)
			}
			return nil
		}
	}
	if err := call(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "dev", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}}, &struct{}{}); err != nil {
		return err
	}
	if err := enc.Encode(map[string]string{"method": "initialized"}); err != nil {
		return err
	}
	var read struct{ Config map[string]any }
	if err := call(2, "config/read", map[string]any{"cwd": dir}, &read); err != nil {
		return err
	}
	if err := checkClosedConfig(read.Config); err != nil {
		return err
	}
	var thread struct {
		Model, ReasoningEffort, ApprovalPolicy, Cwd string
		RuntimeWorkspaceRoots                       []string
		ActivePermissionProfile                     struct {
			ID      string
			Extends *string
		}
		Sandbox struct {
			Type          string
			NetworkAccess any
			WritableRoots []string
		}
	}
	if err := call(3, "thread/start", map[string]any{"cwd": dir, "ephemeral": true}, &thread); err != nil {
		return err
	}
	if thread.Model != closedModel || thread.ReasoningEffort != "medium" || thread.ApprovalPolicy != "never" || thread.Cwd != dir || !slices.Equal(thread.RuntimeWorkspaceRoots, []string{dir}) || thread.ActivePermissionProfile.ID != "dev-closed" || thread.ActivePermissionProfile.Extends != nil {
		return errors.New("unexpected active profile, approvals, model or workspace")
	}
	s := thread.Sandbox
	if s.Type != "workspaceWrite" || s.NetworkAccess != false || slices.ContainsFunc(s.WritableRoots, func(root string) bool { return root != dir }) {
		return errors.New("unexpected sandbox, network access or writable roots")
	}
	return nil
}

func checkClosedConfig(cfg map[string]any) error {
	if cfg["default_permissions"] != "dev-closed" || cfg["approval_policy"] != "never" || cfg["web_search"] != "disabled" {
		return errors.New("unexpected permissions, approvals or web search")
	}
	features, _ := cfg["features"].(map[string]any)
	for _, key := range closedFeatures {
		if features[key] != false {
			return fmt.Errorf("feature %s not disabled", key)
		}
	}
	servers, ok := cfg["mcp_servers"].(map[string]any)
	if !ok {
		return errors.New("missing MCP configuration")
	}
	for _, value := range servers {
		server, _ := value.(map[string]any)
		if server["enabled"] != false {
			return errors.New("MCP server not disabled")
		}
	}
	permissions, _ := cfg["permissions"].(map[string]any)
	profile, _ := permissions["dev-closed"].(map[string]any)
	// Codex serializes absent optional settings as null. Reject extra grants.
	for _, key := range []string{"filesystem", "network"} {
		rules, _ := profile[key].(map[string]any)
		maps.DeleteFunc(rules, func(_ string, v any) bool { return v == nil })
	}
	want := map[string]any{":minimal": "read", "/opt/homebrew": "read", "/private/tmp": "deny", ":tmpdir": "deny", ":workspace_roots": map[string]any{".": "write", ".codex": "read", "AGENTS.md": "read", "AGENTS.override.md": "read"}}
	if profile["extends"] != nil || profile["workspace_roots"] != nil || !reflect.DeepEqual(profile["filesystem"], want) || !reflect.DeepEqual(profile["network"], map[string]any{"enabled": false}) {
		return errors.New("unexpected filesystem or network rules")
	}
	return nil
}
