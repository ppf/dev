//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

func TestSuspendedAgentMarker(t *testing.T) {
	t.Setenv("DEV_PROOF", "1")
	for _, shell := range []string{"bash", "zsh", "fish"} {
		t.Run(shell, func(t *testing.T) { testSuspendedAgentMarker(t, shell) })
	}
}

func testSuspendedAgentMarker(t *testing.T, shell string) {
	t.Helper()
	bin, err := exec.LookPath(shell)
	if shell != "bash" && err != nil {
		t.Skip(shell + " is unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	dir := tempDir(t)
	var argv []string
	switch shell {
	case "fish":
		argv = []string{bin, "--no-config", "-i", "-C", "alias codex stub-codex"}
	case "zsh":
		writeFile(t, filepath.Join(dir, ".zshrc"), "alias codex=stub-codex\n")
		argv = []string{"env", "ZDOTDIR=" + dir, bin, "-d", "-i"}
	default:
		rc := filepath.Join(dir, "bashrc")
		writeFile(t, rc, "alias codex=stub-codex\n")
		argv = []string{bin, "--noprofile", "--rcfile", rc, "-i"}
	}
	d := newDevServer(t, "set -g @dev_restored 1\n")
	d.T("set-option", "-g", "default-command", tmux.ShellJoin(argv...))
	// As a server an agent started has it
	d.T("set-environment", "-g", "DEV_AGENT", "claude")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Rename(sleeper(t, "codex"), filepath.Join(stubs, "codex")); err != nil {
		t.Fatal(err)
	}
	writeStubs(t, stubs, `echo "$DEV_AGENT" > agent-marker
printf '\033[1m›\033[0m \033[2mAsk Codex to do anything\033[0m\n'
exec codex "$@"`, "stub-codex")
	env := d.scriptEnv(writeProjectWithAgents(t, "app", dir, "codex"), "TMUX_PANE=", "DEV_AGENT=", "CLAUDECODE=")
	if _, stderr, status := devAgent(env, "", "start", "app", "--agent", "codex", "--timeout", "30s"); status != "0" {
		t.Fatalf("start: %s %s", status, stderr)
	}
	waitFor(t, "aliased agent has its marker", func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "agent-marker"))
		return string(b) == "codex\n"
	})
	pane := "=app:1.2"
	d.T("send-keys", "-t", pane, "C-z")
	waitFor(t, "shell regains the pane", func() bool {
		return d.T("display-message", "-t", pane, "-p", "#{pane_current_command}") == shell
	})
	d.T("send-keys", "-t", pane, `sh -c 'echo "[$DEV_AGENT]" > shell-marker'`, "Enter")
	var marker []byte
	waitFor(t, "shell writes its marker", func() bool {
		marker, _ = os.ReadFile(filepath.Join(dir, "shell-marker"))
		return len(marker) > 0
	})
	if string(marker) != "[]\n" {
		t.Errorf("suspended agent's shell marker = %q", marker)
	}
}

// agentStub writes a fake Claude: it registers like the SessionStart hook, then echoes each input line as
// "got: <line>" and runs the UserPromptSubmit and Stop hooks around it (a "slow" line takes 3s, an "ask"
// line ends waiting on a permission prompt instead; "/clear" ends session s<n> and starts s<n+1>, with no
// turn). With STUB_DEAF set it echoes but runs no hooks, like an agent that never picked the prompt up.
func agentStub(t *testing.T, dir, name string) string {
	t.Helper()
	dev := shellQuote(devBin)
	return filepath.Join(writeStubs(t, dir, `n=0
hook() { printf '{"hook_event_name":"%s","notification_type":"%s","session_id":"s%s"}' "$2" "$3" "$n" | `+dev+` state "$1"; }
hook idle SessionStart
while IFS= read -r line; do
	echo "got: $line"
	[ -n "$STUB_DEAF" ] && continue
	if [ "$line" = /clear ]; then
		hook clear SessionEnd
		n=$((n + 1))
		hook idle SessionStart
		continue
	fi
	hook working UserPromptSubmit
	case "$line" in
	slow*) sleep 3 ;;
	ask*) hook waiting Notification permission_prompt; continue ;;
	esac
	hook idle Stop
done
hook clear SessionEnd`, name), name)
}

