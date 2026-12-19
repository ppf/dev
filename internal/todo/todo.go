// Package todo is a boss's to-do list: what waits on the user, kept by the boss with dev todo and shown at
// the top of its board. One locked file per boss, keyed by its tmux session's name or its desktop app session,
// so it outlives the coordinator's /clear, and a tmux boss reopened under its name gets its list back.
package todo

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/managerwake"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/progress"
	"github.com/ppf/dev/internal/rules"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/textcheck"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/wait"
)

const (
	// doneShown is how long a ticked item stays on the list, ticked, before it leaves.
	doneShown = 5 * time.Second
	// stale is how long a list goes unchanged before its boards dim its age: it may be out of date.
	stale = time.Hour
	// unchanged is how long an open item goes without a --replaces before it is checked as unchanged.
	unchanged = 48 * time.Hour
)

// UntilLayout is how an item's Until time is written: local date and minute.
const UntilLayout = "2006-01-02 15:04"

// Me is the --on that gives an item back to the user.
const Me = "me"

// Boss is the --on of an item its list's boss does itself, stored without a session.
const Boss = "boss"

// Who ticked an item (Item.DoneBy), besides its boss by name (Boss for a desktop app boss's).
const (
	DoneByYou   = "you"     // the user: a board's or the page's tick, or an answer
	DoneByUntil = "until"   // by itself at its --until
	DoneByPR    = "done-on" // by itself at its linked PR's --done-on event
)

const (
	// MaxDetails is the longest --details, in characters
	MaxDetails = 4000
	// MaxResult is the longest --result, in characters: one line
	MaxResult = 300
)

// Origin records non-default provenance of an item, e.g. created by an OpenBot agent.
type Origin struct {
	Kind string `json:"kind"` // e.g. "bot"
	Name string `json:"name"` // e.g. "Planista"
}

func (o *Origin) clone() *Origin {
	if o == nil {
		return nil
	}
	cp := *o
	return &cp
}

// Tag formats Origin for CLI/text output (e.g. "[bot: Planista]"); "" when absent.
func (o *Origin) Tag() string {
	if o == nil || o.Name == "" {
		return ""
	}
	return "[" + cmp.Or(o.Kind, "bot") + ": " + o.Name + "]"
}

// Badge formats Origin as the boards show it (e.g. "bot · Planista"); "" when absent.
func (o *Origin) Badge() string {
	if o == nil || o.Name == "" {
		return ""
	}
	return cmp.Or(o.Kind, "bot") + " · " + o.Name
}

// DuplicateError reports an open item on the list already sharing the same normalized title.
type DuplicateError struct {
	ExistingID  int
	ExistingUID string
	Text        string
}

func (e DuplicateError) Error() string {
	return fmt.Sprintf("open item #%d already has the same title %q", e.ExistingID, e.Text)
}

// Session is the boss's worker an item is on: its tmux session name or desktop app session id (local_…), and
// the name its board shows.
type Session struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Item is one thing waiting on the user. Done is when it was ticked, unix seconds; 0 while open. Until, when
// set, is when it ticks by itself, the user's own or an ask when it is overdue instead, unix seconds. An ask (dev todo ask) has the Options the user picks from;
// Answer is what the user answered (dev todo answer), set as it ticks.
type Item struct {
	UID            string      `json:"uid,omitempty"` // permanent identity assigned only by AddBot
	Gen            string      `json:"gen,omitempty"` // stable per-card identity for non-UID items (survives Replace/Finished, never Set)
	ID             int         `json:"id"`
	Text           string      `json:"text"`
	On             string      `json:"on,omitempty"`      // who does it, when not the user: a worker's name or a person
	Session        *Session    `json:"session,omitempty"` // the worker On names, when it named one at add
	Link           string      `json:"link,omitempty"`
	Done           int64       `json:"done,omitempty"`
	Until          int64       `json:"until,omitempty"`
	Options        []string    `json:"options,omitempty"`
	Context        []string    `json:"context,omitempty"` // an ask's lines under its question
	Details        string      `json:"details,omitempty"` // its longer text (--details): paragraphs, "- " lines
	Result         string      `json:"result,omitempty"`  // what was done, said as it was ticked (dev todo done --result)
	DoneBy         string      `json:"done_by,omitempty"` // who ticked it: DoneByYou, its boss's name or Boss, DoneByUntil, DoneByPR or DoneByDev
	Answer         string      `json:"answer,omitempty"`
	Via            string      `json:"via,omitempty"`              // where the user answered it: ViaPage, ViaManager, ViaBot, "" for a shell, sidebar or board
	ViaChannel     string      `json:"via_channel,omitempty"`      // provenance channel for chat-closed manager answers: "typed", "page", or "suggestion"
	Relayer        *Relayer    `json:"relayer,omitempty"`          // what the manager that passed on the user's answer ran on
	Added          int64       `json:"added,omitempty"`            // when it was added or last replaced, unix seconds
	Created        int64       `json:"created,omitempty"`          // its original added time, unix seconds
	DoneOn         string      `json:"done_on,omitempty"`          // the state of its linked PR that ticks it by itself (DoneOns)
	Started        *Started    `json:"started,omitempty"`          // the user asked to start it (dev todo start), until a --replaces or set
	Quiet          bool        `json:"quiet,omitempty"`            // a test item (--quiet): counted nowhere, the boss above not told
	NoDetails      bool        `json:"no_details,omitempty"`       // the user's own bare item needing none (--no-details): set only through ownBare
	Doing          *Doing      `json:"doing,omitempty"`            // someone works on it now: the user on their own, the boss on its own
	PartOf         int         `json:"part_of,omitempty"`          // the id of its other half, a task split between two assignees
	Key            string      `json:"key,omitempty"`              // stable identity for a batch item targeted by --from
	From           int         `json:"from,omitempty"`             // the batch item it came out of (dev todo add --from, many-to-one)
	FromKey        string      `json:"from_key,omitempty"`         // stable Key of the batch item From refers to
	UpdatedFrom    int         `json:"updated_from,omitempty"`     // the batch item whose --replaces --from last updated it
	UpdatedFromKey string      `json:"updated_from_key,omitempty"` // stable Key of the batch item UpdatedFrom refers to
	UpdatedAt      int64       `json:"updated_at,omitempty"`       // unix seconds of the last --replaces --from batch update
	For            int         `json:"for,omitempty"`              // an ask's: the open item that waits on its answer (dev todo ask --for)
	Asked          int64       `json:"asked,omitempty"`            // when the current question was put, when different from Added
	Dropped        []string    `json:"dropped,omitempty"`          // options its replaces removed or changed: a pick of one is refused (droppedPick)
	WasAsked       []int64     `json:"was_asked,omitempty"`        // when each question in Was was put, 0 (or none) from an older dev
	Was            []string    `json:"was,omitempty"`              // an ask's earlier questions, the newest last (maxWas): a pick of one is kept as Earlier
	Earlier        *Earlier    `json:"earlier,omitempty"`          // the user's pick of an earlier question, relayed after it changed
	Obvious        string      `json:"obvious,omitempty"`          // an ask's: why its boss marked it obvious (dev todo ask --obvious), for the manager to settle
	Decided        *Decided    `json:"decided,omitempty"`          // an ask settled for the user with its recommended option (Settle, Decide)
	Ends           string      `json:"ends,omitempty"`             // what dev's own state ticks it on: restart:<version> or test:<version> (Expire)
	Waived         int64       `json:"waived,omitempty"`           // reopened after dev ticked it: the restarts until then don't tick it again
	WaivedTo       string      `json:"waived_to,omitempty"`        // the newer test version dev last ticked it for: reopened, only a test newer still ticks it
	HandOn         *HandOnSpec `json:"hand_on,omitempty"`          // non-blocking hand-on brief snapshot awaiting user approval

	// ClearOffer: dev's own offer to clear the manager (bossclear), set by dev only, gone once its question or options are replaced
	ClearOffer   bool          `json:"clear_offer,omitempty"`
	OpenBot      *askRef       `json:"openbot,omitempty"`
	Type         string        `json:"type,omitempty"`          // an ask's decision type (Types), given by its own boss
	Action       string        `json:"action,omitempty"`        // what Auto Mode would do by answering an ask (config.KnownAutoModeActions), named by its own boss
	ChatDelivery *ChatDelivery `json:"chat_delivery,omitempty"` // recoverable boss-delivery record persisted atomically with chat closure
	Origin       *Origin       `json:"origin,omitempty"`        // non-default provenance (e.g. OpenBot agent); immutable once set
	ClosedBy     *Origin       `json:"closed_by,omitempty"`     // the bot that ticked it (dev bot todo done), its reason in Result
	Priority     string        `json:"priority,omitempty"`      // "high", "low", or "" (normal)
	StartAt      int64         `json:"start_at,omitempty"`      // defer from boss start list and stale checks until unix seconds
	Due          int64         `json:"due,omitempty"`           // true deadline, unix seconds: never auto-ticks, marks Overdue past time
}

// Relayer is the agent and model of the manager that passed on the user's answer (Item.Via ViaManager).
type Relayer struct {
	Agent string `json:"agent"`
	Model string `json:"model"`
}

// ChatDelivery records the provenance and delivery state of a chat-closed card atomically alongside closure so
// failed or concurrent retries recover cleanly without losing the audit trail or duplicating delivery.
type ChatDelivery struct {
	MsgUUID   string `json:"msg_uuid"`
	Quote     string `json:"quote"`
	Channel   string `json:"channel"`
	PageMsgID string `json:"page_msg_id,omitempty"`
	Delivered bool   `json:"delivered,omitempty"`
}

// HandOnSpec binds a manager_ask decision card to an immutable target boss and brief snapshot.
type HandOnSpec struct {
	TargetBoss  string `json:"target_boss"`
	Brief       string `json:"brief"`
	BriefSHA256 string `json:"brief_sha256"`
	Revision    int    `json:"revision"`
	ApprovalID  string `json:"approval_id,omitempty"`
}

// Shown is the brief for a terminal: characters that would act on it or hide text stand as their code.
func (h HandOnSpec) Shown() string {
	var b strings.Builder
	var prev, next rune
	joins := false // prev is an emoji, or its colour
	brief := []rune(h.Brief)
	for i, r := range brief {
		if next = 0; i+1 < len(brief) {
			next = brief[i+1]
		}
		// The joiner of two emoji, an emoji's colour and a keycap's hide nothing
		colour := r == '\ufe0f' && (unicode.Is(unicode.So, prev) || prev > unicode.MaxASCII && unicode.Is(unicode.Sm, prev) || strings.ContainsRune("‼⁉ℹ", prev))
		keycap := r == '\ufe0f' && next == '\u20e3' && strings.ContainsRune("0123456789#*", prev)
		emoji := colour || keycap || r == '\u200d' && joins && unicode.Is(unicode.So, next)
		switch {
		case r != '\n' && !emoji && (textcheck.Invisible(r) || unicode.IsControl(r) ||
			unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)):
			fmt.Fprintf(&b, "<U+%04X>", r)
		default:
			b.WriteRune(r)
		}
		prev, joins = r, colour || unicode.Is(unicode.So, r) || r >= 0x1f3fb && r <= 0x1f3ff
	}
	return b.String()
}

// Doing is what an item's doer said it does now, and since when, unix seconds.
type Doing struct {
	Text       string   `json:"text"`
	At         int64    `json:"at"`
	Done       []string `json:"done,omitempty"`
	Next       []string `json:"next,omitempty"`
	Count      string   `json:"count,omitempty"`
	Of         *[2]int  `json:"of,omitempty"`
	Structured bool     `json:"structured,omitempty"` // set when explicit progress flags (--now/--done/--next/--count/--of) were used
}

// Progress returns structured progress when Doing carries any progress flag or field.
func (d *Doing) Progress() *progress.Progress {
	if d == nil || (!d.Structured && len(d.Done) == 0 && len(d.Next) == 0 && d.Count == "" && d.Of == nil) {
		return nil
	}
	return &progress.Progress{Done: d.Done, Now: d.Text, Next: d.Next, Count: d.Count, Of: d.Of, At: d.At}
}

