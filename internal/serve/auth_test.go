package serve

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/openbot"
	"time"

	"github.com/ppf/dev/internal/desktop"
)

type authed struct {
	h   http.Handler
	dir string
	now *time.Time
}

func newAuthed(t *testing.T) authed {
	now, l := time.Unix(1700000000, 0), lists
	a := &Auth{Dir: filepath.Join(t.TempDir(), "serve"), BindKind: LAN, Now: func() time.Time { return now }}
	cfg := Config{Version: "v1", Now: a.Now, Lists: func() (json.RawMessage, error) { return json.RawMessage(l), nil },
		Guard: a.Session, Pair: http.HandlerFunc(a.Pair),
		Answer: func(string, int, string, string, string, *openbot.Device) error { return nil }, Done: func(string, int, string) error { return nil }}
	return authed{Handler(cfg), a.Dir, &now}
}

func (s authed) do(method, path, body string, cookie *http.Cookie, header bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://192.168.1.5:8417"+path, strings.NewReader(body))
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if header {
		r.Header.Set("X-Dev-Page", "1")
	}
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, r)
	return w
}

func (s authed) code(t *testing.T) string {
	t.Helper()
	code, err := NewCode(s.dir, *s.now)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func (s authed) pair(code, device string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"code": code, "device": device})
	return s.do(http.MethodPost, "/v1/pair", string(b), nil, true)
}

const actBody = `{"boss":"b","id":1,"question":"Q","option":"A","text":"T"}`

func refused(t *testing.T, what string, w *httptest.ResponseRecorder, code int, why string) {
	t.Helper()
	var e struct{ Error string }
	if w.Code != code || json.Unmarshal(w.Body.Bytes(), &e) != nil || !strings.Contains(e.Error, why) {
		t.Errorf("%s: %d %s, want %d with %q", what, w.Code, w.Body, code, why)
	}
}

// A cheap code hash keeps the tests fast; BenchmarkCodeGuess times the real one.
func init() { codeIter = 1000 }

// One guess at the real cost: go test ./internal/serve -run - -bench CodeGuess
func BenchmarkCodeGuess(b *testing.B) {
	p := pending{Salt: strings.Repeat("ab", 16), Iter: defaultCodeIter}
	for b.Loop() {
		if _, err := p.derive("12345678"); err != nil {
			b.Fatal(err)
		}
	}
}

