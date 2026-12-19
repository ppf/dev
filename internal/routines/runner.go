package routines

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxTries   = 5
	retryAfter = 10 * time.Minute
	// lateGrace lets a run started before midnight still be delivered after it.
	lateGrace = time.Hour
	// restFor is how long the session rests before its run counts as finished: a worker's note may start it again.
	restFor = time.Minute
	// watchFor is how long a delivered run may take.
	watchFor = 24 * time.Hour
)

var (
	// ErrTickRunning is Tick's refusal while another one runs.
	ErrTickRunning = errors.New("another routines tick is running")
	// ErrNotApproved is Deliver's refusal once still said no: nothing was queued.
	ErrNotApproved = errors.New("no longer approved, or all routines were switched off")
)

// Session is a routine's target as Look found it.
type Session struct {
	Open bool
	// Key names the exact tmux session.
	Key                  string
	Agent, Model, Effort string
	// Resting since Since: idle, with nothing queued, planned or still worked on for it.
	Resting bool
	Since   time.Time
	// CostCents is what it and its workers cost so far; nil: unknown.
	CostCents *int64
	// CostUnknown reports work since the task whose cost no agent tells.
	CostUnknown bool
}

// Host is what the runner needs of tmux, the inboxes and the limits.
type Host interface {
	// Check refuses a routine projects.toml doesn't allow now.
	Check(d Definition) error
	Socket() (string, error)
	// Hold is why the limits let nothing be delivered now, "" when they do.
	Hold(ctx context.Context, d Definition) string
	// Look reads target; since is when it got the task.
	Look(target string, since time.Time) (Session, error)
	// Start starts the closed target on the routine's agent, model and effort, or waits for the agent of one still
	// starting; an error when none is ready.
	Start(ctx context.Context, d Definition) error
	// Deliver queues the task once, asking still again as it does; ErrNotApproved when still said no.
	Deliver(d Definition, r Run, still func() (bool, error)) error
	// Taken reports the task in the target's inbox, or past it.
	Taken(r Run) (bool, error)
	// Waiting reports the task not read yet.
	Waiting(r Run) (bool, error)
	// Unsend takes the task back while it is not read, from the inbox of a session that has it too: it won't be read
	// later, with nobody following it. gone is false when the target got it meanwhile, or is getting it.
	Unsend(r Run) (gone bool, err error)
	// OverCap tells the session to stop the run's work.
	OverCap(r Run) error
	// Warn tells the user; name is the routine's, or "" for all.
	Warn(name, text string)
}

// Runner starts due routines and follows their runs.
type Runner struct {
	Store Store
	Host  Host
	Now   func() time.Time
	// DailyLimit is how many routines one target gets a day.
	DailyLimit int
}

// tick is one Tick's view of the files.
type tick struct {
	*Runner
	runs []Run
	said map[string]string
	errs []error
}

// Tick records missed runs, starts the due ones, and follows those under way; ErrTickRunning when another one runs.
func (r *Runner) Tick(ctx context.Context) error {
	if r.Store.Idle() {
		return nil
	}
	if err := r.Store.mkdir(); err != nil {
		return err
	}
	dir, err := r.Store.openDir()
	if err != nil {
		return fmt.Errorf("%s: %w", r.Store.StateDir, err)
	}
	defer func() { _ = unix.Close(dir) }()
	lock, err := openOwn(dir, tickLock, unix.O_RDWR|unix.O_CREAT)
	if err != nil {
		return fmt.Errorf("%s: %w", tickLock, err)
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return ErrTickRunning
	} else if err != nil {
		return err
	}
	t := &tick{Runner: r}
	// Damaged, it only lets a warning come again
	_, _ = r.Store.read(saidFile, &t.said)
	if t.said == nil {
		t.said = map[string]string{}
	}
	if t.runs, err = r.Store.Runs(); err != nil {
		t.say("runs", "", err.Error())
		return err
	}
	t.hush("runs")
	sw, serr := r.Store.Switch()
	if serr != nil {
		t.say("switch", "", serr.Error())
		t.errs = append(t.errs, serr)
	} else {
		t.hush("switch")
	}
	entries, lerr := r.Store.List()
	if lerr != nil {
		t.say("definitions", "", lerr.Error())
		t.errs = append(t.errs, lerr)
	} else {
		t.hush("definitions")
	}
	for i := range t.runs {
		switch run := &t.runs[i]; {
		case !run.open():
		case run.Deliver != nil:
			t.fail(run, t.watch(ctx, run))
		// An unreadable switch holds the run: read as off, it would end it for good
		case lerr == nil && serr == nil:
			t.fail(run, t.push(ctx, run))
		}
	}
	if lerr == nil && !sw.Off {
		for _, e := range entries {
			t.claim(ctx, e, sw)
		}
	}
	return errors.Join(t.errs...)
}

