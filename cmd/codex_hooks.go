package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/tmux"
)

// codexConfig is what Codex's own config.toml says about hooks and projects.
type codexConfig struct {
	Hooks struct {
		State map[string]struct {
			Enabled     *bool  `toml:"enabled"`
			TrustedHash string `toml:"trusted_hash"`
		} `toml:"state"`
	} `toml:"hooks"`
	Instructions *string `toml:"developer_instructions"`
	Projects     map[string]struct {
		TrustLevel string `toml:"trust_level"`
	} `toml:"projects"`
}

// codexUnhooked says why a Codex started in dir would not run dev state --codex on each of events, "" when it would:
// else no turn would count, and prompt --wait would stall. A hook counts when a hooks.json (CODEX_HOME's, or a trusted
// project's) lists it and config.toml holds Codex's trust for it, not turned off; whether that trust is for the
// hook as it is now is Codex's to say. Missing files list and trust nothing; one dev can't read or parse is err.
func codexUnhooked(c *tmux.Client, warn io.Writer, dir string, events ...string) (string, error) {
	home, err := codexHome(c, warn)
	if err != nil {
		return "", err
	}
	cfg, err := readCodexConfig(filepath.Join(home, "config.toml"))
	if err != nil {
		return "", err
	}
	_, project, err := codexProjectFiles(dir, cfg)
	if err != nil {
		return "", err
	}
	files := append([]string{filepath.Join(home, "hooks.json")}, project...)
	listed, trusted := map[string]bool{}, map[string]bool{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var hooks struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &hooks)
		}
		if err != nil {
			return "", fmt.Errorf("codex hooks file %s: %w", file, err)
		}
		for _, event := range events {
			for g, group := range hooks.Hooks[event] {
				for h, hook := range group.Hooks {
					if !strings.Contains(hook.Command, "state --codex") {
						continue
					}
					listed[event] = true
					state := cfg.Hooks.State[fmt.Sprintf("%s:%s:%d:%d", file, snakeCase(event), g, h)]
					if state.TrustedHash != "" && (state.Enabled == nil || *state.Enabled) {
						trusted[event] = true
					}
				}
			}
		}
	}
	not := func(in map[string]bool) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(events), func(e string) bool { return in[e] }), ", ")
	}
	checked := " (checked " + strings.Join(files, ", ") + ")"
	if missing := not(listed); missing != "" {
		return control.CodexNoHooks + " on " + missing + checked, nil
	}
	if untrusted := not(trusted); untrusted != "" {
		return "codex doesn't trust, or has turned off, the dev state --codex hooks on " + untrusted + ": see /hooks in codex" + checked, nil
	}
	return "", nil
}

// snakeCase is a hook event's name in config.toml's keys: UserPromptSubmit is user_prompt_submit.
func snakeCase(event string) string {
	var b strings.Builder
	for i, r := range event {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('_')
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// codexHome is the Codex home of the agent to start: $CODEX_HOME as tmux's default-shell has it, run as the
// interactive login shell that starts the agent, with tmux's value as its panes get it; resolved as Codex does, unset
// ~/.codex. A shell that gives no answer is warned about and tmux's value taken.
func codexHome(c *tmux.Client, warn io.Writer) (string, error) {
	// One command: a server with no sessions exits after it
	out, err := c.RunFromHome("start-server", ";", "show-option", "-gv", "default-shell", ";", "show-environment", "-g")
	if err != nil {
		return "", fmt.Errorf("reading tmux default-shell and environment: %w", err)
	}
	shell, env, _ := strings.Cut(out, "\n")
	shell = strings.TrimSpace(shell)
	dir := ""
	for line := range strings.Lines(env) {
		if value, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "CODEX_HOME="); ok {
			dir = value
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const mark = "<dev-codex-home>"
	ask := exec.CommandContext(ctx, shell, "-l", "-i", "-c", `printf '`+mark+`%s`+mark+`' "$CODEX_HOME"`)
	// No terminal of its own to take over; a background job of its rc files may keep stdout open
	ask.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ask.WaitDelay = time.Second
	ask.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "CODEX_HOME=") })
	if dir != "" {
		ask.Env = append(ask.Env, "CODEX_HOME="+dir)
	}
	answer, err := ask.Output()
	if parts := strings.Split(string(answer), mark); len(parts) == 3 {
		dir = parts[1]
	} else {
		fmt.Fprintf(warn, "⚠ CODEX_HOME not read from %s (%v): taking %s\n", shell, cmp.Or(err, errors.New("no answer")), cmp.Or(dir, "~/.codex"))
	}
	if dir != "" {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return real, nil
		}
		return dir, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".codex"), err
}

