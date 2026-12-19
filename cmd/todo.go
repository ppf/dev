package cmd

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newTodoCmd() *cobra.Command {
	var asJSON, all, forceDisk, waiting bool
	var boss string
	cmd := &cobra.Command{
		Use:   "todo",
		Short: "A boss's to do list: what waits on the user, for its board",
		Long: `Keep the boss's list of what waits on the user: a dev boss's previews pane shows it at the top, and
--json is what a desktop board reads. Without a subcommand (or with list), print it. The list belongs to the boss session it
runs in: a dev boss session in tmux, else the desktop app session ($CLAUDE_CODE_HOST_SESSION_ID) unless a boss
started it; --boss names one (a session name, or a desktop app session's local_… id). It outlives the coordinator's /clear and the boss session: a dev boss reopened under its name gets it back, and a desktop app
session without a list takes over, on its first dev todo, add or done (not --json, set or clear, nor --boss) or
worker notes, the newest one with open items of a session in its project whose Claude stopped. A boss gets its open items when it is resumed or cleared,
and a dev boss also when it starts. A ticked item shows ticked for a few seconds, then leaves.
A decision for the user goes on the list with dev todo ask and its options; the user answers it with dev todo answer,
which ticks it and tells the boss. dev todo note keeps the boss's decisions, what the user said and open risks beside the list.
dev todo take-over takes over an earlier boss's list for this project, of any kind (tmux, desktop app).
--all prints every dev boss's list on this tmux server. If the server isn't running, --all and --boss <boss-name>
read saved lists and show bosses as closed. --disk skips tmux entirely. File reads report source "disk" in JSON.
--all --waiting prints, in Polish, only the open items that wait on the user now (not one with a start date ahead), closed bosses' too, one line each, with
each open terminal prompt that none of them stands for, or that nothing waits; desktop app lists are not in it.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if waiting && (!all || asJSON || forceDisk) {
				return errors.New("--waiting goes with --all, without --json or --disk (which reads no worker)")
			}
			if all {
				if boss != "" {
					return errors.New("--all lists every boss: leave out --boss")
				}
				var c *tmux.Client
				if !forceDisk {
					c = todoTmux()
				}
				if waiting {
					return printWaiting(cmd.OutOrStdout(), cmd.ErrOrStderr(), c)
				}
				return printAll(cmd.OutOrStdout(), cmd.ErrOrStderr(), c, asJSON)
			}
			// Not the board's --json read, which runs for every desktop session, boss or not
			var s todo.Store
			var closed bool
			var err error
			disk := forceDisk
			if !forceDisk {
				s, closed, err = listStoreOf(boss, !asJSON, true, cmd.ErrOrStderr())
				disk = boss != "" && tmux.IsNoServer(err)
			}
			if disk {
				s, err = diskListStore(boss)
				closed = true
			}
			if err != nil {
				return err
			}
			l, err := s.Read(time.Now())
			if err != nil {
				return err
			}
			markUncheckedDraftItems(l.Items, !disk && managerRunningCheck(todoTmux()))
			out := cmd.OutOrStdout()
			if closed {
				l.MarkBossClosed()
			}
			if l.Moved != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev todo: "+l.Moved)
			}
			if asJSON {
				if disk {
					l.SetStatus(todo.Owner{Name: boss, Closed: true})
					return printJSON(out, struct {
						todo.List
						Source string `json:"source"`
					}{l, "disk"})
				}
				setStatus(s, l, boss, closed, cmd.ErrOrStderr())
				return printJSON(out, l)
			}
			if closed {
				fmt.Fprintln(cmd.ErrOrStderr(), "dev todo: "+boss+" is closed: its list as it was")
			} else if err := l.MarkGone(func() ([]todo.Session, error) { return todoWorkers(boss, cmd.ErrOrStderr()) }); err != nil {
				return err
			}
			now := time.Now()
			for _, it := range l.Items {
				printItem(out, "", ofClosed(it, closed), now)
			}
			if closed && len(l.Items) == 0 {
				for _, it := range l.Finished {
					printItem(out, "", it.Shown(), now)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, `print a JSON object: items (id, text, on, session {id, name} when on is a worker, link, done, until, overdue (past --until on an item the user does, or an ask), options ("<label> | <detail> (Recommended)" as given), choices (each option as {label, detail, recommended}), context (its lines) and answer for an ask, added (revision time), created (original added time), done_on, check {kind, pr, since} when it may be out of date, started {at, to} and start_late (10 minutes on) once dev todo start asked for it, status: decide, yours, starting, working, blocked, asks, waiting, idle, parked, gone, check or boss closed, none when ticked, or on someone when the workers can't be read, status_on: its worker or person, or the boss a start went to, workers_working: with working on a boss resting while its workers work, how many work, quiet for a test item (--quiet), no_details for the user's own item marked --no-details, now: what its worker does now, when known (a desktop app worker's status text; dev serve's board also reads a tmux worker's tool call or wait), progress {done, now, next, count, of, at}: worker's or doer's self-reported progress (dev agent progress, dev todo doing), pr_state: its GitHub PR's open, merged or closed at the last lookup, column: todo, progress, waiting, review or done, assignee {kind: you, boss or worker, name, running}, waiting_for: the person it waits for, needs_you when it needs the user, parked for the boss's own that no one has taken up, doing {text, at, done, next, count, of}: who does it says what they do now, part_of: the id of its other half, from: the batch item this topic came out of (dev todo add --from), updated_from: the batch item whose --replaces --from last updated it, for: an ask's item that waits on it (dev todo ask --for), waits_on {id, text, options, choices}: the open ask an item waits on, obvious: why its boss marked an open ask obvious, decided {by: manager or boss, pick, over, why, at}: an ask settled for the user with its recommended option, closed_by {kind, name}: the bot that ticked it (dev bot todo done), its reason in result, earlier {question, pick, at}: an open ask's pick of its earlier question, relayed after it changed (its card stays open), asking: the manager has its question up now (dev todo asking), finished items too), updated (unix seconds), stale; with --all an array of them, each with its boss, closed for a closed boss's, and error for a list it couldn't read (stale, no items)`)
	cmd.Flags().BoolVar(&all, "all", false, "every dev boss's list on this tmux server, the bosses with none left out: rows start with the boss")
	cmd.PersistentFlags().StringVar(&boss, "boss", "", "the boss session whose list it is: a session name, or a desktop app session's local_… id; the list, add, done and check take a closed boss too")
	list := &cobra.Command{Use: "list", Short: "Print the list: the same as dev todo", Long: "Print the list, as dev todo does without a subcommand: see dev todo --help for --json's fields and --boss.", Args: cobra.NoArgs, RunE: cmd.RunE}
	list.Flags().BoolVar(&asJSON, "json", false, "print the JSON dev todo --json describes")
	list.Flags().BoolVar(&all, "all", false, "every dev boss's list on this tmux server, as dev todo --all")
	for _, read := range []*cobra.Command{cmd, list} {
		read.Flags().BoolVar(&waiting, "waiting", false, "with --all: only what waits on the user (open items, terminal prompts), in Polish, one line each")
		read.Flags().BoolVar(&forceDisk, "disk", false, "read saved files without contacting tmux, showing bosses as closed (use --all or --boss boss-… or --boss manager)")
	}
	cmd.AddCommand(list, newTodoSetCmd(&boss), newTodoAddCmd(&boss), newTodoAskCmd(&boss), newTodoAnswerCmd(&boss), newTodoStartCmd(&boss), newTodoDoingCmd(&boss), newTodoReopenCmd(&boss), newTodoOverruleCmd(&boss), newTodoAskingCmd(&boss), newTodoShowCmd(&boss), newTodoBoardCmd(&boss), newTodoDoneCmd(&boss), newTodoClearCmd(&boss), newTodoCheckCmd(&boss), newTodoNoteCmd(&boss), newTodoTakeOverCmd(&boss), newTodoTallyCmd(&boss), newTodoDecisionsCmd(&boss), newTodoRateCmd(&boss))
	return cmd
}

func newTodoSetCmd(boss *string) *cobra.Command {
	return &cobra.Command{
		Use:   "set [item...]",
		Short: "Replace the list (items from the arguments, else stdin, one per line), numbered from 1",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo set"); err != nil {
				return err
			}
			s, err := todoStore(*boss, false, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo set"); err != nil {
				return err
			}
			items := make([]string, len(args))
			for i, a := range args {
				if items[i] = todo.Clean(a); items[i] == "" {
					return fmt.Errorf("item %d is empty", i+1)
				}
			}
			if len(args) == 0 {
				if items, err = lines(cmd.InOrStdin()); err != nil {
					return err
				}
			}
			if len(items) == 0 {
				return errors.New("no items (dev todo clear empties the list)")
			}
			now := time.Now()
			if err := s.Set(items, now); err != nil {
				return err
			}
			return printCount(cmd.OutOrStdout(), s, "", now)
		},
	}
}

// longItem is the text length over which dev todo add warns.
const longItem = 120

func warnLong(stderr io.Writer, text string) {
	if n := utf8.RuneCountInString(text); n > longItem {
		fmt.Fprintf(stderr, "⚠ long item (%d characters): keep a short title, put details in --context\n", n)
	}
}

func warnNoDetails(s todo.Store, stderr io.Writer, id int, now time.Time) {
	l, err := s.Read(now)
	if err != nil {
		fmt.Fprintf(stderr, "⚠ details not checked: %v\n", err)
		return
	}
	for _, it := range l.Items {
		if it.ID == id && it.NeedsDetails() {
			fmt.Fprintln(stderr, "⚠ no details: add them with --details (what it is and why, where it stands, what done looks like; for a waiting item who, what was asked, when and where)")
		}
	}
}

// hintSimilar points ask id, just asked, decided or replaced (action, which words the advice), at an ask of the list that
// asks the same decision (todo.Similar): an open one, else the newest answered in the last day: one ask per decision.
func hintSimilar(s todo.Store, stderr io.Writer, id int, action string, now time.Time) {
	l, err := s.Read(now)
	if err != nil {
		fmt.Fprintf(stderr, "⚠ similar asks not checked: %v\n", err)
		return
	}
	i := slices.IndexFunc(l.Items, func(it todo.Shown) bool { return it.ID == id })
	if i < 0 {
		fmt.Fprintf(stderr, "⚠ similar asks not checked: #%d not on the list\n", id)
		return
	}
	if l.Items[i].Quiet {
		return
	}
	text := l.Items[i].Text
	similar := func(other string, options []string, quiet bool) bool {
		return len(options) > 0 && !quiet && todo.Similar(other, text)
	}
	hinted := false
	for _, it := range l.Items {
		if it.ID != id && !it.Done && similar(it.Text, it.Options, it.Quiet) {
			hinted = true
			fmt.Fprintf(stderr, "⚠ #%d looks like open ask #%d %q: one ask per decision: ", id, it.ID, it.Text)
			switch action {
			case "decided":
				fmt.Fprintf(stderr, "if it is the same decision, tick the open duplicate (dev todo done %d --result 'decided in #%d') and tell the user what was decided\n", it.ID, id)
			case "replaced":
				fmt.Fprintf(stderr, "if it is the same decision, keep the current question on one item and tick the duplicate\n")
			default:
				fmt.Fprintf(stderr, "if it is the same one, put the new question in its place (dev todo ask --replaces %d) and tick #%d (dev todo done %d --result 'asked in #%d')\n", it.ID, id, id, it.ID)
			}
		}
	}
	if hinted {
		return
	}
	answered := slices.Clone(l.Finished)
	for _, it := range l.Items {
		if it.ID != id && it.Done {
			answered = append(answered, todo.Finished{ID: it.ID, Text: it.Text, Answer: it.Answer, Options: it.Options, Quiet: it.Quiet, Decided: it.Decided, DoneAt: it.DoneAt})
		}
	}
	slices.SortStableFunc(answered, func(a, b todo.Finished) int { return cmp.Compare(b.DoneAt, a.DoneAt) })
	for _, f := range answered {
		if f.Answer != "" && similar(f.Text, f.Options, f.Quiet) {
			how := "answered"
			if f.Decided != nil {
				how = "decided by " + f.Decided.By
			}
			age := max(now.Sub(time.Unix(f.DoneAt, 0)), 0)
			ago := inbox.Span(age)
			if age < time.Minute {
				ago = fmt.Sprintf("%ds", int(age/time.Second))
			}
			if action == "decided" {
				fmt.Fprintf(stderr, "⚠ #%d looks like ask #%d %q, %s %q %s ago: if it is the same decision, check whether that answer still holds before acting on the new decision\n", id, f.ID, f.Text, how, f.Answer, ago)
				return
			}
			fmt.Fprintf(stderr, "⚠ #%d looks like ask #%d %q, %s %q %s ago: if it is the same decision, ask again only if that answer no longer holds, else tick #%d (dev todo done %d --result 'settled in #%d') and act on it\n", id, f.ID, f.Text, how, f.Answer, ago, id, id, f.ID)
			return
		}
	}
}

// waitingFor is person as an item's on, refused when it names what --on means otherwise: me, boss, this list's own
// boss (own), or a session the boss started.
func waitingFor(person, own, boss string, closed bool, stderr io.Writer) (string, error) {
	switch {
	case strings.EqualFold(person, todo.Me), strings.EqualFold(person, todo.Boss), own != "" && strings.EqualFold(person, own):
		return "", fmt.Errorf("--waiting-for %s: not a person: the user's own is --on me, your own task --on boss", person)
	}
	if closed {
		return person, nil
	}
	ws, err := todoWorkers(boss, stderr)
	if err != nil {
		return "", err
	}
	if w, ok := todo.Match(person, ws); ok {
		// Its name, unless another worker shares it or --on reads it as me or boss
		on := w.Name
		if m, ok := todo.Match(w.Name, ws); !ok || m.ID != w.ID || strings.EqualFold(on, todo.Me) || strings.EqualFold(on, todo.Boss) {
			on = w.ID
		}
		return "", fmt.Errorf("--waiting-for %s: a session you started: --on %s", person, on)
	}
	return person, nil
}

func newTodoAddCmd(boss *string) *cobra.Command {
	var it todo.Item
	var until, person, priority, start, due string
	var replaces int
	cmd := &cobra.Command{
		Use:   "add <item>",
		Short: "Add an item (or put it in place of an open one, --replaces, which may leave out its text); prints its number",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo add"); err != nil {
				return err
			}
			it.On, person = todo.Clean(it.On), todo.Clean(person)
			waiting := cmd.Flags().Changed("waiting-for")
			switch {
			case it.On != "" && waiting:
				return errors.New("--on or --waiting-for, not both")
			case waiting && person == "":
				return errors.New("--waiting-for: no person")
			}
			s, closed, err := listStoreOf(*boss, false, true, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo add"); err != nil {
				return err
			}
			switch {
			case len(args) == 1:
				if it.Text = todo.Clean(args[0]); it.Text == "" {
					return errors.New("empty item")
				}
			case !cmd.Flags().Changed("replaces"):
				return errors.New("no item: only --replaces keeps the item's text")
			}
			if it.Context, err = contextLines(it.Context); err != nil {
				return err
			}
			if it.Details, err = detailsFlag(cmd, it.Details); err != nil {
				return err
			}
			if it.NoDetails && it.Details != "" {
				return errors.New("--details or --no-details, not both")
			}
			stderr := cmd.ErrOrStderr()
			// A desktop app boss's list has no name: its own is its session id
			own := s.Boss()
			if own == "" {
				_, own, _ = todoBoss(*boss)
			}
			switch {
			case waiting:
				if it.On, err = waitingFor(person, own, *boss, closed, stderr); err != nil {
					return err
				}
			case strings.EqualFold(it.On, todo.Me):
				it.On = todo.Me
			case strings.EqualFold(it.On, todo.Boss):
				it.On = todo.Boss
				fmt.Fprintln(stderr, "on boss: your own task, to do until you work on it")
			case closed && own != "" && strings.EqualFold(it.On, own):
				it.On = todo.Boss
			case closed && it.On != "":
				// Its workers are told by their boss's session, which is gone
				var linked []todo.Session
				if old := shownItem(s, replaces, time.Now()); old != nil && old.Session != nil {
					linked = append(linked, *old.Session)
				}
				if w, ok := todo.Match(it.On, linked); ok {
					it.On, it.Session = w.Name, &w
				} else {
					fmt.Fprintf(stderr, "on %s: kept as a person's name, as %s is closed: link a worker once it runs\n", it.On, *boss)
				}
			case it.On != "":
				// A worker of this boss's is linked, so its board shows the worker's state, or that it's gone
				ws, err := todoWorkers(*boss, stderr)
				if err != nil {
					return err
				}
				if w, ok := todo.Match(it.On, ws); ok {
					it.On, it.Session = w.Name, &w
				} else if own != "" && strings.EqualFold(it.On, own) {
					fmt.Fprintf(stderr, "on %s: this list's own boss, so your own task, as --on boss\n", it.On)
					it.On = todo.Boss
				} else {
					fmt.Fprintf(stderr, "no session %s: a person is --waiting-for %s, your own task --on boss\n", it.On, it.On)
				}
			}
			now := time.Now()
			if until != "" {
				t, err := todo.ParseUntil(until, now)
				if err != nil {
					return err
				}
				it.Until = t.Unix()
			}
			if err := parseScheduleFlags(cmd, &it, priority, start, due, cmd.Flags().Changed("replaces"), now); err != nil {
				return err
			}
			var prev *todo.Shown
			if cmd.Flags().Changed("replaces") {
				prev = shownItem(s, replaces, now)
			}
			// Only once all is checked: a desktop boss's first call takes over an earlier list
			if *boss == "" {
				if err := tryAdoptable(*boss, func(t todo.Store) error {
					t = t.NeedDetails()
					if cmd.Flags().Changed("replaces") {
						return t.Replace(replaces, it, now)
					}
					_, err := t.Add(it, now)
					return err
				}); err != nil {
					return err
				}
				if s, err = todoStore(*boss, true, stderr); err != nil {
					return err
				}
			}
			s = s.NeedDetails()
			if cmd.Flags().Changed("replaces") {
				if err := s.Replace(replaces, it, now); err != nil {
					return err
				}
				warnLong(cmd.ErrOrStderr(), it.Text)
				warnNoDetails(s, cmd.ErrOrStderr(), replaces, now)
				if closed {
					fmt.Fprintln(stderr, "dev todo: "+*boss+" is closed: its list was updated")
				} else if it.On == todo.Me || it.Text != "" {
					replacedWaits(s, *boss, cmd.ErrOrStderr(), replaces, now, prev)
				}
				baseline(s, cmd.ErrOrStderr())
				return printCount(cmd.OutOrStdout(), s, "replaced "+strconv.Itoa(replaces)+" · ", now)
			}
			id, err := s.Add(it, now)
			if err != nil {
				return err
			}
			warnLong(cmd.ErrOrStderr(), it.Text)
			warnNoDetails(s, cmd.ErrOrStderr(), id, now)
			if closed {
				fmt.Fprintln(stderr, "dev todo: "+*boss+" is closed: its list was updated")
			} else if !it.Quiet && (it.On == "" || it.On == todo.Me) {
				waitsOnYou(*boss, cmd.ErrOrStderr(), id, it.Text, nil, true)
			}
			baseline(s, cmd.ErrOrStderr())
			return printCount(cmd.OutOrStdout(), s, "added "+strconv.Itoa(id)+" · ", now)
		},
	}
	cmd.Flags().StringVar(&it.On, "on", "", "who does it, when not the user: a session it started, worker or boss (its name or local_… id; its boards show its live state, or that it's gone); boss, or this boss's own name: the boss's own task; me: the user's own (with --replaces, gives it back); any other name: a person, as --waiting-for")
	cmd.Flags().StringVar(&person, "waiting-for", "", "the person it waits for, no session (a reviewer, a teammate)")
	cmd.Flags().StringVar(&it.Link, "link", "", "a link for it, e.g. its PR's URL")
	cmd.Flags().StringVar(&until, "until", "", `local time: 15:30 (today), 2026-11-16 (that day's end), "2026-11-16 10:00"; an item the user does, or an ask, stays open as overdue and its boss gets one note, any other item ticks itself`)
	cmd.Flags().StringVar(&priority, "priority", "", "item priority: high, normal (default) or low")
	cmd.Flags().StringVar(&start, "start", "", `defer from boss start list and stale checks until local date/time: 2026-11-16 (00:00), "2026-11-16 09:00" or 15:30 (with --replaces, "" or - clears)`)
	cmd.Flags().StringVar(&due, "due", "", `true deadline (never auto-ticks; marks overdue past time for any owner): 15:30, 2026-11-16 (that day's end) or "2026-11-16 10:00" (with --replaces, "" or - clears)`)
	cmd.Flags().StringVar(&it.DoneOn, "done-on", "", "tick it by itself once its --link GitHub PR is merged, approved or green (checks passed), its first lookup included, and tell the boss; only this flag does, never the item's text")
	cmd.Flags().StringVar(&it.Ends, "ends", "", "dev ticks it by itself once its own state shows it over, and tells the boss: restart:<version> once every running coordinator (the manager, each dev boss) started fresh on that dev version or later (a /clear or resume isn't one); test:<version> once a test:<newer version> item is on this list (the tick names it)")
	cmd.Flags().StringArrayVar(&it.Context, "context", nil, "a line of context under the item, in order (with --replaces, replaces its context)")
	cmd.Flags().StringVar(&it.Details, "details", "", detailsHelp)
	cmd.Flags().IntVar(&replaces, "replaces", 0, "put it in place of open item n, keeping n's number, place and the text, --on, --link, --until, --done-on, --ends, --context, --details, --part-of not given (a passed --until goes when another one gets it), and its doing line unless --on changes")
	cmd.Flags().BoolVar(&it.NoDetails, "no-details", false, "an item the user does that needs no details, kept on it (never marked or counted as missing them) while the user does it without details (--details, --on or --waiting-for drop it); a waiting item still warns: without it or that mark, one the user does with none (none given, none kept by --replaces) is refused")
	cmd.Flags().BoolVar(&it.Quiet, "quiet", false, quietHelp)
	cmd.Flags().IntVar(&it.PartOf, "part-of", 0, "the other half of a task split between two assignees: open item n, not linked yet; both show the link until one leaves the list")
	cmd.Flags().IntVar(&it.From, "from", 0, "the batch item this topic came out of (many-to-one; with --replaces, marks it updated from that batch)")
	return cmd
}

