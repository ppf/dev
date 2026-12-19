package cmd

import (
	"cmp"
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

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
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
	ApprovalsReviewer string  `toml:"approvals_reviewer"`
	Instructions      *string `toml:"developer_instructions"`
	Projects          map[string]struct {
		TrustLevel string `toml:"trust_level"`
	} `toml:"projects"`
}

// codexApprovalKey is what Codex writes in its config.toml when the user trusts dev's approval hook.
const codexApprovalKey = "/<session-flags>/config.toml:permission_request:0:0"

// codexApprovalHookFile stores the exact flag text the user trusted and its trusted_hash (in config.StateDir()).
const codexApprovalHookFile = "codex-approval-hook"

// codexHookExe returns the current dev binary path; tests override it.
var codexHookExe = os.Executable

// codexApprovalFlagText is the shell-quoted -c flag text for exe's Codex approval hook.
func codexApprovalFlagText(exe string) string {
	return shellLine(agent.CodexApprovalHook(exe))
}

// parseCodexApprovalHookState reads the stored flag text and optional trusted_hash from codex-approval-hook.
func parseCodexApprovalHookState(raw []byte) (flag, trustedHash string) {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "", ""
	}
	flag, trustedHash, _ = strings.Cut(s, "\n")
	return strings.TrimSpace(flag), strings.TrimSpace(trustedHash)
}

func formatCodexApprovalHookState(flag, trustedHash string) []byte {
	if trustedHash == "" {
		return []byte(flag + "\n")
	}
	return []byte(flag + "\n" + trustedHash + "\n")
}

// codexApprovalsReviewerBlocked reports whether cfg.ApprovalsReviewer routes approvals away from the user.
func codexApprovalsReviewerBlocked(cfg codexConfig) bool {
	return cfg.ApprovalsReviewer != "" && cfg.ApprovalsReviewer != "user"
}

// codexApprovalTrustedHash returns Codex's trusted_hash for the approval hook when trusted and not disabled.
func codexApprovalTrustedHash(cfg codexConfig) string {
	state := cfg.Hooks.State[codexApprovalKey]
	if state.TrustedHash == "" {
		return ""
	}
	if state.Enabled != nil && !*state.Enabled {
		return ""
	}
	return state.TrustedHash
}

// codexApprovalTrusted says a Codex started with -c hooks.PermissionRequest=… runs without "Hooks need review".
func codexApprovalTrusted(cfg codexConfig) bool {
	return codexApprovalTrustedHash(cfg) != ""
}

// codexHomeEnv returns the Codex home for plain-shell commands: $CODEX_HOME when set, else ~/.codex.
func codexHomeEnv() (string, error) {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return real, nil
		}
		return dir, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".codex"), err
}

// codexApprovalHookEnabled says whether a Codex worker should start with exe's approval hook: enabled in stateDir,
// matching exe's exact flag text, trusted in cfg with a matching trusted_hash, and not overridden by approvals_reviewer.
func codexApprovalHookEnabled(stateDir string, cfg codexConfig, exe string, warn io.Writer) bool {
	raw, err := os.ReadFile(filepath.Join(stateDir, codexApprovalHookFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		fmt.Fprintln(warn, "⚠ reading Codex approval hook state: "+err.Error())
		return false
	}
	storedFlag, storedHash := parseCodexApprovalHookState(raw)
	if storedFlag == "" {
		return false
	}
	if codexApprovalsReviewerBlocked(cfg) {
		return false
	}
	cfgHash := codexApprovalTrustedHash(cfg)
	if cfgHash == "" {
		fmt.Fprintln(warn, "⚠ Codex approval hook is enabled but not trusted (or disabled) in Codex config.toml: starting without it (trust the flag from dev question --codex --flag in codex, then run dev serve approvals codex on)")
		return false
	}
	if storedFlag != codexApprovalFlagText(exe) {
		fmt.Fprintln(warn, "⚠ Codex approval hook flag changed since it was trusted: starting without it (trust the flag from dev question --codex --flag in codex, then run dev serve approvals codex on)")
		return false
	}
	if storedHash != "" && cfgHash != storedHash {
		fmt.Fprintln(warn, "⚠ Codex approval hook trust hash in config.toml no longer matches: starting without it (run dev serve approvals codex on)")
		return false
	}
	return true
}

// useCodexApprovalHook checks whether a new Codex worker should receive the approval hook flag.
func useCodexApprovalHook(c *tmux.Client, warn io.Writer) bool {
	stateDir, err := config.StateDir()
	if err != nil {
		fmt.Fprintln(warn, "⚠ Codex approval hook: "+err.Error())
		return false
	}
	if _, err := os.Stat(filepath.Join(stateDir, codexApprovalHookFile)); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	exe, err := codexHookExe()
	if err != nil {
		fmt.Fprintln(warn, "⚠ Codex approval hook: "+err.Error())
		return false
	}
	home, err := herd.CodexHome(c, warn)
	if err != nil {
		fmt.Fprintln(warn, "⚠ Codex approval hook: "+err.Error())
		return false
	}
	cfg, err := readCodexConfig(filepath.Join(home, "config.toml"))
	if err != nil {
		fmt.Fprintln(warn, "⚠ Codex approval hook: "+err.Error())
		return false
	}
	return codexApprovalHookEnabled(stateDir, cfg, exe, warn)
}

// codexUnhooked says why a Codex started in dir would not run dev state --codex on each of events, "" when it would:
// else no turn would count, and prompt --wait would stall. A hook counts when a hooks.json (CODEX_HOME's, or a trusted
// project's) lists it and config.toml holds Codex's trust for it, not turned off; whether that trust is for the
// hook as it is now is Codex's to say. Missing files list and trust nothing; one dev can't read or parse is err.
func codexUnhooked(c *tmux.Client, warn io.Writer, dir string, events ...string) (string, error) {
	home, err := herd.CodexHome(c, warn)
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

// codexSessionRules joins config, global, worker and memory instructions in that order.
// A plain session needs no -c override when the global block is absent or native.
func codexSessionRules(c *tmux.Client, warn io.Writer, dir, workerProject string) (string, error) {
	global, err := memory.GlobalRules()
	if err != nil || global == "" && workerProject == "" {
		return "", err
	}
	home, err := herd.CodexHome(c, warn)
	if err != nil {
		return "", err
	}
	if memory.CodexLoadsGlobal(home, global) {
		if workerProject == "" {
			return "", nil
		}
		global = ""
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
