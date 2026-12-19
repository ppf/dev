package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestBotSwitch(t *testing.T) {
	for _, top := range []struct {
		key string
		on  bool
	}{{}, {"bot_all = false\n", false}, {"bot_all = true\n", true}} {
		path := write(t, "projects.toml", top.key+`[[project]]
name = "default"
path = "/tmp/default"
[[project]]
name = "on"
path = "/tmp/on"
bot = true
[[project]]
name = "off"
path = "/tmp/off"
bot = false
`)
		projects, err := Load(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]bool{"default": top.on, "on": true, "off": false, "absent": false} {
			p, _ := Find(projects, name)
			if p.BotEnabled() != want {
				t.Errorf("%q, %s: BotEnabled = %t, want %t", top.key, name, p.BotEnabled(), want)
			}
		}
	}
	for _, top := range []string{"", "bot_all = false\n", "bot_all = true\n"} {
		for section, want := range map[string]string{
			"[[project]]\nname = 'sample'\npath = '/tmp/sample'\n": "project.bot_all",
			"[selector]\n": "selector.bot_all",
		} {
			path := write(t, "projects.toml", top+section+"bot_all = true\n")
			if _, err := Load(path, nil); err == nil || !strings.Contains(err.Error(), want+" is misplaced") {
				t.Errorf("%s: Load = %v", want, err)
			}
		}
	}
}

func TestBotNamesThatDifferOnlyByCase(t *testing.T) {
	for _, tc := range []struct {
		top, first, second string
		refused            bool
	}{
		{},
		{first: "bot = false\n"},
		{top: "bot_all = true\n", first: "bot = false\n", second: "bot = false\n"},
		{first: "bot = true\n", refused: true},
		{second: "bot = true\n", refused: true},
		{top: "bot_all = true\n", refused: true},
		{top: "bot_all = true\n", second: "bot = false\n", refused: true},
	} {
		path := write(t, "projects.toml", tc.top+"[[project]]\nname = 'Sample'\npath = '/tmp/first'\n"+tc.first+
			"[[project]]\nname = 'sample'\npath = '/tmp/second'\n"+tc.second)
		projects, err := Load(path, nil)
		if tc.refused != (err != nil && strings.Contains(err.Error(), `"Sample" and "sample" differ only by case`)) || !tc.refused && len(projects) != 2 {
			t.Errorf("%+v: Load = %v, %v", tc, projects, err)
		}
		if _, err := Groups(path); err != nil {
			t.Errorf("%+v: Groups = %v", tc, err)
		}
	}
	conf := write(t, "projects.conf", "Sample|/tmp/first|\nsample|/tmp/second|\n")
	if n, err := Import(conf, filepath.Join(t.TempDir(), "projects.toml"), nil); n != 2 || err != nil {
		t.Errorf("Import = %d, %v", n, err)
	}
}

func TestBotNameTheJournalCannotTake(t *testing.T) {
	for _, entry := range []string{
		"[[project]]\nname = 'group/one'\npath = '/tmp/one'\n",
		"[[project]]\nname = \"bad\\u0000name\"\npath = '/tmp/one'\n",
	} {
		projects, err := Load(write(t, "projects.toml", "bot_all = true\n"+entry+"[[project]]\nname = 'two'\npath = '/tmp/two'\n"), nil)
		if err != nil || len(projects) != 2 || projects[0].BotEnabled() || !projects[1].BotEnabled() {
			t.Errorf("bot_all (%s): %+v, %v", entry, projects, err)
		}
		if _, err := Load(write(t, "projects.toml", entry+"bot = true\n"), nil); err == nil || !strings.Contains(err.Error(), "can't take this name") {
			t.Errorf("its own bot = true (%s): %v", entry, err)
		}
		if _, err := Load(write(t, "projects.toml", entry+"bot = false\n"), nil); err != nil {
			t.Errorf("its own bot = false (%s): %v", entry, err)
		}
	}
}

func TestBotNamesUnicodeEquivalent(t *testing.T) {
	composed := "caf\u00e9"
	decomposed := "cafe\u0301"
	body := "[[project]]\nname = '" + composed + "'\npath = '/tmp/first'\n" +
		"[[project]]\nname = '" + decomposed + "'\npath = '/tmp/second'\n"
	if projects, err := Load(write(t, "projects.toml", body), nil); err != nil || len(projects) != 2 {
		t.Fatalf("bot off Unicode pair must still load: %+v, %v", projects, err)
	}
	if _, err := Load(write(t, "projects.toml", "bot_all = true\n"+body), nil); err == nil || !strings.Contains(err.Error(), "share the same journal directory") {
		t.Fatalf("bot on Unicode pair: %v", err)
	}
}

// What bots may do is the project's switches: all off by default, none read from another, bot_all switching on none.
func TestBotSwitches(t *testing.T) {
	keys := []string{BotTodo, BotTodoDone, BotTodoHistory, BotTodoStart, BotDecisionRatings}
	for _, on := range keys {
		projects, err := Load(write(t, "projects.toml", "bot_all = true\n[[project]]\nname = 'dev'\npath = '/tmp/dev'\n"+on+" = true\n[[project]]\nname = 'vitay'\npath = '/tmp/vitay'\n"), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			if err := projects[0].BotSwitchErr(key); (err == nil) != (key == on) {
				t.Errorf("%s on: dev's %s = %v", on, key, err)
			}
			if err := projects[1].BotSwitchErr(key); err == nil || !strings.Contains(err.Error(), key+` is off for project "vitay"`) {
				t.Errorf("%s on for dev: vitay's %s = %v", on, key, err)
			}
		}
	}
}