// The code file holds a salted PBKDF2 hash with its parameters, never the code or its plain SHA-256; a record this
// dev serve can't check (an older format, a bad salt or iteration count) is dropped, not counted as a wrong code.
func TestCodeFile(t *testing.T) {
	s := newAuthed(t)
	code := strings.ReplaceAll(s.code(t), " ", "")
	raw, err := os.ReadFile(filepath.Join(s.dir, codeFile))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	keys := slices.Sorted(maps.Keys(fields))
	if strings.Join(keys, ",") != "code_pbkdf2_sha256,expires,iterations,salt,track" {
		t.Errorf("code file fields %v", keys)
	}
	var p pending
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if p.Hash == hash(code) || len(p.Salt) != 32 || p.Iter != codeIter {
		t.Errorf("code file %s", raw)
	}
	if got, err := p.derive(code); err != nil || got != p.Hash {
		t.Errorf("derive: %s %v, want the stored hash", got, err)
	}
	if got, _ := (pending{Salt: strings.Repeat("0", 32), Iter: p.Iter}).derive(code); got == p.Hash {
		t.Error("the salt doesn't change the hash")
	}

	for name, bad := range map[string]string{
		"old format":      `{"code_sha256":"` + hash(code) + `","expires":%d}`,
		"no iterations":   `{"code_pbkdf2_sha256":"` + p.Hash + `","salt":"` + p.Salt + `","expires":%d}`,
		"huge iterations": `{"code_pbkdf2_sha256":"` + p.Hash + `","salt":"` + p.Salt + `","iterations":2000000000,"expires":%d}`,
		"short salt":      `{"code_pbkdf2_sha256":"` + p.Hash + `","salt":"00","iterations":1000,"expires":%d}`,
	} {
		if err := os.WriteFile(filepath.Join(s.dir, codeFile), fmt.Appendf(nil, bad, p.Expires), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(t, name, s.pair(code, "p"), 401, "run dev serve pair on the Mac again")
		refused(t, name+", then", s.pair(code, "p"), 401, "no pairing code is pending")
	}
}

// Pairing on loopback under the phone's name keeps the phone paired; pairing again there replaces only itself.
func TestPairLoopbackKeepsPhone(t *testing.T) {
	dir, now := t.TempDir(), time.Now()
	pair := func(kind Kind, host, device string) {
		t.Helper()
		code, err := NewCode(dir, now)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://"+host+"/v1/pair", strings.NewReader(fmt.Sprintf(`{"code":%q,"device":%q}`, code, device)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		(&Auth{Dir: dir, BindKind: kind, Now: func() time.Time { return now }}).Pair(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pair %q on %s: %d %s", device, host, rec.Code, rec.Body)
		}
	}
	pair(Tailnet, "100.64.0.1:8417", "iPhone")
	pair(Loopback, "127.0.0.1:8417", "iPhone")
	pair(Loopback, "127.0.0.1:8417", "iPhone (127.0.0.1:8417)")
	pair(Loopback, "127.0.0.1:8417", strings.Repeat("é", 60))
	pair(Loopback, "127.0.0.1:9000", "iPhone")
	sessions, err := readSessions(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sessions {
		got = append(got, s.Device)
	}
	slices.Sort(got)
	if want := []string{"iPhone", "iPhone (127.0.0.1:8417)", "iPhone (127.0.0.1:9000)", strings.Repeat("é", 40) + " (127.0.0.1:8417)"}; !slices.Equal(got, want) {
		t.Errorf("paired %q, want %q", got, want)
	}
	long := strings.Repeat("é", 40) + " (127.0.0.1:8417)"
	if dropped, err := Unpair(dir, long); err != nil || !slices.Equal(dropped, []string{long}) {
		t.Errorf("unpair of a long name: %q %v", dropped, err)
	}
}

// A code pairs once: the cookie reads the board, the files are 0600 and hold no secret.
func TestPair(t *testing.T) {
	s := newAuthed(t)
	code := s.code(t)
	w := s.pair(code, "  iPhone\x1b[31m\u202e  ")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"device": "iPhone[31m"`) {
		t.Fatalf("pair: %d %s", w.Code, w.Body)
	}
	c := w.Result().Cookies()[0]
	if c.Name != "dev_session_8417" || len(c.Value) != 64 || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.MaxAge <= 0 || c.Secure {
		t.Errorf("cookie %+v", c)
	}
	if w := s.do(http.MethodGet, "/v1/board", "", c, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"decide": 1`) {
		t.Errorf("board with the cookie: %d %s", w.Code, w.Body)
	}
	if w := s.do(http.MethodPost, "/v1/done", actBody, c, true); w.Code != 200 {
		t.Errorf("done with cookie and header: %d %s", w.Code, w.Body)
	}
	refused(t, "the code again", s.pair(code, "other"), 401, "no pairing code is pending")
	stored, err := os.ReadFile(filepath.Join(s.dir, sessionFile))
	if err != nil || strings.Contains(string(stored), c.Value) || !strings.Contains(string(stored), hash(c.Value)) {
		t.Errorf("sessions file %s, %v: want the token's hash only", stored, err)
	}
	for _, name := range []string{sessionFile, "lock"} {
		if fi, err := os.Stat(filepath.Join(s.dir, name)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v, want 0600", name, fi.Mode(), err)
		}
	}
	if fi, err := os.Stat(s.dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("dir: %v %v, want 0700", fi.Mode(), err)
	}
}

// Cookies ignore the port, so a second dev serve on the host must not read or replace this one's session.
func TestCookiePerPort(t *testing.T) {
	s := newAuthed(t)
	c := s.pair(s.code(t), "phone").Result().Cookies()[0]
	other := &http.Cookie{Name: "dev_session_8418", Value: c.Value}
	refused(t, "a cookie named for another port", s.do(http.MethodGet, "/v1/board", "", other, false), 401, "isn't paired")
}

// A Host without a numeric port (a proxy, a hostile header) gets the plain name, a valid cookie name.
func TestCookieNameHost(t *testing.T) {
	for host, want := range map[string]string{"h:8417": "dev_session_8417", "[::1]:8417": "dev_session_8417", "h": "dev_session", "h:8 4": "dev_session", "h:;": "dev_session"} {
		if got := cookieName(&http.Request{Host: host}); got != want {
			t.Errorf("%q: %q, want %q", host, got, want)
		}
	}
}

