package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

func newAgentClearCmd() *cobra.Command {
	var o bossclear.Options
	cmd := &cobra.Command{
		Use:   "clear <boss> [--facts <file>] [--force]",
		Short: "Clear an idle boss's context safely: it saves a handoff, dev verifies it, clears it, and the fresh boss proves it",
		Long: fmt.Sprintf(`Clear an idle boss's context, for the manager (or the session that started it), or the user in a shell.
A boss never clears itself, and in a Claude Code session only that session runs it. It takes minutes (each turn up
to --timeout): from an agent's Bash tool, run it in the background.
Refused, naming every failed check, unless the boss's hook records its session and transcript, it is idle with an
empty input box (dim suggestion text counts as empty), no other dev agent clear runs for it, none of the sessions
it started is working, without an agent or hook state, or waiting on a decision, no inbox note waits for it, no
planned wait or rate-limit resume is ahead for it or a worker, and its context share is at least %d%% (about 200k
tokens of a 1M window; --force skips only this check, also with the share unknown). Open asks to the user don't
block it. The manager is cleared while its bosses work, wait or have a resume ahead: of them only one that waits on a
decision refuses it.
From the save on, the boss's inbox notes are held back (@dev_handoff) until the command ends. Then, each prompt sent
only into an empty input box, and a turn ending on a permission prompt or dialog stopping it:
 1. dev prompts the boss to update its list (statuses, --details on every item the user or a person owes) and notes,
    and write the handoff $XDG_STATE_HOME/dev/handoff/<boss>/<time>.md with the sections %s:
    key facts numbered, at most %d, each ending "unconfirmed" or in a last clause "confirmed: <item, PR or file>";
    Roles: who answers its workers' permission prompts and dialogs, who relays its asks. --facts <file> (the
    caller's own numbered facts, refused when one is unmarked, worded as done below, numbered twice, or over 15) is copied next to it as
    <time>-facts.md for the boss to copy in.
 2. dev verifies it: the file was written with every section, something under Roles, 1-%d marked key facts each
    under its own number, no unconfirmed fact worded as done, every open item's #number, the old transcript's path
    and each --facts fact word for word, and no item of the user's or a person's on the list without details. A
    miss prompts the boss once to fix it; a second stops, nothing cleared. "Worded as done" is by words only: a done
    word (merged, released, fixed, …) and no hedge (reported, not, may, pending, "?", …); "PR #41 is in main" or a
    hedge elsewhere in the fact passes, and a confirmed fact's source isn't checked.
 3. The checks again (a note that came in during the save refuses it; the manager's doesn't and reaches it once
    the command ends), and right before the /clear: still the
    conversation that saved, no turn since, its box empty. /clear is confirmed by the new session, whose start hook
    gives it its list, notes and the handoff's path.
 4. Proof: dev prompts it to write <time>-proof.md (%s) before touching any worker, and checks
    every section, each key fact restated under its number with its mark, no more facts than the handoff's, each
    open ask's number under Open asks and something under Roles; a miss prompts it once with what it missed.
It prints the handoff, proof and old transcript paths; a failure after the /clear prints them with the proof prompt
to send by hand. dev checks form, not meaning: compare the two files (an unconfirmed fact done in other words, the
roles) and tell the user in one line. The files stay on disk.
The page /manager of dev serve clears the manager too (Clear context), without --force, and shows the step and end of
the manager's latest clear, also of one run in a shell once its save began (status.json beside its handoffs).
dev's watch loop offers it once per idle stretch: a boss resting %s with every check above passing (no --force) is
noted to the manager that started or adopted it ("may be cleared: … clear it?"; none without a live one); the
manager's own offer is an ask on its list for the user, who picks "Clear it" on a web page paired for the manager
(dev serve), which runs it, or runs dev agent clear manager from a plain shell (a clear that passes answers it; one
that failed before the /clear leaves it open with the reason); the manager's also comes after %s of rest at %d%% context or more,
in one conversation again only once its context moved %d points since the last offer. A boss with
no workers (idle ones count), no open asks on its list, no question of its last turn unanswered and no open message
thread it started that was active in the last 24 h is offered a close instead, once it rested %s, whatever
its context (its early clear waits for it), also after a clear offer in the same rest: "may be closed: … close it? (dev agent close <boss> --if-free <stretch>)", which the manager
runs itself.`,
			bossclear.MinContext, bossclear.Headings(bossclear.Sections), bossclear.MaxFacts, bossclear.MaxFacts,
			bossclear.Headings(bossclear.ProofSections), inbox.Span(bossclear.IdleLimit), inbox.Span(bossclear.QuietFor), bossclear.BigContext, bossclear.OfferStep,
			inbox.Span(bossclear.IdleLimit)),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := tmux.New()
			if os.Getenv(envClearLockFd) == "3" {
				var err error
				if o.Lock, err = bossclear.Inherited(args[0], 3); err != nil {
					return err
				}
			}
			a, err := clearTarget(c, args[0])
			if err != nil {
				if o.Lock != nil {
					err = errors.Join(err, bossclear.Fail(args[0], err, time.Now()))
				}
				return err
			}
			o.Out = cmd.ErrOrStderr()
			r, err := bossclear.Run(c, control.RealClock, a, o)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Cleared %s: %d key facts restated, numbers match\nhandoff: %s\nproof: %s\nold transcript: %s\n"+
				"Compare the proof with the handoff (meaning is yours to judge), then tell the user in one line.\n",
				a.Session, r.Facts, r.Handoff, r.Proof, r.Transcript)
			return nil
		},
	}
	cmd.Flags().StringVar(&o.Facts, "facts", "", "your own numbered key facts for the boss to merge into its handoff")
	cmd.Flags().BoolVar(&o.Force, "force", false, fmt.Sprintf("clear a boss under %d%% context (or with it unknown)", bossclear.MinContext))
	cmd.Flags().DurationVar(&o.Stall, "stall", 30*time.Second, "give up when a prompt isn't picked up, or the /clear's new conversation not started, within this")
	cmd.Flags().DurationVar(&o.Timeout, "timeout", 15*time.Minute, "give up when a prompt's turn (save, proof, a fix) takes longer than this")
	return cmd
}