func newTodoAskCmd(boss *string) *cobra.Command {
	var it todo.Item
	var replaces int
	var decided, knew, basis, unless, basisRefRaw, handOnBoss, briefArg, briefFile, priority, start, due string
	cmd := &cobra.Command{
		Use:   "ask [<question>]",
		Short: "Put a decision on the list for the user, with the options to pick from; prints its number",
		Long: `Put a decision on the list for the user, with its options (the recommended one marked "(Recommended)"),
and go on: the boss doesn't wait for it. The question is at most 100 characters, its findings go in --context lines (at most 3: two findings and a file's path);
an option is "<label> | <detail>", its label at most 30 characters. The user answers with dev todo answer (a pick or their own words), which
ticks it and sends the boss "you answered #<n> \"<question>\": <answer>". --replaces <n> corrects open ask n in place,
keeping its number: a pick the user made before it still answers it while the question and the option picked stay.
--for <n> links it to open item n that waits on its answer: n's card and opened item show "waits on your answer to
#<ask>" with its options, an answer there answering the ask; --replaces keeps the link.
--obvious '<why>' marks an ask with one recommended option whose others make little sense, and that is no matter of
money, the usage limit, scope, outward-facing, hard-to-undo steps, secrets or taste: the manager may settle it with
that option (dev todo answer --recommended). --decided '<why>' is an easy decision the boss settles itself: the ask goes
on the list ticked at once with its recommended option, decided for the user by the boss, for them to overrule.
--type says what kind of decision it is; a project with bot on (projects.toml) needs it on its boss's new asks and
--decided, not on a test item (--quiet), and --replaces keeps it unless given.
One ask per decision: a new ask sharing its topic words with an open ask of the list warns to put it in that one's place
(--replaces), else with one answered in the last day, to ask again only if that answer no longer holds. --decided and a --replaces
with a new question warn too.`,
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo ask"); err != nil {
				return err
			}
			replace := cmd.Flags().Changed("replaces")
			switch {
			case len(args) == 1:
				if it.Text = todo.Clean(args[0]); it.Text == "" {
					return errors.New("empty question")
				}
			case !replace:
				return errors.New("no question: only --replaces keeps the ask's question")
			case len(it.Options) == 0 && len(it.Context) == 0 && it.Link == "" && !it.Quiet && !cmd.Flags().Changed("details") && !cmd.Flags().Changed("for") && !cmd.Flags().Changed("obvious") && !cmd.Flags().Changed("hand-on") && !cmd.Flags().Changed("brief") && !cmd.Flags().Changed("brief-file") && !cmd.Flags().Changed("type") && !cmd.Flags().Changed("action") && !cmd.Flags().Changed("priority") && !cmd.Flags().Changed("start") && !cmd.Flags().Changed("due"):
				return errors.New("--replaces: nothing to correct: give the question, --option, --context, --details, --link, --for, --type, --priority, --start, --due, --quiet, --obvious, --hand-on or --brief")
			}
			if it.For < 0 {
				return fmt.Errorf("--for %d: an item's number, or 0 to unlink", it.For)
			}
			if cmd.Flags().Changed("type") {
				if *boss != "" {
					return errors.New("only the list's own boss gives its asks a --type: leave out --boss")
				}
				if err := todo.CheckTypeWithStore(nil, "", it.Type); err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("action") {
				switch {
				case *boss != "":
					return errors.New("only the list's own boss names its ask's --action: leave out --boss")
				case cmd.Flags().Changed("decided"):
					return errors.New("--action is for an open ask, --decided settles it now: give one")
				case it.Action == "":
					return errors.New("--action is empty (with --replaces, - removes it)")
				case it.Action == todo.NoAction && !replace:
					return errors.New("--action - removes an ask's action: only with --replaces")
				}
			}
			markObvious, markDecided := cmd.Flags().Changed("obvious"), cmd.Flags().Changed("decided")
			hasReasonFlags := cmd.Flags().Changed("knew") || cmd.Flags().Changed("basis") || cmd.Flags().Changed("unless") || cmd.Flags().Changed("basis-ref")
			marks := markObvious || markDecided
			switch {
			case hasReasonFlags && !markDecided:
				return errors.New("--knew, --basis, --unless and --basis-ref go with --decided")
			case marks && *boss != "":
				return errors.New("only the list's own boss marks or decides its asks: leave out --boss")
			case markObvious && markDecided:
				return errors.New("--obvious leaves the ask to the manager, --decided settles it now: give one")
			case markDecided && replace:
				return fmt.Errorf("--decided settles a new ask, not open ask %d: run this without --replaces, with the question and options, then tick that one (dev todo done %d --result '<what was decided>')", replaces, replaces)
			case markDecided && cmd.Flags().Changed("for"):
				return errors.New("--decided settles the ask now, so no item waits on its answer: run it again without --for")
			}
			it.Obvious, decided = todo.Clean(it.Obvious), todo.Clean(decided)
			switch {
			case markObvious && it.Obvious == todo.NotObvious && !replace:
				return errors.New("--obvious - removes the mark of an ask: only with --replaces")
			case markObvious && it.Obvious == "":
				return errors.New("--obvious needs why the ask is obvious (with --replaces, - removes the mark)")
			}
			var decideReason todo.DecisionReason
			if markDecided {
				basisRef, err := todo.ParseBasisRef(basisRefRaw)
				if err != nil {
					return err
				}
				decideReason, err = todo.CheckDecisionReason(todo.DecisionReason{
					Knew:     knew,
					Why:      decided,
					Basis:    basis,
					Unless:   unless,
					BasisRef: basisRef,
				}, "--decided", 0, !it.Quiet, it.Type)
				if err != nil {
					return err
				}
			}
			if replace && cmd.Flags().Changed("for") && it.For == 0 {
				it.For = todo.NoFor
			}
			if handOnBoss != "" || briefArg != "" || briefFile != "" {
				spec, err := parseHandOnFlags(cmd, handOnBoss, briefArg, briefFile, replace)
				if err != nil {
					return err
				}
				it.HandOn = spec
				if len(it.Options) == 0 && !replace {
					it.Options = []string{
						inbox.HandItOn + " | send brief to " + spec.TargetBoss + " (Recommended)",
						inbox.DropIt + " | cancel hand-on",
					}
				}
			}
			if len(it.Options) == 0 && !replace {
				return errors.New(`no --option: give the user the options to pick from, the recommended one marked "(Recommended)"`)
			}
			if len(it.Options) > todo.MaxOptions {
				return fmt.Errorf("%d options, at most %d", len(it.Options), todo.MaxOptions)
			}
			var labels []string
			for i, o := range it.Options {
				c := todo.Split(todo.Clean(o))
				if c.Label == "" {
					return fmt.Errorf("option %d is empty", i+1)
				}
				if slices.ContainsFunc(labels, func(x string) bool { return strings.EqualFold(x, c.Label) }) {
					return fmt.Errorf("option %d repeats %q", i+1, c.Label)
				}
				labels, it.Options[i] = append(labels, c.Label), c.String()
			}
			// A replace keeping its options is checked against them in the store
			if len(it.Options) > 0 && it.Obvious != todo.NotObvious {
				if err := todo.CheckObvious(it.Obvious+decided, it.Options); err != nil {
					return err
				}
			}
			context, err := contextLines(it.Context)
			if err != nil {
				return err
			}
			it.Context = context
			// Before any store opens, as detailsFlag
			if err := todo.CheckContext(it.Context); err != nil {
				return err
			}
			if it.Details, err = detailsFlag(cmd, it.Details); err != nil {
				return err
			}
			now := time.Now()
			if err := parseScheduleFlags(cmd, &it, priority, start, due, replace, now); err != nil {
				return err
			}
			if markDecided {
				s, err := todoStore(*boss, true, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo ask"); err != nil {
					return err
				}
				if !it.Quiet && s.Boss() != todo.ViaManager {
					if todo.IsBossRestrictedType(it.Type) {
						return fmt.Errorf("--decided cannot be used for --type %s: communication, preference, and custom-kind decisions go to the manager as an open dev todo ask", it.Type)
					}
				}
				agentKind, model := deciderMeta(tmux.New(), os.Getenv("TMUX_PANE"))
				id, err := s.WithJournalDecider(agentKind, model).Decide(it, decideReason, now)
				if err != nil {
					return err
				}
				hintSimilar(s, cmd.ErrOrStderr(), id, "decided", now)
				baseline(s, cmd.ErrOrStderr())
				return printCount(cmd.OutOrStdout(), s, "decided "+strconv.Itoa(id)+" · ", now)
			}
			// Only once all is checked: a desktop boss's first call takes over an earlier list
			if replace || it.For != 0 {
				if err := tryAdoptable(*boss, func(t todo.Store) error {
					if !replace {
						_, err := t.Add(it, now)
						return err
					}
					_, err := t.ReplaceAsk(replaces, it, now)
					return err
				}); err != nil {
					return err
				}
			}
			s, err := todoStore(*boss, true, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo ask"); err != nil {
				return err
			}
			if replace {
				prev := shownItem(s, replaces, now)
				if markObvious && it.Obvious != todo.NotObvious && !it.Quiet && s.Boss() != todo.ViaManager {
					effType := it.Type
					if effType == "" && prev != nil {
						effType = prev.Type
					}
					if effType == "" {
						return errors.New("--obvious needs --type (technical: local_check, work_order, other; draft, people and taste go to the manager as a plain open ask)")
					}
					if todo.IsBossRestrictedType(effType) {
						return fmt.Errorf("--obvious cannot be used with --type %s: submit as a plain ask (or clear the mark with --replaces %d --obvious -)", effType, replaces)
					}
				}
				renamed, err := s.ReplaceAsk(replaces, it, now)
				if err != nil {
					return err
				}
				warnNoDetails(s, cmd.ErrOrStderr(), replaces, now)
				// Only a new question is news to the boss above: it reads the rest from the list
				if renamed {
					hintSimilar(s, cmd.ErrOrStderr(), replaces, "replaced", now)
					replacedWaits(s, *boss, cmd.ErrOrStderr(), replaces, now, prev)
				}
				baseline(s, cmd.ErrOrStderr())
				return printCount(cmd.OutOrStdout(), s, "replaced "+strconv.Itoa(replaces)+" · ", now)
			}
			if markObvious && it.Obvious != todo.NotObvious && !it.Quiet && s.Boss() != todo.ViaManager {
				if it.Type == "" {
					return errors.New("--obvious needs --type (technical: local_check, work_order, other; draft, people and taste go to the manager as a plain open ask)")
				}
				if todo.IsBossRestrictedType(it.Type) {
					return fmt.Errorf("--obvious cannot be used with --type %s: submit as a plain ask so the manager checks an approved rule or escalates to the user", it.Type)
				}
			}
			id, err := s.Add(it, now)
			if err != nil {
				return err
			}
			warnNoDetails(s, cmd.ErrOrStderr(), id, now)
			if !it.Quiet {
				hintSimilar(s, cmd.ErrOrStderr(), id, "asked", now)
				waitsOnYou(*boss, cmd.ErrOrStderr(), id, it.Text, it.Options, true)
				notifyAsk(*boss, cmd.ErrOrStderr(), s, id, now)
			}
			baseline(s, cmd.ErrOrStderr())
			return printCount(cmd.OutOrStdout(), s, "asked "+strconv.Itoa(id)+" · ", now)
		},
	}
	cmd.Flags().IntVar(&replaces, "replaces", 0, "correct open ask n in place, keeping its number and the question, options, --context, --details, --link not given (and --quiet once set)")
	cmd.Flags().StringArrayVar(&it.Options, "option", nil, `an option, in order, up to 9: "<label> | <detail>", the label at most 30 characters (what an answer names), the detail its cost or effect; the recommended one ends with "(Recommended)"`)
	cmd.Flags().StringArrayVar(&it.Context, "context", nil, "a line of context under the question, in order, up to 3: two findings, then a file's path")
	cmd.Flags().StringVar(&it.Details, "details", "", detailsHelp)
	cmd.Flags().StringVar(&it.Link, "link", "", "a link for it, e.g. its PR's URL")
	cmd.Flags().BoolVar(&it.Quiet, "quiet", false, quietHelp)
	cmd.Flags().IntVar(&it.For, "for", 0, "open item n of this list that waits on this answer: its card and opened item show the ask's options (with --replaces, links it anew; 0 unlinks it)")
	cmd.Flags().StringVar(&it.Obvious, "obvious", "", "why the ask is obvious, one line: the manager may settle it with its one recommended option (kept by a --replaces that keeps the question and options; - removes it)")
	cmd.Flags().StringVar(&decided, "decided", "", "why this option was chosen, one line (<=300 chars): settled now by the boss with its one recommended option, ticked (requires --knew, --basis, --unless, --type)")
	cmd.Flags().StringVar(&knew, "knew", "", "with --decided: the facts the decision rests on, one line (<=200 chars)")
	cmd.Flags().StringVar(&basis, "basis", "", "with --decided: the rule, earlier decision or agreed plan, one line (<=150 chars)")
	cmd.Flags().StringVar(&unless, "unless", "", "with --decided: what would change the choice, one line (<=200 chars)")
	cmd.Flags().StringVar(&basisRefRaw, "basis-ref", "", "with --decided: optional link to an earlier decision or answer (<project>:<seq>)")
	cmd.Flags().StringVar(&it.Action, "action", "", "what Auto Mode may do by answering it, only by the list's own boss; without one, or with a --type only the user decides, it waits for the user (kept by a --replaces that keeps the question and options; - removes it): "+strings.Join(config.KnownAutoModeActions, ", "))
	cmd.Flags().StringVar(&it.Type, "type", "", "what kind of decision it is, only by the list's own boss: "+strings.Join(todo.Types, ", "))
	cmd.Flags().StringVar(&priority, "priority", "", "item priority: high, normal (default) or low")
	cmd.Flags().StringVar(&start, "start", "", `defer from boss start list until local date/time: 2026-11-16 (00:00), "2026-11-16 09:00" or 15:30 (with --replaces, "" or - clears)`)
	cmd.Flags().StringVar(&due, "due", "", `true deadline (never auto-ticks; marks overdue past time): 15:30, 2026-11-16 (that day's end) or "2026-11-16 10:00" (with --replaces, "" or - clears)`)
	cmd.Flags().StringVar(&handOnBoss, "hand-on", "", "target boss session for a non-blocking hand-on approval card (requires --brief or --brief-file)")
	cmd.Flags().StringVar(&briefArg, "brief", "", "exact immutable brief text for --hand-on (- reads stdin)")
	cmd.Flags().StringVar(&briefFile, "brief-file", "", "path to file holding exact immutable brief text for --hand-on")
	cmd.MarkFlagsMutuallyExclusive("brief", "brief-file")
	return cmd
}

