package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/selector"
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
	if _, err := s.Decide(todo.Item{Text: "Re-run CI?", Options: []string{"Re-run (Recommended)", "Look first"}, Type: "local_check"}, todo.DecisionReason{Knew: "ci timed out", Why: "flaky, see " + home + "/ci.log", Basis: "agreed retry", Unless: "second fail"}, now); err != nil {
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"version":"v1"}`))
	}))
	defer srv.Close()
	dir, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	forget, err := serve.RecordAddr(dir, srv.Listener.Addr().(*net.TCPAddr).AddrPort(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	// An older dev's launchd agent and reload still pass it
	if err := newServeCmd().ParseFlags([]string{"--require-auth"}); err != nil {
		t.Error(err)
	}
	// This Mac's board alone: a code for it too, with or without the old --local
	for _, args := range [][]string{{"serve", "pair"}, {"serve", "pair", "--local"}} {
		if err := os.Remove(filepath.Join(dir, "pair.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		out, _, err := execute(t, "", args...)
		loop := regexp.MustCompile(`^open ` + regexp.QuoteMeta(srv.URL) + `/ in a browser on this Mac\nand enter the code \d{4} \d{4} \(valid 5 minutes, once; a browser paired already takes it on /manager\)\nA phone can't reach it: .+\n$`)
		if err != nil || !loop.MatchString(out) {
			t.Errorf("%v on loopback: %q %v", args, out, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "pair.json")); err != nil {
			t.Errorf("%v on loopback wrote no code: %v", args, err)
		}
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
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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

// dev boss's loopback dev serve and a hand-run one for the phone together: pair names both, its code works on either.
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
	if want := "open http://192.168.1.9:8417/ on the phone, or http://127.0.0.1:8417/ in a browser on this Mac\nand enter the code "; err != nil || !strings.HasPrefix(out, want) || strings.Contains(out, "can't reach") {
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

func TestPairMessage(t *testing.T) {
	hint := func() string { return "HINT" }
	for _, tc := range []struct {
		addrs []string
		want  string
	}{
		{[]string{"100.64.0.2:8417", "192.168.1.9:8417"}, "open http://100.64.0.2:8417/ or http://192.168.1.9:8417/ on the phone\nand enter the code 1234 5678 (valid 5 minutes, once; a browser paired already takes it on /manager)\n"},
		{[]string{"100.64.0.2:8417", "127.0.0.1:8417"}, "open http://100.64.0.2:8417/ on the phone, or http://127.0.0.1:8417/ in a browser on this Mac\nand enter the code 1234 5678 (valid 5 minutes, once; a browser paired already takes it on /manager)\n"},
		{[]string{"[::1]:8417"}, "open http://[::1]:8417/ in a browser on this Mac\nand enter the code 1234 5678 (valid 5 minutes, once; a browser paired already takes it on /manager)\nA phone can't reach it: HINT\n"},
	} {
		var live []serve.Running
		for _, a := range tc.addrs {
			live = append(live, serve.Running{Addr: netip.MustParseAddrPort(a)})
		}
		if got := pairMessage(live, "1234 5678", hint); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.addrs, got, tc.want)
		}
	}
}

