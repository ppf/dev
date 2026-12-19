//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/worktree"
)

const (
	callRules   = "Fictional rules\nRespond Gotowe, wklejaj"
	callDetails = "Temat: demo\nRozmowa: private-demo-marker"
)

type callServer struct {
	*devServer
	env  []string
	boss string
	root string
}

func newCallServer(t *testing.T, mode string) *callServer {
	t.Helper()
	t.Setenv("DEV_PROOF", "1")
	d := newDevServer(t, "set -g @dev_notify off\nset -g @dev_restored 1\n")
	root := newRepo(t, "", "")
	git(t, root, "remote", "set-head", "origin", "main")
	writeFile(t, filepath.Join(root, ".dev/call/SKILL.md"), callRules)
	writeFile(t, filepath.Join(root, ".dev/call/topics.toml"), `demo = ["claude", "codex", "agy"]`)
	writeFile(t, filepath.Join(d.tmp, "details.md"), callDetails)
	stubs := filepath.SplitList(d.path)[0]
	build := exec.Command("go", "build", "-o", filepath.Join(stubs, "codex"), "./internal/integration/testdata/call")
	build.Dir = checkout
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake agent: %v\n%s", err, out)
	}
	for _, name := range []string{"agy", "claude"} {
		if out, err := exec.Command("cp", filepath.Join(stubs, "codex"), filepath.Join(stubs, name)).CombinedOutput(); err != nil {
			t.Fatalf("install fake %s: %v\n%s", name, err, out)
		}
	}
	home := filepath.Join(d.tmp, "home")
	hooks := filepath.Join(home, ".codex/hooks.json")
	writeFile(t, hooks, codexHooks+codexStartHook+"}}")
	writeFile(t, filepath.Join(home, ".codex/config.toml"), codexTrust(hooks))
	writeFile(t, filepath.Join(home, ".gemini/config/hooks.json"), `{"dev":{"PreInvocation":[{"command":"dev state --agy working"}],"Stop":[{"command":"dev state --agy idle"}]}}`)
	env := d.scriptEnv(gitEnv...)
	for _, kv := range []string{"PATH=" + d.path, "HOME=" + home, "CODEX_HOME=" + filepath.Dir(hooks), "CALL_DIR=" + d.tmp, "CALL_DEV=" + devBin, "CALL_MODE=" + mode,
		writeProjectWithAgents(t, "demo", root, "claude", "codex", "agy")} {
		key, value, _ := strings.Cut(kv, "=")
		d.T("set-environment", "-g", key, value)
		env = append(env, kv)
	}
	s := &callServer{devServer: d, env: env, root: root}
	s.startBoss()
	return s
}

func (s *callServer) startBoss() {
	s.T("new-session", "-d", "-s", "boss-demo", "-c", s.root, "sleep", "600")
	s.T("set-option", "-t", "=boss-demo:", "@project", "demo", ";", "set-option", "-t", "=boss-demo:", "@dev_herd", "1")
	s.boss = s.T("display", "-t", "=boss-demo:", "-p", "#{pane_id}")
	waitFor(s.t, "stable boss process", func() bool {
		return s.T("display", "-t", s.boss, "-p", "#{pane_current_command}") == "sleep"
	})
	s.asBoss(`{"hook_event_name":"SessionStart"}`, "state", "idle")
	// A busy boss receives the worker notes on its own Stop.
	s.asBoss(`{"hook_event_name":"UserPromptSubmit"}`, "state", "working")
}

func (s *callServer) asBoss(in string, args ...string) string {
	s.t.Helper()
	out, stderr, status := runDev(append(slices.Clone(s.env), "TMUX_PANE="+s.boss), in, args...)
	if status != "0" || stderr != "" {
		s.t.Fatalf("boss %v: exit %s, %q %q", args, status, out, stderr)
	}
	return out
}

type callResult struct {
	output, status string
}

