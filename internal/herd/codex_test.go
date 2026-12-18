package herd

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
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

// A Codex coordinator gets its rules from a TOML file the shell reads, a permission profile writing the
// repository's git directory, dev's state and config and tmux's socket directory but not the shared memory, and the whole environment.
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
	argv, err := codexArgv(c, repo, prompt, nil, "-m", "gpt-x")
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
	profile := func(argv []string) map[string]string {
		t.Helper()
		var v struct{ V map[string]string }
		for _, a := range argv {
			if after, ok := strings.CutPrefix(a, "permissions.dev-boss.filesystem="); ok {
				if _, err := toml.Decode("v = "+after, &v); err != nil {
					t.Fatal(err)
				}
			}
		}
		return v.V
	}
	state, cfg := filepath.Join(home, "state", "dev"), filepath.Join(home, "config", "dev")
	want := map[string]string{gitDir: "write", state: "write", cfg: "write", "/sock/dir": "write", filepath.Join(cfg, "memory"): "read"}
	got := profile(argv)
	for dir, access := range got {
		if real, err := filepath.EvalSymlinks(dir); err == nil && real == gitDir && dir != real {
			delete(got, dir)
			got[real] = access
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("profile %q, want %q", got, want)
	}
	for _, a := range [][]string{{"-m", "gpt-x"}, {"-c", `default_permissions="dev-boss"`}, {"-c", `permissions.dev-boss.extends=":workspace"`}, {"-c", "permissions.dev-boss.network.enabled=true"}, {"-c", `shell_environment_policy.inherit="all"`}, {"-c", "shell_environment_policy.set.DEV_AGENT=codex"}} {
		if !slices.ContainsFunc(argv, func(s string) bool { return s == a[1] }) || slices.Index(argv, a[1]) == 0 || argv[slices.Index(argv, a[1])-1] != a[0] {
			t.Errorf("argv %q lacks %q", argv, a)
		}
	}
	if slices.Contains(argv, "-s") || strings.Contains(strings.Join(argv, " "), "sandbox_workspace_write") {
		t.Errorf("argv %q: an older sandbox setting wins over the profile", argv)
	}
	// A memory folder that is a link is closed under its real path too
	real := filepath.Join(home, "elsewhere")
	if err := errors.Join(os.MkdirAll(real, 0o755), os.MkdirAll(cfg, 0o755), os.Symlink(real, filepath.Join(cfg, "memory"))); err != nil {
		t.Fatal(err)
	}
	if real, err = filepath.EvalSymlinks(real); err != nil {
		t.Fatal(err)
	}
	// Outside a repository: no git root
	plain := t.TempDir()
	if argv, err = codexArgv(c, plain, prompt, nil); err != nil {
		t.Fatal(err)
	}
	want[real] = "read"
	delete(want, gitDir)
	if got := profile(argv); !maps.Equal(got, want) {
		t.Errorf("outside a repository: %q, want %q", got, want)
	}
}