// Every bind wants a paired session; on loopback another origin's request is refused even with one.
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
		kind serve.Kind
		host string
	}{{serve.LAN, "192.168.1.89:8417"}, {serve.Tailnet, "100.101.102.103:8417"}, {serve.Loopback, "127.0.0.1:8417"}} {
		dir := t.TempDir()
		h := serve.Handler(serveConfig(io.Discard, dir, tc.kind))
		for _, path := range []string{"/v1/answer", "/v1/done", "/v1/start", "/v1/unstart", "/v1/doing", "/v1/reopen", "/v1/overrule"} {
			want := http.StatusUnauthorized
			if path == "/v1/overrule" && tc.kind == serve.LAN {
				want = http.StatusForbidden
			}
			if got := do(h, path, `{}`, tc.host, nil).Code; got != want {
				t.Errorf("%s%s unpaired: %d, want %d", tc.host, path, got, want)
			}
		}
		code, err := serve.NewCode(dir, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		w := do(h, "/v1/pair", `{"code":"`+code+`","device":"phone"}`, tc.host, nil)
		cookies := w.Result().Cookies()
		if w.Code != http.StatusOK || len(cookies) != 1 {
			t.Fatalf("pair on %s: %d %s", tc.host, w.Code, w.Body)
		}
		if got := do(h, "/v1/done", `{}`, tc.host, cookies[0]).Code; got != http.StatusBadRequest {
			t.Errorf("paired tick on %s: %d, want 400 (past the Guard: the body names no item)", tc.host, got)
		}
		if tc.kind != serve.Loopback {
			continue
		}
		for _, header := range [][]string{{"Origin", "https://evil.example"}, {"Origin", "http://127.0.0.1:3000"}, {"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}} {
			if got := do(h, "/v1/done", `{}`, tc.host, cookies[0], header...).Code; got != http.StatusForbidden {
				t.Errorf("paired tick on loopback with %v: %d, want 403", header, got)
			}
		}
	}
}

// The sessions.json of v0.121.0, and one from before scopes, keep their devices paired, on this Mac's board too.
func TestServeKeepsPaired(t *testing.T) {
	dir := t.TempDir()
	sum := func(token string) string { s := sha256.Sum256([]byte(token)); return hex.EncodeToString(s[:]) }
	if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(`[{"device":"iPhone","token_sha256":"`+sum("t-phone")+`","paired":1796000000,"scopes":["board","manager"]},`+
		`{"device":"old","token_sha256":"`+sum("t-old")+`","paired":1790000000}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	for kind, host := range map[serve.Kind]string{serve.Tailnet: "100.64.0.2:8417", serve.Loopback: "127.0.0.1:8417"} {
		h := serve.Handler(serveConfig(io.Discard, dir, kind))
		for token, want := range map[string]int{"t-phone": http.StatusBadRequest, "t-old": http.StatusBadRequest, "other": http.StatusUnauthorized} {
			r := httptest.NewRequest(http.MethodPost, "http://"+host+"/v1/done", strings.NewReader(`{}`))
			r.Header.Set("X-Dev-Page", "1")
			r.AddCookie(&http.Cookie{Name: "dev_session_8417", Value: token})
			w := httptest.NewRecorder()
			if h.ServeHTTP(w, r); w.Code != want {
				t.Errorf("%s with %s: %d %s, want %d", host, token, w.Code, w.Body, want)
			}
		}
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

// awaitHeld waits for a background request to reach its handler: one that failed, or never arrived, fails the test
// instead of blocking it.
func awaitHeld(t *testing.T, held <-chan struct{}, failed <-chan error) {
	t.Helper()
	select {
	case <-held:
	case err := <-failed:
		t.Fatalf("held request: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("held request never reached its handler")
	}
}

// A stop during a reload's shutdown (a request holding it open) wins: no exec, serveReloading returns.
func TestServeReloadStopWins(t *testing.T) {
	fire, held, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	r := startReloadRunLists(t, fire, errors.New("exec called"), func() (json.RawMessage, error) {
		close(held)
		<-release
		return json.RawMessage(`[]`), nil
	})
	<-r.watches
	getErr := make(chan error, 1)
	go func() {
		res, err := http.Get("http://" + r.addr + "/v1/board")
		if err != nil {
			getErr <- err
			return
		}
		_ = res.Body.Close()
	}()
	awaitHeld(t, held, getErr)
	close(fire)
	time.Sleep(100 * time.Millisecond) // the shutdown waits on the held request
	r.stop()
	unlock()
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
	done, failed := make(chan int, 1), make(chan error, 1)
	go func() {
		res, err := http.Get("http://" + r.addr + "/v1/board")
		if err != nil {
			failed <- err
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	awaitHeld(t, held, failed)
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
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("held request: %d, want 200", code)
		}
	case err := <-failed:
		t.Errorf("held request: %v", err)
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
	done, failed := make(chan int, 1), make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://"+r.addr+"/v1/done", strings.NewReader(`{"boss":"b","id":1,"text":"x"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dev-Page", "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			failed <- err
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	awaitHeld(t, held, failed)
	heldWithoutShutdown(t, r, fire, "a phone action is still running")
	close(release)
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Errorf("action: %d, want 200", code)
		}
	case err := <-failed:
		t.Errorf("action: %v", err)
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

	newServer := func(kind serve.Kind) (*serve.Auth, *httptest.Server) {
		cfg := serveConfig(io.Discard, dir, kind)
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
		cfg.ManagerLimits = func() ([]selector.PoolLimits, error) { return (&selector.QuotaSnapshot{}).Limits(0, now), nil }
		cfg.ManagerSend = func(clientMsgID, text string, _ []serve.ManagerImage, _ *openbot.Device) (serve.ManagerSendResult, error) {
			return serve.ManagerSendResult{ClientMsgID: clientMsgID, State: inbox.UserSendUncertain, Via: todo.ViaPage}, nil
		}
		cfg.ManagerStopHandoff = func(id string, _ *openbot.Device) (serve.ManagerStopResult, error) {
			return serve.ManagerStopResult{OK: true, ID: id, Message: "stopped"}, nil
		}
		cfg.ManagerRateHandoff = func(id, verdict, _ string, _ *openbot.Device) (serve.ManagerRateResult, error) {
			return serve.ManagerRateResult{OK: true, ID: id, Rating: &serve.ManagerHandoffRating{Verdict: verdict, Actor: "user", Via: "page", At: now.Unix()}}, nil
		}
		cfg.ManagerSetPolicy = func(requireCards bool, _ *openbot.Device) (serve.ManagerHandOnPolicy, error) {
			return serve.ManagerHandOnPolicy{RequireCards: requireCards}, nil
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

	// Loopback wants a session with the route's scope, and strips hand_on when it lacks the manager's.
	authLoop, srvLoop := newServer(serve.Loopback)
	defer srvLoop.Close()
	if code := getWith(t, srvLoop, "/v1/board", "", nil); code != http.StatusUnauthorized {
		t.Errorf("loopback /v1/board without auth = %d, want 401", code)
	}
	if code := getWith(t, srvLoop, "/v1/manager/state", "", nil); code != http.StatusUnauthorized {
		t.Errorf("loopback /v1/manager/state without auth = %d, want 401", code)
	}
	boardCookie, boardTok := pairWithScopes(t, srvLoop, "dev-board", []string{serve.ScopeBoard})
	mgrCookie, mgrTok := pairWithScopes(t, srvLoop, "dev-mgr", []string{serve.ScopeBoard, serve.ScopeManager})
	for _, tt := range []struct {
		tok  string
		want int
	}{{"", http.StatusUnauthorized}, {boardTok, http.StatusForbidden}, {mgrTok, http.StatusOK}} {
		if code := getWith(t, srvLoop, "/v1/manager/limits", tt.tok, nil); code != tt.want {
			t.Errorf("loopback /v1/manager/limits with token %q = %d, want %d", tt.tok, code, tt.want)
		}
	}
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

	// POST /v1/manager/handoffs/rate requires a paired browser cookie with manager scope + X-Dev-Page + valid JSON body;
	// programmatic Authorization: Bearer requests are refused with 403, and GET returns 405.
	postRate := func(tok string, cookie *http.Cookie, body string, withPage bool) int {
		req, _ := http.NewRequest(http.MethodPost, srvLoop.URL+"/v1/manager/handoffs/rate", strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if withPage {
			req.Header.Set("X-Dev-Page", "1")
		}
		resp, err := srvLoop.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := getWith(t, srvLoop, "/v1/manager/handoffs/rate", mgrTok, nil); code != http.StatusMethodNotAllowed {
		t.Errorf("GET /v1/manager/handoffs/rate = %d, want 405", code)
	}
	if code := postRate("", nil, `{"id":"H1","verdict":"agree"}`, true); code != http.StatusUnauthorized {
		t.Errorf("unauthenticated /v1/manager/handoffs/rate = %d, want 401", code)
	}
	if code := postRate(mgrTok, nil, `{"id":"H1","verdict":"agree"}`, true); code != http.StatusForbidden {
		t.Errorf("bearer-only /v1/manager/handoffs/rate = %d, want 403", code)
	}
	if code := postRate(mgrTok, mgrCookie, `{"id":"H1","verdict":"agree"}`, true); code != http.StatusForbidden {
		t.Errorf("bearer+cookie /v1/manager/handoffs/rate = %d, want 403", code)
	}
	if code := postRate("", boardCookie, `{"id":"H1","verdict":"agree"}`, true); code != http.StatusForbidden {
		t.Errorf("board-only cookie /v1/manager/handoffs/rate = %d, want 403", code)
	}
	if code := postRate("", mgrCookie, `{"id":"H1","verdict":"agree"}`, false); code != http.StatusForbidden {
		t.Errorf("missing X-Dev-Page /v1/manager/handoffs/rate = %d, want 403", code)
	}
	if code := postRate("", mgrCookie, `{"id":"H1","verdict":"agree"}`, true); code != http.StatusForbidden {
		t.Errorf("manager-scoped cookie without rates right /v1/manager/handoffs/rate = %d, want 403", code)
	}
	mgrDevice := "dev-mgr (" + strings.TrimPrefix(srvLoop.URL, "http://") + ")"
	if err := serve.SetRates(authLoop.Dir, mgrDevice, true); err != nil {
		t.Fatalf("SetRates: %v", err)
	}
	if code := postRate("", mgrCookie, `{"id":"","verdict":"agree"}`, true); code != http.StatusBadRequest {
		t.Errorf("empty id /v1/manager/handoffs/rate = %d, want 400", code)
	}
	if code := postRate("", mgrCookie, `{"id":"H1","verdict":"agree"}`, true); code != http.StatusOK {
		t.Errorf("rates-enabled browser cookie /v1/manager/handoffs/rate = %d, want 200", code)
	}

	// /v1/manager/handoffs/stop and /v1/manager/handoffs/policy require manager scope + X-Dev-Page: 1.
	postMgr := func(path, tok, pageHdr, body string) int {
		req, _ := http.NewRequest(http.MethodPost, srvLoop.URL+path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if pageHdr != "" {
			req.Header.Set("X-Dev-Page", pageHdr)
		}
		resp, err := srvLoop.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, ep := range []struct{ path, body string }{
		{"/v1/manager/handoffs/stop", `{"id":"H1"}`},
		{"/v1/manager/handoffs/policy", `{"require_cards":true}`},
	} {
		if code := postMgr(ep.path, "", "1", ep.body); code != http.StatusUnauthorized {
			t.Errorf("%s unauthenticated = %d, want 401", ep.path, code)
		}
		if code := postMgr(ep.path, boardTok, "1", ep.body); code != http.StatusForbidden {
			t.Errorf("%s board-only = %d, want 403", ep.path, code)
		}
		if code := postMgr(ep.path, mgrTok, "", ep.body); code != http.StatusForbidden {
			t.Errorf("%s missing X-Dev-Page = %d, want 403", ep.path, code)
		}
		if code := postMgr(ep.path, mgrTok, "1", ep.body); code != http.StatusOK {
			t.Errorf("%s manager scope = %d, want 200", ep.path, code)
		}
	}
	// Should-Fix 2: missing or null require_cards must return 400 Bad Request, never default to false!
	for _, badBody := range []string{`{}`, `{"require_cards":null}`} {
		if code := postMgr("/v1/manager/handoffs/policy", mgrTok, "1", badBody); code != http.StatusBadRequest {
			t.Errorf("/v1/manager/handoffs/policy with %s = %d, want 400", badBody, code)
		}
	}

	_, dlgTok := pairWithScopes(t, srvLoop, "dev-dlg", []string{serve.ScopeDialogs})
	if code := getWith(t, srvLoop, "/v1/board", dlgTok, nil); code != http.StatusForbidden {
		t.Errorf("/v1/board with dialogs-only token = %d, want 403", code)
	}
	if code := getWith(t, srvLoop, "/v1/board", mgrTok, nil); code != http.StatusOK {
		t.Errorf("/v1/board with token = %d, want 200", code)
	}

	// LAN bind rejects Manager routes with 403 and caps LAN pairing to board scope only.
	_, srvLAN := newServer(serve.LAN)
	defer srvLAN.Close()
	if code := getWith(t, srvLAN, "/v1/manager/state", allTok, nil); code != http.StatusForbidden {
		t.Errorf("LAN /v1/manager/state = %d, want 403", code)
	}
	if code := getWith(t, srvLAN, "/v1/manager/limits", allTok, nil); code != http.StatusForbidden {
		t.Errorf("LAN /v1/manager/limits = %d, want 403", code)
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

	if err := answerPageWith(c, sidebar.Manager, 1, "Run deploy now?", "Yes", "", nil, nil); err != nil {
		t.Fatalf("answerPageWith #1: %v", err)
	}
	// Hand-on item must refuse generic pageAnswer (expect=nil) and mismatched SHA, and succeed only with exact expect.
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", "", nil, nil); !errors.Is(err, todo.ErrHandOnScope) {
		t.Fatalf("answerPageWith #2 without expect = %v, want ErrHandOnScope", err)
	}
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", "", &todo.HandOnExpect{Revision: 1, BriefSHA256: "wrong"}, nil); !errors.Is(err, todo.ErrHandOnSnapshot) {
		t.Fatalf("answerPageWith #2 wrong sha = %v, want ErrHandOnSnapshot", err)
	}
	// No approval to issue: the answer is refused and the card stays open.
	dir, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	approvals := filepath.Join(dir, "handoffs", config.ServerKey(sock)+".approvals.json")
	if err := errors.Join(os.MkdirAll(filepath.Dir(approvals), 0o700), os.WriteFile(approvals, []byte("{"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", "", &todo.HandOnExpect{Revision: 1, BriefSHA256: inbox.ExactSum(brief)}, nil); err == nil || !strings.Contains(err.Error(), "issuing hand-on approval for #2: ") {
		t.Fatalf("answerPageWith #2 with no approval to issue = %v", err)
	}
	list, err := s.Read(now.Add(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(list.Items, func(item todo.Shown) bool {
		return item.ID == 2 && !item.Done && item.HandOn != nil && item.HandOn.ApprovalID == ""
	}) {
		t.Fatal("card changed after approval issuance failed")
	}
	if err := os.Remove(approvals); err != nil {
		t.Fatal(err)
	}
	if err := answerPageWith(c, sidebar.Manager, 2, "Hand on to boss-dev? Sound.\n\nShip M2b release", "Hand it on", "", &todo.HandOnExpect{Revision: 1, BriefSHA256: inbox.ExactSum(brief)}, nil); err != nil {
		t.Fatalf("answerPageWith #2: %v", err)
	}

	drain := func() (notes []inbox.Note, err error) {
		files, err := filepath.Glob(filepath.Join(dir, "inbox", "pending-*.json"))
		if err != nil || len(files) == 0 {
			return nil, err
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			return nil, err
		}
		return notes, errors.Join(json.Unmarshal(data, &notes), os.Remove(files[0]))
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

	// Dropped or corrected on the page, a card counts as a pick in the manager's dialog does; handed on, when it is sent
	for i, answer := range []string{"Drop it", "only for main"} {
		live = true
		question := "Hand on again? " + answer
		id, err := s.Add(todo.Item{Text: question, Options: []string{"Hand it on", "Drop it"}, HandOn: &todo.HandOnSpec{TargetBoss: "boss-dev", Brief: brief, BriefSHA256: inbox.ExactSum(brief), Revision: 1}}, now.Add(time.Duration(i+2)*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		live = false
		if err := answerPageWith(c, sidebar.Manager, id, question, answer, "", &todo.HandOnExpect{Revision: 1, BriefSHA256: inbox.ExactSum(brief)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	counted, err := store.List()
	if err != nil || len(counted) != 2 || counted[0].Kind != inbox.Corrected || counted[1].Kind != inbox.Dropped {
		t.Errorf("handoffs = %+v (%v), want one corrected, one dropped, newest first", counted, err)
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

	dev := &openbot.Device{ID: "pair-phone", Label: "Phone"}

	// Unsent draft must queue with wait_reason=terminal_draft without calling promptFn or overwriting the draft.
	draftRes, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-draft", "hello", nil, dev)
	if err != nil {
		t.Fatalf("unsent draft err = %v, want queued", err)
	}
	if draftRes.State != inbox.UserSendQueued || draftRes.QueueID == "" || draftRes.QueuePosition != 1 || draftRes.WaitReason != "terminal_draft" {
		t.Fatalf("unsent draft res = %+v, want queued terminal_draft pos 1", draftRes)
	}
	if calls != 0 {
		t.Fatalf("promptFn called %d times on unsent draft", calls)
	}
	// Cancel queued draft item so fast path can run next.
	if _, err := pageManagerQueueRemoveWith(c, nil, draftRes.QueueID); err != nil {
		t.Fatalf("remove queued draft item: %v", err)
	}

	// Blank input box dispatches and records idempotent result with authenticated device provenance.
	capture = rule + "❯\u00a0\n" + rule
	res, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-1", "check status", nil, dev)
	if err != nil {
		t.Fatalf("blank input send: %v", err)
	}
	if res.State != inbox.UserSendQueued || res.Via != todo.ViaPage || calls != 1 {
		t.Fatalf("first send = %+v, calls=%d", res, calls)
	}

	// Reusing the same clientMsgID must return stored result without re-sending.
	res2, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-1", "check status", nil, dev)
	if err != nil {
		t.Fatalf("duplicate clientMsgID: %v", err)
	}
	if res2 != res || calls != 1 {
		t.Fatalf("idempotent send = %+v, calls=%d", res2, calls)
	}

	// While the manager is cleared a delivered message's retry keeps its result; a new one queues with wait_reason=clearing and can drain later.
	lock, err := bossclear.Lock(sidebar.Manager)
	if err != nil {
		t.Fatal(err)
	}
	if err := bossclear.Begin(bossclear.Boss{Pane: bossclear.Pane{Session: sidebar.Manager}}, 0, clk.Now()); err != nil {
		t.Fatal(err)
	}
	if res3, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-1", "check status", nil, dev); err != nil || res3 != res {
		t.Errorf("retry while cleared = %+v, %v", res3, err)
	}
	clearQueued, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-3", "hello", nil, dev)
	if err != nil || clearQueued.State != inbox.UserSendQueued || clearQueued.WaitReason != "clearing" || calls != 1 {
		t.Errorf("new message while cleared = %+v, %v, calls=%d, want queued clearing", clearQueued, err, calls)
	}
	_ = lock.Close()
	// After clear ends, drainer delivers the queued item.
	drainer := &managerDrainer{c: c, clk: clk, resolveFn: resolve, promptFn: prompt, pickupGrace: time.Second}
	if drained, derr := drainer.DrainOnce(context.Background(), nil); derr != nil || !drained || calls != 2 {
		t.Errorf("drain after clear = drained=%v err=%v calls=%d, want true nil 2", drained, derr, calls)
	}

	// Stop safety (m1910): ordinary sentences with "stop"/"anuluj"/"cofnij" are sent as normal chat messages and NEVER stop an active handoff;
	// explicit "/stop" or "/stop H1" stops it directly without calling promptFn!
	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	h, err := store.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", Line: "run tests", Go: "run tests", Source: inbox.SourcePage, At: clk.Now().Unix()})
	if err != nil {
		t.Fatal(err)
	}
	h2, err := store.AddRecord(inbox.Handoff{Kind: inbox.TypedGo, Boss: "boss-dev", Line: "second task", Go: "second", Source: inbox.SourcePage, At: clk.Now().Add(time.Second).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	for i, msg := range []string{"stop", "anuluj", "cofnij", "Don't stop the build", "Nie anuluj zadania"} {
		beforeCalls := calls
		if _, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-safe-"+string(rune('a'+i)), msg, nil, dev); err != nil {
			t.Fatalf("ordinary sentence %q failed: %v", msg, err)
		}
		if calls != beforeCalls+1 {
			t.Fatalf("ordinary sentence %q did not dispatch to manager pane", msg)
		}
	}
	hs, _ := store.RecentNoCard(5)
	if len(hs) != 2 || hs[0].FalseStart || hs[1].FalseStart {
		t.Fatalf("ordinary sentences stopped handoff: %+v", hs)
	}
	// Blocker 4 + Fix #5: bare "/stop" retried with the SAME client_msg_id must stop ONLY h2 (latest) and NEVER touch h1;
	// because h2 has no recorded tmux session, live cancellation is unverified so State reports "stop_unverified" + CancelState="unverified".
	beforeCalls := calls
	stopRes, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-stop-bare", "/stop", nil, dev)
	if err != nil || stopRes.State != "stop_unverified" || stopRes.CancelState != inbox.CancelUnverified || calls != beforeCalls {
		t.Fatalf("bare /stop via /manager send = %+v, %v, calls=%d (before %d)", stopRes, err, calls, beforeCalls)
	}
	stopRetry, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-stop-bare", "/stop", nil, dev)
	if err != nil || stopRetry.State != "stop_unverified" || stopRetry.CancelState != inbox.CancelUnverified || calls != beforeCalls {
		t.Fatalf("retried bare /stop via /manager send = %+v, %v", stopRetry, err)
	}
	hs, _ = store.RecentNoCard(5)
	if len(hs) != 2 || hs[0].ID != h2.ID || !hs[0].FalseStart || hs[1].ID != h.ID || hs[1].FalseStart {
		t.Fatalf("retried bare /stop must stop only %s and leave %s active: %+v", h2.ID, h.ID, hs)
	}
	stopRes1, err := pageManagerSendWith(c, clk, resolve, prompt, "msg-stop-1", "/stop "+h.ID, nil, dev)
	if err != nil || stopRes1.State != "stop_unverified" || stopRes1.CancelState != inbox.CancelUnverified || calls != beforeCalls {
		t.Fatalf("/stop %s via /manager send = %+v, %v", h.ID, stopRes1, err)
	}
	hs, _ = store.RecentNoCard(5)
	if len(hs) != 2 || !hs[0].FalseStart || !hs[1].FalseStart {
		t.Fatalf("explicit /stop %s did not mark false_start: %+v", h.ID, hs)
	}

	// Offline manager queues with wait_reason=offline without calling promptFn.
	offline := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{}, errors.New("not running")
	}
	offRes, err := pageManagerSendWith(c, clk, offline, prompt, "msg-2", "hello", nil, dev)
	if err != nil || offRes.State != inbox.UserSendQueued || offRes.WaitReason != "offline" || offRes.QueueID == "" {
		t.Fatalf("offline send = %+v, %v; want queued offline", offRes, err)
	}
}

func TestManagerStateActiveModel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()

	agyTranscript := filepath.Join(dir, "agy.jsonl")
	if err := os.WriteFile(agyTranscript, []byte(
		`{"source":"MODEL","type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","content":"ready"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeTranscript := filepath.Join(dir, "claude.jsonl")
	if err := os.WriteFile(claudeTranscript, []byte(
		`{"type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[]}}`+"\n"+
			`{"type":"assistant","message":{"role":"assistant","model":"<synthetic>","content":[]}}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	rule := strings.Repeat("─", 40)
	runCase := func(bossAgent, cmdName, launchModel, transcript, capture string) serve.ManagerState {
		t.Helper()
		vals := map[string]string{
			"#{pane_id}":              "%1",
			"#{window_index}":         "1",
			"#{session_name}":         sidebar.Manager,
			"#{session_id}":           "$1",
			"#{session_created}":      "100",
			"#{pane_current_command}": cmdName,
			"#{@agent_state}":         "idle",
			"#{@agent_cmd}":           cmdName,
			"#{@agent_session}":       "sess-1",
			"#{@agent_transcript}":    transcript,
			"#{@dev_boss_agent}":      bossAgent,
			"#{@dev_boss_pane}":       "coordinator",
			"#{@dev_herd}":            "1",
			"#{@dev_model}":           launchModel,
		}
		expand := func(fmtStr string) string {
			fields := strings.Split(strings.TrimSuffix(fmtStr, tmux.Sep), tmux.Sep)
			out := make([]string, len(fields))
			for i, f := range fields {
				out[i] = vals[f]
			}
			res := strings.Join(out, tmux.Sep)
			if strings.HasSuffix(fmtStr, tmux.Sep) {
				res += tmux.Sep
			}
			return res + "\n"
		}
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "list-panes", "list-sessions", "display-message":
				return expand(args[len(args)-1]), nil
			case "capture-pane":
				return capture, nil
			}
			return "", nil
		})
		stateFn := managerStateFn(c,
			func() (json.RawMessage, error) { return json.RawMessage("[]"), nil },
			func() ([]serve.LiveDialog, error) { return nil, nil },
		)
		st, err := stateFn()
		if err != nil {
			t.Fatalf("managerStateFn: %v", err)
		}
		return st
	}

	// 1. Default agy launch without --model (@dev_model unset): live footer supplies active model.
	st := runCase(agent.Agy, agent.Agy, "", "", rule+"\n> \n"+rule+"\n? for shortcuts   auto · Gemini 3.8 Flash · low\n")
	if !st.Running || st.Agent != agent.Agy || st.Model != "Gemini 3.8 Flash · low" {
		t.Errorf("default agy launch = %+v, want running agy with Gemini 3.8 Flash · low", st)
	}

	// 2. Explicit --model at launch, then in-session model switch: live footer overrides stale @dev_model.
	st = runCase(agent.Agy, agent.Agy, "gemini-3.8-flash-high", "", rule+"\n> \n"+rule+"\n? for shortcuts   auto · Gemini 4 Neon · high\n")
	if st.Model != "Gemini 4 Neon · high" {
		t.Errorf("agy in-session switch = %q, want Gemini 4 Neon · high", st.Model)
	}

	// 3. agy without visible footer falls back to transcript model over stale @dev_model.
	st = runCase(agent.Agy, agent.Agy, "gemini-3.8-flash-high", agyTranscript, "trust screen\n")
	if st.Model != "gemini-4-neon-high" {
		t.Errorf("agy transcript fallback = %q, want gemini-4-neon-high", st.Model)
	}

	// 4. Claude with in-session switch in transcript overrides launch @dev_model.
	st = runCase("", agent.Claude, "opus", claudeTranscript, "")
	if st.Agent != agent.Claude || st.Model != "claude-sonnet-4-6" {
		t.Errorf("claude transcript switch = %+v, want claude with claude-sonnet-4-6", st)
	}

	// 5. Claude before any assistant turn falls back to launch @dev_model.
	st = runCase("", agent.Claude, "opus", "", "")
	if st.Model != "opus" {
		t.Errorf("claude fresh fallback = %q, want opus", st.Model)
	}
}

func TestPageManagerSendImagesCleanupAndConcurrency(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	sock := filepath.Join(t.TempDir(), "tmux.sock")
	const rule = "────────────────────────────────────────\n"
	capture := rule + "❯\u00a0\n" + rule

	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			if len(args) > 4 && strings.Contains(args[4], "#{@agent_session}") {
				return "sess-img\x1f", nil
			}
			return sock, nil
		case "capture-pane":
			return capture, nil
		}
		return "", nil
	})

	resolve := func(*tmux.Client, string) (control.Agent, error) {
		return control.Agent{Pane: "%1", Label: "Claude"}, nil
	}
	var pasted []string
	var pasteMu sync.Mutex
	var promptErr error
	prompt := func(_ *tmux.Client, _ control.Clock, _ string, text string) (bool, error) {
		pasteMu.Lock()
		pasted = append(pasted, text)
		err := promptErr
		pasteMu.Unlock()
		if err != nil {
			return false, err
		}
		return false, nil
	}
	clk := control.RealClock
	dev := &openbot.Device{ID: "pair-phone", Label: "Phone"}
	imgA := serve.ManagerImage{Ext: ".png", SHA256: "aaaa", Data: []byte("\x89PNG-a")}
	imgB := serve.ManagerImage{Ext: ".jpg", SHA256: "bbbb", Data: []byte("\xff\xd8\xff-b")}
	imgC := serve.ManagerImage{Ext: ".gif", SHA256: "cccc", Data: []byte("GIF89a-c")}
	imgD := serve.ManagerImage{Ext: ".webp", SHA256: "dddd", Data: []byte("RIFF-d")}

	// 1. Send 1 picture without text -> single paste of deterministic web-<hash>-1.png path (0600).
	res, err := pageManagerSendWith(c, clk, resolve, prompt, "img-only-1", "", []serve.ManagerImage{imgA}, dev)
	if err != nil || res.State != inbox.UserSendDispatched {
		t.Fatalf("1 pic no text = %+v, %v", res, err)
	}
	if len(pasted) != 1 || !strings.HasSuffix(pasted[0], "-1.png") || strings.Contains(pasted[0], "\n") {
		t.Fatalf("pasted 1 pic = %q", pasted)
	}
	if data, rerr := os.ReadFile(pasted[0]); rerr != nil || string(data) != string(imgA.Data) {
		t.Fatalf("saved image = %q, %v", data, rerr)
	}

	// 2. Retry same client_msg_id with identical image bytes -> no second paste, no duplicate file.
	res2, err := pageManagerSendWith(c, clk, resolve, prompt, "img-only-1", "", []serve.ManagerImage{imgA}, dev)
	if err != nil || res2 != res || len(pasted) != 1 {
		t.Fatalf("idempotent retry = %+v, %v, pasted=%d", res2, err, len(pasted))
	}

	// 3. Reusing client_msg_id with different image bytes -> 409 Conflict, original file preserved untouched!
	var ref serve.Refused
	if _, err := pageManagerSendWith(c, clk, resolve, prompt, "img-only-1", "", []serve.ManagerImage{imgB}, dev); !errors.As(err, &ref) || ref.Code != http.StatusConflict {
		t.Fatalf("conflict image bytes err = %v, want 409", err)
	}
	if data, rerr := os.ReadFile(pasted[0]); rerr != nil || string(data) != string(imgA.Data) {
		t.Fatalf("original file overwritten after conflict: %q, %v", data, rerr)
	}

	// 4. Send 4 pictures with text -> single paste of "<text>\n\n<p1>\n<p2>\n<p3>\n<p4>".
	res4, err := pageManagerSendWith(c, clk, resolve, prompt, "img-four", "Compare all four", []serve.ManagerImage{imgA, imgB, imgC, imgD}, dev)
	if err != nil || res4.State != inbox.UserSendDispatched {
		t.Fatalf("4 pics + text = %+v, %v", res4, err)
	}
	lines := strings.Split(pasted[1], "\n")
	if len(lines) != 6 || lines[0] != "Compare all four" || lines[1] != "" ||
		!strings.HasSuffix(lines[2], "-1.png") || !strings.HasSuffix(lines[3], "-2.jpg") ||
		!strings.HasSuffix(lines[4], "-3.gif") || !strings.HasSuffix(lines[5], "-4.webp") {
		t.Fatalf("4 pics delivered text = %q", pasted[1])
	}

	// 5. Draft in terminal queues with wait_reason=terminal_draft, saves the image on disk,
	// and cancelling immediately deletes the saved file.
	capture = rule + "❯ unsent draft\n" + rule
	draftPaths, _ := inbox.WebPicturePaths("img-draft", []string{".png"})
	draftImgRes, err := pageManagerSendWith(c, clk, resolve, prompt, "img-draft", "hi", []serve.ManagerImage{imgA}, dev)
	if err != nil || draftImgRes.State != inbox.UserSendQueued || draftImgRes.WaitReason != "terminal_draft" || draftImgRes.QueueID == "" {
		t.Fatalf("draft with image = %+v, %v; want queued terminal_draft", draftImgRes, err)
	}
	if _, err := os.Stat(draftPaths[0]); err != nil {
		t.Fatalf("queued draft image missing on disk: %v", err)
	}
	if _, err := pageManagerQueueRemoveWith(c, nil, draftImgRes.QueueID); err != nil {
		t.Fatalf("cancel queued draft image: %v", err)
	}
	if _, err := os.Stat(draftPaths[0]); !os.IsNotExist(err) {
		t.Fatalf("cancelled draft image still on disk: %v", err)
	}
	capture = rule + "❯\u00a0\n" + rule

	// 6. control.NotSent error deletes newly created files immediately and rolls back record.
	notSentPaths, _ := inbox.WebPicturePaths("img-notsent", []string{".png"})
	notSentPrompt := func(_ *tmux.Client, _ control.Clock, _ string, _ string) (bool, error) {
		badTmux := tmux.NewFake(func([]string) (string, error) { return "", errors.New("pane gone") })
		return control.Prompt(badTmux, clk, "%1", "x")
	}
	if _, err := pageManagerSendWith(c, clk, resolve, notSentPrompt, "img-notsent", "", []serve.ManagerImage{imgA}, dev); !errors.As(err, &ref) || ref.Code != http.StatusConflict {
		t.Fatalf("NotSent err = %v, want 409", err)
	}
	if _, err := os.Stat(notSentPaths[0]); !os.IsNotExist(err) {
		t.Fatalf("NotSent left image file on disk: %v", err)
	}

	// 7. Uncertain send (non-NotSent error after paste) returns uncertain AND KEEPS files on disk.
	uncPaths, _ := inbox.WebPicturePaths("img-uncertain", []string{".png"})
	promptErr = errors.New("enter ack timeout")
	uncRes, err := pageManagerSendWith(c, clk, resolve, prompt, "img-uncertain", "check", []serve.ManagerImage{imgA}, dev)
	promptErr = nil
	if err != nil || uncRes.State != inbox.UserSendUncertain {
		t.Fatalf("uncertain send = %+v, %v", uncRes, err)
	}
	if _, err := os.Stat(uncPaths[0]); err != nil {
		t.Fatalf("uncertain send deleted file on disk: %v", err)
	}

	// 8. Two concurrent sends serialize cleanly without losing records or corrupting files.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range []string{"conc-1", "conc-2"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := pageManagerSendWith(c, clk, resolve, prompt, id, "parallel "+id, []serve.ManagerImage{imgA}, dev)
			errs <- err
		}(id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent send failed: %v", err)
		}
	}

	// 9. Periodic screenshot cleanup deletes >7-day files on startup and on ticker ticks (#653).
	shotDir, err := inbox.ScreenshotsDir()
	if err != nil {
		t.Fatal(err)
	}
	oldTerm := filepath.Join(shotDir, "deadbeef01234567-1.png")
	oldWeb := filepath.Join(shotDir, "web-0123456789abcdef0123456789abcdef-1.png")
	freshWeb := filepath.Join(shotDir, "web-fedcba9876543210fedcba9876543210-1.png")
	unrelated := filepath.Join(shotDir, "keep-unrelated.txt")
	for _, f := range []string{oldTerm, oldWeb, freshWeb, unrelated} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	eightDaysAgo := time.Now().Add(-8 * 24 * time.Hour)
	_ = os.Chtimes(oldTerm, eightDaysAgo, eightDaysAgo)
	_ = os.Chtimes(oldWeb, eightDaysAgo, eightDaysAgo)
	_ = os.Chtimes(unrelated, eightDaysAgo, eightDaysAgo)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startScreenshotCleanup(ctx, 10*time.Millisecond, time.Now, nil)
	if _, err := os.Stat(oldTerm); !os.IsNotExist(err) {
		t.Errorf("old terminal screenshot survived startup cleanup: %v", err)
	}
	if _, err := os.Stat(oldWeb); !os.IsNotExist(err) {
		t.Errorf("old web screenshot survived startup cleanup: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated aged file removed by cleanup: %v", err)
	}
	if _, err := os.Stat(freshWeb); err != nil {
		t.Errorf("fresh screenshot removed: %v", err)
	}
	// Age freshWeb and wait for one ticker sweep.
	_ = os.Chtimes(freshWeb, eightDaysAgo, eightDaysAgo)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(freshWeb); os.IsNotExist(err) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(freshWeb); !os.IsNotExist(err) {
		t.Errorf("aged screenshot survived periodic ticker cleanup: %v", err)
	}
}

func TestPageManagerRateHandoffAndState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	t.Setenv("OPENBOT_AGENT_PROCESS", "")
	t.Setenv("DEV_BOT_PROCESS", "")
	sock := "/tmp/tmux-rate-test/default"
	now := time.Unix(1700010000, 0)
	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) >= 3 && args[0] == "display-message" && args[1] == "-p" && args[2] == "#{socket_path}" {
			return sock + "\n", nil
		}
		return "", errors.New("no session")
	})

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	h1, err := store.AddRecord(inbox.Handoff{
		Kind: inbox.TypedGo, Boss: "boss-dev", Line: "check logs", Go: "check",
		Source: inbox.SourcePage, Session: "$1-100", At: now.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pre-v0.126.0 ID-less record written alongside H1.
	hLegacy, err := store.AddRecord(inbox.Handoff{
		Kind: inbox.KindWork, Boss: "boss-dev", Line: "gated", At: now.Add(-time.Minute).Unix(),
	})
	if err != nil || hLegacy.ID != "" {
		t.Fatalf("setup gated: %+v, %v", hLegacy, err)
	}

	// Nil/empty device and agent callers are refused with 403 Refused.
	var ref serve.Refused
	if _, err := pageManagerRateHandoffWith(c, func() time.Time { return now }, h1.ID, inbox.RatingAgree, "", nil); !errors.As(err, &ref) || ref.Code != http.StatusForbidden {
		t.Fatalf("nil device err = %v, want 403 Refused", err)
	}
	if _, err := pageManagerRateHandoffWith(c, func() time.Time { return now }, h1.ID, inbox.RatingAgree, "", &openbot.Device{}); !errors.As(err, &ref) || ref.Code != http.StatusForbidden {
		t.Fatalf("empty device err = %v, want 403 Refused", err)
	}
	dev := &openbot.Device{ID: "dev-1", Label: "Chrome on Mac"}
	for _, env := range []struct{ k, v string }{{"CLAUDECODE", "1"}, {"DEV_AGENT", "codex"}, {"OPENBOT_AGENT_PROCESS", "1"}, {"DEV_BOT_PROCESS", "1"}} {
		t.Setenv(env.k, env.v)
		if _, err := pageManagerRateHandoffWith(c, func() time.Time { return now }, h1.ID, inbox.RatingAgree, "", dev); !errors.As(err, &ref) || ref.Code != http.StatusForbidden {
			t.Fatalf("agent env %s=%s err = %v, want 403 Refused", env.k, env.v, err)
		}
		t.Setenv(env.k, "")
	}

	// Rate H1 positively as the paired user device.
	res, err := pageManagerRateHandoffWith(c, func() time.Time { return now.Add(10 * time.Second) }, h1.ID, inbox.RatingAgree, "", dev)
	if err != nil {
		t.Fatalf("pageManagerRateHandoffWith: %v", err)
	}
	if !res.OK || res.ID != h1.ID || res.Rating == nil || res.Rating.Verdict != inbox.RatingAgree || res.Rating.Actor != "user" || res.Rating.Via != todo.ViaPage {
		t.Fatalf("rate result = %+v", res)
	}
	if !strings.Contains(res.Message, "Zgadzam się") {
		t.Fatalf("agree message = %q, want Zgadzam się", res.Message)
	}
	persisted, err := store.RecentNoCard(5)
	if err != nil || len(persisted) != 1 || persisted[0].Rating == nil || persisted[0].Rating.Device != "Chrome on Mac" {
		t.Fatalf("persisted device = %+v, %v; want Chrome on Mac", persisted, err)
	}

	// Add H2 with full brief, why, go, delivery, and home paths to verify API exposure and homeScrubber.
	home, _ := os.UserHomeDir()
	h2, err := store.AddRecord(inbox.Handoff{
		Kind:     inbox.Command,
		Boss:     "boss-dev",
		Line:     "Fix " + home + "/repo/a.go",
		Brief:    "Fix " + home + "/repo/a.go\n\nCheck " + home + "/repo/b.go",
		Go:       "fix " + home + "/repo/a.go",
		Why:      "user asked about " + home + "/repo",
		Source:   inbox.SourcePage,
		Delivery: "prompt",
		Session:  "$1-100",
		At:       now.Add(15 * time.Second).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rate H2 as disagree with optional why_not.
	resDis, err := pageManagerRateHandoffWith(c, func() time.Time { return now.Add(20 * time.Second) }, h2.ID, inbox.RatingDisagree, "zbyt szeroki zakres", dev)
	if err != nil {
		t.Fatalf("disagree rating failed: %v", err)
	}
	if !resDis.OK || resDis.Rating == nil || resDis.Rating.Verdict != inbox.RatingDisagree || resDis.Rating.WhyNot != "zbyt szeroki zakres" || !strings.Contains(resDis.Message, "Nie zgadzam się") {
		t.Fatalf("disagree result = %+v", resDis)
	}

	// Missing ID -> 404 Refused; bad verdict -> 400 Refused.
	if _, err := pageManagerRateHandoffWith(c, func() time.Time { return now }, "H999", inbox.RatingAgree, "", dev); !errors.As(err, &ref) || ref.Code != http.StatusNotFound {
		t.Fatalf("missing ID err = %v, want 404 Refused", err)
	}
	if _, err := pageManagerRateHandoffWith(c, func() time.Time { return now }, h1.ID, "bogus", "", dev); !errors.As(err, &ref) || ref.Code != http.StatusBadRequest {
		t.Fatalf("bad verdict err = %v, want 400 Refused", err)
	}

	// managerStateFn reflects persisted Rating, full context fields (home-scrubbed), and Stoppable=false (session is not running).
	stateFn := managerStateFn(c, func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }, func() ([]serve.LiveDialog, error) { return nil, nil })
	st, err := stateFn()
	if err != nil {
		t.Fatalf("managerStateFn: %v", err)
	}
	if len(st.RecentHandoffs) != 2 || st.RecentHandoffsTotal != 2 || st.HandoffsHasMore {
		t.Fatalf("RecentHandoffs = %+v (total=%d hasMore=%v), want 2", st.RecentHandoffs, st.RecentHandoffsTotal, st.HandoffsHasMore)
	}
	gotH2, gotH1 := st.RecentHandoffs[0], st.RecentHandoffs[1]
	if gotH2.ID != h2.ID || gotH2.Kind != inbox.Command || gotH2.Delivery != "prompt" {
		t.Fatalf("gotH2 = %+v, want ID=%s kind=command delivery=prompt", gotH2, h2.ID)
	}
	if home != "" {
		for name, val := range map[string]string{"line": gotH2.Line, "brief": gotH2.Brief, "go": gotH2.Go, "why": gotH2.Why} {
			if strings.Contains(val, home) || !strings.Contains(val, "~/repo") {
				t.Errorf("gotH2.%s = %q, want home dir scrubbed to ~/repo", name, val)
			}
		}
	}
	if gotH2.Rating == nil || gotH2.Rating.Verdict != inbox.RatingDisagree || gotH2.Rating.WhyNot != "zbyt szeroki zakres" {
		t.Fatalf("gotH2.Rating = %+v, want disagree with why_not", gotH2.Rating)
	}
	if gotH1.ID != h1.ID || gotH1.Stoppable || gotH1.Brief != "" || gotH1.Rating == nil || gotH1.Rating.Verdict != inbox.RatingAgree {
		t.Fatalf("gotH1 = %+v, want legacy non-stoppable agree without brief", gotH1)
	}
}

func TestManagerStateHandoffsPagination(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CLAUDECODE", "")
	t.Setenv("DEV_AGENT", "")
	t.Setenv("OPENBOT_AGENT_PROCESS", "")
	t.Setenv("DEV_BOT_PROCESS", "")
	sock := "/tmp/tmux-page-handoffs/default"
	now := time.Unix(1700020000, 0)
	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) >= 3 && args[0] == "display-message" && args[1] == "-p" && args[2] == "#{socket_path}" {
			return sock + "\n", nil
		}
		return "", errors.New("no session")
	})

	store, err := inbox.OpenHandoffs(sock)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 105; i++ {
		if _, err := store.AddRecord(inbox.Handoff{
			Kind: inbox.TypedGo, Boss: "boss-dev", Line: fmt.Sprintf("task %d", i), Go: "go",
			Source: inbox.SourcePage, Session: "$1-100", At: now.Add(time.Duration(i) * time.Second).Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.RateNoCard("H1", inbox.RatingAgree, "", "user", todo.ViaPage, "Chrome on Mac", now.Add(200*time.Second)); err != nil {
		t.Fatal(err)
	}

	stateWithLimit := managerStateWithLimitFn(c, func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }, func() ([]serve.LiveDialog, error) { return nil, nil })
	cfg := serve.Config{
		Now:                   func() time.Time { return now },
		ManagerState:          func() (serve.ManagerState, error) { return stateWithLimit(100) },
		ManagerStateWithLimit: stateWithLimit,
		Guard:                 serve.TestGuard,
		ManagerGuard:          serve.TestGuard,
		Pair:                  serve.TestPairRefused(),
	}
	srv := httptest.NewServer(serve.Handler(cfg))
	defer srv.Close()

	fetch := func(query string) serve.ManagerState {
		t.Helper()
		resp, err := srv.Client().Get(srv.URL + "/v1/manager/state" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/manager/state%s = %d", query, resp.StatusCode)
		}
		var st serve.ManagerState
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// Default returns newest 100 with total=105 and has_more=true.
	def := fetch("")
	if len(def.RecentHandoffs) != 100 || def.RecentHandoffsTotal != 105 || !def.HandoffsHasMore {
		t.Fatalf("default state: len=%d total=%d has_more=%v; want 100, 105, true", len(def.RecentHandoffs), def.RecentHandoffsTotal, def.HandoffsHasMore)
	}
	if def.RecentHandoffs[0].ID != "H105" || def.RecentHandoffs[99].ID != "H6" {
		t.Fatalf("default range = %s..%s, want H105..H6", def.RecentHandoffs[0].ID, def.RecentHandoffs[99].ID)
	}

	// ?handoffs_limit=200 returns all 105 including rated H1 and sets has_more=false.
	more := fetch("?handoffs_limit=200")
	if len(more.RecentHandoffs) != 105 || more.RecentHandoffsTotal != 105 || more.HandoffsHasMore {
		t.Fatalf("limit=200 state: len=%d total=%d has_more=%v; want 105, 105, false", len(more.RecentHandoffs), more.RecentHandoffsTotal, more.HandoffsHasMore)
	}
	last := more.RecentHandoffs[104]
	if last.ID != "H1" || last.Rating == nil || last.Rating.Verdict != inbox.RatingAgree {
		t.Fatalf("oldest handoff = %+v, want rated H1", last)
	}

	// ?handoffs_limit=all also returns full history.
	all := fetch("?handoffs_limit=all")
	if len(all.RecentHandoffs) != 105 || all.HandoffsHasMore {
		t.Fatalf("limit=all state: len=%d has_more=%v; want 105, false", len(all.RecentHandoffs), all.HandoffsHasMore)
	}
}

func TestServeManagerStateTransientPaneErrors(t *testing.T) {
	listsJSON := json.RawMessage(`[{"boss":"boss-a","items":[{"id":1,"text":"Pick?","status":"decide"}]}]`)
	listsFn := func() (json.RawMessage, error) { return listsJSON, nil }
	dialogsFn := func() ([]serve.LiveDialog, error) { return []serve.LiveDialog{{Session: "boss-a"}}, nil }

	formatFields := func(fmtStr string, vals map[string]string) string {
		var row []string
		for _, f := range strings.Split(fmtStr, tmux.Sep) {
			row = append(row, vals[f])
		}
		if len(row) > 0 && row[len(row)-1] == "" {
			row = row[:len(row)-1]
		}
		return tmux.FormatRow(row...)
	}

	t.Run("pane_restart_race", func(t *testing.T) {
		var displayCalled atomic.Bool
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "list-sessions":
				return tmux.FormatRow("manager", "1") + tmux.FormatRow("boss-a", "1"), nil
			case "list-panes":
				fmtStr := args[len(args)-1]
				return formatFields(fmtStr, map[string]string{
					"#{session_name}":         "manager",
					"#{session_id}":           "$1",
					"#{pane_id}":              "%1",
					"#{pane_current_command}": "claude",
					"#{@agent_cmd}":           "claude",
					"#{window_index}":         "1",
					"#{@dev_herd}":            "1",
				}) + formatFields(fmtStr, map[string]string{
					"#{session_name}":         "boss-a",
					"#{session_id}":           "$2",
					"#{pane_id}":              "%2",
					"#{pane_current_command}": "claude",
					"#{@agent_cmd}":           "claude",
					"#{window_index}":         "1",
					"#{@dev_herd}":            "1",
					"#{@agent_state}":         "idle",
				}), nil
			case "display-message":
				if slices.Contains(args, "%1") {
					displayCalled.Store(true)
					return "", errors.New("can't find pane: %1")
				}
				return tmux.FormatRow("/tmp/tmux-1/default"), nil
			}
			return "", nil
		})
		st, err := managerStateFn(c, listsFn, dialogsFn)()
		if err != nil {
			t.Fatalf("managerStateFn returned error on pane restart race: %v", err)
		}
		if !displayCalled.Load() {
			t.Fatal("expected readManagerPane to query %1")
		}
		if st.Running || st.State != "offline" {
			t.Fatalf("state = running:%v state:%q, want running:false state:offline", st.Running, st.State)
		}
		if st.OpenQuestions != 1 || st.UrgentDialogs != 1 || st.ActiveBosses != 1 {
			t.Fatalf("collections lost: questions=%d dialogs=%d bosses=%d, want 1, 1, 1", st.OpenQuestions, st.UrgentDialogs, st.ActiveBosses)
		}
	})

	t.Run("codex_starting_before_coordinator", func(t *testing.T) {
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "list-sessions":
				return tmux.FormatRow("manager", "1") + tmux.FormatRow("boss-a", "1"), nil
			case "list-panes":
				fmtStr := args[len(args)-1]
				return formatFields(fmtStr, map[string]string{
					"#{session_name}":         "manager",
					"#{session_id}":           "$1",
					"#{pane_id}":              "%1",
					"#{pane_current_command}": "codex",
					"#{window_index}":         "1",
					"#{@dev_herd}":            "1",
					"#{@dev_boss_agent}":      "codex",
				}) + formatFields(fmtStr, map[string]string{
					"#{session_name}":         "boss-a",
					"#{session_id}":           "$2",
					"#{pane_id}":              "%2",
					"#{pane_current_command}": "claude",
					"#{@agent_cmd}":           "claude",
					"#{window_index}":         "1",
					"#{@dev_herd}":            "1",
					"#{@agent_state}":         "idle",
				}), nil
			case "display-message":
				if slices.Contains(args, "%1") {
					return formatFields(args[len(args)-1], map[string]string{
						"#{@dev_boss_agent}": "codex",
						"#{@dev_boss_pane}":  "",
					}), nil
				}
				return tmux.FormatRow("/tmp/tmux-1/default"), nil
			}
			return "", nil
		})
		// readManagerPane itself still reports the startup error so queue delivery stays gated.
		if _, err := readManagerPane(c, control.Agent{Pane: "%1", Label: "Codex"}); err == nil {
			t.Fatal("readManagerPane succeeded without coordinator role, want error")
		}
		st, err := managerStateFn(c, listsFn, dialogsFn)()
		if err != nil {
			t.Fatalf("managerStateFn returned error during Codex startup: %v", err)
		}
		if !st.Running || st.Agent != agent.Codex || st.State != "starting" {
			t.Fatalf("state = running:%v agent:%q state:%q, want running:true agent:codex state:starting", st.Running, st.Agent, st.State)
		}
		if st.OpenQuestions != 1 || st.UrgentDialogs != 1 || st.ActiveBosses != 1 {
			t.Fatalf("collections lost: questions=%d dialogs=%d bosses=%d, want 1, 1, 1", st.OpenQuestions, st.UrgentDialogs, st.ActiveBosses)
		}
	})
}