// bot_decision_ratings is off by default, is refused at load on any project but exactly "dev", and opens no list read.
func TestBotDecisionRatingsSwitch(t *testing.T) {
	projects, err := Load(write(t, "projects.toml", "bot_all = true\n[[project]]\nname = 'dev'\npath = '/tmp/dev'\nbot = true\nbot_todo = true\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := projects[0].BotSwitchErr(BotDecisionRatings); err == nil {
		t.Error("bot_decision_ratings on by default")
	}
	projects, err = Load(write(t, "projects.toml", "[[project]]\nname = 'dev'\npath = '/tmp/dev'\nbot_decision_ratings = true\n"), nil)
	if err != nil || projects[0].BotSwitchErr(BotDecisionRatings) != nil || projects[0].BotSwitchOn() {
		t.Fatalf("dev with only bot_decision_ratings: %v, BotSwitchOn %v", err, err == nil && projects[0].BotSwitchOn())
	}
	for _, name := range []string{"vitay", "client-x", "DEV", "Dev", "manager", "group/dev", "dev2"} {
		_, err := Load(write(t, "projects.toml", "[[project]]\nname = '"+name+"'\npath = '/tmp/x'\nbot_decision_ratings = true\n"), nil)
		if err == nil || !strings.Contains(err.Error(), `bot_decision_ratings is only allowed on project "dev"`) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A file with an old key, whatever it holds and wherever it is, loads for every reader; the switches the key stood
// for stay off until it is gone, and the refusal names both.
func TestOldBotKeys(t *testing.T) {
	const top, project, channel, selector, models = "top", "project", "channel", "selector", "models"
	all := []string{BotTodo, BotTodoDone, BotTodoHistory, BotTodoStart, BotDecisionRatings}
	for _, old := range []struct {
		key     string
		off     []string
		project bool // in dev's entry it leaves the other project alone
	}{
		{"bot_todo_done_agents", []string{BotTodoDone, BotTodoHistory}, false},
		{"bot_todo_read_agents", []string{BotTodoHistory}, false},
		{"bot_todo_agents", []string{BotTodo, BotTodoHistory}, true},
		{"bot_todo_start_agents", []string{BotTodoStart}, true},
		{"Bot_Todo_Agents", []string{BotTodo, BotTodoHistory}, true}, // the decoder takes keys in any case
	} {
		for _, value := range []string{`["Planner"]`, `[]`, `[""]`, `["a\tb"]`, `"Planner"`, `7`, `[1, "x"]`, `{ a = 1 }`} {
			for _, place := range []string{top, project, channel, selector, models} {
				at := func(where string) string {
					if where == place {
						return old.key + " = " + value + "\n"
					}
					return ""
				}
				body := at(top) + "manager_auto_start = false\nbot_todo_start_enabled = true\n[selector]\nmax_codex_high = 3\n" + at(selector) +
					"[selector.models]\nclaude = ['opus']\n" + at(models) +
					"[[project]]\nname = 'dev'\npath = '/tmp/dev'\nbot_todo = true\nbot_todo_done = true\nbot_todo_history = true\nbot_todo_start = true\nbot_decision_ratings = true\n" + at(project) +
					"[[project.channel]]\nname = 'test'\ntype = 'fake'\n" + at(channel) +
					"[[project]]\nname = 'other'\npath = '/tmp/other'\ngroup = 'g'\nbot_todo = true\nbot_todo_done = true\nbot_todo_history = true\n"
				t.Run(old.key+"/"+value+"/"+place, func(t *testing.T) {
					path := write(t, "projects.toml", body)
					projects, err := Load(path, nil)
					if err != nil || len(projects) != 2 || len(projects[0].Channels) != 1 {
						t.Fatalf("Load = %+v, %v", projects, err)
					}
					if pol, err := LoadBotTodoStartPolicy(path); err != nil || !pol.Enabled {
						t.Errorf("LoadBotTodoStartPolicy = %+v, %v", pol, err)
					}
					if cfg, err := ManagerAutoStart(path); err != nil || cfg.Enabled {
						t.Errorf("ManagerAutoStart = %+v, %v", cfg, err)
					}
					if _, err := ManagerAutoCompact(path); err != nil {
						t.Errorf("ManagerAutoCompact: %v", err)
					}
					if sel, err := Selector(path); err != nil || len(sel.Models) != 1 || sel.MaxCodexHigh == nil || *sel.MaxCodexHigh != 3 {
						t.Errorf("Selector = %+v, %v", sel, err)
					}
					if g, err := Groups(path); err != nil || g["other"] != "g" {
						t.Errorf("Groups = %v, %v", g, err)
					}
					if got := OldBotKeys(projects); !reflect.DeepEqual(got, []string{strings.ToLower(old.key)}) {
						t.Errorf("OldBotKeys = %v", got)
					}
					ownOnly := old.project && (place == project || place == channel)
					for i, p := range projects {
						for _, key := range all {
							err := p.BotSwitchErr(key)
							if (key == BotTodoStart || key == BotDecisionRatings) && i == 1 {
								continue // dev's alone
							}
							if want := slices.Contains(old.off, key) && (i == 0 || !ownOnly); !want && err != nil {
								t.Errorf("%s: %s = %v, want on", p.Name, key, err)
							} else if want && (err == nil || !strings.Contains(err.Error(), "old key "+strings.ToLower(old.key)+": remove it and set "+key+" = true")) {
								t.Errorf("%s: %s = %v, want the old key and the switch named", p.Name, key, err)
							}
						}
					}
				})
			}
		}
	}
}

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultPath(t *testing.T) {
	tests := []struct{ xdg, want string }{
		{"/xdg", "/xdg/dev/projects.toml"},
		{"", "/home/u/.config/dev/projects.toml"},
	}
	for _, tt := range tests {
		t.Setenv("HOME", "/home/u")
		t.Setenv("XDG_CONFIG_HOME", tt.xdg)
		got, err := DefaultPath()
		if err != nil || got != tt.want {
			t.Errorf("XDG_CONFIG_HOME=%q: DefaultPath = %q, %v; want %q", tt.xdg, got, err, tt.want)
		}
	}
}

func TestStateDir(t *testing.T) {
	for xdg, want := range map[string]string{"/xdg": "/xdg/dev", "": "/home/u/.local/state/dev"} {
		t.Setenv("HOME", "/home/u")
		t.Setenv("XDG_STATE_HOME", xdg)
		if got, err := StateDir(); err != nil || got != want {
			t.Errorf("XDG_STATE_HOME=%q: StateDir = %q, %v; want %q", xdg, got, err, want)
		}
	}
}

func TestMemoryDir(t *testing.T) {
	for xdg, want := range map[string]string{"/xdg": "/xdg/dev/memory", "": "/home/u/.config/dev/memory"} {
		t.Setenv("HOME", "/home/u")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		if got, err := MemoryDir(); err != nil || got != want {
			t.Errorf("XDG_CONFIG_HOME=%q: MemoryDir = %q, %v; want %q", xdg, got, err, want)
		}
	}
}

func TestClaudeConfigDir(t *testing.T) {
	for claudeDir, want := range map[string]string{"/custom/claude": "/custom/claude", "": "/home/u/.claude"} {
		t.Setenv("HOME", "/home/u")
		t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
		if got, err := ClaudeConfigDir(); err != nil || got != want {
			t.Errorf("CLAUDE_CONFIG_DIR=%q: ClaudeConfigDir = %q, %v; want %q", claudeDir, got, err, want)
		}
	}
}

func TestLoad(t *testing.T) {
	reserved := []string{"list", "sidebar"}
	tests := []struct {
		name    string
		toml    string
		want    []Project
		wantErr string
	}{
		{
			name: "file order kept",
			toml: `
[[project]]
name = "zeta"
path = "~/z"
description = "Zeta"

[[project]]
name = "alpha"
path = "/a"
agents = ["codex", "agy"]
share_memory = true
`,
			want: []Project{{Name: "zeta", Path: "~/z", Description: "Zeta"}, {Name: "alpha", Path: "/a", Agents: []string{"codex", "agy"}, ShareMemory: true}},
		},
		{name: "empty file", toml: "", want: nil},
		{name: "missing name", toml: "[[project]]\npath = \"/a\"\n", wantErr: "project #1 has no name"},
		{name: "missing path", toml: "[[project]]\nname = \"a\"\n", wantErr: `project "a" has no path`},
		{
			name:    "duplicate name",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project]]\nname = \"a\"\npath = \"/b\"\n",
			wantErr: `duplicate project "a"`,
		},
		{
			name:    "reserved name",
			toml:    "[[project]]\nname = \"list\"\npath = \"/a\"\n",
			wantErr: `project "list" clashes with a subcommand`,
		},
		{name: "invalid toml", toml: "[[project]\n", wantErr: "projects.toml:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Load(write(t, "projects.toml", tt.toml), reserved)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Load = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.toml"), nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
}

func TestGroups(t *testing.T) {
	path := write(t, "projects.toml", `[[project]]
name = "dev"
path = "/dev"

[[project]]
name = "shop-agent-platform"
path = "/p"
group = "shop-agent"

[[project]]
name = "shop-agent-business"
path = "/b"
group = "shop-agent"
`)
	got, err := Groups(path)
	want := map[string]string{"shop-agent-platform": "shop-agent", "shop-agent-business": "shop-agent"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Groups = %v, %v; want %v", got, err, want)
	}
	if got, err := Groups(filepath.Join(t.TempDir(), "nope.toml")); err != nil || got != nil {
		t.Fatalf("Groups(missing) = %v, %v; want none", got, err)
	}
	for name, content := range map[string]string{
		"bad toml":              "[[project]\n",
		"duplicate":             "[[project]]\nname = \"a\"\ngroup = \"x\"\n[[project]]\nname = \"a\"\ngroup = \"y\"\n",
		"no name":               "[[project]]\ngroup = \"x\"\n",
		"line break in a group": "[[project]]\nname = \"a\"\ngroup = \"x\\ny\"\n",
	} {
		if _, err := Groups(write(t, "bad.toml", content)); err == nil {
			t.Errorf("Groups(%s): no error", name)
		}
	}
}

func TestFind(t *testing.T) {
	projects := []Project{{Name: "a", Path: "/1"}, {Name: "b", Path: "/2"}}
	if p, ok := Find(projects, "b"); !ok || p.Path != "/2" {
		t.Errorf("Find(b) = %+v, %v", p, ok)
	}
	if _, ok := Find(projects, "c"); ok {
		t.Error("Find(c) found a project")
	}
}

func TestDir(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	tests := []struct{ path, want string }{
		{"~", "/home/u"},
		{"~/", "/home/u/"},
		{"~/code/x", "/home/u/code/x"},
		{"~other/x", "~other/x"},
		{"/abs/x", "/abs/x"},
		{"rel/x", "rel/x"},
	}
	for _, tt := range tests {
		got, err := Project{Path: tt.path}.Dir()
		if err != nil || got != tt.want {
			t.Errorf("Dir(%q) = %q, %v; want %q", tt.path, got, err, tt.want)
		}
	}
}

func TestImport(t *testing.T) {
	tests := []struct {
		name    string
		conf    string
		want    []Project
		wantErr string
	}{
		{
			name: "example format",
			conf: "# format: name|path|description\n" +
				"zeta|~/z|Zeta Project\n" +
				"\n" +
				"alpha|/a|\n" +
				"beta|/b\n",
			want: []Project{{Name: "zeta", Path: "~/z", Description: "Zeta Project"}, {Name: "alpha", Path: "/a"}, {Name: "beta", Path: "/b"}},
		},
		{
			name: "description stops at the third field like awk $3",
			conf: "a|/a|one|two\n",
			want: []Project{{Name: "a", Path: "/a", Description: "one"}},
		},
		{
			name: "fields not trimmed",
			conf: "a | /a |  d \n",
			want: []Project{{Name: "a ", Path: " /a ", Description: "  d "}},
		},
		{name: "indented hash is not a comment", conf: "a|/a\n #x|/x\n", want: []Project{{Name: "a", Path: "/a"}, {Name: " #x", Path: "/x"}}},
		{name: "only comments", conf: "# nothing\n", want: nil},
		{name: "no path", conf: "# c\na|/a\nb\n", wantErr: ":3: want name|path|description"},
		{name: "empty path", conf: "b||desc\n", wantErr: ":1:"},
		{name: "empty name", conf: "\n\n|/a|desc\n", wantErr: ":3:"},
		{name: "whitespace-only line", conf: "a|/a\n   \n", wantErr: ":2:"},
		{name: "duplicate name", conf: "a|/a\n# c\na|/b\n", wantErr: `:3: duplicate project "a"`},
		{name: "reserved name", conf: "a|/a\nlist|/l\n", wantErr: `:2: project "list" clashes with a subcommand`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := write(t, "projects.conf", tt.conf)
			tomlPath := filepath.Join(t.TempDir(), "nested", "dev", "projects.toml")
			n, err := Import(conf, tomlPath, []string{"list"})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if _, err := os.Stat(tomlPath); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("toml written despite parse error: %v", err)
				}
				return
			}
			if err != nil || n != len(tt.want) {
				t.Fatalf("Import = %d, %v; want %d", n, err, len(tt.want))
			}
			got, err := Load(tomlPath, nil)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("round trip Load = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestImportRefusesOverwrite(t *testing.T) {
	conf := write(t, "projects.conf", "a|/a|A\n")
	tomlPath := write(t, "projects.toml", "keep me\n")
	if _, err := Import(conf, tomlPath, nil); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("err = %v, want ErrExist", err)
	}
	if data, _ := os.ReadFile(tomlPath); string(data) != "keep me\n" {
		t.Fatalf("existing file changed: %q", data)
	}
}

func TestNewDir(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "results")
	for _, want := range []string{"s", "s.2", "s.3"} {
		if got, err := NewDir(parent, "s"); err != nil || got != filepath.Join(parent, want) {
			t.Errorf("NewDir = %q, %v; want %s", got, err, want)
		}
	}
}

func TestManagerAutoCompact(t *testing.T) {
	project := "[[project]]\nname = \"a\"\npath = \"/a\"\n"
	for _, tt := range []struct {
		name, content string
		want          int
		fails         bool
	}{
		{"unset", project, DefaultManagerAutoCompact, false},
		{"set", "manager_autocompact = 400000\n" + project, 400000, false},
		{"off", "manager_autocompact = 0\n" + project, 0, false},
		{"under Claude Code's minimum", "manager_autocompact = 300\n" + project, 0, true},
		{"under a project", project + "manager_autocompact = 0\n", 0, true},
		{"not a number", "manager_autocompact = \"300k\"\n" + project, 0, true},
	} {
		got, err := ManagerAutoCompact(write(t, "projects.toml", tt.content))
		if got != tt.want || (err != nil) != tt.fails {
			t.Errorf("%s: %d, %v; want %d, fails %v", tt.name, got, err, tt.want, tt.fails)
		}
	}
	if got, err := ManagerAutoCompact(filepath.Join(t.TempDir(), "projects.toml")); got != DefaultManagerAutoCompact || err != nil {
		t.Errorf("no file: %d, %v", got, err)
	}
}

func TestSelectorConfig(t *testing.T) {
	project := "[[project]]\nname = \"a\"\npath = \"/a\"\n"
	if got, err := Selector(filepath.Join(t.TempDir(), "missing.toml")); err != nil || got.Order != nil {
		t.Fatalf("missing file = %+v, %v", got, err)
	}
	if got, err := Selector(write(t, "unset.toml", project)); err != nil || got.Order != nil {
		t.Fatalf("unset = %+v, %v", got, err)
	}
	valid := `[selector]
min_remaining_pct = 15
max_codex_workers = 4
max_codex_high = 2
claude_on_fable = true

[selector.order]
scoped-code = ["agy:gemini-4-neon-medium", "codex:gpt-6.3-astra"]

[selector.models]
codex = ["gpt-6.3-astra"]
agy = ["gemini-4-neon", "gemini-4-hydrogen"]

` + project
	got, err := Selector(write(t, "valid.toml", valid))
	if err != nil {
		t.Fatalf("valid err = %v", err)
	}
	if !got.ClaudeOnFable {
		t.Fatal("ClaudeOnFable = false, want true")
	}
	if off, err := Selector(write(t, "fable-off.toml", "[selector]\nmin_remaining_pct = 15\n"+project)); err != nil || off.ClaudeOnFable {
		t.Fatalf("claude_on_fable left out = %v, %v; want false", off.ClaudeOnFable, err)
	}
	// It does nothing now, so no value of it stops a start
	for _, v := range []string{"0", "15", "-1", "101", "12.5", `"ten"`} {
		if got, err := Selector(write(t, "old.toml", "[selector]\nmin_remaining_pct = "+v+"\nmax_codex_high = 2\n"+project)); err != nil || got.MinRemainingPct == nil || got.MaxCodexHigh == nil {
			t.Errorf("min_remaining_pct = %s: %+v, %v; want it read and the rest kept", v, got, err)
		}
	}
	if got.MaxCodexWorkers == nil || *got.MaxCodexWorkers != 4 {
		t.Fatalf("MaxCodexWorkers = %v, want 4", got.MaxCodexWorkers)
	}
	if got.MaxCodexHigh == nil || *got.MaxCodexHigh != 2 {
		t.Fatalf("MaxCodexHigh = %v, want 2", got.MaxCodexHigh)
	}
	wantOrder := map[string][]string{"scoped-code": {"agy:gemini-4-neon-medium", "codex:gpt-6.3-astra"}}
	if !reflect.DeepEqual(got.Order, wantOrder) {
		t.Fatalf("Order = %+v, want %+v", got.Order, wantOrder)
	}
	wantModels := map[string][]string{"codex": {"gpt-6.3-astra"}, "agy": {"gemini-4-neon", "gemini-4-hydrogen"}}
	if !reflect.DeepEqual(got.Models, wantModels) {
		t.Fatalf("Models = %+v, want %+v", got.Models, wantModels)
	}
	// Per-project [project.models] override decodes and rejects empty lists.
	projModelsToml := `[[project]]
name = "a"
path = "/a"
agents = ["codex", "agy"]
[project.models]
codex = ["gpt-6.3-astra"]
`
	ps, err := Load(write(t, "proj-models.toml", projModelsToml), nil)
	if err != nil || len(ps) != 1 || !reflect.DeepEqual(ps[0].Models, map[string][]string{"codex": {"gpt-6.3-astra"}}) {
		t.Fatalf("Load project.models = %+v, %v", ps, err)
	}
	if _, err := Load(write(t, "proj-empty-models.toml", "[[project]]\nname = \"a\"\npath = \"/a\"\n[project.models]\ncodex = []\n"), nil); err == nil {
		t.Errorf("empty project.models list: expected error")
	}

	for name, content := range map[string]string{
		"unknown key":                     "[selector]\nfoo = 1\n" + project,
		"manager_autocompact in selector": "[selector]\nmanager_autocompact = 200000\n" + project,
		"empty selector.models list":      "[selector.models]\ncodex = []\n" + project,
		"blank model in selector.models":  "[selector.models]\ncodex = [\"  \"]\n" + project,
		"negative max_codex_workers":      "[selector]\nmax_codex_workers = -1\n" + project,
		"negative max_codex_high":         "[selector]\nmax_codex_high = -1\n" + project,
	} {
		if _, err := Selector(write(t, "bad.toml", content)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestProjectChannelsConfig(t *testing.T) {
	valid := `
[[project]]
name = "vitay"
path = "~/PhpstormProjects/vitay"
drafts = "własna skrzynka użytkownika, sposób w zasadach projektu"
check_minutes = 15

[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sources = ["INBOX"]
sender_domains = ["orlen.pl"]
never_accounts = ["ORLEN"]
check = "maile z domeny orlen.pl na koncie Sii"
never = "inne maile, skrzynka ORLEN"

[[project.channel]]
name = "team-slack"
type = "slack"
account = "acme"
keychain_item = "dev-slack-vitay"
sources = ["#alerts", "#ops"]
never_domains = ["spam.example"]
check = "alerts in Slack"
[project.channel.options]
workspace_id = "T12345"
poll_mode = "mentions"

[[project]]
name = "beta"
path = "/beta"

[[project.channel]]
name = "default-mail"
type = "mail"
account = "Work"
`
	ps, err := Load(write(t, "projects.toml", valid), nil)
	if err != nil {
		t.Fatalf("Load valid channels: %v", err)
	}
	if len(ps) != 2 {
		t.Fatalf("len(projects) = %d, want 2", len(ps))
	}
	vitay := ps[0]
	if vitay.Drafts != "własna skrzynka użytkownika, sposób w zasadach projektu" {
		t.Errorf("Drafts = %q", vitay.Drafts)
	}
	if vitay.CheckMinutes == nil || *vitay.CheckMinutes != 15 || vitay.EffectiveCheckMinutes() != 15 {
		t.Errorf("CheckMinutes = %v, Effective = %d", vitay.CheckMinutes, vitay.EffectiveCheckMinutes())
	}
	if len(vitay.Channels) != 2 {
		t.Fatalf("len(vitay.Channels) = %d, want 2", len(vitay.Channels))
	}
	if got := vitay.Channels[0]; got.Name != "orlen-mail" || got.Type != "mail" || got.Account != "Sii" ||
		!reflect.DeepEqual(got.Sources, []string{"INBOX"}) ||
		!reflect.DeepEqual(got.SenderDomains, []string{"orlen.pl"}) ||
		!reflect.DeepEqual(got.NeverAccounts, []string{"ORLEN"}) {
		t.Errorf("channel[0] = %+v", got)
	}
	if got := vitay.Channels[1]; got.Name != "team-slack" || got.Type != "slack" || got.KeychainItem != "dev-slack-vitay" ||
		!reflect.DeepEqual(got.Options, map[string]string{"workspace_id": "T12345", "poll_mode": "mentions"}) {
		t.Errorf("channel[1] = %+v", got)
	}

	beta := ps[1]
	if beta.CheckMinutes != nil || beta.EffectiveCheckMinutes() != DefaultCheckMinutes {
		t.Errorf("beta CheckMinutes = %v, Effective = %d, want %d", beta.CheckMinutes, beta.EffectiveCheckMinutes(), DefaultCheckMinutes)
	}
	if got := beta.Channels[0].EffectiveSources(); !reflect.DeepEqual(got, []string{"INBOX"}) {
		t.Errorf("mail default EffectiveSources = %v, want [INBOX]", got)
	}
}

func TestProjectChannelsValidation(t *testing.T) {
	ghToken := "ghp_0123456789abcde" + "fghij0123456789abcd"
	slackToken := "xoxb-123456" + "7890-abcdef"

	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name:    "check_minutes zero",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\ncheck_minutes = 0\n",
			wantErr: "check_minutes 0 must be at least 1",
		},
		{
			name:    "check_minutes negative",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\ncheck_minutes = -5\n",
			wantErr: "check_minutes -5 must be at least 1",
		},
		{
			name:    "missing channel name",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\ntype = \"fake\"\n",
			wantErr: "channel #1 has no name",
		},
		{
			name:    "duplicate channel name",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"c\"\ntype = \"fake\"\n[[project.channel]]\nname = \"c\"\ntype = \"fake\"\n",
			wantErr: `duplicate channel "c"`,
		},
		{
			name:    "invalid channel name slash",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"a/b\"\ntype = \"fake\"\n",
			wantErr: "invalid name",
		},
		{
			name:    "invalid channel name colon",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"a:b\"\ntype = \"fake\"\n",
			wantErr: "invalid name",
		},
		{
			name:    "missing channel type",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"c\"\n",
			wantErr: "has no type",
		},
		{
			name:    "mail missing account",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"m\"\ntype = \"mail\"\n",
			wantErr: "mail channel requires account",
		},
		{
			name:    "mail account in never_accounts case insensitive",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"m\"\ntype = \"mail\"\naccount = \"orlen\"\nnever_accounts = [\"ORLEN\"]\n",
			wantErr: "listed in never_accounts",
		},
		{
			name:    "unknown channel key typo",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"m\"\ntype = \"mail\"\naccount = \"Sii\"\nnever_account = [\"ORLEN\"]\n",
			wantErr: "unknown [[project.channel]] key",
		},
		{
			name:    "literal token in keychain_item",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"slack\"\nkeychain_item = \"" + slackToken + "\"\n",
			wantErr: "Slack token",
		},
		{
			name:    "literal token in options value",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"slack\"\n[project.channel.options]\nendpoint = \"" + ghToken + "\"\n",
			wantErr: "GitHub token",
		},
		{
			name:    "password key=value in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"slack\"\n[project.channel.options]\npassword = \"mySuperSecretValue123\"\n",
			wantErr: "credential key",
		},
		{
			name:    "short 5-char password in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\n[project.channel.options]\npassword = \"ab12!\"\n",
			wantErr: "credential key",
		},
		{
			name:    "short 1-char token in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\n[project.channel.options]\nbot_token = \"x\"\n",
			wantErr: "credential key",
		},
		{
			name:    "camelCase apiKey in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\n[project.channel.options]\napiKey = \"12345\"\n",
			wantErr: "credential key",
		},
		{
			name:    "camelCase clientSecret in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\n[project.channel.options]\nclientSecret = \"abc\"\n",
			wantErr: "credential key",
		},
		{
			name:    "short db_pass in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\n[project.channel.options]\ndb_pass = \"pw1\"\n",
			wantErr: "credential key",
		},
		{
			name:    "Polish haslo in options",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\n[project.channel.options]\nhaslo = \"12345\"\n",
			wantErr: "credential key",
		},
		{
			name:    "secret in check summary",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"s\"\ntype = \"fake\"\ncheck = \"use " + ghToken + "\"\n",
			wantErr: "GitHub token",
		},
		{
			name:    "at sign in sender_domains",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"m\"\ntype = \"mail\"\naccount = \"Sii\"\nsender_domains = [\"user@orlen.pl\"]\n",
			wantErr: "must be a domain",
		},
		{
			name:    "control character in account",
			toml:    "[[project]]\nname = \"a\"\npath = \"/a\"\n[[project.channel]]\nname = \"m\"\ntype = \"mail\"\naccount = \"Sii\\u001b[2K\"\n",
			wantErr: "disallowed control character",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, "projects.toml", tc.toml), nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
			// Never echo literal secrets in error messages.
			for _, leaked := range []string{ghToken, slackToken, "mySuperSecretValue123", "ab12!", "12345", "pw1"} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("error leaked secret %q: %v", leaked, err)
				}
			}
		})
	}

	// Non-credential option keys containing substrings like "pass" (bypass, compass) remain allowed.
	nonCredToml := `
[[project]]
name = "a"
path = "/a"
[[project.channel]]
name = "s"
type = "fake"
[project.channel.options]
bypass_cache = "true"
compass_mode = "north"
`
	if _, err := Load(write(t, "noncred.toml", nonCredToml), nil); err != nil {
		t.Fatalf("non-credential options unexpectedly rejected: %v", err)
	}
}

