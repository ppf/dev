// Package serve is dev serve's HTTP service for the phone page: the board as JSON, read on the Mac only.
package serve

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/todo"
)

// Config is what the server reads the board from.
type Config struct {
	Version  string
	TestMode bool
	Now      func() time.Time
	// Lists is the JSON dev todo --all --json prints: an array of lists, each with its items' status.
	Lists func() (json.RawMessage, error)
	// ManagerRuns is whether the manager's session is open: it takes a closed boss's starts. nil: it isn't.
	ManagerRuns func() bool
	// Groups is each grouped project's group (projects.toml). nil: none.
	Groups func() (map[string]string, error)
	// Answer answers ask id of boss's list as the user while it still reads question; Done ticks the user's own item
	// id while it still reads text; Start asks for that item to be started while it still reads text. Refused tells
	// the page why not. An answer's or overrule's reason is why the user picked it, "" for none given.
	Answer func(boss string, id int, question, answer, reason string, device *openbot.Device) error
	Done   func(boss string, id int, text string) error
	// Start hands item id over to be started: at is when, for Unstart
	Start func(boss string, id int, text string) (at int64, err error)
	// Unstart takes the start made at at back, unless it was taken up; untold is who couldn't be told of it, if anyone
	Unstart func(boss string, id int, text string, at int64) (untold string, err error)
	// Doing marks the user's own item id in progress with doing, or ends it (stop), while it still reads text and its
	// doing and start are as seen, and tells its boss (the manager for a closed one).
	Doing func(boss string, id int, text string, seen todo.Seen, doing string, stop bool) error
	// Reopen puts the user's item id, ticked in the last day, back on boss's list while it still reads text.
	Reopen func(boss string, id int, text string, device *openbot.Device) error
	// ReopenNote is Reopen returning an optional user-facing notice (e.g. "already sent to boss-x; stop note queued").
	// When set, /v1/reopen calls ReopenNote instead of Reopen and includes non-empty notes in the JSON response.
	ReopenNote func(boss string, id int, text string, device *openbot.Device) (string, error)
	// Overrule answers the user's ask id, decided for them in the last day, with option, one of those it was picked
	// over, while it still reads text, and tells its boss.
	Overrule func(boss string, id int, text, option, reason string, device *openbot.Device) error
	// Schedule updates priority, start_at and due on open item id while it still reads text.
	// With from set, only while its start date is still that (todo.Store.SetScheduleFrom).
	Schedule func(boss string, id int, text, priority string, startAt, due int64, from *int64) error
	// Manager endpoints exposed exclusively for the focused Manager UI (never sub-sessions or workers).
	HasManagerScope       func(*http.Request) bool
	ManagerAnswer         func(boss string, id int, question, answer string, handOnRev int, handOnSHA, reason string, device *openbot.Device) error
	ManagerState          func() (ManagerState, error)
	ManagerStateWithLimit func(handoffsLimit int) (ManagerState, error)
	ManagerFeed           func(cursor string, limit int) (ManagerFeed, error)
	ManagerDialogs        func() ([]LiveDialog, error)
	// MayAnswerDialogs is whether the request's device may answer permission prompts; nil: none may.
	MayAnswerDialogs func(*http.Request) bool
	// MayRate is whether the request's device may rate decisions/handoffs and overrule decisions; nil: none may.
	MayRate func(*http.Request) bool
	// ManagerDialogReply answers a prompt; the func says whether the device still may, as the reply may have to wait.
	ManagerDialogReply func(DialogReply, *openbot.Device, func() bool) (DialogReplyResult, error)
	// ScrubHome shortens home in what a device that can't answer a prompt sees of it; nil: nothing does.
	ScrubHome           func(string) string
	ManagerSend         func(clientMsgID, text string, images []ManagerImage, device *openbot.Device) (ManagerSendResult, error)
	ManagerQueueRemove  func(id string, device *openbot.Device) (ManagerQueueDeleteResult, error)
	ManagerQueueClear   func(device *openbot.Device) (ManagerQueueDeleteResult, error)
	ManagerDrainer      func(ctx context.Context, actions *atomic.Int64)
	ManagerTranscribe   *Transcriber
	ManagerStopHandoff  func(id string, device *openbot.Device) (ManagerStopResult, error)
	ManagerRateHandoff  func(id, verdict, whyNot string, device *openbot.Device) (ManagerRateResult, error)
	ManagerDecisions    func(ManagerDecisionsQuery) (ManagerDecisionsResponse, error)
	ManagerRateDecision func(project string, seq uint64, verdict, whyNot, pick string, device *openbot.Device) (ManagerDecisionRateResult, error)
	ManagerSetPolicy    func(requireCards bool, device *openbot.Device) (ManagerHandOnPolicy, error)
	// ManagerRules is the decision rules as dev rules lists and dev rules show prints them, of project and of all
	// projects, or every rule when project is empty.
	ManagerRules func(project string) (ManagerRulesResponse, error)
	// ManagerWithdrawRule withdraws the approval of scope's rule number, in digits, as dev rules withdraw does, if it is still the
	// active rule with the digest the page showed, and returns the record's time; nothing else of a rule is written from the page.
	ManagerWithdrawRule func(scope, number, approvedSHA256 string, device *openbot.Device) (time.Time, error)
	// ManagerLimits is the usage limits as dev limits --json prints them. It answers at once, from the last figures.
	ManagerLimits func() ([]selector.PoolLimits, error)
	// ManagerClear starts the manager's clear and returns at once; ClearCheck reads what is in its way.
	ManagerClear func() error
	ClearCheck   func() (ClearCheck, error)
	// ClearPick starts that clear when an answer picks it on dev's own offer, from the board page too, started false for
	// any other answer; refused unless may: ManagerSendGuard lets the request through. While a clear runs any answer to
	// that offer is refused. nil: no answer does.
	ClearPick func(boss string, id int, question, answer string, may bool) (started bool, err error)
	// Guard wraps every /v1 call but health, pair, and manager routes. Required.
	Guard func(http.Handler) http.Handler
	// ManagerGuard wraps read-only /v1/manager/* routes; defaults to Guard when nil.
	ManagerGuard func(http.Handler) http.Handler
	// QuestionsGuard wraps POST /v1/manager/questions/…; nil refuses them all.
	QuestionsGuard func(http.Handler) http.Handler
	// MayAnswerQuestions is whether the request's device may answer Claude's own questions; nil: none may.
	MayAnswerQuestions func(*http.Request) bool
	// QuestionReply answers the questions held on the page, as ManagerDialogReply does a prompt.
	QuestionReply func(QuestionReply, *openbot.Device, func() bool) (DialogReplyResult, error)
	// QuestionsOff is whether the user turned the questions on the page off; QuestionsSwitch does it, with approvals for
	// the Codex approvals held there too.
	QuestionsOff    func() (bool, error)
	ApprovalsOff    func() (bool, error) // QuestionsOff for those approvals
	QuestionsSwitch func(on, approvals bool) error
	// QuestionsRun holds the questions until ctx ends.
	QuestionsRun func(ctx context.Context)
	// AutoModeRun serves local Auto Mode permission execution over a private unix socket until ctx ends.
	AutoModeRun func(ctx context.Context, actions *atomic.Int64)
	// PushGuard wraps /v1/manager/push and the routes below it; nil refuses them all.
	PushGuard func(http.Handler) http.Handler
	// PushDir keeps the notifications' switch, key and subscriptions; without it the routes refuse too.
	PushDir string
	// DialogsGuard wraps GET /v1/manager/dialogs; defaults to ManagerGuard when nil.
	DialogsGuard func(http.Handler) http.Handler
	// AnswersGuard wraps POST /v1/manager/dialogs/reply; nil refuses every reply.
	AnswersGuard func(http.Handler) http.Handler
	// ManagerSendGuard wraps POST /v1/manager/send and /v1/manager/clear, and says who may ClearPick; defaults to ManagerGuard (or Guard) when nil.
	ManagerSendGuard func(http.Handler) http.Handler
	// ManagerRateGuard wraps POST /v1/manager/handoffs/rate, POST /v1/manager/decisions/rate, POST /v1/overrule and
	// POST /v1/manager/rules/withdraw
	// (paired browser cookie session with ScopeRates); defaults to ManagerSendGuard when nil.
	ManagerRateGuard func(http.Handler) http.Handler
	// Auto Mode endpoints & guards. AutoModeEnableGuard fails closed when nil (off-Mac browser cookie with ScopeAutoMode only).
	ManagerAutoMode        func() (auto.Status, error)
	ManagerAutoModeAudit   func(filter string, limit int) (AutoModeAuditResponse, error)
	ManagerAutoModeEnable  func(duration time.Duration, botID string, device *openbot.Device) (auto.Status, error)
	ManagerAutoModeDisable func(device *openbot.Device) (auto.Status, error)
	MayEnableAutoMode      func(*http.Request) bool
	AutoModeEnableGuard    func(http.Handler) http.Handler
	AutoModeDisableGuard   func(http.Handler) http.Handler
	// Pair answers POST /v1/pair, which needs no X-Dev-Page (the code guards it): Auth.Pair. Required.
	Pair http.Handler
	// Page answers "/" and the paths below it the routes above don't take; nil answers a placeholder line at "/".
	Page http.Handler
}

