package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/channels"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/routines"
	"github.com/ppf/dev/internal/selector"
)

func newRoutinesCmd() *cobra.Command {
	root := &cobra.Command{Use: "routines", Short: "Review scheduled task definitions (no execution)",
		Long: "Review scheduled task definitions without running them.\n\n" + channelsLimitHelp}
	root.AddCommand(
		&cobra.Command{Use: "list", Short: "List routines, channels and dev LaunchAgents", Args: cobra.NoArgs, RunE: listRoutines},
		&cobra.Command{Use: "show <id>", Short: "Show the definition and approval state", Args: cobra.ExactArgs(1), RunE: reviewRoutine},
		&cobra.Command{Use: "approve <id>", Short: "Approve the displayed definition in a terminal",
			Long: "Review the definition and type \"yes\" in a plain terminal outside an agent session.\n\n" + channelsLimitHelp,
			Args: cobra.ExactArgs(1), RunE: reviewRoutine},
		&cobra.Command{Use: "withdraw <id>", Short: "Withdraw a routine approval",
			Long: "Withdraw approval outside an agent session, even if the definition is gone.\n\n" + channelsLimitHelp,
			Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
				store, err := routines.DefaultStore()
				if err != nil {
					return err
				}
				if err := store.Withdraw(args[0]); err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Withdrew approval for routine %s.\n", args[0])
				return err
			}},
	)
	return root
}

func checkRoutineAccess(cmd *cobra.Command, d routines.Definition) error {
	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	var project config.Project
	if d.Project != "" {
		projects, err := config.Load(path, reservedNames(cmd))
		if err != nil {
			return err
		}
		var ok bool
		project, ok = config.Find(projects, d.Project)
		if !ok {
			return fmt.Errorf("unknown project %q in %s", d.Project, path)
		}
		allowed, err := selector.Allowed(project.Agents)
		if err != nil {
			return err
		}
		if !slices.Contains(allowed, d.Agent) {
			return fmt.Errorf("project %s doesn't allow %s in %s", d.Project, d.Agent, path)
		}
	}
	cfg, err := config.Selector(path)
	if err != nil {
		return err
	}
	_, models, err := tableAndModels(cmd, path, cfg, project)
	if err != nil {
		return err
	}
	return selector.CheckModelAllowed(models, d.Agent, d.Model, path)
}

