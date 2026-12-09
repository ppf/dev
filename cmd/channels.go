package cmd

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/channels"
	"github.com/ppf/dev/internal/config"
)

const channelsLimitHelp = `Limit: everything runs under one user account. This stops mistakes and accidental edits,
not a program that modifies the approvals file or strips its agent markers on purpose.`

func newChannelsCmd() *cobra.Command {
	var project string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "channels",
		Short: "List, inspect, approve (enable), and withdraw (disable) project channels",
		Long: `List project communication channels from ~/.config/dev/projects.toml with each channel's
type, approval state (waiting, active, changed, withdrawn, invalid), check interval, last check,
result, and active warning. Every channel starts off (waiting). Agents may read channel status;
only the user may approve (enable) or withdraw (disable) a channel.

` + channelsLimitHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("project") && strings.TrimSpace(project) == "" {
				return errors.New("--project cannot be empty")
			}
			projects, _, err := loadProjects(cmd)
			if err != nil {
				return err
			}
			if project != "" {
				if _, ok := config.Find(projects, project); !ok {
					return fmt.Errorf("project %q not found", project)
				}
			}
			store, err := channels.DefaultStore(reservedNames(cmd))
			if err != nil {
				return err
			}
			entries, err := store.LoadFromProjects(projects)
			if err != nil {
				return err
			}
			if project != "" {
				var filtered []channels.Entry
				for _, e := range entries {
					if e.Project == project {
						filtered = append(filtered, e)
					}
				}
				entries = filtered
			}
			channels.SortEntries(entries)

			stateStore, err := channels.DefaultStateStore()
			if err != nil {
				return err
			}
			sf, err := stateStore.Load()
			if err != nil {
				return err
			}

			now := time.Now()
			if asJSON {
				type listItem struct {
					Project         string         `json:"project"`
					Channel         string         `json:"channel"`
					Type            string         `json:"type"`
					State           channels.State `json:"state"`
					Reason          string         `json:"reason,omitempty"`
					CheckMinutes    int            `json:"check_minutes"`
					Drafts          string         `json:"drafts,omitempty"`
					Account         string         `json:"account,omitempty"`
					Check           string         `json:"check,omitempty"`
					Never           string         `json:"never,omitempty"`
					ApprovedAt      *time.Time     `json:"approved_at,omitempty"`
					WithdrawnAt     *time.Time     `json:"withdrawn_at,omitempty"`
					LastCheckedAt   *time.Time     `json:"last_checked_at,omitempty"`
					LastDeliveredAt *time.Time     `json:"last_delivered_at,omitempty"`
					LastStatus      string         `json:"last_status,omitempty"`
					LastError       string         `json:"last_error,omitempty"`
					WarnedStatus    string         `json:"warned_status,omitempty"`
					Warning         string         `json:"warning,omitempty"`
					DailyCount      int            `json:"daily_count"`
					DailyLimit      int            `json:"daily_limit"`
					QueuedCount     int            `json:"queued_count"`
				}
				items := make([]listItem, 0, len(entries))
				for _, e := range entries {
					cs := sf.Get(e.Project, e.Channel.Name)
					item := listItem{
						Project:      e.Project,
						Channel:      e.Channel.Name,
						Type:         e.Channel.Type,
						State:        e.State,
						Reason:       e.Reason,
						CheckMinutes: e.CheckMinutes,
						Drafts:       e.Drafts,
						Account:      e.Channel.Account,
						Check:        e.Channel.Check,
						Never:        e.Channel.Never,
						ApprovedAt:   e.ApprovedAt,
						WithdrawnAt:  e.WithdrawnAt,
						DailyLimit:   channels.DailyLimit,
					}
					if cs != nil {
						item.LastCheckedAt = cs.LastCheckedAt
						item.LastDeliveredAt = cs.LastDeliveredAt
						item.LastStatus = cs.LastStatus
						item.LastError = cs.LastError
						item.WarnedStatus = cs.WarnedStatus
						item.Warning = channelWarningText(cs, now)
						item.DailyCount = cs.DailyUsed(now)
						item.QueuedCount = len(cs.QueuedIDs)
					}
					items = append(items, item)
				}
				return writeJSON(cmd.OutOrStdout(), items)
			}

			out := cmd.OutOrStdout()
			if len(entries) == 0 {
				fmt.Fprintln(out, "No channels configured.")
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "PROJECT\tCHANNEL\tTYPE\tSTATE\tEVERY\tLAST CHECK\tRESULT\tWARNING")
			for _, e := range entries {
				cs := sf.Get(e.Project, e.Channel.Name)
				lastCheck := "-"
				result := "-"
				warning := "-"
				if cs != nil {
					if cs.LastCheckedAt != nil {
						lastCheck = cs.LastCheckedAt.Local().Format("2006-01-02 15:04")
					}
					if cs.LastStatus != "" {
						result = sanitizeTerminal(cs.LastStatus)
					}
					if w := channelWarningText(cs, now); w != "" {
						warning = sanitizeTerminal(w)
					}
				}
				stateCol := string(e.State)
				if e.State == channels.StateInvalid && e.Reason != "" {
					stateCol += " (" + sanitizeTerminal(e.Reason) + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%dm\t%s\t%s\t%s\n",
					sanitizeTerminal(e.Project),
					sanitizeTerminal(e.Channel.Name),
					sanitizeTerminal(e.Channel.Type),
					stateCol,
					e.CheckMinutes,
					lastCheck,
					result,
					warning,
				)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "show channels for this project only")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.AddCommand(
		newChannelsShowCmd(),
		newChannelsApproveCmd(),
		newChannelsWithdrawCmd(),
		newChannelsRecoverCmd(),
		newChannelsPollCmd(),
		newChannelsInstallCmd(),
		newChannelsUninstallCmd(),
	)
	return cmd
}

