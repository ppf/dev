// Package config loads ~/.config/dev/projects.toml and imports the old projects.conf.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/secrets"
)

// DefaultCheckMinutes is the channel poll interval when a project omits check_minutes.
const DefaultCheckMinutes = 30

// DefaultAutoModeMaxConsecutive is the default consecutive Auto Mode decisions cap when max_consecutive is omitted.
const DefaultAutoModeMaxConsecutive = 5

// The actions a boss names on its ask (dev todo ask --action) and a project allows in [project.auto_mode].allow_actions.
const (
	AutoModeActionWorkOrder     = "work_order"
	AutoModeActionMergeGreenPR  = "merge_green_pr"
	AutoModeActionRelease       = "release"
	AutoModeActionMailSelfOnly  = "mail_self_only"
	AutoModeActionMailAnalysis  = "mail_analysis"
	AutoModeActionDiagramUpdate = "diagram_update"
	AutoModeActionDraftPrepare  = "draft_prepare"
)

// KnownAutoModeActions is the closed list of valid allow_actions values.
var KnownAutoModeActions = []string{
	AutoModeActionWorkOrder,
	AutoModeActionMergeGreenPR,
	AutoModeActionRelease,
	AutoModeActionMailSelfOnly,
	AutoModeActionMailAnalysis,
	AutoModeActionDiagramUpdate,
	AutoModeActionDraftPrepare,
}

// Default Codex concurrency caps when [selector] doesn't override them; 0 disables a cap.
const (
	DefaultMaxCodexWorkers = 3
	DefaultMaxCodexHigh    = 1
)

// SelectorConfig holds optional [selector] overrides, allowed model lists and caps from projects.toml.
type SelectorConfig struct {
	Order           map[string][]string `toml:"order"`
	Models          map[string][]string `toml:"models"`
	MaxCodexWorkers *int                `toml:"max_codex_workers"`
	MaxCodexHigh    *int                `toml:"max_codex_high"`
	// ClaudeOnFable makes every Claude option dev starts run Fable while Fable's own weekly meter is below 100%.
	ClaudeOnFable bool `toml:"claude_on_fable"`
	// MinRemainingPct does nothing: read so a file that still has it isn't refused as an unknown key.
	MinRemainingPct any `toml:"min_remaining_pct"`
}

// EffectiveCodexCaps returns the active total and high-effort Codex worker caps (0 disables a cap).
func (s SelectorConfig) EffectiveCodexCaps() (maxWorkers, maxHigh int) {
	maxWorkers, maxHigh = DefaultMaxCodexWorkers, DefaultMaxCodexHigh
	if s.MaxCodexWorkers != nil {
		maxWorkers = *s.MaxCodexWorkers
	}
	if s.MaxCodexHigh != nil {
		maxHigh = *s.MaxCodexHigh
	}
	return maxWorkers, maxHigh
}

// Project is one [[project]] entry of projects.toml, in file order.
type Project struct {
	Name        string `toml:"name"`
	Path        string `toml:"path"` // as written; may start with ~
	Description string `toml:"description"`
	Group       string `toml:"group,omitempty"` // the panels show the project under this parent; "" for none
	// Agents are the agents besides Claude its workers may run (codex, agy); none: Claude only. dev agent start
	// --kind and dev agent pick check it (selector.Allowed).
	Agents []string `toml:"agents,omitempty"`
	// ShareMemory opts this project into automatic memory hook injection for non-Claude agents (codex, agy).
	// Claude always uses project memory; default false prevents sending project memory to OpenAI/Google without opt-in.
	ShareMemory      bool  `toml:"share_memory,omitempty"`
	WorkerGoTrimpath bool  `toml:"worker_go_trimpath,omitempty"`
	Bot              *bool `toml:"bot,omitempty"`
	// What any bot may do in the project (BotSwitchErr), each off by default and never switched on by bot_all:
	// add cards; close them, read what is open on its lists and triage it; read its bot cards' full history; start
	// cards (project "dev" only, with bot_todo_start_enabled); rate decisions in batches (project "dev" only).
	BotTodo            bool `toml:"bot_todo,omitempty"`
	BotTodoDone        bool `toml:"bot_todo_done,omitempty"`
	BotTodoHistory     bool `toml:"bot_todo_history,omitempty"`
	BotTodoStart       bool `toml:"bot_todo_start,omitempty"`
	BotDecisionRatings bool `toml:"bot_decision_ratings,omitempty"`
	oldBotKeys         []string
	botAll             bool
	// BossEffort sets effort for a new Claude boss or a new Codex boss with a resolved model.
	BossEffort string `toml:"boss_effort,omitempty"`
	// Models optionally overrides [selector.models] per agent for this project.
	Models map[string][]string `toml:"models,omitempty"`
	// Drafts is an optional note describing where approved drafts for this project go.
	Drafts string `toml:"drafts,omitempty"`
	// CheckMinutes is the project-wide channel check interval in minutes (nil defaults to DefaultCheckMinutes).
	CheckMinutes *int `toml:"check_minutes,omitempty"`
	// Channels lists [[project.channel]] entries configured for this project.
	Channels []Channel `toml:"channel,omitempty"`
	// AutoMode holds optional [project.auto_mode] settings (off by default).
	AutoMode *AutoModeConfig `toml:"auto_mode,omitempty"`
}

