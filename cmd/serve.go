package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/screen"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/serve/web"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/stateclean"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func newServeCmd() *cobra.Command {
	var addr string
	var install, uninstall, awake, testMode bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve the board to the phone page over HTTP",
		Long: fmt.Sprintf(`Serve every dev boss's to do list, as dev todo --all --json has it, to a page on the phone: GET /v1/health,
GET /v1/board, GET /v1/events (the board changed: an event stream), POST /v1/pair, and POST /v1/answer, /v1/done, /v1/start and /v1/doing, which answer, tick, start and mark in progress or end it as dev todo answer --question, done --text, start and doing do ("Clear it" on dev's own offer to clear the manager, from a device paired for the manager, starts that clear instead). It listens on the Mac's tailnet address (100.64.0.0/10) when it has one, else on its private LAN
address, port %d; --addr takes a loopback, tailnet or private LAN ip:port, never 0.0.0.0, :: or a public
address. Plain HTTP. /v1/board, /v1/events and the answer, done, start and doing POSTs need a paired device, on a
loopback address too: dev serve pair. There a request a browser marks as another origin's (Sec-Fetch-Site, Origin) is
refused as well.`, serve.DefaultPort),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if testMode {
				if install || uninstall {
					return errors.New("--test cannot be used with --install or --uninstall")
				}
				return runServeTest(cmd.Context(), addr, cmd.OutOrStdout(), cmd.ErrOrStderr())
			}
			if install || uninstall {
				if err := refuseCodexManager(tmux.New(), "dev serve"); err != nil {
					return err
				}
				return launchAgent(cmd.OutOrStdout(), install, addr, awake)
			}
			ap, kind, err := bind(addr)
			if err != nil {
				return err
			}
			dir, err := authDir()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			// After a reload the caffeinate started before it still waits on this pid, and the alive lock it kept is open
			reloaded, pid := reexecMarker(os.Getenv(envServeReexec), os.Getpid())
			kept := 0
			if v := os.Getenv(selfreload.EnvKept); v != "" {
				if kept, err = strconv.Atoi(v); err != nil {
					return fmt.Errorf("%s=%q: %w", selfreload.EnvKept, v, err)
				}
			}
			for _, k := range []string{envServeReexec, selfreload.EnvKept} {
				if err := os.Unsetenv(k); err != nil {
					return err
				}
			}
			// Before the listen, so a dev boss sees this one starting
			alive, err := serve.Alive(dir)
			if err != nil {
				return err
			}
			defer func() { _ = alive.Close() }()
			if os.Getenv(envStartFd) == "3" && alive.Fd() != 3 { // the dev boss's start lock: one holds now
				_ = os.NewFile(3, "start").Close()
			}
			if err := os.Unsetenv(envStartFd); err != nil {
				return err
			}
			if reloaded && kept > 2 {
				closeKept(kept, alive, cmd.ErrOrStderr())
			}
			given, err := serve.GivePairIDs(dir)
			if err != nil {
				return fmt.Errorf("giving paired devices a pair_id: %w", err)
			}
			if given > 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "dev serve: gave %d paired device(s) a pair_id\n", given)
			}
			socket, err := tmuxEnvSocket()
			if err != nil {
				return err
			}
			ln, err := net.Listen("tcp", ap.String())
			if err != nil {
				return err
			}
			forget, err := serve.RecordAddr(dir, netip.AddrPortFrom(ap.Addr(), uint16(ln.Addr().(*net.TCPAddr).Port)), reloaded, socket)
			if err != nil {
				_ = ln.Close()
				return err
			}
			defer func() {
				if err := forget(); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev serve: its address record stays: "+err.Error())
				}
			}()
			out := cmd.OutOrStdout()
			where, device := "on the phone", "a phone"
			if kind == serve.Loopback {
				where, device = "in a browser on this Mac (a phone can't reach it)", "a browser"
			}
			fmt.Fprintln(out, "dev serve: open http://"+ln.Addr().String()+"/ "+where)
			switch {
			case reloaded && awakeAlive(pid):
				caffeinate.Store(int64(pid))
				go watchAwake(pid, cmd.ErrOrStderr())
			case awake:
				if err := keepAwake(out, cmd.ErrOrStderr()); err != nil {
					return err
				}
			}
			if kind == serve.LAN {
				fmt.Fprintln(out, "⚠ "+serve.LANNotice)
			}
			fmt.Fprintln(out, "pair "+device+": dev serve pair")
			// Off the serving path: a hung tmux server must not hold up the page
			go func() {
				if _, err := tmux.New().Run("list-sessions"); tmux.IsNoServer(err) {
					fmt.Fprintln(cmd.ErrOrStderr(), "⚠ dev serve: no tmux server running: the board stays empty until it starts")
				}
			}()
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			stderr := cmd.ErrOrStderr()
			if filepath.Base(socket) == "default" && os.Getenv(agent.ProofEnv) != "1" {
				ctx, cancel := context.WithCancel(cmd.Context())
				defer cancel()
				go serveCloseList(ctx, stderr)
			}
			o := selfreload.Options{Exe: exe, Own: selfreload.Version(), Tmux: tmux.New(), Keep: alive, // no dev boss sees none running meanwhile
				Warn: func(err error) { fmt.Fprintln(stderr, "⚠ dev serve: "+err.Error()) }}
			bound := ln.Addr().(*net.TCPAddr).AddrPort()
			args := func() ([]string, error) { return reexecArgs(os.Args, addr, bound, ownIP(bound.Addr())) }
			return serveReloading(cmd.Context(), ln, serveConfig(stderr, dir, kind), o, args, out, stderr)
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "the ip:port to listen on: loopback, tailnet or private LAN")
	cmd.Flags().Bool("require-auth", false, "does nothing: every address needs pairing") // a launchd agent of an older dev has it
	_ = cmd.Flags().MarkHidden("require-auth")
	cmd.Flags().BoolVar(&install, "install", false, "write a launchd agent that runs dev serve (with --addr) at login, and print the launchctl line to start it")
	cmd.Flags().BoolVar(&uninstall, "uninstall", false, "remove dev serve's launchd agent")
	cmd.Flags().BoolVar(&awake, "awake", runtime.GOOS == "darwin", "keep the Mac from sleeping while serving, on mains power (caffeinate -s)")
	cmd.Flags().BoolVar(&testMode, "test", false, "run an isolated test server on loopback (never port 8417) with fresh data, its own tmux server, and no pairing")
	cmd.MarkFlagsMutuallyExclusive("install", "uninstall")
	cmd.MarkFlagsMutuallyExclusive("uninstall", "addr")
	cmd.MarkFlagsMutuallyExclusive("uninstall", "awake")
	cmd.MarkFlagsMutuallyExclusive("test", "install")
	cmd.MarkFlagsMutuallyExclusive("test", "uninstall")
	cmd.AddCommand(newServePairCmd(), newServeUnpairCmd(), newServeAnswersCmd(), newServeQuestionsCmd(), newServeApprovalsCmd(), newServePushCmd(), newServeRatesCmd(), newServeAutoModeCmd(), newServeDevicesCmd(), newServeOldFilesCmd(time.Now))
	return cmd
}

