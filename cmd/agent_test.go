package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/tmux"
)

func TestAgentListNoServer(t *testing.T) {
	old := listRunningAgents
	t.Cleanup(func() { listRunningAgents = old })
	failure := &tmux.Error{Args: []string{"list-panes", "-a", "-F", "format"}, Stderr: "no server running on /tmp/test", Err: errors.New("exit status 1")}
	listRunningAgents = func(*tmux.Client) ([]control.Agent, error) { return nil, failure }
	for args, want := range map[string]string{"agent list": "", "agent list --json": "[]\n"} {
		out, warn, err := execute(t, "", strings.Fields(args)...)
		if err != nil || out != want || warn != "dev agent list: no tmux server running: no agents\n" {
			t.Errorf("%s: %q, %q, %v", args, out, warn, err)
		}
	}
	if _, _, err := execute(t, "", "agent", "list", "--mine"); !errors.Is(err, failure) {
		t.Errorf("--mine: %v, want the tmux error", err)
	}
	failure.Stderr = "permission denied"
	if _, _, err := execute(t, "", "agent", "list"); !errors.Is(err, failure) {
		t.Errorf("permission denied: %v, want the tmux error", err)
	}
}

func TestExitCode(t *testing.T) {
	for err, want := range map[error]int{
		errors.New("boom"):                      1,
		fmt.Errorf("x: %w", control.ErrTimeout): exitTimeout,
		fmt.Errorf("x: %w", control.ErrStalled): exitStalled,
	} {
		if got := exitCode(err); got != want {
			t.Errorf("exitCode(%v) = %d, want %d", err, got, want)
		}
	}
}

func TestTimedOut(t *testing.T) {
	working := control.Status{State: agent.Working, StateCmd: "claude", Command: "claude"}
	waiting := control.Status{State: agent.Waiting, StateCmd: "claude", Command: "claude"}
	run := func(st control.Status, err error) (string, bool) {
		var out strings.Builder
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		handled := timedOut(cmd, st, err, 100*time.Second)
		return out.String(), handled
	}
	timeout := fmt.Errorf("%w after 1m40s", control.ErrTimeout)
	out, handled := run(working, timeout)
	if want := "working: still at it after 1m40s; wait again or read it\n"; out != want || !handled {
		t.Errorf("timedOut(working) = %q, %v, want %q, handled (exit 0)", out, handled, want)
	}
	// Not working (a prompt nobody picked up, a dialog): the caller keeps the error, exit 2
	if out, handled := run(waiting, timeout); handled || out != "" || exitCode(timeout) != exitTimeout {
		t.Errorf("timedOut(waiting) = %v, %q; want it left to the caller, exit 2", handled, out)
	}
	for _, err := range []error{errors.New("boom"), fmt.Errorf("x: %w", control.ErrStalled)} {
		if out, handled := run(working, err); handled || out != "" {
			t.Errorf("timedOut(%v) = %v, %q; want it left to the caller and silent", err, handled, out)
		}
	}
}

func TestAgentSkill(t *testing.T) {
	if out, _, err := execute(t, "", "agent", "skill", "--help"); err != nil || !strings.Contains(out, "|draft-reply|") {
		t.Errorf("agent skill --help = %q, %v, want draft-reply in usage", out, err)
	}
	for _, tt := range []struct {
		args []string
		name string
	}{
		{[]string{"agent", "skill"}, "dev-agents"},
		{[]string{"agent", "skill", "dev-agents"}, "dev-agents"},
		{[]string{"agent", "skill", "desktop-boss"}, "desktop-boss"},
	} {
		out, _, err := execute(t, "", tt.args...)
		if err != nil || !strings.HasPrefix(out, "---\nname: "+tt.name+"\n") {
			t.Errorf("dev %q = %.40q, %v, want skill %s", tt.args, out, err, tt.name)
		}
	}
	// The manager's section is its own skill: a boss's dev-agents leaves it out
	boss, _, err := execute(t, "", "agent", "skill")
	if err != nil || strings.Contains(boss, "**You manage, the bosses work.**") || !strings.Contains(boss, "`dev agent skill dev-agents-manager`") || !strings.Contains(boss, "\n## Messages between bosses\n") {
		t.Errorf("agent skill = %v, want it without the manager section, pointing to it, the sections after it kept", err)
	}
	manager, _, err := execute(t, "", "agent", "skill", "dev-agents-manager")
	if err != nil || !strings.HasPrefix(manager, "## Manager\n") || !strings.Contains(manager, "**You manage, the bosses work.**") || strings.Contains(manager, "## Messages between bosses") {
		t.Errorf("agent skill dev-agents-manager = %.60q, %v, want the manager section alone", manager, err)
	}
	for name, kind := range map[string]string{"worker-rules": "", "worker-rules-claude": "claude", "worker-rules-agy": "agy", "worker-rules-codex": "codex"} {
		if out, _, err := execute(t, "", "agent", "skill", name); err != nil || out != skill.WorkerRules(kind)+"\n" {
			t.Errorf("agent skill %s = %q, %v", name, out, err)
		}
	}
	if out, _, err := execute(t, "", "agent", "skill", "second-reader"); err != nil || !strings.Contains(out, "Prompt template") {
		t.Errorf("agent skill second-reader = %.40q, %v", out, err)
	}
	if out, _, err := execute(t, "", "agent", "skill", "draft-reply"); err != nil || !strings.Contains(out, "dev todo ask --type draft") {
		t.Errorf("agent skill draft-reply = %.40q, %v", out, err)
	}
	if out, _, err := execute(t, "", "agent", "skill", "panes-and-memory"); err != nil || !strings.Contains(out, "## Codex panes") || !strings.Contains(out, "## agy panes") || !strings.Contains(out, "## Shared memory and rules") {
		t.Errorf("agent skill panes-and-memory = %.60q, %v", out, err)
	}
	if _, _, err := execute(t, "", "agent", "skill", "boss"); err == nil || err.Error() != `unknown skill "boss", want dev-agents, dev-agents-manager, panes-and-memory, desktop-boss, second-reader, draft-reply, list-cleaner, worker-rules, worker-rules-claude, worker-rules-agy or worker-rules-codex` {
		t.Errorf("agent skill boss = %v, want an unknown-skill error", err)
	}
}

// "-" with nothing on stdin is refused before any target is looked up; other text goes on to the lookup.
func TestAgentPromptDash(t *testing.T) {
	const empty = `empty prompt: "-" reads it from stdin, which had no text`
	for _, stdin := range []string{"", " \n\n"} {
		for _, args := range [][]string{{"agent", "prompt", "app", "-"}, {"agent", "prompt", "app", "-", "--kind", "work", "--command", "Go"}} {
			if _, _, err := execute(t, stdin, args...); err == nil || err.Error() != empty {
				t.Errorf("%q with stdin %q = %v, want %q", args, stdin, err, empty)
			}
		}
	}
	if _, _, err := execute(t, "Fix it", "agent", "prompt", "no-such-agent", "-"); err == nil || err.Error() == empty {
		t.Errorf("- with text = %v, want the missing agent's error", err)
	}
}

