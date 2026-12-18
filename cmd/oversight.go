package cmd

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

Text that names a --restricted project, looks like a secret or matches a line of --deny (regular expressions, in any case)
reaches neither a model nor the report: the whole row, paragraph, memory file or finding is left out. --dry-run prints how
much and why. Rule and memory files go by a kind and a stable id, not by name: search for the quote to find one. The model
comes from the dev agent pick table (kind notes, Claude only, Sonnet at most); with Claude's pool below the floor the round doesn't start. A failed role fails the round: no partial report.
--out takes a new .md file under dev's design folder (~/.local/state/dev/design); without it the report is printed.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOversight(cmd, args[0], restricted, deny, out, dryRun)
		},
	}
	cmd.Flags().StringSliceVar(&restricted, "restricted", nil, "projects whose data no role may see, besides those that never may (required)")
	cmd.Flags().StringVar(&deny, "deny", "", "file of regular expressions, one per line, of text to keep out (names)")
	cmd.Flags().StringVar(&out, "out", "", "write the report to this new .md file under dev's design folder")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the input sizes and the model pick; ask no model")
	_ = cmd.MarkFlagRequired("restricted")
	return cmd
}

func runOversight(cmd *cobra.Command, project string, restricted []string, denyFile, out string, dryRun bool) error {
	var deny string
	if denyFile != "" {
		data, err := os.ReadFile(denyFile)
		if err != nil {
			return oversight.Fail("read the deny file", err)
		}
		deny = string(data)
	}
	filter, err := oversight.NewFilter(restricted, deny)
	if err != nil {
		return err
	}
	if filter.Blocks(project) {
		return errors.New("the project is restricted or its name is denied: no oversight round")
	}
	sel, err := loadSelectorContext(cmd, project, true)
	if err != nil {
		return oversight.Fail("load the project's settings (dev agent pick shows the reason)", err)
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

	// An interrupt ends the roles and lets the report file and the roles' folders go
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd.SetContext(ctx)
	round := func(w io.Writer) error {
		return oversightRound(cmd, w, project, sel.project, pick, tasks, open, notes, filter)
	}
	if out == "" {
		return round(cmd.OutOrStdout())
	}
	state, err := config.StateDir()
	if err != nil {
		return oversight.Fail("find dev's state folder", err)
	}
	return oversight.WithReport(filepath.Join(state, "design"), out, round)
}

// oversightRound asks the roles and writes their merged report to w.
func oversightRound(cmd *cobra.Command, w io.Writer, project string, p config.Project, pick selector.Option, tasks []oversight.Task, open []oversight.OpenItem, notes []string, f oversight.Filter) error {
	claude, err := exec.LookPath(agent.Claude)
	if err != nil {
		return oversight.Fail("find claude", err)
	}
	before, err := oversightState(cmd.Context(), project, p)
	if err != nil {
		return oversight.Fail("read the state before the round", err)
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
	// The answers are paid for: a state that can't be read again is said in the report, not a reason to drop it
	after, stateErr := oversightState(cmd.Context(), project, p)
	if stateErr != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), oversight.Fail("read the state after the round", stateErr))
	}
	return oversight.Write(w, oversight.RoundInfo{Project: project, At: start, Took: took, Model: pick.String(), Uses: uses,
		Notes: notes, Changed: oversight.Changed(before, after), Compared: slices.Sorted(maps.Keys(before)), Unknown: stateErr != nil}, answers, oversight.Merge(answers, open, f), f)
}

// oversightPick is the round's model from dev agent pick's table: Claude only, Sonnet at most, and none below the pool floor.
func oversightPick(sel selectorContext) (selector.Option, error) {
	res, err := selector.Resolve(selector.Request{Kind: selector.Notes, Table: sel.table, Models: sel.models,
		Quota: sel.quota, MinRemainingPct: sel.minPct})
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
	const doing = "read the open list with dev todo --json"
	self, err := os.Executable()
	if err != nil {
		return todo.List{}, oversight.Fail(doing, err)
	}
	data, err := exec.CommandContext(ctx, self, "todo", "--boss", "boss-"+project, "--json").Output()
	if err != nil {
		return todo.List{}, oversight.Fail(doing, err)
	}
	var l todo.List
	if err := json.Unmarshal(data, &l); err != nil {
		return todo.List{}, oversight.Fail(doing, err)
	}
	if l.Stale {
		return todo.List{}, oversight.Fail(doing, oversight.Fault("it can't be read fresh"))
	}
	return l, nil
}