func (s *callServer) start(agent, pane, timeout string, details bool) <-chan callResult {
	args := []string{"call", "demo", "--agent", agent, "--topic", "demo", "--timeout", timeout}
	if details {
		args = append(args, "--details", filepath.Join(s.tmp, "details.md"))
	}
	env := append(slices.Clone(s.env), "TMUX_PANE="+pane)
	if pane != "" {
		env = append(env, "DEV_AGENT=claude")
	}
	ch := make(chan callResult, 1)
	go func() {
		out, stderr, status := runDev(env, "", args...)
		ch <- callResult{out + stderr, status}
	}()
	return ch
}

func (s *callServer) input(agent string) string {
	s.t.Helper()
	args, err := os.ReadFile(filepath.Join(s.tmp, agent+".args"))
	if err != nil || strings.Contains(string(args), "private-demo-marker") || strings.Contains(string(args), "Fictional rules") {
		s.t.Fatalf("%s argv: %v, %q", agent, err, args)
	}
	data, err := os.ReadFile(filepath.Join(s.tmp, agent+".prompt"))
	if err != nil {
		s.t.Fatal(err)
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		s.t.Fatalf("expected one prompt for %s, got %q: %v", agent, data, err)
	}
	return text
}

var callGoto = regexp.MustCompile(`dev goto (demo-call-[a-zA-Z0-9_-]+)`)

func TestCall(t *testing.T) {
	s := newCallServer(t, "")
	claude := s.start("claude", "", "15s", true)
	codex := s.start("codex", s.boss, "15s", false)
	results := map[string]callResult{"claude": <-claude, "codex": <-codex}
	results["agy"] = <-s.start("agy", "", "15s", true)
	var sessions, trees, notes, agents []string
	for agent, result := range results {
		match := callGoto.FindStringSubmatch(result.output)
		if result.status != "0" || match == nil || !strings.Contains(result.output, "Gotowe, wklejaj") || strings.Contains(result.output, "private-demo-marker") {
			if match != nil {
				screen, _ := s.Try("capture-pane", "-pt", "="+match[1]+":1.2")
				t.Log(strings.TrimSpace(screen))
			}
			t.Fatalf("%s: %+v", agent, result)
		}
		name := match[1]
		target := "=" + name + ":1.2"
		check(t, agent+" owner", s.T("show-option", "-qv", "-t", target, "@dev_started_by"), "boss-demo")
		check(t, agent+" received one turn", s.T("display", "-t", target, "-p", "#{@agent_prompts} #{@dev_boss_note}"), "1 finished: Gotowe, wklejaj")
		tree := s.T("display", "-t", target, "-p", "#{pane_current_path}")
		prompt := s.input(agent)
		details := callDetails
		if agent == "codex" {
			details = "Brak szczegółów rozmowy"
			if !strings.Contains(result.output, details) || strings.Contains(prompt, "private-demo-marker") {
				t.Errorf("missing details: %q, %q", result.output, prompt)
			}
		}
		if !strings.HasPrefix(prompt, callRules+"\n\n"+details) {
			t.Errorf("%s first prompt: %q", agent, prompt)
		}
		_, rest, found := strings.Cut(prompt, "\nNotatka sesji: ")
		note, _, _ := strings.Cut(rest, "\n")
		if agent == "codex" {
			argv, err := os.ReadFile(filepath.Join(s.tmp, "codex.args"))
			if err != nil || !strings.Contains(string(argv), filepath.Dir(note)) {
				t.Error("Codex did not receive its writable notes directory")
			}
		}
		if !found || !filepath.IsAbs(note) || !strings.HasPrefix(tree, filepath.Join(s.root, ".claude/worktrees")+"/") ||
			slices.Contains(trees, tree) || slices.Contains(notes, note) || slices.Contains(sessions, name) {
			t.Fatalf("expected independent sessions, worktrees and notes: %s %s %q", name, tree, prompt)
		}
		sessions, trees, notes = append(sessions, name), append(trees, tree), append(notes, note)
		agents = append(agents, agent)
	}
	inbox := s.asBoss(`{"hook_event_name":"Stop"}`, "state", "idle")
	for i, name := range sessions {
		if !strings.Contains(inbox, name+" finished: Gotowe, wklejaj") {
			t.Errorf("missing notification for %s: %q", name, inbox)
		}
		s.asBoss("", "agent", "close", name, "--local")
		if text, err := os.ReadFile(notes[i]); err != nil || string(text) != "Note by "+agents[i] {
			t.Errorf("%s note after close: %q, %v", name, text, err)
		}
		if _, err := s.Try("has-session", "-t", "="+name+":"); err == nil || exists(trees[i]) != "absent" {
			t.Errorf("close left %s or its worktree", name)
		}
	}
}