// devAgent runs dev agent args with env and returns stdout, stderr and the exit status.
func devAgent(env []string, stdin string, args ...string) (string, string, string) {
	return runDev(env, stdin, append([]string{"agent"}, args...)...)
}

// The control loop on a real server: list, prompt --wait, read, busy and timeout, stall, send-keys,
// self-target and a pane without hook state.
func TestAgentControl(t *testing.T) {
	// @dev_notify off: the stub's Stop hook must never reach a real notifier
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n")
	stub := agentStub(t, t.TempDir(), "agent")
	codex := sleeper(t, "codex")
	s.T("new-session", "-d", "-s", "w1", stub)
	s.T("new-session", "-d", "-s", "deaf", "-e", "STUB_DEAF=1", stub)
	s.T("new-session", "-d", "-s", "cx", codex)
	s.T("new-session", "-d", "-s", "plain", "sleep 600")
	env := s.scriptEnv()
	w1 := s.T("display", "-t", "=w1:", "-p", "#{pane_id}")
	waitFor(t, "stubs registered", func() bool {
		out, _, _ := devAgent(env, "", "list")
		return strings.Count(out, "\tidle\t") == 2
	})

	t.Run("list", func(t *testing.T) {
		out, errOut, status := devAgent(env, "", "list", "--json")
		var agents []map[string]string
		if err := json.Unmarshal([]byte(out), &agents); err != nil || status != "0" {
			t.Fatalf("list --json: %v, exit %s, %q %q", err, status, out, errOut)
		}
		var got []string
		for _, a := range agents {
			got = append(got, a["session"]+"="+a["agent"]+"/"+a["state"])
		}
		check(t, "list", strings.Join(got, " "), "cx=Codex/ deaf=Claude/idle w1=Claude/idle")
		out, _, _ = devAgent(env, "", "get", w1)
		check(t, "get by pane id", strings.Join(strings.Split(out, "\t")[:4], " "), "w1 "+w1+" Claude idle")
	})

	t.Run("prompt --wait and read", func(t *testing.T) {
		out, errOut, status := devAgent(env, "", "prompt", "w1", "--wait", "--timeout", "30s", "hello", "there;")
		check(t, "prompt --wait", status+" "+out+errOut, "0 idle\n")
		out, _, _ = devAgent(env, "", "read", "w1", "--lines", "1")
		check(t, "read", out, "got: hello there;\n")
		// Multi-line from stdin pastes as one piece; the line-reading stub sees each line
		prompts, err := strconv.Atoi(s.T("show-option", "-pqv", "-t", w1, "@agent_prompts"))
		if err != nil {
			t.Fatalf("@agent_prompts: %v", err)
		}
		devAgent(env, "line one\nline two\n", "prompt", "w1")
		waitFor(t, "both lines read", func() bool {
			out, _, _ := devAgent(env, "", "read", "w1", "--lines", "5")
			return strings.Contains(out, "got: line one\n") && strings.HasSuffix(out, "got: line two\n")
		})
		// The stub echoes a line before its turn's hooks: the next subtest's /clear wants both turns over
		waitFor(t, "both turns over", func() bool {
			var n int
			var state string
			fmt.Sscan(s.T("display", "-t", w1, "-p", "#{@agent_prompts} #{@agent_state}"), &n, &state)
			return n >= prompts+2 && state == "idle"
		})
	})

	t.Run("prompt --wait /clear", func(t *testing.T) {
		out, errOut, status := devAgent(env, "", "prompt", "w1", "--wait", "--timeout", "30s", "/clear")
		check(t, "prompt --wait /clear", status+" "+out+errOut, "0 idle\n")
		check(t, "new session", s.T("show-option", "-pqv", "-t", w1, "@agent_session"), "s1")
		_, errOut, status = devAgent(env, "", "prompt", "deaf", "--wait", "--stall", "1s", "/clear")
		check(t, "/clear never confirmed", status+" "+errOut, "3 ❌ stalled: the agent never picked up the prompt within 1s\n")
	})

	t.Run("busy, timeout, wait", func(t *testing.T) {
		devAgent(env, "", "prompt", "w1", "slow")
		waitFor(t, "w1 working", func() bool {
			out, _, _ := devAgent(env, "", "get", "w1")
			return strings.Contains(out, "\tworking\t")
		})
		_, errOut, status := devAgent(env, "", "prompt", "w1", "--wait", "again")
		check(t, "prompt --wait on a busy agent", status+" "+errOut, "1 ❌ agent is working: wait for it first\n")
		out, errOut, status := devAgent(env, "", "wait", "w1", "--until", "idle", "--timeout", "500ms")
		check(t, "wait timeout: neutral line on stdout, nothing on stderr, exit 0", status+" "+out+"|"+errOut,
			"0 working: still at it after 500ms; wait again or read it\n|")
		out, _, status = devAgent(env, "", "wait", "w1", "--timeout", "30s")
		check(t, "wait settled", status+" "+out, "0 idle\n")
		out, errOut, status = devAgent(env, "", "prompt", "w1", "--wait", "--stall", "300ms", "--timeout", "1s", "slow")
		check(t, "prompt --wait timeout: neutral line, exit 0", status+" "+out+"|"+errOut,
			"0 working: still at it after 1s; wait again or read it\n|")
		out, _, status = devAgent(env, "", "wait", "w1", "--timeout", "30s")
		check(t, "wait settled again", status+" "+out, "0 idle\n")
		out, errOut, status = devAgent(env, "", "prompt", "w1", "--wait", "--stall", "30s", "--timeout", "1s", "slow")
		check(t, "a taken prompt, --timeout under --stall: neutral line, exit 0", status+" "+out+"|"+errOut,
			"0 working: still at it after 1s; wait again or read it\n|")
		out, _, status = devAgent(env, "", "wait", "w1", "--timeout", "30s")
		check(t, "wait settled once more", status+" "+out, "0 idle\n")
	})

	t.Run("permission prompt", func(t *testing.T) {
		devAgent(env, "", "prompt", "w1", "ask")
		out, _, status := devAgent(env, "", "wait", "w1", "--until", "waiting", "--timeout", "30s")
		check(t, "wait --until waiting", status+" "+out, "0 waiting\n")
		for _, args := range [][]string{{"prompt", "w1", "2"}, {"prompt", "w1", "--wait", "2"}} {
			_, errOut, status := devAgent(env, "", args...)
			check(t, strings.Join(args, " ")+" refused", status+" "+errOut,
				"1 ❌ agent is waiting for a decision (permission_prompt): read it and answer with send-keys\n")
		}
		devAgent(env, "", "send-keys", "w1", "y", "enter")
		out, _, status = devAgent(env, "", "wait", "w1", "--until", "idle", "--timeout", "30s")
		check(t, "answered", status+" "+out, "0 idle\n")
	})

	t.Run("stall", func(t *testing.T) {
		start := time.Now()
		_, errOut, status := devAgent(env, "", "prompt", "deaf", "--wait", "--stall", "1s", "anyone?")
		check(t, "stall exit", status, "3")
		check(t, "stall message", errOut, "❌ stalled: the agent never picked up the prompt within 1s\n")
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("❌ stall took %s", d)
		}
	})

	t.Run("send-keys", func(t *testing.T) {
		_, errOut, status := devAgent(env, "", "send-keys", "deaf", "x", ";", "enter")
		check(t, "send-keys", status+errOut, "0")
		waitFor(t, "keys read", func() bool {
			out, _, _ := devAgent(env, "", "read", "deaf", "--lines", "1")
			return out == "got: x;\n"
		})
	})

	t.Run("refusals", func(t *testing.T) {
		_, errOut, status := devAgent(append(env, "TMUX_PANE="+w1), "", "wait", "w1")
		check(t, "own pane", status+" "+errOut, "1 ❌ w1 is this agent's own pane\n")
		_, errOut, status = devAgent(env, "", "wait", "cx")
		check(t, "codex wait", status+" "+errOut, "1 ❌ agent has no hook state (Codex or Grok without its hooks): use read\n")
		_, errOut, status = devAgent(env, "", "get", "plain")
		check(t, "no agent", status+" "+errOut, "1 ❌ session \"plain\" has no agent pane\n")
		_, errOut, status = devAgent(env, "", "get", "w")
		check(t, "no prefix match", status+" "+errOut, "1 ❌ no session \"w\"\n")
	})
}

