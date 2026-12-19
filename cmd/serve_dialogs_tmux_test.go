//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// On a real tmux: the key goes to a pane that shows the prompt as it was read, and to no other.
func TestDialogReplyTmux(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	conf := filepath.Join(dir, "tmux.conf")
	writeTestFile(t, conf, "set -g @resurrect-dir "+dir+"/resurrect\nset -g default-shell /bin/sh\n")
	c := tmux.NewIsolated(fmt.Sprintf("dialog-%d", os.Getpid()), conf)
	t.Cleanup(func() { _, _ = c.Run("kill-server") })
	run := func(args ...string) string {
		t.Helper()
		out, err := c.Run(args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	run("new-session", "-d", "-s", "anchor", "/bin/sleep", "300")

	const odd = `echo #{pane_id},} #[fg=red] ## #a [x]*? ^$ a|b (c) \d %H "'; ~ 日本 żą`
	screens := map[string]string{
		"claude":       agyGolden(t, "claude-permission-read-dir"),
		"claude lines": agyGolden(t, "claude-permission-lines"),
		"claude write": agyGolden(t, "claude-permission-write"),
		"claude wraps": agyGolden(t, "claude-permission-wrapped"),
		"countdown":    agyGolden(t, "claude-permission-countdown"),
		"claude odd":   strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "cat /private/tmp/claude-503/s/475599576970/scratchpad/probe/outside/a.txt", odd),
		"claude nbsp":  strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/a.txt\u00a0"),
		"claude ą":     strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/ą"),
		"claude Å":     strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/à Å"),
		"claude à":     strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/à"),
		"agy":          agyGolden(t, "agy-1.6-before-digit-1"),
		"agy long":     agyGolden(t, "agy-1.6-long-120x40"),
		"agy odd":      strings.Replace(agyGolden(t, "agy-1.6-before-digit-1"), "m   echo two", "m   "+odd, 1),
	}
	for name, screen := range screens {
		if strings.HasSuffix(name, "odd") && !strings.Contains(screen, odd) {
			t.Fatalf("%s: its file has another command", name)
		}
		for change, edit := range map[string]func(pane string, v dialogView){
			"": func(string, dialogView) {},
			"a line": func(pane string, v dialogView) {
				row := slices.IndexFunc(strings.Split(ansi.Strip(v.capture), "\n"), func(l string) bool { return strings.Contains(l, "1. Yes") }) + 1
				writeTTY(t, run("display-message", "-p", "-t", pane, "#{pane_tty}"), fmt.Sprintf("\x1b[%d;1H+", row))
			},
			"the question": func(pane string, _ dialogView) {
				run("set-option", "-p", "-t", pane, agent.OptQuestion, `{"nonce":"n2"}`)
			},
			"answered": func(pane string, _ dialogView) { run("set-option", "-p", "-t", pane, optAnswered, "n1") },
			"scrolled": func(pane string, _ dialogView) { run("copy-mode", "-t", pane) },
		} {
			t.Run(strings.TrimSpace(name+" "+change), func(t *testing.T) {
				work := t.TempDir()
				file, keys := filepath.Join(work, "screen"), filepath.Join(work, "keys")
				writeTestFile(t, file, strings.ReplaceAll(strings.TrimRight(screen, "\n"), "\n", "\r\n"))
				pane := run("new-session", "-dP", "-F", "#{pane_id}", "-x", "220", "-y", "70",
					"stty raw -echo; cat '"+file+"'; : >'"+keys+"'; exec dd bs=1 2>/dev/null >>'"+keys+"'")
				run("set-option", "-p", "-t", pane, agent.OptQuestion, `{"tool":"Bash","nonce":"n1","command":"a, #{b} } c"}`)
				d := newDialogs(c, "")
				now := time.Now()
				d.clk = control.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}
				var v dialogView
				waitFor(t, func() bool {
					var err error
					if v.pane, v.capture, err = d.look(pane); err != nil {
						t.Fatal(err)
					}
					_, shown := herd.ParseDialogView(v.capture)
					return shown && v.pane.Command == "dd"
				})
				v.dlg = serve.LiveDialog{Nonce: "n1", Options: []serve.LiveDialogOption{{Num: 1, Label: "Yes"}}}

				edit(pane, v)
				res, err := d.press(v, serve.DialogReply{Option: 1}, &answerEntry{})
				want, key := serve.ReplyOpen, "1" // dd never redraws
				if change != "" {
					want, key = serve.ReplyChanged, ""
				}
				if err != nil || res.Result != want {
					t.Fatalf("reply %+v %v, want %s; screen:\n%s", res, err, want, v.capture)
				}
				got := func() string { b, _ := os.ReadFile(keys); return string(b) }
				if key != "" {
					waitFor(t, func() bool { return got() != "" })
					if a := run("show-options", "-pqv", "-t", pane, optAnswered); a != "n1" {
						t.Errorf("answered %q", a)
					}
				}
				if got() != key {
					t.Errorf("keys %q, want %q", got(), key)
				}
				run("kill-pane", "-t", pane)
			})
		}
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 250 {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("not within 5 s")
}

func writeTTY(t *testing.T, tty, text string) {
	t.Helper()
	f, err := os.OpenFile(tty, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // tmux reads it
}