func newServePairCmd() *cobra.Command {
	var popup bool
	var scope string
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Print a one-time code that pairs a phone or a browser with dev serve",
		Long: fmt.Sprintf(`Print the URL to open on the phone or in a browser on this Mac and a one-time code to enter there, valid %d
minutes and once (5 wrong codes or a new dev serve pair void it): the running dev serve then sets that browser's session
cookie. The URL is the address the running dev serve listens on (with several, each of them: the code works on any);
when that is loopback only, pair also says how to restart dev serve for a phone. A cookie holds for one browser and
address; a device paired under a name another has takes its place. Errors when dev serve is not running. Refused in an agent's session and outside a terminal: only the user pairs.

--popup, from the manager's coordinator pane only, opens dev serve pair in a popup on the user's client showing the
manager, for the user's latest prompt there, once a prompt: the code shows only in the popup, never in this
command's output.`, int(serve.CodeTTL.Minutes())),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if popup {
				return pairPopup(cmd.OutOrStdout())
			}
			var ack *os.File
			var device func() (string, error)
			newCode := serve.NewScopedCode
			if path := os.Getenv(pairGuard); path != "" {
				var err error
				if ack, err = openAck(path); err != nil {
					return err
				}
				newCode = func(dir string, scopes []string, now time.Time) (string, error) {
					code, lookup, err := serve.NewTrackedCode(dir, scopes, now)
					device = lookup
					return code, err
				}
			}
			phone, err := servePairWithOpts(cmd.OutOrStdout(), scope, newCode)
			if ack != nil {
				if err = errors.Join(err, writeAck(ack, phone, err)); err == nil {
					return waitForPair(cmd.InOrStdin(), cmd.OutOrStdout(), device)
				}
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&popup, "popup", false, "from the manager: show the code in a popup on the user's client, not here")
	cmd.Flags().StringVar(&scope, "scope", "manager", "session scope(s): board, manager, or all")
	cmd.Flags().Bool("local", false, "does nothing: the code covers this Mac's board") // older texts name it
	_ = cmd.Flags().MarkHidden("local")
	return cmd
}

// servePairWithOpts prints a new code and where to enter it; phone is whether a phone reaches one of those addresses.
func servePairWithOpts(out io.Writer, scopeFlag string, newCode func(string, []string, time.Time) (string, error)) (phone bool, err error) {
	scopes, err := parseServeScopes(scopeFlag)
	if err != nil {
		return false, err
	}
	switch {
	case agent.InAgent():
		return false, errors.New("refused in an agent's session: only the user pairs (in a shell)")
	case !hasTerminal():
		return false, errors.New("refused outside a terminal: run dev serve pair in a shell")
	}
	dir, err := authDir()
	if err != nil {
		return false, err
	}
	live, err := pairServed(dir, ownIP, time.Second)
	if err != nil {
		return false, err
	}
	code, err := newCode(dir, scopes, time.Now())
	if err != nil {
		return false, err
	}
	_, err = fmt.Fprint(out, pairMessage(live, code, restartHint))
	return slices.ContainsFunc(live, func(r serve.Running) bool { return !r.Addr.Addr().IsLoopback() }), err
}

func parseServeScopes(flag string) ([]string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(flag))
	switch trimmed {
	case "", "manager":
		return []string{serve.ScopeBoard, serve.ScopeManager}, nil
	case "board":
		return []string{serve.ScopeBoard}, nil
	case "all":
		return slices.Clone(serve.AllScopes), nil
	}
	parts := strings.Split(trimmed, ",")
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		s := strings.TrimSpace(p)
		if s == "" {
			continue
		}
		if !slices.Contains(serve.AllScopes, s) {
			return nil, fmt.Errorf("unknown --scope %q, want board, manager, all, or comma-separated scopes (%s)", flag, strings.Join(serve.AllScopes, ","))
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("unknown --scope %q, want board, manager, or all", flag)
	}
	return out, nil
}

var pairServed = serve.Served // test seam: a phone-reachable dev serve would need a LAN bind

// pairMessage is where to enter code, which every running dev serve takes; hint is for a phone that can reach none.
func pairMessage(live []serve.Running, code string, hint func() string) string {
	var phone, mac []string
	for _, r := range live {
		url := "http://" + r.Addr.String() + "/"
		if r.Addr.Addr().IsLoopback() {
			mac = append(mac, url)
		} else {
			phone = append(phone, url)
		}
	}
	var where []string
	if len(phone) > 0 {
		where = append(where, strings.Join(phone, " or ")+" on the phone")
	}
	if len(mac) > 0 {
		where = append(where, strings.Join(mac, " or ")+" in a browser on this Mac")
	}
	msg := fmt.Sprintf("open %s\nand enter the code %s (valid %d minutes, once; a browser paired already takes it on /manager)\n", strings.Join(where, ", or "), code, int(serve.CodeTTL.Minutes()))
	if len(phone) == 0 {
		msg += "A phone can't reach it: " + hint() + "\n"
	}
	return msg
}

// restartHint is how to restart dev serve so a phone can reach it: its default bind when this Mac has one, else --addr.
func restartHint() string {
	if ap, _, err := bind(""); err == nil {
		return fmt.Sprintf("Restart it with dev serve (it listens on %s by default) or dev serve --addr <tailnet or private LAN ip:port>.", ap)
	}
	return "Restart it with dev serve --addr <tailnet or private LAN ip:port>."
}

func newServeUnpairCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unpair [device]",
		Short: "Drop a paired device's session, or every one",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseCodexManager(tmux.New(), "dev serve unpair"); err != nil {
				return err
			}
			dir, err := authDir()
			if err != nil {
				return err
			}
			device := ""
			if len(args) == 1 {
				if device = args[0]; device == "" {
					return errors.New("the device name is blank: dev serve unpair without one drops every device")
				}
			}
			dropped, err := serve.Unpair(dir, device)
			switch {
			case err != nil:
				return err
			case len(dropped) == 0 && device != "":
				return fmt.Errorf("no paired device named %q", device)
			case len(dropped) == 0:
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "no paired devices")
			default:
				_, err = fmt.Fprintln(cmd.OutOrStdout(), "unpaired: "+strings.Join(dropped, ", "))
			}
			return err
		},
	}
}