// Started is when the user (or a bot via dev bot todo start) asked to start an item, unix seconds, and To, the boss that note went to.
type Started struct {
	At          int64  `json:"at"`
	To          string `json:"to"`
	By          string `json:"by,omitempty"`
	Via         string `json:"via,omitempty"`
	Quote       string `json:"quote,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
	CardAdded   int64  `json:"card_added,omitempty"`
}

// HasBotMetadata reports whether s carries any bot-start provenance field (complete or partial).
func (s *Started) HasBotMetadata() bool {
	return s != nil && (s.Via != "" || s.By != "" || s.Quote != "" || s.RequestID != "" || s.ContentHash != "" || s.CardAdded != 0)
}

// ValidBotMetadata reports whether s carries complete bot-start provenance.
func (s *Started) ValidBotMetadata() bool {
	return s != nil && s.Via == ViaBot && s.RequestID != "" && s.By != "" && s.ContentHash != ""
}

// BotStartMeta holds bot provenance attached to Started on a bot-initiated start.
type BotStartMeta struct {
	By        string
	Quote     string
	RequestID string
}

// ErrDayRolledOver is returned by Store.StartWith when the local calendar day changes while waiting for the list lock.
var ErrDayRolledOver = errors.New("calendar day changed while waiting for list lock")

// StartCheck holds preconditions checked atomically under the list lock by Store.StartWith.
type StartCheck struct {
	Text        string
	ContentHash string
	Bot         *BotStartMeta
	AssignGen   string
	Now         func() (time.Time, error)
	ExpectedDay string
	Revalidate  func(now time.Time) error
	EvalOwner   func(now time.Time) (Owner, error)
}

// Machine-readable refusal codes returned by Store.StartWith in StartRefusal.Code.
const (
	StartErrNotFound       = "not_found"
	StartErrDone           = "done"
	StartErrIsAsk          = "is_ask"
	StartErrIsHandOn       = "is_hand_on"
	StartErrContentChanged = "content_changed"
	StartErrAlreadyStarted = "already_started"
	StartErrNotStartable   = "not_startable"
)

// StartRefusal is a Refused start error carrying a machine-readable failure code.
type StartRefusal struct {
	Code string
	Err  error
}

func (e StartRefusal) Error() string {
	if e.Err == nil {
		return e.Code
	}
	return e.Err.Error()
}
func (e StartRefusal) Unwrap() error { return Refused{e.Err} }

// StartLate is how long a start may go without a --replaces before boards say it wasn't picked up.
const StartLate = 10 * time.Minute

// file is a list as stored; Next is the id the next add gets, reset once the list is empty; Boss is its boss
// session's name, once a change through ForPane wrote it; Ticked the items that ticked by themselves, until its boss
// is told (TakeTicked); Notes the boss's notes (dev todo note).
type file struct {
	Items   []Item   `json:"items"`
	Updated int64    `json:"updated"`
	Next    int      `json:"next"`
	Boss    string   `json:"boss,omitempty"`
	Ticked  []Ticked `json:"ticked,omitempty"`
	Notes   []Note   `json:"notes,omitempty"`
	// NextNote is the id the next note gets: never reused while the file lives
	NextNote int `json:"next_note,omitempty"`
	// Session is its boss's current session, for its last-session file (EndSession)
	Session *sessionMark `json:"session,omitempty"`
	movedMarker
	takenStamp
	OpenBot     *journalState `json:"openbot,omitempty"`
	reopened    *Item
	workTicks   []int
	answerQuote string
	relay       *RelayNote
	journalTime time.Time
	// plain reports an open item of the user's stored with its own Until (keptOpen), as an older dev writes it
	plain bool
	// dropped are the ticked items prune or a Set or Clear took off at pruned: write keeps them (keepDone)
	dropped []Item
	pruned  time.Time
	// events are the tally events of the change: write appends them to the log before it writes the list
	events []Event
	// requireJournal refuses the write instead of falling back to writeBotOff when a rule settle cannot be journaled.
	requireJournal bool
}

// List is a list as its boards show it, for dev todo --json: items waiting on the user first, then those
// waiting on someone else, each group in the order added; a ticked item stays in place, done, for doneShown.
// Updated is the last change, unix seconds (0: never); Stale is a list unchanged for an hour. Finished are the ticked
// items that left it, ticked within a day, newest first, at most 50.
type List struct {
	Items    []Shown    `json:"items"`
	Updated  int64      `json:"updated"`
	Stale    bool       `json:"stale"`
	Finished []Finished `json:"finished,omitempty"`
	// Moved says where the list went, when another boss took it over (TakeOver)
	Moved string `json:"-"`
}

// Shown is an item on a board; Until is when it ticks by itself, the user's own or an ask when it is Overdue, unix seconds (0: never); Added when it was added or
// last replaced (0: an older dev's); Check why it may be out of date. A Session the board doesn't list any more is gone.
type Shown struct {
	UID        string         `json:"uid,omitempty"`
	Gen        string         `json:"gen,omitempty"`
	ID         int            `json:"id"`
	Text       string         `json:"text"`
	On         string         `json:"on,omitempty"`
	Session    *Session       `json:"session,omitempty"`
	Link       string         `json:"link,omitempty"`
	Done       bool           `json:"done"`
	DoneAt     int64          `json:"-"` // when it was ticked, unix seconds; boards take only a finished item's
	Until      int64          `json:"until,omitempty"`
	Overdue    bool           `json:"overdue,omitempty"`
	Options    []string       `json:"options,omitempty"`
	Choices    []Choice       `json:"choices,omitempty"` // Options split (Split)
	Context    []string       `json:"context,omitempty"`
	Details    string         `json:"details,omitempty"`
	Result     string         `json:"result,omitempty"`
	DoneBy     string         `json:"done_by,omitempty"`
	Answer     string         `json:"answer,omitempty"`
	ViaChannel string         `json:"via_channel,omitempty"`
	Added      int64          `json:"added,omitempty"`
	Created    int64          `json:"created,omitempty"`
	DoneOn     string         `json:"done_on,omitempty"`
	Ends       string         `json:"ends,omitempty"`
	Check      *sidebar.Check `json:"check,omitempty"`
	Started    *Started       `json:"started,omitempty"`
	// StartLate is a start 10 minutes old (the StartLate duration) that no --replaces took up
	StartLate bool `json:"start_late,omitempty"`
	Gone      bool `json:"-"` // its Session isn't among the boss's workers (MarkGone); boards work it out themselves
	NoDetails bool `json:"no_details,omitempty"`
	// Status and StatusOn are what Owner.Status says, once SetStatus ran
	Status   string `json:"status,omitempty"`
	StatusOn string `json:"status_on,omitempty"`
	// WorkersWorking is a working status's count for a resting boss it's on (Owner.OnWorkers): sidebar.WorkingLabel
	WorkersWorking int `json:"workers_working,omitempty"`
	// Now is what its worker is doing now (its sidebar.Session.Doing), once SetStatus ran; "" for none
	Now string `json:"now,omitempty"`
	// Note is its worker's latest boss inbox note (sidebar.Session.Note), set with Now
	Note  string `json:"note,omitempty"`
	Quiet bool   `json:"quiet,omitempty"`
	// PRState is its linked GitHub PR's state at the last lookup: open, merged or closed; "" for none (not looked up,
	// another link, ticked)
	PRState        string             `json:"pr_state,omitempty"`
	Doing          *Doing             `json:"doing,omitempty"`
	Progress       *progress.Progress `json:"progress,omitempty"`
	PartOf         int                `json:"part_of,omitempty"`
	Key            string             `json:"key,omitempty"`
	From           int                `json:"from,omitempty"`
	FromKey        string             `json:"from_key,omitempty"`
	UpdatedFrom    int                `json:"updated_from,omitempty"`
	UpdatedFromKey string             `json:"updated_from_key,omitempty"`
	UpdatedAt      int64              `json:"updated_at,omitempty"`
	For            int                `json:"for,omitempty"`
	// WaitsOn is the newest open ask on no one whose For is this open item: its answer decides it
	WaitsOn *WaitsOn `json:"waits_on,omitempty"`
	Obvious string   `json:"obvious,omitempty"`
	Decided *Decided `json:"decided,omitempty"`
	Earlier *Earlier `json:"earlier,omitempty"` // an open ask's
	// Asking: the manager has this ask's question up in its dialog now (dev todo asking), set by every --all read (boards, dev serve)
	Asking bool        `json:"asking,omitempty"`
	HandOn *HandOnSpec `json:"hand_on,omitempty"`
	// ClearOffer: dev's own offer to clear the manager, which a paired page's pick runs
	ClearOffer bool   `json:"clear_offer,omitempty"`
	Type       string `json:"type,omitempty"`
	Action     string `json:"action,omitempty"` // an open ask's Item.Action
	// UncheckedByManager: an open draft ask shown while the manager session is closed
	UncheckedByManager bool    `json:"unchecked_by_manager,omitempty"`
	Origin             *Origin `json:"origin,omitempty"`
	ClosedBy           *Origin `json:"closed_by,omitempty"`
	Priority           string  `json:"priority,omitempty"`
	StartAt            int64   `json:"start_at,omitempty"`
	Due                int64   `json:"due,omitempty"`
	Reopenable         bool    `json:"reopenable,omitempty"` // dev serve's board only: Reopenable
	Waiting            bool    `json:"waiting,omitempty"`    // dev serve's board only: WaitsOnUser
	Placement
}

// Earlier is the user's Pick of an ask's earlier Question, relayed by the manager once the ask read otherwise (At, unix
// seconds): never its answer, it shows when the ask is put again.
type Earlier struct {
	Question string `json:"question"`
	Pick     string `json:"pick"`
	At       int64  `json:"at"`
}

// maxWas is how many earlier questions an ask keeps.
const maxWas = 3

// Rewritten refuses a pick the manager relays for one of an open ask's earlier questions (Was): kept on it as Earlier.
type Rewritten struct {
	ID               int
	Asked, Now, Pick string
}

func (r Rewritten) Error() string {
	return fmt.Sprintf("item %d changed while the user was asked: it reads %q now, not %q. Their pick %q isn't its answer; it's kept on the item as its earlier pick: its card stays open, tell the user it changed", r.ID, r.Now, r.Asked, r.Pick)
}

// NoFor is a replace's For that unlinks the ask from its item (dev todo ask --replaces <n> --for 0).
const NoFor = -1

// WaitsOn is the ask an item waits on: its number, question and options, as answering it needs.
type WaitsOn struct {
	ID      int      `json:"id"`
	Text    string   `json:"text"`
	Options []string `json:"options"`
	Choices []Choice `json:"choices"`
	// HandOn is a hand-on ask's brief, for the terminal's item view: the page reads it from the ask itself
	HandOn *HandOnSpec `json:"-"`
}

// MarkGone marks the open items whose Session isn't among workers, read only when one has a Session.
func (l List) MarkGone(workers func() ([]Session, error)) error {
	if !slices.ContainsFunc(l.Items, func(it Shown) bool { return !it.Done && it.Session != nil }) {
		return nil
	}
	ws, err := workers()
	if err != nil {
		return err
	}
	for i, it := range l.Items {
		l.Items[i].Gone = !it.Done && it.Session != nil && !slices.ContainsFunc(ws, func(w Session) bool { return w.ID == it.Session.ID })
	}
	return nil
}

// Open counts the items not ticked, and of them those waiting on someone else: not the boss's own (OnBoss).
func (l List) Open() (n, on int) {
	for _, it := range l.Items {
		if !it.Done {
			n++
			if it.On != "" && !OnBoss(it.On, it.Session) {
				on++
			}
		}
	}
	return n, on
}

// ErrNotBoss is ForPane's error for a session not marked a dev boss.
var ErrNotBoss = errors.New("not a boss session (dev boss): the to do list is its boss's")

// Store is one boss's list file; boss is its session's name when known; trial: its writes write nothing (Trial). name
// is the list's name for take-over (Name); created when its tmux session was created, unix seconds, which a moved
// marker (TakeOver) older than it doesn't hold.
type Store struct {
	path, boss, socket                     string
	diskOnly                               bool // file reads without a server lookup never repair caches or take locks
	strictBoss                             bool // reject symlinked, case-mismatched, or foreign-boss list/done/check files
	strictChecks                           bool // fail closed on unreadable/corrupt check caches instead of dropping them
	trial                                  bool
	details, askResult                     bool
	listFlag                               string
	result, by, reason                     string
	name                                   string
	created                                int64
	journalActor, journalVia               string
	journalCaller                          *func() (string, error)
	journalDevice                          *openbot.Device
	journalHooks                           *journalHooks
	journalProject                         string
	journalDeciderAgent, journalDeciderMod string
	rulesStore                             *rules.Store
}

// WithRulesStore is s using rs to verify approved decision rules during SettleWithRule.
func (s Store) WithRulesStore(rs *rules.Store) Store {
	s.rulesStore = rs
	return s
}

// WithStrictBoss is s refusing any symlinked, case-mismatched, or foreign-boss list/done/check file.
func (s Store) WithStrictBoss() Store {
	s.strictBoss = true
	return s
}

// WithStrictChecks is s failing closed on unreadable or corrupt PR check caches without deleting them.
func (s Store) WithStrictChecks() Store {
	s.strictChecks = true
	return s
}

// NewCardGen returns a random 16-hex-character identity token for non-UID cards.
func NewCardGen() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// checkExactRegularFile verifies that if path exists, it is a regular file (not a symlink) whose exact
// directory entry name matches filepath.Base(path) byte-for-byte.
func checkExactRegularFile(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("todo %s: refusing non-regular or symlinked file", path)
	}
	want := filepath.Base(path)
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == want {
			return nil
		}
	}
	return fmt.Errorf("todo %s: file name does not match requested case %q", path, want)
}

// Trial is s with its changes tried, not written: their refusals, nothing else.
func (s Store) Trial() Store {
	s.trial = true
	return s
}

// WithResult is s with result, what was done, stored on the item Done or DoneText ticks (CheckResult first).
func (s Store) WithResult(result string) Store {
	s.result = result
	return s
}

// WithReason is s with reason, why the user picked what they answer or overrule with, for the OpenBot journal.
func (s Store) WithReason(reason string) Store {
	s.reason = strings.TrimSpace(reason)
	return s
}

// NeedDetails is s refusing, on Add and Replace, an item the user does without details (ErrNoDetails), unless quiet or NoDetails.
func (s Store) NeedDetails() Store {
	s.details = true
	return s
}

// NeedAskResult is s refusing, on Done, an open ask ticked without a result (WithResult): an agent's tick must say the
// user's answer or why the ask is moot. list is the --boss it was run with, "" for none, for the command the refusal names.
func (s Store) NeedAskResult(list string) Store {
	s.askResult, s.listFlag = true, list
	return s
}

// ErrNoDetails is NeedDetails' refusal.
var ErrNoDetails = errors.New("an item the user does needs --details (what it is and why, where it stands, what done looks like), or --no-details when it needs none")

// ownBare is it.NoDetails as kept: only on an item the user does (no --on, no session, no ask) without details.
func ownBare(it Item) bool {
	return it.NoDetails && it.On == "" && it.Session == nil && len(it.Options) == 0 && it.Details == ""
}

// checkDetails is ErrNoDetails for it, as stored, when s NeedDetails and the user does it (no --on, no session, no ask) without any,
// neither quiet nor NoDetails.
func (s Store) checkDetails(it Item) error {
	if s.details && !it.Quiet && !it.NoDetails && it.On == "" && it.Session == nil && it.Details == "" && len(it.Options) == 0 {
		return ErrNoDetails
	}
	return nil
}

// ByUser is s with Done's ticks by the user (DoneByYou), not its boss: a dev todo done run outside Claude Code.
func (s Store) ByUser() Store {
	s.by = DoneByYou
	return s
}

// Boss is the name of the boss session whose list it is, when known.
func (s Store) Boss() string { return s.boss }

// Socket is the tmux socket path s was opened for, if known.
func (s Store) Socket() string { return s.socket }

var unsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// open is the store named key under $XDG_STATE_HOME/dev/todo.
func open(key string) (Store, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Store{}, err
	}
	name := strings.Trim(unsafe.ReplaceAllString(key, "_"), "_")
	return Store{path: filepath.Join(dir, "todo", name+".json")}, nil
}

// Named are those of names, file names, that any boss's list holds in an open item or note; one just ticked counts too.
func Named(names []string) (map[string]bool, error) {
	dir, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	paths, err := filepath.Glob(filepath.Join(dir, "todo", "*.json"))
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			// Moved to its boss's new key (take), or emptied
			return nil, fmt.Errorf("%s moved while read: %w", path, err)
		}
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			named[name] = named[name] || bytes.Contains(data, []byte(name))
		}
	}
	return named, nil
}

const desktopPrefix = "desktop-"

// Desktop is the list of the desktop app boss session id (local_…).
func Desktop(id string) (Store, error) {
	s, err := open(desktopPrefix + id)
	s.name = id
	return s, err
}

// AdoptDesktop moves into s, when it has no file yet, the newest list with open items earlier accepts (Adoptable);
// adopted reports it. Unreadable lists are skipped and returned in err.
func (s Store) AdoptDesktop(earlier func() (func(id string) bool, error)) (adopted bool, err error) {
	from, ok, err := s.Adoptable(earlier)
	if ok {
		var takeErr error
		adopted, takeErr = s.take(from)
		err = errors.Join(err, takeErr)
	}
	return adopted, err
}

// Adoptable is the list AdoptDesktop would move into s: ok false when s has a file, or no list with open items is
// one earlier accepts. Unreadable lists are skipped and returned in err.
func (s Store) Adoptable(earlier func() (func(id string) bool, error)) (from Store, ok bool, err error) {
	if _, err := os.Stat(s.path); !errors.Is(err, fs.ErrNotExist) {
		return from, false, err
	}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(s.path), desktopPrefix+"*.json"))
	if err != nil || len(paths) == 0 {
		return from, false, err
	}
	isEarlier, err := earlier()
	if err != nil {
		return from, false, err
	}
	var updated int64
	var unread []error
	for _, path := range paths {
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), desktopPrefix), ".json")
		if path == s.path || !isEarlier(id) {
			continue
		}
		l, err := Store{path: path}.Read(time.Now())
		if err != nil {
			unread = append(unread, err)
			continue
		}
		// An emptied list stays a file: a newer empty one mustn't win over open items
		if n, _ := l.Open(); n > 0 && (from.path == "" || l.Updated > updated) {
			from, updated = Store{path: path}, l.Updated
		}
	}
	return from, from.path != "", errors.Join(unread...)
}

// take moves from's file to s, when s has none and from still has one; taken reports it.
func (s Store) take(from Store) (taken bool, err error) {
	err = lockedPair(s, from, func() error {
		// Under both locks: another boss may have taken it, or s got a list meanwhile
		if _, err := os.Stat(s.path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if _, err := os.Stat(from.path); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		// Taken over meanwhile (TakeOver): its marker stays its boss's
		if f, err := from.read(); err != nil || f.MovedTo != "" {
			return err
		}
		taken = true
		if err := os.MkdirAll(filepath.Dir(s.donePath()), 0o700); err != nil {
			return err
		}
		// Its checks and finished items go first, under its lock, which guards them too: a retry still finds the list
		if err := ignoreMissing(os.Rename(from.checksPath(), s.checksPath())); err != nil {
			return err
		}
		if err := ignoreMissing(os.Rename(from.donePath(), s.donePath())); err != nil {
			return err
		}
		return os.Rename(from.path, s.path)
	})
	return taken, err
}

// SessionKey is sessionKey, for the state a boss has beside its list.
func SessionKey(name string) string { return sessionKey(name) }

// sessionKey is name for a list's key, hashed when unsafe in a file name so boss-app+api and boss-app_api differ.
func sessionKey(name string) string {
	if !unsafe.MatchString(name) {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return unsafe.ReplaceAllString(name, "_") + "-" + hex.EncodeToString(sum[:4])
}

// ignoreMissing is err, nil for a file that doesn't exist.
func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// session is what keying a tmux boss's list reads of its session.
type session struct {
	Socket  string `tmux:"socket_path"`
	Name    string `tmux:"session_name"`
	Herd    string `tmux:"@dev_herd"`
	ID      string `tmux:"session_id"`
	Created string `tmux:"session_created"`
}

// paneSession is the session pane is in.
func paneSession(c *tmux.Client, pane string) (session, error) {
	out, err := c.Run("display-message", "-p", "-t", pane, tmux.Format[session]())
	if err != nil {
		return session{}, err
	}
	rows, err := tmux.Parse[session](out)
	if err != nil {
		return session{}, err
	}
	if len(rows) != 1 {
		return session{}, fmt.Errorf("todo: %d rows for %s", len(rows), pane)
	}
	return rows[0], nil
}

// ForPane is the list of the dev boss session pane is in, keyed by socket and session name so a boss reopened
// under its name gets it back; a list under its earlier key (session id and creation time) moves to it.
func ForPane(c *tmux.Client, pane string) (Store, error) {
	return forPane(c, pane, true)
}

// Snapshot reads a boss's list without migrating an older list or ticking items.
func Snapshot(c *tmux.Client, pane string, now time.Time) (List, error) {
	s, err := forPane(c, pane, false)
	if err != nil {
		return List{}, err
	}
	return s.Read(now)
}

// Verified is Snapshot failing on a history of finished items it can't read, which Snapshot shows as none.
func Verified(c *tmux.Client, pane string, now time.Time) (List, error) {
	s, err := forPane(c, pane, false)
	if err != nil {
		return List{}, err
	}
	return s.readList(now, true)
}

func forPane(c *tmux.Client, pane string, migrate bool) (Store, error) {
	s, err := paneSession(c, pane)
	if err != nil {
		return Store{}, err
	}
	if s.Herd == "" {
		return Store{}, fmt.Errorf("%s is %w", s.Name, ErrNotBoss)
	}
	st, err := open(config.ServerKey(s.Socket) + "-" + sessionKey(s.Name))
	if err != nil {
		return st, err
	}
	st.boss, st.name, st.socket = s.Name, s.Name, s.Socket
	if st.created, err = strconv.ParseInt(s.Created, 10, 64); err != nil {
		return st, fmt.Errorf("todo: %s's creation time %q: %w", s.Name, s.Created, err)
	}
	old, err := open(config.ServerKey(s.Socket) + "-" + s.ID + "-" + s.Created)
	if err != nil {
		return st, err
	}
	// Stat first: most calls find the name's list, or nothing to move, without taking locks
	if _, err := os.Stat(st.path); !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}
	if _, err := os.Stat(old.path); err != nil {
		return st, ignoreMissing(err)
	}
	if !migrate {
		old.boss, old.name, old.socket, old.created = st.boss, st.name, st.socket, st.created
		return old, nil
	}
	_, err = st.take(old)
	return st, err
}

// worker is what Workers reads of a tmux session.
type worker struct {
	Name      string `tmux:"session_name"`
	StartedBy string `tmux:"@dev_started_by"`
}

// Workers lists the sessions the boss session pane is in started, bosses among them, by name.
func Workers(c *tmux.Client, pane string) ([]Session, error) {
	boss, err := paneSession(c, pane)
	if err != nil {
		return nil, err
	}
	all, err := tmux.Query[worker](c, "list-sessions")
	if err != nil {
		return nil, err
	}
	var ws []Session
	for _, w := range all {
		if sidebar.Names(w.StartedBy, boss.ID, boss.Name, true) {
			ws = append(ws, Session{ID: w.Name, Name: w.Name})
		}
	}
	return ws, nil
}

// BossList is one boss's list, as All reads it; Err is why it couldn't be read; Closed that its boss session is gone,
// Store then its file, to look its PRs up or tick it by.
type BossList struct {
	Boss   string
	Source string
	Err    error
	Closed bool
	Store  Store
	List
}

// All is each dev boss session's list with items on c's server, by session name, only the bosses keep takes (nil
// takes all). A list it can't read comes with its error, the others still read; a boss
// closed since list-sessions is left out. With closed, the lists with open items of the bosses closed on this server
// follow (Closed), each open item checked as boss closed unless its PR moved. With finished, a list with only
// finished items (List.Finished) comes too, closed or not. Without a server, closed reads the matching files only.
func All(c *tmux.Client, now time.Time, keep func(name string) bool, closed, finished bool) ([]BossList, error) {
	lists, _, err := AllWithSource(c, now, keep, closed, finished)
	return lists, err
}

type bossSession struct {
	Name string `tmux:"session_name"`
	Herd string `tmux:"@dev_herd"`
}

// AllWithSource also reports a disk fallback when there are no lists to carry Source.
// A nil client explicitly requests files without a server lookup.
func AllWithSource(c *tmux.Client, now time.Time, keep func(string) bool, closed, finished bool) (lists []BossList, disk bool, err error) {
	var sessions []bossSession
	if c != nil {
		sessions, err = tmux.Query[bossSession](c, "list-sessions")
	}
	if c == nil || tmux.IsNoServer(err) {
		// An isolated (-L) client must never fall back to the default server's files.
		if !closed || c != nil && c.Env() != nil {
			return nil, false, nil
		}
		socket, err := tmux.DefaultSocket()
		if err != nil {
			return nil, false, err
		}
		lists, err = AllFromDisk(socket, now, keep, finished)
		return lists, true, err
	}
	if err != nil {
		return nil, false, err
	}
	lists, err = serverLists(c, sessions, now, keep, closed, finished)
	for i := range lists {
		lists[i].Source = "tmux"
	}
	return lists, false, err
}

func serverLists(c *tmux.Client, sessions []bossSession, now time.Time, keep func(string) bool, closed, finished bool) ([]BossList, error) {
	slices.SortFunc(sessions, func(a, b bossSession) int { return strings.Compare(a.Name, b.Name) })
	var lists []BossList
	live := map[string]bool{}
	for _, sess := range sessions {
		live[sessionKey(sess.Name)] = true
		if sess.Herd == "" || keep != nil && !keep(sess.Name) {
			continue
		}
		target := tmux.SessionTarget(sess.Name)
		s, err := ForPane(c, target)
		var l List
		if err == nil {
			l, err = s.Read(now)
		}
		if err != nil {
			if _, gone := c.Run("has-session", "-t", target); gone != nil {
				continue
			}
			lists = append(lists, BossList{Boss: sess.Name, Err: err, List: List{Items: []Shown{}, Stale: true}})
			continue
		}
		if len(l.Items) > 0 || finished && len(l.Finished) > 0 {
			lists = append(lists, BossList{Boss: sess.Name, Store: s, List: l})
		}
	}
	if !closed || len(sessions) == 0 {
		return lists, nil
	}
	// Any session's socket, they share the server: the first still open
	var socket string
	for _, sess := range sessions {
		if first, err := paneSession(c, tmux.SessionTarget(sess.Name)); err == nil {
			socket = first.Socket
			break
		} else if _, gone := c.Run("has-session", "-t", tmux.SessionTarget(sess.Name)); gone == nil {
			return nil, err
		}
	}
	if socket == "" {
		return lists, nil
	}
	gone, err := closedLists(socket, live, now, nil, finished)
	if err != nil {
		return nil, err
	}
	return append(lists, gone...), nil
}

// closedLists are the lists with open items of the bosses closed on the server at socket, by name; one it can't read
// comes with its error. live holds the key (sessionKey) of each session on it: a session by a list's name, boss or not,
// isn't closed. A list's boss is the name it stored, only a boss's name (boss-<project>, manager) whose key is its
// file's: not another server's whose socket starts alike. An older dev's list stored none: its boss is its file's
// key (legacyBoss). A list it can't read is named by its file. With finished, a list with only ticked or finished
// items comes too.
func closedLists(socket string, live map[string]bool, now time.Time, keep func(string) bool, finished bool) ([]BossList, error) {
	var out []BossList
	err := closedFiles(socket, live, func(s Store, f file, err error) {
		if keep != nil && !keep(s.boss) {
			return
		}
		var l List
		if err == nil {
			l, err = s.Read(now)
		}
		if err != nil {
			out = append(out, BossList{Boss: s.boss, Err: err, Closed: true, Store: s, List: List{Items: []Shown{}, Stale: true}})
			return
		}
		if n, _ := l.Open(); n == 0 && !(finished && (len(l.Items) > 0 || len(l.Finished) > 0)) {
			return
		}
		l.MarkBossClosed()
		out = append(out, BossList{Boss: s.boss, Closed: true, Store: s, List: l})
	})
	slices.SortFunc(out, func(a, b BossList) int { return strings.Compare(a.Boss, b.Boss) })
	return out, err
}

// closedPaths keeps the live server's best-effort glob. On disk these files are the only
// source, so a directory read error must not look like an empty list of bosses.
func closedPaths(dir, prefix string, diskOnly bool) ([]string, error) {
	if !diskOnly {
		return filepath.Glob(filepath.Join(dir, prefix+"*.json"))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, ignoreMissing(err)
	}
	var paths []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".json") {
			paths = append(paths, filepath.Join(dir, name))
		}
	}
	return paths, nil
}

// closedFiles calls fn with each list of a boss closed on the server at socket, its boss named (Boss), and its file as
// read, or why it couldn't be read. A nil live means a disk-only read with no server lookup.
func closedFiles(socket string, live map[string]bool, fn func(s Store, f file, err error)) error {
	probe, err := open(config.ServerKey(socket) + "-x")
	if err != nil {
		return err
	}
	prefix := strings.TrimSuffix(filepath.Base(probe.path), "x.json")
	paths, err := closedPaths(filepath.Dir(probe.path), prefix, live == nil)
	if err != nil {
		return err
	}
	for _, path := range paths {
		s := Store{path: path, diskOnly: live == nil}
		key := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), prefix), ".json")
		if live[key] {
			continue
		}
		name := key
		f, err := s.read()
		if err == nil {
			name = cmp.Or(f.Boss, legacyBoss(key))
		}
		if (name != sidebar.Manager && !strings.HasPrefix(name, "boss-")) || sessionKey(name) != key {
			continue
		}
		// Read names the boss on its finished items
		s.boss = name
		fn(s, f, err)
	}
	return nil
}

// Gone is the list of a boss with no session on its server whose last session, started at Start (unix seconds), no
// last-session file covers.
type Gone struct {
	Store Store
	Start int64
}

// GoneUnwritten are the lists of the bosses (not the manager) with no session on c's server (none when it has no
// sessions) whose last session no last-session file covers: gone without a close, as a crash or a kill leaves them.
func GoneUnwritten(c *tmux.Client) ([]Gone, error) {
	type boss struct {
		Name string `tmux:"session_name"`
	}
	sessions, err := tmux.Query[boss](c, "list-sessions")
	if err != nil || len(sessions) == 0 {
		return nil, err
	}
	first, err := paneSession(c, tmux.SessionTarget(sessions[0].Name))
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, sess := range sessions {
		live[sessionKey(sess.Name)] = true
	}
	var gone []Gone
	var errs []error
	err = closedFiles(first.Socket, live, func(s Store, f file, err error) {
		switch {
		case err != nil:
			errs = append(errs, err)
		case s.boss != sidebar.Manager && f.unwritten():
			gone = append(gone, Gone{s, f.Session.Start})
		}
	})
	return gone, errors.Join(append(errs, err)...)
}

var (
	hashed = regexp.MustCompile(`_.*-[0-9a-f]{8}$`)
	// A list under a session id and creation time (ForPane's earlier key): another socket's, read under this one's
	byID = regexp.MustCompile(`-_\d+-\d+$`)
)

// legacyBoss is the boss of an older dev's list whose file's key, after its socket's, is key: key itself when a boss's
// name (boss-<project>, manager), "" otherwise. Not a key another server's socket may start, as with a socket
// default-boss-x: default's key boss-x-boss-y, boss-x-manager, boss-x-_7-1700000000. Nor a hashed key (sessionKey),
// whose name is lost.
func legacyBoss(key string) string {
	if key == sidebar.Manager || strings.HasPrefix(key, "boss-") && !strings.Contains(key, "-boss-") &&
		!strings.HasSuffix(key, "-"+sidebar.Manager) && !hashed.MatchString(key) && !byID.MatchString(key) {
		return key
	}
	return ""
}

// Read is the list as its boards show it at now; a missing file is an empty list.
func (s Store) Read(now time.Time) (List, error) {
	return s.readList(now, false)
}

func (s Store) readList(now time.Time, strictDone bool) (List, error) {
	f, err := s.read()
	if err != nil {
		return List{Items: []Shown{}}, err
	}
	f.prune(now, s.boss)
	facts, err := s.readChecks()
	if err != nil {
		return List{Items: []Shown{}}, err
	}
	// After the list: an item a writer moves meanwhile is in both, shown as still listed
	if strictDone {
		if err := s.journalFault("before-read-done"); err != nil {
			return List{}, err
		}
	}
	done, err := s.loadDone(false, strictDone)
	if err != nil {
		return List{Items: []Shown{}}, err
	}
	done = slices.DeleteFunc(done, func(d Item) bool {
		return slices.ContainsFunc(f.Items, func(it Item) bool { return sameItem(it, d) })
	})
	l := List{Items: []Shown{}, Updated: f.Updated, Stale: f.Updated != 0 && now.Sub(time.Unix(f.Updated, 0)) >= stale, Moved: f.movedText(now)}
	l.Finished = shownFinished(finished(append(done, f.dropped...), now), s.boss)
	for _, it := range f.Items {
		if it.PartOf == 0 {
			it.PartOf = partner(f.Items, it.ID)
		}
		sh := Shown{ID: it.ID, Text: it.Text, On: it.On, Session: it.Session, Link: it.Link, Done: it.Done != 0, Until: it.Until, Options: it.Options, Context: it.Context, Details: it.Details, Result: it.Result, DoneBy: it.DoneBy, Answer: it.Answer, ViaChannel: it.ViaChannel, Added: it.Added, Created: it.Created, DoneAt: it.Done, DoneOn: it.DoneOn, Ends: it.Ends, Started: it.Started, Quiet: it.Quiet, NoDetails: it.NoDetails, Doing: it.Doing, Progress: it.Doing.Progress(), PartOf: it.PartOf, Key: it.Key, From: it.From, FromKey: it.FromKey, UpdatedFrom: it.UpdatedFrom, UpdatedFromKey: it.UpdatedFromKey, UpdatedAt: it.UpdatedAt, For: it.For, Obvious: it.Obvious, Decided: it.Decided, HandOn: it.HandOn, ClearOffer: it.ClearOffer, Type: it.Type, Action: it.Action, Origin: it.Origin.clone(), ClosedBy: it.ClosedBy.clone(), Priority: it.Priority, StartAt: it.StartAt, Due: it.Due}
		sh.UID, sh.Gen = it.UID, it.Gen
		if it.Done == 0 {
			sh.Earlier = it.Earlier
		}
		for _, o := range it.Options {
			sh.Choices = append(sh.Choices, Split(o))
		}
		if a := f.askFor(it.ID); it.Done == 0 && len(it.Options) == 0 && a != nil {
			sh.WaitsOn = &WaitsOn{ID: a.ID, Text: a.Text, Options: a.Options, HandOn: a.HandOn}
			for _, o := range a.Options {
				sh.WaitsOn.Choices = append(sh.WaitsOn.Choices, Split(o))
			}
		}
		if !sh.Done {
			sh.Overdue = it.overdue(cmp.Or(s.boss, f.Boss), now)
			sh.Check = check(it, facts[it.key()], s.boss, now)
			sh.PRState = prState(it, facts[it.key()])
			sh.StartLate = it.Started != nil && now.Sub(time.Unix(it.Started.At, 0)) >= StartLate
		}
		l.Items = append(l.Items, sh)
	}
	slices.SortStableFunc(l.Items, func(a, b Shown) int {
		return cmp.Compare(min(len(a.On), 1), min(len(b.On), 1))
	})
	return l, nil
}

// Set replaces the list with texts, numbered from 1.
func (s Store) Set(texts []string, now time.Time) error {
	return s.update(now, func(f *file) error {
		f.endItems()
		f.resetItems(s, "set", now)
		f.Items = make([]Item, len(texts))
		for i, t := range texts {
			f.Items[i] = Item{ID: i + 1, Text: t, Added: now.Unix(), Created: now.Unix()}
		}
		f.Ticked = nil
		f.Next = len(texts) + 1
		return nil
	})
}

// Add appends it and returns its id; ids restart at 1 once the list is empty, ticked items shown included.
func (s Store) Add(it Item, now time.Time) (id int, err error) {
	if err := it.checkDoneOn(); err != nil {
		return 0, err
	}
	if err := it.checkEnds(); err != nil {
		return 0, err
	}
	if err := checkAsk(it); err != nil {
		return 0, err
	}
	if err := CheckObvious(it.Obvious, it.Options); err != nil {
		return 0, err
	}
	if err := it.normalizeSchedule(); err != nil {
		return 0, err
	}
	run := func() error {
		return s.update(now, func(f *file) error {
			if len(f.Items) == 0 {
				f.Next = 1
			}
			if it.PartOf != 0 {
				f.dropDoneLinks(it.PartOf)
			}
			if err := f.checkPartOf(0, it.PartOf); err != nil {
				return err
			}
			fromKey, err := f.bindFrom(0, it.From)
			if err != nil {
				return err
			}
			it.FromKey = fromKey
			it.UpdatedFrom, it.UpdatedFromKey, it.UpdatedAt = 0, "", 0
			if err := f.checkFor(0, it); err != nil {
				return err
			}
			it.ID, it.Done, it.Added, it.Created = max(f.Next, 1), 0, now.Unix(), now.Unix()
			if it.On == Me {
				it.On, it.Session = "", nil
			}
			it.NoDetails = ownBare(it)
			if err := s.checkDetails(it); err != nil {
				return err
			}
			if err := s.checkType(f, it, true, false); err != nil {
				return err
			}
			if err := s.checkAction(it); err != nil {
				return err
			}
			it.UID = ""
			it.Origin = it.Origin.clone()
			f.Items = append(f.Items, it)
			if it.Origin != nil {
				f.note(s, it, TallyBotAdded, "", now)
			}
			f.Next, id = it.ID+1, it.ID
			return nil
		})
	}
	if s.boss == sidebar.Manager && s.socket != "" {
		err = managerwake.WithActivityLock(s.socket, run)
	} else {
		err = run()
	}
	return id, err
}

// AddBot appends a parked bot-created item (On: Boss) after enforcing normalized-title deduplication against open items
// under the list's exclusive lock, records a TallyBotAdded event in tally.jsonl and returns the stored item.
func (s Store) AddBot(it Item, now time.Time) (Item, error) {
	it.Text = Clean(it.Text)
	if it.Text == "" {
		return Item{}, errors.New("empty title")
	}
	it.Details = CleanDetails(it.Details)
	if it.Details == "" {
		return Item{}, errors.New("--details is empty")
	}
	if err := CheckDetails(it.Details); err != nil {
		return Item{}, err
	}
	if it.Origin == nil || it.Origin.Kind != "bot" || strings.TrimSpace(it.Origin.Name) == "" {
		return Item{}, errors.New("bot todo item requires a bot origin")
	}
	if err := it.normalizeSchedule(); err != nil {
		return Item{}, err
	}
	// Bots may only create parked boss-owned To Do items without ask/timer/quiet/replace semantics.
	it.On, it.Session = Boss, nil
	it.DoneOn, it.Ends, it.Until, it.Quiet, it.NoDetails = "", "", 0, false, false
	it.Options, it.Obvious, it.PartOf, it.From, it.For = nil, "", 0, 0, 0
	it.Type, it.Action, it.HandOn, it.ClearOffer = "", "", nil, false
	it.Origin = &Origin{Kind: "bot", Name: strings.TrimSpace(it.Origin.Name)}
	err := s.update(now, func(f *file) error {
		if len(f.Items) == 0 {
			f.Next = 1
		}
		for _, old := range f.Items {
			if old.Done == 0 && strings.EqualFold(Clean(old.Text), it.Text) {
				dup := DuplicateError{ExistingID: old.ID, Text: old.Text}
				if old.Origin != nil && old.Origin.Name == it.Origin.Name {
					dup.ExistingUID = old.UID
				}
				return dup
			}
		}
		it.UID = "c-" + strings.ToLower(rand.Text()[:8])
		it.ID, it.Done, it.Added, it.Created = max(f.Next, 1), 0, now.Unix(), now.Unix()
		f.Items = append(f.Items, it)
		f.note(s, it, TallyBotAdded, "", now)
		f.Next = it.ID + 1
		return nil
	})
	return it, err
}

// checkAsk refuses an ask's question, labels or context over their limits, and details CheckDetails refuses.
func checkAsk(it Item) error {
	if len(it.Options) > 0 {
		if err := checkQuestion(it.Text); err != nil {
			return err
		}
		if err := checkLabels(it.Options); err != nil {
			return err
		}
		if err := CheckContext(it.Context); err != nil {
			return err
		}
	}
	return CheckDetails(it.Details)
}

// sameSession reports a and b linking the same session, or none.
func sameSession(a, b *Session) bool {
	return a == nil && b == nil || a != nil && b != nil && a.ID == b.ID
}

// Replace puts it in the place of open item id, keeping its number and the Text, On (with its Session), Link, Until,
// DoneOn, Ends, Context, Details and PartOf it doesn't set, Waived, Quiet once set, NoDetails while ownBare holds, and Doing while On stays; On Me gives it back to the user, On Boss
// without a Session to its boss. An id that isn't one is an error, as are an ask's new text over MaxQuestion, new Context over MaxContext and a new PartOf
// checkPartOf refuses (one restated is kept as it is).
func (s Store) Replace(id int, it Item, now time.Time) error {
	return s.replace(id, it, false, new(bool), now)
}

// ReplaceAsk is Replace for open ask id, refusing a non-ask or a label over MaxLabel; with the question kept, an
// earlier pick still answers it (Asked, Dropped). renamed reports a new question.
func (s Store) ReplaceAsk(id int, it Item, now time.Time) (renamed bool, err error) {
	if s.boss == sidebar.Manager && s.socket != "" {
		err = managerwake.WithActivityLock(s.socket, func() error {
			return s.replace(id, it, true, &renamed, now)
		})
		return renamed, err
	}
	err = s.replace(id, it, true, &renamed, now)
	return renamed, err
}

func (s Store) replace(id int, it Item, ask bool, renamed *bool, now time.Time) error {
	if err := CheckDetails(it.Details); err != nil {
		return err
	}
	return s.update(now, func(f *file) error {
		i := slices.IndexFunc(f.Items, func(old Item) bool { return old.ID == id && old.Done == 0 })
		if i < 0 {
			if ask && slices.ContainsFunc(f.Items, func(old Item) bool { return old.ID == id }) {
				return fmt.Errorf("item %d is answered or ticked: ask anew", id)
			}
			return fmt.Errorf("no open item %d", id)
		}
		old := f.Items[i]
		if ask {
			if len(old.Options) == 0 {
				return fmt.Errorf("item %d is no question (dev todo ask): replace it with dev todo add --replaces", id)
			}
			if err := checkLabels(it.Options); err != nil {
				return err
			}
		}
		if err := s.checkType(f, it, false, false); err != nil {
			return err
		}
		it.Type = cmp.Or(it.Type, old.Type)
		// A new Added even within its second: its checks start afresh
		it.ID, it.Done, it.Added = id, 0, max(now.Unix(), old.Added+1)
		it.Created = cmp.Or(old.Created, old.Added)
		switch it.On {
		case Me:
			it.On, it.Session = "", nil
		case "":
			it.On, it.Session = old.On, old.Session
		}
		it.Text, it.Link = cmp.Or(it.Text, old.Text), cmp.Or(it.Link, old.Link)
		// Handing an overdue item on drops its passed --until so it doesn't tick at once
		if it.Until == 0 && (Own(it.On, it.Session, cmp.Or(s.boss, f.Boss)) || old.Until > now.Unix()) {
			it.Until = old.Until
		}
		if it.Priority == "" {
			it.Priority = old.Priority
		}
		switch it.StartAt {
		case ClearDate:
			it.StartAt = 0
		case 0:
			it.StartAt = old.StartAt
		}
		switch it.Due {
		case ClearDate:
			it.Due = 0
		case 0:
			it.Due = old.Due
		}
		if err := it.normalizeSchedule(); err != nil {
			return err
		}
		it.DoneOn, it.Quiet = cmp.Or(it.DoneOn, old.DoneOn), it.Quiet || old.Quiet
		// An ask waits on the user, not on dev: it takes no --ends over
		if len(it.Options) == 0 {
			it.Ends = cmp.Or(it.Ends, old.Ends)
		}
		// Waived for its --ends: a new one starts afresh
		if it.Ends == old.Ends {
			it.Waived, it.WaivedTo = old.Waived, old.WaivedTo
		}
		if it.Options == nil {
			it.Options = old.Options
		}
		it.ClearOffer = old.ClearOffer && it.Text == old.Text && slices.Equal(it.Options, old.Options)
		if it.Context == nil {
			// Kept as stored, over MaxContext too: an older dev's ask
			it.Context = old.Context
		} else if len(it.Options) > 0 {
			if err := CheckContext(it.Context); err != nil {
				return err
			}
		}
		it.Details = cmp.Or(it.Details, old.Details)
		it.NoDetails = it.NoDetails || old.NoDetails
		// A mark holds for the question and options it was given for: a new one of either drops it
		switch {
		case it.Obvious == NotObvious:
			it.Obvious = ""
		case it.Obvious == "" && it.Text == old.Text && slices.Equal(it.Options, old.Options):
			it.Obvious = old.Obvious
		}
		switch {
		case it.Action == NoAction:
			it.Action = ""
		case it.Action != "":
			if err := s.checkAction(it); err != nil {
				return err
			}
		case it.Text == old.Text && slices.Equal(it.Options, old.Options) && CheckAutoAction(it.Type, old.Action) == nil:
			it.Action = old.Action
		}
		if err := CheckObvious(it.Obvious, it.Options); err != nil {
			return err
		}
		if it.Obvious != "" {
			if IsBossRestrictedType(it.Type) {
				return Refused{fmt.Errorf("--obvious cannot be used with --type %s: submit as a plain ask (or clear the mark with --replaces %d --obvious -)", it.Type, id)}
			}
			if it.Type == "" && !it.Quiet && s.boss != ViaManager {
				own := "boss:" + s.boss
				if actor, err := s.caller(); err == nil && actor == own {
					return fmt.Errorf("--obvious needs --type (technical: local_check, work_order, other; draft, people and taste go to the manager as a plain ask)")
				}
			}
		}
		// Its doer goes on unless another one takes it or it becomes an ask
		if it.On == old.On && sameSession(it.Session, old.Session) && !(len(old.Options) == 0 && len(it.Options) > 0) {
			it.Doing = old.Doing
		}
		if it.PartOf == 0 || it.PartOf == old.PartOf || it.PartOf == partner(f.Items, id) {
			it.PartOf = old.PartOf
		} else {
			// A new other half: the link stored on its old one goes; a refusal below writes nothing
			f.dropDoneLinks(id, it.PartOf)
			f.unlink(id)
			if err := f.checkPartOf(id, it.PartOf); err != nil {
				return err
			}
		}
		// Kept while the item it decides is open; NoFor unlinks it
		switch {
		case it.For == NoFor:
			it.For = 0
		case it.For == 0 && len(it.Options) > 0 && it.On == "" && f.open(old.For):
			it.For = old.For
		}
		if err := f.checkFor(id, it); err != nil {
			return err
		}
		it.Key = old.Key
		it.Gen = cmp.Or(old.Gen, it.Gen)
		// --from on --replaces records UpdatedFrom/UpdatedFromKey/UpdatedAt while keeping original From/FromKey
		if it.From != 0 {
			updKey, err := f.bindFrom(id, it.From)
			if err != nil {
				return err
			}
			it.UpdatedFrom, it.UpdatedFromKey, it.UpdatedAt = it.From, updKey, it.Added
			it.From, it.FromKey = old.From, old.FromKey
		} else {
			it.From, it.FromKey = old.From, old.FromKey
			it.UpdatedFrom, it.UpdatedFromKey, it.UpdatedAt = old.UpdatedFrom, old.UpdatedFromKey, old.UpdatedAt
		}
		if len(it.Options) > 0 && it.Text != old.Text {
			if err := checkQuestion(it.Text); err != nil {
				return err
			}
		}
		if err := it.checkDoneOn(); err != nil {
			return err
		}
		if err := it.checkEnds(); err != nil {
			return err
		}
		it.Asked, it.Dropped, it.Was, it.WasAsked, it.Earlier = 0, nil, nil, nil, nil
		if len(it.Options) > 0 {
			it.Was, it.WasAsked, it.Earlier = old.Was, old.WasAsked, old.Earlier
		}
		if len(old.Options) > 0 && len(it.Options) > 0 && it.Text != old.Text {
			it.Was = append(slices.Clone(old.Was), old.Text)
			times := make([]int64, len(old.Was), len(old.Was)+1)
			copy(times, old.WasAsked)
			times = append(times, cmp.Or(old.Asked, old.Added))
			first := max(0, len(it.Was)-maxWas)
			it.Was, it.WasAsked = it.Was[first:], times[first:]
			it.Asked = now.Unix()
		}
		if ask && it.Text == old.Text {
			// The user may have seen the question already: a late pick of an option kept still answers it
			it.Asked = cmp.Or(old.Asked, old.Added)
			for _, o := range append(old.Dropped, old.Options...) {
				if !slices.ContainsFunc(it.Options, sameChoice(o)) && !slices.ContainsFunc(it.Dropped, sameChoice(o)) {
					it.Dropped = append(it.Dropped, o)
				}
			}
		}
		if old.HandOn != nil || it.HandOn != nil {
			switch {
			case it.HandOn == nil:
				it.HandOn = old.HandOn
			case old.HandOn == nil:
				if strings.TrimSpace(it.HandOn.TargetBoss) == "" || it.HandOn.Brief == "" {
					return errors.New("hand-on requires non-empty target boss and brief")
				}
				sum := sha256.Sum256([]byte(it.HandOn.Brief))
				it.HandOn.BriefSHA256 = hex.EncodeToString(sum[:])
				if it.HandOn.Revision <= 0 {
					it.HandOn.Revision = 1
				}
				it.Asked = now.Unix()
			default:
				it.HandOn.TargetBoss = cmp.Or(strings.TrimSpace(it.HandOn.TargetBoss), old.HandOn.TargetBoss)
				it.HandOn.Brief = cmp.Or(it.HandOn.Brief, old.HandOn.Brief)
				if strings.TrimSpace(it.HandOn.TargetBoss) == "" || it.HandOn.Brief == "" {
					return errors.New("hand-on requires non-empty target boss and brief")
				}
				sum := sha256.Sum256([]byte(it.HandOn.Brief))
				it.HandOn.BriefSHA256 = hex.EncodeToString(sum[:])
				if it.HandOn.TargetBoss == old.HandOn.TargetBoss && it.HandOn.BriefSHA256 == old.HandOn.BriefSHA256 {
					it.HandOn.Revision = cmp.Or(old.HandOn.Revision, 1)
				} else {
					it.HandOn.Revision = cmp.Or(old.HandOn.Revision, 1) + 1
					it.HandOn.ApprovalID = ""
					it.Asked = now.Unix()
				}
			}
		}
		it.NoDetails = ownBare(it)
		if err := s.checkDetails(it); err != nil {
			return err
		}
		it.OpenBot = old.OpenBot
		it.UID = old.UID
		it.Origin = old.Origin.clone()
		f.Items[i] = it
		*renamed = !sameBar(it.Text, old.Text)
		same := !*renamed && it.Link == old.Link && it.On == old.On && sameSession(it.Session, old.Session)
		return s.keepTold(old, it, !same)
	})
}

// clearStaleBotStart clears an untaken bot start marker when an in-place edit changes the card's content hash.
func clearStaleBotStart(items []Item, i int, prevHash string) {
	p := &items[i]
	if p.Started != nil && p.Started.Via == ViaBot && p.Doing == nil && ContentHash(resolveItemPartOf(items, *p)) != prevHash {
		p.Started = nil
	}
}

// SetContext gives open item id, while it reads text, context, its times kept: it is the same question still.
func (s Store) SetContext(id int, text string, context []string, now time.Time) error {
	if err := CheckContext(context); err != nil {
		return err
	}
	return s.update(now, func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 && it.Text == text })
		if i < 0 {
			return fmt.Errorf("no open item %d reading %q", id, text)
		}
		prevHash := ContentHash(resolveItemPartOf(f.Items, f.Items[i]))
		f.Items[i].Context = context
		clearStaleBotStart(f.Items, i, prevHash)
		return nil
	})
}

// Done ticks the open items ids, by its boss unless ByUser, with s's result (WithResult) for one; an id that isn't one
// changes nothing and is an error, as is an ask without a result under NeedAskResult.
func (s Store) Done(ids []int, now time.Time) error {
	if s.result != "" && len(ids) != 1 {
		return errors.New("a result ticks one item")
	}
	return s.update(now, func(f *file) error {
		var asks []Item
		for _, id := range ids {
			i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
			if i < 0 {
				return fmt.Errorf("no open item %d", id)
			}
			if s.askResult && s.result == "" && len(f.Items[i].Options) > 0 {
				asks = append(asks, f.Items[i])
				continue
			}
			f.Items[i].tick(now.Unix(), cmp.Or(s.by, s.boss, Boss))
			f.Items[i].Result = s.result
			if f.Items[i].Origin != nil {
				f.note(s, f.Items[i], TallyBotDone, "", now)
			}
		}
		if len(asks) > 0 {
			return s.refuseBareAsks(f, asks)
		}
		if s.by != DoneByYou && s.journalHooks != nil && s.journalHooks.bossTick != nil {
			f.workTicks = ids
		}
		return nil
	})
}

// refuseBareAsks is NeedAskResult's refusal of asks, naming how to close one; the manager gets ErrBotAsk for an ask
// that goes to OpenBot, as neither way is its own there.
func (s Store) refuseBareAsks(f *file, asks []Item) error {
	bot := s.botOn(f)
	if bot && slices.ContainsFunc(asks, func(it Item) bool { return openAsk(it, s.boss) }) {
		if actor, err := s.caller(); err != nil {
			return err
		} else if actor == "manager" {
			return Refused{ErrBotAsk}
		}
	}
	names := make([]string, len(asks))
	for i, it := range asks {
		names[i] = fmt.Sprintf("#%d %q", it.ID, it.Text)
	}
	n, are, each := strconv.Itoa(asks[0].ID), "is an open question", ""
	if len(asks) > 1 {
		n, are, each = "<n>", "are open questions", " each on its own"
	}
	done, result, answer := "dev todo done", "<answer or why>", ""
	if s.listFlag != "" {
		done = "dev todo --boss " + s.listFlag + " done"
	}
	if s.boss != "" && s.listFlag != "" {
		// A result there reaches no boss: the answer goes by the relay
		result = "<why it is moot>"
	}
	if s.boss != "" && !bot {
		answer = fmt.Sprintf("; the manager records the user's answer with dev todo answer %s %s '<option|text>' --via manager --question '<its text>' --chat '<their words>'", s.boss, n)
	}
	return Refused{fmt.Errorf("nothing ticked: %s %s, close it%s with the user's answer or why it is moot: %s %s --result '%s'%s",
		strings.Join(names, ", "), are, each, done, n, result, answer)}
}

// DoneText ticks the user's own open item id, by the user, with s's result (WithResult), only while it still reads
// text, as item numbers restart once a list empties and a boss may rewrite its list under a board's row.
func (s Store) DoneText(id int, text string, now time.Time) error {
	return s.update(now, refusing(func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		switch {
		case i < 0:
			return fmt.Errorf("no open item %d", id)
		case f.Items[i].Text != text:
			return fmt.Errorf("item %d is %q now, not %q: look at the list again", id, f.Items[i].Text, text)
		case !Own(f.Items[i].On, f.Items[i].Session, s.boss):
			return fmt.Errorf("item %d is on %s, not the user's to tick", id, f.Items[i].On)
		case len(f.Items[i].Options) > 0:
			return fmt.Errorf("item %d is a question: answer it with dev todo answer", id)
		}
		f.Items[i].tick(now.Unix(), DoneByYou)
		f.Items[i].Result = s.result
		if f.Items[i].Origin != nil {
			f.note(s, f.Items[i], TallyBotDone, "", now)
		}
		return nil
	}))
}

// BotStartEligibility is the single eligibility check shared by `dev bot todo show` and `dev bot todo start`.
// Returns ("", nil) when sh is eligible to start at now under owner evidence o; otherwise returns a StartErr* code and error.
func BotStartEligibility(sh Shown, o Owner, now time.Time) (string, error) {
	id := sh.ID
	switch {
	case sh.Done:
		return StartErrDone, fmt.Errorf("item %d is already done", id)
	case sh.HandOn != nil:
		return StartErrIsHandOn, fmt.Errorf("item %d is a hand-on card: only the user approves it", id)
	case len(sh.Options) > 0 || sh.ClearOffer:
		return StartErrIsAsk, fmt.Errorf("item %d is a question or consent card: only the user answers it", id)
	case sh.WaitsOn != nil:
		return StartErrNotStartable, fmt.Errorf("item %d waits on open question #%d", id, sh.WaitsOn.ID)
	case !o.Closed && o.Unread:
		return StartErrNotStartable, fmt.Errorf("item %d: sessions not read", id)
	case o.Closed && sh.Session != nil:
		if o.Unread {
			return StartErrNotStartable, fmt.Errorf("item %d: sessions not read", id)
		}
		for _, s := range o.Live {
			if (sh.Session.ID != "" && (s.ID == sh.Session.ID || s.Name == sh.Session.ID)) || (sh.Session.Name != "" && s.Name == sh.Session.Name) {
				return StartErrNotStartable, fmt.Errorf("item %d is on live worker %s", id, cmp.Or(s.Name, sh.Session.Name))
			}
		}
	}
	base := sh
	base.Started = nil
	base.StartLate = false
	basePlace := o.place(base)
	if basePlace.Column != sidebar.ColumnTodo {
		return StartErrNotStartable, fmt.Errorf("item %d is %s, not To do: only a To do card starts", id, basePlace.where())
	}
	if sh.Started != nil && now.Sub(time.Unix(sh.Started.At, 0)) < StartLate {
		return StartErrAlreadyStarted, fmt.Errorf("item %d: already sent to %s %s ago", id, sh.Started.To, wait.Span(now.Sub(time.Unix(sh.Started.At, 0))))
	}
	return "", nil
}

// VerifyBotStartCard checks under the list lock that open item id still matches the original bot-started card identity,
// content hash, Added timestamp, and RequestID.
func (s Store) VerifyBotStartCard(id int, uid, gen, contentHash string, cardAdded int64, requestID string, now time.Time) (bool, error) {
	var ok bool
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		f.prune(now, s.boss)
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		if i < 0 {
			return nil
		}
		it := f.Items[i]
		if it.Started == nil || it.Started.Via != ViaBot || it.Started.RequestID != requestID {
			return nil
		}
		if uid != "" {
			if it.UID != uid {
				return nil
			}
		} else if gen != "" {
			if it.Gen != gen {
				return nil
			}
		}
		if cardAdded != 0 && it.Added != cardAdded {
			return nil
		}
		if contentHash != "" && ContentHash(resolveItemPartOf(f.Items, it)) != contentHash {
			return nil
		}
		ok = true
		return nil
	})
	return ok, err
}

func (s Store) shownFromFile(f file, it Item, facts map[string]fact, now time.Time) Shown {
	resolved := resolveItemPartOf(f.Items, it)
	sh := Shown{
		UID: resolved.UID, Gen: resolved.Gen, ID: resolved.ID, Text: resolved.Text,
		On: resolved.On, Session: resolved.Session, Link: resolved.Link, Done: resolved.Done != 0,
		Until: resolved.Until, Options: resolved.Options, Context: resolved.Context,
		Details: resolved.Details, Result: resolved.Result, DoneBy: resolved.DoneBy,
		Answer: resolved.Answer, ViaChannel: resolved.ViaChannel, Added: resolved.Added,
		Created: resolved.Created, DoneAt: resolved.Done, DoneOn: resolved.DoneOn,
		Ends: resolved.Ends, Started: resolved.Started, Quiet: resolved.Quiet,
		NoDetails: resolved.NoDetails, Doing: resolved.Doing, Progress: resolved.Doing.Progress(),
		PartOf: resolved.PartOf, Key: resolved.Key, From: resolved.From, FromKey: resolved.FromKey,
		UpdatedFrom: resolved.UpdatedFrom, UpdatedFromKey: resolved.UpdatedFromKey,
		UpdatedAt: resolved.UpdatedAt, For: resolved.For, Obvious: resolved.Obvious, Action: resolved.Action,
		Decided: resolved.Decided, HandOn: resolved.HandOn, ClearOffer: resolved.ClearOffer,
		Type: resolved.Type, Origin: resolved.Origin.clone(), ClosedBy: resolved.ClosedBy.clone(),
		Priority: resolved.Priority, StartAt: resolved.StartAt, Due: resolved.Due,
	}
	if a := f.askFor(resolved.ID); resolved.Done == 0 && len(resolved.Options) == 0 && a != nil {
		sh.WaitsOn = &WaitsOn{ID: a.ID, Text: a.Text, Options: a.Options, HandOn: a.HandOn}
	}
	if !sh.Done {
		boss := cmp.Or(s.boss, f.Boss)
		sh.Overdue = resolved.overdue(boss, now)
		sh.Check = check(resolved, facts[resolved.key()], boss, now)
		sh.PRState = prState(resolved, facts[resolved.key()])
		sh.StartLate = resolved.Started != nil && now.Sub(time.Unix(resolved.Started.At, 0)) >= StartLate
	}
	return sh
}

// Start marks open item sh.ID started, its note going to to, only while it is as sh was read (text, Added, on, session,
// doing), and no start under StartLate old waits. sh is the item as read and placed (SetStatus): only a To do card
// starts, not an ask. A late start is sent again, wherever it sits. A start ends doing. prev is the item before it.
func (s Store) Start(sh Shown, text, to string, now time.Time) (it, prev Item, err error) {
	return s.StartWith(sh, StartCheck{Text: text}, to, now)
}

// StartWith is Start with configurable preconditions (text for user starts, or ContentHash + bot provenance for bot starts),
// checked atomically under the list file lock.
func (s Store) StartWith(sh Shown, chk StartCheck, to string, now time.Time) (it, prev Item, err error) {
	id := sh.ID
	nowFn := chk.Now
	if nowFn == nil {
		nowFn = func() (time.Time, error) { return now, nil }
	}
	err = s.updateAt(nowFn, func(f *file, commitNow time.Time) error {
		if chk.Bot != nil {
			if chk.ExpectedDay != "" && commitNow.Format("2006-01-02") != chk.ExpectedDay {
				return ErrDayRolledOver
			}
			if chk.Revalidate != nil {
				if err := chk.Revalidate(commitNow); err != nil {
					return err
				}
			}
		}
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		if i < 0 {
			if chk.Bot != nil {
				if slices.ContainsFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done != 0 }) {
					return StartRefusal{Code: StartErrDone, Err: fmt.Errorf("item %d is already done", id)}
				}
				if done, derr := s.loadDone(false, s.strictBoss); derr != nil {
					return derr
				} else if slices.ContainsFunc(done, func(d Item) bool { return d.ID == id }) {
					return StartRefusal{Code: StartErrDone, Err: fmt.Errorf("item %d is already done", id)}
				}
				return StartRefusal{Code: StartErrNotFound, Err: fmt.Errorf("no open item %d", id)}
			}
			return Refused{fmt.Errorf("no open item %d", id)}
		}
		p := &f.Items[i]
		if chk.Bot != nil {
			switch {
			case p.HandOn != nil:
				return StartRefusal{Code: StartErrIsHandOn, Err: fmt.Errorf("item %d is a hand-on card: only the user approves it", id)}
			case len(p.Options) > 0 || p.ClearOffer:
				return StartRefusal{Code: StartErrIsAsk, Err: fmt.Errorf("item %d is a question or consent card: only the user answers it", id)}
			case chk.ContentHash == "" || ContentHash(resolveItemPartOf(f.Items, *p)) != chk.ContentHash:
				return StartRefusal{Code: StartErrContentChanged, Err: fmt.Errorf("item %d content changed since it was read: run dev bot todo show again", id)}
			case p.Added != sh.Added || p.On != sh.On || !sameSession(p.Session, sh.Session):
				return StartRefusal{Code: StartErrContentChanged, Err: fmt.Errorf("item %d changed while it was read: run dev bot todo show again", id)}
			}
			facts, ferr := s.readChecks()
			if ferr != nil {
				return ferr
			}
			freshSh := s.shownFromFile(*f, *p, facts, commitNow)
			if chk.EvalOwner != nil {
				o, oerr := chk.EvalOwner(commitNow)
				if oerr != nil {
					return oerr
				}
				freshSh.Status, freshSh.StatusOn = o.Status(freshSh)
				freshSh.Placement = o.place(freshSh)
				if code, eerr := BotStartEligibility(freshSh, o, commitNow); eerr != nil {
					return StartRefusal{Code: code, Err: eerr}
				}
			} else {
				switch {
				case freshSh.WaitsOn != nil:
					return StartRefusal{Code: StartErrNotStartable, Err: fmt.Errorf("item %d waits on open question #%d", id, freshSh.WaitsOn.ID)}
				case freshSh.Check != nil && freshSh.Check.Event():
					return StartRefusal{Code: StartErrNotStartable, Err: fmt.Errorf("item %d moved to Review: only a To do card starts", id)}
				case p.Started != nil && commitNow.Sub(time.Unix(p.Started.At, 0)) < StartLate:
					return StartRefusal{Code: StartErrAlreadyStarted, Err: fmt.Errorf("item %d: already sent to %s %s ago", id, p.Started.To, wait.Span(commitNow.Sub(time.Unix(p.Started.At, 0))))}
				case (p.Doing != nil) != (sh.Doing != nil):
					return StartRefusal{Code: StartErrNotStartable, Err: fmt.Errorf("item %d is now in progress: look at the list again", id)}
				case p.Started == nil && sh.Column != sidebar.ColumnTodo:
					return StartRefusal{Code: StartErrNotStartable, Err: fmt.Errorf("item %d is %s, not To do: only a To do card starts", id, sh.where())}
				}
			}
		} else {
			switch {
			case p.Text != chk.Text:
				return Refused{fmt.Errorf("item %d is %q now, not %q: look at the list again", id, p.Text, chk.Text)}
			case p.Started != nil && commitNow.Sub(time.Unix(p.Started.At, 0)) < StartLate:
				return Refused{fmt.Errorf("item %d: already sent to %s %s ago", id, p.Started.To, wait.Span(commitNow.Sub(time.Unix(p.Started.At, 0))))}
			case p.Added != sh.Added || p.On != sh.On || !sameSession(p.Session, sh.Session) || (p.Doing != nil) != (sh.Doing != nil):
				return Refused{fmt.Errorf("item %d changed while it was read: look at the list again", id)}
			case len(p.Options) > 0:
				return Refused{fmt.Errorf("item %d is a question: answer it with dev todo answer", id)}
			case p.Started == nil && sh.Column != sidebar.ColumnTodo:
				return Refused{fmt.Errorf("item %d is %s, not To do: only a To do card starts", id, sh.where())}
			}
		}
		// Handed to a session: whoever was on it no longer is
		prev = *p
		if chk.Bot != nil && p.UID == "" && p.Gen == "" && chk.AssignGen != "" {
			p.Gen = chk.AssignGen
		}
		st := &Started{At: commitNow.Unix(), To: to}
		if chk.Bot != nil {
			st.By = chk.Bot.By
			st.Via = ViaBot
			st.Quote = TruncateRunes(chk.Bot.Quote, MaxStartedQuoteRunes)
			st.RequestID = chk.Bot.RequestID
			st.ContentHash = chk.ContentHash
			st.CardAdded = p.Added
		}
		p.Started, p.Doing = st, nil
		it = *p
		return nil
	})
	return it, prev, err
}

// Unstart puts back prev's start and doing in place of open item id's start made at at, when its note couldn't be
// sent; doing only while it has none now.
func (s Store) Unstart(id int, at int64, prev Item, now time.Time) error {
	return s.UnstartWith(id, at, "", "", prev, now)
}

// UnstartWith is Unstart, also requiring Started.RequestID == requestID (when non-empty) and refusing to unstart
// when to is non-empty and Started.To already moved to another receiver (e.g. via askStarts handoff).
func (s Store) UnstartWith(id int, at int64, to, requestID string, prev Item, now time.Time) error {
	return s.update(now, func(f *file) error {
		if i := slices.IndexFunc(f.Items, func(it Item) bool {
			return it.ID == id && it.Done == 0 && it.Started != nil && it.Started.At == at &&
				(requestID == "" || it.Started.RequestID == requestID)
		}); i >= 0 {
			p := &f.Items[i]
			if to != "" && p.Started.To != to {
				return fmt.Errorf("item %d was handed from %s to %s during delivery: refusing to unstart", id, to, p.Started.To)
			}
			p.Started = prev.Started
			if p.Doing == nil {
				p.Doing = prev.Doing
			}
		}
		return nil
	})
}

// ErrStartTaken refuses TakeBackStart once the start was taken up.
var ErrStartTaken = errors.New("already taken up")

// TakeBackStart ends the start the user made at at of their own open item id, only while it still reads text and nobody
// took it up: the start it had, nil when the item is the user's again already.
func (s Store) TakeBackStart(id int, text string, at int64, now time.Time) (was *Started, err error) {
	err = s.update(now, refusing(func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		if i < 0 {
			return fmt.Errorf("no open item %d", id)
		}
		p := &f.Items[i]
		switch {
		case !Own(p.On, p.Session, s.boss):
			return fmt.Errorf("item %d: %w", id, ErrStartTaken)
		case p.Text != text:
			return fmt.Errorf("item %d is %q now, not %q: look at the list again", id, p.Text, text)
		case p.Started == nil:
			return nil
		case p.Started.At != at:
			return fmt.Errorf("item %d was started again since: look at the list again", id)
		}
		was, p.Started = p.Started, nil
		return nil
	}))
	return was, err
}

// StartStands reports open item id still started at at. It takes no lock: a note's inbox is locked around it, and the
// list's lock goes before an inbox's.
func (s Store) StartStands(id int, at int64, now time.Time) (bool, error) {
	l, err := s.Read(now)
	return err == nil && slices.ContainsFunc(l.Items, func(it Shown) bool {
		return it.ID == id && !it.Done && it.Started != nil && it.Started.At == at
	}), err
}

// StartedNow reports open item id started, by whichever start. Like StartStands it takes no lock.
func (s Store) StartedNow(id int, now time.Time) (bool, error) {
	l, err := s.Read(now)
	return err == nil && slices.ContainsFunc(l.Items, func(it Shown) bool {
		return it.ID == id && !it.Done && it.Started != nil
	}), err
}

// Handed moves open item id's start made at at from session from to session to, keeping its time; moved reports it did.
func (s Store) Handed(id int, at int64, from, to string, now time.Time) (moved bool, err error) {
	err = s.update(now, func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool {
			return it.ID == id && it.Done == 0 && it.Started != nil && it.Started.At == at && it.Started.To == from
		})
		if moved = i >= 0; moved {
			f.Items[i].Started.To = to
		}
		return nil
	})
	return moved, err
}

// MaxOptions is the most options an ask has: a board answers one with a key, 1 to 9.
const MaxOptions = 9

// detailSep splits an option's label from its detail: "label | detail".
const detailSep = " | "

// The longest ask question and option label, in characters: one board row, and a few words a row of options fits.
// MaxContext is the most context lines an ask is given: two findings and a file's path.
const (
	MaxQuestion = 100
	MaxLabel    = 30
	MaxContext  = 3
)

// Choice is an option in parts: its label, the detail after " | ", and whether the asker recommends it.
type Choice struct {
	Label       string `json:"label"`
	Detail      string `json:"detail,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

// Split is option o in parts; its " (Recommended)" may end the label or the detail.
func Split(o string) Choice {
	label, detail, rec := sidebar.SplitOption(o)
	return Choice{Label: label, Detail: detail, Recommended: rec}
}

// String is the option as stored: "label | detail (Recommended)", the mark last where boards look for it.
func (c Choice) String() string {
	o := c.Label
	if c.Detail != "" {
		o += detailSep + c.Detail
	}
	if c.Recommended {
		o += " (Recommended)"
	}
	return o
}

// Label is option o as boards show it: without its " (Recommended)", its detail kept; rec reports it had one.
func Label(o string) (label string, rec bool) {
	c := Split(o)
	rec, c.Recommended = c.Recommended, false
	return c.String(), rec
}

// Detail is what follows option o's label after " | ", "" for none.
func Detail(o string) string { return Split(o).Detail }

// checkQuestion refuses an ask's question over MaxQuestion characters.
func checkQuestion(q string) error {
	if n := utf8.RuneCountInString(q); n > MaxQuestion {
		return fmt.Errorf("question is %d characters, at most %d: put the findings in --context lines or a file", n, MaxQuestion)
	}
	return nil
}

// CheckContext refuses an ask's context of more than MaxContext lines.
func CheckContext(lines []string) error {
	if n := len(lines); n > MaxContext {
		return fmt.Errorf("%d --context lines, at most %d (two findings and a file's path): put the rest in --details or that file", n, MaxContext)
	}
	return nil
}

// checkLabels refuses an option whose label (Split) is over MaxLabel characters.
func checkLabels(options []string) error {
	for i, o := range options {
		l := Split(o).Label
		if n := utf8.RuneCountInString(l); n > MaxLabel {
			return fmt.Errorf("option %d's label %q is %d characters, at most %d (its detail and \" (Recommended)\" aside): put the rest after ' | '", i+1, l, n, MaxLabel)
		}
	}
	return nil
}

// Pick is the answer arg gives: the option whose label (Split) it names, else option n of 1-len(options), else arg.
func Pick(options []string, arg string) (string, error) {
	arg = Clean(arg)
	if arg == "" {
		return "", errors.New("empty answer")
	}
	// A board sends the option as stored; a detail not the option's own ("Merge | after CI") is the user's words
	want := Split(arg)
	for _, o := range options {
		if c := Split(o); strings.EqualFold(c.Label, want.Label) && (want.Detail == "" || strings.EqualFold(c.Detail, want.Detail)) {
			return answerOf(options, o), nil
		}
	}
	if n, err := strconv.Atoi(arg); err == nil && len(options) > 0 {
		if n < 1 || n > len(options) {
			return "", fmt.Errorf("option %d: it has %d (1-%d)", n, len(options), len(options))
		}
		return answerOf(options, options[n-1]), nil
	}
	return arg, nil
}

// answerOf is option o's label, or o without " (Recommended)" when an older ask's options share that label.
func answerOf(options []string, o string) string {
	label := Split(o).Label
	n := 0
	for _, x := range options {
		if strings.EqualFold(Split(x).Label, label) {
			n++
		}
	}
	if n > 1 {
		label, _ = Label(o)
	}
	return label
}

// Where the user answered an ask (Item.Via), when not in a shell, the sidebar or a board.
const (
	ViaPage        = "page"
	ViaManager     = "manager"
	ViaBot         = "bot" // through OpenBot (RelayBot)
	ViaOpenBotChat = "openbot_chat"
	ViaAuto        = "auto" // Auto Mode bot decision
)

// ChatUnverifiedLabelPL is the provenance mark attached to every batch rating recorded via OpenBot chat.
const ChatUnverifiedLabelPL = "z czatu, niepotwierdzone przez dev"

// Answered is the refusal of an answer to an ask the user answered already, Same when the refused answer is that one.
type Answered struct {
	Item Item
	Same bool
	arg  string
}

func (a Answered) Error() string {
	where := "in the sidebar, a board or a shell"
	switch a.Item.Via {
	case ViaPage:
		where = "on the web page"
	case ViaManager:
		where = "via manager"
		if a.Item.ViaChannel != "" {
			where += " (" + a.Item.ViaChannel + ")"
		}
	case ViaBot:
		where = "via OpenBot"
	case ViaAuto:
		where = "via Auto Mode"
	}
	msg := fmt.Sprintf("item %d is answered already: the user answered %q %s", a.Item.ID, a.Item.Answer, where)
	if d := a.Item.Decided; d != nil {
		msg = fmt.Sprintf("item %d is answered already: decided for the user by the %s, %q (the user overrules it with dev todo overrule)", a.Item.ID, d.By, a.Item.Answer)
	}
	if !a.Same && a.arg != "" {
		msg += fmt.Sprintf(", not %q", a.arg)
	}
	return msg
}

// Answer ticks the user's own open ask id with what arg answers it (Pick), and returns the item as answered. An item
// that isn't an ask, is on someone else or isn't open is an error; so is one whose text isn't question ("" skips the check),
// as item numbers restart once a list empties. A before other than 0 also refuses an item not asked (Asked, else
// Added) before it (unix seconds).
// One answered already is an Answered error: still on the list, or with question, among its finished items.
func (s Store) Answer(id int, question, arg string, before int64, now time.Time) (Item, error) {
	return s.AnswerPick(id, question, arg, "", "", before, now)
}

// HandOnExpect pins an answer to the exact revision and brief SHA-256 the user inspected, and to the options shown
// with it (nil: not checked, as from the page).
type HandOnExpect struct {
	Revision    int
	BriefSHA256 string
	Options     []string
}

// Hand-on approval errors returned under AnswerPickChecked's lock.
var (
	ErrHandOnScope    = errors.New("a hand-on card is answered where its whole brief shows: the manager page (a device with the manager right), its popup (dev todo show) or dev todo answer in a shell (--hand-on-rev and --hand-on-sha only together)")
	ErrHandOnRelay    = errors.New("a hand-on card isn't relayed: leave it open, the user answers it where its whole brief shows (the manager page, its popup, or dev todo answer in a shell) and the answer comes to its boss's inbox")
	ErrHandOnSnapshot = errors.New("hand-on brief changed since shown; refresh and review before approving")
	ErrHandOnOptions  = errors.New("the hand-on card's options changed since shown: look at it again")
)

// AnswerPick is Answer refusing an answer other than picked, the user's pick for it, when given; via is where (Item.Via).
func (s Store) AnswerPick(id int, question, arg, picked, via string, before int64, now time.Time) (Item, error) {
	return s.AnswerPickChecked(id, question, arg, picked, via, before, nil, now)
}

// AnswerPickChecked is AnswerPick verifying optional HandOnExpect under the store lock.
func (s Store) AnswerPickChecked(id int, question, arg, picked, via string, before int64, expect *HandOnExpect, now time.Time) (Item, error) {
	return s.AnswerPickWithApproval(id, question, arg, picked, via, before, expect, now, nil)
}

// AnswerPickWithApproval issues the hand-on approval while the list is locked. The issuer returns an empty id for other picks.
func (s Store) AnswerPickWithApproval(id int, question, arg, picked, via string, before int64, expect *HandOnExpect, now time.Time, issue func(Item) (string, error)) (Item, error) {
	var it Item
	var storageErr error
	var rewritten *Rewritten
	err := s.update(now, refusing(func(f *file) error {
		if via == ViaManager {
			if err := s.keepManagerOut(f); err != nil {
				return err
			}
		}
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && (it.Done == 0 || it.Answer != "") })
		if i < 0 {
			was, err := s.answeredItem(f, id, question, now)
			switch {
			case err != nil:
				storageErr = err
				return err
			case was == nil:
				return fmt.Errorf("no open item %d", id)
			}
			return answeredAlready(*was, cmp.Or(picked, arg), before)
		}
		p := &f.Items[i]
		switch {
		case question != "" && p.Text != question:
			// Its number may have been given to a new item since
			was, err := s.answeredItem(f, id, question, now)
			switch {
			case err != nil:
				storageErr = err
				return err
			case was != nil && (before == 0 || before <= was.Done):
				return answeredAlready(*was, cmp.Or(picked, arg), before)
			case picked != "" && p.sawEarlier(question, before) && p.Done == 0 && len(p.Options) > 0 && Own(p.On, p.Session, s.boss):
				rewritten = &Rewritten{ID: id, Asked: question, Now: p.Text, Pick: picked}
				p.Earlier = &Earlier{Question: question, Pick: picked, At: now.Unix()}
				return nil
			case was != nil:
				return answeredAlready(*was, cmp.Or(picked, arg), before)
			}
			return fmt.Errorf("item %d is %q now, not %q: look at the list again", id, p.Text, question)
		case p.Done != 0:
			return answeredAlready(*p, cmp.Or(picked, arg), before)
		case !Own(p.On, p.Session, s.boss):
			return fmt.Errorf("item %d is on %s, not the user's to answer", id, p.On)
		case len(p.Options) == 0:
			return fmt.Errorf("item %d is no question (dev todo ask): tick it with dev todo done", id)
		case before != 0 && p.Added == 0:
			return fmt.Errorf("item %d has no time added (an older dev's): the user answers it", id)
		case before != 0 && cmp.Or(p.Asked, p.Added) >= before:
			return fmt.Errorf("item %d is newer than the user's latest prompt: the user hasn't seen it", id)
		case p.HandOn != nil && via == ViaManager:
			return ErrHandOnRelay
		case p.HandOn != nil && (expect == nil || expect.Revision <= 0 || expect.BriefSHA256 == ""):
			return ErrHandOnScope
		case p.HandOn == nil && expect != nil && len(expect.Options) > 0:
			return ErrHandOnSnapshot
		case p.HandOn != nil && expect != nil && (expect.Revision != cmp.Or(p.HandOn.Revision, 1) || expect.BriefSHA256 != p.HandOn.BriefSHA256):
			return ErrHandOnSnapshot
		case p.HandOn != nil && expect.Options != nil && !slices.Equal(expect.Options, p.Options):
			return ErrHandOnOptions
		}
		for _, a := range []string{arg, picked} {
			if err := p.droppedPick(a); err != nil {
				return err
			}
		}
		answer, err := Pick(p.Options, arg)
		if err != nil {
			return err
		}
		if picked != "" {
			want, err := Pick(p.Options, picked)
			if err != nil {
				return fmt.Errorf("the user's pick %q: %w", picked, err)
			}
			if want != answer {
				return fmt.Errorf("the user picked %q, not %q", picked, answer)
			}
		}
		p.tick(now.Unix(), DoneByYou)
		p.Answer, p.Via, p.Earlier = answer, via, nil
		if p.HandOn != nil && issue != nil && !s.trial {
			approvalID, err := issue(*p)
			if err != nil {
				storageErr = err
				return err
			}
			p.HandOn.ApprovalID = approvalID
		}
		if via == ViaManager {
			p.Relayer = s.relayer()
			f.answerQuote = picked
		}
		f.note(s, *p, TallyAnswered, "", now)
		if p.Origin != nil {
			f.note(s, *p, TallyBotDone, "", now)
		}
		it = *p
		return nil
	}))
	if storageErr != nil {
		return it, storageErr
	}
	if err == nil && rewritten != nil {
		return it, Refused{*rewritten}
	}
	return it, err
}

