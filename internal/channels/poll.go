package channels

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// FailuresBeforeWarning is how many failed polls in a row (same status) warn: a wake race fails only once.
	FailuresBeforeWarning = 2
	// DefaultPollTimeout bounds one driver poll.
	DefaultPollTimeout = time.Minute
	// DefaultDebounce is how long a poll that found new messages waits to take ones sent right after into the same batch.
	DefaultDebounce = 20 * time.Second
	// keepDeliveries is how long a delivered batch's IDs file stays for its boss to read.
	keepDeliveries = 30 * 24 * time.Hour

	pollLockName = "poll.lock"
)

// ErrInactive is a Deliver's refusal of a channel withdrawn or changed while it ran: the IDs stay queued, no warning.
var ErrInactive = errors.New("channel no longer active")

// ErrPollRunning is Run's refusal while another poll holds the poll lock.
var ErrPollRunning = errors.New("another dev channels poll is running")

// Delivery is one batch for a project's boss: the channel's name and its new message IDs, kept in File.
type Delivery struct {
	Project string
	Channel string
	IDs     []string
	File    string
	// Still reports the channel still active, unchanged, for a check after a slow boss start (nil: no check).
	Still func() (bool, error)
}

// Outcome is what one channel's poll came to.
type Outcome string

const (
	OutcomeInactive   Outcome = "inactive"
	OutcomeNotDue     Outcome = "not due"
	OutcomeFailed     Outcome = "failed"
	OutcomeNoNew      Outcome = "no new messages"
	OutcomeDailyLimit Outcome = "daily limit: queued"
	OutcomeQuotaLow   Outcome = "Claude quota low: queued"
	OutcomeUndeliver  Outcome = "delivery failed: queued"
	OutcomeDelivered  Outcome = "delivered"
)

// Result is one channel's poll.
type Result struct {
	Project string  `json:"project"`
	Channel string  `json:"channel"`
	Outcome Outcome `json:"outcome"`
	// Count is the IDs delivered or queued.
	Count  int    `json:"count,omitempty"`
	Status string `json:"status,omitempty"`
}

// Poller checks the active channels and hands new messages to their project's boss, each message once.
type Poller struct {
	Registry *Registry
	State    *StateStore
	// Dir holds the poll lock and the delivered batches' IDs files (<StateDir>/channels).
	Dir string
	Now func() time.Time
	// Sleep waits the debounce; nil: time.Sleep.
	Sleep    func(time.Duration)
	Debounce time.Duration
	Timeout  time.Duration
	// QuotaLow reports Claude's weekly limit below 10% or out: no boss is started or woken then.
	QuotaLow func(ctx context.Context) bool
	// Deliver hands d to the project's boss (starting it when closed); nil only once its inbox kept the note.
	Deliver func(ctx context.Context, d Delivery) error
	// Reload reads the channels again just before a delivery (nil: not read again).
	Reload func() ([]Entry, error)
	// Warn tells the user once; text holds no message data.
	Warn func(project, channel, text string)
}

func (p *Poller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Run polls each active entry that is due (all with force) under the poll lock; ErrPollRunning when another holds it.
func (p *Poller) Run(ctx context.Context, entries []Entry, force bool) ([]Result, error) {
	var results []Result
	err := withDirLock(p.Dir, pollLockName, unix.LOCK_EX|unix.LOCK_NB, nil, func(int) error {
		var errs []error
		for _, e := range entries {
			r, err := p.one(ctx, e, force)
			results = append(results, r)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", e.Project, e.Channel.Name, err))
			}
		}
		return errors.Join(errs...)
	})
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, ErrPollRunning
	}
	return results, err
}

// update changes e's state under the state lock.
func (p *Poller) update(e Entry, fn func(cs *ChannelState)) error {
	return p.State.Update(func(sf *StateFile) error {
		fn(sf.Ensure(e.Project, e.Channel.Name))
		return nil
	})
}

