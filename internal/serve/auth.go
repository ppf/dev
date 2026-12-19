package serve

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/ppf/dev/internal/desktop"
	"github.com/ppf/dev/internal/openbot"
)

type pairedDeviceKey struct{}

func pairedDevice(r *http.Request) *openbot.Device {
	device, _ := r.Context().Value(pairedDeviceKey{}).(*openbot.Device)
	return device
}

// PairedDevice returns the device attached to r by the auth guard (or TestGuard), or nil.
// Callers treating paired-device actions as user approvals must leave out devices with Test true.
func PairedDevice(r *http.Request) *openbot.Device {
	return pairedDevice(r)
}

const (
	// CodeTTL is how long a pairing code from dev serve pair stays valid.
	CodeTTL      = 5 * time.Minute
	maxMisses    = 5
	cookiePrefix = "dev_session"
	cookieAge    = 400 * 24 * time.Hour // browsers' cap
	maxDevice    = 40
	codeFile     = "pair.json"
	addrDir      = "addr" // one record per running dev serve
	// legacyAddrFile is the one record dev serve kept before v0.74.0
	legacyAddrFile = "addr.json"
	sessionFile    = "sessions.json"

	// Scopes granted to paired clients. Legacy sessions with empty Scopes default to ScopeBoard only.
	ScopeBoard   = "board"
	ScopeManager = "manager"
	ScopeDialogs = "dialogs"
	// ScopeAnswers is the right to answer permission prompts. No pairing grants it, not even --scope all: the user gives
	// it to one paired device (SetAnswers).
	ScopeAnswers = "answers"
	// ScopeRates is the right to rate decisions/handoffs and overrule decisions. No pairing grants it, not even
	// --scope all: the user gives it to a paired device (SetRates).
	ScopeRates = "rates"
	// ScopeQuestions is the right to answer Claude's own questions, which ScopeAnswers has too. No pairing grants it, not
	// even --scope all: the user gives it to a paired device (SetQuestions), a browser on a Mac too.
	ScopeQuestions = "questions"
	// ScopeAutoMode is the right to enable Auto Mode from the /manager UI off-Mac. No pairing grants it: SetAutoMode gives it.
	ScopeAutoMode = "auto_mode"
)

// AllScopes lists every pairing scope in order.
var AllScopes = []string{ScopeBoard, ScopeManager, ScopeDialogs}

// Auth is the phone page's pairing and sessions, kept in Dir, which dev serve pair and unpair write too. The Mac
// keeps only the SHA-256 of a session token and a slow salted hash of a code.
type Auth struct {
	Dir      string
	BindKind Kind
	Now      func() time.Time
}

// defaultCodeIter is PBKDF2-SHA256's iteration count for a code: about 100 ms a guess on an Apple M-series core, so
// trying all 10^8 codes takes months there (hours on a GPU farm): far past the code's 5 minutes, which is all it needs.
const defaultCodeIter = 1_000_000

var codeIter = defaultCodeIter // tests lower it

type pending struct {
	Hash    string   `json:"code_pbkdf2_sha256"`
	Salt    string   `json:"salt"`
	Iter    int      `json:"iterations"`
	Expires int64    `json:"expires"`
	Misses  int      `json:"misses,omitempty"`
	Scopes  []string `json:"scopes,omitempty"`
	Track   bool     `json:"track,omitempty"` // always set: a dev serve from before every pairing got a pair_id needs it to store one
}

type session struct {
	Device string   `json:"device"`
	Hash   string   `json:"token_sha256"`
	Paired int64    `json:"paired"`
	Scopes []string `json:"scopes,omitempty"`
	PairID string   `json:"pair_id,omitempty"`
}

// NewCode writes a new one-time pairing code to dir without explicit scopes (keeping pair.json schema compatible), and returns it as "1234 5678".
func NewCode(dir string, now time.Time) (string, error) {
	return NewScopedCode(dir, nil, now)
}

// NewScopedCode writes a new one-time pairing code granting explicit scopes (nil omits "scopes" in pair.json).
func NewScopedCode(dir string, scopes []string, now time.Time) (string, error) {
	code, _, err := NewTrackedCode(dir, scopes, now)
	return code, err
}

