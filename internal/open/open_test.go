package open

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

func agentCommand(kind, project, session, dir string, worker bool, rules string, start agent.Start) (string, error) {
	opts := Options{Agent: kind, Name: project, Start: start}
	if worker {
		opts.Mark = func(string) error { return nil }
	}
	return opts.agentCommand(session, dir, rules)
}

func TestWorkerSubagentModel(t *testing.T) {
	mark := func(string) error { return nil }
	for _, tt := range []struct {
		name string
		opts Options
		want string
	}{
		{"a new worker's subagents on the model given", Options{Name: "app", Mark: mark, SubagentModel: "fable", Start: agent.Start{Model: "fable"}}, "CLAUDE_CODE_SUBAGENT_MODEL=fable "},
		{"none given: sonnet", Options{Name: "app", Mark: mark, Start: agent.Start{Model: "fable"}}, "CLAUDE_CODE_SUBAGENT_MODEL=sonnet "},
		{"not a worker: no subagent model", Options{Name: "app", SubagentModel: "fable"}, ""},
	} {
		line, err := tt.opts.agentCommand("app", t.TempDir(), "")
		if err != nil || strings.Contains(line, "CLAUDE_CODE_SUBAGENT_MODEL") != (tt.want != "") || !strings.Contains(line, tt.want) {
			t.Errorf("%s: %q, %v; want %q", tt.name, line, err, tt.want)
		}
	}
}

func TestWorkerGoTrimpath(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Name: "app", WorkerGoTrimpath: true}
	if line, err := opts.agentCommand("app", dir, ""); err != nil || strings.Contains(line, "GOFLAGS") {
		t.Fatalf("unmarked session: %q, %v", line, err)
	}
	opts.Mark = func(string) error { return nil }
	for _, kind := range []string{agent.Claude, agent.Agy, agent.Codex, agent.OpenCode} {
		opts.Agent = kind
		line, err := opts.agentCommand("app-w", dir, "")
		if err != nil || !strings.Contains(line, "-trimpath") {
			t.Errorf("%s worker: %q, %v", kind, line, err)
		}
	}
}

func TestAgentCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	hook := agent.ClaudeArgv("dev-x", exe)
	settings := hook[len(hook)-1]
	for _, tt := range []struct {
		name   string
		worker bool
		start  agent.Start
		want   []string
	}{
		{"named dev-x in Remote Control", false, agent.Start{}, []string{"claude", "--remote-control=dev-x"}},
		{"worker: Remote Control off", true, agent.Start{}, []string{"claude", "--settings", settings}},
		{"worker with a model and effort", true, agent.Start{Model: "sonnet", Effort: "medium"},
			[]string{"claude", "--model", "sonnet", "--effort", "medium", "--settings", settings}},
		{"effort alone", false, agent.Start{Effort: "low"}, []string{"claude", "--effort", "low", "--remote-control=dev-x"}},
	} {
		got, err := agentCommand("claude", "dev", "dev-x", "", tt.worker, "", tt.start)
		subagentEnv := ""
		if tt.worker {
			subagentEnv = "CLAUDE_CODE_SUBAGENT_MODEL=sonnet "
		}
		if want := "export DEV_AGENT= && DEV_AGENT=claude " + subagentEnv + tmux.ShellJoin(append([]string{exe, "pty-wrap", "--close-on-exit", "--"}, tt.want...)...); err != nil || got != want {
			t.Errorf("%s: claude = %q, %v; want %q", tt.name, got, err, want)
		}
	}
	plain := t.TempDir()
	mem, err := agent.CodexMemory("dev", "dev-x")
	if err != nil {
		t.Fatal(err)
	}
	workerMem, err := agent.CodexWorkerMemory("dev", "dev-x")
	if err != nil {
		t.Fatal(err)
	}
	codex := "export DEV_AGENT= && DEV_AGENT=codex codex '-c' 'shell_environment_policy.set.DEV_AGENT=codex'"
	memory := " " + tmux.ShellJoin(mem...)
	workerMemory := " " + tmux.ShellJoin(workerMem...) + " '-c' 'agents.default_subagent_reasoning_effort=low' '-c' 'notice.hide_rate_limit_model_nudge=true'"
	if got, _ := agentCommand("codex", "dev", "dev-x", plain, false, "", agent.Start{}); got != codex+memory {
		t.Errorf("codex = %q, want it with the marker and memory server alone", got)
	}
	if got, _ := agentCommand("agy", "dev", "dev-x", plain, true, "", agent.Start{Model: "gemini-3.8-flash-low", Effort: "high"}); got != "export DEV_AGENT= && DEV_AGENT=agy "+tmux.ShellJoin("agy", "--model", "gemini-3.8-flash-low", "--effort", "high") {
		t.Errorf("agy = %q, want it with its model and effort", got)
	}
	if got, _ := agentCommand("agy", "dev", "dev-x", plain, true, "", agent.Start{}); got != "export DEV_AGENT= && DEV_AGENT=agy "+tmux.ShellJoin("agy") {
		t.Errorf("agy without a model or effort = %q, want it bare", got)
	}
	if got, _ := agentCommand("codex", "dev", "dev-x", plain, true, "", agent.Start{Model: "gpt-6-luna", Effort: "high"}); got != codex+" '-m' 'gpt-6-luna' '-c' 'model_reasoning_effort=high'"+workerMemory {
		t.Errorf("codex with a model and effort = %q", got)
	}
	approvalFlag := " " + tmux.ShellJoin(agent.CodexApprovalHook(exe)...)
	workerOpts := Options{Agent: "codex", Name: "dev", Mark: func(string) error { return nil }, CodexApprovalHook: true}
	if got, err := workerOpts.agentCommand("dev-x", plain, ""); err != nil || got != codex+workerMemory+approvalFlag {
		t.Errorf("codex worker with approval hook = %q, %v; want %q", got, err, codex+workerMemory+approvalFlag)
	}
	workerNoHook := Options{Agent: "codex", Name: "dev", Mark: func(string) error { return nil }}
	if got, err := workerNoHook.agentCommand("dev-x", plain, ""); err != nil || got != codex+workerMemory {
		t.Errorf("codex worker without approval hook = %q, %v; want %q", got, err, codex+workerMemory)
	}
	nonWorkerHook := Options{Agent: "codex", Name: "dev", CodexApprovalHook: true}
	if got, err := nonWorkerHook.agentCommand("dev-x", plain, ""); err != nil || got != codex+memory {
		t.Errorf("codex non-worker with CodexApprovalHook set = %q, %v; want %q", got, err, codex+memory)
	}
	if got, _ := agentCommand("codex", "dev", "dev-x", plain, true, "/state/rules.toml", agent.Start{}); !strings.Contains(got, codex+workerMemory+` -c "developer_instructions=$_dev_codex_rules"`) {
		t.Errorf("codex worker with rules = %q", got)
	}
	if got, _ := agentCommand("codex", "dev", "dev-x", plain, false, "", agent.Start{Effort: "xhigh"}); got != codex+" '-c' 'model_reasoning_effort=xhigh'"+memory {
		t.Errorf("codex with an effort = %q", got)
	}
	exe, eerr := os.Executable()
	if eerr != nil {
		t.Fatal(eerr)
	}
	if got, _ := agentCommand("opencode", "dev", "dev-x", plain, true, "", agent.Start{Model: "gemini-4-neon"}); got != "export DEV_AGENT= && DEV_AGENT=opencode "+tmux.ShellJoin(exe, "opencode-run", plain, "--model", "gemini-4-neon") {
		t.Errorf("opencode worker = %q, want dev opencode-run with its model", got)
	}
	if got, err := agentCommand("opencode", "dev", "boss-dev", plain, false, "", agent.Start{}); err == nil || got != "" {
		t.Errorf("opencode non-worker = %q, %v, want an error: workers only", got, err)
	}
	if got, err := agentCommand("unknown", "dev", "dev-x", plain, false, "", agent.Start{}); err == nil || got != "" {
		t.Errorf("unknown agent command = %q, %v, want an error and no command", got, err)
	}

	// A Codex worker commits in its worktree: the repository's git directory and the worktree's own are writable
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(repo, "wt")
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}, {"worktree", "add", "-q", wt}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git := filepath.Join(repo, ".git")
	for _, tt := range []struct {
		dir    string
		worker bool
		want   string
	}{
		{wt, true, workerMemory + ` '-c' 'sandbox_workspace_write.writable_roots=["` + git + `", "` + git + `/worktrees/wt"]'`},
		{repo, true, workerMemory + ` '-c' 'sandbox_workspace_write.writable_roots=["` + git + `"]'`},
		{wt, false, memory},
	} {
		if got, err := agentCommand("codex", "dev", "dev-x", tt.dir, tt.worker, "", agent.Start{}); err != nil || got != codex+tt.want {
			t.Errorf("codex in %s, worker %v = %q, %v; want %q", tt.dir, tt.worker, got, err, codex+tt.want)
		}
	}

	// An agy worker in a linked worktree gets session-scoped --settings merging existing user permissions with
	// read-only access to the repo's shared .git directory and the worktree's .git pointer file.
	home := t.TempDir()
	t.Setenv("HOME", home)
	agySettingsDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(agySettingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agySettingsDir, "settings.json"),
		[]byte(`{"permissions":{"allow":["command(dev)"],"deny":["read_file(.env)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wantAgySettings := `{"permissions":{"allow":["command(dev)","read_file(` + git + `)","read_file(` + filepath.Join(wt, ".git") + `)"],"deny":["read_file(.env)"]}}`
	agyPrefix := "export DEV_AGENT= && DEV_AGENT=agy "
	if got, err := agentCommand("agy", "dev", "dev-x", wt, true, "", agent.Start{Model: "gemini-4-neon-medium"}); err != nil ||
		got != agyPrefix+tmux.ShellJoin("agy", "--model", "gemini-4-neon-medium", "--settings", wantAgySettings) {
		t.Errorf("agy worker in worktree = %q, %v; want %q", got, err, agyPrefix+tmux.ShellJoin("agy", "--model", "gemini-4-neon-medium", "--settings", wantAgySettings))
	}
	if got, err := agentCommand("agy", "dev", "dev-x", repo, true, "", agent.Start{}); err != nil || got != agyPrefix+tmux.ShellJoin("agy") {
		t.Errorf("agy worker in main checkout = %q, %v; want bare agy", got, err)
	}
	if got, err := agentCommand("agy", "dev", "dev-x", wt, false, "", agent.Start{}); err != nil || got != agyPrefix+tmux.ShellJoin("agy") {
		t.Errorf("agy non-worker in worktree = %q, %v; want bare agy", got, err)
	}

	// agy gets --remote-control ONLY for non-worker boss-* and manager sessions (unless under DEV_PROOF).
	t.Setenv(agent.ProofEnv, "")
	for _, tt := range []struct {
		name    string
		session string
		worker  bool
		proof   string
		start   agent.Start
		want    []string
	}{
		{"agy boss-dev", "boss-dev", false, "", agent.Start{}, []string{"agy", "--remote-control"}},
		{"agy boss-dev with model", "boss-dev", false, "", agent.Start{Model: "gemini-4-neon-high"}, []string{"agy", "--model", "gemini-4-neon-high", "--remote-control"}},
		{"agy manager", "manager", false, "", agent.Start{}, []string{"agy", "--remote-control"}},
		{"agy boss-dev worker", "boss-dev", true, "", agent.Start{}, []string{"agy"}},
		{"agy manager worker", "manager", true, "", agent.Start{}, []string{"agy"}},
		{"agy plain session", "dev-x", false, "", agent.Start{}, []string{"agy"}},
		{"agy boss-dev under DEV_PROOF", "boss-dev", false, "1", agent.Start{}, []string{"agy"}},
		{"agy manager under DEV_PROOF", "manager", false, "1", agent.Start{}, []string{"agy"}},
	} {
		t.Setenv(agent.ProofEnv, tt.proof)
		got, err := agentCommand("agy", "dev", tt.session, plain, tt.worker, "", tt.start)
		if want := agyPrefix + tmux.ShellJoin(tt.want...); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", tt.name, got, err, want)
		}
	}
}

func fixed(w, h string, ok bool) sizeSource {
	return func() (string, string, bool) { return w, h, ok }
}

func TestTerminalSize(t *testing.T) {
	unused := func() (string, string, bool) {
		t.Fatal("source consulted after the chain stopped")
		return "", "", false
	}
	tests := []struct {
		name    string
		sources []sizeSource
		w, h    int
	}{
		{"first answer wins", []sizeSource{fixed("", "", false), fixed("120", "40", true), unused}, 120, 40},
		{"empty answer stops the chain", []sizeSource{fixed("", "", true), unused}, 80, 24},
		{"non-numeric per dimension", []sizeSource{fixed("12x", "50", true)}, 80, 50},
		{"negative is non-numeric", []sizeSource{fixed("200", "-1", true)}, 200, 24},
		{"no source answers", []sizeSource{fixed("1", "1", false)}, 80, 24},
	}
	for _, tt := range tests {
		if w, h := terminalSize(tt.sources...); w != tt.w || h != tt.h {
			t.Errorf("%s: %dx%d, want %dx%d", tt.name, w, h, tt.w, tt.h)
		}
	}
}

func TestEnvSizeNeedsBoth(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	if w, h, ok := envSize(env(map[string]string{"COLUMNS": "100", "LINES": "30"}))(); !ok || w != "100" || h != "30" {
		t.Errorf("both set: %q %q %v", w, h, ok)
	}
	if _, _, ok := envSize(env(map[string]string{"COLUMNS": "100"}))(); ok {
		t.Error("COLUMNS alone answered")
	}
}

// noServer is a tmux client with no server to answer.
var noServer = tmux.NewFake(func([]string) (string, error) { return "", errors.New("no server running") })

func TestSizeSourcesOrder(t *testing.T) {
	origTTY, origTput := ttySize, tputSize
	t.Cleanup(func() { ttySize, tputSize = origTTY, origTput })
	tputSize = fixed("3", "3", true)
	env := map[string]string{"COLUMNS": "2", "LINES": "2"}
	size := func() string {
		w, h := terminalSize(sizeSources(noServer, false, "", func(k string) string { return env[k] })...)
		return fmt.Sprintf("%dx%d", w, h)
	}

	ttySize = fixed("1", "1", true)
	if got := size(); got != "1x1" {
		t.Errorf("tty answering: %s, want stty to beat COLUMNS/LINES", got)
	}
	ttySize = fixed("", "", false)
	if got := size(); got != "2x2" {
		t.Errorf("no tty: %s, want COLUMNS/LINES to beat tput", got)
	}
	clear(env)
	if got := size(); got != "3x3" {
		t.Errorf("no tty or env: %s, want tput", got)
	}
}

func TestSizeSourcesOutsideTmuxNoTTY(t *testing.T) {
	origTTY, origTput := ttySize, tputSize
	t.Cleanup(func() { ttySize, tputSize = origTTY, origTput })
	ttySize, tputSize = fixed("1", "1", true), fixed("70", "20", true)
	var clients string
	c := tmux.NewFake(func(args []string) (string, error) {
		switch strings.Join(args, " ") {
		case "display-message -p -t =boss: #{window_width}" + tmux.Sep + "#{window_height}":
			return "200" + tmux.Sep + "50\n", nil
		case "display-message -p -t =gone: #{window_width}" + tmux.Sep + "#{window_height}":
			return tmux.Sep + "\n", nil // tmux prints empty formats for a missing session
		case "display-message -p #{client_width}" + tmux.Sep + "#{client_height}":
			return "100" + tmux.Sep + "30\n", nil
		case "list-clients -F #{client_width}" + tmux.Sep + "#{client_height}":
			return clients, nil
		}
		return "", fmt.Errorf("unexpected tmux %q", args)
	})
	size := func(boss string) string {
		w, h := terminalSize(sizeSources(c, false, boss, func(string) string { return "" })...)
		return fmt.Sprintf("%dx%d", w, h)
	}

	if got := size("boss"); got != "200x50" {
		t.Errorf("--boss: %s, want the boss's window to beat the tty", got)
	}
	if w, h := terminalSize(sizeSources(c, true, "boss", func(string) string { return "" })...); w != 200 || h != 50 {
		t.Errorf("--boss in tmux: %dx%d, want the boss's window to beat the client", w, h)
	}
	ttySize = fixed("", "", false)
	clients = "90" + tmux.Sep + "30\n" + "160" + tmux.Sep + "40\n" + "120" + tmux.Sep + "60\n"
	if got := size("gone"); got != "160x40" {
		t.Errorf("boss gone, no tty: %s, want the widest attached client", got)
	}
	if got := size(""); got != "160x40" {
		t.Errorf("no boss, no tty: %s, want the widest attached client", got)
	}
	clients = ""
	if got := size(""); got != "70x20" {
		t.Errorf("no boss, tty or client: %s, want tput", got)
	}
	if w, h := terminalSize(sizeSources(noServer, false, "boss", func(string) string { return "" })...); w != 70 || h != 20 {
		t.Errorf("no server: %dx%d, want tput", w, h)
	}
}

func TestTmuxSizeOutsideTmuxDefers(t *testing.T) {
	// The client is never used: outside tmux the source must not query it.
	if _, _, ok := tmuxSize(nil, false)(); ok {
		t.Error("tmux source answered outside tmux")
	}
}

func TestWorktreeFailureShownOnce(t *testing.T) {
	cause := errors.New("Not a git repo: /tmp/x")
	origEnsure, origTerminal := ensureWorktree, stdinIsTerminal
	t.Cleanup(func() { ensureWorktree, stdinIsTerminal = origEnsure, origTerminal })
	stdinIsTerminal = func() bool { return false }
	// Outside tmux notify only prints; inside it would also reach for a server.
	t.Setenv("TMUX", "")

	for _, tc := range []struct {
		name    string
		notices []string
		want    string
	}{
		{"failure only", nil, "❌ Not a git repo: /tmp/x\n"},
		{"notices echoed first", []string{"ℹ  Branch feat exists", "⚠  x"}, "ℹ  Branch feat exists\n⚠  x\n❌ Not a git repo: /tmp/x\n"},
	} {
		ensureWorktree = func(repoPath, name string, notify func(string)) (string, error) {
			if repoPath != "/home/u/x" || name != "feat" {
				t.Errorf("Ensure(%q, %q)", repoPath, name)
			}
			for _, n := range tc.notices {
				notify(n)
			}
			return "", cause
		}
		var out bytes.Buffer
		err := Run(tmux.New(), Options{Path: "/home/u/x", Name: "x", Worktree: "feat"}, &out)
		if !errors.Is(err, ErrShown) || !errors.Is(err, cause) {
			t.Errorf("%s: err = %v, want ErrShown wrapping the cause", tc.name, err)
		}
		if got := out.String(); got != tc.want {
			t.Errorf("%s: out = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A session that exists by now (another start made it meanwhile) keeps its claude: another model or effort for
// it is refused, not dropped. A start that marks its session as a worker, or saw none, refuses it at once, unmarked.
func TestRunExistingSessionRefusesStart(t *testing.T) {
	t.Setenv("TMUX", "")
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" && args[len(args)-1] == "#{@dev_model}\t#{@dev_effort}" {
			return "\tmedium\n", nil
		}
		return "", nil
	})
	opts := Options{Path: "/p", Name: "x", Detach: true}
	if err := Run(c, opts, &bytes.Buffer{}); err != nil {
		t.Errorf("reused without a model or effort = %v, want none", err)
	}
	opts.Start = agent.Start{Effort: "medium"}
	if err := Run(c, opts, &bytes.Buffer{}); err != nil {
		t.Errorf("reused with the effort it started with = %v, want none", err)
	}
	opts.Start = agent.Start{Effort: "low"}
	if err := Run(c, opts, &bytes.Buffer{}); err == nil || !strings.HasPrefix(err.Error(), "session x was started with --effort medium, not low") {
		t.Errorf("reused with another effort = %v, want it refused", err)
	}
	opts.Start = agent.Start{}
	opts.Mark = func(string) error { t.Error("marked a session Run didn't make"); return nil }
	if err := Run(c, opts, &bytes.Buffer{}); err == nil || !strings.HasPrefix(err.Error(), "session x was opened by someone else") {
		t.Errorf("a worker's start that finds a session = %v, want it refused", err)
	}
	// Outside tmux nothing is marked: a start that saw no session still refuses the one another caller made meanwhile
	opts.Mark, opts.New = nil, true
	if err := Run(c, opts, &bytes.Buffer{}); err == nil || !strings.HasPrefix(err.Error(), "session x was opened by someone else") {
		t.Errorf("a start outside tmux that finds a session = %v, want it refused", err)
	}
}

// Both starts saw no session and the other's new-session came first: told as a session found, and not Run's own. One
// Run made stays its own when the layout fails.
func TestRunLosesNewSession(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tt := range []struct {
		fails, stderr, want string
		created             bool
	}{
		{"new-session", "duplicate session: x", "session x was opened by someone else", false},
		{"split-window", "no space for new pane", "tmux split-window", true},
	} {
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "has-session":
				return "", &exec.ExitError{}
			case tt.fails:
				return "", &tmux.Error{Stderr: tt.stderr, Err: errors.New("exit status 1")}
			}
			return "", nil
		})
		created := false
		err := Run(c, Options{Path: "/p", Name: "x", Detach: true, New: true, Created: &created}, &bytes.Buffer{})
		if err == nil || !strings.HasPrefix(err.Error(), tt.want) || created != tt.created {
			t.Errorf("%s fails: Run = %v, created %v; want %q, %v", tt.fails, err, created, tt.want, tt.created)
		}
	}
}

// A new session that can't be marked is closed before its agent starts: the start run again makes it anew.
func TestRunClosesUnmarkedSession(t *testing.T) {
	t.Setenv("TMUX", "")
	var calls []string
	c := tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, args[0])
		if args[0] == "has-session" {
			return "", &exec.ExitError{}
		}
		return "", nil
	})
	err := Run(c, Options{Path: "/p", Name: "x", Detach: true, Mark: func(string) error { return errors.New("no mark") }}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no mark") || calls[len(calls)-1] != "kill-session" || slices.Contains(calls, "send-keys") {
		t.Errorf("Run = %v after %q, want the mark's error and the session closed with no agent started", err, calls)
	}
}

func TestCodexRulesReadBeforeLaunch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing rules.toml")
	line, err := agentCommand("codex", "app", "app", dir, false, path, agent.Start{})
	if err != nil {
		t.Fatal(err)
	}
	run := func() ([]byte, error) {
		return exec.Command("sh", "-c", "codex() { echo called \"$DEV_AGENT\" \"$@\"; }; "+line).CombinedOutput()
	}
	if out, err := run(); err == nil || bytes.Contains(out, []byte("called")) {
		t.Fatalf("missing rules: %s (%v)", out, err)
	}
	if err := os.WriteFile(path, []byte(`"quoted $HOME"`), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(); err != nil || !bytes.Contains(out, []byte("called codex ")) || !bytes.Contains(out, []byte(`developer_instructions="quoted $HOME"`)) {
		t.Fatalf("readable rules: %s (%v)", out, err)
	}
}

func TestRunCodexRules(t *testing.T) {
	t.Setenv("TMUX", "")
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(repo, ".claude", "worktrees", "fix")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "i").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v %s", err, out)
	}
	var typed string
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "has-session" {
			return "", &exec.ExitError{}
		}
		if args[0] == "send-keys" {
			typed += strings.Join(args, " ")
			// A long line is typed as its start file
			if file, ok := strings.CutPrefix(args[3], `eval "$(command cat '`); ok {
				line, err := os.ReadFile(strings.TrimSuffix(file, `')"`))
				if err != nil {
					t.Error(err)
				}
				typed += string(line)
			}
		}
		return "", nil
	})
	var dirs []string
	opts := Options{Path: repo, Name: "x", Worktree: "fix", Detach: true, Agent: agent.Codex, Mark: func(string) error { return nil },
		CodexRules: func(dir string) (string, error) { dirs = append(dirs, dir); return "", errors.New("unreadable") }}
	if err := Run(c, opts, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "codex rules: unreadable") || !slices.Equal(dirs, []string{wt}) {
		t.Errorf("a worker's start = %v, rules asked for %q; want them for %s and their error", err, dirs, wt)
	}
	opts.CodexRules = func(string) (string, error) { return "/rules", nil }
	if err := Run(c, opts, &bytes.Buffer{}); err != nil || !strings.Contains(typed, `"memory", "mcp", "x", "x-fix"`) {
		t.Errorf("a worker's start = %v typed %q; want its memory server with project x", err, typed)
	}
	opts.Mark = nil
	for _, file := range []string{"/rules", ""} {
		dirs, typed = nil, ""
		opts.CodexRules = func(dir string) (string, error) { dirs = append(dirs, dir); return file, nil }
		if err := Run(c, opts, &bytes.Buffer{}); err != nil || !slices.Equal(dirs, []string{wt}) || !strings.Contains(typed, "codex") ||
			strings.Contains(typed, "developer_instructions=") != (file != "") || !strings.Contains(typed, file) {
			t.Errorf("plain start with %q: %v, dirs %q, typed %q", file, err, dirs, typed)
		}
	}
	opts.CodexRules = func(string) (string, error) {
		t.Fatal("reattach must not read rules")
		return "", nil
	}
	found := tmux.NewFake(func(args []string) (string, error) { return "", nil })
	if err := Run(found, opts, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

// The worker's and the plain session's Codex launch in vitay carry no save server.
func TestCodexCommandVitayNoSaveServer(t *testing.T) {
	for _, worker := range []bool{false, true} {
		got, err := agentCommand("codex", "vitay", "vitay-x", t.TempDir(), worker, "", agent.Start{})
		if err != nil || !strings.Contains(got, "codex") || strings.Contains(got, "mcp_servers") {
			t.Errorf("worker %t: %q, %v; want codex with no save server", worker, got, err)
		}
	}
}

func TestOpenCodeLayoutNetwork(t *testing.T) {
	for model, want := range map[string]bool{"local/test": false, "gemini": true} {
		launched := false
		c := tmux.NewFake(func(args []string) (string, error) {
			if strings.Contains(strings.Join(args, " "), "lazygit status") {
				launched = true
			}
			return "", nil
		})
		opts := Options{Name: "proof", Agent: agent.OpenCode, Start: agent.Start{Model: model}}
		if err := opts.createLayout(c, "proof-worker", t.TempDir(), "worker", 120, 40, func(string) {}); err != nil {
			t.Fatal(err)
		}
		if launched != want {
			t.Errorf("%s: LazyGit started = %t", model, launched)
		}
	}
}

// A start line too long to type goes to a start file. It stays for the pane's shell once typed, also when a later
// step fails, and is removed when the session or the typing fails.
func TestLongStartFile(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	starts := filepath.Join(state, "dev", "starts")
	long := "codex " + strings.Repeat("x", agent.TypedMax)
	for _, tt := range []struct {
		fail string
		left bool
	}{{"", true}, {"new-window", true}, {"send-keys", false}, {"new-session", false}} {
		if err := os.RemoveAll(starts); err != nil {
			t.Fatal(err)
		}
		typed := ""
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "send-keys" && typed == "" {
				typed = args[3]
			}
			if args[0] == tt.fail {
				return "", errors.New("no " + tt.fail)
			}
			return "", nil
		})
		err := Options{Name: "proof"}.createLayout(c, "proof", t.TempDir(), long, 120, 40, func(string) {})
		if (err != nil) != (tt.fail != "") {
			t.Fatalf("failing %q: %v", tt.fail, err)
		}
		files, err := filepath.Glob(filepath.Join(starts, "*"))
		if err != nil || (len(files) == 1) != tt.left {
			t.Fatalf("failing %q: start files %q, %v; want one left: %t", tt.fail, files, err, tt.left)
		}
		if !tt.left {
			continue
		}
		line, err := os.ReadFile(files[0])
		if typed != `eval "$(command cat '`+files[0]+`')"` || err != nil || !strings.HasSuffix(string(line), " && "+long+"\n") {
			t.Errorf("failing %q: typed %q for %s holding %.80q, %v", tt.fail, typed, files[0], line, err)
		}
	}
}