func TestBossEffort(t *testing.T) {
	p := write(t, "projects.toml", `
[[project]]
name = "a"
path = "/a"
boss_effort = "high"

[[project]]
name = "b"
path = "/b"
`)
	ps, err := Load(p, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if ps[0].BossEffort != "high" || ps[1].BossEffort != "" {
		t.Fatalf("BossEffort = %q, %q; want high, empty", ps[0].BossEffort, ps[1].BossEffort)
	}
	for _, bad := range []string{"", "ultra", "bogus"} {
		badPath := write(t, "bad-"+bad+".toml", "[[project]]\nname = \"a\"\npath = \"/a\"\nboss_effort = "+`"`+bad+`"`+"\n")
		if _, err := Load(badPath, nil); err == nil || !strings.Contains(err.Error(), "unknown boss_effort") {
			t.Errorf("Load(boss_effort=%q) = %v, want unknown boss_effort", bad, err)
		}
	}
	for name, top := range map[string]string{
		"bad manager_autocompact": `manager_autocompact = "300k"`,
		"bad selector":            `selector = false`,
	} {
		badPath := write(t, name+".toml", top+"\n[[project]]\nname = \"a\"\npath = \"/a\"\n")
		if _, err := Load(badPath, nil); err == nil {
			t.Errorf("Load(%s): expected error", name)
		}
	}
}

func TestManagerAutoStart(t *testing.T) {
	// Missing file -> defaults (enabled=true, claude -> agy)
	got, err := ManagerAutoStart(filepath.Join(t.TempDir(), "none.toml"))
	if err != nil || !got.Enabled || !reflect.DeepEqual(got.Agents, []string{"claude", "agy"}) {
		t.Fatalf("missing file: %+v, %v", got, err)
	}

	// Unset keys -> defaults
	path := write(t, "projects.toml", "[[project]]\nname = 'a'\npath = '/tmp/a'\n")
	got, err = ManagerAutoStart(path)
	if err != nil || !got.Enabled || !reflect.DeepEqual(got.Agents, []string{"claude", "agy"}) {
		t.Fatalf("unset: %+v, %v", got, err)
	}

	// Custom order (including codex for extensibility + deduplication) and opt-out
	path = write(t, "projects.toml", `manager_auto_start = false
manager_auto_start_agents = ["agy", "claude", "codex", "agy"]
[[project]]
name = "a"
path = "/tmp/a"
`)
	got, err = ManagerAutoStart(path)
	if err != nil || got.Enabled || !reflect.DeepEqual(got.Agents, []string{"agy", "claude", "codex"}) {
		t.Fatalf("custom: %+v, %v", got, err)
	}
	// Load also accepts these top-level keys cleanly
	if _, err := Load(path, nil); err != nil {
		t.Fatalf("Load with manager_auto_start keys: %v", err)
	}

	// Empty list rejected
	if _, err := ManagerAutoStart(write(t, "projects.toml", "manager_auto_start_agents = []\n")); err == nil {
		t.Error("empty manager_auto_start_agents accepted")
	}
	// Unknown agent rejected
	if _, err := ManagerAutoStart(write(t, "projects.toml", "manager_auto_start_agents = ['grok']\n")); err == nil {
		t.Error("unknown agent accepted")
	}
	// A list the manager can't start with rejected
	if _, err := ManagerAutoStart(write(t, "projects.toml", "manager_auto_start_agents = ['codex']\n")); err == nil {
		t.Error("codex as the only agent accepted")
	}
	if _, err := ManagerAutoStart(write(t, "projects.toml", "manager_auto_start = false\nmanager_auto_start_agents = ['codex']\n")); err != nil {
		t.Errorf("codex as the only agent with auto-start off: %v", err)
	}
	// Control character rejected
	if _, err := ManagerAutoStart(write(t, "projects.toml", "manager_auto_start_agents = ['claude\\n']\n")); err == nil {
		t.Error("control char accepted")
	}
	// Misplaced below [[project]] rejected in both ManagerAutoStart and Load
	for _, key := range []string{"manager_auto_start = false", "manager_auto_start_agents = ['agy']"} {
		misplaced := write(t, "projects.toml", "[[project]]\nname = 'a'\npath = '/tmp/a'\n"+key+"\n")
		if _, err := ManagerAutoStart(misplaced); err == nil || !strings.Contains(err.Error(), "misplaced") {
			t.Errorf("misplaced %s: ManagerAutoStart = %v", key, err)
		}
		if _, err := Load(misplaced, nil); err == nil || !strings.Contains(err.Error(), "misplaced") {
			t.Errorf("misplaced %s: Load = %v", key, err)
		}
	}
}

func TestBotTodoStartConfig(t *testing.T) {
	// Missing file defaults to off.
	if on, err := LoadBotTodoStartPolicy(filepath.Join(t.TempDir(), "missing.toml")); err != nil || on.Enabled {
		t.Fatalf("missing file: (%v, %v), want (false, nil)", on, err)
	}

	// bot_all and bot_todo do not enable bot_todo_start.
	pDefault := write(t, "projects.toml", `
bot_all = true
[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo = true
`)
	if on, err := LoadBotTodoStartPolicy(pDefault); err != nil || on.Enabled {
		t.Fatalf("default enabled: (%v, %v), want (false, nil)", on, err)
	}
	projects, err := Load(pDefault, nil)
	if err != nil || len(projects) != 1 || projects[0].BotSwitchErr(BotTodoStart) == nil {
		t.Fatalf("default project: %+v, %v", projects, err)
	}

	pValid := write(t, "projects.toml", `
bot_todo_start_enabled = true
[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
`)
	if pol, err := LoadBotTodoStartPolicy(pValid); err != nil || !pol.Enabled || len(pol.Projects) != 1 || pol.Projects[0].BotSwitchErr(BotTodoStart) != nil {
		t.Fatalf("enabled: %+v, %v", pol, err)
	}

	// Project other than dev rejected when bot_todo_start = true.
	pOther := write(t, "projects.toml", `
bot_todo_start_enabled = true
[[project]]
name = "other"
path = "/tmp/other"
bot_todo_start = true
`)
	if _, err := Load(pOther, nil); err == nil || !strings.Contains(err.Error(), `only allowed on project "dev"`) {
		t.Errorf("non-dev bot_todo_start: got %v", err)
	}

	// Misplaced bot_todo_start_enabled under [[project]] or [selector] rejected in both LoadBotTodoStartPolicy and Load.
	for _, body := range []string{
		"[[project]]\nname = 'dev'\npath = '/tmp/dev'\nbot_todo_start_enabled = true\n",
		"[selector]\nbot_todo_start_enabled = true\n",
	} {
		pm := write(t, "projects.toml", body)
		if _, err := LoadBotTodoStartPolicy(pm); err == nil || !strings.Contains(err.Error(), "misplaced") {
			t.Errorf("misplaced LoadBotTodoStartPolicy(%q): %v", body, err)
		}
		if _, err := Load(pm, nil); err == nil || !strings.Contains(err.Error(), "misplaced") {
			t.Errorf("misplaced Load(%q): %v", body, err)
		}
	}

	// Finding 3: case-colliding project names refused when either uses bot_todo or bot_todo_start (even with OpenBot off).
	for _, cfgBody := range []string{
		`bot_todo_start_enabled = true
[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
[[project]]
name = "DEV"
path = "/tmp/DEV"
`,
		`[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo = true
[[project]]
name = "DEV"
path = "/tmp/DEV"
`,
		"[[project]]\nname = 'dev'\npath = '/tmp/dev'\nbot_todo_done = true\n[[project]]\nname = 'DEV'\npath = '/tmp/DEV'\n",
		"[[project]]\nname = 'dev'\npath = '/tmp/dev'\nbot_todo_history = true\n[[project]]\nname = 'DEV'\npath = '/tmp/DEV'\n",
	} {
		pc := write(t, "projects.toml", cfgBody)
		if _, err := Load(pc, nil); err == nil || !strings.Contains(err.Error(), `differ only by case`) {
			t.Errorf("case collision accepted in Load:\n%s\nerr=%v", cfgBody, err)
		}
		if _, err := LoadBotTodoStartPolicy(pc); err == nil || !strings.Contains(err.Error(), `differ only by case`) {
			t.Errorf("case collision accepted in LoadBotTodoStartPolicy:\n%s\nerr=%v", cfgBody, err)
		}
	}
}
