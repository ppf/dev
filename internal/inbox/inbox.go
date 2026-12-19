// Package inbox is a dev boss's inbox: one-line notes about its workers (finished, failed, needs a
// decision, asks, stuck, high context), kept in a locked file per boss and delivered to the coordinator
// Claude in batches.
package inbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
	"github.com/ppf/dev/internal/wait"
)

// OptOff is the tmux option that turns the inbox off ("off"), globally or per boss session.
const OptOff = "@dev_boss_inbox"

// OptNote is the pane option holding a worker's latest note (Note.Summary), which the boss previews show.
const OptNote = "@dev_boss_note"

// OptReview is the pane option holding the review line (selector.ReviewLine's form) a worker's last finished turn
// ended with, unset when it ended with none: a close reads it without the boss's inbox.
const OptReview = "@dev_review_line"

// Note kinds.
const (
	Finished = "finished"
	Failed   = "failed"
	Decision = "needs a decision"
	Asks     = "asks" // a turn that ended on a question
	Stuck    = "stuck"
	Context  = "high context"
	Resumed  = "resumed"
	Waits    = "waiting"                 // its turn ended on a planned wait (dev agent wait-until)
	Message  = "message"                 // from another boss: dev agent message
	Answered = "you answered"            // the user answered an item on the boss's list: dev todo answer
	Start    = "you were asked to start" // the user asked to start an item: dev todo start
	UserOn   = "the user is on"          // the user works on their own item themselves: dev todo doing
	User     = "the user"                // the user ticked or reopened an item of the boss's list (UserTicked, UserReopened)
	// WaitsOnYou is from a boss under this one: it put an item for the user on its list (dev todo add, ask)
	WaitsOnYou = "waits on you"
	// AskAnswered is from a boss under this one: the user answered an ask on its list (an Answered note to that boss)
	// other than via this one
	AskAnswered = "ask answered"
	// ToDo is an item on the boss's own list that may be out of date, or ticked by itself (todo.Nudge, todo.Ticked)
	ToDo = "to do"
	// ClearIt is to the manager: a boss of its rested long enough to be cleared (bossclear.Offer)
	ClearIt = "may be cleared"
	// CloseIt is to the manager: a boss of its rested long enough, with no workers and no open asks, to be closed (bossclear.Offer)
	CloseIt = "may be closed"
	// Channel is new messages in one of the project's channels (dev channels poll): the channel's name and its IDs' file
	Channel = "channel"
	// Routine is a timed task the user approved (dev routines): its whole text
	Routine = "routine"
	// Triage is to the manager: a bot's batch of uncertain cards waiting for its verdicts (dev bot triage send)
	Triage = "triage batch"
	// WorkDone is to the manager: a boss ticked a completed item on its list (dev todo done)
	WorkDone    = "work done"
	IdleRefusal = "still idle"
)

// workerless reports a kind of note about no worker of the boss's: its line has no worker, its key no dedupe.
func workerless(kind string) bool {
	switch kind {
	case Message, Answered, Start, ToDo, UserOn, User, Channel, Routine, Triage:
		return true
	}
	return false
}

// up reports a kind of note a boss under another boss (its @dev_started_by) sends that boss: what waits on the
// user and what went wrong, not its finished turns, high context or resumes.
func up(kind string) bool {
	switch kind {
	case WaitsOnYou, Asks, Decision, Failed, Stuck:
		return true
	}
	return false
}

// urgent reports a kind of note that goes to a resting coordinator at once, taking what waits along: what went
// wrong, a decision or question a worker waits on, and the user's own answers and moves. Other notes wait collectWindow for more (due).
func urgent(kind string) bool {
	switch kind {
	case Decision, Asks, Failed, Stuck, Answered, AskAnswered, Start, UserOn, User, Channel, Routine, Triage:
		return true
	}
	return false
}

// WakeUrgent reports whether note n is urgent enough to wake a resting/closed manager immediately:
// any urgent note kind, or a boss's open ask (WaitsOnYou with Item == itemAsk), never quiet notes.
func WakeUrgent(n Note) bool {
	if n.quiet() {
		return false
	}
	return urgent(n.Kind) || (n.Kind == WaitsOnYou && n.Item == itemAsk)
}