// Handler is the service's routes.
func Handler(cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		if cfg.TestMode {
			// Omit "ok": true so older dev binaries reading a stale address record never treat a test listener as live.
			writeJSON(w, http.StatusOK, map[string]any{"test_mode": true, "version": cfg.Version})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": cfg.Version})
	})
	mgrGuard := cfg.ManagerGuard
	if mgrGuard == nil {
		mgrGuard = cfg.Guard
	}
	dialogsGuard := cfg.DialogsGuard
	if dialogsGuard == nil {
		dialogsGuard = mgrGuard
	}
	sendGuard := cfg.ManagerSendGuard
	if sendGuard == nil {
		sendGuard = mgrGuard
	}
	rateGuard := cfg.ManagerRateGuard
	if rateGuard == nil {
		rateGuard = sendGuard
	}
	cfg.ManagerSendGuard = sendGuard // before a route below copies cfg
	questionsGuard := cfg.QuestionsGuard
	if questionsGuard == nil { // no other guard stands in for it
		questionsGuard = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeError(w, http.StatusForbidden, "this server takes no answers to questions")
			})
		}
	}
	answersGuard := cfg.AnswersGuard
	if answersGuard == nil { // no other guard stands in for it
		answersGuard = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeError(w, http.StatusForbidden, "this server takes no answers to permission prompts")
			})
		}
	}
	pushGuard := cfg.PushGuard
	if pushGuard == nil || cfg.PushDir == "" { // no other guard stands in for it, and no folder means the working directory
		pushGuard = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeError(w, http.StatusForbidden, "this server sends no notifications")
			})
		}
	}
	autoEnableGuard := cfg.AutoModeEnableGuard
	if autoEnableGuard == nil { // fail closed: never fall back to mgrGuard
		autoEnableGuard = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeError(w, http.StatusForbidden, "this server does not allow enabling Auto Mode from the UI")
			})
		}
	}
	autoDisableGuard := cfg.AutoModeDisableGuard
	if autoDisableGuard == nil {
		autoDisableGuard = sendGuard
	}

	mux.Handle("GET /v1/board", cfg.Guard(http.HandlerFunc(cfg.board)))
	mux.Handle("GET /v1/events", cfg.Guard(cfg.events()))
	mux.Handle("GET /v1/manager/state", mgrGuard(http.HandlerFunc(cfg.managerState)))
	mux.Handle("GET /v1/manager/messages", mgrGuard(http.HandlerFunc(cfg.managerMessages)))
	mux.Handle("GET /v1/manager/images/{id}", mgrGuard(http.HandlerFunc(cfg.managerImage)))
	mux.Handle("GET /v1/manager/images/", mgrGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusBadRequest, "invalid image id")
	})))
	mux.Handle("GET /v1/manager/limits", mgrGuard(http.HandlerFunc(cfg.managerLimits)))
	mux.Handle("GET /v1/manager/rules", mgrGuard(http.HandlerFunc(cfg.managerRules)))
	mux.Handle("POST /v1/manager/rules/withdraw", rateGuard(fromPage(http.HandlerFunc(cfg.managerWithdrawRule))))
	mux.Handle("GET /v1/manager/dialogs", dialogsGuard(http.HandlerFunc(cfg.managerDialogs)))
	mux.Handle("POST /v1/manager/dialogs/reply", answersGuard(fromPage(http.HandlerFunc(cfg.managerDialogReply))))
	mux.Handle("POST /v1/manager/questions/reply", questionsGuard(fromPage(http.HandlerFunc(cfg.questionReply))))
	mux.Handle("POST /v1/manager/questions/switch", questionsGuard(fromPage(http.HandlerFunc(cfg.questionsSwitch))))
	mux.Handle("GET /v1/manager/push", pushGuard(http.HandlerFunc(cfg.pushState)))
	mux.Handle("POST /v1/manager/push/subscribe", pushGuard(fromPage(http.HandlerFunc(cfg.pushSubscribe))))
	mux.Handle("POST /v1/manager/push/unsubscribe", pushGuard(fromPage(http.HandlerFunc(cfg.pushUnsubscribe))))
	mux.Handle("POST /v1/manager/answer", mgrGuard(fromPage(http.HandlerFunc(cfg.managerAnswer))))
	mux.Handle("POST /v1/manager/send", sendGuard(fromPage(http.HandlerFunc(cfg.managerSend))))
	mux.Handle("DELETE /v1/manager/queue/{id}", sendGuard(fromPage(http.HandlerFunc(cfg.managerQueueRemove))))
	mux.Handle("DELETE /v1/manager/queue", sendGuard(fromPage(http.HandlerFunc(cfg.managerQueueClear))))
	mux.Handle("POST /v1/manager/transcribe", sendGuard(fromPage(http.HandlerFunc(cfg.managerTranscribe))))
	mux.Handle("POST /v1/manager/handoffs/stop", sendGuard(fromPage(http.HandlerFunc(cfg.managerStopHandoff))))
	mux.Handle("POST /v1/manager/handoffs/rate", rateGuard(fromPage(http.HandlerFunc(cfg.managerRateHandoff))))
	mux.Handle("GET /v1/manager/decisions", mgrGuard(http.HandlerFunc(cfg.managerDecisions)))
	mux.Handle("POST /v1/manager/decisions/rate", rateGuard(fromPage(http.HandlerFunc(cfg.managerRateDecision))))
	mux.Handle("POST /v1/manager/handoffs/policy", sendGuard(fromPage(http.HandlerFunc(cfg.managerSetPolicy))))
	mux.Handle("GET /v1/manager/clear", sendGuard(http.HandlerFunc(cfg.clearCheck)))
	mux.Handle("POST /v1/manager/clear", sendGuard(fromPage(http.HandlerFunc(cfg.managerClear))))
	mux.Handle("GET /v1/manager/auto-mode", mgrGuard(http.HandlerFunc(cfg.managerAutoMode)))
	mux.Handle("GET /v1/manager/auto-mode/audit", mgrGuard(http.HandlerFunc(cfg.managerAutoModeAudit)))
	mux.Handle("POST /v1/manager/auto-mode/on", autoEnableGuard(fromPage(http.HandlerFunc(cfg.managerAutoModeOn))))
	mux.Handle("POST /v1/manager/auto-mode/off", autoDisableGuard(fromPage(http.HandlerFunc(cfg.managerAutoModeOff))))
	mux.Handle("POST /v1/answer", cfg.Guard(fromPage(http.HandlerFunc(cfg.answer))))
	mux.Handle("POST /v1/done", cfg.Guard(fromPage(http.HandlerFunc(cfg.done))))
	mux.Handle("POST /v1/start", cfg.Guard(fromPage(http.HandlerFunc(cfg.start))))
	mux.Handle("POST /v1/unstart", cfg.Guard(fromPage(http.HandlerFunc(cfg.unstart))))
	mux.Handle("POST /v1/doing", cfg.Guard(fromPage(http.HandlerFunc(cfg.doing))))
	mux.Handle("POST /v1/reopen", cfg.Guard(fromPage(http.HandlerFunc(cfg.reopen))))
	mux.Handle("POST /v1/overrule", rateGuard(fromPage(http.HandlerFunc(cfg.overrule))))
	mux.Handle("POST /v1/schedule", cfg.Guard(fromPage(http.HandlerFunc(cfg.schedule))))
	mux.Handle("POST /v1/pair", cfg.Pair)
	for _, route := range []string{"/v1/answer", "/v1/manager/answer", "/v1/manager/dialogs/reply", "/v1/manager/questions/reply", "/v1/manager/questions/switch", "/v1/manager/push/subscribe", "/v1/manager/push/unsubscribe", "/v1/manager/auto-mode/on", "/v1/manager/auto-mode/off", "/v1/done", "/v1/start", "/v1/unstart", "/v1/doing", "/v1/reopen", "/v1/overrule", "/v1/schedule", "/v1/pair", "/v1/manager/send", "/v1/manager/transcribe", "/v1/manager/handoffs/stop", "/v1/manager/handoffs/rate", "/v1/manager/decisions/rate", "/v1/manager/handoffs/policy"} { // else "GET /" answers the page's 404
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "POST only")
		})
	}
	for _, route := range []string{"/v1/manager/queue", "/v1/manager/queue/{id}"} {
		mux.HandleFunc("GET "+route, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Allow", http.MethodDelete)
			writeError(w, http.StatusMethodNotAllowed, "DELETE only")
		})
	}
	if cfg.Page != nil {
		mux.Handle("GET /", cfg.Page) // the page's own files sit beside it
	} else {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("dev serve: the page isn't built yet; the board is at /v1/board\n"))
		})
	}
	return withGzip(ipHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject dot-segment traversal attempts under /v1/manager/images/ directly under mgrGuard with 400 (avoiding ServeMux 307 redirects).
		if strings.HasPrefix(r.URL.Path, "/v1/manager/images/") && strings.Contains(r.URL.Path, "..") {
			mgrGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Cache-Control", "no-store")
				writeError(w, http.StatusBadRequest, "invalid image id")
			})).ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})))
}

