//go:build integration

package integration

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

const (
	outagePrompt = "Continue where you left off: your last turn stopped because the model could not be reached."
	outageAt     = "@dev_outage_at"
	outageCount  = "@dev_outage_tries"
	serverError  = `"hook_event_name":"StopFailure","error":"server_error"`
	turnStart    = `"hook_event_name":"UserPromptSubmit"`
	turnStop     = `"hook_event_name":"Stop"`
)

type outageRig struct {
	s       *server
	dir     string
	manager string
	boss    string
}

func newOutageRig(t *testing.T) outageRig {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	t.Setenv("XDG_STATE_HOME", state)
	r := outageRig{dir: dir, s: newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @dev_restored 1\n"+
		"set -g @resurrect-dir "+shellQuote(filepath.Join(dir, "resurrect"))+"\n", "DEV_PROOF=1", "XDG_STATE_HOME="+state)}
	r.manager = r.session(t, inbox.Manager, "", true, "")
	r.boss = r.session(t, "boss-app", inbox.Manager, true, "")
	return r
}

func (r outageRig) session(t *testing.T, name, parent string, boss bool, draft string) string {
	t.Helper()
	script := filepath.Join(r.dir, name+".sh")
	log := filepath.Join(r.dir, name+".log")
	writeFile(t, log, "")
	writeFile(t, script, "stty -echo\n"+stubBoss)
	r.s.T("new-session", "-d", "-s", name, "bash", script, draft, log)
	target := "=" + name + ":"
	if boss {
		r.s.T("set-option", "-t", target, "@dev_herd", "1")
	}
	if parent != "" {
		r.s.T("set-option", "-t", target, "@dev_started_by", parent)
	}
	pane := r.s.T("display-message", "-t", target, "-p", "#{pane_id}")
	waitFor(t, name+" box drawn", func() bool {
		return strings.Contains(r.s.T("capture-pane", "-p", "-t", pane), "❯")
	})
	r.hook(t, pane, "idle", `"hook_event_name":"SessionStart"`)
	r.hook(t, pane, "working", turnStart)
	return pane
}

func (r outageRig) hook(t *testing.T, pane, state, event string) {
	t.Helper()
	cmd := exec.Command(devBin, "state", state)
	cmd.Env = r.s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=1")
	cmd.Stdin = strings.NewReader(`{"session_id":"conversation-` + strings.TrimPrefix(pane, "%") + `",` + event + `}`)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if _, err := cmd.Output(); err != nil || stderr.Len() != 0 {
		t.Fatalf("dev state %s: %v, stderr %q", state, err, stderr.String())
	}
}