// AutoModeConfig holds optional [project.auto_mode] settings in projects.toml.
type AutoModeConfig struct {
	Enabled        bool     `toml:"enabled,omitempty"`
	Todo           bool     `toml:"todo,omitempty"`
	Permission     bool     `toml:"permission,omitempty"`
	AllowActions   []string `toml:"allow_actions,omitempty"`
	SelfEmails     []string `toml:"self_emails,omitempty"`
	MaxConsecutive int      `toml:"max_consecutive,omitempty"`
}

// EffectiveMaxConsecutive returns the configured max_consecutive or DefaultAutoModeMaxConsecutive when unset.
func (a AutoModeConfig) EffectiveMaxConsecutive() int {
	if a.MaxConsecutive <= 0 {
		return DefaultAutoModeMaxConsecutive
	}
	return a.MaxConsecutive
}

// AutoModeEnabled reports whether [project.auto_mode] is enabled for p.
func (p Project) AutoModeEnabled() bool {
	return p.AutoMode != nil && p.AutoMode.Enabled
}

// Channel is one [[project.channel]] entry in projects.toml.
type Channel struct {
	Name          string            `toml:"name"`
	Type          string            `toml:"type"`                     // "mail" (v1); extensible to "slack", "teams", "fake"
	Account       string            `toml:"account,omitempty"`        // Mail.app account name, Slack workspace, etc.
	KeychainItem  string            `toml:"keychain_item,omitempty"`  // macOS Keychain item name (never a literal secret)
	Sources       []string          `toml:"sources,omitempty"`        // Mailboxes (default ["INBOX"]), Slack channels, Teams chats
	SenderDomains []string          `toml:"sender_domains,omitempty"` // Allow-list of sender domains
	Senders       []string          `toml:"senders,omitempty"`        // Allow-list of exact sender addresses
	NeverAccounts []string          `toml:"never_accounts,omitempty"` // Hard deny-list of accounts
	NeverDomains  []string          `toml:"never_domains,omitempty"`  // Hard deny-list of sender domains (evaluated before allow-list)
	NeverSenders  []string          `toml:"never_senders,omitempty"`  // Hard deny-list of sender addresses
	Options       map[string]string `toml:"options,omitempty"`        // Driver-specific key/value options
	Check         string            `toml:"check,omitempty"`          // Human-readable summary for CLI/approval UI
	Never         string            `toml:"never,omitempty"`          // Human-readable summary for CLI/approval UI
}

// EffectiveCheckMinutes returns the project's configured check_minutes or DefaultCheckMinutes when unset.
func (p Project) EffectiveCheckMinutes() int {
	if p.CheckMinutes == nil {
		return DefaultCheckMinutes
	}
	return *p.CheckMinutes
}

// EffectiveSources returns configured sources, or ["INBOX"] for mail channels when omitted.
func (c Channel) EffectiveSources() []string {
	if len(c.Sources) > 0 {
		return slices.Clone(c.Sources)
	}
	if c.Type == "mail" {
		return []string{"INBOX"}
	}
	return nil
}

// BotEnabled is the effective project switch. bot_all leaves out a name the journal can't take.
func (p Project) BotEnabled() bool {
	if p.Bot != nil {
		return *p.Bot
	}
	return p.botAll
}

// The project's switches for bots, as projects.toml names them.
const (
	BotTodo        = "bot_todo"
	BotTodoDone    = "bot_todo_done"
	BotTodoHistory = "bot_todo_history"
	BotTodoStart   = "bot_todo_start"
	// BotDecisionRatings is not in BotSwitchOn: it opens no list or card read.
	BotDecisionRatings = "bot_decision_ratings"
)

// oldBotKey is a key that once gave or narrowed bots' rights by name. While projects.toml has it, the switches it
// stood for stay off: ignoring it could open what it kept closed.
type oldBotKey struct {
	name     string
	project  bool // it went in a project's entry and holds for that project only; else at the top, for every one
	switches []string
}

var oldBotKeys = []oldBotKey{
	{"bot_todo_done_agents", false, []string{BotTodoDone, BotTodoHistory}},
	{"bot_todo_read_agents", false, []string{BotTodoHistory}},
	{"bot_todo_agents", true, []string{BotTodo, BotTodoHistory}},
	{"bot_todo_start_agents", true, []string{BotTodoStart}},
}

// OldBotKeyErr is the old key that keeps bot switch key off in the project, and what to do; nil for none.
func (p Project) OldBotKeyErr(key string) error {
	for _, old := range oldBotKeys {
		if slices.Contains(p.oldBotKeys, old.name) && slices.Contains(old.switches, key) {
			return fmt.Errorf("%s is off while projects.toml has the old key %s: remove it and set %s = true in the entry of each project meant", key, old.name, key)
		}
	}
	return nil
}

