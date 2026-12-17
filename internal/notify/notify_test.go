package notify

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestDecide(t *testing.T) {
	long := strings.Repeat("é", 150)
	tests := []struct {
		name string
		e    event
		want note
		ok   bool
	}{
		{"permission", event{Name: "Notification", Title: "Permission needed", Message: "Claude needs your permission to use Bash"},
			note{"Permission needed", "Claude needs your permission to use Bash", true, "", ""}, true},
		{"notification title cleaned", event{Name: "Notification", Title: "(x) T", Message: "m"}, note{"x) T", "m", true, "", ""}, true},
		{"notification without title", event{Name: "Notification", Message: "m"}, note{"Needs input", "m", true, "", ""}, true},
		{"notification without message", event{Name: "Notification"}, note{"Needs input", "Needs input", true, "", ""}, true},
		{"notification collapses whitespace", event{Name: "Notification", Message: "  Pick\n\none   option.  "}, note{"Needs input", "Pick one option.", true, "", ""}, true},
		{"notification truncates by rune", event{Name: "Notification", Message: long}, note{"Needs input", strings.Repeat("é", 99) + "…", true, "", ""}, true},
		{"notification strips plist delimiters", event{Name: "Notification", Message: `["(x) pick`}, note{"Needs input", "x) pick", true, "", ""}, true},
		{"notification strips a leading bullet", event{Name: "Notification", Message: "- Allow X\n- Allow Y"}, note{"Needs input", "Allow X - Allow Y", true, "", ""}, true},
		{"notification strips a leading minus", event{Name: "Notification", Message: "-1 option left"}, note{"Needs input", "1 option left", true, "", ""}, true},
		{"notification only delimiters", event{Name: "Notification", Message: "[[( -"}, note{"Needs input", "Needs input", true, "", ""}, true},
		{"finished turn", event{Name: "Stop"}, note{}, false},
		{"codex approval", event{Name: "PermissionRequest", Tool: "Bash", ToolInput: json.RawMessage(`{"description":"May I run touch?"}`)},
			note{"Needs approval", "May I run touch?", true, "", ""}, true},
		{"codex approval of a patch", event{Name: "PermissionRequest", Tool: "apply_patch", ToolInput: json.RawMessage(`"*** Begin Patch"`)},
			note{"Needs approval", "apply_patch", true, "", ""}, true},
		{"codex approval without description", event{Name: "PermissionRequest", Tool: "Bash"}, note{"Needs approval", "Bash", true, "", ""}, true},
		{"codex approval without tool", event{Name: "PermissionRequest"}, note{"Needs approval", "Needs approval", true, "", ""}, true},
		{"codex interrupt", event{Name: "Interrupt"}, note{}, false},
		{"failure", event{Name: "StopFailure", Error: "rate_limit"}, note{"Failed", "rate_limit", false, "", ""}, true},
		{"failure without error", event{Name: "StopFailure"}, note{"Failed", "Stopped on an error", false, "", ""}, true},
		{"session start", event{Name: "SessionStart"}, note{}, false},
		{"tool use", event{Name: "PostToolUse"}, note{}, false},
		{"prompt", event{Name: "UserPromptSubmit"}, note{}, false},
		{"no event name", event{}, note{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decide(tt.e)
			if got != tt.want || ok != tt.ok {
				t.Errorf("decide(%+v) = %+v, %v; want %+v, %v", tt.e, got, ok, tt.want, tt.ok)
			}
		})
	}
}

// fakeTmux answers the buildArgs query with one pane row and the given client rows.
func fakeTmux(pane paneView, clients ...clientView) (*tmux.Client, *[]string) {
	var got []string
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	return tmux.NewFake(func(args []string) (string, error) {
		got = args
		out := tmux.FormatRow(pane.Notify, pane.Activate, b(pane.FocusEvents), pane.Session, pane.SessionID,
			pane.StartedBy, pane.Outside, pane.Since, b(pane.WindowActive),
			b(pane.PaneActive), b(pane.Zoomed), pane.Socket, pane.ServerPID, pane.Prompts, pane.Conversation)
		for _, c := range clients {
			out += tmux.FormatRow(c.Session, c.Flags)
		}
		return out, nil
	}), &got
}