func TestAgentArgs(t *testing.T) {
	for _, tt := range []struct {
		args []string
		err  string
	}{
		{[]string{"agent", "get"}, "accepts 1 arg(s), received 0"},
		{[]string{"agent", "send-keys", "app"}, "requires at least 2 arg(s), only received 1"},
		{[]string{"agent", "prompt"}, "requires at least 1 arg(s), only received 0"},
		{[]string{"agent", "start"}, "requires <project> [worktree], or --from <worker>"},
		{[]string{"agent", "start", "app", "a", "b"}, "accepts between 0 and 2 arg(s), received 3"},
		{[]string{"agent", "start", "app", "fix-2", "--from", "app-fix"}, "--from takes no <project> or [worktree]: the new session takes app-fix's"},
		{[]string{"agent", "start", "app", "--from", "app-fix"}, "--from takes no <project> or [worktree]: the new session takes app-fix's"},
		{[]string{"agent", "start", "--from", "app-fix", "--agent", "codex", "--effort", "minimal"}, `unknown --effort "minimal", want low, medium, high, xhigh, max, ultra`},
		{[]string{"agent", "start", "--from", "app-fix", "--effort", "ultra"}, `unknown --effort "ultra", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "--from", "app-fix", "--model", "a b"}, `invalid --model "a b", want a model alias or id`},
		{[]string{"agent", "close"}, "accepts 1 arg(s), received 0"},
		{[]string{"agent", "start", "app", ""}, "empty worktree name"},
		{[]string{"agent", "start", "app", "--agent", "gemini"}, `unknown --agent "gemini", want claude, codex, agy or opencode`},
		{[]string{"agent", "start", "app", "--agent", "grok"}, `unknown --agent "grok", want claude, codex, agy or opencode`},
		{[]string{"agent", "start", "app", "--effort", "ultra"}, `unknown --effort "ultra", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "app", "--effort", ""}, `unknown --effort "", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "app", "--model", ""}, `invalid --model "", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "son net"}, `invalid --model "son net", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "a\tb"}, `invalid --model "a\tb", want a model alias or id`},
		{[]string{"agent", "start", "app", "--agent", "agy", "--effort", "ultra"}, `unknown --effort "ultra", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "app", "--agent", "codex", "--effort", "minimal"}, `unknown --effort "minimal", want low, medium, high, xhigh, max, ultra`},
		{[]string{"agent", "start", "app", "--agent", "codex", "--model", "-x"}, `invalid --model "-x", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "a\x1bb"}, `invalid --model "a\x1bb", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "opus;"}, `invalid --model "opus;", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model=--resume"}, `invalid --model "--resume", want a model alias or id`},
		{[]string{"agent", "start", "app", "--agent", "opencode", "--effort", "high"}, "--effort: OpenCode workers run the plan model's own level; give --model alone"},
		{[]string{"boss", "--agent", "opencode"}, `unknown --agent "opencode" for a boss, want claude, codex or agy`},
		{[]string{"boss", "--model", ";"}, `invalid --model ";", want a model alias or id`},
		{[]string{"boss", "--effort", "ultra"}, `unknown --effort "ultra", want low, medium, high, xhigh, max`},
		{[]string{"boss", "--model", " "}, `invalid --model " ", want a model alias or id`},
		{[]string{"agent", "wait", "app", "--until", "done"}, `unknown --until "done", want idle, waiting or settled`},
		{[]string{"agent", "list", "--boss", "herd"}, "--boss needs --mine"},
	} {
		if _, _, err := execute(t, "", tt.args...); err == nil || err.Error() != tt.err {
			t.Errorf("dev %q = %v, want %q", tt.args, err, tt.err)
		}
	}
}

func TestRemovedAgentConfig(t *testing.T) {
	for _, tt := range []struct {
		name, setting, want string
	}{
		{"agents", `agents = ["grok"]`, `unknown agent "grok" in the project's agents entry in projects.toml, want codex, agy`},
		{"models", "[project.models]\ngrok = [\"grok-4.7\"]", `unknown agent "grok" in allowed models, want claude, codex, agy`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withConfig(t, "[[project]]\nname = \"app\"\npath = \"/app\"\n"+tt.setting+
				"\n[[project]]\nname = \"other\"\npath = \"/other\"\n")
			if _, _, err := execute(t, "", "agent", "pick", "app", "--kind", "feature", "--no-quota"); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("pick app = %v, want %q", err, tt.want)
			}
			if out, _, err := execute(t, "", "agent", "pick", "other", "--kind", "feature", "--no-quota"); err != nil || !strings.HasPrefix(out, "feature (normal): claude ") {
				t.Errorf("pick other = %q, %v, want a Claude pick", out, err)
			}
		})
	}
}

func TestCheckStartAccepts(t *testing.T) {
	for _, args := range [][]string{nil, {"--model", "claude-opus-5-5[1m]", "--effort", "max"}, {"--model", "arn:aws:bedrock:us-east-1:1:inference-profile/x"}, {"--effort", "low"}} {
		var start agent.Start
		cmd := &cobra.Command{}
		addStartFlags(cmd, &start, "x")
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		if err := checkStart(cmd, start, agent.Efforts); err != nil {
			t.Errorf("checkStart(%q) = %v, want none", args, err)
		}
	}
}

