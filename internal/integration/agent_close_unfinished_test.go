//go:build integration

package integration

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
)

// dev agent close refuses a worker that is idle and delivered but not finished: in a planned wait, with a resume ahead,
// stopped by a usage limit nothing continued since, or with typed text in its input box. Each refusal names the way on,
// which then closes it; --stopped takes a stopped one, never typed text.
func TestAgentCloseUnfinished(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	root := newRepo(t, "", "")
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	coord := d.T("display", "-t", "=coord:", "-p", "#{pane_id}")
	dev := func(pane, stdin string, argv ...string) (string, error) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = d.scriptEnv(append([]string{"TMUX_PANE=" + pane}, gitEnv...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(pane, stdin string, argv ...string) {
		t.Helper()
		if out, err := dev(pane, stdin, argv...); err != nil {
			t.Fatalf("❌ dev %q: %v\n%s", argv, err, out)
		}
	}
	const prompted, finished = `{"hook_event_name":"UserPromptSubmit"}`, `{"hook_event_name":"Stop"}`
	// worker is the coordinator's, idle after one turn, its worktree clean and in origin/main
	worker := func(name string, command ...string) (pane string) {
		t.Helper()
		wt := filepath.Join(root, ".claude", "worktrees", name)
		git(t, root, "worktree", "add", "-q", "-b", name, wt, "origin/main")
		d.T(append([]string{"new-session", "-d", "-s", name, "-c", wt}, command...)...)
		d.T("set-option", "-t", "="+name+":", "@dev_started_by", "coord")
		pane = d.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		must(pane, prompted, "state", "working")
		must(pane, finished, "state", "idle")
		return pane
	}
	refused := func(name string, wants []string, flags ...string) {
		t.Helper()
		out, err := dev(coord, "", append([]string{"agent", "close", name}, flags...)...)
		for _, want := range wants {
			if err == nil || !strings.Contains(out, want) {
				t.Errorf("❌ close %s %v = %v, %q; want an error with %q", name, flags, err, out, want)
			}
		}
		if _, err := d.Try("has-session", "-t", "="+name+":"); err != nil {
			t.Errorf("❌ refused close of %s killed it", name)
		}
	}
	closes := func(name string, flags ...string) {
		t.Helper()
		if out, err := dev(coord, "", append([]string{"agent", "close", name}, flags...)...); err != nil || !strings.Contains(out, "Closed "+name) {
			t.Errorf("❌ close %s %v = %v, %q; want it closed", name, flags, err, out)
		}
	}

	waits := worker("waits", "sleep 600")
	d.T("set-option", "-p", "-t", waits, "@dev_wait_until", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10), ";",
		"set-option", "-p", "-t", waits, "@dev_wait_reason", "Codex limit resets", ";", "set-option", "-p", "-t", waits, "@dev_wait_prompts", "1")
	wait := []string{"it has a planned wait until ", "Codex limit resets", "dev agent wait-until --cancel --on waits"}
	refused("waits", wait)
	refused("waits", wait, "--stopped")
	refused("waits", wait, "--local", "--force")
	must(coord, "", "agent", "wait-until", "--cancel", "--on", "waits")
	closes("waits")

	limit := func(text string) string {
		return `{"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"You've hit your session limit` + text + `"}`
	}
	resumes := worker("resumes", "sleep 600")
	must(resumes, limit(" · resets "+time.Now().Add(2*time.Hour).Format("3:04pm")), "state", "idle")
	refused("resumes", []string{"it has a resume ahead", "dev agent start --from resumes", "--stopped"})
	closes("resumes", "--stopped")

	// No reset time read, so no resume: still unfinished, until a prompt's turn ends
	limited := worker("limited", "sleep 600")
	must(limited, limit(""), "state", "idle")
	refused("limited", []string{"stopped at a usage limit", "dev agent start --from limited", "--stopped"})
	must(limited, prompted, "state", "working")
	must(limited, finished, "state", "idle")
	closes("limited")

	// One nobody started has no boss to resume it
	unstarted := worker("unstarted", "sleep 600")
	d.T("set-option", "-u", "-t", "=unstarted:", "@dev_started_by")
	must(unstarted, limit(""), "state", "idle")
	refused("unstarted", []string{"stopped at a usage limit"})

	// Stopped while the close was under way
	late := worker("late", "sleep 600")
	a, err := control.Resolve(d.tmux, late)
	if err != nil {
		t.Fatal(err)
	}
	checks := 0
	_, err = control.Close(d.tmux, coord, a, false, false, func() error {
		if checks++; checks == 2 {
			return errors.New("stopped meanwhile")
		}
		return nil
	})
	if _, gone := d.Try("has-session", "-t", "=late:"); err == nil || err.Error() != "stopped meanwhile" || gone != nil {
		t.Errorf("❌ close of a worker stopped meanwhile = %v (session gone: %v); want it refused", err, gone)
	}

	// Codex runs no hook at its limit, and no watch round saw it yet: only its screen tells
	codex := worker("codex", sleeper(t, "codex"), "600")
	waitFor(t, "codex running", func() bool { return d.T("display", "-t", codex, "-p", "#{pane_current_command}") == "codex" })
	must(codex, finished, "state", "idle")
	draw := func(text, want string) {
		t.Helper()
		writeFile(t, d.T("display", "-t", codex, "-p", "#{pane_tty}"), "\x1b[2J\x1b[H"+strings.ReplaceAll(text, "\n", "\r\n"))
		waitFor(t, want+" drawn", func() bool { return strings.Contains(d.T("capture-pane", "-p", "-t", codex), want) })
	}
	const empty = "\n\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  5h 0% left\n"
	draw("■ You've hit your usage limit. Upgrade to Pro or\ntry again at 2:29 AM.\n"+empty, "5h 0% left")
	refused("codex", []string{"stopped at a usage limit", "dev agent start --from codex"})
	draw("• Review done.\n"+empty+"  done", "done")
	// The turn a watch round recorded: its notice may have left the screen
	d.T("set-option", "-pF", "-t", codex, "@dev_codex_limit", "#{@agent_prompts}:You'vehityourusagelimit.")
	refused("codex", []string{"stopped at a usage limit"})
	d.T("set-option", "-p", "-t", codex, "@dev_codex_limit", "0:You'vehityourusagelimit.")
	draw("• Review done.\n\n\x1b[1m›\x1b[0m also check the tests\n\n  5h 80% left\n", "also check")
	refused("codex", []string{"input box holds text"})
	draw("• Review done.\n"+empty, "Ask Codex")
	closes("codex")

	worker("typed", "sleep 600")
	d.drawBox("typed", "half a sentence")
	text := []string{"input box holds text", "send or clear it"}
	refused("typed", text)
	refused("typed", text, "--stopped")
	d.drawBox("typed", "\x1b[2mcommit this\x1b[0m")
	closes("typed")
}
