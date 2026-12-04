package herd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

// An existing boss runs the agent it started with: another --agent is refused, none given isn't compared, and a
// boss without OptAgent runs Claude.
func TestCheckKind(t *testing.T) {
	for _, tt := range []struct{ recorded, kind, want string }{
		{"", "", ""},
		{"", agent.Claude, ""},
		{"", agent.Codex, "boss boss-app runs claude, not codex: --agent only applies to a new boss"},
		{agent.Codex, agent.Claude, "boss boss-app runs codex, not claude: --agent only applies to a new boss"},
		{agent.Codex, agent.Codex, ""},
		{agent.Codex, "", ""},
	} {
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "show-option" && args[len(args)-1] == OptAgent {
				return tt.recorded + "\n", nil
			}
			return "1\n", nil
		})
		err := Check(c, "boss-app", tt.kind, agent.Start{})
		if got := ""; err != nil {
			got = err.Error()
			if got != tt.want {
				t.Errorf("recorded %q, --agent %q: %q, want %q", tt.recorded, tt.kind, got, tt.want)
			}
		} else if tt.want != "" {
			t.Errorf("recorded %q, --agent %q: accepted, want %q", tt.recorded, tt.kind, tt.want)
		}
	}
}

// Adopting a boss with another --agent than it runs is refused before its owner changes.
func TestTakeOverKind(t *testing.T) {
	var set bool
	c := tmux.NewFake(func(args []string) (string, error) {
		switch {
		case args[0] == "set-option":
			set = true
		case args[0] == "show-option" && args[len(args)-1] == OptAgent:
			return agent.Codex + "\n", nil
		}
		return "1\n", nil
	})
	err := TakeOver(c, "boss-app", "%1", agent.Claude, agent.Start{})
	if err == nil || err.Error() != "boss boss-app runs codex, not claude: --agent only applies to a new boss" || set {
		t.Errorf("TakeOver with --agent claude of a Codex boss = %v, owner set %v; want refused, nothing set", err, set)
	}
}

// A Codex coordinator gets its rules from a TOML file the shell reads, the workspace-write sandbox with the
// repository's git directory, dev's state and config and tmux's socket directory writable, and the whole environment.
func TestCodexArgv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	repo := filepath.Join(home, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	prompt := filepath.Join(home, "rules.md")
	rules := "Rules with \"quotes\", $dollars and\nlines."
	if err := os.WriteFile(prompt, []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	// A cold server answers only within start-server's chain
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] != "start-server" {
			return "", errors.New("no server running")
		}
		return "/sock/dir/default\n", nil
	})
	argv, err := codexArgv(c, repo, prompt, "-m", "gpt-x")
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) < 4 || argv[0] != "sh" || argv[2] != `r=$(cat "$0") || exit; exec codex "$@" -c "developer_instructions=$r"` {
		t.Fatalf("argv %q", argv)
	}
	var v struct{ V string }
	data, err := os.ReadFile(argv[3])
	if _, derr := toml.Decode("v = "+string(data), &v); err != nil || derr != nil || v.V != rules {
		t.Errorf("rules file %s: %q (%v %v), want %q", argv[3], v.V, err, derr, rules)
	}
	gitDir, _ := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	var roots struct{ V []string }
	i := slices.Index(argv, "-c")
	for ; i >= 0 && i+1 < len(argv); i++ {
		if after, ok := strings.CutPrefix(argv[i], "sandbox_workspace_write.writable_roots="); ok {
			if _, err := toml.Decode("v = "+after, &roots); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := []string{gitDir, filepath.Join(home, "state", "dev"), filepath.Join(home, "config", "dev"), "/sock/dir"}
	if len(roots.V) == 4 {
		roots.V[0], _ = filepath.EvalSymlinks(roots.V[0])
	}
	if !slices.Equal(roots.V, want) {
		t.Errorf("writable roots %q, want %q", roots.V, want)
	}
	for _, a := range [][]string{{"-m", "gpt-x"}, {"-s", "workspace-write"}, {"-c", "sandbox_workspace_write.network_access=true"}, {"-c", `shell_environment_policy.inherit="all"`}, {"-c", "shell_environment_policy.set.DEV_AGENT=codex"}} {
		if !slices.ContainsFunc(argv, func(s string) bool { return s == a[1] }) || slices.Index(argv, a[1]) == 0 || argv[slices.Index(argv, a[1])-1] != a[0] {
			t.Errorf("argv %q lacks %q", argv, a)
		}
	}
	// Outside a repository: no git root
	plain := t.TempDir()
	if argv, err = codexArgv(c, plain, prompt); err != nil {
		t.Fatal(err)
	}
	if got := argv[slices.IndexFunc(argv, func(s string) bool { return strings.HasPrefix(s, "sandbox_workspace_write.writable_roots=") })]; strings.Count(got, `"`) != 6 {
		t.Errorf("outside a repository: %s, want three roots", got)
	}
}