// BotSwitchErr is why bot switch key is off in the project; nil when it is on.
func (p Project) BotSwitchErr(key string) error {
	if err := p.OldBotKeyErr(key); err != nil {
		return err
	}
	on := map[string]bool{BotTodo: p.BotTodo, BotTodoDone: p.BotTodoDone, BotTodoHistory: p.BotTodoHistory, BotTodoStart: p.BotTodoStart, BotDecisionRatings: p.BotDecisionRatings}
	if !on[key] {
		return fmt.Errorf("%s is off for project %q", key, p.Name)
	}
	return nil
}

// BotSwitchOn says whether any bot switch is on in the project.
func (p Project) BotSwitchOn() bool {
	return slices.ContainsFunc([]string{BotTodo, BotTodoDone, BotTodoHistory, BotTodoStart}, func(key string) bool { return p.BotSwitchErr(key) == nil })
}

// OldBotKeys are the old bot keys projects.toml still has, each once.
func OldBotKeys(projects []Project) []string {
	var out []string
	for _, p := range projects {
		out = append(out, p.oldBotKeys...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// decode reads projects.toml's data into v without the old bot keys, so one of any type in any place stops no command.
// all are those that hold for every project, byProject those of the i-th project only.
func decode(data []byte, v any) (md toml.MetaData, all []string, byProject [][]string, err error) {
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return md, nil, nil, err
	}
	if projects, ok := raw["project"].([]map[string]any); ok {
		for _, p := range projects {
			var own []string
			for _, old := range dropOldBotKeys(p) {
				if old.project {
					own = append(own, old.name)
				} else {
					all = append(all, old.name)
				}
			}
			byProject = append(byProject, own)
		}
	}
	for _, old := range dropOldBotKeys(raw) {
		all = append(all, old.name)
	}
	dropped := len(all) > 0 || slices.ContainsFunc(byProject, func(own []string) bool { return len(own) > 0 })
	if dropped {
		var buf bytes.Buffer
		if err := toml.NewEncoder(&buf).Encode(raw); err != nil {
			return md, nil, nil, err
		}
		data = buf.Bytes()
	}
	md, err = toml.Decode(string(data), v)
	if err != nil && dropped {
		err = fmt.Errorf("%w (its line counts the file without the old bot keys, not as written)", err)
	}
	return md, all, byProject, err
}

// dropOldBotKeys takes the old bot keys out of decoded TOML value v, at any depth, and returns them. Keys match in any
// case, as the decoder matches them.
func dropOldBotKeys(v any) (found []oldBotKey) {
	switch v := v.(type) {
	case map[string]any:
		for k, sub := range v {
			if i := slices.IndexFunc(oldBotKeys, func(old oldBotKey) bool { return strings.EqualFold(old.name, k) }); i >= 0 {
				found = append(found, oldBotKeys[i])
				delete(v, k)
			}
			found = append(found, dropOldBotKeys(sub)...)
		}
	case []map[string]any:
		for _, sub := range v {
			found = append(found, dropOldBotKeys(sub)...)
		}
	case []any:
		for _, sub := range v {
			found = append(found, dropOldBotKeys(sub)...)
		}
	}
	return found
}

// BotTodoStartPolicy holds the global switch and validated projects loaded together from a single projects.toml read.
type BotTodoStartPolicy struct {
	Enabled  bool
	Projects []Project
}

// LoadBotTodoStartPolicy reads projects.toml once and returns the global kill switch together with validated projects.
// A missing projects.toml returns Enabled=false and no error.
func LoadBotTodoStartPolicy(path string) (BotTodoStartPolicy, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return BotTodoStartPolicy{}, nil
	}
	if err != nil {
		return BotTodoStartPolicy{}, fmt.Errorf("config: %w", err)
	}
	enabled, projects, err := decodeProjects(path, data, nil)
	if err != nil {
		return BotTodoStartPolicy{}, err
	}
	return BotTodoStartPolicy{Enabled: enabled, Projects: projects}, nil
}

// misplacedTop is the error for top-level keys written after a table, where they are never read.
func misplacedTop(path string, undecoded []toml.Key) error {
	for _, k := range undecoded {
		if len(k) > 1 {
			switch last := k[len(k)-1]; last {
			case "bot_todo_start_enabled", "manager_auto_start", "manager_auto_start_agents":
				return fmt.Errorf("config: %s: %s is misplaced: %s goes at the top, before any table", path, strings.Join(k, "."), last)
			}
		}
	}
	return nil
}

// MergeModels is global with project's lists replacing its own per agent.
func MergeModels(global, project map[string][]string) map[string][]string {
	if len(global) == 0 && len(project) == 0 {
		return nil
	}
	out := make(map[string][]string, len(global)+len(project))
	for k, v := range global {
		out[k] = slices.Clone(v)
	}
	for k, v := range project {
		out[k] = slices.Clone(v)
	}
	return out
}

func validateModelLists(where string, models map[string][]string) error {
	for a, list := range models {
		if len(list) == 0 {
			return fmt.Errorf("%s.%s: model list cannot be empty", where, a)
		}
		for _, m := range list {
			if strings.TrimSpace(m) == "" {
				return fmt.Errorf("%s.%s: model entry cannot be empty", where, a)
			}
		}
	}
	return nil
}

type file struct {
	BotAll                 bool            `toml:"bot_all,omitempty"`
	BotTodoStartEnabled    bool            `toml:"bot_todo_start_enabled,omitempty"`
	ManagerAutoCompact     *int            `toml:"manager_autocompact"`
	ManagerAutoStart       *bool           `toml:"manager_auto_start"`
	ManagerAutoStartAgents []string        `toml:"manager_auto_start_agents"`
	Selector               *SelectorConfig `toml:"selector"`
	Project                []Project       `toml:"project"`
}

// DefaultManagerAutoStartAgents is the default preference order when auto-starting the manager.
var DefaultManagerAutoStartAgents = []string{agent.Claude, agent.Agy}

// ManagerRunsOn reports whether the manager can run on agent kind.
func ManagerRunsOn(kind string) bool { return kind == agent.Claude || kind == agent.Agy }

// ManagerAutoStartConfig holds top-level manager auto-start settings from projects.toml.
type ManagerAutoStartConfig struct {
	Enabled bool
	Agents  []string
}

// ManagerAutoStart reads top-level manager_auto_start (default true) and manager_auto_start_agents
// (default ["claude", "agy"], extensible for "codex") from projects.toml at path.
func ManagerAutoStart(path string) (ManagerAutoStartConfig, error) {
	def := ManagerAutoStartConfig{
		Enabled: true,
		Agents:  slices.Clone(DefaultManagerAutoStartAgents),
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return def, nil
	}
	if err != nil {
		return ManagerAutoStartConfig{}, fmt.Errorf("config: %w", err)
	}
	var f file
	md, _, _, err := decode(data, &f)
	if err != nil {
		return ManagerAutoStartConfig{}, fmt.Errorf("config: %s: %w", path, err)
	}
	if err := misplacedTop(path, md.Undecoded()); err != nil {
		return ManagerAutoStartConfig{}, err
	}
	cfg := def
	if f.ManagerAutoStart != nil {
		cfg.Enabled = *f.ManagerAutoStart
	}
	if md.IsDefined("manager_auto_start_agents") {
		if len(f.ManagerAutoStartAgents) == 0 {
			return ManagerAutoStartConfig{}, fmt.Errorf("config: %s: manager_auto_start_agents cannot be empty (set manager_auto_start = false to disable)", path)
		}
		var out []string
		for _, raw := range f.ManagerAutoStartAgents {
			if strings.ContainsFunc(raw, unicode.IsControl) {
				return ManagerAutoStartConfig{}, fmt.Errorf("config: %s: manager_auto_start_agents entry %q contains a control character", path, raw)
			}
			a := strings.TrimSpace(raw)
			switch a {
			case agent.Claude, agent.Agy, agent.Codex:
			default:
				return ManagerAutoStartConfig{}, fmt.Errorf("config: %s: unknown agent %q in manager_auto_start_agents, want claude, agy or codex", path, raw)
			}
			if !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
		if cfg.Enabled && !slices.ContainsFunc(out, ManagerRunsOn) {
			return ManagerAutoStartConfig{}, fmt.Errorf("config: %s: manager_auto_start_agents names no agent the manager runs on: add claude or agy", path)
		}
		cfg.Agents = out
	}
	return cfg, nil
}

// DefaultManagerAutoCompact is the manager's auto-compact window in tokens when projects.toml sets none.
const DefaultManagerAutoCompact = 300000

// ManagerAutoCompact is projects.toml's top-level manager_autocompact at path: the token count the manager's Claude
// compacts its conversation at (claude --autocompact), 0 for Claude Code's own window; DefaultManagerAutoCompact when
// unset or with no file. Claude Code takes no window under 100000 tokens.
func ManagerAutoCompact(path string) (int, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultManagerAutoCompact, nil
	}
	if err != nil {
		return 0, fmt.Errorf("config: %w", err)
	}
	var f file
	md, _, _, err := decode(data, &f)
	if err != nil {
		return 0, fmt.Errorf("config: %s: %w", path, err)
	}
	for _, k := range md.Undecoded() {
		// After [selector] or [[project]] the key is not top-level and was never read.
		if k[len(k)-1] == "manager_autocompact" {
			return 0, fmt.Errorf("config: %s: manager_autocompact goes at the top, before [selector] and [[project]]", path)
		}
	}
	switch n := f.ManagerAutoCompact; {
	case n == nil:
		return DefaultManagerAutoCompact, nil
	case *n != 0 && *n < 100000:
		return 0, fmt.Errorf("config: %s: manager_autocompact = %d: 0 (Claude Code's own window) or at least 100000 tokens", path, *n)
	default:
		return *n, nil
	}
}

// Selector reads optional [selector] settings from path; a missing file or omitted section returns the zero value.
func Selector(path string) (SelectorConfig, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return SelectorConfig{}, nil
	}
	if err != nil {
		return SelectorConfig{}, fmt.Errorf("config: %w", err)
	}
	var f file
	md, _, _, err := decode(data, &f)
	if err != nil {
		return SelectorConfig{}, fmt.Errorf("config: %s: %w", path, err)
	}
	for _, k := range md.Undecoded() {
		if len(k) > 0 && k[0] == "selector" {
			if len(k) == 2 && k[1] == "manager_autocompact" {
				return SelectorConfig{}, fmt.Errorf("config: %s: manager_autocompact goes at the top, before [selector] and [[project]]", path)
			}
			return SelectorConfig{}, fmt.Errorf("config: %s: unknown [selector] key %s", path, strings.Join(k, "."))
		}
	}
	if f.Selector == nil {
		return SelectorConfig{}, nil
	}
	if n := f.Selector.MaxCodexWorkers; n != nil && *n < 0 {
		return SelectorConfig{}, fmt.Errorf("config: %s: selector.max_codex_workers %d cannot be negative", path, *n)
	}
	if n := f.Selector.MaxCodexHigh; n != nil && *n < 0 {
		return SelectorConfig{}, fmt.Errorf("config: %s: selector.max_codex_high %d cannot be negative", path, *n)
	}
	if err := validateModelLists("selector.models", f.Selector.Models); err != nil {
		return SelectorConfig{}, fmt.Errorf("config: %s: %w", path, err)
	}
	return *f.Selector, nil
}