// authDir is where pairing codes and sessions are kept: dev's state directory's serve folder.
func authDir() (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "serve"), nil
}

// bind is --addr checked, else the default bind.
func bind(addr string) (netip.AddrPort, serve.Kind, error) {
	if addr != "" {
		return serve.Check(addr)
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return netip.AddrPort{}, 0, err
	}
	return serve.Default(addrs, serve.DefaultRoute)
}

// serveConfig reads the board from dev todo --all --json's code on the default tmux server, for paired devices on every
// bind. On loopback another origin's request is refused too: a cookie's SameSite doesn't tell this Mac's ports apart.
func serveConfig(stderr io.Writer, dir string, kind serve.Kind) serve.Config {
	return serveConfigWith(stderr, dir, kind, tmux.New())
}

func serveConfigWith(stderr io.Writer, dir string, kind serve.Kind, c *tmux.Client) serve.Config {
	auth := &serve.Auth{Dir: dir, BindKind: kind, Now: time.Now}
	guard := auth.SessionWithScope(serve.ScopeBoard, true)
	if kind == serve.Loopback {
		session := guard
		guard = func(next http.Handler) http.Handler { return serve.SameOrigin(session(next)) }
	}
	mgrGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.SessionWithScope(serve.ScopeManager, false)(next))
	}
	rateGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.BrowserSessionWithScope(serve.ScopeRates, false)(next))
	}
	dialogsGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.SessionWithScope(serve.ScopeDialogs, false)(next))
	}
	answersGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.BrowserSessionWithScope(serve.ScopeAnswers, false)(next))
	}
	listsFn := boardLists(c, &unrepeated{w: stderr, now: time.Now}, time.Now)
	questionsGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.BrowserSessionWithScope(serve.ScopeQuestions, false)(next))
	}
	pushGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.BrowserSessionWithScope(serve.ScopeManager, false)(next))
	}
	autoEnableGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.AutoModeEnableGuard()(next))
	}
	autoDisableGuard := func(next http.Handler) http.Handler {
		return serve.SameOrigin(auth.BrowserSessionWithScope(serve.ScopeManager, false)(next))
	}
	dialogs := newDialogs(c, filepath.Join(dir, answersLog))
	questions := dialogs.onPage(dir, auth)
	questionsRun := questions.run
	autoPerm := newAutoPermService(dialogs, questions, dir)
	autoModeRun := autoPerm.run
	if kind == serve.LAN { // no device may answer here: leave the questions to another dev serve
		questionsRun = nil
		autoModeRun = nil
	}
	dialogReply := func(req serve.DialogReply, device *openbot.Device, may func() bool) (serve.DialogReplyResult, error) {
		res, err := dialogs.reply(req, device, may)
		if err == nil && (res.Result == serve.ReplySent || res.Result == serve.ReplyOpen) {
			resetAutoModeOnUserDialogIntervention(req.Session, req.Nonce)
		}
		return res, err
	}
	baseQuestionReply := routeQuestionReply(dialogs, questions)
	questionReply := func(req serve.QuestionReply, device *openbot.Device, may func() bool) (serve.DialogReplyResult, error) {
		res, err := baseQuestionReply(req, device, may)
		if err == nil && (res.Result == pageask.Sent || res.Result == serve.ReplySent) {
			resetAutoModeOnUserDialogIntervention(req.Session, req.Nonce)
		}
		return res, err
	}
	dialogsFn := dialogs.list
	drainer := newManagerDrainer(c)
	stateWithLimitFn := managerStateWithLimitAndDrainerFn(c, listsFn, dialogsFn, drainer)
	clearing := newManagerClear(c)
	return serve.Config{
		Version:                selfreload.Version(),
		Now:                    time.Now,
		Lists:                  listsFn,
		ManagerRuns:            func() bool { return running(c, sidebar.Manager) },
		Groups:                 sidebar.ProjectGroups,
		Answer:                 pageAnswer,
		HasManagerScope:        func(r *http.Request) bool { return auth.HasScope(r, serve.ScopeManager, false) },
		ManagerAnswer:          pageManagerAnswer,
		Done:                   pageDone(stderr),
		Start:                  pageStart(stderr),
		Unstart:                pageUnstart(stderr),
		Doing:                  pageDoing(stderr),
		Reopen:                 pageReopen(stderr),
		ReopenNote:             pageReopenNote(stderr),
		Overrule:               pageOverrule(stderr),
		Schedule:               pageSchedule(stderr),
		ManagerState:           func() (serve.ManagerState, error) { return stateWithLimitFn(100) },
		ManagerStateWithLimit:  stateWithLimitFn,
		ManagerFeed:            managerFeedFn(tmux.New()),
		ManagerDialogs:         dialogsFn,
		MayAnswerDialogs:       auth.MayAnswer,
		MayRate:                auth.MayRate,
		ManagerDialogReply:     dialogReply,
		ScrubHome:              screenHomeScrubber(),
		ManagerSend:            drainer.Send,
		ManagerQueueRemove:     drainer.Remove,
		ManagerQueueClear:      drainer.Clear,
		ManagerDrainer:         drainer.Run,
		ManagerTranscribe:      serve.NewTranscriber(serve.TranscribeConfig{}),
		ManagerStopHandoff:     pageManagerStopHandoff,
		ManagerRateHandoff:     pageManagerRateHandoff,
		ManagerDecisions:       managerDecisionsFn(tmux.New()),
		ManagerRateDecision:    pageManagerRateDecision,
		ManagerSetPolicy:       pageManagerSetPolicy,
		ManagerLimits:          (&pageLimits{read: selector.ReadQuota, now: time.Now}).limits,
		ManagerRules:           managerRules,
		ManagerWithdrawRule:    managerWithdrawRule,
		ManagerClear:           func() error { return clearing.start(0) },
		ClearCheck:             clearing.check,
		ClearPick:              clearing.pick,
		Guard:                  guard,
		ManagerGuard:           mgrGuard,
		DialogsGuard:           dialogsGuard,
		AnswersGuard:           answersGuard,
		QuestionsGuard:         questionsGuard,
		MayAnswerQuestions:     auth.MayAnswerQuestions,
		QuestionReply:          questionReply,
		QuestionsOff:           func() (bool, error) { return pageask.Off(dir) },
		ApprovalsOff:           func() (bool, error) { return pageask.OffApprovals(dir) },
		QuestionsSwitch:        questions.flip,
		QuestionsRun:           questionsRun,
		AutoModeRun:            autoModeRun,
		PushGuard:              pushGuard,
		PushDir:                dir,
		ManagerSendGuard:       mgrGuard,
		ManagerRateGuard:       rateGuard,
		ManagerAutoMode:        pageAutoModeStatus,
		ManagerAutoModeAudit:   pageAutoModeAudit,
		ManagerAutoModeEnable:  pageAutoModeEnable,
		ManagerAutoModeDisable: pageAutoModeDisable,
		MayEnableAutoMode:      auth.MayEnableAutoMode,
		AutoModeEnableGuard:    autoEnableGuard,
		AutoModeDisableGuard:   autoDisableGuard,
		Pair:                   http.HandlerFunc(auth.Pair),
		Page:                   web.Handler(),
	}
}

