package closelist

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
)

type history struct {
	At       time.Time
	Sessions map[string]observation
}

func (h history) sameRest(r observation, now time.Time) bool {
	last := h.Sessions[r.Session]
	gap := now.Sub(h.At)
	// Don't turn missed rounds (e.g. overnight sleep) into observations.
	return gap >= 0 && gap < 2*Interval && (gap >= Interval || last.Confirmed) &&
		last.Identity == r.Identity && last.Prompts == r.Prompts && last.Sent == r.Sent && last.IdleSince.Equal(r.IdleSince) && last.Verdict != failed
}

// The switch: with off serve checks nothing, list (the default) only lists and tells, on also closes what would close.
const (
	off  = "off"
	list = "list"
	on   = "on"
)

func mode() (string, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return "", err
	}
	settings := struct {
		Mode string `toml:"auto_close"`
	}{list}
	md, err := toml.DecodeFile(filepath.Join(filepath.Dir(path), "config.toml"), &settings)
	if errors.Is(err, fs.ErrNotExist) {
		return list, nil
	}
	if err != nil {
		return "", err
	}
	for _, k := range md.Undecoded() {
		if k[len(k)-1] == "auto_close" {
			return "", errors.New("auto_close belongs at the top of config.toml")
		}
	}
	if !slices.Contains([]string{off, list, on}, settings.Mode) {
		return "", errors.New("auto_close must be off, list or on")
	}
	return settings.Mode, nil
}

func read(path string) (history, error) {
	var h history
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	err = json.Unmarshal(data, &h)
	return h, err
}

// List previews a check without advancing the schedule or notifying anyone.
func List(c *tmux.Client, now time.Time) ([]Result, error) {
	out := []Result{}
	if err := Each(c, now, func(r Result) { out = append(out, r) }); err != nil {
		return nil, err
	}
	return out, nil
}

// Each is List giving found each session as soon as it is checked: a slow one holds up only those after it.
func Each(c *tmux.Client, now time.Time, found func(Result)) error {
	if _, err := mode(); err != nil {
		return err
	}
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	h, err := read(filepath.Join(dir, "close-list.json"))
	if err != nil {
		return err
	}
	_, err = inspect(c, now, h, found)
	return err
}

// Tick is called by both copies of serve. Hold the lock from the due
// check through publication and the closes, so only one copy can count a given rest or close in it.
func Tick(c *tmux.Client, now time.Time) error {
	m, err := mode()
	if err != nil || m == off {
		return err
	}
	dir, err := config.StateDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "close-list.json")
	lock, err := openbot.LockSnapshot(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	h, err := read(path)
	if err != nil {
		return err
	}
	if age := now.Sub(h.At); age > -Interval && age < Interval {
		return nil
	}
	rows, err := inspect(c, now, h, func(Result) {})
	if err != nil {
		return err
	}
	next := history{At: now, Sessions: make(map[string]observation)}
	logged := filepath.Join(dir, "close-list.jsonl")
	var lines []logLine
	var errs []error
	for _, r := range rows {
		last := h.Sessions[r.Session]
		if last.Identity != r.Identity || last.Verdict != r.Verdict || last.Reason != r.Reason {
			lines = append(lines, logLine{At: now, Result: r.Result})
		}
		if last.Identity == r.Identity {
			r.Told = last.Told
		}
		if text := r.notice(now); text != "" && !slices.Contains(r.Told, r.Reason) {
			if err := r.notify(now, text); err != nil {
				errs = append(errs, err)
			} else {
				r.Told = append(r.Told, r.Reason)
			}
		}
		next.Sessions[r.Session] = r
	}
	if err := appendLog(logged, lines...); err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := openbot.WriteSnapshot(path, data, nil); err != nil || m != on {
		return errors.Join(errors.Join(errs...), err)
	}
	if c.Timeout() == 0 {
		// The close's own tmux calls: a hung one must let the lock go too
		c = c.WithTimeout(tmuxLimit)
	}
	for _, r := range rows {
		if r.Verdict != would {
			continue
		}
		// A close takes a while: the switch turned back meanwhile stops the ones that are left
		if m, err := mode(); err != nil || m != on {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, r.close(c, now, h, func(l logLine) error { return appendLog(logged, l) }))
	}
	return errors.Join(errs...)
}

