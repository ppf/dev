package agent

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestMarkedLookup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	stub := "#!/bin/sh\n[ ! -f called ] || exit 1\ntouch called\necho -trimpath=false\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", Marked(Agy, `sh -c 'echo "$GOFLAGS"'`, true))
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "-trimpath -trimpath=false\n" {
		t.Errorf("single lookup: %q, %v", out, err)
	}
	cmd = exec.Command("sh", "-c", Marked(Codex, "echo launched", true))
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil || len(out) > 0 {
		t.Errorf("launched after lookup failed: %q, %v", out, err)
	}
}

func TestMarkedGoFlags(t *testing.T) {
	dir := t.TempDir()
	const flags = `-mod=readonly --trimpath=false "-ldflags=-X main.v=$(false)"`
	file := filepath.Join(dir, "goenv")
	if err := os.WriteFile(file, []byte("GOFLAGS="+flags+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOENV", file)
	t.Setenv("GOFLAGS", "")
	for _, kind := range []string{Claude, Agy, Codex, OpenCode} {
		// Model Codex's filtered shell, which receives only its explicit override.
		worker := tmux.ShellJoin("sh", "-c", `
			if [ "$DEV_AGENT" = codex ]; then
				[ "$1" = -c ] || exit 1
				GOFLAGS="${2#shell_environment_policy.set.GOFLAGS=}" go env GOFLAGS
			else
				go env GOFLAGS
			fi
		`, "worker")
		script := Marked(kind, worker, true) + ` && test -z "$GOFLAGS"`
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "-trimpath "+flags {
			t.Errorf("%s child or parent flags: %q, %v", kind, out, err)
		}
	}
}

func TestResolve(t *testing.T) {
	tests := []struct {
		name, state, input string
		want               string
		ok                 bool
	}{
		{"working", Working, `{"session_id":"s"}`, Working, true},
		{"working subagent", Working, `{"agent_id":"a1"}`, "", false},
		{"working subagent null id", Working, `{"agent_id":null}`, "", false},
		{"working nested agent_id is not a subagent", Working, `{"tool_input":{"agent_id":"a1"}}`, Working, true},
		{"working ignores interrupt", Working, `{"is_interrupt":true}`, Working, true},
		{"tool-failed interrupted", ToolFailed, `{"is_interrupt": true}`, Idle, true},
		{"tool-failed not interrupted", ToolFailed, `{"is_interrupt":false}`, Working, true},
		{"tool-failed no interrupt field", ToolFailed, `{}`, Working, true},
		{"tool-failed interrupt string is not true", ToolFailed, `{"is_interrupt":"true"}`, Working, true},
		{"tool-failed nested interrupt", ToolFailed, `{"tool_response":{"is_interrupt":true}}`, Working, true},
		{"tool-failed subagent", ToolFailed, `{"agent_id":"a1","is_interrupt":true}`, "", false},
		{"waiting subagent still recorded", Waiting, `{"agent_id":"a1"}`, Waiting, true},
		{"idle", Idle, `{}`, Idle, true},
		{"clear", Clear, `{}`, Clear, true},
		{"unknown passes through", "bogus", `{}`, "bogus", true},
		{"json null", Working, `null`, Working, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := Resolve(tt.state, []byte(tt.input))
			if err != nil || got != tt.want || ok != tt.ok {
				t.Errorf("Resolve(%q, %s) = %q, %v, %v; want %q, %v, nil", tt.state, tt.input, got, ok, err, tt.want, tt.ok)
			}
		})
	}
}

func TestResolveMalformed(t *testing.T) {
	for _, input := range []string{"", "{", "[]", `"x"`, "not json"} {
		for _, state := range []string{Working, Idle} {
			if got, ok, err := Resolve(state, []byte(input)); err == nil {
				t.Errorf("Resolve(%q, %q) = %q, %v, nil; want error", state, input, got, ok)
			}
		}
	}
}

func TestHookSession(t *testing.T) {
	tests := []struct {
		name, input string
		want        Session
	}{
		{"session", `{"session_id":"0a1b-2c","transcript_path":"/t/0a1b-2c.jsonl"}`, Session{"0a1b-2c", "/t/0a1b-2c.jsonl"}},
		{"no session", `{}`, Session{}},
		{"json null", `null`, Session{}},
		{"id with shell characters", `{"session_id":"x; rm -rf ~","transcript_path":"/t"}`, Session{}},
		{"id read as an option", `{"session_id":"-p","transcript_path":"/t"}`, Session{}},
		{"id not a string", `{"session_id":7,"transcript_path":"/t"}`, Session{}},
		{"transcript with a tab", `{"session_id":"s","transcript_path":"/t\tx"}`, Session{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HookSession([]byte(tt.input)); got != tt.want {
				t.Errorf("HookSession(%s) = %+v, want %+v", tt.input, got, tt.want)
			}
		})
	}
}

func TestRecord(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	session := " ; set-option -p -t %1 @agent_session s ; set-option -p -t %1 @agent_transcript /t/s.jsonl"
	noSession := " ; set-option -pu -t %1 @agent_session ; set-option -pu -t %1 @agent_transcript"
	noSocket := " ; set-option -pu -t %1 @agent_socket ; set-option -pu -t %1 @agent_pid"
	recorded := "set-option -pF -t %1 @agent_since #{?#{&&:#{==:#{@agent_state},idle},#{@agent_since}},#{@agent_since},100} ; set-option -p -t %1 @agent_active 100 ; set-option -p -t %1 @agent_state idle ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"
	tests := []struct {
		name, state string
		session     Session
		want        string
	}{
		{"state and session", Idle, Session{"s", "/t/s.jsonl"}, recorded + noSocket + session},
		{"no session unsets the old one", Idle, Session{}, recorded + noSocket + noSession},
		{"a decision starts its own stretch", Waiting, Session{}, "set-option -pF -t %1 @agent_since 100 ; set-option -p -t %1 @agent_active 100 ; set-option -p -t %1 @agent_state waiting ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -p -t %1 @agent_waiting_for permission_prompt" + noSocket + noSession},
		{"clear unsets everything but the ended conversation", Clear, Session{"s", "/t/s.jsonl"},
			"set-option -pu -t %1 @agent_state ; set-option -pu -t %1 @agent_cmd ; set-option -pu -t %1 @agent_cost ; set-option -pu -t %1 @agent_context ; set-option -pu -t %1 @agent_since ; set-option -pu -t %1 @agent_active ; set-option -pu -t %1 @agent_question ; set-option -pu -t %1 @agent_socket ; set-option -pu -t %1 @agent_mode ; set-option -pu -t %1 @agent_pid" +
				" ; set-option -p -t %1 @agent_ended_session s ; set-option -p -t %1 @agent_ended_transcript /t/s.jsonl" + noSession},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			c := tmux.NewFake(func(args []string) (string, error) {
				calls = append(calls, strings.Join(args, " "))
				return "", nil
			})
			h := Hook{}
			if tt.state == Waiting {
				h = Hook{Event: "Notification", NotificationType: "permission_prompt"}
			}
			if err := Record(c, "%1", tt.state, tt.session, h); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 || calls[0] != tt.want {
				t.Errorf("calls = %q, want one: %q", calls, tt.want)
			}
		})
	}
}

func TestTouch(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	var calls []string
	c := tmux.NewFake(func(args []string) (string, error) { calls = append(calls, strings.Join(args, " ")); return "", nil })
	if err := Touch(c, "%1"); err != nil {
		t.Fatal(err)
	}
	if want := "set-option -p -t %1 @agent_active 100"; len(calls) != 1 || calls[0] != want {
		t.Errorf("calls = %q, want one: %q", calls, want)
	}
}

func TestDialogGone(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	var calls [][]string
	c := tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, args)
		return "", nil
	})
	if err := DialogGone(c, "%1", Idle, "50"); err != nil {
		t.Fatal(err)
	}
	want := []string{"if-shell", "-F", "-t", "%1", "#{&&:#{==:#{@agent_state},waiting},#{==:#{@agent_since},50}}",
		"set-option -p -t %1 @agent_state idle ; set-option -p -t %1 @agent_since 100 ; set-option -pu -t %1 @agent_question"}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("calls = %q, want one: %q", calls, want)
	}
}

func TestInterrupted(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	var calls [][]string
	c := tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, args)
		return "", nil
	})
	if err := Interrupted(c, "%1", "50", "7"); err != nil {
		t.Fatal(err)
	}
	want := []string{"if-shell", "-F", "-t", "%1", "#{&&:#{==:#{@agent_state},working},#{&&:#{==:#{@agent_since},50},#{==:#{@agent_prompts},7}}}",
		"set-option -p -t %1 @agent_state idle ; set-option -p -t %1 @agent_since 100 ; set-option -pu -t %1 @agent_question"}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("calls = %q, want one: %q", calls, want)
	}
}

func TestCleared(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	var calls [][]string
	c := tmux.NewFake(func(args []string) (string, error) {
		calls = append(calls, args)
		return "", nil
	})
	if err := Cleared(c, "%1", "claude"); err != nil {
		t.Fatal(err)
	}
	want := []string{"if-shell", "-F", "-t", "%1", "#{&&:#{==:#{@agent_state},},#{==:#{pane_current_command},claude}}",
		"set-option -p -t %1 @agent_state waiting ; set-option -p -t %1 @agent_waiting_for not_ready ; set-option -p -t %1 @agent_since 100 ; set-option -p -t %1 @agent_active 100 ; " +
			"set-option -pF -t %1 @agent_cmd '#{pane_current_command}'"}
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("calls = %q, want one: %q", calls, want)
	}
}

func TestRecordClearStart(t *testing.T) {
	for _, tt := range []struct {
		source, session string
		guarded         bool
	}{
		{"clear", "s1", true},
		{"resume", "s1", false}, // a crash may have left its own session working
		{"clear", "", false},
	} {
		var calls [][]string
		c := tmux.NewFake(func(args []string) (string, error) {
			calls = append(calls, args)
			return "", nil
		})
		if err := Record(c, "%1", Idle, Session{tt.session, `/t/a "b" $c.jsonl`}, Hook{Event: "SessionStart", Source: tt.source}); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 {
			t.Fatalf("%s %q: calls = %q, want one", tt.source, tt.session, calls)
		}
		guarded := slices.Equal(calls[0][:min(5, len(calls[0]))], []string{"if-shell", "-F", "-t", "%1", "#{!=:#{@agent_session},s1}"})
		if guarded != tt.guarded {
			t.Errorf("%s %q: guarded = %v: %q", tt.source, tt.session, guarded, calls[0])
		}
		if want := `"@agent_transcript" "/t/a \"b\" \$c.jsonl"`; guarded && !strings.HasSuffix(calls[0][5], want) {
			t.Errorf("writes = %s, want them to end in %s", calls[0][5], want)
		}
	}
}