func homeScrubber() func(string) string { return scrubHome("") }

// screenHomeScrubber is homeScrubber for text off the screen, which may wrap home anywhere.
func screenHomeScrubber() func(string) string { return scrubHome(`\n[\s│]*`) }

// scrubHome shortens home to ~. It may have wrap, a regexp, between its characters: that stays, after the ~, so that a
// command cut in two doesn't look whole.
func scrubHome(wrap string) func(string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return func(s string) string { return s }
	}
	var chars []string
	for _, r := range filepath.Clean(home) {
		chars = append(chars, regexp.QuoteMeta(string(r)))
	}
	re := regexp.MustCompile(`(` + strings.Join(chars, `(?:`+wrap+`)?`) + `)(/|$|[^\w.-])`)
	wraps := regexp.MustCompile(wrap)
	return func(s string) string {
		return re.ReplaceAllStringFunc(s, func(m string) string {
			parts := re.FindStringSubmatch(m)
			return "~" + strings.Join(wraps.FindAllString(parts[1], -1), "") + parts[2]
		})
	}
}

func managerSessions(c *tmux.Client) []serve.ManagerSession {
	var sessions []serve.ManagerSession
	if dir, err := config.StateDir(); err == nil {
		paths, _ := filepath.Glob(filepath.Join(dir, "archive", "manager*", "session.json"))
		var recs []sidebar.Ended
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			var r sidebar.Ended
			if json.Unmarshal(data, &r) == nil && r.Session == sidebar.Manager && r.Transcript != "" {
				if r.Agent == agent.Codex {
					r.Transcript, err = managerhome.History(r.CodexHome, r.Transcript)
					if err != nil {
						fmt.Fprintf(os.Stderr, "dev serve: cannot read Codex manager archive %s: %v\n", p, err)
						continue
					}
				}
				recs = append(recs, r)
			}
		}
		slices.SortFunc(recs, func(a, b sidebar.Ended) int { return a.At.Compare(b.At) })
		for _, r := range recs {
			id := r.Conversation
			if id == "" {
				id = strings.TrimSuffix(filepath.Base(r.Transcript), ".jsonl")
			}
			ag := r.Agent
			if ag == "" {
				if base := filepath.Base(r.Transcript); base == "transcript_full.jsonl" || base == "transcript.jsonl" {
					ag = agent.Agy
				} else {
					ag = agent.Claude
				}
			}
			sessions = append(sessions, serve.ManagerSession{
				SessionID:      id,
				Agent:          ag,
				TranscriptPath: r.Transcript,
				ArchivedAt:     r.At.Unix(),
			})
		}
	}
	if a, err := control.Resolve(c, sidebar.Manager); err == nil {
		if p, err := readManagerPane(c, a); err == nil && (p.Session != "" || p.Transcript != "") {
			if p.Session == "" {
				p.Session = strings.TrimSuffix(filepath.Base(p.Transcript), ".jsonl")
			}
			live := serve.ManagerSession{SessionID: p.Session, Agent: p.Agent, TranscriptPath: p.Transcript}
			if idx := slices.IndexFunc(sessions, func(s serve.ManagerSession) bool { return s.SessionID == p.Session }); idx >= 0 && p.Agent != agent.Codex {
				sessions[idx] = live
			} else {
				sessions = append(sessions, live)
			}
		}
	}
	// A resumed thread may have several archive records. Keep its newest position and path.
	seen := map[string]int{}
	for i := len(sessions) - 1; i >= 0; i-- {
		s := sessions[i]
		if s.Agent != agent.Codex {
			continue
		}
		if latest, ok := seen[s.SessionID]; ok {
			if sessions[latest].TranscriptPath == "" {
				sessions[latest].TranscriptPath = s.TranscriptPath
			}
			sessions[i].SessionID = ""
		} else {
			seen[s.SessionID] = i
		}
	}
	return slices.DeleteFunc(sessions, func(s serve.ManagerSession) bool { return s.SessionID == "" })
}

type managerPaneState struct {
	Agent      string `tmux:"@dev_boss_agent"`
	Model      string `tmux:"@dev_model"`
	State      string `tmux:"@agent_state"`
	ResetAt    string `tmux:"@dev_resume_at"`
	Session    string `tmux:"@agent_session"`
	Context    string `tmux:"@agent_context"`
	Transcript string `tmux:"@agent_transcript"`
	Thread     string `tmux:"@dev_codex_thread"`
	Rollout    string `tmux:"@dev_codex_transcript"`
	CodexHome  string `tmux:"@dev_codex_home"`
	Role       string `tmux:"@dev_boss_pane"`
}

func readManagerPane(c *tmux.Client, a control.Agent) (managerPaneState, error) {
	p, err := tmux.Display[managerPaneState](c, a.Pane)
	if err != nil {
		return managerPaneState{}, err
	}
	p.Agent = cmp.Or(p.Agent, strings.ToLower(a.Label), agent.Claude)
	if p.Agent == agent.Codex {
		if p.Role != "coordinator" {
			return p, errors.New("missing Codex manager coordinator")
		}
		p.Transcript, err = managerhome.LiveHistory(p.CodexHome, p.Rollout)
		if err != nil {
			return p, err
		}
		p.Session = p.Thread
		if p.Session == "" {
			p.Transcript = ""
		}
	}
	return p, nil
}

func managerStateFn(c *tmux.Client, listsFn func() (json.RawMessage, error), dialogsFn func() ([]serve.LiveDialog, error)) func() (serve.ManagerState, error) {
	fn := managerStateWithLimitFn(c, listsFn, dialogsFn)
	return func() (serve.ManagerState, error) {
		return fn(100)
	}
}

func managerStateWithLimitFn(c *tmux.Client, listsFn func() (json.RawMessage, error), dialogsFn func() ([]serve.LiveDialog, error)) func(handoffsLimit int) (serve.ManagerState, error) {
	return managerStateWithLimitAndDrainerFn(c, listsFn, dialogsFn, nil)
}

