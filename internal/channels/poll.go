package channels

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	// keepDeliveries is how long a batch's IDs file stays after its boss got the batch.
	keepDeliveries = 30 * 24 * time.Hour

	pollLockName = "poll.lock"
)

// ErrInactive is a Deliver's refusal of a channel withdrawn or changed while it ran: the IDs stay queued, no warning.
var ErrInactive = errors.New("channel no longer active")

// ErrPollRunning is Run's refusal while another poll holds the poll lock.
var ErrPollRunning = errors.New("another dev channels poll is running")

// Delivery is one batch for a project's boss: the channel's name and its new message IDs, kept in File; ID is the
// same for every try of the batch, for the inbox to take it once.
type Delivery struct {
	ID      string
	Project string
	Channel string
	IDs     []string
	File    string
	Socket  string
	// Still reports the channel still active, unchanged, for a check after a slow boss start (nil: no check).
	Still func() (bool, error)
}

// Outcome is what one channel's poll came to.
type Outcome string

const (
	OutcomeInactive Outcome = "inactive"
	OutcomeNotDue   Outcome = "not due"
	OutcomeFailed   Outcome = "failed"
	OutcomeNoNew    Outcome = "no new messages"
	// OutcomeBaseline is a channel's first successful poll: the messages already there are taken as seen, none delivered
	OutcomeBaseline   Outcome = "start point: existing messages skipped"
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
	// Reload reads the channels again before each source read, queueing and delivery (nil: not read again).
	Reload func() ([]Entry, error)
	// Socket resolves the current tmux server socket to bind new batches to (nil: "").
	Socket func() (string, error)
	// Waiting reports a delivered batch's note (by its delivery ID on socket, "" for current) still waiting for
	// project's boss to get it; nil: a batch's file is never removed.
	Waiting func(project, deliveryID, socket string) (bool, error)
	// Taken reports an open batch's note (by its delivery ID on socket, "" for current) taken by project's boss's
	// inbox, its record lost; nil: never taken.
	Taken func(project, deliveryID, socket string) (bool, error)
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
	// Withdrawn ones too, their files go all the same; not the poll's failure: an unreadable inbox only keeps the
	// files a while longer
	sweepErr := p.sweep(e)
	if !e.Usable() {
		r.Outcome = OutcomeInactive
		return r, sweepErr
	}
	r, err := p.check(ctx, e, force, r)
	return r, errors.Join(err, sweepErr)
}

// inactive is r of a channel withdrawn or changed since its entry was read; failed when err said it couldn't be read.
func inactive(r Result, err error) (Result, error) {
	r.Outcome = OutcomeInactive
	if err != nil {
		r.Outcome = OutcomeFailed
	}
	return r, err
}