// Note is one line about a worker; Key dedupes it against the worker's previous note.
type Note struct {
	Worker string `json:"worker"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Key    string `json:"key"`
	// Outside marks a worker a coordinator outside tmux started (dev agent start --boss).
	Outside bool `json:"outside,omitempty"`
	// Handed marks a decision handed to the Manager too (handOver): it asks the user, not the boss.
	Handed bool `json:"handed,omitempty"`
	// Of is the boss of the worker whose decision it is, in the Manager's copy of a Handed note.
	Of string `json:"of,omitempty"`
	// DirectOnly marks a decision note for a Codex manager: point the user to dev goto or /manager, never answer or send-keys.
	DirectOnly bool `json:"direct_only,omitempty"`
	// OnPage marks a decision the user can answer on the /manager page (hookEvent.OnPage): no one relays it as a question
	// for PageWait, then Watch has it asked (pageFirst).
	OnPage bool `json:"on_page,omitempty"`
	// At is when it was queued (unix seconds; 0, as for a note queued before notes had one: due at once).
	At int64 `json:"at,omitempty"`
	// Quiet marks a note that wakes no coordinator (quiet): it goes with the next batch or prompt.
	Quiet bool `json:"quiet,omitempty"`
	// Item is what a WaitsOnYou note is of: itemAsk or itemWork; "" in one an older dev queued.
	Item string `json:"item,omitempty"`
	// AskText is the question an itemAsk note asks, as its list holds it; "" from an older dev, or when the list didn't say.
	AskText string `json:"ask_text,omitempty"`
	// Box is the inbox file a pending note went to (Boss.keep); in the pending file only.
	Box string `json:"box,omitempty"`
	// Socket and Boss record the exact tmux server and boss owning a pending note; in the pending file only.
	Socket string `json:"socket,omitempty"`
	Boss   string `json:"boss,omitempty"`
	// Gone marks a note in flight taken back since (state.drop): it doesn't go again.
	Gone bool `json:"gone,omitempty"`
	// HandoffID carries the no-card handoff ID ("H<n>") through queued inbox delivery to the boss's active turn.
	HandoffID string `json:"handoff_id,omitempty"`
	// ApprovalID carries the hand-on card approval ID through queued inbox delivery so revoked cards are never delivered.
	ApprovalID string `json:"approval_id,omitempty"`
	// TransferID uniquely identifies a note placed in or carried through the pending queue
	// without mutating Key (so semantic parsers such as doingKey still match).
	TransferID string `json:"transfer_id,omitempty"`
	// DeliveryID deduplicates idempotent retries (e.g. chat-answer delivery) across concurrent calls.
	DeliveryID string `json:"delivery_id,omitempty"`
	// AnswerRev identifies the exact todo.Item answer revision for an Answered note, so delayed reopens only
	// withdraw the exact revision they reopened and pull/delivery can drop obsolete answers.
	AnswerRev string `json:"answer_rev,omitempty"`
	// StartedAt is the start (todo.Started.At) a Start note tells of; 0 from an older dev.
	StartedAt int64 `json:"started_at,omitempty"`
	// SkipSession names a closing manager session (<id>-<created>) that must not drain this note
	// back before tmux kills it; only a replacement session (or an undo on failed kill) claims it.
	SkipSession string `json:"skip_session,omitempty"`
	// full is a Finished note's worker message as sent, for spill; never stored.
	full string
}

// leaveIt ends an Outside note's line.
const leaveIt = "started by a coordinator outside tmux: leave it to that coordinator"

// leaveToManager ends a Handed note's line.
const leaveToManager = "the manager asks the user: leave it to the manager"

// onPage is what the line of a note the user can answer on the page says after its text, unless it is Outside, Handed
// or DirectOnly.
const onPage = "the user can answer it on the /manager page: don't ask it as a question unless a stuck note says it's still not answered there"

// String is the note's line: "<worker> <kind>: <text>", then leaveIt when Outside, leaveToManager when Handed, or
// for the Manager's copy "<worker> (<boss>'s worker) <kind>: <text>; <what to do>"; a Message's is "message <text>",
// an Answered's "you answered <text>", a Start's "you were asked to start <text>", a ToDo's "to do <text>", a UserOn's
// "the user is on <text>", a User's "the user <text>".
func (n Note) String() string {
	switch {
	case workerless(n.Kind):
		return n.Kind + " " + n.Text
	case n.Outside:
		return n.Worker + " " + n.Summary() + "; " + leaveIt
	case n.Handed:
		return n.Worker + " " + n.Summary() + "; " + leaveToManager
	case n.DirectOnly && n.Of != "":
		return fmt.Sprintf("%s (%s's worker) %s; direct the user to dev goto %s or the already-authorised /manager page (never answer or send-keys yourself; its boss leaves it to you)",
			n.Worker, n.Of, n.Summary(), n.Worker)
	case n.DirectOnly:
		return fmt.Sprintf("%s %s; direct the user to dev goto %s or the already-authorised /manager page (never answer or send-keys yourself)",
			n.Worker, n.Summary(), n.Worker)
	case n.Of != "" && n.OnPage:
		return fmt.Sprintf("%s (%s's worker) %s; %s, and send-keys only a pick they give you to %s yourself (its boss leaves it to you)",
			n.Worker, n.Of, n.Summary(), onPage, n.Worker)
	case n.Of != "":
		return fmt.Sprintf("%s (%s's worker) %s; ask the user, then send-keys only their pick to %s yourself (its boss leaves it to you)",
			n.Worker, n.Of, n.Summary(), n.Worker)
	case n.Kind == AskAnswered:
		return n.Worker + " " + n.Summary() + "; drop its question: don't ask or relay it"
	case n.OnPage:
		return n.Worker + " " + n.Summary() + "; " + onPage
	}
	return n.Worker + " " + n.Summary()
}

// quiet reports a note that wakes no coordinator: a high context note, or one marked Quiet (a fyi or interim message, a routine finished turn).
func (n Note) quiet() bool { return n.Quiet || n.Kind == Context }

// Summary is the note without its worker: "<kind>: <text>".
func (n Note) Summary() string {
	if n.Text == "" {
		return n.Kind
	}
	return n.Kind + ": " + n.Text
}

const (
	maxText  = 200
	maxNotes = 20
	// maxFinished is how long a finished note may be in the boss's line before spill keeps its whole message in a file: as long as a
	// message to a worker (MaxMessage); past it a batch of 20 notes would run to about 7k tokens.
	maxFinished = MaxMessage
	// askLines is how many of a last message's non-blank lines may hold its question: the question and its options, or list items asking questions.
	askLines = 5
)

// hookEvent is the part of a worker's hook input a note needs.
type hookEvent struct {
	Name             string          `json:"hook_event_name"`
	NotificationType string          `json:"notification_type"`
	Message          string          `json:"message"`
	Last             string          `json:"last_assistant_message"`
	Error            string          `json:"error"`
	ErrorDetails     string          `json:"error_details"`
	Tool             string          `json:"tool_name"`
	ToolInput        json.RawMessage `json:"tool_input"`
	// OnPage is "1" in the input dev makes for a prompt the user can answer on the /manager page (OnPageField)
	OnPage string `json:"dev_on_page"`
}

// OnPageField is the hook input field dev sets to "1" for a permission prompt the user can answer on the /manager page.
const OnPageField = "dev_on_page"

// Forget clears worker's last note key, so its next turn's note isn't taken for a repeat of the last one,
// and the question its last turn ended on: its new prompt answers it.
func (b Box) Forget(worker string) error {
	return b.update(func(s *state) error {
		delete(s.Last, worker)
		if h, ok := s.Workers[worker]; ok {
			h.Question, h.AskedAt, h.Reminded, h.AskedOff = "", 0, 0, false
		}
		return nil
	})
}

// FromHook builds worker's note for a Claude, Codex or agy (agent.AgyHook) hook event; ok=false for events that make none (an idle
// reminder, tool events).
func FromHook(worker string, input []byte) (Note, bool) {
	var e hookEvent
	if json.Unmarshal(input, &e) != nil {
		return Note{}, false
	}
	var n Note
	ask, options := question(e.Last)
	switch {
	case e.Name == "Stop" && ask != "":
		// The question's end, then as many options as fit
		n = Note{Kind: Asks, Text: clean(cleanTail(ask) + " " + options)}
	case e.Name == "Stop":
		n = Note{Kind: Finished, Text: strings.Join(strings.Fields(e.Last), " "), full: e.Last, Quiet: routine(e.Last)}
	case e.Name == "StopFailure":
		// The error's type, then what Claude showed ("You've hit your session limit · resets 7:10pm (Europe/Warsaw)")
		text := cmp.Or(e.Error, "stopped on an error")
		if e.Last != "" {
			text += ": " + e.Last
		}
		if e.ErrorDetails != "" && e.ErrorDetails != e.Last {
			text += " (" + e.ErrorDetails + ")"
		}
		n = Note{Kind: Failed, Text: clean(text)}
	case e.Name == "Notification" && (e.NotificationType == "permission_prompt" || e.NotificationType == "elicitation_dialog"):
		n = Note{Kind: Decision, Text: clean(e.Message), OnPage: e.OnPage == "1"}
	case e.Name == "PermissionRequest": // Codex's; Claude's hooks report permissions as a Notification
		var in struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(e.ToolInput, &in) // tool_input may be a string (a patch) without a description
		n = Note{Kind: Decision, Text: cmp.Or(clean(in.Description), strings.TrimSpace("permission request "+e.Tool)), OnPage: e.OnPage == "1"}
	default:
		return Note{}, false
	}
	n.Worker = worker
	n.Key = n.Kind + "\x00" + n.Text
	return n, true
}

// option is a list item line: "- x", "* x", "• x", "1. x", "a) x".
var option = regexp.MustCompile(`^\s*([-*•]|\d+[.)]|[A-Za-z][.)])\s`)

// IsOption reports a list item line, as a question's options are.
func IsOption(l string) bool { return option.MatchString(l) }

// optionText is option line l without its list marker.
func optionText(l string) string { return strings.TrimSpace(l[len(option.FindString(l)):]) }

// question is the question msg ends on (see QuestionAt) and its options after it; "" when none. List items that
// ask questions themselves (questions) come as its options, each cut after its recommendation, so a note cut to
// length keeps the first.
func question(msg string) (ask, options string) {
	var lines []string
	for l := range strings.Lines(msg) {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	i := QuestionAt(lines)
	if i < 0 {
		return "", ""
	}
	if !questions(lines[i:]) {
		return lines[i], strings.Join(lines[i+1:], "")
	}
	asks := slices.Clone(lines[i:])
	for k, l := range asks {
		if m := askItem.FindStringIndex(l); m != nil {
			asks[k] = l[:m[1]]
		}
	}
	return asks[0], strings.Join(asks[1:], " ")
}

// askItem is a list item asking a question mid-line, then recommending an answer in bold: "- Post it? I recommend
// **Yes**."; the match ends with the recommendation.
var askItem = regexp.MustCompile(`^\s*(?:[-*•]|\d+[.)]|[A-Za-z][.)])\s.*\?\s[^?]*?\bI(?:'d)? (?:recommend|suggest)\s+\*\*[^*]+\*\*\.?`)

// questions reports a question (QuestionAt) and the lines under it that are list items asking questions themselves
// (askItem): it is the first of them, its lead-in ends in ":", or all the lines under it are such items.
func questions(asked []string) bool {
	return askItem.MatchString(asked[0]) || strings.HasSuffix(strings.TrimSpace(asked[0]), ":") ||
		len(asked) > 1 && !slices.ContainsFunc(asked[1:], func(l string) bool { return !askItem.MatchString(l) })
}

var (
	// replyAsk starts a sentence telling the user how to reply: "Reply **Done**", "Answer **yes** or **no**"
	replyAsk = regexp.MustCompile(`(?:^|[.!?]\s+)(Reply|Answer)(?:\s+(?:with|either))?\s+`)
	// sentenceEnd ends the reply's sentence: its options are in it
	sentenceEnd = regexp.MustCompile(`[.!?](?:\s|$)`)
	// replyWords is a reply's options as words between slashes, all its sentence says: "Done / Skip", "go/no-go"
	replyWords = regexp.MustCompile(`^[\w-]+(?:\s*/\s*[\w-]+)+$`)
	// replyWord is a reply's option in bold, after its verb, "or", a comma or a slash
	replyWord = regexp.MustCompile(`(?:^|\bor\s+|,\s*|/\s*)\*\*([^*]{1,24})\*\*`)
)

// replyOptions are the options line l names in a sentence telling the user how to reply: "Reply **Done** once
// it's connected, or **Skip** to leave it." offers Done and Skip, "Reply yes/no." yes and no. An Answer sentence
// needs two bold options ("Answer **yes** or **no**"); nil when none does.
func replyOptions(l string) []string {
	for _, m := range replyAsk.FindAllStringSubmatchIndex(l, -1) {
		rest := l[m[1]:]
		if end := sentenceEnd.FindStringIndex(rest); end != nil {
			rest = rest[:end[0]]
		}
		reply := l[m[2]:m[3]] == "Reply"
		if w := replyWords.FindString(strings.TrimSpace(rest)); w != "" && reply {
			return strings.Fields(strings.ReplaceAll(w, "/", " "))
		}
		var opts []string
		for {
			o := replyWord.FindStringSubmatchIndex(rest)
			if o == nil || (o[0] != 0 && len(opts) == 0) {
				break
			}
			opts = append(opts, rest[o[2]:o[3]])
			rest = rest[o[1]:]
		}
		if len(opts) > 1 || len(opts) == 1 && reply {
			return opts
		}
	}
	return nil
}

// quoted is a line quoting someone else's question, not asking one: a blockquote or a "Your question:" style label.
var quoted = regexp.MustCompile(`(?i)^(?:>|[*_]*(?:your question|question|q|you asked)[*_]*\s*:)`)

// QuestionAt is where among a message's non-blank lines is the question it ends on, among its last askLines
// lines; -1 when none. It is the last line ending in "?" (markdown emphasis aside), not a heading, followed only
// by list items, its options; or the last line, telling how to reply with the options it names (replyOptions);
// or list items that are all questions (askItem), from their lead-in ending in ":" when they have one, else from
// the first of them, or of the last askLines lines when they run past those.
func QuestionAt(lines []string) int {
	asking := true // every list item below asks a question
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-askLines; i-- {
		l := strings.TrimSpace(lines[i])
		switch {
		case quoted.MatchString(l):
			if asking && i < len(lines)-1 {
				return i + 1
			}
			return -1
		case strings.HasSuffix(strings.TrimRight(l, "*_"), "?") && !strings.HasPrefix(l, "#"):
			return i
		case i == len(lines)-1 && len(replyOptions(l)) > 0:
			return i
		case option.MatchString(l):
			asking = asking && askItem.MatchString(l)
		case asking && i < len(lines)-1 && strings.HasSuffix(l, ":"):
			return i
		case asking && i < len(lines)-1:
			return i + 1
		default:
			return -1
		}
	}
	if asking && len(lines) > 0 {
		return max(0, len(lines)-askLines)
	}
	return -1
}

// Options are what the question at asked[0] offers, without bold or code marks: the options its line names when
// it is alone, telling how to reply (replyOptions), else the list items after it; none when those items are
// questions themselves (questions).
func Options(asked []string) []string {
	if len(asked) == 1 {
		return replyOptions(asked[0])
	}
	if questions(asked) {
		return nil
	}
	var opts []string
	for _, l := range asked[1:] {
		opts = append(opts, unmark.Replace(optionText(l)))
	}
	return opts
}

var unmark = strings.NewReplacer("**", "", "`", "")

// Span is d in whole minutes: "17m", "1h", "1h 5m".
func Span(d time.Duration) string {
	return wait.Span(d)
}

// clean collapses whitespace and truncates.
func clean(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText-1]) + "…"
	}
	return s
}

// spill keeps a finished note's line to maxFinished characters plus a path suffix: past it the line holds its first maxFinished characters and the path of a file in the inbox's
// notes directory with the whole message (its original line breaks kept), named by it so a repeat writes the same file.
func (b Box) spill(n Note) (string, error) {
	r := []rune(n.Text)
	if len(r) <= maxFinished {
		return n.Text, nil
	}
	full := cmp.Or(n.full, n.Text)
	sum := sha256.Sum256([]byte(full))
	path := filepath.Join(b.notesDir(), fmt.Sprintf("%s-%x.txt", unsafe.ReplaceAllString(n.Worker, "_"), sum[:6]))
	head := string(r[:maxFinished]) + "…"
	lock, err := b.lockNotes()
	if err == nil {
		err = errors.Join(os.WriteFile(path, []byte(full+"\n"), 0o600), lock.Close())
	}
	if err != nil {
		return fmt.Sprintf("%s (whole note not saved: %v)", head, err), fmt.Errorf("keeping %s's finished note: %w", n.Worker, err)
	}
	return fmt.Sprintf("%s (whole note, %d characters: %s)", head, len(r), shown(path)), nil
}

