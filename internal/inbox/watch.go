package inbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/wait"
)

const (
	// StuckWorking is how long a working worker goes without progress: no hook (its or a subagent's tool
	// call) and no change on its screen.
	StuckWorking = 25 * time.Minute
	// StuckDecision is how long a decision waits unanswered.
	StuckDecision = notify.AnswerLimit
	// PageWait is how long a decision waits for the user's answer on the /manager page before someone asks them: with a
	// round's delay (the previews' 15 s and its own time) well before Claude denies some prompts itself, 2 minutes old.
	PageWait = 30 * time.Second
	// watchedWithin is how long after a round Watch counts as running (pageFirst): two of the previews' rounds, and some.
	watchedWithin = 40 * time.Second
	// StuckIdlePR is how long a worker sits idle before its open PR is checked for merge conflicts and CI.
	StuckIdlePR = 15 * time.Minute
	// AskAgain is when an unanswered question is first repeated, after it was asked; then at 2×, 4×, … AskAgain.
	AskAgain = 30 * time.Minute
	// ContextFull is the share of its context window (percent) a worker's high context note starts at.
	ContextFull = 80
)

// pageStuck starts the key of the stuck note of a wait the page had first, before the wait.
const pageStuck = "page"

// paneRow is one list-panes row for Watch and WorkerHook.
type paneRow struct {
	Session    string `tmux:"session_name"`
	Window     int    `tmux:"window_index"`
	Pane       string `tmux:"pane_id"`
	PID        string `tmux:"pane_pid"`
	Sidebar    string `tmux:"@sidebar_pane"`
	StartedBy  string `tmux:"@dev_started_by"`
	Outside    string `tmux:"@dev_started_outside"`
	Herd       string `tmux:"@dev_herd"` // set when the worker is itself a boss
	Command    string `tmux:"pane_current_command"`
	State      string `tmux:"@agent_state"`
	StateCmd   string `tmux:"@agent_cmd"`
	WaitingFor string `tmux:"@agent_waiting_for"`
	Since      string `tmux:"@agent_since"`
	Active     string `tmux:"@agent_active"`
	Context    string `tmux:"@agent_context"`
	PR         string `tmux:"@dev_pr"`
	Path       string `tmux:"pane_current_path"`
	Prompts    string `tmux:"@agent_prompts"`
	// A rate-limited worker's scheduled resume (scheduleResume)
	ResumeAt      string `tmux:"@dev_resume_at"`
	ResumePrompts string `tmux:"@dev_resume_prompts"`
	ResumeSession string `tmux:"@dev_resume_session"`
	AgentSession  string `tmux:"@agent_session"`
	Resumes       string `tmux:"@dev_resumes"`
	// Its retry after a model outage (outageHook)
	OutageAt      string `tmux:"@dev_outage_at"`
	OutagePrompts string `tmux:"@dev_outage_prompts"`
	OutageSession string `tmux:"@dev_outage_session"`
	OutageTries   string `tmux:"@dev_outage_tries"`
	// Its planned wait (dev agent wait-until)
	WaitUntil   string `tmux:"@dev_wait_until"`
	WaitReason  string `tmux:"@dev_wait_reason"`
	WaitPrompts string `tmux:"@dev_wait_prompts"`
	Note        string `tmux:"@dev_boss_note"`    // OptNote
	NotifySince string `tmux:"@dev_notify_since"` // notify.OptNotifiedSince
	Project     string `tmux:"@project"`
	Model       string `tmux:"@dev_model"`
	CodexLimit  string `tmux:"@dev_codex_limit"` // optCodexLimit
	InboxOff    string `tmux:"@dev_boss_inbox"`  // "off" opts a boss out of manager supervision
	StuckSince  string `tmux:"@dev_stuck_since"` // control.OptStuckSince
	Question    string `tmux:"@agent_question"`
	Answers     string `tmux:"@dev_user_answers"` // agent.OptUserAnswers
}

// teammates is the set of panes in rows that aren't their session's agent pane (agent.Detect, as dev agent
// get picks it), in sessions that have one: an agent team's teammates, which send only their decisions.
func teammates(rows []paneRow) map[string]bool {
	panes := map[string][]agent.Pane{}
	sidebars := map[string]string{}
	for _, r := range rows {
		panes[r.Session] = append(panes[r.Session], agent.Pane{Session: r.Session, Window: r.Window, ID: r.Pane,
			Command: r.Command, State: r.State, StateCmd: r.StateCmd})
		sidebars[r.Session] = r.Sidebar
	}
	mates := map[string]bool{}
	for session, ps := range panes {
		a, ok := agent.Detect(ps, sidebars[session])
		for _, p := range ps {
			mates[p.ID] = ok && p.ID != a.Pane.ID
		}
	}
	return mates
}

// unix is a pane option's unix seconds, 0 when unset or malformed.
func unix(v string) int64 {
	sec, _ := strconv.ParseInt(v, 10, 64)
	return sec
}

// resting reports a trusted state that is idle, or waiting only because Claude sat idle a minute.
func resting(state, waitingFor string) bool {
	return state == agent.Idle || state == agent.Waiting && waitingFor == agent.IdlePrompt
}

// sight is what one Watch round saw of a worker's agent pane.
type sight struct {
	paneRow
	trusted   string // agent.Trusted
	screen    string // a hash of its screen.Snapshot, while it works
	parked    bool   // working with Claude's input box back: its turn waits on background tasks
	page      string // a wait the page had first (health.Page) its state no longer tells of; prompt: no input box on its screen
	prompt    bool
	waiting   bool  // its planned wait holds: no stuck note while it rests or waits on background tasks, no asks repeat
	waitEnd   int64 // its planned wait ended this round while it worked: its stuck clock starts there
	managed   bool  // its boss runs under the live Manager, which a decision of its may be handed to
	activeCmd bool  // an active gh run watch, gh pr checks, or go test child runs under the pane
	stuckFrom int64 // set by observe: its last progress, when it works and is stuck
}

// paneProcesses lists every process as "pid ppid stat args" lines; tests replace it.
var paneProcesses = func() ([]byte, error) {
	return exec.Command("ps", "-A", "-o", "pid=,ppid=,stat=,args=").Output()
}

type procEntry struct {
	pid  string
	stat string
	args []string
}

func parseProcTree(ps string) map[string][]procEntry {
	children := map[string][]procEntry{}
	for line := range strings.Lines(ps) {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		children[f[1]] = append(children[f[1]], procEntry{pid: f[0], stat: f[2], args: f[3:]})
	}
	return children
}

