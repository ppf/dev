package cmd

import (
	"errors"
	"io/fs"
	"maps"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/todo"
)

func TestOpenBotFlagErrors(t *testing.T) {
	for _, row := range []struct {
		args string
		want string
	}{
		{"agent list --bad", "unknown flag: --bad"},
		{"todo --bad", "unknown flag: --bad"},
		{"limits --bad", "unknown flag: --bad"},
		{"agent read x --lines=abc", `invalid argument "abc" for "--lines" flag: strconv.ParseInt: parsing "abc": invalid syntax`},
		{"list --bad", "unknown flag: --bad"},
		{"todo add --bogus", "unknown flag: --bogus"},
	} {
		t.Run(row.args, func(t *testing.T) {
			for _, mark := range []string{"", agent.OpenBotMarkerEnv, agent.BotMarkerEnv} {
				t.Setenv(agent.OpenBotMarkerEnv, "")
				t.Setenv(agent.BotMarkerEnv, "")
				if mark != "" {
					t.Setenv(mark, "1")
				}
				want, code := row.want, 1
				if mark != "" {
					want, code = errOpenBotAccess.Error()+" ("+want+")", 3
				}
				out, stderr, err := execute(t, "", strings.Fields(row.args)...)
				if err == nil || exitCode(err) != code || err.Error() != want || out != "" || stderr != "" {
					t.Errorf("marker %q: stdout %q, stderr %q, error %v, want exit %d and %q", mark, out, stderr, err, code, want)
				}
			}
		})
	}
}

func TestOpenBotVersionAndHelp(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	for _, row := range []struct {
		args string
		want string
	}{
		{"--version", selfreload.Version() + "\n"},
		{"bot --help", "Usage:"},
		{"bot projects --help", "Usage:"},
		{"bot status --help", "Usage:"},
		{"bot events --help", "Usage:"},
		{"bot message --help", "Usage:"},
		{"bot reply --help", "Usage:"},
		{"bot todo --help", "Usage:"},
		{"bot todo add --help", "Usage:"},
	} {
		t.Run(row.args, func(t *testing.T) {
			out, stderr, err := execute(t, "", strings.Fields(row.args)...)
			if err != nil || !strings.Contains(out, row.want) || stderr != "" {
				t.Errorf("stdout %q, stderr %q, error %v, want %q on stdout", out, stderr, err, row.want)
			}
		})
	}
}

func TestOpenBotCommandTree(t *testing.T) {
	for _, marker := range []string{agent.OpenBotMarkerEnv, agent.BotMarkerEnv} {
		t.Run(marker, func(t *testing.T) { botCommandTree(t, marker) })
	}
}

// botCommandTree checks that under marker only dev bot, the allowed reads and the quiet hooks pass the root gate.
func botCommandTree(t *testing.T, marker string) {
	useBotMarker(t, marker)
	root := newRootCmd()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	want := map[string]string{
		"dev agent list":            "--json",
		"dev agent get":             "--json boss-alpha",
		"dev agent read":            "--lines=3 boss-alpha",
		"dev agent messages":        "--json",
		"dev limits":                "--json",
		"dev todo":                  "--json --all",
		"dev todo list":             "--json --boss=boss-alpha",
		"dev todo show":             "--print boss-alpha 1",
		"dev state":                 "",
		"dev statusline":            "",
		"dev bot":                   "",
		"dev bot projects":          "",
		"dev bot status":            "alpha",
		"dev bot events":            "--after=0 alpha",
		"dev bot relay":             "alpha",
		"dev bot message":           "alpha",
		"dev bot reply":             "alpha",
		"dev bot todo":              "",
		"dev bot todo add":          "alpha title",
		"dev bot todo done":         "",
		"dev bot todo lists":        "",
		"dev bot todo cards":        "--by reader",
		"dev bot todo show":         "dev 1 --by Szef",
		"dev bot todo start":        "dev 1 --by Szef --hash 0000000000000000000000000000000000000000000000000000000000000000 --quote hi --request-id r1",
		"dev bot triage":            "",
		"dev bot triage send":       "",
		"dev bot triage get":        "",
		"dev bot triage list":       "",
		"dev bot decisions":         "",
		"dev bot decisions pending": "",
		"dev bot decisions propose": "",
		"dev bot decisions apply":   "",
		"dev bot decisions status":  "",
		"dev bot auto":              "",
		"dev bot auto pending":      "",
		"dev bot auto decide":       "",
		"dev bot auto escalate":     "",
	}
	got := map[string]string{}
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		t.Helper()
		if cmd != root && (cmd.PersistentPreRun != nil || cmd.PersistentPreRunE != nil) {
			t.Errorf("%s overrides the OpenBot gate", cmd.CommandPath())
		}
		path := cmd.CommandPath()
		input := want[path]
		if err := cmd.ParseFlags(strings.Fields(input)); err != nil {
			t.Fatal(err)
		}
		switch err := root.PersistentPreRunE(cmd, cmd.Flags().Args()); {
		case err == nil:
			got[path] = input
		case exitCode(err) != 3:
			t.Errorf("%s: expected exit 3, got %v", path, err)
		}
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(root)
	if !maps.Equal(got, want) {
		t.Errorf("allowed commands: got %v, want %v", got, want)
	}
}

