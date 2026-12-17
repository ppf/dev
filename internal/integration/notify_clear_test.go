//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// dev channels poll takes an answered card's, a decided approval's and a closed session's notification away on a real
// tmux server; the open ones stay.
func TestNotificationsCleared(t *testing.T) {
	r := newCardRig(t, "")
	shown, removed := filepath.Join(r.tmp, "shown"), filepath.Join(r.tmp, "removed")
	// Notification Centre: sent ones become rows, -remove is only logged
	writeFile(t, filepath.Join(r.bin, "terminal-notifier"), `#!/bin/sh
case $1 in
-list) [ "$2" = ALL ] && exec cat '`+shown+`'
	exec awk -F '\t' -v g="$2" '$1 == g' '`+shown+`' ;;
-remove) echo "$2" >> '`+removed+`'; exit ;;
esac
printf '%s\tx\t%s\tx\t%s\n' "$8" "$4" "$(date -u '+%Y-%m-%d %H:%M:%S +0000')" >> '`+shown+`'
`)
	pid := r.s.T("display", "-p", "#{pid}")
	rows := func(n int) {
		t.Helper()
		waitFor(t, "notifications shown", func() bool { return len(sortedLines(shown)) == n })
	}
	poll := func(want ...string) {
		t.Helper()
		// No channels are set up here: only the clearing matters
		_, _, _ = r.dev("", "", "channels", "poll")
		got := sortedLines(removed)
		for i := range want {
			want[i] += "\n"
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("❌ removed %q, want %q", got, want)
		}
	}

	r.must("manager", "todo", "ask", "Merge?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	r.must("manager", "todo", "ask", "Release?", "--option", "Yes (Recommended)", "--option", "No", "--details", "x")
	const permission = `{"hook_event_name":"Notification","notification_type":"permission_prompt","title":"Permission","message":"Bash"}`
	panes := map[string]string{}
	for _, name := range []string{"decided", "waits", "closed"} {
		panes[name] = r.session(t, name, "", false)
		r.notifyRig.state(t, panes[name], "waiting", permission, "")
	}
	const failure = `{"hook_event_name":"StopFailure","error":"boom"}`
	for _, name := range []string{"failed", "resumed"} {
		panes[name] = r.session(t, name, "", false)
		r.notifyRig.state(t, panes[name], "idle", failure, "")
	}
	rows(7)
	poll()

	r.must("", "todo", "answer", "manager", "1", "Yes")
	r.notifyRig.state(t, panes["decided"], "working", promptSubmit, "")
	r.notifyRig.state(t, panes["resumed"], "working", promptSubmit, "")
	r.notifyRig.state(t, panes["resumed"], "idle", `{"hook_event_name":"Stop"}`, "")
	r.s.T("kill-session", "-t", "=closed:")
	poll("dev-"+pid+"-card-manager-1", "dev-"+pid+"-"+panes["decided"], "dev-"+pid+"-"+panes["closed"], "dev-"+pid+"-"+panes["resumed"])
}

// The dev these tests build takes no notifier outside a temporary directory, as the user's is.
func TestBuiltDevNotifier(t *testing.T) {
	r := newNotifyRig(t, newServer(t, ""))
	pane := r.session(t, "app", "", false)
	bin := t.TempDir()
	linkTmux(t, bin)
	if err := os.Symlink("/bin/sh", filepath.Join(bin, "terminal-notifier")); err != nil {
		t.Fatal(err)
	}
	out := r.state(t, pane, "idle", `{"hook_event_name":"StopFailure","error":"boom"}`, bin)
	if !strings.Contains(out, "terminal-notifier not in PATH") {
		t.Errorf("❌ dev state = %q; want the notifier refused", out)
	}
}

func sortedLines(path string) []string {
	data, _ := os.ReadFile(path)
	return slices.Sorted(strings.Lines(string(data)))
}