// envClearLockFd names the clear lock's descriptor in a dev agent clear the web page started.
const envClearLockFd = "DEV_CLEAR_LOCK_FD"

// clearTarget is the boss arg names, once the caller may clear it.
func clearTarget(c *tmux.Client, arg string) (control.Agent, error) {
	if err := refuseCodexManager(c, "dev agent clear"); err != nil {
		return control.Agent{}, err
	}
	a, err := typeInto(c, arg)
	if err != nil {
		return a, err
	}
	if !a.Boss {
		return a, bossclear.NotBoss(a.Session)
	}
	return a, clearCaller(c, a)
}

// clearCaller refuses dev agent clear in a Claude Code session other than the one that started or adopted boss a (its
// manager): another boss never clears a peer.
func clearCaller(c *tmux.Client, a control.Agent) error {
	if !agent.InAgent() {
		return nil
	}
	pane := os.Getenv("TMUX_PANE")
	if pane == "" {
		return fmt.Errorf("%s is cleared only by its manager's coordinator pane, or by the user in a shell", a.Session)
	}
	own, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}")
	if err != nil {
		return err
	}
	own = strings.TrimSpace(own)
	if own == inbox.Manager && a.Session != inbox.Manager && a.StartedBy == "" {
		off, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(a.Session), "#{@dev_boss_inbox}")
		if err != nil {
			return err
		}
		if strings.TrimSpace(off) == "off" {
			return fmt.Errorf("%s has @dev_boss_inbox=off (opted out of manager supervision): clear it from the user's shell", a.Session)
		}
		att, err := c.Run("display-message", "-p", "-t", tmux.SessionTarget(a.Session), "#{session_attached}")
		if err != nil {
			return err
		}
		if strings.TrimSpace(att) != "0" {
			return fmt.Errorf("%s has a client attached (user-opened boss): clear it from the user's shell or once detached", a.Session)
		}
		return nil
	}
	if a.StartedBy == "" || own != a.StartedBy {
		return fmt.Errorf("%s is cleared only by the manager (or the session that started it, %q), or by the user in a shell; not from %s",
			a.Session, a.StartedBy, own)
	}
	return nil
}