// oversightRows are the open items, for the cleaner whole but for long details and for the others by title. An item that the
// filter stops anywhere, cut or not, is left out of both.
func oversightRows(list todo.List, f oversight.Filter) (open []oversight.OpenItem, rows, titles []oversight.Row, err error) {
	for _, it := range list.Items {
		if it.Done {
			continue
		}
		open = append(open, oversight.OpenItem{ID: it.ID, Text: it.Text})
		title, err := f.Row(it, fmt.Sprintf("%d: %s", it.ID, it.Text))
		if err != nil {
			return nil, nil, nil, err
		}
		it.Details = oversight.Cut(it.Details, 700)
		text, err := json.Marshal(it)
		if err != nil {
			return nil, nil, nil, err
		}
		rows = append(rows, oversight.Row{Text: string(text), Why: title.Why})
		titles = append(titles, title)
	}
	return open, rows, titles, nil
}

// oversightTasks cuts the roles' input; notes say in Polish what it covers and what was left out.
func oversightTasks(project string, sel selectorContext, list todo.List, f oversight.Filter) (tasks []oversight.Task, open []oversight.OpenItem, notes []string, err error) {
	open, rows, titles, err := oversightRows(list, f)
	if err != nil {
		return nil, nil, nil, oversight.Fail("cut the open list", err)
	}
	text, kept, lost := oversight.Rows(rows, 2500, 130_000)
	notes = append(notes, oversightNote("Otwarte pozycje listy", kept, lost))
	listSource := oversight.Source{Label: "lista To Do", Text: text}
	text, kept, lost = oversight.Rows(titles, 200, 30_000)
	notes = append(notes, oversightNote("Tytuły otwartych pozycji", kept, lost))
	titleSource := oversight.Source{Label: "tytuły otwartych pozycji", Text: text}

	rules, files, paragraphs, err := oversightRules(f)
	if err != nil {
		return nil, nil, nil, err
	}
	notes = append(notes, oversightNote("Pliki zasad", len(rules), files), "Akapity plików zasad: pominięto: "+paragraphs.String()+".")
	decisions, decisionNotes, err := oversightDecisions(project, f, time.Now().AddDate(0, 0, -oversightDays))
	if err != nil {
		return nil, nil, nil, oversight.Fail("read the decisions", err)
	}
	notes = append(notes, decisionNotes...)

	guard := slices.Clone(rules)
	settings := map[string]any{"project": project, "agents": sel.project.Agents, "share_memory": sel.project.ShareMemory, "selector": sel.cfg}
	data, err := json.Marshal(settings)
	if err != nil {
		return nil, nil, nil, oversight.Fail("cut the settings", err)
	}
	row, err := f.Row(settings, string(data))
	if err != nil {
		return nil, nil, nil, oversight.Fail("cut the settings", err)
	}
	if row.Why != "" {
		notes = append(notes, "Ustawienia agentów z projects.toml pominął filtr prywatności: "+row.Why+".")
	} else {
		guard = append(guard, oversight.Source{Label: "projects.toml (agents, selector)", Text: row.Text})
	}
	paragraphs = oversight.Losses{}
	for _, name := range []string{"dev-agents", "dev-agents-manager", "panes-and-memory", "worker-rules-claude", "worker-rules-codex", "worker-rules-agy"} {
		text, err := skill.Text(name)
		if err != nil {
			return nil, nil, nil, oversight.Fail("read the built-in skills", err)
		}
		text, lost := f.Paragraphs(text)
		paragraphs.Merge(lost)
		guard = append(guard, oversight.Source{Label: "skill " + name, Text: text})
	}
	notes = append(notes, "Akapity 6 skilli wbudowanych w dev: pominięto: "+paragraphs.String()+".")
	memory, lost, err := oversightMemory(project, f)
	if err != nil {
		return nil, nil, nil, err
	}
	guard = append(guard, memory...)
	notes = append(notes, oversightNote("Pliki pamięci", len(memory), lost), "Poza zakresem: kod Go w internal/herd i kontrakty w design/.")

	return []oversight.Task{
		{Role: oversight.Auditor, Sources: append(append(decisions, rules...), titleSource)},
		{Role: oversight.Rules, Sources: append(guard, titleSource)},
		{Role: oversight.Cleaner, Sources: []oversight.Source{listSource}},
	}, open, notes, nil
}

