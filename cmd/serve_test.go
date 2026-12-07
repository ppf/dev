package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/selfreload"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// /v1/board on invented lists, read by dev todo --all --json's code, is internal/serve/testdata/board.json: the
// shape the phone page reads. go test ./cmd -run TestBoardGolden -update rewrites it.
func TestBoardGolden(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	transcript := filepath.Join(home, "a-fix.jsonl")
	call := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"Bash","input":{"description":"Test ` + home + `/src/login.go in ` + home + `"}}]}}`
	if err := os.WriteFile(transcript, []byte(call+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmux.FormatRow("boss-b", "1") + tmux.FormatRow("boss-a", "1"), nil
		case "display-message":
			return tmux.FormatRow("/tmp/tmux-1/default", strings.Trim(args[3], "=:"), "1", "$1", "1700000000"), nil
		case "list-panes":
			// boss-a live: every field 0 but its name and id; its worker a-fix working, its transcript under home; a-ask
			// idle on a question as text
			rows := ""
			for _, set := range []map[string]string{{"#{session_name}": "boss-a", "#{session_id}": "$1", "#{pane_id}": "%1", "#{window_index}": "1"},
				{"#{session_name}": "a-fix", "#{session_id}": "$2", "#{pane_id}": "%2", "#{window_index}": "1", "#{@agent_state}": "working",
					"#{@dev_started_by}": "boss-a", "#{@agent_transcript}": transcript, "#{@dev_boss_note}": "finished: tests pass in " + home + "/src"},
				{"#{session_name}": "a-ask", "#{session_id}": "$3", "#{pane_id}": "%3", "#{window_index}": "1", "#{@agent_state}": "idle",
					"#{@dev_started_by}": "boss-a", "#{@dev_boss_note}": "asks: A or B?", "#{@dev_resume_at}": "", "#{@dev_herd}": "", "#{@dev_started_outside}": ""}} {
				var row []string
				for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
					v, ok := set[f]
					if !ok {
						v = "0"
					}
					row = append(row, v)
				}
				rows += tmux.FormatRow(row[:len(row)-1]...)
			}
			return rows, nil
		}
		return "", nil
	})
	now := time.Unix(1700000000, 0)
	s, err := todo.ForPane(c, tmux.SessionTarget("boss-a"))
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []todo.Item{
		{Text: "Merge #148 now or after the release?", Options: []string{"Merge now | CI green (Recommended)", "After the release"}, Context: []string{"Release is Friday", "~/memo.md"}},
		{Text: "Read the plan", Link: "https://example.com/plan", Until: 1700086400, Details: "Sections 2 and 3 only.\n\n- mark open questions in " + home + "/plan.md"},
		{Text: "Send the invoice", On: "alice"},
		{Text: "Fix the login", On: "a-fix"},
		{Text: "Pick the layout", On: "a-ask"},
		{Text: "Parked: the phone's Done", On: todo.Boss},
		{Text: "Start the phone's Done now?", Options: []string{"Start now | a worker on #6 (Recommended)", "Later"}, For: 6},
	} {
		if _, err := s.Add(it, now); err != nil {
			t.Fatal(err)
		}
	}
	// A ticked item past the 5 s it stays in the list: finished
	if _, err := s.Add(todo.Item{Text: "Ship the notes", Context: []string{"notes in " + home + "/notes.md"}, Details: "Send them to the team."}, now); err != nil {
		t.Fatal(err)
	}
	if err := s.WithResult("Sent "+home+"/notes.md to the team channel 12:40").Done([]int{8}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Decided for the user: its why leaves the Mac scrubbed too
	if _, err := s.Decide(todo.Item{Text: "Re-run CI?", Options: []string{"Re-run (Recommended)", "Look first"}}, "flaky, see "+home+"/ci.log", now); err != nil {
		t.Fatal(err)
	}
	b, err := todo.ForPane(c, tmux.SessionTarget("boss-b"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Add(todo.Item{Text: "unread"}, now); err != nil {
		t.Fatal(err)
	}
	bad, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "todo", "*boss-b.json"))
	if err := os.WriteFile(bad[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := serve.Handler(serve.Config{
		Version:     "v0.0.0-golden",
		Now:         func() time.Time { return now },
		Lists:       boardLists(c, io.Discard, func() time.Time { return now }),
		ManagerRuns: func() bool { return running(c, sidebar.Manager) },
		Guard:       func(h http.Handler) http.Handler { return h },
		Pair:        http.NotFoundHandler(),
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/board", nil))
	if w.Code != 200 {
		t.Fatalf("board %d: %s", w.Code, w.Body)
	}
	// The unreadable list's error names its file under ~, as a-fix's now does its file, not the home folder
	got := w.Body.String()
	golden := filepath.Join("..", "internal", "serve", "testdata", "board.json")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("board differs from %s (-update rewrites it):\n%s", golden, got)
	}
}

// dev serve pair is refused in Claude Code and outside a terminal, else prints the URL and a code; unpair with none paired.
func TestServePair(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	t.Setenv("CLAUDECODE", "1")
	hasTerminal = func() bool { return true }
	if _, _, err := execute(t, "", "serve", "pair"); err == nil || !strings.Contains(err.Error(), "agent's session") {
		t.Errorf("in Claude Code: %v, want refused", err)
	}
	t.Setenv("CLAUDECODE", "")
	// Any agent dev started, Codex's included
	t.Setenv("DEV_AGENT", "codex")
	if _, _, err := execute(t, "", "serve", "pair"); err == nil || !strings.Contains(err.Error(), "agent's session") {
		t.Errorf("in a Codex pane: %v, want refused", err)
	}
	t.Setenv("DEV_AGENT", "")
	hasTerminal = func() bool { return false }
	if _, _, err := execute(t, "", "serve", "pair"); err == nil || !strings.Contains(err.Error(), "outside a terminal") {
		t.Errorf("no terminal: %v, want refused", err)
	}
	hasTerminal = func() bool { return true }
	if _, _, err := execute(t, "", "serve", "pair"); err == nil || !strings.Contains(err.Error(), "dev serve is not running") {
		t.Errorf("no server: %v, want not running", err)
	}
	var tick atomic.Int32 // what the serve answers an empty tick: 400 past a loopback Guard
	tick.Store(http.StatusBadRequest)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/done" {
			w.WriteHeader(int(tick.Load()))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"version":"v1"}`))
	}))
	defer srv.Close()
	ln := srv.Listener
	dir, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	forget, err := serve.RecordAddr(dir, ln.Addr().(*net.TCPAddr).AddrPort(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := execute(t, "", "serve", "pair")
	loop := regexp.MustCompile(`^dev serve listens on 127\.0\.0\.1 only: no pairing needed, open http://127\.0\.0\.1:\d+/ in a browser on this Mac\.\nA phone can't reach it: .+\n$`)
	if err != nil || !loop.MatchString(out) || strings.Contains(out, "code") {
		t.Errorf("pair on loopback: %q %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pair.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pair on loopback wrote a code: %v", err)
	}
	for code, want := range map[int32]string{http.StatusUnauthorized: "older dev", http.StatusInternalServerError: "answered 500"} {
		tick.Store(code)
		if out, _, err := execute(t, "", "serve", "pair"); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("pair on a loopback serve answering %d: %q %v, want %q", code, out, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "pair.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pair on a refusing loopback serve wrote a code: %v", err)
	}
	if err := forget(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "", "serve", "pair"); err == nil || !strings.Contains(err.Error(), "dev serve is not running") {
		t.Errorf("forgotten: %v, want not running", err)
	}
	if out, _, err := execute(t, "", "serve", "unpair"); err != nil || out != "no paired devices\n" {
		t.Errorf("unpair: %q %v", out, err)
	}
	if _, _, err := execute(t, "", "serve", "unpair", "phone"); err == nil || !strings.Contains(err.Error(), `no paired device named "phone"`) {
		t.Errorf("unpair phone: %v", err)
	}
}

// #146: two dev serves on one state folder: pair names the one still running after either stops.
func TestServePairTwo(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	orig := hasTerminal
	t.Cleanup(func() { hasTerminal = orig })
	t.Setenv("CLAUDECODE", "")
	hasTerminal = func() bool { return true }
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/done" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"version":"v1"}`))
	})
	dir, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	start := func() (*httptest.Server, func() error) {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		forget, err := serve.RecordAddr(dir, srv.Listener.Addr().(*net.TCPAddr).AddrPort(), false, "")
		if err != nil {
			t.Fatal(err)
		}
		return srv, forget
	}
	pairs := func(srv *httptest.Server) {
		t.Helper()
		if out, _, err := execute(t, "", "serve", "pair"); err != nil || !strings.Contains(out, " "+srv.URL+"/ in a browser") {
			t.Errorf("pair: %q %v, want %s", out, err, srv.URL)
		}
	}
	for _, newerStops := range []bool{true, false} {
		older, forgetOlder := start()
		newer, forgetNewer := start()
		stop, forget, left := older, forgetOlder, newer
		if newerStops {
			stop, forget, left = newer, forgetNewer, older
		}
		stop.Close()
		if err := forget(); err != nil {
			t.Fatal(err)
		}
		pairs(left)
		left.Close()
	}
}

