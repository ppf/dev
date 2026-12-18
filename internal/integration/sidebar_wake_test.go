//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
)

// A sidebar no client views sleeps, armed for the wake hook: the hook signals only the marked panes of the session or
// window a client is shown, the sidebar is current at once, and with the hook gone its slow poll still catches up.
func TestSidebarSleepsAndWakes(t *testing.T) {
	d := newDevServer(t, "")
	sidebars := map[string]string{}
	for _, s := range []string{"a", "b"} {
		d.T("new-session", "-d", "-s", s, "-x", "120", "-y", "30")
		// A fixed size: an attach or switch resizing the window would send its own SIGWINCH
		d.T("set-option", "-t", "="+s+":", "window-size", "manual")
		from := d.T("display", "-t", "="+s+":", "-p", "#{pane_id}")
		if out, err := runScript(d.scriptEnv("TMUX_PANE="+from), devBin, "sidebar", "ensure", s); err != nil {
			t.Fatalf("dev sidebar ensure %s: %v\n%s", s, err, out)
		}
		sidebars[s] = d.T("show-option", "-qv", "-t", "="+s+":", "@sidebar_pane")
	}
	client := d.T("list-clients", "-F", "#{client_tty}")
	hooks := func() string { return d.T("show-hooks", "-g") }
	waitFor(t, "b's sleeping sidebar armed", func() bool {
		return d.T("show-option", "-pqv", "-t", sidebars["b"], "@dev_wake") == "1" &&
			strings.Count(hooks(), "[83] run-shell") == 3
	})

	// The hook's signal: only the marked panes of the session or window shown
	dir := t.TempDir()
	trap := func(name string) string {
		return `exec sh -c 'trap "echo woke >> ` + filepath.Join(dir, name) + `" WINCH; while :; do sleep 0.05; done'`
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	for _, s := range []string{"trap", "other"} {
		d.T("new-session", "-d", "-s", s, "-x", "80", "-y", "20", trap(s+"-marked"))
		d.T("set-option", "-t", "="+s+":", "window-size", "manual")
		d.T("set-option", "-p", "-t", "="+s+":", "@dev_wake", "1")
	}
	d.T("split-window", "-t", "=trap:", trap("unmarked"))
	d.T("new-window", "-d", "-t", "=trap:", "sleep 600")
	time.Sleep(300 * time.Millisecond)
	for _, f := range []string{"trap-marked", "other-marked", "unmarked"} {
		os.Remove(filepath.Join(dir, f))
	}
	d.T("switch-client", "-c", client, "-t", "=trap:")
	waitFor(t, "a session switch signals the marked pane", func() bool { return read("trap-marked") != "" })
	os.Remove(filepath.Join(dir, "trap-marked"))
	d.T("select-window", "-t", "=trap:2")
	d.T("select-window", "-t", "=trap:1")
	waitFor(t, "a window switch signals the marked pane", func() bool { return read("trap-marked") != "" })
	check(t, "the unmarked pane got no signal", read("unmarked"), "")
	check(t, "another session's marked pane got no signal", read("other-marked"), "")

	shows := func(name string) bool { return strings.Contains(d.T("capture-pane", "-p", "-t", sidebars["b"]), name) }
	within := func(limit time.Duration, name string) time.Duration {
		start := time.Now()
		for time.Since(start) < limit {
			if shows(name) {
				return time.Since(start)
			}
			time.Sleep(20 * time.Millisecond)
		}
		return -1
	}
	// Woken: b is current well inside one sleeping poll, which only the hook can do. Right after a poll of b showed
	// sync1, so its next poll is a SleepInterval away
	d.T("new-session", "-d", "-s", "sync1")
	if within(sidebar.SleepInterval+time.Second, "sync1") < 0 {
		t.Fatal("❌ hidden b never showed sync1")
	}
	d.T("new-session", "-d", "-s", "fresh1")
	d.T("switch-client", "-c", client, "-t", "=b:")
	if took := within(sidebar.SleepInterval/2, "fresh1"); took < 0 {
		t.Errorf("❌ b's sidebar didn't show fresh1 within %s of the switch", sidebar.SleepInterval/2)
	} else {
		t.Logf("✅ woken sidebar current after %s", took)
	}

	// Hook gone (a tmux.conf reload drops it): b sleeps, and its slow poll still catches up
	d.T("switch-client", "-c", client, "-t", "=a:")
	time.Sleep(time.Second) // b falls asleep and arms again
	for _, h := range []string{"client-session-changed", "client-attached", "session-window-changed"} {
		d.T("set-hook", "-gu", h+"[83]")
	}
	// Asleep: a new session shows up to a SleepInterval late, an awake sidebar's within its 120 ms poll; of three, one
	// lags past 300 ms unless the poll phase was against all three
	var lags []time.Duration
	for _, s := range []string{"late1", "late2", "late3"} {
		d.T("new-session", "-d", "-s", s)
		lags = append(lags, within(sidebar.SleepInterval+time.Second, s))
	}
	if slices.Min(lags) < 0 {
		t.Errorf("❌ hidden sidebar lags %v: one never showed", lags)
	} else if slices.Max(lags) < 300*time.Millisecond {
		t.Errorf("❌ hidden sidebar lags %v: not asleep", lags)
	} else {
		t.Logf("✅ hidden sidebar lags %v", lags)
	}
	d.T("new-session", "-d", "-s", "fresh2")
	d.T("switch-client", "-c", client, "-t", "=b:")
	if took := within(sidebar.SleepInterval+time.Second, "fresh2"); took < 0 {
		t.Errorf("❌ b's sidebar didn't show fresh2 by its slow poll")
	} else {
		t.Logf("✅ slow poll caught up after %s", took)
	}
}
