package serve

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/todo"
)

// LiveDialogOption mirrors a selectable choice of an active terminal dialog.
type LiveDialogOption struct {
	Num      int    `json:"num"`
	Label    string `json:"label"`
	Desc     string `json:"desc,omitempty"`
	Checkbox bool   `json:"checkbox,omitempty"`
	Checked  bool   `json:"checked,omitempty"`
	// Permanent: the option allows more than the one call, so the page asks once more and the reply must say so
	Permanent bool `json:"permanent,omitempty"`
	// Keeps is how long a permanent option holds (KeepsProject …); "": dev can't tell
	Keeps string `json:"keeps,omitempty"`
}

const (
	KeepsProject = "project" // for good: a rule in the project's .claude/settings.local.json, its worktrees' too
	KeepsSession = "session" // until the worker's session ends
	KeepsMode    = "mode"    // the session's permission mode changes
)

// LiveDialog is an active terminal permission/question dialog verified on screen.
type LiveDialog struct {
	Session       string             `json:"session"`
	Project       string             `json:"project,omitempty"`
	Agent         string             `json:"agent,omitempty"`
	Tool          string             `json:"tool"`
	Nonce         string             `json:"nonce,omitempty"`
	Key           string             `json:"key,omitempty"`
	Title         string             `json:"title,omitempty"`
	Command       string             `json:"command,omitempty"`
	CommandSHA256 string             `json:"command_sha256,omitempty"`
	File          string             `json:"file,omitempty"`
	URL           string             `json:"url,omitempty"`
	Truncated     bool               `json:"truncated,omitempty"`
	OpenedAt      int64              `json:"opened_at,omitempty"`
	Options       []LiveDialogOption `json:"options,omitempty"`
	Multi         bool               `json:"multi,omitempty"`
	Tabs          []string           `json:"tabs,omitempty"`
	// Boss is the session that started the worker asking
	Boss string `json:"boss,omitempty"`
	// Head, Body and Note are what a permission prompt shows above, in and under its frame
	Head string `json:"head,omitempty"`
	Body string `json:"body,omitempty"`
	Note string `json:"note,omitempty"`
	// DeniesAt: when (Unix), to a second or two, Claude answers the prompt itself, with a No, unless a key at the
	// terminal stops its countdown
	DeniesAt int64 `json:"denies_at,omitempty"`
	// ReadOnly: no option can be sent from this device's page. Cut: from none, as dev doesn't see the whole prompt;
	// Answered: from none any more, a key was sent
	ReadOnly bool `json:"read_only"`
	// NoRight: read-only only as this device has no right to answer
	NoRight  bool   `json:"no_right,omitempty"`
	Cut      bool   `json:"cut,omitempty"`
	Answered bool   `json:"answered,omitempty"`
	GotoCmd  string `json:"goto_cmd"`
	// Questions are those of a Claude's AskUserQuestion that waits on the page, not in the terminal: whole, and answered
	// with a QuestionReply that names Nonce (the call) and Key (its content)
	Questions []LiveQuestion `json:"questions,omitempty"`
	// Unseen: characters a reader can't see are written out in Questions, or in a Held prompt's text, as [U+202E]
	Unseen bool `json:"unseen,omitempty"`
	// Held: a permission prompt that waits on the page, as Questions do: the terminal shows none until a DialogReply
	// with Terminal hands it over. Cwd is the folder its command runs in
	Held bool   `json:"held,omitempty"`
	Cwd  string `json:"cwd,omitempty"`
}

type LiveQuestion struct {
	Question string               `json:"question"`
	Header   string               `json:"header,omitempty"`
	Multi    bool                 `json:"multi,omitempty"`
	Options  []LiveQuestionOption `json:"options,omitempty"`
	// NoText: it takes its options only, no answer in the user's own words
	NoText bool `json:"no_text,omitempty"`
}