// keepNotes is how long a file of the notes directory stays at least after its last write, longer while a list names it;
// it goes at the next finished note long enough for a file (spill).
const keepNotes = 90 * 24 * time.Hour

// pruneNotes removes the files of whole and dropped notes older than keepNotes that no open item or note of a boss's list names
// (todo.Named); none when a list can't be read. One written meanwhile stays: every writer holds lockNotes.
func (b Box) pruneNotes(now time.Time) error {
	entries, err := os.ReadDir(b.notesDir())
	if err != nil {
		return err
	}
	isOld := func(name string) (bool, error) {
		info, err := os.Lstat(filepath.Join(b.notesDir(), name))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil // another worker's hook removed it
		}
		return err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > keepNotes, err
	}
	var old []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		is, err := isOld(e.Name())
		if err != nil {
			return err
		}
		if is {
			old = append(old, e.Name())
		}
	}
	if len(old) == 0 {
		return nil
	}
	lock, err := b.lockNotes()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	named, err := todo.Named(old)
	if err != nil {
		return fmt.Errorf("old notes stay: %w", err)
	}
	var errs []error
	for _, name := range old {
		if named[name] {
			continue
		}
		if still, err := isOld(name); !still {
			errs = append(errs, err)
			continue
		}
		if err := os.Remove(filepath.Join(b.notesDir(), name)); !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// plainPath is a path the shell takes as it is.
var plainPath = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shown is path as a note prints it, quoted for the shell only when it needs it.
func shown(path string) string {
	if plainPath.MatchString(path) {
		return path
	}
	return tmux.ShellJoin(path)
}

// keepDropped appends notes the cap dropped to the inbox's file of them in its notes directory, the newest last; call
// it under lock.
func (b Box) keepDropped(notes []Note) (path string, err error) {
	path = b.droppedPath()
	var text strings.Builder
	for _, n := range notes {
		fmt.Fprintf(&text, "%s %s\n", time.Unix(n.At, 0).Format("2006-01-02 15:04"), n)
	}
	lock, err := b.lockNotes()
	if err != nil {
		return "", err
	}
	defer func() { _ = lock.Close() }()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(text.String())
	return path, errors.Join(err, f.Close())
}

func (b Box) droppedPath() string {
	return filepath.Join(b.notesDir(), "dropped-"+strings.TrimSuffix(filepath.Base(b.path), ".json")+".txt")
}

// notesDir holds what the inboxes keep outside their files: whole finished notes (spill) and dropped ones (keepDropped).
func (b Box) notesDir() string { return filepath.Join(filepath.Dir(b.path), "notes") }

// lockNotes makes notesDir and takes the lock of all its files, after the inbox's own when that is held too.
func (b Box) lockNotes() (*os.File, error) {
	if err := os.MkdirAll(b.notesDir(), 0o700); err != nil {
		return nil, err
	}
	return lockPath(b.notesDir())
}

// cleanTail is clean truncating from the start, as a question ends a message.
func cleanTail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxText {
		s = "…" + strings.TrimLeft(string(r[len(r)-maxText+1:]), " ")
	}
	return s
}

// Header starts every batch as the coordinator gets it.
const Header = "[dev boss inbox]"

// Batch is the notes taken from an inbox at once, and how many older ones were dropped, kept in the file DroppedIn.
type Batch struct {
	Notes     []Note
	Dropped   int
	DroppedIn string // "" when an older dev dropped them, keeping none
	lost      bool   // taken with PasteNext set: a Restore sets it again
	id        string // of a batch with a pending note, kept in Held or InFlight until the coordinator got it
}

// String is the batch as the coordinator gets it; "" for none.
func (bt Batch) String() string {
	if len(bt.Notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(bt.lines())
	if bt.Dropped > 0 {
		kept := ""
		if bt.DroppedIn != "" {
			kept = ", kept in " + shown(bt.DroppedIn) + " (the newest last)"
		}
		fmt.Fprintf(&b, "\n(%d older update(s) dropped%s: run dev agent list --mine and dev agent messages)", bt.Dropped, kept)
	}
	hasBot := slices.ContainsFunc(bt.Notes, botNote)
	if slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.Kind == Message && !botNote(n) }) {
		b.WriteString("\n" + messageHint)
		if hasBot {
			b.WriteString("\n(Messages from bot:openbot-manager follow the OpenBot rule and replies require --json --request-id.)")
		}
	}
	if hasBot {
		b.WriteString("\n(" + skill.OpenBotMessageRule + ` Reply with dev agent reply <id> "text" --json --request-id <id>; --more keeps the thread open.)`)
	}
	if slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.Kind == Answered }) {
		b.WriteString("\n" + answeredHint)
	}
	if slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.Kind == ToDo }) {
		b.WriteString("\n" + toDoHint)
	}
	if slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.Kind == Channel }) {
		b.WriteString("\n" + channelHint)
	}
	if slices.ContainsFunc(bt.Notes, func(n Note) bool { return n.Kind == Routine }) {
		b.WriteString("\n" + routineHint)
	}
	return b.String()
}

// lines starts String: the header and the notes, a line each.
func (bt Batch) lines() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %d worker update(s):", Header, len(bt.Notes))
	for _, n := range bt.Notes {
		b.WriteString("\n- " + n.String())
	}
	return b.String()
}

// Message is the batch as sent over Claude's messaging socket, which Claude shows as another session's message
// and would try to answer.
func (bt Batch) Message() string {
	return bt.String() + "\n(from dev's boss inbox: act on these like any inbox batch; don't reply to this session, dev reads no reply here)"
}

// state is an inbox file: the pending notes, each worker's last note key (dedupe) and health, the last paste,
// and the batch sent (over Claude's messaging socket, or queued to Codex) that the coordinator hasn't shown yet.
type state struct {
	Notes     []Note             `json:"notes"`
	Last      map[string]string  `json:"last"`
	Workers   map[string]*health `json:"workers,omitempty"`
	Dropped   int                `json:"dropped,omitempty"`
	DroppedIn string             `json:"dropped_in,omitempty"` // the file with them (keepDropped)
	LastPaste int64              `json:"last_paste,omitempty"`
	InFlight  *flight            `json:"in_flight,omitempty"`
	// Held is the batch with a pending note a hook took, until dev printed it (HookPrinted)
	Held *flight `json:"held,omitempty"`
	// PasteNext: a sent batch went unseen (Claude drops a repeated message; Codex got it maxSends times), so the
	// next batch is pasted
	PasteNext bool `json:"paste_next,omitempty"`
	// Prompt is the user's latest prompt to the coordinator, not one dev sent (devTyped)
	Prompt *Prompt `json:"prompt,omitempty"`
	// Prompts counts the user's prompts and picks (Prompt.N)
	Prompts int `json:"prompts,omitempty"`
	// Pick is the user's latest pick (Picked), kept through the typed prompts after it
	Pick *Prompt `json:"pick,omitempty"`
	// Asking is the items whose questions the coordinator has up in its dialog (SetAsking), until its pick
	Asking []Asking `json:"asking_items,omitempty"`
	// GoSpent is the transcript entries of the user's typed gos sends used (ClaimGo), the latest maxGoSpent
	GoSpent []string `json:"go_spent,omitempty"`
	// Told is the gist and time of the last note of a kind about an item of a list (toldKey): Tell dedupes on it
	Told map[string]Told `json:"told,omitempty"`
	// Seq numbers the batches queued to Codex (flight.ID); Seen holds the latest maxSeen ids a Codex coordinator got,
	// or may get late from a batch given up on
	Seq  int      `json:"seq,omitempty"`
	Seen []string `json:"seen,omitempty"`
	// Drained is the keys of the pending notes put here that still were in their file at the latest one (Boss.keep)
	Drained   []string `json:"drained,omitempty"`
	BotQueued int      `json:"bot_queued,omitempty"`
	// Relayed is the ids of the user's answers through OpenBot it got (DeliverRelays)
	Relayed []string `json:"relayed,omitempty"`
	// Delivered tracks DeliveryIDs already accepted into this inbox so concurrent retries never duplicate a note.
	Delivered []string `json:"delivered,omitempty"`
	// Watched is when Watch last went over the workers (unix seconds), Watcher the process it ran in
	Watched int64 `json:"watched,omitempty"`
	Watcher int   `json:"watcher,omitempty"`
	// dropped is the notes add dropped in this update, which writes them to DroppedIn
	dropped []Note
}

// Told is a note's gist (todo.Gist) as last told, at At (unix seconds).
type Told struct {
	Gist string `json:"gist"`
	At   int64  `json:"at"`
}

// RepeatGap is how long a note on an item that only bumps a count isn't told again.
const RepeatGap = 2 * time.Hour

func toldKey(kind, list string, id int) string {
	return kind + "\x00" + list + "\x00" + strconv.Itoa(id)
}

// Tell queues n, a note about item id of its worker's list with gist, and records it as told in the same write, dropping
// the records RepeatGap old; repeat reports the same gist told within RepeatGap (never with news), and then nothing is
// queued or recorded.
func (b Box) Tell(n Note, id int, gist string, news bool, now time.Time) (repeat bool, err error) {
	key := toldKey(n.Kind, n.Worker, id)
	err = b.update(func(s *state) error {
		maps.DeleteFunc(s.Told, func(_ string, t Told) bool { return now.Sub(time.Unix(t.At, 0)) >= RepeatGap })
		was, had := s.Told[key]
		if repeat = !news && had && was.Gist == gist; repeat {
			return nil
		}
		if s.Told == nil {
			s.Told = map[string]Told{}
		}
		s.Told[key] = Told{Gist: gist, At: now.Unix()}
		s.add(n, now)
		return nil
	})
	return repeat, err
}

// Prompt is a prompt the coordinator got at At (unix seconds).
type Prompt struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
	// N numbers it, so two alike in one second are two; 0 from an older dev
	N int `json:"n,omitempty"`
	// Pick: the user's AskUserQuestion pick (Picked), good for one relayed answer; Spent once one was (Claim).
	// Question and Answer are its one question and answer, empty for a pick of several (Asks, each spent on its own).
	Pick     bool   `json:"pick,omitempty"`
	Question string `json:"question,omitempty"`
	Answer   string `json:"answer,omitempty"`
	// Typed: Answer was typed under Other, not one of the question's options
	Typed bool `json:"typed,omitempty"`
	Spent bool `json:"spent,omitempty"`
	// Asks: a pick of several questions, each good for one relayed answer; HandOnMixed: one of them is a hand-on question
	Asks        []Asked `json:"asks,omitempty"`
	HandOnMixed bool    `json:"hand_on_mixed,omitempty"`
	// Paired: a pairing popup was opened for it (ClaimPair)
	Paired bool `json:"paired,omitempty"`
}

