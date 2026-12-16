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
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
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
	Boss           string
	ID             int
	Question       string
	ContentHash    string
	Bot            *todo.BotStartMeta
	DeliveryID     string
	Socket         string
	Now            time.Time
	Warn           io.Writer
	BeforeStart    func(sh todo.Shown, receiver string, bossClosed, mgrClosed bool) error
	OnStartRefused func()
}

// startResult is the committed outcome of startItemWith.
type startResult struct {
	Store      todo.Store
	Item       todo.Item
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

func startItemWith(c *tmux.Client, opts startOpts) (startResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	s, to, closed, mgrClosed, err := startReceiverWith(c, opts.Boss, opts.Socket, now)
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
	if opts.BeforeStart != nil {
		if err := opts.BeforeStart(sh, receiver, closed, mgrClosed); err != nil {
			return startResult{}, err
		}
	}
	it, prev, err := s.StartWith(sh, todo.StartCheck{
		Text:        opts.Question,
		ContentHash: opts.ContentHash,
		Bot:         opts.Bot,
	}, receiver, now)
	if err != nil {
		if opts.OnStartRefused != nil {
			opts.OnStartRefused()
		}
		return startResult{}, err
	}
	sh.Text = it.Text
	sh.Started = it.Started
	note := inbox.Started(opts.Boss, sh, closed && opts.Boss != inbox.Manager)
	if opts.DeliveryID != "" {
		note.DeliveryID = opts.DeliveryID
	}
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
		uerr := s.UnstartWith(opts.ID, it.Started.At, receiver, reqID, prev, now)
		return startDeliveryError{
			Err:       errors.Join(fmt.Errorf("#%d not sent to %s: %w", opts.ID, receiver, sendErr), uerr),
			Unstarted: uerr == nil,
		}
	}
	if mgrClosed {
		socket, serr := resolveSocket()
		if serr != nil {
			return startResult{}, rollback(serr)
		}
		var aerr error
		if opts.DeliveryID != "" {
			var f inbox.Fate
			f, _, aerr = inbox.DeliverOnce(socket, inbox.Manager, "", opts.DeliveryID, func() (inbox.Fate, error) {
				err := inbox.AddPendingNote(socket, inbox.Manager, note)
				return inbox.Fate{Queued: err == nil}, err
			})
			if !f.Queued {
				return startResult{}, rollback(errors.Join(errors.New("not queued for the manager"), aerr))
			}
		} else {
			if aerr = inbox.AddPendingNote(socket, inbox.Manager, note); aerr != nil {
				return startResult{}, rollback(aerr)
			}
		}
		return startResult{
			Store:      s,
			Item:       it,
			Shown:      sh,
			Receiver:   inbox.Manager,
			BossClosed: closed,
			MgrClosed:  true,
			Delivery:   todo.BotStartDeliveryPending,
		}, nil
	}
	var queued bool
	if opts.DeliveryID != "" {
		socket, serr := resolveSocket()
		if serr != nil {
			return startResult{}, rollback(serr)
		}
		var f inbox.Fate
		f, _, err = inbox.DeliverOnce(socket, to.Name, to.Box.Session(), opts.DeliveryID, func() (inbox.Fate, error) {
			return to.Place(c, control.RealClock, note)
		})
		queued = f.Queued
	} else {
		queued, err = to.Send(c, control.RealClock, note)
	}
	switch {
	case !queued:
		return startResult{}, rollback(err)
	case err != nil && opts.Warn != nil:
		fmt.Fprintf(opts.Warn, "⚠ dev todo: #%d queued in %s's inbox, delivered when it next rests: %v\n", opts.ID, to.Name, err)
	}
	return startResult{
		Store:      s,
		Item:       it,
		Shown:      sh,
		Receiver:   to.Name,
		BossClosed: closed,
		MgrClosed:  false,
		Delivery:   todo.BotStartDeliveryQueued,
	}, nil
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

// startReceiver is the list of dev boss name and the boss a start of its item goes to: name while its session runs,
// else, for a closed boss's list (closed), the manager (or mgrClosed=true when the manager is closed and auto-start is enabled).
func startReceiver(c *tmux.Client, name string) (s todo.Store, to inbox.Boss, closed, mgrClosed bool, err error) {
	return startReceiverWith(c, name, "", time.Now())
}

func isMissingBossSessionErr(err error) bool {
	if err == nil {
		return false
	}
	return tmux.IsNoServer(err) || tmux.IsNoTarget(err) ||
		strings.Contains(err.Error(), "can't find session") ||
		strings.HasPrefix(err.Error(), "no session ")
}

func startReceiverWith(c *tmux.Client, name, socket string, now time.Time) (s todo.Store, to inbox.Boss, closed, mgrClosed bool, err error) {
	pane, err := control.BossPane(c, name)
	if err == nil {
		if to, err = inbox.Recipient(c, name); err != nil {
			return s, to, false, false, notStarted{err}
		}
		s, err = todo.ForPane(c, pane)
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
	if tmux.IsNoServer(err) {
		// No tmux server is running: open a writable BotStore (ClosedStore/DiskStore return diskOnly=true stores
		// that refuse mutations) when a saved list file with open items exists.
		if project, isBoss := strings.CutPrefix(name, "boss-"); isBoss {
			sock := socket
			if sock == "" {
				sock, cerr = tmuxSocket(c)
			}
			if cerr == nil {
				var bs todo.Store
				bs, cerr = todo.BotStore(project, sock)
				if cerr == nil {
					var l todo.List
					if l, cerr = bs.Read(now); cerr == nil && slices.ContainsFunc(l.Items, func(it todo.Shown) bool { return !it.Done }) {
						s, ok = bs, true
					}
				}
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
	to, err = inbox.Recipient(c, inbox.Manager)
	if err != nil {
		if (errors.Is(err, inbox.ErrNoRecipient) || tmux.IsNoServer(err)) && managerAutoStartEnabled() {
			return s, inbox.Boss{Name: inbox.Manager}, true, true, nil
		}
		return s, to, true, false, notStarted{fmt.Errorf("%s is closed and no manager takes it (%w): dev boss %s reopens it", name, err, strings.TrimPrefix(name, "boss-"))}
	}
	return s, to, true, false, nil
}