type LiveQuestionOption struct {
	Label       string `json:"label"`
	Desc        string `json:"desc,omitempty"`
	Preview     string `json:"preview,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// waits is all a device without the right to answer d, a Codex approval, learns of it: who waits, where and since when.
func (d LiveDialog) waits() LiveDialog {
	return LiveDialog{Session: d.Session, Project: d.Project, Boss: d.Boss, Agent: d.Agent, Tool: d.Tool, OpenedAt: d.OpenedAt, GotoCmd: d.GotoCmd,
		Held: d.Held, Answered: d.Answered, ReadOnly: true, NoRight: d.Held} // one in the terminal no device answers
}

// scrub puts all d shows of the prompt through f.
func (d *LiveDialog) scrub(f func(string) string) {
	d.Options = slices.Clone(d.Options)
	for i := range d.Options {
		o := &d.Options[i] // a label goes on in its desc, and f may have to see both
		o.Label, o.Desc, _ = strings.Cut(f(o.Label+"\n"+o.Desc), "\n")
	}
	d.Title, d.Head, d.Body, d.Note, d.Cwd = f(d.Title), f(d.Head), f(d.Body), f(d.Note), f(d.Cwd)
	d.Questions = slices.Clone(d.Questions)
	for i := range d.Questions {
		q := &d.Questions[i]
		q.Question, q.Header, q.Options = f(q.Question), f(q.Header), slices.Clone(q.Options)
		for k := range q.Options {
			o := &q.Options[k]
			o.Label, o.Desc, o.Preview = f(o.Label), f(o.Desc), f(o.Preview)
		}
	}
}

// QuestionReply answers the questions the page showed, told by their call (nonce) and content (key), one pick each; or
// with Terminal opens their dialog in the terminal.
type QuestionReply struct {
	Session  string         `json:"session"`
	Nonce    string         `json:"nonce"`
	Key      string         `json:"key"`
	Picks    []pageask.Pick `json:"picks"`
	Terminal bool           `json:"terminal"`
}

func (r *QuestionReply) check() string {
	if r.Nonce == "" || r.Key == "" || r.Terminal == (len(r.Picks) > 0) {
		return "send the nonce and key of the questions shown, and picks or terminal"
	}
	return ""
}

// DialogReply is an option for the prompt the page showed, told by its session, nonce, key and command hash; or with
// Terminal, for a Held one, no option: its dialog opens in the terminal.
type DialogReply struct {
	Session       string `json:"session"`
	Nonce         string `json:"nonce"`
	Key           string `json:"key"`
	CommandSHA256 string `json:"command_sha256"`
	Option        int    `json:"option"`
	Confirmed     bool   `json:"confirmed"`
	Terminal      bool   `json:"terminal"`
}

func (r *DialogReply) check() string {
	if r.Session == "" || r.Nonce == "" || r.Key == "" || r.Option < 0 || r.Terminal == (r.Option > 0) {
		return "send the session, nonce, key, command_sha256 and option of the prompt shown, or terminal for one held on the page"
	}
	return ""
}

// What a DialogReply led to; nothing was sent for ReplyChanged and ReplyGone.
const (
	ReplySent    = "sent"    // the prompt took the key
	ReplyOpen    = "open"    // the key was sent, the prompt stayed
	ReplyChanged = "changed" // the worker asks something else now
	ReplyGone    = "gone"
)

type DialogReplyResult struct {
	Result string `json:"result"`
	// CountedOut, with ReplyGone: the prompt's countdown was over, so Claude denied it itself, unless somebody answered
	// at the terminal first. A field, not a result: a page loaded before it was added knows only the results above.
	CountedOut bool `json:"counted_out,omitempty"`
}

// RunningBoss is a read-only summary of one running dev boss session for the /manager side menu (#657).
type RunningBoss struct {
	Name           string          `json:"name"`
	State          string          `json:"state"`
	Label          string          `json:"label"`
	WorkersWorking int             `json:"workers_working,omitempty"`
	Workers        []RunningWorker `json:"workers,omitempty"`
	// Line is what the boss does, in one line; nil when there is nothing to say.
	Line *BossLine `json:"line,omitempty"`
}

type RunningWorker struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Agent string `json:"agent"`
	Task  string `json:"task,omitempty"`
	// Model and Effort are what it was started with; "" when not given.
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// ActiveAt and StuckSince are moments in unix seconds (control.Agent), so the state doesn't change by the minute.
	ActiveAt   int64 `json:"active_at,omitempty"`
	StuckSince int64 `json:"stuck_since,omitempty"`
	// StepsDone of Steps, as the worker reported them; Steps is 0 when it didn't.
	StepsDone int `json:"steps_done,omitempty"`
	Steps     int `json:"steps,omitempty"`
}

const (
	BossLineWorking = "working" // Titles[0] is the line, More the other working workers
	BossLineAsks    = "asks"
	BossLineLimit   = "limit"
	BossLineWait    = "wait"
	BossLineDone    = "done" // Text, then Titles[0]
	BossLineState   = "state"
)

// BossLine is a boss's line on /manager: its words, and the full item titles a tap opens.
type BossLine struct {
	Kind   string   `json:"kind"`
	Text   string   `json:"text,omitempty"`
	More   int      `json:"more,omitempty"`
	Titles []string `json:"titles,omitempty"`
}

// ManagerHandoffRating mirrors R2 (#705) decision rating fields for the /manager Decisions inbox.
type ManagerHandoffRating struct {
	Verdict      string `json:"verdict"`
	WhyNot       string `json:"why_not,omitempty"`
	Actor        string `json:"actor"`
	Via          string `json:"via"`
	At           int64  `json:"at"`
	Unverified   bool   `json:"unverified,omitempty"`
	SourceLabel  string `json:"source_label,omitempty"`
	BatchID      string `json:"batch_id,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Bot          string `json:"bot,omitempty"`
	UserQuote    string `json:"user_quote,omitempty"`
	ConfirmQuote string `json:"confirm_quote,omitempty"`
}

// ManagerHandoff is a no-card handoff shown in the /manager Decisions inbox.
type ManagerHandoff struct {
	ID          string                `json:"id"`
	Kind        string                `json:"kind,omitempty"`
	Boss        string                `json:"boss"`
	Line        string                `json:"line"`
	Brief       string                `json:"brief,omitempty"`
	Go          string                `json:"go,omitempty"`
	Why         string                `json:"why,omitempty"`
	Source      string                `json:"source,omitempty"`
	Delivery    string                `json:"delivery,omitempty"`
	At          int64                 `json:"at"`
	Stoppable   bool                  `json:"stoppable,omitempty"`
	FalseStart  bool                  `json:"false_start,omitempty"`
	CancelState string                `json:"cancel_state,omitempty"`
	StoppedAt   int64                 `json:"stopped_at,omitempty"`
	StoppedBy   string                `json:"stopped_by,omitempty"`
	Rating      *ManagerHandoffRating `json:"rating,omitempty"`
}

// ManagerRateResult is returned by POST /v1/manager/handoffs/rate.
type ManagerRateResult struct {
	OK      bool                  `json:"ok"`
	ID      string                `json:"id"`
	Rating  *ManagerHandoffRating `json:"rating,omitempty"`
	Message string                `json:"message,omitempty"`
}

// ManagerDecisionsQuery controls GET /v1/manager/decisions filtering and pagination.
type ManagerDecisionsQuery struct {
	Project        string
	Days           int
	Unrated        bool
	IncludeAnswers bool
	Limit          int // 0 = all
}

// ManagerDecisionsResponse is returned by GET /v1/manager/decisions.
type ManagerDecisionsResponse struct {
	Decisions []todo.DecisionRecord `json:"decisions"`
	Total     int                   `json:"total"`
	Unrated   int                   `json:"unrated"`
	HasMore   bool                  `json:"has_more,omitempty"`
	// HiddenJournals are the projects whose decisions aren't in it, and why; only when every project is read
	HiddenJournals []todo.HiddenJournal `json:"hidden_journals,omitempty"`
}

// ManagerDecisionRateResult is returned by POST /v1/manager/decisions/rate.
type ManagerDecisionRateResult struct {
	OK      bool                 `json:"ok"`
	Project string               `json:"project"`
	Seq     uint64               `json:"seq"`
	Rating  *todo.DecisionRating `json:"rating,omitempty"`
	Message string               `json:"message,omitempty"`
}

// DecisionJournalStamp is a lightweight per-project journal change marker for SSE invalidation.
type DecisionJournalStamp struct {
	Project     string
	Size        int64
	ModTimeNano int64
	BossRunning bool
}

// ManagerHandOnPolicy summarizes selective card-skipping status and false-start counters for /manager.
type ManagerHandOnPolicy struct {
	RequireCards      bool   `json:"require_cards"`
	Reason            string `json:"reason,omitempty"`
	WindowTotal       int    `json:"window_total"`
	WindowFalseStarts int    `json:"window_false_starts"`
	ConsecutiveFalse  int    `json:"consecutive_false_starts"`
	Last7dTotal       int    `json:"last_7d_total"`
	Last7dFalseStarts int    `json:"last_7d_false_starts"`
}