// Asked is one question of a pick of several (Prompt.Asks), with the user's answer ("" for none: never relayed).
type Asked struct {
	Question string `json:"question"`
	Answer   string `json:"answer,omitempty"`
	Typed    bool   `json:"typed,omitempty"`
	Spent    bool   `json:"spent,omitempty"`
}

// Ask is question i of p, a pick of several (Asks), as a pick of that one question: to read; claim p with i.
func (p Prompt) Ask(i int) Prompt {
	q := p.Asks[i]
	return Prompt{Text: clip(agent.Pick{Question: FirstLine(q.Question), Answer: q.Answer}.String()), At: p.At, Pick: true,
		Question: q.Question, Answer: q.Answer, Typed: q.Typed, Spent: q.Spent}
}

// flight is a batch sent over Claude's messaging socket, queued to Codex, pasted or held by a hook, at At (unix seconds).
type flight struct {
	Notes     []Note `json:"notes"`
	Dropped   int    `json:"dropped,omitempty"`
	DroppedIn string `json:"dropped_in,omitempty"`
	At        int64  `json:"at"`
	// ID is the batch's id, Text what was queued to Codex with it (codexText), Sends how often, Resend set while due
	// again (ExpireCodex)
	ID     string `json:"id,omitempty"`
	Text   string `json:"text,omitempty"`
	Sends  int    `json:"sends,omitempty"`
	Resend bool   `json:"resend,omitempty"`
	// PID is the process of the hook that holds it (state.Held); Token is that process's nonce.
	PID   int    `json:"pid,omitempty"`
	Token string `json:"token,omitempty"`
}

func (f *flight) batch() Batch {
	return Batch{Notes: f.Notes, Dropped: f.Dropped, DroppedIn: f.DroppedIn}
}

// health is what the inbox keeps of a worker between Watch rounds; times are unix seconds.
type health struct {
	Screen   string `json:"screen,omitempty"`    // a hash of its screen.Snapshot while it works
	ScreenAt int64  `json:"screen_at,omitempty"` // when Screen last changed
	Stuck    string `json:"stuck,omitempty"`     // its last stuck note's key
	Question string `json:"question,omitempty"`  // what its last turn ended asking, until its next prompt
	AskedAt  int64  `json:"asked_at,omitempty"`  // when it asked
	Reminded int    `json:"reminded,omitempty"`  // reminders of Question queued
	// AskedOff: it asked while the inbox was off. Apart from Question, so Watch still sends the boss that question
	AskedOff  bool   `json:"asked_off,omitempty"`
	PRChecked string `json:"pr_checked,omitempty"` // the idle stretch (@agent_since) its PR was checked in
	Full      bool   `json:"full,omitempty"`       // a high context note went out, until its use drops back
	WaitEnd   int64  `json:"wait_end,omitempty"`   // when a planned wait it still worked through ended: its stuck clock starts there
	Handed    string `json:"handed,omitempty"`     // the wait (@agent_since) whose decision went to the Manager (handOver)
	Page      string `json:"page,omitempty"`       // the wait whose note said the user can answer it on the page (pageFirst)
}

// Box is one boss's inbox file; session is its tmux session key (<id>-<created>) when known.
type Box struct {
	path    string
	socket  string
	session string
	manager bool // true for the manager's inbox: non-urgent notes wait managerCollectWindow
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Open is the inbox of the boss session on the tmux server at socket, under $XDG_STATE_HOME/dev/inbox
// (default ~/.local/state); session is its id ($N) and creation time, as a restarted server reuses ids.
func Open(socket, session string) (Box, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Box{}, err
	}
	name := strings.Trim(config.ServerKey(socket)+"-"+unsafe.ReplaceAllString(session, "_"), "_")
	return Box{path: filepath.Join(dir, "inbox", name+".json"), socket: socket, session: session}, nil
}

// Session returns the tmux session key (<id>-<created>) owning b, or "" for non-session boxes.
func (b Box) Session() string { return b.session }

// Base returns the basename of b's inbox file on disk.
func (b Box) Base() string {
	if b.path == "" {
		return ""
	}
	return filepath.Base(b.path)
}

// HasDelivery reports whether deliveryID was already accepted into b (recorded in Delivered, Notes, or InFlight).
func (b Box) HasDelivery(deliveryID string) (bool, error) {
	if strings.TrimSpace(deliveryID) == "" {
		return false, nil
	}
	s, err := b.locked()
	if err != nil {
		return false, err
	}
	if slices.Contains(s.Delivered, deliveryID) {
		return true, nil
	}
	if slices.ContainsFunc(s.Notes, func(q Note) bool { return q.DeliveryID == deliveryID }) {
		return true, nil
	}
	if s.InFlight != nil && slices.ContainsFunc(s.InFlight.Notes, func(q Note) bool { return q.DeliveryID == deliveryID }) {
		return true, nil
	}
	if s.Held != nil && slices.ContainsFunc(s.Held.Notes, func(q Note) bool { return q.DeliveryID == deliveryID }) {
		return true, nil
	}
	return false, nil
}

// OpenScreenshotClaims keeps image claims through manager and tmux restarts.
func OpenScreenshotClaims() (Box, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Box{}, err
	}
	return Box{path: filepath.Join(dir, "inbox", "screenshot-claims.json")}, nil
}

// OpenMessageClaims keeps one-shot message claims (--go, --command, --chat) across manager and tmux session
// recreations (never trimmed), keyed by stable conversation/message identity.
func OpenMessageClaims() (Box, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Box{}, err
	}
	return Box{path: filepath.Join(dir, "inbox", "message-claims.json")}, nil
}

// DurableClaimKey builds the stable conversation-scoped key for OpenMessageClaims while preserving "<msg> <boss>"
// per-boss command syntax.
func DurableClaimKey(convID, claimKey string) string {
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return claimKey
	}
	msg, boss, perBoss := strings.Cut(claimKey, " ")
	if perBoss {
		return convID + ":" + msg + " " + boss
	}
	return convID + ":" + msg
}

// lock takes the inbox's exclusive lock; close the file to release it.
func (b Box) lock() (*os.File, error) { return lockPath(b.path) }

// lockPath takes the exclusive lock of the file at path; close the file to release it.
func lockPath(path string) (*os.File, error) {
	return openbot.LockSnapshot(path)
}

// Hold runs fn with b locked: no note comes into or leaves this inbox meanwhile; the pending queue, kept by boss name,
// has a lock of its own. fn may read b (RestNotes), not change it.
func (b Box) Hold(fn func() error) error {
	lock, err := b.lock()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	return fn()
}

// read loads the inbox file; a missing one is empty. Call it under lock.
func (b Box) read() (state, error) {
	var s state
	data, err := os.ReadFile(b.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return s, err
	default:
		if err := json.Unmarshal(data, &s); err != nil {
			return s, fmt.Errorf("inbox %s: %w", b.path, err)
		}
	}
	if s.Last == nil {
		s.Last = map[string]string{}
	}
	if s.Workers == nil {
		s.Workers = map[string]*health{}
	}
	// A file from before Pick: its latest prompt, a pick, is the latest pick too
	if s.Pick == nil && s.Prompt != nil && s.Prompt.Pick {
		pick := *s.Prompt
		pick.Asks = slices.Clone(s.Prompt.Asks)
		s.Pick = &pick
	}
	return s, nil
}

// update runs f on the inbox under an exclusive lock and writes the result back.
func (b Box) update(f func(*state) error) error {
	lock, err := b.lock()
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	s, err := b.read()
	if err != nil {
		return err
	}
	if err := f(&s); err != nil {
		return err
	}
	if len(s.dropped) > 0 {
		if s.DroppedIn, err = b.keepDropped(s.dropped); err != nil {
			return fmt.Errorf("keeping the notes a full inbox drops: %w", err)
		}
	}
	if s.BotQueued != 0 || s.holdsNote(isRelay) {
		return writeDurableJSON(b.path, s)
	}
	return writeJSON(b.path, s)
}

func writeDurableJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return openbot.WriteSnapshot(path, data, nil)
}

// writeJSON replaces the file at path with v as JSON; call it under the file's lock.
func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Add queues n unless it repeats its worker's last note; past maxNotes the oldest go. added reports
// whether it was queued. An Asks note asked at now is kept for Watch to repeat while unanswered.
func (b Box) Add(n Note, now time.Time) (added bool, err error) {
	err = b.update(func(s *state) error {
		if added = s.add(n, now); added && n.Kind == Asks {
			h := s.health(n.Worker)
			h.Question, h.AskedAt, h.Reminded = n.Text, now.Unix(), 0
		}
		return nil
	})
	return added, err
}

// RemoveNote removes any still-pending note with Key == key (or HandoffID == key) from the inbox before delivery.
// removed is true only when at least one pending note was removed; already-delivered or in-flight notes are untouched.
func (b Box) RemoveNote(key string) (removed bool, err error) {
	if strings.TrimSpace(key) == "" {
		return false, nil
	}
	err = b.update(func(s *state) error {
		n := len(s.Notes)
		s.Notes = slices.DeleteFunc(s.Notes, func(q Note) bool {
			return q.Key == key || (q.HandoffID != "" && strings.EqualFold(q.HandoffID, key))
		})
		removed = len(s.Notes) < n
		return nil
	})
	return removed, err
}