// ChatAnswer holds the verified chat-message constraints checked atomically under the list lock by Store.AnswerChat.
type ChatAnswer struct {
	Question    string          // required exact item text
	Answer      string          // resolved answer (option label or verbatim custom text)
	Quote       string          // user's minimal verified quote for journal/history
	Channel     string          // provenance channel: "typed", "page", or "suggestion"
	MsgUUID     string          // transcript UUID persisted in Item.ChatDelivery for idempotent recovery
	PageMsgID   string          // optional /manager page client_msg_id persisted in Item.ChatDelivery
	Before      int64           // earliest verified submission timestamp (unix seconds); item must be strictly older (Added < Before && Asked < Before)
	ExpectAdded int64           // snapshot of Item.Added read when options were matched (detects concurrent edits)
	ExpectOpts  []string        // snapshot of Item.Options read when options were matched
	HandOn      func(Item) bool // rejects hand-on cards even without Item.HandOn
	Ready       func() error    // optional commit-boundary check run under the list lock right before ticking
	AfterCommit func() error    // optional post-write check run under the list lock right after writing (reverts on error)
}

// ChatEligibleType reports whether an ask's --type affirmatively permits closing from manager chat.
// Untyped asks (""), "other", and protected types ("money", "access_secrets", "irreversible", "permission") stay on their card.
func ChatEligibleType(kind string) bool {
	switch kind {
	case "local_check", "work_order", "people", "new_scope", "taste":
		return true
	}
	return false
}

