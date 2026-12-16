package inbox

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
)

// The manager's labels of what it sends a boss (dev agent prompt/message/reply --kind): only KindWork is gated.
const (
	KindWork     = "work"     // new work, sent on the user's "Hand it on" pick
	KindQuestion = "question" // a question about state or a fact: starts no work
	KindPick     = "pick"     // a follow-up to a pick relayed with dev todo answer --via manager
	KindOwn      = "own"      // the manager's own easy decision
)

// Kinds are the --kind values, ungated ones after KindWork.
var Kinds = []string{KindWork, KindQuestion, KindPick, KindOwn}

// TypedGo is a KindWork send on the user's typed go (--go) instead of a pick, recorded as its own kind.
const TypedGo = "typed go"

// Command is a KindWork send on the user's plain command (--command), with no assessment asked, recorded as its own kind.
const Command = "command"

// Screenshot is a KindWork send on a picture-only message, recorded separately.
const Screenshot = "screenshot"

// ChatAnswer is an open dev todo card closed from the user's message in manager chat (--chat), recorded with its provenance channel.
const ChatAnswer = "chat answer"

// The outcomes of the manager's hand-on question that send nothing, seen in its AskUserQuestion pick or a hand-on card's answer.
const (
	Dropped   = "dropped"   // the user picked DropIt
	Corrected = "corrected" // the user typed under Other or picked another option
	Refused   = "refused"   // the user picked HandItOn, but the gate refused the send
)

// The options of the manager's hand-on question.
const (
	HandItOn = "Hand it on"
	DropIt   = "Drop it"
)

// Handoff is one thing the manager sent a boss (Kind one of Kinds), or a hand-on question that sent nothing (Kind
// Dropped, Corrected or Refused, Line its question's or the brief's first line). At is unix seconds. Go is a TypedGo's
// or Command's quoted words. ID is the unique identifier ("H1", "H2", ...) assigned to each no-card work send so it can
// be stopped with /stop <id> or the /manager UI button. Source records the provenance channel ("typed", "page", or
// "suggestion"). Sum is a send's TextSum, for Handoffs.Reserve. Session is the boss's tmux session then (its id and
// creation time), as a boss restarted under its name never got the text. Pending marks a reserved send not yet known to
// have gone (Sent). FalseStart, StoppedAt and StoppedBy record user-stopped false starts for the auto-fallback counter.
type Handoff struct {
	ID        string `json:"id,omitempty"`
	Kind      string `json:"kind"`
	At        int64  `json:"at"`
	Boss      string `json:"boss,omitempty"`
	Line      string `json:"line"`
	Brief     string `json:"brief,omitempty"`
	Go        string `json:"go,omitempty"`
	Source    string `json:"source,omitempty"`
	MsgUUID   string `json:"msg_uuid,omitempty"`
	PageMsgID string `json:"page_msg_id,omitempty"`
	Why       string `json:"why,omitempty"`
	Sum       string `json:"sum,omitempty"`

	Session         string          `json:"session,omitempty"`
	Delivery        string          `json:"delivery,omitempty"` // "prompt" | "message" | "prompt_queued"
	MessageID       string          `json:"message_id,omitempty"`
	BossPrompts     *int            `json:"boss_prompts,omitempty"`
	BossConv        string          `json:"boss_conv,omitempty"`
	ExistingWorkers []string        `json:"existing_workers,omitempty"`
	Pending         bool            `json:"pending,omitempty"`
	FalseStart      bool            `json:"false_start,omitempty"`
	CancelState     string          `json:"cancel_state,omitempty"` // "" | "requested" | "confirmed" | "inactive" | "unverified"
	StopRequestID   string          `json:"stop_request_id,omitempty"`
	StopRequestIDs  []string        `json:"stop_request_ids,omitempty"`
	StoppedAt       int64           `json:"stopped_at,omitempty"`
	StoppedBy       string          `json:"stopped_by,omitempty"`
	Rating          *HandoffRating  `json:"rating,omitempty"`
	Ratings         []HandoffRating `json:"ratings,omitempty"`
}

