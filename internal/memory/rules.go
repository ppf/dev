package memory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ppf/dev/internal/config"
)

const maxGlobalRules = 32 << 10

// GlobalRules returns the canonical text even when project memory is disabled.
// Missing or blank rules are optional. Unsafe or unreadable rules block startup.
func GlobalRules() (string, error) {
	root, err := config.MemoryDir()
	if err != nil {
		return "", err
	}
	return globalRules(root)
}

func globalRules(root string) (string, error) {
	dir := filepath.Join(root, GlobalScope)
	path := filepath.Join(dir, GlobalRulesFile)
	fail := func(err error) (string, error) { return "", fmt.Errorf("global rules %s: %w", path, err) }
	if err := checkRegularFile(dir, GlobalRulesFile, false); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return fail(err)
	}
	if err := CheckScopeContained(root, GlobalScope); err != nil {
		return fail(err)
	}
	data, err := readRulesFile(path, syscall.O_NOFOLLOW)
	if err != nil {
		return fail(err)
	}
	if len(data) > maxGlobalRules {
		return fail(fmt.Errorf("exceeds %d bytes", maxGlobalRules))
	}
	if strings.TrimSpace(data) == "" {
		return "", nil
	}
	if err := CheckSecrets(data); err != nil {
		return fail(err)
	}
	return data, nil
}

func readRulesFile(path string, flags int) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|flags, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("expected a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGlobalRules+1))
	return string(data), err
}

// CodexLoadsGlobal compares effective native instructions with the validated snapshot.
func CodexLoadsGlobal(home, global string) bool {
	if home == "" || global == "" {
		return false
	}
	override, err := readRulesFile(filepath.Join(home, "AGENTS.override.md"), 0)
	if err == nil && strings.TrimSpace(override) != "" {
		return override == global
	}
	return matchesRules(filepath.Join(home, "AGENTS.md"), global)
}

func matchesRules(path, global string) bool {
	text, err := readRulesFile(path, 0)
	return err == nil && text == global
}

// DoctorOptions configures Diagnose.
type DoctorOptions struct {
	ClaudeDir     string
	CodexDir      string
	GeminiDir     string
	MemoryRoot    string
	ManagerDir    string
	Projects      []config.Project
	FilterProject string
}

// GlobalRulesStatus reports read-only alignment of global cross-model rules and guards.
type GlobalRulesStatus struct {
	CanonicalPath          string   `json:"canonical_path"`
	CanonicalExists        bool     `json:"canonical_exists"`
	CanonicalBytes         int64    `json:"canonical_bytes"`
	ClaudeRulesPath        string   `json:"claude_rules_path"`
	ClaudeRulesExists      bool     `json:"claude_rules_exists"`
	ClaudeImportsGlobal    bool     `json:"claude_imports_global"`
	ClaudeInstructionFiles string   `json:"claude_instruction_files"`
	CodexRulesPath         string   `json:"codex_rules_path"`
	CodexRulesExists       bool     `json:"codex_rules_exists"`
	CodexStatus            string   `json:"codex_status"`
	CodexDelivery          string   `json:"codex_delivery"`
	GeminiConfigAgents     string   `json:"gemini_config_agents"`
	GeminiAgentsExists     bool     `json:"gemini_agents_exists"`
	GeminiRootRules        string   `json:"gemini_root_rules"`
	GeminiRootNonEmpty     bool     `json:"gemini_root_non_empty"`
	ClaudeAllowOK          bool     `json:"claude_allow_ok"`
	ClaudeAllowSuggested   string   `json:"claude_allow_suggested"`
	SecretGuardExists      bool     `json:"secret_guard_exists"`
	SecretGuardCoversDest  bool     `json:"secret_guard_covers_dest"`
	Warnings               []string `json:"warnings,omitempty"`
}