// logLine is a line of close-list.jsonl: a session's changed verdict, or a step of its close.
type logLine struct {
	At time.Time `json:"at"`
	Result
	// Of a close: what a resume takes, a worker's last note, where its untracked files and archive record are
	Agent        string `json:"agent,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Resume       string `json:"resume,omitempty"`
	Path         string `json:"path,omitempty"`
	Note         string `json:"note,omitempty"`
	Review       string `json:"review,omitempty"`
	Results      string `json:"results,omitempty"`
	Record       string `json:"record,omitempty"`
	// What dev last gave it: when, from where, its kind and length, never its text
	Sent *control.Sent `json:"sent,omitempty"`
	// What of it stays, and why: its worktree, its branch
	Left string `json:"left,omitempty"`
}

func appendLog(path string, lines ...logLine) error {
	if len(lines) == 0 {
		return nil
	}
	var text []byte
	for _, l := range lines {
		line, err := json.Marshal(l)
		if err != nil {
			return err
		}
		text = append(append(text, line...), '\n')
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(text)
	return errors.Join(err, f.Close())
}

// The steps of a close in the log.
const (
	closing   = "closing"
	closed    = "closed"
	notClosed = "not closed"
)

// resumes are the commands that go on with a closed conversation, by agent label, run in the log line's path.
var resumes = map[string]string{"Claude": "claude --resume ", "Codex": "codex resume ", "Agy": "agy --resume "}

// close closes r, a row that would close, as dev agent close does for its boss (a boss: the manager), never --local
// or --force. Every refusal is checked again on a fresh read of the server, before and after that close's own wait, the
// lists, the inboxes and the switch once more right before the kill, with its inbox held for the kill alone, and the kill runs only in the rest
// that was checked (control.Rest). What a resume takes, a worker's last note and when, by whom and what kind dev last sent it are
// in the log before the kill. A close a check refuses is logged with its reason and is no error; one the kill's guard or the close
// itself refuses is logged with a fixed reason and returned.
func (r observation) close(c *tmux.Client, now time.Time, h history, log func(logLine) error) error {
	a := r.agent
	line := logLine{At: now, Result: r.Result, Agent: a.Label, Conversation: r.conversation, Path: a.Path, Note: a.Note, Review: r.review}
	// The last one there was: the kill is refused after any later send (r.rest)
	var err error
	if line.Sent, err = control.LastSent(c, a.Pane); err != nil {
		line.Verdict, line.Reason = notClosed, "cannot read what dev last sent it"
		return errors.Join(err, log(line))
	}
	line.Verdict = closing
	if cmd, ok := resumes[a.Label]; ok {
		line.Resume = cmd + r.conversation
	}
	if err := log(line); err != nil {
		return err
	}
	var refusal error
	checked := r
	still := func() error {
		checked, refusal = recheck(c, now, h, r)
		return refusal
	}
	unasked := control.Unasked{Rest: r.rest, Last: func(kill func() error) error {
		return checked.box.Hold(func() error {
			if why := checked.again(); why != "" {
				refusal = errors.New(why)
			} else if m, err := mode(); err != nil {
				refusal = errors.New("cannot read the switch")
			} else if m != on {
				refusal = errors.New("switched off")
			}
			if refusal != nil {
				return refusal
			}
			return kill()
		})
	}}
	var killed bool
	if a.Boss {
		line.Record, err = control.CloseBossRested(c, r.owner, a, unasked, still)
		// Its record stays only when it is gone, also when a step after the kill failed
		killed = line.Record != ""
	} else {
		var done control.Closed
		done, err = control.CloseRested(c, r.owner, a, unasked, still)
		line.Results, line.Record, killed = done.Results, done.Record, done.Killed
		if killed {
			if err != nil {
				// After the kill only the local git and dev's own files fail: no private URL
				line.Left = err.Error()
			}
			// As dev agent close writes it
			e := selector.Entry{Event: "close", Session: a.Session, Project: a.Project, Delivered: new(true), Cost: a.CostUSD, PR: done.PR}
			if rounds, notFixed, ok := selector.ReviewFields(r.review); ok && strings.HasPrefix(a.Note, inbox.Finished) {
				e.Rounds, e.NotFixed = &rounds, &notFixed
			}
			err = errors.Join(err, selector.Log(e))
		}
	}
	switch {
	case killed:
		// A step after the kill may have failed: it is closed all the same
		line.Verdict = closed
	case refusal != nil && errors.Is(err, refusal):
		line.Verdict, line.Reason, err = notClosed, refusal.Error(), nil
	default:
		// Only fixed reasons reach the log: the error itself goes to the caller
		line.Verdict, line.Reason = notClosed, "the close itself refused or failed"
	}
	return errors.Join(err, log(line))
}

func (r observation) notice(now time.Time) string {
	if r.silent || r.IdleSince.IsZero() || now.Sub(r.IdleSince) < Interval || r.Verdict != refused && r.Reason != unlinked && r.Reason != reworked {
		return ""
	}
	text := "since " + r.IdleSince.Format("2006-01-02 15:04") + ", " + r.Reason
	switch {
	case r.forgotten:
		text += ": tick it or prompt the worker"
	case r.Reason == unlinked, r.Reason == reworked:
		text += ": close it if it is done"
	}
	return text
}

func (r observation) notify(now time.Time, text string) error {
	key := fmt.Sprintf("close-list/%s/%d/%s", r.Identity, r.IdleSince.Unix(), r.Reason)
	note := inbox.Note{
		Worker: r.Session, Kind: inbox.IdleRefusal, Text: text, Key: key, DeliveryID: key, At: now.Unix(),
	}
	if r.inbox == "" {
		// For its next start: no reason to start a closed manager
		note.Quiet = true
		return inbox.AddPendingNote(r.socket, r.recipient, note)
	}
	// A pending note would reach a resting boss only with its next turn
	b, err := inbox.Open(r.socket, r.inbox)
	if err != nil {
		return err
	}
	_, err = b.Add(note, now)
	return err
}
