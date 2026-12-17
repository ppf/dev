package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/tmux"
)

// clearRig is a stand-in Notification Centre, a tmux server (pid 77777777) with panes, and lists in a state directory.
type clearRig struct {
	t       *testing.T
	dir     string
	panes   []map[string]string
	tmuxErr error
	paneErr error // of each read of one pane
}

const ownPID = "77777777" // above macOS's and Linux's highest pid

func newClearRig(t *testing.T) *clearRig {
	t.Helper()
	r := &clearRig{t: t, dir: t.TempDir()}
	t.Setenv("XDG_STATE_HOME", filepath.Join(r.dir, "state"))
	t.Setenv("PATH", r.dir+":/usr/bin:/bin")
	r.script("")
	return r
}

// script is the notifier's: then runs first at each call.
func (r *clearRig) script(then string) {
	r.t.Helper()
	body := `#!/bin/sh
cd '` + r.dir + `' || exit 1
` + then + `
case $1 in
-list) printf 'GroupID\tTitle\tSubtitle\tMessage\tDelivered At\n'
	if [ "$2" = ALL ]; then cat shown; else awk -F '\t' -v g="$2" '$1 == g' shown; fi ;;
-remove) echo "$2" >> removed ;;
*) echo "unexpected $*" >> removed ;;
esac
`
	if err := os.WriteFile(filepath.Join(r.dir, "terminal-notifier"), []byte(body), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

func shownRow(group, subtitle string, at int64) string {
	return strings.Join([]string{group, "title", subtitle, "text", time.Unix(at, 0).UTC().Format("2006-01-02 15:04:05 -0700")}, "\t") + "\n"
}

func (r *clearRig) write(name, data string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *clearRig) list(boss, items string) {
	r.write("state/dev/todo/tmp_default-"+boss+".json", fmt.Sprintf(`{"boss":%q,"items":[%s]}`, boss, items))
}

func ask(id int, created int64, done bool) string {
	ticked := ""
	if done {
		ticked = fmt.Sprintf(`,"done":%d,"answer":"Yes"`, time.Now().Unix())
	}
	return fmt.Sprintf(`{"id":%d,"text":"Q%d?","options":["Yes","No"],"added":%d,"created":%d%s}`, id, id, created, created, ticked)
}

func (r *clearRig) clear() ([]string, error) {
	r.t.Helper()
	if err := os.RemoveAll(filepath.Join(r.dir, "removed")); err != nil {
		r.t.Fatal(err)
	}
	err := clearNotifications(r.t.Context(), tmux.NewFake(func(args []string) (string, error) {
		if r.tmuxErr != nil {
			return "", r.tmuxErr
		}
		if args[0] == "display-message" && r.paneErr != nil {
			return "", r.paneErr
		}
		if _, err := os.Stat(filepath.Join(r.dir, "asks")); err == nil {
			r.panes[0]["@agent_state"], r.panes[0]["@agent_waiting_for"] = "waiting", "permission_prompt"
		}
		var out string
		for _, p := range r.panes {
			if i := slices.Index(args, "-t"); i >= 0 && args[i+1] != p["pane_id"] {
				continue
			}
			var vals []string
			for _, f := range strings.Split(strings.TrimSuffix(args[len(args)-1], tmux.Sep), tmux.Sep) {
				vals = append(vals, p[strings.TrimSuffix(strings.TrimPrefix(f, "#{"), "}")])
			}
			switch args[0] {
			case "list-panes", "display-message":
				out += tmux.FormatRow(vals...)
			}
		}
		return out, nil
	}))
	data, readErr := os.ReadFile(filepath.Join(r.dir, "removed"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		r.t.Fatal(readErr)
	}
	return strings.Fields(string(data)), err
}

func (r *clearRig) want(wantErr bool, groups ...string) {
	r.t.Helper()
	got, err := r.clear()
	if (err != nil) != wantErr || !slices.Equal(got, groups) {
		r.t.Errorf("removed %q, %v; want %q, an error: %v", got, err, groups, wantErr)
	}
}

func clearPane(id, state, waitingFor string) map[string]string {
	return map[string]string{"pid": ownPID, "pane_id": id, "session_name": "app-w", "pane_current_command": "opencode", "@agent_cmd": "opencode",
		"@agent_state": state, "@agent_waiting_for": waitingFor, "@agent_since": "1700000000", "@dev_notify_since": "1700000000"}
}

func TestClearNotifications(t *testing.T) {
	at := time.Now().Add(-time.Hour).Unix()
	gone := exec.Command("/bin/sh", "-c", "exit 0")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead, other := strconv.Itoa(gone.Process.Pid), strconv.Itoa(os.Getpid())
	own := "dev-" + ownPID + "-"

	t.Run("over goes, open stays", func(t *testing.T) {
		r := newClearRig(t)
		r.panes = []map[string]string{clearPane("%1", "working", ""), clearPane("%2", "waiting", "permission_prompt")}
		r.list("boss-dev", ask(1, at-60, true)+","+ask(2, at-60, false)+","+ask(3, at+60, false))
		r.write("shown", shownRow(own+"%1", "Needs approval", at)+ // decided
			shownRow(own+"%2", "Needs approval", at)+
			shownRow(own+"%2"+"0", "Failed", at)+ // closed session
			shownRow(own+"card-boss-dev-1", "Needs your answer", at)+ // answered
			shownRow(own+"card-boss-dev-2", "Needs your answer", at)+
			shownRow(own+"card-boss-dev-3", "Needs your answer", at)+ // asked again under its number
			shownRow(own+"card-boss-dev-4", "Needs your answer", at)+ // off the list
			shownRow(own+"card-boss-new-1", "Needs your answer", at)+ // no list to read
			shownRow("dev--%5", "Needs approval", at)+ // a test's
			shownRow("dev-channels-app-mail", "app/mail", at)+
			shownRow("dev-manager-wake", "", at)+
			shownRow("dev-tools-%1", "Failed", at)+
			shownRow("(null)", "Build done", at))
		r.want(false, own+"%1", own+"%20", own+"card-boss-dev-1", own+"card-boss-dev-3", own+"card-boss-dev-4", "dev--%5")
	})

	t.Run("other servers", func(t *testing.T) {
		r := newClearRig(t)
		r.panes = []map[string]string{clearPane("%1", "waiting", "permission_prompt")}
		r.list("boss-dev", ask(1, at-60, true)+","+ask(2, at-60, false))
		r.write("shown", shownRow("dev-"+other+"-%9", "Needs input", at)+ // it runs: not ours to judge
			shownRow("dev-"+other+"-card-boss-dev-1", "Needs your answer", at)+
			shownRow("dev-"+dead+"-%1", "Needs input", at)+
			shownRow("dev-"+dead+"-card-boss-dev-1", "Needs your answer", at)+
			shownRow("dev-"+dead+"-card-boss-dev-2", "Needs your answer", at))
		want := []string{"dev-" + dead + "-%1", "dev-" + dead + "-card-boss-dev-1"}
		r.want(false, want...)
		r.tmuxErr = &tmux.Error{Stderr: "no server running on /tmp/s", Err: errors.New("exit status 1")}
		r.want(false, want...)
	})

	t.Run("unreadable", func(t *testing.T) {
		r := newClearRig(t)
		r.list("boss-dev", ask(1, at-60, true))
		r.write("shown", shownRow(own+"card-boss-dev-1", "Needs your answer", at)+shownRow(own+"%1", "Failed", at))
		r.tmuxErr = errors.New("boom")
		r.want(true)
		r.tmuxErr, r.panes = nil, []map[string]string{clearPane("%1", "idle", "")}
		r.write("state/dev/todo/tmp_default-boss-dev.json", "{")
		r.want(true)
		r.list("boss-dev", ask(1, at-60, true))
		r.script("exit 1")
		r.want(true)
		r.script("")
		r.write("shown", shownRow(own+"%1", "Needs input", at))
		r.paneErr = errors.New("boom")
		r.want(true)
		r.paneErr = nil
		r.write("shown", "dev-"+ownPID+"-%9 no table\n")
		r.script("")
		r.want(false)
		if err := os.Remove(filepath.Join(r.dir, "terminal-notifier")); err != nil {
			t.Fatal(err)
		}
		r.want(false) // not installed: no word of it each minute
	})

	t.Run("a newer one meanwhile", func(t *testing.T) {
		r := newClearRig(t)
		r.panes = []map[string]string{clearPane("%1", "working", "")}
		r.write("shown", shownRow(own+"%1", "Needs approval", at))
		r.write("newer", shownRow(own+"%1", "Needs approval", at+60))
		r.script(`[ "$2" = ALL ] || cp newer shown`)
		r.want(false)
	})

	t.Run("a new decision meanwhile", func(t *testing.T) {
		r := newClearRig(t)
		r.panes = []map[string]string{clearPane("%1", "working", "")}
		r.write("shown", shownRow(own+"%1", "Needs approval", at))
		r.script(`[ "$2" = ALL ] || : > asks`)
		r.want(false)
	})

	t.Run("whose list", func(t *testing.T) {
		r := newClearRig(t)
		r.panes = []map[string]string{clearPane("%1", "idle", "")}
		r.write("shown", shownRow(own+"card-boss-dev-1", "Needs your answer", at))
		r.list("x-boss-dev", ask(1, at-60, true))
		r.want(false) // a longer name
		r.list("boss-dev", ask(1, at-60, true))
		r.write("state/dev/todo/tmp_work-boss-dev.json", `{"boss":"boss-dev","items":[`+ask(1, at-60, false)+`]}`)
		r.want(false) // open on another server's
		r.write("state/dev/todo/tmp_work-boss-dev.json", `{"boss":"boss-dev","moved_to":"boss-new","items":[]}`)
		r.want(false) // taken over
	})
}

// The groups dev sends under are the ones it finds again.
func TestClearNotificationsGroups(t *testing.T) {
	r := newClearRig(t)
	r.write("shown", shownRow("dev-1-%2", "Failed", 1700000000)+shownRow("dev-1-card-boss-a-2-3", "Needs your answer", 1700000000))
	got, err := notify.List(t.Context(), "ALL")
	at := time.Unix(1700000000, 0).UTC()
	want := []notify.Sent{{Group: "dev-1-%2", Server: "1", Pane: "%2", Failed: true, At: at},
		{Group: "dev-1-card-boss-a-2-3", Server: "1", Card: notify.Card{Boss: "boss-a-2", ID: 3}, At: at}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("List = %+v, %v; want %+v", got, err, want)
	}
}