// isLoopbackRemote reports whether the connection arrived from a loopback address (127.0.0.1 / ::1).
func isLoopbackRemote(r *http.Request) bool {
	if r == nil || r.RemoteAddr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && addr.IsLoopback()
}

// isTrustedHTTPSProxy reports whether r arrived through a local loopback HTTPS reverse proxy
// (such as tailscale serve) setting a single X-Forwarded-Proto: https header.
func isTrustedHTTPSProxy(r *http.Request) bool {
	if !isLoopbackRemote(r) {
		return false
	}
	vals := r.Header.Values("X-Forwarded-Proto")
	return len(vals) == 1 && strings.EqualFold(strings.TrimSpace(vals[0]), "https")
}

// isHTTPSRequest reports whether r is trusted HTTPS (direct TLS or via a local loopback HTTPS proxy).
func isHTTPSRequest(r *http.Request) bool {
	return r != nil && (r.TLS != nil || isTrustedHTTPSProxy(r))
}

// isTailscaleHost reports whether host (without port) is a syntactically valid *.ts.net DNS name.
func isTailscaleHost(host string) bool {
	h := strings.ToLower(host)
	if len(h) > 253 || !strings.HasSuffix(h, ".ts.net") {
		return false
	}
	prefix := strings.TrimSuffix(h, ".ts.net")
	if prefix == "" {
		return false
	}
	for _, label := range strings.Split(prefix, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// ipHost refuses a request whose Host isn't an IP address, localhost, or a *.ts.net name arriving
// through a local loopback HTTPS reverse proxy (tailscale serve): a site rebinding its name to this
// address (DNS rebinding) would otherwise read the board as same-origin.
func ipHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, err := net.SplitHostPort(r.Host)
		hasPort := err == nil
		if !hasPort {
			host = r.Host
		}
		if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil || host == "localhost" {
			next.ServeHTTP(w, r)
			return
		}
		if isTrustedHTTPSProxy(r) && isTailscaleHost(host) && (!hasPort || isDigits(port)) {
			next.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusMisdirectedRequest, "open the page by the Mac's IP address, as dev serve prints it")
	})
}