func reviewRoutine(cmd *cobra.Command, args []string) error {
	approve := cmd.Name() == "approve"
	if approve && (agent.InAgent() || !hasTerminal()) {
		return errors.New("approve a routine in a plain terminal outside an agent session")
	}
	store, err := routines.DefaultStore()
	if err != nil {
		return err
	}
	e, err := store.Find(args[0])
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	width := routineWidth(out)
	// Allow up to four cells for one grapheme and leave the last column free.
	if width < len(routinePrefix)+5 {
		return errors.New("terminal too narrow to display a routine safely")
	}
	var header strings.Builder
	fmt.Fprintf(&header, "Routine    %s [%s]\nSchedule   %s (local, Mac's time zone at run time)\nTarget     %s\n", e.ID, e.State, e.Schedule, e.Target)
	if e.Project != "" {
		fmt.Fprintf(&header, "Project    %s\n", e.Project)
	}
	effort := e.Effort
	if effort == "" {
		effort = "unspecified"
	}
	fmt.Fprintf(&header, "Agent      %s\nModel      %s\nEffort     %s\nCost cap   USD %d.%02d per run", e.Agent, e.Model, effort, e.CostCapUSDCents/100, e.CostCapUSDCents%100)
	for line := range strings.SplitSeq(header.String(), "\n") {
		if _, err := fmt.Fprintln(out, routineField(line, width)); err != nil {
			return err
		}
	}
	task, done := routineRows(e.Task, width), routineRows(e.Done, width)
	if _, err := fmt.Fprintf(out, "\nTask\n%s\n\nDone when\n%s\n\n%s\n",
		task, done, ansi.Hardwrap("SHA256  "+e.SHA256(), width-1, true)); err != nil {
		return err
	}
	if !approve {
		return nil
	}
	if e.Usable() {
		_, err := fmt.Fprintln(out, "This routine is already approved.")
		return err
	}
	if err := checkRoutineAccess(cmd, e.Definition); err != nil {
		return err
	}
	counts := fmt.Sprintf("Task rows: %d. Done rows: %d.", strings.Count(task, "\n")+1, strings.Count(done, "\n")+1)
	if e.Approved != nil && *e.Approved != e.Definition {
		diff := channels.DiffSnapshots(e.Approved.Snapshot(), e.Snapshot())
		rows := routineRows(strings.TrimSuffix(sanitizeTerminal(diff), "\n"), width)
		counts += fmt.Sprintf(" Diff rows: %d.", strings.Count(rows, "\n")+1)
		if _, err := fmt.Fprintln(out, "\nChanges from last approved definition:\n"+rows); err != nil {
			return err
		}
	} else if e.State == "changed" {
		if _, err := fmt.Fprintln(out, "The previous approval stored only a hash. No comparison is available."); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprint(out, ansi.Hardwrap(counts+"\nType \"yes\" to approve this routine: ", width-1, true)); err != nil {
		return err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != "yes" {
		return errors.New("routine not approved")
	}
	// Project permissions may have changed while the prompt was open.
	if err := checkRoutineAccess(cmd, e.Definition); err != nil {
		return err
	}
	if err := store.Approve(e); err != nil {
		return err
	}
	result := fmt.Sprintf("Approved routine %s.", e.ID)
	_, err = fmt.Fprintln(out, routineField(result, width))
	return err
}

func routineWidth(out io.Writer) int {
	if f, ok := out.(interface{ Fd() uintptr }); ok {
		if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
			return width
		}
	}
	return 80
}

const routinePrefix = "  | "

func routineField(line string, width int) string {
	if ansi.StringWidth(line) < width {
		return line
	}
	return routineRows(line, width)
}

func routineRows(s string, width int) string {
	// Reserve the last cell so the terminal cannot wrap before the explicit newline.
	s = strings.ReplaceAll(s, "\t", "        ")
	wrapped := ansi.Hardwrap(s, width-len(routinePrefix)-1, true)
	return routinePrefix + strings.ReplaceAll(wrapped, "\n", "\n"+routinePrefix)
}

func listRoutines(cmd *cobra.Command, _ []string) error {
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Routines (definitions only)")
	routinesErr := listDefinitions(out)
	fmt.Fprintln(out, "\nChannels")
	channelsErr := listRoutineChannels(cmd, out)
	fmt.Fprintln(out, "\nLaunchAgents (filenames only)")
	return errors.Join(routinesErr, channelsErr, listLaunchAgentNames(out))
}

func listDefinitions(out io.Writer) error {
	store, err := routines.DefaultStore()
	if err != nil {
		return err
	}
	entries, err := store.List()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		_, err := fmt.Fprintf(out, "No routines configured in %s.\n", store.ConfigPath)
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.ID, e.Schedule, e.Target, e.State)
	}
	return tw.Flush()
}

func listRoutineChannels(cmd *cobra.Command, out io.Writer) error {
	channels, err := loadChannelStore(cmd)
	if err != nil {
		return err
	}
	jobs, err := channels.Load()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, job := range jobs {
		fmt.Fprintf(tw, "%s/%s\tevery %dm\t%s\n", sanitizeTerminal(job.Project), sanitizeTerminal(job.Channel.Name), job.CheckMinutes, job.State)
	}
	return tw.Flush()
}

func listLaunchAgentNames(out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	files, err := os.ReadDir(filepath.Join(home, "Library", "LaunchAgents"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, file := range files {
		name := file.Name()
		if file.IsDir() || !strings.HasSuffix(name, ".plist") {
			continue
		}
		if strings.HasPrefix(name, "dev.") || strings.Contains(name, ".dev-") {
			fmt.Fprintln(out, sanitizeTerminal(name))
		}
	}
	return nil
}
