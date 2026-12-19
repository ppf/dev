// Package closelist reports what could safely be closed, and with auto_close = "on" closes it (run.go).
package closelist

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/worktree"
)

const (
	// Interval is both the rest a close needs and the time between two checks.
	Interval = bossclear.IdleLimit
	// A list shows its ticked items for a day
	unlinked = "no linked item in the last day"
	reworked = "prompted after its last item was ticked"
	would    = "would close"
	later    = "not yet"
	refused  = "refused"
	failed   = "check failed"
	report   = "report only"

	// For dev status, which says them in its own words
	WouldClose  = would
	CheckFailed = failed
	NoAgent     = "agent exited or not detected"
	IdleShort   = "idle less than 30 minutes"
)

// tmuxLimit bounds each tmux call of a check: a hung server fails it, and the lock both copies of serve share is let go.
var tmuxLimit = 15 * time.Second

type Result struct {
	Session   string    `json:"session"`
	Verdict   string    `json:"verdict"`
	Reason    string    `json:"reason"`
	Detail    string    `json:"detail,omitempty"` // the open thread
	With      string    `json:"with,omitempty"`   // its other side
	Awaits    bool      `json:"awaits,omitempty"` // that side is to answer
	IdleSince time.Time `json:"idle_since,omitzero"`
}

type observation struct {
	Result
	Identity  string
	Prompts   string
	Sent      string // when dev last gave it something (control.OptSent)
	Confirmed bool
	Told      []string // reasons already sent, each once
	socket    string
	recipient string
	silent    bool
	forgotten bool

	inbox string // the running recipient's, "" when it is closed

	// What its close takes, for one that would close
	agent        control.Agent
	owner        string // its boss's or the manager's pane
	rest         control.Rest
	conversation string
	review       string
	box          inbox.Box     // where a note about its work goes (a boss: its own), held during the kill
	again        func() string // the last look, with box held: why it would not close any more, "" for nothing
}

type session struct {
	Name     string `tmux:"session_name"`
	ID       string `tmux:"session_id"`
	Created  string `tmux:"session_created"`
	Socket   string `tmux:"socket_path"`
	Starter  string `tmux:"@dev_started_by"`
	Off      string `tmux:"@dev_boss_inbox"`
	Attached string `tmux:"session_attached"`
}

type pane struct {
	ID         string `tmux:"session_id"`
	Created    string `tmux:"session_created"`
	Cmd        string `tmux:"pane_current_command"`
	StateCmd   string `tmux:"@agent_cmd"`
	State      string `tmux:"@agent_state"`
	Waiting    string `tmux:"@agent_waiting_for"`
	Since      string `tmux:"@agent_since"`
	Prompts    string `tmux:"@agent_prompts"`
	PromptAt   string `tmux:"@agent_prompt_at"`
	Sent       string `tmux:"@dev_sent"`
	Background string `tmux:"@agent_background"`
	Dead       string `tmux:"pane_dead"`
	Attached   string `tmux:"session_attached"`
	// The conversation a resume takes: Claude's or agy's, a Codex boss's thread, a Codex worker's
	Session string `tmux:"@agent_session"`
	Thread  string `tmux:"@dev_codex_thread"`
	Codex   string `tmux:"@agent_codex_session"`
	Review  string `tmux:"@dev_review_line"`
}

type scan struct {
	c        *tmux.Client
	now      time.Time
	sessions []session
	byName   map[string]session
	agents   map[string]control.Agent
	previous history
}