func (p *Poller) check(ctx context.Context, e Entry, force bool, r Result) (Result, error) {
	sf, err := p.State.Load()
	if err != nil {
		return r, err
	}
	if !force && !sf.Get(e.Project, e.Channel.Name).Due(e.CheckMinutes, p.now()) {
		r.Outcome = OutcomeNotDue
		return r, nil
	}
	// Before each source read, queueing and delivery: an earlier channel's delivery and the debounce take a while
	if still, err := p.stillActive(e); !still || err != nil {
		return inactive(r, err)
	}
	cs := sf.Get(e.Project, e.Channel.Name)
	ids, err := p.poll(ctx, e)
	// A baseline delivers nothing: no follow-ups to wait for
	if err == nil && p.Debounce > 0 && !cs.NeedsBaseline() && len(cs.FilterUnseen(ids)) > 0 {
		p.sleep(p.Debounce)
		if still, err := p.stillActive(e); !still || err != nil {
			return inactive(r, err)
		}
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
	if still, err := p.stillActive(e); !still || err != nil {
		return inactive(r, err)
	}
	if err := p.settle(e); err != nil {
		return r, err
	}
	if still, err := p.stillActive(e); !still || err != nil {
		return inactive(r, err)
	}

	// Queued under this approval first: a delivery that fails or dies half way loses nothing, and a later approval
	// doesn't hand them on
	canToday, baselined := false, false
	if err := p.update(e, func(cs *ChannelState) {
		baselined = cs.NeedsBaseline()
		cs.RecordSuccess(p.now())
		if baselined {
			r.Count = cs.Baseline(ids, p.now())
			return
		}
		cs.Queue(e.SHA256, ids)
		r.Count = len(cs.PendingIDs(e.SHA256, nil))
		if b := cs.OpenBatch(e.SHA256); b != nil {
			r.Count += len(b.IDs)
		}
		canToday = cs.CanDeliverToday(p.now())
	}); err != nil {
		r.Outcome, r.Count = OutcomeFailed, 0
		return r, err
	}
	switch {
	case baselined:
		r.Outcome = OutcomeBaseline
		return r, nil
	case r.Count == 0:
		r.Outcome = OutcomeNoNew
		return r, nil
	}
	delivered := 0
	finish := func(outcome Outcome, err error) (Result, error) {
		if delivered > 0 {
			r.Outcome, r.Count = OutcomeDelivered, delivered
			return r, err
		}
		r.Outcome = outcome
		return r, err
	}
	for {
		if !canToday {
			var warn bool
			if err := p.update(e, func(cs *ChannelState) { warn = cs.RecordDailyCapHit(p.now()) }); err != nil {
				return finish(OutcomeDailyLimit, err)
			}
			if warn {
				p.warn(e, fmt.Sprintf("daily limit of %d deliveries reached: new messages wait for tomorrow", DailyLimit))
			}
			return finish(OutcomeDailyLimit, nil)
		}
		if p.QuotaLow != nil && p.QuotaLow(ctx) {
			var warn bool
			if err := p.update(e, func(cs *ChannelState) {
				today := dayKey(p.now())
				warn = cs.QuotaWarnedOn != today
				cs.QuotaWarnedOn = today
			}); err != nil {
				return finish(OutcomeQuotaLow, err)
			}
			if warn {
				p.warn(e, "Claude's weekly limit is below 10%: new messages wait until it is back")
			}
			return finish(OutcomeQuotaLow, nil)
		}
		if still, err := p.stillActive(e); !still || err != nil {
			if delivered > 0 {
				return finish(OutcomeDelivered, err)
			}
			return inactive(r, err)
		}
		b, err := p.batch(e)
		if err != nil {
			if delivered > 0 {
				return finish(OutcomeDelivered, err)
			}
			return r, err
		}
		d := Delivery{ID: deliveryID(e, b), Project: e.Project, Channel: e.Channel.Name, IDs: b.IDs, File: b.File, Socket: b.Socket,
			Still: func() (bool, error) { return p.stillActive(e) }}
		err = p.Deliver(ctx, d)
		if errors.Is(err, ErrInactive) {
			return finish(OutcomeInactive, nil)
		}
		if err != nil {
			r.Outcome, r.Count = OutcomeUndeliver, len(b.IDs)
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
		delivered += len(b.IDs)
		more := false
		if err := p.update(e, func(cs *ChannelState) {
			cs.BatchDelivered(b.ID, p.now())
			cs.DeliveryError = ""
			more = len(cs.PendingIDs(e.SHA256, nil)) > 0
			canToday = cs.CanDeliverToday(p.now())
		}); err != nil {
			return finish(OutcomeDelivered, err)
		}
		if !more {
			return finish(OutcomeDelivered, nil)
		}
	}
}

// batch is e's open batch under its approval, or a new one of the IDs queued under it, its file written: a retry
// sends the batch a failed or interrupted delivery left, with the same ID and file.
func (p *Poller) batch(e Entry) (Batch, error) {
	var sock string
	if p.Socket != nil {
		var err error
		if sock, err = p.Socket(); err != nil {
			return Batch{}, err
		}
	}
	var b *Batch
	now := p.now()
	if err := p.update(e, func(cs *ChannelState) {
		if b = cs.OpenBatch(e.SHA256); b != nil {
			if b.Socket == "" && sock != "" {
				b.Socket = sock
			}
			return
		}
		var rnd [4]byte
		_, _ = rand.Read(rnd[:])
		id := strconv.FormatInt(now.UnixNano(), 10) + "-" + hex.EncodeToString(rnd[:])
		b = cs.StartBatch(e.SHA256, id, filepath.Join(p.Dir, "deliveries", e.Project, e.Channel.Name, id+".json"), sock, now)
	}); err != nil {
		return Batch{}, err
	}
	if b == nil {
		return Batch{}, fmt.Errorf("no IDs queued for %s/%s", e.Project, e.Channel.Name)
	}
	return *b, writeBatch(e, *b)
}

// settle resolves e's open batches but the current approval's untouched one, before new IDs are queued: one its boss's
// inbox took is delivered (only its record was lost); one it never took goes, its IDs not delivered since queued
// again under its approval (DropBatch). An open batch is sent again only as it is: never with IDs delivered since,
// nor under another approval. An inbox that can't tell fails the poll, nothing queued.
func (p *Poller) settle(e Entry) error {
	sf, err := p.State.Load()
	if err != nil {
		return err
	}
	cs := sf.Get(e.Project, e.Channel.Name)
	if cs == nil {
		return nil
	}
	var curSocket string
	if p.Socket != nil {
		if curSocket, err = p.Socket(); err != nil {
			return err
		}
	}
	taken := map[string]bool{}
	for _, b := range cs.Batches {
		if b.Delivered != nil {
			continue
		}
		sameSocket := curSocket == "" || b.Socket == "" || b.Socket == curSocket
		if b.SHA256 == e.SHA256 && sameSocket && !slices.ContainsFunc(b.IDs, cs.IsSeen) {
			continue
		}
		taken[b.ID] = false
		if p.Taken != nil {
			if taken[b.ID], err = p.Taken(e.Project, deliveryID(e, *b), b.Socket); err != nil {
				return err
			}
		}
	}
	if len(taken) == 0 {
		return nil
	}
	var files []string
	if err := p.update(e, func(cs *ChannelState) {
		for id, took := range taken {
			if took {
				cs.BatchDelivered(id, p.now())
			} else if f := cs.DropBatch(id); f != "" {
				files = append(files, f)
			}
		}
	}); err != nil {
		return err
	}
	var errs []error
	for _, f := range files {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deliveryID is batch b's delivery ID in its boss's inbox.
func deliveryID(e Entry, b Batch) string {
	return "channel " + e.Project + "/" + e.Channel.Name + " " + b.ID
}

// sweep records e's delivered batches whose boss got them since, and removes the files of those got over
// keepDeliveries ago; a file whose note may still be waiting stays.
func (p *Poller) sweep(e Entry) error {
	if p.Waiting == nil {
		return nil
	}
	sf, err := p.State.Load()
	if err != nil {
		return err
	}
	cs := sf.Get(e.Project, e.Channel.Name)
	if cs == nil {
		return nil
	}
	now := p.now()
	got, gone := map[string]bool{}, map[string]bool{}
	var errs []error
	for _, b := range cs.Batches {
		switch {
		case b.Delivered == nil:
		case b.Received == nil:
			waiting, err := p.Waiting(e.Project, deliveryID(e, *b), b.Socket)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			got[b.ID] = !waiting
		case now.Sub(*b.Received) > keepDeliveries:
			if err := os.Remove(b.File); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			gone[b.ID] = true
		}
	}
	if len(got) == 0 && len(gone) == 0 {
		return errors.Join(errs...)
	}
	utc := now.UTC()
	return errors.Join(append(errs, p.update(e, func(cs *ChannelState) {
		cs.Batches = slices.DeleteFunc(cs.Batches, func(b *Batch) bool { return gone[b.ID] })
		for _, b := range cs.Batches {
			if got[b.ID] && b.Received == nil {
				b.Received = &utc
			}
		}
	}))...)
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

// writeBatch keeps b's IDs in its file (0600, in a 0700 directory) for the boss to read; a retry writes the same.
func writeBatch(e Entry, b Batch) error {
	dir := filepath.Dir(b.File)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(struct {
		Project string    `json:"project"`
		Channel string    `json:"channel"`
		At      time.Time `json:"at"`
		IDs     []string  `json:"ids"`
	}{e.Project, e.Channel.Name, b.At, b.IDs}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".batch-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(append(data, '\n'))
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	if err := os.Rename(f.Name(), b.File); err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}
