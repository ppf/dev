package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/open"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newHerdCmd() *cobra.Command {
	var previews, background, adopt, noServe, channel, autoStarted bool
	var kind string
	var timeout time.Duration
	var start agent.Start
	cmd := &cobra.Command{
		Use:     "boss [project]",
		Aliases: []string{"herd"},
		Short:   "Open the coordinator view: a coordinator Claude next to live previews of its workers",
		Long: `Open or attach the project's boss session ("boss-<project>"): a coordinator Claude started in the
project's main checkout that drives the other sessions with the dev-agents skill, next to live previews of
the workers it started. Without a project it opens or attaches the manager (session "manager", in
~/.config/dev/manager), a boss whose workers are bosses, on opus and medium effort unless --model or
--effort say otherwise; with no terminal (stdin or stdout not one) it starts the manager detached when
missing, waits until its Claude registered, and prints how to reach it. A new Claude project boss starts
on medium effort unless --effort or the project's boss_effort in projects.toml says otherwise. A new Codex
boss uses boss_effort only when a model is specified or inferred. Otherwise Codex uses its own settings
and an explicit --effort requires --model. A new project boss takes the sole allowed model automatically.
For any project agent with several allowed models, specify --model. --model and --effort apply to a new boss
(with a boss that exists they are an error unless they equal what it was started with); it keeps them
when dev restarts it. --agent codex starts a project's boss on Codex, when the project's agents
entry in projects.toml allows codex (the manager runs on Claude by default, or on agy with --agent agy): its rules as developer_instructions, a
sandbox writing the workspace, the repository's git directories, dev's state and config (not its memory) and tmux's socket, its inbox through
codex queue and dev state --codex hooks; --agent agy starts a project's boss (when projects.toml allows agy) or the
manager on Antigravity (agy), injecting its rules, ~/.config/dev/manager/CLAUDE.md (for the manager), memory, to-do list,
and inbox via dev state --agy hooks (PreInvocation and Stop), and requiring hand-on cards for work hand-ons; with a boss
or manager that exists --agent is an error unless it runs that agent (never two managers at once).
A tmux restore restarts a Codex boss too, in its conversation when that and its directory are still there, else fresh.
--background creates the boss without attaching or switching a client, marks it started by the boss session
dev runs in, prints its name and waits until its coordinator registered (as dev agent start does); an existing
boss still waits for its coordinator to register and become ready before printing its name. With --adopt, run in the manager's pane, an existing boss no live session started becomes
the manager's as if it had started it: its news goes up to the manager, it shows in the manager's --mine list and
previews, and it keeps its workers and list.
Every dev boss (the manager, a project's boss, --background; not --adopt) starts
dev serve, the web board, detached with --awake=false when none answers: on 127.0.0.1:8417 (this Mac only), or DEV_SERVE_ADDR; on loopback
when none answers there, beside a tailnet or LAN one; only on tmux's default server unless DEV_SERVE_ADDR is set, not when its launchd
agent is installed (on loopback: one on that address), never with --no-serve or DEV_NO_SERVE=1. A failed start is one ⚠ line; the boss opens anyway.`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch kind {
			case "", agent.Claude, agent.Codex, agent.Agy:
			default:
				return fmt.Errorf("unknown --agent %q for a boss, want claude, codex or agy", kind)
			}
			if err := checkStart(cmd, start, effortsOf(kind)); err != nil {
				return err
			}
			c := tmux.New()
			if previews {
				pane := os.Getenv("TMUX_PANE")
				if pane == "" {
					return errors.New("Must run inside tmux")
				}
				exe, err := os.Executable()
				if err != nil {
					return fmt.Errorf("boss: binary path for reload: %w", err)
				}
				return herd.Run(c, pane, exe, os.Args)
			}
			isManager := len(args) == 0 || (len(args) == 1 && args[0] == herd.Manager)
			if adopt && !background {
				return errors.New("--adopt needs --background: dev boss <project> --background --adopt")
			}
			if adopt && isManager {
				return errors.New("--adopt needs a project: dev boss <project> --background --adopt")
			}
			if channel && isManager {
				return errors.New("--channel needs a project: dev boss <project> --background --channel")
			}
			if autoStarted && (!background || len(args) != 1 || args[0] != herd.Manager) {
				return errors.New("--auto-started only applies to dev boss manager --background")
			}
			if background && len(args) == 0 {
				return errors.New("--background needs a project: dev boss <project> --background")
			}
			if kind == agent.Codex && isManager {
				return fmt.Errorf("the manager runs on Claude or agy: --agent %s needs a project", kind)
			}
			if err := refuseCodexManager(c, "dev boss"); err != nil {
				return err
			}
			if isManager && kind == agent.Agy && start.Model != "" {
				if err := checkAgyModel(start.Model, timeout); err != nil {
					return err
				}
			}
			// A refused boss starts no dev serve: a detached one starts it once it exists, an attached one before the attach
			if isManager {
				var err error
				if start, err = managerOnFable(cmd, c, kind, start); err != nil {
					return err
				}
				if os.Getenv("DEV_MANAGER_MORNING") == "1" && !autoStarted && !agent.InAgent() {
					return openManagerMorning(cmd, c, kind, start, background, noServe, timeout)
				}
				if background {
					if err := openManagerBackground(cmd, c, kind, start, timeout, autoStarted); err != nil {
						return err
					}
					autoServe(cmd.ErrOrStderr(), noServe)
					return nil
				}
				if hasTerminal() {
					if err := herd.Check(c, herd.Manager, kind, start); err != nil {
						return err
					}
					if err := checkManagerStart(kind); err != nil {
						return err
					}
					autoServe(cmd.ErrOrStderr(), noServe)
					return openManager(cmd, c, kind, start, timeout)
				}
				if err := openManager(cmd, c, kind, start, timeout); err != nil {
					return err
				}
				autoServe(cmd.ErrOrStderr(), noServe)
				return nil
			}
			projects, _, err := loadProjects(cmd)
			if err != nil {
				return err
			}
			p, ok := config.Find(projects, args[0])
			if !ok {
				return errors.New("project " + args[0] + " not found")
			}
			if old := config.OldBotKeys(projects); len(old) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ projects.toml: %s no longer work and keep bots' rights off: remove them and set the bot_todo… switches per project (README)\n", strings.Join(old, ", "))
			}
			dir, err := p.Dir()
			if err != nil {
				return err
			}
			fresh, err := prepareProjectBoss(cmd, c, p, dir, kind, start, timeout)
			if err != nil {
				return err
			}
			// A detached boss skips the first-run restore, which switches clients (as dev agent start does)
			if background {
				if err := openBackground(cmd, c, p.Name, dir, kind, start, fresh, timeout, adopt, channel); err != nil {
					return err
				}
				if !adopt {
					autoServe(cmd.ErrOrStderr(), noServe)
				}
				return nil
			}
			// After the first-run restore, so a saved boss is attached rather than replaced
			if err := open.RestoreOnce(c, os.Getenv("HOME"), cmd.OutOrStdout()); err != nil {
				return err
			}
			if err := herd.Check(c, herd.SessionName(p.Name), kind, start); err != nil {
				return err
			}
			autoServe(cmd.ErrOrStderr(), noServe)
			return herd.Open(c, p.Name, dir, kind, start, fresh)
		},
	}
	cmd.Flags().BoolVar(&previews, "previews", false, "run the previews pane (inside the boss session)")
	_ = cmd.Flags().MarkHidden("previews")
	cmd.Flags().BoolVar(&background, "background", false, "create the boss detached and wait until its Claude registered")
	cmd.Flags().BoolVar(&adopt, "adopt", false, "with --background in the manager's pane: make an existing boss no live session started the manager's")
	cmd.Flags().BoolVar(&channel, "channel", false, "with --background, run by dev channels poll: mark a boss this makes a channel's")
	_ = cmd.Flags().MarkHidden("channel")
	cmd.Flags().BoolVar(&autoStarted, "auto-started", false, "with dev boss manager --background: mark a manager this makes as auto-started for idle auto-close")
	_ = cmd.Flags().MarkHidden("auto-started")
	cmd.Flags().BoolVar(&noServe, "no-serve", false, "don't start dev serve (also DEV_NO_SERVE=1)")
	cmd.Flags().DurationVar(&timeout, "timeout", time.Minute, "with --background or no terminal, give up when no Claude registered, or no Codex or agy input box showed, within this (Codex's 5s check of its box may run past it)")
	cmd.Flags().StringVar(&kind, "agent", "", "agent a new boss's (or the manager's) coordinator runs: claude (default), codex (project boss only) or agy")
	addStartFlags(cmd, &start, "boss's coordinator")
	if f := cmd.Flags().Lookup("effort"); f != nil {
		f.Usage = "effort a new boss's coordinator starts with: " + strings.Join(agent.Efforts, ", ") + " (Codex also ultra); defaults: Claude uses boss_effort or medium, Codex uses boss_effort with a resolved model or its own settings, agy uses its own settings"
	}
	return cmd
}