func parseHandOnFlags(cmd *cobra.Command, handOnBoss, briefArg, briefFile string, replace bool) (*todo.HandOnSpec, error) {
	if briefArg != "" && briefFile != "" {
		return nil, errors.New("--brief and --brief-file are mutually exclusive")
	}
	if handOnBoss == "" && !replace {
		return nil, errors.New("--brief / --brief-file require --hand-on <boss>")
	}
	if handOnBoss != "" && !strings.HasPrefix(handOnBoss, "boss-") {
		handOnBoss = "boss-" + handOnBoss
	}
	var briefText string
	switch {
	case briefFile != "":
		b, err := os.ReadFile(briefFile)
		if err != nil {
			return nil, fmt.Errorf("--brief-file %s: %w", briefFile, err)
		}
		briefText = strings.TrimRight(string(b), "\n")
	case briefArg == "-":
		if cmd.Flags().Changed("details") && cmd.Flag("details").Value.String() == "-" {
			return nil, errors.New("cannot read both --details - and --brief - from stdin")
		}
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxDetailsBytes+1))
		if err != nil {
			return nil, fmt.Errorf("--brief -: %w", err)
		}
		if len(b) > maxDetailsBytes {
			return nil, fmt.Errorf("--brief -: stdin exceeds %d bytes", maxDetailsBytes)
		}
		briefText = strings.TrimRight(string(b), "\n")
	case briefArg != "":
		briefText = strings.TrimRight(briefArg, "\n")
	case !replace:
		return nil, errors.New("--hand-on requires --brief or --brief-file")
	}
	if briefText == "" && !replace {
		return nil, errors.New("--hand-on brief cannot be empty")
	}
	var sha string
	if briefText != "" {
		sha = inbox.ExactSum(briefText)
	}
	return &todo.HandOnSpec{
		TargetBoss:  handOnBoss,
		Brief:       briefText,
		BriefSHA256: sha,
		Revision:    1,
	}, nil
}

