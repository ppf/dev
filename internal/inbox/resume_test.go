package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

// resumeRig fakes a worker pane: its hook state, @dev_resumes and screen; it records the other commands
// and the pasted text.
type resumeRig struct {
	state, waitingFor, prompts, resumes, screen string
	cmds                                        []string
	pasted                                      string
	pasteErr                                    error
}

func (r *resumeRig) client() *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			if strings.Contains(args[len(args)-1], OptResumes) {
				return r.resumes + "\n", nil
			}
			return tmux.FormatRow("claude", r.state, "claude", r.prompts, r.waitingFor, "50", "", ""), nil
		case "capture-pane":
			return r.screen, nil
		case "load-buffer":
			b, err := os.ReadFile(args[3])
			r.pasted = string(b)
			return "", err
		}
		r.cmds = append(r.cmds, strings.Join(args, " "))
		if args[0] == "paste-buffer" {
			return "", r.pasteErr
		}
		return "", nil
	})
}

func TestResume(t *testing.T) {
	rule := strings.Repeat("─", 40)
	empty := rule + "\n❯ \n" + rule + "\n"
	now := time.Unix(10_000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	due, later := strconv.FormatInt(now.Add(-time.Second).Unix(), 10), strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	tests := []struct {
		name                  string
		rig                   resumeRig
		at                    string
		resumed, sent, unsets bool
		session               string
	}{
		{"due, idle", resumeRig{state: "idle", prompts: "4", screen: empty}, due, true, true, true, "s1"},
		{"due, sat idle (idle reminder)", resumeRig{state: "waiting", waitingFor: "idle_prompt", prompts: "4", screen: empty}, due, true, true, true, "s1"},
		{"not due", resumeRig{state: "idle", prompts: "4", screen: empty}, later, false, false, false, "s1"},
		{"a draft in the box waits", resumeRig{state: "idle", prompts: "4", screen: rule + "\n❯ half a thought\n" + rule + "\n"}, due, false, false, false, "s1"},
		{"prompted by hand since", resumeRig{state: "idle", prompts: "5", screen: empty}, due, false, false, true, "s1"},
		{"working", resumeRig{state: "working", prompts: "4", screen: empty}, due, false, false, true, "s1"},
		{"on a decision", resumeRig{state: "waiting", waitingFor: "permission_prompt", prompts: "4", screen: empty}, due, false, false, true, "s1"},
		{"another conversation since", resumeRig{state: "idle", prompts: "4", screen: empty}, due, false, false, true, "s2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.rig
			r.resumes = "1"
			resumed, err := resume(r.client(), clk, paneRow{Pane: "%1", ResumeAt: tt.at, ResumePrompts: "4", Resumes: "1", AgentSession: tt.session, ResumeSession: "s1"})
			if err != nil || resumed != tt.resumed {
				t.Errorf("resume = %v, %v; want %v", resumed, err, tt.resumed)
			}
			if sent := r.pasted == ResumePrompt; sent != tt.sent {
				t.Errorf("sent = %v (pasted %q), want %v", sent, r.pasted, tt.sent)
			}
			unset := slices.ContainsFunc(r.cmds, func(c string) bool { return strings.Contains(c, "set-option -pu -t %1 "+OptResumeAt) })
			if unset != tt.unsets {
				t.Errorf("schedule dropped = %v, want %v; cmds %q", unset, tt.unsets, r.cmds)
			}
			counted := slices.ContainsFunc(r.cmds, func(c string) bool { return strings.HasPrefix(c, "set-option -p -t %1 "+OptResumes+" 2 ") })
			if counted != tt.sent {
				t.Errorf("counted = %v, want %v; cmds %q", counted, tt.sent, r.cmds)
			}
		})
	}
}

