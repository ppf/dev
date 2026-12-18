package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// Whether a phone can use the code: one of the running dev serves is not on loopback.
func TestServePairPhoneReach(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origTerm, origServed := hasTerminal, pairServed
	t.Cleanup(func() { hasTerminal, pairServed = origTerm, origServed })
	hasTerminal = func() bool { return true }
	for addrs, want := range map[string]bool{"127.0.0.1:8417": false, "127.0.0.1:8417 100.64.0.1:8417": true} {
		pairServed = func(string, func(netip.Addr) bool, time.Duration) (live []serve.Running, err error) {
			for _, a := range strings.Fields(addrs) {
				live = append(live, serve.Running{Addr: netip.MustParseAddrPort(a)})
			}
			return live, nil
		}
		if phone, err := servePairWithOpts(io.Discard, "manager", serve.NewScopedCode); err != nil || phone != want {
			t.Errorf("%s: phone %v %v, want %v", addrs, phone, err, want)
		}
	}
}

func TestServePairPopupConfirmation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	t.Setenv(pairGuard, filepath.Join(t.TempDir(), "ack"))
	origTerm, origServed := hasTerminal, pairServed
	t.Cleanup(func() { hasTerminal, pairServed = origTerm, origServed })
	hasTerminal = func() bool { return true }
	pairServed = func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
		return []serve.Running{{Addr: netip.MustParseAddrPort("192.168.1.9:8417")}}, nil
	}
	dir, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	out, popup := io.Pipe()
	in, enter := io.Pipe()
	cmd := newServePairCmd()
	cmd.SetArgs([]string{})
	cmd.SetIn(in)
	cmd.SetOut(popup)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute(); _ = popup.Close(); close(done) }()
	t.Cleanup(func() {
		_ = enter.Close()
		_ = out.Close()
		for range done {
		}
	})
	shown := make(chan string, 8)
	go func() {
		defer close(shown)
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			shown <- scanner.Text()
		}
	}()
	line := func() string {
		t.Helper()
		select {
		case line, ok := <-shown:
			if !ok {
				t.Fatal("popup closed before confirming")
			}
			return line
		case <-time.After(5 * time.Second):
			t.Fatal("no popup output")
			return ""
		}
	}
	code := ""
	for code == "" {
		code = regexp.MustCompile(`enter the code (\d{4} \d{4})`).FindString(line())
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/pair", strings.NewReader(fmt.Sprintf(`{"code":%q,"device":"test phone"}`, code)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	(&serve.Auth{Dir: dir, BindKind: serve.LAN, Now: time.Now}).Pair(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("pair request status %d", rec.Code)
	}
	for line() != "paired: test phone" {
	}
	if ack, err := os.ReadFile(os.Getenv(pairGuard)); err != nil || string(ack) != ackCoded+"\n" {
		t.Errorf("ack %q %v, want %q", ack, err, ackCoded)
	}
	select {
	case err := <-done:
		t.Fatalf("popup closed before Enter: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	if _, err := io.WriteString(enter, "\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Enter didn't close the popup")
	}
}

// dev serve pair --popup is refused outside the manager's coordinator pane, in Claude Code too.
func TestServePairPopupRefused(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("TMUX_PANE", "")
	if out, _, err := execute(t, "", "serve", "pair", "--popup"); err == nil || !strings.Contains(err.Error(), "runs only in the manager's coordinator pane") || out != "" {
		t.Errorf("--popup outside the manager: %q %v, want refused", out, err)
	}
}

