package cmd

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/wait"
)

func newLimitsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "limits",
		Short: "Show usage limits and known reset times for Claude, Codex, Antigravity and OpenCode",
		Long: `Show what is left of each usage limit, one line per pool, and when it resets: Claude, Codex, Antigravity's two
(Gemini; Claude and GPT), and OpenCode's (the Google AI Ultra plan's monthly allowance for other apps, which Google
gives no meter for yet: dev counts it out until the reported reset or, without one, for an hour after a limit hit). It asks no model and spends no tokens. Each figure has its source and age;
"low" is below min_remaining_pct. Codex's and agy's are those dev agent pick picks by. Claude's come from its status line
(dev statusline), so they are as old as the last change a session of this account saw, and picks don't go by them, only
by a Claude limit hit in the last 15 minutes.
Codex and agy are asked when their last figures are over 5 minutes old or a session hit a limit since (Codex also when
they are low); a limit hit counts itself when they don't answer. A window no source gave is unknown, one
whose reset passed says when, and one Claude Code leaves out while it gives the other is "not reported by Claude now" (a
figure it gave before stays until its reset). One agy has disabled has no figure either.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := limitsReader()
			if err != nil {
				return err
			}
			r.Windows = true
			// Each pool's Error says what failed; the error itself may hold account data
			snap, _ := selector.ReadQuota(cmd.Context(), r)
			now := time.Now()
			limits := snap.Limits(r.MinRemainingPct, now)
			if asJSON {
				return printJSON(cmd.OutOrStdout(), limits)
			}
			return printLimits(cmd.OutOrStdout(), limits, now)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print a JSON array, one object per pool")
	return cmd
}

func limitsReader() (selector.QuotaReader, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return selector.QuotaReader{}, err
	}
	cfg, err := config.Selector(path)
	if err != nil {
		return selector.QuotaReader{}, err
	}
	dir, err := config.StateDir()
	if err != nil {
		return selector.QuotaReader{}, err
	}
	return selector.QuotaReader{StateDir: dir, MinRemainingPct: cfg.QuotaThreshold()}, nil
}

func printLimits(out io.Writer, limits []selector.PoolLimits, now time.Time) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, p := range limits {
		fmt.Fprintf(w, "%s\t5h %s\tweek %s\t%s\n", p.Name, limitText(p.FiveHour, now), limitText(p.Week, now), limitNotes(p, now))
	}
	return w.Flush()
}

func limitText(l selector.Limit, now time.Time) string {
	switch l.State {
	case selector.LimitUnknown:
		return "unknown"
	case selector.LimitNotReported:
		return "not reported by Claude now"
	case selector.LimitDisabled:
		return "no figure, disabled by agy"
	case selector.LimitReset:
		return "reset at " + wait.Clock(*l.ResetAt, now) + ", no figure since"
	}
	// Rounded down: neither "0%" with some left nor the threshold itself on a low one
	text := fmt.Sprintf("%.0f%% left", math.Floor(*l.RemainingPct))
	if *l.RemainingPct > 0 && *l.RemainingPct < 1 {
		text = "<1% left"
	}
	if l.State != selector.LimitOK {
		text += " (" + l.State + ")"
	}
	if l.ResetAt != nil {
		text += ", resets " + wait.Clock(*l.ResetAt, now)
	}
	return text
}

// limitNotes is where p's figures come from and how old they are, and what else counts.
func limitNotes(p selector.PoolLimits, now time.Time) string {
	from := func(source string, at time.Time) string {
		age := now.Sub(at)
		if age < time.Minute {
			return limitSource(source) + " just now"
		}
		return fmt.Sprintf("%s %s ago", limitSource(source), sidebar.AgeSpan(age))
	}
	var five, week string
	if l := p.FiveHour; l.At != nil {
		five = from(l.Source, *l.At)
	}
	if l := p.Week; l.At != nil {
		week = from(l.Source, *l.At)
	}
	var notes []string
	switch {
	case five != "" && week != "" && five != week:
		notes = append(notes, "5h: "+five, "week: "+week)
	case five != "" || week != "":
		notes = append(notes, cmp.Or(five, week))
	}
	// Else the window at 0% says it
	if p.Out && p.FiveHour.State != selector.LimitOut && p.Week.State != selector.LimitOut {
		out := "out, reset unknown"
		if p.OutUntil != nil {
			out = "out until " + wait.Clock(*p.OutUntil, now)
		}
		if !p.OutAt.IsZero() {
			out += " (" + from(p.OutSource, p.OutAt) + ")"
		}
		notes = append(notes, out)
	}
	if p.Error != "" {
		notes = append(notes, "⚠ "+p.Error)
	}
	return strings.Join(notes, "; ")
}

func limitSource(s string) string {
	switch s {
	case selector.SourceStatusline:
		return "status line"
	case selector.SourceCodex:
		return "codex"
	case selector.SourceCodexFile:
		return "codex session file"
	case selector.SourceAgy:
		return "agy usage"
	case selector.SourceLimitHit:
		return "limit hit"
	}
	return s
}