// prepareProjectBoss validates agent, model, effort and hooks for starting or attaching p's boss.
func prepareProjectBoss(cmd *cobra.Command, c *tmux.Client, p config.Project, dir, kind string, start agent.Start, timeout time.Duration) (*agent.Start, error) {
	session := herd.SessionName(p.Name)
	_, missing := c.Run("has-session", "-t", tmux.SessionTarget(session))
	effective := start
	checkKind := kind
	if checkKind == "" {
		if missing == nil {
			runs, err := herd.Kind(c, session)
			if err != nil {
				return nil, err
			}
			checkKind = runs
		} else {
			checkKind = agent.Claude
		}
	}
	cfg, err := checkProjectAllowed(cmd, p.Name, checkKind, &effective, missing == nil)
	if err != nil {
		return nil, err
	}
	var fresh *agent.Start
	if missing != nil {
		if effective, err = bossOnFable(cmd, cfg, config.MergeModels(cfg.Models, p.Models), checkKind, effective); err != nil {
			return nil, err
		}
		effective = herd.BossStart(kind, p.BossEffort, effective)
		fresh = &effective
	}
	switch checkKind {
	case agent.Codex:
		if missing != nil {
			if err := checkCodexFlags(effective, timeout); err != nil {
				return nil, err
			}
		}
		// A running Codex boss with a state is not refused: the check is for a start, or a boss still to be recorded idle
		running, noBoss := control.Resolve(c, session)
		if noBoss != nil || running.State == "" {
			// Before the boss starts: one without them would run with no inbox or start list
			if err := checkCodexHooks(cmd, c, dir); err != nil {
				return nil, err
			}
		}
	case agent.Agy:
		if missing != nil && effective.Model != "" {
			if err := checkAgyModel(effective.Model, timeout); err != nil {
				return nil, err
			}
		}
		running, noBoss := control.Resolve(c, session)
		if noBoss != nil || running.State == "" {
			hooked, err := agyHooked(dir)
			if err != nil {
				return nil, err
			}
			if !hooked {
				return nil, errors.New("agy runs no dev state --agy hooks (PreInvocation and Stop): an agy boss gets no inbox without them")
			}
		}
	}
	return fresh, nil
}