func channelWarningText(cs *channels.ChannelState, now time.Time) string {
	if cs == nil {
		return ""
	}
	var parts []string
	if cs.WarnedStatus != "" {
		parts = append(parts, cs.WarnedStatus)
	}
	if !cs.CanDeliverToday(now) {
		parts = append(parts, fmt.Sprintf("daily limit (%d/%d)", cs.DailyUsed(now), channels.DailyLimit))
	}
	return strings.Join(parts, "; ")
}

func loadChannelStore(cmd *cobra.Command) (*channels.Store, error) {
	store, err := channels.DefaultStore(reservedNames(cmd))
	if err != nil {
		return nil, err
	}
	return store, nil
}

func wrapConfigNotFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w (create it with: dev import-projects)", err)
	}
	return err
}

func newChannelsShowCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <project> <channel>",
		Short: "Show a channel's configuration, state, runtime status, and diff when changed",
		Long: `Show the full structured configuration, computed approval state, and runtime poll status
of <project>/<channel>. For a changed channel, also shows the diff from the last approved snapshot.
Agents may run this command.

` + channelsLimitHelp,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			project, chName := args[0], args[1]
			store, err := loadChannelStore(cmd)
			if err != nil {
				return err
			}
			e, err := store.Find(project, chName)
			if err != nil {
				return wrapConfigNotFound(err)
			}
			stateStore, err := channels.DefaultStateStore()
			if err != nil {
				return err
			}
			sf, err := stateStore.Load()
			if err != nil {
				return err
			}
			cs := sf.Get(e.Project, e.Channel.Name)
			now := time.Now()
			diff := ""
			if e.State == channels.StateChanged {
				diff = channels.DiffSnapshots(e.ApprovedSnapshot, e.Snapshot)
			}
			if asJSON {
				type showItem struct {
					channels.Entry
					LastCheckedAt   *time.Time `json:"last_checked_at,omitempty"`
					LastDeliveredAt *time.Time `json:"last_delivered_at,omitempty"`
					LastStatus      string     `json:"last_status,omitempty"`
					LastError       string     `json:"last_error,omitempty"`
					WarnedStatus    string     `json:"warned_status,omitempty"`
					Warning         string     `json:"warning,omitempty"`
					DailyCount      int        `json:"daily_count"`
					DailyLimit      int        `json:"daily_limit"`
					QueuedCount     int        `json:"queued_count"`
					Diff            string     `json:"diff,omitempty"`
				}
				item := showItem{
					Entry:      e,
					DailyLimit: channels.DailyLimit,
					Diff:       diff,
				}
				if cs != nil {
					item.LastCheckedAt = cs.LastCheckedAt
					item.LastDeliveredAt = cs.LastDeliveredAt
					item.LastStatus = cs.LastStatus
					item.LastError = cs.LastError
					item.WarnedStatus = cs.WarnedStatus
					item.Warning = channelWarningText(cs, now)
					item.DailyCount = cs.DailyUsed(now)
					item.QueuedCount = len(cs.QueuedIDs)
				}
				return writeJSON(cmd.OutOrStdout(), item)
			}
			printChannelDetail(cmd.OutOrStdout(), e, cs, now)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func printChannelDetail(out io.Writer, e channels.Entry, cs *channels.ChannelState, now time.Time) {
	fmt.Fprintf(out, "Channel %s/%s [%s]\n", sanitizeTerminal(e.Project), sanitizeTerminal(e.Channel.Name), sanitizeTerminal(e.Channel.Type))
	if e.State == channels.StateInvalid && e.Reason != "" {
		fmt.Fprintf(out, "State: %s (%s)\n", e.State, sanitizeTerminal(e.Reason))
	} else {
		fmt.Fprintf(out, "State: %s\n", e.State)
	}
	fmt.Fprintf(out, "Check every: %dm\n", e.CheckMinutes)
	if e.Drafts != "" {
		fmt.Fprintf(out, "Drafts: %s\n", sanitizeTerminal(e.Drafts))
	}
	if e.ApprovedAt != nil {
		fmt.Fprintf(out, "Approved: %s (via %s)\n", e.ApprovedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(e.ApprovedVia))
	}
	if e.WithdrawnAt != nil {
		fmt.Fprintf(out, "Withdrawn: %s (via %s)\n", e.WithdrawnAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(e.WithdrawnVia))
	}
	if cs != nil {
		if cs.LastCheckedAt != nil {
			fmt.Fprintf(out, "Last check: %s (%s)\n", cs.LastCheckedAt.Local().Format("2006-01-02 15:04"), sanitizeTerminal(cmp.Or(cs.LastStatus, "-")))
		}
		if cs.LastError != "" {
			fmt.Fprintf(out, "Last error: %s\n", sanitizeTerminal(cs.LastError))
		}
		if w := channelWarningText(cs, now); w != "" {
			fmt.Fprintf(out, "Warning: %s\n", sanitizeTerminal(w))
		}
		fmt.Fprintf(out, "Daily deliveries: %d/%d (queued: %d)\n", cs.DailyUsed(now), channels.DailyLimit, len(cs.QueuedIDs))
	}

	fmt.Fprintln(out)
	printChannelScope(out, e.Channel)

	if e.State == channels.StateChanged && e.ApprovedSnapshot != "" {
		fmt.Fprintln(out, "\n--- Diff from approved configuration ---")
		fmt.Fprint(out, sanitizeTerminal(channels.DiffSnapshots(e.ApprovedSnapshot, e.Snapshot)))
	}
}