// SameOrigin goes in front of a paired session on a loopback bind and on the manager routes: it refuses a request, reads too, that a
// browser marks as another origin's (Sec-Fetch-Site) or whose Origin isn't the request's scheme (https:// for trusted HTTPS, else
// http://) and Host. A request with neither header (not a browser's) passes.
func SameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site, origin := r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Origin")
		expectedOrigin := "http://" + r.Host
		if isHTTPSRequest(r) {
			expectedOrigin = "https://" + r.Host
		}
		if (site != "" && site != "same-origin" && site != "none") || (origin != "" && origin != expectedOrigin) {
			writeError(w, http.StatusForbidden, "another site's request: open the page at its own address")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// counts are the open items, test items left out: by the old status words, needing the user, the user's, overdue and scheduled.
type counts struct {
	Decide    int `json:"decide"`
	Yours     int `json:"yours"`
	NeedsYou  int `json:"needs_you"`
	Mine      int `json:"mine"`
	Overdue   int `json:"overdue,omitempty"`
	Scheduled int `json:"scheduled,omitempty"`
}

// board is everything but generated, which the ETag leaves out so an unchanged board answers 304.
type board struct {
	Version  string   `json:"version"`
	TestMode bool     `json:"test_mode,omitempty"`
	MayRate  bool     `json:"may_rate,omitempty"`
	Statuses []string `json:"statuses"`
	Counts   counts   `json:"counts"`
	// ManagerRuns: Start on a closed boss's item needs it
	ManagerRuns bool            `json:"manager_runs"`
	Lists       json.RawMessage `json:"lists"`
	// ProjectColours are the lists' projects' colours, by sidebar.BoardProject (model.js project): a group's for its projects
	ProjectColours map[string]sidebar.ProjectColour `json:"project_colours"`
	// ProjectGroups are the lists' grouped projects' groups; GroupsError why none, when projects.toml can't be read
	ProjectGroups map[string]string `json:"project_groups"`
	GroupsError   string            `json:"groups_error,omitempty"`
}

func (cfg Config) board(w http.ResponseWriter, r *http.Request) {
	b, etag, err := cfg.read()
	if err != nil {
		log.Printf("dev serve: %v", err)
		writeError(w, http.StatusInternalServerError, "the board couldn't be read: see dev serve's output")
		return
	}
	allowHandOn := cfg.HasManagerScope != nil && cfg.HasManagerScope(r)
	if !allowHandOn {
		b, etag = stripBoard(b, etag)
	}
	if cfg.mayRate(r) {
		b, etag = withMayRate(b, etag)
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	if matches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Generated int64 `json:"generated"`
		board
	}{cfg.Now().Unix(), b})
}

