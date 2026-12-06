package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
)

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
	if _, _, err := execute(t, "", "agent", "skill", "boss"); err == nil || err.Error() != `unknown skill "boss", want dev-agents, dev-agents-manager or desktop-boss` {
		t.Errorf("agent skill boss = %v, want an unknown-skill error", err)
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
		{[]string{"agent", "start", "app", "--agent", "gemini"}, `unknown --agent "gemini", want claude, codex, grok or agy`},
		{[]string{"agent", "start", "app", "--effort", "ultra"}, `unknown --effort "ultra", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "app", "--effort", ""}, `unknown --effort "", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "app", "--model", ""}, `invalid --model "", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "son net"}, `invalid --model "son net", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "a\tb"}, `invalid --model "a\tb", want a model alias or id`},
		{[]string{"agent", "start", "app", "--agent", "agy", "--effort", "ultra"}, `unknown --effort "ultra", want low, medium, high, xhigh, max`},
		{[]string{"agent", "start", "--from", "app-fix", "--agent", "grok", "--effort", "low"}, "--model and --effort only apply to Claude, Codex and agy, not --agent grok"},
		{[]string{"agent", "start", "app", "--agent", "codex", "--effort", "minimal"}, `unknown --effort "minimal", want low, medium, high, xhigh, max, ultra`},
		{[]string{"agent", "start", "app", "--agent", "codex", "--model", "-x"}, `invalid --model "-x", want a model alias or id`},
		{[]string{"agent", "start", "app", "--agent", "grok", "--effort", "low"}, "--model and --effort only apply to Claude, Codex and agy, not --agent grok"},
		{[]string{"agent", "start", "app", "--model", "a\x1bb"}, `invalid --model "a\x1bb", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model", "opus;"}, `invalid --model "opus;", want a model alias or id`},
		{[]string{"agent", "start", "app", "--model=--resume"}, `invalid --model "--resume", want a model alias or id`},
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
	if help := run(t, "", "agent", "prompt", "--help"); strings.Contains(help, "--wait (Claude only)") || !strings.Contains(help, "Codex, Grok") {
		t.Errorf("help = %q", help)
	}
}

func TestCodexHooked(t *testing.T) {
	cmdOn := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"$HOME/go/bin/dev state --codex working"}]}],"Stop":[{"hooks":[{"command":"$HOME/go/bin/dev state --codex idle"}]}]}}`
	tests := []struct {
		name, file  string
		hooked, bad bool
	}{
		{"both events", cmdOn, true, false},
		{"no Stop", `{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"dev state --codex working"}]}]}}`, false, false},
		{"other command", `{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"x"}]}],"Stop":[{"hooks":[{"command":"x"}]}]}}`, false, false},
		{"not JSON", `{`, false, true},
		{"missing", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if tt.file != "" {
				if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".codex", "hooks.json"), []byte(tt.file), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			hooked, err := codexHooked()
			if hooked != tt.hooked || (err != nil) != tt.bad {
				t.Errorf("codexHooked = %v, %v; want %v, error %v", hooked, err, tt.hooked, tt.bad)
			}
		})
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
		if err != nil || !strings.HasPrefix(out, "scoped-code: agy gemini-4-neon-medium ") ||
			!strings.Contains(stderr, "agy quota not fully read") || !strings.Contains(stderr, tt.why) {
			t.Errorf("pick with %q = %q, stderr %q, err %v", tt.script, out, stderr, err)
		}
	}
}