var failed = note{Subtitle: "Failed", Message: "rate_limit"}

func TestBuildArgsVisibility(t *testing.T) {
	shown := paneView{FocusEvents: true, Session: "web", WindowActive: true, PaneActive: true, Socket: "/tmp/tmux-1/s"}
	focused := clientView{Session: "web", Flags: "attached,focused,UTF-8"}
	with := func(f func(*paneView)) paneView { p := shown; f(&p); return p }
	tests := []struct {
		name    string
		pane    paneView
		clients []clientView
		ok      bool
	}{
		{"pane in view", shown, []clientView{focused}, false},
		{"no client", shown, nil, true},
		{"client unfocused", shown, []clientView{{Session: "web", Flags: "attached,UTF-8"}}, true},
		{"focused client on another session", shown, []clientView{{Session: "api", Flags: "attached,focused"}}, true},
		{"flag substring is not focused", shown, []clientView{{Session: "web", Flags: "attached,unfocused"}}, true},
		{"other pane active, window in view", with(func(p *paneView) { p.PaneActive = false }), []clientView{focused}, false},
		{"zoomed onto another pane", with(func(p *paneView) { p.PaneActive, p.Zoomed = false, true }), []clientView{focused}, true},
		{"zoomed onto this pane", with(func(p *paneView) { p.Zoomed = true }), []clientView{focused}, false},
		{"window not active", with(func(p *paneView) { p.WindowActive = false }), []clientView{focused}, true},
		{"focus-events off: focus unknown", with(func(p *paneView) { p.FocusEvents = false }), []clientView{focused}, true},
		{"on", with(func(p *paneView) { p.WindowActive, p.Notify = false, "on" }), nil, true},
		{"off", with(func(p *paneView) { p.WindowActive, p.Notify = false, "off" }), nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := fakeTmux(tt.pane, tt.clients...)
			_, _, ok, err := buildArgs(c, "%3", failed, "/bin/tmux", "", notHeld)
			if err != nil || ok != tt.ok {
				t.Errorf("buildArgs ok = %v, %v; want %v", ok, err, tt.ok)
			}
		})
	}
}

func TestBuildArgsBadNotifyValue(t *testing.T) {
	c, _ := fakeTmux(paneView{Notify: "0", Session: "web"})
	if _, _, ok, err := buildArgs(c, "%3", failed, "/bin/tmux", "", notHeld); ok || err == nil || !strings.Contains(err.Error(), `@dev_notify is "0", want on or off`) {
		t.Errorf("buildArgs = %v, %v; want the @dev_notify error", ok, err)
	}
}

func TestBuildArgsContent(t *testing.T) {
	pane := paneView{Session: "web", Socket: "/tmp/tmux 1/it's", ServerPID: "42"}
	c, query := fakeTmux(pane)
	args, _, ok, err := buildArgs(c, "%3", note{Subtitle: "Needs input", Message: "Needs Bash", Sound: true}, "/opt/bin/tmux", "com.mitchellh.ghostty", notHeld)
	if err != nil || !ok {
		t.Fatalf("buildArgs = %v, %v", ok, err)
	}
	want := []string{"-title", "web", "-subtitle", "Needs input", "-message", "Needs Bash", "-group", "dev-42-%3",
		"-execute", `'/opt/bin/tmux' '-S' '/tmp/tmux 1/it'"'"'s' 'switch-client' '-t' '%3'`,
		"-activate", "com.mitchellh.ghostty", "-sound", "default"}
	if !slices.Equal(args, want) {
		t.Errorf("buildArgs =\n%q\nwant\n%q", args, want)
	}
	if q := strings.Join(*query, " "); !strings.HasPrefix(q, "display -p -t %3 ") || !strings.Contains(q, " ; list-clients -F ") {
		t.Errorf("query = %q", q)
	}

	pane.Activate = "com.example.term"
	c, _ = fakeTmux(pane)
	args, _, _, _ = buildArgs(c, "%3", failed, "/opt/bin/tmux", "com.mitchellh.ghostty", nil)
	if i := slices.Index(args, "-activate"); i < 0 || args[i+1] != "com.example.term" || slices.Contains(args, "-sound") {
		t.Errorf("@dev_notify_activate override, no sound without Sound: %q", args)
	}

	pane.Activate = ""
	c, _ = fakeTmux(pane)
	if args, _, _, _ = buildArgs(c, "%3", failed, "/opt/bin/tmux", "", nil); slices.Contains(args, "-activate") {
		t.Errorf("no app to activate: %q", args)
	}
}