func (t *tick) fail(run *Run, err error) {
	if err != nil {
		t.errs = append(t.errs, fmt.Errorf("%s: %w", run.Routine, err))
	}
}

// say warns the user of text unless the last warning under key was the same.
func (t *tick) say(key, name, text string) {
	if t.said[key] == text {
		return
	}
	t.said[key] = text
	if err := t.Store.write(saidFile, t.said); err != nil {
		// Unsaved it would be said every minute: only the log gets it
		t.errs = append(t.errs, fmt.Errorf("%s (not shown: %w)", text, err))
		return
	}
	t.Host.Warn(name, text)
}

// hush forgets key's warning: the next one is news.
func (t *tick) hush(key string) {
	if _, ok := t.said[key]; !ok {
		return
	}
	delete(t.said, key)
	if err := t.Store.write(saidFile, t.said); err != nil {
		t.errs = append(t.errs, err)
	}
}

func (t *tick) save() error { return t.Store.write(runsFile, t.runs) }

// newRun is e's run due at at.
func newRun(e Entry, at, now time.Time) Run {
	return Run{Routine: e.ID, Date: at.Format(dateLayout), Due: e.due(at), DueAt: at, SHA256: e.SHA256(), Target: e.Target, Started: now,
		CapCents: e.CostCapUSDCents}
}

func (t *tick) ran(id string, at time.Time) bool {
	date := at.Format(dateLayout)
	return slices.ContainsFunc(t.runs, func(r Run) bool { return strings.EqualFold(r.Routine, id) && r.Date == date })
}

// claim starts e's run of today when it is due, and records the last one when it was missed.
func (t *tick) claim(ctx context.Context, e Entry, sw Switch) {
	now, key := t.Now(), "hold "+strings.ToLower(e.ID)
	if !e.Usable() {
		if at, due := e.DueOn(now, time.Time{}); due && !t.ran(e.ID, at) {
			t.say(key, e.ID, fmt.Sprintf("not run: its definition is %s, not approved", e.State))
		}
		return
	}
	since := e.ApprovedAt
	if sw.At.After(since) {
		since = sw.At
	}
	if at, ok := e.previous(now, since); ok && !t.ran(e.ID, at) {
		reason := "missed: the Mac was off or asleep for the rest of that day"
		if why := t.said[key]; why != "" {
			reason = "missed: " + why
		}
		missed := newRun(e, at, now)
		missed.Failed, missed.Reason = &now, reason
		t.runs = trimRuns(append(t.runs, missed))
		if err := t.save(); err != nil {
			t.errs = append(t.errs, err)
			return
		}
		t.Host.Warn(e.ID, "its run of "+missed.Due+" was missed")
	}
	at, due := e.DueOn(now, since)
	if !due || t.ran(e.ID, at) {
		return
	}
	if why := t.hold(ctx, e.Definition, at); why != "" {
		t.say(key, e.ID, why)
		return
	}
	t.hush(key)
	t.runs = trimRuns(append(t.runs, newRun(e, at, now)))
	run := &t.runs[len(t.runs)-1]
	if err := t.save(); err != nil {
		t.fail(run, err)
		return
	}
	t.fail(run, t.push(ctx, run))
}