func TestAgyPermission(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	for _, claim := range []string{"agy-dialog-100000000000", "agy-dialog-99"} {
		var calls [][]string
		c := tmux.NewFake(func(args []string) (string, error) {
			calls = append(calls, args)
			if args[0] == "display-message" {
				return claim + "\n", nil
			}
			return "", nil
		})
		q, recorded, err := AgyPermission(c, "%1", "50", "7", "55", "Bash", `echo "$HOME" \ x`, "Run this command?")
		if err != nil || recorded != (claim == "agy-dialog-100000000000") || q.Nonce != "agy-dialog-100000000000" || q.Ask() != `allow Bash: echo "$HOME" \ x` {
			t.Errorf("claim %s: AgyPermission = %+v, %v, %v", claim, q, recorded, err)
		}
		want := []string{"if-shell", "-F", "-t", "%1", "#{&&:#{==:#{@agent_state},working},#{&&:#{==:#{@agent_since},50},#{&&:#{==:#{@agent_prompts},7},#{==:#{@agent_active},55}}}}",
			"set-option -p -t %1 @agent_state waiting ; set-option -p -t %1 @agent_since 100 ; set-option -p -t %1 @agent_waiting_for permission_prompt ; " +
				`set-option -p -t %1 @agent_question "{\"tool\":\"Bash\",\"nonce\":\"agy-dialog-100000000000\",\"command\":\"echo \\\"\$HOME\\\" \\\\ x\",\"description\":\"Run this command?\"}" ; ` +
				"set-option -p -t %1 @agent_agy_claim agy-dialog-100000000000"}
		if len(calls) != 2 || !slices.Equal(calls[0], want) {
			t.Errorf("calls = %q, want first: %q", calls, want)
		}
	}
	if _, _, err := AgyPermission(tmux.NewFake(func([]string) (string, error) { return "", errors.New("boom") }), "%1", "50", "7", "55", "", "ls", "?"); err == nil {
		t.Error("a failed write: no error")
	}
	// File access sets Question.File; generic menu without what uses Tool="dialog" and shows title in Ask().
	fake := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display-message" {
			return "agy-dialog-100000000000\n", nil
		}
		return "", nil
	})
	fq, rec, err := AgyPermission(fake, "%1", "50", "7", "55", "Read", "/Users/storm/repo/.git", "Allow access to this file?")
	if err != nil || !rec || fq.File != "/Users/storm/repo/.git" || fq.Command != "" || fq.Ask() != "allow Read: /Users/storm/repo/.git" {
		t.Errorf("file access: AgyPermission = %+v, %v, %v", fq, rec, err)
	}
	mq, rec, err := AgyPermission(fake, "%1", "50", "7", "55", "", "", "Approve this action?")
	if err != nil || !rec || mq.Tool != "dialog" || mq.Ask() != "allow dialog: Approve this action?" {
		t.Errorf("generic menu: AgyPermission = %+v, %v, %v", mq, rec, err)
	}
}

func TestResumeCommand(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(transcript, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	settings := `{"env":{"BASH_MAX_OUTPUT_LENGTH":"12000"},"hooks":{"PreToolUse":[{"hooks":[{"command":"'/bin/dev' 'question' '--page'","statusMessage":"The question waits on the manager page (dev)","timeout":86460,"type":"command"}],"matcher":"AskUserQuestion"}],"SessionStart":[{"hooks":[{"command":"'/bin/dev' 'state' 'idle'","timeout":5,"type":"command"}],"matcher":"compact"}]},"remoteControlAtStartup":false}`
	noRC := tmux.ShellJoin("--settings", settings)
	both := Start{Model: "sonnet", Effort: "medium"}
	dir := t.TempDir()
	tests := []struct {
		name, kind, id, transcript string
		worker                     bool
		start                      Start
		want                       string
		resumed, ok                bool
	}{
		{"resumes its conversation", Claude, "s", transcript, false, Start{}, `'claude' '--resume' 's' '--remote-control=dev-x'`, true, true},
		{"transcript gone", Claude, "s", transcript + ".gone", false, Start{}, `'claude' '--remote-control=dev-x'`, false, true},
		{"no id", Claude, "", transcript, false, Start{}, `'claude' '--remote-control=dev-x'`, false, true},
		{"id unsafe to type", Claude, "s; rm -rf ~", transcript, false, Start{}, `'claude' '--remote-control=dev-x'`, false, true},
		{"a worker resumes without Remote Control", Claude, "s", transcript, true, Start{}, `CLAUDE_CODE_SUBAGENT_MODEL=sonnet ` + `'claude' '--resume' 's' ` + noRC, true, true},
		{"a fresh worker too", Claude, "", transcript, true, Start{}, `CLAUDE_CODE_SUBAGENT_MODEL=sonnet ` + `'claude' ` + noRC, false, true},
		{"unknown kind", "codex", "s", transcript, false, Start{}, "", false, false},
		{"a resume keeps the model itself, so only the effort", Claude, "s", transcript, true, both, `CLAUDE_CODE_SUBAGENT_MODEL=sonnet ` + `'claude' '--resume' 's' '--effort' 'medium' ` + noRC, true, true},
		{"a resume started with a model alone", Claude, "s", transcript, false, Start{Model: "sonnet"}, `'claude' '--resume' 's' '--remote-control=dev-x'`, true, true},
		{"a fresh agent gets the model too", Claude, "s", transcript + ".gone", true, both, `CLAUDE_CODE_SUBAGENT_MODEL=sonnet ` + `'claude' '--model' 'sonnet' '--effort' 'medium' ` + noRC, false, true},
		{"a model is typed as one argument", Claude, "", transcript, false, Start{Model: "claude-opus-5-5[1m]"}, `'claude' '--model' 'claude-opus-5-5[1m]' '--remote-control=dev-x'`, false, true},
		{"agy resumes with model and effort", Agy, "conv-1", transcript, true, Start{Model: "gemini-4-neon-medium", Effort: "medium"}, `'agy' '--resume' 'conv-1' '--model' 'gemini-4-neon-medium' '--effort' 'medium'`, true, true},
		{"agy transcript gone starts fresh", Agy, "conv-1", transcript + ".gone", true, Start{Model: "gemini-4-neon-medium"}, `'agy' '--model' 'gemini-4-neon-medium'`, false, true},
		{"agy unsafe id starts fresh", Agy, "bad;id", transcript, false, Start{Model: "gemini-4-neon-low"}, `'agy' '--model' 'gemini-4-neon-low'`, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exe := ""
			if tt.worker {
				exe = "/bin/dev"
			}
			got, resumed, err := ResumeCommand(tt.kind, tt.id, tt.transcript, "dev-x", dir, exe, "", tt.start)
			if got != tt.want || resumed != tt.resumed || (err == nil) != tt.ok {
				t.Errorf("ResumeCommand = %q, %v, %v; want %q, %v, ok %v", got, resumed, err, tt.want, tt.resumed, tt.ok)
			}
		})
	}
}

func TestResumeCommandSubagent(t *testing.T) {
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(transcript, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, exe, subagent, wantPrefix string }{
		{"a resumed worker's subagents on the model given", "/bin/dev", "fable", "CLAUDE_CODE_SUBAGENT_MODEL=fable 'claude' '--resume' 's' "},
		{"none given: sonnet", "/bin/dev", "", "CLAUDE_CODE_SUBAGENT_MODEL=sonnet 'claude' '--resume' 's' "},
		{"not a worker: no subagent model", "", "fable", "'claude' '--resume' 's' "},
	} {
		got, resumed, err := ResumeCommand(Claude, "s", transcript, "dev-x", t.TempDir(), tt.exe, tt.subagent, Start{Model: "fable"})
		if err != nil || !resumed || !strings.HasPrefix(got, tt.wantPrefix) {
			t.Errorf("%s: ResumeCommand = %q, %v, %v; want prefix %q", tt.name, got, resumed, err, tt.wantPrefix)
		}
	}
}

func TestTrusted(t *testing.T) {
	for _, tt := range []struct{ stateCmd, command, want string }{
		{"2.1.0", "2.1.0", Working},
		{"codex", "codex", Working},
		{"agy", "agy", Working},
		{"2.1.0", "zsh", ""},
		{"", "", ""},
		{"grok", "grok", ""}, // left by an older dev state
		{"grok-1.0.62-mac", "grok-1.0.62-mac", ""},
	} {
		if got := Trusted(Working, tt.stateCmd, tt.command); got != tt.want {
			t.Errorf("Trusted(%q, %q) = %q, want %q", tt.stateCmd, tt.command, got, tt.want)
		}
	}
}