// NewTrackedCode also returns a lookup for the session created by this particular code.
func NewTrackedCode(dir string, scopes []string, now time.Time) (string, func() (string, error), error) {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
	if err != nil {
		return "", nil, err
	}
	code := fmt.Sprintf("%08d", n.Int64())
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // never fails: it crashes instead
	unlock, err := lock(dir)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	p := pending{Salt: hex.EncodeToString(salt), Iter: codeIter, Expires: now.Add(CodeTTL).Unix(), Scopes: slices.Clone(scopes), Track: true}
	if p.Hash, err = p.derive(code); err != nil {
		return "", nil, err
	}
	if err := writeFile(dir, codeFile, p); err != nil {
		return "", nil, err
	}
	device := func() (string, error) {
		sessions, err := readSessions(dir)
		for _, s := range sessions {
			if s.PairID == p.Salt {
				return s.Device, nil
			}
		}
		return "", err
	}
	return code[:4] + " " + code[4:], device, nil
}

// RecordAddr records the address the running dev serve listens on in dir, one record per serve (addrDir/<address>.json,
// with its pid), for dev serve pair and dev boss, and drops records whose process is gone, and after a reload (same pid)
// its own from before it; the func removes its record unless another dev serve has since recorded that address.
// Another record it can't read or drop is logged, not fatal: it is another serve's.
func RecordAddr(dir string, ap netip.AddrPort, reloaded bool, socket string) (func() error, error) {
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	recs := filepath.Join(dir, addrDir)
	if err := os.MkdirAll(recs, 0o700); err != nil {
		return nil, err
	}
	pid := os.Getpid()
	names, err := recordNames(recs)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		var r addrRecord
		if err := readFile(recs, name, &r); err != nil {
			if !unreadable(err) { // a damaged one readers skip, and the next serve on its address replaces
				log.Printf("dev serve: address record not read: %v", err)
			}
			continue
		}
		if gone(r.Pid) || reloaded && r.Pid == pid && r.Addr != ap.String() {
			if err := os.Remove(filepath.Join(recs, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("dev serve: address record not dropped: %v", err)
			}
		}
	}
	own := ap.String() + ".json"
	rec := addrRecord{Addr: ap.String(), Pid: pid, Socket: socket}
	if started, ok := desktop.ProcStart(pid); ok {
		rec.Started = started.Unix()
	}
	if err := writeFile(recs, own, rec); err != nil {
		return nil, err
	}
	var legacy string
	if readFile(dir, legacyAddrFile, &legacy) == nil && legacy == ap.String() {
		if err := os.Remove(filepath.Join(dir, legacyAddrFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return func() error {
		unlock, err := lock(dir)
		if err != nil {
			return err
		}
		defer unlock()
		var r addrRecord
		switch err := readFile(recs, own, &r); {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case r.Pid != pid:
			return nil
		}
		return os.Remove(filepath.Join(recs, own))
	}, nil
}

type addrRecord struct {
	Addr    string `json:"addr"`
	Pid     int    `json:"pid"`
	Started int64  `json:"started,omitempty"` // pid's start, kept over a reload; 0: an older dev's, or not macOS
	Socket  string `json:"socket,omitempty"`
}

// RecordedAlive is whether the process that recorded ap still runs, also while its listener is closed for a reload; a
// pid reused after a crash has another start.
func RecordedAlive(dir string, ap netip.AddrPort) (bool, error) {
	var r addrRecord
	err := readFile(filepath.Join(dir, addrDir), ap.String()+".json", &r)
	if unreadable(err) {
		return false, nil
	}
	if err != nil || r.Addr != ap.String() || r.Pid <= 0 || gone(r.Pid) {
		return false, err
	}
	started, ok := desktop.ProcStart(r.Pid)
	if !ok || r.Started != 0 {
		return !ok || started.Unix() == r.Started, nil
	}
	fi, err := os.Stat(filepath.Join(dir, addrDir, ap.String()+".json")) // an older dev's: written after its process started
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && !started.After(fi.ModTime()), err
}

// recordNames is the records in recs, not writeFile's temp files.
func recordNames(recs string) ([]string, error) {
	entries, err := os.ReadDir(recs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// unreadable: a record gone meanwhile, or one no dev serve wrote whole.
func unreadable(err error) bool {
	_, syntax := errors.AsType[*json.SyntaxError](err)
	_, typ := errors.AsType[*json.UnmarshalTypeError](err)
	return errors.Is(err, fs.ErrNotExist) || syntax || typ
}

// gone is whether no process has pid (EPERM: one runs, another user's); pid 0, a legacy record's, is unknown: not gone.
func gone(pid int) bool {
	return pid > 0 && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// ErrNotRunning is Served's error when no dev serve answers: no record, its address no longer this Mac's, or nothing
// answers /v1/health there.
var ErrNotRunning = errors.New("dev serve is not running")

// Running is a dev serve that answers: its address and the version its /v1/health names (never empty).
type Running struct {
	Addr    netip.AddrPort
	Version string
	Socket  string
}

// Served is every dev serve recorded in dir that answers on an address of this Mac (local), phone-reachable ones
// (not loopback) first, then by address; it waits at most timeout for them. ErrNotRunning when none answers, unless
// a record can't be read: that error.
func Served(dir string, local func(netip.Addr) bool, timeout time.Duration) ([]Running, error) {
	return ServedAt(dir, local, netip.AddrPort{}, timeout)
}

// ServedAt is Served for the dev serve on want alone when want is valid: another's record or hang doesn't matter then.
func ServedAt(dir string, local func(netip.Addr) bool, want netip.AddrPort, timeout time.Duration) ([]Running, error) {
	recs := filepath.Join(dir, addrDir)
	names, err := recordNames(recs)
	if err != nil {
		return nil, err
	}
	var candidates []Running
	var moved []string // a live dev serve's address this Mac no longer has
	var readErr error
	add := func(err error, r addrRecord) {
		switch {
		case unreadable(err):
		case err != nil:
			readErr = errors.Join(readErr, err)
		case gone(r.Pid):
		default:
			ap, err := netip.ParseAddrPort(r.Addr)
			switch {
			case err != nil: // a record no dev serve wrote
			case want.IsValid() && want != ap:
			case !local(ap.Addr()):
				if r.Pid > 0 { // a legacy record may be a crashed serve's
					moved = append(moved, ap.String())
				}
			case !slices.ContainsFunc(candidates, func(c Running) bool { return c.Addr == ap }):
				candidates = append(candidates, Running{Addr: ap, Socket: r.Socket})
			}
		}
	}
	for _, name := range names {
		if want.IsValid() && name != want.String()+".json" {
			continue
		}
		var r addrRecord
		err := readFile(recs, name, &r)
		add(err, r)
	}
	var legacy string // a dev serve from before one record each, not reloaded yet
	err = readFile(dir, legacyAddrFile, &legacy)
	add(err, addrRecord{Addr: legacy})

	live := make([]Running, len(candidates))
	var wg sync.WaitGroup
	for i, r := range candidates {
		wg.Go(func() {
			if v, ok := health(r.Addr, timeout); ok {
				r.Version = v
				live[i] = r
			}
		})
	}
	wg.Wait()
	running := slices.DeleteFunc(live, func(r Running) bool { return r.Version == "" })
	if len(running) > 0 {
		slices.SortFunc(running, phoneFirst)
		return running, nil
	}
	switch {
	case readErr != nil:
		return nil, readErr
	case len(candidates) == 0 && len(moved) > 0:
		return nil, fmt.Errorf("%w: it runs on %s, no longer this Mac's address: restart it", ErrNotRunning, strings.Join(moved, ", "))
	case len(candidates) == 0:
		return nil, fmt.Errorf("%w: start it first (a dev serve from before v0.68.0 must be restarted)", ErrNotRunning)
	}
	tried := make([]string, len(candidates))
	for i, r := range candidates {
		tried[i] = r.Addr.String()
	}
	return nil, fmt.Errorf("%w: it does not answer on %s", ErrNotRunning, strings.Join(tried, ", "))
}

// phoneFirst orders dev serves a phone can reach (not loopback) first, then by address.
func phoneFirst(a, b Running) int {
	if la, lb := a.Addr.Addr().IsLoopback(), b.Addr.Addr().IsLoopback(); la != lb {
		if lb {
			return -1
		}
		return 1
	}
	return a.Addr.Compare(b.Addr)
}

// health is the version a dev serve on ap names on /v1/health, if one answers there within timeout.
func health(ap netip.AddrPort, timeout time.Duration) (string, bool) {
	// A Transport without Proxy: HTTP_PROXY must not take a check of this Mac's own address
	resp, err := (&http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true},
		// Only a direct answer counts: another program on a stale record's port could redirect to one
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Get("http://" + ap.String() + "/v1/health")
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	var h struct {
		OK       bool
		Version  string
		TestMode bool `json:"test_mode"`
	}
	// Another program on a stale record's port answers no {"ok":true,"version":…}; a test server never counts as live
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h) != nil || !h.OK || h.Version == "" || h.TestMode {
		return "", false
	}
	return h.Version, true
}

// Unpair drops the session of device, or every session when device is "", and returns the devices dropped.
func Unpair(dir, device string) ([]string, error) {
	stored := device // as listed: one paired on loopback may be longer than deviceName's cut
	if device != "" {
		if device = deviceName(device); device == "" {
			return nil, errors.New("the device name is blank")
		}
	}
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	sessions, err := readSessions(dir)
	if err != nil {
		return nil, err
	}
	var kept []session
	var dropped, pairIDs []string
	for _, s := range sessions {
		if device == "" || s.Device == device || s.Device == stored {
			dropped, pairIDs = append(dropped, s.Device), append(pairIDs, s.PairID)
		} else {
			kept = append(kept, s)
		}
	}
	if len(dropped) == 0 {
		return nil, nil
	}
	if err := writeFile(dir, sessionFile, kept); err != nil {
		return dropped, err
	}
	// After the sessions: a subscription left behind gets nothing (PushTargets), while a device left paired keeps its whole access
	if err := dropPushSubsLocked(dir, func(s PushSub) bool { return slices.Contains(pairIDs, s.PairID) }); err != nil {
		return dropped, fmt.Errorf("unpaired, but the notification subscriptions weren't dropped: %w", err)
	}
	return dropped, nil
}

type PairedDeviceInfo struct {
	Device  string
	Paired  time.Time
	Answers bool
	Rates   bool
	// Questions: it may answer Claude's own questions, by its own right or with Answers
	Questions bool
	// AutoMode: it may enable Auto Mode from /manager off-Mac
	AutoMode bool
}

func Devices(dir string) ([]PairedDeviceInfo, error) {
	sessions, err := readSessions(dir)
	if err != nil {
		return nil, err
	}
	var out []PairedDeviceInfo
	for _, s := range sessions {
		out = append(out, PairedDeviceInfo{
			Device:    s.Device,
			Paired:    time.Unix(s.Paired, 0),
			Answers:   slices.Contains(s.Scopes, ScopeAnswers),
			Rates:     slices.Contains(s.Scopes, ScopeRates),
			Questions: sessionHasScope(s, ScopeQuestions),
			AutoMode:  slices.Contains(s.Scopes, ScopeAutoMode),
		})
	}
	return out, nil
}

// onMac is how the page names a browser on a Mac (deviceName in device.js).
var onMac = regexp.MustCompile(`(?i)\bon mac\b`)

// IsMacDevice reports whether a paired device label identifies a browser running on a Mac.
func IsMacDevice(device string) bool {
	return onMac.MatchString(device)
}

// SetAnswers gives the paired device, named in full, the right to answer permission prompts, or takes it away. It
// isn't given to a browser on a Mac by its name, a guard against a slip only (the browser picks the name), nor to a
// device that doesn't see the prompts. It holds for that pairing: a new one, under the same name too, starts without.
func SetAnswers(dir, device string, on bool) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	sessions, err := readSessions(dir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(sessions, func(s session) bool { return s.Device == device })
	if i < 0 {
		return fmt.Errorf("no paired device named %q: dev serve answers lists them", device)
	}
	s := &sessions[i]
	has := slices.Contains(s.Scopes, ScopeAnswers)
	switch {
	case on == has:
		return nil
	case !on:
		s.Scopes = slices.DeleteFunc(s.Scopes, func(v string) bool { return v == ScopeAnswers })
	case onMac.MatchString(device):
		return errors.New("refused: its name says it is a browser on a Mac")
	case slices.ContainsFunc(AllScopes, func(scope string) bool { return !sessionHasScope(*s, scope) }):
		return errors.New("it doesn't see /manager with its permission prompts: pair it again with dev serve pair --scope all, then give it the right")
	default:
		s.Scopes = append(s.Scopes, ScopeAnswers)
	}
	return writeFile(dir, sessionFile, sessions)
}

// SetRates gives the paired device, named in full, the right to rate decisions/handoffs and overrule decisions, or
// takes it away. Unlike SetAnswers, browsers on a Mac are allowed. It holds for that pairing: a new one, under the
// same name too, starts without.
func SetRates(dir, device string, on bool) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	sessions, err := readSessions(dir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(sessions, func(s session) bool { return s.Device == device })
	if i < 0 {
		return fmt.Errorf("no paired device named %q: dev serve rates lists them", device)
	}
	s := &sessions[i]
	has := slices.Contains(s.Scopes, ScopeRates)
	switch {
	case on == has:
		return nil
	case !on:
		s.Scopes = slices.DeleteFunc(s.Scopes, func(v string) bool { return v == ScopeRates })
	default:
		if len(s.Scopes) == 0 {
			s.Scopes = []string{ScopeBoard}
		}
		s.Scopes = append(s.Scopes, ScopeRates)
	}
	return writeFile(dir, sessionFile, sessions)
}

// SetQuestions gives the paired device, named in full, the right to answer Claude's own questions, or takes it away.
// Unlike SetAnswers it takes a browser on a Mac, so one that agents drive too then lets them answer. It holds for that
// pairing: a new one, under the same name too, starts without.
func SetQuestions(dir, device string, on bool) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	sessions, err := readSessions(dir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(sessions, func(s session) bool { return s.Device == device })
	if i < 0 {
		return fmt.Errorf("no paired device named %q: dev serve questions lists them", device)
	}
	s := &sessions[i]
	has := slices.Contains(s.Scopes, ScopeQuestions)
	switch {
	case !on && slices.Contains(s.Scopes, ScopeAnswers):
		return errors.New("it may answer permission prompts, and questions with them: take that away with dev serve answers off")
	case on == has:
		return nil
	case !on:
		s.Scopes = slices.DeleteFunc(s.Scopes, func(v string) bool { return v == ScopeQuestions })
	case slices.ContainsFunc(AllScopes, func(scope string) bool { return !sessionHasScope(*s, scope) }):
		return errors.New("it doesn't see /manager with its questions: pair it again with dev serve pair --scope all, then give it the right")
	default:
		s.Scopes = append(s.Scopes, ScopeQuestions)
	}
	return writeFile(dir, sessionFile, sessions)
}

// SetAutoMode gives the paired off-Mac device the right to enable Auto Mode from /manager, or takes it away.
// Refused for browsers on a Mac (like SetAnswers) and for devices without ScopeManager.
func SetAutoMode(dir, device string, on bool) error {
	unlock, err := lock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	sessions, err := readSessions(dir)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(sessions, func(s session) bool { return s.Device == device })
	if i < 0 {
		return fmt.Errorf("no paired device named %q: dev serve auto-mode lists them", device)
	}
	s := &sessions[i]
	has := slices.Contains(s.Scopes, ScopeAutoMode)
	switch {
	case on == has:
		return nil
	case !on:
		s.Scopes = slices.DeleteFunc(s.Scopes, func(v string) bool { return v == ScopeAutoMode })
	case onMac.MatchString(device):
		return errors.New("refused: its name says it is a browser on a Mac")
	case !sessionHasScope(*s, ScopeManager):
		return errors.New("it doesn't see /manager: pair it again with dev serve pair --scope manager or --scope all, then give it the right")
	default:
		s.Scopes = append(s.Scopes, ScopeAutoMode)
	}
	return writeFile(dir, sessionFile, sessions)
}

// GivePairIDs gives each session without a pair_id a random one, so it needs no re-pairing, and returns how many.
func GivePairIDs(dir string) (int, error) {
	unlock, err := lock(dir)
	if err != nil {
		return 0, err
	}
	defer unlock()
	sessions, err := readSessions(dir)
	if err != nil {
		return 0, err
	}
	given := 0
	for i := range sessions {
		if sessions[i].PairID == "" {
			id := make([]byte, 16)
			_, _ = rand.Read(id) // never fails: it crashes instead
			sessions[i].PairID = hex.EncodeToString(id)
			given++
		}
	}
	if given == 0 {
		return 0, nil
	}
	return given, writeFile(dir, sessionFile, sessions)
}

// Session is a Guard for any scope: the request carries a paired device's session cookie, else 401 (500
// if sessions can't be read).
// It reads sessions.json without the lock: writeFile replaces it by a rename.
func (a *Auth) Session(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, err := a.paired(r)
		if err != nil {
			log.Printf("dev serve: sessions not read: %v", err)
			writeError(w, http.StatusInternalServerError, "the sessions couldn't be read: see dev serve's output")
			return
		}
		if !ok {
			writeError(w, http.StatusUnauthorized, "this device isn't paired: run dev serve pair on the Mac and enter its code")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// cookieName is per port: browsers scope cookies by host only, so two dev serves on one host would share one.
func cookieName(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && isDigits(port) {
		return cookiePrefix + "_" + port
	}
	return cookiePrefix
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// SessionWithScope enforces paired authentication (cookie or Bearer token), required scope, and optional LAN restriction.
func (a *Auth) SessionWithScope(scope string, allowLAN bool) func(http.Handler) http.Handler {
	return a.sessionGuard(scope, allowLAN, false)
}

// BrowserSessionWithScope enforces paired browser-cookie authentication (rejecting Authorization: Bearer tokens),
// required scope, and optional LAN restriction. Used for human-only mutations such as decision ratings.
func (a *Auth) BrowserSessionWithScope(scope string, allowLAN bool) func(http.Handler) http.Handler {
	return a.sessionGuard(scope, allowLAN, true)
}

func (a *Auth) sessionGuard(scope string, allowLAN, cookieOnly bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !allowLAN && a.BindKind == LAN {
				writeError(w, http.StatusForbidden, scope+" routes are disabled over plain HTTP LAN: use loopback or tailnet")
				return
			}
			if cookieOnly && strings.TrimSpace(r.Header.Get("Authorization")) != "" {
				writeError(w, http.StatusForbidden, "this action requires a paired browser session cookie, not a bearer token")
				return
			}
			var (
				sess session
				ok   bool
				err  error
			)
			if cookieOnly {
				sess, ok, err = a.pairedCookieSession(r)
			} else {
				sess, ok, err = a.pairedSession(r)
			}
			if err != nil {
				log.Printf("dev serve: sessions not read: %v", err)
				writeError(w, http.StatusInternalServerError, "the sessions couldn't be read: see dev serve's output")
				return
			}
			if !ok {
				writeError(w, http.StatusUnauthorized, "this device isn't paired: run dev serve pair on the Mac and enter its code")
				return
			}
			if scope == ScopeAnswers && !sessionHasScope(sess, scope) {
				writeError(w, http.StatusForbidden, "this device has no right to answer permission prompts: dev serve answers in a terminal gives it")
				return
			}
			if scope == ScopeQuestions && !sessionHasScope(sess, scope) {
				writeError(w, http.StatusForbidden, "this device has no right to answer questions: dev serve questions in a terminal gives it")
				return
			}
			if scope == ScopeRates && !sessionHasScope(sess, scope) {
				writeError(w, http.StatusForbidden, "this device has no right to rate or overrule decisions: dev serve rates in a terminal gives it")
				return
			}
			if scope == ScopeAutoMode && !sessionHasScope(sess, scope) {
				writeError(w, http.StatusForbidden, "this device has no right to enable Auto Mode: dev serve auto-mode in a terminal gives it")
				return
			}
			if scope != "" && !sessionHasScope(sess, scope) {
				flags := "--scope " + scope
				if scope != ScopeManager {
					// --scope board or dialogs alone drops the others; manager keeps board
					flags = "--scope all"
				}
				writeError(w, http.StatusForbidden, fmt.Sprintf("session lacks %q scope: re-pair with dev serve pair %s", scope, flags))
				return
			}
			device := &openbot.Device{ID: sess.PairID, Label: sess.Device}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), pairedDeviceKey{}, device)))
		})
	}
}

// HasScope reports whether the incoming request is authenticated for scope under the bind kind.
func (a *Auth) HasScope(r *http.Request, scope string, allowLAN bool) bool {
	if !allowLAN && a.BindKind == LAN {
		return false
	}
	sess, ok, err := a.pairedSession(r)
	if err != nil || !ok {
		return false
	}
	return scope == "" || sessionHasScope(sess, scope)
}

// MayAnswer reports whether AnswersGuard's session guard would let r through: a browser's cookie, not a bearer token.
func (a *Auth) MayAnswer(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Authorization")) == "" && a.HasScope(r, ScopeAnswers, false)
}

// MayAnswerQuestions reports whether QuestionsGuard's session guard would let r through: a browser's cookie, not a bearer token.
func (a *Auth) MayAnswerQuestions(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Authorization")) == "" && a.HasScope(r, ScopeQuestions, false)
}

// AnyMayAnswerQuestions reports whether some paired device may answer Claude's own questions on this bind.
func (a *Auth) AnyMayAnswerQuestions() (bool, error) { return a.anyMay(ScopeQuestions) }

// AnyMayAnswer reports whether some paired device may answer permission prompts on this bind.
func (a *Auth) AnyMayAnswer() (bool, error) { return a.anyMay(ScopeAnswers) }

// anyMay reports whether some paired device that sees the prompts has scope on this bind.
func (a *Auth) anyMay(scope string) (bool, error) {
	if a.BindKind == LAN {
		return false, nil
	}
	sessions, err := readSessions(a.Dir)
	return slices.ContainsFunc(sessions, func(s session) bool {
		return sessionHasScope(s, scope) && sessionHasScope(s, ScopeDialogs)
	}), err
}

// MayRate reports whether ManagerRateGuard's session guard would let r through: a browser's cookie, not a bearer token.
func (a *Auth) MayRate(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Authorization")) == "" && a.HasScope(r, ScopeRates, false)
}

// MayEnableAutoMode reports whether r may enable Auto Mode from the UI (off-Mac browser cookie with ScopeAutoMode, never loopback/LAN/Bearer).
func (a *Auth) MayEnableAutoMode(r *http.Request) bool {
	if a.BindKind == Loopback || a.BindKind == LAN {
		return false
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		return false
	}
	sess, ok, err := a.pairedCookieSession(r)
	if err != nil || !ok {
		return false
	}
	return sessionHasScope(sess, ScopeAutoMode) && !onMac.MatchString(sess.Device)
}

// AutoModeEnableGuard enforces off-Mac browser-cookie authentication (never loopback, LAN, Bearer, or Mac device) with ScopeAutoMode.
func (a *Auth) AutoModeEnableGuard() func(http.Handler) http.Handler {
	base := a.BrowserSessionWithScope(ScopeAutoMode, false)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if a.BindKind == Loopback || a.BindKind == LAN {
				writeError(w, http.StatusForbidden, "enabling Auto Mode from the UI is only allowed off-Mac over tailnet")
				return
			}
			base(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dev := pairedDevice(r)
				if dev == nil || dev.Test || onMac.MatchString(dev.Label) {
					writeError(w, http.StatusForbidden, "enabling Auto Mode from the UI is refused on a Mac browser")
					return
				}
				next.ServeHTTP(w, r)
			})).ServeHTTP(w, r)
		})
	}
}