func TestBuildArgsTmuxError(t *testing.T) {
	boom := errors.New("can't find pane")
	c := tmux.NewFake(func([]string) (string, error) { return "", boom })
	if _, _, ok, err := buildArgs(c, "%3", failed, "tmux", "", nil); ok || !errors.Is(err, boom) {
		t.Errorf("buildArgs = %v, %v; want %v", ok, err, boom)
	}
}

func TestRunSkipsNonNotifyingEvents(t *testing.T) {
	c := tmux.NewFake(func([]string) (string, error) { t.Fatal("tmux queried for a non-notifying event"); return "", nil })
	for _, input := range []string{`{"hook_event_name":"PostToolUse"}`, `{"session_id":"s"}`, `{"x":{"hook_event_name":"Stop"}}`, `{"hook_event_name":"Stop","last_assistant_message":"done"}`,
		`{"hook_event_name":"PostToolUseFailure","error":{"code":1}}`} {
		if err := Run(c, "%3", []byte(input), ""); err != nil {
			t.Errorf("Run(%s) = %v", input, err)
		}
	}
	if err := Run(c, "%3", []byte(`{"hook_event_name":"StopFailure","error":5}`), ""); err == nil ||
		!strings.HasPrefix(err.Error(), "notify: hook input: ") {
		t.Errorf("Run(StopFailure with a numeric error) = %v; want a hook input error", err)
	}
}

func notHeld(paneView) bool { return false }

// captureSend replaces send for the test and returns the recorded terminal-notifier argv slices.
func captureSend(t *testing.T) *[][]string {
	t.Helper()
	// Looked up, never run
	bin := t.TempDir()
	for _, name := range []string{"tmux", notifier} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	var got [][]string
	prev := send
	send = func(args []string) error {
		got = append(got, slices.Clone(args))
		return nil
	}
	t.Cleanup(func() { send = prev })
	return &got
}