// openBackground is dev boss <project> --background: the boss exists detached, started by the boss session this
// runs in, and is printed once its Claude registered, or its Codex/agy shows its input box (codexBossReady/agyBossReady); adopt only
// makes an open one the manager's (herd.TakeOver); channel marks one it made for dev channels poll (markChannelBoss).
func openBackground(cmd *cobra.Command, c *tmux.Client, project, dir, kind string, start agent.Start, fresh *agent.Start, timeout time.Duration, adopt, channel bool) error {
	pane := os.Getenv("TMUX_PANE")
	if adopt {
		if !herd.IsManagerPane(c, pane) {
			return errors.New("--adopt runs only in the manager's pane")
		}
		session := herd.SessionName(project)
		if err := herd.TakeOver(c, session, pane, kind, start); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), session)
		return nil
	}
	began := time.Now()
	session, created, ident, err := herd.OpenBackground(c, project, dir, kind, start, fresh)
	if err != nil {
		return err
	}
	if created {
		// Before the wait: a start that times out still leaves it marked
		if channel {
			if err := markChannelBoss(c, ident); err != nil {
				return err
			}
		} else if pane != "" && herd.IsBossPane(c, pane) {
			if err := herd.MarkStartedBy(c, session, pane, false); err != nil {
				return err
			}
		}
	}
	wait := created
	if !wait {
		wait, err = hasCoordinatorPane(c, session)
		if err != nil {
			return err
		}
	}
	if wait {
		// An existing one too: it may still be starting, or its first start may have stopped at a screen the user answered since.
		// One timeout for all waits
		if _, err := control.AwaitAgent(c, control.RealClock, session, max(timeout-time.Since(began), 0)); err != nil {
			return err
		}
	} else {
		runs, err := herd.Kind(c, session)
		if err != nil {
			return err
		}
		if _, err := resolveBoss(c, session, runs); err != nil {
			return err
		}
	}
	if err := codexBossReady(c, session, max(timeout-time.Since(began), 0)); err != nil {
		return err
	}
	if err := agyBossReady(c, session, max(timeout-time.Since(began), 0)); err != nil {
		return err
	}
	// An existing one too: the user may have opened it before the manager got to the start
	if err := askStarts(c, session, cmd.ErrOrStderr()); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev boss: %s not asked to start: %v; ask it in its session\n", session, err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), session)
	return nil
}

