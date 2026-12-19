//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestCodexManagerStartup(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "config")
	for k, v := range map[string]string{
		"HOME": home, "CODEX_HOME": home, "XDG_CONFIG_HOME": cfg,
		"XDG_STATE_HOME": filepath.Join(home, "state"), "XDG_CACHE_HOME": filepath.Join(home, "cache"),
		"TMUX": "", "TMUX_PANE": "", "DEV_NO_SERVE": "1", "DEV_MANAGER_AUTO_START": "0", "DEV_PROOF": "1",
	} {
		t.Setenv(k, v)
	}
	dir := filepath.Join(cfg, "dev", "manager")
	writeTestFile(t, filepath.Join(cfg, "dev", "projects.toml"), "")
	local := strings.Repeat("fictional manager rule\n", 600) + "LOCAL-RULE-END"
	writeTestFile(t, filepath.Join(dir, "CLAUDE.md"), local)
	indexes := map[string]string{}
	for _, scope := range []string{"manager", "_global", "privateproject"} {
		var index strings.Builder
		for i := 1; i <= 40; i++ {
			fmt.Fprintf(&index, "- [%s_%02d](topic_%02d.md) — %s\n", scope, i, i, strings.Repeat(" example", 10))
		}
		indexes[scope] = index.String()
		writeTestFile(t, filepath.Join(cfg, "dev", "memory", scope, "MEMORY.md"), index.String())
	}
	// The test executable isn't dev. Keep its previews pane inert and skip login files.
	shell := filepath.Join(home, "fake", "sh")
	writeTestFile(t, shell, `#!/bin/sh
case "$*" in *--previews*) exec /bin/sleep 120 ;; esac
export PATH="$HOME:/usr/bin:/bin"
export CODEX_HOME="$HOME/decoy"
exec /bin/sh -c "$4"
`)
	if err := os.Chmod(shell, 0o700); err != nil {
		t.Fatal(err)
	}
	// Give the hook only the fake process tree, never the host's process list.
	ps := filepath.Join(home, "ps")
	writeTestFile(t, ps, `#!/bin/sh
if test -f "$HOME/deny-ps"; then exit 1; fi
echo "$PPID $STUB_PID dev"
echo "$STUB_PID 1 codex"
`)
	if err := os.Chmod(ps, 0o700); err != nil {
		t.Fatal(err)
	}
	if cmdTestGoModCache == "" {
		t.Fatal("verified GOMODCACHE unavailable before HOME isolation")
	}
	if cmdTestGoModCache == home || strings.HasPrefix(cmdTestGoModCache, home+string(filepath.Separator)) {
		t.Fatalf("GOMODCACHE %q must stay outside disposable HOME %q", cmdTestGoModCache, home)
	}
	buildEnv := append(os.Environ(), "GOMODCACHE="+cmdTestGoModCache)
	if cmdTestGoCache != "" && cmdTestGoCache != home && !strings.HasPrefix(cmdTestGoCache, home+string(filepath.Separator)) {
		buildEnv = append(buildEnv, "GOCACHE="+cmdTestGoCache)
	}
	buildBin := func(out, target string) {
		t.Helper()
		b := exec.Command("go", "build", "-ldflags=-X=github.com/ppf/dev/internal/notify.underTest=1", "-o", out, target)
		b.Env = buildEnv
		if raw, err := b.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, raw)
		}
	}
	buildBin(filepath.Join(home, "codex"), "testdata/manager_codex.go")
	buildBin(filepath.Join(home, "dev"), "..")
	if _, err := os.Stat(filepath.Join(home, "go")); !os.IsNotExist(err) {
		t.Fatalf("child go build must not populate disposable HOME/go (stat err=%v)", err)
	}
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, filepath.Join(home, "tmux")); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(home, "tmux.conf")
	writeTestFile(t, conf, "set -g @resurrect-dir "+home+"/resurrect\nset -g @sidebar_hidden 1\nset -g base-index 1\nset -g default-shell "+shell+"\nset -g @dev_notify off\n")
	c := tmux.NewIsolated(fmt.Sprintf("manager998-%d-%d", os.Getpid(), time.Now().UnixNano()), conf)
	t.Cleanup(func() { c.Run("kill-server") })
	cmd := newHerdCmd()
	start := func() error { return openManagerBackground(cmd, c, agent.Codex, agent.Start{}, 8*time.Second, false) }
	if err := start(); err == nil || !strings.Contains(err.Error(), "prepare-profile") {
		t.Fatalf("unprepared: %v", err)
	}
	profile, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "SessionStart") {
		t.Fatalf("missing hooks: %v", err)
	}
	writeTestFile(t, filepath.Join(home, "inventory"), "["+fixtureStartHook+fixtureTurnHooks+"]")
	tools := filepath.Join(home, "tools")
	writeTestFile(t, tools, fixtureToolRequest("", ""))
	for _, problem := range []string{"locked", "unavailable", "signed out", "file"} {
		t.Run(problem, func(t *testing.T) {
			path := filepath.Join(home, "account")
			writeTestFile(t, path, problem)
			defer writeTestFile(t, path, "")
			if err := start(); err == nil || !strings.Contains(err.Error(), "keyring") || problem != "file" && !strings.Contains(err.Error(), tmux.ShellJoin("codex", "login", "-c", `cli_auth_credentials_store="keyring"`)) {
				t.Fatalf("sign-in: %v", err)
			}
		})
	}
	for _, method := range []string{"hooks/list", "config/read"} {
		t.Run(method, func(t *testing.T) {
			path := filepath.Join(home, "refuse")
			writeTestFile(t, path, method)
			defer writeTestFile(t, path, "")
			if err := start(); err == nil || !strings.Contains(err.Error(), method) || !strings.Contains(err.Error(), "codex --version") {
				t.Errorf("refusal: %v", err)
			}
		})
	}
	for _, source := range []string{"system", "project", "untrusted", "modified"} {
		t.Run(source, func(t *testing.T) {
			path := filepath.Join(home, "inventory")
			hooks := fixtureStartHook + fixtureTurnHooks
			defer writeTestFile(t, path, "["+hooks+"]")
			if source == "system" || source == "project" {
				hooks += `,{"source":"` + source + `","eventName":"stop","enabled":true}`
			} else {
				hooks = strings.Replace(hooks, "trusted", source, 1)
			}
			writeTestFile(t, path, "["+hooks+"]")
			if err := start(); err == nil || !strings.Contains(err.Error(), "/hooks") {
				t.Fatalf("inventory: %v", err)
			}
		})
	}
	t.Run("effective allowlist", func(t *testing.T) {
		policy := filepath.Join(home, "policy")
		writeTestFile(t, policy, `{"include_only":["PATH"]}`)
		if err := start(); err == nil || !strings.Contains(err.Error(), "include_only drops DEV_AGENT") {
			t.Fatalf("effective policy: %v", err)
		}
		writeTestFile(t, policy, `{"experimental_use_profile":true}`)
		if _, _, err := prepareManager(cmd, c, agent.Codex); err == nil || !strings.Contains(err.Error(), "experimental_use_profile") {
			t.Errorf("profile scripts: %v", err)
		}
		writeTestFile(t, policy, `{"inherit":null,"ignore_default_excludes":null,"exclude":null,"set":null,"include_only":null,"filters":null,"experimental_use_profile":null}`)
	})
	t.Run("extra tool", func(t *testing.T) {
		writeTestFile(t, tools, fixtureToolRequest(`,{"type":"namespace","name":"image_gen","tools":[{"name":"imagegen"}]}`, ""))
		defer writeTestFile(t, tools, fixtureToolRequest("", ""))
		if err := start(); err == nil || !strings.Contains(err.Error(), "doesn't allow: image_gen.imagegen;") {
			t.Fatalf("extra tool: %v", err)
		}
		if _, err := c.Run("has-session", "-t", "=manager"); err == nil {
			t.Error("manager session opened")
		}
		if _, err := os.Stat(filepath.Join(home, "argv")); !os.IsNotExist(err) {
			t.Error("Codex ran")
		}
	})
	t.Run("removed startup hook before exec", func(t *testing.T) {
		_, verified, err := prepareManager(cmd, c, agent.Codex)
		if err != nil {
			t.Fatal(err)
		}
		inventory := filepath.Join(home, "inventory")
		writeTestFile(t, inventory, "["+fixtureTurnHooks[1:]+"]")
		defer writeTestFile(t, inventory, "["+fixtureStartHook+fixtureTurnHooks+"]")
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		checked := false
		capture := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "has-session":
				return "", fmt.Errorf("missing session")
			case "start-server":
				return shell, nil
			case "new-session":
				i := slices.Index(args, shell)
				j := slices.Index(args, ";")
				if i < 0 || j <= i {
					t.Fatal("missing launch command")
				}
				if !strings.Contains(args[j-1], exe) {
					t.Error("launch uses PATH instead of running dev")
				}
				launch := exec.Command(shell, args[i+1:j]...)
				if out, err := launch.CombinedOutput(); err == nil || !strings.Contains(string(out), "SessionStart") {
					t.Fatalf("changed inventory: %v %.200s", err, out)
				}
				checked = true
				return "", fmt.Errorf("fixture launch refused")
			}
			return "", nil
		})
		_, _, _ = herd.OpenManagerBackgroundWithCodexHome(capture, dir, agent.Codex, verified, agent.Start{})
		if !checked {
			t.Fatal("did not check launch")
		}
		for _, name := range []string{"argv", "launch"} {
			if _, err := os.Stat(filepath.Join(home, name)); !os.IsNotExist(err) {
				t.Fatalf("Codex ran after hook removal: %s", name)
			}
		}
	})
	if err := openManagerBackground(cmd, c, agent.Codex, agent.Start{}, time.Second, false); err == nil || !strings.Contains(err.Error(), "fixture waiting") {
		t.Fatalf("unready screen: %v", err)
	}
	if _, err := c.Run("send-keys", "-t", "=manager:", "ready", "Enter"); err != nil {
		t.Fatal(err)
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	a, err := control.Resolve(c, herd.Manager)
	if err != nil || a.State != agent.Idle || a.Model != "" || a.Effort != "" {
		t.Fatalf("coordinator %+v %v", a, err)
	}
	if got, err := os.ReadFile(filepath.Join(home, "profile")); err != nil || string(got) != profile {
		t.Fatalf("launch home %q: %v", got, err)
	}
	t.Setenv("CODEX_HOME", profile)
	raw, err := os.ReadFile(filepath.Join(home, "argv"))
	if err != nil {
		t.Fatal(err)
	}
	models := managerhome.ModelsPath(profile)
	if got, err := os.ReadFile(models); err != nil || !strings.Contains(string(got), `"apply_patch_tool_type":null`) || !strings.Contains(string(raw), `model_catalog_json="`+models+`"`) {
		t.Errorf("model catalogue %v %.200s", err, got)
	}
	checked, err := os.ReadFile(filepath.Join(home, "checked"))
	if err != nil {
		t.Fatal(err)
	}
	for want := range strings.SplitSeq(string(raw), "\n") {
		if strings.HasPrefix(want, "developer_instructions=") {
			break
		}
		if !strings.HasPrefix(want, "model_catalog_json=") && !strings.HasPrefix(want, "mcp_servers.dev_manager=") && !strings.Contains(string(checked), want+"\n") {
			t.Errorf("the start check ran without %q", want)
		}
	}
	args, settings, ok := strings.Cut(string(raw), "developer_instructions=")
	if !ok || !strings.Contains(args, "read-only") || strings.Contains(args, "dev-boss") || strings.Contains(args, "dev_memory") || strings.Contains(args, "opus") || strings.Contains(args, "model_reasoning_effort") {
		t.Fatalf("manager args %q", args)
	}
	if strings.Count(args, "shell_environment_policy.") != 2 || strings.Contains(args, "shell_environment_policy.inherit") ||
		!strings.Contains(args, "-c\nshell_environment_policy.set.DEV_AGENT=codex\n") ||
		!strings.Contains(args, "-c\nshell_environment_policy.set.DEV_CODEX_MANAGER=manager\n") {
		t.Fatal("expected only the fixed agent and manager markers in the manager shell policy")
	}
	var rules struct {
		Text string `toml:"developer_instructions"`
	}
	if _, err := toml.Decode("developer_instructions="+settings, &rules); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"You are the manager", "You run on Codex", "dev_manager", "hand_on:", "Your own memory scope in dev memory is manager"} {
		if !strings.Contains(rules.Text, part) {
			t.Errorf("missing %q", part)
		}
	}
	for _, part := range []string{"--go", "--command", "--screenshot", "--chat", "relay with AskUserQuestion", "send-keys", "dev memory set"} {
		if strings.Contains(rules.Text, part) {
			t.Errorf("unexpected %q", part)
		}
	}
	s, err := todo.ForPane(c, a.Pane)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "fictional open item"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote(todo.Note{Kind: todo.NoteDecided, Text: "fictional note"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		t.Fatal(err)
	}
	path, err := inbox.LastSessionPath(socket, "boss-example")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, "# boss-example\nfictional summary")
	if _, err := c.Run("send-keys", "-t", a.Pane, "startup", "Enter"); err != nil {
		t.Fatal(err)
	}
	var out []byte
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		out, err = os.ReadFile(filepath.Join(home, "context"))
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if err != nil {
		screen, _ := c.Run("capture-pane", "-p", "-t", a.Pane)
		t.Fatalf("%v %s", err, screen)
	}
	var hook struct {
		HookSpecificOutput struct{ AdditionalContext string }
	}
	if err := json.Unmarshal(out, &hook); err != nil {
		t.Fatalf("%v %.400s", err, out)
	}
	ctx := hook.HookSpecificOutput.AdditionalContext
	for _, part := range []string{local, indexes["manager"], indexes["_global"], "fictional open item", "fictional note", "boss-example"} {
		if !strings.Contains(ctx, strings.TrimSuffix(part, "\n")) {
			t.Errorf("missing %.32q", part)
		}
	}
	for _, part := range []string{"privateproject", "save with", "dev memory set"} {
		if strings.Contains(ctx, part) {
			t.Errorf("unexpected %q", part)
		}
	}

	old := hasTerminal
	t.Cleanup(func() { hasTerminal = old })
	hasTerminal = func() bool { return false }
	if err := openManager(cmd, c, "", agent.Start{}, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	switched := false
	terminal := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "switch-client" {
			switched = true
			return "", nil
		}
		return c.Run(args...)
	})
	t.Setenv("TMUX", socket+",1,0")
	if err := herd.OpenManager(terminal, dir, "", agent.Start{}); err != nil || !switched {
		t.Fatalf("terminal reuse: %v", err)
	}
	for _, kind := range []string{agent.Claude, agent.Agy} {
		if err := herd.OpenManager(c, dir, kind, agent.Start{}); err == nil || !strings.Contains(err.Error(), "runs codex") {
			t.Fatalf("terminal conflict: %v", err)
		}
	}
	launch, err := os.ReadFile(filepath.Join(home, "launch"))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(string(launch), ":", 4)
	if len(parts) != 4 || parts[2] != a.Pane || !strings.HasPrefix(parts[3], socket+",") {
		t.Fatal("manager launch missing hook identity")
	}
	childCommand := func(args ...string) *exec.Cmd {
		child := exec.Command(filepath.Join(home, "dev"), args...)
		child.Dir = dir
		child.Env = []string{"HOME=" + home, "CODEX_HOME=" + profile, "XDG_CONFIG_HOME=" + cfg, "XDG_STATE_HOME=" + filepath.Join(home, "state"), "PATH=" + home + ":/usr/bin:/bin", "DEV_PROOF=1", "DEV_CODEX_MANAGER=manager", "DEV_AGENT=codex", "TMUX_PANE=" + a.Pane, "TMUX=" + parts[3]}
		return child
	}
	if out, err := childCommand("todo").CombinedOutput(); err != nil || !strings.Contains(string(out), "fictional open item") {
		t.Fatalf("valid manager read: %v %.200s", err, out)
	}
	t.Run("shell outside manager directory", func(t *testing.T) {
		child := childCommand("todo")
		child.Dir = home
		if out, err := child.CombinedOutput(); err != nil || !strings.Contains(string(out), "fictional open item") {
			t.Fatalf("outside read: %v %.200s", err, out)
		}
	})
	t.Run("different pane home", func(t *testing.T) {
		child := childCommand("todo")
		child.Env = append(child.Env, "CODEX_HOME="+t.TempDir())
		if out, err := child.CombinedOutput(); err == nil || !strings.Contains(string(out), "pane") {
			t.Fatalf("decoy: %v %.200s", err, out)
		}
	})
	write := func(overrides ...string) ([]byte, error) {
		child := childCommand("todo", "add", "fictional blocked write", "--on", "boss")
		child.Env = append(child.Env, overrides...)
		return child.CombinedOutput()
	}
	for _, marker := range []string{"manager", "1", string(launch)} {
		for _, missing := range []string{"DEV_AGENT", "TMUX", "TMUX_PANE", "HOME", "CODEX_HOME", "PATH"} {
			if out, err := write("DEV_CODEX_MANAGER="+marker, missing+"="); err == nil || !strings.Contains(string(out), "Codex manager requires "+missing) {
				t.Fatalf("missing %s: %v %.200s", missing, err, out)
			}
		}
	}
	t.Run("launch still requires manager directory", func(t *testing.T) {
		child := childCommand("manager", "check-profile")
		child.Dir = home
		if out, err := child.CombinedOutput(); err == nil || !strings.Contains(string(out), "working directory") {
			t.Fatalf("launch outside manager directory: %v %.200s", err, out)
		}
	})
	t.Run("removed submit hook without hook invocation", func(t *testing.T) {
		inventory := filepath.Join(home, "inventory")
		stop, _, _ := strings.Cut(fixtureTurnHooks, "},")
		writeTestFile(t, inventory, "["+fixtureStartHook+stop+"}]")
		defer writeTestFile(t, inventory, "["+fixtureStartHook+fixtureTurnHooks+"]")
		for _, marker := range []string{"manager", "1", string(launch)} {
			if out, err := write("DEV_CODEX_MANAGER=" + marker); err == nil || !strings.Contains(string(out), "userPromptSubmit") {
				t.Errorf("write after hook removal: %v %.200s", err, out)
			}
		}
	})
	var diagnostics strings.Builder
	runHook := func(t *testing.T, event map[string]string, overrides ...string) []byte {
		t.Helper()
		pid, err := c.Run("display-message", "-p", "-t", a.Pane, "#{pane_pid}")
		if err != nil {
			t.Fatal(err)
		}
		event["cwd"] = dir
		input, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		state := agent.Idle
		if event["hook_event_name"] == "UserPromptSubmit" {
			state = agent.Working
		}
		hook := exec.Command(filepath.Join(home, "dev"), "state", "--codex", state)
		hook.Dir = dir
		hook.Env = append(os.Environ(), "TMUX_PANE="+a.Pane, "STUB_PID="+strings.TrimSpace(pid), "PATH="+home+":/usr/bin:/bin")
		hook.Env = append(hook.Env, "TMUX="+parts[3], herd.CodexManagerEnv+"="+string(launch))
		hook.Env = append(hook.Env, overrides...)
		hook.Stdin = strings.NewReader(string(input))
		diagnostics.Reset()
		hook.Stderr = &diagnostics
		out, err := hook.Output()
		if err != nil {
			t.Fatalf("hook: %v %.400s", err, out)
		}
		return out
	}
	for _, source := range []string{"compact", "resume", "clear"} {
		t.Run(source, func(t *testing.T) {
			out := runHook(t, map[string]string{"hook_event_name": "SessionStart", "session_id": "fixture-thread", "source": source})
			var reply struct {
				HookSpecificOutput struct{ HookEventName, AdditionalContext string }
			}
			if err := json.Unmarshal(out, &reply); err != nil || reply.HookSpecificOutput.HookEventName != "SessionStart" {
				t.Fatalf("restore: %v %.400s", err, out)
			}
			text := reply.HookSpecificOutput.AdditionalContext
			if strings.Contains(text, strings.TrimSpace(rules.Text)) {
				t.Errorf("%s snapshot should omit CodexManagerPrompt already kept in developer_instructions (item #1065)", source)
			}
			for _, part := range []string{local, indexes["manager"], indexes["_global"], "fictional open item", "fictional note"} {
				if strings.Count(text, strings.TrimSpace(part)) != 1 {
					t.Errorf("want %.32q once", part)
				}
			}
			if strings.Contains(text, "privateproject") {
				t.Error("project index leaked")
			}
		})
	}
	t.Run("second thread", func(t *testing.T) {
		out := string(runHook(t, map[string]string{"hook_event_name": "SessionStart", "session_id": "second-thread", "source": "startup"}))
		if !strings.Contains(out, `"continue":false`) || !strings.Contains(out, "use /clear instead of /new") {
			t.Errorf("start: %.300s", out)
		}
		out = string(runHook(t, map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "second-thread", "prompt": "fictional"}))
		if !strings.Contains(out, `"decision":"block"`) || !strings.Contains(out, "use /clear instead of /new") {
			t.Errorf("prompt: %.300s", out)
		}
		blocked, err := c.Run("display-message", "-p", "-t", a.Pane, "#{@dev_manager_context_blocked}")
		ready, readyErr := managerReadyPath(string(launch), false)
		if err != nil || readyErr != nil || strings.TrimSpace(blocked) != "" {
			t.Fatalf("manager blocked %q %v %v", blocked, err, readyErr)
		}
		if got, err := os.ReadFile(ready); err != nil || string(got) != "fixture-thread\n" {
			t.Errorf("ready thread %q %v", got, err)
		}
	})
	prompts := func(t *testing.T) string {
		t.Helper()
		n, err := c.Run("display-message", "-p", "-t", a.Pane, "#{@agent_prompts}")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(n)
	}
	t.Run("ownership failure", func(t *testing.T) {
		start := map[string]string{"hook_event_name": "SessionStart", "session_id": "fixture-thread", "source": "compact"}
		prompt := map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "fixture-thread", "prompt": "fictional input"}
		deny := filepath.Join(home, "deny-ps")
		stopped := func(out []byte) {
			t.Helper()
			if !strings.Contains(string(out), `"continue":false`) || !strings.Contains(string(out), "stopReason") || strings.Contains(string(out), "additionalContext") {
				t.Errorf("expected explicit stop, got %.120s", out)
			}
		}
		blocked := func(out []byte) {
			t.Helper()
			if !strings.Contains(string(out), `"decision":"block"`) {
				t.Errorf("allowed prompt %.120s", out)
			}
		}
		before := prompts(t)
		inventory := filepath.Join(home, "inventory")
		writeTestFile(t, inventory, "["+strings.Replace(fixtureStartHook, "trusted", "modified", 1)+fixtureTurnHooks+"]")
		blocked(runHook(t, prompt))
		stopped(runHook(t, start))
		writeTestFile(t, inventory, "["+fixtureStartHook+fixtureTurnHooks+"]")
		blocked(runHook(t, prompt))
		if out := runHook(t, start); !strings.Contains(string(out), "LOCAL-RULE-END") {
			t.Fatal("failed to restore after hook repair")
		}
		bad := map[string]string{"hook_event_name": "SessionStart", "source": "unexpected", "session_id": "fixture-thread"}
		single := runHook(t, bad, "XDG_STATE_HOME="+filepath.Join(home, "launch"))
		stopped(single)
		if strings.Contains(string(single), "may be stale") || !strings.Contains(string(single), "Confirm thread closure") {
			t.Fatalf("wrong recovery %s", single)
		}
		blocked(runHook(t, prompt))
		if out := runHook(t, start); !strings.Contains(string(out), "LOCAL-RULE-END") {
			t.Fatal("failed to restore after storage outage")
		}
		stopped(runHook(t, bad))
		blocked(runHook(t, prompt))
		blocked(runHook(t, map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "fixture-thread", "agent_id": "nested"}))
		for _, source := range []string{"startup", "resume", "compact", "clear"} {
			start["source"] = source
			writeTestFile(t, deny, "")
			stopped(runHook(t, start))
			blocked(runHook(t, prompt))
			if err := os.Remove(deny); err != nil {
				t.Fatal(err)
			}
			blocked(runHook(t, prompt))
			batch := map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "fixture-thread", "prompt": inbox.Header + " batch bm0123456789abcdef-1, example"}
			if out := runHook(t, batch); !strings.Contains(string(out), "context unverified") {
				t.Errorf("reached receipt before context: %s", out)
			}
			if out := runHook(t, start); !strings.Contains(string(out), "LOCAL-RULE-END") {
				t.Fatalf("restore failed %.120s", out)
			}
		}
		writeTestFile(t, deny, "")
		blocked(runHook(t, prompt))
		if err := os.Remove(deny); err != nil {
			t.Fatal(err)
		}
		if prompts(t) != before {
			t.Fatal("blocked prompt recorded")
		}
		if out := runHook(t, prompt); strings.Contains(string(out), `"decision":"block"`) {
			t.Errorf("still blocked %s", out)
		}
		if prompts(t) != "1" {
			t.Fatalf("expected one recorded prompt, got %q", prompts(t))
		}
		prompt["session_id"] = "different-thread"
		blocked(runHook(t, prompt))
		prompt["session_id"] = "fixture-thread"
		stopped(runHook(t, start, herd.CodexManagerEnv+"="+parts[0]+":0:"+parts[2]+":"+parts[3]))
		stopped(runHook(t, start, "TMUX="+filepath.Join(home, "missing")+",1,0"))
		blocked(runHook(t, prompt))
		stopped(runHook(t, start, "TMUX_PANE="))
		blocked(runHook(t, prompt))
		start["source"] = "resume"
		if out := runHook(t, start); !strings.Contains(string(out), "LOCAL-RULE-END") {
			t.Fatal("resume failed")
		}
	})
	t.Run("double failure", func(t *testing.T) {
		start := map[string]string{"hook_event_name": "SessionStart", "session_id": "fixture-thread", "source": "compact"}
		prompt := map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "fixture-thread", "prompt": "fictional input"}
		if out := runHook(t, start); !strings.Contains(string(out), "LOCAL-RULE-END") {
			t.Fatal("no prior context")
		}
		path, err := managerReadyPath(string(launch), false)
		if err != nil {
			t.Fatal(err)
		}
		deny := filepath.Join(home, "deny-ps")
		writeTestFile(t, deny, "")
		// Point state at a regular file so even privileged tests cannot invalidate readiness.
		for _, source := range []string{"compact", "unexpected"} {
			start["source"] = source
			out := runHook(t, start, "XDG_STATE_HOME="+filepath.Join(home, "launch"))
			var stop struct {
				Continue   *bool
				StopReason string
			}
			if err := json.Unmarshal(out, &stop); err != nil || stop.Continue == nil || *stop.Continue || strings.Contains(string(out), "additionalContext") ||
				!strings.Contains(stop.StopReason, "may be stale") || !strings.Contains(stop.StopReason, "Do not retry or reconnect") || !strings.Contains(stop.StopReason, "fresh verified launch") {
				t.Fatalf("%s: missing stale warning %.350s", source, out)
			}
			if log := diagnostics.String(); !strings.Contains(log, "manager-context-") || !strings.Contains(log, "agent: ps:") {
				t.Errorf("%s: missing failure cause %q", source, log)
			}
		}
		if err := os.Remove(deny); err != nil {
			t.Fatal(err)
		}
		stub := filepath.Join(home, "deny-block", "tmux")
		writeTestFile(t, stub, `#!/bin/sh
case "$*" in
  *"set-option "*"@dev_manager_context_blocked 1") echo "fixture denied pane block" >&2; exit 1 ;;
esac
exec "$HOME/tmux" "$@"
`)
		if err := os.Chmod(stub, 0700); err != nil {
			t.Fatal(err)
		}
		start["source"] = "compact"
		out := runHook(t, start, "XDG_STATE_HOME="+filepath.Join(home, "launch"), "PATH="+filepath.Dir(stub)+":"+home+":/usr/bin:/bin")
		if !strings.Contains(string(out), `"continue":false`) || !strings.Contains(string(out), "Do not retry or reconnect") || !strings.Contains(diagnostics.String(), "fixture denied pane block") {
			t.Fatalf("unreported block write failure %.350s %s", out, diagnostics.String())
		}
		ready, err := os.ReadFile(path)
		if err != nil || string(ready) != "fixture-thread\n" {
			t.Fatal("expected old readiness", err)
		}
		flag, err := c.Run("display-message", "-p", "-t", a.Pane, "#{@dev_manager_context_blocked}")
		if err != nil || strings.TrimSpace(flag) != "" {
			t.Fatalf("pane flag %q %v", flag, err)
		}
		before := prompts(t)
		fresh := herd.CodexManagerEnv + "=new-launch:" + strings.Join(parts[1:], ":")
		if out := runHook(t, prompt, fresh); !strings.Contains(string(out), `"decision":"block"`) || prompts(t) != before {
			t.Fatalf("inherited stale readiness %.200s", out)
		}
		start["source"] = "resume"
		if out := runHook(t, start, fresh); !strings.Contains(string(out), "LOCAL-RULE-END") || !strings.Contains(string(out), "fictional note") {
			t.Fatalf("missing fresh context %.200s", out)
		}
		if out := runHook(t, prompt, fresh); len(out) != 0 || prompts(t) == before {
			t.Fatalf("unexpected refusal %.200s", out)
		}
	})
	t.Run("oversize stops before retry", func(t *testing.T) {
		path := filepath.Join(dir, "CLAUDE.md")
		defer writeTestFile(t, path, local)
		writeTestFile(t, path, strings.Repeat("ą", 32000))
		input := map[string]string{"hook_event_name": "SessionStart", "session_id": "fixture-thread", "source": "compact"}
		out := runHook(t, input)
		var stop struct {
			Continue   *bool
			StopReason string
		}
		if err := json.Unmarshal(out, &stop); err != nil || stop.Continue == nil || *stop.Continue || !strings.Contains(stop.StopReason, "64000") || strings.Contains(string(out), "additionalContext") {
			t.Fatalf("want explicit refusal, got %.200s", out)
		}
		prompt := map[string]string{"hook_event_name": "UserPromptSubmit", "session_id": "fixture-thread", "prompt": "synthetic retry"}
		if out = runHook(t, prompt); !strings.Contains(string(out), `"decision":"block"`) {
			t.Fatalf("unprotected retry %.200s", out)
		}
		for _, source := range []string{"resume", "compact", "resume"} {
			writeTestFile(t, path, "updated rules "+source)
			input["source"] = source
			out = runHook(t, input)
			if strings.Count(string(out), "updated rules "+source) != 1 || strings.Contains(string(out), "LOCAL-RULE-END") {
				t.Fatalf("lost change after %s: %.200s", source, out)
			}
		}
	})
	t.Run("stale manager batch cannot register its thread", func(t *testing.T) {
		out := runHook(t, map[string]string{
			"hook_event_name": "UserPromptSubmit", "session_id": "stale-thread",
			"prompt": inbox.Header + " batch bm0123456789abcdef-1, stale",
		})
		var reply struct{ Decision string }
		if err := json.Unmarshal(out, &reply); err != nil || reply.Decision != "block" {
			t.Fatalf("stale batch: %s %v", out, err)
		}
	})
	owners, err := c.Run("list-panes", "-a", "-F", "#{pane_id} #{@dev_boss_pane} #{@dev_codex_thread}")
	if err != nil || strings.Count(owners, "coordinator") != 1 || !strings.Contains(owners, a.Pane+" coordinator fixture-thread") {
		t.Fatalf("owners %q %v", owners, err)
	}
	t.Run("unmarked Codex panes", func(t *testing.T) {
		run := func(args ...string) {
			t.Helper()
			if _, err := c.Run(args...); err != nil {
				t.Fatal(err)
			}
		}
		run("rename-session", "-t", a.Pane, "boss-example")
		defer run("rename-session", "-t", a.Pane, herd.Manager)
		deny := filepath.Join(home, "deny-ps")
		writeTestFile(t, deny, "")
		for _, role := range []string{"coordinator", ""} {
			run("set-option", "-p", "-t", a.Pane, herd.OptPane, role)
			for _, event := range []string{"SessionStart", "UserPromptSubmit"} {
				out := runHook(t, map[string]string{"hook_event_name": event, "session_id": "ordinary", "source": "startup", "prompt": "ordinary"}, herd.CodexManagerEnv+"=")
				if len(out) != 0 {
					t.Errorf("%s %s manager output on unidentified ordinary pane %.120s", role, event, out)
				}
			}
		}
		run("set-option", "-p", "-t", a.Pane, herd.OptPane, herd.RoleCoordinator)
		if err := os.Remove(deny); err != nil {
			t.Fatal(err)
		}
	})
	if managerwake.DefaultCanStartAgent(agent.Codex) == nil {
		t.Fatal("automatic Codex wake allowed")
	}
	for _, args := range [][]string{{"boss", "--agent", "codex"}, {"boss", "manager", "--background", "--agent", "codex"}} {
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), "--agent codex needs a project") {
			t.Fatalf("public %v: %v", args, err)
		}
	}
	t.Logf("rules %d bytes, CLAUDE.md %d, indexes %d + %d, hook %d, panes %q", len(rules.Text), len(local), len(indexes["manager"]), len(indexes["_global"]), len(ctx), owners)
}