const detailsHelp = "its longer text: what it is and why, where it stands, what done looks like (for a waiting item also who, what was asked, when, where; expected on every item but a worker's or --quiet: add refuses one the user does without, unless --no-details, else a warning); its steps, what's out of scope; for a message to send (mail, chat, comment), its state in a first \"Stan:\" (\"Status:\") paragraph (\"Status: Draft ready, not sent\" or \"Status: Sent <when> to <whom>, <where>\"), then the draft as plain paragraphs after the sections; at most 4000 characters, a blank line between paragraphs, \"- \" lines for a list; a paragraph starting \"Stan:\", \"Po co:\", \"Gotowe, gdy:\", \"Termin:\", \"Rekord:\" (or \"Status:\", \"Why:\", \"Done when:\", \"Due:\", \"Record:\") shows as a labelled row in the item popup and page, Stan first (an empty label stays plain and allows more sections, while an unlabelled paragraph after a section ends them); - reads it from stdin (with --replaces, replaces its details)"

const maxDetailsBytes = 64 << 10

// detailsFlag is --details as stored (todo.CleanDetails), read from stdin for -; given but empty is an error.
func detailsFlag(cmd *cobra.Command, raw string) (string, error) {
	if !cmd.Flags().Changed("details") {
		return "", nil
	}
	stdin := raw == "-"
	if stdin {
		// Bytes enough for MaxDetails characters, however spaced: a log piped in by mistake is refused, not read whole
		b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxDetailsBytes+1))
		switch {
		case err != nil:
			return "", fmt.Errorf("--details -: %w", err)
		case len(b) > maxDetailsBytes:
			return "", fmt.Errorf("--details -: stdin is over %d bytes, at most %d characters kept", maxDetailsBytes, todo.MaxDetails)
		}
		raw = string(b)
	}
	switch raw = todo.CleanDetails(raw); {
	case raw == "" && stdin:
		return "", errors.New("--details -: stdin is empty")
	case raw == "":
		return "", errors.New("--details is empty")
	}
	// Before any store opens: a desktop boss's first write takes over an earlier list
	return raw, todo.CheckDetails(raw)
}

const quietHelp = "a test item: a TEST tag on the boards, left out of their tallies and roll-ups (a column still lists it), the boss above not told; kept by --replaces"

const whyHelp = "why you picked it, kept in the OpenBot journal of a project with bot on"