// The prompt is given back unless the popup showed a code: tmux refusing it, no ack (tmux answers success on a client
// showing a popup already), or an ack of no code; a popup that never says keeps it. One popup per prompt once a code showed.
func TestServePairPopupAck(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	base, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	old, closed := filepath.Join(base, "pair-1"), filepath.Join(base, "pair-2.closed")
	fresh, foreign := filepath.Join(base, "pair-3"), filepath.Join(base, "pair-notes")
	for _, path := range []string{old, closed, fresh, foreign} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	for _, path := range []string{old, closed, foreign} {
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
	}
	box, err := inbox.Open("/tmp/tmux-1/default", "$1")
	if err != nil {
		t.Fatal(err)
	}
	if err := box.Arrived("pair my phone", time.Now()); err != nil {
		t.Fatal(err)
	}
	origTmux, origSelf, origAck, origShow := pairTmux, pairSelf, pairAckWait, pairShowWait
	t.Cleanup(func() { pairTmux, pairSelf, pairAckWait, pairShowWait = origTmux, origSelf, origAck, origShow })
	pairAckWait, pairShowWait = 200*time.Millisecond, 200*time.Millisecond
	pairSelf = func(*tmux.Client, string) (inbox.Boss, error) { return inbox.Boss{Name: inbox.Manager, Box: box}, nil }
	var popup func(ack string) error // what the popup does with its ack file
	var argv []string
	pairTmux = func() *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "list-clients" {
				return tmux.FormatRow("/dev/ttys001", "manager", "100"), nil
			}
			argv = args
			for _, a := range args {
				if ack, ok := strings.CutPrefix(a, pairGuard+"="); ok {
					return "", popup(ack)
				}
			}
			return "", errors.New("no ack file passed")
		})
	}
	acks := func(what string) func(string) error {
		return func(ack string) error {
			f, err := openAck(ack)
			if err != nil {
				return err
			}
			if what == ackCoded || what == ackMac {
				return writeAck(f, what == ackCoded, nil)
			}
			return writeAck(f, false, errors.New(what))
		}
	}
	var late string
	for _, c := range []struct {
		name  string
		popup func(string) error
		want  string
	}{
		{"tmux refusing it", func(string) error {
			return &tmux.Error{Stderr: "can't find client: /dev/ttys001", Err: errors.New("exit status 1")}
		}, "can't find client"},
		{"no ack", func(ack string) error { late = ack; return nil }, "the popup didn't show"},
		{"a bad DEV_INBOX_COLLECT", func(ack string) error {
			t.Setenv(pairGuard, ack)
			t.Setenv("DEV_INBOX_COLLECT", "60")
			err := parseCollect()
			_ = os.Unsetenv("DEV_INBOX_COLLECT")
			_ = os.Unsetenv(pairGuard)
			if err == nil {
				return errors.New("a bad value passed")
			}
			return nil
		}, `the popup showed no code: DEV_INBOX_COLLECT="60"`},
		{"an ack of no code", acks("dev serve is not running: start it first"), "the popup showed no code: dev serve is not running"},
	} {
		popup = c.popup
		if out, _, err := execute(t, "", "serve", "pair", "--popup"); err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
			t.Errorf("%s: %q %v, want %q", c.name, out, err, c.want)
		}
	}
	for path, kept := range map[string]bool{old: false, closed: false, fresh: true, foreign: true} {
		if exists(path) != kept {
			t.Errorf("%s: kept %v, want %v", filepath.Base(path), !kept, kept)
		}
	}
	// A popup up only after --popup stopped waiting makes no code
	if _, err := openAck(late); err == nil || !strings.Contains(err.Error(), "the manager stopped waiting") {
		t.Errorf("late popup's ack: %v, want refused", err)
	}

	popup = acks(ackCoded)
	if out, _, err := execute(t, "", "serve", "pair", "--popup"); err != nil || out != "pair popup opened on /dev/ttys001: the code shows only there\n" {
		t.Errorf("popup showing a code: %q %v", out, err)
	}
	for _, want := range []string{"CLAUDECODE=", "DEV_CODEX_MANAGER=", "CODEX_THREAD_ID=", "CODEX_SANDBOX=", "ANTIGRAVITY_AGENT=", "XDG_STATE_HOME=" + state} {
		if !strings.Contains(strings.Join(argv, "\n"), "\n"+want+"\n") {
			t.Errorf("popup %q: want %s", argv, want)
		}
	}
	if _, _, err := execute(t, "", "serve", "pair", "--popup"); err == nil || !strings.Contains(err.Error(), "paired a phone already") {
		t.Errorf("second popup for one prompt: %v, want refused", err)
	}

	if err := box.Arrived("pair my other phone", time.Now()); err != nil {
		t.Fatal(err)
	}
	popup = acks(ackMac)
	if out, _, err := execute(t, "", "serve", "pair", "--popup"); err != nil || !strings.Contains(out, "a phone can't reach this dev serve") {
		t.Errorf("popup with a code for this Mac only: %q %v", out, err)
	}

	// Up but silent, or caught half-way through its ack: the prompt stays taken
	if err := box.Arrived("pair my tablet", time.Now()); err != nil {
		t.Fatal(err)
	}
	popup = func(ack string) error {
		f, err := openAck(ack)
		if err == nil {
			_, err = f.WriteString(ackCoded[:2])
		}
		return err
	}
	if out, _, err := execute(t, "", "serve", "pair", "--popup"); err != nil || !strings.Contains(out, "hasn't said yet whether it showed a code") {
		t.Errorf("silent popup: %q %v", out, err)
	}
	if _, _, err := execute(t, "", "serve", "pair", "--popup"); err == nil || !strings.Contains(err.Error(), "paired a phone already") {
		t.Errorf("popup after a silent one: %v, want refused", err)
	}
}
