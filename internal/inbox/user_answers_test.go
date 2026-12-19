package inbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

const userAskCall = `{"tool":"AskUserQuestion","nonce":"c1","questions":[{"question":"Which?","header":"H","options":[{"label":"a","description":""}]}]}`

// A worker's decision is handed to the live Manager through its boss, unless the user answers its question themselves
// (on the page, or in the terminal): then no one relays it, and no note is made.
func TestWorkerHookUserAnswers(t *testing.T) {
	own := "c1 " + fmt.Sprint(os.Getpid())
	tests := []struct {
		name, answers string
		notes         int
		field         string // of the hook's input
	}{
		{"on the page", own, 0, ""},
		{"in the terminal", "c1 terminal", 0, ""},
		{"another call's", "c0 terminal", 1, ""},
		{"hook gone", "c1 999999999", 1, ""},
		{"no option", "", 1, ""},
		// The hook that holds a Codex approval there tells the coordinators, who may have a note of it already
		{"on the page, in a note that says so", own, 1, `,"` + OnPageField + `":"1"`},
	}
	token := regexp.MustCompile(`#\{([^}]+)\}`)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_STATE_HOME", dir)
			sock := filepath.Join(dir, "sock")
			session := func(name, id, created string) map[string]string {
				return map[string]string{"session_name": name, "session_id": id, "session_created": created, "socket_path": sock, "@dev_herd": "1"}
			}
			bySession := map[string]map[string]string{
				// The worker's pane, its boss, which the manager started, and the manager
				"%5": {"session_name": "w", "@dev_started_by": "boss-x", "@agent_since": "1700000000", "@agent_waiting_for": "permission_prompt",
					"@agent_question": userAskCall, "@dev_user_answers": tt.answers},
				"=boss-x:":  session("boss-x", "$2", "200"),
				"=manager:": session(Manager, "$1", "100"),
			}
			bySession["=boss-x:"]["@dev_started_by"] = Manager
			// list-panes -s reads the worker's session: its one pane, Claude's; -a, as control.List, the manager's coordinator
			bySession["list-panes -s"] = map[string]string{"session_name": "w", "window_index": "1", "pane_id": "%5", "pane_current_command": "claude", "@agent_state": "waiting", "@agent_cmd": "claude"}
			coordinator := func(name, pane, id string) map[string]string {
				return map[string]string{"session_name": name, "window_index": "1", "pane_id": pane, "pane_current_command": "claude", "@agent_state": "working",
					"@agent_cmd": "claude", "session_id": id, "@dev_herd": "1"}
			}
			all := []map[string]string{coordinator(Manager, "%1", "$1"), coordinator("boss-x", "%2", "$2")}
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == "display-message" && args[len(args)-1] == "#{pane_dead}" {
					return "0\n", nil
				}
				if args[0] != "display-message" && args[0] != "list-panes" {
					return "", nil
				}
				values := bySession[args[3]]
				if args[0] == "list-panes" {
					values = bySession["list-panes "+args[1]]
				}
				rows := []map[string]string{values}
				if args[0] == "list-panes" && args[1] == "-a" {
					rows = all
				}
				var out strings.Builder
				for _, values := range rows {
					var row []string
					for _, m := range token.FindAllStringSubmatch(args[len(args)-1], -1) {
						row = append(row, values[m[1]])
					}
					out.WriteString(tmux.FormatRow(row...))
				}
				return out.String(), nil
			})
			in := []byte(`{"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Claude needs your permission to use Bash"` + tt.field + `}`)
			clk := control.Clock{Now: func() time.Time { return time.Unix(1700000100, 0) }, Sleep: func(time.Duration) {}}
			boss, _, ok, err := BossOf(c, "%5")
			if !ok || err != nil {
				t.Fatalf("BossOf = %v, %v", ok, err)
			}
			if tt.field != "" {
				if err := boss.Box.update(func(s *state) error {
					s.Watched, s.Watcher = clk.Now().Unix(), os.Getpid()
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := WorkerHook(c, clk, "%5", in); err != nil {
				t.Fatal(err)
			}
			manager, err := Open(sock, "$1-100")
			if err != nil {
				t.Fatal(err)
			}
			for name, box := range map[string]Box{"boss": boss.Box, "manager": manager} {
				if bt, err := box.Take(); err != nil || len(bt.Notes) != tt.notes {
					t.Errorf("%s's inbox = %d notes %v, %v; want %d", name, len(bt.Notes), bt.Notes, err, tt.notes)
				}
			}
		})
	}
}