// Decision rating verdicts and limits matching R2 (#705) semantics.
const (
	RatingAgree           = "agree"
	RatingDisagree        = "disagree"
	RatingCleared         = "cleared"
	RatingViaOpenBotChat  = "openbot_chat"
	ChatUnverifiedLabelPL = "z czatu, niepotwierdzone przez dev"
	MaxRatingWhyNot       = 500
)

// HandoffRating records an explicit rating (or undo) of a manager no-card handoff decision.
// Its fields mirror R2 (#705) rating rows so Etap 2 can present handoffs and R2 decisions in one inbox.
type HandoffRating struct {
	Verdict       string `json:"verdict"`                   // "agree" | "disagree" | "cleared"
	WhyNot        string `json:"why_not,omitempty"`         // optional reason for "disagree" (<= 500 runes)
	Actor         string `json:"actor"`                     // "user" or "bot:<name>"
	Via           string `json:"via"`                       // "page" | "cli" | "openbot_chat"
	At            int64  `json:"at"`                        // unix seconds
	Device        string `json:"device,omitempty"`          // paired device label when rated via page
	Unverified    bool   `json:"unverified,omitempty"`      // true for OpenBot chat batch ratings
	SourceLabel   string `json:"source_label,omitempty"`    // ChatUnverifiedLabelPL for chat batch ratings
	BatchID       string `json:"batch_id,omitempty"`        // rating batch ID (e.g. "rb1")
	BatchHash     string `json:"batch_hash,omitempty"`      // canonical SHA-256 of the frozen batch
	Mode          string `json:"mode,omitempty"`            // "batch" | "individual"
	Bot           string `json:"bot,omitempty"`             // bot name (e.g. "Audytor Decyzji")
	Proposed      string `json:"proposed,omitempty"`        // bot's proposed verdict
	UserQuote     string `json:"user_quote,omitempty"`      // verbatim user chat reply supplied by bot
	ConfirmQuote  string `json:"confirm_quote,omitempty"`   // verbatim user confirmation reply supplied by bot
	UndoesBatchID string `json:"undoes_batch_id,omitempty"` // set on "cleared" undo rows
	UndoReason    string `json:"undo_reason,omitempty"`     // optional user reason on undo
}

// IsPersonal reports whether r is a confirmed personal user rating (not an unverified chat-batch rating or undo).
func (r *HandoffRating) IsPersonal() bool {
	if r == nil {
		return false
	}
	if r.Unverified || r.Via == RatingViaOpenBotChat || r.BatchID != "" || r.Verdict == RatingCleared {
		return false
	}
	return r.Actor == "" || r.Actor == "user"
}

// IsNoCardWork reports whether h is a work handoff that skipped the approval card (--go or --command).
func (h Handoff) IsNoCardWork() bool {
	return h.Kind == TypedGo || h.Kind == Command
}

// ResendWindow is how long Handoffs.Reserve refuses the same text to the same boss.
const ResendWindow = 10 * time.Minute

// SendingFor is how long a Pending send may still be on its way: one older was cut off, its text there or not.
const SendingFor = time.Minute

// TextSum is a send's text, whitespace collapsed, hashed: what Handoffs.Reserve compares.
func TextSum(text string) string {
	sum := sha256.Sum256([]byte(strings.Join(strings.Fields(text), " ")))
	return hex.EncodeToString(sum[:8])
}

// Handoffs is the manager's hand-on record of one tmux server.
type Handoffs struct {
	path   string
	socket string
}

// OpenHandoffs is the hand-on record of the tmux server at socket, under $XDG_STATE_HOME/dev/handoffs.
func OpenHandoffs(socket string) (Handoffs, error) {
	dir, err := config.StateDir()
	if err != nil {
		return Handoffs{}, err
	}
	return Handoffs{path: filepath.Join(dir, "handoffs", config.ServerKey(socket)+".json"), socket: socket}, nil
}

// Add records h, assigning a unique H<n> ID to no-card work handoffs.
func (s Handoffs) Add(h Handoff) error {
	_, err := s.AddRecord(h)
	return err
}

