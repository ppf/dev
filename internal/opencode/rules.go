package opencode

import (
	_ "embed"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// Rule is an OpenCode permission rule: the last rule matching a tool call's action and resource decides it.
type Rule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// rulesJSON is dev's rule file for its OpenCode workers (README: OpenCode workers): ask unless plainly read-only,
// and no skill, as a denied one isn't named to the model (~/.agents/skills has no switch).
//
//go:embed rules.json
var rulesJSON []byte

// localJSON is added for a local model's worker (README: OpenCode workers): every edit and shell command in its
// worktree runs unasked, but for what it denies. A guard against slips, no sandbox.
//
//go:embed rules-local.json
var localJSON []byte

// Rules are the permission rules of a worker's session.
func Rules() []Rule { return parseRules(rulesJSON) }

// RulesFor are the rules of a worker on model in the worktree dir: for a local one ("local/<id>") Rules, then
// localJSON with outsideRules and outputRules after its allows. Its denials come last, as the last match wins; a
// deny also holds against an approval OpenCode saved, an ask doesn't.
func RulesFor(model, dir, output string) []Rule {
	if !strings.HasPrefix(model, "local/") {
		return Rules()
	}
	local := parseRules(localJSON)
	allows := slices.IndexFunc(local, func(r Rule) bool { return r.Effect != "allow" })
	return slices.Concat(Rules(), local[:allows], outsideRules(dir), outputRules(output), local[allows:])
}

// outputRules let a worker read output, the folder of its project's shell output ("": no rule): OpenCode asks the
// same for a read, a write and a cd there, so its file tools' writes are denied again, and so are the credential
// folders the allow would open in it. A shell command after a cd into it, or with it as workdir, runs unasked:
// its rule sees the command alone.
func outputRules(output string) []Rule {
	if output == "" {
		return nil
	}
	rules := []Rule{{Action: "external_directory", Resource: output + "/*", Effect: "allow"}}
	for _, r := range Rules() {
		if r.Action == "external_directory" && r.Effect == "deny" {
			rules = append(rules, r)
		}
	}
	return append(rules, Rule{Action: "edit", Resource: output + "/*", Effect: "deny"})
}

// plainPath reports that the absolute path dir, written into a rule, matches itself only.
func plainPath(dir string) bool {
	return filepath.IsAbs(dir) && dir != "/" && !strings.ContainsFunc(dir, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("/._-", r)
	})
}

// fileCommands change or read the files they name: one that names a path outside the worktree asks. A name
// also covers the commands that start with it (rm: rmdir).
var fileCommands = []string{"rm", "mv", "cp", "ln", "chmod", "chown", "touch", "mkdir", "tee", "sed", "dd", "rsync", "truncate", "find",
	"cat", "head", "tail", "ls", "wc", "stat", "du", "less", "more", "tree"}

// outsideRules ask for a shell command that names a path outside the worktree dir: a redirect of any command, an
// argument of fileCommands. OpenCode asks by itself only for its file tools and a cd. A rule can't say "not
// under dir", so every absolute path asks and the ones known to be fine are allowed again: one path under dir or
// /dev/null, or two of them. Any further path asks, as do a quoted absolute path, ~, .. and $HOME, whose rules
// come after those allows.
func outsideRules(dir string) []Rule {
	var rules []Rule
	add := func(effect string, resources ...string) {
		for _, r := range resources {
			rules = append(rules, Rule{Action: "shell", Resource: r, Effect: effect})
		}
	}
	dir = filepath.Clean(dir)
	own := plainPath(dir)
	null := "/dev/null"
	// A redirect of any command
	add("ask", "*>/*", "*> /*")
	add("allow", "*>"+null+"*", "*> "+null+"*")
	if own {
		add("allow", "*>"+dir+"/*", "*> "+dir+"/*")
	}
	for _, a := range []string{">/", "> /"} {
		for _, b := range []string{">/", "> /"} {
			add("ask", "*"+a+"*"+b+"*")
		}
	}
	for _, a := range []string{">", "> "} {
		for _, b := range []string{">", "> "} {
			add("allow", "*"+a+null+"*"+b+null+"*")
			if own {
				add("allow", "*"+a+dir+"/*"+b+null+"*")
			}
		}
	}
	add("ask", "*>*/*>*/*>*/*")
	for _, q := range []string{"\"", "'"} {
		add("ask", "*>"+q+"/*", "*> "+q+"/*", "*>"+q+"~*", "*> "+q+"~*", "*>"+q+"..*", "*> "+q+"..*")
	}
	add("ask", "*>~*", "*> ~*", "*>..*", "*> ..*", "*>*/../*", "*>*$HOME*", "*>*${HOME*")
	// Their text is prose, where "-> /x" is no redirect
	add("allow", "git commit *", "gh pr *", "gh issue *")
	// An argument or redirect of a file command
	for _, c := range fileCommands {
		c += "*"
		add("ask", c+" /*", c+">/*")
		add("allow", c+" "+null, c+" "+null+" *", c+">"+null+"*")
		if own {
			add("allow", c+" "+dir, c+" "+dir+" *", c+" "+dir+"/*")
		}
		for _, a := range []string{" /", ">/"} {
			for _, b := range []string{" /", ">/"} {
				add("ask", c+a+"*"+b+"*")
			}
		}
		add("allow", c+">"+null+"*>"+null+"*", c+">"+null+"* "+null+"*", c+" "+null+"*>"+null+"*")
		if own {
			for _, a := range []string{" " + dir + "/*", " " + dir + " *"} {
				add("allow", c+a+">"+null+"*", c+a+" "+null+"*", c+a+" "+dir+"/*", c+a+" "+dir+" *", c+a+" "+dir)
			}
			add("allow", c+" "+dir+">"+null+"*")
		}
		for _, a := range []string{" /", ">/"} {
			for _, b := range []string{" /", ">/"} {
				for _, d := range []string{" /", ">/"} {
					add("ask", c+a+"*"+b+"*"+d+"*")
				}
			}
		}
		add("ask", c+"=/*", c+"=~*", c+"=..*", c+"/../*", c+"/..", c+"/.. *", c+"$HOME*", c+"${HOME*", c+" ~*", c+" ..*", c+">~*", c+">..*")
		for _, q := range []string{"\"", "'"} {
			add("ask", c+">"+q+"/*", c+"="+q+"/*", c+" "+q+"~*", c+">"+q+"~*", c+" "+q+"..*", c+">"+q+"..*", c+"/.."+q+"*")
			if c != "sed*" { // its script is often '/x/...'
				add("ask", c+" "+q+"/*")
			}
		}
	}
	return rules
}

func parseRules(data []byte) []Rule {
	var rules []Rule
	if err := json.Unmarshal(data, &rules); err != nil {
		panic(err) // embedded, checked by a test
	}
	return rules
}

// WorkerModel is the model a worker's session runs: Google AI Ultra plan's, so a changed TUI default can't move a
// worker to another provider.
var WorkerModel = Model{ID: "gemini-4-hydrogen", ProviderID: "google-ai-plan"}
