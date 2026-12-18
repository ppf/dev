package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type call struct{ args, env []string }

// fake records invocations and answers with fixed output, so no tmux process ever starts.
func fake(stdout, stderr string, err error) (runner, *[]call) {
	var calls []call
	return func(args, env []string, _ string) ([]byte, []byte, error) {
		calls = append(calls, call{args, env})
		return []byte(stdout), []byte(stderr), err
	}, &calls
}

func TestDefaultServerRefusedUnderTest(t *testing.T) {
	c := New()
	run, calls := fake("", "", nil)
	c.run = run
	if _, err := c.Run("list-sessions"); !errors.Is(err, ErrNoSocket) {
		t.Fatalf("err = %v, want ErrNoSocket", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("tmux was invoked: %v", *calls)
	}
}

// Start is refused on the default server under test; a fake runs it at once.
func TestStart(t *testing.T) {
	if err := New().Start("display-popup"); !errors.Is(err, ErrNoSocket) {
		t.Errorf("Start on the default server = %v, want ErrNoSocket", err)
	}
	var got []string
	c := NewFake(func(args []string) (string, error) { got = args; return "", nil })
	if err := c.Start("display-popup", "-c", "/dev/ttys001"); err != nil || !slices.Equal(got, []string{"display-popup", "-c", "/dev/ttys001"}) {
		t.Errorf("fake Start: %q %v", got, err)
	}
	// tmux failing at once is an error with its stderr
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	// A busy machine may take longer than startSettle to report it
	settle := startSettle
	startSettle = 10 * time.Second
	t.Cleanup(func() { startSettle = settle })
	err := NewIsolated(fmt.Sprintf("dev-start-none-%d", time.Now().UnixNano()), "").Start("display-popup", "-E", "--", "true")
	if e, ok := errors.AsType[*Error](err); !ok || !strings.Contains(e.Stderr, "no server running") && !strings.Contains(e.Stderr, "error connecting to") {
		t.Errorf("Start with no server = %v, want its stderr", err)
	}
}

func TestIsolatedSocketAndConfigOverride(t *testing.T) {
	t.Setenv("TMUX", "/tmp/tmux-1/default,1,0")
	t.Setenv("TMUX_PANE", "%1")
	c := NewIsolated("sock", "/tmp/test.conf", "XDG_STATE_HOME=/tmp/state")
	run, calls := fake("out\n", "", nil)
	c.run = run

	out, err := c.Run("display", "-p", "x")
	if err != nil || out != "out\n" {
		t.Fatalf("Run = %q, %v", out, err)
	}
	got := (*calls)[0]
	if want := []string{"-L", "sock", "-f", "/tmp/test.conf", "display", "-p", "x"}; !slices.Equal(got.args, want) {
		t.Errorf("args = %q, want %q", got.args, want)
	}
	for _, kv := range got.env {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			t.Errorf("child env leaks %s", kv)
		}
	}
	if !slices.Contains(got.env, "XDG_STATE_HOME=/tmp/state") {
		t.Errorf("child env missing extra entry: %q", got.env)
	}
}

// A server started from a Codex or Antigravity tool call hands its panes none of their markers.
func TestRunFromHomeDropsToolMarkers(t *testing.T) {
	for _, k := range ToolMarkers {
		t.Setenv(k, "1")
	}
	t.Setenv("CODEX_HOME", "/Users/me/.codex")
	for name, c := range map[string]*Client{
		"inherited": {fake: true},
		"isolated":  NewIsolated("sock", ""),
	} {
		run, calls := fake("", "", nil)
		c.run = run
		if _, err := c.RunFromHome("start-server"); err != nil {
			t.Fatal(err)
		}
		env := (*calls)[0].env
		if i := slices.IndexFunc(env, IsToolMarker); i >= 0 {
			t.Errorf("%s: the server gets %s", name, env[i])
		}
		if !slices.Contains(env, "CODEX_HOME=/Users/me/.codex") {
			t.Errorf("%s: the server lost CODEX_HOME", name)
		}
	}
}

func TestErrorWrapping(t *testing.T) {
	exitErr := &exec.ExitError{}
	c := NewIsolated("sock", "")
	c.run, _ = fake("", "can't find session: =nope:\n", exitErr)

	_, err := c.Run("has-session", "-t", SessionTarget("nope"))
	var tmuxErr *Error
	if !errors.As(err, &tmuxErr) {
		t.Fatalf("err = %T %v, want *Error", err, err)
	}
	if !errors.Is(err, exitErr) {
		t.Errorf("err does not unwrap to the exec error")
	}
	if tmuxErr.Stderr != "can't find session: =nope:" {
		t.Errorf("Stderr = %q", tmuxErr.Stderr)
	}
	if want := "tmux -L sock has-session -t =nope:: "; !strings.HasPrefix(err.Error(), want) ||
		!strings.HasSuffix(err.Error(), ": can't find session: =nope:") {
		t.Errorf("Error() = %q", err.Error())
	}

	c.run, _ = fake("%1\t$9\t100\n", "invalid option: @bad\n", exitErr)
	_, err = c.Run("new-session", ";", "set-option", "@bad", "1")
	if !errors.As(err, &tmuxErr) {
		t.Fatalf("chained err = %T %v, want *Error", err, err)
	}
	if tmuxErr.Stdout != "%1\t$9\t100\n" {
		t.Errorf("Stdout = %q, want %q", tmuxErr.Stdout, "%1\t$9\t100\n")
	}
}