func newTodoAnswerCmd(boss *string) *cobra.Command {
	var question, via, why, knew, basis, unless, basisRefRaw, handOnSHA, chat string
	var handOnRev, ruleNum int
	var handOnOptions []string
	var recommended bool
	cmd := &cobra.Command{
		Use:   "answer <boss> <n> <option|text>",
		Short: "Answer item n on a dev boss's list, as the user: ticks it and sends the boss what was answered",
		Long: `Answer ask n (dev todo ask) on the list of dev boss session <boss>, as the user: an option's number or label, or your own
words. It ticks the item and the boss's inbox gets "you answered #<n> \"<question>\": <answer>", which the boss
takes as the user's answer. Refused in an agent's session, so no Claude answers for the user,
and for a desktop app boss, which has no dev inbox: answer it in its chat. --question refuses the answer unless item n
still reads that text (item numbers restart once a list empties). A hand-on card's whole brief prints first, and "Hand
it on" asks for your yes in a terminal. --via manager without --recommended or --chat is for a
manager started before its questions were cards, relaying the user's pick in its AskUserQuestion: only in the manager's coordinator pane, for an item
older than that pick; the dialog's question that starts "<project> #<n>: " and contains --question (one of up to 4,
each relayed once; one left unanswered or "Leave it open" leaves its item open; none beside a hand-on question, which
stays alone in its dialog), the answer must be the option picked there (or what they typed under Other), and the note
quotes it: "you answered #<n> \"<question>\" via manager (\"<question> picked <pick>\"): <answer>"; the command prints the
receipt "#<n> answered, received by <boss>", then "(in its inbox, not read yet)" while it waits there (don't relay it again). The pick is the
user's latest dialog, typed messages after it or not; without --chat, a typed message does not answer a card.
--chat '<their words>' --via manager closes an open card (a boss's or the manager's own) from the user's latest message
in the manager chat: requires --question and a non-numeric option label or verbatim custom words; dev verifies human
provenance (terminal typed/queued, authenticated /manager page without images, or accepted suggestion right after a
manager reply — on agy only authenticated /manager page messages without images, refused on codex and on peer/plugin/hook/dev/pasted/quoted/image messages), the exact card number
(plus project/boss name when two lists share that number), unambiguous match to one option or verbatim custom words (never
bare "tak"/"yes"/"ok" on non-yes/no cards, conditions, prohibitions, withdrawals, consent challenges, or questions), that
the card is strictly older than the verified submission and unchanged since opened/edited, and durable one-shot use per
message across session restarts (recorded as typed/page/suggestion in card history and dev agent handoffs). Refused for
untyped cards (requires affirmative --type: local_check, work_order, new_scope, taste, or people with explicit
imperative "send"/"wyślij" in the verified answer), hand-on cards, manager clear offers, permission prompts, OpenBot
projects, and other/money/access_secrets/irreversible asks. An
item the user answered meanwhile elsewhere sends nothing, saying who answered what where: an error only for another
answer. Answered other than via manager, a running boss under a boss tells the one above ("ask answered"),
skipping the manager when OpenBot is enabled for the project.
--recommended --via manager is the manager settling a boss's ask with its one recommended option, no pick needed: one
its boss marked obvious (dev todo ask --obvious with a technical --type), an unmarked technical ask with --why '<one line>'
(why it is cheap, reversible and inside what the user agreed), or a rule-authorized ask (such as --type draft) with --rule <n>
naming an active approved rule in ~/.config/dev/decisions/ (dev enforces active state, scope, type, and the 5/day draft cap),
never a hand-on card. The answer names that option as the manager
checked it, refused once it is no longer the recommended one; only from the manager's coordinator pane, never the
manager's own, a permission prompt or a dialog. The item records it as decided for the user by the manager, with the
mark's why, --why or rule name, and the boss's note says so: "you answered #<n> \"<question>\" settled by the manager with your recommended option: <answer>".`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			reason := ""
			if recommended {
				why = todo.Clean(why)
			} else {
				reason = why
			}
			hasReasonFlags := cmd.Flags().Changed("knew") || cmd.Flags().Changed("basis") || cmd.Flags().Changed("unless") || cmd.Flags().Changed("basis-ref")
			switch {
			case hasReasonFlags && !recommended:
				return errors.New("--knew, --basis, --unless and --basis-ref go with --recommended --via manager")
			case via != "" && via != inbox.Manager:
				return fmt.Errorf("--via %s: only --via %s", via, inbox.Manager)
			case cmd.Flags().Changed("rule") && !recommended:
				return errors.New("--rule goes with --recommended --via manager")
			case cmd.Flags().Changed("rule") && ruleNum < 1:
				return fmt.Errorf("--rule %d: rule number must be 1 or more", ruleNum)
			case recommended && via == "":
				return errors.New("--recommended is the manager settling a boss's ask: needs --via manager")
			case chat != "" && via == "":
				return errors.New("--chat closes a card from the user's message in manager chat: needs --via manager")
			case chat != "" && recommended:
				return errors.New("--chat and --recommended cannot be combined")
			case chat != "" && (handOnRev != 0 || handOnSHA != "" || handOnOptions != nil):
				return errors.New("--chat cannot answer a hand-on card")
			case reason != "" && via != "":
				return errors.New("--why with --via manager is why the manager settles an unmarked ask: only with --recommended")
			case len(args) == 2 && recommended:
				return errors.New("--recommended needs the recommended option you checked as the answer")
			case len(args) == 2:
				return errors.New("no answer: give an option's number or label, or your own words")
			case recommended && question == "":
				return errors.New("--recommended needs --question with the item's text")
			case chat != "" && question == "":
				return errors.New("--chat needs --question with the item's text")
			case recommended && name == inbox.Manager:
				return errors.New("--recommended settles a boss's ask, never the manager's own: those are the user's")
			case agent.InAgent() && via == "":
				return errors.New("refused in an agent's session: only the user answers (in a shell, the sidebar or a board)")
			case *boss != "":
				return errors.New("the boss is answer's first argument: leave out --boss")
			case strings.HasPrefix(name, "local_"):
				return errors.New("a desktop app boss has no dev inbox: answer it in its chat")
			}
			id, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("item number %q: %w", args[1], err)
			}
			c := todoTmux()
			if recommended {
				if _, err := strconv.Atoi(args[2]); err == nil {
					return errors.New("--recommended: name the recommended option by its label, not its number (options may move)")
				}
				basisRef, err := todo.ParseBasisRef(basisRefRaw)
				if err != nil {
					return err
				}
				settleReason, err := todo.CheckDecisionReason(todo.DecisionReason{
					Knew:     knew,
					Why:      why,
					Basis:    basis,
					Unless:   unless,
					BasisRef: basisRef,
				}, "--why", ruleNum, false, "")
				if err != nil {
					return err
				}
				return settleAsk(c, cmd.OutOrStdout(), cmd.ErrOrStderr(), name, id, question, args[2], settleReason, ruleNum)
			}
			if chat != "" {
				if _, err := strconv.Atoi(strings.TrimSpace(args[2])); err == nil {
					return errors.New("--chat: name the chosen option's label or the user's custom words, not an option number")
				}
				return answerFromChat(c, cmd.OutOrStdout(), cmd.ErrOrStderr(), name, id, question, args[2], chat)
			}
			var said *inbox.Prompt // the pick's question naming the item, of a dialog's one or several
			var before int64
			var claim func() (string, func() error, error)
			if via != "" {
				manager, pick, err := managerPrompt(c)
				if err != nil {
					return err
				}
				i, err := pickIndex(cmd, c, pick, name, id, question)
				if err != nil {
					return err
				}
				said, before = pick, pick.At
				if i >= 0 {
					asked := pick.Ask(i)
					said = &asked
				}
				// A pick, or a question of one of several, answers one item, also with two answers relayed at once
				claim = func() (string, func() error, error) {
					if err := manager.Box.ClaimPick(*pick, i); err != nil {
						return "", nil, fmt.Errorf("--via manager: %w", err)
					}
					return said.Answer, func() error { return manager.Box.Unclaim(*pick, i) }, nil
				}
			}
			var expect *todo.HandOnExpect
			where := ""
			switch {
			case said != nil:
				where = todo.ViaManager
			case handOnRev != 0 || handOnSHA != "" || handOnOptions != nil:
				expect = &todo.HandOnExpect{Revision: handOnRev, BriefSHA256: handOnSHA, Options: handOnOptions}
			default:
				if expect, err = showBrief(c, cmd.InOrStdin(), cmd.OutOrStdout(), name, id, question, args[2]); err != nil {
					return err
				}
			}
			a, err := answerTick(c, name, id, question, args[2], reason, where, before, claim, expect, nil)
			var already todo.Answered
			if said != nil && errors.As(err, &already) && already.Same {
				// The user answered it elsewhere while the manager's question was up, the same way
				fmt.Fprintf(cmd.OutOrStdout(), "#%d not sent to %s: %v\n", id, name, already)
				return nil
			}
			if err != nil {
				return err
			}
			it := a.item
			note := inbox.Answer(it.ID, it.Text, it.Answer)
			if said != nil {
				note = inbox.AnswerVia(it.ID, it.Text, it.Answer, said.Text)
			}
			addHandOnApproval(it, &note)
			fate, err := a.send(c, note)
			switch {
			case !fate.Queued:
				return err
			case err != nil:
				// Answered all the same: a board shows a failed exit as an answer to give again
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev todo: #%d %s: %v\n", id, fate.Despite(name), err)
			}
			if err := recordCard(c, it); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev todo: #%d not counted in dev agent handoffs: %v\n", id, err)
			}
			if said == nil && a.pane != "" {
				tellAbove(c, a.pane, it, note, func(s string) { fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev todo: "+s) })
			}
			receipt := "sent to " + name
			switch {
			case said != nil:
				// The manager's receipt: the boss has the pick, relay it no more
				receipt = fate.Receipt("received by "+name, name)
			case a.pane == "":
				receipt = fate.Receipt(receipt, name)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "#%d answered, %s\n", id, receipt)
			return nil
		},
	}
	cmd.Flags().StringVar(&question, "question", "", "the item's text: refuse when item n reads otherwise")
	oldBoardFlag(cmd)
	cmd.Flags().StringVar(&via, "via", "", "manager: closing a card from manager chat (--chat), settling an ask (--recommended), or relaying a pick (only in the manager's coordinator pane)")
	cmd.Flags().StringVar(&chat, "chat", "", "with --via manager and --question: the user's quoted words from their latest chat message (typed, authenticated /manager page, or accepted suggestion) that name this card number and one option or custom answer")
	cmd.Flags().BoolVar(&recommended, "recommended", false, "with --via manager: settle a boss's ask with its recommended option, as the manager (an unmarked one needs --why, or --rule <n> for an active approved rule)")
	cmd.Flags().IntVar(&ruleNum, "rule", 0, "with --recommended --via manager: number of the active approved rule in ~/.config/dev/decisions/ authorizing this settlement (required for --type draft)")
	cmd.Flags().StringVar(&why, "why", "", whyHelp+"; with --recommended: why this option was chosen, one line (<=300 chars; required on all --recommended settles along with --knew, --basis, --unless)")
	cmd.Flags().StringVar(&knew, "knew", "", "with --recommended: the facts the decision rests on, one line (<=200 chars)")
	cmd.Flags().StringVar(&basis, "basis", "", "with --recommended: the rule, earlier decision or agreed plan, one line (<=150 chars)")
	cmd.Flags().StringVar(&unless, "unless", "", "with --recommended: what would change the choice, one line (<=200 chars)")
	cmd.Flags().StringVar(&basisRefRaw, "basis-ref", "", "with --recommended: optional link to an earlier decision or answer (<project>:<seq>)")
	cmd.Flags().IntVar(&handOnRev, "hand-on-rev", 0, "the revision of the hand-on card's brief you were shown, as the popup sends it with --hand-on-sha (give both; with neither, the brief prints here)")
	cmd.Flags().StringVar(&handOnSHA, "hand-on-sha", "", "the SHA-256 of that brief")
	cmd.Flags().StringArrayVar(&handOnOptions, "hand-on-option", nil, "each option shown with the brief, in order")
	_ = cmd.Flags().MarkHidden("hand-on-option")
	return cmd
}

// managerPrompt is the manager and the user's latest pick in it, typed messages since or not, else their latest
// prompt to it (a typed message), for an answer relayed from its coordinator pane.
func managerPrompt(c *tmux.Client) (inbox.Boss, *inbox.Prompt, error) {
	if err := refuseCodexManager(c, "dev todo answer --via manager"); err != nil {
		return inbox.Boss{}, nil, err
	}
	notHere := errors.New("--via manager runs only in the manager's coordinator pane")
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return inbox.Boss{}, nil, notHere
	}
	self, ok, err := inbox.Coordinator(c, pane)
	switch {
	case err != nil:
		return self, nil, err
	case !ok || self.Name != inbox.Manager:
		return self, nil, notHere
	}
	pick, err := self.Box.LatestPick()
	if err != nil || pick != nil {
		return self, pick, err
	}
	p, err := self.Box.UserPrompt()
	switch {
	case err != nil:
		return self, nil, err
	case p == nil:
		return self, nil, errors.New("--via manager: the user hasn't prompted the manager yet")
	}
	return self, p, nil
}

// asChanged ends a refused pick naming another question: the item's may have changed since the dialog asked it.
const asChanged = "; if its boss changed the question since: give --question as the dialog asked it, so the item keeps it as its earlier pick"

// pickFor refuses the user's latest pick to the manager unless one of its questions asks item id of boss, question,
// answered other than "Leave it open"; i is that question of several (Prompt.Asks), -1 for a pick of one. A question
// of several names it only by a first line "<project> #<n>: <question>" as written (the session's name when alias).
func pickFor(pick *inbox.Prompt, boss string, id int, question string, alias bool) (i int, err error) {
	switch {
	case !pick.Pick:
		return -1, errors.New("--via manager: the user's latest words here are a typed message, not a pick: the item's card stays open, the user answers it there")
	case question == "":
		return -1, errors.New("--via manager from a pick needs --question with the item's text")
	case pick.HandOnMixed:
		return -1, errors.New("--via manager: the user's dialog held a hand-on question beside others: a hand-on question stays alone in its dialog: the items' cards stay open, the user answers them there")
	case len(pick.Asks) == 0 && pick.Question == "":
		return -1, errors.New("--via manager: the user's pick held no question: the item's card stays open")
	}
	project := strings.TrimPrefix(boss, "boss-")
	item := fmt.Sprintf(" #%d: ", id)
	names := func(q string) bool {
		asked := strings.ToLower(q)
		return strings.HasPrefix(asked, strings.ToLower(project)+item) || alias && strings.HasPrefix(asked, strings.ToLower(boss)+item)
	}
	hint := ""
	p := *pick
	i = -1
	if len(pick.Asks) > 0 {
		var asked []string
		for j, q := range pick.Asks {
			asked = append(asked, fmt.Sprintf("%q", inbox.FirstLine(q.Question)))
			if names(q.Question) {
				hint = asChanged
			}
			if line := inbox.FirstLine(q.Question); line != inbox.FirstLine(project+item+question) && (!alias || line != inbox.FirstLine(boss+item+question)) {
				continue
			}
			if i >= 0 {
				return -1, fmt.Errorf("--via manager: the user's dialog asked %s #%d twice: its card stays open", boss, id)
			}
			i = j
		}
		if i < 0 {
			return -1, fmt.Errorf("--via manager: the user's dialog asked %s, not %q (in a dialog of several, a question's first line is \"<project> #<n>: <item text>\" as written, or the session's name for the project's)%s", strings.Join(asked, ", "), project+item+question, hint)
		}
		p = pick.Ask(i)
	}
	switch {
	case !names(p.Question) || !strings.Contains(strings.ToLower(p.Question), strings.ToLower(question)):
		if names(p.Question) {
			hint = asChanged
		}
		return -1, fmt.Errorf("--via manager: the user's pick was for %q, not %s #%d %q%s", p.Question, boss, id, question, hint)
	case p.Answer == "":
		return -1, fmt.Errorf("--via manager: the user left %q unanswered: the item stays open", p.Question)
	case strings.EqualFold(p.Answer, leaveOpen):
		return -1, fmt.Errorf("--via manager: the user picked %q: the item stays open", leaveOpen)
	}
	return i, nil
}

// pickIndex is pickFor's result for the user's latest pick. The alias is looked up only when a question starts with
// the session's name; when that lookup fails, a pick that names the project's own boss still goes through.
func pickIndex(cmd *cobra.Command, c *tmux.Client, pick *inbox.Prompt, name string, id int, question string) (int, error) {
	questions := append([]inbox.Asked{{Question: pick.Question}}, pick.Asks...)
	if !pick.Pick || !slices.ContainsFunc(questions, func(q inbox.Asked) bool {
		return strings.HasPrefix(strings.ToLower(q.Question), strings.ToLower(name)+" #")
	}) {
		return pickFor(pick, name, id, question, true)
	}
	taken, err := aliasTaken(cmd, c, name)
	if err != nil {
		i, own := pickFor(pick, name, id, question, false)
		if j, either := pickFor(pick, name, id, question, true); own != nil || either != nil || i != j {
			return -1, fmt.Errorf("alias lookup: %w", err)
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev todo: alias lookup failed: "+err.Error())
		return i, nil
	}
	return pickFor(pick, name, id, question, !taken)
}

// aliasTaken reports boss's session name naming another project's boss in a question: a project of that name is
// configured or its boss runs, so the name stops being an alias of boss's own project.
func aliasTaken(cmd *cobra.Command, c *tmux.Client, boss string) (bool, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return false, err
	}
	projects, err := config.Load(path, reservedNames(cmd))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	case slices.ContainsFunc(projects, func(p config.Project) bool { return strings.EqualFold(p.Name, boss) }):
		return true, nil
	}
	sessions, err := c.Run("list-sessions", "-F", "#{session_name}\t#{"+herd.OptHerd+"}")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(strings.Split(strings.TrimSpace(sessions), "\n"), func(l string) bool {
		session, mark, _ := strings.Cut(l, "\t")
		return session == "boss-"+boss && mark != ""
	}), nil
}

