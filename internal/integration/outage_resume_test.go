//go:build integration

package integration

import (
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

// ahead checks whether dev's retry counts as still to come, which holds back pane's notification and inbox.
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
		want, keep                               bool
	}{
		{name: "connection", event: `"hook_event_name":"StopFailure","error":"server_error","last_assistant_message":"API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"`, want: true},
		{name: "overload", event: `"hook_event_name":"StopFailure","error":"overloaded","last_assistant_message":"API Error: 529 Overloaded"`, want: true},
		{name: "overload_server_error", event: serverError + `,"last_assistant_message":"API Error: 529 Overloaded"`, want: true},
		{name: "invalid_request", event: `"hook_event_name":"StopFailure","error":"invalid_request","error_details":"connection error"`},
		{name: "authentication", event: `"hook_event_name":"StopFailure","error":"authentication_failed"`},
		{name: "cloud_credentials", event: `"hook_event_name":"StopFailure","error":"cloud_credential_error"`},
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

// Esc on a retried turn fires no hook: nothing is sent again. A user's prompt that fails too goes on with the count.
func TestOutageResumeInterruptedAndCount(t *testing.T) {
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
	check(t, "a running or interrupted retry gets no other", r.log(t, "app-w"), outagePrompt+"\n")

	fail(15 * time.Minute)
	r.hook(t, pane, "working", turnStart+`,"prompt":"mine"`)
	check(t, "the user's prompt cancels the retry", r.option(pane, outageAt), "")
	fail(15 * time.Minute)
	r.hook(t, pane, "idle", `"hook_event_name":"StopFailure","error":"invalid_request"`)
	check(t, "another failure cancels it", r.option(pane, outageAt), "")
	check(t, "and keeps the count", r.option(pane, outageCount), "1")
}

// A worker no boss is there to retry isn't told of a retry; its planned wait holds one until the wait's end.
func TestOutageResumeNoBossAndPlannedWait(t *testing.T) {
	r := newOutageRig(t)
	lone := r.session(t, "app-lone", "boss-gone", false, "")
	r.hook(t, lone, "idle", serverError)
	check(t, "no retry without a boss", r.option(lone, outageAt)+r.option(lone, inbox.OptNote), "failed: server_error")

	pane := r.session(t, "app-wait", "boss-app", false, "")
	until := time.Now().Add(time.Hour).Truncate(time.Second)
	r.s.T("set-option", "-p", "-t", pane, "@dev_wait_until", strconv.FormatInt(until.Unix(), 10), ";", "set-option", "-p", "-t", pane, "@dev_wait_reason", "a job ends")
	r.hook(t, pane, "idle", serverError)
	check(t, "retried at the wait's end", r.option(pane, outageAt), strconv.FormatInt(until.Unix(), 10))
	r.watch(t, r.boss, until.Add(-time.Minute))
	check(t, "not before", r.log(t, "app-wait"), "")
	r.watch(t, r.boss, until)
	waitFor(t, "sent at the wait's end", func() bool { return r.log(t, "app-wait") != "" })
	check(t, "once, not woken too", r.log(t, "app-wait"), outagePrompt+"\n")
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
	r.watch(t, r.manager, at)
	waitFor(t, "retry sent", func() bool { return r.log(t, "boss-app") == outagePrompt+"\n" })
}