// OpenItem reads open item id from s as stored (with Added, Asked, Type, Options, HandOn, ClearOffer), ok=false when absent or done.
func (s Store) OpenItem(id int, now time.Time) (Item, bool, error) {
	var found Item
	var ok bool
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		f.prune(now, s.boss)
		for _, it := range f.Items {
			if it.ID == id && it.Done == 0 {
				found, ok = it, true
				return nil
			}
		}
		return nil
	})
	return found, ok, err
}

// AnsweredItem reads a ticked/finished answered item matching id and question, ok=false when none.
func (s Store) AnsweredItem(id int, question string, now time.Time) (Item, bool, error) {
	var found Item
	var ok bool
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		f.prune(now, s.boss)
		for _, it := range f.Items {
			if it.ID == id && it.Done != 0 && it.Answer != "" && (question == "" || it.Text == question) {
				found, ok = it, true
				return nil
			}
		}
		if was, err := s.answeredItem(&f, id, question, now); err != nil {
			return err
		} else if was != nil {
			found, ok = *was, true
		}
		return nil
	})
	return found, ok, err
}

// AnswerChat atomically ticks open ask id from a provenance-verified manager chat message, enforcing age, immutability,
// OpenBot exclusion, hand-on/clear-offer/permission/type exclusions, and recording ViaChannel on the card and tally log.
func (s Store) AnswerChat(id int, in ChatAnswer, now time.Time) (Item, error) {
	var it Item
	err := s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		f.prune(now, s.boss)
		origFile := f
		origFile.Items = slices.Clone(f.Items)
		if err := s.keepManagerOut(&f); err != nil {
			return Refused{err}
		}
		if in.Question == "" {
			return Refused{errors.New("--chat needs --question with the item's text")}
		}
		if in.Before <= 0 {
			return Refused{errors.New("--chat needs a verified message timestamp")}
		}
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && (it.Done == 0 || it.Answer != "") })
		if i < 0 {
			was, err := s.answeredItem(&f, id, in.Question, now)
			switch {
			case err != nil:
				return err
			case was == nil:
				return Refused{fmt.Errorf("no open item %d", id)}
			}
			return Refused{answeredAlready(*was, in.Answer, in.Before)}
		}
		p := &f.Items[i]
		switch {
		case p.Text != in.Question:
			was, err := s.answeredItem(&f, id, in.Question, now)
			switch {
			case err != nil:
				return err
			case was != nil:
				return Refused{answeredAlready(*was, in.Answer, in.Before)}
			}
			return Refused{fmt.Errorf("item %d changed since it was opened: it reads %q now, not %q: the card stays open", id, p.Text, in.Question)}
		case p.Done != 0:
			return Refused{answeredAlready(*p, in.Answer, in.Before)}
		case !Own(p.On, p.Session, s.boss):
			return Refused{fmt.Errorf("item %d is on %s, not the user's to answer", id, p.On)}
		case len(p.Options) == 0:
			return Refused{fmt.Errorf("item %d is no question (dev todo ask): tick it with dev todo done", id)}
		case p.Added == 0:
			return Refused{fmt.Errorf("item %d has no time added (an older dev's): the user answers it", id)}
		case p.Added >= in.Before || (p.Asked != 0 && p.Asked >= in.Before):
			return Refused{fmt.Errorf("item %d was opened or edited at or after the user's message: the card stays open", id)}
		case in.ExpectAdded != 0 && p.Added != in.ExpectAdded:
			return Refused{fmt.Errorf("item %d changed since it was read: the card stays open", id)}
		case in.ExpectOpts != nil && !slices.Equal(p.Options, in.ExpectOpts):
			return Refused{fmt.Errorf("item %d's options changed since it was read: the card stays open", id)}
		case p.HandOn != nil || (in.HandOn != nil && in.HandOn(*p)):
			return Refused{ErrHandOnRelay}
		case p.ClearOffer:
			return Refused{fmt.Errorf("item %d offers to clear the manager: the user answers it on the board", id)}
		case p.Type == "":
			return Refused{fmt.Errorf("item %d has no decision --type (unclassified cards stay on their card): the card stays open", id)}
		case !ChatEligibleType(p.Type):
			return Refused{fmt.Errorf("item %d (%s) cannot be closed from chat: the card stays open", id, p.Type)}
		case strings.HasPrefix(strings.ToLower(strings.TrimSpace(p.Text)), "permission:"):
			return Refused{fmt.Errorf("item %d is a permission prompt: the card stays open", id)}
		}
		if err := p.droppedPick(in.Answer); err != nil {
			return Refused{err}
		}
		answer, err := Pick(p.Options, in.Answer)
		if err != nil {
			return Refused{err}
		}
		if in.Ready != nil {
			if err := in.Ready(); err != nil {
				return Refused{err}
			}
		}
		p.tick(now.Unix(), DoneByYou)
		p.Answer, p.Via, p.ViaChannel, p.Earlier = answer, ViaManager, in.Channel, nil
		p.Relayer = s.relayer()
		if in.MsgUUID != "" {
			p.ChatDelivery = &ChatDelivery{
				MsgUUID:   in.MsgUUID,
				Quote:     in.Quote,
				Channel:   in.Channel,
				PageMsgID: in.PageMsgID,
				Delivered: false,
			}
		}
		f.answerQuote = in.Quote
		var deferredEvents []Event
		if in.AfterCommit != nil {
			var evFile file
			evFile.note(s, *p, TallyAnswered, "", now)
			if p.Origin != nil {
				evFile.note(s, *p, TallyBotDone, "", now)
			}
			deferredEvents = evFile.events
		} else {
			f.note(s, *p, TallyAnswered, "", now)
			if p.Origin != nil {
				f.note(s, *p, TallyBotDone, "", now)
			}
		}
		it = *p
		if s.trial {
			return nil
		}
		f.Updated = now.Unix()
		f.journalTime = now
		if err := s.write(f); err != nil {
			return err
		}
		if in.AfterCommit != nil {
			if aerr := in.AfterCommit(); aerr != nil {
				// Revert while still holding the exclusive list lock so no reader observes the card closed
				// and zero TallyAnswered event was ever written to the tally log.
				origFile.events = nil
				origFile.dropped = nil
				origFile.journalTime = now
				if rerr := s.write(origFile); rerr != nil {
					return errors.Join(aerr, fmt.Errorf("reverting card #%d after concurrent input: %w", id, rerr))
				}
				return Refused{aerr}
			}
			if len(deferredEvents) > 0 {
				if terr := appendEvents(deferredEvents); terr != nil {
					origFile.events = nil
					origFile.dropped = nil
					origFile.journalTime = now
					return errors.Join(fmt.Errorf("tally not written, the list is unchanged: %w", terr), s.write(origFile))
				}
			}
		}
		return nil
	})
	return it, err
}