// A Codex pane with the dev state --codex hooks has a state: wait works and an approval request refuses prompts.
func TestAgentCodexHooks(t *testing.T) {
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n")
	s.T("new-session", "-d", "-s", "cx", sleeper(t, "codex"))
	env := s.scriptEnv()
	cwd := s.T("display", "-t", "=cx:", "-p", "#{pane_current_path}")
	hook := func(state, event string) {
		t.Helper()
		cmd := exec.Command(devBin, "state", "--codex", state)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"` + event + `","cwd":"` + cwd + `"}`)
		if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
			t.Fatalf("dev state --codex %s: %v %s", state, err, out)
		}
	}
	hook("idle", "SessionStart")
	out, _, _ := devAgent(env, "", "get", "cx")
	check(t, "codex state", strings.Join(strings.Split(out, "\t")[:4], " "), "cx "+s.T("display", "-t", "=cx:", "-p", "#{pane_id}")+" Codex idle")
	hook("waiting", "PermissionRequest")
	out, _, status := devAgent(env, "", "wait", "cx", "--until", "waiting", "--timeout", "5s")
	check(t, "codex wait", status+" "+out, "0 waiting\n")
	_, errOut, status := devAgent(env, "", "prompt", "cx", "yes")
	check(t, "codex approval refuses prompts", status+" "+errOut,
		"1 ❌ agent is waiting for a decision (PermissionRequest): read it and answer with send-keys\n")
}

func workerSettings() string {
	argv := agent.ClaudeArgv("", devBin)
	return argv[len(argv)-1]
}

// agentArgs is the argv of the processes under target's pane (on Linux the shell runs it in another
// sh), one per line.
func agentArgs(t *testing.T, d *devServer, target string) string {
	t.Helper()
	ps, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,args=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	type proc struct{ parent, args string }
	procs := map[string]proc{}
	for _, l := range strings.Split(string(ps), "\n") {
		if f := strings.Fields(l); len(f) > 2 {
			procs[f[0]] = proc{f[1], strings.Join(f[2:], " ")}
		}
	}
	under := map[string]bool{d.T("display", "-t", target, "-p", "#{pane_pid}"): true}
	var args []string
	for grew := true; grew; {
		grew = false
		for pid, p := range procs {
			if !under[pid] && under[p.parent] {
				under[pid], grew = true, true
				args = append(args, p.args)
			}
		}
	}
	return strings.Join(args, "\n")
}

// dev agent start opens a project detached, returns once the agent registered, and reuses the session.
// It skips the first-run restore, whose switch-client would move the user's client.
func TestAgentStart(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	// The layout's claude becomes the fake agent
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	dir := tempDir(t)
	env := d.scriptEnv(writeProjectWithAgents(t, "app", dir, "codex"))

	start := func() map[string]string {
		t.Helper()
		out, errOut, status := devAgent(env, "", "start", "app", "--json", "--timeout", "30s")
		if status != "0" {
			t.Fatalf("start: exit %s: %s", status, errOut)
		}
		var a map[string]string
		if err := json.Unmarshal([]byte(out), &a); err != nil {
			t.Fatalf("start output %q: %v", out, err)
		}
		return a
	}
	first := start()
	check(t, "agent", first["session"]+" "+first["agent"]+" "+first["state"]+" "+first["path"], "app Claude idle "+dir)
	check(t, "agent pane is the layout's claude", d.T("display", "-t", first["pane"], "-p", "#{window_index}.#{pane_index}"), "1.2")
	// Not from a pane: no @dev_started_by, so not a worker
	if args := agentArgs(t, d, first["pane"]); !strings.Contains(args, "pty-wrap --close-on-exit -- claude --remote-control=app") {
		t.Errorf("claude started from outside tmux not named app in Remote Control: %q", args)
	}
	// Made detached: wide enough for an agent pane beside the sidebar, whatever the sizes around
	for _, f := range []struct {
		format string
		least  int
	}{{"#{window_width}", 160}, {"#{window_height}", 40}, {"#{pane_width}", 30}} {
		if n, err := strconv.Atoi(d.T("display", "-t", first["pane"], "-p", f.format)); err != nil || n < f.least {
			t.Errorf("❌ detached %s = %d, %v; want at least %d", f.format, n, err, f.least)
		}
	}
	check(t, "client not switched", d.T("list-clients", "-F", "#{client_session}"), "boot")
	check(t, "no first-run restore", d.T("show-option", "-gqv", "@dev_restored"), "")
	second := start()
	check(t, "reused", second["pane"], first["pane"])
	check(t, "sessions", d.T("list-sessions", "-F", "#{session_name}"), "app\nboot")
	fromPane := append(env[:len(env):len(env)], "TMUX_PANE="+d.T("display", "-t", "=boot:", "-p", "#{pane_id}"))
	_, errOut, status := devAgent(fromPane, "", "start", "app", "--timeout", "30s")
	check(t, "a reused session no coordinator started", status+" "+errOut, "0 ⚠ app has no mark of a coordinator that started it, so dev gives it no standing rules: its brief carries what dev agent skill worker-rules-claude prints\n")
	out, errOut, status := devAgent(env, "", "start", "app", "--agent", "codex", "--timeout", "30s")
	check(t, "reused session running another agent", out+status+" "+errOut, "1 ❌ session app already runs Claude, not codex\n")

	// --model and --effort: a new session's claude starts with them; a session that exists takes only the ones it
	// started with
	out, errOut, status = devAgent(env, "", "start", "app", "--effort", "low", "--timeout", "30s")
	check(t, "an effort for a session started without one", out+status+" "+errOut,
		"1 ❌ session app was started without --effort, not with low: --model and --effort only apply to a new session\n")
	env = d.scriptEnv(writeProjects(t, [2]string{"app", dir}, [2]string{"fl", tempDir(t)}))
	out, errOut, status = devAgent(env, "", "start", "fl", "--agent", "grok", "--model", "sonnet", "--timeout", "30s")
	check(t, "a model for grok", out+status+" "+errOut, "1 ❌ --model and --effort only apply to Claude, Codex and agy, not --agent grok\n")
	if _, err := d.Try("has-session", "-t", "=fl:"); err == nil {
		t.Error("❌ refused start opened fl")
	}
	out, errOut, status = devAgent(env, "", "start", "fl", "--model", "sonnet", "--effort", "medium", "--json", "--timeout", "30s")
	var fl map[string]string
	if err := json.Unmarshal([]byte(out), &fl); err != nil || status != "0" {
		t.Fatalf("start with a model and effort: exit %s, %v: %q %q", status, err, out, errOut)
	}
	check(t, "start prints the model and effort", fl["model"]+" "+fl["effort"], "sonnet medium")
	if args := agentArgs(t, d, fl["pane"]); !strings.Contains(args, "pty-wrap --close-on-exit -- claude --model sonnet --effort medium --remote-control=fl") {
		t.Errorf("claude not started with the model and effort: %q", args)
	}
	check(t, "recorded on the session", d.T("show-option", "-qv", "-t", "=fl:", "@dev_model")+" "+d.T("show-option", "-qv", "-t", "=fl:", "@dev_effort"), "sonnet medium")
	out, errOut, status = devAgent(env, "", "start", "fl", "--model", "sonnet", "--effort", "medium", "--json", "--timeout", "30s")
	var again map[string]string
	if err := json.Unmarshal([]byte(out), &again); err != nil || status != "0" || again["pane"] != fl["pane"] {
		t.Errorf("a retried start with the same model and effort: exit %s, %v: %q %q, want the session reused", status, err, out, errOut)
	}
	out, errOut, status = devAgent(env, "", "start", "fl", "--model", "sonnet", "--effort", "high", "--timeout", "30s")
	check(t, "another effort for the session", out+status+" "+errOut,
		"1 ❌ session fl was started with --effort medium, not high: --model and --effort only apply to a new session\n")
	out, _, _ = devAgent(env, "", "list", "--json")
	check(t, "list --json shows them only where given", fmt.Sprint(strings.Count(out, `"model": "sonnet"`), strings.Count(out, `"effort": "medium"`),
		strings.Count(out, `"model"`), strings.Count(out, `"effort"`)), "1 1 1 1")

	repo := newRepo(t, "", "")
	env = d.scriptEnv(append(gitEnv, writeProjects(t, [2]string{"repo", repo}))...)
	out, errOut, status = devAgent(env, "", "start", "repo", "feature/x", "--json", "--timeout", "30s")
	var wt map[string]string
	if err := json.Unmarshal([]byte(out), &wt); err != nil || status != "0" {
		t.Fatalf("start worktree: exit %s, %v: %q %q", status, err, out, errOut)
	}
	check(t, "worktree agent", wt["session"]+" "+wt["path"], "repo-feature-x "+filepath.Join(repo, ".claude/worktrees/feature/x"))
	check(t, "worktree: client not switched", d.T("list-clients", "-F", "#{client_session}"), "boot")

	// --agent codex: the worker's pane runs codex, which counts as registered without a hook
	if err := os.Rename(sleeper(t, "codex"), filepath.Join(stubs, "codex")); err != nil {
		t.Fatal(err)
	}
	boss := d.T("display", "-t", "=boot:", "-p", "#{pane_id}")
	env = append(d.scriptEnv(writeProjectWithAgents(t, "cx", tempDir(t), "codex")), "TMUX_PANE="+boss)
	out, errOut, status = devAgent(env, "", "start", "cx", "--agent", "codex", "--json", "--timeout", "30s")
	var cx map[string]string
	if err := json.Unmarshal([]byte(out), &cx); err != nil || status != "0" {
		t.Fatalf("start codex: exit %s, %v: %q %q", status, err, out, errOut)
	}
	check(t, "codex agent", cx["session"]+" "+cx["agent"]+" "+cx["started_by"], "cx Codex boot")
	check(t, "codex pane is the layout's agent pane", d.T("display", "-t", cx["pane"], "-p", "#{window_index}.#{pane_index}"), "1.2")
	out, _, _ = devAgent(env, "", "list", "--mine")
	check(t, "codex worker in --mine", strings.Split(out, "\t")[0], "cx")

	// --agent codex with --model and --effort: checked against its model catalog, passed as -m and a config
	// override, recorded on the session
	if err := os.Rename(codexStub(t), filepath.Join(stubs, "codex")); err != nil {
		t.Fatal(err)
	}
	env = append(d.scriptEnv(writeProjectWithAgents(t, "cm", tempDir(t), "codex")), "TMUX_PANE="+boss)
	out, errOut, status = devAgent(env, "", "start", "cm", "--agent", "codex", "--model", "gpt-x", "--timeout", "30s")
	check(t, "a model codex doesn't list", out+status+" "+errOut, "1 ❌ unknown --model \"gpt-x\" for codex, want one codex debug models lists: gpt-a, gpt-b\n")
	out, errOut, status = devAgent(env, "", "start", "cm", "--agent", "codex", "--model", "gpt-b", "--effort", "ultra", "--timeout", "30s")
	check(t, "an effort the model doesn't take", out+status+" "+errOut, "1 ❌ --model gpt-b doesn't take --effort ultra, want low, medium\n")
	if _, err := d.Try("has-session", "-t", "=cm:"); err == nil {
		t.Error("❌ refused codex start opened cm")
	}
	out, errOut, status = devAgent(env, "", "start", "cm", "--agent", "codex", "--model", "gpt-a", "--effort", "ultra", "--json", "--timeout", "30s")
	var cm map[string]string
	if err := json.Unmarshal([]byte(out), &cm); err != nil || status != "0" {
		t.Fatalf("start codex with a model and effort: exit %s, %v: %q %q", status, err, out, errOut)
	}
	check(t, "codex start prints the model and effort", cm["agent"]+" "+cm["model"]+" "+cm["effort"], "Codex gpt-a ultra")
	if args := agentArgs(t, d, cm["pane"]); !strings.Contains(args, "codex -m gpt-a -c model_reasoning_effort=ultra") {
		t.Errorf("codex not started with the model and effort: %q", args)
	} else if !strings.Contains(args, `-c developer_instructions="[dev] Standing rules for a worker that a boss started.`) {
		t.Errorf("codex worker not started with its standing rules: %q", args)
	}
	out, _, _ = devAgent(env, "", "get", "cm", "--json")
	var got map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("get cm: %v: %q", err, out)
	}
	check(t, "codex get --json shows them", got["model"]+" "+got["effort"], "gpt-a ultra")
	out, errOut, status = devAgent(env, "", "start", "cm", "--agent", "codex", "--effort", "low", "--timeout", "30s")
	check(t, "another effort for the codex session", out+status+" "+errOut,
		"1 ❌ session cm was started with --effort ultra, not low: --model and --effort only apply to a new session\n")
	out, errOut, status = devAgent(env, "", "start", "cm", "--agent", "codex", "--model", "gpt-a", "--json", "--timeout", "30s")
	if err := json.Unmarshal([]byte(out), &got); err != nil || status != "0" || got["pane"] != cm["pane"] {
		t.Errorf("a retried codex start with the same model: exit %s, %v: %q %q, want the session reused", status, err, out, errOut)
	}
	env = append(d.scriptEnv(writeProjectWithAgents(t, "ce", tempDir(t), "codex")), "TMUX_PANE="+boss)
	out, errOut, status = devAgent(env, "", "start", "ce", "--agent", "codex", "--effort", "high", "--timeout", "30s")
	check(t, "a new codex session's effort without a model", out+status+" "+errOut,
		"1 ❌ --effort for --agent codex needs --model: each model takes its own efforts\n")
	if _, err := d.Try("has-session", "-t", "=ce:"); err == nil {
		t.Error("❌ refused codex start opened ce")
	}

	// --agent grok: like codex, registered once grok runs
	if err := os.Rename(sleeper(t, "grok"), filepath.Join(stubs, "grok")); err != nil {
		t.Fatal(err)
	}
	env = append(d.scriptEnv(writeProjectWithAgents(t, "gk", tempDir(t), "grok")), "TMUX_PANE="+boss)
	out, errOut, status = devAgent(env, "", "start", "gk", "--agent", "grok", "--json", "--timeout", "30s")
	var gk map[string]string
	if err := json.Unmarshal([]byte(out), &gk); err != nil || status != "0" {
		t.Fatalf("start grok: exit %s, %v: %q %q", status, err, out, errOut)
	}
	check(t, "grok agent", gk["session"]+" "+gk["agent"]+" "+gk["started_by"], "gk Grok boot")
}