// oversightNote says in Polish how much of a source the roles get and what was left out.
func oversightNote(what string, kept int, lost oversight.Losses) string {
	return fmt.Sprintf("%s: przeczytano %d, pominięto: %s.", what, kept, lost)
}

// oversightRules are the rules every round needs: the global ones, the manager's and the approved decision rules, with the
// files and the paragraphs left out. Without both the global and the manager's ones there is no round.
func oversightRules(f oversight.Filter) (sources []oversight.Source, files, paragraphs oversight.Losses, err error) {
	const doing = "read the rule files"
	manager, err := config.ManagerDir()
	if err != nil {
		return nil, nil, nil, oversight.Fail(doing, err)
	}
	root := filepath.Dir(manager)
	approved, err := filepath.Glob(filepath.Join(root, "decisions", "_all", "*.md"))
	if err != nil {
		return nil, nil, nil, oversight.Fail(doing, err)
	}
	labels := map[string]string{filepath.Join(root, "memory", "_global", "AGENTS.md"): "global rules", filepath.Join(manager, "CLAUDE.md"): "manager's rules"}
	mandatory := slices.Collect(maps.Values(labels))
	for _, p := range approved {
		labels[p] = oversight.Label("decision rule", filepath.Base(p))
	}
	files, paragraphs = oversight.Losses{}, oversight.Losses{}
	for _, p := range slices.Sorted(maps.Keys(labels)) {
		data, why, err := oversight.ReadBelow(root, p, f)
		if err != nil {
			return nil, nil, nil, oversight.Fail("read "+labels[p], err)
		}
		if why != "" {
			files.Add(why, data)
			continue
		}
		text, lost := f.Paragraphs(data)
		paragraphs.Merge(lost)
		if strings.TrimSpace(text) != "" {
			sources = append(sources, oversight.Source{Label: labels[p], Text: text})
		}
	}
	if !slices.ContainsFunc(sources, func(s oversight.Source) bool { return slices.Contains(mandatory, s.Label) }) {
		return nil, nil, nil, fmt.Errorf("no round: the privacy filter leaves nothing of the global and the manager's rules; files: %s; paragraphs: %s", files, paragraphs)
	}
	return sources, files, paragraphs, nil
}

// oversightMemory is the manager's and the project's memory files but for the indexes; one that the filter stops is left
// out whole.
func oversightMemory(project string, f oversight.Filter) (sources []oversight.Source, lost oversight.Losses, err error) {
	const doing = "read the memory files"
	dir, err := config.MemoryDir()
	if err != nil {
		return nil, nil, oversight.Fail(doing, err)
	}
	lost = oversight.Losses{}
	for _, from := range []struct{ kind, name string }{{"manager memory", "manager"}, {"project memory", project}} {
		files, err := filepath.Glob(filepath.Join(dir, from.name, "*.md"))
		if err != nil {
			return nil, nil, oversight.Fail(doing, err)
		}
		for _, p := range files {
			if filepath.Base(p) == "MEMORY.md" {
				continue
			}
			label := oversight.Label(from.kind, filepath.Base(p))
			data, why, err := oversight.ReadBelow(filepath.Dir(dir), p, f)
			if err != nil {
				return nil, nil, oversight.Fail("read "+label, err)
			}
			if why = cmp.Or(why, f.Why(data)); why != "" {
				lost.Add(why, data)
				continue
			}
			sources = append(sources, oversight.Source{Label: label, Text: oversight.Cut(data, 6000)})
		}
	}
	return sources, lost, nil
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
	var unrated, own []oversight.Row
	rated := 0
	for _, h := range all {
		if h.Boss != "boss-"+project || h.Pending {
			continue
		}
		at := time.Unix(h.At, 0).Format("2006-01-02 15:04")
		switch {
		case h.IsNoCardWork() && h.Rating.IsPersonal():
			rated++
		case h.IsNoCardWork():
			row, err := f.Row(h, fmt.Sprintf("%s %s %s | user's words: %s | why: %s | stopped: %t | brief: %s",
				h.ID, at, h.Kind, oneLine(h.Go), oneLine(h.Why), h.StoppedAt != 0, oneLine(h.Brief)))
			if err != nil {
				return nil, nil, err
			}
			unrated = append(unrated, row)
		case h.Kind == "own" && h.At >= since.Unix():
			row, err := f.Row(h, at+" own | "+oneLine(h.Brief))
			if err != nil {
				return nil, nil, err
			}
			own = append(own, row)
		}
	}
	text, kept, lost := oversight.Rows(unrated, 1600, 50_000)
	sources := []oversight.Source{{Label: "przekazania bez karty, bez oceny", Text: text}}
	notes := []string{oversightNote(fmt.Sprintf("Kolejka „Do oceny” (z oceną %d, bez oceny %d)", rated, len(unrated)), kept, lost)}

	text, kept, lost = oversight.Rows(own, 500, 50_000)
	sources = append(sources, oversight.Source{Label: "decyzje własne managera", Text: text})
	notes = append(notes, oversightNote(fmt.Sprintf("Decyzje własne managera z %d dni", oversightDays), kept, lost))

	events, err := oversightEvents(project, f, since)
	if err != nil {
		return nil, nil, err
	}
	text, kept, lost = oversight.Rows(events, 700, 60_000)
	sources = append(sources, oversight.Source{Label: "dziennik decyzji", Text: text})
	notes = append(notes, oversightNote(fmt.Sprintf("Dziennik decyzji z %d dni", oversightDays), kept, lost))
	return sources, notes, nil
}