func TestCheckCodexStart(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	stub := func(script string) {
		if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub(`[ "$1 $2" = "debug models" ] || exit 9
echo '{"models":[{"slug":"gpt-a","supported_reasoning_levels":[{"effort":"low"},{"effort":"ultra"}]},{"slug":"gpt-b","supported_reasoning_levels":[{"effort":"medium"}]},{"slug":"gpt-c","supported_reasoning_levels":[]}]}'`)
	for _, tt := range []struct {
		start agent.Start
		err   string
	}{
		{agent.Start{Model: "gpt-a"}, ""},
		{agent.Start{Model: "gpt-a", Effort: "ultra"}, ""},
		{agent.Start{Model: "gpt-x", Effort: "low"}, `unknown --model "gpt-x" for codex, want one codex debug models lists: gpt-a, gpt-b, gpt-c`},
		{agent.Start{Model: "gpt-c"}, ""},
		{agent.Start{Model: "gpt-c", Effort: "low"}, "--model gpt-c takes no --effort"},
		{agent.Start{Model: "gpt-b", Effort: "ultra"}, "--model gpt-b doesn't take --effort ultra, want medium"},
	} {
		if err := checkCodexStart(tt.start, time.Minute); fmt.Sprint(err) != cmp.Or(tt.err, "<nil>") {
			t.Errorf("checkCodexStart(%+v) = %v, want %q", tt.start, err, tt.err)
		}
	}
	stub("echo 'not logged in' >&2; exit 1")
	if err := checkCodexStart(agent.Start{Model: "gpt-a"}, time.Minute); fmt.Sprint(err) != "checking --model and --effort: codex debug models: not logged in" {
		t.Errorf("checkCodexStart with a failing catalog = %v, want its stderr", err)
	}
	stub("echo '{\"models\":[]}'")
	if err := checkCodexStart(agent.Start{Model: "gpt-a"}, time.Minute); fmt.Sprint(err) != "agent: codex model catalog lists no models" {
		t.Errorf("checkCodexStart with an empty catalog = %v, want an error", err)
	}
	stub("exec sleep 5")
	if err := checkCodexStart(agent.Start{Model: "gpt-a"}, 100*time.Millisecond); fmt.Sprint(err) != "checking --model and --effort: codex debug models didn't answer within 100ms" {
		t.Errorf("checkCodexStart with a stuck catalog = %v, want a timeout", err)
	}
}

func TestShellLine(t *testing.T) {
	if got, want := shellLine([]string{"dev", "agent", "start", "My App", "fix", "--boss", "it's"}), `dev agent start 'My App' fix --boss 'it'\''s'`; got != want {
		t.Errorf("shellLine = %s, want %s", got, want)
	}
}

// Only an enabled dev state --agy hook counts, per event: a Stop alone would record no turn's start.
func TestAgyStateHooks(t *testing.T) {
	tests := []struct {
		name, file string
		want       []string
	}{
		{"start and end", `{"dev": {"PreInvocation": [{"type": "command", "command": "dev state --agy working"}],
			"Stop": [{"type": "command", "command": "dev state --agy idle"}]}}`, []string{"PreInvocation", "Stop"}},
		{"in matchers", `{"dev": {"PreToolUse": [{"matcher": "*", "hooks": [{"command": "dev state --agy working"}]}]}}`, []string{"PreToolUse"}},
		{"disabled hook", `{"dev": {"Stop": [{"command": "dev state --agy idle", "enabled": false}]}}`, nil},
		{"disabled matcher", `{"dev": {"PreToolUse": [{"matcher": "*", "enabled": false, "hooks": [{"command": "dev state --agy working"}]}]}}`, nil},
		{"another command", `{"log": {"Stop": [{"command": "logger stop"}]}}`, nil},
		{"a schema key and a hook of another shape", `{"$schema": "x", "dev": {"PreInvocation": [{"command": 1}, {"command": "dev state --agy working"}]}}`, []string{"PreInvocation"}},
		{"a group's enabled flag beside its events", `{"dev": {"enabled": true, "Stop": [{"command": "dev state --agy idle"}]},
			"old": {"enabled": false, "Stop": [{"command": "dev state --agy idle"}]}}`, []string{"Stop"}},
		{"a disabled group", `{"dev": {"enabled": false, "Stop": [{"command": "dev state --agy idle"}]}}`, nil},
	}
	for _, tt := range tests {
		got, err := agyStateHooks([]byte(tt.file))
		slices.Sort(got)
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: agyStateHooks = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	for _, file := range []string{`{"dev": `, `null`} {
		if _, err := agyStateHooks([]byte(file)); err == nil {
			t.Errorf("%s: no error", file)
		}
	}
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(dir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]bool{
		`{"dev": {"Stop": [{"command": "dev state --agy idle"}]}}`:                                                            false,
		`{"dev": {"PreInvocation": [{"command": "dev state --agy working"}], "Stop": [{"command": "dev state --agy idle"}]}}`: true,
	} {
		if err := os.WriteFile(filepath.Join(dir, ".agents", "hooks.json"), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := agyHooked(dir); got != want || err != nil {
			t.Errorf("agyHooked(%s) = %v, %v; want %v", file, got, err, want)
		}
	}
}

func TestAgyHookedBroken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Join(dir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agents", "hooks.json"), []byte("// a comment\n{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if hooked, err := agyHooked(dir); hooked || err == nil || !strings.Contains(err.Error(), "hooks.json") {
		t.Errorf("agyHooked(a broken file) = %v, %v; want false and why", hooked, err)
	}
}

// A message over the limit is refused before the boss, the pane or the hand-on gate are looked at; --help says the limit.
func TestMessageLimit(t *testing.T) {
	if _, _, err := execute(t, "", "agent", "message", "boss-a", strings.Repeat("x", 1501)); err == nil || !strings.Contains(err.Error(), "at most 1500") {
		t.Errorf("err = %v, want the limit", err)
	}
	if _, _, err := execute(t, "", "agent", "reply", "m1", strings.Repeat("x", 1501)); err == nil || !strings.Contains(err.Error(), "at most 1500") {
		t.Errorf("reply: err = %v, want the limit", err)
	}
	if help := run(t, "", "agent", "message", "--help"); !strings.Contains(help, "at most 1500 characters") {
		t.Errorf("help lacks the limit: %q", help)
	}
}

// A message or reply of - is stdin's text, checked as an argument is; empty stdin is refused.
func TestMessageStdin(t *testing.T) {
	for _, args := range [][]string{{"agent", "message", "boss-a", "-"}, {"agent", "reply", "m1", "-"}} {
		for _, tt := range []struct{ stdin, want string }{
			{"", "stdin is empty"},
			{" \n\n", "stdin is empty"},
			{strings.Repeat("x", 1501) + "\n", "message too long (1501 characters"},
			{"short" + strings.Repeat("\n", 64<<10) + "the rest", "stdin is over 65536 bytes"},
		} {
			if _, _, err := execute(t, tt.stdin, args...); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%v with %d bytes on stdin: %v, want %q", args, len(tt.stdin), err, tt.want)
			}
		}
	}
}

// reply closes the thread unless --more; --done stays accepted, but not with --more.
func TestReplyFlags(t *testing.T) {
	if _, _, err := execute(t, "", "agent", "reply", "m1", "ok", "--more", "--done"); err == nil || !strings.Contains(err.Error(), "none of the others can be") {
		t.Errorf("--more --done: err = %v, want refused", err)
	}
	if _, _, err := execute(t, "", "agent", "reply", "m1", "ok", "--done=false"); err == nil || !strings.Contains(err.Error(), "use --more") {
		t.Errorf("--done=false: err = %v, want refused", err)
	}
	if help := run(t, "", "agent", "reply", "--help"); !strings.Contains(help, "A reply closes the thread") || !strings.Contains(help, "--more") {
		t.Errorf("help = %q", help)
	}
}

// prompt --help names the agents --wait works for.
func TestPromptWaitHelp(t *testing.T) {
	if help := run(t, "", "agent", "prompt", "--help"); strings.Contains(help, "--wait (Claude only)") || !strings.Contains(help, "Claude, Codex; agy") {
		t.Errorf("help = %q", help)
	}
}

func TestCodexUnhooked(t *testing.T) {
	hook := `{"hooks":[{"command":"$HOME/go/bin/dev state --codex working"}]}`
	both := `{"hooks":{"UserPromptSubmit":[` + hook + `],"Stop":[` + hook + `]}}`
	workers := []string{"UserPromptSubmit", "Stop"}
	tests := []struct {
		name, file, config string // config: the events config.toml trusts; " off" turns the last one off
		events             []string
		want               string // the start of the reason, "" when hooked
		bad                bool
	}{
		{"trusted", both, "user_prompt_submit stop", workers, "", false},
		{"no Stop", `{"hooks":{"UserPromptSubmit":[` + hook + `]}}`, "user_prompt_submit", workers, "codex runs no dev state --codex hooks (see the README's Codex state) on Stop", false},
		{"a boss needs SessionStart", both, "user_prompt_submit stop", append(workers, "SessionStart"), "codex runs no dev state --codex hooks (see the README's Codex state) on SessionStart", false},
		{"listed, not trusted", both, "user_prompt_submit", workers, "codex doesn't trust, or has turned off, the dev state --codex hooks on Stop", false},
		{"turned off", both, "user_prompt_submit stop off", workers, "codex doesn't trust, or has turned off, the dev state --codex hooks on Stop", false},
		{"other command", `{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"x"}]}]}}`, "", workers, "codex runs no", false},
		{"not JSON", `{`, "", workers, "", true},
		{"missing", "", "", workers, "codex runs no", false},
		{"trust is for the hook's place", `{"hooks":{"Stop":[{"hooks":[{"command":"x"}]},` + hook + `]}}`, "stop", []string{"Stop"}, "codex doesn't trust", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", t.TempDir())
			file := filepath.Join(home, "hooks.json")
			if tt.file != "" {
				writeTestFile(t, file, tt.file)
			}
			events, off := strings.CutSuffix(tt.config, " off")
			config := codexTrust(file, strings.Fields(events)...)
			if off {
				config += "enabled = false\n"
			}
			writeTestFile(t, filepath.Join(home, "config.toml"), config)
			why, err := codexUnhooked(shellFake("/bin/sh", home), io.Discard, t.TempDir(), tt.events...)
			if (err != nil) != tt.bad || !strings.HasPrefix(why, tt.want) || (tt.want == "") != (why == "") {
				t.Errorf("codexUnhooked = %q, %v; want %q, error %v", why, err, tt.want, tt.bad)
			}
		})
	}
}