func (r outageRig) log(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir, name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (r outageRig) option(pane, key string) string {
	return r.s.T("show-options", "-pqv", "-t", pane, key)
}

func (r outageRig) watch(t *testing.T, pane string, at time.Time) {
	t.Helper()
	clk := control.Clock{Now: func() time.Time { return at }, Sleep: func(time.Duration) {}}
	if err := inbox.Watch(r.s.tmux, clk, pane); err != nil {
		t.Fatal(err)
	}
}

func (r outageRig) retryAt(t *testing.T, pane string) time.Time {
	t.Helper()
	n, err := strconv.ParseInt(r.option(pane, outageAt), 10, 64)
	if err != nil {
		t.Fatalf("pane %s retry: %v, note %q", pane, err, r.option(pane, inbox.OptNote))
	}
	return time.Unix(n, 0)
}

func (r outageRig) scheduled(t *testing.T, pane string, after time.Time, delay time.Duration) time.Time {
	t.Helper()
	at := r.retryAt(t, pane)
	if at.Unix() < after.Add(delay).Unix() || at.After(time.Now().Add(delay)) {
		t.Fatalf("pane %s retry at %s, want %s after failure, note %q", pane, at, delay, r.option(pane, inbox.OptNote))
	}
	if note := r.option(pane, inbox.OptNote); !strings.Contains(note, "dev tries again at ") || !strings.HasSuffix(note, at.Format("15:04")) {
		t.Fatalf("pane %s failed note %q, want retry time %s", pane, note, at.Format("15:04"))
	}
	return at
}

// ahead checks whether dev's retry counts as still to come, which holds back pane's inbox and, under a boss, its notification.
func (r outageRig) ahead(t *testing.T, pane string, want bool) {
	t.Helper()
	if got, err := inbox.ResumeAhead(r.s.tmux, pane, time.Now()); got != want || err != nil {
		t.Errorf("ResumeAhead(%s) = %v, %v; want %v", pane, got, err, want)
	}
}

// Nothing is above the manager: its own previews retry it, 5, 15 and 30 minutes after each failure in a row, then no more.
func TestOutageResumeManagerAndRetryBudget(t *testing.T) {
	r := newOutageRig(t)
	// The Manager's own previews keep ticking when the inbox is disabled.
	r.s.T("set-option", "-t", "="+inbox.Manager+":", "@dev_boss_inbox", "off")
	preview := r.s.T("split-window", "-t", r.manager, "-d", "-PF", "#{pane_id}", "sleep 600")
	for i, delay := range []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute} {
		start := time.Now()
		r.hook(t, r.manager, "idle", serverError)
		at := r.scheduled(t, r.manager, start, delay)
		check(t, "nothing an older dev would send", r.option(r.manager, inbox.OptResumeAt), "")
		r.ahead(t, r.manager, true)
		r.watch(t, preview, at.Add(-time.Second))
		check(t, "only earlier retries before the wait ends", r.log(t, inbox.Manager), strings.Repeat(outagePrompt+"\n", i))
		r.watch(t, preview, at)
		want := strings.Repeat(outagePrompt+"\n", i+1)
		waitFor(t, "manager prompt delivered", func() bool { return r.log(t, inbox.Manager) == want })
		check(t, "retry consumed", r.option(r.manager, outageAt), "")
		check(t, "retry count", r.option(r.manager, outageCount), strconv.Itoa(i+1))
		r.hook(t, r.manager, "working", turnStart+`,"prompt":`+strconv.Quote(outagePrompt))
	}
	r.hook(t, r.manager, "idle", serverError)
	check(t, "no fourth retry", r.option(r.manager, outageAt), "")
	r.ahead(t, r.manager, false)
	check(t, "final failure", r.option(r.manager, inbox.OptNote), "failed: server_error; dev tried again 3 times in a row and stopped trying")
	r.watch(t, preview, time.Now().Add(time.Hour))
	check(t, "only three retries", r.log(t, inbox.Manager), strings.Repeat(outagePrompt+"\n", 3))
	r.hook(t, r.manager, "working", turnStart+`,"prompt":"Resume manually"`)
	r.hook(t, r.manager, "idle", turnStop)
	check(t, "successful turn resets budget", r.option(r.manager, outageCount), "")
	r.hook(t, r.manager, "working", turnStart)
	start := time.Now()
	r.hook(t, r.manager, "idle", serverError)
	r.scheduled(t, r.manager, start, 5*time.Minute)
}