// MarkChatDelivered marks a chat-closed item's persisted ChatDelivery record as delivered after the boss inbox accepts
// the idempotent answer note.
func (s Store) MarkChatDelivered(id int, question, msgUUID string, now time.Time) error {
	return s.update(now, func(f *file) error {
		for i := range f.Items {
			p := &f.Items[i]
			if p.ID == id && p.Done != 0 && (question == "" || p.Text == question) && p.ChatDelivery != nil && p.ChatDelivery.MsgUUID == msgUUID {
				p.ChatDelivery.Delivered = true
				return nil
			}
		}
		return nil
	})
}

// sawEarlier reports a pick made at before as one of an earlier question of it; one an older dev kept has no time and counts.
func (it Item) sawEarlier(question string, before int64) bool {
	for i, q := range it.Was {
		if q == question && (i >= len(it.WasAsked) || it.WasAsked[i] < before) {
			return true
		}
	}
	return false
}

// ClearEarlier clears the carried pick when the manager's marked revision was answered in its dialog.
func (s Store) ClearEarlier(sh Shown) error {
	return s.locked(func() error {
		f, err := s.read()
		if err != nil {
			return err
		}
		for i, it := range f.Items {
			if it.ID == sh.ID && it.Text == sh.Text && it.Added == sh.Added && it.Done == 0 && it.Earlier != nil {
				f.Items[i].Earlier = nil
				return s.write(f)
			}
		}
		return nil
	})
}