// hold is why d can't start now though it is due; it waits for the rest of the day.
func (t *tick) hold(ctx context.Context, d Definition, at time.Time) string {
	if err := t.Host.Check(d); err != nil {
		return "not run: " + err.Error()
	}
	today, date := 0, at.Format(dateLayout)
	for _, r := range t.runs {
		if r.Target == d.Target && r.Date == date && r.Tries > 0 {
			today++
		}
	}
	if today >= t.DailyLimit {
		return fmt.Sprintf("waits: %s already got %d routines today", d.Target, today)
	}
	return t.Host.Hold(ctx, d)
}

// oneLine is s on one line, at most 300 characters.
func oneLine(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > 300 {
		r = append(r[:299], '…')
	}
	return string(r)
}

// end closes run as failed for why and tells the user.
func (t *tick) end(run *Run, why string) error {
	now := t.Now()
	run.Failed, run.Reason, run.RetryAt = &now, oneLine(why), nil
	if err := t.save(); err != nil {
		return err
	}
	// A limit it waited for is no reason of a later missed run
	t.hush("hold " + strings.ToLower(run.Routine))
	t.Host.Warn(run.Routine, "run of "+run.Due+" failed: "+run.Reason)
	return nil
}

// retry keeps run open for a later try after err.
func (t *tick) retry(run *Run, err error) error {
	at := t.Now().Add(retryAfter)
	run.RetryAt, run.Reason = &at, oneLine(err.Error())
	return errors.Join(err, t.save())
}

// allowed finds run's definition while the run may go on: all routines on and the definition approved as it was,
// neither newer than the time the run was due. Else why says what is over. Every start and delivery asks it first.
func (t *tick) allowed(run *Run) (d Definition, why string, err error) {
	later := func(at time.Time) bool { return !at.Before(run.DueAt) }
	// The switch first: off counts whatever the definitions' file is like
	switch sw, err := t.Store.Switch(); {
	case err != nil:
		return d, "", err
	case sw.Off:
		return d, "all routines were switched off", nil
	case later(sw.At):
		return d, "all routines were switched on again after it was due", nil
	}
	entries, err := t.Store.List()
	if err != nil {
		return d, "", err
	}
	i := slices.IndexFunc(entries, func(e Entry) bool { return strings.EqualFold(e.ID, run.Routine) })
	switch {
	case i < 0 || !entries[i].Usable() || entries[i].SHA256() != run.SHA256:
		return d, "its definition was changed, withdrawn or removed", nil
	case later(entries[i].ApprovedAt):
		return d, "its definition was approved again after it was due", nil
	}
	return entries[i].Definition, "", nil
}

// still is allowed, for the moment the task is queued.
func (t *tick) still(run *Run) func() (bool, error) {
	return func() (bool, error) {
		_, why, err := t.allowed(run)
		return why == "" && err == nil, err
	}
}

// held reports a limit that lets nothing start or be delivered for run now, told once: the run waits, which spends no try.
func (t *tick) held(ctx context.Context, run *Run, d Definition) (bool, error) {
	key := "hold " + strings.ToLower(run.Routine)
	why := t.Host.Hold(ctx, d)
	if why == "" {
		t.hush(key)
		return false, nil
	}
	t.say(key, run.Routine, why)
	if run.Reason == why {
		return true, nil
	}
	run.Reason = why
	return true, t.save()
}

// unknown keeps run open after err left unknown whether its task was taken or read: ended, a task still there would
// run with nobody following it. Past its time the user is told, once.
func (t *tick) unknown(run *Run, late bool, err error) error {
	if late {
		t.say(unknownKey(run), run.Routine, "run of "+run.Due+" can't be followed, tried again each minute: "+oneLine(err.Error()))
	}
	return err
}

func unknownKey(run *Run) string { return "unknown " + run.DeliveryID() }