func TestOutageResumePermissionDraftAndCancellation(t *testing.T) {
	r := newOutageRig(t)
	for _, tt := range []struct {
		name, draft, event, nextState, nextEvent string
		want, keep, limit                        bool
	}{
		{name: "connection", event: `"hook_event_name":"StopFailure","error":"server_error","last_assistant_message":"API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"`, want: true},
		{name: "overload", event: `"hook_event_name":"StopFailure","error":"overloaded","last_assistant_message":"API Error: 529 Overloaded"`, want: true},
		{name: "overload_server_error", event: serverError + `,"last_assistant_message":"API Error: 529 Overloaded"`, want: true},
		{name: "invalid_request", event: `"hook_event_name":"StopFailure","error":"invalid_request","error_details":"connection error"`},
		{name: "authentication", event: `"hook_event_name":"StopFailure","error":"authentication_failed"`},
		{name: "cloud_credentials", event: `"hook_event_name":"StopFailure","error":"cloud_credential_error"`},
		{name: "usage_limit_resets", event: `"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"You've hit your session limit · resets 7:10pm (Europe/Warsaw)"`, limit: true},
		{name: "usage_limit", event: `"hook_event_name":"StopFailure","error":"rate_limit","last_assistant_message":"You've hit your individual spend limit"`},
		{name: "unclassified", event: `"hook_event_name":"StopFailure","error":"unknown","error_details":"something failed"`},
		{name: "normal_stop", event: turnStop + `,"last_assistant_message":"Connection error"`},
		{name: "permission", event: serverError, nextState: "waiting", nextEvent: `"hook_event_name":"Notification","notification_type":"permission_prompt"`},
		{name: "draft", event: serverError, draft: "in progress", keep: true},
		{name: "dialog", event: serverError, draft: "1. Yes\n  2. No", keep: true},
		{name: "user_writes", event: serverError, nextState: "working", nextEvent: turnStart + `,"prompt":"I will take over"`},
		{name: "boss_writes", event: serverError, nextState: "working", nextEvent: turnStart + `,"prompt":"Try a different task"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := r
			r.s = r.s.with(t)
			pane := r.session(t, tt.name, "boss-app", false, tt.draft)
			r.hook(t, pane, "idle", tt.event)
			if tt.nextEvent != "" {
				r.hook(t, pane, tt.nextState, tt.nextEvent)
			}
			if tt.limit {
				check(t, "no retry", r.option(pane, outageAt), "")
				if r.option(pane, inbox.OptResumeAt) == "" {
					t.Error("the usage limit's own resume isn't scheduled")
				}
				return
			}
			r.watch(t, r.boss, time.Now().Add(time.Hour))
			if tt.want {
				waitFor(t, "retry sent", func() bool { return r.log(t, tt.name) == outagePrompt+"\n" })
			} else {
				check(t, "no retry sent", r.log(t, tt.name), "")
			}
			if got := r.option(pane, outageAt) != ""; got != tt.keep {
				t.Errorf("retry still scheduled = %v, want %v", got, tt.keep)
			}
		})
	}
}

func TestOutageResumeConcurrentWatchers(t *testing.T) {
	r := newOutageRig(t)
	r.hook(t, r.boss, "idle", serverError)
	at := r.retryAt(t, r.boss)
	// The parent and the boss itself can see the same due retry before either sends it.
	captured := make(chan struct{}, 2)
	release := make(chan struct{})
	results := make(chan error, 2)
	deadline := time.After(5 * time.Second)
	for _, pane := range []string{r.manager, r.boss} {
		go func() {
			first := true
			c := tmux.NewFake(func(args []string) (string, error) {
				out, err := r.s.tmux.Run(args...)
				if first && strings.Join(args, " ") == "capture-pane -p -e -t "+r.boss {
					first = false
					captured <- struct{}{}
					<-release
				}
				return out, err
			})
			clk := control.Clock{Now: func() time.Time { return at }, Sleep: func(time.Duration) {}}
			results <- inbox.Watch(c, clk, pane)
		}()
	}
	for range 2 {
		select {
		case <-captured:
		case <-deadline:
			close(release)
			t.Fatal("both watches did not reach capture")
		}
	}
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "one retry delivered", func() bool { return strings.Contains(r.log(t, "boss-app"), outagePrompt) })
	check(t, "retry count shared across watches", r.option(r.boss, outageCount), "1")
	r.watch(t, r.manager, at.Add(time.Second))
	r.watch(t, r.boss, at.Add(time.Second))
	check(t, "only one prompt after later watches", r.log(t, "boss-app"), outagePrompt+"\n")
}

// A conversation cleared as the retry is taken doesn't get it.
func TestOutageResumeClearedAtClaim(t *testing.T) {
	r := newOutageRig(t)
	r.hook(t, r.boss, "idle", serverError)
	at := r.retryAt(t, r.boss)
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "if-shell" && strings.Contains(strings.Join(args, " "), "claimed") {
			r.s.T("set-option", "-p", "-t", r.boss, "@agent_session", "cleared")
		}
		return r.s.tmux.Run(args...)
	})
	if err := inbox.Watch(c, control.Clock{Now: func() time.Time { return at }, Sleep: func(time.Duration) {}}, r.manager); err != nil {
		t.Fatal(err)
	}
	check(t, "nothing sent", r.log(t, "boss-app"), "")
	check(t, "no try counted", r.option(r.boss, outageCount), "0")
}

// A running retry gets no other. A user's prompt that fails too goes on with the count.
func TestOutageResumeCount(t *testing.T) {
	r := newOutageRig(t)
	pane := r.session(t, "app-w", "boss-app", false, "")
	fail := func(delay time.Duration) time.Time {
		t.Helper()
		start := time.Now()
		r.hook(t, pane, "idle", serverError)
		return r.scheduled(t, pane, start, delay)
	}
	r.watch(t, r.boss, fail(5*time.Minute))
	waitFor(t, "retry sent", func() bool { return r.log(t, "app-w") == outagePrompt+"\n" })
	r.hook(t, pane, "working", turnStart)
	r.watch(t, r.boss, time.Now().Add(2*time.Hour))
	check(t, "a running retry gets no other", r.log(t, "app-w"), outagePrompt+"\n")

	fail(15 * time.Minute)
	r.hook(t, pane, "working", turnStart+`,"prompt":"mine"`)
	check(t, "the user's prompt cancels the retry", r.option(pane, outageAt), "")
	fail(15 * time.Minute)
	r.hook(t, pane, "idle", `"hook_event_name":"StopFailure","error":"invalid_request"`)
	check(t, "another failure cancels it", r.option(pane, outageAt), "")
	check(t, "and keeps the count", r.option(pane, outageCount), "1")
}

func (r outageRig) plan(pane string, until time.Time) {
	r.s.T("set-option", "-p", "-t", pane, "@dev_wait_until", strconv.FormatInt(until.Unix(), 10), ";",
		"set-option", "-p", "-t", pane, "@dev_wait_reason", "a job ends")
}

// A worker no boss is there to retry isn't told of a retry; a boss whose manager is gone is retried by its own previews.
func TestOutageResumeNoBoss(t *testing.T) {
	r := newOutageRig(t)
	lone := r.session(t, "app-lone", "boss-gone", false, "")
	r.hook(t, lone, "idle", serverError)
	check(t, "no retry without a boss", r.option(lone, outageAt)+r.option(lone, inbox.OptNote), "failed: server_error")

	r.s.T("kill-session", "-t", "="+inbox.Manager+":")
	r.plan(r.boss, time.Now().Add(time.Hour)) // the manager was to wake it
	r.hook(t, r.boss, "idle", serverError)
	r.watch(t, r.boss, r.retryAt(t, r.boss))
	waitFor(t, "sent by its own previews", func() bool { return r.log(t, "boss-app") == outagePrompt+"\n" })
}

// A planned wait's wake is the retry: one prompt, also for a boss in two watch loops, whose inbox isn't held meanwhile.
func TestOutageResumePlannedWait(t *testing.T) {
	r := newOutageRig(t)
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	r.plan(r.boss, until)
	r.hook(t, r.boss, "idle", serverError)
	check(t, "no retry of its own", r.option(r.boss, outageAt), "")
	if note := r.option(r.boss, inbox.OptNote); !strings.HasSuffix(note, "dev tries again at "+wait.Clock(until, time.Now())) {
		t.Errorf("note %q, want the wait's end", note)
	}
	r.ahead(t, r.boss, false)
	r.watch(t, r.boss, until)
	r.watch(t, r.manager, until)
	r.watch(t, r.boss, until.Add(time.Second))
	waitFor(t, "woken", func() bool { return r.log(t, "boss-app") != "" })
	if log := r.log(t, "boss-app"); strings.Count(log, "\n") != 1 || !strings.HasPrefix(log, "Your planned wait ") {
		t.Errorf("sent %q, want only the wait's wake", log)
	}

	pane := r.session(t, "app-w", "boss-app", false, "")
	r.hook(t, pane, "idle", serverError)
	at := r.retryAt(t, pane)
	r.plan(pane, at.Add(time.Hour))
	r.watch(t, r.boss, at)
	check(t, "a wait planned since holds the retry back", r.log(t, "app-w"), "")

	// The manager to wake it closes meanwhile
	r.hook(t, r.boss, "working", turnStart)
	r.hook(t, r.boss, "idle", serverError)
	at = r.retryAt(t, r.boss)
	r.plan(r.boss, at.Add(time.Minute))
	r.s.T("kill-session", "-t", "="+inbox.Manager+":")
	r.watch(t, r.boss, at)
	if log := r.log(t, "boss-app"); strings.Contains(log, outagePrompt) {
		t.Errorf("retried before the wait's end: %q", log)
	}
	r.watch(t, r.boss, at.Add(time.Minute))
	waitFor(t, "retried, as nobody wakes it", func() bool { return strings.HasSuffix(r.log(t, "boss-app"), "\n"+outagePrompt+"\n") })
}

// A send that fails before anything was typed is given back, one after it isn't; the boss hears of either.
func TestOutageResumeSendFails(t *testing.T) {
	for _, tt := range []struct {
		cmd  string
		back bool
	}{{"load-buffer", true}, {"send-keys", false}} {
		t.Run(tt.cmd, func(t *testing.T) {
			r := newOutageRig(t)
			r.s.T("set-option", "-p", "-t", r.boss, "@agent_state", "working") // keeps its notes in the box
			pane := r.session(t, "app-w", "boss-app", false, "")
			r.hook(t, pane, "idle", serverError)
			at := r.retryAt(t, pane)
			r.notes(t, "app-w failed: server_error; dev tries again at "+wait.Clock(at, time.Now()))
			boom := errors.New("boom")
			c := tmux.NewFake(func(args []string) (string, error) {
				if args[0] == tt.cmd {
					return "", boom
				}
				return r.s.tmux.Run(args...)
			})
			clk := control.Clock{Now: func() time.Time { return at }, Sleep: func(time.Duration) {}}
			if err := inbox.Watch(c, clk, r.boss); !errors.Is(err, boom) {
				t.Fatalf("Watch = %v, want %v", err, boom)
			}
			r.notes(t, "app-w failed: trying it again after a model outage: ")
			wantAt, wantTries := "", "1"
			if tt.back {
				wantAt, wantTries = strconv.FormatInt(at.Unix(), 10), "0"
			}
			check(t, "retry", r.option(pane, outageAt), wantAt)
			check(t, "tries", r.option(pane, outageCount), wantTries)
		})
	}
}

// notes takes boss-app's inbox and checks it holds want.
func (r outageRig) notes(t *testing.T, want string) {
	t.Helper()
	b, ok, err := inbox.Here(r.s.tmux, r.boss)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if bt, err := b.Box.Take(); err != nil || !strings.Contains(bt.Message(), want) {
		t.Errorf("inbox %q, %v; want %q", bt.Message(), err, want)
	}
}

// A retry is for its conversation and its prompt, whatever the hooks missed; a new conversation starts its own count.
func TestOutageResumeAnotherTurn(t *testing.T) {
	r := newOutageRig(t)
	for name, option := range map[string]string{"app-cleared": "@agent_session", "app-prompted": "@agent_prompts"} {
		pane := r.session(t, name, "boss-app", false, "")
		r.hook(t, pane, "idle", serverError)
		r.s.T("set-option", "-p", "-t", pane, option, "9")
		r.watch(t, r.boss, r.retryAt(t, pane))
		check(t, name+": nothing sent", r.log(t, name), "")
		check(t, name+": retry dropped", r.option(pane, outageAt), "")
	}
	pane := r.session(t, "app-w", "boss-app", false, "")
	r.s.T("set-option", "-p", "-t", pane, outageCount, "3", ";", "set-option", "-p", "-t", pane, "@dev_outage_session", "before")
	start := time.Now()
	r.hook(t, pane, "idle", serverError)
	r.scheduled(t, pane, start, 5*time.Minute)

	// The user's Esc on a turn started as the last one failed
	r.s.T("set-option", "-p", "-t", pane, outageAt, strconv.FormatInt(start.Unix(), 10))
	below := ""
	c := tmux.NewFake(func(args []string) (string, error) {
		out, err := r.s.tmux.Run(args...)
		if args[0] == "capture-pane" && args[len(args)-1] == pane {
			out = "⎿  Interrupted · What should Claude do instead?\n" + below + out
		}
		return out, err
	})
	if err := inbox.Watch(c, control.RealClock, r.boss); err != nil {
		t.Fatal(err)
	}
	check(t, "an interrupted turn isn't resumed", r.log(t, "app-w")+r.option(pane, outageAt), "")

	// An earlier turn's, above a failure with no prompt line between (a background task's turn)
	below = "∷ API Error: 529 Overloaded\n"
	r.s.T("set-option", "-p", "-t", pane, outageAt, strconv.FormatInt(start.Unix(), 10))
	if err := inbox.Watch(c, control.RealClock, r.boss); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the failed turn after it is", func() bool { return r.log(t, "app-w") == outagePrompt+"\n" })
}

// A turn that worked resets the count though its Stop waits on background tasks, which the boss doesn't hear of.
func TestOutageResumeBackgroundedStop(t *testing.T) {
	r := newOutageRig(t)
	pane := r.session(t, "app-w", "boss-app", false, "")
	r.s.T("set-option", "-p", "-t", pane, outageCount, "3")
	r.hook(t, pane, "idle", turnStop+`,"background_tasks":[{"id":"b1","type":"shell","status":"running"}]`)
	check(t, "still working", r.option(pane, "@agent_state"), "working")
	check(t, "count reset", r.option(pane, outageCount), "")
}

// A boss waiting for its retry gets no inbox batch, which would start its turn early and cancel the retry.
func TestOutageResumeHoldsInbox(t *testing.T) {
	r := newOutageRig(t)
	worker := r.session(t, "app-w", "boss-app", false, "")
	r.hook(t, r.boss, "idle", serverError)
	at := r.retryAt(t, r.boss)
	r.hook(t, worker, "waiting", `"hook_event_name":"Notification","notification_type":"permission_prompt","message":"Allow Bash?"`)
	r.watch(t, r.boss, at.Add(-time.Second))
	check(t, "nothing before the retry", r.log(t, "boss-app"), "")
	// The boss's own previews run as the manager's send the retry
	during := false
	c := tmux.NewFake(func(args []string) (string, error) {
		if args[0] == "load-buffer" && !during {
			during = true
			r.watch(t, r.boss, at)
		}
		return r.s.tmux.Run(args...)
	})
	if err := inbox.Watch(c, control.Clock{Now: func() time.Time { return at }, Sleep: func(time.Duration) {}}, r.manager); err != nil {
		t.Fatal(err)
	}
	if !during {
		t.Fatal("no watch ran during the send")
	}
	waitFor(t, "only the retry sent", func() bool { return r.log(t, "boss-app") == outagePrompt+"\n" })
}
