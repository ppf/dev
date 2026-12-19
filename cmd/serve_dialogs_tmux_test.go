//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	draw := func(pane, text string) {
		t.Helper()
		before := run("capture-pane", "-p", "-t", pane)
		writeTTY(t, run("display-message", "-p", "-t", pane, "#{pane_tty}"), text)
		waitFor(t, func() bool { return run("capture-pane", "-p", "-t", pane) != before })
	}
	run("new-session", "-d", "-s", "anchor", "/bin/sleep", "300")

	const odd = `echo #{pane_id},} #[fg=red] ## #a [x]*? ^$ a|b (c) \d %H "'; ~ 日本 żą`
	var long []string
	for i := range 80 {
		long = append(long, fmt.Sprintf(" %d%s", i, strings.Repeat(" f(x);", 16)))
	}
	topRule := regexp.MustCompile(`(?s)^.*\n([^\n]*────[^\n]*\n[^\n]*Bash command)`)
	screens := map[string]string{
		"claude":       agyGolden(t, "claude-permission-read-dir"),
		"claude lines": agyGolden(t, "claude-permission-lines"),
		"claude write": agyGolden(t, "claude-permission-write"),
		"claude wraps": agyGolden(t, "claude-permission-wrapped"),
		"countdown":    agyGolden(t, "claude-permission-countdown"),
		"claude odd":   strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "cat /private/tmp/claude-503/s/475599576970/scratchpad/probe/outside/a.txt", odd),
		"claude big":   strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), " cat /private/tmp/claude-503/s/475599576970/scratchpad/probe/outside/a.txt", strings.Join(long, "\n")),
		"claude ą":     strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/Å ą"),
		"claude à":     strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/à"),
		"claude nbsp":  strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), "outside/a.txt", "outside/a.txt\u00a0"),
		"claude twice": strings.ReplaceAll(agyGolden(t, "claude-permission-read-dir"), " cat /private/tmp/claude-503/s/475599576970/scratchpad/probe/outside/a.txt", " rm a\n\n rm a"),
		"claude top":   topRule.ReplaceAllString(agyGolden(t, "claude-permission-read-dir"), "$1"),
		"agy alt":      "\x1b[?1049h" + agyGolden(t, "agy-1.6-before-digit-1"),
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
				draw(pane, fmt.Sprintf("\x1b[%d;1H+", row))
			},
			"the line above the title": func(pane string, v dialogView) { // for "claude twice", "agy" and more: a blank one or one shown twice
				lines := strings.Split(ansi.Strip(v.capture), "\n")
				row := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "1. Yes") }) - 1
				for strings.HasPrefix(strings.TrimSpace(lines[row-1]), "╌") {
					row--
				}
				draw(pane, fmt.Sprintf("\x1b[%d;3H+", row))
			},
			"below": func(pane string, _ dialogView) { draw(pane, "\x1b[118;1Henter confirm") },
			"the question": func(pane string, _ dialogView) {
				run("set-option", "-p", "-t", pane, agent.OptQuestion, `{"nonce":"n2"}`)
			},
			"answered": func(pane string, _ dialogView) { run("set-option", "-p", "-t", pane, optAnswered, "n1") },
			"scrolled": func(pane string, _ dialogView) { run("copy-mode", "-t", pane) },
			"shared":   func(pane string, _ dialogView) { run("set-option", "-w", "-t", pane, "synchronize-panes", "on") },
			"agent gone": func(pane string, _ dialogView) {
				run("send-keys", "-t", pane, "q")
				waitFor(t, func() bool { return run("display-message", "-p", "-t", pane, "#{pane_current_command}") == "sleep" })
			},
		} {
			t.Run(strings.TrimSpace(name+" "+change), func(t *testing.T) {
				work := t.TempDir()
				file, keys := filepath.Join(work, "screen"), filepath.Join(work, "keys")
				writeTestFile(t, file, strings.ReplaceAll(strings.TrimRight(screen, "\n"), "\n", "\r\n"))
				reader := "exec dd bs=1 2>/dev/null >>'" + keys + "'"
				if change == "agent gone" {
					reader = "dd bs=1 count=1 >/dev/null 2>&1; exec sleep 300"
				}
				pane := run("new-session", "-dP", "-F", "#{pane_id}", "-x", "220", "-y", "120",
					"stty raw -echo; cat '"+file+"'; : >'"+keys+"'; "+reader)
				run("set-option", "-p", "-t", pane, agent.OptQuestion, `{"tool":"Bash","nonce":"n1","command":"a, #{b} } #[derive(c)] ##[d] ## e"}`)
				var v dialogView
				// The pane changes after dev's last look
				d := newDialogs(tmux.NewFake(func(args []string) (string, error) {
					if args[0] == "source-file" {
						edit(pane, v)
					}
					return c.Run(args...)
				}), "")
				now := time.Now()
				d.clk = control.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}
				waitFor(t, func() bool {
					var err error
					if v.pane, v.capture, err = d.look(pane); err != nil {
						t.Fatal(err)
					}
					_, shown := herd.ParseDialogView(v.capture)
					return shown && (v.pane.Command == "dd" || change == "agent gone" && v.pane.Command != "cat")
				})
				v.dlg = serve.LiveDialog{Nonce: "n1", Options: []serve.LiveDialogOption{{Num: 1, Label: "Yes"}}}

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
				if left := run("display-message", "-p", "-t", pane, "#{pane_in_mode}#{@dev_shown}"); left != "0" && change != "scrolled" {
					t.Errorf("left on the pane: %q", left)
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
}
