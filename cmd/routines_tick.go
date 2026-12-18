package cmd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/channels"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/routines"
	"github.com/ppf/dev/internal/tmux"
)

// routineTickLimit ends a hung tick, whose lock would keep every later one out: each step is safe to stop at.
const routineTickLimit = 30 * time.Minute

// routineTickTrigger replaces the spawned tick in tests.
var routineTickTrigger func() error

// spawnRoutineTick runs dev routines tick as a process of its own, in its own session: however slow or broken, it can't
// hold the mail check, nor the mail check it, and launchd's end of the poll leaves it alone. Nothing runs before a
// routine was approved.
func spawnRoutineTick() error {
	if routineTickTrigger != nil {
		return routineTickTrigger()
	}
	if testing.Testing() {
		return nil
	}
	store, err := routines.DefaultStore()
	if err != nil || store.Idle() {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(store.StateDir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(store.StateDir, "tick.log")
	_ = trimServeLog(logPath)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	bg := exec.Command(exe, "routines", "tick")
	bg.Stdout, bg.Stderr = logFile, logFile
	bg.Dir = "/"
	bg.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := bg.Start(); err != nil {
		return err
	}
	return bg.Process.Release()
}

func newRoutinesTickCmd() *cobra.Command {
	return &cobra.Command{
		Use: "tick", Short: "Start the due routines and follow their runs (dev channels poll runs this every minute)",
		Args: cobra.NoArgs, Hidden: true, SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := tmux.New().WithTimeout(30 * time.Second)
			if err := refuseCodexManager(c, "dev routines tick"); err != nil {
				return err
			}
			defer time.AfterFunc(routineTickLimit, func() {
				fmt.Fprintf(os.Stderr, "⚠ dev routines: %s tick stopped after %s\n", time.Now().Format(time.DateTime), routineTickLimit)
				os.Exit(1)
			}).Stop()
			store, err := routines.DefaultStore()
			if err != nil {
				return err
			}
			log := cmd.ErrOrStderr()
			r := &routines.Runner{Store: store, Host: &routineHost{cmd: cmd, c: c, log: log}, Now: time.Now, DailyLimit: channels.DailyLimit}
			if err := r.Tick(cmd.Context()); err != nil && !errors.Is(err, routines.ErrTickRunning) {
				return fmt.Errorf("%s: %w", time.Now().Format(time.DateTime), err)
			}
			return nil
		},
	}
}

type routineHost struct {
	cmd *cobra.Command
	c   *tmux.Client
	log io.Writer
}

func (h *routineHost) Check(d routines.Definition) error { return checkRoutineAccess(h.cmd, d) }

func (h *routineHost) Socket() (string, error) { return tmuxSocket(h.c) }

func (h *routineHost) Hold(ctx context.Context, d routines.Definition) string {
	kind, model := d.Agent, d.Model
	if running(h.c, d.Target) {
		// The open session does the work, on what it runs
		if pane, err := coordinatorPane(h.c, d.Target); err == nil {
			kind, model = deciderMeta(h.c, pane)
		}
	}
	if weekLow(ctx, kind, model) {
		return fmt.Sprintf("waits: %s's weekly limit is below %d%%", kind, int(channelQuotaFloor))
	}
	return ""
}

func coordinatorPane(c *tmux.Client, session string) (string, error) {
	a, err := control.Resolve(c, session)
	return a.Pane, err
}

func (h *routineHost) Look(target string, since time.Time) (routines.Session, error) {
	var s routines.Session
	// From the list: a has-session that fails on a slow tmux is no closed session
	switch names, err := h.c.Run("list-sessions", "-F", "#{session_name}"); {
	case tmux.IsNoServer(err):
		return s, nil
	case err != nil:
		return s, err
	case !slices.Contains(strings.Split(names, "\n"), target):
		return s, nil
	}
	b, err := inbox.Recipient(h.c, target)
	if err != nil {
		return s, err
	}
	s.Open, s.Key = true, b.Box.Session()
	agents, err := control.ListFast(h.c)
	if err != nil {
		return s, err
	}
	i := slices.IndexFunc(agents, func(a control.Agent) bool { return a.Session == target })
	if i < 0 {
		// Its agent isn't up yet, or has ended
		return s, nil
	}
	a := agents[i]
	s.Agent, s.Model = deciderMeta(h.c, a.Pane)
	s.Effort = a.Effort
	if cost := cmp.Or(a.CostTotalUSD, a.CostUSD); cost != nil && a.CostError == "" {
		cents := int64(math.Round(*cost * 100))
		s.CostCents = &cents
	}
	s.CostUnknown = s.Agent != agent.Claude
	working, err := h.workers(agents, target, since, &s)
	if err != nil {
		return s, err
	}
	st, err := control.ReadChecked(h.c, a.Pane)
	if err != nil {
		return s, err
	}
	if sec, err := strconv.ParseInt(st.Since, 10, 64); err == nil {
		s.Since = time.Unix(sec, 0)
	}
	if st.Trusted() != agent.Idle && (st.Trusted() != agent.Waiting || st.WaitingFor != agent.IdlePrompt) || working || a.Wait != nil {
		return s, nil
	}
	if ahead, err := inbox.ResumeAhead(h.c, a.Pane, time.Now()); ahead || err != nil {
		return s, err
	}
	queued, err := b.Box.Pending()
	s.Resting = !queued && err == nil
	return s, err
}

// workers reports work going on in a session target started since; one on an agent that tells no cost makes s's unknown.
func (h *routineHost) workers(agents []control.Agent, target string, since time.Time, s *routines.Session) (working bool, err error) {
	rows, err := tmux.Query[struct {
		Name    string `tmux:"session_name"`
		Created string `tmux:"session_created"`
	}](h.c, "list-sessions")
	if err != nil {
		return false, err
	}
	created := map[string]int64{}
	for _, r := range rows {
		created[r.Name], _ = strconv.ParseInt(r.Created, 10, 64)
	}
	for _, a := range agents {
		if a.StartedBy != target || created[a.Session] < since.Unix() {
			continue
		}
		working = working || a.State == agent.Working || a.AllWorking > 0
		s.CostUnknown = s.CostUnknown || a.Label != "Claude"
	}
	return working, nil
}

// Start runs dev boss for the closed target on the approved agent, model and effort, as no session's: the boss or
// manager it makes closes itself after a rest, like a channel's or an auto-started one.
func (h *routineHost) Start(ctx context.Context, d routines.Definition) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"boss", herd.Manager, "--background", "--auto-started"}
	if d.Project != "" {
		args = []string{"boss", d.Project, "--background", "--channel"}
	}
	args = append(args, "--no-serve", "--timeout", bossStartTimeout.String(), "--agent", d.Agent, "--model", d.Model)
	if d.Effort != "" {
		args = append(args, "--effort", d.Effort)
	}
	ctx, cancel := context.WithTimeout(ctx, bossStartTimeout+30*time.Second)
	defer cancel()
	run := exec.CommandContext(ctx, exe, args...)
	run.Env = neutralWakeEnv(os.Environ(), "")
	run.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	run.Stdout, run.Stderr = &out, &out
	if err := run.Run(); err != nil {
		return fmt.Errorf("dev boss %s: %w: %s", args[1], err, strings.TrimSpace(out.String()))
	}
	return nil
}

