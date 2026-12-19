package cmd

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// bossItems is what /manager reads of a boss's list in the board's JSON (boardLists).
type bossItems struct {
	Boss     string          `json:"boss"`
	Closed   bool            `json:"closed"`
	Error    string          `json:"error"`
	Items    []bossItem      `json:"items"`
	Finished []todo.Finished `json:"finished"`
}

type bossItem struct {
	Text     string        `json:"text"`
	Status   string        `json:"status"`
	Done     bool          `json:"done"`
	Quiet    bool          `json:"quiet"`
	Added    int64         `json:"added"`
	StartAt  int64         `json:"start_at"`
	Doing    *todo.Doing   `json:"doing"`
	Assignee todo.Assignee `json:"assignee"`
}

// setBossLines sets each boss's Line from its list and the workers it started, titles scrubbed; lists is nil when they
// weren't read, and has none for a boss with an empty one. Quiet (test) items count nowhere.
func setBossLines(bosses []serve.RunningBoss, agents []control.Agent, lists []bossItems, now time.Time, scrub func(string) string) {
	for i, b := range bosses {
		var list bossItems
		unread := lists == nil
		if j := slices.IndexFunc(lists, func(l bossItems) bool { return l.Boss == b.Name && !l.Closed }); j >= 0 {
			list, unread = lists[j], lists[j].Error != ""
			list.Items = slices.DeleteFunc(slices.Clone(list.Items), func(it bossItem) bool { return it.Quiet })
			list.Finished = slices.DeleteFunc(slices.Clone(list.Finished), func(f todo.Finished) bool { return f.Quiet })
		}
		var own control.Agent
		var workers []control.Agent
		for _, a := range agents {
			switch {
			case a.Session == b.Name:
				own = a
			case a.StartedBy == b.Name:
				workers = append(workers, a)
			}
		}
		bosses[i].Workers = workerRows(workers, list, scrub)
		line := bossLine(b, own, workers, list, now)
		if line == nil && unread {
			line = &serve.BossLine{Kind: serve.BossLineState, Text: "Lista nieodczytana"}
		}
		if line != nil {
			for k, t := range line.Titles {
				line.Titles[k] = scrub(t)
			}
		}
		bosses[i].Line = line
	}
}

func workerRows(workers []control.Agent, list bossItems, scrub func(string) string) []serve.RunningWorker {
	// Reserve full names too, in case another worker has to fall back to one.
	names := make(map[string]int)
	for _, a := range workers {
		if !a.Boss {
			names[strings.TrimPrefix(a.Session, a.Project+"-")]++
			names[a.Session]++
		}
	}
	var rows []serve.RunningWorker
	for _, a := range workers {
		if a.Boss {
			continue
		}
		name := strings.TrimPrefix(a.Session, a.Project+"-")
		if name == "" || names[name] > 1 {
			name = a.Session
		}
		w := serve.RunningWorker{Name: name, State: workerState(a), Agent: a.Label, Model: a.Model, Effort: a.Effort, ActiveAt: a.ActiveAt}
		if w.State == "working" {
			w.StuckSince = a.StuckSince
		}
		if a.Progress != nil && a.Progress.Of != nil {
			w.StepsDone, w.Steps = a.Progress.Of[0], a.Progress.Of[1]
		}
		if it, ok := itemOf(list, a.Session); ok {
			w.Task = scrub(it.Text)
			if w.State == "idle" && it.Status == todo.StatusBlocked {
				w.State = "waiting"
			}
		}
		rows = append(rows, w)
	}
	return rows
}

func workerState(a control.Agent) string {
	if _, limited := limitOf(a); limited {
		return "limit"
	}
	switch rankOf(a) {
	case sidebar.RankNeedsYou, sidebar.RankWaiting:
		return "waiting"
	case sidebar.RankWorking:
		return "working"
	}
	if a.State == "error" || sidebar.NoteKind(a.Note) == sidebar.NoteFailed {
		return "error"
	}
	if a.State == "" {
		return "unknown"
	}
	return "idle"
}