// codexBossReady waits for a Codex coordinator in boss session that has no state yet to show its input box, then
// records it idle (control.CodexReady); any other screen (trust, login, hooks to review) within timeout is an error
// with the screen. A boss not on Codex, or a Codex one with a state, passes.
func codexBossReady(c *tmux.Client, session string, timeout time.Duration) error {
	kind, err := herd.Kind(c, session)
	if err != nil || kind != agent.Codex {
		return err
	}
	a, err := resolveBoss(c, session, kind)
	if err != nil || a.State != "" {
		return err
	}
	left, err := control.CodexReady(c, control.RealClock, a.Pane, "", timeout)
	if err != nil {
		return err
	}
	if left != "" {
		again := "run dev boss " + strings.TrimPrefix(session, "boss-") + " --background again"
		if session == herd.Manager {
			again = "run dev boss again"
		}
		return fmt.Errorf("%s: %s", session, strings.Replace(left, "run this start again", again, 1))
	}
	return nil
}

// agyBossReady waits for an agy coordinator in boss session with no state yet to show its input box, then records
// it idle (control.AgyReady with trust=false: project checkouts are never auto-trusted); passes if not agy or stated.
func agyBossReady(c *tmux.Client, session string, timeout time.Duration) error {
	kind, err := herd.Kind(c, session)
	if err != nil || kind != agent.Agy {
		return err
	}
	a, err := resolveBoss(c, session, kind)
	if err != nil || a.State != "" {
		return err
	}
	left, err := control.AgyReady(c, control.RealClock, a.Pane, false, true, timeout)
	if err != nil {
		return err
	}
	if left != "" {
		again := "run dev boss " + strings.TrimPrefix(session, "boss-") + " --background again"
		if session == herd.Manager {
			again = "run dev boss --agent agy again"
		}
		return fmt.Errorf("%s: %s", session, strings.Replace(left, "run this start again", again, 1))
	}
	return nil
}