// place puts note n in target's inbox once, whatever the tries.
func (h *routineHost) place(target string, n inbox.Note, still func() (bool, error)) error {
	b, err := inbox.Recipient(h.c, target)
	if err != nil {
		return err
	}
	socket, err := inbox.Socket(h.c)
	if err != nil {
		return err
	}
	f, _, err := inbox.DeliverOnce(socket, target, b.Box.Session(), n.DeliveryID, func() (inbox.Fate, error) {
		return b.PlaceIf(h.c, control.RealClock, n, still)
	})
	switch {
	case errors.Is(err, inbox.ErrSuperseded):
		return routines.ErrNotApproved
	case !f.Queued:
		return errors.Join(fmt.Errorf("not queued for %s", target), err)
	case err != nil:
		fmt.Fprintf(h.log, "⚠ dev routines: %s: queued, %v\n", target, err)
	}
	return nil
}

func (h *routineHost) Deliver(d routines.Definition, r routines.Run, still func() (bool, error)) error {
	return h.place(d.Target, routineNote(d, r), still)
}

// routineNote is d's task as its target's inbox note, word for word.
func routineNote(d routines.Definition, r routines.Run) inbox.Note {
	return inbox.Note{Kind: inbox.Routine, Key: r.DeliveryID(), DeliveryID: r.DeliveryID(),
		Text: fmt.Sprintf("%s, due %s, cost cap USD %d.%02d. Task:\n%s\nDone when:\n%s", d.ID, r.Due, d.CostCapUSDCents/100, d.CostCapUSDCents%100, d.Task, d.Done)}
}