// DefaultPath is $XDG_CONFIG_HOME/dev/projects.toml, else ~/.config/dev/projects.toml.
func DefaultPath() (string, error) {
	// Not os.UserConfigDir: on macOS that is ~/Library/Application Support.
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "dev", "projects.toml"), nil
}

// ManagerDir is the manager's folder, manager next to projects.toml (~/.config/dev/manager).
func ManagerDir() (string, error) {
	path, err := DefaultPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "manager"), nil
}

// MemoryDir is the shared cross-model memory root next to projects.toml (~/.config/dev/memory).
func MemoryDir() (string, error) {
	path, err := DefaultPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "memory"), nil
}

// ClaudeConfigDir returns $CLAUDE_CONFIG_DIR when set, else ~/.claude.
func ClaudeConfigDir() (string, error) {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: %w", err)
	}
	return filepath.Join(home, ".claude"), nil
}

// StateDir is $XDG_STATE_HOME/dev, else ~/.local/state/dev.
func StateDir() (string, error) {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "dev"), nil
}

// Load reads and validates projects.toml: names non-empty, unique and not in reserved (subcommand
// names); paths non-empty.
func Load(path string, reserved []string) ([]Project, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	_, projects, err := decodeProjects(path, data, reserved)
	return projects, err
}

func decodeProjects(path string, data []byte, reserved []string) (bool, []Project, error) {
	var f struct {
		BotAll                 bool            `toml:"bot_all,omitempty"`
		BotTodoStartEnabled    bool            `toml:"bot_todo_start_enabled,omitempty"`
		ManagerAutoCompact     *int            `toml:"manager_autocompact"`
		ManagerAutoStart       *bool           `toml:"manager_auto_start"`
		ManagerAutoStartAgents []string        `toml:"manager_auto_start_agents"`
		Selector               *SelectorConfig `toml:"selector"`
		Project                []struct {
			Project
			BossEffort *string `toml:"boss_effort"`
		} `toml:"project"`
	}
	md, oldAll, oldByProject, err := decode(data, &f)
	if err != nil {
		return false, nil, fmt.Errorf("config: %s: %w", path, err)
	}
	if err := misplacedTop(path, md.Undecoded()); err != nil {
		return false, nil, err
	}
	for _, k := range md.Undecoded() {
		if k[len(k)-1] == "bot_all" {
			return false, nil, fmt.Errorf("config: %s: %s is misplaced: bot_all goes at the top, before any table", path, strings.Join(k, "."))
		}
		if len(k) >= 3 && k[0] == "project" && k[1] == "channel" {
			return false, nil, fmt.Errorf("config: %s: unknown [[project.channel]] key %s", path, strings.Join(k, "."))
		}
		if len(k) >= 3 && k[0] == "project" && k[1] == "auto_mode" {
			return false, nil, fmt.Errorf("config: %s: unknown [project.auto_mode] key %s", path, strings.Join(k, "."))
		}
	}
	if len(f.Project) == 0 {
		return f.BotTodoStartEnabled, nil, nil
	}
	projects := make([]Project, 0, len(f.Project))
	seen := make(map[string]bool, len(f.Project))
	for i, raw := range f.Project {
		p := raw.Project
		if p.Name == "" {
			return false, nil, fmt.Errorf("config: %s: project #%d has no name", path, i+1)
		}
		if err := checkName(p.Name, seen, reserved); err != nil {
			return false, nil, fmt.Errorf("config: %s: %w", path, err)
		}
		if p.Path == "" {
			return false, nil, fmt.Errorf("config: %s: project %q has no path", path, p.Name)
		}
		if raw.BossEffort != nil {
			if !slices.Contains(agent.Efforts, *raw.BossEffort) {
				return false, nil, fmt.Errorf("config: %s: project %q: unknown boss_effort %q, want %s", path, p.Name, *raw.BossEffort, strings.Join(agent.Efforts, ", "))
			}
			p.BossEffort = *raw.BossEffort
		}
		if err := validateModelLists(fmt.Sprintf("project %q models", p.Name), p.Models); err != nil {
			return false, nil, fmt.Errorf("config: %s: %w", path, err)
		}
		valid := openbot.ValidProjectName(p.Name)
		if p.Bot != nil && *p.Bot && !valid {
			return false, nil, fmt.Errorf("config: %s: project %q: OpenBot can't take this name: rename it or remove bot = true", path, p.Name)
		}
		if p.AutoModeEnabled() && !valid {
			return false, nil, fmt.Errorf("config: %s: project %q: OpenBot can't take this name: rename it or disable auto_mode", path, p.Name)
		}
		if p.BotTodoStart && p.Name != "dev" {
			return false, nil, fmt.Errorf("config: %s: project %q: bot_todo_start is only allowed on project \"dev\"", path, p.Name)
		}
		if p.BotDecisionRatings && p.Name != "dev" {
			return false, nil, fmt.Errorf("config: %s: project %q: bot_decision_ratings is only allowed on project \"dev\"", path, p.Name)
		}
		p.oldBotKeys = oldAll
		if i < len(oldByProject) {
			p.oldBotKeys = slices.Concat(oldAll, oldByProject[i])
		}
		p.botAll = f.BotAll && valid
		if err := validateProjectChannels(p); err != nil {
			return false, nil, fmt.Errorf("config: %s: %w", path, err)
		}
		if err := validateProjectAutoMode(p); err != nil {
			return false, nil, fmt.Errorf("config: %s: %w", path, err)
		}
		projects = append(projects, p)
	}
	if err := checkBotNames(projects); err != nil {
		return false, nil, fmt.Errorf("config: %s: %w", path, err)
	}
	return f.BotTodoStartEnabled, projects, nil
}