func isLongRunningCmd(args []string) bool {
	if len(args) < 2 {
		return false
	}
	switch filepath.Base(args[0]) {
	case "gh":
		return len(args) >= 3 && (args[1] == "run" && args[2] == "watch" || args[1] == "pr" && args[2] == "checks")
	case "go":
		return args[1] == "test"
	}
	return false
}

// hasActiveLongCommand reports a non-zombie descendant of panePID running gh run watch, gh pr checks, or go test.
func hasActiveLongCommand(children map[string][]procEntry, panePID string) bool {
	if panePID == "" || len(children) == 0 {
		return false
	}
	visited := map[string]bool{panePID: true}
	queue := []string{panePID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range children[cur] {
			if visited[ch.pid] {
				continue
			}
			visited[ch.pid] = true
			if !strings.HasPrefix(ch.stat, "Z") && isLongRunningCmd(ch.args) {
				return true
			}
			queue = append(queue, ch.pid)
		}
	}
	return false
}

// prCheck is a PR's merge and CI state as Watch checks it.
type prCheck struct {
	number   int
	done     bool // conclusive: GitHub knew whether it merges
	conflict bool
	noChecks bool
}

// ghPR asks gh for the PR at url's state, mergeability and checks; tests replace it.
var ghPR = func(url string) ([]byte, error) {
	return sidebar.RunGH("", "pr", "view", url, "--json", "state,mergeable,statusCheckRollup")
}