// ManagerStopResult is returned by POST /v1/manager/handoffs/stop.
type ManagerStopResult struct {
	OK              bool                `json:"ok"`
	ID              string              `json:"id"`
	Boss            string              `json:"boss"`
	AlreadyStopped  bool                `json:"already_stopped,omitempty"`
	CancelState     string              `json:"cancel_state,omitempty"`
	CancelledQueued bool                `json:"cancelled_queued,omitempty"`
	Interrupted     []string            `json:"interrupted,omitempty"`
	AutoFallback    bool                `json:"auto_fallback,omitempty"`
	Policy          ManagerHandOnPolicy `json:"policy"`
	Message         string              `json:"message"`
}

// ManagerMessageImage references a server-validated web screenshot by its allowlisted ID only (never a filesystem path).
type ManagerMessageImage struct {
	ID string `json:"id"`
}

// ManagerQueueItem is the public view of a FIFO-queued /manager message in ManagerState.
// It never exposes local filesystem image paths.
type ManagerQueueItem struct {
	ID          string                `json:"id"`
	ClientMsgID string                `json:"client_msg_id"`
	TextPreview string                `json:"text_preview"`
	ImageCount  int                   `json:"image_count"`
	Images      []ManagerMessageImage `json:"images,omitempty"`
	EnqueuedAt  int64                 `json:"enqueued_at"`
	Position    int                   `json:"position"`
}

// ManagerQueueDeleteResult is returned by DELETE /v1/manager/queue/{id} and DELETE /v1/manager/queue.
type ManagerQueueDeleteResult struct {
	OK      bool   `json:"ok"`
	ID      string `json:"id,omitempty"`
	Removed int    `json:"removed"`
}

// ManagerState summarizes the live manager session and open user decisions.
type ManagerState struct {
	Running       bool          `json:"running"`
	Agent         string        `json:"agent,omitempty"`
	Model         string        `json:"model,omitempty"`
	State         string        `json:"state,omitempty"`
	ResetAt       string        `json:"reset_at,omitempty"`
	SessionID     string        `json:"session_id,omitempty"`
	OpenQuestions int           `json:"open_questions"`
	UrgentDialogs int           `json:"urgent_dialogs"`
	ActiveBosses  int           `json:"active_bosses"`
	Bosses        []RunningBoss `json:"bosses,omitempty"`
	StreamVersion string        `json:"stream_version,omitempty"`
	// DialogsVersion and DecisionsVersion change with the prompts and the decision journals: the page reads those only then
	DialogsVersion   string `json:"dialogs_version,omitempty"`
	DecisionsVersion string `json:"decisions_version,omitempty"`
	// Context is the share of its context window in use, percent; nil when unknown
	Context *int `json:"context,omitempty"`
	// Clear is its latest clear, running or ended within a day; nil for none
	Clear *bossclear.Status `json:"clear,omitempty"`
	// ClearError is why Clear can't be read
	ClearError string `json:"clear_error,omitempty"`
	// RecentHandoffs are recent no-card handoffs (newest first) for the one-click "Zatrzymaj" UI.
	RecentHandoffs []ManagerHandoff `json:"recent_handoffs,omitempty"`
	// RecentHandoffsTotal is the total number of delivered no-card handoffs available in history.
	RecentHandoffsTotal int `json:"recent_handoffs_total,omitempty"`
	// HandoffsHasMore is true when older no-card handoffs exist beyond RecentHandoffs.
	HandoffsHasMore bool `json:"handoffs_has_more,omitempty"`
	// HandOnPolicy is the selective card-skipping policy and false-start counter summary.
	HandOnPolicy *ManagerHandOnPolicy `json:"hand_on_policy,omitempty"`
	// Queue lists FIFO-queued /manager messages waiting for delivery (never contains local file paths).
	Queue []ManagerQueueItem `json:"queue,omitempty"`
	// QueueWaitReason explains why queued messages are waiting: working | terminal_draft | dialog | clearing | offline | "".
	QueueWaitReason string `json:"queue_wait_reason,omitempty"`
	// TestMode marks an isolated dev serve --test process.
	TestMode bool `json:"test_mode,omitempty"`
	// AnswersPrompts: the requesting device may answer permission prompts.
	AnswersPrompts bool `json:"answers_prompts,omitempty"`
	// AnswersQuestions: it may answer Claude's own questions, and turn them on the page on and off.
	AnswersQuestions bool `json:"answers_questions,omitempty"`
	// QuestionsOff: the user turned them off, so they open in the terminal.
	QuestionsOff bool `json:"questions_off,omitempty"`
	// ApprovalsOff: the same of the Codex approvals, for a device with AnswersPrompts.
	ApprovalsOff bool `json:"approvals_off,omitempty"`
	// MayRate: the requesting device may rate decisions/handoffs and overrule decisions.
	MayRate bool `json:"may_rate,omitempty"`
	// AutoMode is the current Auto Mode status (fail-closed when expired).
	AutoMode *auto.Status `json:"auto_mode,omitempty"`
	// MayEnableAutoMode: the requesting off-Mac device may enable Auto Mode from the UI.
	MayEnableAutoMode bool `json:"may_enable_auto_mode,omitempty"`
	// AutoModeVersion changes whenever auto-mode state or audit files change.
	AutoModeVersion string `json:"auto_mode_version,omitempty"`
}

// AutoModeAuditResponse is returned by GET /v1/manager/auto-mode/audit.
type AutoModeAuditResponse struct {
	Entries []auto.AuditEntry `json:"entries"`
	Total   int               `json:"total"`
	Filter  string            `json:"filter"`
}

// ClearCheck is why the manager can't be cleared now, none when it can, and its context share.
type ClearCheck struct {
	Reasons []string `json:"reasons"`
	Context *int     `json:"context,omitempty"`
}

// ManagerSession describes one manager conversation transcript epoch (current or archived).
type ManagerSession struct {
	SessionID      string `json:"session_id"`
	Agent          string `json:"agent"`
	TranscriptPath string `json:"transcript_path"`
	ArchivedAt     int64  `json:"archived_at,omitempty"`
}

// ManagerMessage is a normalized server-filtered turn/event in the manager chat stream.
type ManagerMessage struct {
	ID          string                `json:"id"`
	SessionID   string                `json:"session_id"`
	Timestamp   int64                 `json:"timestamp,omitempty"`
	Role        string                `json:"role"` // user | manager | system
	Kind        string                `json:"kind"` // chat | inbox_pill | divider
	Text        string                `json:"text"`
	Images      []ManagerMessageImage `json:"images,omitempty"`
	Via         string                `json:"via,omitempty"`
	Note        string                `json:"note,omitempty"`
	ToolSummary string                `json:"tool_summary,omitempty"`
	endOffset   int64
}