// Each refusal answers its status with a sentence.
func TestAuthRefusals(t *testing.T) {
	s := newAuthed(t)
	refused(t, "board without cookie", s.do(http.MethodGet, "/v1/board", "", nil, false), 401, "isn't paired")
	refused(t, "no code pending", s.pair("12345678", "p"), 401, "no pairing code is pending")
	code := s.code(t)
	c := s.pair(code, "phone").Result().Cookies()[0]
	wrong := &http.Cookie{Name: "dev_session_8417", Value: strings.Repeat("0", 64)}
	refused(t, "board with a wrong cookie", s.do(http.MethodGet, "/v1/board", "", wrong, false), 401, "isn't paired")
	for _, path := range []string{"/v1/answer", "/v1/done"} {
		refused(t, path+" without cookie", s.do(http.MethodPost, path, actBody, nil, true), 401, "isn't paired")
		refused(t, path+" with a wrong cookie", s.do(http.MethodPost, path, actBody, wrong, true), 401, "isn't paired")
		refused(t, path+" without header", s.do(http.MethodPost, path, actBody, c, false), 403, "from the page only")
	}
	refused(t, "pair not JSON", s.do(http.MethodPost, "/v1/pair", "code=1", nil, true), 400, "send {")
	refused(t, "pair without device", s.pair(s.code(t), " \n"), 400, "name the device")
	refused(t, "pair body too big", s.do(http.MethodPost, "/v1/pair", `{"device":"`+strings.Repeat("x", 2000)+`"}`, nil, true), 400, "send {")

	// A cross-site form (text/plain, no X-Dev-Page) is refused before it costs the code a try
	code = s.code(t)
	for range maxMisses {
		refused(t, "cross-site pair", s.do(http.MethodPost, "/v1/pair", `{"code":"0","device":"p"}`, nil, false), 400, "application/json")
	}
	r := httptest.NewRequest(http.MethodPost, "http://192.168.1.5:8417/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"p"}`))
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	w := httptest.NewRecorder()
	if s.h.ServeHTTP(w, r); w.Code != 200 {
		t.Errorf("JSON pair after cross-site tries: %d %s", w.Code, w.Body)
	}

	code = s.code(t)
	*s.now = s.now.Add(CodeTTL)
	refused(t, "expired code", s.pair(code, "p"), 401, "expired")
	refused(t, "expired code again", s.pair(code, "p"), 401, "no pairing code is pending")

	code = s.code(t)
	for i := 1; i < maxMisses; i++ {
		refused(t, "wrong code", s.pair("00000000", "p"), 401, "wrong code")
	}
	refused(t, "a miss too many", s.pair("00000000", "p"), 429, "too many wrong codes")
	refused(t, "the right code after the limit", s.pair(code, "p"), 401, "no pairing code is pending")

	// Misses count per code: a new code gets every try
	code = s.code(t)
	refused(t, "a new code's first miss", s.pair("00000000", "p"), 401, "wrong code")
	if w := s.pair(code, "p"); w.Code != 200 {
		t.Errorf("new code: %d %s", w.Code, w.Body)
	}
}

// Unpair drops one device, or every one; re-pairing a device replaces its session.
func TestUnpair(t *testing.T) {
	s := newAuthed(t)
	pair := func(device string) *http.Cookie {
		w := s.pair(s.code(t), device)
		if w.Code != 200 {
			t.Fatalf("pair %s: %d %s", device, w.Code, w.Body)
		}
		return w.Result().Cookies()[0]
	}
	old, phone, pad := pair("phone"), pair("phone"), pair("pad")
	board := func(c *http.Cookie) int { return s.do(http.MethodGet, "/v1/board", "", c, false).Code }
	if board(old) != 401 || board(phone) != 200 || board(pad) != 200 {
		t.Errorf("re-paired: old %d phone %d pad %d, want 401 200 200", board(old), board(phone), board(pad))
	}
	if got, err := Unpair(s.dir, "phone"); err != nil || strings.Join(got, ",") != "phone" {
		t.Errorf("unpair phone: %v %v", got, err)
	}
	if board(phone) != 401 || board(pad) != 200 {
		t.Errorf("after unpair phone: phone %d pad %d", board(phone), board(pad))
	}
	if got, err := Unpair(s.dir, " \u200b"); err == nil || got != nil || board(pad) != 200 {
		t.Errorf("unpair a blank name: %v %v, want refused, pad kept", got, err)
	}
	if got, err := Unpair(s.dir, "watch"); err != nil || got != nil {
		t.Errorf("unpair unknown: %v %v", got, err)
	}
	if got, err := Unpair(s.dir, ""); err != nil || strings.Join(got, ",") != "pad" || board(pad) != 401 {
		t.Errorf("unpair all: %v %v", got, err)
	}
}

// A tracked code's lookup names only the device that used that code
func TestTrackedCode(t *testing.T) {
	dir := t.TempDir()
	pair := func(code, device string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/pair", strings.NewReader(fmt.Sprintf(`{"code":%q,"device":%q}`, code, device)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		(&Auth{Dir: dir, BindKind: Tailnet, Now: time.Now}).Pair(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pair %s: %d %s", device, rec.Code, rec.Body)
		}
	}
	voided, first, err := NewTrackedCode(dir, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	code, second, err := NewTrackedCode(dir, nil, time.Now()) // voids the first
	if err != nil || code == voided {
		t.Fatal(code, err)
	}
	pair(code, "tablet")
	if code, err = NewCode(dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	pair(code, "phone")
	for want, device := range map[string]func() (string, error){"": first, "tablet": second} {
		if got, err := device(); err != nil || got != want {
			t.Errorf("got %q %v, want %q", got, err, want)
		}
	}
}

func TestServed(t *testing.T) {
	local := func(netip.Addr) bool { return true }
	health := func(w http.ResponseWriter, body string, code int) { w.WriteHeader(code); _, _ = w.Write([]byte(body)) }
	for _, tt := range []struct {
		name, body string
		code       int
		version    string
		running    bool
	}{
		{"dev serve", `{"ok":true,"version":"v0.72.0"}`, 200, "v0.72.0", true},
		{"no version", `{"ok":true}`, 200, "", false},
		{"another program", `hello`, 200, "", false},
		{"500", `{"ok":true}`, 500, "", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { health(w, tt.body, tt.code) }))
		dir := t.TempDir()
		ap := netip.MustParseAddrPort(srv.Listener.Addr().String())
		if _, err := RecordAddr(dir, ap, false, "/tmp/test-socket"); err != nil {
			t.Fatal(err)
		}
		got, err := Served(dir, local, time.Second)
		if tt.running && (err != nil || !slices.Equal(got, []Running{{Addr: ap, Version: tt.version, Socket: "/tmp/test-socket"}})) || !tt.running && !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s: %v %v", tt.name, got, err)
		}
		srv.Close()
		if _, err := Served(dir, local, time.Second); !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s closed: %v", tt.name, err)
		}
	}
	if _, err := Served(t.TempDir(), local, time.Second); !errors.Is(err, ErrNotRunning) {
		t.Errorf("no record: %v", err)
	}
	for _, rec := range []string{`"127.0.`, `{}`} {
		bad := t.TempDir()
		if err := os.WriteFile(filepath.Join(bad, legacyAddrFile), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(bad, addrDir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bad, addrDir, "127.0.0.1:1.json"), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Served(bad, local, time.Second); !errors.Is(err, ErrNotRunning) {
			t.Errorf("corrupt record %s: %v", rec, err)
		}
	}
}