// hasCoordinatorPane reports whether boss session still has a live pane marked as its coordinator.
func hasCoordinatorPane(c *tmux.Client, session string) (bool, error) {
	out, err := c.Run("list-panes", "-s", "-t", tmux.SessionTarget(session), "-F", "#{"+herd.OptPane+"}\t#{pane_dead}")
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		role, dead, _ := strings.Cut(strings.TrimSpace(line), "\t")
		if role == herd.RoleCoordinator && dead != "1" {
			return true, nil
		}
	}
	return false, nil
}

// resolveBoss is control.Resolve of boss session, whose coordinator runs kind, saying what to do once that exited.
func resolveBoss(c *tmux.Client, session, kind string) (control.Agent, error) {
	a, err := control.Resolve(c, session)
	if control.NoAgent(err) {
		if session == herd.Manager {
			if kind == agent.Codex {
				return a, fmt.Errorf("%s has no running %s: unless it is still starting, close the session, then run dev boss", session, kind)
			}
			return a, fmt.Errorf("%s has no running %s: unless it is still starting, close the session, then run dev boss --agent %s", session, kind, kind)
		}
		return a, fmt.Errorf("%s has no running %s: unless it is still starting, close the session, then run dev boss %s --agent %s", session, kind, strings.TrimPrefix(session, "boss-"), kind)
	}
	return a, err
}

// askStarts takes over for boss session each open item's start sent to the manager while it was closed and sends it
// the start note: its SessionStart reminder takes no turn and nothing else prompts a detached boss.
// Starts a boss got itself are skipped: it may already have a worker on them, except bot starts whose delivery ledger
// for session shows the note was never enqueued (e.g. crash after Handed).
func askStarts(c *tmux.Client, session string, warn io.Writer) error {
	s, err := todo.ForPane(c, tmux.SessionTarget(session))
	if err != nil {
		return err
	}
	now := time.Now()
	l, err := s.Read(now)
	if err != nil {
		return err
	}
	var to inbox.Boss
	var sock string
	var errs []error
	for _, it := range l.Items {
		if it.Done || it.Started == nil {
			continue
		}
		hasBot := it.Started.HasBotMetadata()
		isBot := it.Started.ValidBotMetadata()
		if hasBot && !isBot {
			errs = append(errs, fmt.Errorf("#%d: damaged bot start provenance; refusing handoff", it.ID))
			continue
		}
		if !isBot && it.Started.To != inbox.Manager {
			continue
		}
		if isBot && it.Started.To != inbox.Manager && it.Started.To != session {
			continue
		}
		if isBot {
			if sock == "" {
				if sock, err = inbox.Socket(c); err != nil {
					return err
				}
			}
			deliveryID := "bot-start:" + it.Started.RequestID
			if it.Started.To == session {
				taken, terr := inbox.Taken(sock, session, deliveryID)
				if terr != nil {
					errs = append(errs, fmt.Errorf("#%d: %w", it.ID, terr))
					continue
				}
				if taken {
					continue
				}
			}
			if berr := verifyFinalizedBotStart(sock, session, it); berr != nil {
				errs = append(errs, fmt.Errorf("#%d: %w", it.ID, berr))
				continue
			}
			if to.Name == "" {
				if to, err = inbox.Recipient(c, session); err != nil {
					return err
				}
			}
			strictStore := s.WithStrictBoss().WithStrictChecks()
			sh, perr := placed(c, strictStore, session, it.ID, false, now, warn)
			if perr != nil {
				errs = append(errs, fmt.Errorf("#%d: %w", it.ID, perr))
				continue
			}
			if !botStartCardStillMatches(it, sh) {
				continue
			}
			note := inbox.Started(session, sh, false)
			note.DeliveryID = deliveryID
			verify := func() (bool, error) {
				return strictStore.VerifyBotStartCard(it.ID, it.UID, it.Gen, it.Started.ContentHash, it.Started.CardAdded, it.Started.RequestID, now)
			}
			f, _, derr := inbox.DeliverOnce(sock, session, to.Box.Session(), deliveryID, func() (inbox.Fate, error) {
				return to.PlaceIf(c, control.RealClock, note, verify)
			})
			if errors.Is(derr, inbox.ErrSuperseded) {
				continue
			}
			if !f.Queued {
				errs = append(errs, fmt.Errorf("#%d: %w", it.ID, derr))
				continue
			}
			if it.Started.To == inbox.Manager {
				if _, herr := strictStore.Handed(it.ID, it.Started.At, inbox.Manager, session, now); herr != nil {
					errs = append(errs, fmt.Errorf("#%d: %w", it.ID, herr))
				}
			}
			if derr != nil && warn != nil {
				fmt.Fprintf(warn, "⚠ dev boss: #%d queued in %s's inbox, delivered when it next rests: %v\n", it.ID, session, derr)
			}
			continue
		}
		if to.Name == "" {
			if to, err = inbox.Recipient(c, session); err != nil {
				return err
			}
		}
		// Claimed first for ordinary starts: an overlapping call, or an item set under the same number since, sends nothing
		moved, err := s.Handed(it.ID, it.Started.At, inbox.Manager, session, now)
		if !moved {
			if err != nil {
				errs = append(errs, fmt.Errorf("#%d: %w", it.ID, err))
			}
			continue
		}
		sh, err := placed(c, s, session, it.ID, false, now, warn)
		if err == nil && (sh.Started == nil || sh.Started.At != it.Started.At || sh.Started.To != session || sh.Text != it.Text) {
			// Card was replaced or changed between Handed and placed; do not send a stale or misattributed note.
			continue
		}
		queued := false
		if err == nil {
			// The user may take it back meanwhile
			stands := func() (bool, error) { return s.StartStands(it.ID, it.Started.At, now) }
			var fate inbox.Fate
			fate, err = to.PlaceIf(c, control.RealClock, inbox.Started(session, sh, false), stands)
			queued = fate.Queued
		}
		if errors.Is(err, inbox.ErrSuperseded) {
			continue
		}
		switch {
		case !queued:
			_, uerr := s.Handed(it.ID, it.Started.At, session, inbox.Manager, now)
			errs = append(errs, fmt.Errorf("#%d: %w", it.ID, errors.Join(err, uerr)))
		case err != nil && warn != nil:
			fmt.Fprintf(warn, "⚠ dev boss: #%d queued in %s's inbox, delivered when it next rests: %v\n", it.ID, session, err)
		}
	}
	return errors.Join(errs...)
}