func sessionHasScope(s session, scope string) bool {
	if len(s.Scopes) == 0 {
		return scope == ScopeBoard
	}
	return slices.Contains(s.Scopes, scope) || scope == ScopeQuestions && slices.Contains(s.Scopes, ScopeAnswers)
}

func requestToken(r *http.Request) string {
	if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {
		if tok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer ")); tok != "" {
			return tok
		}
	}
	return requestCookieToken(r)
}

func requestCookieToken(r *http.Request) string {
	if c, err := r.Cookie(cookieName(r)); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

func (a *Auth) paired(r *http.Request) (bool, error) {
	_, ok, err := a.pairedSession(r)
	return ok, err
}

func (a *Auth) pairedSession(r *http.Request) (session, bool, error) {
	return a.sessionForToken(requestToken(r))
}

func (a *Auth) pairedCookieSession(r *http.Request) (session, bool, error) {
	return a.sessionForToken(requestCookieToken(r))
}

func (a *Auth) sessionForToken(tok string) (session, bool, error) {
	if tok == "" {
		return session{}, false, nil
	}
	sessions, err := readSessions(a.Dir)
	if err != nil {
		return session{}, false, err
	}
	sum := []byte(hash(tok))
	var matched session
	found := 0
	for _, s := range sessions {
		if subtle.ConstantTimeCompare(sum, []byte(s.Hash)) == 1 {
			matched = s
			found = 1
		}
	}
	return matched, found == 1, nil
}

// Pair is POST /v1/pair {"code","device"}: a pending, unexpired code sets a new session cookie and is used up.
// maxMisses wrong codes void it. It needs JSON or X-Dev-Page: 1, which a cross-site page can't send without a CORS
// preflight this server never answers, so another site can't burn the code's tries.
func (a *Auth) Pair(w http.ResponseWriter, r *http.Request) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" && r.Header.Get("X-Dev-Page") != "1" {
		writeError(w, http.StatusBadRequest, "send the pairing as Content-Type: application/json")
		return
	}
	var req struct {
		Code, Device string
		Bearer       bool
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, `send {"code":"…","device":"…"}`)
		return
	}
	device := deviceName(req.Device)
	if device == "" {
		writeError(w, http.StatusBadRequest, "name the device")
		return
	}
	if a.BindKind == Loopback {
		device = nameAt(device, r.Host)
	}
	code := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, req.Code)

	unlock, err := lock(a.Dir)
	if err != nil {
		a.fail(w, err)
		return
	}
	defer unlock()
	var p pending
	switch err := readFile(a.Dir, codeFile, &p); {
	case errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusUnauthorized, "no pairing code is pending: run dev serve pair on the Mac")
		return
	case err != nil:
		a.fail(w, err)
		return
	}
	if !p.checkable() {
		a.drop(w, http.StatusUnauthorized, "this dev serve can't check the pending code (restart dev serve after updating dev): run dev serve pair on the Mac again")
		return
	}
	if a.Now().Unix() >= p.Expires {
		a.drop(w, http.StatusUnauthorized, "the code has expired: run dev serve pair on the Mac again")
		return
	}
	got, err := p.derive(code)
	if err != nil {
		a.fail(w, err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(p.Hash)) != 1 {
		if p.Misses++; p.Misses >= maxMisses {
			log.Printf("dev serve: pairing code voided after %d wrong codes", maxMisses)
			a.drop(w, http.StatusTooManyRequests, "too many wrong codes: run dev serve pair on the Mac again")
			return
		}
		if err := writeFile(a.Dir, codeFile, p); err != nil {
			a.fail(w, err)
			return
		}
		writeError(w, http.StatusUnauthorized, "wrong code")
		return
	}
	// Used up before the session is stored: a failure after this needs a new code, never a second use
	if err := os.Remove(filepath.Join(a.Dir, codeFile)); err != nil {
		a.fail(w, err)
		return
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw) // never fails: it crashes instead
	token := hex.EncodeToString(raw)
	sessions, err := readSessions(a.Dir)
	if err != nil {
		a.fail(w, err)
		return
	}
	scopes := slices.DeleteFunc(slices.Clone(p.Scopes), func(s string) bool {
		return s == ScopeAnswers || s == ScopeRates || s == ScopeQuestions || s == ScopeAutoMode
	})
	if a.BindKind == LAN {
		scopes = []string{ScopeBoard}
	} else if len(scopes) == 0 {
		scopes = []string{ScopeBoard, ScopeManager}
	}
	kept := []session{{Device: device, Hash: hash(token), Paired: a.Now().Unix(), Scopes: scopes, PairID: p.Salt}}
	var replaced []string
	for _, s := range sessions {
		if s.Device != device {
			kept = append(kept, s)
		} else {
			replaced = append(replaced, s.PairID)
		}
	}
	if err := writeFile(a.Dir, sessionFile, kept); err != nil {
		a.fail(w, err)
		return
	}
	// Else the device's push address stays taken by the pairing it replaced, and it can't subscribe again
	if err := dropPushSubsLocked(a.Dir, func(s PushSub) bool { return slices.Contains(replaced, s.PairID) }); err != nil {
		log.Printf("dev serve: the replaced pairing's notification subscription wasn't dropped: %v", err)
	}
	log.Printf("dev serve: paired device %q (scopes=%v)", device, scopes)
	http.SetCookie(w, &http.Cookie{Name: cookieName(r), Value: token, Path: "/", MaxAge: int(cookieAge.Seconds()),
		HttpOnly: true, Secure: isHTTPSRequest(r), SameSite: http.SameSiteStrictMode})
	if req.Bearer {
		writeJSON(w, http.StatusOK, map[string]any{"device": device, "token": token, "scopes": scopes})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"device": device})
}