// ProjectDoctorStatus reports memory, sharing, linking, and repo rules status for one scope.
type ProjectDoctorStatus struct {
	Name         string   `json:"name"`
	Path         string   `json:"path,omitempty"`
	ShareMemory  bool     `json:"share_memory"`
	TopicCount   int      `json:"topic_count"`
	IndexLines   int      `json:"index_lines"`
	ClaudeStatus string   `json:"claude_status"` // linked | unmigrated | drifted | none
	ClaudeFiles  int      `json:"claude_files,omitempty"`
	RulesStatus  string   `json:"rules_status"` // synced (symlink) | synced (@import) | agents-only | claude-only | drifted | identical | none
	HasAgentsMD  bool     `json:"has_agents_md"`
	HasClaudeMD  bool     `json:"has_claude_md"`
	HasGeminiMD  bool     `json:"has_gemini_md"`
	Warnings     []string `json:"warnings,omitempty"`
}

// DoctorReport is the complete read-only diagnosis returned by Diagnose.
type DoctorReport struct {
	MemoryRoot string                `json:"memory_root"`
	Global     GlobalRulesStatus     `json:"global"`
	Projects   []ProjectDoctorStatus `json:"projects"`
}

// Diagnose inspects global rules, Claude permissions, secret guard coverage, and per-project memory/rules without mutating anything.
func Diagnose(opts DoctorOptions) (DoctorReport, error) {
	rep := DoctorReport{MemoryRoot: opts.MemoryRoot}
	rep.Global = diagnoseGlobal(opts)

	if opts.FilterProject == "" || opts.FilterProject == ManagerScope {
		if opts.ManagerDir != "" {
			rep.Projects = append(rep.Projects, diagnoseProject(config.Project{Name: ManagerScope, Path: opts.ManagerDir}, rep.Global.ClaudeInstructionFiles, opts))
		}
	}
	for _, p := range opts.Projects {
		if opts.FilterProject != "" && p.Name != opts.FilterProject {
			continue
		}
		rep.Projects = append(rep.Projects, diagnoseProject(p, rep.Global.ClaudeInstructionFiles, opts))
	}
	return rep, nil
}

func diagnoseGlobal(opts DoctorOptions) GlobalRulesStatus {
	canonical := filepath.Join(opts.MemoryRoot, GlobalScope, GlobalRulesFile)
	st := GlobalRulesStatus{
		CanonicalPath: canonical,
	}
	if info, err := os.Stat(canonical); err == nil && !info.IsDir() {
		st.CanonicalExists = true
		st.CanonicalBytes = info.Size()
	}

	if opts.ClaudeDir != "" {
		st.ClaudeInstructionFiles = readClaudeInstructionFiles(opts.ClaudeDir)
		st.ClaudeRulesPath = filepath.Join(opts.ClaudeDir, "CLAUDE.md")
		if data, err := os.ReadFile(st.ClaudeRulesPath); err == nil {
			st.ClaudeRulesExists = true
			text := string(data)
			home, _ := os.UserHomeDir()
			tildePath := ""
			if home != "" && strings.HasPrefix(canonical, home+"/") {
				tildePath = "~/" + strings.TrimPrefix(canonical, home+"/")
			}
			for line := range strings.Lines(text) {
				trimmed := strings.TrimSpace(line)
				if trimmed == "@"+canonical || (tildePath != "" && trimmed == "@"+tildePath) || strings.HasSuffix(trimmed, "/memory/_global/AGENTS.md") {
					st.ClaudeImportsGlobal = true
					break
				}
			}
		}
		allowOK, suggested, err := HasClaudeMemoryPermission(opts.ClaudeDir, opts.MemoryRoot)
		if err != nil {
			st.Warnings = append(st.Warnings, fmt.Sprintf("could not inspect Claude settings.json permissions: %v", err))
		}
		st.ClaudeAllowOK = allowOK
		st.ClaudeAllowSuggested = suggested
		if !allowOK {
			st.Warnings = append(st.Warnings, fmt.Sprintf("Claude settings.json lacks %q (needed before --link-claude)", suggested))
		}
		exists, covers := SecretGuardCoversMemory(opts.ClaudeDir, opts.MemoryRoot)
		st.SecretGuardExists = exists
		st.SecretGuardCoversDest = covers
		if exists && !covers {
			st.Warnings = append(st.Warnings, "memory-secret-guard.py does not yet match dev/memory paths (CLI dev memory set still checks secrets)")
		}
	}

	if opts.CodexDir != "" {
		global, err := globalRules(opts.MemoryRoot)
		switch {
		case err != nil:
			st.CodexDelivery = "blocked"
			st.Warnings = append(st.Warnings, err.Error())
		case global == "":
			st.CodexDelivery = "none"
		case CodexLoadsGlobal(opts.CodexDir, global):
			st.CodexDelivery = "native"
		default:
			st.CodexDelivery = "dev"
		}
		st.CodexRulesPath = filepath.Join(opts.CodexDir, "AGENTS.md")
		if info, err := os.Lstat(st.CodexRulesPath); err == nil {
			st.CodexRulesExists = true
			switch {
			case info.Mode()&os.ModeSymlink != 0 && sameRealPath(st.CodexRulesPath, canonical):
				st.CodexStatus = "linked"
			case global != "" && matchesRules(st.CodexRulesPath, global):
				st.CodexStatus = "copy-identical"
			default:
				st.CodexStatus = "independent"
			}
		} else {
			st.CodexStatus = "missing"
		}
	}

	if opts.GeminiDir != "" {
		st.GeminiConfigAgents = filepath.Join(opts.GeminiDir, "config", "AGENTS.md")
		if info, err := os.Stat(st.GeminiConfigAgents); err == nil && !info.IsDir() {
			st.GeminiAgentsExists = true
		}
		st.GeminiRootRules = filepath.Join(opts.GeminiDir, "GEMINI.md")
		if info, err := os.Stat(st.GeminiRootRules); err == nil && info.Size() > 0 {
			st.GeminiRootNonEmpty = true
		}
	}

	if !st.CanonicalExists {
		st.Warnings = append(st.Warnings, fmt.Sprintf("no canonical global rules at %s (optional: create it and import via @... in ~/.claude/CLAUDE.md)", canonical))
	}
	return st
}

