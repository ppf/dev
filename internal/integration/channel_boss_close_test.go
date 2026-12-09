//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/sidebar"
)

// A boss dev channels poll made closes itself from its own previews loop once it rested IdleLimit with no manager,
// also as the server's last session; one a client attached to, if only for a while, is the user's: it stays and its
// channel mark goes.
func TestChannelBossClosesItself(t *testing.T) {
	for _, tt := range []struct {
		name          string
		other, attach bool
	}{
		{"with another session", true, false},
		{"the last session", false, false},
		{"attached and detached before its rest ended", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(tmp, "state")
			t.Setenv("XDG_STATE_HOME", stateDir)
			s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+stateDir)
			stub := clearStub(t, filepath.Join(tmp, "bin"))
			if tt.other {
				s.T("new-session", "-d", "-s", "other", "sleep 600")
			}
			s.T("new-session", "-d", "-s", "boss-app", "-e", "STUB_DIR="+tmp, stub)
			s.T("set-option", "-t", "=boss-app:", "@dev_herd", "1")
			app := s.T("display", "-t", "=boss-app:", "-p", "#{pane_id}")
			s.T("set-option", "-p", "-t", app, "@dev_boss_pane", "coordinator")
			waitFor(t, "boss-app registered", func() bool { return s.T("display", "-t", app, "-p", "#{@agent_session}") == "s0" })
			mark := s.T("display", "-t", "=boss-app:", "-p", "#{session_id}-#{session_created}")
			s.T("set-option", "-t", "=boss-app:", control.OptChannelBoss, mark)
			if tt.attach {
				out := newServer(t, "")
				out.T("new-session", "-d", "-s", "out", "-x", "160", "-y", "40")
				out.T("send-keys", "-t", "out", "TMUX= tmux -L "+s.socket+" attach -t boss-app", "Enter")
				waitFor(t, "the client attached", func() bool {
					c, _ := s.Try("list-clients", "-F", "#{client_session}")
					return strings.Contains(c, "boss-app")
				})
				s.T("detach-client", "-s", "=boss-app:")
				waitFor(t, "the client detached", func() bool { return s.T("display", "-t", app, "-p", "#{session_attached}") == "0" })
			}
			s.T("set-option", "-p", "-t", app, "@agent_since", strconv.FormatInt(time.Now().Add(-bossclear.IdleLimit-time.Minute).Unix(), 10))
			previews := s.T("split-window", "-d", "-t", app, "-h", "-l", "60", "-PF", "#{pane_id}", devBin+" boss --previews")
			s.T("set-option", "-p", "-t", previews, "@dev_boss_pane", "previews")

			if tt.attach {
				waitFor(t, "its channel mark gone", func() bool {
					return s.T("show-option", "-qv", "-t", "=boss-app:", control.OptChannelBoss) == ""
				})
				time.Sleep(2 * time.Second)
				if _, err := s.Try("has-session", "-t", "=boss-app:"); err != nil {
					t.Fatal("❌ a boss the user attached to was closed")
				}
				t.Log("✅ attached and detached: the user's, not closed")
				return
			}
			waitFor(t, "boss-app closed", func() bool {
				_, err := s.Try("has-session", "-t", "=boss-app:")
				return err != nil
			})
			records, _, err := sidebar.Records()
			records = slices.DeleteFunc(records, func(r sidebar.Ended) bool { return r.Session != "boss-app" })
			if err != nil || len(records) != 1 || records[0].ClosedBy != control.ClosedByChannels {
				t.Fatalf("❌ boss-app's record: %v %+v", err, records)
			}
			if tt.other {
				if _, err := s.Try("has-session", "-t", "=other:"); err != nil {
					t.Fatal("❌ the other session went with it")
				}
			}
			t.Log("✅ closed itself, its record names dev channels")
		})
	}
}

// dev boss --background --channel marks only a boss it made, with that session's own id and creation; a boss already
// open (the user's) is left unmarked.
func TestHerdBackgroundChannelMarksOnlyItsOwn(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	env := d.scriptEnv(writeProjects(t, [2]string{"hq", tempDir(t)}, [2]string{"app", tempDir(t)}))
	_, errOut, status := runDev(env, "", "boss", "app", "--background", "--no-serve", "--timeout", "30s")
	check(t, "the user's boss", status+" "+errOut, "0 ")
	_, errOut, status = runDev(env, "", "boss", "app", "--background", "--channel", "--no-serve", "--timeout", "30s")
	check(t, "an open boss again", status+" "+errOut, "0 ")
	check(t, "an open boss: no mark", d.T("show-option", "-qv", "-t", "=boss-app:", control.OptChannelBoss), "")
	_, errOut, status = runDev(env, "", "boss", "hq", "--background", "--channel", "--no-serve", "--timeout", "30s")
	check(t, "a new boss", status+" "+errOut, "0 ")
	check(t, "a new boss: its own mark", d.T("show-option", "-qv", "-t", "=boss-hq:", control.OptChannelBoss),
		d.T("display", "-t", "=boss-hq:", "-p", "#{session_id}-#{session_created}"))
}