// leaveOpen is the option the manager adds beside an ask's only one: picked, the item stays open.
const leaveOpen = inbox.LeaveOpen

func newTodoDoneCmd(boss *string) *cobra.Command {
	var text, result, where string
	cmd := &cobra.Command{
		Use:   "done <n>...",
		Short: "Tick items by number: they show ticked for a few seconds, then leave",
		Long: `Tick items by number: they show ticked for a few seconds, then leave. Run by a boss, the tick is its own (--result
says what was done; an ask needs it: the user's answer, or why it is moot); run by the user, it is theirs and the list's
boss is told. --text, the user's tick from a board, is refused in an agent's session.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo done"); err != nil {
				return err
			}
			ids := make([]int, len(args))
			for i, a := range args {
				n, err := strconv.Atoi(a)
				if err != nil {
					return fmt.Errorf("item number %q: %w", a, err)
				}
				ids[i] = n
			}
			slices.Sort(ids)
			ids = slices.Compact(ids)
			// Outside any agent dev knows: the user ran it
			byUser := !agent.InAgent()
			if !byUser && (cmd.Flags().Changed("text") || cmd.Flags().Changed("where")) {
				return errors.New("refused in an agent's session: --text and --where are the user's tick; a boss ticks its own: dev todo done <n> --result '<what was done>'")
			}
			if text != "" && len(ids) != 1 {
				return errors.New("--text ticks one item")
			}
			if cmd.Flags().Changed("result") {
				if len(ids) != 1 {
					return errors.New("--result ticks one item: say what was done for each")
				}
				var err error
				if result, err = todo.CheckResult(result); err != nil {
					return err
				}
			}
			switch where {
			case "", sidebar.WhereBoard, sidebar.WhereSidebar:
			default:
				return fmt.Errorf("--where %q: not a place the user ticks from", where)
			}
			s, closed, err := listStore(*boss, true, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo done"); err != nil {
				return err
			}
			s = s.WithResult(result)
			if byUser {
				s = s.ByUser().WithJournalActor("user", "cli")
			} else {
				target := s.Boss()
				s = s.NeedAskResult(*boss).WithBossTick(func() (bool, error) {
					pane := os.Getenv("TMUX_PANE")
					if pane == "" {
						return false, nil
					}
					self, ok, err := inbox.Coordinator(tmux.New(), pane)
					return ok && self.Name == target, err
				})
			}
			now := time.Now()
			// Read the open items before Done ticks them: for the user's tick (tellTicked) and a boss's own tick (tellWorkDone)
			ticked, err := openItems(s, ids, now)
			if err != nil {
				return err
			}
			if text != "" {
				err = s.DoneText(ids[0], text, now)
			} else {
				err = s.Done(ids, now)
			}
			if err != nil {
				return err
			}
			if byUser {
				tellTicked(tmux.New(), cmp.Or(*boss, s.Boss()), closed, ticked, cmp.Or(where, whereShell), cmd.ErrOrStderr())
			} else {
				tellWorkDone(tmux.New(), cmp.Or(*boss, s.Boss()), ticked, result, now, cmd.ErrOrStderr())
			}
			return printCount(cmd.OutOrStdout(), s, "done "+strings.Join(args, " ")+" · ", now)
		},
	}
	cmd.Flags().StringVar(&text, "text", "", "the item's text: refuse when item n reads otherwise or is on someone else (a board's tick, the user's only)")
	cmd.Flags().StringVar(&result, "result", "", "what was done, one line of at most 300 characters, kept on the ticked item: what, to whom, when, the id or link that proves it; on an ask, the user's answer or why it is moot (an agent's tick needs it)")
	cmd.Flags().StringVar(&where, "where", "", "the board or the sidebar running it for the user (their tick's note says so)")
	_ = cmd.Flags().MarkHidden("where")
	return cmd
}

func newTodoCheckCmd(boss *string) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Look up now the PRs the open items link to, then print the list with why to re-check each item",
		Long: `Look up now, with gh, the PR each open item links to (--link), then print the list as dev todo does, each item
to re-check marked ⚠ with why: its PR merged or closed; approved, changes requested, checks green or failing since the
item was added or replaced (its first lookup after that); its PR's lookups failing for 20 minutes; unchanged for 2 days
or more (not an ask, nor a dated item before its --until). An item on a worker session gone says so (session gone),
not on a closed boss's list, which --boss checks too.
An item added with --done-on ticks by itself once a lookup finds its PR in that state; one added with --ends, once
dev's state shows it over (closed by dev: its rule).
A dev boss's previews look its items' PRs up by themselves (the manager's, the closed bosses' lists' too): every 15
seconds two of those not looked up for 10 minutes; then, with its inbox on, they tell the boss in it, once per item and reason, of each PR move, worker gone, item of the user's or ask overdue (past its --until), and of each item unchanged
for 2 days (not the user's own, --on me or no --on; again after 2 more without --replaces; an item --waiting-for a person once only, worded "no action unless there is news"), and of each item ticked by --done-on or --ends; an --until tick, and on a
desktop app boss every tick, is in the boss's next reminder. A desktop app boss runs this. A lookup that failed prints
on stderr; the list still prints.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo check"); err != nil {
				return err
			}
			s, closed, err := listStore(*boss, true, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo check"); err != nil {
				return err
			}
			// Its rules first; a failure, as a lookup's, still prints the list
			if _, err := s.Expire(time.Now(), func() ([]todo.Start, error) { return todo.Starts(tmux.New()) }); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev todo check: "+err.Error())
			}
			var lookups []error
			if err := s.Lookup(time.Now(), 0, 0, func(url string) (sidebar.PRView, error) {
				p, err := viewPR(url)
				if err != nil {
					lookups = append(lookups, err)
				}
				return p, err
			}); err != nil {
				return err
			}
			for _, err := range lookups {
				fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev todo check: "+err.Error())
			}
			now := time.Now()
			l, err := s.Read(now)
			if err != nil {
				return err
			}
			if !closed {
				if err := l.MarkGone(func() ([]todo.Session, error) { return todoWorkers(*boss, cmd.ErrOrStderr()) }); err != nil {
					return err
				}
			}
			out := cmd.OutOrStdout()
			for _, it := range l.Items {
				printItem(out, "", it, now)
			}
			return nil
		},
	}
}

// viewPR looks a to do item's PR up; tests replace it.
var viewPR = sidebar.ViewPR

// baseline looks up the PR of an item just added or replaced, so what its PR does from now on is what its check
// compares; a failure is only reported, as the item is on the list and the previews look it up again.
// Skipped in the Codex manager so adding a PR link never runs host gh with GitHub credentials.
func baseline(s todo.Store, stderr io.Writer) {
	if os.Getenv(agent.CodexManagerEnv) != "" {
		return
	}
	if err := s.Lookup(time.Now(), todo.LookupTTL, 0, viewPR); err != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: its PR not looked up: "+err.Error())
	}
}

func newTodoNoteCmd(boss *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "note",
		Short: "Print the boss's notes: decisions with their why, what the user said, open risks",
		Long: fmt.Sprintf(`Notes are short dated lines a boss keeps with its list, outliving its /clear and its session: dev todo note
decided|said|risk|state "<text>" adds one, dev todo note drop <n> removes one, without a subcommand they are printed.
At most %d notes plus the state note, of at most %d characters each. At the cap a new note drops and prints the oldest
said note with a done item and no --until. If none qualifies, the add is refused with a hint to drop a note.
decided: a choice, --why says why; said: what the user told the boss that changes the work, it needs an end (--until or --item); risk: an open risk to watch; state: the boss's standing
state, kept off the board ("6 fixes parked for after your testing"), one per list: a new one replaces it; kept current as
it goes (what is half-way, the next step, --why), it comes first in the boss's last-session file. Not actions (dev todo add), not
standing rules (CLAUDE.md, memory). A note with --until drops itself then; one with --item n is flagged once item n is done.`, todo.MaxNotes, todo.MaxNote),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, _, err := listStore(*boss, false, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			now := time.Now()
			notes, err := s.Notes(now)
			if err != nil {
				return err
			}
			text := todo.NotesText(notes, now)
			if text == "" {
				text = "no notes"
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), text)
			return err
		},
	}
	cmd.AddCommand(newTodoNoteDropCmd(boss))
	for _, kind := range []string{todo.NoteDecided, todo.NoteSaid, todo.NoteRisk, todo.NoteState} {
		cmd.AddCommand(newTodoNoteAddCmd(boss, kind))
	}
	return cmd
}

func newTodoNoteAddCmd(boss *string, kind string) *cobra.Command {
	var n todo.Note
	var until string
	cmd := &cobra.Command{
		Use:   kind + ` "<text>"`,
		Short: "Add a " + kind + " note; prints its number",
		Long:  fmt.Sprintf("Add a %s note; prints its number. The text and --why are at most %d characters each (counted before anything is written); a list keeps %d notes plus its state note, see dev todo note.", kind, todo.MaxNote, todo.MaxNotes),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo note "+kind); err != nil {
				return err
			}
			n.Kind, n.Text, n.Why = kind, todo.Clean(args[0]), todo.Clean(n.Why)
			now := time.Now()
			if until != "" {
				t, err := todo.ParseUntil(until, now)
				if err != nil {
					return err
				}
				n.Until = t.Unix()
			}
			// Refused before the store: a desktop boss's first call takes over an earlier list
			if err := n.Check(); err != nil {
				return err
			}
			s, err := todoStore(*boss, true, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo note "+kind); err != nil {
				return err
			}
			id, dropped, err := s.AddNoteDropping(n, now)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "noted n%d\n", id)
			if dropped != nil && err == nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "dropped n%d, at the cap: %s %s\n", dropped.ID, dropped.Kind, dropped.Text)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&n.Why, "why", "", "why, one line")
	cmd.Flags().StringVar(&until, "until", "", `drop it by itself at this local time: 15:30 (today), 2026-11-16 (that day's end), "2026-11-16 10:00"`)
	cmd.Flags().IntVar(&n.Item, "item", 0, "tie it to open item n: flagged once n is done or its list is replaced")
	return cmd
}

func newTodoNoteDropCmd(boss *string) *cobra.Command {
	return &cobra.Command{
		Use:   "drop <n>",
		Short: "Remove note n (n3 or 3)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo note drop"); err != nil {
				return err
			}
			id, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(args[0]), "n"))
			if err != nil {
				return fmt.Errorf("note number %q: %w", args[0], err)
			}
			s, err := todoStore(*boss, false, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo note drop"); err != nil {
				return err
			}
			if err := s.DropNote(id, time.Now()); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "dropped n%d\n", id)
			return err
		},
	}
}

func newTodoClearCmd(boss *string) *cobra.Command {
	return &cobra.Command{
		Use:   "clear",
		Short: "Empty the list: its items leave the board's TO DO",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseCodexManagerTodoWrite(todoTmux(), *boss, "dev todo clear"); err != nil {
				return err
			}
			s, err := todoStore(*boss, false, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if err := refuseCodexManagerTodoWrite(todoTmux(), s.Boss(), "dev todo clear"); err != nil {
				return err
			}
			now := time.Now()
			if err := s.Clear(now); err != nil {
				return err
			}
			return printCount(cmd.OutOrStdout(), s, "", now)
		},
	}
}

// bossList is one boss's list, for dev todo --all; Error is what couldn't be read (a list not read: stale, no items).
type bossList struct {
	Boss   string `json:"boss"`
	Source string `json:"source,omitempty"`
	Error  string `json:"error,omitempty"`
	Closed bool   `json:"closed,omitempty"`
	todo.List
	store todo.Store
}

