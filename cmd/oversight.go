package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/oversight"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/todo"
)

const (
	oversightDays    = 7
	oversightTimeout = 15 * time.Minute
)

func newOversightCmd() *cobra.Command {
	var restricted []string
	var deny, out string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "oversight <project> --restricted <project>,… [--deny <file>] [--out <file.md>]",
		Short: "Run one read-only oversight round (decision auditor, rule guard, cleaner) and print one merged report",
		Long: `Run one oversight round of a project: dev cuts its own state to three roles' input (decisions, rules, open list), asks one
Claude model per role, which has no tools, and merges the findings into one report in Polish: card proposals, A/B choices
between rules and remarks on open items. Findings the open list already covers, without a quote dev finds in the source, or
hit by the privacy filter are dropped and counted. Nothing is filed, closed or changed.

Text that names a --restricted project or looks like a secret reaches neither a model nor the report. What matches a line of
--deny (regular expressions, in any case) is masked in the input, and a finding that still holds it is dropped. The model comes from the dev agent pick table (kind notes, Claude only, Sonnet at
most); with Claude's pool below the floor the round doesn't start. A failed role fails the round: no partial report.
--out takes a new .md file under dev's design folder (~/.local/state/dev/design); without it the report is printed.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOversight(cmd, args[0], restricted, deny, out, dryRun)
		},
	}
	cmd.Flags().StringSliceVar(&restricted, "restricted", nil, "projects whose data no role may see (required)")
	cmd.Flags().StringVar(&deny, "deny", "", "file of regular expressions, one per line, of text to keep out (names)")
	cmd.Flags().StringVar(&out, "out", "", "write the report to this new .md file under dev's design folder")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the input sizes and the model pick; ask no model")
	_ = cmd.MarkFlagRequired("restricted")
	return cmd
}

func runOversight(cmd *cobra.Command, project string, restricted []string, denyFile, out string, dryRun bool) (err error) {
	var deny []string
	if denyFile != "" {
		data, err := os.ReadFile(denyFile)
		if err != nil {
			return err
		}
		deny = strings.Split(string(data), "\n")
	}
	filter, err := oversight.NewFilter(restricted, deny)
	if err != nil {
		return err
	}
	sel, err := loadSelectorContext(cmd, project, true)
	if err != nil {
		return err
	}
	if filter.Restricted(project) {
		return fmt.Errorf("%s is restricted: no oversight round", project)
	}
	list, err := oversightList(cmd.Context(), project)
	if err != nil {
		return err
	}
	tasks, open, notes, err := oversightTasks(project, sel, list, filter)
	if err != nil {
		return err
	}
	pick, pickErr := oversightPick(sel)
	if dryRun {
		w := cmd.OutOrStdout()
		for _, t := range tasks {
			fmt.Fprintln(w, t.Role)
			for _, s := range t.Sources {
				fmt.Fprintf(w, "  %-34s %7d characters\n", s.Label, len([]rune(s.Text)))
			}
		}
		for _, n := range notes {
			fmt.Fprintln(w, n)
		}
		if pickErr == nil {
			fmt.Fprintln(w, "pick: "+pick.String())
		}
		return pickErr
	}
	if pickErr != nil {
		return pickErr
	}

	report := cmd.OutOrStdout()
	if out != "" {
		state, err := config.StateDir()
		if err != nil {
			return err
		}
		f, err := oversight.CreateReport(filepath.Join(state, "design"), out)
		if err != nil {
			return err
		}
		// An incomplete round leaves no report
		defer func() {
			_ = f.Close()
			if err != nil {
				_ = os.Remove(f.Name())
			}
		}()
		report = f
	}
	claude, err := exec.LookPath(agent.Claude)
	if err != nil {
		return err
	}
	before, err := oversightState(cmd.Context(), project, sel.project)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), oversightTimeout)
	defer cancel()
	start := time.Now()
	answers, uses, err := oversight.Round(tasks, func(t oversight.Task) (oversight.Answer, oversight.Use, error) {
		return t.Run(ctx, claude, project, pick.Model, pick.Effort)
	})
	for i, u := range uses {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d tokens in, %d out, %.2f USD at API prices\n", tasks[i].Role, u.InputTokens, u.OutputTokens, u.CostUSD)
	}
	if err != nil {
		return fmt.Errorf("no report, the round is incomplete: %w", err)
	}
	took := time.Since(start)
	after, err := oversightState(cmd.Context(), project, sel.project)
	if err != nil {
		return err
	}
	var compared []string
	for n := range before {
		compared = append(compared, n)
	}
	slices.Sort(compared)
	return oversight.Write(report, oversight.RoundInfo{Project: project, At: start, Took: took, Model: pick.String(), Uses: uses,
		Notes: notes, Changed: oversight.Changed(before, after), Compared: compared}, answers, oversight.Merge(answers, open, filter))
}

// oversightPick is the round's model from dev agent pick's table: Claude only, Sonnet at most, and none below the pool floor.
func oversightPick(sel selectorContext) (selector.Option, error) {
	res, err := selector.Resolve(selector.Request{Kind: selector.Notes, Table: sel.table, Models: sel.models,
		ModelsSource: sel.projectsPath, Quota: sel.quota, MinRemainingPct: sel.minPct})
	if err != nil {
		return selector.Option{}, err
	}
	// Not the effort: a low pool lowers the pick's after it was skipped
	if i := slices.IndexFunc(res.Skipped, func(s selector.SkippedOption) bool {
		return s.Option.Agent == res.Start.Agent && s.Option.Model == res.Start.Model
	}); i >= 0 {
		return selector.Option{}, fmt.Errorf("not started, Claude's limit is too low: %s", res.Skipped[i].Reason)
	}
	if res.Start.Agent != agent.Claude || res.Start.Model != "sonnet" && res.Start.Model != "haiku" {
		return selector.Option{}, fmt.Errorf("not started: the pick is %s, a round runs on Claude Sonnet at most", res.Start)
	}
	return res.Start, nil
}

// oversightList is the project's list as dev todo --json prints it.
func oversightList(ctx context.Context, project string) (todo.List, error) {
	self, err := os.Executable()
	if err != nil {
		return todo.List{}, err
	}
	var stderr bytes.Buffer
	c := exec.CommandContext(ctx, self, "todo", "--boss", "boss-"+project, "--json")
	c.Stderr = &stderr
	data, err := c.Output()
	if err != nil {
		return todo.List{}, fmt.Errorf("reading boss-%s's list: %w: %s", project, err, strings.TrimSpace(stderr.String()))
	}
	var l todo.List
	if err := json.Unmarshal(data, &l); err != nil {
		return todo.List{}, err
	}
	if l.Stale {
		return todo.List{}, fmt.Errorf("boss-%s's list can't be read fresh", project)
	}
	return l, nil
}

// oversightTasks cuts the roles' input; notes say in Polish what it covers and what was left out.
func oversightTasks(project string, sel selectorContext, list todo.List, f oversight.Filter) (tasks []oversight.Task, open []oversight.OpenItem, notes []string, err error) {
	var rows, titles []string
	for _, it := range list.Items {
		if it.Done {
			continue
		}
		open = append(open, oversight.OpenItem{ID: it.ID, Text: it.Text})
		row, err := json.Marshal(it)
		if err != nil {
			return nil, nil, nil, err
		}
		// A restricted row is left out of both lists, also when only its details say so
		if f.Restricted(string(row)) {
			titles = append(titles, string(row))
		} else {
			titles = append(titles, fmt.Sprintf("%d: %s", it.ID, it.Text))
		}
		it.Details = oversight.Cut(it.Details, 700)
		if row, err = json.Marshal(it); err != nil {
			return nil, nil, nil, err
		}
		rows = append(rows, string(row))
	}
	note := func(what string, kept, blocked, over int) {
		notes = append(notes, fmt.Sprintf("%s: przeczytano %d, pominięto przez filtr prywatności %d, nie zmieściło się %d.", what, kept, blocked, over))
	}
	text, kept, blocked, over := f.Rows(rows, 2500, 130_000)
	note("Otwarte pozycje listy", kept, blocked, over)
	listSource := oversight.Source{Label: "lista To Do", Text: text}
	text, _, _, _ = f.Rows(titles, 200, 30_000)
	titleSource := oversight.Source{Label: "tytuły otwartych pozycji", Text: text}

	ruleSources, ruleFiles, err := oversightRules(f)
	if err != nil {
		return nil, nil, nil, err
	}
	decisions, decisionNotes, err := oversightDecisions(project, f, time.Now().AddDate(0, 0, -oversightDays))
	if err != nil {
		return nil, nil, nil, err
	}
	notes = append(notes, decisionNotes...)

	settings, err := json.Marshal(map[string]any{"project": project, "agents": sel.project.Agents, "share_memory": sel.project.ShareMemory, "selector": sel.cfg})
	if err != nil {
		return nil, nil, nil, err
	}
	guard := append(slices.Clone(ruleSources), oversight.Source{Label: "projects.toml (agents, selector)", Text: string(settings)})
	for _, name := range []string{"dev-agents", "dev-agents-manager", "panes-and-memory", "worker-rules-claude", "worker-rules-codex", "worker-rules-agy"} {
		text, err := skill.Text(name)
		if err != nil {
			return nil, nil, nil, err
		}
		text, _ = f.Lines(text)
		guard = append(guard, oversight.Source{Label: "skill " + name, Text: text})
	}
	memory, files, blocked, err := oversightMemory(project, f)
	if err != nil {
		return nil, nil, nil, err
	}
	guard = append(guard, memory...)
	notes = append(notes, fmt.Sprintf("Zasady: pliki zasad %d, skille wbudowane w dev 6, pliki pamięci %d; pominięte przez filtr prywatności pliki pamięci %d. Poza zakresem: kod Go w internal/herd i kontrakty w design/.", ruleFiles, files, blocked))

	return []oversight.Task{
		{Role: oversight.Auditor, Sources: append(append(decisions, ruleSources...), titleSource)},
		{Role: oversight.Rules, Sources: append(guard, titleSource)},
		{Role: oversight.Cleaner, Sources: []oversight.Source{listSource}},
	}, open, notes, nil
}

// oversightRules are the rules every round needs: the global ones, the manager's and the approved decision rules.
func oversightRules(f oversight.Filter) ([]oversight.Source, int, error) {
	memory, err := config.MemoryDir()
	if err != nil {
		return nil, 0, err
	}
	manager, err := config.ManagerDir()
	if err != nil {
		return nil, 0, err
	}
	paths := []string{filepath.Join(memory, "_global", "AGENTS.md"), filepath.Join(manager, "CLAUDE.md")}
	approved, err := filepath.Glob(filepath.Join(filepath.Dir(manager), "decisions", "_all", "*.md"))
	if err != nil {
		return nil, 0, err
	}
	var sources []oversight.Source
	for _, p := range append(paths, approved...) {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, 0, err
		}
		text, _ := f.Lines(string(data))
		label, err := filepath.Rel(filepath.Dir(manager), p)
		if err != nil {
			return nil, 0, err
		}
		sources = append(sources, oversight.Source{Label: label, Text: text})
	}
	return sources, len(sources), nil
}

// oversightMemory is the manager's and the project's memory files but for the indexes; a restricted file is left out
// whole.
func oversightMemory(project string, f oversight.Filter) (sources []oversight.Source, kept, blocked int, err error) {
	dir, err := config.MemoryDir()
	if err != nil {
		return nil, 0, 0, err
	}
	for _, name := range []string{"manager", project} {
		files, err := filepath.Glob(filepath.Join(dir, name, "*.md"))
		if err != nil {
			return nil, 0, 0, err
		}
		for _, p := range files {
			if filepath.Base(p) == "MEMORY.md" {
				continue
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, 0, 0, err
			}
			if f.Restricted(filepath.Base(p) + "\n" + string(data)) {
				blocked++
				continue
			}
			kept++
			sources = append(sources, oversight.Source{Label: "memory/" + name + "/" + filepath.Base(p), Text: oversight.Cut(f.Mask(string(data)), 6000)})
		}
	}
	return sources, kept, blocked, nil
}

// oversightDecisions is what the auditor judges: unrated hand-ons without a card of any age, the manager's own decisions
// and the journal's settled asks, changes and ratings since then.
func oversightDecisions(project string, f oversight.Filter, since time.Time) ([]oversight.Source, []string, error) {
	socket, err := inbox.Socket(todoTmux())
	if err != nil {
		return nil, nil, err
	}
	store, err := inbox.OpenHandoffs(socket)
	if err != nil {
		return nil, nil, err
	}
	all, err := store.List()
	if err != nil {
		return nil, nil, err
	}
	var unrated, own []string
	rated := 0
	for _, h := range all {
		if h.Boss != "boss-"+project || h.Pending {
			continue
		}
		at := time.Unix(h.At, 0).Format("2006-01-02 15:04")
		switch {
		case h.IsNoCardWork() && h.Rating != nil:
			rated++
		case h.IsNoCardWork():
			unrated = append(unrated, fmt.Sprintf("%s %s %s | user's words: %s | why: %s | stopped: %t | brief: %s",
				h.ID, at, h.Kind, oneLine(h.Go), oneLine(h.Why), h.StoppedAt != 0, oneLine(h.Brief)))
		case h.Kind == "own" && h.At >= since.Unix():
			own = append(own, at+" own | "+oneLine(h.Brief))
		}
	}
	text, kept, blocked, over := f.Rows(unrated, 1600, 50_000)
	sources := []oversight.Source{{Label: "przekazania bez karty, bez oceny", Text: text}}
	notes := []string{fmt.Sprintf("Kolejka „Do oceny”: bez oceny %d (przeczytano %d, filtr prywatności %d, nie zmieściło się %d), z oceną %d.", len(unrated), kept, blocked, over, rated)}

	text, kept, blocked, over = f.Rows(own, 500, 50_000)
	sources = append(sources, oversight.Source{Label: "decyzje własne managera", Text: text})
	notes = append(notes, fmt.Sprintf("Decyzje własne managera z %d dni: przeczytano %d, filtr prywatności %d, nie zmieściło się %d.", oversightDays, kept, blocked, over))

	events, err := oversightEvents(project, since)
	if err != nil {
		return nil, nil, err
	}
	text, kept, blocked, over = f.Rows(events, 700, 60_000)
	sources = append(sources, oversight.Source{Label: "dziennik decyzji", Text: text})
	notes = append(notes, fmt.Sprintf("Dziennik decyzji z %d dni: przeczytano %d, filtr prywatności %d, nie zmieściło się %d.", oversightDays, kept, blocked, over))
	return sources, notes, nil
}

// oversightEvents are the journal's decision events since then, newest first; a project without a journal has none.
func oversightEvents(project string, since time.Time) (_ []string, err error) {
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(state, "openbot", project, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := file.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("close the event journal: %w", cerr))
		}
	}()
	var rows []string
	sc := bufio.NewScanner(file)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var e openbot.Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("the event journal: %w", err)
		}
		if e.At.Before(since) || !slices.Contains([]string{"settle", "rating", "answer", "ask_changed"}, e.Type) {
			continue
		}
		rows = append(rows, fmt.Sprintf("%s %s item %d by %s via %s | %s", e.At.Local().Format("2006-01-02 15:04"), e.Type, e.Item, e.Actor, e.Via, e.Data))
	}
	slices.Reverse(rows)
	return rows, sc.Err()
}

// oversightState fingerprints what a round must not change. The pairing file holds session secrets: only its size and
// time are read.
func oversightState(ctx context.Context, project string, p config.Project) (oversight.State, error) {
	projects, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(projects)
	s := oversight.State{}
	for name, paths := range map[string][]string{
		"pamięć":   {filepath.Join(dir, "memory")},
		"zasady":   {filepath.Join(dir, "decisions"), filepath.Join(dir, "manager"), filepath.Join(state, "rules")},
		"projekty": {projects},
	} {
		if s[name], err = oversight.Fingerprint(paths...); err != nil {
			return nil, err
		}
	}
	info, err := os.Stat(filepath.Join(state, "serve", "sessions.json"))
	switch {
	case err == nil:
		s["parowanie"] = fmt.Sprintf("%d %d", info.Size(), info.ModTime().UnixNano())
	case errors.Is(err, fs.ErrNotExist):
		s["parowanie"] = ""
	default:
		return nil, err
	}
	repo, err := p.Dir()
	if err != nil {
		return nil, err
	}
	git, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", repo, "status", "--porcelain=v2", "--branch").Output()
	if err != nil {
		return nil, fmt.Errorf("git status of %s: %w", repo, err)
	}
	s["repozytorium"] = string(git)
	list, err := oversightList(ctx, project)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, it := range list.Items {
		fmt.Fprintln(&b, it.ID, it.Text, it.Done, it.Added, it.Answer)
	}
	s["lista"] = b.String()
	return s, nil
}