// AddRecord records h, assigns a sequential H<n> ID for no-card work handoffs if empty, and returns the stored Handoff.
func (s Handoffs) AddRecord(h Handoff) (Handoff, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, err
	}
	if h.IsNoCardWork() && h.ID == "" {
		h.ID = fmt.Sprintf("H%d", maxHandoffNum(all)+1)
	}
	if err := writeJSON(s.path, append(all, h)); err != nil {
		return Handoff{}, err
	}
	return h, nil
}

func maxHandoffNum(all []Handoff) int {
	maxN := 0
	for _, h := range all {
		if n := parseHandoffNum(h.ID); n > maxN {
			maxN = n
		}
	}
	return maxN
}

func parseHandoffNum(id string) int {
	s := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(id)), "#")
	s = strings.TrimPrefix(s, "H")
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// Reserve records h as Pending, a send about to go, unless the manager sent boss h.Boss the same text (h.Sum) within
// ResendWindow before h.At, in the same Session when both have one: then it gives that send, false. One lock for both,
// so two sends at once can't both pass.
func (s Handoffs) Reserve(h Handoff) (Handoff, bool, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, false, err
	}
	since := h.At - int64(ResendWindow/time.Second)
	h.Pending = true
	for _, x := range slices.Backward(all) {
		if x.Session != "" && h.Session != "" && x.Session != h.Session {
			continue
		}
		if x.Boss == h.Boss && x.Sum == h.Sum && x.At >= since && !slices.Contains([]string{Dropped, Corrected, Refused, ChatAnswer}, x.Kind) {
			return x, false, nil
		}
	}
	return h, true, writeJSON(s.path, append(all, h))
}

// ErrMessageSpent is returned by ReserveNoCard when another handoff already spent the same transcript message
// (e.g. concurrent --go and --command, or duplicate --command to the same boss).
var ErrMessageSpent = errors.New("the user's latest message was used for a send already")

// ErrHandoffStopped is returned when a no-card handoff is stopped before it is queued or pasted to its boss.
var ErrHandoffStopped = errors.New("handoff stopped before delivery")

// ReserveNoCard allocates a sequential H<n> ID for a no-card work handoff before delivery, storing it as Pending
// until Sent confirms delivery (or Drop removes it if nothing reached the boss).
// Enforces mixed-mode (--go / --command / ChatAnswer) and same-boss replay conflict checks atomically under lock.
func (s Handoffs) ReserveNoCard(h Handoff) (Handoff, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, err
	}
	if h.MsgUUID != "" && (h.Kind == TypedGo || h.Kind == Command) {
		if hasSpentMessageLocked(all, h.MsgUUID, h.Boss, h.Kind == Command) {
			return Handoff{}, ErrMessageSpent
		}
	}
	if h.IsNoCardWork() && h.ID == "" {
		h.ID = fmt.Sprintf("H%d", maxHandoffNum(all)+1)
	}
	h.Pending = true
	if err := writeJSON(s.path, append(all, h)); err != nil {
		return Handoff{}, err
	}
	return h, nil
}

// ReserveChatAnswer durably records a closed chat-answer handoff as Pending right at the commit boundary so a later
// delivery failure leaves no audit gap and supports retrying delivery without spending another message.
func (s Handoffs) ReserveChatAnswer(h Handoff) (Handoff, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, err
	}
	h.Kind = ChatAnswer
	h.Pending = true
	if err := writeJSON(s.path, append(all, h)); err != nil {
		return Handoff{}, err
	}
	return h, nil
}

// EnsureChatAnswer idempotently creates or updates the ChatAnswer handoff record for (Boss, Line, MsgUUID), setting
// Pending = !delivered so concurrent retries never duplicate handoff records.
func (s Handoffs) EnsureChatAnswer(h Handoff, delivered bool) (Handoff, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, err
	}
	h.Kind = ChatAnswer
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Kind == ChatAnswer && all[i].Boss == h.Boss && all[i].Line == h.Line && all[i].MsgUUID == h.MsgUUID {
			if delivered {
				all[i].Pending = false
			}
			if h.At > 0 && all[i].At == 0 {
				all[i].At = h.At
			}
			if err := writeJSON(s.path, all); err != nil {
				return Handoff{}, err
			}
			return all[i], nil
		}
	}
	h.Pending = !delivered
	if err := writeJSON(s.path, append(all, h)); err != nil {
		return Handoff{}, err
	}
	return h, nil
}

