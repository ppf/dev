//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// dev agent close, run in a coordinator's pane, refuses a worker that isn't its own, is busy or awaiting
// a decision (until its screen shows the dialog gone), or whose worktree has uncommitted or unmerged work,
// leaving it untouched. A finished worker is closed: its untracked files land in
// $XDG_STATE_HOME/dev/results/<session>/, the attached client moves to the coordinator, and the session,
// worktree and branch are gone, and so is the session from the next tmux-resurrect snapshot.
func TestAgentClose(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	root := newRepo(t, "", "")
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	coord := d.T("display", "-t", "=coord:", "-p", "#{pane_id}")
	coordID := d.T("display", "-t", "=coord:", "-p", "#{session_id}")
	devCmd := func(pane, stdin string, argv ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = d.scriptEnv(append([]string{"TMUX_PANE=" + pane}, gitEnv...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// worker opens session name in its own worktree (root for "main"), started by the coordinator if mine,
	// with hook state from event unless state is ""
	worker := func(name string, mine bool, state, event string) string {
		t.Helper()
		wt := root
		if name != "main" {
			wt = filepath.Join(root, ".claude", "worktrees", name)
			git(t, root, "worktree", "add", "-q", "-b", name, wt, "origin/main")
		}
		d.T("new-session", "-d", "-s", name, "-c", wt, "sleep 600")
		if mine {
			d.T("set-option", "-t", "="+name+":", "@dev_started_by", coordID)
		}
		pane := d.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		if state == "" {
			return wt
		}
		if out, err := devCmd(pane, event, "state", state); err != nil {
			t.Fatalf("❌ dev state %s: %v\n%s", state, err, out)
		}
		return wt
	}
	idle := `{"hook_event_name":"Stop"}`
	if out, err := devCmd(coord, idle, "state", "idle"); err != nil {
		t.Fatalf("❌ dev state idle: %v\n%s", err, out)
	}
	d.T("new-session", "-d", "-s", "rival", "sleep 600")
	worker("other", false, "idle", idle)
	d.T("set-option", "-t", "=other:", "@dev_started_by", d.T("display", "-t", "=rival:", "-p", "#{session_id}"))
	writeFile(t, filepath.Join(worker("dirty", true, "idle", idle), ".gitignore"), "changed")
	ahead := worker("ahead", true, "idle", idle)
	writeFile(t, filepath.Join(ahead, "f.txt"), "f")
	git(t, ahead, "add", "f.txt")
	git(t, ahead, "commit", "-qm", "f")
	worker("busy", true, "working", `{"hook_event_name":"UserPromptSubmit"}`)
	worker("deciding", true, "waiting", `{"hook_event_name":"Notification","notification_type":"permission_prompt"}`)
	worker("main", true, "idle", idle)
	// A shell of the user's own in the worktree
	d.T("new-session", "-d", "-s", "shell", "-c", worker("shared", true, "idle", idle), "sleep 600")
	// Its agent pane runs claude, but no hook registered it: dev agent finds no agent
	worker("nostate", true, "", "")
	// Their agents exited before any hook ran (agy's "No, exit"), their panes back at the shell
	exitedIn := func(session, dir string) {
		t.Helper()
		d.T("new-session", "-d", "-s", session, "-c", dir, "/bin/bash --norc")
		d.T("set-option", "-t", "="+session+":", "default-shell", "/bin/bash", ";", "set-option", "-t", "="+session+":", "@project", "exited",
			";", "set-option", "-t", "="+session+":", "@dev_started_by", coordID)
	}
	exited := func(name string) string {
		t.Helper()
		wt := filepath.Join(root, ".claude", "worktrees", name)
		git(t, root, "worktree", "add", "-q", "-b", name, wt, "origin/main")
		exitedIn("exited-"+name, wt)
		return wt
	}
	writeFile(t, filepath.Join(exited("changed"), ".gitignore"), "changed")
	exitedAhead := exited("unmerged")
	writeFile(t, filepath.Join(exitedAhead, "e.txt"), "e")
	git(t, exitedAhead, "add", "e.txt")
	git(t, exitedAhead, "commit", "-qm", "e")
	drifted := exited("user")
	d.T("set-option", "-u", "-t", "=exited-user:", "@dev_started_by")
	exitedDone := exited("over")
	// Its user went with the shell into another worktree, clean and delivered
	d.T("send-keys", "-t", "=exited-over:", "cd "+drifted, "Enter")
	waitFor(t, "exited-over's shell moved", func() bool { return d.T("display", "-t", "=exited-over:", "-p", "#{pane_current_path}") == drifted })
	// Restored there
	exitedIn("exited-moved", drifted)
	// Its agent suspended (Ctrl-Z), not exited
	exited("stopped")
	d.T("send-keys", "-t", "=exited-stopped:", "sh -c 'kill -STOP $$'", "Enter")
	exitedAt := time.Now()
	// A Codex pane without its hooks: dev agent finds it, but can't tell whether it works
	worker("codex", true, "", "")
	d.T("respawn-pane", "-k", "-t", "=codex:", sleeper(t, "codex"), "600")
	waitFor(t, "codex running", func() bool { return d.T("display", "-t", "=codex:", "-p", "#{pane_current_command}") == "codex" })

	// control's exitedAfter: until then it may be a start
	time.Sleep(time.Until(exitedAt.Add(16 * time.Second)))
	for name, want := range map[string]string{
		"other":    `other was started by "rival", not by this session (coord)`,
		"dirty":    "has uncommitted changes to tracked files",
		"ahead":    "has commits that aren't in origin/main",
		"busy":     "busy is working",
		"deciding": "waiting for a decision (permission_prompt)",
		"coord":    "coord is this agent's own pane",
		"main":     "main isn't in a .claude/worktrees worktree",
		"shared":   "another session has a pane in",
		"nostate":  `session "nostate" has no agent pane`,
		"codex":    "codex has no hook state",

		"exited-changed":  "has uncommitted changes to tracked files",
		"exited-unmerged": "has commits that aren't in origin/main",
		"exited-user":     `session "exited-user" has no agent pane`,
		"exited-moved":    "its pane was started in " + drifted + ", not the session's own worktree",
		"exited-stopped":  "it may be suspended (Ctrl-Z)",
	} {
		out, err := devCmd(coord, "", "agent", "close", name)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("❌ close %s = %v, %q; want an error with %q", name, err, out, want)
		}
		if _, err := d.Try("has-session", "-t", "="+name+":"); err != nil {
			t.Errorf("❌ refused close of %s killed it", name)
		}
		if wt := filepath.Join(root, ".claude", "worktrees", strings.TrimPrefix(name, "exited-")); name != "coord" && name != "main" && name != "exited-moved" && !strings.Contains(git(t, root, "worktree", "list"), wt) {
			t.Errorf("❌ refused close of %s removed its worktree", name)
		}
	}

	if out, err := devCmd(coord, "", "agent", "close", "exited-over"); err != nil || !strings.Contains(out, "Closed exited-over, removed worktree "+exitedDone+" and branch over") {
		t.Errorf("❌ close exited = %v, %s", err, out)
	}
	if _, err := d.Try("has-session", "-t", "=exited-over:"); err == nil {
		t.Error("❌ session exited-over still there")
	}
	check(t, "the worktree its shell was in kept", boolStr(strings.Contains(git(t, root, "worktree", "list"), drifted)), "1")

	// Its dialog answered No: no hook, but Claude's input box is back in place of the dialog
	rule := strings.Repeat("─", 40)
	writeFile(t, d.T("display", "-t", "=deciding:", "-p", "#{pane_tty}"), "\x1b[2J\x1b[H"+rule+"\n❯ \n"+rule+"\n  ? for shortcuts\n")
	waitFor(t, "deciding's input box drawn", func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", "=deciding:"), "? for shortcuts") })
	// Recorded seconds ago, as Claude records a dialog seconds after drawing it
	since, _ := strconv.ParseInt(d.T("show-option", "-pqv", "-t", "=deciding:", "@agent_since"), 10, 64)
	d.T("set-option", "-p", "-t", "=deciding:", "@agent_since", strconv.FormatInt(since-3, 10))
	if out, err := devCmd(coord, "", "agent", "close", "deciding"); err != nil {
		t.Errorf("❌ close deciding after No: %v\n%s", err, out)
	}

	// PRs open or squash-merged: none of the worker's commits are in origin's main. origin's URL names a
	// GitHub repository, rewritten to the local one; gh answers with the PRs in <worktree name>.json when they
	// name the commit asked about, else fails as for an unpushed commit
	git(t, root, "config", "url."+filepath.Join(filepath.Dir(root), "origin.git")+".insteadOf", "git@github.com:me/repo.git")
	git(t, root, "remote", "set-url", "origin", "git@github.com:me/repo.git")
	prs := t.TempDir()
	writeStubs(t, filepath.Join(d.tmp, "stubs"), `f="`+prs+`/$(basename "$PWD").json"; grep -qs "$(echo "$4" | cut -d/ -f5)" "$f" && cat "$f" || { echo "No commit found" >&2; exit 1; }`, "gh")
	// pr gives worker name a commit and a PR at it: state open or closed, merged (squashed into main) into base
	pr := func(name, state string, merged bool, base string) (wt, head string) {
		t.Helper()
		wt = worker(name, true, "idle", idle)
		writeFile(t, filepath.Join(wt, name+".txt"), name)
		git(t, wt, "add", name+".txt")
		git(t, wt, "commit", "-qm", name)
		head = strings.TrimSpace(git(t, wt, "rev-parse", "HEAD"))
		mergedAt := "null"
		if merged {
			git(t, root, "merge", "-q", "--squash", name)
			git(t, root, "commit", "-qm", "squash "+name)
			git(t, root, "push", "-q", "origin", "main")
			mergedAt = `"2026-11-03T00:00:00Z"`
		}
		writeFile(t, filepath.Join(prs, name+".json"), fmt.Sprintf(`[{"number":1,"state":%q,"merged_at":%s,"head":{"sha":%q,"repo":{"full_name":"me/repo"}},"base":{"ref":%q,"repo":{"full_name":"me/repo"}}}]`, state, mergedAt, head, base))
		return wt, head
	}
	pr("squashed", "closed", true, "main")
	pr("open", "open", false, "main")
	for _, name := range []string{"squashed", "open"} {
		if out, err := devCmd(coord, "", "agent", "close", name); err != nil {
			t.Errorf("❌ close %s: %v\n%s", name, err, out)
		}
	}
	// The final note's review line, short (in the coordinator's inbox only) or long (in a file of inbox/notes), gives
	// the close's rounds and not_fixed; a note without the line, or quoting it, closes all the same with neither
	stop := func(last string) string {
		t.Helper()
		event, err := json.Marshal(map[string]string{"hook_event_name": "Stop", "last_assistant_message": last})
		if err != nil {
			t.Fatal(err)
		}
		return string(event)
	}
	// Only a boss has an inbox to keep its workers' notes
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	worker("noted", true, "idle", stop("PR 7 is open, CI green.\n\nreview: rounds=2 not_fixed=1"))
	worker("longnote", true, "idle", stop(strings.Repeat("Merged PR 9, tests green.\n", 100)+"review: rounds=3 not_fixed=0\n"))
	worker("unnoted", true, "idle", stop("PR 8 is open after 2 review rounds."))
	worker("quoting", true, "idle", stop("Done.\n> review: rounds=2 not_fixed=1\n"+strings.Repeat("The rules ask for that line.\n", 80)))
	for _, name := range []string{"noted", "longnote", "unnoted", "quoting"} {
		if out, err := devCmd(coord, "", "agent", "close", name); err != nil {
			t.Errorf("❌ close %s: %v\n%s", name, err, out)
		}
	}
	d.T("set-option", "-u", "-t", "=coord:", "@dev_herd")
	later, _ := pr("later", "open", false, "main")
	writeFile(t, filepath.Join(later, "more.txt"), "more")
	git(t, later, "add", "more.txt")
	git(t, later, "commit", "-qm", "more")
	pr("closed", "closed", false, "main")
	pr("elsewhere", "closed", true, "release")
	_, nopr := pr("nopr", "closed", true, "main")
	if err := os.Remove(filepath.Join(prs, "nopr.json")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"later":     "gh api --hostname github.com repos/me/repo/commits/" + strings.TrimSpace(git(t, later, "rev-parse", "HEAD")) + "/pulls: No commit found",
		"closed":    "PR #1 is closed",
		"elsewhere": "PR #1 was merged into release",
		"nopr":      "gh api --hostname github.com repos/me/repo/commits/" + nopr + "/pulls: No commit found",
	} {
		out, err := devCmd(coord, "", "agent", "close", name)
		if want = "has commits that aren't in origin/main, and no PR/MR open or merged at its HEAD: " + want; err == nil || !strings.Contains(out, want) {
			t.Errorf("❌ close %s = %v, %q; want an error with %q", name, err, out, want)
		}
		if _, err := d.Try("has-session", "-t", "="+name+":"); err != nil {
			t.Errorf("❌ refused close of %s killed it", name)
		}
	}

	// Pushed to origin's main, then the local origin/main rewound: stale until close fetches
	done := worker("done", true, "waiting", `{"hook_event_name":"Notification","notification_type":"idle_prompt"}`)
	writeFile(t, filepath.Join(done, "g.txt"), "g")
	git(t, done, "add", "g.txt")
	git(t, done, "commit", "-qm", "g")
	git(t, done, "push", "-q", "origin", "done:main")
	git(t, root, "update-ref", "refs/remotes/origin/main", "origin/main~1")
	writeFile(t, filepath.Join(done, "RESULT.md"), "# result")
	writeFile(t, filepath.Join(done, "notes", "a.txt"), "a")
	actSwitch(d, "done")
	save := filepath.Join(bashHome, ".tmux/plugins/tmux-resurrect/scripts/save.sh")
	requireFiles(t, save)
	// Through dev's lock: a plain save.sh in the second of the earlier closes' snapshots would delete last
	d.T("run-shell", devBin+" resurrect snapshot")
	check(t, "saved before the close", boolStr(slices.Contains(strings.Fields(d.saved()), "done")), "1")

	out, err := devCmd(coord, "", "agent", "close", "done", "--json")
	if err != nil {
		t.Fatalf("❌ close done: %v\n%s", err, out)
	}
	var got struct {
		Session, Worktree, Branch, Results string
		Files                              []string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("❌ %v: %s", err, out)
	}
	results := filepath.Join(d.tmp, "state", "dev", "results", "done")
	check(t, "--json", strings.Join([]string{got.Session, got.Worktree, got.Branch, got.Results, strings.Join(got.Files, ",")}, " "),
		strings.Join([]string{"done", done, "done", results, "RESULT.md,notes/a.txt"}, " "))
	for name, want := range map[string]string{"RESULT.md": "# result", "notes/a.txt": "a"} {
		if b, err := os.ReadFile(filepath.Join(results, name)); err != nil || string(b) != want {
			t.Errorf("❌ archived %s = %q, %v; want %q", name, b, err, want)
		}
	}
	if _, err := d.Try("has-session", "-t", "=done:"); err == nil {
		t.Error("❌ session done still there")
	}
	check(t, "client moved to the coordinator", actClientSession(d), "coord")
	// Longer than actWait's 15 s: save.sh runs a ps per pane, up to 0.9 s each under load, for some 25 panes here
	// coord in it: a snapshot was read, not an error
	savedWithoutDone := func() bool {
		saved := strings.Fields(d.saved())
		return slices.Contains(saved, "coord") && !slices.Contains(saved, "done")
	}
	for deadline := time.Now().Add(2 * time.Minute); !savedWithoutDone() && time.Now().Before(deadline); {
		time.Sleep(time.Second)
	}
	check(t, "saved without done", boolStr(savedWithoutDone()), "1")
	check(t, "worktree removed", boolStr(strings.Contains(git(t, root, "worktree", "list"), done)), "0")
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/done"); err == nil {
		t.Error("❌ branch done still there")
	}
	record, err := os.ReadFile(filepath.Join(d.tmp, "state/dev/archive/done/session.json"))
	if err != nil || !strings.Contains(string(record), `"worktree_removed": true`) || !strings.Contains(string(record), "untracked files copied to "+results) {
		t.Errorf("❌ archive record: %v %s", err, record)
	}

	// A second close of that name keeps the first one's results; text output, no client attached
	again := worker("done", true, "idle", idle)
	writeFile(t, filepath.Join(again, "RESULT.md"), "# again")
	out, err = devCmd(coord, "", "agent", "close", "done")
	if err != nil {
		t.Fatalf("❌ close done again: %v\n%s", err, out)
	}
	check(t, "text output", out, "Saved done's untracked files to "+results+".2: RESULT.md\n"+
		"Closed done, removed worktree "+again+" and branch done\n")
	if b, err := os.ReadFile(filepath.Join(results, "RESULT.md")); err != nil || string(b) != "# result" {
		t.Errorf("❌ first results = %q, %v; want them kept", b, err)
	}

	// A worker nobody started (plain terminal, desktop) closes from any coordinator, or from a plain terminal
	for _, tt := range []struct{ name, from string }{{"unowned-coord", coord}, {"unowned-plain", ""}} {
		wt := worker(tt.name, false, "idle", idle)
		if out, err := devCmd(tt.from, "", "agent", "close", tt.name); err != nil {
			t.Errorf("❌ close %s: %v\n%s", tt.name, err, out)
		}
		if _, err := d.Try("has-session", "-t", "="+tt.name+":"); err == nil {
			t.Errorf("❌ unowned session %s still there", tt.name)
		}
		check(t, tt.name+" worktree removed", boolStr(strings.Contains(git(t, root, "worktree", "list"), wt)), "0")
	}
	// So does one whose starter is closed: a session's id no session has, or a boss dev closed
	d.T("new-session", "-d", "-s", "manager", "sleep 600")
	d.T("set-option", "-t", "=manager:", "@dev_herd", "1")
	worker("orphan-id", false, "idle", idle)
	d.T("set-option", "-t", "=orphan-id:", "@dev_started_by", "$999")
	worker("orphan-boss", false, "idle", idle)
	d.T("new-session", "-d", "-s", "boss-gone", "sleep 600")
	d.T("set-option", "-t", "=boss-gone:", "@dev_herd", "1", ";", "set-option", "-t", "=boss-gone:", "@project", "gone",
		";", "set-option", "-t", "=boss-gone:", "@dev_started_by", "manager", ";", "set-option", "-t", "=orphan-boss:", "@dev_started_by", "boss-gone")
	if out, err := devCmd(d.T("display", "-t", "=boss-gone:", "-p", "#{pane_id}"), idle, "state", "idle"); err != nil {
		t.Fatalf("❌ dev state idle: %v\n%s", err, out)
	}
	if out, err := devCmd(coord, "", "agent", "close", "orphan-boss"); err == nil || !strings.Contains(out, `was started by "boss-gone"`) {
		t.Errorf("❌ close of a live boss's worker = %v, %q; want it refused", err, out)
	}
	// As dev boss writes it
	start := d.bossStart("boss-gone")
	if err := os.MkdirAll(filepath.Dir(start), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, start, time.Now().Format(time.RFC3339Nano))
	// Untagged for the close: the manager closes no boss with workers left, the sidebar's × does
	d.T("set-option", "-u", "-t", "=orphan-boss:", "@dev_started_by")
	manager := d.T("display", "-t", "=manager:", "-p", "#{pane_id}")
	d.drawBox("boss-gone", "")
	if out, err := devCmd(manager, "", "agent", "close", "boss-gone", "--json"); err != nil || strings.Contains(out, "open_threads") {
		t.Fatalf("❌ close boss-gone = %v, %s; want it closed, no open_threads", err, out)
	}
	// --json names the threads a closed boss leaves open
	d.T("new-session", "-d", "-s", "boss-talks", "sleep 600")
	d.T("set-option", "-t", "=boss-talks:", "@dev_herd", "1", ";", "set-option", "-t", "=boss-talks:", "@dev_started_by", "manager")
	talks := d.T("display", "-t", "=boss-talks:", "-p", "#{pane_id}")
	if out, err := devCmd(talks, idle, "state", "idle"); err != nil {
		t.Fatalf("❌ dev state idle: %v\n%s", err, out)
	}
	if out, err := devCmd(manager, idle, "state", "idle"); err != nil {
		t.Fatalf("❌ dev state idle: %v\n%s", err, out)
	}
	if out, err := devCmd(talks, "", "agent", "message", "manager", "Which release?"); err != nil {
		t.Fatalf("❌ message: %v\n%s", err, out)
	}
	d.drawBox("boss-talks", "")
	var left struct {
		OpenThreads []string `json:"open_threads"`
	}
	if out, err := devCmd(manager, "", "agent", "close", "boss-talks", "--json"); err != nil {
		t.Errorf("❌ close boss-talks: %v\n%s", err, out)
	} else if err := json.Unmarshal([]byte(out), &left); err != nil {
		t.Errorf("❌ %v: %s", err, out)
	}
	check(t, "open_threads", strings.Join(left.OpenThreads, "\n"), "m1 with manager, waits on manager: Which release?")
	d.T("set-option", "-t", "=orphan-boss:", "@dev_started_by", "boss-gone")
	// Its boss starts again while the close fetches: refused
	pack := filepath.Join(t.TempDir(), "upload-pack")
	writeFile(t, pack, "#!/bin/sh\ntmux new-session -d -s boss-gone 'sleep 600' >&2\nexec git-upload-pack \"$@\"\n")
	if err := os.Chmod(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, root, "config", "remote.origin.uploadpack", pack)
	if out, err := devCmd(coord, "", "agent", "close", "orphan-boss"); err == nil || !strings.Contains(out, "started by boss-gone, which runs") {
		t.Errorf("❌ close with its boss back = %v, %q; want it refused", err, out)
	}
	git(t, root, "config", "--unset", "remote.origin.uploadpack")
	d.T("kill-session", "-t", "=boss-gone:")
	for _, tt := range []struct{ name, from string }{{"orphan-id", coord}, {"orphan-boss", ""}} {
		if out, err := devCmd(tt.from, "", "agent", "close", tt.name); err != nil {
			t.Errorf("❌ close %s: %v\n%s", tt.name, err, out)
		}
	}
	worker("missing-boss", false, "idle", idle)
	d.T("set-option", "-t", "=missing-boss:", "@dev_started_by", "boss-never-closed")
	if out, err := devCmd(coord, "", "agent", "close", "missing-boss"); err == nil || !strings.Contains(out, "no record of when it last started") {
		t.Errorf("❌ close of a missing boss's worker = %v, %q; want it refused", err, out)
	}
	// Its delivered checks still apply, and a started worker or a boss isn't closable from a plain terminal
	writeFile(t, filepath.Join(worker("unowned-dirty", false, "idle", idle), ".gitignore"), "changed")
	worker("unowned-boss", false, "idle", idle)
	d.T("set-option", "-t", "=unowned-boss:", "@dev_herd", "1")
	worker("other-plain", true, "idle", idle)
	for _, tt := range []struct{ name, from, want string }{
		{"unowned-dirty", "", "has uncommitted changes to tracked files"},
		{"other-plain", "", "run it inside tmux"},
		{"unowned-boss", "", "run it inside tmux"},
	} {
		if out, err := devCmd(tt.from, "", "agent", "close", tt.name); err == nil || !strings.Contains(out, tt.want) {
			t.Errorf("❌ close %s = %v, %q; want an error with %q", tt.name, err, out, tt.want)
		}
		if _, err := d.Try("has-session", "-t", "="+tt.name+":"); err != nil {
			t.Errorf("❌ refused close of %s killed it", tt.name)
		}
	}
	// From a shell inside the worker's own session: refused, the session survives
	worker("selfclose", false, "idle", idle)
	shell := d.T("new-window", "-d", "-P", "-F", "#{pane_id}", "-t", "=selfclose:", "sleep 600")
	if out, err := devCmd(shell, "", "agent", "close", "selfclose"); err == nil || !strings.Contains(out, "is this session") {
		t.Errorf("❌ close of own session = %v, %q; want it refused", err, out)
	}
	worker("unowned-boss-flag", false, "idle", idle)
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	if out, err := devCmd("", "", "agent", "close", "unowned-boss-flag", "--boss", "coord"); err != nil {
		t.Errorf("❌ close unowned --boss coord: %v\n%s", err, out)
	}
	d.T("set-option", "-t", "=coord:", "-u", "@dev_herd")

	// Outside tmux, --boss names the coordinator, once it's a boss session; a worker it started is only its own
	worker("remote", true, "idle", idle)
	d.T("set-option", "-t", "=remote:", "@dev_started_outside", "1")
	if out, err := devCmd(coord, "", "agent", "close", "remote"); err == nil || !strings.Contains(out, "leave it to that coordinator") {
		t.Errorf("❌ close of a --boss worker without --boss = %v, %q; want it refused", err, out)
	}
	if out, err := devCmd("", "", "agent", "close", "remote", "--boss", "coord"); err == nil || !strings.Contains(out, "coord is not a boss session") {
		t.Errorf("❌ close --boss of a plain session = %v, %q; want it refused", err, out)
	}
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	if out, err := devCmd("", "", "agent", "close", "remote", "--boss", "coord"); err != nil {
		t.Errorf("❌ close --boss coord: %v\n%s", err, out)
	}
	if _, err := d.Try("has-session", "-t", "=remote:"); err == nil {
		t.Error("❌ session remote still there")
	}

	// A RESULT.md git ignores isn't archived: refused until results/<session>/ holds the same text
	writeFile(t, filepath.Join(root, ".git", "info", "exclude"), "RESULT.md\n")
	lost := worker("lost", true, "idle", idle)
	writeFile(t, filepath.Join(lost, "RESULT.md"), "# lost")
	lostDir := filepath.Join(d.tmp, "state", "dev", "results", "lost")
	out, err = devCmd(coord, "", "agent", "close", "lost")
	if err == nil || !strings.Contains(out, "holds a RESULT.md that git ignores and "+lostDir+" lacks: save it there first") {
		t.Errorf("❌ close with an unsaved ignored RESULT.md = %v, %q; want it refused", err, out)
	}
	if _, err := d.Try("has-session", "-t", "=lost:"); err != nil {
		t.Error("❌ refused close of lost killed it")
	}
	writeFile(t, filepath.Join(lostDir, "RESULT.md"), "# older")
	if out, err := devCmd(coord, "", "agent", "close", "lost"); err == nil || !strings.Contains(out, "lacks: save it there first") {
		t.Errorf("❌ close with a different saved RESULT.md = %v, %q; want it refused", err, out)
	}
	writeFile(t, filepath.Join(lostDir, "RESULT.md"), "# lost")
	if out, err := devCmd(coord, "", "agent", "close", "lost"); err != nil {
		t.Errorf("❌ close with RESULT.md saved: %v\n%s", err, out)
	}

	// A committed RESULT.md is in git: no refusal
	kept := worker("kept", true, "idle", idle)
	writeFile(t, filepath.Join(kept, "RESULT.md"), "# kept")
	git(t, kept, "add", "-f", "RESULT.md")
	git(t, kept, "commit", "-qm", "result")
	git(t, kept, "push", "-q", "origin", "kept:main")
	if out, err := devCmd(coord, "", "agent", "close", "kept"); err != nil {
		t.Errorf("❌ close with a committed RESULT.md: %v\n%s", err, out)
	}
	// --local: origin unreachable, so no fetch and no PR lookup; commits on no remote branch are refused unless --force
	good := t.TempDir()
	git(t, root, "remote", "set-url", "origin", filepath.Join(good, "gone.git"))
	unsent := worker("unsent", true, "idle", idle)
	writeFile(t, filepath.Join(unsent, "l.txt"), "l")
	git(t, unsent, "add", "l.txt")
	git(t, unsent, "commit", "-qm", "l")
	if out, err := devCmd(coord, "", "agent", "close", "unsent"); err == nil || !strings.Contains(out, "can't check unsent's commits") {
		t.Errorf("❌ close with origin unreachable = %v, %q; want it refused at the fetch", err, out)
	}
	// Without origin/HEAD the default branch can't be told: refused, nothing killed
	git(t, root, "remote", "set-head", "origin", "-d")
	if out, err := devCmd(coord, "", "agent", "close", "unsent", "--local", "--force"); err == nil || !strings.Contains(out, "no origin/HEAD") {
		t.Errorf("❌ close --local without origin/HEAD = %v, %q; want it refused", err, out)
	}
	if _, err := d.Try("has-session", "-t", "=unsent:"); err != nil {
		t.Error("❌ close --local without origin/HEAD killed unsent")
	}
	git(t, root, "remote", "set-head", "origin", "main")
	if out, err := devCmd(coord, "", "agent", "close", "unsent", "--force"); err == nil || !strings.Contains(out, "--force goes with --local") {
		t.Errorf("❌ close --force alone = %v, %q; want it refused", err, out)
	}
	if out, err := devCmd(coord, "", "agent", "close", "unsent", "--local"); err == nil || !strings.Contains(out, "1 commit(s) on no remote branch") {
		t.Errorf("❌ close --local of unpushed = %v, %q; want it refused", err, out)
	}
	if _, err := d.Try("has-session", "-t", "=unsent:"); err != nil {
		t.Error("❌ refused --local close killed unsent")
	}
	if out, err := devCmd(coord, "", "agent", "close", "unsent", "--local", "--force"); err != nil || !strings.Contains(out, "lost 1 commit(s) on no remote branch") || !strings.Contains(out, "Closed unsent") {
		t.Errorf("❌ close --local --force = %v, %q; want it closed with a warning", err, out)
	}
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/unsent"); err == nil {
		t.Error("❌ branch unsent still there")
	}
	log, err := os.ReadFile(filepath.Join(d.tmp, "state", "dev", "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(strings.Split(string(log), "\n"), func(l string) bool {
		return strings.Contains(l, `"session":"unsent"`) && strings.Contains(l, `"delivered":false`) && strings.Contains(l, `"lost":1`)
	}) {
		t.Errorf("❌ no log line of the --local close, delivered false and lost 1: %s", log)
	}
	for session, want := range map[string]string{"noted": `"rounds":2,"not_fixed":1`, "longnote": `"rounds":3,"not_fixed":0`, "unnoted": "", "quoting": "", "open": ""} {
		if !slices.ContainsFunc(strings.Split(string(log), "\n"), func(l string) bool {
			fields := strings.Contains(l, `"rounds"`) || strings.Contains(l, `"not_fixed"`)
			return strings.Contains(l, `"session":"`+session+`"`) && strings.Contains(l, `"event":"close"`) && fields == (want != "") && strings.Contains(l, want)
		}) {
			t.Errorf("❌ %s's close line: want %q: %s", session, want, log)
		}
	}
	// A close that found a PR logs its number; one that looked none up, or found the commits in main, logs no pr
	for session, pr := range map[string]bool{"open": true, "squashed": true, "exited-over": false, "unsent": false} {
		if !slices.ContainsFunc(strings.Split(string(log), "\n"), func(l string) bool {
			return strings.Contains(l, `"session":"`+session+`"`) && strings.Contains(l, `"event":"close"`) && strings.Contains(l, `"pr":1`) == pr && strings.Contains(l, `"pr"`) == pr
		}) {
			t.Errorf("❌ %s's close line: want pr %v: %s", session, pr, log)
		}
	}
	counted := worker("counted", true, "idle", idle)
	git(t, counted, "commit", "-q", "--allow-empty", "-m", "c")
	if out, err := devCmd(coord, "", "agent", "close", "counted", "--local", "--force", "--json"); err != nil || !strings.Contains(out, `"unpushed": 1`) {
		t.Errorf("❌ close --local --force --json = %v, %q; want unpushed 1", err, out)
	}
	// Its commits on a remote-tracking branch: closed without --force, origin still unreachable
	saved := worker("saved", true, "idle", idle)
	writeFile(t, filepath.Join(saved, "s.txt"), "s")
	git(t, saved, "add", "s.txt")
	git(t, saved, "commit", "-qm", "s")
	git(t, saved, "update-ref", "refs/remotes/origin/saved", "HEAD")
	if out, err := devCmd(coord, "", "agent", "close", "saved", "--local"); err != nil || strings.Contains(out, "lost") {
		t.Errorf("❌ close --local of pushed = %v, %q; want it closed", err, out)
	}
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/saved"); err == nil {
		t.Error("❌ branch saved still there")
	}
	git(t, root, "remote", "set-url", "origin", "git@github.com:me/repo.git")
	// A boss has no worktree
	if out, err := devCmd(coord, "", "agent", "close", "coord", "--local"); err == nil {
		t.Errorf("❌ close --local of own session = %q; want it refused", out)
	}
	// No origin remote: delivered once its commits are in the main checkout's branch, which is kept
	git(t, root, "remote", "remove", "origin")
	local := filepath.Join(root, ".claude", "worktrees", "local")
	git(t, root, "worktree", "add", "-q", "-b", "local", local, "main")
	writeFile(t, filepath.Join(local, "h.txt"), "h")
	git(t, local, "add", "h.txt")
	git(t, local, "commit", "-qm", "h")
	d.T("new-session", "-d", "-s", "local", "-c", local, "sleep 600")
	d.T("set-option", "-t", "=local:", "@dev_started_by", coordID)
	if out, err := devCmd(d.T("display", "-t", "=local:", "-p", "#{pane_id}"), idle, "state", "idle"); err != nil {
		t.Fatalf("❌ dev state idle: %v\n%s", err, out)
	}
	if out, err := devCmd(coord, "", "agent", "close", "local"); err == nil || !strings.Contains(out, "aren't in main") {
		t.Errorf("❌ close of unmerged local = %v, %q; want it refused", err, out)
	}
	git(t, root, "merge", "-q", "--ff-only", "local")
	if out, err := devCmd(coord, "", "agent", "close", "local"); err != nil {
		t.Errorf("❌ close merged local: %v\n%s", err, out)
	}
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/local"); err == nil {
		t.Error("❌ branch local still there")
	}
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/main"); err != nil {
		t.Error("❌ branch main deleted")
	}
	// --local without origin compares against the main checkout's branch too: unmerged commits refused unless --force
	nolocal := filepath.Join(root, ".claude", "worktrees", "nolocal")
	git(t, root, "worktree", "add", "-q", "-b", "nolocal", nolocal, "main")
	writeFile(t, filepath.Join(nolocal, "n.txt"), "n")
	git(t, nolocal, "add", "n.txt")
	git(t, nolocal, "commit", "-qm", "n")
	d.T("new-session", "-d", "-s", "nolocal", "-c", nolocal, "sleep 600")
	d.T("set-option", "-t", "=nolocal:", "@dev_started_by", coordID)
	if out, err := devCmd(d.T("display", "-t", "=nolocal:", "-p", "#{pane_id}"), idle, "state", "idle"); err != nil {
		t.Fatalf("❌ dev state idle: %v\n%s", err, out)
	}
	if out, err := devCmd(coord, "", "agent", "close", "nolocal", "--local"); err == nil || !strings.Contains(out, "1 commit(s) not in main (no origin remote)") {
		t.Errorf("❌ close --local of unmerged, no origin = %v, %q; want it refused", err, out)
	}
	git(t, root, "merge", "-q", "--ff-only", "nolocal")
	if out, err := devCmd(coord, "", "agent", "close", "nolocal", "--local"); err != nil || !strings.Contains(out, "Closed nolocal") {
		t.Errorf("❌ close --local, no origin = %v, %q; want it closed", err, out)
	}
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/nolocal"); err == nil {
		t.Error("❌ branch nolocal still there")
	}
	// noOrigin opens worker name in a worktree on branch name from base, one commit ahead
	noOrigin := func(name, base string) {
		t.Helper()
		wt := filepath.Join(root, ".claude", "worktrees", name)
		git(t, root, "worktree", "add", "-q", "-b", name, wt, base)
		git(t, wt, "commit", "-q", "--allow-empty", "-m", name)
		d.T("new-session", "-d", "-s", name, "-c", wt, "sleep 600")
		d.T("set-option", "-t", "="+name+":", "@dev_started_by", coordID)
		if out, err := devCmd(d.T("display", "-t", "="+name+":", "-p", "#{pane_id}"), idle, "state", "idle"); err != nil {
			t.Fatalf("❌ dev state idle: %v\n%s", err, out)
		}
	}
	noOrigin("forced", "main")
	if out, err := devCmd(coord, "", "agent", "close", "forced", "--local", "--force"); err != nil || !strings.Contains(out, "lost 1 commit(s)") || !strings.Contains(out, "Closed forced") {
		t.Errorf("❌ close --local --force, no origin = %v, %q; want it closed with a warning", err, out)
	}
	// The main checkout on a local branch named like origin's: not origin's, and not the worker's own
	git(t, root, "checkout", "-q", "-b", "origin/topic")
	noOrigin("topic", "main")
	if out, err := devCmd(coord, "", "agent", "close", "topic", "--local"); err == nil || !strings.Contains(out, "1 commit(s) not in origin/topic (no origin remote)") {
		t.Errorf("❌ close --local, main checkout on origin/topic = %v, %q; want it refused, naming no origin", err, out)
	}
	git(t, root, "merge", "-q", "--ff-only", "topic")
	if out, err := devCmd(coord, "", "agent", "close", "topic"); err != nil || !strings.Contains(out, "and branch topic") {
		t.Errorf("❌ close, main checkout on origin/topic = %v, %q; want branch topic deleted", err, out)
	}
	if _, err := gitTry(root, "show-ref", "--verify", "refs/heads/topic"); err == nil {
		t.Error("❌ branch topic still there")
	}
	// The closes' snapshots take turns, a second or more each: a queue this long may outlive the server's kill
	snapshot := devBin + " resurrect snapshot"
	_ = exec.Command("pkill", "-f", snapshot).Run()
	waitFor(t, "queued snapshots ended", func() bool { return exec.Command("pgrep", "-f", snapshot).Run() != nil })
}

func (s *server) drawBox(session, text string) {
	s.t.Helper()
	rule := strings.Repeat("─", 40)
	writeFile(s.t, s.T("display", "-t", "="+session+":", "-p", "#{pane_tty}"), "\x1b[2J\x1b[H"+rule+"\n❯ "+text+"\n"+rule+"\n  ? for shortcuts\n")
	waitFor(s.t, session+"'s input box drawn", func() bool {
		shot := s.T("capture-pane", "-p", "-t", "="+session+":")
		return strings.Contains(shot, "? for shortcuts") && strings.Contains(shot, strings.TrimSpace("❯ "+ansi.Strip(text)))
	})
}