func managerStateWithLimitAndDrainerFn(c *tmux.Client, listsFn func() (json.RawMessage, error), dialogsFn func() ([]serve.LiveDialog, error), drainer *managerDrainer) func(handoffsLimit int) (serve.ManagerState, error) {
	return func(handoffsLimit int) (serve.ManagerState, error) {
		st := serve.ManagerState{State: "offline"}
		if a, err := control.Resolve(c, sidebar.Manager); err == nil {
			p, err := readManagerPane(c, a)
			if err == nil {
				st.Running = true
				st.Agent, st.State, st.ResetAt, st.SessionID = p.Agent, cmp.Or(p.State, "idle"), p.ResetAt, p.Session
				if n, err := strconv.Atoi(p.Context); err == nil {
					st.Context = &n
				}
				st.Model = activeModel(c, a.Pane, p.Agent, p.Transcript, p.Model)
			} else if p.Agent != "" {
				st.Running = true
				st.Agent = p.Agent
				st.State = cmp.Or(p.State, "starting")
				st.ResetAt = p.ResetAt
			}
		}
		var lists []bossItems // nil: not read
		if raw, err := listsFn(); err == nil {
			if json.Unmarshal(raw, &lists) == nil {
				for _, l := range lists {
					for _, it := range l.Items {
						if !it.Done && it.Status == todo.StatusDecide {
							st.OpenQuestions++
						}
					}
				}
			}
		}
		dlgs, derr := dialogsFn()
		if derr == nil || len(dlgs) > 0 {
			st.UrgentDialogs = len(dlgs)
		}
		if bosses, err := runningBosses(c, lists, time.Now()); err == nil {
			st.Bosses = bosses
			st.ActiveBosses = len(bosses)
		}
		var err error
		if st.Clear, err = clearStatus(time.Now()); err != nil {
			// The rest of the state holds, and the next clear writes it anew
			st.ClearError = homeScrubber()(err.Error())
		}
		var decisionStamps []serve.DecisionJournalStamp
		if dsock, derr := decisionSocket(c); derr == nil {
			decisionStamps = decisionJournalStamps(c, dsock)
		}
		if sock, serr := inbox.Socket(c); serr == nil {
			if store, oerr := inbox.OpenHandoffs(sock); oerr == nil {
				now := time.Now()
				if stats, herr := store.Stats(now); herr == nil {
					pol := toServePolicy(stats)
					st.HandOnPolicy = &pol
				}
				if recent, total, rerr := store.RecentNoCardPage(handoffsLimit); rerr == nil && total > 0 {
					st.RecentHandoffsTotal = total
					st.HandoffsHasMore = len(recent) < total
					scrub := homeScrubber()
					stoppable := inbox.StoppableHandoffs(c, sock, recent)
					st.RecentHandoffs = make([]serve.ManagerHandoff, 0, len(recent))
					for _, h := range recent {
						normID := inbox.NormalizeHandoffID(h.ID)
						st.RecentHandoffs = append(st.RecentHandoffs, serve.ManagerHandoff{
							ID:          normID,
							Kind:        h.Kind,
							Boss:        h.Boss,
							Line:        scrub(h.Line),
							Brief:       scrub(h.Brief),
							Go:          scrub(h.Go),
							Why:         scrub(h.Why),
							Source:      h.Source,
							Delivery:    h.Delivery,
							At:          h.At,
							Stoppable:   normID != "" && stoppable[normID],
							FalseStart:  h.FalseStart,
							CancelState: h.CancelState,
							StoppedAt:   h.StoppedAt,
							StoppedBy:   h.StoppedBy,
							Rating:      toServeRating(h.Rating),
						})
					}
				}
			}
		}
		st.Queue, st.QueueWaitReason = managerQueueState(c, drainer)
		var autoStamp string
		if amStore, amErr := auto.Open(); amErr == nil {
			autoStamp = amStore.Stamp()
			if amSt, serr := amStore.Status(time.Time{}); serr == nil {
				autoStamp = fmt.Sprintf("%s|%v|%d", autoStamp, amSt.Active, amSt.Until.Unix())
				st.AutoMode = &amSt
				st.AutoModeVersion = autoStamp
			}
		}
		sessions := managerSessions(c)
		st.DialogsVersion = serve.DialogsVersion(dlgs, derr)
		st.DecisionsVersion = serve.StreamVersionWithDecisions("-", decisionStamps)
		// The whole prompts list, not only who asks: the page reads it again only on a tick
		baseVer := serve.ComputeStreamVersion(sessions, st.OpenQuestions, dlgs, st.ActiveBosses, st.Bosses, st.State, st.Context, st.Clear) + st.DialogsVersion
		withHandoffs := serve.StreamVersionWithHandoffs(baseVer, st.RecentHandoffs, st.HandOnPolicy)
		withDecisions := serve.StreamVersionWithDecisions(withHandoffs, decisionStamps)
		withQueue := serve.StreamVersionWithQueue(withDecisions, st.Queue, st.QueueWaitReason)
		st.StreamVersion = serve.StreamVersionWithAutoMode(withQueue, autoStamp)
		return st, nil
	}
}

func decisionJournalStamps(c *tmux.Client, socket string) []serve.DecisionJournalStamp {
	stateDir, err := config.StateDir()
	if err != nil || stateDir == "" {
		return nil
	}
	projects, _, err := todo.ListJournalProjects(socket)
	if err != nil || len(projects) == 0 {
		return nil
	}
	checkRunning := bossRunningCheck(c)
	stamps := make([]serve.DecisionJournalStamp, 0, len(projects))
	for _, proj := range projects {
		st := serve.DecisionJournalStamp{
			Project:     proj,
			BossRunning: checkRunning(proj),
		}
		if info, err := os.Stat(filepath.Join(stateDir, "openbot", proj, "events.jsonl")); err == nil {
			st.Size = info.Size()
			st.ModTimeNano = info.ModTime().UnixNano()
		}
		stamps = append(stamps, st)
	}
	return stamps
}

func decisionSocket(c *tmux.Client) (string, error) {
	sock, err := inbox.Socket(c)
	if err == nil {
		return sock, nil
	}
	if tmux.IsNoServer(err) {
		return tmuxEnvSocket()
	}
	return "", err
}

func managerDecisionsFn(c *tmux.Client) func(serve.ManagerDecisionsQuery) (serve.ManagerDecisionsResponse, error) {
	return func(q serve.ManagerDecisionsQuery) (serve.ManagerDecisionsResponse, error) {
		socket, err := decisionSocket(c)
		if err != nil {
			return serve.ManagerDecisionsResponse{}, err
		}
		return readManagerDecisionsWith(c, socket, q, time.Now())
	}
}