func argVal(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// stubNotifier installs a fake terminal-notifier (recording its args per line) and a tmux link in a temp PATH.
func stubNotifier(t *testing.T) (waitNotes func(int) [][]string) {
	t.Helper()
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "notes.log")
	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n{ printf '%s\\037' \"$@\"; echo; } >> '" + logPath + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "terminal-notifier"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmuxPath, filepath.Join(bin, "tmux")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	return func(n int) [][]string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			data, _ := os.ReadFile(logPath)
			var out [][]string
			for line := range strings.Lines(string(data)) {
				out = append(out, strings.Split(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\x1f"), "\x1f"))
			}
			if len(out) >= n {
				return out
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d notifications", n)
		return nil
	}
}

type fakePane map[string]string

// fakeCluster answers display/list-clients, list-panes -s, and set-option -p against an in-memory pane table.
func fakeCluster(panes []fakePane, clients ...clientView) (*tmux.Client, map[string]fakePane) {
	byID := map[string]fakePane{}
	for _, p := range panes {
		byID[p["pane_id"]] = p
	}
	expand := func(fmtStr string, p fakePane) string {
		var vals []string
		for _, tok := range strings.Split(strings.TrimSuffix(fmtStr, tmux.Sep), tmux.Sep) {
			k := strings.TrimSuffix(strings.TrimPrefix(tok, "#{"), "}")
			vals = append(vals, p[k])
		}
		return tmux.FormatRow(vals...)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display":
			// display -p -t <pane> <fmt> ; list-clients -F <cfmt>
			p, ok := byID[args[3]]
			if !ok {
				return "", &tmux.Error{Args: args, Stderr: "can't find pane: " + args[3], Err: errors.New("exit status 1")}
			}
			out := expand(args[4], p)
			for _, cl := range clients {
				out += tmux.FormatRow(cl.Session, cl.Flags)
			}
			return out, nil
		case "list-panes":
			// list-panes -s -t <target> -F <fmt>
			target := args[3]
			fmtStr := args[5]
			var out string
			for _, p := range panes {
				if p["session_id"] == target || tmux.SessionTarget(p["session_name"]) == target {
					out += expand(fmtStr, p)
				}
			}
			if out == "" {
				return "", &tmux.Error{Args: args, Stderr: "can't find session: " + target, Err: errors.New("exit status 1")}
			}
			return out, nil
		case "run-shell":
			// run-shell -b -d <seconds> -t <pane> <job>
			byID[args[5]]["timer"] = args[3] + " " + args[6]
			return "", nil
		case "if-shell":
			// if-shell -F -t <pane> <claim condition> <claim>
			p := byID[args[3]]
			since := strings.Fields(args[5])[5]
			if !strings.Contains(args[4], "#{==:#{@agent_since},"+p["@agent_since"]+"}") || p[OptNotifiedSince] == since {
				return "", nil
			}
			p[OptNotifiedSince] = since
			return "claimed\n", nil
		case "set-option":
			if args[1] == "-pu" {
				delete(byID[args[3]], args[4])
				return "", nil
			}
			// set-option -p -t <pane> <opt> <val>
			p, ok := byID[args[3]]
			if !ok {
				return "", &tmux.Error{Args: args, Stderr: "can't find pane: " + args[3], Err: errors.New("exit status 1")}
			}
			p[args[4]] = args[5]
			return "", nil
		}
		return "", errors.New("unexpected tmux args: " + strings.Join(args, " "))
	})
	return c, byID
}

func makePane(session, sid, pid, cmd, stateCmd, herd, startedBy string) fakePane {
	return fakePane{
		"session_name":         session,
		"session_id":           sid,
		"window_index":         "1",
		"pane_id":              pid,
		"pane_current_command": cmd,
		"@agent_cmd":           stateCmd,
		"@agent_state":         "waiting",
		"@agent_since":         "1000",
		"@dev_herd":            herd,
		"@dev_started_by":      startedBy,
		"socket_path":          "/tmp/tmux-1/s",
		"pid":                  "42",
	}
}

func (p fakePane) with(key, val string) fakePane {
	p[key] = val
	return p
}

func TestRunParentSuppression(t *testing.T) {
	const (
		prompt  = `{"hook_event_name":"Notification","title":"Permission needed","message":"Claude needs your permission"}`
		failure = `{"hook_event_name":"StopFailure","error":"rate_limit"}`
	)
	tests := []struct {
		name  string
		panes []fakePane
		pane  string
		event string
		want  bool // true = notifies
	}{
		{
			name:  "manager (no parent) notifies",
			panes: []fakePane{makePane("manager", "$0", "%1", "claude", "claude", "1", "")},
			pane:  "%1", event: prompt, want: true,
		},
		{
			name:  "parentless boss notifies",
			panes: []fakePane{makePane("boss-app", "$1", "%2", "claude", "claude", "1", "")},
			pane:  "%2", event: prompt, want: true,
		},
		{
			name: "boss under running manager sends none",
			panes: []fakePane{
				makePane("manager", "$0", "%1", "claude", "claude", "1", ""),
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: prompt, want: false,
		},
		{
			name: "boss under running manager failure sends none",
			panes: []fakePane{
				makePane("manager", "$0", "%1", "claude", "claude", "1", ""),
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: failure, want: false,
		},
		{
			name: "two levels: worker under boss under running manager sends none",
			panes: []fakePane{
				makePane("manager", "$0", "%1", "claude", "claude", "1", ""),
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app"),
			},
			pane: "%3", event: prompt, want: false,
		},
		{
			name: "parent closed: session below notifies",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: prompt, want: true,
		},
		{
			name: "parent closed: failure notifies",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: failure, want: true,
		},
		{
			name: "parent crashed (pane_dead=1): session below notifies",
			panes: []fakePane{
				makePane("manager", "$0", "%1", "claude", "claude", "1", "").with("pane_dead", "1"),
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: prompt, want: true,
		},
		{
			name: "parent crashed (dropped to shell): session below notifies",
			panes: []fakePane{
				makePane("manager", "$0", "%1", "zsh", "claude", "1", ""),
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: prompt, want: true,
		},
		{
			name: "parent has inbox off: session below notifies",
			panes: []fakePane{
				makePane("manager", "$0", "%1", "claude", "claude", "1", "").with("@dev_boss_inbox", "off"),
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
			},
			pane: "%2", event: prompt, want: true,
		},
		{
			name: "parent is itself a worker of a closed manager: worker sends none",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app"),
			},
			pane: "%3", event: prompt, want: false,
		},
		{
			name: "parent is itself a worker of a closed manager: boss notifies",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app"),
			},
			pane: "%2", event: prompt, want: true,
		},
		{
			name: "parent is a plain non-boss session: worker notifies",
			panes: []fakePane{
				makePane("plain", "$0", "%1", "claude", "claude", "", ""),
				makePane("plain-w", "$2", "%3", "claude", "claude", "", "$0"),
			},
			pane: "%3", event: prompt, want: true,
		},
		{
			name: "worker started outside tmux (--boss) notifies",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", ""),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app").with("@dev_started_outside", "1"),
			},
			pane: "%3", event: prompt, want: true,
		},
		{
			name: "parent matched by session id ($N) suppresses",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "claude", "claude", "1", ""),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "$1"),
			},
			pane: "%3", event: prompt, want: false,
		},
		{
			name: "codex parent running suppresses",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "codex", "", "1", ""),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app"),
			},
			pane: "%3", event: prompt, want: false,
		},
		{
			name: "agy parent running suppresses",
			panes: []fakePane{
				makePane("boss-app", "$1", "%2", "agy", "", "1", ""),
				makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app"),
			},
			pane: "%3", event: prompt, want: false,
		},
		{
			name:  "self-cycle notifies",
			panes: []fakePane{makePane("boss-app", "$1", "%2", "claude", "claude", "1", "boss-app")},
			pane:  "%2", event: prompt, want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sent := captureSend(t)
			c, byID := fakeCluster(tt.panes)
			if err := Run(c, tt.pane, []byte(tt.event), "com.test.term"); err != nil {
				t.Fatalf("Run = %v", err)
			}
			wantCount := 0
			if tt.want {
				wantCount = 1
			}
			if len(*sent) != wantCount {
				t.Fatalf("sent %d notifications %q, want %d", len(*sent), *sent, wantCount)
			}
			if got := byID[tt.pane]["timer"] != ""; got == tt.want {
				t.Errorf("timer set = %v, want it exactly when held back", got)
			}
			// Decision notifications record @dev_notify_since; failures and suppressed events do not.
			wantMark := ""
			if tt.want && !strings.Contains(tt.event, "StopFailure") {
				wantMark = "1000"
			}
			if got := byID[tt.pane][OptNotifiedSince]; got != wantMark {
				t.Errorf("%s = %q, want %q", OptNotifiedSince, got, wantMark)
			}
		})
	}
}