// codexSessionRules preserves the config.toml instructions that -c replaces. Only workers have a worker project.
func codexSessionRules(c *tmux.Client, warn io.Writer, dir, workerProject string) (string, error) {
	global, err := memory.GlobalRules()
	if err != nil || global == "" && workerProject == "" {
		return "", err
	}
	home, err := codexHome(c, warn)
	if err != nil {
		return "", err
	}
	cfg, err := readCodexConfig(filepath.Join(home, "config.toml"))
	if err != nil {
		return "", err
	}
	project, _, err := codexProjectFiles(dir, cfg)
	if err != nil {
		return "", err
	}
	// The nearest directory's wins
	for _, file := range project {
		p, err := readCodexConfig(file)
		if err != nil {
			return "", err
		}
		if p.Instructions != nil {
			cfg.Instructions = p.Instructions
			break
		}
	}
	var own string
	if cfg.Instructions != nil {
		own = *cfg.Instructions
	}
	if workerProject == "" {
		return herd.CodexInstructions("session-codex", own, global)
	}
	return herd.CodexInstructions("worker-codex", own, global, skill.WorkerRules(agent.Codex), inbox.CodexWorkerMemoryRule(workerProject))
}

// readCodexConfig reads a Codex config.toml; a missing file sets nothing.
func readCodexConfig(file string) (codexConfig, error) {
	var cfg codexConfig
	if _, err := toml.DecodeFile(file, &cfg); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return codexConfig{}, fmt.Errorf("codex config %s: %w", file, err)
	}
	return cfg, nil
}

// codexProjectFiles are the project config.toml and hooks.json files Codex loads when started in dir, nearest first: one
// of each for every directory from dir up to its repository's top (dir alone outside one) that holds a .codex, in a
// trusted project; a linked worktree reads the main checkout's hooks.json instead of its own.
func codexProjectFiles(dir string, cfg codexConfig) (configs, hooks []string, err error) {
	// A project's path may be relative
	if dir, err = filepath.Abs(dir); err != nil {
		return nil, nil, err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	git := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	git.Env = append(os.Environ(), "LC_ALL=C")
	out, err := git.Output()
	top, common, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
	switch e, exited := errors.AsType[*exec.ExitError](err); {
	// A bare repository's has no work tree
	case exited && (strings.Contains(string(e.Stderr), "not a git repository") || strings.Contains(string(e.Stderr), "must be run in a work tree")):
		top, common = dir, ""
	case exited:
		return nil, nil, fmt.Errorf("codex project files: git in %s: %s", dir, strings.TrimSpace(string(e.Stderr)))
	case err != nil || !ok:
		return nil, nil, fmt.Errorf("codex project files: git in %s: %w", dir, cmp.Or(err, errors.New("unexpected answer")))
	}
	// A submodule's or bare repository's common directory names no checkout
	main := top
	if filepath.Base(common) == ".git" {
		main = filepath.Dir(common)
	}
	for d := dir; ; d = filepath.Dir(d) {
		rel, err := filepath.Rel(top, d)
		if err != nil || strings.HasPrefix(rel, "..") {
			return configs, hooks, nil
		}
		if info, err := os.Stat(filepath.Join(d, ".codex")); err == nil && info.IsDir() {
			// The first saved decision wins: the directory's, the checkout's, the main checkout's
			for _, p := range []string{d, top, main} {
				if level := cfg.Projects[p].TrustLevel; level != "" {
					if level == "trusted" {
						configs = append(configs, filepath.Join(d, ".codex", "config.toml"))
						hooks = append(hooks, filepath.Join(main, rel, ".codex", "hooks.json"))
					}
					break
				}
			}
		}
		if rel == "." {
			return configs, hooks, nil
		}
	}
}