// drop voids the pending code and answers code with msg.
func (a *Auth) drop(w http.ResponseWriter, code int, msg string) {
	if err := os.Remove(filepath.Join(a.Dir, codeFile)); err != nil {
		a.fail(w, err)
		return
	}
	writeError(w, code, msg)
}

func (a *Auth) fail(w http.ResponseWriter, err error) {
	log.Printf("dev serve: pairing failed: %v", err)
	writeError(w, http.StatusInternalServerError, "pairing failed: see dev serve's output, then run dev serve pair again")
}

// deviceName is name without control or format characters (unpair prints it), trimmed, at most maxDevice runes.
func deviceName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name))
	if r := []rune(name); len(r) > maxDevice {
		name = strings.TrimSpace(string(r[:maxDevice]))
	}
	return name
}

// nameAt is name ending in " (host)", as the page suggests it: a name given on loopback never replaces the phone's, not
// even "iPhone", which a page an older dev left open there suggests.
func nameAt(name, host string) string {
	at := " (" + host + ")"
	return strings.TrimSuffix(name, at) + at
}

// checkable is whether p is a code record this build wrote: its hash, a 16-byte salt and a sane iteration count, so
// a stale or damaged file can't stall pairing or pass as a wrong code.
func (p pending) checkable() bool {
	salt, err := hex.DecodeString(p.Salt)
	return p.Hash != "" && err == nil && len(salt) == 16 && p.Iter >= 1 && p.Iter <= 10*defaultCodeIter
}

