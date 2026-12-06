package cmd

import (
	"errors"
	"fmt"
	"net/netip"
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