// oversightEvents are the journal's decision events since then, newest first; a project without a journal has none.
func oversightEvents(project string, f oversight.Filter, since time.Time) (_ []oversight.Row, err error) {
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
	var rows []oversight.Row
	sc := bufio.NewScanner(file)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var e openbot.Event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, oversight.Fail("parse the event journal", err)
		}
		if e.At.Before(since) || !slices.Contains([]string{"settle", "rating", "answer", "ask_changed"}, e.Type) {
			continue
		}
		row, err := f.Row(e, fmt.Sprintf("%s %s item %d by %s via %s | %s", e.At.Local().Format("2006-01-02 15:04"), e.Type, e.Item, e.Actor, e.Via, e.Data))
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	slices.Reverse(rows)
	return rows, sc.Err()
}

// oversightState fingerprints what a round must not change. It stays in memory; the report names only what differs.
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
	if s["parowanie"], err = oversight.Fingerprint(filepath.Join(state, "serve", "sessions.json")); err != nil {
		return nil, err
	}
	repo, err := p.Dir()
	if err != nil {
		return nil, err
	}
	if s["repozytorium bez plików pomijanych przez Git"], err = oversightRepo(ctx, repo); err != nil {
		return nil, err
	}
	list, err := oversightList(ctx, project)
	if err != nil {
		return nil, err
	}
	if s["otwarte pozycje listy"], err = oversightItems(list); err != nil {
		return nil, err
	}
	return s, nil
}

// oversightRepo is the repository's branch, index, changed tracked files and the content of its untracked ones.
func oversightRepo(ctx context.Context, repo string) (string, error) {
	git := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", repo}, args...)...).Output()
		if err != nil {
			return "", oversight.Fail("git "+args[0], err)
		}
		return string(out), nil
	}
	status, err := git("status", "--porcelain=v2", "--branch", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	diff, err := git("diff", "--binary", "--no-color", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return "", err
	}
	untracked, err := git("ls-files", "-z", "--others", "--exclude-standard", "--full-name", ":/")
	if err != nil {
		return "", err
	}
	root, err := git("rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	var paths []string
	var links strings.Builder
	for p := range strings.SplitSeq(untracked, "\x00") {
		// A nested repository ends in a slash: its files aren't this one's
		if p == "" || strings.HasSuffix(p, "/") {
			continue
		}
		p = filepath.Join(strings.TrimSpace(root), p)
		// As Git does: a link is its target's name, not what is there
		if to, err := os.Readlink(p); err == nil {
			fmt.Fprintf(&links, "%q -> %q\n", p, to)
			continue
		}
		paths = append(paths, p)
	}
	files, err := oversight.Fingerprint(paths...)
	return status + diff + links.String() + files, err
}

// oversightItems are the list's open items as stored: what dev works out at each read, such as a worker's status, changes
// by itself.
func oversightItems(list todo.List) (string, error) {
	var b strings.Builder
	for _, it := range list.Items {
		if it.Done {
			continue
		}
		it.Overdue, it.StartLate, it.Asking, it.UncheckedByManager, it.Reopenable = false, false, false, false, false
		it.Status, it.StatusOn, it.Now, it.Note, it.PRState, it.WorkersWorking = "", "", "", "", "", 0
		it.Check, it.Progress, it.WaitsOn, it.Placement = nil, nil, nil, todo.Placement{}
		row, err := json.Marshal(it)
		if err != nil {
			return "", err
		}
		b.Write(append(row, '\n'))
	}
	return b.String(), nil
}