// bossLine is what boss b does, the first that holds: its own error or limit; its own dialog; working, by the titles of
// the items its working workers are on; what waits on the user; a worker at a limit; a planned wait; the last finished
// item; else its state, nil when idle.
//
// What waits on the user goes by the reason, not by an item's needs_you, which a limit, a late start and a moved PR set
// too: asks, dialogs, questions no running boss answers, and workers a failure other than a limit stopped.
func bossLine(b serve.RunningBoss, own control.Agent, workers []control.Agent, list bossItems, now time.Time) *serve.BossLine {
	state := &serve.BossLine{Kind: serve.BossLineState, Text: b.Label}
	switch b.State {
	case "error":
		return state
	case "limit":
		return &serve.BossLine{Kind: serve.BossLineLimit, Text: b.Label}
	case "working":
		if titles := workingTitles(workers, list); len(titles) > 0 {
			return &serve.BossLine{Kind: serve.BossLineWorking, More: max(own.AllWorking, len(titles)) - 1, Titles: titles}
		}
		if own.AllWorking > 0 {
			return &serve.BossLine{Kind: serve.BossLineState, Text: sidebar.WorkingLabel(own.AllWorking)}
		}
		if title := ownDoing(list); title != "" {
			return &serve.BossLine{Kind: serve.BossLineWorking, Titles: []string{title}}
		}
		return state
	}

	if n, titles := waitingOnUser(own, workers, list, now); n > 0 {
		return &serve.BossLine{Kind: serve.BossLineAsks, Text: fmt.Sprintf("Czeka na Ciebie: %d", n), Titles: titles}
	}
	if line := limitLine(workers, list, now); line != nil {
		return line
	}
	if line := waitLine(own, workers, list, now); line != nil {
		return line
	}
	if line := doneLine(list, now); line != nil {
		return line
	}
	if b.State != "idle" {
		return state
	}
	return nil
}

// itemOf is the newest open item worker is on.
func itemOf(list bossItems, worker string) (bossItem, bool) {
	var newest bossItem
	found := false
	for _, it := range list.Items {
		if it.Done || it.Assignee.Kind != sidebar.AssigneeWorker || it.Assignee.Name != worker {
			continue
		}
		if !found || it.Added > newest.Added {
			newest, found = it, true
		}
	}
	return newest, found
}

// titlesOf are the titles of the workers' items, the newest item first.
func titlesOf(workers []control.Agent, list bossItems) []string {
	var items []bossItem
	for _, w := range workers {
		if it, ok := itemOf(list, w.Session); ok {
			items = append(items, it)
		}
	}
	slices.SortStableFunc(items, func(a, b bossItem) int { return cmp.Compare(b.Added, a.Added) })
	var titles []string
	for _, it := range items {
		titles = append(titles, it.Text)
	}
	return titles
}

// workingTitles are the titles of the items the working workers are on, a boss among them working by its own workers too.
func workingTitles(workers []control.Agent, list bossItems) []string {
	return titlesOf(slices.DeleteFunc(slices.Clone(workers), func(w control.Agent) bool {
		return rankOf(w) != sidebar.RankWorking && w.AllWorking == 0
	}), list)
}

// ownDoing is the item the boss says it does itself, the one it took up last.
func ownDoing(list bossItems) string {
	var title string
	var at int64
	for _, it := range list.Items {
		if !it.Done && it.Status == todo.StatusWorking && it.Assignee.Kind == sidebar.AssigneeBoss && it.Doing != nil && it.Doing.At >= at {
			title, at = it.Text, it.Doing.At
		}
	}
	return title
}

// rankOf is a's rank as the boards have it, its boss running.
func rankOf(a control.Agent) sidebar.Rank {
	s := sidebar.Session{Deciding: a.Deciding, State: a.State, Note: a.Note, Resume: strings.TrimSpace(a.ResumeAt) != "", Boss: a.Boss, BossRuns: true}
	if a.Wait != nil {
		s.Wait = *a.Wait
	}
	return s.Rank()
}