// A deciding pane whose question the user answers themselves gets no stuck note for its boss (the user is reminded
// elsewhere); without the option, or with the hook gone, it is stuck as before, as is a working one.
func TestObserveUserAnswers(t *testing.T) {
	own := "c1 " + fmt.Sprint(os.Getpid())
	const decisionStuck = "[dev boss inbox] 1 worker update(s):\n- w stuck: waiting on a decision for 3m, unanswered"
	tests := []struct {
		name, state, waitingFor, answers, want string
	}{
		{"deciding, on the page", "waiting", "permission_prompt", own, ""},
		{"deciding, in the terminal", "waiting", "permission_prompt", "c1 terminal", ""},
		{"deciding, another call's", "waiting", "permission_prompt", "c0 terminal", decisionStuck},
		{"deciding, hook gone", "waiting", "permission_prompt", "c1 999999999", decisionStuck},
		{"deciding, no option", "waiting", "permission_prompt", "", decisionStuck},
		{"working, in the terminal", "working", "", "c1 terminal", "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m"},
		{"working, hook gone", "working", "", "c1 999999999", "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m"},
		{"working, no option", "working", "", "", "[dev boss inbox] 1 worker update(s):\n- w stuck: no progress for 25m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newObserver(t)
			w := worker(tt.state, tt.waitingFor, o.ago(StuckDecision))
			w.Question, w.Answers = userAskCall, tt.answers
			after := time.Duration(0)
			if tt.state == "working" {
				// Still for StuckWorking, hooks and screen both
				w.Since, w.Active, w.screen = o.ago(5*time.Hour), o.ago(5*time.Hour), "s1"
				if got, _ := o.round(0, w); got != "" {
					t.Fatalf("first sight: %q", got)
				}
				after = StuckWorking
			}
			if got, _ := o.round(after, w); got != tt.want {
				t.Errorf("stuck note = %q, want %q", got, tt.want)
			}
		})
	}
}

// agy tells of no prompt, and Codex of none it goes on to run: their screens do.
func TestPermissionOpen(t *testing.T) {
	const prompt = `{"tool":"Bash","command":"ls"}`
	agy := func(name string) string {
		shot, err := os.ReadFile("../screen/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(shot), `\x1b`, "\x1b")
	}
	old, fresh := "1", strconv.FormatInt(time.Now().Unix(), 10)
	for _, tt := range []struct {
		name, command, state, since, question, screen string
		want                                          bool
	}{
		{"agy working on a prompt", "agy", "working", old, "", agy("agy-permission.txt"), true},
		{"agy working", "agy", "working", old, "", agy("agy-idle.txt"), false},
		{"codex, a prompt open", "codex", "waiting", old, "", "  Would you like to run it?\n› 1. Yes, proceed\n  2. No\n", true},
		{"codex, working on a prompt", "codex", "working", old, "", "  Would you like to run it?\n› 1. Yes, proceed\n  2. No\n", true},
		{"claude, just asked, not drawn yet", "claude", "waiting", fresh, prompt, "────────────────────\n❯ \n────────────────────\n  ? for shortcuts\n", true},
		{"claude working, nothing asked", "claude", "working", old, "", "1. a list it prints\n", false},
		{"opencode, a permission request", "opencode", "waiting", old, `{"tool":"shell","command":"ls"}`, "", true},
		{"opencode, its question tool's form", "opencode", "waiting", old, `{"tool":"question","questions":[{"question":"Which?"}]}`, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tmux.NewFake(func([]string) (string, error) { return tt.screen, nil })
			st := control.Status{Command: tt.command, StateCmd: tt.command, State: tt.state, Since: tt.since, WaitingFor: agent.PermissionPrompt}
			if got, err := PermissionOpen(c, "%1", tt.question, st); got != tt.want || err != nil {
				t.Errorf("%v, %v", got, err)
			}
		})
	}
	failing := tmux.NewFake(func([]string) (string, error) { return "", errors.New("no screen") })
	if _, err := PermissionOpen(failing, "%1", prompt, control.Status{Command: "claude", StateCmd: "claude", State: agent.Waiting, Since: old}); err == nil {
		t.Error("no error for a screen it can't read")
	}
}
