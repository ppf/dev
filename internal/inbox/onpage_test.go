package inbox

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

// pageRig is a worker app-w under boss-app, under the Manager or not, its coordinators at work: their notes wait.
type pageRig struct {
	*watchRig
	t    *testing.T
	base time.Time
}

func newPageRig(t *testing.T, managed bool) *pageRig {
	t.Helper()
	r := &pageRig{t: t, base: time.Unix(1700000000, 0)}
	panes := []watchPane{
		makeWatchPane("boss-app", "$1", "%2", "1", "", agent.Working, "", r.ts(0), ""),
		makeWatchPane("app-w", "$2", "%3", "", "boss-app", agent.Working, "", r.ts(0), ""),
	}
	if managed {
		panes = append(panes, makeWatchPane(Manager, "$0", "%1", "1", "", agent.Working, "", r.ts(0), ""))
	}
	r.watchRig = newWatchRig(t, panes)
	captureFallback(t, r.watchRig)
	return r
}

func (r *pageRig) ts(d time.Duration) string { return strconv.FormatInt(r.base.Add(d).Unix(), 10) }

func (r *pageRig) clock(d time.Duration) control.Clock {
	return control.Clock{Now: func() time.Time { return r.base.Add(d) }, Sleep: func(time.Duration) {}}
}