func verifyFinalizedBotStart(socket, session string, it todo.Shown) error {
	startStore, err := todo.OpenBotStarts()
	if err != nil {
		return err
	}
	var rec todo.BotStartRecord
	var ok bool
	if err := startStore.WithReadLock(func(st *todo.BotStartState) error {
		rec, ok = st.Get(it.Started.RequestID)
		return nil
	}); err != nil {
		return err
	}
	if !ok || !rec.Committed || (rec.Delivery != todo.BotStartDeliveryQueued && rec.Delivery != todo.BotStartDeliveryPending) {
		return fmt.Errorf("bot start %q is not finalized; skipping startup delivery until replay", it.Started.RequestID)
	}
	if rec.Socket != socket || rec.Boss != session || rec.ID != it.ID || !recordMatchesCard(rec, it.UID, it.Gen) ||
		(rec.ContentHash != "" && it.Started.ContentHash != "" && rec.ContentHash != it.Started.ContentHash) {
		return fmt.Errorf("bot start %q does not match stored record; skipping startup delivery", it.Started.RequestID)
	}
	return nil
}

func botStartCardStillMatches(orig, fresh todo.Shown) bool {
	if fresh.Done || fresh.Started == nil || orig.Started == nil {
		return false
	}
	if fresh.ID != orig.ID || fresh.UID != orig.UID || fresh.Gen != orig.Gen {
		return false
	}
	if fresh.Started.Via != todo.ViaBot || fresh.Started.RequestID != orig.Started.RequestID || fresh.Started.At != orig.Started.At {
		return false
	}
	if orig.Started.CardAdded != 0 && fresh.Added != orig.Started.CardAdded {
		return false
	}
	if orig.Started.ContentHash != "" && fresh.ContentHash() != orig.Started.ContentHash {
		return false
	}
	return true
}