// #146's case: dev boss's loopback dev serve and a hand-run one for the phone: pair writes a code and names the phone's.
func TestServePairPhone(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origTerm, origServed := hasTerminal, pairServed
	t.Cleanup(func() { hasTerminal, pairServed = origTerm, origServed })
	t.Setenv("CLAUDECODE", "")
	hasTerminal = func() bool { return true }
	pairServed = func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
		return []serve.Running{{Addr: netip.MustParseAddrPort("192.168.1.9:8417"), Version: "v1"},
			{Addr: netip.MustParseAddrPort("127.0.0.1:8417"), Version: "v1"}}, nil
	}
	out, _, err := execute(t, "", "serve", "pair")
	if want := "open http://192.168.1.9:8417/ on the phone and enter the code "; err != nil || !strings.HasPrefix(out, want) {
		t.Fatalf("got %q %v, want %q…", out, err, want)
	}
	dir, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pair.json")); err != nil {
		t.Errorf("no code written: %v", err)
	}
}

// Loopback only: a dev serve from an older dev that still wants pairing doesn't hide a current one
func TestServePairOlderLoopback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origTerm, origServed := hasTerminal, pairServed
	t.Cleanup(func() { hasTerminal, pairServed = origTerm, origServed })
	t.Setenv("CLAUDECODE", "")
	hasTerminal = func() bool { return true }
	answer := func(code int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		t.Cleanup(srv.Close)
		return srv
	}
	older, current := answer(http.StatusUnauthorized), answer(http.StatusBadRequest)
	run := func(srvs ...*httptest.Server) (string, error) {
		pairServed = func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
			var live []serve.Running
			for _, srv := range srvs {
				live = append(live, serve.Running{Addr: netip.MustParseAddrPort(srv.Listener.Addr().String()), Version: "v1"})
			}
			return live, nil
		}
		out, _, err := execute(t, "", "serve", "pair")
		return out, err
	}
	if out, err := run(older, current); err != nil || !strings.Contains(out, " "+current.URL+"/ in a browser") {
		t.Errorf("older first: %q %v, want the current one", out, err)
	}
	if _, err := run(older); err == nil || !strings.Contains(err.Error(), "older dev") {
		t.Errorf("older alone: %v, want restart it", err)
	}
}