// push starts run's target when closed and hands it the task. Every step is saved before it, and the inbox takes the
// delivery ID once: a crash in between neither loses the task nor sends it twice.
func (t *tick) push(ctx context.Context, run *Run) error {
	now := t.Now()
	if run.Tries > 0 {
		if taken, err := t.Host.Taken(*run); err != nil {
			run.Reason = oneLine(err.Error())
			return t.unknown(run, t.tooLate(run), err)
		} else if taken {
			// Since the try that queued it: the session may have finished by now
			return t.delivered(run, *run.TriedAt)
		}
		t.hush(unknownKey(run))
	}
	d, why, err := t.allowed(run)
	switch {
	case err != nil:
		return err
	case why != "":
		return t.end(run, "not delivered: "+why)
	case t.tooLate(run):
		return t.end(run, "not delivered in time: "+run.Reason)
	case run.RetryAt != nil && now.Before(*run.RetryAt):
		return nil
	case run.Tries >= maxTries:
		return t.end(run, fmt.Sprintf("given up after %d tries: %s", run.Tries, run.Reason))
	}
	if err := t.Host.Check(d); err != nil {
		return t.end(run, err.Error())
	}
	if held, err := t.held(ctx, run, d); held || err != nil {
		return err
	}
	socket, err := t.Host.Socket()
	if err != nil {
		run.Reason = oneLine(err.Error())
		return errors.Join(err, t.save())
	}
	run.Tries++
	run.RetryAt, run.TriedAt, run.Socket = nil, &now, socket
	if err := t.save(); err != nil {
		return err
	}
	if err := t.open(ctx, run, d); errors.Is(err, ErrNotApproved) {
		return t.end(run, err.Error())
	} else if err != nil {
		return t.retry(run, err)
	}
	if err := t.Host.Deliver(d, *run, t.still(run)); errors.Is(err, ErrNotApproved) {
		return t.end(run, err.Error())
	} else if err != nil {
		return t.retry(run, err)
	}
	return t.delivered(run, t.Now())
}

func (t *tick) tooLate(run *Run) bool {
	now := t.Now()
	return now.Format(dateLayout) != run.Date && now.Sub(run.Started) > lateGrace
}

// open starts run's target when it is closed, or left without an agent by a start that failed, and records the cost it
// has before the task.
func (t *tick) open(ctx context.Context, run *Run, d Definition) error {
	s, err := t.Host.Look(run.Target, t.Now())
	if err != nil {
		return err
	}
	run.BaseCents = s.CostCents
	if !s.Open || s.Agent == "" {
		// Asked again: another routine's start earlier in this tick may have taken minutes
		if ok, err := t.still(run)(); err != nil {
			return err
		} else if !ok {
			return ErrNotApproved
		}
		if err := t.Host.Start(ctx, d); err != nil {
			return err
		}
		run.BaseCents = new(int64)
		if s.Open {
			// It was there before, only its agent late: what that cost so far isn't the run's
			if s, err = t.Host.Look(run.Target, t.Now()); err != nil {
				return err
			}
			if s.CostCents != nil {
				run.BaseCents = s.CostCents
			}
		}
	}
	return t.save()
}

// delivered records the task taken at at, and by what.
func (t *tick) delivered(run *Run, at time.Time) error {
	run.Deliver, run.Reason, run.RetryAt = &at, "", nil
	err := t.save()
	s, lerr := t.Host.Look(run.Target, at)
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	if s.Open {
		t.seen(run, s)
	}
	return errors.Join(err, t.save())
}

// seen records what run's session is.
func (t *tick) seen(run *Run, s Session) {
	run.Session = s.Key
	// Its agent may not be up yet, or have ended: what was seen before stays
	if s.Agent != "" {
		run.Agent, run.Effort = s.Agent, s.Effort
	}
	if s.Model != "" {
		run.Model = s.Model
	}
}