// The CODEX_HOME the agent's login shell sets wins over dev's, and a trusted project's hooks count, a linked
// worktree reading the main checkout's.
func TestCodexUnhookedHomeAndProject(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hooks := `{"hooks":{"Stop":[{"hooks":[{"command":"dev state --codex idle"}]}]}}`
	home, repo, wt := filepath.Join(tmp, "home"), filepath.Join(tmp, "repo"), filepath.Join(tmp, "wt")
	shell := filepath.Join(tmp, "shell")
	writeTestFile(t, shell, "#!/bin/sh\necho rc noise\nexport CODEX_HOME="+home+"\nexec /bin/sh -c \"$4\"\n")
	if err := os.Chmod(shell, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", filepath.Join(tmp, "devs-own"))
	for _, args := range [][]string{{"init", "-q", repo}, {"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "i"}, {"-C", repo, "worktree", "add", "-q", wt}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v %s", args, err, out)
		}
	}
	file := filepath.Join(repo, ".codex", "hooks.json")
	writeTestFile(t, file, hooks)
	if err := os.MkdirAll(filepath.Join(wt, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := codexTrust(file, "stop")
	project := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", repo)
	for _, tt := range []struct {
		name, config string
		hooked       bool
	}{
		{"untrusted project", state, false},
		{"trusted project", state + project, true},
		{"the worktree untrusted by name", state + project + fmt.Sprintf("[projects.%q]\ntrust_level = \"untrusted\"\n", wt), false},
	} {
		writeTestFile(t, filepath.Join(home, "config.toml"), tt.config)
		dirs := []string{repo, wt}
		if strings.Contains(tt.name, "by name") {
			dirs = dirs[1:]
		}
		for _, dir := range dirs {
			why, err := codexUnhooked(shellFake(shell, "/tmux-s"), io.Discard, dir, "Stop")
			if err != nil || (why == "") != tt.hooked {
				t.Errorf("%s in %s: %q, %v; want hooked %v", tt.name, dir, why, err, tt.hooked)
			}
		}
	}
}

func TestPlainCodexRules(t *testing.T) {
	cfg, home, dir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if file, err := codexSessionRules(nil, io.Discard, dir, ""); err != nil || file != "" {
		t.Fatalf("without global rules: %q, %v", file, err)
	}
	path := filepath.Join(cfg, "dev/memory/_global/AGENTS.md")
	start := func(project string) (string, error) {
		return codexSessionRules(shellFake("/bin/sh", home), io.Discard, dir, project)
	}
	writeTestFile(t, filepath.Join(home, "config.toml"), "broken")
	writeTestFile(t, path, "global marker")
	if _, err := start(""); err == nil || !strings.Contains(err.Error(), "config.toml") {
		t.Fatalf("broken config: %v", err)
	}
	writeTestFile(t, filepath.Join(home, "config.toml"), "developer_instructions = 'own'")
	native := filepath.Join(home, "AGENTS.md")
	writeTestFile(t, native, "global marker")
	if file, err := start(""); err != nil || file != "" {
		t.Fatalf("native copy: %q, %v", file, err)
	}
	file, err := start("app")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(file); err != nil || strings.Contains(string(data), "global marker") || !strings.Contains(string(data), "own") {
		t.Fatalf("worker with native copy: %v", err)
	}
	writeTestFile(t, path, strings.Repeat("x", 32769))
	if _, err := start(""); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("oversize rules: %v", err)
	}
}

// Both plain sessions and workers preserve the nearest trusted config.toml's developer instructions.
func TestCodexWorkerRules(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	const global = "The violet heron counts 734 lanterns.\n"
	writeTestFile(t, filepath.Join(tmp, "config/dev/memory/_global/AGENTS.md"), global)
	home, repo, wt := filepath.Join(tmp, "home"), filepath.Join(tmp, "repo"), filepath.Join(tmp, "wt")
	for _, args := range [][]string{{"init", "-q", repo}, {"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "i"}, {"-C", repo, "worktree", "add", "-q", wt}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %q: %v %s", args, err, out)
		}
	}
	trust := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", repo)
	set := func(v string) string { return fmt.Sprintf("developer_instructions = %q\n", v) }
	for _, tt := range []struct{ name, home, repo, wt, want string }{
		{"none set", trust, "", "", ""},
		{"the user's", set("say \"hi\" $HOME"), "", "", "say \"hi\" $HOME\n\n"},
		{"an untrusted project's don't count", set("mine"), "", set("theirs"), "mine\n\n"},
		{"a trusted worktree's own win, not the main checkout's", set("mine") + trust, set("main"), set("theirs"), "theirs\n\n"},
		{"a project without any keeps the user's", set("mine") + trust, "", "model = \"m\"\n", "mine\n\n"},
		{"a project's empty ones replace the user's", set("mine") + trust, "", set(""), ""},
	} {
		writeTestFile(t, filepath.Join(home, "config.toml"), tt.home)
		writeTestFile(t, filepath.Join(repo, ".codex", "config.toml"), tt.repo)
		writeTestFile(t, filepath.Join(wt, ".codex", "config.toml"), tt.wt)
		file, err := codexSessionRules(shellFake("/bin/sh", home), io.Discard, wt, "app")
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var got struct{ V string }
		if _, err := toml.Decode("v = "+string(raw), &got); err != nil || got.V != tt.want+global+"\n\n"+skill.WorkerRules(agent.Codex)+"\n\n"+inbox.CodexWorkerMemoryRule("app") {
			t.Errorf("%s: %q, %v; want %q before the rules", tt.name, got.V, err, tt.want)
		}
		if !strings.Contains(got.V, `fork_turns: "none"`) || !strings.Contains(got.V, "spawn_agent") {
			t.Errorf("%s: codex worker rules missing spawn_agent fork_turns rule: %q", tt.name, got.V)
		}
	}
	writeTestFile(t, filepath.Join(home, "config.toml"), trust)
	writeTestFile(t, filepath.Join(wt, ".codex", "config.toml"), set("theirs"))
	sub := filepath.Join(wt, "sub")
	writeTestFile(t, filepath.Join(sub, ".codex", "config.toml"), set("nearest"))
	plain, err := codexSessionRules(shellFake("/bin/sh", home), io.Discard, sub, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(plain)
	var session struct{ V string }
	if _, decodeErr := toml.Decode("v = "+string(cfg), &session); err != nil || decodeErr != nil || session.V != "nearest\n\n"+global {
		t.Fatalf("plain session: got %.80q, %v, %v", session.V, err, decodeErr)
	}
	if file, err := codexSessionRules(shellFake("/bin/sh", home), io.Discard, sub, "app"); err != nil {
		t.Error(err)
	} else if raw, err := os.ReadFile(file); err != nil || !strings.Contains(string(raw), "nearest") || strings.Contains(string(raw), "theirs") {
		t.Errorf("two project configs: %s, %v; want the nearest one's", raw, err)
	}
	t.Chdir(tmp)
	file, err := codexSessionRules(shellFake("/bin/sh", home), io.Discard, "wt", "app")
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(file); err != nil || !strings.Contains(string(raw), "theirs") {
		t.Errorf("a relative project path: %s, %v; want the project's own instructions", raw, err)
	}
	file, err = codexSessionRules(shellFake("/bin/sh", home), io.Discard, wt, "vitay")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var restricted struct{ V string }
	want := "theirs\n\n" + global + "\n\n" + skill.WorkerRules(agent.Codex) + "\n\n" + inbox.CodexWorkerMemoryRule("vitay")
	if _, err := toml.Decode("v = "+string(raw), &restricted); err != nil || restricted.V != want ||
		strings.Contains(restricted.V, "dev_memory") || !strings.Contains(restricted.V, "Do not save to any shared memory") {
		t.Errorf("restricted worker: want global rules followed by worker rules and no saves, %v", err)
	}
	writeTestFile(t, filepath.Join(home, "config.toml"), "broken")
	if _, err := codexSessionRules(shellFake("/bin/sh", home), io.Discard, wt, "app"); err == nil {
		t.Error("an unreadable config.toml: no error")
	}
}

// codexTrust is config.toml trusting the first hook of each snake_case event in hooks file file.
func codexTrust(file string, events ...string) string {
	var b strings.Builder
	for _, e := range events {
		fmt.Fprintf(&b, "[hooks.state.\"%s:%s:0:0\"]\ntrusted_hash = \"sha256:1\"\n", file, e)
	}
	return b.String()
}

// shellFake is a tmux whose default-shell is shell and whose CODEX_HOME is home.
func shellFake(shell, home string) *tmux.Client {
	return tmux.NewFake(func([]string) (string, error) {
		return shell + "\nTERM=screen\nCODEX_HOME=" + home + "\n", nil
	})
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Registering and the input box share one --timeout.
func TestTimeLeft(t *testing.T) {
	if got := timeLeft(time.Minute, time.Now().Add(-20*time.Second)); got != 40*time.Second {
		t.Errorf("timeLeft = %s, want 40s", got)
	}
	if got := timeLeft(time.Second, time.Now().Add(-time.Minute)); got != time.Second {
		t.Errorf("timeLeft past it = %s, want 1s", got)
	}
}

// A directory with no work tree has no project hooks, and a shell that gives no answer leaves tmux's CODEX_HOME.
func TestCodexUnhookedBareAndSilentShell(t *testing.T) {
	home, bare := t.TempDir(), filepath.Join(t.TempDir(), "bare")
	if out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	var warn strings.Builder
	why, err := codexUnhooked(shellFake("/usr/bin/true", home), &warn, bare, "Stop")
	if err != nil || !strings.Contains(why, filepath.Base(home)) || !strings.Contains(warn.String(), "taking "+home) {
		t.Errorf("codexUnhooked = %q, %v, warned %q", why, err, warn.String())
	}
}

// A reused Codex without hooks is warned about at once, its screen never waited for.
func TestFinishReusedUnhookedCodex(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "capture-pane" {
			t.Fatal("waited for the input box")
		}
		return "/bin/sh\n", nil
	})
	var errOut strings.Builder
	cmd := &cobra.Command{}
	cmd.SetErr(&errOut)
	// The re-read after the warning finds the fake's no sessions
	_, _ = finishNonClaudeReady(cmd, c, control.Agent{Label: "Codex", Session: "s", Pane: "%1", Path: t.TempDir()}, false, true, "this start", time.Minute)
	if !strings.Contains(errOut.String(), "codex runs no dev state --codex hooks") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestAgentPickUnknownAgyQuota(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubs := t.TempDir()
	t.Setenv("PATH", stubs)
	withConfig(t, `[[project]]
name = "pilot"
path = "/pilot"
agents = ["agy"]
`)
	for _, tt := range []struct{ script, why string }{
		{"exit 7", "exit status 7"},
		{"echo not logged in >&2; exit 1", "exit status 1: not logged in"},
		{"echo unexpected-output", "could not parse agy usage output"},
	} {
		if err := os.WriteFile(filepath.Join(stubs, "agy"), []byte("#!/bin/sh\n"+tt.script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		out, stderr, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code")
		if err != nil || !strings.HasPrefix(out, "scoped-code (normal): agy gemini-4-neon-medium ") ||
			!strings.Contains(stderr, "agy quota not fully read") || !strings.Contains(stderr, tt.why) {
			t.Errorf("pick with %q = %q, stderr %q, err %v", tt.script, out, stderr, err)
		}
	}
}

// A 5-hour window agy has disabled says nothing: the pick goes by the week, as without that line, and doesn't warn.
func TestAgentPickDisabledAgyWindow(t *testing.T) {
	stubs := t.TempDir()
	t.Setenv("PATH", stubs)
	withConfig(t, `[[project]]
name = "pilot"
path = "/pilot"
agents = ["agy"]
`)
	reset := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	pick := func(t *testing.T, week, fiveHour string) (out, stderr string) {
		t.Helper()
		usage := "Claude and GPT models\tWeekly Limit Remaining\t80%\t" + reset + "\nClaude and GPT models\tFive Hour Limit Remaining\t90%\t" + reset + "\n" +
			"Gemini Models\tWeekly Limit Remaining\t" + week + "\t" + reset + "\n" + fiveHour
		if err := os.WriteFile(filepath.Join(stubs, "agy"), []byte("#!/bin/sh\n/bin/cat <<'EOF'\n"+usage+"EOF\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		out, stderr, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code")
		if err != nil {
			t.Fatal(err)
		}
		return out, stderr
	}
	const disabled = "Gemini Models\tFive Hour Limit Remaining\tdisabled\t\n"
	for week, skipped := range map[string]bool{"0%": true, "9%": false, "50%": false, "100%": false} {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		want, warned := pick(t, week, "")
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		got, stderr := pick(t, week, disabled)
		if got != want || strings.Contains(got, "skipped: agy gemini-4-neon-medium") != skipped {
			t.Errorf("week %s, 5 hours disabled: pick %q; want %q, Gemini skipped %v", week, got, want, skipped)
		}
		if stderr != "" || !strings.Contains(warned, "agy quota not fully read") {
			t.Errorf("week %s: warned %q on a disabled window, %q on none; want only the second", week, stderr, warned)
		}
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if _, stderr := pick(t, "50%", "Gemini Models\tFive Hour Limit Remaining\tpaused\t\n"); !strings.Contains(stderr, "agy quota not fully read") {
		t.Errorf("a word dev doesn't know: warned %q", stderr)
	}
	t.Run("rereads quota on the next pick", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for _, tc := range []struct{ week, model string }{
			{"50%", "agy gemini-4-neon-medium"},
			{"0%", "claude sonnet medium"},
		} {
			got, stderr := pick(t, tc.week, disabled)
			if !strings.HasPrefix(got, "scoped-code (normal): "+tc.model+" (") || stderr != "" {
				t.Errorf("week %s: pick %q, stderr %q; want %s without a warning", tc.week, got, stderr, tc.model)
			}
		}
	})
}

func TestLogStartReason(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	logStart(newAgentStartCmd(), selector.Entry{Event: "start"}, &selector.Result{Kind: selector.Feature, Reason: "session race"}, agent.Codex, agent.Start{Effort: "high"})
	data, err := os.ReadFile(filepath.Join(dir, "dev", "selector.jsonl"))
	if err != nil || !strings.Contains(string(data), `"reason":"session race"`) {
		t.Fatalf("start log = %s, %v", data, err)
	}
}

func TestAgentKind(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	cacheDir := filepath.Join(stateDir, "dev")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Seed fresh quota cache so TestAgentPick stays independent of live agy usage / codex rollouts.
	if err := os.WriteFile(filepath.Join(cacheDir, "quota-cache.json"), []byte(fmt.Sprintf(
		`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":90,"known":true},"agy-claude":{"remaining_pct":95,"known":true}}}`,
		time.Now().UTC().Format(time.RFC3339),
	)), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfig(t, fmt.Sprintf(`[[project]]
name = "app"
path = %q
[[project]]
name = "pilot"
path = %q
agents = ["codex", "agy"]
[[project]]
name = "vendor"
path = %q
agents = ["codex:drafts"]
[[project]]
name = "plan"
path = %q
agents = ["opencode"]
`, t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()))
	for _, tt := range []struct {
		project, want string
	}{
		{"app", "scoped-code (normal): claude sonnet medium (a fix or tests against a clear spec, docs for existing code, release chores)\n" +
			"  rule: table order (claude meter unknown)\n" +
			"  pools: claude (unknown)\n" +
			"  app allows claude\n"},
		{"pilot", "scoped-code (normal): agy gemini-4-neon-medium (a fix or tests against a clear spec, docs for existing code, release chores)\n" +
			"  rule: table order (agy-gemini meter unknown)\n" +
			"  pools: agy-gemini 90% (unknown pace), codex (unknown), claude (unknown)\n" +
			"  alternative: codex gpt-6.3-astra medium\n  alternative: claude sonnet medium\n  alternative: agy gemini-helium-medium\n  pilot allows claude, codex, agy\n"},
	} {
		if out, _, err := execute(t, "", "agent", "pick", tt.project, "--kind", "scoped-code"); err != nil || out != tt.want {
			t.Errorf("pick %s = %q, %v; want %q", tt.project, out, err, tt.want)
		}
	}

	outHard, _, err := execute(t, "", "agent", "pick", "pilot", "--kind", "feature", "--change", "hard", "--reason", "race", "--no-quota")
	if err != nil || !strings.Contains(outHard, "alternative: codex gpt-6.3-astra high\n") || !strings.Contains(outHard, "alternative: agy gemini-4-carbon-medium\n") {
		t.Errorf("hard feature pick = %q, %v", outHard, err)
	}

	// Used-up agy-gemini quota falls back to codex unless --no-quota is passed.
	if err := os.WriteFile(filepath.Join(cacheDir, "quota-cache.json"), []byte(fmt.Sprintf(
		`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":0,"known":true},"agy-claude":{"remaining_pct":95,"known":true}}}`,
		time.Now().UTC().Format(time.RFC3339),
	)), 0o600); err != nil {
		t.Fatal(err)
	}
	outLow, _, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code")
	wantLow := "scoped-code (normal): codex gpt-6.3-astra medium (a fix or tests against a clear spec, docs for existing code, release chores)\n" +
		"  rule: fallback (skipped agy-gemini 0% left); table order (codex meter unknown)\n" +
		"  pools: agy-gemini 0% (skipped), codex (unknown), claude (unknown)\n" +
		"  alternative: claude sonnet medium\n  skipped: agy gemini-4-neon-medium (agy-gemini 0% left)\n  skipped: agy gemini-helium-medium (agy-gemini 0% left)\n  pilot allows claude, codex, agy\n"
	if err != nil || outLow != wantLow {
		t.Errorf("pick with no quota = %q, %v; want %q", outLow, err, wantLow)
	}
	outNoQ, _, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code", "--no-quota")
	if err != nil || !strings.HasPrefix(outNoQ, "scoped-code (normal): agy gemini-4-neon-medium ") {
		t.Errorf("pick --no-quota = %q, %v", outNoQ, err)
	}
	revOut, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "claude", "--no-quota")
	if err != nil || !strings.HasPrefix(revOut, "review-of:anthropic (normal): codex gpt-6.3-astra medium (cross-model review for anthropic code, normal change)") {
		t.Errorf("pick --review-of claude = %q, %v", revOut, err)
	}
	revLow, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "claude", "--change", "simple", "--no-quota")
	if err != nil || !strings.HasPrefix(revLow, "review-of:anthropic (simple): codex gpt-6.3-astra low ") || !strings.Contains(revLow, "alternative: agy gemini-4-neon-low\n") {
		t.Errorf("pick --review-of claude --change simple = %q, %v", revLow, err)
	}
	revOpen, _, err := execute(t, "", "agent", "pick", "plan", "--review-of", "claude", "--change", "hard", "--no-quota")
	if err != nil || !strings.Contains(revOpen, "  note: OpenCode has no effort setting: it reviews a hard change") {
		t.Errorf("pick --review-of claude on OpenCode = %q, %v; want the note", revOpen, err)
	}
	revJSON, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "agy:gemini-4-neon-medium", "--no-quota", "--json")
	if err != nil || !strings.Contains(revJSON, `"kind": "review-of:google"`) {
		t.Errorf("pick --review-of agy:gemini-4-neon-medium --json = %q, %v", revJSON, err)
	}

	// Codex + Gemini both out: scoped-code falls back to Claude; review-of claude refuses and reports earliest reset.
	codexReset := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Minute)
	gemReset := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Minute)
	if err := os.WriteFile(filepath.Join(cacheDir, "quota-cache.json"), []byte(fmt.Sprintf(
		`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":0,"reset_at":%q,"known":true},"agy-claude":{"remaining_pct":95,"known":true}}}`,
		time.Now().UTC().Format(time.RFC3339), gemReset.Format(time.RFC3339),
	)), 0o600); err != nil {
		t.Fatal(err)
	}
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "12", "06")
	if err := os.MkdirAll(rolloutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rolloutDir, "rollout-1.jsonl"), []byte(fmt.Sprintf(
		`{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"limit_id":"codex","primary":{"used_percent":100.0,"resets_at":%d}}}}`+"\n",
		codexReset.Unix(),
	)), 0o644); err != nil {
		t.Fatal(err)
	}
	outBothOut, _, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code")
	if err != nil || !strings.HasPrefix(outBothOut, "scoped-code (normal): claude sonnet medium ") ||
		!strings.Contains(outBothOut, "skipped: codex gpt-6.3-astra medium") || !strings.Contains(outBothOut, "skipped: agy gemini-4-neon-medium") {
		t.Errorf("pick scoped-code both out = %q, %v; want claude sonnet medium with skipped codex and agy-gemini", outBothOut, err)
	}
	if _, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "claude"); err == nil ||
		!strings.Contains(err.Error(), "no cross-model reviewer") || !strings.Contains(err.Error(), "first reset: codex at ") {
		t.Errorf("pick --review-of claude both out = %v; want refusal with first reset: codex", err)
	}

	for _, extra := range [][]string{nil, {"--agent", "codex"}} {
		args := append([]string{"agent", "start", "pilot", "w1", "--review-of", "claude"}, extra...)
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), "no cross-model reviewer") {
			t.Errorf("%q both out = %v; want a refusal", args, err)
		}
	}

	// Codex out alone with healthy Gemini: --review-of claude falls back from Codex to Google (agy gemini-4-neon-medium).
	if err := os.WriteFile(filepath.Join(cacheDir, "quota-cache.json"), []byte(fmt.Sprintf(
		`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":80,"known":true},"agy-claude":{"remaining_pct":95,"known":true}}}`,
		time.Now().UTC().Format(time.RFC3339),
	)), 0o600); err != nil {
		t.Fatal(err)
	}
	revGem, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "claude")
	if err != nil || !strings.HasPrefix(revGem, "review-of:anthropic (normal): agy gemini-4-neon-medium ") ||
		!strings.Contains(revGem, "skipped: codex gpt-6.3-astra medium") {
		t.Errorf("pick --review-of claude codex out = %q, %v; want agy gemini-4-neon-medium skipping codex", revGem, err)
	}

	// The fallback from codex to agy (no effort) must not fail the validation of --effort.
	agyStubs := t.TempDir()
	writeFakeAgyModels(t, agyStubs, "gemini-4-neon-medium\tGemini 4 Neon (Medium)")
	writeFakeNoGit(t, agyStubs)
	t.Setenv("PATH", agyStubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	_, stderrFB, errFB := execute(t, "", "agent", "start", "pilot", "w1", "--kind", "scoped-code", "--agent", "codex", "--effort", "medium")
	if errFB != nil && strings.Contains(errFB.Error(), "unknown --effort") {
		t.Errorf("start fallback tripped effort check: %v", errFB)
	}
	if !strings.Contains(stderrFB, "picked agy gemini-4-neon-medium") || !strings.Contains(stderrFB, "skipped codex") {
		t.Errorf("start fallback stderr = %q (err=%v); want one-line fallback note naming agy gemini-4-neon-medium and skipped codex", stderrFB, errFB)
	}

	for _, tt := range []struct {
		args []string
		err  string
	}{
		{[]string{"agent", "start", "pilot", "--change", "simple"}, "--change and --area need --kind"},
		{[]string{"agent", "start", "pilot", "--reason", "race"}, "--change and --area need --kind"},
		{[]string{"agent", "start", "pilot", "--area", "secrets"}, "--change and --area need --kind"},
		{[]string{"agent", "pick", "pilot", "--kind", "scoped-code", "--change", "simple", "--area", "hooks"}, `pilot: sensitive area "hooks" cannot run as --change simple`},
		{[]string{"agent", "pick", "pilot", "--kind", "easy", "--area", "secrets"}, `pilot: sensitive area "secrets" cannot run as --kind easy`},
		{[]string{"agent", "pick", "pilot", "--review-of", "claude", "--change", "simple", "--area", "approvals"}, `pilot: sensitive area "approvals" cannot be reviewed as --change simple`},
		{[]string{"agent", "pick", "pilot", "--review-of", "claude", "--reason", "race"}, "if any flags in the group [reason review-of]"},
		{[]string{"agent", "pick", "app"}, `required flag(s) "kind" or "review-of" not set`},
		{[]string{"agent", "pick", "pilot", "--kind", "feature", "--review-of", "claude"}, `if any flags in the group [kind review-of] are set none of the others can be`},
		{[]string{"agent", "pick", "pilot", "--kind", "feature", "--change", "hard"}, "pilot: --change hard needs --reason"},
		{[]string{"agent", "pick", "pilot", "--review-of", "claude", "--change", "easy"}, `pilot: unknown --change "easy", want simple, normal, hard`},
		{[]string{"agent", "pick", "pilot", "--review-of", "agy"}, `pilot: --review-of "agy": agy runs several model families; pass agy:<model>`},
		{[]string{"agent", "pick", "app", "--review-of", "claude"}, `app: no allowed cross-model reviewer`},
		{[]string{"agent", "pick", "nope", "--kind", "feature"}, `unknown project "nope": not in `},
		{[]string{"agent", "pick", "vendor", "--kind", "feature"}, `vendor: agents entry "codex:drafts": drafts mode isn't in dev yet`},
		{[]string{"agent", "start", "pilot", "--review-of", "claude", "--agent", "codex", "--change", "hard", "--effort", "high"}, `pilot: a Codex review runs on medium at most, whatever the change: for --effort high pass --override "<why>"`},
		{[]string{"agent", "start", "pilot", "--kind", "feature", "--review-of", "claude"}, `if any flags in the group [kind review-of] are set none of the others can be`},
		{[]string{"agent", "start", "pilot", "--kind", "feature", "--change", "hard"}, "pilot: --change hard needs --reason"},
		{[]string{"agent", "start", "plan", "--review-of", "claude", "--effort", "high", "--override", "secrets"}, "--effort: OpenCode workers run the plan model's own level"},
		{[]string{"agent", "start", "pilot", "--review-of", ""}, "--review-of needs the code's author"},
		{[]string{"agent", "start", "app", "--agent", "codex"}, "app: the project doesn't allow codex"},
		{[]string{"agent", "start", "app", "--agent", "agy"}, "app: the project doesn't allow agy"},
		{[]string{"agent", "start", "app", "--kind", "chores"}, `app: unknown --kind "chores"`},
		{[]string{"agent", "start", "app", "--kind", "scoped-code", "--agent", "codex"}, "app: the project doesn't allow codex"},
		{[]string{"agent", "start", "app", "--kind", "scoped-code", "--agent", "codex", "--override", "user asked"}, "app: the project doesn't allow codex"},
		{[]string{"agent", "start", "pilot", "--kind", "scoped-code", "--model", "gpt-6.3-astra"}, "pilot: --model gpt-6.3-astra is codex's, not agy's: pass --agent codex"},
		{[]string{"agent", "start", "pilot", "--kind", "scoped-code", "--agent", "codex", "--model", "gpt-6.2-astra"}, "pilot: codex gpt-6.2-astra is outside the scoped-code row"},
		{[]string{"agent", "start", "app", "--override", "why"}, `--override "<why>" goes with --kind or --review-of, and needs a reason`},
		{[]string{"agent", "start", "app", "--kind", ""}, "--kind needs a kind: people-text, feature"},
		{[]string{"agent", "start", "--from", "app-fix", "--kind", "feature", "--effort", "bogus", "--override", "x"}, `unknown --effort "bogus", want low, medium, high, xhigh, max, ultra`},
		{[]string{"agent", "start", "app", "--item", "-1"}, "--item -1: want a to do item's number"},
		{[]string{"agent", "start", "app", "--kind", "feature", "--model", "fable", "--override", " "}, `--override "<why>" goes with --kind or --review-of, and needs a reason`},
		{[]string{"agent", "start", "--from", "app-fix", "--override", "why"}, `--override "<why>" goes with --kind or --review-of, and needs a reason`},
	} {
		if _, _, err := execute(t, "", tt.args...); err == nil || !strings.HasPrefix(err.Error(), tt.err) {
			t.Errorf("dev %q = %v, want %q…", tt.args, err, tt.err)
		}
	}
}

