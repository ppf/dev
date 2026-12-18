package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/channels"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
)

// bossStartTimeout bounds dev boss <project> --background for a channel's delivery.
const bossStartTimeout = 2 * time.Minute

// channelQuotaFloor is the Claude weekly limit share (percent) under which no channel starts or wakes a boss.
const channelQuotaFloor = 10.0

func newChannelsPollCmd() *cobra.Command {
	var force, asJSON bool
	cmd := &cobra.Command{
		Use:   "poll",
		Short: "Check the active channels that are due and hand new messages to their project's boss",
		Long: `Check every active (approved) channel whose project's check_minutes has passed since its last check
(all of them with --force), and hand its new message IDs to the project's boss: started in the
background when closed, at most ` + strconv.Itoa(channels.DailyLimit) + ` deliveries per channel a day, none while Claude's weekly limit
is under 10%. Messages over a limit wait and go together with the next delivery; nothing is lost.
Only the channel's name and the IDs' file reach the boss. A channel that stops answering warns once.
It also starts the routines that are due (dev routines), in a process of their own, and
removes dev's macOS notifications whose card, decision, failure or session is over.
The launchd agent (dev channels install) runs this every minute.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := refuseCodexManager(tmux.New(), "dev channels poll"); err != nil {
				return err
			}
			// Before the mail check, in its own process: neither can stop or delay the other
			if err := spawnRoutineTick(); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev routines: tick not started: %v\n", err)
			}
			// Each tick also wakes a closed manager when urgent or mature notes wait in pending, channels or not.
			defer wakeManagerIfDue(cmd.Context(), tmux.New(), cmd.ErrOrStderr())
			// Before the checks, which may take minutes to start a boss
			if err := clearNotifications(cmd.Context(), tmux.New()); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "⚠ dev channels: old notifications: %v\n", err)
			}
			store, err := loadChannelStore(cmd)
			if err != nil {
				return err
			}
			entries, err := store.Load()
			if err != nil {
				return wrapConfigNotFound(err)
			}
			channels.SortEntries(entries)
			stateStore, err := channels.DefaultStateStore()
			if err != nil {
				return err
			}
			c := tmux.New()
			resolveSocket := func(batchSocket string) (string, error) {
				if batchSocket != "" {
					return batchSocket, nil
				}
				return tmuxSocket(c)
			}
			p := &channels.Poller{
				Registry: channels.DefaultRegistry(),
				State:    stateStore,
				Dir:      filepath.Dir(stateStore.Path),
				Debounce: channels.DefaultDebounce,
				Reload:   store.Load,
				Socket: func() (string, error) {
					return tmuxSocket(c)
				},
				Waiting: func(project, deliveryID, batchSocket string) (bool, error) {
					socket, err := resolveSocket(batchSocket)
					if err != nil {
						return true, err
					}
					return inbox.HasPendingDelivery(socket, herd.SessionName(project), deliveryID)
				},
				Taken: func(project, deliveryID, batchSocket string) (bool, error) {
					socket, err := resolveSocket(batchSocket)
					if err != nil {
						return false, err
					}
					return inbox.Taken(socket, herd.SessionName(project), deliveryID)
				},
				QuotaLow: claudeQuotaLow,
				Deliver: func(ctx context.Context, d channels.Delivery) error {
					return deliverToBoss(c, d, func(project string) error { return startChannelBoss(ctx, project) })
				},
				Warn: channelWarner(cmd.ErrOrStderr()),
			}
			results, err := p.Run(cmd.Context(), entries, force)
			if errors.Is(err, channels.ErrPollRunning) {
				fmt.Fprintln(cmd.ErrOrStderr(), err)
				return nil
			}
			if asJSON {
				return errors.Join(err, writeJSON(cmd.OutOrStdout(), results))
			}
			return errors.Join(err, printPollResults(cmd.OutOrStdout(), results, time.Now()))
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "check every active channel now, due or not")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// printPollResults prints the channels that were checked, stamped with now; not due and inactive ones are left out.
func printPollResults(out io.Writer, results []channels.Result, now time.Time) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, r := range results {
		if r.Outcome == channels.OutcomeNotDue || r.Outcome == channels.OutcomeInactive {
			continue
		}
		line := string(r.Outcome)
		if r.Outcome == channels.OutcomeBaseline {
			line = fmt.Sprintf("start point: %d existing messages skipped", r.Count)
		} else if r.Count > 0 {
			line += fmt.Sprintf(" (%d)", r.Count)
		}
		if r.Status != "" {
			line += ": " + channels.StatusSummary(r.Status)
		}
		fmt.Fprintf(tw, "%s\t%s/%s\t%s\n", now.Format("2006-01-02 15:04:05"), sanitizeTerminal(r.Project), sanitizeTerminal(r.Channel), line)
	}
	return tw.Flush()
}

// deliverToBoss puts d's note in its project boss's inbox once, whatever the tries (inbox.DeliverOnce), starting the
// boss with start when closed; d.Still is checked again when the note is queued.
func deliverToBoss(c *tmux.Client, d channels.Delivery, start func(project string) error) error {
	session := herd.SessionName(d.Project)
	if !running(c, session) {
		if err := start(d.Project); err != nil {
			return err
		}
	}
	b, err := inbox.Recipient(c, session)
	if err != nil {
		return err
	}
	socket, err := inbox.Socket(c)
	if err != nil {
		return err
	}
	f, _, err := inbox.DeliverOnce(socket, session, b.Box.Session(), d.ID, func() (inbox.Fate, error) {
		f, err := b.PlaceIf(c, control.RealClock, channelNote(d), d.Still)
		if errors.Is(err, inbox.ErrSuperseded) {
			err = channels.ErrInactive
		}
		return f, err
	})
	if !f.Queued {
		return errors.Join(fmt.Errorf("not queued for %s", session), err)
	}
	return nil
}

// channelNote is d as its boss's inbox note: the channel's name and where its IDs are, never the IDs themselves,
// which the sender wrote.
func channelNote(d channels.Delivery) inbox.Note {
	return inbox.Note{Kind: inbox.Channel, Key: "channel " + d.File, DeliveryID: d.ID,
		Text: fmt.Sprintf("%s/%s: %d new message(s), IDs in %s", d.Project, d.Channel, len(d.IDs), d.File)}
}

// markChannelBoss marks the exact boss session instance ident, just made by dev boss --background --channel,
// the manager's while the manager runs (it sees the boss's asks and approves what it proposes), else a channel's
// (control.OptChannelBoss), for it to close itself when it rests with no manager; unknown: a channel's, so it is
// never left nobody's. Targeting ident.ID and verifying session_created prevents a same-name replacement from
// inheriting the mark.
func markChannelBoss(c *tmux.Client, ident herd.SessionIdentity) error {
	if ident.ID == "" || ident.Created == "" {
		return errors.New("cannot mark channel boss without session identity")
	}
	mark := ident.ID + "-" + ident.Created
	live, liveErr := bossclear.ManagerLive(c)
	got, err := c.Run("display-message", "-p", "-t", ident.ID, "#{session_id}-#{session_created}")
	if err != nil {
		return errors.Join(liveErr, err)
	}
	if strings.TrimSpace(got) != mark {
		return errors.Join(liveErr, fmt.Errorf("session %s identity changed (%q != %q): not marked", ident.ID, strings.TrimSpace(got), mark))
	}
	opt, val := control.OptChannelBoss, mark
	if live {
		opt, val = herd.OptStartedBy, herd.Manager
	}
	_, err = c.Run("set-option", "-t", ident.ID, opt, val)
	return errors.Join(liveErr, err)
}

// startChannelBoss runs dev boss <project> --background --channel as no session's: outside tmux, so it is nobody's
// boss; only a boss it makes is marked (markChannelBoss), never one the user opened meanwhile.
func startChannelBoss(ctx context.Context, project string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, bossStartTimeout+30*time.Second)
	defer cancel()
	run := exec.CommandContext(ctx, exe, "boss", project, "--background", "--channel", "--no-serve", "--timeout", bossStartTimeout.String())
	run.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=")
	})
	var out bytes.Buffer
	run.Stdout, run.Stderr = &out, &out
	if err := run.Run(); err != nil {
		return fmt.Errorf("dev boss %s --background: %w: %s", project, err, strings.TrimSpace(out.String()))
	}
	return nil
}

// claudeQuotaLow is weekLow of Claude.
func claudeQuotaLow(ctx context.Context) bool { return weekLow(ctx, agent.Claude, "") }

// weekLow reports the agent's limit for model out, or its weekly one under channelQuotaFloor; an unknown figure doesn't
// hold delivery back.
func weekLow(ctx context.Context, kind, model string) bool {
	r, err := limitsReader()
	if err != nil {
		return false
	}
	r.Allowed, r.Windows = []string{kind}, true
	snap, _ := selector.ReadQuota(ctx, r)
	if snap == nil {
		return false
	}
	for _, p := range snap.Limits(r.MinRemainingPct, time.Now()) {
		if p.Pool == selector.Pool(kind, model) {
			return p.Out || p.Week.RemainingPct != nil && *p.Week.RemainingPct < channelQuotaFloor
		}
	}
	return false
}

// channelWarner prints a channel's warning to log and shows it with terminal-notifier when installed.
func channelWarner(log io.Writer) func(project, channel, text string) {
	return func(project, channel, text string) {
		fmt.Fprintf(log, "⚠ dev channels: %s/%s: %s\n", project, channel, text)
		bin, err := notify.Notifier()
		if err != nil {
			return
		}
		n := exec.Command(bin, "-title", "dev channels", "-subtitle", project+"/"+channel, "-message", text, "-group", "dev-channels-"+project+"-"+channel)
		n.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := n.Start(); err != nil {
			fmt.Fprintf(log, "⚠ dev channels: notification: %v\n", err)
			return
		}
		_ = n.Process.Release()
	}
}

func newChannelsInstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Write the launchd agent that runs dev channels poll every minute (user only)",
		Long: `Write ~/Library/LaunchAgents/` + channels.LaunchLabel + `.plist, which runs dev channels poll at login and every
` + strconv.Itoa(channels.LaunchInterval) + ` seconds, and print the launchctl line that loads it; it never runs launchctl. Only approved
channels are checked. Refused inside an agent session.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return channelsLaunchAgent(cmd.OutOrStdout(), true)
		},
	}
}

func newChannelsUninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the dev channels launchd agent (user only)",
		Long:  `Remove ~/Library/LaunchAgents/` + channels.LaunchLabel + `.plist and print the launchctl line that stops it. Refused inside an agent session.`,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return channelsLaunchAgent(cmd.OutOrStdout(), false)
		},
	}
}

// channelsLaunchAgent writes (install) or removes the channels launchd agent and prints the launchctl line that
// loads or stops it.
func channelsLaunchAgent(out io.Writer, install bool) error {
	if agent.InAgent() {
		return errors.New("refused in an agent's session: only the user installs or removes the channels agent")
	}
	if runtime.GOOS != "darwin" {
		return errors.New("dev channels install and uninstall write a launchd agent: macOS only")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	domain := "gui/" + strconv.Itoa(os.Getuid())
	if !install {
		path, err := channels.UninstallLaunchAgent(home)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "removed %s\nstop the running one: launchctl bootout %s/%s\n", path, domain, channels.LaunchLabel)
		return err
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	state, err := config.StateDir()
	if err != nil {
		return err
	}
	return installChannelsAgent(out, home, domain, channels.LaunchAgent{Bin: bin, Log: filepath.Join(state, "channels", "poll.log"), Env: launchEnv(os.Getenv)})
}

// installChannelsAgent writes a's plist under home and prints how to load it in domain.
func installChannelsAgent(out io.Writer, home, domain string, a channels.LaunchAgent) error {
	path, err := channels.InstallLaunchAgent(home, a)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "wrote %s: %s channels poll runs every %ds (log: %s)\nstart it now: launchctl bootout %s/%s 2>/dev/null; sleep 1; launchctl bootstrap %s %q\n",
		path, a.Bin, channels.LaunchInterval, a.Log, domain, channels.LaunchLabel, domain, path)
	return err
}