// printAll prints each dev boss session's list with items on c's server, by session name. A nil client forces --disk.
// A list it can't read is a row with its error, the others still printed.
func printAll(out, stderr io.Writer, c *tmux.Client, asJSON bool) error {
	now := time.Now()
	lists, err := todoAll(c, stderr, now, asJSON, false, asJSON)
	if err != nil {
		return err
	}
	if lists, err = withoutBotAsks(c, lists); err != nil {
		return err
	}
	if asJSON {
		return printJSON(out, lists)
	}
	if len(lists) == 0 {
		_, err := fmt.Fprintln(out, "no boss has a to do list")
		return err
	}
	for _, bl := range lists {
		printBossList(out, bl, now)
	}
	return nil
}

// withoutBotAsks is lists for the manager without the open asks of projects whose asks go to OpenBot, a list left
// with nothing gone; for anyone else lists as they are.
func withoutBotAsks(c *tmux.Client, lists []bossList) ([]bossList, error) {
	pane := os.Getenv("TMUX_PANE")
	if pane == "" || !agent.InAgent() || agent.BotCaller() {
		return lists, nil
	}
	on := make([]bool, len(lists))
	for i, bl := range lists {
		on[i] = bl.store.BotOn()
	}
	if !slices.Contains(on, true) {
		return lists, nil
	}
	// Without a live lookup we can't rule out the manager. Apply its filter to any such agent pane.
	if lists[0].Source != "disk" {
		self, ok, err := inbox.Coordinator(c, pane)
		if err != nil || !ok || self.Name != inbox.Manager {
			return lists, err
		}
	}
	kept := []bossList{}
	for i, bl := range lists {
		if on[i] {
			bl.Items = slices.DeleteFunc(slices.Clone(bl.Items), func(it todo.Shown) bool {
				return !it.Done && len(it.Options) > 0 && todo.Own(it.On, it.Session, bl.Boss)
			})
			for j := range bl.Items {
				bl.Items[j].WaitsOn = nil
			}
			if len(bl.Items) == 0 && len(bl.Finished) == 0 && bl.Error == "" {
				continue
			}
		}
		kept = append(kept, bl)
	}
	return kept, nil
}

// printBossList prints bl's rows for --all, each after its boss: a row for a list not read, then its items.
func printBossList(out io.Writer, bl bossList, now time.Time) {
	if bl.Error != "" {
		fmt.Fprintln(out, bl.Boss+"\t⚠ "+bl.Error)
	}
	for _, it := range bl.Items {
		printItem(out, bl.Boss+"\t", ofClosed(it, bl.Closed), now)
	}
}

// ofClosed is it as printed on a list whose boss is closed or not: no one is on a closed boss's own item, it's To do,
// as its column says.
func ofClosed(it todo.Shown, closed bool) todo.Shown {
	if closed && todo.OnBoss(it.On, it.Session) {
		it.Doing = nil
	}
	return it
}

// todoAll is printAll's lists, never nil: with asJSON each item's status set (dev todo --all --json, dev serve's
// board), else its gone marked; with finished, the lists with only finished items too (todo.All).
func todoAll(c *tmux.Client, stderr io.Writer, now time.Time, asJSON, withNow, finished bool) ([]bossList, error) {
	all, disk, err := todo.AllWithSource(c, now, nil, true, finished)
	if err != nil {
		return nil, err
	}
	if disk && c != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: tmux not running: lists read from files, bosses shown as closed")
	}
	lists := []bossList{}
	for _, l := range all {
		bl := bossList{Boss: l.Boss, Closed: l.Closed, List: l.List, store: l.Store}
		if disk {
			bl.Source = l.Source
			bl.SetStatus(todo.Owner{Name: l.Boss, Closed: true})
			markUncheckedDraftItems(bl.Items, false)
		}
		switch {
		case l.Err != nil:
			bl.Error = "list not read: " + l.Err.Error()
		case !asJSON && !l.Closed:
			// The items still print: what each says holds without the workers
			target := tmux.SessionTarget(l.Boss)
			if err := l.MarkGone(func() ([]todo.Session, error) { return todo.Workers(c, target) }); err != nil {
				bl.Error = "workers not read: " + err.Error()
			}
		}
		lists = append(lists, bl)
	}
	if disk {
		return lists, nil
	}
	if asJSON {
		setStatuses(c, lists, now, withNow, stderr)
	}
	markAsking(c, lists, now, stderr)
	markUncheckedDrafts(c, lists)
	return lists, nil
}

// managerRunningCheck reports whether the manager tmux session is currently running; tests swap it.
var managerRunningCheck = func(c *tmux.Client) bool { return running(c, inbox.Manager) }

func markUncheckedDrafts(c *tmux.Client, lists []bossList) {
	mgrUp := managerRunningCheck(c)
	for i := range lists {
		markUncheckedDraftItems(lists[i].Items, mgrUp)
	}
}

func markUncheckedDraftItems(items []todo.Shown, managerRunning bool) {
	if managerRunning {
		return
	}
	for i := range items {
		if !items[i].Done && len(items[i].Options) > 0 && items[i].Type == "draft" {
			items[i].UncheckedByManager = true
		}
	}
}

// markAsking marks each open ask whose question the manager has up now (inbox.ManagerAsking), still reading what it
// asked; a failure is only reported, the lists hold without it.
func markAsking(c *tmux.Client, lists []bossList, now time.Time, stderr io.Writer) {
	as, err := inbox.ManagerAsking(c, now)
	if err != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: the manager's question not read: "+err.Error())
	}
	markAsked(lists, as)
}

// markAsked marks each open ask of lists that as names, still reading what it asked and not replaced or reopened since (same Added).
func markAsked(lists []bossList, as []inbox.Asking) {
	for _, a := range as {
		for _, bl := range lists {
			if bl.Boss != a.Boss {
				continue
			}
			for i, it := range bl.Items {
				if it.ID == a.ID && it.Text == a.Text && it.Added == a.Added && !it.Done && len(it.Options) > 0 && !bl.Closed {
					bl.Items[i].Asking = true
				}
			}
		}
	}
}

// waitsOnYou tells the boss above the list's boss (a boss under a boss) that item id waits on the user; a failure
// is only reported, as the item is on the list.
func waitsOnYou(boss string, stderr io.Writer, id int, text string, options []string, news bool) {
	pane, _, err := todoBoss(boss)
	queued := false
	var noState error
	if err == nil && pane != "" {
		queued, noState, err = inbox.WaitsOn(tmux.New(), control.RealClock, pane, id, text, options, news)
	}
	if noState != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: the boss above's note lacks the item's state: "+noState.Error())
	}
	switch {
	case err != nil && queued:
		fmt.Fprintln(stderr, "⚠ dev todo: queued for the boss above, delivered when it next rests: "+err.Error())
	case err != nil:
		fmt.Fprintln(stderr, "⚠ dev todo: the boss above wasn't told: "+err.Error())
	}
}

// replacedWaits tells the boss above of replaced item id when it's the user's: news unless prev, the item before, was
// the user's open one too, so a change of only its counts isn't told again (inbox.WaitsOn).
func replacedWaits(s todo.Store, boss string, stderr io.Writer, id int, now time.Time, prev *todo.Shown) {
	l, err := s.Read(now)
	if err != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: the boss above wasn't told: "+err.Error())
		return
	}
	i := slices.IndexFunc(l.Items, func(x todo.Shown) bool { return x.ID == id })
	if i < 0 {
		fmt.Fprintf(stderr, "⚠ dev todo: the boss above wasn't told: #%d left the list\n", id)
		return
	}
	it := l.Items[i]
	if it.On != "" || it.Quiet {
		return
	}
	waitsOnYou(boss, stderr, id, it.Text, it.Options, prev == nil || prev.On != "" || prev.Done || prev.Quiet || !todo.SameAsk(prev.Text, it.Text))
}

// shownItem is item id on s's list, nil when it can't be read or isn't there.
func shownItem(s todo.Store, id int, now time.Time) *todo.Shown {
	l, err := s.Read(now)
	if err != nil {
		return nil
	}
	i := slices.IndexFunc(l.Items, func(x todo.Shown) bool { return x.ID == id })
	if i < 0 {
		return nil
	}
	return &l.Items[i]
}

// todoStore is the list of --boss's session, else of the boss session it runs in; adopt lets a desktop one take
// over an earlier list (desktopTodo). Never for --boss: that session takes over on its own first dev todo.
func todoStore(boss string, adopt bool, stderr io.Writer) (todo.Store, error) {
	pane, id, err := todoBoss(boss)
	if err != nil {
		return todo.Store{}, err
	}
	if pane != "" {
		c := todoTmux()
		s, err := todo.ForPane(c, pane)
		if errors.Is(err, todo.ErrNotBoss) {
			if own := bossOfPane(c, pane); own != "" {
				err = fmt.Errorf("%w: read an item on it with dev todo show --print %s <n>", err, own)
			}
		}
		return todoJournalCaller(s), err
	}
	return desktopTodo(id, adopt && boss == "", stderr)
}