func TestCallWorkerGoTrimpath(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			t.Setenv("GOFLAGS", "-mod=readonly")
			s := newCallServer(t, "")
			s.T("set-environment", "-g", "CALL_RECORD_FLAGS", "1")
			cfg := s.T("show-environment", "-g", "XDG_CONFIG_HOME")
			writeFile(t, filepath.Join(strings.TrimPrefix(cfg, "XDG_CONFIG_HOME="), "dev/projects.toml"),
				fmt.Sprintf("[[project]]\nname='demo'\npath=%q\nagents=['codex']\nworker_go_trimpath=%t\n", s.root, enabled))
			result := <-s.start("codex", "", "15s", true)
			match := callGoto.FindStringSubmatch(result.output)
			if result.status != "0" || match == nil || strings.Contains(result.output, "private-demo-marker") {
				t.Fatalf("call: %+v", result)
			}
			flags, err := os.ReadFile(filepath.Join(s.tmp, "codex.flags"))
			if err != nil {
				t.Fatal(err)
			}
			want := "-mod=readonly"
			if enabled {
				want = "-trimpath " + want
			}
			check(t, "worker GOFLAGS", string(flags), want)
			argv, err := os.ReadFile(filepath.Join(s.tmp, "codex.args"))
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(string(argv), "\n")
			const policy = "shell_environment_policy.set.GOFLAGS="
			if enabled && !slices.Contains(args, policy+want+" ") || !enabled && strings.Contains(string(argv), policy) {
				t.Error("unexpected Codex shell GOFLAGS override")
			}
			tree := s.T("display", "-t", "="+match[1]+":1.2", "-p", "#{pane_current_path}")
			dirs, err := worktree.GitDirs(tree)
			if err != nil {
				t.Fatal(err)
			}
			notes := filepath.Join(s.tmp, "state/dev/calls", strings.TrimPrefix(match[1], "demo-"))
			prompt := s.input("codex")
			if !strings.HasPrefix(prompt, callRules+"\n\n"+callDetails) || !strings.Contains(prompt, "\nNotatka sesji: "+filepath.Join(notes, "notes.md")+"\n") {
				t.Error("expected call rules, details and this call's private note")
			}
			roots, err := agent.TOMLValue(append(dirs, notes))
			if err != nil {
				t.Fatal(err)
			}
			const key = "sandbox_workspace_write.writable_roots="
			if strings.Count(string(argv), key) != 1 || !slices.Contains(args, key+roots) || strings.Contains(string(argv), "--add-dir") {
				t.Error("expected only Git directories and this call's private notes directory")
			}
		})
	}
}

func (s *callServer) stopBoss() {
	s.T("set-option", "-p", "-t", s.boss, "remain-on-exit", "on")
	s.T("send-keys", "-t", s.boss, "C-c")
	waitFor(s.t, "dead coordinator", func() bool {
		return s.T("display", "-t", s.boss, "-p", "#{pane_dead}") == "1"
	})
}

