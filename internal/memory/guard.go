package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// textArgs are the arguments of agy's tools that hold text, not a place to read or write: it may name the memory folder.
var textArgs = map[string][]string{
	"write_file":   {"Content"},
	"edit_file":    {"Target", "Replacement", "Edits"},
	"run_command":  {"toolSummary"},
	"ask_question": {"questions"},
	"update_steps": {"steps"},
	"schedule":     {"Prompt"},
}

// ToolNamesRoot reports a tool call, its args as JSON, that names the memory folder at root in anything but text: a
// path, or a word of a command, that leads into it from cwd, through a link too. It stops a mistake, not a command
// built to get around it (a cd before a relative path, a pattern like mem*), nor one on a folder above root.
func ToolNamesRoot(root, tool string, args json.RawMessage, cwd string) bool {
	var v any
	if json.Unmarshal(args, &v) != nil {
		// Not in a shape dev knows: its raw text
		v = string(args)
	}
	if m, ok := v.(map[string]any); ok {
		for _, k := range textArgs[tool] {
			delete(m, k)
		}
		if dir, ok := m["Cwd"].(string); ok {
			cwd = resolved(dir, cwd)
		}
	}
	root = strings.ToLower(resolved(root, ""))
	var named func(v any) bool
	named = func(v any) bool {
		switch v := v.(type) {
		case string:
			return slices.ContainsFunc(paths(v), func(p string) bool {
				// In any case, as macOS's disks read it
				p = strings.ToLower(resolved(p, cwd))
				return p == root || strings.HasPrefix(p, root+"/")
			})
		case []any:
			return slices.ContainsFunc(v, named)
		case map[string]any:
			for _, e := range v {
				if named(e) {
					return true
				}
			}
		}
		return false
	}
	return named(v)
}

// paths are what s, a path or a shell command, may name: s itself and its words, unquoted, the home and config
// directories in place of ~, $HOME and $XDG_CONFIG_HOME.
func paths(s string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return []string{s}
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		config = filepath.Join(home, ".config")
	}
	plain := strings.NewReplacer(`"`, "", `'`, "", `\`, "", "${HOME}", home, "$HOME", home,
		"${XDG_CONFIG_HOME}", config, "$XDG_CONFIG_HOME", config).Replace(s)
	all := append([]string{s}, strings.FieldsFunc(plain, func(r rune) bool { return strings.ContainsRune(" \t\r\n;|&<>()[]{}=,:*?`", r) })...)
	for i, p := range all {
		if rest, ok := strings.CutPrefix(p, "~"); ok && (rest == "" || rest[0] == '/') {
			all[i] = home + rest
		}
	}
	return all
}

// resolved is path from cwd with the links of its existing part followed.
func resolved(path, cwd string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}