func readManagerDecisionsWith(c *tmux.Client, socket string, q serve.ManagerDecisionsQuery, now time.Time) (serve.ManagerDecisionsResponse, error) {
	var projects []string
	var hidden []todo.HiddenJournal
	var err error
	if q.Project != "" {
		if !openbot.ValidProjectName(q.Project) {
			return serve.ManagerDecisionsResponse{}, serve.Refused{Code: http.StatusBadRequest, Err: fmt.Errorf("invalid project name %q", q.Project)}
		}
		projects = []string{q.Project}
	} else {
		projects, hidden, err = todo.ListJournalProjects(socket)
		if err != nil {
			return serve.ManagerDecisionsResponse{}, err
		}
	}
	opts := todo.DecisionReadOptions{
		Days:           q.Days,
		Unrated:        q.Unrated,
		IncludeAnswers: q.IncludeAnswers,
		BossRunning:    bossRunningCheck(c),
	}
	scrub := homeScrubber()
	for i := range hidden {
		hidden[i].Why = scrub(hidden[i].Why)
	}
	records := make([]todo.DecisionRecord, 0)
	for _, project := range projects {
		s, err := todo.DecisionStore(project, socket)
		if err != nil {
			return serve.ManagerDecisionsResponse{}, err
		}
		recs, err := s.ReadDecisions(opts, now)
		if err != nil {
			return serve.ManagerDecisionsResponse{}, err
		}
		for i := range recs {
			scrubDecisionRecord(&recs[i], scrub)
		}
		records = append(records, recs...)
	}
	slices.SortFunc(records, func(a, b todo.DecisionRecord) int {
		return cmp.Or(
			b.At.Compare(a.At),
			cmp.Compare(b.Seq, a.Seq),
			strings.Compare(a.Project, b.Project),
		)
	})
	total := len(records)
	unrated := 0
	for _, r := range records {
		if r.Rateable() && r.Rating == nil && r.Overrule == nil {
			unrated++
		}
	}
	hasMore := false
	if q.Limit > 0 && len(records) > q.Limit {
		records = records[:q.Limit]
		hasMore = true
	}
	return serve.ManagerDecisionsResponse{
		Decisions:      records,
		Total:          total,
		Unrated:        unrated,
		HasMore:        hasMore,
		HiddenJournals: hidden,
	}, nil
}

func scrubDecisionRecord(r *todo.DecisionRecord, scrub func(string) string) {
	r.Question = scrub(r.Question)
	r.Pick = scrub(r.Pick)
	r.Knew = scrub(r.Knew)
	r.Why = scrub(r.Why)
	r.Quote = scrub(r.Quote)
	r.Basis = scrub(r.Basis)
	r.Unless = scrub(r.Unless)
	for i := range r.Options {
		r.Options[i].Label = scrub(r.Options[i].Label)
		r.Options[i].Detail = scrub(r.Options[i].Detail)
	}
	if r.Overrule != nil {
		ov := *r.Overrule
		ov.Pick = scrub(ov.Pick)
		ov.Reason = scrub(ov.Reason)
		r.Overrule = &ov
	}
	if r.Rating != nil {
		rt := *r.Rating
		rt.WhyNot = scrub(rt.WhyNot)
		rt.Pick = scrub(rt.Pick)
		rt.UserQuote = scrub(rt.UserQuote)
		rt.ConfirmQuote = scrub(rt.ConfirmQuote)
		r.Rating = &rt
	}
}

// runningBosses returns all live dev boss sessions (excluding the manager itself), sorted alphabetically by name,
// using control.ListFast and sidebar.WorkingLabel as the single source of truth for boss states (#657).
func runningBosses(c *tmux.Client, lists []bossItems, now time.Time) ([]serve.RunningBoss, error) {
	agents, err := control.ListFast(c)
	if err != nil {
		if tmux.IsNoServer(err) {
			return nil, nil
		}
		return nil, err
	}
	if err := control.ReadActivity(c, agents); err != nil {
		return nil, err
	}
	for i, a := range agents {
		// Its note has the reset as a clock time only: from when it stopped. Unread, the limit shows without it
		if _, limited := limitOf(a); limited && a.ResumeAt == "" {
			_ = agents[i].ReadSince(c)
		}
	}
	bosses := runningBossesFromAgents(agents, now)
	setBossLines(bosses, agents, lists, now, homeScrubber())
	return bosses, nil
}

func runningBossesFromAgents(agents []control.Agent, now time.Time) []serve.RunningBoss {
	var bosses []serve.RunningBoss
	for _, a := range agents {
		if !a.Boss || a.Session == sidebar.Manager {
			continue
		}
		bosses = append(bosses, runningBossFromAgent(a, now))
	}
	slices.SortFunc(bosses, func(a, b serve.RunningBoss) int {
		return strings.Compare(a.Name, b.Name)
	})
	return bosses
}

func runningBossFromAgent(a control.Agent, now time.Time) serve.RunningBoss {
	b := serve.RunningBoss{Name: a.Session}
	reset, limited := limitOf(a)
	switch {
	case limited:
		b.State = "limit"
		b.Label = limitLabel(reset, now)
	case a.State == "error" || (a.State != agent.Working && sidebar.NoteKind(a.Note) == sidebar.NoteFailed):
		b.State = "error"
		b.Label = "error"
	case a.Deciding:
		b.State = "waiting"
		b.Label = "waiting · prompt"
	case a.State == agent.Working:
		b.State = "working"
		b.Label = "working"
	case a.AllWorking > 0:
		b.State = "working"
		b.Label = sidebar.WorkingLabel(a.AllWorking)
		b.WorkersWorking = a.AllWorking
	case (a.Wait != nil && a.Wait.Held()) || a.State == agent.Waiting:
		b.State = "waiting"
		b.Label = "waiting"
	default:
		b.State = "idle"
		b.Label = "idle"
	}
	return b
}

// activeModel resolves the active model of the agent of kind in pane, preferring live runtime state
// (agy screen footer / transcript, Claude or Codex transcript) over the launch-time @dev_model fallback.
func activeModel(c *tmux.Client, pane, kind, transcript, launchModel string) string {
	switch kind {
	case agent.Agy:
		if capture, err := c.Run("capture-pane", "-p", "-t", pane); err == nil {
			if m := screen.AgyModel(capture); m != "" {
				return m
			}
		}
		if m := agent.AgyLastModel(transcript); m != "" {
			return m
		}
	case agent.Claude:
		if m := agent.ClaudeLastModel(transcript); m != "" {
			return m
		}
	case agent.Codex:
		if m := agent.CodexLastModel(transcript); m != "" {
			return m
		}
	}
	return launchModel
}