// A resume prompt that fails puts the schedule back for the next round.
func TestResumePromptFails(t *testing.T) {
	rule := strings.Repeat("─", 40)
	now := time.Unix(10_000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	r := &resumeRig{state: "idle", prompts: "4", screen: rule + "\n❯ \n" + rule + "\n", pasteErr: errors.New("no pane")}
	resumed, err := resume(r.client(), clk, paneRow{Pane: "%1", ResumeAt: "9000", ResumePrompts: "4", ResumeSession: "s1", AgentSession: "s1"})
	restore := "set-option -p -t %1 " + OptResumes + " 0 ; set-option -p -t %1 " + OptResumeAt + " 9000 ; set-option -p -t %1 " + OptResumePrompts +
		" 4 ; set-option -p -t %1 " + OptResumeSession + " s1"
	if resumed || err == nil || !slices.Contains(r.cmds, restore) {
		t.Errorf("resume = %v, %v; want an error and the schedule back; cmds %q", resumed, err, r.cmds)
	}
}

func TestScheduleResume(t *testing.T) {
	now := time.Date(2026, 10, 20, 18, 30, 0, 0, mustZone(t, "Europe/Warsaw"))
	limit := `{"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"You've hit your session limit · resets 7:10pm (Europe/Warsaw)"}`
	bare := `{"hook_event_name":"StopFailure","error":"rate_limit"}`
	schedule := "set-option -p -t %1 " + OptResumeAt + " " + strconv.FormatInt(time.Date(2026, 10, 20, 19, 11, 0, 0, now.Location()).Unix(), 10) +
		" ; set-option -pF -t %1 " + OptResumePrompts + " #{@agent_prompts} ; set-option -pF -t %1 " + OptResumeSession + " #{@agent_session}"
	rule := strings.Repeat("─", 40)
	tests := []struct {
		name, input, screen, resumes string
		note                         string
		cmds                         []string
	}{
		{"from the hook's message", limit, "", "", "dev resumes it at 19:11", []string{schedule}},
		{"from the screen", bare, "\x1b[1m⎿  You've hit your session limit · resets 7:10pm (Europe/Warsaw)\x1b[0m\n", "", "dev resumes it at 19:11", []string{schedule}},
		{"no reset", bare, "⎿  You've hit your monthly spend limit.\n", "", "no reset time read, not resuming it", nil},
		{"resumed too often", limit, "", "3", "resumed 3 times in a row, not resuming it again",
			[]string{"set-option -pu -t %1 " + OptResumeAt + " ; set-option -pu -t %1 " + OptResumePrompts + " ; set-option -pu -t %1 " + OptResumeSession}},
		{"an earlier limit's reset further up", bare, "⎿  You've hit your session limit · resets 3pm (Europe/Warsaw)\n\n⏺ Done.\n\n❯ go on\n⏺ Working.\n⎿  You've hit your monthly spend limit.\n\n" + rule + "\n❯ \n" + rule + "\n",
			"", "no reset time read, not resuming it", nil},
		{"another error", `{"hook_event_name":"StopFailure","error":"server_error","last_assistant_message":"resets 7:10pm"}`, "", "", "", nil},
		{"a finished turn", `{"hook_event_name":"Stop"}`, "", "", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &resumeRig{screen: tt.screen, resumes: tt.resumes}
			note, err := scheduleResume(r.client(), now, "%1", []byte(tt.input))
			if err != nil || note != tt.note {
				t.Errorf("scheduleResume = %q, %v; want %q", note, err, tt.note)
			}
			if !slices.Equal(r.cmds, tt.cmds) {
				t.Errorf("cmds = %q, want %q", r.cmds, tt.cmds)
			}
		})
	}
}

// A reset on the other side of midnight is scheduled on its own day, and the note says the date.
func TestScheduleResumeAcrossMidnight(t *testing.T) {
	warsaw := mustZone(t, "Europe/Warsaw")
	for _, tt := range []struct {
		now, at     time.Time
		reset, note string
	}{
		{time.Date(2026, 10, 20, 0, 26, 0, 0, warsaw), time.Date(2026, 10, 19, 23, 58, 0, 0, warsaw), "11:57pm", "dev resumes it at Oct 19 23:58"},
		{time.Date(2026, 10, 20, 23, 55, 0, 0, warsaw), time.Date(2026, 10, 21, 0, 6, 0, 0, warsaw), "12:05am", "dev resumes it at Oct 21 00:06"},
	} {
		r := &resumeRig{}
		note, err := scheduleResume(r.client(), tt.now, "%1", []byte(`{"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"resets `+tt.reset+`"}`))
		schedule := "set-option -p -t %1 " + OptResumeAt + " " + strconv.FormatInt(tt.at.Unix(), 10) + " "
		if err != nil || note != tt.note || len(r.cmds) != 1 || !strings.HasPrefix(r.cmds[0], schedule) {
			t.Errorf("resets %s: %q, %v, cmds %q; want %q, cmds starting %q", tt.reset, note, err, r.cmds, tt.note, schedule)
		}
	}
}

