//go:build integration

package selfreload

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

// canaryServer is a private tmux server with session canary running a pane that stands in for a canary
// process, whose claim of v it sets; it returns the client and the claim.
func canaryServer(t *testing.T, v string) (*tmux.Client, string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	conf := filepath.Join(t.TempDir(), "tmux.conf")
	if err := os.WriteFile(conf, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c := tmux.NewIsolated(fmt.Sprintf("dev-canary-%d", os.Getpid()), conf)
	t.Cleanup(func() { _, _ = c.Run("kill-server") })
	for _, s := range []string{"canary", "other"} {
		if _, err := c.Run("new-session", "-d", "-s", s, "sleep 600"); err != nil {
			t.Fatal(err)
		}
	}
	out, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget("canary"), "#{pane_pid}:#{pane_id}")
	if err != nil {
		t.Fatal(err)
	}
	claim := strings.TrimSpace(out)
	if _, err := c.Run("set-option", "-go", canaryOption(v), claim); err != nil {
		t.Fatal(err)
	}
	return c, claim
}

// TestCanaryTakeOverRealTmux: the canary's session is closed inside the window; another pane takes its claim
// over through tmux's compare (if-shell -F) and confirms it.
func TestCanaryTakeOverRealTmux(t *testing.T) {
	const v = "v9.9.9"
	c, claim := canaryServer(t, v)
	w := newWatcher(Options{Own: "v9.9.8", Tmux: c, Canary: true})
	w.getenv = func(k string) string { return map[string]string{envPane: "%99"}[k] }
	if w.mayGo(v) {
		t.Fatalf("may go while canary %s runs", claim)
	}
	if err := w.claim(v); err == nil {
		t.Fatal("claimed over a live canary")
	}
	if _, err := c.Run("kill-session", "-t", tmux.SessionTarget("canary")); err != nil {
		t.Fatal(err)
	}
	cl, _ := parseClaim(claim)
	pid := cl.pid
	for deadline := time.Now().Add(5 * time.Second); alive(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still runs after its session was killed", pid)
		}
	}
	if !w.mayGo(v) {
		t.Fatal("held by a dead canary")
	}
	if err := w.claim(v); err != nil {
		t.Fatal(err)
	}
	mine := fmt.Sprintf("%d:%%99", w.pid) + takeOverMark
	if got, _ := w.option(canaryOption(v)); got != mine {
		t.Fatalf("claim %q, want %q", got, mine)
	}
}

// TestWaitCanaryRealTmux: closing the canary's session waits for its ok; another session's close doesn't.
func TestWaitCanaryRealTmux(t *testing.T) {
	const v = "v9.9.9"
	c, _ := canaryServer(t, v)
	var said []string
	start := time.Now()
	if err := WaitCanary(c, "other", func(s string) { said = append(said, s) }); err != nil || len(said) != 0 {
		t.Fatalf("other session: %v, said %q, want no wait", err, said)
	}
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_, _ = c.Run("set-option", "-gu", canaryOption(v))
	}()
	if err := WaitCanary(c, "canary", func(s string) { said = append(said, s) }); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); len(said) != 1 || took < time.Second || took > 10*time.Second {
		t.Fatalf("said %q after %v, want one waiting line and the wait for the unset", said, took)
	}
}
