//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A sidebar no client views sleeps, armed for the wake hook: the hook signals only the marked panes of the session a
// client switches to, the sidebar is current at once, and with the hook gone its slow poll still catches up.
func TestSidebarSleepsAndWakes(t *testing.T) {
	d := newDevServer(t, "")
	sidebar := map[string]string{}
	for _, s := range []string{"a", "b"} {
		d.T("new-session", "-d", "-s", s, "-x", "120", "-y", "30")
		from := d.T("display", "-t", "="+s+":", "-p", "#{pane_id}")
		if out, err := runScript(d.scriptEnv("TMUX_PANE="+from), devBin, "sidebar", "ensure", s); err != nil {
			t.Fatalf("dev sidebar ensure %s: %v\n%s", s, err, out)
		}
		sidebar[s] = d.T("show-option", "-qv", "-t", "="+s+":", "@sidebar_pane")
	}
	client := d.T("list-clients", "-F", "#{client_tty}")
	hooks := func() string { return d.T("show-hooks", "-g") }
	waitFor(t, "b's sleeping sidebar armed", func() bool {
		return d.T("show-option", "-pqv", "-t", sidebar["b"], "@dev_wake") == "1" &&
			strings.Count(hooks(), "[83] run-shell") == 3
	})

	// The hook's signal: only the marked pane of the session switched to; a fixed size, so no resize sends one
	dir := t.TempDir()
	trap := func(name string) string {
		return `sh -c 'trap "echo woke >> ` + filepath.Join(dir, name) + `" WINCH; while :; do sleep 0.05; done'`
	}
	d.T("new-session", "-d", "-s", "trap", "-x", "80", "-y", "20", trap("marked"))
	d.T("set-option", "-t", "=trap:", "window-size", "manual")
	d.T("split-window", "-t", "=trap:", trap("unmarked"))
	d.T("set-option", "-p", "-t", "=trap:.1", "@dev_wake", "1")
	time.Sleep(300 * time.Millisecond)
	for _, f := range []string{"marked", "unmarked"} {
		os.Remove(filepath.Join(dir, f))
	}
	d.T("switch-client", "-c", client, "-t", "=trap:")
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	waitFor(t, "the hook signals the marked pane", func() bool { return read("marked") != "" })
	check(t, "the unmarked pane got no signal", read("unmarked"), "")

	shows := func(s, name string) func() bool {
		return func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", sidebar[s]), name) }
	}
	d.T("new-session", "-d", "-s", "fresh1")
	d.T("switch-client", "-c", client, "-t", "=b:")
	start := time.Now()
	waitFor(t, "b's sidebar shows fresh1 once woken", shows("b", "fresh1"))
	t.Logf("woken sidebar current after %s", time.Since(start))

	// Hook gone (a tmux.conf reload drops it): the slow poll still catches up
	d.T("switch-client", "-c", client, "-t", "=a:")
	time.Sleep(time.Second) // b falls asleep and arms again
	for _, h := range []string{"client-session-changed", "client-attached", "session-window-changed"} {
		d.T("set-hook", "-gu", h+"[83]")
	}
	d.T("new-session", "-d", "-s", "fresh2")
	d.T("switch-client", "-c", client, "-t", "=b:")
	waitFor(t, "b's sidebar shows fresh2 by its slow poll", shows("b", "fresh2"))
}