func TestSoleAllowedModel(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(`#!/bin/sh
echo '{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"low"}]}]}'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/bin:/usr/bin")
	withConfig(t, fmt.Sprintf(`[selector.models]
codex = ["other", "gpt-6.3-astra"]
[[project]]
name = "pilot"
path = %q
agents = ["codex"]
boss_effort = "medium"
[project.models]
codex = ["gpt-6.3-astra"]
`, dir))
	for _, args := range [][]string{
		{"boss", "pilot", "--agent", "codex", "--background"},
		{"agent", "start", "pilot", "--agent", "codex", "--effort", "medium"},
	} {
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), "--model gpt-6.3-astra doesn't take --effort medium") {
			t.Errorf("%v: want catalog check of resolved model and effort, got %v", args, err)
		}
	}
}

func TestAgentAllowedModelsAndCap(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("CODEX_HOME", t.TempDir())
	cacheDir := filepath.Join(stateDir, "dev")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "quota-cache.json"), []byte(fmt.Sprintf(
		`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":90,"known":true},"agy-claude":{"remaining_pct":95,"known":true}}}`,
		time.Now().UTC().Format(time.RFC3339),
	)), 0o600); err != nil {
		t.Fatal(err)
	}
	withConfig(t, fmt.Sprintf(`[selector]
max_codex_workers = 3
max_codex_high = 1

[selector.models]
codex = ["gpt-6.3-astra", "gpt-99-experimental"]
agy = ["gemini-4-neon", "gemini-helium"]

[[project]]
name = "pilot"
path = %q
agents = ["codex", "agy"]

[[project]]
name = "helium"
path = %q
agents = ["codex", "agy"]
[project.models]
agy = ["gemini-helium"]
`, t.TempDir(), t.TempDir()))

	// Unknown model in [selector.models] warns on stderr without stopping.
	out, stderr, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code")
	if err != nil || !strings.HasPrefix(out, "scoped-code (normal): agy gemini-4-neon-medium ") || !strings.Contains(stderr, "gpt-99-experimental") {
		t.Fatalf("pick with unknown model = %q, stderr=%q, err=%v", out, stderr, err)
	}
	// Per-project [project.models] overrides global agy list: neon filtered out, picks codex astra.
	outH, _, err := execute(t, "", "agent", "pick", "helium", "--kind", "scoped-code")
	if err != nil || !strings.HasPrefix(outH, "scoped-code (normal): codex gpt-6.3-astra medium ") || strings.Contains(outH, "gemini-4-neon") {
		t.Fatalf("pick helium = %q, %v; want codex gpt-6.3-astra medium without neon", outH, err)
	}
	// Start without --kind refuses off-list model and omitted model for restricted codex.
	if _, _, err := execute(t, "", "agent", "start", "pilot", "w1", "--agent", "codex", "--model", "gpt-6.2-astra"); err == nil ||
		!strings.Contains(err.Error(), "not on the allowed models list") || !strings.Contains(err.Error(), "projects.toml") {
		t.Errorf("start off-list without --kind err = %v", err)
	}
	if _, _, err := execute(t, "", "agent", "start", "pilot", "w1", "--agent", "codex"); err == nil ||
		!strings.Contains(err.Error(), "requires --model from the allowed models list") {
		t.Errorf("start codex without --model err = %v", err)
	}
	// Start with --kind and --override still refuses off-list model.
	if _, _, err := execute(t, "", "agent", "start", "pilot", "w1", "--kind", "feature", "--agent", "codex", "--model", "gpt-6.2-astra", "--override", "want astra"); err == nil ||
		!strings.Contains(err.Error(), "not on the allowed models list") || !strings.Contains(err.Error(), "projects.toml") {
		t.Errorf("start off-list with --override err = %v", err)
	}

	origList := listRunningAgents
	t.Cleanup(func() { listRunningAgents = origList })
	listRunningAgents = func(*tmux.Client) ([]control.Agent, error) {
		return []control.Agent{
			{Session: "pilot-a", Label: "Codex", Model: "gpt-6.3-astra", Effort: "medium"},
			{Session: "pilot-b", Label: "Codex", Model: "gpt-6.3-astra", Effort: "medium"},
			{Session: "pilot-c", Label: "Codex", Model: "gpt-6.3-astra", Effort: "low"},
		}, nil
	}
	stubs := t.TempDir()
	writeFakeAgyModels(t, stubs, "gemini-4-neon-medium\tGemini 4 Neon (Medium)", "gemini-4-neon-high\tGemini 4 Neon (High)")
	writeFakeNoGit(t, stubs)
	if err := os.WriteFile(filepath.Join(stubs, "codex"), []byte("#!/bin/sh\necho '"+`{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"medium"}]}]}`+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", stubs+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Start --kind --agent codex over 3/3 cap falls back to Gemini and names running workers on stderr.
	_, stderrCap, _ := execute(t, "", "agent", "start", "pilot", "w4", "--kind", "scoped-code", "--agent", "codex")
	if !strings.Contains(stderrCap, "picked agy gemini-4-neon-medium") || !strings.Contains(stderrCap, "pilot-a, pilot-b, pilot-c") {
		t.Errorf("start over 3/3 cap stderr = %q; want fallback naming pilot-a, pilot-b, pilot-c", stderrCap)
	}
	_, stderrRev, _ := execute(t, "", "agent", "start", "pilot", "w4", "--review-of", "claude", "--change", "hard")
	if !strings.Contains(stderrRev, "picked agy gemini-4-neon-high") || !strings.Contains(stderrRev, "pilot-a, pilot-b, pilot-c") {
		t.Errorf("review over 3/3 cap stderr = %q; want fallback naming pilot-a, pilot-b, pilot-c", stderrRev)
	}
	if out, _, err := execute(t, "", "agent", "pick", "helium", "--kind", "scoped-code"); err != nil || !strings.HasPrefix(out, "scoped-code (normal): agy gemini-helium-medium ") ||
		!strings.Contains(out, "codex cap 3/3 reached (pilot-a, pilot-b, pilot-c)") {
		t.Errorf("pick over 3/3 cap = %q, %v; want what start would take", out, err)
	}
	if out, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "claude", "--change", "hard"); err != nil || !strings.HasPrefix(out, "review-of:anthropic (hard): agy gemini-4-neon-high ") ||
		!strings.Contains(out, "codex cap 3/3 reached (pilot-a, pilot-b, pilot-c)") {
		t.Errorf("pick --review-of over 3/3 cap = %q, %v; want agy gemini-4-neon-high with codex cap note", out, err)
	}
	// Start without --kind over 3/3 cap refuses and names running workers.
	if _, _, err := execute(t, "", "agent", "start", "pilot", "w4", "--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "medium"); err == nil ||
		!strings.Contains(err.Error(), "codex cap 3/3 reached (pilot-a, pilot-b, pilot-c)") {
		t.Errorf("start without --kind over 3/3 cap err = %v", err)
	}

	// High-effort cap (1/1 Sol high running, 1/3 total): feature --agent codex falls back naming pilot-hi.
	listRunningAgents = func(*tmux.Client) ([]control.Agent, error) {
		return []control.Agent{
			{Session: "boss-pilot", Label: "Codex", Boss: true, Model: "gpt-6.3-astra", Effort: "high"},
			{Session: "pilot-hi", Label: "Codex", Model: "gpt-6.3-astra", Effort: "high"},
		}, nil
	}
	_, stderrHi, _ := execute(t, "", "agent", "start", "pilot", "w5", "--kind", "feature", "--agent", "codex", "--change", "hard", "--reason", "race", "--effort", "high")
	if !strings.Contains(stderrHi, "picked agy gemini-4-neon-high") || !strings.Contains(stderrHi, "codex high cap 1/1 reached (pilot-hi)") {
		t.Errorf("start over 1/1 high cap stderr = %q; want fallback to agy gemini-4-neon-high naming pilot-hi (not boss-pilot)", stderrHi)
	}
	// Taking over pilot-hi (--from) excludes pilot-hi from the cap count, so its replacement is within cap.
	capExcl, err := readCodexCap(tmux.New(), config.SelectorConfig{}, "pilot-hi")
	if err != nil || len(capExcl.Workers) != 0 || len(capExcl.HighWorkers) != 0 {
		t.Errorf("readCodexCap excluding pilot-hi and boss = %+v; want 0 workers", capExcl)
	}
}

func writeFakeAgyModels(t *testing.T, dir string, lines ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\nif [ \"$1\" = \"models\" ]; then\n")
	for _, l := range lines {
		b.WriteString("  printf '%s\\n' ")
		b.WriteString(shSingleQuote(l))
		b.WriteByte('\n')
	}
	b.WriteString("  exit 0\nfi\nexec ")
	b.WriteString(shSingleQuote(filepath.Join(cmdTestTrapBin, "agy")))
	b.WriteString(" \"$@\"\n")
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(b.String()), 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFakeNoGit(t *testing.T, dir string) {
	t.Helper()
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"} {
		t.Setenv(k, "")
	}
	script := "#!/bin/sh\necho 'fatal: not a git repository (or any of the parent directories): .git' >&2\nexit 128\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// No tmux server, and one up with no session, have no Codex workers; any other tmux error is returned.
func TestReadCodexCapNoSessions(t *testing.T) {
	origList := listRunningAgents
	t.Cleanup(func() { listRunningAgents = origList })
	for stderr, ok := range map[string]bool{
		"no server running on /tmp/tmux-0/default": true,
		"no current target":                        true,
		"server exited unexpectedly":               false,
	} {
		listRunningAgents = func(*tmux.Client) ([]control.Agent, error) {
			return nil, &tmux.Error{Args: []string{"list-panes", "-a"}, Stderr: stderr, Err: errors.New("exit status 1")}
		}
		got, err := readCodexCap(tmux.New(), config.SelectorConfig{}, "")
		if (err == nil) != ok || ok && (got == nil || got.MaxWorkers != 3 || len(got.Workers) != 0) {
			t.Errorf("readCodexCap on %q = %+v, %v; want the cap with no workers: %v", stderr, got, err, ok)
		}
	}
}

// A closed boss's threads are listed while active in the last 24 h, the others counted.
func TestPrintLeft(t *testing.T) {
	now := time.Now()
	thread := func(id string, ago time.Duration) inbox.Thread {
		return inbox.Thread{ID: id, State: inbox.ThreadOpen, Messages: []inbox.Msg{{ID: id, From: "boss-a", To: "manager", Text: "Which?", At: now.Add(-ago).Unix()}}}
	}
	stale, fresh := thread("m1", 25*time.Hour), thread("m2", time.Hour)
	const (
		listed  = "Open threads it left (in its last-session file; a reply to it is refused until it starts again):\n- m2 with manager, waits on manager: Which?\n"
		counted = "Open threads it left: 1 open thread(s) quiet over 24 h left out: dev agent messages lists them.\n"
	)
	for _, tt := range []struct {
		name string
		open []inbox.Thread
		want string
	}{
		{"none", nil, ""},
		{"fresh", []inbox.Thread{fresh}, listed},
		{"mixed", []inbox.Thread{stale, fresh}, listed + counted},
		{"stale", []inbox.Thread{stale}, counted},
	} {
		var out strings.Builder
		if printLeft(&out, tt.open, "boss-a", now); out.String() != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, out.String(), tt.want)
		}
	}
}