// checkPR checks pr, the worker's open PR as its pane last looked it up in dir. A repo without GitHub
// Actions workflows (found from dir up to its checkout's root) is expected to have no checks.
func checkPR(pr sidebar.PR, dir string) (prCheck, error) {
	out, err := ghPR(pr.URL)
	if err != nil {
		return prCheck{}, err
	}
	var v struct {
		State     string            `json:"state"`
		Mergeable string            `json:"mergeable"`
		Checks    []json.RawMessage `json:"statusCheckRollup"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return prCheck{}, fmt.Errorf("gh pr view %s: %w", pr.URL, err)
	}
	if v.State != "OPEN" {
		return prCheck{done: true}, nil
	}
	// UNKNOWN: GitHub is still working it out
	return prCheck{number: pr.Number, done: v.Mergeable != "UNKNOWN", conflict: v.Mergeable == "CONFLICTING",
		noChecks: len(v.Checks) == 0 && hasWorkflows(dir)}, nil
}

// hasWorkflows reports a .github/workflows directory in dir or above it, up to the checkout's root (.git).
func hasWorkflows(dir string) bool {
	for {
		if fi, err := os.Stat(filepath.Join(dir, ".github", "workflows")); err == nil && fi.IsDir() {
			return true
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// prune drops the health of workers gone: in known, read before the panes were listed, not in live, the sessions
// listed, and unchanged since. One changed may be of a worker started after the listing, its prompt open.
func (s *state) prune(known map[string]*health, live map[string]bool) {
	for name, was := range known {
		if h := s.Workers[name]; !live[name] && h != nil && *h == *was {
			delete(s.Workers, name)
		}
	}
}

// observe updates the workers' health with one round's sights and queues their notes: stuck (no progress
// while working, an unanswered decision), a repeat of an unanswered question, high context. It returns the notes
// holding this round, for the panes (OptNote): a stuck note each round it holds, so its minutes stay current, though
// queued once. A worker that is itself a boss queues only the notes up reports. It sets stuckFrom in sights.
func (s *state) observe(now time.Time, sights []sight) []Note {
	var holding []Note
	for i, w := range sights {
		queue := func(n Note) {
			n.Key = n.Kind + "\x00" + n.Key
			holding = append(holding, n)
			if w.Herd == "" || up(n.Kind) {
				s.add(n, now)
			}
		}
		h := s.health(w.Session)
		if w.waitEnd != 0 {
			h.WaitEnd = w.waitEnd
		}
		if w.page != "" && w.page == h.Page {
			if w.prompt {
				// A tool run alongside ended, which records the worker at work, its prompt still open
				w.trusted, w.WaitingFor, w.Since = agent.Waiting, agent.PermissionPrompt, h.Page
			} else {
				if h.Handed == h.Page {
					h.Handed = ""
				}
				h.Page = ""
			}
		}
		stuck := func(text, key string, handed bool) {
			n := Note{Worker: w.Session, Kind: Stuck, Text: text, Key: Stuck + "\x00" + key, Outside: w.Outside != "", Handed: handed}
			if handed {
				// The Manager gone later, the boss gets the plain note
				n.Key += "\x00handed"
			}
			holding = append(holding, n)
			if h.Stuck != n.Key && s.add(n, now) {
				h.Stuck = n.Key
			}
		}
		since := time.Unix(unix(w.Since), 0)
		switch {
		case w.trusted == agent.Working:
			if w.screen != h.Screen {
				h.Screen, h.ScreenAt = w.screen, now.Unix()
			}
			progress := time.Unix(max(unix(w.Active), unix(w.Since), h.ScreenAt, h.WaitEnd), 0)
			if quiet := now.Sub(progress); quiet >= StuckWorking && !(w.waiting && w.parked) && !w.activeCmd {
				sights[i].stuckFrom = progress.Unix()
				text := "no progress for " + Span(quiet)
				if w.parked {
					text += ", waiting on its background tasks"
				}
				stuck(text, "working"+strconv.FormatInt(progress.Unix(), 10), false)
			}
		case unix(w.Since) == 0:
			// No stretch to time
		case agent.Deciding(w.trusted, w.WaitingFor) && agent.UserAnswers(w.Answers, w.Question) != "":
			// The user has it: notifyStuckDecisions reminds them, not the boss
		case agent.Deciding(w.trusted, w.WaitingFor):
			held := now.Sub(since)
			if held < StuckDecision && !h.pageOver(w.Since, now) {
				break
			}
			// Handed to the Manager, still there: it asks; else the boss relays it, and keeps it
			if !w.managed && h.Handed == w.Since {
				h.Handed = ""
			}
			handed := w.managed && h.Handed == w.Since
			if held >= StuckDecision {
				stuck("waiting on a decision for "+Span(held)+", unanswered", w.trusted+w.Since, handed)
				break
			}
			text := fmt.Sprintf("still not answered on the /manager page after %ds", int(held.Seconds()))
			if !handed {
				text += ": ask the user now"
			}
			stuck(text, pageStuck+w.Since, handed)
		case resting(w.trusted, w.WaitingFor) && !w.waiting:
			kind, text, _ := strings.Cut(w.Note, ": ")
			text, _ = sidebar.Unanswered(text)
			recorded := h.Question != "" && text == h.Question
			if kind == Asks && text != "" && !recorded {
				// Its question never reached this box (asked while the inbox was off, or before the boss reopened): now it
				// does. Not held for the pane, which has the note: a prompt since clears it there
				if n := (Note{Worker: w.Session, Kind: Asks, Text: text, Key: Asks + "\x00" + text, Outside: w.Outside != ""}); w.Herd == "" || up(n.Kind) {
					s.add(n, now)
				}
				h.Question, h.AskedAt, h.Reminded = text, now.Unix(), 0
			} else if asked := now.Sub(time.Unix(h.AskedAt, 0)); (kind == Asks && recorded || h.Question != "" && sidebar.HealthNote(kind)) && asked >= AskAgain<<h.Reminded {
				// Still its question: its note, or a health note that took its place (an answer clears both)
				// Past several (rounds missed while it worked or the previews were closed): one repeat
				for asked >= AskAgain<<h.Reminded {
					h.Reminded++
				}
				queue(Note{Worker: w.Session, Kind: Asks, Text: h.Question + " (unanswered for " + Span(asked) + ")", Key: h.Question + strconv.Itoa(h.Reminded),
					Outside: w.Outside != ""})
			}
		}
		if h.Screen != "" && w.trusted != agent.Working {
			h.Screen, h.ScreenAt = "", 0
		}
		used, err := strconv.Atoi(w.Context)
		switch {
		case err != nil || used < ContextFull:
			h.Full = false
		case !h.Full:
			h.Full = true
			// Keyed by the time: a climb back to the same share is a new note
			queue(Note{Worker: w.Session, Kind: Context, Text: strconv.Itoa(used) + "% used", Key: strconv.FormatInt(now.Unix(), 10), Outside: w.Outside != ""})
		}
	}
	return holding
}

// pageOver reports the wait since as one the page had first (pageFirst), PageWait old by now.
func (h *health) pageOver(since string, now time.Time) bool {
	return h != nil && h.Page != "" && h.Page == since && now.Sub(time.Unix(unix(since), 0)) >= PageWait
}

// observePR records worker's PR check for its idle stretch since (once conclusive) and queues its note: a
// stuck note when the PR has merge conflicts or no CI, Outside when outside. ok reports a note.
func (s *state) observePR(now time.Time, worker, since string, outside bool, pr prCheck) (n Note, ok bool) {
	if !pr.done {
		// A conflict found after an early no-CI note would share its key
		return Note{}, false
	}
	h := s.health(worker)
	h.PRChecked = since
	var issues []string
	if pr.conflict {
		issues = append(issues, "merge conflicts")
	}
	if pr.noChecks {
		issues = append(issues, "no CI checks")
	}
	if len(issues) == 0 {
		return Note{}, false
	}
	idle := now.Sub(time.Unix(unix(since), 0))
	n = Note{Worker: worker, Kind: Stuck, Text: fmt.Sprintf("idle for %s, PR #%d has %s", Span(idle), pr.number, strings.Join(issues, " and ")),
		Key: Stuck + "\x00pr" + since, Outside: outside}
	if h.Stuck != n.Key && s.add(n, now) {
		h.Stuck = n.Key
	}
	return n, true
}

// setStuckSince records w's stuckFrom on its pane for dev serve's page, or clears it, when it changed.
func setStuckSince(c *tmux.Client, w sight) error {
	if unix(w.StuckSince) == w.stuckFrom {
		return nil
	}
	if w.stuckFrom == 0 {
		_, err := c.Run("set-option", "-pu", "-t", w.Pane, control.OptStuckSince)
		return err
	}
	_, err := c.Run("set-option", "-p", "-t", w.Pane, control.OptStuckSince, strconv.FormatInt(w.stuckFrom, 10))
	return err
}

// Watch runs from the boss session pane is in (its previews): it tries its own and its workers' turns a model outage
// ended again (retryOutages), resumes the boss's workers whose rate
// limit reset (resume; a worker that is a boss without a resumed note), wakes those whose planned wait ended (wake), checks on its workers (see state.observe) and queues their notes, also recording them on the worker's pane (OptNote), then delivers
// the inbox if the coordinator is ready and notes are due (Box.Due). Notes that waited for the coordinator to go idle
// with an empty input box, or out the collect window, get there this way too. Last, as gh may be slow, it checks the open PRs of workers idle
// StuckIdlePR (see checkPR), once per idle stretch, and delivers what they find, then looks up the PRs its to do
// items link to (lookupList), and queues and delivers its to do notes (nudgeList); the manager's then those of the
// closed bosses' lists (lookupClosed).
func Watch(c *tmux.Client, clk control.Clock, pane string) error {
	b, ok, err := Here(c, pane)
	if err != nil {
		return err
	}
	retried, self, retryErr := retryOutages(c, clk, pane, ok)
	if self {
		// Its inbox goes with the retry's own hook, not as a second prompt behind it: the rest waits a round
		return retryErr
	}
	if !ok {
		// Its inbox off: its board still shows its list
		manager, err := lookupList(c, pane, clk.Now())
		err = errors.Join(retryErr, err, expirePane(c, pane, clk.Now()))
		if manager {
			err = errors.Join(err, lookupClosed(c, clk.Now()))
		}
		return err
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{session_id}")
	if err != nil {
		return errors.Join(retryErr, err)
	}
	id := strings.TrimSpace(out)
	known, err := b.Box.workers() // before the panes, for prune
	if err != nil {
		return errors.Join(retryErr, err)
	}
	rows, err := tmux.Query[paneRow](c, "list-panes", "-a")
	if err != nil {
		return errors.Join(retryErr, err)
	}
	now := clk.Now()
	mates := teammates(rows)
	live := map[string]bool{}
	var sights []sight
	var due []paneRow // idle workers whose PR to check
	dropPage := map[string]string{}
	m, managed, err := managerOver(c, b)
	errs := []error{retryErr, err}
	// Codex and agy run no hook before their first prompt
	socket, err := Socket(c)
	if err == nil {
		err = errors.Join(b.pull(now), b.recoverRelays(socket, now))
	}
	errs = append(errs, err)
	var (
		psLoaded bool
		psTree   map[string][]procEntry
	)
	procs := func() map[string][]procEntry {
		if !psLoaded {
			psLoaded = true
			if out, err := paneProcesses(); err == nil {
				psTree = parseProcTree(string(out))
			}
		}
		return psTree
	}
	for _, r := range rows {
		if !sidebar.Names(r.StartedBy, id, b.Name, true) && !(b.Name == Manager && r.StartedBy == "" && r.Herd != "" && r.Session != Manager && r.InboxOff != "off") {
			continue
		}
		live[r.Session] = true
		r.State, r.WaitingFor = agent.OnPageState(r.State, r.WaitingFor, r.Answers, r.Question)
		w := sight{paneRow: r, trusted: agent.Trusted(r.State, r.StateCmd, r.Command), managed: managed}
		if mates[r.Pane] || w.trusted == "" || retried[r.Pane] {
			continue
		}
		// A planned wait set since a rate limit holds its resume back until the wait's time
		if pw := wait.FromOptions(r.WaitUntil, r.WaitReason); r.ResumeAt != "" && !(pw.Held() && !pw.Due(now)) {
			resumed, err := resume(c, clk, r)
			if resumed {
				n := Note{Worker: r.Session, Kind: Resumed, Text: "its rate limit reset, dev sent it: continue", Key: Resumed + "\x00" + r.ResumeAt,
					Outside: r.Outside != ""}
				if r.Herd == "" || up(n.Kind) {
					if _, err := b.Box.Add(n, now); err != nil {
						return err
					}
				}
				errs = append(errs, setNote(c, r.Pane, n.Summary()))
			}
			if err != nil && !strings.Contains(err.Error(), "can't find pane") {
				// The boss was told dev resumes it
				n := Note{Worker: r.Session, Kind: Failed, Text: clean("resuming it after its rate limit: " + err.Error()), Key: Failed + "\x00resume" + r.ResumeAt,
					Outside: r.Outside != ""}
				if _, err := b.Box.Add(n, now); err != nil {
					return err
				}
			}
			if resumed || err != nil {
				continue
			}
		}
		if r.WaitUntil != "" {
			wt := wait.FromOptions(r.WaitUntil, r.WaitReason)
			woke, held, err := wake(c, clk, r)
			if woke {
				n := Note{Worker: r.Session, Kind: Resumed, Text: "its wait " + wt.Phrase(now) + " ended, dev sent it: continue",
					Key: Resumed + "\x00wait" + r.WaitUntil, Outside: r.Outside != ""}
				if r.Herd == "" || up(n.Kind) {
					if _, err := b.Box.Add(n, now); err != nil {
						return err
					}
				}
				errs = append(errs, setNote(c, r.Pane, n.Summary()))
				continue
			}
			if err != nil && strings.Contains(err.Error(), "can't find pane") {
				continue
			}
			if err != nil {
				n := Note{Worker: r.Session, Kind: Failed, Text: clean("waking it after its planned wait: " + err.Error()), Key: Failed + "\x00wait" + r.WaitUntil,
					Outside: r.Outside != ""}
				if _, err := b.Box.Add(n, now); err != nil {
					return err
				}
			}
			w.waiting = held
			if !held && w.trusted == agent.Working && wt.Due(now) {
				w.waitEnd = wt.Until.Unix()
			}
		}
		var shot string
		var captured bool
		if h := known[r.Session]; h != nil && h.Page != "" && agent.ClaudeCommand(r.Command) && !agent.Deciding(w.trusted, r.WaitingFor) {
			// After known: the prompt of a wait read there was drawn before this look
			var err error
			shot, err = c.Run("capture-pane", "-p", "-t", r.Pane)
			if err != nil && strings.Contains(err.Error(), "can't find pane") {
				continue
			}
			if err != nil {
				return err
			}
			captured = true
			w.page, w.prompt = h.Page, screen.ClaudeState(shot) == ""
		}
		held := now.Sub(time.Unix(unix(r.Since), 0))
		switch {
		case w.trusted == agent.Working:
			if !captured {
				var err error
				shot, err = c.Run("capture-pane", "-p", "-t", r.Pane)
				if err != nil && strings.Contains(err.Error(), "can't find pane") {
					continue
				}
				if err != nil {
					return err
				}
			}
			if (agent.ClaudeCommand(r.Command) && screen.ClaudeInterrupted(shot)) || (agent.AgyCommand(r.Command) && screen.AgyInterrupted(shot)) {
				// Esc (for agy also a declined permission prompt) ended its turn, which fired no hook: the check
				// records it idle, moving @agent_since
				st, err := control.ReadChecked(c, r.Pane)
				if err != nil && strings.Contains(err.Error(), "can't find pane") {
					continue
				}
				if err != nil {
					return err
				}
				if st.Since != r.Since {
					continue
				}
			}
			if agent.CodexCommand(r.Command) {
				// Codex runs no Stop hook when a usage limit stops a turn mid-work
				stopped, err := handleCodexRateLimit(c, b, r, shot, now)
				if err != nil && !strings.Contains(err.Error(), "can't find pane") {
					errs = append(errs, err)
				}
				if stopped || err != nil {
					continue
				}
			}
			if agent.AgyCommand(r.Command) {
				// agy fires no hook for its permission prompt: the check its tool call's hook started may have missed it
				asked, err := AgyPermission(c, clk, r.Pane, control.Status{Since: r.Since, Prompts: r.Prompts, Active: r.Active}, shot)
				if err != nil && !strings.Contains(err.Error(), "can't find pane") {
					// Its note may be out: the other workers still get checked
					errs = append(errs, err)
				}
				if asked || err != nil {
					continue
				}
			}
			w.screen = fmt.Sprintf("%x", sha256.Sum256([]byte(screen.Snapshot(shot))))
			w.parked = agent.ClaudeCommand(r.Command) && screen.ClaudeState(shot) == agent.Idle
			if r.PID != "" {
				w.activeCmd = hasActiveLongCommand(procs(), r.PID)
			}
		case unix(r.Since) == 0:
			// No stretch to time
		case agent.Deciding(w.trusted, r.WaitingFor) && (held >= StuckDecision || known[r.Session].pageOver(r.Since, now) || agent.AgyCommand(r.Command)):
			// A dialog answered No or Esc fired no hook: it isn't unanswered (agy's checked every round, not only once stuck)
			st, err := control.ReadChecked(c, r.Pane)
			if err != nil && strings.Contains(err.Error(), "can't find pane") {
				continue // closed since list-panes
			}
			if err != nil {
				return err
			}
			if !agent.Deciding(st.Trusted(), st.WaitingFor) || st.Since != r.Since {
				if h := known[r.Session]; h != nil && h.Page == r.Since {
					dropPage[r.Session] = r.Since
				}
				continue
			}
		case resting(w.trusted, r.WaitingFor):
			if agent.CodexCommand(r.Command) {
				// ReadChecked (from wait or --from) may have stopped it first
				shot, err := c.Run("capture-pane", "-p", "-t", r.Pane)
				if err != nil && strings.Contains(err.Error(), "can't find pane") {
					continue
				}
				if err != nil {
					return err
				}
				stopped, err := handleCodexRateLimit(c, b, r, shot, now)
				if err != nil && !strings.Contains(err.Error(), "can't find pane") {
					errs = append(errs, err)
				}
				if stopped {
					continue
				}
			}
			if !w.waiting && held >= StuckIdlePR && (known[r.Session] == nil || known[r.Session].PRChecked != r.Since) &&
				sidebar.StoredPR(r.PR, r.Path).State == "open" {
				due = append(due, r)
			}
		}
		sights = append(sights, w)
	}
	// A prompt since list-panes clears an asks note (its hook): read it again, so an answered question isn't sent
	for i, w := range sights {
		if kind, _, _ := strings.Cut(w.Note, ": "); kind != Asks {
			continue
		}
		note, err := c.Run("show-options", "-pqv", "-t", w.Pane, OptNote)
		if err != nil && !strings.Contains(err.Error(), "can't find pane") {
			return err
		}
		sights[i].Note = strings.TrimSpace(note)
	}
	var holding []Note
	if err := b.Box.update(func(s *state) error {
		s.prune(known, live)
		for session, since := range dropPage {
			if h := s.Workers[session]; h != nil && h.Page == since {
				if h.Handed == since {
					h.Handed = ""
				}
				h.Page = ""
			}
		}
		holding, s.Watched, s.Watcher = s.observe(now, sights), now.Unix(), os.Getpid()
		return nil
	}); err != nil {
		return err
	}
	panes := map[string]string{}
	for _, w := range sights {
		panes[w.Session] = w.Pane
	}
	for _, n := range holding {
		if strings.HasPrefix(n.Key, Stuck+"\x00"+pageStuck) {
			continue // the pane keeps what the prompt asks, for notifyStuckDecisions
		}
		if err := setNote(c, panes[n.Worker], n.Summary()); err != nil && !strings.Contains(err.Error(), "can't find pane") {
			errs = append(errs, err)
		}
	}
	for _, w := range sights {
		if err := setStuckSince(c, w); err != nil && !strings.Contains(err.Error(), "can't find pane") {
			errs = append(errs, err)
		}
	}
	errs = append(errs, notifyStuckDecisions(c, sights, now))
	if managed {
		errs = append(errs, remindManager(c, clk, b, m, holding))
	}
	if b.Name == Manager && socket != "" {
		// A note queued for it as closed while it started (after its start's drain) still reaches it
		if p, perr := pendingPath(socket, Manager); perr != nil {
			errs = append(errs, perr)
		} else if havePending(p) {
			errs = append(errs, drainPending(c, pane))
		}
	}
	errs = append(errs, firstRest(c, clk, b, rows), deliverPending(c, clk, b))
	if len(due) > 0 {
		errs = append(errs, checkPRs(c, clk, b, due))
	}
	// Its rules' ticks first, told below; a failure doesn't hold up the lookups or notes
	errs = append(errs, expirePane(c, pane, now))
	manager, err := lookupList(c, pane, now)
	if manager {
		// Its own list failing doesn't hold them up
		errs = append(errs, lookupClosed(c, now))
	}
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	queued, err := nudgeList(c, b, pane, live, now)
	if queued {
		err = errors.Join(err, deliverPending(c, clk, b))
	}
	return errors.Join(append(errs, err)...)
}

// handleCodexRateLimit stops a Codex worker showing Codex's usage-limit notice, logs the limit and queues a failed note.
func handleCodexRateLimit(c *tmux.Client, b Boss, r paneRow, shot string, now time.Time) (bool, error) {
	msg, _, hit := screen.CodexRateLimit(shot)
	if !hit {
		return false, nil
	}
	if r.State == agent.Working {
		st, err := control.ReadChecked(c, r.Pane)
		if err != nil {
			if strings.Contains(err.Error(), "can't find pane") {
				return true, nil
			}
			return false, err
		}
		if st.Trusted() == agent.Working {
			return false, nil
		}
	}
	// Without spaces: a resized pane wraps the notice elsewhere
	limit := r.Prompts + ":" + strings.Join(strings.Fields(msg), "")
	if r.CodexLimit == limit {
		return r.State == agent.Working, nil
	}
	reset, hasReset := screen.CodexResetTime(msg, now)
	entry := selector.Entry{Event: "rate_limit", Session: r.Session, Project: r.Project, Agent: agent.Codex}
	if hasReset {
		entry.ResetAt = &reset
	}
	resetPhrase := "reset time unknown"
	if hasReset {
		resetPhrase = "resets " + wait.Clock(reset, now)
	}
	next := nextFallbackForProject(r.Project, "codex", now)
	n := Note{
		Worker:  r.Session,
		Kind:    Failed,
		Text:    fmt.Sprintf("rate_limit (Codex usage limit, %s); next: %s (take over with dev agent start --from %s)", resetPhrase, next, r.Session),
		Key:     Failed + "\x00codex_rate_limit\x00" + limit,
		Outside: r.Outside != "",
	}
	if r.Herd == "" || up(n.Kind) {
		if _, err := b.Box.Add(n, now); err != nil {
			return true, err // not marked: the next round tries again
		}
	}
	logErr := selector.Log(entry)
	_, markErr := c.Run("set-option", "-p", "-t", r.Pane, optCodexLimit, limit)
	paneErr := errors.Join(markErr, setNote(c, r.Pane, n.Summary()))
	if paneErr != nil && strings.Contains(paneErr.Error(), "can't find pane") {
		paneErr = nil
	}
	return true, errors.Join(logErr, paneErr)
}

// optCodexLimit is the pane option with the turn (its prompt count) and the usage-limit notice its boss was told of.
const optCodexLimit = "@dev_codex_limit"

// fallbackTimeout bounds the limit reads for a note's next agent: agy's Stop hook, which waits on them, has 10 s in all.
const fallbackTimeout = 4 * time.Second

// nextFallbackForProject is selector.NextFallback with project's config and the quota left in its other pools.
func nextFallbackForProject(project, exhaustedPool string, now time.Time) string {
	path, err := config.DefaultPath()
	if err != nil {
		return "unknown (" + err.Error() + ")"
	}
	projects, err := config.Load(path, nil)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "unknown (" + err.Error() + ")"
	}
	p, _ := config.Find(projects, project)
	allowed, aerr := selector.Allowed(p.Agents)
	cfg, err := config.Selector(path)
	if err := errors.Join(aerr, err); err != nil {
		return "unknown (" + err.Error() + ")"
	}
	models, minPct := config.MergeModels(cfg.Models, p.Models), cfg.QuotaThreshold()
	stateDir, _ := config.StateDir()
	// Don't re-probe the pool that just hit its limit
	var probeAllowed []string
	for _, a := range allowed {
		if exhaustedPool == "codex" && a == "codex" {
			continue
		}
		probeAllowed = append(probeAllowed, a)
	}
	snap := &selector.QuotaSnapshot{FetchedAt: now, Pools: map[string]selector.PoolQuota{}}
	if len(probeAllowed) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), fallbackTimeout)
		defer cancel()
		snap, _ = selector.ReadQuota(ctx, selector.QuotaReader{
			StateDir:        stateDir,
			Allowed:         probeAllowed,
			MinRemainingPct: minPct,
			Now:             now,
		})
	}
	snap.Pools[exhaustedPool] = selector.PoolQuota{RemainingPct: 0, Known: true}
	return selector.NextFallback(exhaustedPool, allowed, models, snap, minPct, now)
}

// listLookups caps the PR lookups of to do items one watch makes: gh takes up to a second each.
const listLookups = 2

// viewPR looks a to do item's PR up; tests replace it.
var viewPR = sidebar.ViewPR

// lookupList looks up the PRs the boss's open to do items link to, those not looked up within todo.LookupTTL, at
// most listLookups; a failed lookup is kept on its item, not reported, as gh may be down for long. None for a pane
// not in a boss session. manager reports the manager's list, failed or not: it owns the closed bosses' (lookupClosed).
func lookupList(c *tmux.Client, pane string, now time.Time) (manager bool, err error) {
	s, err := todo.ForPane(c, pane)
	if errors.Is(err, todo.ErrNotBoss) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.Boss() == sidebar.Manager, s.Lookup(now, todo.LookupTTL, listLookups, viewPR)
}

// expire ticks the items of list s whose --ends dev's state shows over (todo.Store.Expire).
func expire(c *tmux.Client, s todo.Store, now time.Time) error {
	_, err := s.Expire(now, func() ([]todo.Start, error) { return todo.Starts(c) })
	return err
}

// lookupClosed ticks the closed bosses' lists' --ends items dev's state shows over, and looks up their PRs as lookupList
// does, at most listLookups across them, so a merged PR shows on its item rather than only boss closed, and a --done-on
// item ticks. A list not read is skipped: the board shows why.
func lookupClosed(c *tmux.Client, now time.Time) error {
	lists, err := todo.Closed(c, now)
	if err != nil {
		return err
	}
	left := listLookups
	view := func(url string) (sidebar.PRView, error) {
		left--
		return viewPR(url)
	}
	var errs []error
	for _, l := range lists {
		if l.Err == nil {
			errs = append(errs, expire(c, l.Store, now))
		}
	}
	for _, l := range lists {
		// Lookup's limit 0 is no limit
		if left <= 0 {
			break
		}
		if l.Err == nil {
			errs = append(errs, l.Store.Lookup(now, todo.LookupTTL, left, view))
		}
	}
	return errors.Join(errs...)
}

// nudgeList queues a note for each item on the boss's list that ticked by itself on its PR's move or by its --ends,
// and each it should re-check (todo.Store.Nudges; live is its workers' sessions); queued reports any. An --until tick
// and a withdrawn clear offer wait for the boss's next reminder. None for a pane not in a boss session. Run only with its inbox on: with it off, a tick waits for the
// boss's next start or /clear, and no re-check note goes out.
func nudgeList(c *tmux.Client, b Boss, pane string, live map[string]bool, now time.Time) (queued bool, err error) {
	s, err := todo.ForPane(c, pane)
	if errors.Is(err, todo.ErrNotBoss) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Taken and told only once queued: a failed queue leaves them for the next watch
	add := func(n Note) error {
		_, err := b.Box.Add(n, now)
		return err
	}
	// A withdrawn clear offer (Rule, no Ends) waits for the reminder: a note would start the manager's turn for nothing
	ticked, err := s.TakeTicked(now, func(t todo.Ticked) bool { return t.PR != 0 || t.Ends != "" }, func(ts []todo.Ticked) error {
		for _, t := range ts {
			if err := add(Note{Kind: ToDo, Text: t.String(), Key: tickKey}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	nudges, err := s.Nudges(now, func() ([]todo.Session, error) {
		var ws []todo.Session
		for name := range live {
			ws = append(ws, todo.Session{ID: name, Name: name})
		}
		return ws, nil
	}, func(ns []todo.Nudge) error {
		for _, n := range ns {
			if err := add(Note{Kind: ToDo, Text: n.String()}); err != nil {
				return err
			}
		}
		return nil
	})
	return len(ticked)+len(nudges) > 0, err
}

// tickKey marks a ToDo note of an item ticked by itself: off the list, so no reminder repeats it.
const tickKey = "ticked"

// firstRest records b's Codex or agy coordinator idle once its input box shows, when it has no state yet: neither runs
// a hook before its first turn, and nothing waited for the box of a boss opened attached, so its notes would wait for
// the user's first prompt. Any other screen (trust, login) is left for a later round.
func firstRest(c *tmux.Client, clk control.Clock, b Boss, rows []paneRow) error {
	if !slices.ContainsFunc(rows, func(r paneRow) bool {
		return r.Session == b.Name && (agent.CodexCommand(r.Command) || agent.AgyCommand(r.Command)) && agent.Trusted(r.State, r.StateCmd, r.Command) == ""
	}) {
		return nil
	}
	a, err := control.Resolve(c, b.Name)
	if control.NoAgent(err) || err == nil && a.State != "" {
		return nil
	}
	if err != nil {
		return err
	}
	// Its start checked that its hooks run; no timeout: one look, and for Codex's box its settling
	switch kind := coordinatorKind(c, a.Pane); {
	case kind == agent.Codex && a.Label == "Codex":
		_, err = control.CodexReady(c, clk, a.Pane, "", 0)
	case kind == agent.Agy && a.Label == "Agy":
		_, err = control.AgyReady(c, clk, a.Pane, false, true, 0)
	}
	return err
}

// deliverPending delivers b's inbox when notes other than quiet ones wait, once due.
func deliverPending(c *tmux.Client, clk control.Clock, b Boss) error {
	if pending, err := b.Box.Pending(); !pending || err != nil {
		return err
	}
	return Deliver(c, clk, b)
}

// checkPRs checks the open PRs of due, idle workers' panes, and queues and delivers their notes; a result
// counts only while its worker still rests in the same idle stretch. A failed check is taken as done, so
// a gh that is down costs one try per stretch.
func checkPRs(c *tmux.Client, clk control.Clock, b Boss, due []paneRow) error {
	var errs []error
	queued := false
	for _, r := range due {
		pr, err := checkPR(sidebar.StoredPR(r.PR, r.Path), r.Path)
		if err != nil {
			errs = append(errs, err)
			pr = prCheck{done: true}
		}
		out, err := c.Run("display-message", "-p", "-t", r.Pane, tmux.Format[paneRow]())
		if err != nil && strings.Contains(err.Error(), "can't find pane") {
			continue
		}
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		cur, err := tmux.Parse[paneRow](out)
		if err != nil || len(cur) != 1 {
			return errors.Join(append(errs, err, fmt.Errorf("inbox: %d rows for %s", len(cur), r.Pane))...)
		}
		if st := agent.Trusted(cur[0].State, cur[0].StateCmd, cur[0].Command); !resting(st, cur[0].WaitingFor) || cur[0].Since != r.Since {
			continue
		}
		var n Note
		var ok bool
		if err := b.Box.update(func(s *state) error {
			n, ok = s.observePR(clk.Now(), r.Session, r.Since, r.Outside != "", pr)
			return nil
		}); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !ok {
			continue
		}
		queued = true
		if err := setNote(c, r.Pane, n.Summary()); err != nil && !strings.Contains(err.Error(), "can't find pane") {
			errs = append(errs, err)
		}
	}
	if queued {
		errs = append(errs, deliverPending(c, clk, b))
	}
	return errors.Join(errs...)
}

// remindManager queues in the Manager's inbox, once each, the stuck notes of decisions handed to it (handOver) that
// still wait, and delivers them: the page didn't get the answer (PageWait), or the Manager may have lost the first note to
// a /clear. Not while a note that has it ask still waits there: the Manager would get the one dialog twice.
func remindManager(c *tmux.Client, clk control.Clock, b, m Boss, holding []Note) error {
	directOnly := coordinatorKind(c, tmux.SessionTarget(Manager)) == agent.Codex
	queued := false
	for _, n := range holding {
		if n.Kind != Stuck || !n.Handed {
			continue
		}
		n.Handed, n.Of, n.DirectOnly = false, b.Name, directOnly
		var added bool
		if err := m.Box.update(func(s *state) error {
			if !slices.ContainsFunc(s.Notes, func(q Note) bool { return q.Worker == n.Worker && q.Of != "" && !q.OnPage }) {
				added = s.add(n, clk.Now())
			}
			return nil
		}); err != nil {
			return err
		}
		queued = queued || added
	}
	if !queued {
		return nil
	}
	return Deliver(c, clk, m)
}

// notifyUnanswered sends the 3-minute fallback Mac notification for an unanswered decision; tests replace it.
var notifyUnanswered = notify.Unanswered

// notifyStuckDecisions notifies, once per stretch (@dev_notify_since), for each worker whose decision stayed open StuckDecision.
func notifyStuckDecisions(c *tmux.Client, sights []sight, now time.Time) error {
	bundleID := os.Getenv("__CFBundleIdentifier")
	var errs []error
	for _, w := range sights {
		if !agent.Deciding(w.trusted, w.WaitingFor) || unix(w.Since) == 0 || w.NotifySince == w.Since {
			continue
		}
		held := now.Sub(time.Unix(unix(w.Since), 0))
		if held < StuckDecision {
			continue
		}
		open, err := stillOpen(c, w.Pane, w.Since, control.Status{Command: w.Command, State: w.State, StateCmd: w.StateCmd, WaitingFor: w.WaitingFor, Since: w.Since})
		if open {
			err = notifyUnanswered(c, w.Pane, w.Since, w.Since, unansweredText(w.Note, held), bundleID)
		}
		if err != nil && !errors.Is(err, notify.ErrInView) && !strings.Contains(err.Error(), "can't find pane") {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// unansweredText is the fallback notification of a decision open for held, with what it asks when note (OptNote) has it.
func unansweredText(note string, held time.Duration) string {
	if detail, ok := strings.CutPrefix(note, Decision+": "); ok && detail != "" {
		return "Unanswered (" + Span(held) + "): " + detail
	}
	return "Waiting on a decision for " + Span(held) + ", unanswered"
}

// notifyFailed and notifyLater are notify's; tests replace them.
var (
	notifyFailed = notify.Failed
	notifyLater  = notify.Later
)

// heldAgain is how soon a held back notification that couldn't go out is checked again; heldResume a failure dev is to
// resume, as the boss that would do it may close.
const (
	heldAgain  = time.Minute
	heldResume = 10 * time.Minute
)

// NotifyHeld sends h's fallback notification when the user is still needed: its decision is open, or its failure had
// no prompt since. With its pane in view, a resume ahead or an error it sets the timer again; if re-arming fails for a
// non-in-view failure, it notifies immediately so the failure isn't lost.
func NotifyHeld(c *tmux.Client, clk control.Clock, h notify.Held, bundleID string) error {
	again, err := notifyHeld(c, clk.Now(), h, bundleID)
	if err != nil && strings.Contains(err.Error(), "can't find pane") {
		return nil
	}
	inView := errors.Is(err, notify.ErrInView)
	switch {
	case inView:
		again, err = heldAgain, nil
	case err != nil:
		again = heldAgain
	}
	if again == 0 {
		return nil
	}
	lerr := notifyLater(c, h, again, bundleID)
	if lerr != nil && h.Failed != "" && !inView {
		return errors.Join(err, lerr, notifyFailed(c, h.Pane, h.Failed, bundleID))
	}
	return errors.Join(err, lerr)
}

// notifyHeld is NotifyHeld without the next timer; again is set while a resume is ahead.
func notifyHeld(c *tmux.Client, now time.Time, h notify.Held, bundleID string) (again time.Duration, err error) {
	st, err := control.ReadChecked(c, h.Pane)
	if err != nil {
		return 0, err
	}
	if h.Failed != "" {
		if !resting(st.Trusted(), st.WaitingFor) || st.Prompts != h.Prompts || st.Session != h.Session {
			return 0, nil
		}
		ahead, err := resumeAhead(c, h.Pane, now)
		if !ahead && err == nil && outageError(h.Failed) {
			ahead, err = wakeAhead(c, h.Pane, now)
		}
		if err != nil {
			return 0, err
		}
		if ahead {
			return heldResume, nil
		}
		return 0, notifyFailed(c, h.Pane, h.Failed, bundleID)
	}
	open, err := stillOpen(c, h.Pane, h.Since, st)
	if !open || err != nil {
		return 0, err
	}
	note, err := c.Run("show-options", "-pqv", "-t", h.Pane, OptNote)
	if err != nil {
		return 0, err
	}
	return 0, notifyUnanswered(c, h.Pane, h.Since, st.Since, unansweredText(strings.TrimSpace(note), now.Sub(time.Unix(unix(h.Since), 0))), bundleID)
}

// wakeAhead reports a planned wait's wake on pane still to come (resumeGrace past its time), with a boss there to wake it.
func wakeAhead(c *tmux.Client, pane string, now time.Time) (bool, error) {
	r, err := tmux.Display[struct {
		Until  string `tmux:"@dev_wait_until"`
		Reason string `tmux:"@dev_wait_reason"`
	}](c, pane)
	if w := wait.FromOptions(r.Until, r.Reason); err != nil || !w.Held() || w.Due(now.Add(-resumeGrace)) {
		return false, err
	}
	_, _, ok, err := BossOf(c, pane)
	return ok, err
}

// NoticeOpen reports whether the matter of pane's last notification, a failure when failed, still waits for the user.
// What it can't tell counts as open.
func NoticeOpen(c *tmux.Client, pane string, failed bool) (bool, error) {
	st, err := control.ReadChecked(c, pane)
	if err != nil {
		return true, err
	}
	trusted := st.Trusted()
	if trusted == "" {
		// Ended, or another program in front of the agent for now
		return st.State != "", nil
	}
	marks, err := tmux.Display[struct {
		Notified string `tmux:"@dev_notify_since"`  // notify.OptNotifiedSince
		Failed   string `tmux:"@dev_notify_failed"` // notify.OptFailedAt
	}](c, pane)
	if err != nil {
		return true, err
	}
	rests := resting(trusted, st.WaitingFor)
	if failed {
		return rests && (marks.Failed == "" || marks.Failed == notify.Turn(st.Prompts, st.Session)), nil
	}
	if rests {
		return marks.Notified == "" || marks.Notified == st.Since, nil // Claude's idle reminder, if nothing came since
	}
	deciding, codex := agent.Deciding(trusted, st.WaitingFor), agent.CodexCommand(st.Command)
	if codex || !deciding && agent.ClaudeCommand(st.Command) {
		open, err := dialogShown(c, pane, deciding, codex)
		return open || err != nil, err
	}
	return deciding, nil
}

// stillOpen reports the decision that came to pane at since as open, by st and, where the hooks can't tell, its screen.
func stillOpen(c *tmux.Client, pane, since string, st control.Status) (bool, error) {
	deciding := agent.Deciding(st.Trusted(), st.WaitingFor)
	claude, codex := agent.ClaudeCommand(st.Command), agent.CodexCommand(st.Command)
	if deciding && st.Since != since {
		return false, nil // a newer one, with its own timer
	}
	if st.Trusted() == agent.Working && (claude || codex) {
		// A tool run alongside may have ended while the dialog was open
		held, err := c.Run("show-options", "-pqv", "-t", pane, notify.OptHeld)
		if err != nil || strings.TrimSpace(held) != since {
			return false, err
		}
	} else if !deciding || !codex {
		return deciding, nil
	}
	// A deciding Codex too: it runs no hook on an approval, only once the command ends
	return dialogShown(c, pane, deciding, codex)
}

// PermissionOpen reports whether pane shows a permission prompt, not a question, by st and its question record and, where
// the hooks can't tell, its screen.
func PermissionOpen(c *tmux.Client, pane, question string, st control.Status) (bool, error) {
	q, recorded := agent.ParseQuestion(question)
	deciding, working := agent.Deciding(st.Trusted(), st.WaitingFor), st.Trusted() == agent.Working
	claude, codex := agent.ClaudeCommand(st.Command), agent.CodexCommand(st.Command)
	switch {
	case deciding && (q.Tool == agent.AskUserQuestion || q.Tool == agent.OpenCodeAsk && len(q.Questions) > 0):
		return false, nil
	case deciding && (claude || codex) && time.Since(time.Unix(unix(st.Since), 0)) > permissionGrace:
		return dialogShown(c, pane, true, codex) // no hook tells of one declined, nor of one Codex runs
	case working && agent.AgyCommand(st.Command): // none tells of its prompts
		shot, err := c.Run("capture-pane", "-p", "-t", pane)
		if err != nil {
			return false, err
		}
		_, _, _, open := screen.AgyPermission(shot)
		return open, nil
	case working && (codex || claude && recorded && q.Tool != agent.AskUserQuestion): // Codex's hooks record no question
		return dialogShown(c, pane, false, codex) // a tool run alongside may have ended meanwhile
	}
	return deciding, nil
}

// permissionGrace is how long a prompt counts as open by its record alone: its dialog may not be drawn yet.
const permissionGrace = 2 * time.Second

// dialogShown reports a decision's dialog open on the screen of a Claude or Codex pane, deciding by its state or not.
func dialogShown(c *tmux.Client, pane string, deciding, codex bool) (bool, error) {
	shot, err := c.Run("capture-pane", "-p", "-e", "-t", pane)
	if err != nil {
		return false, err
	}
	// A dialog takes the input box's place
	if codex && screen.CodexBox(shot) || !codex && screen.ClaudeState(shot) != "" {
		return false, nil
	}
	// Past waiting, a screen without the box isn't enough: its choices show too, also with the dialog's top scrolled off
	return deciding || slices.ContainsFunc(screen.Plain(strings.Split(shot, "\n")), func(l string) bool {
		return screen.AsksChoice(strings.TrimLeft(l, "❯› "))
	}), nil
}