func withMayRate(b board, etag string) (board, string) {
	b.MayRate = true
	if body, err := json.Marshal(b); err == nil {
		sum := sha256.Sum256(body)
		etag = `W/"` + hex.EncodeToString(sum[:16]) + `"`
	}
	return b, etag
}

func stripBoard(b board, etag string) (board, string) {
	if !bytes.Contains(b.Lists, []byte(`"hand_on"`)) {
		return b, etag
	}
	stripped, ok := stripHandOnFromLists(b.Lists)
	if !ok {
		return b, etag
	}
	b.Lists = stripped
	if body, err := json.Marshal(b); err == nil {
		sum := sha256.Sum256(body)
		etag = `W/"` + hex.EncodeToString(sum[:16]) + `"`
	}
	return b, etag
}

func stripHandOnFromLists(raw json.RawMessage) (json.RawMessage, bool) {
	var lists []map[string]any
	if err := json.Unmarshal(raw, &lists); err != nil {
		return raw, false
	}
	changed := false
	for _, l := range lists {
		items, _ := l["items"].([]any)
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if _, has := m["hand_on"]; has {
				delete(m, "hand_on")
				m["requires_manager"] = true
				changed = true
			}
		}
	}
	if !changed {
		return raw, false
	}
	b, err := json.Marshal(lists)
	if err != nil {
		return raw, false
	}
	return json.RawMessage(b), true
}

// read is the board and its ETag.
func (cfg Config) read() (board, string, error) {
	lists, err := cfg.Lists()
	if err != nil {
		return board{}, "", fmt.Errorf("board not read: %w", err)
	}
	var statuses []struct {
		Boss  string `json:"boss"`
		Items []struct {
			Status   string        `json:"status"`
			Quiet    bool          `json:"quiet"`
			Done     bool          `json:"done"`
			NeedsYou bool          `json:"needs_you"`
			Overdue  bool          `json:"overdue"`
			StartAt  int64         `json:"start_at"`
			Assignee todo.Assignee `json:"assignee"`
		} `json:"items"`
	}
	if err := json.Unmarshal(lists, &statuses); err != nil {
		return board{}, "", fmt.Errorf("board not decoded: %w", err)
	}
	var groups map[string]string
	groupsErr := ""
	if cfg.Groups != nil {
		// A broken projects.toml: the board ungrouped, why on the page, as the sidebar does
		if groups, err = cfg.Groups(); err != nil {
			groupsErr = "project groups not read: " + err.Error()
		}
	}
	b := board{Version: cfg.Version, TestMode: cfg.TestMode, Statuses: todo.Statuses, Lists: lists, ManagerRuns: cfg.ManagerRuns != nil && cfg.ManagerRuns(),
		ProjectColours: map[string]sidebar.ProjectColour{}, ProjectGroups: map[string]string{}, GroupsError: groupsErr}
	nowUnix := time.Now().Unix()
	if cfg.Now != nil {
		nowUnix = cfg.Now().Unix()
	}
	for _, l := range statuses {
		p := sidebar.BoardProject(l.Boss)
		g := groups[p]
		if g != "" {
			b.ProjectGroups[p] = g
		}
		b.ProjectColours[p] = sidebar.ProjectColourOf(cmp.Or(g, p))
		for _, it := range l.Items {
			if it.Quiet || it.Done {
				continue
			}
			if it.NeedsYou {
				b.Counts.NeedsYou++
			}
			if it.Assignee.Kind == sidebar.AssigneeYou {
				b.Counts.Mine++
			}
			if it.StartAt != 0 && it.StartAt > nowUnix {
				b.Counts.Scheduled++
			} else if it.Overdue {
				b.Counts.Overdue++
			}
			switch it.Status {
			case todo.StatusDecide:
				b.Counts.Decide++
			case todo.StatusYours:
				b.Counts.Yours++
			}
		}
	}
	body, err := json.Marshal(b)
	if err != nil {
		return board{}, "", fmt.Errorf("board not encoded: %w", err)
	}
	sum := sha256.Sum256(body)
	// Weak: two 200s of one board differ in generated
	return b, `W/"` + hex.EncodeToString(sum[:16]) + `"`, nil
}