// fakeServe is a dev serve for TestServedMany: its health answer and record.
type fakeServe struct {
	srv    *httptest.Server
	ap     netip.AddrPort
	forget func() error
}

func startFake(t *testing.T, dir string) *fakeServe {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"version":"v1"}`))
	}))
	t.Cleanup(srv.Close)
	f := &fakeServe{srv: srv, ap: netip.MustParseAddrPort(srv.Listener.Addr().String())}
	var err error
	if f.forget, err = RecordAddr(dir, f.ap, false, ""); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeServe) stop(t *testing.T) {
	t.Helper()
	f.srv.Close()
	if err := f.forget(); err != nil {
		t.Fatal(err)
	}
}

func addrsOf(rs []Running) []netip.AddrPort {
	var aps []netip.AddrPort
	for _, r := range rs {
		aps = append(aps, r.Addr)
	}
	return aps
}

func deadPid(t *testing.T) int {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

// #146: any number of dev serves on one state folder, stopped in any order or crashed: Served lists the ones that answer.
func TestServedMany(t *testing.T) {
	local := func(netip.Addr) bool { return true }
	want := func(t *testing.T, dir string, live ...*fakeServe) {
		t.Helper()
		var aps []netip.AddrPort
		for _, f := range live {
			aps = append(aps, f.ap)
		}
		slices.SortFunc(aps, netip.AddrPort.Compare)
		got, err := Served(dir, local, time.Second)
		if len(live) == 0 && !errors.Is(err, ErrNotRunning) || len(live) > 0 && (err != nil || !slices.Equal(addrsOf(got), aps)) {
			t.Fatalf("got %v %v, want %v", addrsOf(got), err, aps)
		}
	}
	for _, order := range [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		t.Run(fmt.Sprint("stop order ", order), func(t *testing.T) {
			dir := t.TempDir()
			serves := []*fakeServe{startFake(t, dir), startFake(t, dir), startFake(t, dir)}
			want(t, dir, serves...)
			for i, n := range order {
				serves[n].stop(t)
				var live []*fakeServe
				for _, m := range order[i+1:] {
					live = append(live, serves[m])
				}
				want(t, dir, live...)
			}
		})
	}
	t.Run("crash", func(t *testing.T) {
		dir := t.TempDir()
		a, b := startFake(t, dir), startFake(t, dir)
		b.srv.Close() // no forget
		want(t, dir, a)
		crashed := filepath.Join(dir, addrDir, b.ap.String()+".json")
		if err := writeFile(filepath.Join(dir, addrDir), b.ap.String()+".json", addrRecord{Addr: b.ap.String(), Pid: deadPid(t)}); err != nil {
			t.Fatal(err)
		}
		want(t, dir, a)
		startFake(t, dir) // drops the record of a process gone
		if _, err := os.Stat(crashed); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("crashed record kept: %v", err)
		}
	})
	t.Run("same address, next serve", func(t *testing.T) {
		dir := t.TempDir()
		a := startFake(t, dir)
		a.srv.Close()
		// Another process bound a's address after a closed its listener
		next := addrRecord{Addr: a.ap.String(), Pid: os.Getppid()}
		if err := writeFile(filepath.Join(dir, addrDir), a.ap.String()+".json", next); err != nil {
			t.Fatal(err)
		}
		if err := a.forget(); err != nil {
			t.Fatal(err)
		}
		var got addrRecord
		if err := readFile(filepath.Join(dir, addrDir), a.ap.String()+".json", &got); err != nil || got != next {
			t.Errorf("the next serve's record: %v %v, want kept", got, err)
		}
	})
	t.Run("another machine's address", func(t *testing.T) {
		dir := t.TempDir()
		a := startFake(t, dir)
		if _, err := Served(dir, func(netip.Addr) bool { return false }, time.Second); !errors.Is(err, ErrNotRunning) ||
			!strings.Contains(err.Error(), "runs on "+a.ap.String()+", no longer this Mac's address") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("reload re-bound elsewhere", func(t *testing.T) {
		dir := t.TempDir()
		a, b := startFake(t, dir), startFake(t, dir) // b: the same pid before its reload's exec
		if _, err := RecordAddr(dir, netip.AddrPortFrom(b.ap.Addr(), b.ap.Port()+1), true, ""); err != nil {
			t.Fatal(err)
		}
		names, err := recordNames(filepath.Join(dir, addrDir))
		if err != nil || len(names) != 1 || names[0] != netip.AddrPortFrom(b.ap.Addr(), b.ap.Port()+1).String()+".json" {
			t.Errorf("records %q %v, want the new address only (a %s is this pid's too)", names, err, a.ap)
		}
	})
	t.Run("live address, process gone", func(t *testing.T) {
		dir := t.TempDir()
		a := startFake(t, dir)
		if err := writeFile(filepath.Join(dir, addrDir), a.ap.String()+".json", addrRecord{Addr: a.ap.String(), Pid: deadPid(t)}); err != nil {
			t.Fatal(err)
		}
		want(t, dir)
	})
	t.Run("unreadable record", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, addrDir), 0o700); err != nil {
			t.Fatal(err)
		}
		bad := filepath.Join(dir, addrDir, "127.0.0.1:1.json")
		if err := os.WriteFile(bad, []byte(`{}`), 0o000); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(bad); err == nil {
			t.Skip("mode 000 doesn't stop this user reading it (root)")
		}
		if _, err := Served(dir, local, time.Second); err == nil || errors.Is(err, ErrNotRunning) {
			t.Errorf("alone: %v, want its read error", err)
		}
		if _, err := ServedAt(dir, local, netip.MustParseAddrPort("127.0.0.1:2"), time.Second); !errors.Is(err, ErrNotRunning) {
			t.Errorf("asked for another address: %v, want not running", err)
		}
		startFake(t, t.TempDir()) // nor does it stop a start beside it
		if _, err := RecordAddr(dir, netip.MustParseAddrPort("127.0.0.1:2"), false, ""); err != nil {
			t.Errorf("a start beside it: %v", err)
		}
		a := startFake(t, t.TempDir())
		if err := writeFile(filepath.Join(dir, addrDir), a.ap.String()+".json", addrRecord{Addr: a.ap.String(), Pid: os.Getpid()}); err != nil {
			t.Fatal(err)
		}
		want(t, dir, a) // beside a live one: that one
	})
	t.Run("ipv6", func(t *testing.T) {
		ln, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("no ::1: %v", err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"version":"v1"}`))
		}))
		srv.Listener = ln
		srv.Start()
		defer srv.Close()
		dir := t.TempDir()
		ap := netip.MustParseAddrPort(ln.Addr().String())
		forget, err := RecordAddr(dir, ap, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Served(dir, local, time.Second); err != nil || !slices.Equal(addrsOf(got), []netip.AddrPort{ap}) {
			t.Fatalf("got %v %v", got, err)
		}
		if err := forget(); err != nil {
			t.Fatal(err)
		}
		want(t, dir)
	})
	t.Run("damaged record beside a live one", func(t *testing.T) {
		dir := t.TempDir()
		a := startFake(t, dir)
		if err := os.WriteFile(filepath.Join(dir, addrDir, "127.0.0.1:1.json"), []byte(`{`), 0o600); err != nil {
			t.Fatal(err)
		}
		want(t, dir, a)
		startFake(t, dir) // a damaged record doesn't stop a start
	})
	t.Run("legacy record", func(t *testing.T) {
		dir := t.TempDir()
		old := startFake(t, t.TempDir()) // a v0.73.0 dev serve: its one record is addr.json
		if err := writeFile(dir, legacyAddrFile, old.ap.String()); err != nil {
			t.Fatal(err)
		}
		a := startFake(t, dir) // another address: the legacy record stays
		want(t, dir, a, old)
		if err := writeFile(dir, legacyAddrFile, a.ap.String()); err != nil { // and a's own address once
			t.Fatal(err)
		}
		want(t, dir, a)
		if err := writeFile(dir, legacyAddrFile, old.ap.String()); err != nil {
			t.Fatal(err)
		}
		old.srv.Close()
		if _, err := RecordAddr(dir, old.ap, false, ""); err != nil { // a dev serve on its address now
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, legacyAddrFile)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("legacy record of its own address kept: %v", err)
		}
	})
}