func TestDetect(t *testing.T) {
	claude := Pane{Window: 1, ID: "%2", Command: "2.1.3", State: Waiting, StateCmd: "2.1.3"}
	tests := []struct {
		name    string
		panes   []Pane
		sidebar string
		wantID  string
		label   string
		state   string
	}{
		{"none", nil, "%0", "", "", ""},
		{"claude", []Pane{{Window: 1, ID: "%1", Command: "zsh"}, claude}, "%0", "%2", "Claude", Waiting},
		{"claude in other window ignored", []Pane{{Window: 2, ID: "%2", Command: "2.1.3", StateCmd: "2.1.3"}}, "%0", "", "", ""},
		{"sidebar excluded", []Pane{claude}, "%2", "", "", ""},
		{"no sidebar", []Pane{claude}, "", "%2", "Claude", Waiting},
		{"crash leftover in lazygit", []Pane{{Window: 1, ID: "%2", Command: "lazygit", State: Working, StateCmd: "2.1.3"}}, "%0", "", "", ""},
		{"nvim without hook", []Pane{{Window: 1, ID: "%2", Command: "nvim"}}, "%0", "", "", ""},
		{"shell without hook", []Pane{{Window: 1, ID: "%2", Command: "zsh"}}, "%0", "", "", ""},
		{"grok is a plain pane", []Pane{{Window: 1, ID: "%5", Command: "grok"}}, "%0", "", "", ""},
		{"old grok hook state is ignored", []Pane{{Window: 1, ID: "%5", Command: "grok-1.0.62-mac", State: Waiting, StateCmd: "grok-1.0.62-mac"}}, "%0", "", "", ""},
		{"codex", []Pane{{Window: 1, ID: "%3", Command: "codex", State: Working}}, "%0", "%3", "Codex", ""},
		{"codex with matching state", []Pane{{Window: 1, ID: "%3", Command: "codex", State: Idle, StateCmd: "codex"}}, "%0", "%3", "Codex", Idle},
		{"codex with stale state", []Pane{{Window: 1, ID: "%3", Command: "codex-aarch64", State: Idle, StateCmd: "2.1.3"}}, "%0", "%3", "Codex", ""},
		{"codexx is not codex", []Pane{{Window: 1, ID: "%3", Command: "codexx"}}, "%0", "", "", ""},
		{"claude beats earlier codex", []Pane{{Window: 1, ID: "%3", Command: "codex"}, claude}, "%0", "%2", "Claude", Waiting},
		{"first codex wins", []Pane{{Window: 1, ID: "%3", Command: "codex"}, {Window: 1, ID: "%4", Command: "codex"}}, "%0", "%3", "Codex", ""},
		{"agy", []Pane{{Window: 1, ID: "%6", Command: "agy", State: Working, StateCmd: "agy"}}, "%0", "%6", "Agy", Working},
		{"agy without hook", []Pane{{Window: 1, ID: "%6", Command: "agy"}}, "%0", "%6", "Agy", ""},
		{"claude beats earlier agy", []Pane{{Window: 1, ID: "%6", Command: "agy"}, claude}, "%0", "%2", "Claude", Waiting},
		{"agy beats earlier codex", []Pane{{Window: 1, ID: "%3", Command: "codex"}, {Window: 1, ID: "%6", Command: "agy"}}, "%0", "%6", "Agy", ""},
		{"agy beats later codex", []Pane{{Window: 1, ID: "%6", Command: "agy"}, {Window: 1, ID: "%3", Command: "codex"}}, "%0", "%6", "Agy", ""},
		{"opencode", []Pane{{Window: 1, ID: "%7", Command: "opencode", State: Waiting, StateCmd: "opencode"}}, "%0", "%7", "OpenCode", Waiting},
		{"opencode before its bridge recorded", []Pane{{Window: 1, ID: "%7", Command: "opencode", State: Idle, StateCmd: "dev"}}, "%0", "%7", "OpenCode", ""},
		{"opencode is never claude", []Pane{{Window: 1, ID: "%7", Command: "opencode", State: Idle, StateCmd: "opencode"}, {Window: 1, ID: "%3", Command: "codex"}}, "%0", "%7", "OpenCode", Idle},
		{"first agy wins", []Pane{{Window: 1, ID: "%6", Command: "agy"}, {Window: 1, ID: "%7", Command: "agy"}}, "%0", "%6", "Agy", ""},
		{"claude beats both earlier agents", []Pane{{Window: 1, ID: "%3", Command: "codex"}, {Window: 1, ID: "%6", Command: "agy"}, claude}, "%0", "%2", "Claude", Waiting},
		{"agyx is not agy", []Pane{{Window: 1, ID: "%6", Command: "agyx"}}, "%0", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Detect(tt.panes, tt.sidebar)
			if ok != (tt.wantID != "") || got.Pane.ID != tt.wantID || got.Label != tt.label || got.State != tt.state {
				t.Errorf("Detect = %+v, %v; want ID %q, Label %q, State %q", got, ok, tt.wantID, tt.label, tt.state)
			}
		})
	}
}

func TestAgyHook(t *testing.T) {
	const ids = `"conversationId":"110c93f6-c88f","transcriptPath":"/t.jsonl","cwd":"/w"`
	const session = `"session_id":"110c93f6-c88f","transcript_path":"/t.jsonl"`
	const ask = `{"hookEventName":"PreToolUse","toolCall":{"name":"ask_question","args":{"questions":[{"is_multi_select":false,` +
		`"options":["(Recommended) Red","Blue"],"question":"Do you prefer red or blue?"}]}},` + ids + `}`
	tests := []struct {
		input        string
		kind         AgyKind
		want         string // its input in Claude's shape
		backgrounded bool
	}{
		{`{"hookEventName":"SessionStart",` + ids + `}`, AgySessionStart,
			`{"cwd":"/w","hook_event_name":"SessionStart","prompt":"","session_id":"110c93f6-c88f","source":"startup","transcript_path":"/t.jsonl"}`, false},
		{`{"hookEventName":"PreInvocation","invocationNum":0,"lastUserInput":"say ok",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","hook_event_name":"UserPromptSubmit","prompt":"say ok",` + session + `}`, false},
		{`{"hookEventName":"Stop","fullyIdle":true,"lastUserInput":"say ok",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","hook_event_name":"Stop","last_assistant_message":"","prompt":"say ok",` + session + `}`, false},
		{`{"hookEventName":"Stop","fullyIdle":false,"lastUserInput":"say ok",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","hook_event_name":"Stop","last_assistant_message":"","prompt":"say ok",` + session + `}`, true},
		{`{"hookEventName":"Stop","lastUserInput":"say ok",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","hook_event_name":"Stop","last_assistant_message":"","prompt":"say ok",` + session + `}`, false},
		{ask, AgyAsk, `{"cwd":"/w","hook_event_name":"Notification","message":"Do you prefer red or blue? ((Recommended) Red / Blue)",` +
			`"notification_type":"permission_prompt","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","error":"quota exceeded","terminationReason":"ERROR",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"quota exceeded","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","error":"","terminationReason":"ERROR",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"ERROR","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","error":{"code":429},` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"{\"code\":429}","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","error":null,"terminationReason":"TERMINATION_REASON_ERROR",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"ERROR","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","fullyIdle":false,"terminationReason":"MAX_INVOCATIONS",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"MAX_INVOCATIONS","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","terminationReason":"TERMINATION_REASON_MAX_FORCED_INVOCATIONS",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"MAX_FORCED_INVOCATIONS","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","terminationReason":"EXECUTOR_TERMINATION_REASON_MAX_TOKEN_BUDGET_EXCEEDED",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","error":"MAX_TOKEN_BUDGET_EXCEEDED","hook_event_name":"StopFailure","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"Stop","error":"","terminationReason":"USER_CANCELED",` + ids + `}`, AgyTurn,
			`{"cwd":"/w","hook_event_name":"Stop","last_assistant_message":"","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"PostToolUse","toolCall":{"name":"ask_question"},` + ids + `}`, AgyToolDone,
			`{"cwd":"/w","hook_event_name":"PostToolUse","prompt":"",` + session + `}`, false},
		{`{"hookEventName":"PreToolUse","toolCall":{"name":"run_command"},` + ids + `}`, AgyTool, "", false},
		{`{"hookEventName":"PreInvocation","invocationNum":1,` + ids + `}`, AgyProgress, "", false},
		{`{"hookEventName":"PostInvocation","invocationNum":0,` + ids + `}`, AgyProgress, "", false},
	}
	for _, tt := range tests {
		ev, err := AgyHook([]byte(tt.input))
		if err != nil || ev.Kind != tt.kind || string(ev.Input) != tt.want || ev.Backgrounded != tt.backgrounded {
			t.Errorf("AgyHook(%s) = %v %s bg=%v, %v; want %v %s bg=%v", tt.input, ev.Kind, ev.Input, ev.Backgrounded, err, tt.kind, tt.want, tt.backgrounded)
		}
		if tt.want != "" && HookSession(ev.Input) != (Session{ID: "110c93f6-c88f", Transcript: "/t.jsonl"}) {
			t.Errorf("AgyHook(%s): session %+v", tt.input, HookSession(ev.Input))
		}
	}
	ev, _ := AgyHook([]byte(ask))
	want := Question{Tool: AskUserQuestion, Questions: []Ask{{Question: "Do you prefer red or blue?",
		Options: []Choice{{Label: "(Recommended) Red"}, {Label: "Blue"}}}}}
	if !reflect.DeepEqual(ev.Question, want) {
		t.Errorf("AgyHook(ask_question).Question = %+v, want %+v", ev.Question, want)
	}
	ev, _ = AgyHook([]byte(`{"hookEventName":"PreToolUse","toolCall":{"name":"ask_question","args":{"questions":[` +
		`{"is_multi_select":true,"options":["A","B"],"question":"Which?"},{"options":[],"question":"Why?"}]}}}`))
	if got := ev.Question.Ask(); got != "Which? (A / B) +1 more" || !ev.Question.Questions[0].MultiSelect {
		t.Errorf("AgyHook(two questions): %q, %+v", got, ev.Question)
	}
	for _, input := range []string{"{", `{"hookEventName":"PreInvocation"}`, `{"hookEventName":"PreToolUse","toolCall":{"name":"ask_question","args":{"question":"Red?"}}}`} {
		if _, err := AgyHook([]byte(input)); err == nil {
			t.Errorf("AgyHook(%s): no error", input)
		}
	}
}