func readClaudeInstructionFiles(claudeDir string) string {
	val := "claude-md-or-agents-md"
	for _, name := range []string{"settings.json", "settings.local.json"} {
		data, err := os.ReadFile(filepath.Join(claudeDir, name))
		if err != nil {
			continue
		}
		var cfg struct {
			InstructionFiles string `json:"instructionFiles"`
			PluginConfigs    struct {
				AgentsMD struct {
					Options struct {
						InstructionFiles string `json:"instructionFiles"`
					} `json:"options"`
				} `json:"cc-plugin-agents-md@builtin"`
			} `json:"pluginConfigs"`
		}
		if json.Unmarshal(data, &cfg) == nil {
			if cfg.InstructionFiles != "" {
				val = cfg.InstructionFiles
			} else if cfg.PluginConfigs.AgentsMD.Options.InstructionFiles != "" {
				val = cfg.PluginConfigs.AgentsMD.Options.InstructionFiles
			}
		}
	}
	return val
}

func diagnoseProject(p config.Project, instructionFiles string, opts DoctorOptions) ProjectDoctorStatus {
	st := ProjectDoctorStatus{
		Name:        p.Name,
		ShareMemory: p.ShareMemory,
	}
	dir, derr := p.Dir()
	if derr != nil {
		st.Warnings = append(st.Warnings, fmt.Sprintf("cannot resolve project path %q: %v", p.Path, derr))
		return st
	}
	st.Path = dir

	if err := ValidateScope(p.Name); err != nil {
		st.Warnings = append(st.Warnings, err.Error())
		st.ClaudeStatus = "invalid-scope"
	} else {
		if topics, tWarns, err := ListTopicsWithWarnings(opts.MemoryRoot, p.Name); err == nil {
			st.TopicCount = len(topics)
			st.Warnings = append(st.Warnings, tWarns...)
		}
		idxPath := filepath.Join(opts.MemoryRoot, p.Name, IndexFile)
		if data, err := os.ReadFile(idxPath); err == nil {
			lines := strings.Split(strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), "\n")
			if len(lines) == 1 && lines[0] == "" {
				lines = nil
			}
			st.IndexLines = len(lines)
			if st.IndexLines > IndexLineWarn {
				st.Warnings = append(st.Warnings, fmt.Sprintf("MEMORY.md has %d lines (> %d Claude auto-load limit)", st.IndexLines, IndexLineWarn))
			}
		}
		st.ClaudeStatus, st.ClaudeFiles = inspectClaudeProjectMemory(opts.ClaudeDir, dir, opts.MemoryRoot, p.Name)
		if st.ClaudeStatus == "drifted" {
			st.Warnings = append(st.Warnings, "Claude memory points elsewhere instead of "+filepath.Join(opts.MemoryRoot, p.Name))
		}
	}

	inspectRepoRules(&st, dir, instructionFiles)
	return st
}