func printChannelScope(out io.Writer, ch config.Channel) {
	if ch.Account != "" {
		fmt.Fprintf(out, "Account: %s\n", sanitizeTerminal(ch.Account))
	}
	if ch.KeychainItem != "" {
		fmt.Fprintf(out, "Keychain item: %s\n", sanitizeTerminal(ch.KeychainItem))
	}
	if sources := ch.EffectiveSources(); len(sources) > 0 {
		label := "Sources"
		if len(ch.Sources) == 0 {
			label = "Sources (default)"
		}
		fmt.Fprintf(out, "%s: %s\n", label, sanitizeTerminal(strings.Join(sources, ", ")))
	}
	if len(ch.SenderDomains) > 0 {
		fmt.Fprintf(out, "Sender domains: %s\n", sanitizeTerminal(strings.Join(ch.SenderDomains, ", ")))
	}
	if len(ch.Senders) > 0 {
		fmt.Fprintf(out, "Senders: %s\n", sanitizeTerminal(strings.Join(ch.Senders, ", ")))
	}
	if len(ch.NeverAccounts) > 0 {
		fmt.Fprintf(out, "Never accounts: %s\n", sanitizeTerminal(strings.Join(ch.NeverAccounts, ", ")))
	}
	if len(ch.NeverDomains) > 0 {
		fmt.Fprintf(out, "Never domains: %s\n", sanitizeTerminal(strings.Join(ch.NeverDomains, ", ")))
	}
	if len(ch.NeverSenders) > 0 {
		fmt.Fprintf(out, "Never senders: %s\n", sanitizeTerminal(strings.Join(ch.NeverSenders, ", ")))
	}
	if len(ch.Options) > 0 {
		keys := slices.Sorted(maps.Keys(ch.Options))
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, ch.Options[k]))
		}
		fmt.Fprintf(out, "Options: %s\n", sanitizeTerminal(strings.Join(parts, ", ")))
	}
	if ch.Check != "" {
		fmt.Fprintf(out, "Check: %s\n", sanitizeTerminal(ch.Check))
	}
	if ch.Never != "" {
		fmt.Fprintf(out, "Never: %s\n", sanitizeTerminal(ch.Never))
	}
}

func newChannelsApproveCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "approve <project> <channel>",
		Aliases: []string{"enable"},
		Short:   "Review and approve (enable) a project channel (user only, requires terminal)",
		Long: `Show the exact configuration of <project>/<channel> (or the diff from its previously
approved snapshot) and ask for a typed "yes" on an interactive terminal. Approves the exact
configuration shown: if projects.toml changes before confirmation completes, approval is refused.
Refused inside an agent session and without a terminal.

` + channelsLimitHelp,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user approves a channel (in a terminal)")
			}
			if !hasTerminal() {
				return errors.New("refused without a terminal: approving a channel requires your typed yes on a terminal")
			}
			project, chName := args[0], args[1]
			store, err := loadChannelStore(cmd)
			if err != nil {
				return err
			}
			e, err := store.Find(project, chName)
			if err != nil {
				return wrapConfigNotFound(err)
			}
			if e.State == channels.StateInvalid {
				return fmt.Errorf("channel %s/%s is invalid: %s", e.Project, e.Channel.Name, e.Reason)
			}
			out := cmd.OutOrStdout()
			if e.State == channels.StateActive {
				fmt.Fprintf(out, "Channel %s/%s is already active.\n", sanitizeTerminal(e.Project), sanitizeTerminal(e.Channel.Name))
				return nil
			}

			fmt.Fprintf(out, "Channel %s/%s [%s] (every %dm)\n\n",
				sanitizeTerminal(e.Project), sanitizeTerminal(e.Channel.Name), sanitizeTerminal(e.Channel.Type), e.CheckMinutes)
			printChannelScope(out, e.Channel)
			if e.ApprovedSnapshot != "" && e.ApprovedSnapshot != e.Snapshot {
				fmt.Fprintln(out, "\nChanges from last approved configuration:")
				fmt.Fprint(out, sanitizeTerminal(channels.DiffSnapshots(e.ApprovedSnapshot, e.Snapshot)))
			}
			fmt.Fprintf(out, "\nType \"yes\" to approve channel %s/%s: ", sanitizeTerminal(e.Project), sanitizeTerminal(e.Channel.Name))

			line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if strings.ToLower(strings.TrimSpace(line)) != "yes" {
				return fmt.Errorf("not approved: channel %s/%s stays %s", e.Project, e.Channel.Name, e.State)
			}

			if _, err := store.Approve(e.Project, e.Channel.Name, e.SHA256, "cli"); err != nil {
				return err
			}
			fmt.Fprintf(out, "Approved channel %s/%s.\n", sanitizeTerminal(e.Project), sanitizeTerminal(e.Channel.Name))
			return nil
		},
	}
}

func newChannelsWithdrawCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "withdraw <project> <channel>",
		Aliases: []string{"disable"},
		Short:   "Withdraw approval (disable) for a project channel (user only)",
		Long: `Withdraw the user's approval for <project>/<channel> without prompting. A withdrawn
channel stays inactive until approved again. Refused inside an agent session.

` + channelsLimitHelp,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user withdraws a channel")
			}
			project, chName := args[0], args[1]
			store, err := loadChannelStore(cmd)
			if err != nil {
				return err
			}
			// Withdraw operates directly on approvals.jsonl under lock so a broken projects.toml
			// can never block revoking an active approval.
			if _, err := store.Withdraw(project, chName, "", "cli"); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Withdrew approval for channel %s/%s.\n", sanitizeTerminal(project), sanitizeTerminal(chName))
			return nil
		},
	}
}

func newChannelsRecoverCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "recover",
		Short: "Recover an interrupted, pre-head, or damaged approvals log (user only)",
		Long: `Repair an inconsistent channel approvals log without ever reactivating a withdrawn channel
or activating an uncommitted approval:
  - Interrupted withdrawal: seals the committed head marker so the withdrawal is preserved.
  - Interrupted approval or pre-head log: appends compensating withdrawals for any unverified
    approvals and seals the committed head marker.
  - Truncated or corrupt log: archives the damaged file(s) so all channels return to waiting.

Refused inside an agent session.

` + channelsLimitHelp,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if agent.InAgent() {
				return errors.New("refused in an agent's session: only the user recovers the channel approvals log")
			}
			store, err := loadChannelStore(cmd)
			if err != nil {
				return err
			}
			res, err := store.Recover("cli-recover")
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			switch res.Action {
			case channels.RecoverNone:
				fmt.Fprintln(out, "Channel approvals log is already consistent.")
			case channels.RecoverSealedWithdrawals:
				fmt.Fprintln(out, "Recovered channel approvals log: sealed committed head (withdrawals preserved).")
			case channels.RecoverWithdrewPending:
				fmt.Fprintf(out, "Recovered channel approvals log: withdrew %d unverified approval(s) and sealed committed head.\n", res.Withdrawn)
			case channels.RecoverArchivedDamaged:
				fmt.Fprintf(out, "Recovered channel approvals log: archived %d damaged file(s); all channels are now waiting.\n", len(res.Archived))
			}
			return nil
		},
	}
}