// derive is code's PBKDF2-SHA256 under p's salt and iterations.
func (p pending) derive(code string) (string, error) {
	salt, err := hex.DecodeString(p.Salt)
	if err != nil {
		return "", fmt.Errorf("pairing code salt: %w", err)
	}
	key, err := pbkdf2.Key(sha256.New, code, salt, p.Iter, 32)
	if err != nil {
		return "", fmt.Errorf("pairing code hash: %w", err)
	}
	return hex.EncodeToString(key), nil
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// lock takes dir's lock, shared by dev serve and dev serve pair and unpair; the func releases it.
func lock(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return func() { _ = f.Close() }, nil
}

// Alive marks a running dev serve on dir until the file is closed (or the process exits): a shared lock on dir/alive.
func Alive(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "alive"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return f, nil
}

// AnyAlive is whether a dev serve holds dir's Alive lock, answering or not.
func AnyAlive(dir string) (bool, error) {
	f, err := os.OpenFile(filepath.Join(dir, "alive"), os.O_RDWR, 0) // an exclusive flock wants a writable one on NFS
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	return false, nil
}

func readSessions(dir string) ([]session, error) {
	var s []session
	if err := readFile(dir, sessionFile, &s); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return s, nil
}

func readFile(dir, name string, v any) error {
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// writeFile replaces dir/name with v as JSON, mode 0600, by a rename.
func writeFile(dir, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, name+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err := errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}