func TestIsNoServer(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&Error{Stderr: "no server running on /tmp/tmux-501/default"}, true},
		{fmt.Errorf("wrapped: %w", &Error{Stderr: "error connecting to /tmp/tmux-501/x (No such file or directory)"}), true},
		{&Error{Stderr: "error connecting to /tmp/tmux-501/x (Permission denied)"}, false},
		{&Error{Stderr: "can't find session: =nope:"}, false},
		{errors.New("no server running"), false},
		{nil, false},
	}
	for _, tt := range tests {
		if got := IsNoServer(tt.err); got != tt.want {
			t.Errorf("IsNoServer(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestIsNoTarget(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&Error{Args: []string{"has-session", "-t", "=boss-x:"}, Stderr: "can't find session: =boss-x:"}, true},
		{fmt.Errorf("wrapped: %w", &Error{Stderr: "can't find window: b:"}), true},
		{&Error{Args: []string{"has-session", "-t", "=boss-can't find session:"}, Stderr: "protocol version mismatch (client 8, server 7)"}, false},
		{&Error{Stderr: "no server running on /tmp/tmux-501/default"}, false},
		{errors.New("can't find session: x"), false},
		{nil, false},
	}
	for _, tt := range tests {
		if got := IsNoTarget(tt.err); got != tt.want {
			t.Errorf("IsNoTarget(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestIsNoSession(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&Error{Stderr: "no current target"}, true},
		{fmt.Errorf("wrapped: %w", &Error{Stderr: "no current target"}), true},
		{&Error{Stderr: "no server running on /tmp/tmux-501/default"}, false},
		{&Error{Stderr: "can't find session: =nope:"}, false},
		{errors.New("no current target"), false},
		{nil, false},
	}
	for _, tt := range tests {
		if got := IsNoSession(tt.err); got != tt.want {
			t.Errorf("IsNoSession(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestSessionTarget(t *testing.T) {
	if got := SessionTarget("dev-a"); got != "=dev-a:" {
		t.Errorf("SessionTarget = %q", got)
	}
}

type pane struct {
	ID      string `tmux:"pane_id"`
	Title   string `tmux:"pane_title"`
	Width   int    `tmux:"pane_width"`
	Active  bool   `tmux:"pane_active"`
	derived string //nolint:unused // untagged: Query must leave it out of the format
}

func TestQueryBuildsFormatAndParses(t *testing.T) {
	c := NewIsolated("sock", "")
	run, calls := fake("%1\x1fclaude\x1f80\x1f1\x1f\n%2\x1f\x1f40\x1f0\x1f\n", "", nil)
	c.run = run

	panes, err := Query[pane](c, "list-panes", "-a")
	if err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{"-L", "sock", "list-panes", "-a", "-F", "#{pane_id}\x1f#{pane_title}\x1f#{pane_width}\x1f#{pane_active}\x1f"}
	if !slices.Equal((*calls)[0].args, wantArgs) {
		t.Errorf("args = %q, want %q", (*calls)[0].args, wantArgs)
	}
	want := []pane{{ID: "%1", Title: "claude", Width: 80, Active: true}, {ID: "%2", Width: 40}}
	if !slices.Equal(panes, want) {
		t.Errorf("panes = %+v, want %+v", panes, want)
	}
}

// tmux cuts a format it expands for over 100 ms: such rows are read again, others aren't.
func TestQueryReadsCutRowsAgain(t *testing.T) {
	const whole = "%1\x1fclaude\x1f80\x1f1\x1f\n"
	for _, tt := range []struct {
		name  string
		outs  []string // each read's output, the last repeated
		reads int
		ok    bool
	}{
		{"whole", []string{whole}, 1, true},
		{"cut", []string{whole + "%2\x1fdev\x1f\n", whole}, 2, true},
		{"cut before a row's first field", []string{"\n" + whole, whole}, 2, true},
		{"its last row empty", []string{whole + "\n", whole}, 2, true},
		{"cut every time", []string{"%1\x1f\n"}, 3, false},
		{"a Sep in a value", []string{"%1\x1fa\x1fb\x1f80\x1f1\x1f\n"}, 1, false},
	} {
		reads := 0
		c := NewFake(func([]string) (string, error) {
			reads++
			return tt.outs[min(reads, len(tt.outs))-1], nil
		})
		rows, err := Query[pane](c, "list-panes", "-a")
		if (err == nil) != tt.ok || reads != tt.reads || tt.ok && (len(rows) != 1 || rows[0].Title != "claude") {
			t.Errorf("%s: Query = %+v, %v after %d reads; want ok %v after %d", tt.name, rows, err, reads, tt.ok, tt.reads)
		}
		reads = 0
		row, err := Display[pane](c, "%1")
		if (err == nil) != tt.ok || reads != tt.reads || tt.ok && row.Title != "claude" {
			t.Errorf("%s: Display = %+v, %v after %d reads; want ok %v after %d", tt.name, row, err, reads, tt.ok, tt.reads)
		}
	}
}

func TestFormat(t *testing.T) {
	if got, want := Format[pane](), "#{pane_id}\x1f#{pane_title}\x1f#{pane_width}\x1f#{pane_active}\x1f"; got != want {
		t.Errorf("Format = %q, want %q", got, want)
	}
}

func TestParse(t *testing.T) {
	type row struct {
		A string `tmux:"a"`
		B string `tmux:"b"`
		C string `tmux:"c"`
	}
	tests := []struct {
		name, out string
		want      []row
		wantErr   bool
	}{
		{name: "empty output", out: "", want: nil},
		{name: "empty middle field", out: "x\x1f\x1fz\x1f\n", want: []row{{A: "x", C: "z"}}},
		{name: "all fields empty", out: "\x1f\x1f\x1f\n", want: []row{{}}},
		{name: "spaces kept", out: " x \x1fy\x1f z \x1f\n", want: []row{{A: " x ", B: "y", C: " z "}}},
		{name: "two rows", out: "1\x1f2\x1f3\x1f\n4\x1f5\x1f6\x1f\n", want: []row{{"1", "2", "3"}, {"4", "5", "6"}}},
		{name: "newline in value", out: "a\nb\x1fx\n\x1fz\n\x1f\n", want: []row{{A: "a\nb", B: "x\n", C: "z\n"}}},
		{name: "too few fields", out: "x\x1fy\x1f\n", wantErr: true},
		{name: "too many fields", out: "x\x1fy\x1fz\x1fw\x1f\n", wantErr: true},
		{name: "Sep in value", out: "x\x1fy\x1fz\x1fw\x1f\n", wantErr: true},
		{name: "unterminated", out: "x\x1fy\x1fz\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Parse[row](tt.out)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseSingleEmptyField(t *testing.T) {
	type row struct {
		Project string `tmux:"@project"`
	}
	got, err := Parse[row]("\x1f\n")
	if err != nil || len(got) != 1 || got[0] != (row{}) {
		t.Errorf("Parse = %+v, %v; want one empty row", got, err)
	}
}

func TestParseBadInt(t *testing.T) {
	type row struct {
		N int `tmux:"pane_width"`
	}
	if _, err := Parse[row]("wide\x1f\n"); err == nil || !strings.Contains(err.Error(), "pane_width") {
		t.Errorf("err = %v, want pane_width parse error", err)
	}
}

func TestNewFake(t *testing.T) {
	var got []string
	c := NewFake(func(args []string) (string, error) {
		got = args
		return FormatRow("%1", "claude") + FormatRow("%2", ""), nil
	})
	panes, err := Query[struct {
		ID    string `tmux:"pane_id"`
		Title string `tmux:"pane_title"`
	}](c, "list-panes", "-a")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"list-panes", "-a", "-F", "#{pane_id}\x1f#{pane_title}\x1f"}; !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q (no -L/-f)", got, want)
	}
	if len(panes) != 2 || panes[0].Title != "claude" || panes[1].ID != "%2" {
		t.Errorf("panes = %+v", panes)
	}

	exitErr := &exec.ExitError{}
	c = NewFake(func([]string) (string, error) { return "", exitErr })
	if _, err := c.Run("has-session"); !errors.Is(err, exitErr) {
		t.Errorf("err = %v, want the fake's error wrapped", err)
	}
	c = NewFake(func([]string) (string, error) { return "", &Error{Stderr: "can't find pane: %9", Err: exitErr} })
	_, err = c.Run("kill-pane", "-t", "%9")
	if e, ok := errors.AsType[*Error](err); !ok || e.Stderr != "can't find pane: %9" || !errors.Is(err, exitErr) ||
		!slices.Equal(e.Args, []string{"kill-pane", "-t", "%9"}) {
		t.Errorf("err = %#v, want the fake's stderr and exit error under the real argv", err)
	}
	if err := c.Interactive("attach-session"); !errors.Is(err, ErrNoSocket) {
		t.Errorf("Interactive err = %v, want ErrNoSocket", err)
	}
}

func TestClientWithTimeout(t *testing.T) {
	dir := t.TempDir()
	fakeTmux := filepath.Join(dir, "tmux")
	if err := os.WriteFile(fakeTmux, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	base := NewIsolated("sock-timeout", "")
	if base.Timeout() != 0 {
		t.Fatalf("base.Timeout() = %s, want 0", base.Timeout())
	}
	bounded := base.WithTimeout(150 * time.Millisecond)
	if base.Timeout() != 0 || bounded.Timeout() != 150*time.Millisecond {
		t.Fatalf("WithTimeout mutated base (%s) or wrong bounded (%s)", base.Timeout(), bounded.Timeout())
	}
	start := time.Now()
	if _, err := bounded.Run("list-sessions"); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hung tmux under WithTimeout = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("hung tmux took %s under 150ms WithTimeout", elapsed)
	}
}