func waitingOnUser(own control.Agent, workers []control.Agent, list bossItems, now time.Time) (n int, titles []string) {
	for _, it := range list.Items {
		if !it.Done && it.Status == todo.StatusDecide && it.StartAt <= now.Unix() {
			n++
			titles = append(titles, it.Text)
		}
	}
	for _, w := range workers {
		if _, limited := limitOf(w); limited {
			continue
		}
		it, _ := itemOf(list, w.Session)
		rank := rankOf(w)
		failed := rank == sidebar.RankIdle && (w.State == "error" || sidebar.NoteKind(w.Note) == sidebar.NoteFailed)
		// The list also knows a worker whose question its boss doesn't hear (its inbox is off)
		if rank != sidebar.RankNeedsYou && !failed && it.Status != todo.StatusBlocked {
			continue
		}
		n++
		titles = append(titles, cmp.Or(it.Text, w.Session))
	}
	// Its own permission prompt is one more; its own question is often one of the above, passed on
	permission := own.Deciding && len(own.Questions) == 0
	if permission || n == 0 && rankOf(own) == sidebar.RankNeedsYou {
		n++
		for _, q := range own.Questions {
			titles = append(titles, q.Question)
		}
	}
	return n, titles
}

// limitLine is for the workers at a limit, with the first reset ahead, else the last one past.
func limitLine(workers []control.Agent, list bossItems, now time.Time) *serve.BossLine {
	var at []control.Agent
	var first time.Time
	for _, w := range workers {
		reset, limited := limitOf(w)
		if !limited {
			continue
		}
		at = append(at, w)
		if first.Before(now) && reset.After(first) || reset.After(now) && reset.Before(first) {
			first = reset
		}
	}
	if len(at) == 0 {
		return nil
	}
	return &serve.BossLine{Kind: serve.BossLineLimit, Text: limitLabel(first, now), Titles: titlesOf(at, list)}
}

// waitLine is for the boss's or its workers' planned waits, with the one that ends first.
func waitLine(own control.Agent, workers []control.Agent, list bossItems, now time.Time) *serve.BossLine {
	var held []control.Agent
	var first time.Time
	for _, a := range append([]control.Agent{own}, workers...) {
		if a.Wait == nil || !a.Wait.Held() || a.Wait.Due(now) {
			continue
		}
		held = append(held, a)
		if first.IsZero() || a.Wait.Until.Before(first) {
			first = a.Wait.Until
		}
	}
	if len(held) == 0 {
		return nil
	}
	return &serve.BossLine{Kind: serve.BossLineWait, Text: "Czeka do " + lineClock(first, now), Titles: titlesOf(held, list)}
}

// doneLine is the last finished item; an answered ask isn't work, nor is an item its --until ticked.
func doneLine(list bossItems, now time.Time) *serve.BossLine {
	var last todo.Finished
	for _, f := range list.Finished {
		if len(f.Options) == 0 && f.DoneBy != todo.DoneByUntil && f.DoneAt > last.DoneAt {
			last = f
		}
	}
	if last.DoneAt == 0 {
		return nil
	}
	return &serve.BossLine{Kind: serve.BossLineDone, Text: "Gotowe " + lineClock(time.Unix(last.DoneAt, 0), now), Titles: []string{last.Text}}
}

// limitOf reports a stopped by a rate limit, and when it ends: dev's resume, else its note's reset, the zero time for
// none known.
func limitOf(a control.Agent) (reset time.Time, limited bool) {
	if a.State == agent.Working || a.Deciding {
		return time.Time{}, false
	}
	if s := strings.TrimSpace(a.ResumeAt); s != "" {
		if ts, err := strconv.ParseInt(s, 10, 64); err == nil && ts > 0 {
			reset = time.Unix(ts, 0)
		}
		return reset, true
	}
	reset, limited = inbox.LimitNote(a.Label, a.Note, a.Since)
	return reset, limited || a.State == "rate_limited"
}

func limitLabel(reset, now time.Time) string {
	if reset.IsZero() {
		return "limit"
	}
	return "limit · reset " + lineClock(reset, now)
}

// lineClock is t's time, with the day unless it's today.
func lineClock(t, now time.Time) string {
	t = t.In(now.Location())
	day := func(d time.Time) string { return d.Format(time.DateOnly) }
	switch day(t) {
	case day(now):
		return t.Format("15:04")
	case day(now.AddDate(0, 0, -1)):
		return "wczoraj " + t.Format("15:04")
	}
	return t.Format("2.01 15:04")
}