func TestLocalSlotAcrossProjects(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	old := listRunningAgents
	t.Cleanup(func() { listRunningAgents = old })
	listRunningAgents = func(*tmux.Client) ([]control.Agent, error) {
		return []control.Agent{{Session: "plan", Label: "OpenCode", Model: "gemini"}, {Session: "other-worker", Label: "OpenCode", Model: "local/other"}}, nil
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	if _, err := reserveLocal(cmd, nil, "", "local/test"); err == nil || !strings.Contains(err.Error(), "other-worker") {
		t.Fatal(err)
	}
}

// A worker's review line comes from its own pane alone: no boss is looked up, so a held inbox lock or another worker's
// note file can't reach a close. One whose pane shows no finished note gets none.
func TestFinalNoteOwnPane(t *testing.T) {
	for _, note := range []string{"", "asks: Rebase or merge?", "waits: until 14:00"} {
		// A nil client: tmux must not be reached
		if got, err := finalNote(nil, control.Agent{Session: "w", Pane: "%1", Note: note}); got != "" || err != nil {
			t.Errorf("finalNote with pane note %q = %q, %v; want none", note, got, err)
		}
	}
	var calls []string
	own := tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, strings.Join(args, " "))
		return selector.ReviewLine + "\n", nil
	})
	got, err := finalNote(own, control.Agent{Session: "w", Pane: "%1", Note: inbox.Finished + ": PR 7 open."})
	if rounds, notFixed, ok := selector.ReviewFields(got); err != nil || !ok || rounds != 2 || notFixed != 1 {
		t.Errorf("finalNote of a finished worker = %q, %v; want %q", got, err, selector.ReviewLine)
	}
	if want := []string{"show-options -pqv -t %1 " + inbox.OptReview}; !slices.Equal(calls, want) {
		t.Errorf("tmux calls = %q, want only %q", calls, want)
	}
	// An exited agent's note is read from its pane
	var asked []string
	c := tmux.NewFake(func(args []string) (string, error) {
		asked = append(asked, strings.Join(args, " "))
		return "asks: Rebase or merge?\n", nil
	})
	if got, err := finalNote(c, control.Agent{Session: "w", Pane: "%1", Exited: true}); got != "" || err != nil {
		t.Errorf("finalNote of an exited agent that asked = %q, %v; want none", got, err)
	}
	if want := []string{"show-options -pqv -t %1 " + inbox.OptNote}; !slices.Equal(asked, want) {
		t.Errorf("tmux calls = %q, want %q", asked, want)
	}
}

