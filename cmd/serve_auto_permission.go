package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/todo"
)

const autoPermSocket = "auto-mode.sock"

type botAutoPendingPermission struct {
	Kind          string                    `json:"kind"`
	Project       string                    `json:"project"`
	Boss          string                    `json:"boss,omitempty"`
	Session       string                    `json:"session"`
	Agent         string                    `json:"agent,omitempty"`
	Tool          string                    `json:"tool"`
	Nonce         string                    `json:"nonce"`
	Key           string                    `json:"key"`
	CommandSHA256 string                    `json:"command_sha256,omitempty"`
	Held          bool                      `json:"held,omitempty"`
	Title         string                    `json:"title,omitempty"`
	Head          string                    `json:"head,omitempty"`
	Body          string                    `json:"body,omitempty"`
	Note          string                    `json:"note,omitempty"`
	Command       string                    `json:"command,omitempty"`
	File          string                    `json:"file,omitempty"`
	URL           string                    `json:"url,omitempty"`
	Cwd           string                    `json:"cwd,omitempty"`
	OpenedAt      int64                     `json:"opened_at,omitempty"`
	DeniesAt      int64                     `json:"denies_at,omitempty"`
	Options       []auto.AllowedPermOption  `json:"options,omitempty"`
	Questions     []auto.PermissionQuestion `json:"questions,omitempty"`
}

type autoPermPendingReq struct {
	Project string `json:"project,omitempty"`
	BotID   string `json:"bot_id,omitempty"`
}

type autoPermPendingResp struct {
	Active           bool                       `json:"active"`
	Until            time.Time                  `json:"until,omitempty"`
	BotID            string                     `json:"bot_id,omitempty"`
	StoppedCode      string                     `json:"stopped_code,omitempty"`
	StoppedReason    string                     `json:"stopped_reason,omitempty"`
	Permissions      []botAutoPendingPermission `json:"permissions"`
	PermissionsError string                     `json:"permissions_error,omitempty"`
}

type autoPermDecideReq struct {
	Project       string                `json:"project"`
	Kind          string                `json:"kind,omitempty"`
	Session       string                `json:"session"`
	Nonce         string                `json:"nonce"`
	Key           string                `json:"key"`
	CommandSHA256 string                `json:"command_sha256,omitempty"`
	Option        int                   `json:"option,omitempty"`
	Decision      string                `json:"decision,omitempty"`
	Picks         []auto.PermissionPick `json:"picks,omitempty"`
	Reason        string                `json:"reason"`
	BotID         string                `json:"bot_id,omitempty"`
	RequestID     string                `json:"request_id"`
}

type autoPermDecideResp struct {
	OK         bool   `json:"ok"`
	Idempotent bool   `json:"idempotent,omitempty"`
	Kind       string `json:"kind"`
	Project    string `json:"project"`
	Session    string `json:"session"`
	Nonce      string `json:"nonce"`
	Key        string `json:"key"`
	Tool       string `json:"tool,omitempty"`
	Option     int    `json:"option,omitempty"`
	Pick       string `json:"pick"`
	Reason     string `json:"reason"`
	BotID      string `json:"bot_id"`
	Action     string `json:"action"`
	RequestID  string `json:"request_id"`
	Result     string `json:"result"`
	Error      string `json:"error,omitempty"`
}

type autoPermEscalateReq struct {
	Project       string `json:"project"`
	Kind          string `json:"kind,omitempty"`
	Session       string `json:"session"`
	Nonce         string `json:"nonce"`
	Key           string `json:"key"`
	CommandSHA256 string `json:"command_sha256,omitempty"`
	Tool          string `json:"tool,omitempty"`
	BotID         string `json:"bot_id,omitempty"`
	Reason        string `json:"reason"`
}

type autoPermEscalateResp struct {
	OK        bool   `json:"ok"`
	Escalated bool   `json:"escalated"`
	Kind      string `json:"kind"`
	Project   string `json:"project"`
	Session   string `json:"session"`
	Nonce     string `json:"nonce"`
	Key       string `json:"key"`
}

type autoPermRPCError struct {
	Exit    int    `json:"exit"`
	Code    string `json:"code,omitempty"`
	Message string `json:"error"`
}

func (e autoPermRPCError) Error() string { return e.Message }

// autoPermService executes Auto Mode V2 permission and question replies exclusively through dev serve's dialogs/questions path.
type autoPermService struct {
	dialogs      *dialogs
	questions    *pageQuestions
	dir          string
	now          func() time.Time
	openStore    func() (auto.Store, error)
	loadProjects func() ([]config.Project, error)
	loadProject  func(string) (config.Project, error)
	onReady      func()
}