func TestRunParentQueryError(t *testing.T) {
	sent := captureSend(t)
	boom := errors.New("server dead")
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "display" {
			return tmux.FormatRow("", "", "0", "boss-app", "$1", "manager", "", "1000", "0", "0", "0", "/tmp/s", "42", "", ""), nil
		}
		return "", boom
	})
	if err := Run(c, "%2", []byte(`{"hook_event_name":"Notification","message":"hi"}`), ""); !errors.Is(err, boom) {
		t.Errorf("Run = %v, want %v", err, boom)
	}
	if len(*sent) != 1 {
		t.Errorf("sent = %q, want one: an unknown parent mustn't silence it", *sent)
	}
}

func TestUnanswered(t *testing.T) {
	t.Run("notifies once per stretch despite running parent and across restarts", func(t *testing.T) {
		sent := captureSend(t)
		panes := []fakePane{
			makePane("manager", "$0", "%1", "claude", "claude", "1", ""),
			makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager"),
		}
		c, byID := fakeCluster(panes)

		if err := Run(c, "%2", []byte(`{"hook_event_name":"Notification","message":"Allow Bash?"}`), "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 0 {
			t.Fatalf("initial Run notified %d times, want 0", len(*sent))
		}

		if err := Unanswered(c, "%2", "1000", "1000", "Unanswered (3m): Allow Bash?", "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 1 {
			t.Fatalf("Unanswered sent %d, want 1", len(*sent))
		}
		if title, sub, msg := argVal((*sent)[0], "-title"), argVal((*sent)[0], "-subtitle"), argVal((*sent)[0], "-message"); title != "boss-app" || sub != "Needs input" || msg != "Unanswered (3m): Allow Bash?" {
			t.Errorf("note = %q / %q / %q", title, sub, msg)
		}
		if byID["%2"][OptNotifiedSince] != "1000" {
			t.Fatalf("%s = %q, want 1000", OptNotifiedSince, byID["%2"][OptNotifiedSince])
		}

		// Repeated calls (or after a dev restart) for the same prompt send nothing more.
		if err := Unanswered(c, "%2", "1000", "1000", "Unanswered (4m): Allow Bash?", "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 1 {
			t.Errorf("repeat sent %d total, want 1", len(*sent))
		}

		// Nor once a tool call run alongside moved the stretch.
		byID["%2"]["@agent_since"] = "1100"
		if err := Unanswered(c, "%2", "1000", "1100", "Unanswered (4m): Allow Bash?", "com.test.term"); err != nil || len(*sent) != 1 {
			t.Errorf("moved stretch: %v, %d sent in all, want 1", err, len(*sent))
		}

		// A new prompt right after (@agent_since moved to 1200) notifies once for the new stretch.
		byID["%2"]["@agent_since"] = "1200"
		if err := Unanswered(c, "%2", "1200", "1200", "Unanswered (3m): Allow Edit?", "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 2 || argVal((*sent)[1], "-message") != "Unanswered (3m): Allow Edit?" {
			t.Errorf("new prompt sent = %q, want 2 total", *sent)
		}
	})

	t.Run("skips when pane moved on before Unanswered ran", func(t *testing.T) {
		sent := captureSend(t)
		c, byID := fakeCluster([]fakePane{makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")})
		byID["%3"]["@agent_since"] = "1200"
		if err := Unanswered(c, "%3", "1000", "1000", "Unanswered (3m): old", "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 0 {
			t.Errorf("sent %q for stale stretch", *sent)
		}
	})

	t.Run("skips when Run already notified while parent was closed", func(t *testing.T) {
		sent := captureSend(t)
		c, _ := fakeCluster([]fakePane{makePane("boss-app", "$1", "%2", "claude", "claude", "1", "manager")})
		if err := Run(c, "%2", []byte(`{"hook_event_name":"Notification","message":"Allow Bash?"}`), "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 1 {
			t.Fatalf("Run sent %d, want 1", len(*sent))
		}
		if err := Unanswered(c, "%2", "1000", "1000", "Unanswered (3m): Allow Bash?", "com.test.term"); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 1 {
			t.Errorf("Unanswered sent a second notification (%d total) after Run already notified", len(*sent))
		}
	})

	t.Run("respects @dev_notify off and visible pane", func(t *testing.T) {
		sent := captureSend(t)
		p := makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")
		p["@dev_notify"] = "off"
		c, _ := fakeCluster([]fakePane{p})
		if err := Unanswered(c, "%3", "1000", "1000", "Unanswered (3m): x", ""); err != nil {
			t.Fatal(err)
		}
		if len(*sent) != 0 {
			t.Errorf("@dev_notify off notified: %q", *sent)
		}

		vis := makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")
		vis["focus-events"], vis["window_active"], vis["pane_active"] = "1", "1", "1"
		c, byID := fakeCluster([]fakePane{vis}, clientView{Session: "app-w", Flags: "attached,focused"})
		if err := Unanswered(c, "%3", "1000", "1000", "Unanswered (3m): x", ""); !errors.Is(err, ErrInView) {
			t.Fatalf("in view: %v, want ErrInView", err)
		}
		if err := Failed(c, "%3", "x", ""); !errors.Is(err, ErrInView) {
			t.Fatalf("failure in view: %v, want ErrInView", err)
		}
		if len(*sent) != 0 || byID["%3"][OptNotifiedSince] != "" {
			t.Errorf("visible pane notified=%d mark=%q, want 0 and empty", len(*sent), byID["%3"][OptNotifiedSince])
		}
	})

	t.Run("send error is returned without marking notified", func(t *testing.T) {
		boom := errors.New("no notifier")
		prev := send
		send = func([]string) error { return boom }
		t.Cleanup(func() { send = prev })
		c, byID := fakeCluster([]fakePane{makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")})
		if err := Unanswered(c, "%3", "1000", "1000", "Unanswered (3m): x", ""); !errors.Is(err, boom) {
			t.Errorf("Unanswered = %v, want %v", err, boom)
		}
		if byID["%3"][OptNotifiedSince] != "" {
			t.Errorf("marked notified on send error: %q", byID["%3"][OptNotifiedSince])
		}
	})
}

func TestStartNotifierStub(t *testing.T) {
	waitNotes := stubNotifier(t)
	c, _ := fakeCluster([]fakePane{makePane("manager", "$0", "%1", "claude", "claude", "1", "")})
	if err := Run(c, "%1", []byte(`{"hook_event_name":"Notification","message":"Allow Bash?"}`), "com.test.term"); err != nil {
		t.Fatal(err)
	}
	notes := waitNotes(1)
	if argVal(notes[0], "-title") != "manager" || argVal(notes[0], "-message") != "Allow Bash?" {
		t.Errorf("stub got %q", notes[0])
	}
}

func TestRunHoldsWithTimer(t *testing.T) {
	cluster := func() (*tmux.Client, map[string]fakePane) {
		w := makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")
		w["@agent_prompts"], w["@agent_session"] = "7", "s-1"
		// In view: held all the same, as the user may look away
		w["focus-events"], w["window_active"], w["pane_active"] = "1", "1", "1"
		return fakeCluster([]fakePane{makePane("boss-app", "$1", "%2", "claude", "claude", "1", ""), w}, clientView{Session: "app-w", Flags: "focused"})
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		event string
		want  []string // in the timer's job; none: no timer
	}{
		{`{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"hi"}`,
			[]string{"180 env TMUX=#{q:socket_path},#{pid},0 'PATH=", "'__CFBundleIdentifier=com.test.term' '" + exe + "' '" + UnansweredCmd + "'",
				"'--prompts=7' '--session=s-1' '--failed=' '%3' '1000'"}},
		{`{"hook_event_name":"StopFailure","error":"it's #1"}`, []string{`'--failed=it'"'"'s ##1' '%3' '1000'`}},
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt","message":"hi"}`, nil},
	} {
		sent := captureSend(t)
		c, byID := cluster()
		if err := Run(c, "%3", []byte(tt.event), "com.test.term"); err != nil {
			t.Fatal(err)
		}
		job := byID["%3"]["timer"]
		if held := byID["%3"][OptHeld]; (held == "1000") != strings.Contains(tt.event, "permission_prompt") {
			t.Errorf("%s: %s = %q", tt.event, OptHeld, held)
		}
		if len(*sent) != 0 || (job != "") != (tt.want != nil) {
			t.Errorf("%s: sent %q, timer %q", tt.event, *sent, job)
		}
		for _, w := range tt.want {
			if !strings.Contains(job, w) {
				t.Errorf("%s: timer %q lacks %q", tt.event, job, w)
			}
		}
	}
}

func TestRunTimerFailsNotifies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
	}{
		{"notification", `{"hook_event_name":"Notification","message":"hi"}`},
		{"stop_failure", `{"hook_event_name":"StopFailure","error":"boom"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := captureSend(t)
			inner, byID := fakeCluster([]fakePane{makePane("boss-app", "$1", "%2", "claude", "claude", "1", ""), makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")})
			boom := errors.New("no timer")
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "run-shell" {
					return "", boom
				}
				return inner.Run(args...)
			})
			if err := Run(c, "%3", []byte(tc.event), ""); !errors.Is(err, boom) || len(*sent) != 1 {
				t.Errorf("Run = %v, sent %q; want the error and one notification", err, *sent)
			}
			if held := byID["%3"][OptHeld]; held != "" {
				t.Errorf("%s left set to %q after Later failure", OptHeld, held)
			}
		})
	}
}

func TestRunLaterResolvesLivePane(t *testing.T) {
	targetOf := func(args []string) string {
		for i := range len(args) - 1 {
			if args[i] == "-t" {
				return args[i+1]
			}
		}
		return ""
	}
	for _, pane := range []string{"%dead", ""} {
		var target string
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "run-shell":
				tgt := targetOf(args)
				if tgt == "%dead" {
					return "", &tmux.Error{Args: args, Stderr: "can't find pane: %dead", Err: errors.New("exit status 1")}
				}
				target = tgt
				return "", nil
			case "list-panes":
				return "%9\n%10\n", nil
			}
			return "", errors.New("unexpected: " + strings.Join(args, " "))
		})
		if err := runLater(c, pane, time.Minute, "echo", "hi"); err != nil {
			t.Fatalf("runLater(%q): %v", pane, err)
		}
		if target != "%9" {
			t.Errorf("runLater(%q) fallback target = %q, want %%9", pane, target)
		}
	}
	noPanes := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "list-panes" {
			return "\n", nil
		}
		return "", errors.New("unexpected: " + strings.Join(args, " "))
	})
	if err := runLater(noPanes, "", time.Minute, "echo", "hi"); err == nil || !strings.Contains(err.Error(), "no live tmux pane") {
		t.Errorf("no live panes: err = %v", err)
	}
}

func TestRunWithoutNotifier(t *testing.T) {
	sent := captureSend(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	send = startNotifier
	c, byID := fakeCluster([]fakePane{makePane("boss-app", "$1", "%2", "claude", "claude", "1", ""), makePane("app-w", "$2", "%3", "claude", "claude", "", "boss-app")})
	err := Run(c, "%3", []byte(`{"hook_event_name":"StopFailure","error":"x"}`), "")
	if err == nil || !strings.Contains(err.Error(), "not in PATH") || byID["%3"]["timer"] != "" || len(*sent) != 0 {
		t.Errorf("Run = %v, timer %q; want the hook to report the missing notifier", err, byID["%3"]["timer"])
	}
}