// ManagerFeed is a paginated delta response for GET /v1/manager/messages.
type ManagerFeed struct {
	Messages   []ManagerMessage `json:"messages"`
	NextCursor string           `json:"next_cursor,omitempty"`
	HasMore    bool             `json:"has_more"`
	SessionID  string           `json:"session_id,omitempty"`
}

// ManagerSendResult reports delivery status for POST /v1/manager/send.
type ManagerSendResult struct {
	ClientMsgID   string `json:"client_msg_id"`
	State         string `json:"state"` // queued | dispatched | uncertain | stopped | stop_unverified | policy_updated
	CancelState   string `json:"cancel_state,omitempty"`
	Via           string `json:"via"`
	Message       string `json:"message,omitempty"`
	QueueID       string `json:"queue_id,omitempty"`
	QueuePosition int    `json:"queue_position,omitempty"`
	WaitReason    string `json:"wait_reason,omitempty"`
}

const maxFeedReadBytes = 2 << 20

// parseCursor parses "<session_id>:<offset>". Empty/malformed returns ("", -1).
func parseCursor(cursor string) (string, int64) {
	if cursor == "" {
		return "", -1
	}
	idx := strings.LastIndexByte(cursor, ':')
	if idx <= 0 {
		return "", -1
	}
	off, err := strconv.ParseInt(cursor[idx+1:], 10, 64)
	if err != nil || off < 0 {
		return "", -1
	}
	return cursor[:idx], off
}

func makeCursor(sessionID string, offset int64) string {
	return sessionID + ":" + strconv.FormatInt(offset, 10)
}

// ReadManagerFeed reads and normalizes manager messages across ordered sessions starting at cursor (or tail of
// latest session when cursor is empty), filtering raw tool outputs and scrubbing homeDir.
func ReadManagerFeed(sessions []ManagerSession, cursor string, limit int, homeDir string) (ManagerFeed, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	if len(sessions) == 0 {
		return ManagerFeed{Messages: []ManagerMessage{}}, nil
	}

	var homeRe *regexp.Regexp
	if homeDir != "" {
		homeRe = regexp.MustCompile(regexp.QuoteMeta(filepath.Clean(homeDir)) + `(/|$|[^\w.-])`)
	}
	var shotDirRe *regexp.Regexp
	if stateDir, err := config.StateDir(); err == nil && stateDir != "" {
		shotDir := filepath.Join(stateDir, "screenshots")
		shotDirRe = regexp.MustCompile(regexp.QuoteMeta(shotDir) + `/web-[0-9a-f]+-\d+\.(?:png|jpe?g|gif|webp)`)
	}
	scrub := func(s string) string {
		if shotDirRe != nil {
			s = shotDirRe.ReplaceAllString(s, "[image]")
		}
		if homeRe != nil {
			s = homeRe.ReplaceAllString(s, "~$1")
		}
		return s
	}
	scrubUser := func(s string) string {
		// Redact parsed local image paths FIRST (including quoted paths containing spaces) before
		// regex fallbacks so a partial suffix match can never expose a directory prefix.
		return scrub(inbox.RedactImagePaths(s, "[image]"))
	}

	cSess, cOff := parseCursor(cursor)
	startIdx := len(sessions) - 1
	if cSess != "" {
		if idx := slices.IndexFunc(sessions, func(s ManagerSession) bool { return s.SessionID == cSess }); idx >= 0 {
			startIdx = idx
		} else {
			cOff = -1
		}
	}

	var out []ManagerMessage
	seenUUID := map[string]bool{}
	var lastCursor string
	tailTruncated := false
	for idx := startIdx; idx < len(sessions) && len(out) <= limit; idx++ {
		sess := sessions[idx]
		if idx > startIdx {
			out = append(out, ManagerMessage{
				ID:        "divider:" + sess.SessionID,
				SessionID: sess.SessionID,
				Timestamp: sess.ArchivedAt,
				Role:      "system",
				Kind:      "divider",
				Text:      "— New conversation (" + sess.SessionID + ") —",
			})
			if len(out) > limit {
				break
			}
		}
		if sess.TranscriptPath == "" {
			lastCursor = makeCursor(sess.SessionID, 0)
			continue
		}
		var msgs []ManagerMessage
		var nextOff int64
		var err error
		parse := parseClaudeRows
		if strings.EqualFold(sess.Agent, "codex") {
			parse = parseCodexRows
		} else if isAgySession(sess) {
			parse = parseAgyRows
		}
		if cOff >= 0 {
			off := cOff
			if idx > startIdx {
				off = 0
			}
			msgs, nextOff, err = readSessionDelta(sess.SessionID, sess.TranscriptPath, off, limit-len(out), seenUUID, scrub, scrubUser, parse)
		} else {
			var trunc bool
			msgs, nextOff, trunc, err = readSessionTail(sess.SessionID, sess.TranscriptPath, limit, seenUUID, scrub, scrubUser, parse)
			tailTruncated = tailTruncated || trunc
		}
		if err != nil {
			if os.IsNotExist(err) {
				lastCursor = makeCursor(sess.SessionID, 0)
				continue
			}
			return ManagerFeed{}, err
		}
		out = append(out, msgs...)
		lastCursor = makeCursor(sess.SessionID, nextOff)
	}

	hasMore := false
	if cOff < 0 && len(out) > limit {
		start := len(out) - limit
		// Keep sibling messages emitted from the same transcript line (e.g. :media + inbox_pill or :media + later text)
		// together across initial load and stale-cursor reload boundaries.
		if cutOff, cutSess := out[start].endOffset, out[start].SessionID; cutOff > 0 {
			for start > 0 && out[start-1].SessionID == cutSess && out[start-1].endOffset == cutOff {
				start--
			}
		}
		hasMore = start > 0 || tailTruncated
		out = out[start:]
	} else if len(out) > limit {
		hasMore = true
		cut := limit
		if droppedOff, droppedSess := out[cut].endOffset, out[cut].SessionID; droppedOff > 0 {
			for cut > 0 && out[cut-1].SessionID == droppedSess && out[cut-1].endOffset == droppedOff {
				cut--
			}
			if cut == 0 {
				// A single transcript line emitted more than limit messages (e.g. limit=1 on :media + inbox_pill):
				// return the whole line atomically so advancing lastCursor never drops sibling messages.
				for cut < len(out) && out[cut].SessionID == droppedSess && out[cut].endOffset == droppedOff {
					cut++
				}
			}
		}
		out = out[:cut]
		last := out[len(out)-1]
		if last.Kind == "divider" && last.endOffset == 0 {
			if len(out) > 1 {
				out = out[:len(out)-1]
				last = out[len(out)-1]
				lastCursor = makeCursor(last.SessionID, last.endOffset) // 0 after a divider: that session had no message
			} else {
				lastCursor = makeCursor(last.SessionID, 0)
			}
		} else if last.endOffset > 0 {
			lastCursor = makeCursor(last.SessionID, last.endOffset)
		}
	}
	if out == nil {
		out = []ManagerMessage{}
	}
	return ManagerFeed{
		Messages:   out,
		NextCursor: lastCursor,
		HasMore:    hasMore,
		SessionID:  sessions[len(sessions)-1].SessionID,
	}, nil
}

