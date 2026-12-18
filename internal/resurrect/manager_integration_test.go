//go:build integration

package resurrect

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestCodexManagerRestart(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(home, "fixture dev")
	build := exec.Command("go", "build", "-ldflags=-X=github.com/ppf/dev/internal/notify.underTest=1", "-o", dev, "../..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build dev: %v %s", err, out)
	}
	t.Setenv("DEV_TEST_BINARY", dev)
	t.Setenv("DEV_PROOF", "1")
	cfg := filepath.Join(home, "config")
	dir := filepath.Join(cfg, "dev", "manager")
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	provider, prepErr := managerhome.Prepare()
	if prepErr != nil {
		t.Fatal(prepErr)
	}
	const thread = "019b237a-1111-7777-8222-333333333333"
	file := filepath.Join(provider, "sessions", "rollout-2026-12-15-"+thread+".jsonl")
	meta := func(id, cwd string) {
		writeFile(t, file, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", id, cwd))
	}
	meta(thread, dir)
	for k, v := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": cfg, "XDG_STATE_HOME": filepath.Join(home, "state"), "XDG_CACHE_HOME": filepath.Join(home, "cache"), "CODEX_HOME": provider, "TMUX": "", "TMUX_PANE": "", "DEV_MANAGER_AUTO_START": "0", "DEV_NO_SERVE": "1"} {
		t.Setenv(k, v)
	}
	writeFile(t, filepath.Join(dir, "CLAUDE.md"), "local-end")
	writeFile(t, filepath.Join(cfg, "dev/projects.toml"), "")
	for _, scope := range []string{"manager", "_global"} {
		writeFile(t, filepath.Join(cfg, "dev/memory", scope, "MEMORY.md"), scope+"-index")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	shell := filepath.Join(home, "bash")
	writeFile(t, shell, `#!/bin/sh
case "$*" in *--previews*|*sidebar*) exec /bin/sleep 120 ;; esac
export PATH="$HOME:/usr/bin:/bin"
if [ "$1" = -l ]; then exec /bin/sh -c "$4"; fi
exec /bin/bash --noprofile --norc "$@"
`)
	check(os.Chmod(shell, 0700))
	bin, err := exec.LookPath("tmux")
	check(err)
	check(os.Symlink(bin, filepath.Join(home, "tmux")))
	writeFile(t, filepath.Join(home, "dev"), `#!/bin/sh
echo old > "$HOME/path-dev"
exit 0
`)
	check(os.Chmod(filepath.Join(home, "dev"), 0700))
	writeFile(t, filepath.Join(home, "codex"), `#!/bin/sh
if [ "$1" = app-server ]; then
  printf '%s\n' "$PWD" "$CODEX_HOME" > "$HOME/profile-check"
  read -r init
  printf '{"id":1,"result":{"codexHome":"%s"}}\n' "$CODEX_HOME"
  read -r initialized
  read -r hooks
  printf '{"id":2,"result":{"data":[{"cwd":"%s","hooks":%s}]}}\n' "$PWD" "$(cat "$CODEX_HOME/inventory")"
  read -r policy || exit
  printf '{"id":3,"result":{"config":{"cli_auth_credentials_store":"keyring","shell_environment_policy":{}},"layers":[{"name":{"type":"user","file":"%s/config.toml"},"config":{"cli_auth_credentials_store":"keyring"}}]}}\n' "$CODEX_HOME"
  read -r account || exit
  echo '{"id":4,"result":{"account":{"type":"chatgpt"}}}'
  exit
fi
if [ "$1" = debug ]; then echo '{"models":[{"slug":"gpt-6.3-astra"}]}'; exit; fi
if [ -f "$CODEX_HOME/auth.json" ]; then
  url=$(sed -n 's/^openai_base_url = "\(.*\)"$/\1/p' "$CODEX_HOME/config.toml")
  curl -s --noproxy '*' -H 'Content-Type: application/json' -d "@$(dirname "$0")/tools" "$url/responses"
  exec /bin/sleep 60
fi
tmux display-message -p -t "$TMUX_PANE" '#{@dev_herd}/#{@dev_boss_agent}/#{@dev_boss_pane}' > "$HOME/owner"
printf '%s\n' "$PWD" "$CODEX_HOME" "$@" > "$HOME/argv.tmp"
mv "$HOME/argv.tmp" "$HOME/argv"
exec /bin/sleep 120
`)
	check(os.Chmod(filepath.Join(home, "codex"), 0700))
	lister := exec.Command(dev, "manager", "mcp", "--tools-only")
	lister.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	offered, err := lister.Output()
	check(err)
	var served struct {
		Result struct{ Tools json.RawMessage }
	}
	check(json.Unmarshal(offered, &served))
	tools := filepath.Join(home, "tools")
	toolRequest := func(extra string) string {
		return fmt.Sprintf(`{"model":%q,"tools":[{"name":"mcp__dev_manager","tools":%s}%s]}`, herd.CodexManagerModel, served.Result.Tools, extra)
	}
	writeFile(t, tools, toolRequest(""))
	inventory := filepath.Join(provider, "inventory")
	const hooks = `[
	{"eventName":"sessionStart","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex idle","matcher":"^(startup|resume|clear|compact)$","additionalContextLimit":16000},
	{"eventName":"stop","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex idle"},
	{"eventName":"userPromptSubmit","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex working"}]`
	trusted := strings.ReplaceAll(strings.ReplaceAll(hooks, "\n", ""), `{"eventName"`, fmt.Sprintf(`{"source":"user","sourcePath":%q,"eventName"`, filepath.Join(provider, "hooks.json")))
	writeFile(t, inventory, trusted)
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	conf := filepath.Join(home, "tmux.conf")
	writeFile(t, conf, "set -g @resurrect-dir "+home+"/resurrect\nset -g default-shell "+shell+"\nset -g @dev_notify off\n")
	c := tmux.NewIsolated(fmt.Sprintf("restore-%d-%d", os.Getpid(), time.Now().UnixNano()), conf, "CODEX_HOME="+provider)
	t.Cleanup(func() { _, _ = c.Run("kill-server") })
	run := func(args ...string) string {
		t.Helper()
		out, err := c.Run(args...)
		check(err)
		return strings.TrimSpace(out)
	}
	waitShells := func() {
		for deadline := time.Now().Add(3 * time.Second); ; {
			if run("list-panes", "-t", "=manager:", "-F", "#{pane_current_command}") == "bash\nbash\nbash" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("shells did not start")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	layout := func() string {
		pane := run("new-session", "-d", "-x", "180", "-s", "manager", "-c", dir, "-PF", "#{pane_id}")
		run("split-window", "-dt", pane, "-c", dir)
		run("split-window", "-dhb", "-t", pane, "-c", dir)
		waitShells()
		return pane
	}
	pane := layout()
	run("set", "-t", "=manager:", herd.OptHerd, "1",
		";", "set", "-t", "=manager:", herd.OptAgent, "codex",
		";", "set", "-t", "=manager:", "@project", "manager",
		";", "set", "-t", "=manager:", "@sidebar_pane", run("display", "-p", "-t", "=manager:0.0", "#{pane_id}"),
		";", "set", "-p", "-t", pane, herd.OptPane, "coordinator",
		";", "set", "-p", "-t", pane, inbox.OptCodexHome, provider,
		";", "set", "-p", "-t", "=manager:0.2", herd.OptPane, "previews")
	input := []byte(fmt.Sprintf(`{"hook_event_name":"SessionStart","source":"resume","session_id":%q,"transcript_path":%q}`, thread, file))
	ok, err := inbox.CodexHook(c, pane, agent.Idle, input)
	check(err)
	if !ok {
		t.Fatal("missing coordinator")
	}
	list, err := todo.ForPane(c, pane)
	check(err)
	_, err = list.Add(todo.Item{Text: "restart-item"}, time.Now())
	check(err)
	_, err = list.AddNote(todo.Note{Kind: todo.NoteDecided, Text: "restart-note"}, time.Now())
	check(err)
	socket, err := inbox.Socket(c)
	check(err)
	messages, err := inbox.OpenMessages(socket)
	check(err)
	msg, err := messages.Post("boss-example", herd.Manager, "restart-question", false, time.Now())
	check(err)
	_, err = messages.Reply("boss-example", msg.ID, "restart-detail", false, time.Now(), nil)
	check(err)
	last := filepath.Join(home, "last")
	stubHelper(t, func(string) (string, error) { return last, nil })
	save := func(name string) string {
		path := filepath.Join(home, name)
		writeFile(t, path, name)
		check(Save(c, path))
		return readFile(t, path+".dev")
	}
	saved := save("first")
	check(os.Symlink("first", last))
	run("kill-server")
	// kill-server returns while the old server still shuts down, and that server refuses a new client.
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := c.Run("has-session"); tmux.IsNoServer(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old server did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	run("new-session", "-d", "-s", "boot")
	check(PreRestore(c))
	pane = layout()
	check(restore(c, fixturePreflight))
	for _, name := range []string{"second", "third"} {
		if got := save(name); got != saved {
			t.Fatalf("before hook: %q, want %q", got, saved)
		}
	}
	path := filepath.Join(home, "argv")
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(path); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	args := readFile(t, path)
	if _, err := os.Stat(filepath.Join(home, "path-dev")); !os.IsNotExist(err) {
		t.Fatal("restore ran dev from PATH")
	}
	if got := readFile(t, filepath.Join(home, "profile-check")); got != dir+"\n"+provider+"\n" {
		t.Fatalf("profile checked in wrong directory or home: %q", got)
	}
	if owner := readFile(t, filepath.Join(home, "owner")); owner != "1/codex/coordinator\n" {
		t.Fatalf("owner at launch %q", owner)
	}
	if !strings.HasPrefix(args, dir+"\n"+provider+"\nresume\n"+thread+"\n--sandbox\nread-only\n--disable\nshell_tool\n") || !strings.Contains(args, "mcp_servers.dev_manager=") || !strings.Contains(args, "You are the manager") || strings.Contains(args, "dev-boss") {
		t.Errorf("launch %.240q", args)
	}
	if got := run("list-panes", "-t", "=manager:", "-F", "#{@dev_herd}/#{@dev_boss_agent}/#{@dev_boss_pane}"); got != "1/codex/\n1/codex/coordinator\n1/codex/previews" {
		t.Fatal(got)
	}
	ok, err = inbox.CodexHook(c, pane, agent.Idle, input)
	check(err)
	if !ok {
		t.Fatal("lost coordinator")
	}
	out, _, err := inbox.BossHookWithRules(c, pane, agent.Codex, herd.CodexManagerPrompt, input, func(todo.Store) string { return "" })
	check(err)
	var reply struct {
		HookSpecificOutput struct{ AdditionalContext string }
	}
	check(json.Unmarshal([]byte(out), &reply))
	// Item #1065: CodexManagerPrompt stays in -c developer_instructions and is omitted from resume snapshots.
	if strings.Contains(reply.HookSpecificOutput.AdditionalContext, herd.CodexManagerPrompt) {
		t.Errorf("resume snapshot should omit CodexManagerPrompt already kept in developer_instructions")
	}
	for _, part := range []string{"local-end", "manager-index", "_global-index", "restart-item", "restart-note", "restart-question", "restart-detail"} {
		if strings.Count(reply.HookSpecificOutput.AdditionalContext, part) != 1 {
			t.Errorf("missing or duplicate %.40q", part)
		}
	}
	w := managerwake.Waker{
		Enabled: true, Dir: filepath.Join(home, "wake"), Agents: []string{agent.Claude},
		IsRunning: func() (bool, error) {
			_, err := c.Run("has-session", "-t", "=manager:")
			return err == nil, nil
		},
		Start: func(context.Context, string, string) error {
			layout()
			run("set", "-t", "=manager:", herd.OptHerd, "1")
			return nil
		},
	}
	result, err := w.Wake(t.Context(), true)
	check(err)
	if result.Outcome != managerwake.OutcomeAlreadyRunning {
		t.Fatal(result)
	}
	identity := func() string {
		return run("list-panes", "-t", "=manager:", "-F", "#{session_id}/#{pane_id}/#{pane_pid}/#{@dev_herd}/#{@project}/#{@dev_boss_agent}/#{@dev_boss_pane}")
	}
	for _, test := range []string{"foreign-id", "foreign-dir", "missing", "replacement", "pane", "claimed", "public", "preflight", "bad-profile", "extra-tool", "no-home", "wake"} {
		t.Run(test, func(t *testing.T) {
			run("kill-session", "-t", "=manager")
			check(PreRestore(c))
			meta(thread, dir)
			original := layout()
			switch test {
			case "foreign-id":
				meta("foreign", dir)
			case "foreign-dir":
				meta(thread, home)
			case "missing":
				check(os.Remove(file))
			case "bad-profile":
				writeFile(t, inventory, "[]")
				defer writeFile(t, inventory, trusted)
			case "extra-tool":
				writeFile(t, tools, toolRequest(`,{"name":"apply_patch"}`))
				defer writeFile(t, tools, toolRequest(""))
			case "preflight":
				run("set-environment", "-g", "CODEX_HOME", home+"/other")
				defer run("set-environment", "-g", "CODEX_HOME", provider)
			}
			before := identity()
			run("set", "-gu", "@dev_resurrect_warnings")
			preflight := func(c *tmux.Client, dir, home string) error {
				if err := fixturePreflight(c, dir, home); err != nil {
					return err
				}
				if want := map[string]string{"bad-profile": "SessionStart", "extra-tool": "doesn't allow: apply_patch;"}[test]; want != "" {
					probe := exec.Command(dev, "manager", "check-profile")
					probe.Dir = dir
					out, err := probe.CombinedOutput()
					if err == nil || !strings.Contains(string(out), want) {
						t.Fatalf("invalid restore profile: %v %s", err, out)
					}
					return err
				}
				if test == "claimed" {
					run("set", "-t", "=manager:", herd.OptHerd, "1")
					before = identity()
				}
				if test == "pane" {
					run("split-window", "-dt", original, "-c", dir)
					run("kill-pane", "-t", original)
					waitShells()
					before = identity()
				}
				if test == "wake" || test == "replacement" {
					run("kill-session", "-t", "=manager")
					if test == "wake" {
						result, err := w.Wake(t.Context(), true)
						if err != nil || result.Outcome != managerwake.OutcomeStarted {
							t.Fatal(result, err)
						}
					} else {
						layout()
					}
					before = identity()
				}
				return nil
			}
			var err error
			if test == "no-home" {
				empty := ""
				b := bossEntry{Session: herd.Manager, Agent: agent.Codex, Coordinator: "0.1", Previews: "0.2", CodexHome: &empty, CodexPath: dir}
				err = restoreManager(c, []bossEntry{b}, nil, agent.Start{}, "bash", func(*tmux.Client, string, string) error {
					t.Fatal("checked missing home after pane lookup")
					return nil
				})
				if err == nil || before != identity() || !strings.Contains(err.Error(), "inconsistent manager snapshot") {
					t.Fatalf("missing home: %v", err)
				}
				return
			}
			if test == "public" {
				err = Restore(c)
			} else {
				err = restore(c, preflight)
			}
			after := identity()
			if err == nil || before != after || !strings.Contains(run("show", "-gqv", "@dev_resurrect_warnings"), "manager:") {
				t.Errorf("refusal %v, %q -> %q", err, before, after)
			}
		})
	}
}

func fixturePreflight(c *tmux.Client, dir, home string) error {
	env, err := c.Run("show-environment", "-g", "CODEX_HOME")
	if err != nil || strings.TrimSpace(env) != "CODEX_HOME="+home || dir != filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev", "manager") {
		return fmt.Errorf("unexpected provider home or directory")
	}
	return nil
}