func (p *Poller) one(ctx context.Context, e Entry, force bool) (Result, error) {
	r := Result{Project: e.Project, Channel: e.Channel.Name}
	if !e.Usable() {
		r.Outcome = OutcomeInactive
		return r, nil
	}
	sf, err := p.State.Load()
	if err != nil {
		return r, err
	}
	if !force && !sf.Get(e.Project, e.Channel.Name).Due(e.CheckMinutes, p.now()) {
		r.Outcome = OutcomeNotDue
		return r, nil
	}

	ids, err := p.poll(ctx, e)
	if err == nil && p.Debounce > 0 && len(sf.Get(e.Project, e.Channel.Name).FilterUnseen(ids)) > 0 {
		p.sleep(p.Debounce)
		// A failed second look keeps what the first found
		if more, merr := p.poll(ctx, e); merr == nil {
			ids = append(ids, more...)
		}
	}
	if err != nil {
		r.Outcome, r.Status = OutcomeFailed, NormalizeStatus(StatusOfError(err))
		var warn bool
		if uerr := p.update(e, func(cs *ChannelState) { warn = cs.RecordFailure(r.Status, FailuresBeforeWarning, p.now()) }); uerr != nil {
			return r, uerr
		}
		if warn {
			p.warn(e, StatusSummary(r.Status))
		}
		return r, nil
	}

	var pending []string
	canToday := false
	if err := p.update(e, func(cs *ChannelState) {
		cs.RecordSuccess(p.now())
		pending = cs.PendingIDs(ids)
		canToday = cs.CanDeliverToday(p.now())
	}); err != nil {
		return r, err
	}
	r.Count = len(pending)
	switch {
	case len(pending) == 0:
		r.Outcome = OutcomeNoNew
		return r, nil
	case !canToday:
		r.Outcome = OutcomeDailyLimit
		var warn bool
		if err := p.update(e, func(cs *ChannelState) { warn = cs.RecordDailyCapHit(pending, p.now()) }); err != nil {
			return r, err
		}
		if warn {
			p.warn(e, fmt.Sprintf("daily limit of %d deliveries reached: new messages wait for tomorrow", DailyLimit))
		}
		return r, nil
	case p.QuotaLow != nil && p.QuotaLow(ctx):
		r.Outcome = OutcomeQuotaLow
		var warn bool
		if err := p.update(e, func(cs *ChannelState) {
			cs.Queue(pending)
			today := dayKey(p.now())
			warn = cs.QuotaWarnedOn != today
			cs.QuotaWarnedOn = today
		}); err != nil {
			return r, err
		}
		if warn {
			p.warn(e, "Claude's weekly limit is below 10%: new messages wait until it is back")
		}
		return r, nil
	}

	// The debounce takes a while: a channel withdrawn or changed meanwhile hands nothing on
	if still, err := p.stillActive(e); !still || err != nil {
		r.Outcome = OutcomeInactive
		return r, err
	}
	// Queued first: a delivery that fails or dies half way loses nothing
	if err := p.update(e, func(cs *ChannelState) { cs.Queue(pending) }); err != nil {
		return r, err
	}
	d := Delivery{Project: e.Project, Channel: e.Channel.Name, IDs: pending, Still: func() (bool, error) { return p.stillActive(e) }}
	d.File, err = p.writeIDs(d)
	if err == nil {
		err = p.Deliver(ctx, d)
	}
	if errors.Is(err, ErrInactive) {
		r.Outcome = OutcomeInactive
		return r, nil
	}
	if err != nil {
		r.Outcome = OutcomeUndeliver
		var warn bool
		if uerr := p.update(e, func(cs *ChannelState) {
			warn = cs.DeliveryError == ""
			cs.DeliveryError = "the project's boss could not be reached"
		}); uerr != nil {
			return r, errors.Join(err, uerr)
		}
		if warn {
			p.warn(e, "new messages could not be handed to the project's boss: they wait for the next check")
		}
		return r, err
	}
	r.Outcome = OutcomeDelivered
	return r, p.update(e, func(cs *ChannelState) {
		cs.MarkDelivered(pending, p.now())
		cs.DeliveryError = ""
	})
}

// stillActive reports e active now, its approved configuration unchanged; true with no Reload.
func (p *Poller) stillActive(e Entry) (bool, error) {
	if p.Reload == nil {
		return true, nil
	}
	entries, err := p.Reload()
	if err != nil {
		return false, err
	}
	for _, now := range entries {
		if now.Project == e.Project && now.Channel.Name == e.Channel.Name {
			return now.Usable() && now.SHA256 == e.SHA256, nil
		}
	}
	return false, nil
}

func (p *Poller) poll(ctx context.Context, e Entry) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(p.Timeout, DefaultPollTimeout))
	defer cancel()
	msgs, err := p.Registry.Poll(ctx, e)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func (p *Poller) sleep(d time.Duration) {
	if p.Sleep != nil {
		p.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (p *Poller) warn(e Entry, text string) {
	if p.Warn != nil {
		p.Warn(e.Project, e.Channel.Name, text)
	}
}

// writeIDs keeps d's IDs in <Dir>/deliveries/<project>/<channel>/<unix nanos>-<random>.json (0600) for the boss to read, and
// removes that channel's files older than keepDeliveries.
func (p *Poller) writeIDs(d Delivery) (string, error) {
	dir := filepath.Join(p.Dir, "deliveries", d.Project, d.Channel)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	now := p.now()
	if old, err := os.ReadDir(dir); err == nil {
		for _, f := range old {
			if info, err := f.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > keepDeliveries {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
	data, err := json.MarshalIndent(struct {
		Project string    `json:"project"`
		Channel string    `json:"channel"`
		At      time.Time `json:"at"`
		IDs     []string  `json:"ids"`
	}{d.Project, d.Channel, now.UTC(), d.IDs}, "", "  ")
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, strconv.FormatInt(now.UnixNano(), 10)+"-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	_, werr := f.Write(append(data, '\n'))
	return path, errors.Join(werr, f.Sync(), f.Close())
}