// checkManagerStart verifies prerequisites for starting the manager with kind (e.g. agy hooks).
func checkManagerStart(kind string) error {
	if kind != agent.Agy {
		return nil
	}
	dir, err := config.ManagerDir()
	if err != nil {
		return err
	}
	cov, err := agyHookEvents(dir)
	if err != nil {
		return err
	}
	var missing []string
	for _, ev := range []string{"PreInvocation", "Stop"} {
		if !cov.Events[ev] {
			missing = append(missing, ev)
		}
	}
	switch {
	case !cov.Events["PreToolUse"]:
		missing = append(missing, "PreToolUse")
	case !cov.AskQuestion:
		missing = append(missing, "PreToolUse (matching "+agent.AgyQuestionTool+")")
	}
	if len(missing) > 0 {
		return fmt.Errorf("agy runs no dev state --agy hooks for %s: an agy manager gets no rules, memory, inbox, or dialog relay without PreInvocation, Stop, and PreToolUse", strings.Join(missing, ", "))
	}
	return nil
}

func checkCodexHooks(cmd *cobra.Command, c *tmux.Client, dir string) error {
	unhooked, err := codexUnhooked(c, cmd.ErrOrStderr(), dir, "UserPromptSubmit", "Stop", "SessionStart")
	if err != nil {
		return err
	}
	if unhooked != "" {
		return errors.New(unhooked + ": a Codex boss gets no inbox or start list without them")
	}
	return nil
}

// managerOnFable is bossOnFable for a manager still to be made: one that runs keeps the model it has.
func managerOnFable(cmd *cobra.Command, c *tmux.Client, kind string, start agent.Start) (agent.Start, error) {
	if _, missing := c.Run("has-session", "-t", tmux.SessionTarget(herd.Manager)); missing == nil {
		return start, nil
	}
	path, err := config.DefaultPath()
	if err != nil {
		return start, err
	}
	cfg, err := config.Selector(path)
	if err != nil {
		return start, err
	}
	return bossOnFable(cmd, cfg, cfg.Models, kind, start)
}

func prepareManager(cmd *cobra.Command, c *tmux.Client, kind string) (string, *string, error) {
	dir, err := config.ManagerDir()
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	if kind == agent.Codex {
		verifiedHome, err := managerhome.Path()
		if err != nil {
			return dir, nil, err
		}
		if err := checkManagerHooks(c, dir, verifiedHome); err != nil {
			return dir, nil, err
		}
		return dir, &verifiedHome, nil
	}
	return dir, nil, checkManagerStart(kind)
}

func awaitManager(c *tmux.Client, began time.Time, timeout time.Duration) error {
	a, err := control.AwaitAgent(c, control.RealClock, herd.Manager, timeout)
	if err != nil {
		return err
	}
	left := max(timeout-time.Since(began), 0)
	if a.Label == "Codex" {
		return codexBossReady(c, herd.Manager, left)
	}
	return agyBossReady(c, herd.Manager, left)
}

// openManager is bare dev boss: the manager attached, or without a terminal started detached when missing and
// printed, never switching a client.
func openManager(cmd *cobra.Command, c *tmux.Client, kind string, start agent.Start, timeout time.Duration) error {
	dir, codexHome, err := prepareManager(cmd, c, kind)
	if err != nil {
		return err
	}
	if hasTerminal() {
		if err := open.RestoreOnce(c, os.Getenv("HOME"), cmd.OutOrStdout()); err != nil {
			return err
		}
		return herd.OpenManagerWithCodexHome(c, dir, kind, codexHome, start)
	}
	began := time.Now()
	if _, _, err := herd.OpenManagerBackgroundWithCodexHome(c, dir, kind, codexHome, start); err != nil {
		return err
	}
	// An existing one too: "running" only once its agent is
	if err := awaitManager(c, began, timeout); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "manager running: dev goto "+herd.Manager)
	return nil
}