func TestCodexCoordinatorGlobalRules(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	scope := filepath.Join(dir, "dev/memory/_global")
	if err := os.MkdirAll(scope, 0700); err != nil {
		t.Fatal(err)
	}
	prompt := filepath.Join(dir, "prompt")
	if err := os.WriteFile(prompt, []byte("role"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(scope, "AGENTS.md")
	if err := os.Symlink(prompt, path); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if _, err := codexCommand(nil, "boss-codex", prompt, "", &home); err == nil {
		t.Fatal("accepted redirected global rules")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	const global = "The violet heron counts 734 lanterns.\n"
	if err := os.WriteFile(path, []byte(global), 0600); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"boss-codex", "manager-codex"} {
		argv, err := codexCommand(nil, role, prompt, "dev", &home)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(argv[3])
		var got struct{ V string }
		if _, decErr := toml.Decode("v = "+string(data), &got); err != nil || decErr != nil || got.V != global+"\n\nrole" {
			t.Errorf("%s instructions = %q, %v, %v", role, got.V, err, decErr)
		}
	}
	if err := os.Symlink(path, filepath.Join(home, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	c := tmux.NewFake(func([]string) (string, error) { return "/bin/sh\nCODEX_HOME=" + home, nil })
	argv, err := codexCommand(c, "boss-codex", prompt, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(argv[3]); err != nil || string(data) != `"role"` {
		t.Fatalf("native link: %q, %v", data, err)
	}
	if err := os.WriteFile(path, []byte("password = "+strings.Repeat("b", 24)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := codexCommand(c, "boss-codex", prompt, "", nil); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("native link bypassed secret scan: %v", err)
	}
}

func TestCodexManagerRoleAtCreation(t *testing.T) {
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	home, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	failed := errors.New("stop after session creation")
	sawNewSession := false
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", errors.New("missing")
		case "start-server":
			return "/bin/sh\n", nil
		case "new-session":
			sawNewSession = true
			line := strings.Join(args, " ")
			for _, part := range []string{"developer_instructions=", OptAgent + " codex", OptPane + " " + RoleCoordinator, OptHerd + " 1", inbox.OptCodexHome + " " + home, tmux.ShellJoin("env", "CODEX_HOME="+home), CodexManagerEnv + "="} {
				if !strings.Contains(line, part) {
					t.Errorf("first tmux command lacks %q", part)
				}
			}
			return "%1\t$1\t100\n", nil
		default:
			return "", failed
		}
	})
	if _, _, err := OpenManagerBackground(c, t.TempDir(), agent.Codex, agent.Start{}); sawNewSession || err == nil {
		t.Fatal("launched without a home")
	}
	if _, _, err := OpenManagerBackgroundWithCodexHome(c, t.TempDir(), agent.Codex, &home, agent.Start{}); !sawNewSession || !errors.Is(err, failed) {
		t.Fatalf("new-session reached: %v, error: %v", sawNewSession, err)
	}
}

func TestManagerWorkerClosure(t *testing.T) {
	for _, s := range []string{"dev agent close <worker>", "closing a clean worker", "cleaning up workers"} {
		if strings.Contains(CodexManagerPrompt, s) || !strings.Contains(managerPrompt, s) {
			t.Errorf("worker closure rule %q must be exclusive to Claude and agy", s)
		}
	}
	if !strings.Contains(CodexManagerPrompt, "Only the project boss closes workers") {
		t.Error("missing worker owner")
	}
}

func TestCodexManagerBossActions(t *testing.T) {
	for _, rule := range []string{"clearing a boss by the procedure", "dev todo --boss boss-<project> add", "dev agent stop [id]"} {
		if strings.Contains(CodexManagerPrompt, rule) || !strings.Contains(managerPrompt, rule) {
			t.Errorf("unexpected manager scope for %q", rule)
		}
	}
	for _, rule := range []string{`Pass a "may be cleared" note to the user`, `on your own list with todo_add (text: "<file what on boss-<project> at its next start>", on: "boss")`, "reopening the confirmed hand-on card", "on the /manager page or in the session via dev goto <session>", "dev_manager", "boss_last_session", "the now tool"} {
		if !strings.Contains(CodexManagerPrompt, rule) {
			t.Errorf("missing Codex manager rule %q", rule)
		}
	}
}

func TestCodexManagerArgsStartAndResume(t *testing.T) {
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	c := tmux.NewFake(func(args []string) (string, error) { return "/bin/sh\n", nil })
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"start", nil},
		{"resume", []string{"resume", "019a-thread"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := coordinatorCmd(c, Manager, t.TempDir(), agent.Codex, &home, tc.args...)
			if err != nil {
				t.Fatalf("coordinatorCmd(%s): %v", tc.name, err)
			}
			joined := strings.Join(cmd, " ")
			for _, want := range []string{
				tmux.ShellJoin("--sandbox", "read-only"),
				tmux.ShellJoin("--disable", "shell_tool"),
				tmux.ShellJoin("--disable", "unified_exec"),
				tmux.ShellJoin("--disable", "multi_agent"),
				tmux.ShellJoin("--disable", "goals"),
				tmux.ShellJoin("--disable", "view_image"),
				tmux.ShellJoin("--disable", "tui_workspace"),
				tmux.ShellJoin("--disable", "apps"),
				tmux.ShellJoin("--disable", "plugins"),
				`approval_policy="never"`,
				tmux.ShellJoin("--disable", "image_generation"),
				"agents.enabled=false",
				`mcp_servers.codex_tui={command="/usr/bin/false",enabled=false}`,
				"model_catalog_json=",
				`model="` + CodexManagerModel + `"`,
				`web_search="disabled"`,
				"export " + agent.MarkerEnv + "=" + agent.Codex + " " + CodexManagerEnv + "=",
				"mcp_servers." + CodexManagerMCPServer + "=",
				`args=["manager", "mcp"]`,
				`default_tools_approval_mode="approve",required=true`,
				`"` + CodexManagerEnv + `"`,
				`"TMUX_PANE"`,
				`"CODEX_HOME"`,
			} {
				if !strings.Contains(joined, want) {
					t.Errorf("%s command missing %q\ncmd=%s", tc.name, want, joined)
				}
			}
			if _, err := coordinatorCmd(c, Manager, t.TempDir(), agent.Codex, &home, append(tc.args, "-m", "gpt-9")...); err == nil || !strings.Contains(err.Error(), "runs only on "+CodexManagerModel) {
				t.Errorf("another model: %v", err)
			}
			if tc.name == "resume" && !strings.Contains(joined, tmux.ShellJoin("resume", "019a-thread")) {
				t.Errorf("resume command missing resume args: %s", joined)
			}
		})
	}
}