// sameChoice matches an option with o's label and detail.
func sameChoice(o string) func(string) bool {
	c := Split(o)
	return func(x string) bool {
		d := Split(x)
		return strings.EqualFold(c.Label, d.Label) && strings.EqualFold(c.Detail, d.Detail)
	}
}

// droppedPick refuses arg naming an option a replace dropped or changed (Dropped); a bare label names the kept one.
func (it Item) droppedPick(arg string) error {
	if arg == "" {
		return nil
	}
	want := Split(Clean(arg))
	names := func(o string) bool {
		c := Split(o)
		return strings.EqualFold(c.Label, want.Label) && (want.Detail == "" || strings.EqualFold(c.Detail, want.Detail))
	}
	if slices.ContainsFunc(it.Options, names) {
		return nil
	}
	if j := slices.IndexFunc(it.Dropped, names); j >= 0 {
		return fmt.Errorf("item %d's option %q was changed or removed since: look at the list again", it.ID, Split(it.Dropped[j]).Label)
	}
	return nil
}

// answeredItem is the newest finished item id reading question when it is an answered ask, nil for none, another or
// with no question (numbers restart); its caller holds the list's lock.
func (s Store) answeredItem(f *file, id int, question string, now time.Time) (*Item, error) {
	if question == "" {
		return nil, nil
	}
	kept, err := s.readDone(false)
	if err != nil {
		return nil, err
	}
	done := finished(append(kept, f.dropped...), now)
	if j := slices.IndexFunc(done, func(x Item) bool { return x.ID == id && x.Text == question }); j >= 0 && done[j].Answer != "" {
		return &done[j], nil
	}
	return nil, nil
}