// asks has the agent of pane wait on a prompt from at on, which its hook says the user can answer on the page.
func (r *pageRig) asks(pane string, at time.Duration) {
	r.t.Helper()
	p := r.byID[pane]
	p["@agent_state"], p["@agent_waiting_for"], p["@agent_since"] = agent.Waiting, agent.PermissionPrompt, r.ts(at)
	if err := WorkerHook(r.client, r.clock(at), pane, []byte(`{"hook_event_name":"Notification","notification_type":"permission_prompt",`+
		`"message":"Claude needs your permission","`+OnPageField+`":"1"}`)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *pageRig) watch(pane string, at time.Duration) {
	r.t.Helper()
	if err := Watch(r.client, r.clock(at), pane); err != nil {
		r.t.Fatal(err)
	}
}

func (r *pageRig) box(pane string) Box {
	r.t.Helper()
	b, ok, err := Here(r.client, pane)
	if !ok || err != nil {
		r.t.Fatalf("no inbox in %s: %v", pane, err)
	}
	return b.Box
}

// took is the lines of the notes taken from the inbox of the boss in pane.
func (r *pageRig) took(pane string) []string {
	r.t.Helper()
	bt, err := r.box(pane).Take()
	if err != nil {
		r.t.Fatal(err)
	}
	var lines []string
	for _, n := range bt.Notes {
		lines = append(lines, n.String())
	}
	return lines
}

func (r *pageRig) want(what string, got []string, want ...string) {
	r.t.Helper()
	if !slices.Equal(got, want) {
		r.t.Errorf("%s:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

const (
	boxBack       = "────────────────────\n❯ \n────────────────────\n" // Claude's input box
	pageFirstNote = "app-w (boss-app's worker) needs a decision: Claude needs your permission; " + onPage +
		", and send-keys only a pick they give you to app-w yourself (its boss leaves it to you)"
	pageAskNote = "app-w (boss-app's worker) stuck: still not answered on the /manager page after 30s; ask the user, " +
		"then send-keys only their pick to app-w yourself (its boss leaves it to you)"
	plainFirstNote = "app-w (boss-app's worker) needs a decision: Claude needs your permission; ask the user, " +
		"then send-keys only their pick to app-w yourself (its boss leaves it to you)"
)

// A prompt the page has is the Manager's to ask about PageWait later, once, whatever it still has unread; then its
// 3-minute reminder comes as for any other.
func TestOnPageManagerAsksSoon(t *testing.T) {
	r := newPageRig(t, true)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.watch("%2", time.Second+PageWait-time.Second)
	r.want("the Manager before PageWait", r.took("%1"), pageFirstNote)
	for d := range 3 {
		r.watch("%2", time.Second+PageWait+time.Duration(d)*15*time.Second)
	}
	r.want("the Manager after PageWait", r.took("%1"), pageAskNote)
	const leave = "; " + leaveToManager
	r.want("the boss", r.took("%2"), "app-w needs a decision: Claude needs your permission"+leave,
		"app-w stuck: still not answered on the /manager page after 30s"+leave)
	for range 2 {
		r.watch("%2", time.Second+StuckDecision)
	}
	r.want("the Manager after 3 minutes", r.took("%1"), "app-w (boss-app's worker) stuck: waiting on a decision for 3m, unanswered; "+
		"ask the user, then send-keys only their pick to app-w yourself (its boss leaves it to you)")
}

// The first note still unread holds back no ask and stays as it is: another wait's, it is of a prompt already answered.
func TestOnPageFirstNoteUnread(t *testing.T) {
	r := newPageRig(t, true)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.byID["%3"]["@agent_state"] = agent.Working
	r.asks("%3", 20*time.Second)
	r.watch("%2", time.Second+PageWait)
	r.want("the second wait, 11 seconds old", r.took("%1"), pageFirstNote, pageFirstNote)

	r = newPageRig(t, true)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.watch("%2", time.Second+PageWait)
	r.want("one wait, its first note unread", r.took("%1"), pageFirstNote, pageAskNote)
}

// A prompt answered within PageWait is asked about by no one, nor one the terminal answered with no hook.
func TestOnPageAnswered(t *testing.T) {
	r := newPageRig(t, true)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.took("%1")
	r.captures["%3"] = boxBack
	r.byID["%3"]["@agent_state"] = agent.Working
	r.watch("%2", time.Second+PageWait)
	r.want("answered", r.took("%1"))
	// The next prompt, one the page doesn't have, waits its 3 minutes as any other
	r.captures["%3"] = ""
	r.took("%2")
	p := r.byID["%3"]
	p["@agent_state"], p["@agent_since"] = agent.Waiting, r.ts(40*time.Second)
	r.watch("%2", 40*time.Second+2*PageWait)
	r.want("a later prompt", slices.Concat(r.took("%1"), r.took("%2")))

	r = newPageRig(t, true)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.took("%1")
	r.captures["%3"] = boxBack
	r.watch("%2", time.Second+PageWait)
	r.want("Esc in the terminal", r.took("%1"))
	r.captures["%3"] = ""
	r.byID["%3"]["@agent_state"], r.byID["%3"]["@agent_waiting_for"] = agent.Working, ""
	r.watch("%2", time.Second+2*PageWait)
	r.want("Esc in the terminal, later half-drawn", r.took("%1"))
}

// No Manager over the boss: it is the one to ask, PageWait later.
func TestOnPageBossAsksSoon(t *testing.T) {
	r := newPageRig(t, false)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.want("at once", r.took("%2"), "app-w needs a decision: Claude needs your permission; "+onPage)
	r.watch("%2", time.Second+PageWait)
	r.want("after PageWait", r.took("%2"), "app-w stuck: still not answered on the /manager page after 30s: ask the user now")
}

// A boss's own prompt: the Manager's rounds time it.
func TestOnPageBossOwnPrompt(t *testing.T) {
	r := newPageRig(t, true)
	r.byID["%2"]["@dev_started_by"] = Manager
	r.watch("%1", 0)
	r.took("%1")
	r.asks("%2", time.Second)
	r.want("at once", r.took("%1"), "boss-app needs a decision: Claude needs your permission; "+onPage)
	r.watch("%1", time.Second+PageWait)
	r.want("after PageWait", r.took("%1"), "boss-app stuck: still not answered on the /manager page after 30s: ask the user now")
}

// A tool run alongside the prompt ends, or the turn with a background one's prompt open: recorded at work or idle, the
// prompt is asked about all the same, until Claude's input box is back.
func TestOnPageStateMovedOn(t *testing.T) {
	const dialog = "────────────────────────────────────────\n Bash command\n\n   make clean\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
	for _, tt := range []struct {
		name, state string
		at          time.Duration // when the state moved on
	}{
		{"at work", agent.Working, 10 * time.Second},
		{"at work, in the second the prompt was recorded", agent.Working, time.Second},
		{"idle", agent.Idle, 10 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newPageRig(t, true)
			moveOn := func(at time.Duration) {
				p := r.byID["%3"]
				p["@agent_state"], p["@agent_waiting_for"], p["@agent_since"] = tt.state, "", r.ts(at)
				if tt.state == agent.Idle {
					if err := WorkerHook(r.client, r.clock(at), "%3", []byte(`{"hook_event_name":"Stop"}`)); err != nil {
						t.Fatal(err)
					}
				}
			}
			r.watch("%2", 0)
			r.asks("%3", time.Second)
			r.took("%1")
			moveOn(tt.at)
			r.captures["%3"] = dialog
			r.watch("%2", 15*time.Second)
			r.captures["%3"] = "" // a screen half drawn
			r.watch("%2", time.Second+PageWait)
			r.want("the prompt still open", r.took("%1"), pageAskNote)

			// Answered before PageWait: the next prompt, drawn but not recorded yet, isn't the one the page had
			r.captures["%3"] = boxBack
			r.watch("%2", 60*time.Second)
			r.asks("%3", 61*time.Second)
			r.took("%1")
			moveOn(65 * time.Second)
			r.watch("%2", 75*time.Second)
			r.captures["%3"] = dialog
			r.watch("%2", 61*time.Second+PageWait)
			r.want("the next prompt", r.took("%1"))
		})
	}
}

// The ask leaves the pane's note, what the prompt asks, for the 3-minute notification.
func TestOnPageKeepsPaneNote(t *testing.T) {
	r := newPageRig(t, true)
	calls := captureFallback(t, r.watchRig)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.watch("%2", time.Second+PageWait)
	r.watch("%2", time.Second+StuckDecision)
	if len(*calls) != 1 || (*calls)[0].msg != "Unanswered (3m): Claude needs your permission" {
		t.Errorf("notified %+v, want what the prompt asks", *calls)
	}
}

// A worker of a coordinator outside tmux: that one's to ask, the page or not.
func TestOnPageOutside(t *testing.T) {
	r := newPageRig(t, false)
	r.byID["%3"]["@dev_started_outside"] = "1"
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.watch("%2", time.Second+PageWait)
	r.want("outside", r.took("%2"), "app-w needs a decision: Claude needs your permission; "+leaveIt)
}

// Only the boss's Watch has a page's prompt asked: without a round of late, no note leaves the prompt to the page.
func TestOnPageNeedsWatch(t *testing.T) {
	r := newPageRig(t, true)
	r.asks("%3", time.Second)
	r.want("no round yet", r.took("%1"), plainFirstNote)
	r.watch("%2", 2*time.Second)
	r.asks("%3", 2*time.Second+watchedWithin)
	r.want("a round just within", r.took("%1"), pageFirstNote)
	r.asks("%3", 3*time.Second+watchedWithin)
	r.want("the last round too long ago", r.took("%1"), plainFirstNote)
}

// The previews closed just after a round: no round is to come, so the prompt is asked at once.
func TestOnPageNeedsWatcher(t *testing.T) {
	dead, err := strconv.Atoi(deadPID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		pid  int
	}{
		{"dead", dead},
		{"zero", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newPageRig(t, true)
			r.watch("%2", 0)
			if err := r.box("%2").update(func(s *state) error { s.Watcher = tt.pid; return nil }); err != nil {
				t.Fatal(err)
			}
			r.asks("%3", 5*time.Second)
			r.want("the previews closed", r.took("%1"), plainFirstNote)
		})
	}
}

// A worker whose prompt came after a round listed the panes is asked about by the next ones: that round keeps its record.
func TestOnPagePromptDuringRound(t *testing.T) {
	for _, tt := range []struct {
		name  string
		asked bool // a worker of its name asked before and closed
	}{{"a new worker", false}, {"one of a closed worker's name", true}} {
		t.Run(tt.name, func(t *testing.T) {
			r := newPageRig(t, true)
			r.watch("%2", 0)
			if tt.asked {
				r.asks("%3", time.Second)
				r.took("%1")
			}
			all := r.panes
			r.panes = slices.DeleteFunc(slices.Clone(all), func(p watchPane) bool { return p["pane_id"] == "%3" })
			lists := 0
			c := tmux.NewFake(func(args []string) (string, error) {
				out, err := r.client.Run(args...)
				if args[0] == "list-panes" && slices.Contains(args, "-a") {
					if lists++; lists == 2 { // the first is retryOutages'
						r.panes = all
						r.asks("%3", 15*time.Second)
					}
				}
				return out, err
			})
			if err := Watch(c, r.clock(15*time.Second), "%2"); err != nil {
				t.Fatal(err)
			}
			r.want("at once", r.took("%1"), pageFirstNote)
			r.watch("%2", 15*time.Second+PageWait)
			r.want("after PageWait", r.took("%1"), pageAskNote)
		})
	}
}

// A closed worker's record goes with the next round.
func TestWatchPrunesClosedWorker(t *testing.T) {
	r := newPageRig(t, true)
	r.watch("%2", 0)
	r.asks("%3", time.Second)
	r.panes = slices.DeleteFunc(r.panes, func(p watchPane) bool { return p["pane_id"] == "%3" })
	r.watch("%2", 15*time.Second)
	if ws, err := r.box("%2").workers(); err != nil || ws["app-w"] != nil {
		t.Errorf("the closed worker's record: %+v, %v", ws["app-w"], err)
	}
}

// A teammate's prompt, which Watch passes over, is asked at once.
func TestOnPageTeammate(t *testing.T) {
	r := newPageRig(t, false)
	mate := makeWatchPane("app-w", "$2", "%4", "", "boss-app", agent.Working, "", r.ts(0), "")
	r.panes, r.byID["%4"] = append(r.panes, mate), mate
	r.watch("%2", 0)
	r.asks("%4", time.Second)
	r.want("a teammate's", r.took("%2"), "app-w (%4) needs a decision: Claude needs your permission")
}

// A note for a closed Manager reaches one whose inbox times no page's wait: it has it ask at once.
func TestOnPagePending(t *testing.T) {
	r := newSureRig(t, agent.Claude)
	r.keep(Note{Worker: "boss-app", Kind: Decision, Key: "k", Text: "allow Bash: ls", OnPage: true})
	if notes := r.state().Notes; len(notes) != 1 || notes[0].OnPage {
		t.Errorf("drained %+v, want the note without the page", notes)
	}
}