func newAutoPermService(d *dialogs, q *pageQuestions, dir string) *autoPermService {
	return &autoPermService{
		dialogs:      d,
		questions:    q,
		dir:          dir,
		now:          time.Now,
		openStore:    auto.Open,
		loadProjects: todo.BotProjects,
		loadProject:  todo.BotProject,
	}
}

func (s *autoPermService) run(ctx context.Context, actions *atomic.Int64) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		log.Printf("dev serve: auto-mode socket dir: %v", err)
		return
	}
	if s.questions != nil {
		for {
			ownCtx, release, ok := s.questions.waitOwnership(ctx)
			if !ok {
				return
			}
			serveCtx, cancelServe := context.WithCancel(ctx)
			stopAfter := context.AfterFunc(ownCtx, cancelServe)
			s.serveSocket(serveCtx, actions)
			stopAfter()
			cancelServe()
			release()
			if ctx.Err() != nil {
				return
			}
		}
	}
	// Standalone mode (no pageQuestions broker): share questions.lock directly so two dev serves never split ownership.
	lockFile, err := os.OpenFile(filepath.Join(s.dir, pageask.LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		log.Printf("dev serve: auto-mode lock: %v", err)
		return
	}
	defer func() { _ = lockFile.Close() }()
	for {
		err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			log.Printf("dev serve: auto-mode flock: %v", err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	s.serveSocket(ctx, actions)
}

func (s *autoPermService) serveSocket(ctx context.Context, actions *atomic.Int64) {
	sockPath := filepath.Join(s.dir, autoPermSocket)
	if err := os.Remove(sockPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("dev serve: remove stale auto-mode socket: %v", err)
		return
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		log.Printf("dev serve: listen auto-mode socket: %v", err)
		return
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		log.Printf("dev serve: chmod auto-mode socket: %v", err)
		return
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	srv := &http.Server{
		Handler:           s.handler(actions),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	if s.onReady != nil {
		s.onReady()
	}
	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		<-srvCtx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownWait)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("dev serve: auto-mode socket serve: %v", err)
	}
	cancelSrv()
	<-shutDone
}

func (s *autoPermService) handler(actions *atomic.Int64) http.Handler {
	mux := http.NewServeMux()
	wrap := func(mutate bool, fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if mutate && actions != nil {
				actions.Add(1)
				defer actions.Add(-1)
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("POST /pending", wrap(false, s.handlePendingHTTP))
	mux.HandleFunc("POST /decide", wrap(true, s.handleDecideHTTP))
	mux.HandleFunc("POST /escalate", wrap(true, s.handleEscalateHTTP))
	return mux
}

func writeRPCJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRPCErr(w http.ResponseWriter, httpCode, exit int, errCode string, err error) {
	writeRPCJSON(w, httpCode, autoPermRPCError{Exit: exit, Code: errCode, Message: err.Error()})
}

func (s *autoPermService) handlePendingHTTP(w http.ResponseWriter, r *http.Request) {
	var req autoPermPendingReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeRPCErr(w, http.StatusBadRequest, 2, "", err)
		return
	}
	resp, rpcErr := s.pending(req)
	if rpcErr != nil {
		writeRPCJSON(w, http.StatusForbidden, rpcErr)
		return
	}
	writeRPCJSON(w, http.StatusOK, resp)
}

func rpcErrHTTPStatus(exit int) int {
	switch exit {
	case 1:
		return http.StatusInternalServerError
	case 2:
		return http.StatusBadRequest
	default:
		return http.StatusForbidden
	}
}

func (s *autoPermService) handleDecideHTTP(w http.ResponseWriter, r *http.Request) {
	var req autoPermDecideReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeRPCErr(w, http.StatusBadRequest, 2, "", err)
		return
	}
	resp, rpcErr := s.decide(req)
	if rpcErr != nil {
		writeRPCJSON(w, rpcErrHTTPStatus(rpcErr.Exit), rpcErr)
		return
	}
	writeRPCJSON(w, http.StatusOK, resp)
}

func (s *autoPermService) handleEscalateHTTP(w http.ResponseWriter, r *http.Request) {
	var req autoPermEscalateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeRPCErr(w, http.StatusBadRequest, 2, "", err)
		return
	}
	resp, rpcErr := s.escalate(req)
	if rpcErr != nil {
		writeRPCJSON(w, rpcErrHTTPStatus(rpcErr.Exit), rpcErr)
		return
	}
	writeRPCJSON(w, http.StatusOK, resp)
}

func (s *autoPermService) pending(req autoPermPendingReq) (autoPermPendingResp, *autoPermRPCError) {
	now := s.now()
	store, err := s.openStore()
	if err != nil {
		return autoPermPendingResp{}, &autoPermRPCError{Exit: 1, Message: err.Error()}
	}
	st, err := store.Read()
	if err != nil {
		return autoPermPendingResp{}, &autoPermRPCError{Exit: 1, Message: err.Error()}
	}
	botID := strings.TrimSpace(req.BotID)
	filterProject := strings.TrimSpace(req.Project)
	if err := auto.CheckStateActive(st, botID, now); err != nil {
		var ge auto.GateError
		code := ""
		if errors.As(err, &ge) {
			code = ge.Code
		}
		_ = store.RecordStopped(auto.AuditEntry{
			At:       now,
			Kind:     auto.KindPermission,
			Project:  filterProject,
			BotID:    botID,
			GateCode: code,
			Reason:   err.Error(),
			Source:   "pending",
		})
		return autoPermPendingResp{
			Active:        false,
			StoppedCode:   code,
			StoppedReason: err.Error(),
			Permissions:   []botAutoPendingPermission{},
		}, nil
	}

	projects, err := s.loadProjects()
	if err != nil {
		return autoPermPendingResp{}, mapBotReadRPCErr(err)
	}
	allowedProjects := map[string]config.Project{}
	if filterProject != "" {
		p, ok := config.Find(projects, filterProject)
		if !ok {
			return autoPermPendingResp{}, &autoPermRPCError{Exit: 3, Code: botErrForbiddenProject, Message: todo.ErrUnknownBotProject.Error()}
		}
		if gerr := auto.CheckProjectPermission(p); gerr != nil {
			var ge auto.GateError
			code := ""
			if errors.As(gerr, &ge) {
				code = ge.Code
			}
			_ = store.RecordStopped(auto.AuditEntry{
				At:       now,
				Kind:     auto.KindPermission,
				Project:  p.Name,
				BotID:    botID,
				GateCode: code,
				Reason:   gerr.Error(),
				Source:   "pending",
			})
			return autoPermPendingResp{}, &autoPermRPCError{Exit: 3, Code: code, Message: gerr.Error()}
		}
		allowedProjects[p.Name] = p
	} else {
		for _, p := range projects {
			if p.AutoModeEnabled() && p.AutoMode.Permission {
				allowedProjects[p.Name] = p
			}
		}
	}

	if len(allowedProjects) == 0 {
		return autoPermPendingResp{Active: true, Until: st.Until, BotID: st.BotID, Permissions: []botAutoPendingPermission{}}, nil
	}

	live, lerr := s.dialogs.list()
	if lerr != nil && len(live) == 0 {
		return autoPermPendingResp{}, &autoPermRPCError{Exit: 1, Message: lerr.Error()}
	}
	permErr := ""
	if lerr != nil {
		permErr = lerr.Error()
	}

	byProject := map[string][]auto.PermissionDialog{}
	for _, d := range live {
		if _, ok := allowedProjects[d.Project]; !ok {
			continue
		}
		byProject[d.Project] = append(byProject[d.Project], toAutoPermDialog(d))
	}

	out := make([]botAutoPendingPermission, 0)
	for name, dlgs := range byProject {
		p := allowedProjects[name]
		passed, err := store.FilterPendingPermissions(p, botID, dlgs, now)
		if err != nil {
			return autoPermPendingResp{}, &autoPermRPCError{Exit: 1, Message: err.Error()}
		}
		for _, d := range passed {
			out = append(out, toPendingPermissionView(d))
		}
	}
	return autoPermPendingResp{
		Active:           true,
		Until:            st.Until,
		BotID:            st.BotID,
		Permissions:      out,
		PermissionsError: permErr,
	}, nil
}

func (s *autoPermService) decide(req autoPermDecideReq) (autoPermDecideResp, *autoPermRPCError) {
	now := s.now()
	store, err := s.openStore()
	if err != nil {
		return autoPermDecideResp{}, &autoPermRPCError{Exit: 1, Message: err.Error()}
	}
	p, err := s.loadProject(strings.TrimSpace(req.Project))
	if err != nil {
		return autoPermDecideResp{}, mapBotReadRPCErr(err)
	}
	permReq := auto.PermissionDecideRequest{
		Kind:          strings.TrimSpace(req.Kind),
		Session:       strings.TrimSpace(req.Session),
		Nonce:         strings.TrimSpace(req.Nonce),
		Key:           strings.TrimSpace(req.Key),
		CommandSHA256: strings.TrimSpace(req.CommandSHA256),
		Option:        req.Option,
		Decision:      strings.TrimSpace(req.Decision),
		Picks:         req.Picks,
		Reason:        req.Reason,
		BotID:         strings.TrimSpace(req.BotID),
		RequestID:     req.RequestID,
	}

	store = store.WithClock(s.now).WithProjectLoader(s.loadProject)
	res, err := store.DecidePermission(p, permReq, func(botID string, checkActive func() error) (auto.PermissionExecResult, error) {
		return s.executeThroughServe(p, permReq, botID, checkActive)
	}, now)
	if err != nil {
		if errors.Is(err, auto.ErrRequestIDConflict) {
			return autoPermDecideResp{}, &autoPermRPCError{Exit: 3, Code: botErrRequestIDConflict, Message: err.Error()}
		}
		var ge auto.GateError
		if errors.As(err, &ge) {
			return autoPermDecideResp{}, &autoPermRPCError{Exit: 3, Code: ge.Code, Message: err.Error()}
		}
		var ref serve.Refused
		if errors.As(err, &ref) {
			exit := 3
			if ref.Code == http.StatusBadRequest {
				exit = 2
			}
			return autoPermDecideResp{}, &autoPermRPCError{Exit: exit, Message: err.Error()}
		}
		return autoPermDecideResp{}, &autoPermRPCError{Exit: 1, Message: err.Error()}
	}

	return autoPermDecideResp{
		OK:         true,
		Idempotent: res.Idempotent,
		Kind:       res.Receipt.Kind,
		Project:    res.Receipt.Project,
		Session:    res.Receipt.Session,
		Nonce:      res.Receipt.Nonce,
		Key:        res.Receipt.Key,
		Tool:       res.Receipt.Tool,
		Option:     res.Receipt.Option,
		Pick:       res.Receipt.Pick,
		Reason:     res.Receipt.Reason,
		BotID:      res.Receipt.BotID,
		Action:     res.Receipt.Action,
		RequestID:  res.Receipt.RequestID,
		Result:     res.Receipt.Result,
		Error:      res.Receipt.Error,
	}, nil
}

func (s *autoPermService) executeThroughServe(p config.Project, req auto.PermissionDecideRequest, botID string, checkActive func() error) (auto.PermissionExecResult, error) {
	autoDevice := &openbot.Device{
		ID:    "auto:" + botID,
		Label: "AUTO (" + botID + ")",
	}
	var liveGateErr error
	may := func() bool {
		if err := checkActive(); err != nil {
			liveGateErr = err
			return false
		}
		return true
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		if len(req.Picks) > 0 {
			kind = auto.KindQuestion
		} else {
			kind = auto.KindPermission
		}
	}

	var (
		liveTool   string
		liveCmdSHA string
		liveOpt    int
		livePick   string
		liveAction string
		replyRes   serve.DialogReplyResult
		replyErr   error
	)

	if kind == auto.KindQuestion {
		picks := make([]pageask.Pick, len(req.Picks))
		for i, pk := range req.Picks {
			picks[i] = pageask.Pick{Options: pk.Options, Text: pk.Text}
		}
		qreq := serve.QuestionReply{
			Session:  req.Session,
			Nonce:    req.Nonce,
			Key:      req.Key,
			Picks:    picks,
			Terminal: false,
		}
		checkLive := func(liveDlg serve.LiveDialog) error {
			if liveDlg.Project != p.Name {
				return auto.GateError{Code: auto.GateProjectDisabled, Message: "dialog project does not match target project"}
			}
			ad := toAutoPermDialog(liveDlg)
			if err := auto.CheckPermissionDialog(ad); err != nil {
				return err
			}
			if len(liveDlg.Questions) == 0 {
				return auto.GateError{Code: auto.GateInvalidChoice, Message: "target dialog is not a question form"}
			}
			liveTool = liveDlg.Tool
			livePick = summarizeAutoPicks(liveDlg, picks)
			liveAction = auto.ActionQuestionAnswer
			return nil
		}
		replyRes, replyErr = routeQuestionReplyChecked(s.dialogs, s.questions, qreq, autoDevice, may, checkLive)
	} else {
		dreq := serve.DialogReply{
			Session:       req.Session,
			Nonce:         req.Nonce,
			Key:           req.Key,
			CommandSHA256: req.CommandSHA256,
			Option:        req.Option,
			Confirmed:     false,
			Terminal:      false,
		}
		checkLive := func(liveDlg serve.LiveDialog, replyReq *serve.DialogReply) error {
			if liveDlg.Project != p.Name {
				return auto.GateError{Code: auto.GateProjectDisabled, Message: "dialog project does not match target project"}
			}
			ad := toAutoPermDialog(liveDlg)
			if err := auto.CheckPermissionDialog(ad); err != nil {
				return err
			}
			if len(liveDlg.Questions) > 0 {
				return auto.GateError{Code: auto.GateInvalidChoice, Message: "target dialog is a question form, not a permission prompt"}
			}
			opt, dec, err := auto.ResolvePermissionOption(ad, req.Option, req.Decision)
			if err != nil {
				return err
			}
			replyReq.Option = opt.Num
			replyReq.Confirmed = false
			liveTool = liveDlg.Tool
			liveCmdSHA = liveDlg.CommandSHA256
			liveOpt = opt.Num
			livePick = opt.Label
			if dec == auto.DecisionDeny {
				liveAction = auto.ActionPermissionDeny
			} else {
				liveAction = auto.ActionPermissionAllowOnce
			}
			return nil
		}
		replyRes, replyErr = s.dialogs.replyChecked(dreq, autoDevice, may, checkLive)
	}

	if liveGateErr != nil {
		return auto.PermissionExecResult{Committed: false, Tool: liveTool, Action: liveAction}, liveGateErr
	}
	committed := replyRes.Result == serve.ReplySent || replyRes.Result == pageask.Sent || replyRes.Result == serve.ReplyOpen || replyRes.Result == pageask.Unknown
	if replyErr != nil {
		return auto.PermissionExecResult{
			Committed:     committed,
			Result:        replyRes.Result,
			Tool:          liveTool,
			CommandSHA256: liveCmdSHA,
			Option:        liveOpt,
			Pick:          livePick,
			Action:        liveAction,
		}, replyErr
	}
	if !committed {
		return auto.PermissionExecResult{
			Committed: false,
			Result:    replyRes.Result,
			Tool:      liveTool,
			Action:    liveAction,
		}, auto.GateError{Code: auto.GateDialogChanged, Message: "dialog changed or is no longer open (" + replyRes.Result + ")"}
	}
	return auto.PermissionExecResult{
		Committed:     true,
		Result:        replyRes.Result,
		Tool:          liveTool,
		CommandSHA256: liveCmdSHA,
		Option:        liveOpt,
		Pick:          livePick,
		Action:        liveAction,
	}, nil
}

func (s *autoPermService) escalate(req autoPermEscalateReq) (autoPermEscalateResp, *autoPermRPCError) {
	now := s.now()
	store, err := s.openStore()
	if err != nil {
		return autoPermEscalateResp{}, &autoPermRPCError{Exit: 1, Message: err.Error()}
	}
	p, err := s.loadProject(strings.TrimSpace(req.Project))
	if err != nil {
		return autoPermEscalateResp{}, mapBotReadRPCErr(err)
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = auto.KindPermission
	}
	escReq := auto.PermissionEscalateRequest{
		Kind:          kind,
		Session:       strings.TrimSpace(req.Session),
		Nonce:         strings.TrimSpace(req.Nonce),
		Key:           strings.TrimSpace(req.Key),
		CommandSHA256: strings.TrimSpace(req.CommandSHA256),
		Tool:          strings.TrimSpace(req.Tool),
		BotID:         strings.TrimSpace(req.BotID),
		Reason:        req.Reason,
	}
	if err := store.EscalatePermission(p, escReq, now); err != nil {
		var ge auto.GateError
		if errors.As(err, &ge) {
			return autoPermEscalateResp{}, &autoPermRPCError{Exit: 3, Code: ge.Code, Message: err.Error()}
		}
		return autoPermEscalateResp{}, &autoPermRPCError{Exit: 2, Message: err.Error()}
	}
	return autoPermEscalateResp{
		OK:        true,
		Escalated: true,
		Kind:      kind,
		Project:   p.Name,
		Session:   escReq.Session,
		Nonce:     escReq.Nonce,
		Key:       escReq.Key,
	}, nil
}

func mapBotReadRPCErr(err error) *autoPermRPCError {
	if errors.Is(err, todo.ErrUnknownBotProject) {
		return &autoPermRPCError{Exit: 3, Code: botErrForbiddenProject, Message: err.Error()}
	}
	return &autoPermRPCError{Exit: 1, Message: err.Error()}
}

func toAutoPermDialog(d serve.LiveDialog) auto.PermissionDialog {
	ad := auto.PermissionDialog{
		Session:       d.Session,
		Project:       d.Project,
		Boss:          d.Boss,
		Agent:         d.Agent,
		Tool:          d.Tool,
		Nonce:         d.Nonce,
		Key:           d.Key,
		Title:         d.Title,
		Command:       d.Command,
		CommandSHA256: d.CommandSHA256,
		File:          d.File,
		URL:           d.URL,
		Cwd:           d.Cwd,
		Head:          d.Head,
		Body:          d.Body,
		Note:          d.Note,
		Tabs:          d.Tabs,
		OpenedAt:      d.OpenedAt,
		DeniesAt:      d.DeniesAt,
		ReadOnly:      d.ReadOnly,
		NoRight:       d.NoRight,
		Cut:           d.Cut,
		Answered:      d.Answered,
		Unseen:        d.Unseen,
		Held:          d.Held,
		GotoCmd:       d.GotoCmd,
	}
	for _, o := range d.Options {
		ad.Options = append(ad.Options, auto.PermissionOption{
			Num:       o.Num,
			Label:     o.Label,
			Desc:      o.Desc,
			Permanent: o.Permanent,
			Keeps:     o.Keeps,
		})
	}
	for _, q := range d.Questions {
		aq := auto.PermissionQuestion{
			Question: q.Question,
			Header:   q.Header,
			Multi:    q.Multi,
			NoText:   q.NoText,
		}
		for _, o := range q.Options {
			aq.Options = append(aq.Options, auto.PermissionQuestionOption{
				Label:       o.Label,
				Desc:        o.Desc,
				Preview:     o.Preview,
				Recommended: o.Recommended,
			})
		}
		ad.Questions = append(ad.Questions, aq)
	}
	return ad
}

func toPendingPermissionView(d auto.PermissionDialog) botAutoPendingPermission {
	return botAutoPendingPermission{
		Kind:          d.Kind(),
		Project:       d.Project,
		Boss:          d.Boss,
		Session:       d.Session,
		Agent:         d.Agent,
		Tool:          d.Tool,
		Nonce:         d.Nonce,
		Key:           d.Key,
		CommandSHA256: d.CommandSHA256,
		Held:          d.Held,
		Title:         d.Title,
		Head:          d.Head,
		Body:          d.Body,
		Note:          d.Note,
		Command:       d.Command,
		File:          d.File,
		URL:           d.URL,
		Cwd:           d.Cwd,
		OpenedAt:      d.OpenedAt,
		DeniesAt:      d.DeniesAt,
		Options:       auto.AllowedPermissionOptions(d),
		Questions:     d.Questions,
	}
}

func summarizeAutoPicks(d serve.LiveDialog, picks []pageask.Pick) string {
	var parts []string
	for i, pk := range picks {
		var ans []string
		for _, idx := range pk.Options {
			if i < len(d.Questions) && idx >= 0 && idx < len(d.Questions[i].Options) {
				ans = append(ans, d.Questions[i].Options[idx].Label)
			}
		}
		if t := strings.TrimSpace(pk.Text); t != "" {
			ans = append(ans, t)
		}
		if len(ans) > 0 {
			parts = append(parts, strings.Join(ans, ", "))
		}
	}
	return strings.Join(parts, " | ")
}

func autoPermHTTPClient(dir string) *http.Client {
	sockPath := filepath.Join(dir, autoPermSocket)
	return &http.Client{
		Timeout: 25 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
}

func autoPermNoServe(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EINVAL)
}

func callAutoPermRPC[Req, Resp any](dir, path string, req Req) (Resp, error) {
	var out Resp
	body, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	httpResp, err := autoPermHTTPClient(dir).Post("http://unix"+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	defer func() { _ = httpResp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 2<<20))
	if err != nil {
		return out, err
	}
	if httpResp.StatusCode != http.StatusOK {
		var rpcErr autoPermRPCError
		if json.Unmarshal(raw, &rpcErr) == nil && rpcErr.Message != "" {
			if rpcErr.Exit == 0 {
				rpcErr.Exit = 1
			}
			return out, rpcErr
		}
		return out, fmt.Errorf("dev serve auto-mode (%d): %s", httpResp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}
