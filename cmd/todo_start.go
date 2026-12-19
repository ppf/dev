package cmd

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newTodoStartCmd(boss *string) *cobra.Command {
	var question string
	cmd := &cobra.Command{
		Use:   "start <boss> <n> --question <text>",
		Short: "Ask for To do item n on a dev boss's list to be started, as the user: its boss, or the manager for a closed boss",
		Long: `Ask, as the user, for open item n on the list of dev boss session <boss> to be started, while it is a To do card
(placed as dev todo --json places it) and no ask: the user's own, the boss's own parked one (--on boss), one whose
worker is gone, or a closed boss's one on a session or its own. The boss's inbox gets "you were asked to start #<n> \"<text>\"", worded by whose it is, and it starts
a worker on it and links it (dev todo add --replaces <n> --on <worker>), or does a parked or small one itself. A closed boss's
item goes to the manager, which reopens that boss; refused when no manager takes it (none runs, or its inbox is off), as
for a live boss with its inbox off. The item reads starting (the user's own; the boss's own parked one idle, the others keep their word; In progress)
until that --replaces (or a set), and dev todo --json marks it start_late after 10 minutes. A second start is refused
until then, and sent again after. --question refuses it unless item n still reads that text. Refused in an agent's
session, as dev todo answer is, for a desktop app boss, which has no dev inbox, and on the manager's
own list for any but the user's own item.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			switch {
			case agent.InAgent():
				return errors.New("refused in an agent's session: only the user starts an item (in a shell, the sidebar or a board)")
			case question == "":
				return errors.New("--question <the item's text> is needed")
			case *boss != "":
				return errors.New("the boss is start's first argument: leave out --boss")
			case strings.HasPrefix(name, "local_"):
				return errors.New("a desktop app boss has no dev inbox: ask it in its chat")
			}
			id, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("item number %q: %w", args[1], err)
			}
			to, err := startItem(tmux.New(), name, id, question, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "#%d sent to %s\n", id, to)
			return nil
		},
	}
	cmd.Flags().StringVar(&question, "question", "", "the item's text: refuse when item n reads otherwise")
	oldBoardFlag(cmd)
	return cmd
}

// notStarted is a start refused before the list was touched: no receiver for it.
type notStarted struct{ error }

func (e notStarted) Unwrap() error { return e.error }

// startOpts configures startItemWith for dev todo start, pageStartWith, and dev bot todo start.
type startOpts struct {
	Boss             string
	ID               int
	Question         string
	ContentHash      string
	Bot              *todo.BotStartMeta
	DeliveryID       string
	Socket           string
	Now              time.Time
	NowFunc          func() (time.Time, error)
	ExpectedDay      string
	Revalidate       func(now time.Time) error
	Warn             io.Writer
	BeforeStart      func(sh todo.Shown, receiver string, bossClosed, mgrClosed bool, assignGen string) error
	OnStartRefused   func()
	OnReceiverChange func(receiver string, bossClosed bool) error
}

// startResult is the committed outcome of startItemWith.
type startResult struct {
	Store      todo.Store
	Item       todo.Item
	Prev       todo.Item
	Shown      todo.Shown
	Receiver   string
	BossClosed bool
	MgrClosed  bool
	Delivery   string // "queued" or "pending"
}

// startDeliveryError reports a note delivery failure after Store.StartWith wrote Started.
// Unstarted is true when Store.Unstart cleanly rolled back the start.
type startDeliveryError struct {
	Err       error
	Unstarted bool
}

func (e startDeliveryError) Error() string { return e.Err.Error() }
func (e startDeliveryError) Unwrap() error { return e.Err }

// startItem marks item id of boss name's list started while it reads text and sits in To do (placed as the boards
// place it, from the live sessions; a late start wherever it sits) and sends its note to the boss, or the manager for
// a closed boss: the receiver's name. A note queued for a boss not resting says so on warn. On the manager's own list
// only the user's own item starts.
func startItem(c *tmux.Client, name string, id int, text string, warn io.Writer) (string, error) {
	res, err := startItemWith(c, startOpts{
		Boss:     name,
		ID:       id,
		Question: text,
		Warn:     warn,
	})
	return res.Receiver, err
}

// botManagerClearErr checks whether a closed boss's handoff to the manager is blocked by an active manager clear.
// Unlike the page's clearRuns, unreadable/corrupt status fails closed with blocked=true and a non-notStarted error.
func botManagerClearErr(boss string) (blocked bool, err error) {
	if boss == sidebar.Manager || strings.HasPrefix(boss, "local_") {
		return false, nil
	}
	s, rerr := bossclear.ReadStatus(sidebar.Manager)
	if rerr != nil {
		return true, fmt.Errorf("cannot read manager clear status: %w", rerr)
	}
	if s == nil || s.State != bossclear.Running || s.Step == bossclear.StepProof {
		return false, nil
	}
	return true, notStarted{errors.New("Not done: the manager is being cleared. Try again once its new conversation started.")}
}

func startItemWith(c *tmux.Client, opts startOpts) (startResult, error) {
	isBot := opts.Bot != nil
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	s, to, closed, mgrClosed, err := startReceiverWith(c, opts.Boss, opts.Socket, now, isBot)
	if err != nil {
		return startResult{}, err
	}
	sh, err := placed(c, s, opts.Boss, opts.ID, closed, now, opts.Warn)
	if err != nil {
		return startResult{}, err
	}
	if opts.Boss == inbox.Manager && !todo.Own(sh.On, sh.Session, opts.Boss) {
		return startResult{}, notStarted{fmt.Errorf("item %d on the manager's own list isn't yours: ask the manager in its session", opts.ID)}
	}
	receiver := to.Name
	if mgrClosed {
		receiver = inbox.Manager
	}
	assignGen := ""
	if isBot && sh.UID == "" && sh.Gen == "" {
		assignGen = todo.NewCardGen()
	}
	if opts.BeforeStart != nil {
		if err := opts.BeforeStart(sh, receiver, closed, mgrClosed, assignGen); err != nil {
			return startResult{}, err
		}
	}
	var evalOwner func(time.Time) (todo.Owner, error)
	if isBot {
		evalOwner = func(_ time.Time) (todo.Owner, error) {
			live, lerr := liveSessions(c, opts.Warn)
			if lerr != nil && (!closed || !tmux.IsNoServer(lerr)) {
				return todo.Owner{}, todo.StartRefusal{
					Code: todo.StartErrNotStartable,
					Err:  fmt.Errorf("item %d: sessions not read: %w", opts.ID, lerr),
				}
			}
			bossLive := slices.ContainsFunc(live, func(sess sidebar.Session) bool { return sess.Name == opts.Boss })
			if closed && bossLive {
				return todo.Owner{}, notStarted{fmt.Errorf("%s opened while preparing start; try again", opts.Boss)}
			}
			if !closed && !bossLive {
				return todo.Owner{}, notStarted{fmt.Errorf("%s closed while preparing start; try again", opts.Boss)}
			}
			if closed {
				if blocked, cerr := botManagerClearErr(opts.Boss); blocked {
					return todo.Owner{}, cerr
				}
			}
			o := todo.OwnerOf(live, opts.Boss, closed, todo.WorkerCounts(live))
			o.Live = live
			return o, nil
		}
	}
	it, prev, err := s.StartWith(sh, todo.StartCheck{
		Text:        opts.Question,
		ContentHash: opts.ContentHash,
		Bot:         opts.Bot,
		AssignGen:   assignGen,
		Now:         opts.NowFunc,
		ExpectedDay: opts.ExpectedDay,
		Revalidate:  opts.Revalidate,
		EvalOwner:   evalOwner,
	}, receiver, now)
	if err != nil {
		if opts.OnStartRefused != nil {
			opts.OnStartRefused()
		}
		return startResult{}, err
	}
	commitNow := time.Unix(it.Started.At, 0).In(now.Location())
	sh.Text = it.Text
	sh.Gen = it.Gen
	sh.Started = it.Started
	resolveSocket := func() (string, error) {
		if opts.Socket != "" {
			return opts.Socket, nil
		}
		if sock, serr := inbox.Socket(c); serr == nil {
			return sock, nil
		}
		return tmuxSocket(c)
	}
	rollback := func(sendErr error) error {
		reqID := ""
		if opts.Bot != nil {
			reqID = opts.Bot.RequestID
		}
		uerr := s.UnstartWith(opts.ID, it.Started.At, receiver, reqID, prev, commitNow)
		return startDeliveryError{
			Err:       errors.Join(fmt.Errorf("#%d not sent to %s: %w", opts.ID, receiver, sendErr), uerr),
			Unstarted: uerr == nil,
		}
	}
	if opts.DeliveryID != "" {
		socket, serr := resolveSocket()
		if serr != nil {
			return startResult{}, rollback(serr)
		}
		verifyCard := func() (bool, error) {
			if !isBot {
				return true, nil
			}
			return s.VerifyBotStartCard(it.ID, it.UID, it.Gen, opts.ContentHash, it.Added, opts.Bot.RequestID, commitNow)
		}
		dres, derr := deliverBotStartWithRetry(c, s, opts.Boss, socket, opts.DeliveryID, it.ID, it.Started.At, sh, to, receiver, closed, mgrClosed, commitNow, verifyCard, opts.OnReceiverChange)
		if derr != nil && !dres.queued {
			receiver = dres.receiver
			return startResult{}, rollback(derr)
		}
		if derr != nil && opts.Warn != nil {
			fmt.Fprintf(opts.Warn, "⚠ dev todo: #%d queued in %s's inbox, delivered when it next rests: %v\n", opts.ID, dres.receiver, derr)
		}
		it.Started.To = dres.receiver
		sh.Started.To = dres.receiver
		return startResult{
			Store:      s,
			Item:       it,
			Prev:       prev,
			Shown:      sh,
			Receiver:   dres.receiver,
			BossClosed: dres.bossClosed,
			MgrClosed:  dres.mgrClosed,
			Delivery:   dres.delivery,
		}, nil
	}

	note := inbox.Started(opts.Boss, sh, closed && opts.Boss != inbox.Manager)
	// The user may take it back meanwhile
	stands := func() (bool, error) { return s.StartStands(opts.ID, it.Started.At, commitNow) }
	if mgrClosed {
		socket, serr := resolveSocket()
		if serr != nil {
			return startResult{}, rollback(serr)
		}
		if aerr := inbox.AddPendingNoteIf(socket, inbox.Manager, note, stands); aerr != nil {
			return startResult{}, rollback(aerr)
		}
		return startResult{
			Store:      s,
			Item:       it,
			Prev:       prev,
			Shown:      sh,
			Receiver:   inbox.Manager,
			BossClosed: closed,
			MgrClosed:  true,
			Delivery:   todo.BotStartDeliveryPending,
		}, nil
	}
	fate, err := to.PlaceIf(c, control.RealClock, note, stands)
	switch {
	case !fate.Queued:
		return startResult{}, rollback(err)
	case err != nil && opts.Warn != nil:
		fmt.Fprintf(opts.Warn, "⚠ dev todo: #%d queued in %s's inbox, delivered when it next rests: %v\n", opts.ID, to.Name, err)
	}
	return startResult{
		Store:      s,
		Item:       it,
		Prev:       prev,
		Shown:      sh,
		Receiver:   to.Name,
		BossClosed: closed,
		MgrClosed:  false,
		Delivery:   todo.BotStartDeliveryQueued,
	}, nil
}

type botDeliveryResult struct {
	queued     bool
	receiver   string
	bossClosed bool
	mgrClosed  bool
	delivery   string
}

// deliverBotStartWithRetry delivers a bot start note via DeliverOnce and retries receiver lookup on ErrBossGone.
func deliverBotStartWithRetry(
	c *tmux.Client, s todo.Store, boss, socket, deliveryID string,
	id int, startedAt int64, sh todo.Shown,
	to inbox.Boss, receiver string, closed, mgrClosed bool,
	now time.Time,
	verifyCard func() (bool, error),
	onReceiverChange func(receiver string, bossClosed bool) error,
) (botDeliveryResult, error) {
	const maxBossGoneRetries = 3
	for attempt := 0; attempt < maxBossGoneRetries; attempt++ {
		note := inbox.Started(boss, sh, closed && boss != inbox.Manager)
		note.DeliveryID = deliveryID
		var fate inbox.Fate
		var derr error
		var delivery string
		if mgrClosed {
			fate, _, derr = inbox.DeliverOnce(socket, inbox.Manager, "", deliveryID, func() (inbox.Fate, error) {
				err := inbox.AddPendingNoteIf(socket, inbox.Manager, note, verifyCard)
				return inbox.Fate{Queued: err == nil}, err
			})
			delivery = todo.BotStartDeliveryPending
		} else {
			fate, _, derr = inbox.DeliverOnce(socket, to.Name, to.Box.Session(), deliveryID, func() (inbox.Fate, error) {
				return to.PlaceIf(c, control.RealClock, note, verifyCard)
			})
			delivery = todo.BotStartDeliveryQueued
			if fate.Waits == inbox.KeptForNext {
				delivery = todo.BotStartDeliveryPending
			}
		}
		if !fate.Queued && errors.Is(derr, inbox.ErrBossGone) && attempt+1 < maxBossGoneRetries {
			_, nextTo, nextClosed, nextMgrClosed, rerr := startReceiverWith(c, boss, socket, now, true)
			if rerr != nil {
				return botDeliveryResult{receiver: receiver, bossClosed: closed, mgrClosed: mgrClosed}, rerr
			}
			nextReceiver := nextTo.Name
			if nextMgrClosed {
				nextReceiver = inbox.Manager
			}
			if nextReceiver != receiver {
				moved, herr := s.Handed(id, startedAt, receiver, nextReceiver, now)
				if herr != nil {
					return botDeliveryResult{receiver: receiver, bossClosed: closed, mgrClosed: mgrClosed}, herr
				}
				if !moved {
					return botDeliveryResult{receiver: receiver, bossClosed: closed, mgrClosed: mgrClosed},
						fmt.Errorf("item %d start changed concurrently while switching receiver", id)
				}
				if sh.Started != nil {
					sh.Started.To = nextReceiver
				}
				receiver = nextReceiver
			}
			to, closed, mgrClosed = nextTo, nextClosed, nextMgrClosed
			if onReceiverChange != nil {
				if perr := onReceiverChange(receiver, closed); perr != nil {
					return botDeliveryResult{receiver: receiver, bossClosed: closed, mgrClosed: mgrClosed}, perr
				}
			}
			continue
		}
		return botDeliveryResult{
			queued:     fate.Queued,
			receiver:   receiver,
			bossClosed: closed,
			mgrClosed:  mgrClosed,
			delivery:   delivery,
		}, derr
	}
	return botDeliveryResult{receiver: receiver, bossClosed: closed, mgrClosed: mgrClosed}, inbox.ErrBossGone
}

// placed is open item id of s, boss name's list, placed as the boards place it. When the sessions can't be read, an
// item linked to one on a live boss's list isn't placed but refused, as its worker may run.
func placed(c *tmux.Client, s todo.Store, name string, id int, closed bool, now time.Time, warn io.Writer) (todo.Shown, error) {
	l, err := s.Read(now)
	if err != nil {
		return todo.Shown{}, err
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id && !it.Done })
	if i < 0 {
		return todo.Shown{}, notStarted{fmt.Errorf("no open item %d", id)}
	}
	l.Items = l.Items[i : i+1]
	live, err := liveSessions(c, warn)
	if err != nil && !closed && l.Items[0].Session != nil {
		return todo.Shown{}, notStarted{fmt.Errorf("item %d: sessions not read, so whether %s runs isn't known: %w", id, l.Items[0].Session.Name, err)}
	}
	o := todo.OwnerOf(live, name, closed, todo.WorkerCounts(live))
	o.Unread = o.Unread || err != nil
	l.SetStatus(o)
	return l.Items[0], nil
}

func isMissingBossSessionErr(err error) bool {
	if err == nil {
		return false
	}
	return tmux.IsNoServer(err) || tmux.IsNoTarget(err) ||
		strings.Contains(err.Error(), "can't find session") ||
		strings.HasPrefix(err.Error(), "no session ")
}

func startReceiverWith(c *tmux.Client, name, socket string, now time.Time, allowOfflineBot bool) (s todo.Store, to inbox.Boss, closed, mgrClosed bool, err error) {
	pane, err := control.BossPane(c, name)
	if err == nil {
		if to, err = inbox.Recipient(c, name); err != nil {
			return s, to, false, false, notStarted{err}
		}
		s, err = todo.ForPane(c, pane)
		if err == nil && allowOfflineBot {
			if err = verifyBotStoreTarget(s, name, socket); err != nil {
				return s, to, false, false, err
			}
			s = s.WithStrictBoss().WithStrictChecks()
		}
		return s, to, false, false, err
	}
	if !isMissingBossSessionErr(err) {
		if strings.Contains(err.Error(), "is not a boss session") {
			return s, to, false, false, notStarted{err}
		}
		return s, to, false, false, err
	}
	var ok bool
	var cerr error
	if allowOfflineBot {
		// Bot closed-boss path (both running tmux server and no server): always open strict BotStore before
		// reading so corrupt/symlinked/case-aliased list or check files fail closed without being deleted.
		if project, isBoss := strings.CutPrefix(name, "boss-"); isBoss {
			sock := socket
			if sock == "" {
				sock, cerr = tmuxSocket(c)
			}
			if cerr == nil {
				var bs todo.Store
				bs, cerr = todo.BotStore(project, sock)
				if cerr == nil {
					bs = bs.WithStrictBoss().WithStrictChecks()
					var l todo.List
					if l, cerr = bs.Read(now); cerr == nil && slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return !it.Done }) {
						s, ok = bs, true
					}
				}
			}
		} else {
			s, ok, cerr = todo.ClosedStore(c, name, now, false)
			if ok && cerr == nil {
				s = s.WithStrictBoss().WithStrictChecks()
			}
		}
	} else {
		s, ok, cerr = todo.ClosedStore(c, name, now, false)
	}
	switch {
	case cerr != nil:
		return s, to, false, false, errors.Join(err, cerr)
	case !ok:
		return s, to, false, false, notStarted{err}
	case name == inbox.Manager:
		if managerAutoStartEnabled() {
			return s, inbox.Boss{Name: inbox.Manager}, true, true, nil
		}
		return s, to, true, false, notStarted{errors.New("the manager is closed: dev boss reopens it")}
	}
	if allowOfflineBot {
		if blocked, clearErr := botManagerClearErr(name); blocked {
			return s, to, true, false, clearErr
		}
	}
	to, err = inbox.Recipient(c, inbox.Manager)
	if err != nil {
		noMgr := errors.Is(err, inbox.ErrNoRecipient) || (allowOfflineBot && tmux.IsNoServer(err))
		if noMgr && managerAutoStartEnabled() {
			return s, inbox.Boss{Name: inbox.Manager}, true, true, nil
		}
		return s, to, true, false, notStarted{fmt.Errorf("%s is closed and no manager takes it (%w): dev boss %s reopens it", name, err, strings.TrimPrefix(name, "boss-"))}
	}
	return s, to, true, false, nil
}
