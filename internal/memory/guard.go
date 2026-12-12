package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// editText are the arguments of agy's file tools holding a file's text, which may name the memory folder.
var editText = map[string][]string{
	"write_file": {"Content"},
	"edit_file":  {"Target", "Replacement"},
}

// ToolNamesRoot reports a tool call, its args as JSON, that names the memory folder at root in anything but the text
// it writes into another file; a path also when it leads there from cwd or through a link. It stops a mistake, not a
// command built to get around it (cd next to the folder, then a relative path).
func ToolNamesRoot(root, tool string, args json.RawMessage, cwd string) bool {
	var v any
	if json.Unmarshal(args, &v) != nil {
		// Not in a shape dev knows: its raw text
		v = string(args)
	}
	if m, ok := v.(map[string]any); ok {
		for _, k := range editText[tool] {
			delete(m, k)
		}
	}
	names := rootNames(root)
	var named func(v any) bool
	named = func(v any) bool {
		switch v := v.(type) {
		case string:
			return namesAny(v, names) || !strings.Contains(v, "\n") && namesAny(resolved(v, cwd), names)
		case []any:
			return slices.ContainsFunc(v, named)
		case map[string]any:
			for k, e := range v {
				if namesAny(k, names) || named(e) {
					return true
				}
			}
		}
		return false
	}
	return named(v)
}

// rootNames are the ways a command or path spells root: itself, resolved, and below the home or config directory
// (~, $HOME and $XDG_CONFIG_HOME before it).
func rootNames(root string) []string {
	names := []string{root, resolved(root, "")}
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, root); err == nil && !strings.HasPrefix(rel, "..") {
			names = append(names, rel)
		}
	}
	below := filepath.Join(filepath.Base(filepath.Dir(root)), filepath.Base(root))
	return append(names, "$XDG_CONFIG_HOME/"+below, "${XDG_CONFIG_HOME}/"+below)
}

// namesAny reports s holding one of names as a whole path (not memory-backup), in any case, as macOS's disks read it.
func namesAny(s string, names []string) bool {
	s = strings.ToLower(strings.NewReplacer(`"`, "", `'`, "", `\`, "").Replace(s))
	for strings.Contains(s, "//") || strings.Contains(s, "/./") {
		s = strings.ReplaceAll(strings.ReplaceAll(s, "/./", "/"), "//", "/")
	}
	for _, name := range names {
		name = strings.ToLower(name)
		for rest := s; ; {
			_, after, ok := strings.Cut(rest, name)
			if !ok {
				break
			}
			if after == "" || !strings.ContainsAny(after[:1], "abcdefghijklmnopqrstuvwxyz0123456789-_.") {
				return true
			}
			rest = after
		}
	}
	return false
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