// A projects.toml that still has min_remaining_pct starts as before, with a line that it does nothing.
func TestPickOldFloorSetting(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	withConfig(t, fmt.Sprintf("[selector]\nmin_remaining_pct = 90\n[[project]]\nname = \"app\"\npath = %q\n", t.TempDir()))
	out, errOut, err := execute(t, "", "agent", "pick", "app", "--kind", "feature")
	if err != nil || !strings.HasPrefix(out, "feature (normal): claude opus medium ") || strings.Count(errOut, "min_remaining_pct no longer does anything") != 1 {
		t.Errorf("pick = %q, %q, %v; want the pick and one warning", out, errOut, err)
	}
}

func TestAgentFromLowWeekRetryFullEffort(t *testing.T) {
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	repo := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(repo); err == nil {
		repo = resolved
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(repo, "init", "-b", "main")
	runGit(repo, "config", "user.email", "test@example.com")
	runGit(repo, "config", "user.name", "Test")
	runGit(repo, "commit", "--allow-empty", "-m", "init")
	wt := filepath.Join(repo, ".claude", "worktrees", "w1")
	runGit(repo, "worktree", "add", "-b", "w1", wt)

	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	now := time.Now()
	if err := selector.RecordClaudeLimits(filepath.Join(stateDir, "dev"), agent.Status{
		FiveHour: agent.RateLimit{UsedPct: 10, ResetsAt: now.Add(2 * time.Hour).Unix()},
		SevenDay: agent.RateLimit{UsedPct: 91, ResetsAt: now.Add(48 * time.Hour).Unix()},
	}, now); err != nil {
		t.Fatal(err)
	}

	origTmux := startFromTmux
	t.Cleanup(func() { startFromTmux = origTmux })
	t.Setenv("TMUX_PANE", "%1")
	bossRow := tmux.FormatRow(
		"boss-app", "1", "%1", repo, "claude", "claude", "idle", "claude", "", "app", "", "$1", "",
		"1", "", "", "opus", "medium", "", "", "", "", "/tmp/tmux-test", "1700000000", "", "", "", "",
	)
	row := tmux.FormatRow(
		"app-w1", "1", "%2", wt, "claude", "claude", "idle", "claude", "", "app", "", "$2", "boss-app",
		"", "", "", "opus", "medium", "", "", "", "", "/tmp/tmux-test", "1700000000", "", "", "", "",
	)
	startFromTmux = func() *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "list-panes":
				if strings.Contains(strings.Join(args, " "), "@agent_state") {
					return bossRow + row, nil
				}
				return tmux.FormatRow("", ""), nil
			case "display-message":
				if slices.Contains(args, "#{session_name}") {
					return "boss-app\n", nil
				}
				if slices.Contains(args, "#{@agent_transcript}") {
					return "", nil
				}
				return tmux.FormatRow("claude", "idle", "claude", "", "", "1700000000", "", "", "", ""), nil
			case "kill-session", "has-session":
				return "", errors.New("gone")
			default:
				return "", nil
			}
		})
	}

	withConfig(t, fmt.Sprintf("[[project]]\nname = \"app\"\npath = %q\nagents = [\"claude\"]\n", repo))
	_, _, err := execute(t, "", "agent", "start", "--from", "app-w1", "--kind", "feature")
	if err == nil || !strings.Contains(err.Error(), "retry with") ||
		!strings.Contains(err.Error(), "--model opus --effort medium") ||
		strings.Contains(err.Error(), "--effort low") {
		t.Fatalf("start --from retry err = %v; want retry with pre-reduction --model opus --effort medium", err)
	}
}
