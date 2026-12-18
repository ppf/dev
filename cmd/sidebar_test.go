package cmd

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
)

// Loopback and tailnet dev serves each give a board link, a LAN one neither; none running is no error, another failure is.
func TestBoardURLs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	orig := boardsServed
	t.Cleanup(func() { boardsServed = orig })
	fakeTailscale(t, `{}`, nil)
	running := func(addrs ...string) func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
		return func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
			var live []serve.Running
			for _, a := range addrs {
				live = append(live, serve.Running{Addr: netip.MustParseAddrPort(a), Version: "v1"})
			}
			return live, nil
		}
	}
	failing := func(err error) func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
		return func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) { return nil, err }
	}
	for _, c := range []struct {
		name   string
		served func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error)
		want   sidebar.BoardURLs
		err    bool
	}{
		{"both", running("10.0.0.5:8417", "100.96.1.2:8417", "127.0.0.1:8417"),
			sidebar.BoardURLs{Mac: "http://127.0.0.1:8417/manager", Tailnet: "http://100.96.1.2:8417/manager"}, false},
		{"LAN only", running("192.168.1.9:8417"), sidebar.BoardURLs{}, false},
		{"not running", failing(fmt.Errorf("%w: start it first", serve.ErrNotRunning)), sidebar.BoardURLs{}, false},
		{"unreadable", failing(errors.New("read addr record")), sidebar.BoardURLs{}, true},
	} {
		boardsServed = c.served
		got, err := boardURLs()
		if got != c.want || (err != nil) != c.err {
			t.Errorf("%s: %+v %v, want %+v error %v", c.name, got, err, c.want, c.err)
		}
	}
	// With the real lookup and no state, nothing runs
	boardsServed = orig
	if got, err := boardURLs(); err != nil || got != (sidebar.BoardURLs{}) {
		t.Errorf("no state: %+v %v", got, err)
	}
}

func TestBoardURLsBySocket(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeTailscale(t, `{}`, nil)
	dir, err := authDir()
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(dir, "addr")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	urls := make(map[string]string)
	for _, socket := range []string{"/tmp/tmux-a", "/tmp/tmux-b"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"version":"test"}`))
		}))
		t.Cleanup(srv.Close)
		addr := srv.Listener.Addr().(*net.TCPAddr).AddrPort().String()
		record := fmt.Sprintf(`{"addr":%q,"pid":%d,"socket":%q}`, addr, os.Getpid(), socket)
		if err := os.WriteFile(filepath.Join(dir, addr+".json"), []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		urls[socket] = srv.URL + "/manager"
	}
	for socket, url := range urls {
		t.Setenv("TMUX", socket+",42,0")
		if got, err := boardURLs(); err != nil || got.Mac != url {
			t.Errorf("socket %s: got %v, %v; want %s", socket, got, err, url)
		}
	}
}

// fakeTailscale makes tailscale serve status --json give out, or fail with err.
func fakeTailscale(t *testing.T, out string, err error) {
	orig := tailscaleServeStatus
	t.Cleanup(func() { tailscaleServeStatus = orig })
	tailscaleServeStatus = func() ([]byte, error) { return []byte(out), err }
}

// The tailnet board is the HTTPS address tailscale serve proxies at its root to the loopback dev serve, also for
// dev call's phone link; without one it is the tailnet bind's, as before.
func TestBoardURLsTailscaleServe(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	orig := boardsServed
	t.Cleanup(func() { boardsServed = orig })
	boardsServed = func(string, func(netip.Addr) bool, time.Duration) ([]serve.Running, error) {
		var live []serve.Running
		for _, a := range []string{"100.96.1.2:8417", "127.0.0.1:8417"} {
			live = append(live, serve.Running{Addr: netip.MustParseAddrPort(a), Version: "v1"})
		}
		return live, nil
	}
	web := func(hostPort, proxy string) string {
		return fmt.Sprintf(`{"TCP":{"443":{"HTTPS":true}},"Web":{%q:{"Handlers":{"/":{"Proxy":%q}}},`+
			`"mac.tail1.ts.net:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9120"}}}}}`, hostPort, proxy)
	}
	const mac, bind = "http://127.0.0.1:8417/manager", "http://100.96.1.2:8417/manager"
	for _, c := range []struct {
		name, status string
		err          error
		tailnet      string
		fails        bool
	}{
		{"https", web("mac.tail1.ts.net:443", "http://127.0.0.1:8417"), nil, "https://mac.tail1.ts.net/manager", false},
		{"localhost", web("mac.tail1.ts.net:443", "http://localhost:8417"), nil, "https://mac.tail1.ts.net/manager", false},
		{"other port", web("mac.tail1.ts.net:10000", "http://127.0.0.1:8417"), nil, "https://mac.tail1.ts.net:10000/manager", false},
		{"another server", web("mac.tail1.ts.net:443", "http://127.0.0.1:8418"), nil, bind, false},
		{"https target", web("mac.tail1.ts.net:443", "https+insecure://127.0.0.1:8417"), nil, bind, false},
		{"no serve", `{}`, nil, bind, false},
		{"no CLI", ``, exec.ErrNotFound, bind, false},
		{"CLI fails", ``, errors.New("tailscale serve status: not running"), "", true},
		{"bad JSON", `{`, nil, "", true},
	} {
		fakeTailscale(t, c.status, c.err)
		got, err := boardURLs()
		want := sidebar.BoardURLs{Mac: mac, Tailnet: c.tailnet}
		if c.fails {
			want = sidebar.BoardURLs{}
		}
		if got != want || (err != nil) != c.fails {
			t.Errorf("%s: %+v %v, want %+v error %v", c.name, got, err, want, c.fails)
		}
		var out, errOut strings.Builder
		phoneBoard(&out, &errOut)
		wantOut := ""
		if c.tailnet != "" {
			wantOut = c.tailnet + "\n"
		}
		if out.String() != wantOut || strings.Contains(errOut.String(), "unavailable") != c.fails {
			t.Errorf("%s: dev call printed %q, stderr %q", c.name, out.String(), errOut.String())
		}
	}
}

// As tmux resolves its socket, also with a TMUX_TMPDIR that is gone
func TestTmuxEnvSocket(t *testing.T) {
	tmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	byUser := filepath.Join(tmp, fmt.Sprintf("tmux-%d", os.Getuid()), "default")
	for _, tt := range []struct{ tmux, dir, want string }{
		{"/x/sock,1,0", "", "/x/sock"},
		{"", "", byUser},
		{"", filepath.Join(t.TempDir(), "gone"), byUser},
	} {
		t.Setenv("TMUX", tt.tmux)
		t.Setenv("TMUX_TMPDIR", tt.dir)
		if got, err := tmuxEnvSocket(); err != nil || got != tt.want {
			t.Errorf("%+v: got %q %v", tt, got, err)
		}
	}
}