// HasPendingNote reports whether a still-pending note with Key == key (or HandoffID == key) is queued in the inbox,
// without mutating the inbox or creating lock files when the inbox file does not exist.
func (b Box) HasPendingNote(key string) (bool, error) {
	if strings.TrimSpace(key) == "" {
		return false, nil
	}
	if _, err := os.Stat(b.path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	lock, err := b.lock()
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	s, err := b.read()
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(s.Notes, func(q Note) bool {
		return q.Key == key || (q.HandoffID != "" && strings.EqualFold(q.HandoffID, key))
	}), nil
}

func noteMatchesHandoff(q Note, key, handoffID string) bool {
	if handoffID != "" && q.HandoffID != "" && strings.EqualFold(q.HandoffID, handoffID) {
		return true
	}
	return key != "" && (q.Key == key || (q.HandoffID != "" && strings.EqualFold(q.HandoffID, key)))
}

// hasTakenHandoff reports whether a non-Gone note matching key or handoffID is currently in s.Held or s.InFlight.
func (b Box) hasTakenHandoff(key, handoffID string) (bool, error) {
	if strings.TrimSpace(key) == "" && strings.TrimSpace(handoffID) == "" {
		return false, nil
	}
	if _, err := os.Stat(b.path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	lock, err := b.lock()
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	s, err := b.read()
	if err != nil {
		return false, err
	}
	for _, f := range []*flight{s.Held, s.InFlight} {
		if f == nil {
			continue
		}
		if slices.ContainsFunc(f.Notes, func(q Note) bool {
			return !q.Gone && noteMatchesHandoff(q, key, handoffID)
		}) {
			return true, nil
		}
	}
	return false, nil
}

func (s *state) markTakenGone(match func(Note) bool) bool {
	taken := false
	for _, f := range []*flight{s.Held, s.InFlight} {
		if f == nil {
			continue
		}
		for i := range f.Notes {
			if match(f.Notes[i]) {
				f.Notes[i].Gone = true
				taken = true
			}
		}
	}
	if taken {
		s.withdrawFlight(match)
	}
	return taken
}

// markHandoffGone marks any matching note in s.Held or s.InFlight as Gone so expire/restore/unhold never redelivers it,
// and updates any pending Codex resend batch.
func (b Box) markHandoffGone(key, handoffID string) (taken bool, err error) {
	if strings.TrimSpace(key) == "" && strings.TrimSpace(handoffID) == "" {
		return false, nil
	}
	if _, err := os.Stat(b.path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	err = b.update(func(s *state) error {
		taken = s.markTakenGone(func(q Note) bool { return noteMatchesHandoff(q, key, handoffID) })
		return nil
	})
	return taken, err
}

// WithdrawApprovalNote removes a queued note carrying approvalID from s.Notes (removed=true), or marks a
// matching note in s.Held / s.InFlight as Gone so it cannot be redelivered (taken=true).
func (b Box) WithdrawApprovalNote(approvalID string) (removed, taken bool, err error) {
	approvalID = strings.TrimSpace(approvalID)
	if approvalID == "" {
		return false, false, nil
	}
	if _, err := os.Stat(b.path); errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	err = b.update(func(s *state) error {
		match := func(q Note) bool { return q.ApprovalID == approvalID }
		n := len(s.Notes)
		s.Notes = slices.DeleteFunc(s.Notes, match)
		removed = len(s.Notes) < n
		taken = s.markTakenGone(match)
		return nil
	})
	return removed, taken, err
}

// dropBatchNotes removes notes matching drop from the active Held or InFlight batch (identified by batchID when non-empty)
// before delivery so Arrived/Restore see only the notes actually delivered.
func (b Box) dropBatchNotes(batchID string, drop func(Note) bool) error {
	return b.update(func(s *state) error {
		clean := func(slot **flight) {
			f := *slot
			if f == nil || (batchID != "" && f.ID != batchID) {
				return
			}
			f.Notes = slices.DeleteFunc(f.Notes, drop)
			if len(f.Notes) == 0 {
				*slot = nil
			}
		}
		clean(&s.Held)
		clean(&s.InFlight)
		return nil
	})
}

// BatchApprovalIDs returns all unique non-empty ApprovalIDs carried by bt's notes.
func BatchApprovalIDs(bt Batch) []string {
	var out []string
	for _, n := range bt.Notes {
		if id := strings.TrimSpace(n.ApprovalID); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func splitWithdrawnNotes(notes []Note, stoppedHandoffs, revokedApprovals map[string]bool) (kept []Note, droppedHandoffs, droppedKeys []string, droppedAny bool) {
	for _, n := range notes {
		hid := NormalizeHandoffID(n.HandoffID)
		aid := strings.TrimSpace(n.ApprovalID)
		if (hid != "" && stoppedHandoffs[hid]) || (aid != "" && revokedApprovals[aid]) {
			droppedAny = true
			if hid != "" && stoppedHandoffs[hid] && !slices.Contains(droppedHandoffs, hid) {
				droppedHandoffs = append(droppedHandoffs, hid)
			}
			if n.Key != "" {
				droppedKeys = append(droppedKeys, n.Key)
			}
			continue
		}
		kept = append(kept, n)
	}
	return kept, droppedHandoffs, droppedKeys, droppedAny
}

// filterStoppedBatch removes notes whose HandoffID has been marked FalseStart or whose ApprovalID has been revoked
// from bt, its Held/InFlight batch slot, and pending.json before delivery.
func (b Boss) filterStoppedBatch(bt Batch) (filtered Batch, droppedHandoffs []string, droppedAny bool, err error) {
	if len(bt.Notes) == 0 || b.socket == "" {
		return bt, nil, false, nil
	}
	hids := BatchHandoffIDs(bt)
	aids := BatchApprovalIDs(bt)
	if len(hids) == 0 && len(aids) == 0 {
		return bt, nil, false, nil
	}
	store, err := OpenHandoffs(b.socket)
	if err != nil {
		return bt, nil, false, err
	}
	stopped, err := store.stoppedSet(hids)
	if err != nil {
		return bt, nil, false, err
	}
	revoked, err := store.revokedApprovalSet(aids)
	if err != nil {
		return bt, nil, false, err
	}
	if len(stopped) == 0 && len(revoked) == 0 {
		return bt, nil, false, nil
	}
	kept, droppedHandoffs, droppedKeys, droppedAny := splitWithdrawnNotes(bt.Notes, stopped, revoked)
	if !droppedAny {
		return bt, nil, false, nil
	}
	bt.Notes = kept
	dropMatch := func(n Note) bool {
		hid := NormalizeHandoffID(n.HandoffID)
		aid := strings.TrimSpace(n.ApprovalID)
		return (hid != "" && stopped[hid]) || (aid != "" && revoked[aid])
	}
	err = errors.Join(b.dropPendingKeys(droppedKeys), b.Box.dropBatchNotes(bt.id, dropMatch))
	return bt, droppedHandoffs, true, err
}

func confirmStoppedHandoffs(socket string, ids []string) {
	if socket == "" || len(ids) == 0 {
		return
	}
	if store, err := OpenHandoffs(socket); err == nil {
		_ = store.ConfirmStoppedBeforeDelivery(ids...)
	}
}

// approvalTmuxTimeout bounds tmux subprocess calls made while holding approvals.json.lock.
const approvalTmuxTimeout = 5 * time.Second

// ManagerAgent returns the agent kind running the manager session (e.g. agent.Codex, agent.Claude, agent.Agy), or "".
func ManagerAgent(c *tmux.Client) string {
	return coordinatorKind(c, tmux.SessionTarget(Manager))
}

func (b Boss) dropBlockedApprovals(bt Batch, blocked map[string]ApprovalBlockReason) (Batch, []Note, error) {
	if len(blocked) == 0 {
		return bt, nil, nil
	}
	dropIDs := make(map[string]bool, len(blocked))
	for id := range blocked {
		dropIDs[id] = true
	}
	var unconfirmed []Note
	for _, n := range bt.Notes {
		if aid := strings.TrimSpace(n.ApprovalID); aid != "" && blocked[aid] == BlockAlreadySent {
			unconfirmed = append(unconfirmed, n)
		}
	}
	kept, _, droppedKeys, droppedAny := splitWithdrawnNotes(bt.Notes, nil, dropIDs)
	if !droppedAny {
		return bt, nil, nil
	}
	bt.Notes = kept
	dropMatch := func(n Note) bool {
		aid := strings.TrimSpace(n.ApprovalID)
		return aid != "" && dropIDs[aid]
	}
	return bt, unconfirmed, errors.Join(b.dropPendingKeys(droppedKeys), b.Box.dropBatchNotes(bt.id, dropMatch))
}

func (b Boss) withBatchApprovals(bt Batch, now func() time.Time, fn func() (sent bool, err error)) (map[string]ApprovalBlockReason, error) {
	aids := BatchApprovalIDs(bt)
	if len(aids) == 0 || b.socket == "" {
		_, err := fn()
		return nil, err
	}
	store, err := OpenHandoffs(b.socket)
	if err != nil {
		return nil, err
	}
	return store.WithBatchApprovalLock(b.Name, aids, now, fn)
}

// reportUnconfirmedApprovals queues a single non-approval-gated note to the manager (and sender, if distinct)
// for each dropped approved order whose delivery could not be confirmed, surviving a closed manager via pending.json.
// Callers must invoke this outside inbox, pending, and approvals locks.
func (b Boss) reportUnconfirmedApprovals(c *tmux.Client, clk control.Clock, notes []Note) error {
	if b.socket == "" || len(notes) == 0 {
		return nil
	}
	store, err := OpenHandoffs(b.socket)
	if err != nil {
		return err
	}
	now := clk.Now()
	var errs []error
	seen := make(map[string]bool, len(notes))
	for _, n := range notes {
		aid := strings.TrimSpace(n.ApprovalID)
		if aid == "" || seen[aid] {
			continue
		}
		seen[aid] = true
		a, claimed, cerr := store.ClaimApprovalReport(aid, now)
		if cerr != nil {
			errs = append(errs, cerr)
			continue
		}
		if !claimed {
			continue
		}
		label := "order " + aid
		if a.AskID > 0 {
			label = fmt.Sprintf("order #%d (%s)", a.AskID, aid)
		}
		report := Note{
			Key:    pendingKey("unconfirmed:" + aid + ":" + b.Name),
			Kind:   Message,
			Worker: b.Name,
			Text:   fmt.Sprintf("%s to %s: delivery not confirmed, not sent again — check %s", label, b.Name, b.Name),
			At:     now.Unix(),
		}
		targets := []string{Manager}
		if sender := strings.TrimSpace(n.Worker); sender != "" && sender != Manager && sender != b.Name {
			targets = append(targets, sender)
		}
		deliveredAny := false
		for _, target := range targets {
			if rerr := deliverReportNote(c, clk, b.socket, target, report); rerr != nil {
				errs = append(errs, rerr)
			} else {
				deliveredAny = true
			}
		}
		if !deliveredAny {
			if uerr := store.UnclaimApprovalReport(aid); uerr != nil {
				errs = append(errs, uerr)
			}
		}
	}
	return errors.Join(errs...)
}

func deliverReportNote(c *tmux.Client, clk control.Clock, socket, target string, report Note) error {
	if c != nil {
		if tb, err := Recipient(c, target); err == nil {
			f, perr := tb.Place(c, clk, report)
			if f.Queued {
				return nil
			}
			// Fall through to pending.json if target closed mid-Place, otherwise return the error.
			if perr != nil && !tb.gone(c) {
				return perr
			}
		}
	}
	return AddPendingNote(socket, target, report)
}

func (b Boss) finishEmptyOrQuiet(bt Batch, requireAwake bool) (empty bool, err error) {
	if len(bt.Notes) == 0 {
		if bt.id != "" {
			return true, b.Box.got(bt.id)
		}
		return true, nil
	}
	if requireAwake && !slices.ContainsFunc(bt.Notes, func(n Note) bool { return !n.quiet() }) {
		return true, b.Box.Restore(bt)
	}
	return false, nil
}

// health is worker's entry, added when missing.
func (s *state) health(worker string) *health {
	h, ok := s.Workers[worker]
	if !ok {
		h = &health{}
		s.Workers[worker] = h
	}
	return h
}

// maxDelivered is how many idempotent DeliveryIDs an inbox remembers.
const maxDelivered = 500

// add is Add on s, n queued at now (preserving an earlier non-zero n.At from pending).
func (s *state) add(n Note, now time.Time) bool {
	if n.At == 0 || n.At > now.Unix() {
		n.At = now.Unix()
	}
	if n.DeliveryID != "" {
		if slices.Contains(s.Delivered, n.DeliveryID) || slices.ContainsFunc(s.Notes, func(q Note) bool { return q.DeliveryID == n.DeliveryID }) {
			return false
		}
		s.Delivered = append(s.Delivered, n.DeliveryID)
		if len(s.Delivered) > maxDelivered {
			s.Delivered = s.Delivered[len(s.Delivered)-maxDelivered:]
		}
	}
	// A message's sender, an answer's, a start's or a doing's user and a to do item are no worker of this boss: their
	// key would spoil that worker's dedupe; nor would a clear, close or work-done note's (keyed by stretch or deliveryID)
	if !workerless(n.Kind) && n.Kind != ClearIt && n.Kind != CloseIt && n.Kind != WorkDone && n.Kind != IdleRefusal {
		// The same note with other news of the page isn't a repeat: two hooks of one prompt may each queue theirs
		last := n.Key
		if n.OnPage {
			last += "\x00on the page"
		}
		if s.Last[n.Worker] == last {
			return false
		}
		s.Last[n.Worker] = last
	}
	// A decision that now waits on the page, or no longer does: only the latest still queued counts
	if i := slices.IndexFunc(s.Notes, func(q Note) bool {
		return n.Kind == Decision && q.Kind == Decision && q.Worker == n.Worker && q.Of == n.Of && q.Text == n.Text && q.OnPage != n.OnPage
	}); i >= 0 {
		s.Notes[i] = n
		return true
	}
	// What the user does now: only the latest still queued counts
	if i := slices.IndexFunc(s.Notes, func(q Note) bool { return n.Kind == UserOn && q.Kind == UserOn && q.Key == n.Key }); i >= 0 {
		s.Notes[i] = n
		return true
	}
	s.Notes = append(s.Notes, n)
	// The oldest go first, pending notes (kept until received), answers (also to a boss below), starts, ticks (by itself, or the user's) and decisions handed over never: an answered or ticked item is off the
	// list, a started one waits on its note, a handed decision has no one else asking. The user's doing goes last of the
	// rest: the boss's list still says the user is on it (a closed boss's, once reopened)
	over := -maxNotes
	for _, n := range s.Notes {
		// Pending ones don't count: never dropped, they would push out the rest
		if !sure(n) {
			over++
		}
	}
	for ; over > 0; over-- {
		i := slices.IndexFunc(s.Notes, func(n Note) bool {
			return n.Kind != Answered && n.Kind != AskAnswered && n.Kind != Start && n.Kind != UserOn && n.Kind != User && n.Key != tickKey && n.Of == "" && !botNote(n) && !sure(n)
		})
		if q := slices.IndexFunc(s.Notes, func(n Note) bool { return n.quiet() && !botNote(n) && !sure(n) }); q >= 0 {
			// Quiet ones go first: they wait for a turn, and would push out what wakes it
			i = q
		}
		if i < 0 {
			i = slices.IndexFunc(s.Notes, func(n Note) bool { return n.Kind == UserOn })
		}
		if i < 0 {
			break
		}
		s.dropped = append(s.dropped, s.Notes[i])
		s.Notes, s.Dropped = slices.Delete(s.Notes, i, i+1), s.Dropped+1
	}
	return true
}

// Take removes and returns the pending batch, for a hook: one with a pending note stays in Held until HookPrinted.
func (b Box) Take() (Batch, error) {
	var bt Batch
	err := b.update(func(s *state) error {
		bt = s.hold(time.Now())
		return nil
	})
	return bt, err
}

// takeUndelivered atomically removes queued and unacknowledged in-flight notes from b while keeping
// session-scoped provenance (Prompt, Pick, Asking, GoSpent, Prompts) untouched.
func (b Box) takeUndelivered() (notes []Note, inFlight *flight, err error) {
	lock, err := b.lock()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = lock.Close() }()
	s, err := b.read()
	if err != nil {
		return nil, nil, err
	}
	hasFlight := s.InFlight != nil && len(s.InFlight.Notes) > 0
	hasHeld := s.Held != nil && len(s.Held.Notes) > 0
	if len(s.Notes) == 0 && !hasFlight && !hasHeld {
		return nil, nil, nil
	}
	notes = slices.Clone(s.Notes)
	if hasHeld {
		notes = append(slices.Clone(s.Held.Notes), notes...)
	}
	if hasFlight {
		f := *s.InFlight
		f.Notes = slices.Clone(f.Notes)
		inFlight = &f
	}
	takenKeys := map[string]bool{}
	for _, n := range notes {
		takenKeys[n.Key] = true
		if n.TransferID != "" {
			takenKeys[n.TransferID] = true
		}
	}
	if inFlight != nil {
		for _, n := range inFlight.Notes {
			takenKeys[n.Key] = true
			if n.TransferID != "" {
				takenKeys[n.TransferID] = true
			}
		}
	}
	// Remove taken notes from Drained so sure-delivery doesn't misread this cleared box as having received them.
	s.Drained = slices.DeleteFunc(s.Drained, func(k string) bool { return takenKeys[k] })
	s.Notes, s.InFlight, s.Held, s.Dropped, s.DroppedIn, s.PasteNext = nil, nil, nil, 0, "", false
	if s.BotQueued != 0 || s.holdsNote(isRelay) {
		return notes, inFlight, writeDurableJSON(b.path, s)
	}
	return notes, inFlight, writeJSON(b.path, s)
}

// restoreUndelivered puts notes and an optional inFlight batch back ahead of any notes added since.
func (b Box) restoreUndelivered(notes []Note, inFlight *flight) error {
	if len(notes) == 0 && (inFlight == nil || len(inFlight.Notes) == 0) {
		return nil
	}
	return b.update(func(s *state) error {
		if inFlight != nil && len(inFlight.Notes) > 0 {
			if s.InFlight == nil {
				f := *inFlight
				f.Notes = slices.Clone(f.Notes)
				s.InFlight = &f
			} else {
				s.Notes = append(slices.Clone(inFlight.Notes), s.Notes...)
			}
		}
		if len(notes) > 0 {
			s.Notes = append(slices.Clone(notes), s.Notes...)
		}
		return nil
	})
}

func (s *state) take() Batch {
	bt := Batch{Notes: s.Notes, Dropped: s.Dropped, DroppedIn: s.DroppedIn, lost: s.PasteNext}
	s.Notes, s.Dropped, s.DroppedIn, s.PasteNext = nil, 0, "", false
	return bt
}

func (s state) codexInFlight() bool { return s.InFlight != nil && s.InFlight.Text != "" }

func (s state) hasUrgent(manager bool) bool {
	return slices.ContainsFunc(s.Notes, func(n Note) bool { return !n.quiet() && n.urgentFor(manager) })
}

// TakeAwake is Take on a coordinator's Stop: nothing when only quiet notes wait, so they don't keep it going,
// or while a Codex batch is already in flight unless a new urgent note waits in Notes (non-urgent notes wait for
// the in-flight batch's UserPromptSubmit so they go in the same turn).
func (b Box) TakeAwake() (Batch, error) {
	var bt Batch
	err := b.update(func(s *state) error {
		if s.codexInFlight() && !s.hasUrgent(b.manager) {
			return nil
		}
		if s.awake() {
			bt = s.hold(time.Now())
		}
		return nil
	})
	return bt, err
}

// awake reports a note waiting that isn't quiet.
func (s state) awake() bool {
	return slices.ContainsFunc(s.Notes, func(n Note) bool { return !n.quiet() })
}

// collectWindow is how long non-urgent notes wait for more, so notes close together go as one batch; Watch's
// rounds (the previews pane) deliver them, unless the coordinator's hooks or an urgent note take them first.
// DEV_INBOX_COLLECT (a duration) overrides it, for tests: ParseCollect.
var collectWindow = 2 * time.Minute

// managerCollectWindow is collectWindow for the manager's inbox: non-urgent notes (WorkDone, ClearIt, CloseIt,
// non-urgent WaitsOnYou) batch over 10m while urgent notes go at once. DEV_MANAGER_COLLECT overrides it.
var managerCollectWindow = 10 * time.Minute

// ParseCollect sets collectWindow from DEV_INBOX_COLLECT and managerCollectWindow from DEV_MANAGER_COLLECT when set;
// dev runs it at start, a bad value stopping it.
func ParseCollect() error {
	bossWin := collectWindow
	if v, ok := os.LookupEnv("DEV_INBOX_COLLECT"); ok {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return fmt.Errorf("DEV_INBOX_COLLECT=%q is not a duration of 0 or more (such as 30s): unset or fix it", v)
		}
		bossWin = d
	}
	mgrWin := managerCollectWindow
	if v, ok := os.LookupEnv("DEV_MANAGER_COLLECT"); ok {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return fmt.Errorf("DEV_MANAGER_COLLECT=%q is not a duration of 0 or more (such as 10m): unset or fix it", v)
		}
		mgrWin = d
	}
	collectWindow = bossWin
	managerCollectWindow = mgrWin
	return nil
}

// urgentFor reports whether note n wakes a coordinator immediately: every urgent kind, approval-gated orders,
// plus on the manager's inbox non-quiet messages (e.g. a boss's answer to a question probe) and ask-card WaitsOnYou notes.
func (n Note) urgentFor(manager bool) bool {
	if urgent(n.Kind) || strings.TrimSpace(n.ApprovalID) != "" {
		return true
	}
	return manager && (n.Kind == Message || n.ofAsk())
}

// Due reports notes to deliver now: any that isn't quiet when urgent or queued at least the box's collect window ago,
// or a full inbox; or a batch in flight ExpireCodex marked for a resend.
func (b Box) Due(now time.Time, _ bool) (bool, error) {
	s, err := b.locked()
	return s.InFlight != nil && s.InFlight.Resend || s.due(now, b.manager), err
}

func collectWindowFor(manager bool) time.Duration {
	if manager {
		return managerCollectWindow
	}
	return collectWindow
}

func (b Box) collectWindow() time.Duration {
	return collectWindowFor(b.manager)
}

func (s *state) due(now time.Time, manager bool) bool {
	if len(s.Notes) >= maxNotes && s.awake() {
		// A full inbox goes before the cap drops any
		return true
	}
	window := collectWindowFor(manager)
	return slices.ContainsFunc(s.Notes, func(n Note) bool {
		return !n.quiet() && (n.urgentFor(manager) || now.Sub(time.Unix(n.At, 0)) >= window)
	})
}

// pasteGap rate-limits pasted batches: at most one per boss per pasteGap. The boss's own hooks pick up
// the rest when it next stops (unless only quiet ones wait) or the user types.
const pasteGap = 10 * time.Second

// TakeForPaste is Take, but at most once per pasteGap and only when due (Due); it records now as the last
// paste. Put the batch back with Restore if the paste fails. While a Codex batch is in flight it waits unless
// a new urgent note waits in Notes; one with a pending note is in flight until got, and waits while another is.
func (b Box) TakeForPaste(now time.Time, _ bool) (Batch, error) {
	var bt Batch
	err := b.update(func(s *state) error {
		if s.Held != nil || (s.codexInFlight() && !s.hasUrgent(b.manager)) || !s.due(now, b.manager) || now.Sub(time.Unix(s.LastPaste, 0)) < pasteGap {
			return nil
		}
		pending := slices.ContainsFunc(s.Notes, sure)
		if pending && s.InFlight != nil {
			return nil
		}
		bt = s.take()
		s.LastPaste = now.Unix()
		if pending {
			bt.id = batchID("p")
			s.InFlight = bt.flight(now)
		}
		return nil
	})
	return bt, err
}

// Restore puts an undelivered batch back in front of the notes queued since; not one the coordinator showed meanwhile.
func (b Box) Restore(bt Batch) error {
	return b.update(func(s *state) error {
		if bt.id == "" {
			s.restore(bt)
		} else if f := s.release(bt.id); f != nil {
			back := f.batch()
			back.lost = bt.lost
			s.restore(back)
		}
		s.LastPaste = 0
		return nil
	})
}

func (s *state) restore(bt Batch) {
	// A doing note queued since is newer than the one restored
	back := slices.DeleteFunc(slices.Clone(bt.Notes), func(n Note) bool {
		return n.Gone || n.Kind == UserOn && slices.ContainsFunc(s.Notes, func(q Note) bool { return q.Kind == UserOn && q.Key == n.Key })
	})
	s.Notes = append(back, s.Notes...)
	s.Dropped += bt.Dropped
	s.DroppedIn = cmp.Or(s.DroppedIn, bt.DroppedIn)
	s.PasteNext = s.PasteNext || bt.lost
}

// flightTimeout is how long a sent batch may go unshown into the coordinator's rest before it counts as lost.
// A busy Claude shows a message only between tool calls or after its turn, and one waiting on a dialog after the
// dialog, so only a rest counts.
const flightTimeout = 5 * time.Minute

// TakeForSend takes the pending batch to send over Claude's messaging socket and records it in flight. It takes
// nothing while a batch is in flight or none is due (Due); paste reports pending notes left to the paste after
// a lost batch (PasteNext).
func (b Box) TakeForSend(now time.Time, _ bool) (bt Batch, paste bool, err error) {
	err = b.update(func(s *state) error {
		if s.InFlight != nil || s.Held != nil || !s.due(now, b.manager) {
			return nil
		}
		if s.PasteNext {
			paste = true
			return nil
		}
		bt = s.take()
		bt.id = batchID("s")
		s.InFlight = bt.flight(now)
		return nil
	})
	return bt, paste, err
}

// Unsend puts the batch in flight, which couldn't be sent, back in front of the notes queued since.
func (b Box) Unsend() error {
	return b.update(func(s *state) error {
		if s.InFlight != nil {
			s.abandon(s.InFlight)
			s.restore(s.InFlight.batch())
			s.InFlight = nil
		}
		return nil
	})
}

// Arrived clears the batch in flight when prompt, from the coordinator's UserPromptSubmit, contains its message
// (a Codex batch: starts with its codexMark, so a prompt quoting it doesn't count);
// a prompt dev didn't send (devTyped) is kept as the user's latest, from now.
func (b Box) Arrived(prompt string, now time.Time) error {
	return b.update(func(s *state) error {
		if f := s.InFlight; f != nil {
			switch {
			// Only its lines: an older dev writing the inbox since left out DroppedIn, which the sent text names
			case f.Text == "" && strings.Contains(prompt, f.batch().lines()+"\n"):
				s.InFlight = nil
			case f.Text != "" && strings.HasPrefix(strings.TrimSpace(prompt), codexMark(f.ID)):
				s.seen(f.ID)
				s.InFlight = nil
			}
		}
		if strings.TrimSpace(prompt) != "" && !devTyped(prompt) {
			s.Prompts++
			s.Prompt = &Prompt{Text: clip(prompt), At: now.Unix(), N: s.Prompts}
		}
		return nil
	})
}

// Picked keeps picks, the user's in the coordinator's AskUserQuestion (agent.HookPick), as their latest prompt and pick.
func (b Box) Picked(picks []agent.Pick, now time.Time) error {
	var words []string
	for _, p := range picks {
		if p.Answer != "" {
			words = append(words, p.String())
		}
	}
	p := &Prompt{Text: clip(strings.Join(words, "; ")), At: now.Unix(), Pick: true}
	if len(picks) == 1 {
		p.Question, p.Answer = picks[0].Question, picks[0].Answer
		p.Typed = picks[0].Typed()
	}
	if len(picks) > 1 {
		for _, k := range picks {
			p.Asks = append(p.Asks, Asked{Question: k.Question, Answer: k.Answer, Typed: k.Typed()})
			p.HandOnMixed = p.HandOnMixed || IsHandOn(k.Question, k.Labels)
		}
	}
	return b.update(func(s *state) error {
		s.Prompts++
		p.N = s.Prompts
		pick := *p
		pick.Asks = slices.Clone(p.Asks)
		// Its dialog answered: no question is up any more
		s.Prompt, s.Pick, s.Asking = p, &pick, nil
		return nil
	})
}

// Claim spends p, the pick an answer is relayed from: refused once spent or when the user said something since.
func (b Box) Claim(p Prompt) error {
	return b.claim(p, -1, func(s *state) *Prompt { return s.Prompt }, "the user said something since: look again")
}

// ClaimPick is Claim for p, the user's latest pick (LatestPick), or for its question i of several (Asks; -1 for
// a pick of one): typed prompts since don't refuse it, a pick since does.
func (b Box) ClaimPick(p Prompt, i int) error {
	return b.claim(p, i, func(s *state) *Prompt { return s.Pick }, "the user picked something since: look again")
}

// claim spends p, or its question i (-1: the whole pick), refused unless p is latest(s) and that is unspent.
func (b Box) claim(p Prompt, i int, latest func(*state) *Prompt, since string) error {
	return b.update(func(s *state) error {
		switch q := latest(s); {
		case !q.is(p):
			return errors.New(since)
		case !q.has(i) && i < 0:
			return errors.New("the user's pick was of several questions: this one needs its own card answered")
		case !q.has(i):
			return fmt.Errorf("the user's pick has no question %d: look again", i+1)
		case i >= 0 && q.Asks[i].Spent:
			return errors.New("the user's pick on this question was used already: this one needs its own card answered")
		case i < 0 && q.Spent:
			return errors.New("the user's latest pick was used already: this one needs its own card answered")
		}
		s.spend(p, i, true)
		return nil
	})
}

// Unclaim gives back p, or its question i (-1: the whole pick), claimed for an answer that was refused, wherever it
// is still the latest prompt or pick.
func (b Box) Unclaim(p Prompt, i int) error {
	return b.update(func(s *state) error {
		s.spend(p, i, false)
		return nil
	})
}

// spend marks p, or its question i (-1: the whole pick), spent or not in both places it is kept: one pick, or one
// question of a pick of several, is good for one answer.
func (s *state) spend(p Prompt, i int, spent bool) {
	for _, q := range []*Prompt{s.Prompt, s.Pick} {
		switch {
		case !q.is(p) || !q.has(i):
		case i < 0:
			q.Spent = spent
		default:
			q.Asks[i].Spent = spent
		}
	}
}

// ClaimPair marks p, the prompt a pairing popup is opened for: refused once one was or when the user said something since.
func (b Box) ClaimPair(p Prompt) error {
	return b.update(func(s *state) error {
		switch {
		case !s.Prompt.is(p):
			return errors.New("the user said something since: look again")
		case s.Prompt.Paired:
			return errors.New("the user's latest prompt paired a phone already: ask them to say so again")
		}
		s.Prompt.Paired = true
		return nil
	})
}

// UnclaimPair gives back p, claimed for a popup that didn't open, unless the user said something since.
func (b Box) UnclaimPair(p Prompt) error {
	return b.update(func(s *state) error {
		if s.Prompt.is(p) {
			s.Prompt.Paired = false
		}
		return nil
	})
}

// is reports p the same prompt as q, spent or paired or not, its questions too; their N only when both have one, as an
// older dev writing the inbox leaves it out.
func (p *Prompt) is(q Prompt) bool {
	same := func(a, b Asked) bool { return a.Question == b.Question && a.Answer == b.Answer && a.Typed == b.Typed }
	return p != nil && p.Text == q.Text && p.At == q.At && (p.N == q.N || p.N == 0 || q.N == 0) && p.Pick == q.Pick && p.Question == q.Question &&
		p.Answer == q.Answer && p.Typed == q.Typed && p.HandOnMixed == q.HandOnMixed && slices.EqualFunc(p.Asks, q.Asks, same)
}

// has reports i one of p's questions (Asks), or -1 for a pick that has none.
func (p *Prompt) has(i int) bool {
	return i < len(p.Asks) && (i < 0) == (len(p.Asks) == 0)
}

// maxGoSpent is how many spent typed gos a box keeps: a send reading an older one while others claim newer still
// finds it spent.
const maxGoSpent = 1000

// ClaimGo spends g, the user's typed go or command: refused once spent.
func (b Box) ClaimGo(g Go) error {
	return b.claimGo(g, maxGoSpent, "the user's latest message was used for a send already"+askAgain)
}

// ClaimGoForever spends g in a durable cross-restart claim store (never trimmed).
func (b Box) ClaimGoForever(g Go) error {
	return b.claimGo(g, 0, "the user's latest message was used for a send already"+askAgain)
}

// ClaimChatAnswer spends g, the user's chat message closing an open card: refused once spent by any send or card answer.
func (b Box) ClaimChatAnswer(g Go) error {
	return b.claimGo(g, maxGoSpent, "the user's latest message was already used: the card stays open")
}

// ClaimChatAnswerForever spends g in a durable cross-restart claim store (never trimmed).
func (b Box) ClaimChatAnswerForever(g Go) error {
	return b.claimGo(g, 0, "the user's latest message was already used: the card stays open")
}

// ClaimScreenshot spends g, a picture-only message, for good: its claims are never trimmed.
func (b Box) ClaimScreenshot(g Go) error {
	return b.claimGo(g, 0, "the user's latest message was used for a send already"+askAgain)
}

func (b Box) claimGo(g Go, limit int, usedMsg string) error {
	// A command is claimed per boss ("<uuid> <boss>"), a go/chat-answer once ("<uuid>"): neither after the other on one message
	msg, _, perBoss := strings.Cut(g.UUID, " ")
	return b.update(func(s *state) error {
		if slices.ContainsFunc(s.GoSpent, func(id string) bool {
			return id == g.UUID || perBoss && id == msg || !perBoss && strings.HasPrefix(id, msg+" ")
		}) {
			return errors.New(usedMsg)
		}
		s.GoSpent = append(s.GoSpent, g.UUID)
		if limit > 0 && len(s.GoSpent) > limit {
			s.GoSpent = s.GoSpent[len(s.GoSpent)-limit:]
		}
		return nil
	})
}

// GoSpentCopy returns a copy of GoSpent entries recorded in b (used when migrating a recreated manager session).
func (b Box) GoSpentCopy() ([]string, error) {
	s, err := b.locked()
	if err != nil {
		return nil, err
	}
	return slices.Clone(s.GoSpent), nil
}

// ImportClaims copies prior GoSpent claim keys into b (never trimmed), idempotently preserving pre-upgrade claims.
func (b Box) ImportClaims(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return b.update(func(s *state) error {
		for _, k := range keys {
			if k != "" && !slices.Contains(s.GoSpent, k) {
				s.GoSpent = append(s.GoSpent, k)
			}
		}
		return nil
	})
}

// UnclaimGo gives back g, claimed for a send that didn't reach the boss.
func (b Box) UnclaimGo(g Go) error {
	return b.update(func(s *state) error {
		s.GoSpent = slices.DeleteFunc(s.GoSpent, func(id string) bool { return id == g.UUID })
		return nil
	})
}

// unhand drops worker's hand-over mark (handOver), writing only when it has one.
func (b Box) unhand(worker string) error {
	s, err := b.locked()
	if h := s.Workers[worker]; err != nil || h == nil || h.Handed == "" || (h.Page != "" && h.Handed == h.Page) {
		return err
	}
	return b.update(func(s *state) error {
		if h := s.Workers[worker]; h != nil && !(h.Page != "" && h.Handed == h.Page) {
			h.Handed = ""
		}
		return nil
	})
}

// DropPrompt drops the user's latest prompt (Arrived) and a pick on a hand-on question, keeping an item's pick for
// its relay (ClaimPick).
func (b Box) DropPrompt() error {
	return b.update(func(s *state) error {
		s.Prompt = nil
		if s.Pick != nil && strings.HasPrefix(strings.ToLower(FirstLine(s.Pick.Question)), "hand on to ") {
			s.Pick = nil
		}
		return nil
	})
}

// ForgetPrompt drops the user's latest prompt (Arrived), pick (Picked) and the question up (SetAsking), for a new conversation.
func (b Box) ForgetPrompt() error {
	return b.update(func(s *state) error {
		s.Prompt, s.Pick, s.Asking = nil, nil, nil
		return nil
	})
}

// clip is s with whitespace collapsed, cut to maxText in the middle, as a prompt's answer may be at either end.
func clip(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText/2-1]) + " … " + string(r[len(r)-maxText/2+2:])
	}
	return s
}