func (h *routineHost) OverCap(r routines.Run) error {
	id := r.DeliveryID() + " cap"
	return h.place(r.Target, inbox.Note{Kind: inbox.Routine, Key: id, DeliveryID: id,
		Text: fmt.Sprintf("%s, due %s, passed its cost cap of USD %d.%02d: stop its work now, its workers' too, and tell the user where it stands", r.Routine, r.Due, r.CapCents/100, r.CapCents%100)}, nil)
}

func (h *routineHost) Unsend(r routines.Run) (bool, error) {
	return inbox.DropPendingDelivery(r.Socket, r.Target, r.DeliveryID())
}

func (h *routineHost) Taken(r routines.Run) (bool, error) {
	return inbox.Taken(r.Socket, r.Target, r.DeliveryID())
}

func (h *routineHost) Waiting(r routines.Run) (bool, error) {
	return inbox.HasPendingDelivery(r.Socket, r.Target, r.DeliveryID())
}

func (h *routineHost) Warn(name, text string) {
	fmt.Fprintf(h.log, "⚠ dev routines: %s %s: %s\n", time.Now().Format(time.DateTime), name, text)
	bin, err := notify.Notifier()
	if err != nil {
		return
	}
	n := exec.Command(bin, "-title", "dev routines", "-subtitle", name, "-message", text, "-group", "dev-routines-"+name)
	n.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := n.Start(); err != nil {
		fmt.Fprintf(h.log, "⚠ dev routines: notification: %v\n", err)
		return
	}
	_ = n.Process.Release()
}

const missedRule = "A missed run starts late the same day, once; after that day it counts as missed."

func routineHistory(cmd *cobra.Command, args []string) error {
	store, err := routines.DefaultStore()
	if err != nil {
		return err
	}
	runs, err := store.Runs()
	if err != nil {
		return err
	}
	if len(args) == 1 {
		runs = slices.DeleteFunc(runs, func(r routines.Run) bool { return !strings.EqualFold(r.Routine, args[0]) })
	}
	if len(runs) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No runs yet.")
		return err
	}
	at := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.Local().Format("01-02 15:04")
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ROUTINE\tDUE\tSTARTED\tDELIVERED\tENDED\tRAN ON\tCOST\tOUTCOME")
	for _, r := range runs[max(len(runs)-20, 0):] {
		ended := r.Finished
		if r.Failed != nil {
			ended = r.Failed
		}
		on := strings.TrimSpace(r.Agent + " " + r.Model + " " + r.Effort)
		if on == "" {
			on = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Routine, r.Due, at(&r.Started), at(r.Deliver), at(ended), sanitizeTerminal(on), r.Cost(), sanitizeTerminal(r.Outcome()))
	}
	return tw.Flush()
}