func managerFeedFn(c *tmux.Client) func(cursor string, limit int) (serve.ManagerFeed, error) {
	return func(cursor string, limit int) (serve.ManagerFeed, error) {
		home, _ := os.UserHomeDir()
		sessions := managerSessions(c)
		return serve.ReadManagerFeed(sessions, cursor, limit, home)
	}
}

// boardLists is dev todo --all --json's lists, the home folder in a list's error and an item's words (now, note, context,
// details, result) shown as ~: the board leaves the Mac.
func boardLists(c *tmux.Client, stderr io.Writer, now func() time.Time) func() (json.RawMessage, error) {
	return func() (json.RawMessage, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		lists, err := todoAll(c, stderr, now(), true, true, true)
		if err != nil {
			return nil, err
		}
		// The home folder whole, not a sibling sharing its prefix (/Users/ann, not /Users/anna)
		homeRe := regexp.MustCompile(regexp.QuoteMeta(filepath.Clean(home)) + `(/|$|[^\w.-])`)
		scrub := func(s string) string { return homeRe.ReplaceAllString(s, "~$1") }
		scrubAll := func(ss []string) []string {
			out := make([]string, len(ss))
			for i, s := range ss {
				out[i] = scrub(s)
			}
			return out
		}
		for i := range lists {
			lists[i].Error = scrub(lists[i].Error)
			for j := range lists[i].Items {
				it := &lists[i].Items[j]
				it.Waiting = it.WaitsOnUser(now())
				it.Now, it.Note, it.Details, it.Result = scrub(it.Now), scrub(it.Note), scrub(it.Details), scrub(it.Result)
				if it.Context != nil {
					it.Context = scrubAll(it.Context)
				}
				it.Decided = scrubWhy(it.Decided, scrub)
				it.Reopenable = it.Done && todo.Reopenable(lists[i].Boss, todo.Own(it.On, it.Session, lists[i].Boss), it.ClosedBy, it.DoneAt, now())
				if it.HandOn != nil {
					h := *it.HandOn
					h.Brief = scrub(h.Brief)
					h.ApprovalID = ""
					it.HandOn = &h
				}
			}
			for j := range lists[i].Finished {
				f := &lists[i].Finished[j]
				f.Details, f.Result = scrub(f.Details), scrub(f.Result)
				if f.Context != nil {
					f.Context = scrubAll(f.Context)
				}
				f.Decided = scrubWhy(f.Decided, scrub)
				f.Reopenable = todo.Reopenable(lists[i].Boss, todo.Own(f.On, nil, lists[i].Boss), f.ClosedBy, f.DoneAt, now())
			}
		}
		return json.Marshal(lists)
	}
}

// scrubWhy is d with its why scrubbed, a copy; nil for none.
func scrubWhy(d *todo.Decided, scrub func(string) string) *todo.Decided {
	if d == nil {
		return nil
	}
	c := *d
	c.Why = scrub(c.Why)
	return &c
}

// unrepeated drops a line written again within a minute: an open page's stream reads the board every second.
type unrepeated struct {
	w    io.Writer
	now  func() time.Time
	mu   sync.Mutex
	seen map[string]time.Time
}

func (u *unrepeated) Write(p []byte) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	for line, at := range u.seen {
		if now.Sub(at) >= time.Minute {
			delete(u.seen, line)
		}
	}
	if _, ok := u.seen[string(p)]; ok {
		return len(p), nil
	}
	if u.seen == nil {
		u.seen = map[string]time.Time{}
	}
	u.seen[string(p)] = now
	return u.w.Write(p)
}

// closeKept closes fd, the alive lock a reload kept open across its exec, once this process holds alive: only when
// it is that file (raw fd, no *os.File whose finalizer would close a reused number later); else it only gets
// close-on-exec, so no child keeps it.
func closeKept(fd int, alive *os.File, stderr io.Writer) {
	var a, b unix.Stat_t
	if err := unix.Fstat(fd, &a); err != nil {
		fmt.Fprintf(stderr, "⚠ dev serve: kept alive lock fd %d: %v\n", fd, err)
		return
	}
	if err := unix.Fstat(int(alive.Fd()), &b); err != nil || a.Dev != b.Dev || a.Ino != b.Ino {
		syscall.CloseOnExec(fd)
		return
	}
	if err := syscall.Close(fd); err != nil {
		fmt.Fprintf(stderr, "⚠ dev serve: kept alive lock fd %d: %v\n", fd, err)
	}
}

// envServeReexec is "<pid> <caffeinate pid>" across a reload: that process doesn't start a second caffeinate.
const envServeReexec = "DEV_SERVE_REEXEC"

// reexecMarker reads envServeReexec: whether this pid re-exec'd itself, and its caffeinate's pid (0: none).
func reexecMarker(v string, pid int) (bool, int) {
	self, caff, _ := strings.Cut(v, " ")
	if self != strconv.Itoa(pid) {
		return false, 0
	}
	n, _ := strconv.Atoi(caff)
	return true, n
}

// reexecArgs is args with --addr pinned to bound (before a "--"), so the new process binds there, not a fresh pick.
// Once bound's ip is no longer this Mac's (own false) the new process could not bind it: picked, it picks afresh;
// given by --addr, an error (the reload waits).
func reexecArgs(args []string, addr string, bound netip.AddrPort, own bool) ([]string, error) {
	switch {
	case !own && addr != "":
		return nil, fmt.Errorf("%s is no longer this Mac's address: restart dev serve with another --addr", bound.Addr())
	case !own || addr == bound.String():
		return args, nil
	}
	i := slices.Index(args, "--")
	if i < 0 {
		i = len(args)
	}
	return slices.Concat(args[:i], []string{"--addr", bound.String()}, args[i:]), nil
}

// ownIP: ip is loopback or one of this Mac's interface addresses.
func ownIP(ip netip.Addr) bool {
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	return slices.ContainsFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.Equal(net.IP(ip.AsSlice()))
	})
}

// caffeinate is the running caffeinate's pid (0: none), handed to the process a reload execs.
var caffeinate atomic.Int64

// Test seams
var (
	watchReload             = selfreload.Watch
	execReload              = selfreload.Exec
	shutdownWait            = 5 * time.Second
	screenshotPruneInterval = time.Hour
)

// startScreenshotCleanup prunes >7-day screenshots immediately and then on interval until ctx ends (#653).
func startScreenshotCleanup(ctx context.Context, interval time.Duration, now func() time.Time, warn func(error)) {
	prune := func() {
		if err := inbox.PruneScreenshots(now()); err != nil && warn != nil {
			warn(err)
		}
	}
	prune()
	go repeat(ctx, interval, prune)
}

func repeat(ctx context.Context, interval time.Duration, do func()) {
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			do()
		}
	}
}