func (p Project) botOpen() bool {
	return p.BotEnabled() || p.BotTodo || p.BotTodoDone || p.BotTodoHistory || p.BotTodoStart || p.BotDecisionRatings || p.AutoModeEnabled()
}

// checkBotNames rejects names that collide by case or journal directory when bot access is on for either.
func checkBotNames(projects []Project) error {
	for i, p := range projects {
		for _, q := range projects[:i] {
			if !p.botOpen() && !q.botOpen() {
				continue
			}
			if strings.EqualFold(p.Name, q.Name) {
				return fmt.Errorf("projects %q and %q differ only by case, and bot access is on", q.Name, p.Name)
			}
			if (p.BotEnabled() || q.BotEnabled() || p.BotTodoStart || q.BotTodoStart || p.AutoModeEnabled() || q.AutoModeEnabled()) && openbot.SameProjectDir(p.Name, q.Name) {
				return fmt.Errorf("projects %q and %q share the same journal directory, and OpenBot is on", q.Name, p.Name)
			}
		}
	}
	return nil
}

func validateProjectAutoMode(p Project) error {
	if p.AutoMode == nil {
		return nil
	}
	am := p.AutoMode
	if am.MaxConsecutive < 0 {
		return fmt.Errorf("project %q auto_mode.max_consecutive %d cannot be negative", p.Name, am.MaxConsecutive)
	}
	for _, a := range am.AllowActions {
		if strings.TrimSpace(a) == "" {
			return fmt.Errorf("project %q auto_mode.allow_actions entry cannot be empty", p.Name)
		}
		if strings.ContainsFunc(a, unicode.IsSpace) {
			return fmt.Errorf("project %q auto_mode.allow_actions entry %q cannot contain whitespace", p.Name, a)
		}
		if err := checkChannelText(p.Name, "", "auto_mode.allow_actions", a, false); err != nil {
			return err
		}
		if a == "todo_answer" {
			return fmt.Errorf("project %q auto_mode.allow_actions: todo_answer is gone, name each action: %s", p.Name, strings.Join(KnownAutoModeActions, ", "))
		}
		if !slices.Contains(KnownAutoModeActions, a) {
			return fmt.Errorf("project %q auto_mode.allow_actions: unknown action %q, want %s", p.Name, a, strings.Join(KnownAutoModeActions, ", "))
		}
	}
	for _, e := range am.SelfEmails {
		if strings.TrimSpace(e) == "" {
			return fmt.Errorf("project %q auto_mode.self_emails entry cannot be empty", p.Name)
		}
		if strings.ContainsFunc(e, unicode.IsSpace) {
			return fmt.Errorf("project %q auto_mode.self_emails entry %q cannot contain whitespace", p.Name, e)
		}
		if err := checkChannelText(p.Name, "", "auto_mode.self_emails", e, false); err != nil {
			return err
		}
		local, domain, ok := strings.Cut(e, "@")
		if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
			return fmt.Errorf("project %q auto_mode.self_emails entry %q must be an email address", p.Name, e)
		}
	}
	return nil
}