// look reads the server as it is now; no sessions without one.
func look(c *tmux.Client, now time.Time, previous history) (scan, error) {
	if c.Timeout() == 0 {
		c = c.WithTimeout(tmuxLimit)
	}
	s := scan{c: c, now: now, byName: map[string]session{}, agents: map[string]control.Agent{}, previous: previous}
	var err error
	s.sessions, err = tmux.Query[session](c, "list-sessions")
	if tmux.IsNoServer(err) || err == nil && len(s.sessions) == 0 {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	agents, err := control.ListFast(c)
	if err != nil {
		return s, err
	}
	for _, v := range s.sessions {
		s.byName[v.Name] = v
	}
	for _, a := range agents {
		s.agents[a.Session] = a
	}
	return s, nil
}

func (s scan) row(v session) observation {
	r := observation{Result: Result{Session: v.Name}, Identity: v.Socket + "/" + v.ID + "/" + v.Created, socket: v.Socket}
	r.Verdict, r.Reason = s.verdict(v, &r)
	r.recipient = cmp.Or(r.recipient, sidebar.Manager)
	if to := s.byName[r.recipient]; s.agents[r.recipient].Boss && to.Off != "off" {
		r.inbox = to.ID + "-" + to.Created
	}
	return r
}

// inspect gives found each row once it is read.
func inspect(c *tmux.Client, now time.Time, previous history, found func(Result)) ([]observation, error) {
	s, err := look(c, now, previous)
	if err != nil {
		return nil, err
	}
	rows := make([]observation, 0, len(s.sessions))
	for _, v := range s.sessions {
		r := s.row(v)
		rows = append(rows, r)
		found(r.Result)
	}
	return rows, nil
}

// recheck is every refusal again for want, a row that would close, on a fresh read of the server: an error unless it
// still would, the same session in the same rest.
func recheck(c *tmux.Client, now time.Time, previous history, want observation) (observation, error) {
	s, err := look(c, now, previous)
	if err != nil {
		return observation{}, errors.New("cannot read the server")
	}
	v, ok := s.byName[want.Session]
	if !ok {
		return observation{}, errors.New("session gone")
	}
	r := s.row(v)
	switch {
	case r.Identity != want.Identity || r.Prompts != want.Prompts || !r.IdleSince.Equal(want.IdleSince):
		return r, errors.New("another rest")
	case r.Verdict != would:
		return r, errors.New(r.Verdict + ": " + r.Reason)
	case r.rest != want.rest:
		// Something dev gave it that its hook hasn't counted yet
		return r, errors.New("another rest")
	}
	return r, nil
}

func (s scan) verdict(v session, r *observation) (string, string) {
	a, live := s.agents[v.Name]
	switch {
	case v.Name == sidebar.Manager:
		return report, "manager has its own rules"
	case v.Starter == "":
		return report, "started by hand"
	case !live:
		return report, NoAgent
	}
	r.recipient = a.StartedBy
	p, err := tmux.Display[pane](s.c, a.Pane)
	if err != nil || p.ID != v.ID || p.Created != v.Created {
		return failed, "cannot verify session"
	}
	if p.Dead == "1" {
		return report, "agent exited"
	}
	st := agent.Trusted(p.State, p.StateCmd, p.Cmd)
	if st == agent.Idle || st == agent.Waiting && !agent.Deciding(st, p.Waiting) {
		sec, err := strconv.ParseInt(p.Since, 10, 64)
		if err != nil || sec <= 0 || sec > s.now.Unix() {
			return failed, "invalid idle time"
		}
		r.IdleSince = time.Unix(sec, 0)
		r.Prompts, r.Sent = p.Prompts, p.Sent
		r.Confirmed = s.previous.sameRest(*r, s.now)
	}
	var wt string
	if !a.Boss {
		_, wt, live = worktree.SessionWorktree(a.Path)
		if !live {
			if _, err := worktree.GitDirs(a.Path); err != nil {
				return failed, "cannot verify worktree"
			}
			return report, "no worktree"
		}
	}
	if why, err := inbox.RestBlock(s.c, a, s.now); err != nil {
		return failed, "cannot check waits and limits"
	} else if why != "" {
		r.silent = true
		return refused, why
	}
	switch {
	case a.Outside:
		return refused, "started outside tmux"
	case a.StartedBy == v.Name:
		return refused, "started by itself"
	case st == agent.Working:
		return refused, "working"
	case agent.Deciding(st, p.Waiting):
		return refused, "open prompt or decision"
	case r.IdleSince.IsZero():
		return refused, "no trusted hook state"
	}
	if p.Sent != "" {
		sent, err := strconv.ParseInt(p.Sent, 10, 64)
		if err != nil {
			return failed, "invalid last send time"
		}
		// No hook told of it: a paste before its Enter, a queued prompt, keys. After as long as a rest it is one that starts
		// no turn (/model, Esc), else the session would stay open for good
		if at := time.Unix(0, sent); at.Unix() > r.IdleSince.Unix() && s.now.Sub(at) < Interval {
			r.silent = true
			return refused, "something sent to it not taken yet"
		}
	}
	switch {
	case a.Boss && v.Off == "off":
		r.silent = true
		return refused, "supervision switched off"
	case a.Boss && a.StartedBy != sidebar.Manager:
		r.silent = true
		return refused, "no supervising manager"
	}
	owner, ok := s.agents[a.StartedBy]
	parent := s.byName[a.StartedBy]
	if !ok || !owner.Boss || !sidebar.Names(v.Starter, parent.ID, parent.Name, true) || parent.Off == "off" {
		r.recipient = sidebar.Manager
		return refused, "no live supervising boss"
	}
	supervisor, err := tmux.Display[pane](s.c, owner.Pane)
	if err != nil || supervisor.ID != parent.ID || supervisor.Created != parent.Created {
		return failed, "cannot verify supervising boss"
	}
	if supervisor.Dead != "0" {
		r.recipient = sidebar.Manager
		return refused, "supervising boss exited"
	}
	// A damaged history would hide a finished item's open PR
	list, err := todo.Verified(s.c, owner.Pane, s.now)
	if err != nil {
		return failed, "cannot read linked items"
	}
	start, err := strconv.ParseInt(v.Created, 10, 64)
	if err != nil || start <= 0 {
		return failed, "invalid session creation time"
	}
	linked, item, ticked, links := linkedItems(list, v.Name, start)
	if v.Attached != "0" || p.Attached != "0" {
		r.silent = true
		return refused, "user attached"
	}
	for _, other := range s.sessions {
		if sidebar.Names(other.Starter, v.ID, v.Name, a.Boss) {
			r.silent = true
			return refused, "has workers"
		}
	}
	// Codex sends no count: its background terminals are read off its screen (RestInput)
	if p.Background == "" && a.Label != "Codex" {
		r.silent = true
		return refused, "background count unknown"
	}
	if p.Background != "" && p.Background != "0" {
		return refused, "background task or monitor"
	}
	if why, err := control.RestInput(s.c, a); err != nil {
		return failed, "cannot read input box"
	} else if why != "" {
		return refused, why
	}
	// The pane's own note outlives an inbox its reopened boss starts empty
	switch kind, _, _ := strings.Cut(a.Note, ": "); kind {
	case inbox.Asks:
		r.silent = true
		return refused, "unanswered question"
	case inbox.Failed:
		r.silent = true
		return refused, "last turn failed"
	}
	if verdict, why := s.held(v, parent, a, r); why != "" {
		return verdict, why
	}
	if !a.Boss && !linked {
		return report, unlinked
	}
	if !a.Boss && item == 0 {
		// New work it got without an item of its own is not finished by the old tick
		at, err := strconv.ParseInt(p.PromptAt, 10, 64)
		switch {
		case p.PromptAt == "":
			r.silent = true
			return refused, "last prompt time unknown"
		case err != nil:
			return failed, "invalid last prompt time"
		case at >= ticked:
			// Both are whole seconds: in the same one the prompt may be the later
			return report, reworked
		}
	}
	if s.now.Sub(r.IdleSince) < Interval {
		return later, IdleShort
	}
	stillOpen := fmt.Sprintf("item #%d still open", item)
	// Before the GitHub calls, which most idle workers then never need
	if item != 0 && !a.Boss && s.now.Sub(r.IdleSince) <= 2*time.Hour {
		r.silent = true
		return refused, stillOpen
	}
	for _, link := range links {
		if !strings.HasPrefix(link, "https://github.com/") {
			return failed, "cannot verify linked PR"
		}
		pr, err := sidebar.ViewPR(link)
		if err != nil {
			return failed, "cannot check linked PR"
		}
		if pr.State == "OPEN" {
			r.silent = true
			return refused, "open PR"
		}
	}
	if !a.Boss {
		if why, err := control.RestTree(s.c, a, wt); err != nil {
			return failed, err.Error()
		} else if why != "" {
			r.silent = why == "open PR"
			return refused, why
		}
	}
	if current, err := tmux.Display[pane](s.c, a.Pane); err != nil {
		return failed, "cannot recheck rest"
	} else if current != p {
		r.IdleSince = time.Time{}
		return refused, "changed during check"
	}
	if item != 0 {
		r.forgotten = !a.Boss
		return refused, stillOpen
	}
	// The lists and inboxes again, which the pane shows nothing of: the calls since the first look take a while
	again := func() (verdict, why string) {
		list, err := todo.Verified(s.c, owner.Pane, s.now)
		if err != nil {
			return failed, "cannot read linked items"
		}
		if l, i, t, u := linkedItems(list, v.Name, start); l != linked || i != item || t != ticked || !slices.Equal(u, links) {
			return refused, "its items changed during check"
		}
		return s.held(v, parent, a, r)
	}
	if verdict, why := again(); why != "" {
		return verdict, why
	}
	// Without it the log of its close couldn't say how to go on with it
	if r.conversation = cmp.Or(p.Session, p.Thread, p.Codex); r.conversation == "" {
		r.silent = true
		return refused, "conversation id unknown"
	}
	layout, why, err := control.RestPanes(s.c, a)
	if err != nil {
		return failed, "cannot read its panes"
	}
	if why != "" {
		return refused, why
	}
	if !r.Confirmed {
		return later, "need a second check of the same rest"
	}
	told := parent
	if a.Boss {
		told = v
	}
	if r.box, err = told.inbox(); err != nil {
		return failed, "cannot read inbox"
	}
	r.agent, r.owner, r.review = a, owner.Pane, p.Review
	r.again = func() string { _, why := again(); return why }
	r.rest = control.Rest{ID: v.ID, Created: v.Created, Since: p.Since, Prompts: p.Prompts, Sent: p.Sent, Layout: layout}
	return would, "idle and finished"
}

// held is what the inboxes, and a boss's own list and threads, have against closing v, "" for nothing.
func (s scan) held(v, parent session, a control.Agent, r *observation) (verdict, why string) {
	if why, err := parent.notes(v.Name); err != nil {
		return failed, "cannot read supervising inbox"
	} else if why != "" {
		r.silent = true
		return refused, why
	}
	if !a.Boss {
		return "", ""
	}
	if why, err := v.notes(""); err != nil {
		return failed, "cannot read inbox"
	} else if why != "" {
		r.silent = true
		return refused, why
	}
	own, err := todo.Snapshot(s.c, a.Pane, s.now)
	if err != nil {
		return failed, "cannot read own list"
	}
	if bossclear.OpenAsk(own) {
		r.silent = true
		return refused, "open ask"
	}
	thread, err := bossclear.OpenThread(s.c, a.Session, s.now)
	if err != nil {
		return failed, "cannot check open threads"
	}
	if thread != nil {
		r.Detail, r.With, r.Awaits = thread.ID, thread.Messages[0].To, thread.Last().From == a.Session
		return refused, "open thread"
	}
	return "", ""
}

func (v session) inbox() (inbox.Box, error) { return inbox.Open(v.Socket, v.ID+"-"+v.Created) }

func (v session) notes(worker string) (string, error) {
	b, err := v.inbox()
	if err != nil {
		return "", err
	}
	return b.RestNotes(v.Name, worker)
}

// A tick from a previous session with the same name is no proof of completion.
// ticked is when its last item was ticked.
func linkedItems(list todo.List, name string, start int64) (linked bool, open int, ticked int64, links []string) {
	for _, it := range list.Items {
		// An open item naming it may have no session link (added before it started)
		if it.Session == nil && it.On == name && !it.Done && open == 0 {
			linked, open = true, it.ID
		}
		if it.Session == nil || it.Session.ID != name || it.Done && it.DoneAt < start {
			continue
		}
		linked = true
		if !it.Done && open == 0 {
			open = it.ID
		}
		if it.Done {
			ticked = max(ticked, it.DoneAt)
		}
		if it.PR() != 0 {
			links = append(links, it.Link)
		}
	}
	for _, it := range list.Finished {
		if it.Assignee.Kind == sidebar.AssigneeWorker && it.Assignee.Name == name && it.DoneAt >= start {
			linked, ticked = true, max(ticked, it.DoneAt)
			if (todo.Shown{Link: it.Link}).PR() != 0 {
				links = append(links, it.Link)
			}
		}
	}
	slices.Sort(links)
	return linked, open, ticked, slices.Compact(links)
}