// openManagerBackground is dev boss manager --background: creates the manager detached (marking it
// auto-started with control.OptAutoStartedManager only when newly created with autoStarted=true),
// waits for its coordinator to register, and prints its session name.
func openManagerBackground(cmd *cobra.Command, c *tmux.Client, kind string, start agent.Start, timeout time.Duration, autoStarted bool) error {
	dir, codexHome, err := prepareManager(cmd, c, kind)
	if err != nil {
		return err
	}
	began := time.Now()
	created, ident, err := herd.OpenManagerBackgroundWithCodexHome(c, dir, kind, codexHome, start)
	if err != nil {
		return err
	}
	marked := false
	cleanup := func(err error) error {
		if created && autoStarted {
			return errors.Join(err, cleanupFailedAutoManager(c, ident, marked))
		}
		return err
	}
	if created && autoStarted {
		if err := markAutoStartedManager(c, ident); err != nil {
			return cleanup(err)
		}
		marked = true
	}
	if err := awaitManager(c, began, timeout); err != nil {
		return cleanup(err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), herd.Manager)
	return nil
}

// cleanupFailedAutoManager atomically kills the exact auto-started manager session instance ident
// if it failed readiness, ONLY while its identity matches and no user has attached to or taken over
// the session. A session a user attached to is retained. Notes its start already took from the pending
// queue go back there (inbox.BossClosing), so the next wake still sees them.
func cleanupFailedAutoManager(c *tmux.Client, ident herd.SessionIdentity, marked bool) error {
	if ident.ID == "" || ident.Created == "" {
		return nil
	}
	mark := ident.ID + "-" + ident.Created
	all := []string{
		"#{==:#{session_id}-#{session_created}," + mark + "}",
		"#{==:#{session_attached},0}",
		"#{||:#{==:#{session_last_attached},},#{==:#{session_last_attached},0}}",
	}
	if marked {
		all = append(all, "#{==:#{"+control.OptAutoStartedManager+"},"+mark+"}")
	}
	cond := all[len(all)-1]
	for i := len(all) - 2; i >= 0; i-- {
		cond = "#{&&:" + all[i] + "," + cond + "}"
	}
	// A carry that fails still kills: the next manager start carries the dead session's notes (carryPriorManager).
	// Only the failed instance's notes: a manager opened since under the name keeps its own
	var undo func() error
	var cerr error
	if id, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(herd.Manager), "#{session_id}"); err == nil && strings.TrimSpace(id) == ident.ID {
		undo, cerr = inbox.BossClosing(c, herd.Manager, 0)
	}
	_, err := c.Run("if-shell", "-t", ident.ID, "-F", cond, "kill-session -t "+ident.ID)
	if _, gone := c.Run("has-session", "-t", ident.ID); gone == nil && undo != nil {
		err = errors.Join(err, undo())
	}
	return errors.Join(cerr, err)
}

// markAutoStartedManager marks the exact manager session instance ident as auto-started
// (control.OptAutoStartedManager = "<session_id>-<session_created>"), verifying session_created
// so a manually opened or replaced manager never inherits the mark.
func markAutoStartedManager(c *tmux.Client, ident herd.SessionIdentity) error {
	if ident.ID == "" || ident.Created == "" {
		return errors.New("cannot mark auto-started manager without session identity")
	}
	mark := ident.ID + "-" + ident.Created
	got, err := c.Run("display-message", "-p", "-t", ident.ID, "#{session_id}-#{session_created}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(got) != mark {
		return fmt.Errorf("session %s identity changed (%q != %q): not marked", ident.ID, strings.TrimSpace(got), mark)
	}
	_, err = c.Run("set-option", "-t", ident.ID, control.OptAutoStartedManager, mark)
	return err
}

// hasTerminal reports whether bare dev boss can attach: stdin and stdout are a terminal.
var hasTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}