func validateProjectChannels(p Project) error {
	if p.CheckMinutes != nil && *p.CheckMinutes < 1 {
		return fmt.Errorf("project %q check_minutes %d must be at least 1", p.Name, *p.CheckMinutes)
	}
	if p.Drafts != "" {
		if err := checkChannelText(p.Name, "", "drafts", p.Drafts, true); err != nil {
			return err
		}
	}
	seenCh := make(map[string]bool, len(p.Channels))
	for i, ch := range p.Channels {
		if err := validateChannel(p.Name, i+1, ch, seenCh); err != nil {
			return err
		}
	}
	return nil
}

func validateChannel(project string, idx int, ch Channel, seen map[string]bool) error {
	if ch.Name == "" {
		return fmt.Errorf("project %q channel #%d has no name", project, idx)
	}
	if strings.HasPrefix(ch.Name, ".") || strings.Contains(ch.Name, "..") ||
		strings.ContainsAny(ch.Name, "/\\:") ||
		strings.ContainsFunc(ch.Name, func(r rune) bool { return isUnsafeChannelControl(r) || unicode.IsSpace(r) }) {
		return fmt.Errorf("project %q channel %q: invalid name (no whitespace, control chars, '/', '\\', ':', or '..')", project, ch.Name)
	}
	if seen[ch.Name] {
		return fmt.Errorf("project %q has duplicate channel %q", project, ch.Name)
	}
	seen[ch.Name] = true

	if ch.Type == "" {
		return fmt.Errorf("project %q channel %q has no type", project, ch.Name)
	}
	if strings.ContainsFunc(ch.Type, func(r rune) bool {
		return isUnsafeChannelControl(r) || unicode.IsSpace(r) || r == '/' || r == '\\' || r == ':'
	}) {
		return fmt.Errorf("project %q channel %q: invalid type %q", project, ch.Name, ch.Type)
	}

	for _, f := range []struct {
		name      string
		val       string
		multiline bool
	}{
		{"name", ch.Name, false},
		{"type", ch.Type, false},
		{"account", ch.Account, false},
		{"keychain_item", ch.KeychainItem, false},
		{"check", ch.Check, true},
		{"never", ch.Never, true},
	} {
		if err := checkChannelText(project, ch.Name, f.name, f.val, f.multiline); err != nil {
			return err
		}
	}
	if ch.KeychainItem != "" && strings.TrimSpace(ch.KeychainItem) != ch.KeychainItem {
		return fmt.Errorf("project %q channel %q: keychain_item cannot have leading or trailing whitespace", project, ch.Name)
	}

	for _, list := range []struct {
		field    string
		vals     []string
		noSpace  bool
		noAtSign bool
	}{
		{"sources", ch.Sources, false, false},
		{"sender_domains", ch.SenderDomains, true, true},
		{"senders", ch.Senders, true, false},
		{"never_accounts", ch.NeverAccounts, false, false},
		{"never_domains", ch.NeverDomains, true, true},
		{"never_senders", ch.NeverSenders, true, false},
	} {
		for _, v := range list.vals {
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("project %q channel %q: %s entry cannot be empty", project, ch.Name, list.field)
			}
			if list.noSpace && strings.ContainsFunc(v, unicode.IsSpace) {
				return fmt.Errorf("project %q channel %q: %s entry %q cannot contain whitespace", project, ch.Name, list.field, v)
			}
			if list.noAtSign && strings.Contains(v, "@") {
				return fmt.Errorf("project %q channel %q: %s entry %q must be a domain, not an address", project, ch.Name, list.field, v)
			}
			if err := checkChannelText(project, ch.Name, list.field, v, false); err != nil {
				return err
			}
		}
	}

	for k, v := range ch.Options {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("project %q channel %q: options key cannot be empty", project, ch.Name)
		}
		if err := checkChannelText(project, ch.Name, "options key", k, false); err != nil {
			return err
		}
		if isCredentialOptionKey(k) {
			return fmt.Errorf("project %q channel %q: options.%s is a credential key and is not allowed; store credentials in macOS Keychain and set keychain_item instead", project, ch.Name, k)
		}
		if err := checkChannelText(project, ch.Name, "options."+k, v, false); err != nil {
			return err
		}
		if label, found := secrets.Check(k + "=" + v); found {
			return fmt.Errorf("project %q channel %q: options.%s contains a %s; store credentials in macOS Keychain and set keychain_item instead", project, ch.Name, k, label)
		}
	}

	if ch.Type == "mail" {
		if strings.TrimSpace(ch.Account) == "" {
			return fmt.Errorf("project %q channel %q: mail channel requires account", project, ch.Name)
		}
		for _, denied := range ch.NeverAccounts {
			if strings.EqualFold(strings.TrimSpace(ch.Account), strings.TrimSpace(denied)) {
				return fmt.Errorf("project %q channel %q: account %q is listed in never_accounts", project, ch.Name, ch.Account)
			}
		}
	}
	return nil
}