func inspectClaudeProjectMemory(claudeDir, projectDir, memRoot, scope string) (status string, fileCount int) {
	if claudeDir == "" || projectDir == "" {
		return "none", 0
	}
	destReal, derr := filepath.EvalSymlinks(filepath.Join(memRoot, scope))
	if derr != nil {
		destReal = filepath.Clean(filepath.Join(memRoot, scope))
	}
	for _, slug := range ClaudeCandidateSlugs(projectDir) {
		memDir := filepath.Join(claudeDir, "projects", slug, "memory")
		info, err := os.Lstat(memDir)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if srcReal, serr := filepath.EvalSymlinks(memDir); serr == nil && srcReal == destReal {
				return "linked", 0
			}
			return "drifted", 0
		}
		if info.IsDir() {
			files, _ := collectSourceFiles(memDir)
			if len(files) > 0 {
				return "unmigrated", len(files)
			}
		}
	}
	return "none", 0
}

func inspectRepoRules(st *ProjectDoctorStatus, dir, instructionFiles string) {
	if dir == "" {
		st.RulesStatus = "none"
		return
	}
	agentsPath := filepath.Join(dir, "AGENTS.md")
	claudePath := filepath.Join(dir, "CLAUDE.md")
	geminiPath := filepath.Join(dir, "GEMINI.md")

	_, aErr := os.Lstat(agentsPath)
	cInfo, cErr := os.Lstat(claudePath)
	gInfo, gErr := os.Stat(geminiPath)

	st.HasAgentsMD = aErr == nil
	st.HasClaudeMD = cErr == nil
	st.HasGeminiMD = gErr == nil && gInfo.Size() > 0

	switch {
	case !st.HasAgentsMD && !st.HasClaudeMD:
		st.RulesStatus = "none"
	case st.HasAgentsMD && !st.HasClaudeMD:
		if instructionFiles == "claude-md-or-agents-md" || instructionFiles == "claude-md-and-agents-md" {
			st.RulesStatus = "synced (native AGENTS.md)"
		} else {
			st.RulesStatus = "agents-only"
		}
	case !st.HasAgentsMD && st.HasClaudeMD:
		st.RulesStatus = "claude-only"
	case cInfo.Mode()&os.ModeSymlink != 0 && sameRealPath(claudePath, agentsPath):
		st.RulesStatus = "synced (symlink)"
	case importsAgentsMD(claudePath):
		st.RulesStatus = "synced (@import)"
	case filesEqual(claudePath, agentsPath):
		st.RulesStatus = "identical"
	case instructionFiles == "claude-md-and-agents-md":
		st.RulesStatus = "synced (AGENTS.md + CLAUDE.md)"
	default:
		st.RulesStatus = "drifted"
	}
}

func importsAgentsMD(claudePath string) bool {
	data, err := os.ReadFile(claudePath)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		t := strings.TrimSpace(line)
		if t == "@AGENTS.md" || t == "@./AGENTS.md" {
			return true
		}
	}
	return false
}

func sameRealPath(a, b string) bool {
	ra, ea := filepath.EvalSymlinks(a)
	rb, eb := filepath.EvalSymlinks(b)
	return ea == nil && eb == nil && ra == rb
}

func filesEqual(a, b string) bool {
	da, ea := os.ReadFile(a)
	db, eb := os.ReadFile(b)
	if errors.Is(ea, fs.ErrNotExist) || errors.Is(eb, fs.ErrNotExist) || ea != nil || eb != nil {
		return false
	}
	return bytes.Equal(da, db)
}