// matches is whether an If-None-Match header names etag (weak comparison, as RFC 9110 has for it).
func matches(header, etag string) bool {
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimPrefix(strings.TrimSpace(t), "W/")
		if t == strings.TrimPrefix(etag, "W/") || t == "*" {
			return true
		}
	}
	return false
}

func (cfg Config) managerVersion() string {
	if cfg.ManagerState == nil {
		return ""
	}
	st, err := cfg.ManagerState()
	if err != nil {
		return ""
	}
	return st.StreamVersion
}

func (cfg Config) managerState(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerState == nil && cfg.ManagerStateWithLimit == nil {
		writeError(w, http.StatusNotImplemented, "manager state is not configured")
		return
	}
	var (
		st  ManagerState
		err error
	)
	if cfg.ManagerStateWithLimit != nil {
		limit := 100
		if raw := strings.TrimSpace(r.URL.Query().Get("handoffs_limit")); raw != "" {
			if strings.EqualFold(raw, "all") || raw == "0" {
				limit = 0
			} else if n, perr := strconv.Atoi(raw); perr == nil && n > 0 {
				limit = n
			}
		}
		st, err = cfg.ManagerStateWithLimit(limit)
	} else {
		st, err = cfg.ManagerState()
	}
	if err != nil {
		log.Printf("dev serve: manager state: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read manager state")
		return
	}
	st.TestMode = cfg.TestMode
	st.AnswersPrompts = cfg.mayAnswer(r)
	st.MayRate = cfg.mayRate(r)
	st.AnswersQuestions = cfg.mayAnswerQuestions(r)
	st.MayEnableAutoMode = cfg.mayEnableAutoMode(r)
	if cfg.QuestionsOff != nil {
		if st.QuestionsOff, err = cfg.QuestionsOff(); err != nil {
			log.Printf("dev serve: the questions' switch: %v", err)
			st.QuestionsOff = true // as the broker takes it
		}
	}
	if cfg.ApprovalsOff != nil && st.AnswersPrompts {
		if st.ApprovalsOff, err = cfg.ApprovalsOff(); err != nil {
			log.Printf("dev serve: the approvals' switch: %v", err)
			st.ApprovalsOff = true
		}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, st)
}

func (cfg Config) managerLimits(w http.ResponseWriter, _ *http.Request) {
	if cfg.ManagerLimits == nil {
		writeError(w, http.StatusNotImplemented, "usage limits are not configured")
		return
	}
	limits, err := cfg.ManagerLimits()
	if err != nil {
		log.Printf("dev serve: usage limits: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read the usage limits")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, limits)
}

func (cfg Config) managerMessages(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerFeed == nil {
		writeError(w, http.StatusNotImplemented, "manager messages are not configured")
		return
	}
	cursor := r.URL.Query().Get("cursor")
	limit := 60
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	feed, err := cfg.ManagerFeed(cursor, limit)
	if err != nil {
		log.Printf("dev serve: manager messages: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read manager messages")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, feed)
}

// unreadHeader marks an answer that lacks something the Mac couldn't read.
const unreadHeader = "X-Dev-Unread"

func (cfg Config) managerDialogs(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerDialogs == nil {
		writeJSON(w, http.StatusOK, []LiveDialog{})
		return
	}
	dialogs, err := cfg.ManagerDialogs()
	if err != nil {
		log.Printf("dev serve: manager dialogs: %v", err)
	}
	if err != nil && len(dialogs) > 0 {
		w.Header().Set(unreadHeader, "1")
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read live dialogs")
		return
	}
	prompts, questions := cfg.mayAnswer(r), cfg.mayAnswerQuestions(r)
	shown, told := []LiveDialog{}, map[string]bool{}
	for _, d := range dialogs {
		may := prompts
		if len(d.Questions) > 0 {
			may = questions
		}
		switch {
		case may:
		case d.Held || d.Agent == "Codex": // once a session: two of them look the same
			if told[d.Session] {
				continue
			}
			told[d.Session] = true
			d = d.waits()
		default:
			d.NoRight, d.ReadOnly = !d.ReadOnly, true
			if cfg.ScrubHome != nil {
				d.scrub(cfg.ScrubHome)
			}
		}
		shown = append(shown, d)
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, shown)
}

func (cfg Config) mayAnswer(r *http.Request) bool {
	return cfg.MayAnswerDialogs != nil && cfg.MayAnswerDialogs(r)
}

func (cfg Config) mayAnswerQuestions(r *http.Request) bool {
	return cfg.MayAnswerQuestions != nil && cfg.MayAnswerQuestions(r)
}