// answeredAlready is the Answered refusal of arg for it, answered already: never the same answer for an item not added
// before before, when not 0, as for an open one.
func answeredAlready(it Item, arg string, before int64) error {
	a := Answered{Item: it, arg: arg}
	if answer, err := Pick(it.Options, arg); err == nil {
		asked := cmp.Or(it.Asked, it.Added)
		a.Same, a.arg = answer == it.Answer && (before == 0 || asked != 0 && asked < before), answer
	}
	return a
}

// Clear empties the list.
func (s Store) Clear(now time.Time) error {
	return s.update(now, func(f *file) error {
		f.endItems()
		f.resetItems(s, "clear", now)
		f.Items, f.Next, f.Ticked = nil, 1, nil
		return nil
	})
}

// overdueFrom is about when dev began to keep the user's dated items open: an older dev showed one due before it as
// ticked, maybe without writing that, so it stays ticked.
var overdueFrom = time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()

// dueOverdue reports an open item whose --due deadline has come (for any owner; never auto-ticks).
func (it Item) dueOverdue(now time.Time) bool {
	return it.Done == 0 && it.Due != 0 && now.Unix() >= it.Due
}

// untilOverdue reports an open item the user does, or an ask to the user, whose --until time has come.
func (it Item) untilOverdue(boss string, now time.Time) bool {
	return it.keepsOpen(boss) && now.Unix() >= it.Until
}

// overdue reports an open item past its --due (any owner) or past its --until (user's own or ask).
func (it Item) overdue(boss string, now time.Time) bool {
	return it.dueOverdue(now) || it.untilOverdue(boss, now)
}

// keptOpen is added to the Until of the user's open items in the list's file: an older dev ticks any item at its Until,
// and drops fields it doesn't know. So it keeps them open, dated some 3000 years on.
const keptOpen = 100_000_000_000

// keepsOpen reports an open item that is overdue at its Until, not ticked.
func (it Item) keepsOpen(boss string) bool {
	return it.Done == 0 && it.Until >= overdueFrom && Own(it.On, it.Session, boss)
}

// storeUntil is items as the list's file holds them (keptOpen), boss's list.
func storeUntil(items []Item, boss string) []Item {
	items = slices.Clone(items)
	for i, it := range items {
		if it.keepsOpen(boss) {
			items[i].Until += keptOpen
		}
	}
	return items
}

// loadUntil undoes storeUntil in items, boss's list, and reports one storeUntil didn't store (plain). One an older dev
// gave to someone else once its time had passed (Added is when) loses that time, as it would tick at once.
func loadUntil(items []Item, boss string) (plain bool) {
	for i, it := range items {
		switch {
		case it.Until < keptOpen:
			plain = plain || it.keepsOpen(boss)
		case it.Done == 0 && !Own(it.On, it.Session, boss) && it.Until-keptOpen <= it.Added:
			items[i].Until = 0
		default:
			items[i].Until -= keptOpen
		}
	}
	return plain
}

// prune ticks the open items whose Until has come, but the overdue ones, as at Until, keeping them in Ticked, drops the
// items ticked over doneShown ago, into dropped, and the notes whose Until has come, and marks the notes whose item is gone.
func (f *file) prune(now time.Time, boss string) {
	boss = cmp.Or(boss, f.Boss)
	for i, it := range f.Items {
		if it.Done == 0 && it.Until != 0 && now.Unix() >= it.Until && !it.untilOverdue(boss, now) {
			f.Items[i].tick(it.Until, DoneByUntil)
			if f.Items[i].Origin != nil {
				f.noteBoss(boss, f.Items[i], TallyBotDone, "", time.Unix(it.Until, 0))
			}
			f.tell(Ticked{ID: it.ID, Text: it.Text})
		}
	}
	f.pruned = now
	f.Items = slices.DeleteFunc(f.Items, func(it Item) bool {
		gone := it.Done != 0 && now.Sub(time.Unix(it.Done, 0)) >= doneShown
		if gone {
			f.dropped = append(f.dropped, it)
		}
		return gone
	})
	f.unlinkGone()
	f.Notes = slices.DeleteFunc(f.Notes, func(n Note) bool { return n.Until != 0 && now.Unix() >= n.Until })
	f.settleNotes()
}