func TestPhoneURLs(t *testing.T) {
	live := []serve.Running{{Addr: netip.MustParseAddrPort("100.64.0.2:8417")}, {Addr: netip.MustParseAddrPort("192.168.1.9:8417")},
		{Addr: netip.MustParseAddrPort("127.0.0.1:8417")}}
	if got := phoneURLs(live); !slices.Equal(got, []string{"http://100.64.0.2:8417/", "http://192.168.1.9:8417/"}) {
		t.Errorf("got %q", got)
	}
	if got := phoneURLs(live[2:]); got != nil {
		t.Errorf("loopback only: %q", got)
	}
}

// loopbackMessage names the URL for this Mac's browser, IPv6 too.
func TestLoopbackMessage(t *testing.T) {
	for _, tc := range []struct{ addr, want string }{
		{"127.0.0.1:8417", "dev serve listens on 127.0.0.1 only: no pairing needed, open http://127.0.0.1:8417/ in a browser on this Mac.\nA phone can't reach it: HINT\n"},
		{"[::1]:8417", "dev serve listens on ::1 only: no pairing needed, open http://[::1]:8417/ in a browser on this Mac.\nA phone can't reach it: HINT\n"},
	} {
		if got := loopbackMessage(netip.MustParseAddrPort(tc.addr), "HINT"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.addr, got, tc.want)
		}
	}
}