func TestAgyLastReply(t *testing.T) {
	dir := t.TempDir()
	write := func(lines ...string) string {
		path := filepath.Join(dir, "transcript_full.jsonl")
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const (
		user  = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nsay ok\n</USER_REQUEST>"}`
		call  = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","tool_calls":[{"name":"run_command"}]}`
		ran   = `{"step_index":2,"source":"MODEL","type":"GENERIC","content":"Command exited with code 0."}`
		reply = `{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","content":"hi"}`
	)
	tests := []struct {
		name  string
		lines []string
		want  string
	}{
		{"its reply after a tool call", []string{user, call, ran, reply}, "hi"},
		{"a turn with no reply yet", []string{reply, user, call}, ""},
		{"no turn", nil, ""},
	}
	for _, tt := range tests {
		if got, err := AgyLastReply(write(tt.lines...)); err != nil || got != tt.want {
			t.Errorf("%s: AgyLastReply = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	if got, err := AgyLastReply(write(user, "", reply, "")); err != nil || got != "hi" {
		t.Errorf("blank lines: AgyLastReply = %q, %v", got, err)
	}
	// Past its tail: the cut line is left out, and a tail without a prompt or reply is an error
	long := `{"type":"GENERIC","content":"` + strings.Repeat("x", agyTail) + `"}`
	if got, err := AgyLastReply(write(long, user, call, ran, reply)); err != nil || got != "hi" {
		t.Errorf("a long transcript: AgyLastReply = %q, %v", got, err)
	}
	// A tail starting right on a line: that line is whole
	exact := `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"` + strings.Repeat("y", agyTail-len(`{"source":"MODEL","type":"PLANNER_RESPONSE","content":""}`)-1) + `"}`
	if got, err := AgyLastReply(write(user, exact)); err != nil || !strings.HasPrefix(got, "yyy") {
		t.Errorf("a tail starting on its line: AgyLastReply = %.10q, %v", got, err)
	}
	if _, err := AgyLastReply(write(user, long)); err == nil {
		t.Error("a tail of one cut line: no error")
	}
	if _, err := AgyLastReply(write(user, "{")); err == nil {
		t.Error("a line that isn't JSON: no error")
	}
	if _, err := AgyLastReply(filepath.Join(dir, "gone.jsonl")); err == nil {
		t.Error("no transcript: no error")
	}
}

func TestAgyModels(t *testing.T) {
	out := "gemini-3.8-flash-high\tGemini 3.8 Flash (High)\ngemini-3.8-flash-low\tGemini 3.8 Flash (Low)\nclaude-sonnet-4-6\tClaude Sonnet 4.6 (Thinking)\n"
	if got := AgyModels(out); !slices.Equal(got, []string{"gemini-3.8-flash-high", "gemini-3.8-flash-low", "claude-sonnet-4-6"}) {
		t.Errorf("AgyModels = %q", got)
	}
	if got := AgyModels("Fetching available models...\n"); got != nil {
		t.Errorf("AgyModels without a model = %q, want none", got)
	}
}

func TestBackgrounded(t *testing.T) {
	// A real Claude 2.1.302 Stop, paths trimmed: a subagent and a shell started with run_in_background
	captured := `{"session_id":"859a43b1","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"launched",` +
		`"background_tasks":[{"id":"a33ece8726c455030","type":"subagent","status":"running","description":"Sleep 45 subagent","agent_type":"general-purpose"},` +
		`{"id":"boqhda862","type":"shell","status":"running","description":"Sleep 30 seconds in background","command":"sleep 30"}],"session_crons":[]}`
	for input, want := range map[string]bool{
		captured: true,
		`{"hook_event_name":"Stop","background_tasks":[{"type":"shell","status":"pending"}]}`:                                              true,
		`{"hook_event_name":"Stop","background_tasks":[{"type":"dream","status":"running"},{"type":"workflow","status":"running"}]}`:       true,
		`{"hook_event_name":"Stop","background_tasks":[{"type":"subagent","status":"completed"}]}`:                                         false,
		`{"hook_event_name":"Stop","background_tasks":[{"type":"subagent"}]}`:                                                              false,
		`{"hook_event_name":"Stop","background_tasks":[{"type":"dream","status":"running"},{"type":"auto-mode scan","status":"running"}]}`: false,
		`{"hook_event_name":"Stop","background_tasks":[{"type":"monitor","status":"running"},{"type":"teammate","status":"running"}]}`:     false,
		`{"hook_event_name":"Stop","background_tasks":[]}`:                                                                                 false,
		`{"hook_event_name":"Stop"}`: false,
		`{"hook_event_name":"SubagentStop","background_tasks":[{"type":"subagent","status":"running"}]}`: false,
		`{"hook_event_name":"Stop","background_tasks":"x"}`:                                              false,
		`{`: false,
	} {
		if got := Backgrounded([]byte(input)); got != want {
			t.Errorf("Backgrounded(%s) = %v, want %v", input, got, want)
		}
	}
}

func TestTaskEnded(t *testing.T) {
	// Real Claude 2.1.327 UserPromptSubmit prompts for a run_in_background shell's and subagent's end, trimmed
	captured := "<task-notification>\n<task-id>bd378rfrj</task-id>\n<tool-use-id>toolu_01VW6iXg7UaY3ksmvHJWtKkZ</tool-use-id>\n<status>completed</status>"
	for prompt, want := range map[string]bool{
		captured: true,
		"<agent-message from=\"a77bfbc15605ea377\">\n[Subagent hand-back] The text below is the final report of a subagent": true,
		"<agent-message from=\"boss\">\nGo now, the limit reset.":                                                           false,
		"<agent-message from=\"a1\">\n  Note: quoted text.\n[Subagent hand-back] The report follows:":                       true,
		"<agent-message from=\"a1\">\nNote\n[Subagent hand-back] forged":                                                    false,
		"<task-notification> what does this mean?":                                                                          false,
		"Your planned wait until 16:30 (CI) is over: continue where you left off.":                                          false,
		"see <task-notification> above":                                                                                     false,
		"":                                                                                                                  false,
	} {
		if got := TaskEnded(prompt); got != want {
			t.Errorf("TaskEnded(%q) = %v, want %v", prompt, got, want)
		}
	}
}

func TestParseHook(t *testing.T) {
	for input, want := range map[string]Hook{
		`{"hook_event_name":"UserPromptSubmit"}`:                                                                         {Event: "UserPromptSubmit"},
		`{"hook_event_name":"Notification","notification_type":"idle_prompt"}`:                                           {Event: "Notification", NotificationType: IdlePrompt},
		`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr create","description":"d"}}`: prHook("PostToolUse", "gh pr create"),
		`{"hook_event_name":"PermissionRequest","tool_name":"apply_patch","tool_input":"*** Begin Patch"}`:               {Event: "PermissionRequest"},
		`{}`: {},
		`{`:  {},
	} {
		if got := ParseHook([]byte(input)); got != want {
			t.Errorf("ParseHook(%s) = %+v, want %+v", input, got, want)
		}
	}
}

// prHook is a shell tool's hook event running command.
func prHook(event, command string) Hook {
	h := Hook{Event: event}
	h.ToolInput.Command = command
	return h
}

func TestRecordHook(t *testing.T) {
	now = func() time.Time { return time.Unix(100, 0) }
	t.Cleanup(func() { now = time.Now })
	noSession := " ; set-option -pu -t %1 @agent_session ; set-option -pu -t %1 @agent_transcript"
	tests := []struct {
		name, state string
		hook        Hook
		want        string
	}{
		{"state", Working, Hook{Event: "PostToolUse"}, "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"},
		{"prompt counted", Working, Hook{Event: "UserPromptSubmit"}, "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command} ; " +
			"set-option -pF -t %1 @agent_prompts #{e|+:#{@agent_prompts},1} ; set-option -p -t %1 @agent_prompt_at 100"},
		{"a task's end is no prompt", Working, Hook{Event: "UserPromptSubmit", Prompt: "<task-notification>\n<task-id>b1</task-id>"}, "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command} ; " +
			"set-option -pF -t %1 @agent_prompts #{e|+:#{@agent_prompts},1} ; if-shell -F -t %1 #{==:#{@dev_wait_prompts},#{e|-:#{@agent_prompts},1}} set-option -pF -t %1 @dev_wait_prompts '#{@agent_prompts}'"},
		{"a cleared session keeps the count its last turn left", Idle, Hook{Event: "SessionStart", Source: "clear"}, "set-option -p -t %1 @agent_state idle ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pu -t %1 @agent_cost ; set-option -pu -t %1 @agent_context"},
		{"a turn's end clears the question", Idle, Hook{Event: "Stop"}, "set-option -p -t %1 @agent_state idle ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"},
		{"waiting records why", Waiting, Hook{Event: "Notification", NotificationType: "permission_prompt"}, "set-option -p -t %1 @agent_state waiting ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -p -t %1 @agent_waiting_for permission_prompt"},
		{"codex approval records the event", Waiting, Hook{Event: "PermissionRequest"}, "set-option -p -t %1 @agent_state waiting ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -p -t %1 @agent_waiting_for PermissionRequest"},
		{"session start drops a crashed session's cost and context", Idle, Hook{Event: "SessionStart"}, "set-option -p -t %1 @agent_state idle ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pu -t %1 @agent_cost ; set-option -pu -t %1 @agent_context"},
		{"gh pr create bumps the shared PR's gen", Working, prHook("PostToolUse", "cd /w && gh pr create --fill"), "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pF -t %1 @dev_pr_gen #{e|+:#{@dev_pr_gen},1}"},
		{"gh pr merge too", Working, prHook("PostToolUse", "gh  pr merge 35 --squash"), "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pF -t %1 @dev_pr_gen #{e|+:#{@dev_pr_gen},1}"},
		{"gh pr close too", Working, prHook("PostToolUse", "gh pr close 35"), "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pF -t %1 @dev_pr_gen #{e|+:#{@dev_pr_gen},1}"},
		{"gh pr reopen too", Working, prHook("PostToolUse", "gh pr reopen 35"), "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pF -t %1 @dev_pr_gen #{e|+:#{@dev_pr_gen},1}"},
		{"gh pr ready too", Working, prHook("PostToolUse", "gh pr ready"), "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pF -t %1 @dev_pr_gen #{e|+:#{@dev_pr_gen},1}"},
		{"with gh's global flags too", Working, prHook("PostToolUse", "gh -R ppf/dev --repo=x pr merge 37"), "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pF -t %1 @dev_pr_gen #{e|+:#{@dev_pr_gen},1}"},
		{"gh pr edit leaves it", Working, prHook("PostToolUse", "gh pr edit --title x"), "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"},
		{"gh pr view leaves it", Working, prHook("PostToolUse", "gh pr view --json state"), "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"},
		{"a failed gh pr create leaves it", Working, prHook("PostToolUseFailure", "gh pr create"), "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"},
		{"clear keeps the count", Clear, Hook{}, "set-option -pu -t %1 @agent_state ; set-option -pu -t %1 @agent_cmd ; set-option -pu -t %1 @agent_cost ; set-option -pu -t %1 @agent_context ; set-option -pu -t %1 @agent_since ; set-option -pu -t %1 @agent_active ; set-option -pu -t %1 @agent_question ; set-option -pu -t %1 @agent_socket ; set-option -pu -t %1 @agent_mode ; set-option -pu -t %1 @agent_pid"},
		{"a Codex conversation is kept apart", Working, Hook{Event: "PostToolUse", CodexSession: "thread-1"}, "set-option -p -t %1 @agent_state working ; set-option -pF -t %1 @agent_cmd #{pane_current_command}"},
		{"a session's end keeps its count for a clear", Clear, Hook{Event: "SessionEnd"}, "set-option -pu -t %1 @agent_state ; set-option -pu -t %1 @agent_cmd ; set-option -pu -t %1 @agent_cost ; set-option -pu -t %1 @agent_context ; set-option -pu -t %1 @agent_since ; set-option -pu -t %1 @agent_active ; set-option -pu -t %1 @agent_question ; set-option -pu -t %1 @agent_socket ; set-option -pu -t %1 @agent_mode ; set-option -pu -t %1 @agent_pid ; " +
			"set-option -pF -t %1 @agent_ended_background #{@agent_background} ; set-option -pu -t %1 @agent_background"},
		{"socket, pid and mode recorded", Working, Hook{Event: "PostToolUse", PermissionMode: "auto", Socket: "/tmp/cc-socks/1.sock", PID: "42"}, "set-option -p -t %1 @agent_state working ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -p -t %1 @agent_socket /tmp/cc-socks/1.sock ; set-option -p -t %1 @agent_pid 42 ; set-option -p -t %1 @agent_mode auto"},
		{"a notification keeps the mode", Waiting, Hook{Event: "Notification", NotificationType: "idle_prompt", Socket: "/s"}, "set-option -p -t %1 @agent_state waiting ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -p -t %1 @agent_waiting_for idle_prompt ; set-option -p -t %1 @agent_socket /s ; set-option -pu -t %1 @agent_pid"},
		{"a new session's mode is unknown", Idle, Hook{Event: "SessionStart", Socket: "/s"}, "set-option -p -t %1 @agent_state idle ; " +
			"set-option -pF -t %1 @agent_cmd #{pane_current_command} ; set-option -pu -t %1 @agent_cost ; set-option -pu -t %1 @agent_context ; set-option -pu -t %1 @agent_question ; " +
			"set-option -p -t %1 @agent_socket /s ; set-option -pu -t %1 @agent_pid ; set-option -pu -t %1 @agent_mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			c := tmux.NewFake(func(args []string) (string, error) {
				got = strings.Join(args, " ")
				// TestRecord covers @agent_since and @agent_active
				if rest, ok := strings.CutPrefix(got, "set-option -pF -t %1 @agent_since "); ok {
					_, got, _ = strings.Cut(rest, " ; ")
					_, got, _ = strings.Cut(got, " ; ")
				}
				return "", nil
			})
			want := tt.want
			if tt.state != Clear && tt.hook.Socket == "" {
				// The socket and mode cases spell them out
				if slices.Contains(TurnBounds, tt.hook.Event) {
					want += " ; set-option -pu -t %1 @agent_question"
				}
				want += " ; set-option -pu -t %1 @agent_socket ; set-option -pu -t %1 @agent_pid"
				if tt.hook.Event == "SessionStart" {
					want += " ; set-option -pu -t %1 @agent_mode"
				}
			}
			switch tt.hook.Event {
			case "SessionStart", "UserPromptSubmit":
				if tt.hook.Source == "clear" {
					want += " ; set-option -pF -t %1 @agent_background #{@agent_ended_background}"
				} else {
					want += " ; set-option -pu -t %1 @agent_background"
				}
				if tt.hook.Event == "SessionStart" {
					want += " ; set-option -pu -t %1 @agent_ended_background"
				}
			case "Stop":
				want += " ; set-option -p -t %1 @agent_background "
			}
			if tt.hook.CodexSession != "" {
				want += " ; set-option -p -t %1 @agent_codex_session " + tt.hook.CodexSession
			}
			if err := Record(c, "%1", tt.state, Session{}, tt.hook); err != nil || got != want+noSession {
				t.Errorf("Record ran %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestBackgroundCount(t *testing.T) {
	for input, want := range map[string]string{
		`{}`:                      "",
		`{"background_tasks":[]}`: "0",
		`{"background_tasks":[{"type":"monitor","status":"running"}]}`:                                                                         "1",
		`{"background_tasks":[{"type":"shell","status":"pending"},{"type":"shell","status":"running"},{"type":"shell","status":"completed"}]}`: "2",
		`{"background_tasks":[{"type":"shell"}]}`:                                                                                              "",
		`{"background_tasks":[],"session_crons":[{"id":"a1"}]}`:                                                                                "1",
		`{"fullyIdle":true}`:  "0",
		`{"fullyIdle":false}`: "1",
	} {
		if got := BackgroundCount([]byte(input)); got != want {
			t.Errorf("%s: background = %q, want %q", input, got, want)
		}
	}
}

func TestNested(t *testing.T) {
	self, parent := strconv.Itoa(os.Getpid()), strconv.Itoa(os.Getppid())
	tests := []struct {
		name, registered, pid string
		want                  bool
	}{
		{"no pid", parent, "", false},
		{"no registered claude", "", self, false},
		{"the registered claude", self, self, false},
		{"a claude below it", parent, self, true},
		{"one not below it", self, parent, false},
		{"a registered claude that's gone", "999999999", self, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tmux.NewFake(func(args []string) (string, error) {
				if got := strings.Join(args, " "); got != "display-message -t %1 -p #{@agent_pid}" {
					t.Errorf("tmux %q", got)
				}
				return tt.registered + "\n", nil
			})
			if got, err := Nested(c, "%1", tt.pid); err != nil || got != tt.want {
				t.Errorf("Nested(%q under %q) = %v, %v; want %v", tt.pid, tt.registered, got, err, tt.want)
			}
		})
	}
}

func TestDescends(t *testing.T) {
	ps := "    1     0\n   10     1\n   20    10\n   30    20\n   40     1\n 7 8\n 8 7\n"
	tests := []struct {
		name, pid, ancestor string
		want                bool
	}{
		{"child", "20", "10", true},
		{"grandchild", "30", "10", true},
		{"itself", "10", "10", false},
		{"sibling", "40", "10", false},
		{"ancestor of it", "10", "30", false},
		{"a loop ends", "7", "99", false},
	}
	for _, tt := range tests {
		if got, err := descends(ps, tt.pid, tt.ancestor); err != nil || got != tt.want {
			t.Errorf("%s: descends(%s, %s) = %v, %v; want %v", tt.name, tt.pid, tt.ancestor, got, err, tt.want)
		}
	}
	if _, err := descends(ps, "99", "10"); err == nil {
		t.Error("descends of a pid ps doesn't list: want an error")
	}
}

func TestCodexPane(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := func(name string) string {
		d := filepath.Join(root, name)
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		return d
	}
	a, b, c, d, e, other := dir("a"), dir("b"), dir("c"), dir("d"), dir("e"), dir("other")
	link := filepath.Join(root, "link")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	panes := tmux.FormatRow("%1", "zsh", a, "") + tmux.FormatRow("%2", "codex", a, "") +
		tmux.FormatRow("%3", "codex-aarch64", b, "") + tmux.FormatRow("%4", "codex", c, "") + tmux.FormatRow("%5", "codex", c, "") +
		tmux.FormatRow("%6", "codex", d, "") + tmux.FormatRow("%6", "codex", d, "") +
		tmux.FormatRow("%7", "codex", e, "coordinator") + tmux.FormatRow("%8", "codex", e, "")
	tests := []struct {
		name, cwd, want string
	}{
		{"only codex in cwd", a, "%2"},
		{"cwd through a symlink", link, "%2"},
		{"codex-* binary", b, "%3"},
		{"two codex panes in cwd", c, ""},
		{"one pane listed twice (linked window)", d, "%6"},
		{"a Codex boss's coordinator left out", e, "%8"},
		{"no pane in cwd (memory agent)", other, ""},
		{"deleted cwd", filepath.Join(root, "gone"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			c := tmux.NewFake(func(args []string) (string, error) { got = args; return panes, nil })
			input, _ := json.Marshal(map[string]string{"cwd": tt.cwd})
			pane, ok, err := CodexPane(c, input, "")
			if err != nil || pane != tt.want || ok != (tt.want != "") {
				t.Errorf("CodexPane(%s) = %q, %v, %v; want %q", input, pane, ok, err, tt.want)
			}
			if got != nil && !slices.Equal(got, []string{"list-panes", "-a", "-f", "#{m:codex*,#{pane_current_command}}", "-F", tmux.Format[codexPane]()}) {
				t.Errorf("tmux args = %q", got)
			}
		})
	}
}

// A hook running below its TMUX_PANE's process (an embedded codex) is that pane's, whatever runs in its cwd; one
// from elsewhere (the shared app server) is matched by cwd.
func TestCodexPaneEmbedded(t *testing.T) {
	self := strconv.Itoa(os.Getpid())
	orig := processes
	t.Cleanup(func() { processes = orig })
	processes = func() ([]byte, error) {
		return []byte(self + " 50 dev\n50 100 /bin/sh\n100 1 /opt/homebrew/bin/codex\n"), nil
	}
	cwd := t.TempDir()
	real, _ := filepath.EvalSymlinks(cwd)
	for _, tt := range []struct{ name, pid, command, path, want string }{
		{"run by the pane's codex", "100", "codex", real, "%9"},
		// Its codex running another session's hook elsewhere (the memory agent)
		{"in another directory", "100", "codex", "/elsewhere", ""},
		{"not below it", "999", "codex", real, "%2"},
		// The pane the shared daemon started from is gone
		{"pane gone", "", "", real, "%2"},
		// A codex a Claude runs (its codex review) is the Claude's
		{"below a pane not running codex", "100", "claude", real, "%2"},
	} {
		c := tmux.NewFake(func(args []string) (string, error) {
			switch {
			case args[0] == "display-message" && args[len(args)-1] == "#{pane_current_path}":
				return tt.path + "\n", nil
			case args[0] == "display-message" && tt.pid == "":
				return "", &tmux.Error{Stderr: "can't find pane: %9", Err: errors.New("exit status 1")}
			case args[0] == "display-message":
				return tt.pid + "\t" + tt.command + "\n", nil
			}
			return tmux.FormatRow("%2", "codex", real, ""), nil
		})
		input, _ := json.Marshal(map[string]string{"cwd": cwd})
		pane, ok, err := CodexPane(c, input, "%9")
		if ok != (tt.want != "") || ok && pane != tt.want || err != nil {
			t.Errorf("%s: CodexPane = %q, %v, %v; want %q", tt.name, pane, ok, err, tt.want)
		}
	}
}

// A hook is its pane's codex's when the nearest codex above it is that codex, at the pane's process or below it.
func TestOwnCodex(t *testing.T) {
	for _, tt := range []struct {
		name, ps string
		want     bool
	}{
		{"embedded: codex is the pane's process", "9 100 sh\n100 1 codex\n", true},
		{"worker: shell, codex, hook", "9 101 /bin/sh\n101 100 /opt/homebrew/bin/codex\n100 1 -zsh\n", true},
		{"codex exec under the pane's codex", "9 102 sh\n102 101 codex\n101 100 zsh\n100 1 codex\n", false},
		{"app-server daemon a codex spawned", "9 103 sh\n103 100 /x/app-server-daemon/bin/codex\n100 1 codex\n", false},
		{"no codex above", "9 100 sh\n100 1 zsh\n", false},
	} {
		if got, err := ownCodex(tt.ps, "9", "100"); got != tt.want || err != nil {
			t.Errorf("%s: %v, %v; want %v", tt.name, got, err, tt.want)
		}
	}
	if _, err := ownCodex("1 0 launchd\n", "9", "100"); err == nil {
		t.Error("a pid ps doesn't list: no error")
	}
}

// The rollout a hook names is the pane's turn only when the pane's own codex ran it for its own thread.
func TestCodexRollout(t *testing.T) {
	old := processes
	defer func() { processes = old }()
	const id = "01a274f0-12ca-7760-bbca-af9b1ce27ce3"
	const path = "/s/rollout-2026-12-14T15-23-40-" + id + ".jsonl"
	self := strconv.Itoa(os.Getpid())
	own, nested := self+" 100 dev\n100 1 codex\n", self+" 102 dev\n102 100 codex\n100 1 codex\n"
	for _, tt := range []struct{ name, input, ps, want string }{
		{"own", `{"session_id":"` + id + `","turn_id":"t1","transcript_path":"` + path + `"}`, own, path},
		{"a nested codex exec's", `{"session_id":"` + id + `","turn_id":"t1","transcript_path":"` + path + `"}`, nested, ""},
		{"a subagent's", `{"session_id":"` + id + `","turn_id":"t1","transcript_path":"` + path + `","agent_id":"x"}`, own, ""},
		{"another thread's", `{"session_id":"01a27503-ed82-7432-9d08-faecbad5e534","turn_id":"t1","transcript_path":"` + path + `"}`, own, ""},
		{"no turn id", `{"session_id":"` + id + `","transcript_path":"` + path + `"}`, own, ""},
		{"none kept", `{"session_id":"` + id + `","turn_id":"t1","transcript_path":null}`, own, ""},
	} {
		processes = func() ([]byte, error) { return []byte(tt.ps), nil }
		c := tmux.NewFake(func([]string) (string, error) { return "100\tcodex\n", nil })
		wantTurn := ""
		if tt.want != "" {
			wantTurn = "t1"
		}
		if got, turn, err := CodexRollout(c, "%1", []byte(tt.input)); got != tt.want || turn != wantTurn || err != nil {
			t.Errorf("%s: %q, turn %q, %v; want %q, turn %q", tt.name, got, turn, err, tt.want, wantTurn)
		}
	}
}

func TestCodexPaneErrors(t *testing.T) {
	for _, stderr := range []string{"no server running on /tmp/tmux-501/default", "no current target"} {
		none := tmux.NewFake(func([]string) (string, error) {
			return "", &tmux.Error{Stderr: stderr, Err: errors.New("exit status 1")}
		})
		if pane, ok, err := CodexPane(none, []byte(`{"cwd":"/"}`), ""); pane != "" || ok || err != nil {
			t.Errorf("%s: CodexPane = %q, %v, %v; want no pane, nil", stderr, pane, ok, err)
		}
	}
	failing := tmux.NewFake(func([]string) (string, error) { return "", errors.New("boom") })
	for _, input := range []string{`{"cwd":"/"}`, `{"cwd":5}`, `{}`} {
		if _, _, err := CodexPane(failing, []byte(input), ""); err == nil {
			t.Errorf("CodexPane(%s) err = nil; want error", input)
		}
	}
}

func TestStart(t *testing.T) {
	for _, tt := range []struct {
		name          string
		start         Start
		fresh, resume []string
		options       []string
	}{
		{"neither", Start{}, nil, nil, nil},
		{"model", Start{Model: "sonnet"}, []string{"--model", "sonnet"}, nil, []string{"set-option", "-t", "=w:", "@dev_model", "sonnet"}},
		{"effort", Start{Effort: "low"}, []string{"--effort", "low"}, []string{"--effort", "low"}, []string{"set-option", "-t", "=w:", "@dev_effort", "low"}},
		{"both", Start{Model: "opus", Effort: "xhigh"}, []string{"--model", "opus", "--effort", "xhigh"}, []string{"--effort", "xhigh"},
			[]string{"set-option", "-t", "=w:", "@dev_model", "opus", ";", "set-option", "-t", "=w:", "@dev_effort", "xhigh"}},
	} {
		if got := tt.start.Args(false); !slices.Equal(got, tt.fresh) {
			t.Errorf("%s: Args(false) = %q, want %q", tt.name, got, tt.fresh)
		}
		if got := tt.start.Args(true); !slices.Equal(got, tt.resume) {
			t.Errorf("%s: Args(true) = %q, want %q", tt.name, got, tt.resume)
		}
		if got := tt.start.SetOptions("=w:"); !slices.Equal(got, tt.options) {
			t.Errorf("%s: SetOptions = %q, want %q", tt.name, got, tt.options)
		}
	}
}

func TestStartCheckExisting(t *testing.T) {
	tail := ": --model and --effort only apply to a new session"
	for _, tt := range []struct {
		name            string
		start, recorded Start
		err             string
	}{
		{"the same model and effort: a retried start", Start{"sonnet", "medium"}, Start{"sonnet", "medium"}, ""},
		{"a flag left out isn't compared", Start{Effort: "medium"}, Start{"sonnet", "medium"}, ""},
		{"another effort", Start{"sonnet", "high"}, Start{"sonnet", "medium"}, "session w was started with --effort medium, not high" + tail},
		{"another model", Start{Model: "opus"}, Start{"sonnet", "medium"}, "session w was started with --model sonnet, not opus" + tail},
		{"a session started without the flag", Start{Effort: "low"}, Start{Model: "sonnet"}, "session w was started without --effort, not with low" + tail},
	} {
		c := tmux.NewFake(func(args []string) (string, error) {
			if want := []string{"display-message", "-p", "-t", "=w:", "#{@dev_model}\t#{@dev_effort}"}; !slices.Equal(args, want) {
				t.Errorf("%s: ran %q, want %q", tt.name, args, want)
			}
			return tt.recorded.Model + "\t" + tt.recorded.Effort + "\n", nil
		})
		if err := tt.start.CheckExisting(c, "w"); (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("%s: %v, want %q", tt.name, err, tt.err)
		}
	}
	// Neither flag: nothing to compare, tmux isn't asked
	if err := (Start{}).CheckExisting(tmux.NewFake(nil), "w"); err != nil {
		t.Errorf("no flags: %v", err)
	}
}

func TestCodexModels(t *testing.T) {
	got, err := CodexModels([]byte(`{"models":[{"slug":"gpt-a","visibility":"list","supported_reasoning_levels":[{"effort":"low","description":"x"},{"effort":"ultra"}]},{"slug":"gpt-b","supported_reasoning_levels":[]}]}`))
	if err != nil || !slices.Equal(got["gpt-a"], []string{"low", "ultra"}) || len(got) != 2 || len(got["gpt-b"]) != 0 {
		t.Errorf("CodexModels = %q, %v; want gpt-a with low and ultra, gpt-b with none", got, err)
	}
	if _, err := CodexModels([]byte("not json")); err == nil {
		t.Error("CodexModels(not json): want an error")
	}
}

func TestCodexModelsRefusesAnUnreadableCatalog(t *testing.T) {
	for catalog, want := range map[string]string{
		`{"models":[]}`:                 "agent: codex model catalog lists no models",
		`{"models":[{"name":"gpt-a"}]}`: "agent: codex model catalog has a model without a slug",
		`{"models":[{"slug":"gpt-a","supported_reasoning_levels":[{"level":"low"}]}]}`: "agent: codex model catalog: gpt-a has a reasoning level without an effort",
	} {
		if _, err := CodexModels([]byte(catalog)); err == nil || err.Error() != want {
			t.Errorf("CodexModels(%s) = %v, want %q", catalog, err, want)
		}
	}
}

func TestClaudeArgvProofEnv(t *testing.T) {
	want := []string{"claude", "--settings", `{"remoteControlAtStartup":false}`}
	t.Setenv(ProofEnv, "")
	if got := ClaudeArgv("dev-x", ""); !slices.Equal(got, []string{"claude", "--remote-control=dev-x"}) {
		t.Errorf("without %s: %q", ProofEnv, got)
	}
	t.Setenv(ProofEnv, "1")
	if got := ClaudeArgv("dev-x", ""); !slices.Equal(got, want) {
		t.Errorf("under %s: %q, want %q", ProofEnv, got, want)
	}
}

func TestClaudeArgvWorkerOutputLimit(t *testing.T) {
	argv := ClaudeArgv("dev-x", "/bin/dev")
	settingsIdx := -1
	for i, arg := range argv {
		if arg == "--settings" {
			settingsIdx = i
			break
		}
	}
	if settingsIdx < 0 || settingsIdx+1 >= len(argv) {
		t.Fatalf("ClaudeArgv(%q, %q) has no --settings argument", "dev-x", "/bin/dev")
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(argv[settingsIdx+1]), &settings); err != nil {
		t.Fatalf("json.Unmarshal of settings: %v", err)
	}
	env, ok := settings["env"].(map[string]any)
	if !ok {
		t.Fatalf("settings has no env object or it isn't a map")
	}
	bashLimit, ok := env["BASH_MAX_OUTPUT_LENGTH"]
	if !ok {
		t.Fatalf("env has no BASH_MAX_OUTPUT_LENGTH")
	}
	if bashLimit != WorkerBashOutputLimit {
		t.Errorf("env.BASH_MAX_OUTPUT_LENGTH = %q, want %q", bashLimit, WorkerBashOutputLimit)
	}
	if _, ok := settings["remoteControlAtStartup"]; !ok || settings["remoteControlAtStartup"] != false {
		t.Error("settings.remoteControlAtStartup is not false")
	}
	if _, ok := settings["hooks"]; !ok {
		t.Error("settings.hooks is missing")
	}

	t.Setenv(ProofEnv, "")
	argvNoWorker := ClaudeArgv("dev-x", "")
	for _, arg := range argvNoWorker {
		if arg == "--settings" {
			t.Errorf("ClaudeArgv(%q, %q) under %s=\"\" has --settings argument: %v", "dev-x", "", ProofEnv, argvNoWorker)
		}
	}
}

// Any agent dev knows marks its pane: Claude Code's own variable, or the marker dev sets for the rest; a bot marker
// counts too.
func TestInAgent(t *testing.T) {
	for _, tt := range []struct {
		claude, marker, openBot, bot string
		want                         bool
	}{
		{"1", "", "", "", true}, {"", "codex", "", "", true}, {"", "", "", "", false},
		{"", "", "1", "", true}, {"", "", "", "1", true},
	} {
		t.Setenv("CLAUDECODE", tt.claude)
		t.Setenv(MarkerEnv, tt.marker)
		t.Setenv(OpenBotMarkerEnv, tt.openBot)
		t.Setenv(BotMarkerEnv, tt.bot)
		if got := InAgent(); got != tt.want {
			t.Errorf("CLAUDECODE=%q %s=%q %s=%q %s=%q: %v, want %v", tt.claude, MarkerEnv, tt.marker,
				OpenBotMarkerEnv, tt.openBot, BotMarkerEnv, tt.bot, got, tt.want)
		}
	}
}

// A Codex or Antigravity dev did not start is an agent by the variable it sets in its tools' shells; the user's own
// settings for them, and an emptied marker, are not one. A bot built on either stays a bot.
func TestInAgentToolMarkers(t *testing.T) {
	clean := func(t *testing.T) {
		for _, k := range append([]string{"CLAUDECODE", MarkerEnv, CodexManagerEnv, OpenBotMarkerEnv, BotMarkerEnv}, ToolMarkers...) {
			t.Setenv(k, "")
		}
	}
	for _, tt := range []struct {
		key, val string
		want     bool
	}{
		{"CODEX_THREAD_ID", "01a2880b-8c9f-7f00-a5ca-7fecf64b2a9c", true},
		{"CODEX_SANDBOX", "seatbelt", true},
		{"ANTIGRAVITY_AGENT", "1", true},
		{"CODEX_HOME", "/Users/me/.codex", false},
		{"CODEX_SHELL", "1", false},
		{"ANTIGRAVITY_SERVER_CSRF_TOKEN", "x", false},
	} {
		t.Run(tt.key, func(t *testing.T) {
			clean(t)
			if InAgent() {
				t.Fatal("a clean environment is an agent's")
			}
			t.Setenv(tt.key, tt.val)
			if got := InAgent(); got != tt.want {
				t.Errorf("InAgent = %v, want %v", got, tt.want)
			}
			t.Setenv(BotMarkerEnv, "1")
			if !BotCaller() {
				t.Error("a bot with it is no BotCaller")
			}
		})
	}
}

// Bot-only commands take OpenBot's marker anywhere, the neutral one only outside a dev agent's session.
func TestBotCaller(t *testing.T) {
	for _, tt := range []struct {
		claude, marker, openBot, bot string
		want                         bool
	}{
		{"", "", "", "", false},
		{"", "", "", "1", true},
		{"1", "", "", "1", false},
		{"", "codex", "", "1", false},
		{"", "", "1", "", true},
		{"1", "", "1", "", true},
		{"", "codex", "1", "", true},
		{"1", "", "", "", false},
		{"1", "codex", "1", "1", true},
	} {
		t.Setenv("CLAUDECODE", tt.claude)
		t.Setenv(MarkerEnv, tt.marker)
		t.Setenv(OpenBotMarkerEnv, tt.openBot)
		t.Setenv(BotMarkerEnv, tt.bot)
		if got := BotCaller(); got != tt.want {
			t.Errorf("CLAUDECODE=%q %s=%q %s=%q %s=%q: %v, want %v", tt.claude, MarkerEnv, tt.marker,
				OpenBotMarkerEnv, tt.openBot, BotMarkerEnv, tt.bot, got, tt.want)
		}
	}
}

func TestLastModel(t *testing.T) {
	dir := t.TempDir()
	agyPath := filepath.Join(dir, "agy.jsonl")
	if err := os.WriteFile(agyPath, []byte(strings.Join([]string{
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"hi"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","model":"gemini-3.8-flash-high","content":"one"}`,
		`{"source":"MODEL","type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","content":"two"}`,
		`{"source":"MODEL","type":"GENERIC","content":"tool output"}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AgyLastModel(agyPath); got != "gemini-4-neon-high" {
		t.Errorf("AgyLastModel = %q, want gemini-4-neon-high", got)
	}
	if got := AgyLastModel(filepath.Join(dir, "missing.jsonl")); got != "" {
		t.Errorf("AgyLastModel(missing) = %q, want empty", got)
	}

	claudePath := filepath.Join(dir, "claude.jsonl")
	if err := os.WriteFile(claudePath, []byte(strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		`{"type":"assistant","message":{"role":"assistant","model":"claude-opus-4-6","content":[]}}`,
		`{"type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[]}}`,
		`{"type":"assistant","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"API Error"}]}}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ClaudeLastModel(claudePath); got != "claude-sonnet-4-6" {
		t.Errorf("ClaudeLastModel with trailing <synthetic> = %q, want claude-sonnet-4-6", got)
	}
	onlySynthetic := filepath.Join(dir, "claude-synth.jsonl")
	if err := os.WriteFile(onlySynthetic, []byte(
		`{"type":"assistant","message":{"role":"assistant","model":"<synthetic>","content":[]}}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ClaudeLastModel(onlySynthetic); got != "" {
		t.Errorf("ClaudeLastModel(only <synthetic>) = %q, want empty", got)
	}
	codexPath := filepath.Join(dir, "codex.jsonl")
	if err := os.WriteFile(codexPath, []byte(strings.Join([]string{
		`{"type":"turn_context","payload":{"model":"gpt-6.2-mini"}}`,
		`{"type":"turn_context","payload":{"model":"gpt-6.2-sol"}}`,
		`{"type":"response_item","payload":{"type":"message","model":"not-a-turn"}}`,
	}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CodexLastModel(codexPath); got != "gpt-6.2-sol" {
		t.Errorf("CodexLastModel = %q, want gpt-6.2-sol", got)
	}
	if got := ClaudeLastModel(""); got != "" {
		t.Errorf("ClaudeLastModel(empty) = %q, want empty", got)
	}
}

func TestIsWorktreeGitFile(t *testing.T) {
	dir := t.TempDir()

	valid := filepath.Join(dir, "valid-git")
	if err := os.WriteFile(valid, []byte("gitdir: /repo/.git/worktrees/w1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !IsWorktreeGitFile(valid) {
		t.Errorf("IsWorktreeGitFile(valid) = false, want true")
	}

	// Directory (.git/ in main checkout) must be rejected.
	gitDir := filepath.Join(dir, "dir-git")
	if err := os.Mkdir(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if IsWorktreeGitFile(gitDir) {
		t.Errorf("IsWorktreeGitFile(directory) = true, want false")
	}

	// Symlink to a valid gitdir file must be rejected.
	link := filepath.Join(dir, "link-git")
	if err := os.Symlink(valid, link); err != nil {
		t.Fatal(err)
	}
	if IsWorktreeGitFile(link) {
		t.Errorf("IsWorktreeGitFile(symlink) = true, want false")
	}

	// Non-gitdir content must be rejected.
	other := filepath.Join(dir, "other-git")
	if err := os.WriteFile(other, []byte("SECRET=123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if IsWorktreeGitFile(other) {
		t.Errorf("IsWorktreeGitFile(non-gitdir) = true, want false")
	}

	// Empty file must be rejected.
	empty := filepath.Join(dir, "empty-git")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if IsWorktreeGitFile(empty) {
		t.Errorf("IsWorktreeGitFile(empty) = true, want false")
	}

	// Oversized file (> 4 KiB) must be rejected.
	big := filepath.Join(dir, "big-git")
	if err := os.WriteFile(big, append([]byte("gitdir: "), make([]byte, 5000)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if IsWorktreeGitFile(big) {
		t.Errorf("IsWorktreeGitFile(oversized) = true, want false")
	}

	// Missing file must be rejected.
	if IsWorktreeGitFile(filepath.Join(dir, "missing")) {
		t.Errorf("IsWorktreeGitFile(missing) = true, want false")
	}
}

func TestAgyWorktreeSettings(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoGit := filepath.Join(base, "repo", ".git")
	wtDir := filepath.Join(base, "repo", ".claude", "worktrees", "w1")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtGitFile := filepath.Join(wtDir, ".git")
	if err := os.WriteFile(wtGitFile, []byte("gitdir: "+filepath.Join(repoGit, "worktrees", "w1")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitDirs := []string{repoGit, filepath.Join(repoGit, "worktrees", "w1")}

	// Outside a git repo or in a main checkout: nil, nil.
	if got, err := agyWorktreeSettings(filepath.Join(base, "missing.json"), wtDir, nil); err != nil || got != nil {
		t.Errorf("nil gitDirs = %v, %v; want nil, nil", got, err)
	}
	if got, err := agyWorktreeSettings(filepath.Join(base, "missing.json"), wtDir, []string{repoGit}); err != nil || got != nil {
		t.Errorf("main checkout gitDirs = %v, %v; want nil, nil", got, err)
	}

	// Missing settings.json: creates minimal permissions.allow with both read_file rules.
	args, err := agyWorktreeSettings(filepath.Join(base, "nonexistent.json"), wtDir, gitDirs)
	if err != nil || len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("missing settings.json = %v, %v; want [--settings <json>]", args, err)
	}
	var parsed struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
			Ask   []string `json:"ask"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(args[1]), &parsed); err != nil {
		t.Fatalf("unmarshal --settings JSON %q: %v", args[1], err)
	}
	wantAllow := []string{"read_file(" + repoGit + ")", "read_file(" + wtGitFile + ")"}
	if !slices.Equal(parsed.Permissions.Allow, wantAllow) {
		t.Errorf("allow = %v, want %v", parsed.Permissions.Allow, wantAllow)
	}

	// Existing settings.json: preserves allow (including regex/special chars), deny, ask; deduplicates; ignores other top-level keys.
	settingsFile := filepath.Join(base, "settings.json")
	existing := `{
  "model": "gemini-4-neon-medium",
  "permissions": {
    "allow": [
      "command(dev)",
      "command(gh pr create --base main)",
      "command(regex:foo<bar>&baz)",
      "read_file(` + repoGit + `)"
    ],
    "deny": ["read_file(.env)"],
    "ask": ["command(rm)"]
  }
}`
	if err := os.WriteFile(settingsFile, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err = agyWorktreeSettings(settingsFile, wtDir, gitDirs)
	if err != nil || len(args) != 2 || args[0] != "--settings" {
		t.Fatalf("existing settings.json = %v, %v", args, err)
	}
	if strings.Contains(args[1], `\u003c`) || strings.Contains(args[1], `\u0026`) {
		t.Errorf("--settings JSON escaped HTML chars: %s", args[1])
	}
	if strings.Contains(args[1], `"model"`) {
		t.Errorf("--settings JSON unexpectedly included unrelated top-level key: %s", args[1])
	}
	parsed = struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
			Ask   []string `json:"ask"`
		} `json:"permissions"`
	}{}
	if err := json.Unmarshal([]byte(args[1]), &parsed); err != nil {
		t.Fatalf("unmarshal merged --settings JSON: %v", err)
	}
	wantMerged := []string{
		"command(dev)",
		"command(gh pr create --base main)",
		"command(regex:foo<bar>&baz)",
		"read_file(" + repoGit + ")",
		"read_file(" + wtGitFile + ")",
	}
	if !slices.Equal(parsed.Permissions.Allow, wantMerged) {
		t.Errorf("merged allow = %v, want %v", parsed.Permissions.Allow, wantMerged)
	}
	if !slices.Equal(parsed.Permissions.Deny, []string{"read_file(.env)"}) {
		t.Errorf("preserved deny = %v, want [read_file(.env)]", parsed.Permissions.Deny)
	}
	if !slices.Equal(parsed.Permissions.Ask, []string{"command(rm)"}) {
		t.Errorf("preserved ask = %v, want [command(rm)]", parsed.Permissions.Ask)
	}

	// Symlink .git in worktree: only repoGit is added, never the symlinked .git file.
	symDir := filepath.Join(base, "repo", ".claude", "worktrees", "sym")
	if err := os.MkdirAll(symDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wtGitFile, filepath.Join(symDir, ".git")); err != nil {
		t.Fatal(err)
	}
	args, err = agyWorktreeSettings(filepath.Join(base, "nonexistent.json"), symDir, gitDirs)
	if err != nil {
		t.Fatalf("symlink worktree = %v", err)
	}
	parsed.Permissions.Allow = nil
	if err := json.Unmarshal([]byte(args[1]), &parsed); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(parsed.Permissions.Allow, []string{"read_file(" + repoGit + ")"}) {
		t.Errorf("symlink worktree allow = %v, want only repoGit", parsed.Permissions.Allow)
	}

	// Malformed settings.json: returns error rather than silently clobbering user rules.
	badFile := filepath.Join(base, "bad.json")
	if err := os.WriteFile(badFile, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := agyWorktreeSettings(badFile, wtDir, gitDirs); err == nil {
		t.Errorf("malformed settings.json returned nil error, want error")
	}

	// Empty, whitespace-only, and null settings.json: fail closed rather than using defaults.
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"empty", ""},
		{"whitespace", "  \n\t "},
		{"null", "null"},
	} {
		f := filepath.Join(base, tc.name+".json")
		if err := os.WriteFile(f, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := agyWorktreeSettings(f, wtDir, gitDirs); err == nil || got != nil {
			t.Errorf("%s settings.json: got (%v, %v), want (nil, non-nil error)", tc.name, got, err)
		}
	}
}

func TestOpenCodeQuestion(t *testing.T) {
	for _, tt := range []struct {
		action    string
		resources []string
		want      Question
		ask       string
	}{
		{"edit", []string{"hello.txt"}, Question{Tool: "edit", File: "hello.txt"}, "allow edit: hello.txt"},
		{"shell", []string{"env", "which dev"}, Question{Tool: "shell", Command: "env · which dev"}, "allow shell: env · which dev"},
		{"subagent", []string{"general"}, Question{Tool: "subagent", Description: "general"}, "allow subagent: general"},
		{"webfetch", []string{"https://x.test"}, Question{Tool: "webfetch", URL: "https://x.test"}, "allow webfetch: https://x.test"},
	} {
		q := OpenCodeQuestion(tt.action, tt.resources)
		if !reflect.DeepEqual(q, tt.want) || q.Ask() != tt.ask {
			t.Errorf("OpenCodeQuestion(%q, %q) = %+v %q, want %+v %q", tt.action, tt.resources, q, q.Ask(), tt.want, tt.ask)
		}
	}
	if ClaudeCommand(OpenCode) {
		t.Error("ClaudeCommand(opencode) = true")
	}
}

// CodexMemory's server saves without a prompt and gets the directories dev uses.
func TestCodexMemory(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server := func(env string) []string {
		return []string{"-c", `mcp_servers.dev_memory={command="` + exe + `",args=["memory", "mcp", "x", "x-fix"],default_tools_approval_mode="approve"` + env + "}"}
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	if got, err := CodexMemory("x", "x-fix"); err != nil || !slices.Equal(got, server("")) {
		t.Errorf("CodexMemory = %q, %v; want %q", got, err, server(""))
	}
	t.Setenv("XDG_CONFIG_HOME", "/c")
	t.Setenv("XDG_STATE_HOME", "/s")
	want := server(`,env={XDG_CONFIG_HOME="/c",XDG_STATE_HOME="/s"}`)
	if got, err := CodexMemory("x", "x-fix"); err != nil || !slices.Equal(got, want) {
		t.Errorf("CodexMemory = %q, %v; want %q", got, err, want)
	}
}

// A Codex started for vitay, a worker or a boss, gets no save server.
func TestCodexMemoryNoneForVitay(t *testing.T) {
	for _, session := range []string{"vitay-fix", "boss-vitay"} {
		if got, err := CodexMemory("vitay", session); err != nil || got != nil {
			t.Errorf("CodexMemory(vitay, %s) = %q, %v; want none", session, got, err)
		}
	}
}

func TestCodexWorkerMemory(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", "/c")
	t.Setenv("XDG_STATE_HOME", "/s")
	want := []string{"-c", `mcp_servers.dev_memory={command="` + exe + `",args=["memory", "mcp", "x", "x-fix"],default_tools_approval_mode="approve",env={XDG_CONFIG_HOME="/c",XDG_STATE_HOME="/s",DEV_CODEX_MEMORY_WORKER="1"}}`}
	if got, err := CodexWorkerMemory("x", "x-fix"); err != nil || !slices.Equal(got, want) {
		t.Errorf("CodexWorkerMemory = %q, %v; want %q", got, err, want)
	}
	for _, tc := range []struct{ project, session string }{
		{"vitay", "vitay-fix"},
		{"vitay", "vitay"},
		{"vitay", "boss-vitay"},
		{"manager", "manager"},
		{"x", "manager"},
		{"_global", "_global-fix"},
		{"x", "boss-x"},
		{"x", "other-fix"},
		{"x", "x2"},
		{"", "x-fix"},
		{"x", ""},
	} {
		if got, err := CodexWorkerMemory(tc.project, tc.session); err != nil || got != nil {
			t.Errorf("CodexWorkerMemory(%q, %q) = %q, %v; want nil", tc.project, tc.session, got, err)
		}
	}
}

func TestCodexApprovalHook(t *testing.T) {
	// The exact value from the task background for /opt/dev
	const wantValue = `hooks.PermissionRequest=[{hooks=[{type="command",command="'/opt/dev' 'question' '--codex'",timeout=86460}]}]`
	tests := []struct {
		name, exe string
		want      []string
	}{
		{"/opt/dev", "/opt/dev", []string{"-c", wantValue}},
		{"/a b/dev", "/a b/dev", []string{"-c", `hooks.PermissionRequest=[{hooks=[{type="command",command="'/a b/dev' 'question' '--codex'",timeout=86460}]}]`}},
		{`/a"b/dev`, `/a"b/dev`, []string{"-c", `hooks.PermissionRequest=[{hooks=[{type="command",command="'/a\"b/dev' 'question' '--codex'",timeout=86460}]}]`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CodexApprovalHook(tt.exe)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CodexApprovalHook(%q) = %v, want %v", tt.exe, got, tt.want)
			}
		})
	}
}

// The hashes are currentHash in the answer of codex app-server (0.179.0) to hooks/list, started with CodexApprovalHook's flag.
func TestCodexApprovalHash(t *testing.T) {
	for exe, want := range map[string]string{
		"/usr/local/bin/dev":             "sha256:75139a5e6666ddaca3fec98f7a5f542885241e4ce5c11acefe6926d6dd7b86aa",
		"/opt/my tools/a<b>&ż\"q\\x/dev": "sha256:1c8213c42fab5dc1541f9d0ee8cb75fd41cdfd0c7934d74b7b109fa9b070648c",
	} {
		if got := CodexApprovalHash(exe); got != want {
			t.Errorf("%s: %s, want %s", exe, got, want)
		}
	}
}

// An approval's pane is the hook's TMUX_PANE only when that pane's own codex runs the hook in its directory: never the
// match by directory, even where it would name the very same pane.
func TestCodexHookPane(t *testing.T) {
	self := strconv.Itoa(os.Getpid())
	orig := processes
	t.Cleanup(func() { processes = orig })
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(real, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	spaced := real + " "
	if err := os.Mkdir(spaced, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, envPane, ps, pid, path, cwd string
		want                              bool
	}{
		{"run by the pane's codex", "%9", self + " 100 dev\n100 1 codex\n", "100", real, real, true},
		{"its folder through a symlink", "%9", self + " 100 dev\n100 1 codex\n", "100", real, link, true},
		{"a folder that isn't absolute", "%9", self + " 100 dev\n100 1 codex\n", "100", real, "link", false},
		{"in another directory", "%9", self + " 100 dev\n100 1 codex\n", "100", "/elsewhere", real, false},
		// The shared daemon runs another session's hook with the TMUX_PANE of the pane that started it
		{"the only codex pane there, not its own", "%9", self + " 103 dev\n103 1 /x/app-server-daemon/bin/codex\n100 1 codex\n", "100", real, real, false},
		{"pane gone", "%9", self + " 100 dev\n100 1 codex\n", "", real, real, false},
		{"no TMUX_PANE", "", self + " 100 dev\n100 1 codex\n", "100", real, real, false},
		{"the pane in a folder with a space more at its end", "%9", self + " 100 dev\n100 1 codex\n", "100", spaced, real, false},
		{"a folder with a space at its end", "%9", self + " 100 dev\n100 1 codex\n", "100", spaced, spaced, true},
		{"a folder with a line's end at its end", "%9", self + " 100 dev\n100 1 codex\n", "100", real + "\n", real, false},
		{"a folder that isn't there", "%9", self + " 100 dev\n100 1 codex\n", "100", real, filepath.Join(real, "gone"), false},
	} {
		processes = func() ([]byte, error) { return []byte(tt.ps), nil }
		asked := 0
		c := tmux.NewFake(func(args []string) (string, error) {
			asked++
			switch {
			case args[0] == "display-message" && args[len(args)-1] == "#{pane_current_path}":
				return tt.path + "\n", nil
			case args[0] == "display-message" && tt.pid == "":
				return "", &tmux.Error{Stderr: "can't find pane: %9", Err: errors.New("exit status 1")}
			case args[0] == "display-message":
				return tt.pid + "\tcodex\n", nil
			}
			t.Errorf("%s: tmux was asked %q, as for a match by directory", tt.name, args)
			return tmux.FormatRow("%9", "codex", real, ""), nil
		})
		if got, err := CodexHookPane(c, tt.cwd, tt.envPane); got != tt.want || err != nil {
			t.Errorf("%s: CodexHookPane = %v, %v; want %v", tt.name, got, err, tt.want)
		}
		if (tt.envPane == "" || !filepath.IsAbs(tt.cwd)) && asked != 0 {
			t.Errorf("%s: tmux was asked %d times", tt.name, asked)
		}
	}
	if _, err := CodexHookPane(tmux.NewFake(func([]string) (string, error) { return "", errors.New("boom") }), real, "%9"); err == nil {
		t.Error("a failing tmux: no error")
	}
}