// HasSpentMessage reports whether msgUUID already appears in handoffs as a spent work send (TypedGo, Command) or
// ChatAnswer — closing pre-upgrade cross-session replay when a resumed conversation enters a recreated manager session.
// With perBoss=true (--command), a prior Command to a different boss does not block this boss, while TypedGo, ChatAnswer,
// or a Command to the same boss does.
func (s Handoffs) HasSpentMessage(msgUUID, boss string, perBoss bool) (bool, error) {
	msgUUID = strings.TrimSpace(msgUUID)
	if msgUUID == "" {
		return false, nil
	}
	lock, err := lockPath(s.path)
	if err != nil {
		return false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return false, err
	}
	return hasSpentMessageLocked(all, msgUUID, boss, perBoss), nil
}

func hasSpentMessageLocked(all []Handoff, msgUUID, boss string, perBoss bool) bool {
	msgUUID = strings.TrimSpace(msgUUID)
	if msgUUID == "" {
		return false
	}
	for _, h := range all {
		if h.MsgUUID != msgUUID {
			continue
		}
		switch h.Kind {
		case TypedGo, ChatAnswer:
			return true
		case Command:
			if !perBoss || h.Boss == boss {
				return true
			}
		}
	}
	return false
}

// FindPendingChatAnswer locates an undelivered (Pending) chat-answer handoff for the same boss, card line, and message
// UUID so delivery can be retried after a transient boss inbox write failure.
func (s Handoffs) FindPendingChatAnswer(boss, line, msgUUID string) (Handoff, bool, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return Handoff{}, false, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return Handoff{}, false, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		h := all[i]
		if h.Kind == ChatAnswer && h.Pending && h.Boss == boss && h.Line == line && h.MsgUUID == msgUUID {
			return h, true, nil
		}
	}
	return Handoff{}, false, nil
}

// Sent marks h, as Reserve or ReserveNoCard gave it, as gone: no longer Pending.
func (s Handoffs) Sent(h Handoff) error {
	return s.change(h, func(all []Handoff, i int) []Handoff {
		all[i].Pending = false
		if h.At > 0 {
			all[i].At = h.At
		}
		if h.Brief != "" {
			all[i].Brief = h.Brief
		}
		if h.Delivery != "" {
			all[i].Delivery = h.Delivery
		}
		if h.MessageID != "" {
			all[i].MessageID = h.MessageID
		}
		if h.BossPrompts != nil {
			v := *h.BossPrompts
			all[i].BossPrompts = &v
		}
		if h.BossConv != "" {
			all[i].BossConv = h.BossConv
		}
		return all
	})
}

// Drop removes h, as Reserve gave it, reserved for a send that never went.
// If h was already stopped as a false start while Pending, the record is preserved with Pending=false and
// CancelState=CancelConfirmed so the stop and auto-fallback count are never lost.
func (s Handoffs) Drop(h Handoff) error {
	return s.change(h, func(all []Handoff, i int) []Handoff {
		if all[i].FalseStart {
			all[i].Pending = false
			if all[i].CancelState != CancelConfirmed {
				all[i].CancelState = CancelConfirmed
			}
			return all
		}
		return slices.Delete(all, i, i+1)
	})
}

// IsStopped reports whether the no-card handoff id has already been marked FalseStart.
func (s Handoffs) IsStopped(id string) (bool, error) {
	want := NormalizeHandoffID(id)
	if want == "" {
		return false, nil
	}
	stopped, err := s.stoppedSet([]string{want})
	return stopped[want], err
}

func normalizeIDSet(ids []string) map[string]bool {
	want := make(map[string]bool, len(ids))
	for _, raw := range ids {
		if id := NormalizeHandoffID(raw); id != "" {
			want[id] = true
		}
	}
	return want
}

func (s Handoffs) stoppedSet(ids []string) (map[string]bool, error) {
	want := normalizeIDSet(ids)
	if len(want) == 0 {
		return nil, nil
	}
	lock, err := lockPath(s.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(want))
	for _, h := range all {
		id := NormalizeHandoffID(h.ID)
		if want[id] && h.FalseStart {
			out[id] = true
		}
	}
	return out, nil
}