// Whether the bound address is loopback picks the Guard: a paired session on a tailnet or LAN bind, as before; none
// on loopback, where another origin's request is refused instead.
func TestServeConfigGuard(t *testing.T) {
	do := func(h http.Handler, path, body, host string, cookie *http.Cookie, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://"+host+path, strings.NewReader(body))
		r.Header.Set("X-Dev-Page", "1")
		for i := 0; i < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct {
		loopback bool
		host     string
		header   []string
		want     int
	}{
		{false, "192.168.1.89:8417", nil, http.StatusUnauthorized},
		{false, "100.101.102.103:8417", nil, http.StatusUnauthorized},
		{true, "127.0.0.1:8417", nil, http.StatusBadRequest}, // past the Guard: the body names no item
		{true, "127.0.0.1:8417", []string{"Origin", "https://evil.example"}, http.StatusForbidden},
		{true, "127.0.0.1:8417", []string{"Sec-Fetch-Site", "cross-site"}, http.StatusForbidden},
	} {
		h := serve.Handler(serveConfig(io.Discard, t.TempDir(), tc.loopback))
		if got := do(h, "/v1/done", `{}`, tc.host, nil, tc.header...).Code; got != tc.want {
			t.Errorf("loopback %v %s %v: %d, want %d", tc.loopback, tc.host, tc.header, got, tc.want)
		}
	}
	// On a LAN bind a code from dev serve pair pairs, and its cookie passes the Guard
	dir := t.TempDir()
	h := serve.Handler(serveConfig(io.Discard, dir, false))
	code, err := serve.NewCode(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := do(h, "/v1/pair", `{"code":"`+code+`","device":"phone"}`, "192.168.1.89:8417", nil)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("pair on LAN: %d %s", w.Code, w.Body)
	}
	if got := do(h, "/v1/done", `{}`, "192.168.1.89:8417", cookies[0]).Code; got != http.StatusBadRequest {
		t.Errorf("paired tick on LAN: %d, want 400 (past the Guard)", got)
	}
}

// Stopping dev serve with a page's event stream open ends the stream and returns at once, not after Shutdown's timeout.
func TestListenAndServeClosesStreams(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := serve.Config{Now: time.Now, Guard: func(h http.Handler) http.Handler { return h }, Pair: http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	errc := make(chan error, 1)
	go func() { _, _, err := listenAndServe(ctx, func() {}, ln, cfg, new(atomic.Int64), nil, nil); errc <- err }()
	res, err := http.Get("http://" + ln.Addr().String() + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); err != nil || line != "event: board\n" {
		t.Fatalf("first line %q %v", line, err)
	}
	start := time.Now()
	stop()
	select {
	case err := <-errc:
		if err != nil || time.Since(start) > 2*time.Second {
			t.Errorf("listenAndServe: %v after %s, want nil at once", err, time.Since(start))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listenAndServe still running")
	}
}

// reloadRun is serveReloading on a loopback port with its watch and exec stubbed: the first watch gives a Ready
// once fire is closed; exec answers with execErr after checking what it is handed.
type reloadRun struct {
	addr    string
	watches chan struct{} // one per watch started
	execs   chan []string // the args of each exec
	errc    chan error
	stderr  *syncBuffer
	stop    func()
}

func startReloadRun(t *testing.T, fire <-chan struct{}, execErr error) *reloadRun {
	t.Helper()
	return startReloadRunWith(t, fire, execErr, nil, nil)
}

func startReloadRunLists(t *testing.T, fire <-chan struct{}, execErr error, lists func() (json.RawMessage, error)) *reloadRun {
	t.Helper()
	return startReloadRunWith(t, fire, execErr, func(c *serve.Config) { c.Lists = lists }, nil)
}

// startReloadRunWith is startReloadRun with cfg changed by tweak and args (nil: dev serve).
func startReloadRunWith(t *testing.T, fire <-chan struct{}, execErr error, tweak func(*serve.Config), args func() ([]string, error)) *reloadRun {
	t.Helper()
	if args == nil {
		args = func() ([]string, error) { return []string{"dev", "serve"}, nil }
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := serve.Config{Version: "v1.0.0", Now: time.Now, Guard: func(h http.Handler) http.Handler { return h }, Pair: http.NotFoundHandler(),
		Lists: func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }}
	if tweak != nil {
		tweak(&cfg)
	}
	r := &reloadRun{addr: ln.Addr().String(), watches: make(chan struct{}, 10), execs: make(chan []string, 10),
		errc: make(chan error, 1), stderr: &syncBuffer{}}
	watch, exec := watchReload, execReload
	t.Cleanup(func() { watchReload, execReload = watch, exec })
	watchReload = func(ctx context.Context, _ selfreload.Options) <-chan selfreload.Ready {
		r.watches <- struct{}{}
		ch := make(chan selfreload.Ready, 1)
		gives := fire
		fire = nil // only the first watch gives one
		go func() {
			defer close(ch)
			select {
			case <-gives:
				ch <- selfreload.Ready{Version: "v2.0.0"}
			case <-ctx.Done():
			}
		}()
		return ch
	}
	execReload = func(rd selfreload.Ready, args []string, _ ...string) error {
		if rd.Version != "v2.0.0" {
			t.Errorf("exec into %q", rd.Version)
		}
		if got := os.Getenv(envServeReexec); got != fmt.Sprintf("%d 0", os.Getpid()) {
			t.Errorf("%s=%q at exec, want this pid", envServeReexec, got)
		}
		// The socket stays bound, so a connection waits unanswered
		if _, err := (&http.Client{Timeout: 200 * time.Millisecond}).Get("http://" + r.addr + "/v1/health"); err == nil {
			t.Error("still serving at exec")
		}
		r.execs <- args
		return execErr
	}
	ctx, stop := context.WithCancel(context.Background())
	r.stop = stop
	t.Cleanup(stop)
	o := selfreload.Options{Own: "v1.0.0"}
	go func() {
		r.errc <- serveReloading(ctx, ln, cfg, o, args, r.stderr, r.stderr)
	}()
	return r
}

// health is /v1/health's version, retried for a second while the listener comes back.
func (r *reloadRun) health(t *testing.T) string {
	t.Helper()
	var err error
	for range 20 {
		var res *http.Response
		if res, err = http.Get("http://" + r.addr + "/v1/health"); err == nil {
			var h struct{ Version string }
			derr := json.NewDecoder(res.Body).Decode(&h)
			_ = res.Body.Close()
			if derr != nil {
				t.Fatalf("health: %v", derr)
			}
			return h.Version
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("health: %v", err)
	return ""
}

func (r *reloadRun) end(t *testing.T) {
	t.Helper()
	r.stop()
	select {
	case err := <-r.errc:
		if err != nil {
			t.Errorf("serveReloading: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serveReloading still running")
	}
	if v := os.Getenv(envServeReexec); v != "" {
		t.Errorf("%s=%q left set", envServeReexec, v)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A new release ends the page's event stream and shuts down before the exec; a failed exec serves again on the
// same address on the old version, says so and watches no more.
func TestServeReloadExecFails(t *testing.T) {
	fire := make(chan struct{})
	r := startReloadRun(t, fire, errors.New("exec format error"))
	<-r.watches
	res, err := http.Get("http://" + r.addr + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body := bufio.NewReader(res.Body)
	if line, err := body.ReadString('\n'); err != nil || line != "event: board\n" {
		t.Fatalf("first line %q %v", line, err)
	}
	close(fire)
	if _, err := io.ReadAll(body); err != nil {
		t.Fatalf("stream: %v, want it ended", err)
	}
	if args := <-r.execs; !slices.Equal(args, []string{"dev", "serve"}) {
		t.Errorf("exec args %q", args)
	}
	if v := r.health(t); v != "v1.0.0" {
		t.Errorf("health %q after the failed exec, want v1.0.0", v)
	}
	if !strings.Contains(r.stderr.String(), "❌ reload: exec format error: dev serve stays on v1.0.0") {
		t.Errorf("stderr %q, want the ❌ line", r.stderr.String())
	}
	select {
	case <-r.watches:
		t.Error("watching again after a failed exec")
	case <-time.After(100 * time.Millisecond):
	}
	r.end(t)
}

// Exec refusing (kill switch on, file changed) serves again and watches again.
func TestServeReloadNotNow(t *testing.T) {
	fire := make(chan struct{})
	r := startReloadRun(t, fire, selfreload.ErrNotNow)
	<-r.watches
	close(fire)
	<-r.execs
	if v := r.health(t); v != "v1.0.0" {
		t.Errorf("health %q, want v1.0.0", v)
	}
	select {
	case <-r.watches:
	case <-time.After(5 * time.Second):
		t.Fatal("not watching again after ErrNotNow")
	}
	if strings.Contains(r.stderr.String(), "❌") {
		t.Errorf("stderr %q: ErrNotNow is no failure", r.stderr.String())
	}
	r.end(t)
}

// A stop during a reload's shutdown (a request holding it open) wins: no exec, serveReloading returns.
func TestServeReloadStopWins(t *testing.T) {
	fire, held, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r := startReloadRunLists(t, fire, errors.New("exec called"), func() (json.RawMessage, error) {
		close(held)
		<-release
		return json.RawMessage(`[]`), nil
	})
	<-r.watches
	go func() {
		if res, err := http.Get("http://" + r.addr + "/v1/board"); err == nil {
			_ = res.Body.Close()
		}
	}()
	<-held
	close(fire)
	time.Sleep(100 * time.Millisecond) // the shutdown waits on the held request
	r.stop()
	close(release)
	select {
	case err := <-r.errc:
		if err != nil {
			t.Errorf("serveReloading: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serveReloading still running")
	}
	select {
	case <-r.execs:
		t.Error("exec'd after a stop")
	default:
	}
}

func TestReexecArgs(t *testing.T) {
	base := []string{"dev", "serve"}
	bound := netip.MustParseAddrPort("100.1.2.3:8417")
	for _, tc := range []struct {
		args []string
		addr string
		own  bool
		want []string
		err  bool
	}{
		{base, "", true, []string{"dev", "serve", "--addr", "100.1.2.3:8417"}, false},
		{base, "100.1.2.3:0", true, []string{"dev", "serve", "--addr", "100.1.2.3:8417"}, false},
		{base, "100.1.2.3:8417", true, base, false},
		{base, "", false, base, false},
		{base, "100.1.2.3:8417", false, nil, true},
		{[]string{"dev", "serve", "--"}, "", true, []string{"dev", "serve", "--addr", "100.1.2.3:8417", "--"}, false},
	} {
		got, err := reexecArgs(tc.args, tc.addr, bound, tc.own)
		if !slices.Equal(got, tc.want) || (err != nil) != tc.err {
			t.Errorf("%q --addr %q own %v: %q %v, want %q, error %v", tc.args, tc.addr, tc.own, got, err, tc.want, tc.err)
		}
	}
	if !slices.Equal(base, []string{"dev", "serve"}) {
		t.Errorf("args changed: %q", base)
	}
	if !ownIP(netip.MustParseAddr("127.0.0.2")) || ownIP(netip.MustParseAddr("192.0.2.1")) {
		t.Error("ownIP: any loopback must be this Mac's, 192.0.2.1 (TEST-NET-1) not")
	}
}

// A request still open after the shutdown wait holds the reload: no exec, it serves again, the request finishes,
// and it watches again.
func TestServeReloadHeldByOpenRequest(t *testing.T) {
	wait := shutdownWait
	shutdownWait = 200 * time.Millisecond
	t.Cleanup(func() { shutdownWait = wait })
	fire, held, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	r := startReloadRunLists(t, fire, errors.New("exec called"), func() (json.RawMessage, error) {
		once.Do(func() { close(held); <-release })
		return json.RawMessage(`[]`), nil
	})
	<-r.watches
	done := make(chan int, 1)
	go func() {
		res, err := http.Get("http://" + r.addr + "/v1/board")
		if err != nil {
			done <- 0
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	<-held
	close(fire)
	select {
	case <-r.watches:
	case <-time.After(5 * time.Second):
		t.Fatal("not watching again after the held reload")
	}
	if v := r.health(t); v != "v1.0.0" {
		t.Errorf("health %q, want v1.0.0", v)
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("held request: %d, want 200", code)
	}
	select {
	case <-r.execs:
		t.Error("exec'd with a request open")
	default:
	}
	if !strings.Contains(r.stderr.String(), "held: requests still open") {
		t.Errorf("stderr %q, want the held line", r.stderr.String())
	}
	r.end(t)
}

func TestReexecMarker(t *testing.T) {
	for _, tc := range []struct {
		v        string
		reloaded bool
		caff     int
	}{{"42 77", true, 77}, {"42 0", true, 0}, {"41 77", false, 0}, {"", false, 0}} {
		if r, c := reexecMarker(tc.v, 42); r != tc.reloaded || c != tc.caff {
			t.Errorf("%q: %v %d, want %v %d", tc.v, r, c, tc.reloaded, tc.caff)
		}
	}
}

// heldWithoutShutdown fires the Ready and checks it is held before any shutdown: the page's stream stays open, no
// exec, a held line naming why, and it watches again.
func heldWithoutShutdown(t *testing.T, r *reloadRun, fire chan struct{}, why string) {
	t.Helper()
	res, err := http.Get("http://" + r.addr + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body := bufio.NewReader(res.Body)
	if line, err := body.ReadString('\n'); err != nil || line != "event: board\n" {
		t.Fatalf("first line %q %v", line, err)
	}
	close(fire)
	select {
	case <-r.watches:
	case <-time.After(5 * time.Second):
		t.Fatal("not watching again after the held reload")
	}
	if !strings.Contains(r.stderr.String(), "held: "+why) {
		t.Errorf("stderr %q, want held: %s", r.stderr.String(), why)
	}
	stream := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, body); stream <- err }()
	select {
	case err := <-stream:
		t.Errorf("stream ended (%v): a held reload must not shut down", err)
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case <-r.execs:
		t.Error("exec'd while held")
	default:
	}
}

// A phone action running when the Ready comes holds the reload before any shutdown.
func TestServeReloadHeldByAction(t *testing.T) {
	fire, held, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r := startReloadRunWith(t, fire, errors.New("exec called"), func(c *serve.Config) {
		c.Done = func(string, int, string) error { close(held); <-release; return nil }
	}, nil)
	<-r.watches
	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://"+r.addr+"/v1/done", strings.NewReader(`{"boss":"b","id":1,"text":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dev-Page", "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- 0
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	<-held
	heldWithoutShutdown(t, r, fire, "a phone action is still running")
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("action: %d, want 200", code)
	}
	r.end(t)
}

// An --addr whose ip is gone holds the reload before any shutdown: the new process could not bind it.
func TestServeReloadHeldByGoneAddr(t *testing.T) {
	fire := make(chan struct{})
	r := startReloadRunWith(t, fire, errors.New("exec called"), nil, func() ([]string, error) {
		return nil, errors.New("100.1.2.3 is no longer this Mac's address")
	})
	<-r.watches
	heldWithoutShutdown(t, r, fire, "100.1.2.3 is no longer this Mac's address")
	r.end(t)
}

// awakeAlive: a running child is alive; one that exited is reaped and dead; no pid is dead.
func TestAwakeAlive(t *testing.T) {
	run := exec.Command("sleep", "5")
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = run.Process.Kill(); _ = run.Wait() }()
	if !awakeAlive(run.Process.Pid) {
		t.Error("running child: not alive")
	}
	ended := exec.Command("true")
	if err := ended.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for awakeAlive(ended.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatal("exited child still alive")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if awakeAlive(0) {
		t.Error("pid 0 alive")
	}
}

// A warning repeated within a minute is written once, again after it.
func TestUnrepeated(t *testing.T) {
	var out strings.Builder
	now := time.Unix(0, 0)
	u := &unrepeated{w: &out, now: func() time.Time { return now }}
	for _, step := range []struct {
		after time.Duration
		line  string
	}{{0, "a\n"}, {time.Second, "a\n"}, {time.Second, "b\n"}, {time.Minute, "a\n"}} {
		now = now.Add(step.after)
		if n, err := fmt.Fprint(u, step.line); err != nil || n != len(step.line) {
			t.Fatalf("write %q: %d %v", step.line, n, err)
		}
	}
	if out.String() != "a\nb\na\n" {
		t.Errorf("written %q, want a, b, then a again a minute on", out.String())
	}
}

func TestCloseKept(t *testing.T) {
	dir := t.TempDir()
	alive, err := serve.Alive(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = alive.Close() }()
	kept, err := syscall.Open(filepath.Join(dir, "alive"), syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	other, err := syscall.Open(filepath.Join(dir, "lock"), syscall.O_CREAT|syscall.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(other) }()
	var out bytes.Buffer
	closeKept(kept, alive, &out)
	if err := syscall.Close(kept); !errors.Is(err, syscall.EBADF) {
		t.Errorf("the alive file kept open: %v", err)
	}
	closeKept(other, alive, &out)
	var st syscall.Stat_t
	if err := syscall.Fstat(other, &st); err != nil {
		t.Errorf("another file closed: %v", err)
	}
	if out.Len() > 0 {
		t.Errorf("out %q", out.String())
	}
}

func TestParseServeScopes(t *testing.T) {
	for _, tt := range []struct {
		flag string
		want []string
	}{
		{"", []string{serve.ScopeBoard, serve.ScopeManager}},
		{"manager", []string{serve.ScopeBoard, serve.ScopeManager}},
		{"board", []string{serve.ScopeBoard}},
		{"all", serve.AllScopes},
		{"board,dialogs,board", []string{serve.ScopeBoard, serve.ScopeDialogs}},
	} {
		got, err := parseServeScopes(tt.flag)
		if err != nil {
			t.Fatalf("parseServeScopes(%q): %v", tt.flag, err)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("parseServeScopes(%q) = %v, want %v", tt.flag, got, tt.want)
		}
	}
	for _, bad := range []string{"unknown", "board,nope", ","} {
		if _, err := parseServeScopes(bad); err == nil {
			t.Errorf("parseServeScopes(%q): want error", bad)
		}
	}
}

func TestServeScopedAuthAndLoopback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	now := time.Now()

	newServer := func(kind serve.Kind, requireAuth bool) (*serve.Auth, *httptest.Server) {
		cfg := serveConfigWithKind(io.Discard, dir, kind == serve.Loopback, kind, requireAuth)
		cfg.Lists = func() (json.RawMessage, error) {
			return json.RawMessage(`[{"boss":"manager","items":[{"id":1,"text":"Hand on?","status":"decide","done":false,"needs_you":true,"assignee":{"kind":"you"},"options":["Hand it on","Drop it"],"hand_on":{"target_boss":"boss-dev","brief":"hi","brief_sha256":"abc","revision":1}}]}]`), nil
		}
		cfg.ManagerRuns = func() bool { return true }
		cfg.ManagerState = func() (serve.ManagerState, error) {
			return serve.ManagerState{Running: true, State: "idle", StreamVersion: "v1"}, nil
		}
		cfg.ManagerFeed = func(string, int) (serve.ManagerFeed, error) {
			return serve.ManagerFeed{Messages: []serve.ManagerMessage{}, SessionID: "s1"}, nil
		}
		cfg.ManagerDialogs = func() ([]serve.LiveDialog, error) {
			return []serve.LiveDialog{{Session: "boss-dev", Tool: "Bash", ReadOnly: true, GotoCmd: "dev goto boss-dev"}}, nil
		}
		cfg.ManagerSend = func(clientMsgID, text string) (serve.ManagerSendResult, error) {
			return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: inbox.UserSendUncertain, Via: todo.ViaPage}, nil
		}
		auth := &serve.Auth{Dir: dir, BindKind: kind, Now: func() time.Time { return now }}
		return auth, httptest.NewServer(serve.Handler(cfg))
	}

	pairWithScopes := func(t *testing.T, srv *httptest.Server, device string, scopes []string) (cookie *http.Cookie, token string) {
		t.Helper()
		code, err := serve.NewScopedCode(dir, scopes, now)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Post(srv.URL+"/v1/pair", "application/json", strings.NewReader(`{"code":"`+code+`","device":"`+device+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("pair status = %d", resp.StatusCode)
		}
		for _, c := range resp.Cookies() {
			if c.Value != "" {
				return c, c.Value
			}
		}
		t.Fatal("pair response missing non-empty session cookie")
		return nil, ""
	}

	getWith := func(t *testing.T, srv *httptest.Server, path, token string, cookie *http.Cookie) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Loopback with default requireAuth=false keeps /v1/board open, while /v1/manager/* requires session+scope and
	// strips hand_on when session lacks manager scope.
	_, srvLoop := newServer(serve.Loopback, false)
	defer srvLoop.Close()
	if code := getWith(t, srvLoop, "/v1/board", "", nil); code != http.StatusOK {
		t.Errorf("loopback /v1/board without auth = %d, want 200", code)
	}
	if code := getWith(t, srvLoop, "/v1/manager/state", "", nil); code != http.StatusUnauthorized {
		t.Errorf("loopback /v1/manager/state without auth = %d, want 401", code)
	}
	_, boardTok := pairWithScopes(t, srvLoop, "dev-board", []string{serve.ScopeBoard})
	mgrCookie, mgrTok := pairWithScopes(t, srvLoop, "dev-mgr", []string{serve.ScopeBoard, serve.ScopeManager})
	if code := getWith(t, srvLoop, "/v1/manager/state", boardTok, nil); code != http.StatusForbidden {
		t.Errorf("board-only /v1/manager/state = %d, want 403", code)
	}
	if code := getWith(t, srvLoop, "/v1/manager/state", mgrTok, nil); code != http.StatusOK {
		t.Errorf("loopback /v1/manager/state with Bearer manager scope = %d, want 200", code)
	}
	if code := getWith(t, srvLoop, "/v1/manager/state", "", mgrCookie); code != http.StatusOK {
		t.Errorf("loopback /v1/manager/state with Cookie manager scope = %d, want 200", code)
	}
	if code := getWith(t, srvLoop, "/v1/manager/dialogs", mgrTok, nil); code != http.StatusForbidden {
		t.Errorf("loopback /v1/manager/dialogs without dialogs scope = %d, want 403", code)
	}
	_, allTok := pairWithScopes(t, srvLoop, "dev-all", serve.AllScopes)
	if code := getWith(t, srvLoop, "/v1/manager/dialogs", allTok, nil); code != http.StatusOK {
		t.Errorf("loopback /v1/manager/dialogs with all scopes = %d, want 200", code)
	}

	// Verify /v1/board strips hand_on for non-manager token and includes it for manager token.
	readBoard := func(tok string) string {
		req, _ := http.NewRequest(http.MethodGet, srvLoop.URL+"/v1/board", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := srvLoop.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	boardBody := readBoard(boardTok)
	if strings.Contains(boardBody, `"hand_on"`) || !strings.Contains(boardBody, `"requires_manager": true`) {
		t.Errorf("board-only /v1/board must strip hand_on and set requires_manager: %s", boardBody)
	}
	if !strings.Contains(readBoard(mgrTok), `"hand_on"`) {
		t.Errorf("manager-scoped /v1/board missing hand_on field")
	}

	// Control characters are rejected with 400; uncertain send returns 202 Accepted.
	postSend := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, srvLoop.URL+"/v1/manager/send", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+mgrTok)
		req.Header.Set("X-Dev-Page", "1")
		resp, err := srvLoop.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := postSend(`{"client_msg_id":"c1","text":"bad\u0007bell"}`); code != http.StatusBadRequest {
		t.Errorf("control char /v1/manager/send = %d, want 400", code)
	}
	if code := postSend(`{"client_msg_id":"c2","text":"ok"}`); code != http.StatusAccepted {
		t.Errorf("uncertain /v1/manager/send = %d, want 202", code)
	}

	// requireAuth=true gates /v1/board too, and dialogs-only token cannot read /v1/board.
	_, dlgTok := pairWithScopes(t, srvLoop, "dev-dlg", []string{serve.ScopeDialogs})
	_, srvStrict := newServer(serve.Loopback, true)
	defer srvStrict.Close()
	if code := getWith(t, srvStrict, "/v1/board", "", nil); code != http.StatusUnauthorized {
		t.Errorf("requireAuth /v1/board without auth = %d, want 401", code)
	}
	if code := getWith(t, srvStrict, "/v1/board", dlgTok, nil); code != http.StatusForbidden {
		t.Errorf("requireAuth /v1/board with dialogs-only token = %d, want 403", code)
	}
	if code := getWith(t, srvStrict, "/v1/board", mgrTok, nil); code != http.StatusOK {
		t.Errorf("requireAuth /v1/board with token = %d, want 200", code)
	}

	// LAN bind rejects Manager routes with 403 and caps LAN pairing to board scope only.
	_, srvLAN := newServer(serve.LAN, false)
	defer srvLAN.Close()
	if code := getWith(t, srvLAN, "/v1/manager/state", allTok, nil); code != http.StatusForbidden {
		t.Errorf("LAN /v1/manager/state = %d, want 403", code)
	}
	_, lanPairTok := pairWithScopes(t, srvLAN, "dev-lan", serve.AllScopes)
	if code := getWith(t, srvLoop, "/v1/manager/state", lanPairTok, nil); code != http.StatusForbidden {
		t.Errorf("LAN-paired token granted manager scope on tailnet/loopback = %d, want 403", code)
	}
}

func TestAnswerOfflineManagerQueuesNoteAndApproval(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := filepath.Join(t.TempDir(), "tmux.sock")
	live := true
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			if live {
				return tmux.FormatRow(sidebar.Manager, "1") + tmux.FormatRow("boss-other", "1"), nil
			}
			return tmux.FormatRow("boss-other", "1"), nil
		case "has-session":
			if !live && strings.Contains(args[len(args)-1], sidebar.Manager) {
				return "", errors.New("can't find session")
			}
			return "", nil
		case "display-message":
			fmtStr := args[len(args)-1]
			if strings.Contains(fmtStr, "session_name") {
				target := sidebar.Manager
				for i, a := range args {
					if a == "-t" && i+1 < len(args) {
						target = strings.Trim(args[i+1], "=:")
					}
				}
				sid := "$1"
				if target == "boss-other" {
					sid = "$2"
				}
				return tmux.FormatRow(sock, target, "1", sid, "1700000000"), nil
			}
			return sock, nil
		}
		return "", nil
	})

	now := time.Now()
	s, err := todo.ForPane(c, tmux.SessionTarget(sidebar.Manager))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add(todo.Item{Text: "Run deploy now?", Options: []string{"Yes", "No"}}, now); err != nil {
		t.Fatal(err)
	}
	brief := "Ship M2b release\nRun tests first"
	if _, err := s.Add(todo.Item{
		Text:    "Hand on to boss-dev? Sound.\n\nShip M2b release",
		Options: []string{"Hand it on", "Drop it"},
		HandOn: &todo.HandOnSpec{
			TargetBoss:  "boss-dev",
			Brief:       brief,
			BriefSHA256: inbox.ExactSum(brief),
			Revision:    1,
		},
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Manager closes, making store accessible via ClosedStore.
	live = false

	if err := answerPageWith(c, sidebar.Manager, 1, "Run deploy now?", "Yes", nil); err != nil {
		t.Fatalf("answerPageWith #1: %v", err)
	}
	// Hand-on item must refuse generic pageAnswer (expect=nil) and mismatched SHA, and succeed only with exact expect.
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", nil); !errors.Is(err, todo.ErrHandOnScope) {
		t.Fatalf("answerPageWith #2 without expect = %v, want ErrHandOnScope", err)
	}
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", &todo.HandOnExpect{Revision: 1, BriefSHA256: "wrong"}); !errors.Is(err, todo.ErrHandOnSnapshot) {
		t.Fatalf("answerPageWith #2 wrong sha = %v, want ErrHandOnSnapshot", err)
	}
	// No approval to issue: the ask is open again
	dir, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	approvals := filepath.Join(dir, "handoffs", config.ServerKey(sock)+".approvals.json")
	if err := errors.Join(os.MkdirAll(filepath.Dir(approvals), 0o700), os.WriteFile(approvals, []byte("{"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", &todo.HandOnExpect{Revision: 1, BriefSHA256: inbox.ExactSum(brief)}); err == nil || !strings.Contains(err.Error(), "#2 not answered, it is open again: issuing its hand-on approval: ") {
		t.Fatalf("answerPageWith #2 with no approval to issue = %v", err)
	}
	if err := os.Remove(approvals); err != nil {
		t.Fatal(err)
	}
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", &todo.HandOnExpect{Revision: 1, BriefSHA256: inbox.ExactSum(brief)}); err != nil {
		t.Fatalf("answerPageWith #2: %v", err)
	}

	drain := func() (notes []inbox.Note, err error) {
		err = inbox.DrainPending(sock, sidebar.Manager, func(ns []inbox.Note) error {
			notes = ns
			return nil
		})
		return notes, err
	}
	notes, err := drain()
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 {
		t.Fatalf("drained %d notes, want 2: %+v", len(notes), notes)
	}
	if got, want := notes[0].String(), `you answered #1 "Run deploy now?" on the web page: Yes`; got != want {
		t.Errorf("offline manager answer note = %q, want %q", got, want)
	}
	m := regexp.MustCompile(`\[approval:([a-f0-9]+)`).FindStringSubmatch(notes[1].Text)
	if len(m) != 2 {
		t.Fatalf("hand_on offline note missing approval_id: %q", notes[1].Text)
	}
	notes2, err := drain()
	if err != nil || len(notes2) != 0 {
		t.Fatalf("second drain = %v (%v), want empty", notes2, err)
	}

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	appr, err := store.ClaimApproval(m[1], "boss-dev", brief, now)
	if err != nil {
		t.Fatalf("ClaimApproval after offline answer: %v", err)
	}
	if appr.TargetBoss != "boss-dev" {
		t.Errorf("claimed approval target = %q", appr.TargetBoss)
	}
}

func TestPageManagerSendSafety(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := filepath.Join(t.TempDir(), "tmux.sock")
	const rule = "────────────────────────────────────────\n"
	capture := rule + "❯ typed draft\n" + rule

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			if len(args) > 4 && strings.Contains(args[4], "#{@agent_session}") {
				return "sess-mgr", nil
			}
			return sock, nil
		case "capture-pane":
			return capture, nil
		}
		return "", nil
	})

	calls := 0
	resolve := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{Pane: "%1", Label: "Claude"}, nil
	}
	prompt := func(_ *tmux.Client, _ control.Clock, pane, text string) (bool, error) {
		calls++
		return true, nil
	}
	clk := control.RealClock

	// Unsent draft must return 409 without calling promptFn.
	_, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-draft", "hello")
	var ref serve.Refused
	if !errors.As(err, &ref) || ref.Code != http.StatusConflict {
		t.Fatalf("unsent draft err = %v, want 409 Refused", err)
	}
	if calls != 0 {
		t.Fatalf("promptFn called %d times on unsent draft", calls)
	}

	// Blank input box dispatches and records idempotent result.
	capture = rule + "❯\u00a0\n" + rule
	res, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-1", "check status")
	if err != nil {
		t.Fatalf("blank input send: %v", err)
	}
	if res.State != inbox.UserSendQueued || res.Via != todo.ViaPage || calls != 1 {
		t.Fatalf("first send = %+v, calls=%d", res, calls)
	}

	// Reusing the same clientMsgID must return stored result without re-sending.
	res2, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-1", "check status")
	if err != nil {
		t.Fatalf("duplicate clientMsgID: %v", err)
	}
	if res2 != res || calls != 1 {
		t.Fatalf("idempotent send = %+v, calls=%d", res2, calls)
	}

	// Offline manager returns 404.
	offline := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{}, errors.New("not running")
	}
	_, err = pageManagerSendWith(c, clk, offline, prompt, "msg-2", "hello")
	if !errors.As(err, &ref) || ref.Code != http.StatusNotFound {
		t.Fatalf("offline err = %v, want 404 Refused", err)
	}
}