func TestAgentKind(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("CODEX_HOME", t.TempDir())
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
	withConfig(t, `[[project]]
name = "app"
path = "/app"
[[project]]
name = "pilot"
path = "/pilot"
agents = ["codex", "agy"]
[[project]]
name = "vendor"
path = "/vendor"
agents = ["codex:drafts"]
`)
	for _, tt := range []struct {
		project, want string
	}{
		{"app", "scoped-code: claude sonnet medium (a fix or tests against a clear spec, docs for existing code, release chores)\n  app allows claude\n"},
		{"pilot", "scoped-code: agy gemini-4-neon-medium (a fix or tests against a clear spec, docs for existing code, release chores)\n" +
			"  alternative: codex gpt-6.2-sol medium\n  alternative: claude sonnet medium\n  alternative: agy gemini-4-hydrogen-medium\n  alternative: agy claude-opus-5-5-medium\n  pilot allows claude, codex, agy\n"},
	} {
		if out, _, err := execute(t, "", "agent", "pick", tt.project, "--kind", "scoped-code"); err != nil || out != tt.want {
			t.Errorf("pick %s = %q, %v; want %q", tt.project, out, err, tt.want)
		}
	}

	// Low agy-gemini quota falls back to codex unless --no-quota is passed.
	if err := os.WriteFile(filepath.Join(cacheDir, "quota-cache.json"), []byte(fmt.Sprintf(
		`{"fetched_at":%q,"pools":{"agy-gemini":{"remaining_pct":3,"known":true},"agy-claude":{"remaining_pct":95,"known":true}}}`,
		time.Now().UTC().Format(time.RFC3339),
	)), 0o600); err != nil {
		t.Fatal(err)
	}
	outLow, _, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code")
	wantLow := "scoped-code: codex gpt-6.2-sol medium (a fix or tests against a clear spec, docs for existing code, release chores)\n" +
		"  alternative: claude sonnet medium\n  alternative: agy claude-opus-5-5-medium\n  skipped: agy gemini-4-neon-medium (agy-gemini 3% < 10%)\n  skipped: agy gemini-4-hydrogen-medium (agy-gemini 3% < 10%)\n  pilot allows claude, codex, agy\n"
	if err != nil || outLow != wantLow {
		t.Errorf("pick low quota = %q, %v; want %q", outLow, err, wantLow)
	}
	outNoQ, _, err := execute(t, "", "agent", "pick", "pilot", "--kind", "scoped-code", "--no-quota")
	if err != nil || !strings.HasPrefix(outNoQ, "scoped-code: agy gemini-4-neon-medium ") {
		t.Errorf("pick --no-quota = %q, %v", outNoQ, err)
	}
	revOut, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "claude", "--no-quota")
	if err != nil || !strings.HasPrefix(revOut, "review-of:anthropic: codex gpt-6.2-astra high") {
		t.Errorf("pick --review-of claude = %q, %v", revOut, err)
	}
	revJSON, _, err := execute(t, "", "agent", "pick", "pilot", "--review-of", "agy:gemini-4-neon-medium", "--no-quota", "--json")
	if err != nil || !strings.Contains(revJSON, `"kind": "review-of:google"`) {
		t.Errorf("pick --review-of agy:gemini-4-neon-medium --json = %q, %v", revJSON, err)
	}

	for _, tt := range []struct {
		args []string
		err  string
	}{
		{[]string{"agent", "pick", "app"}, `required flag(s) "kind" or "review-of" not set`},
		{[]string{"agent", "pick", "pilot", "--kind", "feature", "--review-of", "claude"}, `if any flags in the group [kind review-of] are set none of the others can be`},
		{[]string{"agent", "pick", "pilot", "--review-of", "agy"}, `pilot: --review-of "agy": agy runs several model families; pass agy:<model>`},
		{[]string{"agent", "pick", "app", "--review-of", "claude"}, `app: no allowed cross-model reviewer`},
		{[]string{"agent", "pick", "nope", "--kind", "feature"}, `unknown project "nope": not in `},
		{[]string{"agent", "pick", "vendor", "--kind", "feature"}, `vendor: agents entry "codex:drafts": drafts mode isn't in dev yet`},
		{[]string{"agent", "start", "app", "--agent", "codex"}, "app: the project doesn't allow codex"},
		{[]string{"agent", "start", "app", "--agent", "agy"}, "app: the project doesn't allow agy"},
		{[]string{"agent", "start", "app", "--kind", "chores"}, `app: unknown --kind "chores"`},
		{[]string{"agent", "start", "app", "--kind", "scoped-code", "--agent", "codex"}, "app: the project doesn't allow codex"},
		{[]string{"agent", "start", "app", "--kind", "scoped-code", "--agent", "codex", "--override", "user asked"}, "app: the project doesn't allow codex"},
		{[]string{"agent", "start", "pilot", "--kind", "scoped-code", "--model", "gpt-6.2-astra"}, "pilot: --model gpt-6.2-astra is codex's, not agy's: pass --agent codex"},
		{[]string{"agent", "start", "pilot", "--kind", "scoped-code", "--agent", "codex", "--model", "gpt-6.2-astra"}, "pilot: codex gpt-6.2-astra is outside the scoped-code row"},
		{[]string{"agent", "start", "app", "--override", "why"}, `--override "<why>" goes with --kind, and needs a reason`},
		{[]string{"agent", "start", "app", "--kind", ""}, "--kind needs a kind: people-text, feature"},
		{[]string{"agent", "start", "--from", "app-fix", "--kind", "feature", "--effort", "bogus", "--override", "x"}, `unknown --effort "bogus", want low, medium, high, xhigh, max, ultra`},
		{[]string{"agent", "start", "app", "--item", "-1"}, "--item -1: want a to do item's number"},
		{[]string{"agent", "start", "app", "--kind", "feature", "--model", "fable", "--override", " "}, `--override "<why>" goes with --kind, and needs a reason`},
		{[]string{"agent", "start", "--from", "app-fix", "--override", "why"}, `--override "<why>" goes with --kind, and needs a reason`},
	} {
		if _, _, err := execute(t, "", tt.args...); err == nil || !strings.HasPrefix(err.Error(), tt.err) {
			t.Errorf("dev %q = %v, want %q…", tt.args, err, tt.err)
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
		counted = "Open threads it left: 1 idle over 24 h left out: dev agent messages lists them.\n"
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