// serveReloading serves on ln until ctx ends or SIGINT/SIGTERM; when o.Exe holds a new release it shuts down and
// re-execs into it (same pid) with args(). Not a tmux pane, it takes no part in the canary: it reloads after its own
// checks even while the panes still wait on that version's canary. A phone action still running (on any server so far) or args()
// failing holds the reload before the shutdown, as do requests still open 5 s into it and ErrNotNow (kill switch on,
// the file changed since checked): it serves again and watches again. An exec that fails serves again and watches no
// more. The socket stays bound throughout: only the exec closes it.
func serveReloading(parent context.Context, ln net.Listener, cfg serve.Config, o selfreload.Options, args func() ([]string, error), out, stderr io.Writer) error {
	if cfg.ManagerTranscribe != nil {
		defer cfg.ManagerTranscribe.Close()
	}
	var actions atomic.Int64
	lastHeld := ""
	hold := func(version, why string) bool {
		if why != "" && why != lastHeld {
			fmt.Fprintf(stderr, "⚠ dev serve: reload into %s held: %s\n", version, why)
		}
		lastHeld = why
		return why != ""
	}
	mayGo := func(r selfreload.Ready) bool {
		why := ""
		if actions.Load() > 0 {
			why = "a phone action is still running"
		} else if _, err := args(); err != nil {
			why = err.Error()
		}
		return !hold(r.Version, why)
	}
	watching := true
	for {
		ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		tl, ok := ln.(*net.TCPListener)
		if !ok {
			stop()
			return fmt.Errorf("dev serve: %T is no TCP listener", ln)
		}
		keep, err := tl.File() // close-on-exec
		if err != nil {
			stop()
			return err
		}
		wctx, stopWatch := context.WithCancel(ctx)
		var watch func() <-chan selfreload.Ready
		if watching {
			watch = func() <-chan selfreload.Ready { return watchReload(wctx, o) }
		}
		r, reload, err := listenAndServe(ctx, stop, ln, cfg, &actions, watch, mayGo)
		stopWatch()
		if !reload || ctx.Err() != nil || (err != nil && !errors.Is(err, context.DeadlineExceeded)) {
			stop()
			_ = keep.Close()
			return err
		}
		var a []string
		if err == nil && actions.Load() == 0 {
			a, err = args()
		}
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			hold(r.Version, "requests still open 5 s into the shutdown")
		case err != nil:
			hold(r.Version, err.Error())
		case actions.Load() > 0:
			hold(r.Version, "a phone action is still running")
		default:
			stop() // a signal from here on ends the process: the exec can't be called off
			if cfg.ManagerTranscribe != nil {
				cfg.ManagerTranscribe.Close()
			}
			fmt.Fprintf(out, "↻ dev serve: reloading into %s\n", r.Version)
			if err := os.Setenv(envServeReexec, fmt.Sprintf("%d %d", os.Getpid(), caffeinate.Load())); err != nil {
				return err
			}
			err = execReload(r, a)
			if uerr := os.Unsetenv(envServeReexec); uerr != nil {
				return uerr
			}
			if errors.Is(err, selfreload.ErrNotNow) {
				hold(r.Version, err.Error())
			} else {
				fmt.Fprintf(stderr, "❌ reload: %v: dev serve stays on %s; restart it to update\n", err, o.Own)
				watching = false
			}
		}
		stop()
		ln, err = net.FileListener(keep)
		if cerr := keep.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("serve again after the reload: %w", err)
		}
	}
}

// listenAndServe serves on ln until ctx ends (false; stop then restores the signals' default), or a Ready from watch
// that mayGo lets through (it, true; one it holds watches again), then shuts down. actions counts the requests
// running that change something (not GET or HEAD). A reload's shutdown that times out leaves the open requests
// running and returns its error with the Ready; a stop during that shutdown wins over the reload.
func listenAndServe(ctx context.Context, stop func(), ln net.Listener, cfg serve.Config, actions *atomic.Int64,
	watch func() <-chan selfreload.Ready, mayGo func(selfreload.Ready) bool) (selfreload.Ready, bool, error) {
	// Shutdown waits for open requests: the pages' event streams end when it starts
	base, closeStreams := context.WithCancel(context.Background())
	defer closeStreams()
	if !cfg.TestMode {
		startScreenshotCleanup(base, screenshotPruneInterval, time.Now, func(err error) {
			fmt.Fprintf(os.Stderr, "⚠ dev serve: prune screenshots: %v\n", err)
		})
		go cleanState(base, screenshotPruneInterval, time.Now, stateclean.SinceBoot, os.Stderr)
	}
	var drainerDone chan struct{}
	if cfg.ManagerDrainer != nil {
		drainerDone = make(chan struct{})
		go func() {
			defer close(drainerDone)
			cfg.ManagerDrainer(base, actions)
		}()
	}
	var questionsDone chan struct{}
	if cfg.QuestionsRun != nil {
		questionsDone = make(chan struct{})
		go func() {
			defer close(questionsDone)
			cfg.QuestionsRun(base)
		}()
	}
	var autoModeDone chan struct{}
	if cfg.AutoModeRun != nil {
		autoModeDone = make(chan struct{})
		go func() {
			defer close(autoModeDone)
			cfg.AutoModeRun(base, actions)
		}()
	}
	h := serve.Handler(cfg)
	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			actions.Add(1)
			defer actions.Add(-1)
		}
		h.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: counted, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, BaseContext: func(net.Listener) context.Context { return base }}
	srv.RegisterOnShutdown(closeStreams)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	var ready <-chan selfreload.Ready
	if watch != nil {
		ready = watch()
	}
	var r selfreload.Ready
	reload := false
wait:
	for {
		select {
		case err := <-errc:
			return r, false, err
		case <-ctx.Done():
			stop() // a second Ctrl-C kills it
			break wait
		case r, reload = <-ready:
			switch {
			case !reload:
				ready = nil // closed: the watch ended
			case !mayGo(r):
				reload, ready = false, watch()
			default:
				break wait
			}
		}
	}
	shut, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	err := srv.Shutdown(shut)
	if drainerDone != nil {
		select {
		case <-drainerDone:
		case <-shut.Done():
		}
	}
	if autoModeDone != nil {
		select {
		case <-autoModeDone:
		case <-shut.Done():
			if err == nil {
				err = shut.Err()
			}
		}
	}
	if questionsDone != nil {
		select {
		case <-questionsDone:
		case <-shut.Done():
		}
	}
	if reload && ctx.Err() != nil {
		reload = false
	}
	if err != nil {
		return r, reload, fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return r, reload, err
	}
	return r, reload, nil
}