func TestPhoneFirst(t *testing.T) {
	rs := []Running{{Addr: netip.MustParseAddrPort("127.0.0.1:8417")}, {Addr: netip.MustParseAddrPort("192.168.1.9:8417")},
		{Addr: netip.MustParseAddrPort("100.64.0.2:8417")}}
	slices.SortFunc(rs, phoneFirst)
	if got := fmt.Sprint(addrsOf(rs)); got != "[100.64.0.2:8417 192.168.1.9:8417 127.0.0.1:8417]" {
		t.Errorf("got %s", got)
	}
}

func TestAlive(t *testing.T) {
	dir := t.TempDir()
	if alive, err := AnyAlive(dir); err != nil || alive {
		t.Fatalf("none: %v %v", alive, err)
	}
	first, err := Alive(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Alive(dir) // a second dev serve on the same folder
	if err != nil {
		t.Fatal(err)
	}
	if alive, err := AnyAlive(dir); err != nil || !alive {
		t.Fatalf("held: %v %v", alive, err)
	}
	_ = first.Close()
	_ = second.Close()
	if alive, err := AnyAlive(dir); err != nil || alive {
		t.Fatalf("released: %v %v", alive, err)
	}
}

func TestScopedAuthAndBearer(t *testing.T) {
	now := time.Unix(1700000000, 0)
	dir := t.TempDir()
	codeIter = 10

	// Pair with board-only scope + Bearer:true
	auth := &Auth{Dir: dir, BindKind: Tailnet, Now: func() time.Time { return now }}
	code, err := NewScopedCode(dir, []string{ScopeBoard}, now)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"mac","bearer":true}`))
	req.Header.Set("Content-Type", "application/json")
	auth.Pair(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("pair = %d %s", w.Code, w.Body)
	}
	var out struct {
		Device string   `json:"device"`
		Token  string   `json:"token"`
		Scopes []string `json:"scopes"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Token == "" || !slices.Equal(out.Scopes, []string{ScopeBoard}) {
		t.Fatalf("unexpected pair body: %s (err=%v)", w.Body.String(), err)
	}

	okHandler := http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusNoContent) })

	// Bearer token passes board scope
	rec := httptest.NewRecorder()
	rBoard := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:8417/v1/board", nil)
	rBoard.Header.Set("Authorization", "Bearer "+out.Token)
	auth.SessionWithScope(ScopeBoard, true)(okHandler).ServeHTTP(rec, rBoard)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("bearer board = %d", rec.Code)
	}

	// Bearer token lacking manager scope gets 403
	rec = httptest.NewRecorder()
	rMgr := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:8417/v1/manager/state", nil)
	rMgr.Header.Set("Authorization", "Bearer "+out.Token)
	auth.SessionWithScope(ScopeManager, false)(okHandler).ServeHTTP(rec, rMgr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("board token on manager = %d; want 403", rec.Code)
	}

	// Scoped manager token works on Tailnet/Loopback, refused on plain LAN
	code2, err := NewScopedCode(dir, []string{ScopeBoard, ScopeManager}, now)
	if err != nil {
		t.Fatal(err)
	}
	w2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code2+`","device":"mgr","bearer":true}`))
	req2.Header.Set("Content-Type", "application/json")
	auth.Pair(w2, req2)
	_ = json.Unmarshal(w2.Body.Bytes(), &out)

	rec = httptest.NewRecorder()
	rMgr2 := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:8417/v1/manager/state", nil)
	rMgr2.Header.Set("Authorization", "Bearer "+out.Token)
	auth.SessionWithScope(ScopeManager, false)(okHandler).ServeHTTP(rec, rMgr2)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("manager token on tailnet = %d", rec.Code)
	}

	lanAuth := &Auth{Dir: dir, BindKind: LAN, Now: func() time.Time { return now }}
	rec = httptest.NewRecorder()
	lanAuth.SessionWithScope(ScopeManager, false)(okHandler).ServeHTTP(rec, rMgr2)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("manager scope on LAN = %d; want 403", rec.Code)
	}

	code3, err := NewScopedCode(dir, []string{ScopeDialogs}, now)
	if err != nil {
		t.Fatal(err)
	}
	w3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code3+`","device":"dlg","bearer":true}`))
	req3.Header.Set("Content-Type", "application/json")
	auth.Pair(w3, req3)
	if err := json.Unmarshal(w3.Body.Bytes(), &out); err != nil || w3.Code != http.StatusOK {
		t.Fatalf("pair dialogs only = %d %v", w3.Code, err)
	}
	rDlg := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:8417/v1/board", nil)
	rDlg.Header.Set("Authorization", "Bearer "+out.Token)

	// For board and dialogs --scope all, which drops no scope; the same on loopback
	for _, c := range []struct {
		kind  Kind
		scope string
		r     *http.Request
		hint  string
	}{
		{Tailnet, ScopeDialogs, rMgr2, `dev serve pair --scope all"`},
		{Loopback, ScopeDialogs, rMgr2, `dev serve pair --scope all"`},
		{Tailnet, ScopeManager, rMgr, `dev serve pair --scope manager"`},
		{Loopback, ScopeManager, rMgr, `dev serve pair --scope manager"`},
		{Loopback, ScopeBoard, rDlg, `dev serve pair --scope all"`},
	} {
		rec = httptest.NewRecorder()
		kindAuth := &Auth{Dir: dir, BindKind: c.kind, Now: func() time.Time { return now }}
		kindAuth.SessionWithScope(c.scope, false)(okHandler).ServeHTTP(rec, c.r)
		if body := rec.Body.String(); rec.Code != http.StatusForbidden || !strings.Contains(body, c.hint) {
			t.Errorf("bind kind %v: %s refusal = %d %s, want 403 with %s", c.kind, c.scope, rec.Code, body, c.hint)
		}
	}
}