// A resume holds the boss's inbox and a failure's notification only while it is still to come and someone is there to
// resume it: the boss above, after a model outage a boss's own previews too.
func TestResumeAhead(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Unix(10_000, 0)
	for _, tt := range []struct {
		name, at, outageAt, outageSent, prompts, session, herd, startedBy, off string
		want                                                                   bool
	}{
		{"ahead", "10060", "", "", "4", "s1", "1", "boss-hq", "", true},
		{"in its grace", "9941", "", "", "4", "s1", "1", "boss-hq", "", true},
		{"due", "9940", "", "", "4", "s1", "1", "boss-hq", "", false},
		{"none", "", "", "", "4", "s1", "1", "boss-hq", "", false},
		{"prompted since", "10060", "", "", "5", "s1", "1", "boss-hq", "", false},
		{"another conversation", "10060", "", "", "4", "s2", "1", "boss-hq", "", false},
		{"no boss above", "10060", "", "", "4", "s1", "1", "", "", false},
		{"its boss's inbox off", "10060", "", "", "4", "s1", "1", "boss-hq", "off", false},
		{"outage: worker", "", "10060", "", "4", "s1", "", "boss-hq", "", true},
		{"outage: worker, in its grace", "", "9941", "", "4", "s1", "", "boss-hq", "", true},
		{"outage: worker, its retry never came", "", "9940", "", "4", "s1", "", "boss-hq", "", false},
		{"outage: worker, its boss's inbox off", "", "10060", "", "4", "s1", "", "boss-hq", "off", false},
		{"outage: worker, prompted since", "", "10060", "", "5", "s1", "", "boss-hq", "", false},
		{"outage: the manager", "", "10060", "", "4", "s1", "1", "", "", true},
		{"outage: the manager, its retry never came", "", "9940", "", "4", "s1", "1", "", "", false},
		{"outage: the manager, prompted since", "", "10060", "", "5", "s1", "1", "", "", false},
		{"outage: the manager, cleared since", "", "10060", "", "4", "s2", "1", "", "", false},
		{"outage: being sent", "", "", "10000", "4", "s1", "1", "", "", true},
		{"outage: being sent, its hook counted it", "", "", "10000", "5", "s1", "1", "", "", false},
		{"outage: sent, its hook never came", "", "", "9940", "4", "s1", "1", "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tmux.NewFake(func(args []string) (string, error) {
				switch f := args[len(args)-1]; {
				case strings.Contains(f, "@dev_resume_at"):
					return tmux.FormatRow(tt.at, tt.prompts, "4", tt.session, "s1", tt.outageAt, "4", "s1", tt.outageSent, tt.herd), nil
				case strings.Contains(f, "@dev_started_by"):
					return tmux.FormatRow(tt.startedBy, "boss-app", "", "", "", "", "1"), nil
				}
				return tmux.FormatRow("$1", "1700000000", "boss-hq", "1", tt.off, "/tmp/tmux-1/default"), nil
			})
			if got, err := resumeAhead(c, "%1", now); got != tt.want || err != nil {
				t.Errorf("resumeAhead = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestWake(t *testing.T) {
	rule := strings.Repeat("─", 40)
	empty := rule + "\n❯ \n" + rule + "\n"
	now := time.Unix(10_000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	due, later := strconv.FormatInt(now.Add(-time.Second).Unix(), 10), strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	tests := []struct {
		name                     string
		rig                      resumeRig
		until, prompts, setAt    string
		woke, held, sent, unsets bool
	}{
		{"due, idle", resumeRig{state: "idle", screen: empty}, due, "4", "4", true, false, true, true},
		{"due, sat idle (idle reminder)", resumeRig{state: "waiting", waitingFor: "idle_prompt", screen: empty}, due, "4", "4", true, false, true, true},
		{"restored: prompts not compared", resumeRig{state: "idle", screen: empty}, due, "1", "", true, false, true, true},
		{"not due", resumeRig{state: "idle", screen: empty}, later, "4", "4", false, true, false, false},
		{"prompted since it was set", resumeRig{state: "idle", screen: empty}, later, "5", "4", false, false, false, true},
		{"due, on a decision", resumeRig{state: "waiting", waitingFor: "permission_prompt", screen: empty}, due, "4", "4", false, false, false, true},
		{"due, working (its own background wait)", resumeRig{state: "working", screen: empty}, due, "4", "4", false, false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.rig
			r.prompts = tt.prompts
			woke, held, err := wake(r.client(), clk, paneRow{Pane: "%1", Prompts: tt.prompts, WaitUntil: tt.until, WaitReason: "Codex limit resets", WaitPrompts: tt.setAt})
			if err != nil || woke != tt.woke || held != tt.held {
				t.Errorf("wake = %v, %v, %v; want %v, %v", woke, held, err, tt.woke, tt.held)
			}
			want := "Your planned wait until " + wait.Clock(now.Add(-time.Second), now) + " (Codex limit resets) is over: continue where you left off."
			if sent := r.pasted == want; sent != tt.sent {
				t.Errorf("sent = %v (pasted %q), want %v", sent, r.pasted, tt.sent)
			}
			unset := slices.ContainsFunc(r.cmds, func(c string) bool { return strings.HasPrefix(c, "set-option -pu -t %1 "+wait.OptUntil) })
			if unset != tt.unsets {
				t.Errorf("wait dropped = %v, want %v; cmds %q", unset, tt.unsets, r.cmds)
			}
		})
	}
}

// A wake prompt that fails puts the wait back for the next round, no longer held (muting nothing).
func TestWakePromptFails(t *testing.T) {
	rule := strings.Repeat("─", 40)
	now := time.Unix(10_000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	r := &resumeRig{state: "idle", prompts: "4", screen: rule + "\n❯ \n" + rule + "\n", pasteErr: errors.New("no pane")}
	woke, held, err := wake(r.client(), clk, paneRow{Pane: "%1", Prompts: "4", WaitUntil: "9000", WaitReason: "x", WaitPrompts: "4"})
	restore := "set-option -p -t %1 " + wait.OptUntil + " 9000 ; set-option -p -t %1 " + wait.OptReason + " x ; set-option -p -t %1 " + wait.OptPrompts + " 4"
	if woke || held || err == nil || !slices.Contains(r.cmds, restore) {
		t.Errorf("wake = %v, %v, %v; want an error and the wait back; cmds %q", woke, held, err, r.cmds)
	}
}

// Due, a draft in the input box keeps the wait for the next round with errDraft, no longer held; a prompt since the
// round's list-panes (its turn over) drops it without a wake.
func TestWakeDueEdges(t *testing.T) {
	rule := strings.Repeat("─", 40)
	now := time.Unix(10_000, 0)
	clk := control.Clock{Now: func() time.Time { return now }, Sleep: func(time.Duration) {}}
	draft := &resumeRig{state: "idle", prompts: "4", screen: rule + "\n❯ half a thought\n" + rule + "\n"}
	woke, held, err := wake(draft.client(), clk, paneRow{Pane: "%1", Prompts: "4", WaitUntil: "9000", WaitReason: "x", WaitPrompts: "4"})
	if woke || held || !errors.Is(err, errDraft) || draft.pasted != "" || len(draft.cmds) > 0 {
		t.Errorf("draft: wake = %v, %v, %v; cmds %q, pasted %q; want errDraft, the wait kept", woke, held, err, draft.cmds, draft.pasted)
	}
	since := &resumeRig{state: "idle", prompts: "5", screen: rule + "\n❯ \n" + rule + "\n"}
	woke, held, err = wake(since.client(), clk, paneRow{Pane: "%1", Prompts: "4", WaitUntil: "9000", WaitReason: "x", WaitPrompts: "4"})
	if woke || held || err != nil || since.pasted != "" || !slices.ContainsFunc(since.cmds, func(c string) bool { return strings.HasPrefix(c, "set-option -pu -t %1 "+wait.OptUntil) }) {
		t.Errorf("prompted since list-panes: wake = %v, %v, %v; cmds %q, pasted %q; want the wait dropped, no wake", woke, held, err, since.cmds, since.pasted)
	}
}

func TestHandleCodexRateLimit(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 6, 21, 50, 0, 0, loc)
	wantReset := time.Date(2026, 12, 7, 2, 29, 0, 0, loc)

	withoutDialog := "■ You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage\nto purchase more credits or try again at Dec 7th, 2026 2:29 AM.\n\n› Ask Codex to do anything\n\n  5h 0% left · weekly 84% left\n"
	withDialog := "■ You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage\nto purchase more credits or try again at Dec 7th, 2026 2:29 AM.\n\n  Approaching rate limits\n  Switch to gpt-6-luna for lower credit usage?\n› 1. Switch to gpt-6-luna                   Fast and affordable model for easier tasks.\n  2. Keep current model\n  3. Keep current model (never show again)  Hide future rate limit reminders about switching models\n  enter select · esc back\n"

	tests := []struct {
		name      string
		screen    string
		projects  string
		agyCache  string
		wantNext  string
		wantReset bool
	}{
		{
			name:      "without dialog falls back to agy (gemini)",
			screen:    withoutDialog,
			projects:  "[[project]]\nname = \"dev\"\npath = \"/dev\"\nagents = [\"codex\", \"agy\"]\n",
			agyCache:  `{"fetched_at":"2026-12-06T20:49:00Z","pools":{"agy-gemini":{"remaining_pct":80,"known":true},"agy-claude":{"remaining_pct":90,"known":true}}}`,
			wantNext:  "next: agy (gemini)",
			wantReset: true,
		},
		{
			name:      "with dialog and gemini out falls back to claude",
			screen:    withDialog,
			projects:  "[[project]]\nname = \"dev\"\npath = \"/dev\"\nagents = [\"codex\", \"agy\"]\n",
			agyCache:  `{"fetched_at":"2026-12-06T20:49:00Z","pools":{"agy-gemini":{"remaining_pct":0,"known":true},"agy-claude":{"remaining_pct":90,"known":true}}}`,
			wantNext:  "next: claude",
			wantReset: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := testBox(t) // sets XDG_STATE_HOME to a fresh temp dir
			stateDir := os.Getenv("XDG_STATE_HOME")
			cfgDir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", cfgDir)
			t.Setenv("CODEX_HOME", t.TempDir())
			devState := filepath.Join(stateDir, "dev")
			devCfg := filepath.Join(cfgDir, "dev")
			if err := os.MkdirAll(devState, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(devCfg, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(devCfg, "projects.toml"), []byte(tt.projects), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(devState, "quota-cache.json"), []byte(tt.agyCache), 0o600); err != nil {
				t.Fatal(err)
			}

			b := Boss{Name: "boss-dev", Box: box}
			var paneNote string
			state := "working"
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "display-message":
					return tmux.FormatRow("codex", state, "codex", "3", "", "50", "", "50"), nil
				case "capture-pane":
					return tt.screen, nil
				case "if-shell":
					state = "idle"
					return "", nil
				case "set-option":
					if len(args) >= 6 && args[4] == OptNote {
						paneNote = args[5]
					}
					return "", nil
				}
				return "", nil
			})
			row := paneRow{Session: "dev-fix", Project: "dev", Pane: "%2", Command: "codex", State: "working", StateCmd: "codex", Prompts: "3", Since: "50", Active: "50"}

			handled, err := handleCodexRateLimit(c, b, row, tt.screen, now)
			if err != nil || !handled {
				t.Fatalf("handleCodexRateLimit = %v, %v; want true, nil", handled, err)
			}
			if state != "idle" {
				t.Errorf("pane state = %q, want idle", state)
			}
			bt, err := box.Take()
			if err != nil || len(bt.Notes) != 1 {
				t.Fatalf("boss notes = %+v, %v; want 1 note", bt.Notes, err)
			}
			n := bt.Notes[0]
			if n.Kind != Failed || !strings.Contains(n.Text, "Dec 7 02:29") || !strings.Contains(n.Text, tt.wantNext) {
				t.Errorf("note = %+v; want Failed containing Dec 7 02:29 and %q", n, tt.wantNext)
			}
			if paneNote == "" || !strings.Contains(paneNote, tt.wantNext) {
				t.Errorf("paneNote = %q, want %q", paneNote, tt.wantNext)
			}
			raw, err := os.ReadFile(filepath.Join(devState, "selector.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var e selector.Entry
			if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &e); err != nil {
				t.Fatalf("selector.jsonl: %v", err)
			}
			if e.Event != "rate_limit" || e.Agent != "codex" || e.ResetAt == nil || !e.ResetAt.Equal(wantReset) {
				t.Errorf("selector entry = %+v, want rate_limit codex reset %v", e, wantReset)
			}
			if cq := selector.ClaudeQuota(devState, now); cq.Known {
				t.Errorf("codex rate_limit poisoned ClaudeQuota: %+v", cq)
			}
		})
	}
}