// UserPrompt is the user's latest prompt to the coordinator (Arrived), nil before any.
func (b Box) UserPrompt() (*Prompt, error) {
	s, err := b.locked()
	return s.Prompt, err
}

// LatestPick is the user's latest pick in the coordinator (Picked), typed prompts since or not; nil before any.
func (b Box) LatestPick() (*Prompt, error) {
	s, err := b.locked()
	return s.Pick, err
}

// locked reads the state under the box's lock.
func (b Box) locked() (state, error) {
	lock, err := b.lock()
	if err != nil {
		return state{}, err
	}
	defer func() { _ = lock.Close() }()
	return b.read()
}

func stripApprovalNotes(notes []Note) (keep, dropped []Note) {
	for _, n := range notes {
		if strings.TrimSpace(n.ApprovalID) != "" {
			if !n.Gone {
				dropped = append(dropped, n)
			}
			continue
		}
		keep = append(keep, n)
	}
	return keep, dropped
}

func noteKeys(notes []Note) []string {
	var keys []string
	for _, n := range notes {
		if n.Key != "" {
			keys = append(keys, n.Key)
		}
	}
	return keys
}

// restoreBatchWithoutApprovals drops approval-gated notes from bt (and its InFlight slot) after an
// unknown-outcome delivery failure so they are never retried, restoring any remaining non-approval notes.
func (b Box) restoreBatchWithoutApprovals(bt Batch) (dropped []Note, keptNonApproval bool, err error) {
	err = b.update(func(s *state) error {
		src := bt
		if bt.id != "" {
			if f := s.release(bt.id); f != nil {
				src = f.batch()
				src.lost = bt.lost
			} else {
				return nil
			}
		}
		src.Notes, dropped = stripApprovalNotes(src.Notes)
		if len(src.Notes) > 0 || src.Dropped > 0 {
			s.restore(src)
			s.LastPaste = 0
			keptNonApproval = true
		}
		return nil
	})
	return dropped, keptNonApproval, err
}