// watch follows a delivered run: its cost, its cap, and its end.
func (t *tick) watch(ctx context.Context, run *Run) error {
	now := t.Now()
	expired := now.Sub(*run.Deliver) > watchFor
	waiting, err := t.Host.Waiting(*run)
	if err != nil {
		return t.unknown(run, expired, err)
	}
	t.hush(unknownKey(run))
	// past ends the run at its 24 hour limit, a task still unread taken back first
	var s Session
	past := func(why string) error {
		if waiting {
			return t.unsend(run, why, s)
		}
		return t.end(run, why)
	}
	s, err = t.Host.Look(run.Target, *run.Deliver)
	if err != nil {
		if expired {
			return past("no finish seen within 24 hours: " + err.Error())
		}
		return err
	}
	var d Definition
	// Only from a closed target: an open one is left its task, to be stopped there
	if waiting && !s.Open {
		var why string
		d, why, err = t.allowed(run)
		if err != nil {
			return err
		}
		if why != "" {
			return t.unsend(run, "taken back from "+run.Target+" unread: "+why, s)
		}
	}
	if !s.Open || run.Session != "" && s.Key != run.Session {
		switch {
		case !waiting:
			return t.end(run, "its session closed before dev saw it finish")
		case expired:
			return past(run.Target + " closed before reading the task")
		case !s.Open:
			return t.reopen(ctx, run, d)
		}
		// The new session takes the waiting task; what it cost before is not known
		run.BaseCents, run.CostUnknown = nil, true
	}
	before := *run
	t.seen(run, s)
	run.CostUnknown = run.CostUnknown || s.CostUnknown
	var spent *int64
	if run.BaseCents != nil && s.CostCents != nil && *s.CostCents >= *run.BaseCents {
		c := *s.CostCents - *run.BaseCents
		spent = &c
	}
	if run.CostUnknown || spent == nil {
		run.CostCents = nil
	} else if run.CostCents == nil || *run.CostCents != *spent {
		run.CostCents = spent
	}
	var capErr error
	if spent != nil && *spent > run.CapCents && !run.OverCap {
		over, key := fmt.Sprintf("over its cost cap of USD %d.%02d: %s ", run.CapCents/100, run.CapCents%100, run.Target), "cap "+run.DeliveryID()
		// Tried again each tick, and no reason to miss the run's end
		if capErr = t.Host.OverCap(*run); capErr != nil {
			t.say(key, run.Routine, over+"could not be told to stop")
		} else {
			t.hush(key)
			run.OverCap = true
			t.Host.Warn(run.Routine, over+"was told to stop")
		}
	}
	switch {
	case !waiting && s.Resting && s.Since.Unix() >= run.Deliver.Unix() && now.Sub(s.Since) >= restFor:
		run.Finished = &now
	case expired:
		return past("no finish seen within 24 hours")
	}
	if *run == before {
		return capErr
	}
	return errors.Join(capErr, t.save())
}

// unsend takes run's unread task back and ends the run for why. A task its target got meanwhile stays, and the run
// with it.
func (t *tick) unsend(run *Run, why string, s Session) error {
	gone, err := t.Host.Unsend(*run)
	switch {
	case err != nil:
		return err
	case gone:
		return t.end(run, why)
	}
	// Got just now or on its way, by whatever session has it: that one is the run's, followed from here for its 24 hours
	now := t.Now()
	run.Deliver = &now
	sameSession := s.Open && (run.Session == "" || s.Key == run.Session)
	if !sameSession {
		run.Session = ""
		if s.Open {
			run.BaseCents, run.CostUnknown = nil, true
		} else {
			run.BaseCents = new(int64)
		}
	}
	return t.save()
}

// reopen starts the closed target again, on d, for the task still waiting in its inbox.
func (t *tick) reopen(ctx context.Context, run *Run, d Definition) error {
	now := t.Now()
	if run.RetryAt != nil && now.Before(*run.RetryAt) {
		return nil
	}
	if run.Tries >= maxTries {
		return t.unsend(run, fmt.Sprintf("%s closed before reading the task, %d starts", run.Target, run.Tries), Session{})
	}
	if err := t.Host.Check(d); err != nil {
		return t.unsend(run, err.Error(), Session{})
	}
	if held, err := t.held(ctx, run, d); held || err != nil {
		return err
	}
	run.Tries++
	run.RetryAt, run.Session = nil, ""
	if err := t.save(); err != nil {
		return err
	}
	if err := t.Host.Start(ctx, d); err != nil {
		return t.retry(run, err)
	}
	run.BaseCents, run.Reason = new(int64), ""
	return t.save()
}
