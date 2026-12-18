package serve

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/ppf/dev/internal/todo"
)

// Refused is an answer, tick or start the list or its boss refused: Code is the HTTP status, Err the reason the page shows.
type Refused struct {
	Code int
	Err  error
}

func (r Refused) Error() string { return r.Err.Error() }
func (r Refused) Unwrap() error { return r.Err }

// maxAct caps an answer's, tick's or start's body.
const maxAct = 64 << 10

type answerReq struct {
	Boss     string `json:"boss"`
	ID       int    `json:"id"`
	Question string `json:"question"`
	Option   string `json:"option"`
	Text     string `json:"text"`
	Reason   string `json:"reason"`
}

type managerAnswerReq struct {
	Boss           string `json:"boss"`
	ID             int    `json:"id"`
	Question       string `json:"question"`
	Option         string `json:"option"`
	Text           string `json:"text"`
	Reason         string `json:"reason"`
	HandOnRevision int    `json:"hand_on_revision"`
	HandOnSHA256   string `json:"hand_on_sha256"`
}

type doneReq struct {
	Boss string `json:"boss"`
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type unstartReq struct {
	Boss string `json:"boss"`
	ID   int    `json:"id"`
	Text string `json:"text"`
	// StartedAt is the start to take back, as /v1/start answered it
	StartedAt int64 `json:"started_at"`
}

func (req *unstartReq) check() string {
	if req.StartedAt < 1 {
		return "no started_at: send the one the start answered with"
	}
	return item(req.Boss, req.ID, req.Text)
}

type overruleReq struct {
	Boss   string `json:"boss"`
	ID     int    `json:"id"`
	Text   string `json:"text"`
	Option string `json:"option"`
	Reason string `json:"reason"`
}

func (req *overruleReq) check() string {
	if strings.TrimSpace(req.Option) == "" {
		return "no option: send the one to overrule with"
	}
	return item(req.Boss, req.ID, req.Text)
}

type doingReq struct {
	Boss string `json:"boss"`
	ID   int    `json:"id"`
	Text string `json:"text"`
	// Seen is the item's doing and start as the page showed them: required
	Seen  *todo.Seen `json:"seen"`
	Doing string     `json:"doing"`
	Stop  bool       `json:"stop"`
}

type scheduleReq struct {
	Boss     string  `json:"boss"`
	ID       int     `json:"id"`
	Text     string  `json:"text"`
	Priority *string `json:"priority"`
	Start    *string `json:"start"`
	Due      *string `json:"due"`
	// StartAt is Start in unix seconds, whatever the page's time zone (0 clears it)
	StartAt *int64 `json:"start_at"`
	// StartFrom, when sent, is the start date the change is made from (0 for none)
	StartFrom *int64 `json:"start_from"`
}

func (req *scheduleReq) check() string {
	switch {
	case req.Priority == nil && req.Start == nil && req.StartAt == nil && req.Due == nil:
		return "send at least one of priority, start or due"
	case req.Start != nil && req.StartAt != nil:
		return "send start or start_at, not both"
	case req.StartAt != nil && *req.StartAt < 0:
		return "start_at must be unix seconds, or 0 for none"
	}
	return item(req.Boss, req.ID, req.Text)
}

// fromPage refuses a state-changing call without the page's X-Dev-Page: 1 header, which a cross-site form can't send.
func fromPage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Dev-Page") != "1" {
			writeError(w, http.StatusForbidden, "answers, ticks and starts come from the page only")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (cfg Config) answer(w http.ResponseWriter, r *http.Request) {
	var req answerReq
	if !decode(w, r, &req, req.check) {
		return
	}
	answer := req.Option
	if strings.TrimSpace(answer) == "" {
		answer = req.Text
	}
	if cfg.clearPicked(w, r, req.Boss, req.ID, req.Question, answer) {
		return
	}
	act(w, cfg.Answer(req.Boss, req.ID, req.Question, answer, req.Reason, pairedDevice(r)))
}

func (cfg Config) managerAnswer(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerAnswer == nil {
		writeError(w, http.StatusNotImplemented, "manager answer is not configured")
		return
	}
	var req managerAnswerReq
	base := answerReq{Boss: req.Boss, ID: req.ID, Question: req.Question, Option: req.Option, Text: req.Text}
	_ = base
	if !decode(w, r, &req, func() string {
		r2 := answerReq{Boss: req.Boss, ID: req.ID, Question: req.Question, Option: req.Option, Text: req.Text}
		return r2.check()
	}) {
		return
	}
	answer := req.Option
	if strings.TrimSpace(answer) == "" {
		answer = req.Text
	}
	if cfg.clearPicked(w, r, req.Boss, req.ID, req.Question, answer) {
		return
	}
	act(w, cfg.ManagerAnswer(req.Boss, req.ID, req.Question, answer, req.HandOnRevision, req.HandOnSHA256, req.Reason, pairedDevice(r)))
}

func (cfg Config) done(w http.ResponseWriter, r *http.Request) {
	var req doneReq
	if !decode(w, r, &req, req.check) {
		return
	}
	act(w, cfg.Done(req.Boss, req.ID, req.Text))
}

func (cfg Config) start(w http.ResponseWriter, r *http.Request) {
	var req doneReq
	if !decode(w, r, &req, req.check) {
		return
	}
	at, err := cfg.Start(req.Boss, req.ID, req.Text)
	if err != nil {
		act(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started_at": at})
}

func (cfg Config) unstart(w http.ResponseWriter, r *http.Request) {
	var req unstartReq
	if !decode(w, r, &req, req.check) {
		return
	}
	untold, err := cfg.Unstart(req.Boss, req.ID, req.Text, req.StartedAt)
	if err != nil || untold == "" {
		act(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "untold": untold})
}

func (cfg Config) reopen(w http.ResponseWriter, r *http.Request) {
	var req doneReq
	// A desktop app list's too: a bot's close there is the user's to undo (todo.Reopenable)
	if !decode(w, r, &req, func() string { return anyItem(req.Boss, req.ID, req.Text) }) {
		return
	}
	var note string
	var err error
	if cfg.ReopenNote != nil {
		note, err = cfg.ReopenNote(req.Boss, req.ID, req.Text, pairedDevice(r))
	} else {
		err = cfg.Reopen(req.Boss, req.ID, req.Text, pairedDevice(r))
	}
	if err != nil {
		act(w, err)
		return
	}
	if note != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "note": note})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (cfg Config) overrule(w http.ResponseWriter, r *http.Request) {
	var req overruleReq
	if !decode(w, r, &req, req.check) {
		return
	}
	act(w, cfg.Overrule(req.Boss, req.ID, req.Text, req.Option, req.Reason, pairedDevice(r)))
}

func (cfg Config) doing(w http.ResponseWriter, r *http.Request) {
	var req doingReq
	if !decode(w, r, &req, req.check) {
		return
	}
	act(w, cfg.Doing(req.Boss, req.ID, req.Text, *req.Seen, req.Doing, req.Stop))
}

func (cfg Config) schedule(w http.ResponseWriter, r *http.Request) {
	if cfg.Schedule == nil {
		writeError(w, http.StatusNotImplemented, "schedule editing is not configured")
		return
	}
	var req scheduleReq
	if !decode(w, r, &req, req.check) {
		return
	}
	now := time.Now()
	if cfg.Now != nil {
		now = cfg.Now()
	}
	var priority string
	if req.Priority != nil {
		p, err := todo.ParsePriority(*req.Priority)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		priority = p
	}
	var startAt int64
	if req.Start != nil {
		s := strings.TrimSpace(*req.Start)
		if s == "" {
			startAt = todo.ClearDate
		} else {
			t, err := todo.ParseStart(s, now)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			startAt = t.Unix()
		}
	}
	if req.StartAt != nil {
		startAt = cmp.Or(*req.StartAt, todo.ClearDate)
	}
	var due int64
	if req.Due != nil {
		s := strings.TrimSpace(*req.Due)
		if s == "" {
			due = todo.ClearDate
		} else {
			t, err := todo.ParseDue(s, now)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			due = t.Unix()
		}
	}
	act(w, cfg.Schedule(req.Boss, req.ID, req.Text, priority, startAt, due, req.StartFrom))
}

func (req *doingReq) check() string {
	switch {
	case req.Stop && strings.TrimSpace(req.Doing) != "":
		return "send what you do now or stop, not both"
	case req.Seen == nil:
		return "no seen: send the item's doing and started as the page shows them"
	}
	return item(req.Boss, req.ID, req.Text)
}

func (req *answerReq) check() string {
	if (strings.TrimSpace(req.Option) == "") == (strings.TrimSpace(req.Text) == "") {
		return "send an option or your own words, one of them"
	}
	return item(req.Boss, req.ID, req.Question)
}

func (req *doneReq) check() string { return item(req.Boss, req.ID, req.Text) }

// item is what's wrong with an answer's, tick's or start's item as the page names it, "" for nothing: the text is required,
// as item numbers restart once a list empties.
func item(boss string, id int, text string) string {
	if strings.HasPrefix(boss, "local_") {
		return "a desktop app boss's list isn't on the phone page"
	}
	return anyItem(boss, id, text)
}

// anyItem is item, a desktop app boss's list taken too.
func anyItem(boss string, id int, text string) string {
	switch {
	case boss == "":
		return "no boss"
	case id < 1:
		return "no item number"
	case text == "":
		return "no item text: send it as the page shows it"
	}
	return ""
}

// decode reads the body into v and checks it, answering 400 when it is no such call.
func decode(w http.ResponseWriter, r *http.Request, v any, check func() string) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAct))
	if err := dec.Decode(v); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		writeError(w, http.StatusBadRequest, "the body isn't the JSON this call takes")
		return false
	}
	if msg := check(); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return false
	}
	return true
}

// act answers what an answer, tick or start did; any other error is logged, not sent: a refusal quotes list text, which
// stays out of the log.
func act(w http.ResponseWriter, err error) {
	var ref Refused
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case errors.As(err, &ref):
		writeError(w, ref.Code, ref.Error())
	default:
		log.Printf("dev serve: %v", err)
		writeError(w, http.StatusInternalServerError, "not done: see dev serve's output")
	}
}