// unsendWithoutApprovals drops approval-gated notes from InFlight (matching match when non-nil) after an
// unknown-outcome delivery failure, restoring only non-approval notes.
func (b Box) unsendWithoutApprovals(match func(*flight) bool) (dropped []Note, keptNonApproval bool, err error) {
	err = b.update(func(s *state) error {
		f := s.InFlight
		if f == nil || (match != nil && !match(f)) {
			return nil
		}
		s.abandon(f)
		src := f.batch()
		src.Notes, dropped = stripApprovalNotes(src.Notes)
		if len(src.Notes) > 0 || src.Dropped > 0 {
			s.restore(src)
			keptNonApproval = true
		}
		s.InFlight = nil
		return nil
	})
	return dropped, keptNonApproval, err
}

// Expire puts the batch in flight back, for the paste, once it went unshown flightTimeout into the coordinator's
// rest, which began at rest (zero while it doesn't rest); expired reports it.
// Notes carrying an ApprovalID are never restored or retried after an unknown delivery outcome.
func (b Box) Expire(now, rest time.Time) (expired bool, err error) {
	expired, _, err = b.expireWithDropped(now, rest)
	return expired, err
}

func (b Box) expireWithDropped(now, rest time.Time) (expired bool, dropped []Note, err error) {
	err = b.update(func(s *state) error {
		if s.InFlight == nil || rest.IsZero() || now.Unix()-max(rest.Unix(), s.InFlight.At) < int64(flightTimeout.Seconds()) {
			return nil
		}
		src := s.InFlight.batch()
		src.Notes, dropped = stripApprovalNotes(src.Notes)
		if len(src.Notes) > 0 || src.Dropped > 0 {
			s.restore(src)
			s.PasteNext = true
		}
		s.InFlight, expired = nil, true
		return nil
	})
	return expired, dropped, err
}