// bossOfPane is the boss session pane is in, else the one that started its session; "" also on a tmux error: only a hint needs it.
func bossOfPane(c *tmux.Client, pane string) string {
	if pane == "" {
		return ""
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{?"+herd.OptHerd+",#{session_name},#{"+herd.OptStartedBy+"}}")
	boss := strings.TrimSpace(out)
	// A starter that is no boss is a session id
	if err != nil || sidebar.IsSessionID(boss) {
		return ""
	}
	return boss
}

// diskListStore is for list reads only. Writers sharing listStoreOf still need a running server.
func diskListStore(boss string) (todo.Store, error) {
	if boss != inbox.Manager && !strings.HasPrefix(boss, "boss-") {
		return todo.Store{}, errors.New("reading files needs --all, --boss boss-… or --boss manager")
	}
	socket, err := tmuxEnvSocket()
	if err != nil {
		return todo.Store{}, err
	}
	s, ok, err := todo.DiskStore(socket, boss)
	if err == nil && !ok {
		return todo.Store{}, fmt.Errorf("no list file for %s", boss)
	}
	return s, err
}

// listStore is todoStore, else, for a --boss closed on this server with open items, its list by its file: closed
// reports it; one not read adds its error. Any other --boss keeps todoStore's error, a live session that is no boss too.
func listStore(boss string, adopt bool, stderr io.Writer) (s todo.Store, closed bool, err error) {
	return listStoreOf(boss, adopt, false, stderr)
}

// listStoreOf is listStore; with finished a closed boss's list with only ticked or finished items comes too.
func listStoreOf(boss string, adopt, finished bool, stderr io.Writer) (s todo.Store, closed bool, err error) {
	s, err = todoStore(boss, adopt, stderr)
	if err == nil || boss == "" || strings.HasPrefix(boss, "local_") {
		return s, false, err
	}
	if _, failed := errors.AsType[*tmux.Error](err); failed && !tmux.IsNoTarget(err) {
		return s, false, err
	}
	gone, ok, cerr := todo.ClosedStore(closedTmux(), boss, time.Now(), finished)
	switch {
	case cerr != nil:
		return s, false, errors.Join(err, unreadList{cerr})
	case !ok:
		return s, false, err
	}
	return todoJournalCaller(gone), true, nil
}

// unknownDecider stands in a decision row for an agent or model dev couldn't tell.
const unknownDecider = "unknown"

// deciderMeta is the agent in pane (Claude when none is set) and the model its screen, transcript or else start option names;
// unknownDecider for what can't be told, both empty without a pane.
func deciderMeta(c *tmux.Client, pane string) (agentKind, model string) {
	if pane == "" {
		return "", ""
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{"+herd.OptAgent+"}\x1f#{"+agent.OptModel+"}\x1f#{@agent_transcript}\x1f#{"+inbox.OptCodexTranscript+"}")
	if err != nil {
		return unknownDecider, unknownDecider
	}
	fields := append(strings.Split(strings.TrimSuffix(out, "\n"), "\x1f"), "", "", "")
	kind := cmp.Or(strings.TrimSpace(fields[0]), agent.Claude)
	transcript := fields[2]
	if kind == agent.Codex {
		transcript = fields[3]
	}
	return kind, cmp.Or(activeModel(c, pane, kind, strings.TrimSpace(transcript), strings.TrimSpace(fields[1])), unknownDecider)
}

func todoJournalCaller(s todo.Store) todo.Store {
	if !agent.InAgent() {
		return s.WithJournalActor("user", "cli")
	}
	return s.WithJournalCaller(func() (string, error) {
		pane := os.Getenv("TMUX_PANE")
		if pane == "" {
			return "", errors.New("the agent has no tmux pane")
		}
		self, ok, err := inbox.Coordinator(tmux.New(), pane)
		switch {
		case err != nil:
			return "", err
		case ok && self.Name == inbox.Manager:
			return "manager", nil
		case ok:
			return "boss:" + self.Name, nil
		default:
			return "dev", nil
		}
	})
}

// closedTmux is the client closed bosses are looked for on; a test swaps it.
var closedTmux = tmux.New

// todoTmux is the client todo list/show/bot-todo commands use; a test swaps it.
var todoTmux = tmux.New

// unreadList is listStore's error for closed lists not read: not a missing list.
type unreadList struct{ error }

func (e unreadList) Unwrap() error { return e.error }

// todoBoss is the boss session whose list it is: --boss's, else the one it runs in; a pane in a tmux one, else
// a desktop app session's id.
func todoBoss(boss string) (pane, id string, err error) {
	switch {
	case strings.HasPrefix(boss, "local_"):
		return "", boss, nil
	case boss != "":
		pane, err := control.BossPane(todoTmux(), boss)
		return pane, "", err
	}
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		return pane, "", nil
	}
	if id := os.Getenv("CLAUDE_CODE_HOST_SESSION_ID"); id != "" {
		return "", id, nil
	}
	return "", "", errors.New("no boss session: run it in a dev boss session or a desktop app session, or pass --boss <session|local_id>")
}

// todoWorkers is the workers of the boss whose list it is: tmux sessions it started, or desktop app sessions it
// spawned, not archived; records that can't be read are reported on stderr.
func todoWorkers(boss string, stderr io.Writer) ([]todo.Session, error) {
	pane, id, err := todoBoss(boss)
	switch {
	case err != nil:
		return nil, err
	case pane != "":
		return todo.Workers(todoTmux(), pane)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	named, warnings, err := desktop.Workers(desktop.DefaultPaths(home, os.Getenv("CLAUDE_CONFIG_DIR")).Records, id)
	ws := make([]todo.Session, len(named))
	for i, n := range named {
		ws[i] = todo.Session{ID: n.ID, Name: n.Name}
	}
	for _, w := range warnings {
		fmt.Fprintln(stderr, "⚠ dev todo: "+w.Error())
		// A record it couldn't read may be a live worker's: listed by id, so its items aren't called gone
		for _, unread := range recordID.FindAllString(w.Error(), -1) {
			ws = append(ws, todo.Session{ID: strings.TrimSuffix(unread, ".json"), Name: strings.TrimSuffix(unread, ".json")})
		}
	}
	return ws, err
}

// recordID is an app session record's file name in a warning.
var recordID = regexp.MustCompile(`local_[A-Za-z0-9_-]+\.json`)

var errDesktopWorker = errors.New("a worker another session started: the to do list is its boss's")

// desktopTodo is the list of desktop app session id, not a worker's; with adopt it takes over an earlier one
// (desktop.Earlier), reporting a failure on stderr and keeping its own.
func desktopTodo(id string, adopt bool, stderr io.Writer) (todo.Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return todo.Store{}, err
	}
	paths := desktop.DefaultPaths(home, os.Getenv("CLAUDE_CONFIG_DIR"))
	worker, err := desktop.Spawned(paths.Records, id)
	if err != nil {
		return todo.Store{}, err
	}
	if worker {
		return todo.Store{}, fmt.Errorf("%s is %w", id, errDesktopWorker)
	}
	s, err := todo.Desktop(id)
	if err != nil || !adopt {
		return s, err
	}
	if _, err := s.AdoptDesktop(func() (func(string) bool, error) { return desktop.Earlier(paths, id) }); err != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: no earlier list taken over: "+err.Error())
	}
	return s, nil
}

// tryAdoptable runs try on a trial (todo.Store.Trial) of the earlier list a desktop app boss's first write takes over
// (desktopTodo), so a refused write takes over nothing; nil for --boss or a tmux boss's list, or none taken over. One
// the lookup can't tell is left to desktopTodo, which says why.
func tryAdoptable(boss string, try func(todo.Store) error) error {
	pane, id, err := todoBoss(boss)
	if err != nil || pane != "" || boss != "" {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	paths := desktop.DefaultPaths(home, os.Getenv("CLAUDE_CONFIG_DIR"))
	s, err := todo.Desktop(id)
	if err != nil {
		return err
	}
	from, ok, _ := s.Adoptable(func() (func(string) bool, error) { return desktop.Earlier(paths, id) })
	if !ok {
		return nil
	}
	return try(from.Trial())
}

// printCount prints prefix, then how many items are open: "to do 3, 1 on others", "to do empty".
func printCount(out io.Writer, s todo.Store, prefix string, now time.Time) error {
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	text := "to do empty"
	if n, on := l.Open(); n > 0 {
		text = "to do " + strconv.Itoa(n)
		if on > 0 {
			text += fmt.Sprintf(", %d on others", on)
		}
	}
	_, err = fmt.Fprintln(out, prefix+text)
	return err
}

// printItem prints it at now (todoLine), then, while open, its context lines indented, each line after prefix.
func printItem(out io.Writer, prefix string, it todo.Shown, now time.Time) {
	fmt.Fprintln(out, prefix+todoLine(it, now))
	if it.Done {
		return
	}
	for _, c := range it.Context {
		fmt.Fprintln(out, prefix+"    - "+c)
	}
}

// todoLine is an item as text at now: number, ☐ (◌ waiting on someone else than the boss, ☑ ticked), text, who it waits on, link,
// who is on it (OnIt), why to re-check it.
func todoLine(it todo.Shown, now time.Time) string {
	parts := []string{strconv.Itoa(it.ID), it.Box(), it.Text}
	switch {
	case it.Gone:
		parts = append(parts, "on "+it.On+", session gone")
	case todo.OnBoss(it.On, it.Session):
		parts = append(parts, "boss's own")
	case it.On != "":
		parts = append(parts, "on "+it.On)
	}
	if it.Priority == todo.PriorityHigh || it.Priority == todo.PriorityLow {
		parts = append(parts, "priority "+it.Priority)
	}
	if it.StartAt != 0 && it.StartAt > now.Unix() {
		parts = append(parts, "start "+todo.FormatStart(it.StartAt, now.Location()))
	}
	if it.Due != 0 {
		if it.Overdue && now.Unix() >= it.Due {
			parts = append(parts, "⚠ overdue (due "+todo.FormatDue(it.Due, now.Location())+")")
		} else {
			parts = append(parts, "due "+todo.FormatDue(it.Due, now.Location()))
		}
	}
	if it.Until != 0 {
		if it.Overdue && now.Unix() >= it.Until {
			parts = append(parts, "⚠ overdue ("+time.Unix(it.Until, 0).Format(todo.UntilLayout)+")")
		} else {
			parts = append(parts, "until "+time.Unix(it.Until, 0).Format(todo.UntilLayout))
		}
	}
	if it.Link != "" {
		parts = append(parts, it.Link)
	}
	if it.DoneOn != "" {
		parts = append(parts, "done on "+it.DoneOn)
	}
	if it.Ends != "" {
		parts = append(parts, "ends "+it.Ends)
	}
	// Read by other bosses and the manager too (--all): no "you"
	if on := it.OnIt("the boss is on it"); on != "" {
		parts = append(parts, on)
	}
	switch {
	case it.Decided != nil:
		parts = append(parts, decidedLine(*it.Decided))
	case it.ClosedBy.Badge() != "":
		parts = append(parts, strings.TrimSuffix("closed by "+it.ClosedBy.Badge()+": "+it.Result, ": "))
	case it.DoneBy == todo.DoneByDev:
		parts = append(parts, it.Result)
	case it.Answer != "":
		ans := "answered: " + it.Answer
		if it.ViaChannel != "" {
			ans += " (via " + it.ViaChannel + ")"
		}
		parts = append(parts, ans)
	case len(it.Options) > 0:
		parts = append(parts, "options: "+strings.Join(it.Options, " · "))
	}
	if it.Obvious != "" && !it.Done {
		parts = append(parts, "obvious: "+it.Obvious)
	}
	if it.UncheckedByManager && !it.Done {
		parts = append(parts, "niesprawdzony przez managera")
	}
	if it.Earlier != nil {
		parts = append(parts, fmt.Sprintf("earlier pick: %s (to %q)", it.Earlier.Pick, it.Earlier.Question))
	}
	if it.Check != nil {
		parts = append(parts, "⚠ "+it.Check.Long(now))
	}
	if tag := it.Origin.Tag(); tag != "" {
		parts = append(parts, tag)
	}
	return strings.Join(parts, "\t")
}

// parseScheduleFlags parses --priority, --start and --due onto it.
func parseScheduleFlags(cmd *cobra.Command, it *todo.Item, priority, start, due string, replace bool, now time.Time) error {
	if cmd.Flags().Changed("priority") {
		p, err := todo.ParsePriority(priority)
		if err != nil {
			return err
		}
		it.Priority = p
	}
	if cmd.Flags().Changed("start") {
		s := strings.TrimSpace(start)
		if s == "" || s == "-" {
			if !replace {
				return errors.New("--start - or empty clears the start date: only with --replaces")
			}
			it.StartAt = todo.ClearDate
		} else {
			t, err := todo.ParseStart(s, now)
			if err != nil {
				return err
			}
			it.StartAt = t.Unix()
		}
	}
	if cmd.Flags().Changed("due") {
		d := strings.TrimSpace(due)
		if d == "" || d == "-" {
			if !replace {
				return errors.New("--due - or empty clears the due date: only with --replaces")
			}
			it.Due = todo.ClearDate
		} else {
			t, err := todo.ParseDue(d, now)
			if err != nil {
				return err
			}
			it.Due = t.Unix()
		}
	}
	if it.StartAt > 0 && it.Due > 0 && it.StartAt > it.Due {
		return fmt.Errorf("--start %s is after --due %s", todo.FormatStart(it.StartAt, now.Location()), todo.FormatDue(it.Due, now.Location()))
	}
	if it.StartAt > 0 && it.Until > 0 && it.StartAt > it.Until {
		return fmt.Errorf("--start %s is after --until %s", todo.FormatStart(it.StartAt, now.Location()), time.Unix(it.Until, 0).In(now.Location()).Format(todo.UntilLayout))
	}
	return nil
}

// decidedLine is an ask decided for the user as text: "decided for you: manager, Merge over Wait · Hold at 14:32".
func decidedLine(d todo.Decided) string {
	by := d.By
	if d.Rule != nil {
		by += fmt.Sprintf(" (rule #%d)", d.Rule.ID)
	}
	line := "decided for you: " + by + ", " + todo.Split(d.Pick).Label
	if len(d.Over) > 0 {
		line += " over " + strings.Join(d.OverLabels(), " · ")
	}
	return line + " at " + time.Unix(d.At, 0).Format("15:04")
}

// contextLines is each --context line cleaned (todo.Clean); an empty one is an error.
func contextLines(raw []string) ([]string, error) {
	for i, l := range raw {
		if raw[i] = todo.Clean(l); raw[i] == "" {
			return nil, fmt.Errorf("--context line %d is empty", i+1)
		}
	}
	return raw, nil
}

// lines is r's non-blank lines, cleaned (todo.Clean).
func lines(r io.Reader) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if l := todo.Clean(sc.Text()); l != "" {
			out = append(out, l)
		}
	}
	return out, sc.Err()
}