// The record keeps its process's start, by which a reused pid is told
func TestRecordAddrStarted(t *testing.T) {
	started, ok := desktop.ProcStart(os.Getpid())
	if !ok {
		t.Skip("a process's start is read on macOS only")
	}
	dir, ap := t.TempDir(), netip.MustParseAddrPort("127.0.0.1:2")
	if _, err := RecordAddr(dir, ap, false, ""); err != nil {
		t.Fatal(err)
	}
	var r addrRecord
	if err := readFile(filepath.Join(dir, addrDir), ap.String()+".json", &r); err != nil || r.Started != started.Unix() {
		t.Errorf("started %d %v, want %d", r.Started, err, started.Unix())
	}
	if alive, err := RecordedAlive(dir, ap); !alive || err != nil {
		t.Errorf("own record: alive %v %v", alive, err)
	}
}

func TestPairSecureCookie(t *testing.T) {
	dir, now := t.TempDir(), time.Unix(1700000000, 0)
	auth := &Auth{Dir: dir, BindKind: Loopback, Now: func() time.Time { return now }}
	pair := func(remote, host string, tlsOn bool, proto string) *http.Cookie {
		t.Helper()
		code, err := NewScopedCode(dir, AllScopes, now)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"iPhone"}`))
		r.RemoteAddr = remote
		r.Host = host
		r.Header.Set("Content-Type", "application/json")
		if tlsOn {
			r.TLS = &tls.ConnectionState{}
		}
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		w := httptest.NewRecorder()
		auth.Pair(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("pair (%s %s): %d %s", remote, host, w.Code, w.Body)
		}
		cs := w.Result().Cookies()
		if len(cs) != 1 {
			t.Fatalf("pair cookies = %d, want 1", len(cs))
		}
		return cs[0]
	}

	cHTTP := pair("127.0.0.1:54321", "127.0.0.1:8417", false, "")
	if cHTTP.Secure || cHTTP.Name != "dev_session_8417" || !cHTTP.HttpOnly || cHTTP.SameSite != http.SameSiteStrictMode {
		t.Errorf("plain HTTP cookie = %+v, want Secure=false dev_session_8417", cHTTP)
	}

	cProxy := pair("127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", false, "https")
	if !cProxy.Secure || cProxy.Name != "dev_session" || !cProxy.HttpOnly || cProxy.SameSite != http.SameSiteStrictMode {
		t.Errorf("loopback HTTPS proxy cookie = %+v, want Secure=true dev_session", cProxy)
	}

	cTLS := pair("100.96.196.51:54321", "100.96.196.51:8417", true, "")
	if !cTLS.Secure {
		t.Errorf("direct TLS cookie = %+v, want Secure=true", cTLS)
	}

	cSpoof := pair("100.96.196.51:54321", "100.96.196.51:8417", false, "https")
	if cSpoof.Secure {
		t.Errorf("spoofed non-loopback X-Forwarded-Proto cookie = %+v, want Secure=false", cSpoof)
	}
}

// Sessions paired before every pairing got a pair_id each get their own, the rest unchanged, once.
func TestGivePairIDs(t *testing.T) {
	dir := t.TempDir()
	fixture := `[{"device":"iPhone","token_sha256":"aa","paired":1765380000,"scopes":["board","manager","dialogs"]},` +
		`{"device":"iPad","token_sha256":"bb","paired":1765270000,"scopes":["board","manager"]},` +
		`{"device":"Chrome on Mac","token_sha256":"cc","paired":1765260000,"scopes":["board"],"pair_id":"kept"}]`
	if err := os.WriteFile(filepath.Join(dir, sessionFile), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := GivePairIDs(dir); err != nil || n != 2 {
		t.Fatalf("GivePairIDs = %d, %v, want 2", n, err)
	}
	got, err := readSessions(dir)
	if err != nil {
		t.Fatal(err)
	}
	var old []session
	if err := json.Unmarshal([]byte(fixture), &old); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[2].PairID != "kept" || got[0].PairID == "" || got[1].PairID == "" || got[0].PairID == got[1].PairID || len(got[0].PairID) != 32 {
		t.Fatalf("sessions %+v, want two new distinct pair_ids and the kept one", got)
	}
	for i := range got {
		got[i].PairID = old[i].PairID
	}
	if !reflect.DeepEqual(got, old) {
		t.Errorf("other fields changed: %+v, want %+v", got, old)
	}
	before, _ := os.ReadFile(filepath.Join(dir, sessionFile))
	if n, err := GivePairIDs(dir); err != nil || n != 0 {
		t.Fatalf("second GivePairIDs = %d, %v, want 0", n, err)
	}
	if after, _ := os.ReadFile(filepath.Join(dir, sessionFile)); string(after) != string(before) {
		t.Errorf("second run rewrote sessions:\n%s\nwant\n%s", after, before)
	}
	if n, err := GivePairIDs(t.TempDir()); err != nil || n != 0 {
		t.Errorf("no sessions file: %d, %v", n, err)
	}
}

// A plain code (dev serve pair with no flags) gives the session a pair_id too, as the popup's does.
func TestPairAlwaysPairID(t *testing.T) {
	s := newAuthed(t)
	if w := s.pair(s.code(t), "iPhone"); w.Code != 200 {
		t.Fatalf("pair: %d %s", w.Code, w.Body)
	}
	got, err := readSessions(s.dir)
	if err != nil || len(got) != 1 || got[0].PairID == "" {
		t.Fatalf("sessions %+v, %v, want one with a pair_id", got, err)
	}
}

// A session given a pair_id by GivePairIDs comes out of the manager guard as a device with that ID.
func TestGivePairIDsGuardDevice(t *testing.T) {
	dir := t.TempDir()
	const token = "legacy-token"
	fixture := fmt.Sprintf(`[{"device":"iPhone","token_sha256":%q,"paired":1765380000,"scopes":["board","manager"]}]`, hash(token))
	if err := os.WriteFile(filepath.Join(dir, sessionFile), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := GivePairIDs(dir); err != nil {
		t.Fatal(err)
	}
	stored, err := readSessions(dir)
	if err != nil || len(stored) != 1 || stored[0].PairID == "" {
		t.Fatalf("sessions %+v, %v", stored, err)
	}
	var device *openbot.Device
	guarded := (&Auth{Dir: dir, BindKind: Tailnet, Now: time.Now}).SessionWithScope(ScopeManager, false)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		device = PairedDevice(r)
	}))
	r := httptest.NewRequest(http.MethodPost, "http://h:8417/v1/manager/send", nil)
	r.AddCookie(&http.Cookie{Name: cookieName(r), Value: token})
	guarded.ServeHTTP(httptest.NewRecorder(), r)
	if device == nil || device.ID != stored[0].PairID || device.Label != "iPhone" {
		t.Fatalf("device %+v, want iPhone with pair_id %q", device, stored[0].PairID)
	}
}
