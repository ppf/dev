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
// path, or a word of a command, that leads into it from cwd, through a link too, or a command holding its name. It stops
// a mistake, not a command built to get around it (a cd before a relative path, a pattern like mem*), nor one on a
// folder above root.
func ToolNamesRoot(root, tool string, args json.RawMessage, cwd string) bool {
	var v any
	if json.Unmarshal(args, &v) != nil {
		// Not in a shape dev knows: its raw text
		v = string(args)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	in := func(path string) bool {
		// From the real cwd too: .. from a link leads elsewhere than the path reads
		return within(absolute(path, cwd), root) || within(resolved(absolute(path, cwd)), resolved(root)) ||
			within(resolved(absolute(path, resolved(cwd))), resolved(root))
	}
	if m, ok := v.(map[string]any); ok {
		for _, k := range textArgs[tool] {
			delete(m, k)
		}
		if dir, ok := m["Cwd"].(string); ok {
			cwd = absolute(expand(dir, home), cwd)
		}
		if command, ok := m["CommandLine"].(string); ok && commandNames(command, root, home, cwd) {
			return true
		}
	}
	var named func(v any) bool
	named = func(v any) bool {
		switch v := v.(type) {
		case string:
			if in(v) || in(expand(v, home)) {
				return true
			}
			all := words(v, home)
			for i, w := range all {
				// dev memory set: the subcommand, no path
				if w == "memory" && i > 0 && filepath.Base(all[i-1]) == "dev" {
					continue
				}
				if in(w) {
					return true
				}
			}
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

// commandNames reports command holding root's name, or its name below home in a word that is no existing path of its
// own (a dotfiles repository's copy): a script joins it to the home directory, an option stands right before it.
func commandNames(command, root, home, cwd string) bool {
	if holds(expand(command, home), root) {
		return true
	}
	below, err := filepath.Rel(home, root)
	if home == "" || err != nil || strings.HasPrefix(below, "..") {
		return false
	}
	return slices.ContainsFunc(words(command, home), func(w string) bool {
		_, err := os.Stat(absolute(w, cwd))
		return holds(w, below) && err != nil
	})
}

// holds reports name in s as whole path parts (not memory-backup), in any case, as macOS's disks read it.
func holds(s, name string) bool {
	s, name = strings.ToLower(s), strings.ToLower(name)
	for strings.Contains(s, "//") || strings.Contains(s, "/./") {
		s = strings.ReplaceAll(strings.ReplaceAll(s, "/./", "/"), "//", "/")
	}
	for {
		_, after, ok := strings.Cut(s, name)
		if !ok {
			return false
		}
		if after == "" || !strings.ContainsAny(after[:1], "abcdefghijklmnopqrstuvwxyz0123456789-_.") {
			return true
		}
		s = after
	}
}

// expand is s unquoted, with the home and config directories in place of $HOME, $XDG_CONFIG_HOME and a ~ it starts with.
func expand(s, home string) string {
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		config = filepath.Join(home, ".config")
	}
	s = strings.NewReplacer(`"`, "", `'`, "", `\`, "", "${HOME}", home, "$HOME", home,
		"${XDG_CONFIG_HOME}", config, "$XDG_CONFIG_HOME", config).Replace(s)
	if rest, ok := strings.CutPrefix(s, "~"); ok && (rest == "" || rest[0] == '/') {
		return home + rest
	}
	return s
}

// words are a shell command's words, each as expand gives it.
func words(s, home string) []string {
	all := strings.FieldsFunc(expand(s, home), func(r rune) bool { return strings.ContainsRune(" \t\r\n;|&<>()[]{}=,:*?`", r) })
	for i, w := range all {
		all[i] = expand(w, home)
	}
	return all
}

// within reports path being dir or below it, in any case, as macOS's disks read it.
func within(path, dir string) bool {
	path, dir = strings.ToLower(path), strings.ToLower(dir)
	return path == dir || strings.HasPrefix(path, dir+"/")
}

func absolute(path, cwd string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(cwd, path)
}

// resolved is the absolute path with the links of its existing part followed.
func resolved(path string) string {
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