func checkChannelText(project, channel, field, val string, allowMultiline bool) error {
	if val == "" {
		return nil
	}
	for _, r := range val {
		if allowMultiline && (r == '\n' || r == '\t') {
			continue
		}
		if isUnsafeChannelControl(r) || (!allowMultiline && unicode.IsControl(r)) {
			if channel == "" {
				return fmt.Errorf("project %q: %s contains disallowed control character U+%04X", project, field, r)
			}
			return fmt.Errorf("project %q channel %q: %s contains disallowed control character U+%04X", project, channel, field, r)
		}
	}
	if label, found := secrets.Check(val); found {
		if channel == "" {
			return fmt.Errorf("project %q: %s contains a %s; store credentials in macOS Keychain instead", project, field, label)
		}
		return fmt.Errorf("project %q channel %q: %s contains a %s; store credentials in macOS Keychain and set keychain_item instead", project, channel, field, label)
	}
	return nil
}

func isUnsafeChannelControl(r rune) bool {
	if unicode.IsControl(r) {
		return true
	}
	switch r {
	case '\u061C', '\u200E', '\u200F':
		return true
	}
	return (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069')
}

// isCredentialOptionKey reports whether an option key name represents a credential
// (password, token, secret, api_key, etc.) regardless of value length or shape.
func isCredentialOptionKey(key string) bool {
	words := splitOptionKeyWords(key)
	for i, w := range words {
		switch w {
		case "password", "passwd", "pwd", "pass", "passphrase", "haslo", "hasło",
			"secret", "secrets", "token", "tokens", "apikey", "bearer",
			"credential", "credentials", "auth", "authorization",
			"privatekey", "accesskey", "cookie", "cookies", "sessionkey", "pin":
			return true
		case "key":
			if i > 0 {
				switch words[i-1] {
				case "api", "private", "access", "signing", "session", "client", "secret", "master", "encryption", "auth":
					return true
				}
			}
		}
	}
	return false
}

func splitOptionKeyWords(key string) []string {
	runes := []rune(key)
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}

// checkName rejects a name already seen or reserved, then records it as seen.
func checkName(name string, seen map[string]bool, reserved []string) error {
	switch {
	case seen[name]:
		return fmt.Errorf("duplicate project %q", name)
	case slices.Contains(reserved, name):
		return fmt.Errorf("project %q clashes with a subcommand or the manager session", name)
	}
	seen[name] = true
	return nil
}

// Groups is each grouped project's group in projects.toml at path, none without the file.
func Groups(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var f file
	if _, _, _, err := decode(data, &f); err != nil {
		return nil, fmt.Errorf("config: %s: %w", path, err)
	}
	groups := map[string]string{}
	seen := map[string]bool{}
	for i, p := range f.Project {
		if p.Name == "" {
			return nil, fmt.Errorf("config: %s: project #%d has no name", path, i+1)
		}
		if err := checkName(p.Name, seen, nil); err != nil {
			return nil, fmt.Errorf("config: %s: %w", path, err)
		}
		if strings.ContainsFunc(p.Group, unicode.IsControl) {
			return nil, fmt.Errorf("config: %s: project %q: group %q holds a control character", path, p.Name, p.Group)
		}
		if p.Group != "" {
			groups[p.Name] = p.Group
		}
	}
	return groups, nil
}

// Find returns the project called name.
func Find(projects []Project, name string) (Project, bool) {
	for _, p := range projects {
		if p.Name == name {
			return p, true
		}
	}
	return Project{}, false
}

// Dir returns Path with a leading ~ or ~/ expanded to $HOME.
func (p Project) Dir() (string, error) {
	if p.Path != "~" && !strings.HasPrefix(p.Path, "~/") {
		return p.Path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: %w", err)
	}
	if p.Path == "~" {
		return home, nil
	}
	// Plain concatenation like project.sh's "$HOME/${PROJECT_PATH:2}", so "~/" keeps its trailing slash.
	return home + "/" + p.Path[2:], nil
}

// Import converts projects.conf (name|path|description lines, # comments) to projects.toml at
// tomlPath, creating parent dirs; it refuses to overwrite an existing file and, like Load, duplicate or
// reserved names. Returns the project count.
func Import(confPath, tomlPath string, reserved []string) (int, error) {
	projects, err := parseConf(confPath, reserved)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(tomlPath), 0o755); err != nil {
		return 0, fmt.Errorf("config: %w", err)
	}
	out, err := os.OpenFile(tomlPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, fmt.Errorf("config: %w", err)
	}
	err = toml.NewEncoder(out).Encode(file{Project: projects})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, fmt.Errorf("config: write %s: %w", tomlPath, err)
	}
	return len(projects), nil
}

// parseConf reads projects.conf the way select.sh does: grep -v '^#', then fields 1-3 of awk -F'|'.
func parseConf(path string, reserved []string) ([]Project, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var projects []Project
	seen := map[string]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) < 2 || fields[0] == "" || fields[1] == "" {
			return nil, fmt.Errorf("config: %s:%d: want name|path|description, got %q", path, i+1, line)
		}
		if err := checkName(fields[0], seen, reserved); err != nil {
			return nil, fmt.Errorf("config: %s:%d: %w", path, i+1, err)
		}
		p := Project{Name: fields[0], Path: fields[1]}
		if len(fields) > 2 {
			p.Description = fields[2]
		}
		projects = append(projects, p)
	}
	return projects, nil
}

// NewDir creates parent/name, or name.2, .3, … if taken, so a reused name never mixes with an earlier one's files.
func NewDir(parent, name string) (string, error) {
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	for n := 1; ; n++ {
		dir := filepath.Join(parent, name)
		if n > 1 {
			dir += "." + strconv.Itoa(n)
		}
		err := os.Mkdir(dir, 0o755)
		if !errors.Is(err, fs.ErrExist) {
			return dir, err
		}
	}
}