// read loads the file; a missing one is empty.
func (s Store) read() (file, error) {
	var f file
	if s.strictBoss {
		if err := checkExactRegularFile(s.path); err != nil {
			return f, err
		}
	}
	data, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return f, nil
	case err != nil:
		return f, err
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return file{}, fmt.Errorf("todo %s: %w", s.path, err)
	}
	if s.strictBoss && s.boss != "" && f.Boss != "" && f.Boss != s.boss {
		return file{}, fmt.Errorf("todo %s: list belongs to %q, not %q", s.path, f.Boss, s.boss)
	}
	f.plain = loadUntil(f.Items, cmp.Or(s.boss, f.Boss))
	// A tmux boss opened under the name after the move starts afresh: the marker is its earlier session's
	if f.MovedTo != "" && s.created != 0 && s.created >= f.MovedAt {
		return file{OpenBot: f.OpenBot}, nil
	}
	return f, nil
}

// locked runs fn under the file's exclusive lock.
func (s Store) locked(fn func() error) error {
	if s.diskOnly {
		return errors.New("cannot change a list read without tmux")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return fn()
}

// Refused is the list refusing a change: the item changed, was answered, or isn't the user's; not a failure to read or
// write it.
type Refused struct{ error }

func (r Refused) Unwrap() error { return r.error }

// refusing is check with its error Refused: it reads and writes nothing, only the list.
func refusing(check func(*file) error) func(*file) error {
	return func(f *file) error {
		if err := check(f); err != nil {
			return Refused{err}
		}
		return nil
	}
}

// update runs fn on the file under an exclusive lock, stamps it now and writes it back.
func (s Store) update(now time.Time, fn func(*file) error) error {
	return s.updateAt(func() (time.Time, error) { return now, nil }, func(f *file, _ time.Time) error {
		return fn(f)
	})
}

// updateAt acquires the list's exclusive lock, samples the clock via nowFn, prunes, runs fn, and writes back.
func (s Store) updateAt(nowFn func() (time.Time, error), fn func(*file, time.Time) error) error {
	return s.locked(func() error {
		now, err := nowFn()
		if err != nil {
			return err
		}
		f, err := s.read()
		if err != nil {
			return err
		}
		if err := s.refuseMoved(f); err != nil {
			return err
		}
		f.prune(now, s.boss)
		if err := fn(&f, now); err != nil || s.trial {
			return err
		}
		f.Updated = now.Unix()
		f.journalTime = now
		return s.write(f)
	})
}

// write writes f, with its boss's name when known, its dropped items kept first: a failed write keeps them twice, never
// none. Its caller holds the file's lock.
func (s Store) write(f file) error {
	return s.writeJournal(f)
}

func (s Store) writeList(f file, durable bool) error {
	if s.boss != "" {
		f.Boss = s.boss
	}
	// Desktop timers have no boss name at prune time. The journal caller
	// for a removal may only have been resolved while committing the list.
	for i := range f.events {
		e := &f.events[i]
		e.Boss = cmp.Or(e.Boss, s.Name())
		if e.Kind == TallyBotRemoved {
			e.DoneBy = s.journalActor
		}
	}
	if len(f.dropped) > 0 {
		if err := s.keepDone(f.dropped, f.pruned); err != nil {
			return err
		}
		f.keepSessionTicked()
	}
	f.Items = storeUntil(f.Items, f.Boss)
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if durable {
		return openbot.WriteSnapshot(s.path, data, func() error {
			if len(f.events) == 0 {
				return nil
			}
			return appendEvents(f.events)
		})
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	// Last before the rename, which commits the change: only a failed rename leaves an event for no change
	if len(f.events) > 0 {
		if err := appendEvents(f.events); err != nil {
			return errors.Join(fmt.Errorf("tally not written, the list is unchanged: %w", err), ignoreMissing(os.Remove(tmp)))
		}
	}
	return os.Rename(tmp, s.path)
}

// ParseUntil reads an --until time in now's location: "15:30" today, "2026-11-16" the end of that day,
// "2026-11-16 10:00". A time not after now is an error: its item would tick, or be overdue, at once.
func ParseUntil(s string, now time.Time) (time.Time, error) {
	loc := now.Location()
	t, err := time.ParseInLocation("15:04", s, loc)
	if err == nil {
		y, m, d := now.Date()
		t = time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, loc)
	} else if t, err = time.ParseInLocation(time.DateOnly, s, loc); err == nil {
		t = t.AddDate(0, 0, 1)
	} else if t, err = time.ParseInLocation(UntilLayout, s, loc); err != nil {
		return time.Time{}, fmt.Errorf("until %q: want 15:30, 2026-11-16 or \"2026-11-16 10:00\"", s)
	}
	if !t.After(now) {
		return time.Time{}, fmt.Errorf("until %q: %s has passed", s, t.Format(UntilLayout))
	}
	return t, nil
}

// startShown is how many open items the list a boss gets at its start names before "+N more".
const startShown = 20

// lines is the open items, numbered, one per line after a newline; past limit (0: none) a "+N more" line. Items to
// re-check (Flagged) come first under a line saying so, each with why, then the rest under "The rest:".
func (l List) lines(limit int, now time.Time) string {
	text, _ := l.linesSince(limit, nil, now, false)
	return text
}

// linesSince is lines; with seen (an item's line by its id, as a boss last got them), only those whose line differs
// from seen's, to re-check or not. shown is each line written, by its item's id; stamped, each line ends with when dev
// added its item. Active items sort by urgency (overdue -> priority -> nearest deadline -> list order); future StartAt
// items are deferred and counted in one summary line on full lists.
func (l List) linesSince(limit int, seen map[int]string, now time.Time, stamped bool) (text string, shown map[int]string) {
	var flagged, rest []Shown
	deferred := 0
	for _, it := range l.Items {
		switch {
		case it.Done:
		case it.Scheduled(now):
			deferred++
		case seen != nil && seen[it.ID] == it.seenAs(now):
		case it.Flagged():
			flagged = append(flagged, it)
		default:
			rest = append(rest, it)
		}
	}
	slices.SortStableFunc(flagged, compareUrgency)
	slices.SortStableFunc(rest, compareUrgency)
	var b strings.Builder
	shown = map[int]string{}
	n := 0
	write := func(it Shown) {
		if n++; limit > 0 && n > limit {
			return
		}
		shown[it.ID] = it.seenAs(now)
		b.WriteString("\n" + it.line(now))
		if added := cmp.Or(it.Created, it.Added); stamped && added != 0 {
			b.WriteString(" (added " + time.Unix(added, 0).Format(UntilLayout) + ")")
		}
	}
	if len(flagged) > 0 {
		b.WriteString("\nRe-check these first: tick it, replace it with what's true now, or confirm it holds (dev todo add --replaces <n>, with --details when it is the user's and has none):")
		for _, it := range flagged {
			write(it)
		}
		if len(rest) > 0 && (limit == 0 || n < limit) {
			b.WriteString("\nThe rest:")
		}
	}
	for _, it := range rest {
		write(it)
	}
	if limit > 0 && n > limit {
		fmt.Fprintf(&b, "\n+%d more: dev todo", n-limit)
	}
	if seen == nil && deferred > 0 {
		fmt.Fprintf(&b, "\n+%d scheduled for later: dev todo", deferred)
	}
	return b.String(), shown
}

// MarkBossClosed flags the open items of a closed boss's list as boss closed, unless their PR moved.
func (l List) MarkBossClosed() {
	for i, it := range l.Items {
		if !it.Done && (it.Check == nil || !it.Check.Event()) {
			l.Items[i].Check = &sidebar.Check{Kind: sidebar.CheckBossClosed, Since: l.Updated}
		}
	}
}

// seenAs is how a boss's list keeps the item it named: its text, then its line and revision (Added), so a replace or
// reopen that leaves the line as it was still counts; a re-check's age left out, as it changes by itself.
func (it Shown) seenAs(now time.Time) string {
	line := it.line(now)
	if it.Check != nil {
		line = strings.Replace(line, " ⚠ "+it.Check.Long(now), " ⚠ "+it.Check.Kind+"@"+strconv.FormatInt(it.Check.Since, 10), 1)
	}
	return it.Text + "\x01" + line + "\x00" + strconv.FormatInt(it.Added, 10)
}

// seenText is the text of an item kept as seenAs has it.
func seenText(kept string) string {
	text, _, _ := strings.Cut(kept, "\x01")
	return text
}

// line is the open item as a boss's list names it: number, text, who does it and the rest it needs to know at now.
func (it Shown) line(now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d. %s", it.ID, it.Text)
	switch {
	case it.Gone:
		b.WriteString(" (on " + it.On + ", session gone)")
	case OnBoss(it.On, it.Session):
		b.WriteString(" (yours to do, --on boss)")
	case it.On != "":
		b.WriteString(" (on " + it.On + ")")
	}
	if it.Priority == PriorityHigh || it.Priority == PriorityLow {
		b.WriteString(" [" + it.Priority + "]")
	}
	if it.StartAt != 0 && it.StartAt > now.Unix() {
		b.WriteString(" (starts " + FormatStart(it.StartAt, now.Location()) + ")")
	}
	if it.Due != 0 {
		if it.Overdue && now.Unix() >= it.Due {
			b.WriteString(" ⚠ overdue (due " + FormatDue(it.Due, now.Location()) + "; open until ticked, answered or given a new --due)")
		} else {
			b.WriteString(" (due " + FormatDue(it.Due, now.Location()) + ")")
		}
	}
	if it.Until != 0 {
		if it.Overdue && now.Unix() >= it.Until {
			b.WriteString(" ⚠ overdue (until " + time.Unix(it.Until, 0).Format(UntilLayout) + "; open until ticked, answered or given a new --until)")
		} else {
			b.WriteString(" (until " + time.Unix(it.Until, 0).Format(UntilLayout) + ")")
		}
	}
	if len(it.Options) > 0 {
		b.WriteString(" (asked, options: " + strings.Join(it.Options, " · ") + ")")
	}
	if it.DoneOn != "" {
		b.WriteString(" (done on " + it.DoneOn + ")")
	}
	if it.Ends != "" {
		b.WriteString(" (ends " + it.Ends + ")")
	}
	if on := it.OnIt("you are on it"); on != "" {
		b.WriteString(" (" + on + ")")
	}
	if it.Started != nil {
		prefix := "the user asked to start it"
		if it.Started.Via == ViaBot {
			prefix = fmt.Sprintf("start requested via bot %s, unverified by dev, card scope only — cost, new scope, merges, sends, permissions and a contract before a large feature stay separate user decisions", it.Started.By)
		}
		switch {
		case OnBoss(it.On, it.Session):
			b.WriteString(" (" + prefix + ": do it yourself, dev todo doing <n> takes the start, or start a worker on it and link it with --replaces <n> --on <worker>)")
		case it.Session != nil && it.Gone:
			b.WriteString(" (" + prefix + ": start a fresh worker on it and link it with --replaces <n> --on <worker>)")
		case it.Session != nil:
			b.WriteString(" (" + prefix + ": see what its worker does, or start a fresh one on it and link it with --replaces <n> --on <worker>)")
		default:
			b.WriteString(" (" + prefix + ": start a worker on it and link it with --replaces <n> --on <worker>; or, if it is one of the three small things, do it yourself: dev todo add --replaces <n> --on boss, then dev todo doing <n>)")
		}
	}
	if it.Check != nil {
		b.WriteString(" ⚠ " + it.Check.Long(now))
	}
	if it.NeedsDetails() {
		b.WriteString(detailsMark)
	}
	if tag := it.Origin.Tag(); tag != "" {
		b.WriteString(" " + tag)
	}
	return b.String()
}

// detailsMark ends a list line of an item that needs details.
const detailsMark = " (no details)"

// NeedsDetails reports an open item without details that the user does or a person owes: not one on a worker session
// (or the boss itself), a --quiet test item, one marked --no-details (NoDetails), or one with a pending start (its
// --replaces takes the details).
func (it Shown) NeedsDetails() bool {
	return !it.Done && !it.Quiet && !it.NoDetails && it.Details == "" && it.Started == nil && it.Session == nil && !it.Gone && it.On != Boss
}

// detailsLine asks a boss to fill the items marked "(no details)" in items, the list lines it shows.
func detailsLine(items string) string {
	if strings.Contains(items, detailsMark) {
		return "\nAn item marked (no details) gets them: dev todo add --replaces <n> --details '<what it is and why, where it stands, what done looks like>' (an ask: dev todo ask --replaces <n> --details '…')."
	}
	return ""
}

// Flagged reports an open item to re-check: its worker is gone, it is overdue, or it has a Check.
func (it Shown) Flagged() bool {
	return !it.Done && (it.Gone || it.Overdue || it.Check != nil && !it.Check.NoAction())
}

// whoLine asks a boss to say who does each item, as the reminders end.
const whoLine = "\nWho does an item, when not the user: dev todo add --replaces <n> --on <worker name> (a session), --on boss (your own or parked), --waiting-for <person>, --on me (back to the user, with --details when it has none)."

// Reminder is the items ticked by themselves (tickedText), then the open items for a boss reading worker notes at now,
// numbered, with a line asking it to tick what the notes closed; "" when none ticked and none is open.
func (l List) Reminder(ticked []Ticked, now time.Time) string {
	text, _ := l.reminder(ticked, nil, now)
	return text
}

// startReminder is the items ticked by themselves (tickedText), then the open items for a boss starting or /clear'ed
// at now, at most startShown, with how long ago the list changed (age, e.g. "2h ago") and, when kept, that an earlier
// boss session left it; "" when none ticked and none is open.
func (l List) startReminder(kept bool, age string, ticked []Ticked, now time.Time) string {
	items, _ := l.linesSince(startShown, nil, now, true)
	if items == "" {
		return tickedText(ticked)
	}
	from := "updated " + age
	if kept {
		from = "kept from your last boss session, " + from
	}
	return withTicked(ticked, "[dev todo] Your open to do list ("+from+"):"+items+
		"\nCheck each still holds: tick what's done (dev todo done <n>), update what changed (dev todo add --replaces <n> \"<new text>\")."+whoLine+detailsLine(items))
}

// Clean is s as one board row: control characters dropped, space runs collapsed, trimmed.
func Clean(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)), " ")
}

// CleanDetails is s as --details stores it: each line cleaned (Clean) after its indent, one blank line at most between
// paragraphs, none at its ends.
func CleanDetails(s string) string {
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		l := Clean(raw)
		if l != "" {
			l = strings.Repeat(" ", len(raw)-len(strings.TrimLeft(raw, " \t"))) + l
		}
		if l == "" && (len(out) == 0 || out[len(out)-1] == "") {
			continue
		}
		out = append(out, l)
	}
	return strings.TrimSuffix(strings.Join(out, "\n"), "\n")
}

// CheckDetails refuses details over MaxDetails.
func CheckDetails(details string) error {
	if n := utf8.RuneCountInString(details); n > MaxDetails {
		return fmt.Errorf("--details is %d characters, at most %d: put the rest in a file named in a --context line", n, MaxDetails)
	}
	return nil
}

// CheckResult is result as --result stores it, cleaned (Clean): refused empty or over MaxResult.
func CheckResult(result string) (string, error) {
	result = Clean(result)
	switch n := utf8.RuneCountInString(result); {
	case n == 0:
		return "", errors.New("--result is empty: say what was done")
	case n > MaxResult:
		return "", fmt.Errorf("--result is %d characters, at most %d: one line saying what was done", n, MaxResult)
	}
	return result, nil
}

var prLink = regexp.MustCompile(`/(?:pull|merge_requests)/(\d+)(?:[/?#]|$)`)

// PR is the number of the GitHub PR or GitLab MR the item links to, 0 for none.
func (it Shown) PR() int {
	m := prLink.FindStringSubmatch(it.Link)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// Match is the worker on names: by id, else the only worker by that name, case and outer spaces aside.
func Match(on string, workers []Session) (Session, bool) {
	if i := slices.IndexFunc(workers, func(w Session) bool { return w.ID == on }); i >= 0 {
		return workers[i], true
	}
	var found []Session
	for _, w := range workers {
		if strings.EqualFold(strings.TrimSpace(w.Name), strings.TrimSpace(on)) {
			found = append(found, w)
		}
	}
	if len(found) != 1 {
		return Session{}, false
	}
	return found[0], true
}