func (cfg Config) questionReply(w http.ResponseWriter, r *http.Request) {
	device := pairedDevice(r)
	if device == nil || device.Test || cfg.QuestionReply == nil {
		writeError(w, http.StatusForbidden, "only a paired device given the right answers questions")
		return
	}
	var req QuestionReply
	if !decode(w, r, &req, req.check) {
		return
	}
	res, err := cfg.QuestionReply(req, device, func() bool { return cfg.mayAnswerQuestions(r) })
	if err != nil {
		act(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) questionsSwitch(w http.ResponseWriter, r *http.Request) {
	device := pairedDevice(r)
	if device == nil || device.Test || cfg.QuestionsSwitch == nil {
		writeError(w, http.StatusForbidden, "only a paired device given the right turns the questions on or off")
		return
	}
	var req struct {
		On *bool `json:"on"`
	}
	if !decode(w, r, &req, func() string {
		if req.On == nil {
			return "send on: true or false"
		}
		return ""
	}) {
		return
	}
	act(w, cfg.QuestionsSwitch(*req.On, cfg.mayAnswer(r))) // without that right a switch lets no approval go
}

func (cfg Config) mayRate(r *http.Request) bool {
	return cfg.MayRate != nil && cfg.MayRate(r)
}

func (cfg Config) mayEnableAutoMode(r *http.Request) bool {
	return cfg.MayEnableAutoMode != nil && cfg.MayEnableAutoMode(r)
}

func (cfg Config) managerAutoMode(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerAutoMode == nil {
		writeError(w, http.StatusNotImplemented, "auto mode is not configured")
		return
	}
	st, err := cfg.ManagerAutoMode()
	if err != nil {
		log.Printf("dev serve: auto mode status: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read auto mode status")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, struct {
		auto.Status
		MayEnable bool `json:"may_enable"`
	}{st, cfg.mayEnableAutoMode(r)})
}

func (cfg Config) managerAutoModeAudit(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerAutoModeAudit == nil {
		writeJSON(w, http.StatusOK, AutoModeAuditResponse{Entries: []auto.AuditEntry{}, Filter: "all"})
		return
	}
	filter := strings.TrimSpace(r.URL.Query().Get("filter"))
	if filter == "" {
		filter = "all"
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if strings.EqualFold(raw, "all") || raw == "0" {
			limit = 0
		} else if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	resp, err := cfg.ManagerAutoModeAudit(filter, limit)
	if err != nil {
		log.Printf("dev serve: auto mode audit: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read auto mode audit")
		return
	}
	if resp.Entries == nil {
		resp.Entries = []auto.AuditEntry{}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, resp)
}

func (cfg Config) managerAutoModeOn(w http.ResponseWriter, r *http.Request) {
	device := pairedDevice(r)
	if device == nil || device.Test || IsMacDevice(device.Label) || cfg.ManagerAutoModeEnable == nil {
		writeError(w, http.StatusForbidden, "enabling Auto Mode from the UI requires a paired off-Mac device with auto-mode rights")
		return
	}
	var req struct {
		Duration string `json:"duration"`
		BotID    string `json:"bot_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `send {"duration":"1h","bot_id":"..."}`)
		return
	}
	dur, err := time.ParseDuration(strings.TrimSpace(req.Duration))
	if err != nil || dur <= 0 {
		writeError(w, http.StatusBadRequest, "duration must be a positive Go duration (e.g. 30m, 1h)")
		return
	}
	st, err := cfg.ManagerAutoModeEnable(dur, strings.TrimSpace(req.BotID), device)
	if err != nil {
		act(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (cfg Config) managerAutoModeOff(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerAutoModeDisable == nil {
		writeError(w, http.StatusNotImplemented, "auto mode is not configured")
		return
	}
	st, err := cfg.ManagerAutoModeDisable(pairedDevice(r))
	if err != nil {
		act(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (cfg Config) managerDialogReply(w http.ResponseWriter, r *http.Request) {
	device := pairedDevice(r)
	if device == nil || device.Test || cfg.ManagerDialogReply == nil {
		writeError(w, http.StatusForbidden, "only a paired device given the right answers permission prompts")
		return
	}
	var req DialogReply
	if !decode(w, r, &req, req.check) {
		return
	}
	res, err := cfg.ManagerDialogReply(req, device, func() bool { return cfg.mayAnswer(r) })
	switch {
	case err != nil:
		act(w, err)
	case res.Result == ReplyChanged || res.Result == ReplyGone:
		writeJSON(w, http.StatusConflict, res)
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

func (cfg Config) managerSend(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerSend == nil {
		writeError(w, http.StatusNotImplemented, "manager send is not configured")
		return
	}
	clientMsgID, text, images, badStatus, badMsg := parseManagerSendRequest(w, r)
	if badStatus != 0 {
		writeError(w, badStatus, badMsg)
		return
	}
	res, err := cfg.ManagerSend(clientMsgID, text, images, pairedDevice(r))
	if err != nil {
		var ref Refused
		if ok := errorAsRefused(err, &ref); ok {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager send: %v", err)
		writeError(w, http.StatusInternalServerError, "could not send message to manager")
		return
	}
	code := http.StatusOK
	if res.State == "uncertain" {
		code = http.StatusAccepted
	}
	writeJSON(w, code, res)
}

func (cfg Config) managerQueueRemove(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerQueueRemove == nil {
		writeError(w, http.StatusNotImplemented, "manager queue is not configured")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "queue item id is required")
		return
	}
	res, err := cfg.ManagerQueueRemove(id, pairedDevice(r))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager queue remove %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, "could not cancel queued message")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) managerQueueClear(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerQueueClear == nil {
		writeError(w, http.StatusNotImplemented, "manager queue is not configured")
		return
	}
	res, err := cfg.ManagerQueueClear(pairedDevice(r))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager queue clear: %v", err)
		writeError(w, http.StatusInternalServerError, "could not clear message queue")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) managerStopHandoff(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerStopHandoff == nil {
		writeError(w, http.StatusNotImplemented, "manager handoff stop is not configured")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `send {"id":"H42"} or {}`)
		return
	}
	res, err := cfg.ManagerStopHandoff(strings.TrimSpace(req.ID), pairedDevice(r))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager handoff stop: %v", err)
		writeError(w, http.StatusInternalServerError, "could not stop handoff")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) managerRateHandoff(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerRateHandoff == nil {
		writeError(w, http.StatusNotImplemented, "manager handoff rating is not configured")
		return
	}
	var req struct {
		ID      string `json:"id"`
		Verdict string `json:"verdict"`
		WhyNot  string `json:"why_not"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `send {"id":"H42","verdict":"agree"}`)
		return
	}
	id := strings.TrimSpace(req.ID)
	verdict := strings.TrimSpace(req.Verdict)
	if id == "" || verdict == "" {
		writeError(w, http.StatusBadRequest, `send {"id":"H42","verdict":"agree"}`)
		return
	}
	res, err := cfg.ManagerRateHandoff(id, verdict, strings.TrimSpace(req.WhyNot), pairedDevice(r))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager handoff rate: %v", err)
		writeError(w, http.StatusInternalServerError, "could not rate handoff")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) managerDecisions(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerDecisions == nil {
		writeJSON(w, http.StatusOK, ManagerDecisionsResponse{Decisions: []todo.DecisionRecord{}})
		return
	}
	q := ManagerDecisionsQuery{
		Project: strings.TrimSpace(r.URL.Query().Get("project")),
		Limit:   100,
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if strings.EqualFold(raw, "all") || raw == "0" {
			q.Limit = 0
		} else if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			q.Limit = n
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			q.Days = n
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("unrated")); raw == "1" || strings.EqualFold(raw, "true") {
		q.Unrated = true
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("answers")); raw == "1" || strings.EqualFold(raw, "true") {
		q.IncludeAnswers = true
	}
	res, err := cfg.ManagerDecisions(q)
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager decisions: %v", err)
		writeError(w, http.StatusInternalServerError, "could not read decision history")
		return
	}
	if res.Decisions == nil {
		res.Decisions = []todo.DecisionRecord{}
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) managerRateDecision(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerRateDecision == nil {
		writeError(w, http.StatusNotImplemented, "manager decision rating is not configured")
		return
	}
	var req struct {
		Project string `json:"project"`
		Seq     uint64 `json:"seq"`
		Verdict string `json:"verdict"`
		WhyNot  string `json:"why_not"`
		Pick    string `json:"pick"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `send {"project":"dev","seq":1,"verdict":"agree"}`)
		return
	}
	project := strings.TrimSpace(req.Project)
	verdict := strings.TrimSpace(req.Verdict)
	if project == "" || req.Seq == 0 || verdict == "" {
		writeError(w, http.StatusBadRequest, `send {"project":"dev","seq":1,"verdict":"agree"}`)
		return
	}
	res, err := cfg.ManagerRateDecision(project, req.Seq, verdict, strings.TrimSpace(req.WhyNot), strings.TrimSpace(req.Pick), pairedDevice(r))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager decision rate: %v", err)
		writeError(w, http.StatusInternalServerError, "could not rate decision")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cfg Config) managerSetPolicy(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerSetPolicy == nil {
		writeError(w, http.StatusNotImplemented, "manager hand-on policy is not configured")
		return
	}
	var req struct {
		RequireCards *bool `json:"require_cards"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.RequireCards == nil {
		writeError(w, http.StatusBadRequest, `send {"require_cards":true|false}`)
		return
	}
	pol, err := cfg.ManagerSetPolicy(*req.RequireCards, pairedDevice(r))
	if err != nil {
		var ref Refused
		if errorAsRefused(err, &ref) {
			writeError(w, ref.Code, ref.Err.Error())
			return
		}
		log.Printf("dev serve: manager hand-on policy: %v", err)
		writeError(w, http.StatusInternalServerError, "could not update hand-on policy")
		return
	}
	writeJSON(w, http.StatusOK, pol)
}

func (cfg Config) clearCheck(w http.ResponseWriter, _ *http.Request) {
	if cfg.ClearCheck == nil {
		writeError(w, http.StatusNotImplemented, "manager clear is not configured")
		return
	}
	check, err := cfg.ClearCheck()
	if err != nil {
		act(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, check)
}

// managerClear starts the one fixed clear: nothing of the request goes into it.
func (cfg Config) managerClear(w http.ResponseWriter, _ *http.Request) {
	if cfg.ManagerClear == nil {
		writeError(w, http.StatusNotImplemented, "manager clear is not configured")
		return
	}
	act(w, cfg.ManagerClear())
}

// clearPicked answers r when its answer picks the manager's clear or ClearPick refuses it, reporting it done.
func (cfg Config) clearPicked(w http.ResponseWriter, r *http.Request, boss string, id int, question, answer string) bool {
	if cfg.ClearPick == nil {
		return false
	}
	started, err := cfg.ClearPick(boss, id, question, answer, passes(cfg.ManagerSendGuard, r))
	switch {
	case err != nil:
		act(w, err)
	case started:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true, "clearing": true})
	default:
		return false
	}
	return true
}

func errorAsRefused(err error, out *Refused) bool {
	if r, ok := err.(Refused); ok {
		*out = r
		return true
	}
	type unwrapper interface{ Unwrap() error }
	for err != nil {
		if r, ok := err.(Refused); ok {
			*out = r
			return true
		}
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}