func TestCallUnconfirmed(t *testing.T) {
	for _, mode := range []string{"echo", "wrong", "startup", "dialog", "timeout", "replace", "gone", "dead"} {
		t.Run(mode, func(t *testing.T) {
			s := newCallServer(t, mode)
			ch := s.start("claude", "", "5s", true)
			paused := mode == "replace" || mode == "gone" || mode == "dead"
			if paused {
				waitFor(t, "worker launched before registration", func() bool {
					return exists(filepath.Join(s.tmp, "claude.args")) != "absent"
				})
				if mode == "dead" {
					s.stopBoss()
				} else {
					s.T("kill-session", "-t", "=boss-demo:")
				}
				if mode == "replace" {
					s.startBoss()
				}
				writeFile(t, filepath.Join(s.tmp, "claude.continue"), "")
			}
			result := <-ch
			if mode == "dead" && (!strings.Contains(result.output, "not sent") || strings.Contains(result.output, "Fictional rules")) {
				t.Error("expected a safe refusal before delivery")
			}
			if result.status == "0" || !callGoto.MatchString(result.output) || strings.Contains(result.output, "Gotowe, wklejaj") || strings.Contains(result.output, "private-demo-marker") {
				t.Errorf("%s: %+v", mode, result)
			}
			if mode == "wrong" || mode == "dialog" {
				if note := s.T("list-panes", "-a", "-F", "#{@dev_boss_note} #{@agent_question}"); strings.Contains(note, "private-demo-marker") {
					t.Error("private reply in tmux note")
				}
			}
			if paused || mode == "startup" {
				check(t, "no data sent", exists(filepath.Join(s.tmp, "claude.prompt")), "absent")
			} else if !strings.Contains(s.input("claude"), callDetails) {
				t.Error("did not reach first prompt")
			}
		})
	}
}

func TestCallRefusal(t *testing.T) {
	s := newCallServer(t, "")
	other := s.T("display", "-t", "=boot:", "-p", "#{pane_id}")
	s.T("set-option", "-t", "=boot:", "@dev_herd", "1")
	shell := s.T("new-window", "-d", "-t", "=boss-demo:", "-P", "-F", "#{pane_id}", "/bin/sh")
	env := append(slices.Clone(s.env), "TMUX_PANE="+shell)
	_, reason, status := runDev(env, "", "call", "demo", "--agent", "claude", "--topic", "not-listed")
	if status == "0" || !strings.Contains(reason, "unknown --topic") {
		t.Errorf("a user's shell should reach topic validation: %s", reason)
	}
	for _, reason := range []string{"wrong caller", "inbox off", "dead boss", "missing boss"} {
		pane := ""
		switch reason {
		case "wrong caller":
			pane = other
		case "inbox off":
			s.T("set-option", "-t", "=boss-demo:", "@dev_boss_inbox", "off")
		case "dead boss":
			s.T("set-option", "-u", "-t", "=boss-demo:", "@dev_boss_inbox")
			s.stopBoss()
		case "missing boss":
			s.T("kill-session", "-t", "=boss-demo:")
		}
		result := <-s.start("claude", pane, "5s", true)
		if reason == "dead boss" && (callGoto.MatchString(result.output) || strings.Contains(result.output, "Fictional rules")) {
			t.Error("expected a safe refusal before launch")
		}
		if result.status == "0" || result.output == "" || strings.Contains(result.output, "private-demo-marker") || reason == "missing boss" && !strings.Contains(result.output, "dev boss demo") {
			t.Errorf("%s: %+v", reason, result)
		}
		check(t, reason, exists(filepath.Join(s.tmp, "claude.args")), "absent")
	}
}

func TestCallAgyQuestion(t *testing.T) {
	s := newServer(t, "set -g @dev_notify off\n", "XDG_STATE_HOME="+t.TempDir())
	s.T("new-session", "-d", "-s", "call", sleeper(t, "agy"))
	s.T("set-option", "-t", "=call:", "@dev_call", "1")
	pane := s.T("display", "-t", "=call:", "-p", "#{pane_id}")
	waitFor(t, "agy running", func() bool { return s.T("display", "-t", pane, "-p", "#{pane_current_command}") == "agy" })
	input := `{"hookEventName":"PreToolUse","toolCall":{"name":"ask_question","args":{"questions":[{"question":"private-marker?","options":["A","B"]}]}}}`
	out, stderr, status := runDev(s.scriptEnv("TMUX_PANE="+pane), input, "state", "--agy", "working")
	check(t, "quiet hook", status+out+stderr, "0")
	check(t, "waiting", s.T("show-option", "-pqv", "-t", pane, "@agent_state"), "waiting")
	check(t, "redacted question pending PostToolUse", s.T("show-option", "-pqv", "-t", pane, "@agent_question"), `{"tool":"AskUserQuestion"}`)
}