// ComputeStreamVersion returns a lightweight version string for SSE manager invalidation ticks from file mtimes/sizes,
// dialog identities, question counts, running boss states, the manager's context share and its clear without decoding transcripts.
func ComputeStreamVersion(sessions []ManagerSession, openQuestions int, dialogs []LiveDialog, activeBosses int, bosses []RunningBoss, state string, context *int, clearing *bossclear.Status) string {
	h := sha256.New()
	if context != nil {
		_, _ = fmt.Fprintf(h, "x:%d|", *context)
	}
	if clearing != nil {
		_, _ = fmt.Fprintf(h, "c:%+v|", *clearing)
	}
	_, _ = fmt.Fprintf(h, "%d|%d|%d|%s|", openQuestions, len(dialogs), activeBosses, state)
	for _, b := range bosses {
		_, _ = fmt.Fprintf(h, "b:%s:%s:%s:%d|", b.Name, b.State, b.Label, b.WorkersWorking)
		for _, w := range b.Workers {
			w.ActiveAt = 0 // each tool call moves it: the page asks for it while it shows it
			_, _ = fmt.Fprintf(h, "w:%#v|", w)
		}
		if b.Line != nil {
			_, _ = fmt.Fprintf(h, "bl:%#v|", *b.Line)
		}
	}
	for _, d := range dialogs {
		_, _ = fmt.Fprintf(h, "d:%s:%s:%s:%s:%v:%v|", d.Session, d.Nonce, d.Key, d.CommandSHA256, d.Answered, d.ReadOnly)
	}
	for _, s := range sessions {
		if info, err := os.Stat(s.TranscriptPath); err == nil {
			_, _ = fmt.Fprintf(h, "%s:%d:%d|", s.SessionID, info.Size(), info.ModTime().UnixNano())
		} else {
			_, _ = fmt.Fprintf(h, "%s:missing|", s.SessionID)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// StreamVersionWithHandoffs folds recent no-card handoffs (including liveness and ratings) and hand-on policy into
// a base StreamVersion so SSE invalidates immediately when a handoff is created, completes, is stopped, is rated, or policy toggles.
func StreamVersionWithHandoffs(base string, handoffs []ManagerHandoff, policy *ManagerHandOnPolicy) string {
	if len(handoffs) == 0 && policy == nil {
		return base
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|", base)
	if policy != nil {
		_, _ = fmt.Fprintf(h, "p:%v:%s:%d:%d:%d|", policy.RequireCards, policy.Reason, policy.WindowTotal, policy.WindowFalseStarts, policy.ConsecutiveFalse)
	}
	for _, x := range handoffs {
		rv, ra, rw, rvia, ract, rbid := "", int64(0), "", "", "", ""
		runv := false
		if x.Rating != nil {
			rv, ra, rw = x.Rating.Verdict, x.Rating.At, x.Rating.WhyNot
			rvia, ract, rbid, runv = x.Rating.Via, x.Rating.Actor, x.Rating.BatchID, x.Rating.Unverified
		}
		_, _ = fmt.Fprintf(h, "h:%s:%v:%v:%s:%d:%s:%d:%s:%s:%s:%s:%v|", x.ID, x.Stoppable, x.FalseStart, x.CancelState, x.StoppedAt, rv, ra, rw, rvia, ract, rbid, runv)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// StreamVersionWithQueue folds queued manager messages and their wait reason into a StreamVersion
// so SSE /v1/events pushes live updates on enqueue, wait-reason transitions, drain, and cancel.
func StreamVersionWithQueue(base string, queue []ManagerQueueItem, waitReason string) string {
	if len(queue) == 0 && waitReason == "" {
		return base
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|qw:%s|", base, waitReason)
	for _, q := range queue {
		_, _ = fmt.Fprintf(h, "q:%s:%s:%d:%d:%d:%s|", q.ID, q.ClientMsgID, q.Position, q.ImageCount, q.EnqueuedAt, q.TextPreview)
		for _, img := range q.Images {
			_, _ = fmt.Fprintf(h, "qi:%s|", img.ID)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// StreamVersionWithDecisions folds lightweight R2 decision journal file stamps and boss-running state into
// a base StreamVersion so SSE invalidates immediately when a decision is settled, rated, overruled, or a boss opens/closes.
func StreamVersionWithDecisions(base string, stamps []DecisionJournalStamp) string {
	if len(stamps) == 0 {
		return base
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|", base)
	for _, s := range stamps {
		_, _ = fmt.Fprintf(h, "j:%s:%d:%d:%v|", s.Project, s.Size, s.ModTimeNano, s.BossRunning)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// StreamVersionWithAutoMode folds the Auto Mode state/audit stamp into base StreamVersion.
func StreamVersionWithAutoMode(base, stamp string) string {
	if stamp == "" {
		return base
	}
	sum := sha256.Sum256([]byte(base + "|am:" + stamp))
	return hex.EncodeToString(sum[:8])
}

// DialogsVersion is a hash of the whole prompts list and whether it was read in full.
func DialogsVersion(dialogs []LiveDialog, err error) string {
	body, _ := json.Marshal(dialogs)
	sum := sha256.Sum256(fmt.Appendf(body, "|%v", err != nil))
	return hex.EncodeToString(sum[:8])
}

type rowParser func(sessionID string, complete []byte, fromOff int64, seen map[string]bool, scrub, scrubUser func(string) string) []ManagerMessage

func isAgySession(sess ManagerSession) bool {
	if strings.EqualFold(sess.Agent, "agy") {
		return true
	}
	base := filepath.Base(sess.TranscriptPath)
	return base == "transcript_full.jsonl" || base == "transcript.jsonl"
}

// readSessionTail reads the transcript back from its end until it has more than limit messages or reached its start:
// a manager can run tools for megabytes without writing a word. It holds one chunk at a time, longer only for a longer line.
func readSessionTail(sessionID, path string, limit int, seen map[string]bool, scrub, scrubUser func(string) string, parse rowParser) ([]ManagerMessage, int64, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, false, err
	}
	var out []ManagerMessage
	var nextOff int64 // after the last complete line
	var truncated bool
	chunk := int64(maxFeedReadBytes)
	for end := info.Size(); end > 0 && len(out) <= limit; {
		start := max(0, end-chunk)
		data := make([]byte, end-start)
		if _, err := f.ReadAt(data, start); err != nil {
			return nil, 0, false, err
		}
		data = data[:bytes.LastIndexByte(data, '\n')+1]
		if nextOff == 0 && len(data) > 0 {
			nextOff = start + int64(len(data))
		}
		if start > 0 {
			nl := bytes.IndexByte(data, '\n') + 1
			if nl == len(data) { // no whole line in it
				chunk *= 2
				continue
			}
			start += int64(nl)
			data = data[nl:]
		}
		out = append(parse(sessionID, data, start, seen, scrub, scrubUser), out...)
		end, chunk = start, maxFeedReadBytes
		truncated = end > 0
	}
	return out, nextOff, truncated, nil
}

func readSessionDelta(sessionID, path string, fromOff int64, limit int, seen map[string]bool, scrub, scrubUser func(string) string, parse rowParser) ([]ManagerMessage, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	fromOff = min(fromOff, info.Size())
	if _, err := f.Seek(fromOff, io.SeekStart); err != nil {
		return nil, 0, err
	}
	reader := bufio.NewReader(io.LimitReader(f, info.Size()-fromOff))
	var out []ManagerMessage
	for len(out) <= limit {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			break
		} // Leave a partial line for the next poll.
		if err != nil {
			return nil, 0, err
		}
		out = append(out, parse(sessionID, line, fromOff, seen, scrub, scrubUser)...)
		fromOff += int64(len(line))
	}
	return out, fromOff, nil
}

var (
	agyMetaRe     = regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`)
	agySettingsRe = regexp.MustCompile(`(?s)<USER_SETTINGS_CHANGE>.*?</USER_SETTINGS_CHANGE>`)
	webShotPathRe = regexp.MustCompile(`(?:~|\S+)/screenshots/web-[0-9a-f]+-\d+\.(?:png|jpe?g|gif|webp)`)
	pastedWrapRe  = regexp.MustCompile(`(?s)<pasted_content(?:[^>]*)>(.*?)</pasted_content[^>]*>`)
	claudeImgRe   = regexp.MustCompile(`\[Image #\d+\]`)
	multiImgSepRe = regexp.MustCompile(`\[image\](?:[ \t]*\n[ \t]*)+(\[image\])`)
)

// formatUserFeedMessage extracts allowlisted web-* screenshot IDs from local screenshots/ paths BEFORE scrubUser
// redaction, strips matched path tokens from Text, and redacts any remaining non-web image paths, <pasted_content>
// wrappers, Claude [Image #N] markers, and inline image blocks into [image] markers so chat history never leaks
// filesystem paths or homeDir while keeping ordinary prose like "Is report.png ready?".
func formatUserFeedMessage(text string, imageCount int, scrubUser func(string) string) (string, []ManagerMessageImage) {
	s := pastedWrapRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := pastedWrapRe.FindStringSubmatch(m)
		if len(sub) == 2 && (inbox.ContainsImagePath(sub[1]) || webShotPathRe.MatchString(sub[1]) || strings.Contains(sub[1], "[image]")) {
			return sub[1]
		}
		return m
	})
	var images []ManagerMessageImage
	var webIDs []string
	s, webIDs = inbox.ExtractWebScreenshotIDs(s)
	if len(webIDs) > 0 {
		images = make([]ManagerMessageImage, len(webIDs))
		for i, id := range webIDs {
			images[i] = ManagerMessageImage{ID: id}
		}
	}
	s = scrubUser(s)
	s = webShotPathRe.ReplaceAllString(s, "[image]")
	s = claudeImgRe.ReplaceAllString(s, "[image]")
	s = collapseImageMarkers(s)
	s = strings.TrimSpace(s)
	have := strings.Count(s, "[image]") + len(images)
	if imageCount > have {
		markers := strings.TrimSpace(strings.Repeat("[image] ", imageCount-have))
		if s == "" {
			s = markers
		} else {
			s = markers + "\n\n" + s
		}
	}
	return s, images
}

func collapseImageMarkers(s string) string {
	for {
		next := multiImgSepRe.ReplaceAllString(s, "[image] $1")
		if next == s {
			return s
		}
		s = next
	}
}

func appendFeedImages(text string, images []ManagerMessageImage, extraWebIDs []string, extraOpaque int) (string, []ManagerMessageImage) {
	if len(extraWebIDs) > 0 {
		seen := make(map[string]bool, len(images)+len(extraWebIDs))
		for _, im := range images {
			seen[im.ID] = true
		}
		for _, id := range extraWebIDs {
			if !seen[id] {
				seen[id] = true
				images = append(images, ManagerMessageImage{ID: id})
			}
		}
	}
	if extraOpaque > 0 {
		markers := strings.TrimSpace(strings.Repeat("[image] ", extraOpaque))
		if text == "" {
			text = markers
		} else {
			text = collapseImageMarkers(markers + "\n\n" + text)
		}
	}
	return text, images
}

// extractMediaItems pulls allowlisted web-* screenshot IDs from structured media/local_images entries
// and counts remaining non-web attachments without ever exposing local filesystem paths.
func extractMediaItems(items []json.RawMessage) (webIDs []string, opaque int) {
	seen := map[string]bool{}
	addIDs := func(s string) bool {
		if strings.TrimSpace(s) == "" {
			return false
		}
		_, ids := inbox.ExtractWebScreenshotIDs(s)
		if len(ids) == 0 {
			return false
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				webIDs = append(webIDs, id)
			}
		}
		return true
	}
	for _, raw := range items {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var str string
		if json.Unmarshal(trimmed, &str) == nil {
			if !addIDs(str) {
				opaque++
			}
			continue
		}
		var obj struct {
			URI      string `json:"uri"`
			Path     string `json:"path"`
			FilePath string `json:"file_path"`
		}
		if json.Unmarshal(trimmed, &obj) == nil {
			if !addIDs(obj.URI) && !addIDs(obj.Path) && !addIDs(obj.FilePath) {
				opaque++
			}
			continue
		}
		opaque++
	}
	return webIDs, opaque
}

func extractAgyMedia(raw json.RawMessage) (webIDs []string, opaque int) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil, 0
	}
	var items []json.RawMessage
	if json.Unmarshal(trimmed, &items) == nil {
		return extractMediaItems(items)
	}
	return extractMediaItems([]json.RawMessage{trimmed})
}

// Read chat from event_msg to avoid duplicate turns and private context in response_item.
func parseCodexRows(sessionID string, complete []byte, fromOff int64, _ map[string]bool, _, scrubUser func(string) string) []ManagerMessage {
	var out []ManagerMessage
	for line := range bytes.Lines(complete) {
		fromOff += int64(len(line))
		var row struct {
			Type      string
			Timestamp time.Time
			Payload   struct {
				Type        string
				Message     string
				Images      []json.RawMessage
				LocalImages []json.RawMessage `json:"local_images"`
			}
		}
		if !bytes.Contains(line, []byte(`"event_msg"`)) || json.Unmarshal(line, &row) != nil || row.Type != "event_msg" {
			continue
		}
		msg := ManagerMessage{ID: fmt.Sprintf("%s:codex:%d", sessionID, fromOff), SessionID: sessionID, Kind: "chat", endOffset: fromOff}
		if !row.Timestamp.IsZero() {
			msg.Timestamp = row.Timestamp.Unix()
		}
		body := strings.TrimSpace(row.Payload.Message)
		switch row.Payload.Type {
		case "user_message":
			if isInboxBurst(body) {
				continue
			}
			msg.Role = "user"
			localWebIDs, localOpaque := extractMediaItems(row.Payload.LocalImages)
			msg.Text, msg.Images = formatUserFeedMessage(body, 0, scrubUser)
			extraOpaque := max(0, len(row.Payload.Images)+localOpaque-strings.Count(msg.Text, "[image]"))
			msg.Text, msg.Images = appendFeedImages(msg.Text, msg.Images, localWebIDs, extraOpaque)
		case "agent_message":
			msg.Role = "manager"
			msg.Text = scrubUser(body)
		default:
			continue
		}
		if msg.Text != "" || len(msg.Images) > 0 {
			out = append(out, msg)
		}
	}
	return out
}

func cleanAgyUserInput(raw string, hasMedia bool) string {
	s := strings.TrimSpace(raw)
	body, found := "", false
	if start := strings.Index(s, "<USER_REQUEST>"); start >= 0 {
		rest := s[start+len("<USER_REQUEST>"):]
		if end := strings.LastIndex(rest, "</USER_REQUEST>"); end >= 0 {
			body, found = rest[:end], true
		}
	}
	if !found {
		s = agyMetaRe.ReplaceAllString(s, "")
		body = agySettingsRe.ReplaceAllString(s, "")
	}
	body, nonce := inbox.StripAgyPageMarker(body)
	if nonce == "" {
		body, _ = inbox.StripAgyImageMarker(body, hasMedia)
	}
	return strings.TrimSpace(body)
}

func attachedMediaNote(count int) string {
	if count == 1 {
		return "zdjęcie dołączone do wiadomości poniżej"
	}
	return "zdjęcia dołączone do wiadomości poniżej"
}

// parseAgyRows reads manager stream messages from agy transcript_full.jsonl lines starting at fromOff.
func parseAgyRows(sessionID string, complete []byte, fromOff int64, seen map[string]bool, scrub, scrubUser func(string) string) []ManagerMessage {
	var out []ManagerMessage
	for pos := 0; pos < len(complete); {
		relNL := bytes.IndexByte(complete[pos:], '\n')
		var line []byte
		var nextPos int
		if relNL < 0 {
			line = complete[pos:]
			nextPos = len(complete)
		} else {
			line = complete[pos : pos+relNL]
			nextPos = pos + relNL + 1
		}
		pos = nextPos
		endOffset := fromOff + int64(nextPos)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) && !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) && !bytes.Contains(line, []byte(`"CHECKPOINT"`)) {
			continue
		}
		var row struct {
			StepIndex *int              `json:"step_index"`
			Source    string            `json:"source"`
			Type      string            `json:"type"`
			CreatedAt string            `json:"created_at"`
			Content   string            `json:"content"`
			Media     json.RawMessage   `json:"media"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		if row.Type != "USER_INPUT" && row.Type != "PLANNER_RESPONSE" && row.Type != "CHECKPOINT" {
			continue
		}
		var id string
		if row.StepIndex != nil {
			id = fmt.Sprintf("%s:step:%d", sessionID, *row.StepIndex)
		} else {
			sum := sha256.Sum256(line)
			id = hex.EncodeToString(sum[:8])
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		var ts int64
		if row.CreatedAt != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, row.CreatedAt); perr == nil {
				ts = parsed.Unix()
			}
		}
		switch row.Type {
		case "CHECKPOINT":
			out = append(out, ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "system",
				Kind:      "divider",
				Text:      "— Context compacted —",
				endOffset: endOffset,
			})
		case "USER_INPUT":
			mediaWebIDs, mediaOpaque := extractAgyMedia(row.Media)
			hasMedia := len(mediaWebIDs) > 0 || mediaOpaque > 0
			trimmed := cleanAgyUserInput(row.Content, hasMedia)
			if trimmed == "" && !hasMedia {
				continue
			}
			if trimmed != "" && isInboxBurst(trimmed) {
				if hasMedia {
					mediaText, mediaImages := appendFeedImages("", nil, mediaWebIDs, mediaOpaque)
					out = append(out, ManagerMessage{
						ID:        id + ":media",
						SessionID: sessionID,
						Timestamp: ts,
						Role:      "user",
						Kind:      "chat",
						Text:      mediaText,
						Images:    mediaImages,
						Note:      attachedMediaNote(len(mediaImages) + mediaOpaque),
						endOffset: endOffset,
					})
				}
				if pill := summarizeInboxBurst(trimmed); pill != "" {
					out = append(out, ManagerMessage{
						ID:        id,
						SessionID: sessionID,
						Timestamp: ts,
						Role:      "system",
						Kind:      "inbox_pill",
						Text:      scrub(pill),
						endOffset: endOffset,
					})
				}
				continue
			}
			if trimmed == "" {
				formatted, images := appendFeedImages("", nil, mediaWebIDs, mediaOpaque)
				out = append(out, ManagerMessage{
					ID:        id,
					SessionID: sessionID,
					Timestamp: ts,
					Role:      "user",
					Kind:      "chat",
					Text:      formatted,
					Images:    images,
					endOffset: endOffset,
				})
				continue
			}
			formatted, images := formatUserFeedMessage(trimmed, 0, scrubUser)
			// Keep opaque .user_uploaded/ attachments from an earlier pending tray separate from a later text turn
			// rather than attributing them to the later caption's bubble.
			if mediaOpaque > 0 {
				opaqueText, _ := appendFeedImages("", nil, nil, mediaOpaque)
				out = append(out, ManagerMessage{
					ID:        id + ":media",
					SessionID: sessionID,
					Timestamp: ts,
					Role:      "user",
					Kind:      "chat",
					Text:      opaqueText,
					Note:      attachedMediaNote(mediaOpaque),
					endOffset: endOffset,
				})
			}
			formatted, images = appendFeedImages(formatted, images, mediaWebIDs, 0)
			if formatted == "" && len(images) == 0 {
				continue
			}
			out = append(out, ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "user",
				Kind:      "chat",
				Text:      formatted,
				Images:    images,
				endOffset: endOffset,
			})
		case "PLANNER_RESPONSE":
			if row.Source != "MODEL" {
				continue
			}
			trimmed := strings.TrimSpace(row.Content)
			if trimmed == "" {
				continue
			}
			var toolSummary string
			if n := len(row.ToolCalls); n == 1 {
				toolSummary = "1 tool call"
			} else if n > 1 {
				toolSummary = fmt.Sprintf("%d tool calls", n)
			}
			out = append(out, ManagerMessage{
				ID:          id,
				SessionID:   sessionID,
				Timestamp:   ts,
				Role:        "manager",
				Kind:        "chat",
				Text:        scrub(trimmed),
				ToolSummary: toolSummary,
				endOffset:   endOffset,
			})
		}
	}
	return out
}

// parseClaudeRows reads the messages in complete, whole transcript lines that start at fromOff.
func parseClaudeRows(sessionID string, complete []byte, fromOff int64, seen map[string]bool, scrub, scrubUser func(string) string) []ManagerMessage {
	var out []ManagerMessage
	for pos := 0; pos < len(complete); {
		relNL := bytes.IndexByte(complete[pos:], '\n')
		var line []byte
		var nextPos int
		if relNL < 0 {
			line = complete[pos:]
			nextPos = len(complete)
		} else {
			line = complete[pos : pos+relNL]
			nextPos = pos + relNL + 1
		}
		pos = nextPos
		endOffset := fromOff + int64(nextPos)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) && !bytes.Contains(line, []byte(`"type":"user"`)) {
			continue
		}
		var row struct {
			Type             string `json:"type"`
			UUID             string `json:"uuid"`
			IsSidechain      bool   `json:"isSidechain"`
			IsMeta           bool   `json:"isMeta"`
			IsCompactSummary bool   `json:"isCompactSummary"`
			Timestamp        string `json:"timestamp"`
			Origin           *struct {
				Kind string `json:"kind"`
			} `json:"origin"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		if row.IsSidechain || (row.Type != "assistant" && row.Type != "user") {
			continue
		}
		if row.UUID != "" {
			if seen[row.UUID] {
				continue
			}
			seen[row.UUID] = true
		}
		var ts int64
		if row.Timestamp != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, row.Timestamp); perr == nil {
				ts = parsed.Unix()
			}
		}
		id := row.UUID
		if id == "" {
			sum := sha256.Sum256(line)
			id = hex.EncodeToString(sum[:8])
		}
		if row.IsCompactSummary {
			out = append(out, ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "system",
				Kind:      "divider",
				Text:      "— Context compacted —",
				endOffset: endOffset,
			})
			continue
		}
		text, toolCount, imageCount, hasToolResult := extractSafeMessageText(row.Message.Content)
		if hasToolResult && strings.TrimSpace(text) == "" && imageCount == 0 {
			continue
		}
		if row.Type == "user" {
			if row.IsMeta {
				continue
			}
			trimmed := strings.TrimSpace(text)
			if trimmed == "" && imageCount == 0 {
				continue
			}
			if trimmed != "" && isInboxBurst(trimmed) {
				pill := summarizeInboxBurst(trimmed)
				if pill != "" {
					out = append(out, ManagerMessage{
						ID:        id,
						SessionID: sessionID,
						Timestamp: ts,
						Role:      "system",
						Kind:      "inbox_pill",
						Text:      scrub(pill),
						endOffset: endOffset,
					})
				}
				continue
			}
			if row.Origin != nil && (row.Origin.Kind == "task-notification" || row.Origin.Kind == "peer") {
				if trimmed == "" {
					continue
				}
				out = append(out, ManagerMessage{
					ID:        id,
					SessionID: sessionID,
					Timestamp: ts,
					Role:      "system",
					Kind:      "inbox_pill",
					Text:      scrub(firstLineClip(trimmed, 160)),
					endOffset: endOffset,
				})
				continue
			}
			formatted, images := formatUserFeedMessage(trimmed, imageCount, scrubUser)
			if formatted == "" && len(images) == 0 {
				continue
			}
			out = append(out, ManagerMessage{
				ID:        id,
				SessionID: sessionID,
				Timestamp: ts,
				Role:      "user",
				Kind:      "chat",
				Text:      formatted,
				Images:    images,
				endOffset: endOffset,
			})
			continue
		}

		// Assistant row: server filters tool inputs/outputs and only exposes concise tool count.
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			continue
		}
		var toolSummary string
		if toolCount > 0 {
			if toolCount == 1 {
				toolSummary = "1 tool call"
			} else {
				toolSummary = fmt.Sprintf("%d tool calls", toolCount)
			}
		}
		out = append(out, ManagerMessage{
			ID:          id,
			SessionID:   sessionID,
			Timestamp:   ts,
			Role:        "manager",
			Kind:        "chat",
			Text:        scrub(trimmed),
			ToolSummary: toolSummary,
			endOffset:   endOffset,
		})
	}
	return out
}

func extractSafeMessageText(raw json.RawMessage) (text string, toolCount int, imageCount int, hasToolResult bool) {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str, 0, 0, false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", 0, 0, false
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		case "image":
			imageCount++
		case "tool_use":
			toolCount++
		case "tool_result":
			hasToolResult = true
		}
	}
	return strings.Join(parts, "\n\n"), toolCount, imageCount, hasToolResult
}

func isInboxBurst(s string) bool {
	return strings.HasPrefix(s, "[dev boss inbox]") || strings.HasPrefix(s, "<system-reminder>")
}

func summarizeInboxBurst(s string) string {
	if strings.HasPrefix(s, "<system-reminder>") {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	var items []string
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || l == "[dev boss inbox]" || strings.HasPrefix(l, "---") {
			continue
		}
		items = append(items, strings.TrimPrefix(l, "- "))
	}
	if len(items) == 0 {
		return "Boss inbox update"
	}
	if len(items) == 1 {
		return firstLineClip(items[0], 140)
	}
	return fmt.Sprintf("Boss inbox: %s (+%d more)", firstLineClip(items[0], 100), len(items)-1)
}

func firstLineClip(s string, maxLen int) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" {
			r := []rune(l)
			if len(r) > maxLen {
				return string(r[:maxLen-1]) + "…"
			}
			return l
		}
	}
	return ""
}