// ConfirmStoppedBeforeDelivery marks already-stopped handoffs in ids as Pending=false, CancelState=CancelConfirmed
// after a send or delivery dropped them before reaching the boss.
func (s Handoffs) ConfirmStoppedBeforeDelivery(ids ...string) error {
	want := normalizeIDSet(ids)
	if len(want) == 0 {
		return nil
	}
	lock, err := lockPath(s.path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return err
	}
	changed := false
	for i := range all {
		id := NormalizeHandoffID(all[i].ID)
		if want[id] && all[i].FalseStart {
			if all[i].Pending || all[i].CancelState != CancelConfirmed {
				all[i].Pending = false
				all[i].CancelState = CancelConfirmed
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	return writeJSON(s.path, all)
}

// WithNoCardLock holds the handoffs file lock across the final FalseStart check and the irreversible direct paste fn.
// If id was already stopped via /stop, it confirms Pending=false, CancelState=CancelConfirmed and returns ErrHandoffStopped
// without invoking fn.
func (s Handoffs) WithNoCardLock(id string, fn func() (sent bool, err error)) error {
	want := NormalizeHandoffID(id)
	if want == "" {
		_, err := fn()
		return err
	}
	lock, err := lockPath(s.path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if strings.EqualFold(all[i].ID, want) {
			if all[i].FalseStart {
				if all[i].Pending || all[i].CancelState != CancelConfirmed {
					all[i].Pending = false
					all[i].CancelState = CancelConfirmed
					_ = writeJSON(s.path, all)
				}
				return fmt.Errorf("handoff #%s was stopped before delivery: %w", want, ErrHandoffStopped)
			}
			break
		}
	}
	_, sendErr := fn()
	return sendErr
}

// change writes the record f makes of it, i being h's place; nothing when h isn't there. An older dev that wrote the
// record since left out Session and Pending.
func (s Handoffs) change(h Handoff, f func(all []Handoff, i int) []Handoff) error {
	lock, err := lockPath(s.path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(x Handoff) bool {
		return handoffMatches(x, h)
	})
	if i < 0 {
		return nil
	}
	return writeJSON(s.path, f(all, i))
}

func handoffMatches(x, h Handoff) bool {
	if h.ID != "" && x.ID != "" {
		return x.ID == h.ID
	}
	if x.Session == "" {
		x.Session = h.Session
	}
	return x.ID == h.ID &&
		x.Kind == h.Kind &&
		x.At == h.At &&
		x.Boss == h.Boss &&
		x.Line == h.Line &&
		x.Go == h.Go &&
		x.Source == h.Source &&
		x.MsgUUID == h.MsgUUID &&
		x.PageMsgID == h.PageMsgID &&
		x.Why == h.Why &&
		x.Sum == h.Sum &&
		x.Session == h.Session
}

// List is every hand-on: ungated kinds first, then work kinds, then Dropped, Corrected and Refused, newest
// first in each.
func (s Handoffs) List() ([]Handoff, error) {
	lock, err := lockPath(s.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	all, err := s.read()
	if err != nil {
		return nil, err
	}
	rank := func(kind string) int {
		switch kind {
		case KindWork, TypedGo, Command, Screenshot:
			return 1
		case Dropped, Corrected, Refused, ChatAnswer:
			return 2
		}
		return 0
	}
	// Newest first also among hand-ons in the same second
	slices.Reverse(all)
	slices.SortStableFunc(all, func(a, b Handoff) int {
		return cmp.Or(cmp.Compare(rank(a.Kind), rank(b.Kind)), cmp.Compare(b.At, a.At))
	})
	return all, nil
}

func (s Handoffs) read() ([]Handoff, error) {
	all := []Handoff{}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fmt.Errorf("handoffs %s: expected JSON array", s.path)
	}
	if err := json.Unmarshal(trimmed, &all); err != nil {
		return nil, fmt.Errorf("handoffs %s: %w", s.path, err)
	}
	return all, nil
}

// Tally counts hand-offs by approval type, ungated kind, unanswered outcome, and (when present) false starts.
func Tally(hs []Handoff) string {
	n := map[string]int{}
	falseStarts := 0
	for _, h := range hs {
		n[h.Kind]++
		if h.FalseStart {
			falseStarts++
		}
	}
	ungated := make([]string, 0, len(Kinds)-1)
	for _, k := range Kinds[1:] {
		ungated = append(ungated, fmt.Sprintf("%s %d", k, n[k]))
	}
	base := fmt.Sprintf("gated %d · %s %d · %s %d · %s %d · ungated: %s · %s %d · %s %d · %s %d", n[KindWork], TypedGo, n[TypedGo], Command, n[Command], Screenshot, n[Screenshot], strings.Join(ungated, ", "), Dropped, n[Dropped], Corrected, n[Corrected], Refused, n[Refused])
	if n[ChatAnswer] > 0 {
		base += fmt.Sprintf(" · %s %d", ChatAnswer, n[ChatAnswer])
	}
	if falseStarts > 0 {
		base += fmt.Sprintf(" · false starts %d", falseStarts)
	}
	return base
}

// IsPicked reports whether answer is option, in any case, also marked " (Recommended)".
func IsPicked(answer, option string) bool {
	answer = strings.TrimSpace(answer)
	if n := len(answer) - len(" (Recommended)"); n >= 0 && strings.EqualFold(answer[n:], " (Recommended)") {
		answer = answer[:n]
	}
	return strings.EqualFold(answer, option)
}

// FirstLine is text's first non-blank line, whitespace collapsed.
func FirstLine(text string) string {
	for l := range strings.SplitSeq(text, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			return l
		}
	}
	return ""
}

// IsHandOn reports question, offering labels, the manager's hand-on question: it offers HandItOn or its first line
// starts "Hand on to boss-", as the hand-on gate wants it. An item's ask offering HandItOn
// counts too: the safe side, as a dialog mixing a hand-on question with others relays nothing.
func IsHandOn(question string, labels []string) bool {
	return slices.ContainsFunc(labels, func(l string) bool { return IsPicked(l, HandItOn) }) ||
		strings.HasPrefix(strings.ToLower(FirstLine(question)), "hand on to boss-")
}

// handOnOutcome is Dropped or Corrected for a lone pick on the manager's hand-on question, "" for any other pick: one
// among others sends nothing whatever was picked, as it stays alone in its dialog, asked again.
func handOnOutcome(picks []agent.Pick) string {
	if len(picks) != 1 || !slices.ContainsFunc(picks[0].Labels, func(l string) bool { return IsPicked(l, HandItOn) }) {
		return ""
	}
	switch a := picks[0].Answer; {
	case picks[0].Typed():
		return Corrected
	case IsPicked(a, HandItOn):
		return ""
	case IsPicked(a, DropIt):
		return Dropped
	}
	return Corrected
}

// recordHandOn records the manager's hand-on question that picks dropped or corrected; any other pick records nothing.
func recordHandOn(c *tmux.Client, picks []agent.Pick, now time.Time) error {
	outcome := handOnOutcome(picks)
	if outcome == "" {
		return nil
	}
	socket, err := Socket(c)
	if err != nil {
		return err
	}
	s, err := OpenHandoffs(socket)
	if err != nil {
		return err
	}
	return s.Add(Handoff{Kind: outcome, At: now.Unix(), Line: FirstLine(picks[0].Question)})
}

// AskingHandOn drops the user's latest prompt and hand-on pick when the manager in pane opens a hand-on question q:
// dismissed, it leaves no earlier pick to hand on with; an item's pick not yet relayed stays (Box.DropPrompt).
func AskingHandOn(c *tmux.Client, pane string, q agent.Question) error {
	handOn := func(a agent.Ask) bool {
		var labels []string
		for _, o := range a.Options {
			labels = append(labels, o.Label)
		}
		return IsHandOn(a.Question, labels)
	}
	if q.Tool != agent.AskUserQuestion || !slices.ContainsFunc(q.Questions, handOn) {
		return nil
	}
	b, ok, err := Coordinator(c, pane)
	if err != nil || !ok || b.Name != Manager {
		return err
	}
	return b.Box.DropPrompt()
}