// workers is each worker's health, read under the lock.
func (b Box) workers() (map[string]*health, error) {
	lock, err := b.lock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	s, err := b.read()
	return s.Workers, err
}

// Unanswered reports whether worker's last turn ended asking a question not answered yet (its next prompt clears it).
func (b Box) Unanswered(worker string) (bool, error) {
	ws, err := b.workers()
	return unanswered(ws[worker]), err
}

func unanswered(h *health) bool {
	return h != nil && (h.Question != "" || h.AskedOff)
}

// RestNotes reads atomic snapshots without taking delivery locks or pulling
// pending notes into a live inbox. An empty worker checks the boss's own inbox.
func (b Box) RestNotes(boss, worker string) (string, error) {
	s, err := b.read()
	if err != nil {
		return "", err
	}
	if worker != "" && unanswered(s.Workers[worker]) {
		return "unanswered question", nil
	}
	path, err := pendingPath(b.socket, boss)
	if err != nil {
		return "", err
	}
	pending, err := readPending(path)
	if err != nil {
		return "", err
	}
	waits := func(n Note) bool {
		return !n.Gone && !n.quiet() && (worker == "" || n.Worker == worker && n.Kind != IdleRefusal)
	}
	if slices.ContainsFunc(s.Notes, waits) || slices.ContainsFunc(pending, waits) ||
		s.InFlight != nil && slices.ContainsFunc(s.InFlight.Notes, waits) ||
		s.Held != nil && slices.ContainsFunc(s.Held.Notes, waits) {
		return "undelivered note", nil
	}
	return "", nil
}

// Pending reports whether notes other than quiet ones wait, or a sent batch waits to be shown.
// Quiet ones hold no clear or close (bossclear): a clear keeps them for the next turn, a close drops them but messages,
// which its next session gets (Boss.keep).
func (b Box) Pending() (bool, error) {
	lock, err := b.lock()
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	s, err := b.read()
	return s.awake() || s.InFlight != nil || s.Held != nil, err
}

// Sent reports a batch on its way to the coordinator, not shown or printed yet.
func (b Box) Sent() (bool, error) {
	s, err := b.locked()
	return s.InFlight != nil || s.Held != nil, err
}
