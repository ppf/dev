package cmd

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

func TestManagerProfileInputs(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", dir)
	home, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{".profile", " /tmp/profile", "   "} {
		if err := checkManagerShellPolicyAt(bad, dir); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("home %q: %v", bad, err)
		}
	}
	unreachable := errors.New("unreachable")
	for _, shell := range []string{"offline", "", "sh"} {
		c := tmux.NewFake(func([]string) (string, error) {
			if shell == "offline" {
				return "", unreachable
			}
			return shell + "\nHOME=" + dir + "\n", nil
		})
		err := checkManagerHooks(c, dir, home)
		if shell == "offline" && !errors.Is(err, unreachable) || shell != "offline" && (err == nil || !strings.Contains(err.Error(), "launch shell")) {
			t.Errorf("shell %q: %v", shell, err)
		}
	}
}

const fixtureStartHook = `{"eventName":"sessionStart","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex idle","matcher":"^(startup|resume|clear|compact)$","additionalContextLimit":16000}`
const fixtureTurnHooks = `,{"eventName":"stop","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex idle"},{"eventName":"userPromptSubmit","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex working"}`

func TestManagerHookCoverage(t *testing.T) {
	dir := t.TempDir()
	const start, rest = fixtureStartHook, fixtureTurnHooks
	stop, submit, _ := strings.Cut(rest, "},")
	stop += "}"
	submit = "," + submit
	extra := func(event, state string) string {
		return start + rest + `,{"eventName":"` + event + `","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex ` + state + `"}`
	}
	for _, tc := range []struct {
		name, hooks string
		ok          bool
	}{
		{"complete", start + rest, true},
		{"post tool", extra("postToolUse", "working"), false},
		{"permission", extra("permissionRequest", "waiting"), false},
		{"interrupt", extra("interrupt", "idle"), false},
		{"session end", extra("sessionEnd", "clear"), false},
		{"unknown status", start + rest + `,{"eventName":"interrupt"}`, false},
		{"disabled extra", start + rest + `,{"eventName":"interrupt","enabled":false}`, true},
		{"no compact", strings.Replace(start, "|compact", "", 1) + rest, false},
		{"duplicate", start + "," + start + rest, false},
		{"overlap", start + "," + strings.Replace(start, "^(startup|resume|clear|compact)$", "compact", 1) + rest, false},
		{"split", strings.Replace(start, "|compact", "", 1) + "," + strings.Replace(start, "^(startup|resume|clear|compact)$", "compact", 1) + rest, false},
		{"async", strings.Replace(start, "false", "true", 1) + rest, false},
		{"stale", strings.Replace(start, "trusted", "modified", 1) + rest, false},
		{"disabled", strings.Replace(start, "true", "false", 1) + rest, false},
		{"home path", strings.Replace(start, "dev state", "${HOME}/go/bin/dev state", 1) + rest, false},
		{"missing limit", strings.Replace(start, `,"additionalContextLimit":16000`, "", 1) + rest, false},
		{"wrong command", strings.Replace(start, "dev state", "echo dev state", 1) + rest, false},
		{"limited", strings.Replace(start, "16000", "2500", 1) + rest, false},
		{"unbounded", strings.Replace(start, "16000", "0", 1) + rest, false},
		{"missing stop", start + submit, false},
		{"missing submit", start + stop, false},
		{"duplicate stop", start + rest + stop, false},
		{"duplicate submit", start + rest + submit, false},
		{"wrong prompt", start + strings.Replace(rest, "working", "idle", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks := strings.ReplaceAll(tc.hooks, `{"eventName"`, `{"source":"user","sourcePath":"/manager/hooks.json","eventName"`)
			if err := checkManagerHookList([]byte(`{"data":[{"cwd":"`+dir+`","hooks":[`+hooks+`]}]}`), dir, "/manager"); (err == nil) != tc.ok {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestManagerFilteredShell(t *testing.T) {
	for _, marker := range []string{"manager", "1", "nonce:123:%1:/tmp/fictional,1,0"} {
		for _, missing := range []string{"DEV_AGENT", "TMUX", "TMUX_PANE"} {
			t.Run(missing, func(t *testing.T) {
				t.Setenv("DEV_CODEX_MANAGER", marker)
				t.Setenv("DEV_AGENT", "codex")
				t.Setenv("TMUX", "/tmp/fictional,1,0")
				t.Setenv("TMUX_PANE", "%1")
				t.Setenv(missing, "")
				for _, route := range []string{"agent prompt", "agent message", "agent reply", "agent send-keys", "agent start", "agent close", "boss", "memory set", "todo answer", "todo start", "call"} {
					root := newRootCmd()
					cmd, _, err := root.Find(strings.Fields(route))
					if err != nil || cmd.CommandPath() != "dev "+route {
						t.Fatalf("%s: %v", route, err)
					}
					if err := root.PersistentPreRunE(cmd, nil); err == nil || !strings.Contains(err.Error(), missing) {
						t.Errorf("%s reached dispatch without %s: %v", route, missing, err)
					}
				}
			})
		}
	}
}

func TestUnknownManagerCommand(t *testing.T) {
	root := newRootCmd()
	root.SetArgs([]string{"manager", "nonexistent"})
	if err := root.Execute(); err == nil {
		t.Fatal("unknown manager command succeeded")
	}
}

func TestManagerShellIdentity(t *testing.T) {
	keys := []string{"DEV_AGENT", "DEV_CODEX_MANAGER", "TMUX", "TMUX_PANE", "CODEX_HOME", "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "PATH"}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			var kept []string
			for _, k := range keys {
				if k != key {
					kept = append(kept, k)
				}
			}
			if err := (managerShellPolicy{IncludeOnly: kept}).check("fixture"); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("missing %s: %v", key, err)
			}
		})
	}
	for _, key := range []string{"CODEX_HOME", "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "PATH", "DEV_CODEX_MANAGER"} {
		for _, p := range []managerShellPolicy{{Set: map[string]string{key: "other"}}, {Exclude: []string{key}}} {
			if p.check("fixture") == nil {
				t.Errorf("accepted %+v", p)
			}
		}
	}
	for _, p := range []managerShellPolicy{
		{Inherit: "core"}, {Inherit: "none"}, {Exclude: []string{"TMUX*"}}, {Set: map[string]string{"TMUX_PANE": "%2"}}, {Set: map[string]string{"TMUX": "/tmp/fictional,1,0"}}, {IncludeOnly: []string{"PATH"}},
	} {
		if p.check("fixture") == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}