func TestOpenBotReadFlags(t *testing.T) {
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	for _, args := range []string{
		"agent list --json",
		"agent get boss-alpha --json",
		"agent read boss-alpha --lines=3",
		"agent messages --json",
		"limits --json",
		"todo --json --all",
		"todo list --json --boss=boss-alpha",
		"todo show boss-alpha 1 --print --question=Example",
	} {
		// An unregistered flag fails while parsing; a newly registered one fails at the gate.
		argv := strings.Fields(args)
		t.Run(args, func(t *testing.T) {
			root := newRootCmd()
			cmd, _, err := root.Find(argv)
			if err != nil {
				t.Fatal(err)
			}
			cmd.Flags().Bool("future", false, "example of a flag added later")
			root.SetArgs(append(argv, "--future=false"))
			cmd.RunE = func(*cobra.Command, []string) error {
				t.Fatal("ran with an unlisted flag")
				return nil
			}
			if err := root.Execute(); err == nil || exitCode(err) != 3 {
				t.Errorf("registered flag: got %v, want exit 3", err)
			}
			for _, flag := range []string{"--unknown", "--help=false"} {
				_, _, err = execute(t, "", append(argv, flag)...)
				if err == nil || exitCode(err) != 3 {
					t.Errorf("%s: got %v, want exit 3", flag, err)
				}
			}
		})
	}
	for _, args := range []string{
		"agent list --mine=false",
		"agent list --boss=",
		"todo",
		"todo --json --all=false",
		"todo --json --boss=",
		"todo --json --boss=local_alpha",
		"todo --json --boss=manager",
		"todo --json --boss=alpha",
		"todo --json --all --boss=boss-alpha",
		"todo --json --all --boss=",
		"todo list",
		"todo list --json --all=false",
		"todo list --json --boss=",
		"todo list --json --boss=local_alpha",
		"todo list --json --all --boss=boss-alpha",
		"todo list --json --all=false --boss=boss-alpha",
		"todo show boss-alpha 1 --print=false",
		"todo show boss-alpha 1 --print --client=",
		"todo show boss-alpha 1 --print --boss=",
		"__complete agent p",
	} {
		if out, _, err := execute(t, "", strings.Fields(args)...); err == nil || exitCode(err) != 3 || out != "" {
			t.Errorf("%s: stdout %q, error %v, want exit 3", args, out, err)
		}
	}
}

func TestBotTodoDiskScope(t *testing.T) {
	socket := botDoneEnv(t, nil, nil)
	useBotMarker(t, agent.BotMarkerEnv)
	s, err := todo.BotStore("x", socket)
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, s, todo.Item{Text: "Public task"})
	desk, err := todo.Desktop("local_hidden")
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, desk, todo.Item{Text: "Desktop task"})
	for _, args := range []string{"todo --all --json", "todo --all --disk --json", "todo --boss boss-x --disk", "todo list --disk --boss boss-x", "todo list --disk --all"} {
		out, _, err := execute(t, "", strings.Fields(args)...)
		if err != nil || !strings.Contains(out, "Public task") || strings.Contains(out, "Desktop task") {
			t.Errorf("%s: %q, %v", args, out, err)
		}
	}
	for _, args := range []string{"todo --disk", "todo list --disk", "todo --disk --boss manager", "todo --disk --boss local_hidden", "todo --disk done 1", "todo add --disk --boss boss-x x"} {
		out, _, err := execute(t, "", strings.Fields(args)...)
		if err == nil || exitCode(err) != 3 || out != "" {
			t.Errorf("%s: %q, %v, want exit 3", args, out, err)
		}
	}
}

func TestOpenBotProjects(t *testing.T) {
	const fixture = `bot_all = true

[[project]]
name = "beta"
path = "/tmp/example-beta"

[[project]]
name = "alpha"
path = "/tmp/example-alpha"
description = "Example"
bot = false

[[project]]
name = "group/one"
path = "/tmp/example-one"

[[project]]
name = "group.two"
path = "/tmp/example-two"
bot = true

[[project]]
name = ".."
path = "/tmp/example-parent"
`
	for _, mark := range []string{"", "1"} {
		t.Setenv(agent.OpenBotMarkerEnv, mark)
		withConfig(t, fixture)
		out, _, err := execute(t, "", "bot", "projects")
		want := `{"projects":[{"project":"beta","bot":true},{"project":"alpha","bot":false},{"project":"group/one","bot":false},{"project":"group.two","bot":true},{"project":"..","bot":false}]}` + "\n"
		if err != nil || out != want {
			t.Errorf("marker %q: stdout %q, error %v, want %s", mark, out, err, want)
		}
	}
	for broken, want := range map[string]string{
		"# No projects\n":  "has no projects",
		"bot_all = true\n": "has no projects",
		"broken [":         "toml",
		strings.ReplaceAll(fixture, `"alpha"`, `"Beta"`): "differ only by case",
	} {
		withConfig(t, broken)
		if out, _, err := execute(t, "", "bot", "projects"); err == nil || exitCode(err) != 1 ||
			!strings.Contains(out, want) || !strings.Contains(out, `"committed":null`) {
			t.Errorf("broken config: stdout %q, error %v, want exit 1 and %q", out, err, want)
		}
	}
	withConfig(t, "")
	if out, _, err := execute(t, "", "bot", "projects"); err == nil || exitCode(err) != 1 || !errors.Is(err, fs.ErrNotExist) ||
		!strings.Contains(out, `"committed":null`) {
		t.Errorf("missing config: stdout %q, error %v, want exit 1", out, err)
	}
}