// A start whose layout fails after its session opened still marks it as the caller's worker, and the start run again
// keeps that.
func TestAgentStartLayoutFails(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	boss := d.T("display", "-t", "=boot:", "-p", "#{pane_id}")
	env := append(d.scriptEnv(writeProjects(t, [2]string{"app", tempDir(t)})), "TMUX_PANE="+boss)
	// The layout types into window 1, which a new session then lacks
	d.T("set-option", "-g", "base-index", "5")
	_, errOut, status := devAgent(env, "", "start", "app", "--timeout", "1s")
	check(t, "the layout fails", status+" "+strconv.FormatBool(strings.Contains(errOut, "can't find window")), "1 true")
	by := d.T("show-option", "-qv", "-t", "=app:", "@dev_started_by")
	check(t, "its session is the caller's worker", by, d.T("display", "-t", "=boot:", "-p", "#{session_id}"))
	_, _, status = devAgent(env, "", "start", "app", "--timeout", "1s")
	check(t, "run again, with no agent in it", status, "2")
	check(t, "still the caller's worker", d.T("show-option", "-qv", "-t", "=app:", "@dev_started_by"), by)
}

func TestAgentReady(t *testing.T) {
	d := newDevServer(t, "")
	pane := d.T("display", "-t", "=boot:", "-p", "#{pane_id}")
	running := d.T("display", "-t", pane, "-p", "#{pane_current_command}")
	for _, tt := range []struct{ name, state, cmd, want string }{
		{"no state", "", "", "idle " + running},
		{"a hook's state", "working", running, "working " + running},
		{"a gone process's state", "working", "gone", "idle " + running},
	} {
		d.T("set-option", "-p", "-t", pane, "@agent_state", tt.state)
		d.T("set-option", "-p", "-t", pane, "@agent_cmd", tt.cmd)
		if err := agent.Ready(d.tmux, pane); err != nil {
			t.Fatal(err)
		}
		check(t, tt.name, d.T("display", "-t", pane, "-p", "#{@agent_state} #{@agent_cmd}"), tt.want)
	}
}