func TestIsRateLimitError(t *testing.T) {
	for raw, want := range map[string]bool{
		`"rate_limit"`:                  true,
		`"quota exceeded"`:              true,
		`"{\"code\":429}"`:              true,
		`"RESOURCE_EXHAUSTED"`:          true,
		`"You've hit your usage limit"`: true,
		`"server_error"`:                false,
		`"ERROR"`:                       false,
		`""`:                            false,
	} {
		if got := isRateLimitError(json.RawMessage(raw)); got != want {
			t.Errorf("isRateLimitError(%s) = %v, want %v", raw, got, want)
		}
	}
}

// A Claude session's limit hit names its model, by which claude_on_fable knows a Fable one, and its account: another
// account's Fable stays on.
func TestLogRateLimitClaudeModel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Now()
	if f := selector.ReadFable(t.Context(), filepath.Join(dir, "dev"), now, false); f.Out {
		t.Fatalf("before a hit: %+v", f)
	}
	r := paneRow{Session: "dev-w", Command: "claude", Model: "fable"}
	if limited, err := logRateLimit(r.Session, r, json.RawMessage(`"rate_limit"`)); !limited || err != nil {
		t.Fatalf("logRateLimit = %v, %v", limited, err)
	}
	if f := selector.ReadFable(t.Context(), filepath.Join(dir, "dev"), now.Add(time.Minute), false); !f.Out || f.Note != "Fable limit hit: normal table" {
		t.Errorf("after a Fable session's hit: %+v; want out", f)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if f := selector.ReadFable(t.Context(), filepath.Join(dir, "dev"), now.Add(time.Minute), false); f.Out {
		t.Errorf("another account after that hit: %+v; want Fable on", f)
	}
}

// An OpenCode worker's failed turn at a limit (its bridge gives status, type and message) counts for its pool.
func TestLogRateLimitOpenCode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	r := paneRow{Session: "dev-o", Command: "opencode", Model: "gemini-4-hydrogen"}
	for _, other := range []string{`"server_error boom"`, `"500 server_error upstream id 7f429"`, `"context exceeds model quota"`, `"400 invalid_request prompt exceeds the model's token allowance"`} {
		if limited, err := logRateLimit(r.Session, r, json.RawMessage(other)); limited || err != nil {
			t.Fatalf("another error %s: %v, %v", other, limited, err)
		}
	}
	for _, limit := range []string{`"429 api too many requests"`, `"api_error rate limit exceeded"`, `"api You exceeded your current quota"`} {
		if limited, err := logRateLimit(r.Session, r, json.RawMessage(limit)); !limited || err != nil {
			t.Fatalf("a limit %s: %v, %v", limit, limited, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "dev", "selector.jsonl"))
	if err != nil || !strings.Contains(string(data), `"agent":"opencode"`) || strings.Count(string(data), "\n") != 3 {
		t.Fatalf("selector.jsonl = %q, %v", data, err)
	}
}

// A reset in the hour that comes twice as clocks go back is the first one, or the second once the first is over.
func TestResetTimeRepeatedHour(t *testing.T) {
	for _, tt := range []struct {
		zone, clock, date string
		first             time.Time // the first instant of clock; the second is an hour later
	}{
		{"Europe/Warsaw", "2:30am", "Oct 25", time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC)},
		{"America/New_York", "1:30am", "Nov 1", time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)},
	} {
		second := tt.first.Add(time.Hour)
		for _, c := range []struct {
			name      string
			now, want time.Time
		}{
			{"hours before", tt.first.Add(-3 * time.Hour), tt.first},
			{"minutes before the first", tt.first.Add(-20 * time.Minute), tt.first},
			{"in the first's minute", tt.first.Add(30 * time.Second), tt.first},
			{"after the first", tt.first.Add(20 * time.Minute), second},
			{"minutes before the second", second.Add(-10 * time.Minute), second},
			{"just past the second", second.Add(40 * time.Minute), second},
		} {
			for _, when := range []string{tt.clock, tt.date + " at " + tt.clock} {
				got, ok := ResetTime("resets "+when+" ("+tt.zone+")", c.now)
				if !ok || !got.Equal(c.want) {
					t.Errorf("%s, %s, %s = %v, %v; want %v", tt.zone, when, c.name, got.UTC(), ok, c.want)
				}
			}
		}
		dayBefore := tt.first.Add(-24 * time.Hour)
		got, ok := ResetTime("resets "+tt.clock+" ("+tt.zone+")", dayBefore)
		if !ok || !got.Equal(dayBefore) {
			t.Errorf("%s the day before = %v, %v; want %v", tt.zone, got.UTC(), ok, dayBefore)
		}
	}
}
