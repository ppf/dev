package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

func TestCheckTestAddr(t *testing.T) {
	ap, err := CheckTestAddr("")
	if err != nil || !ap.Addr().IsLoopback() || ap.Port() != 0 {
		t.Fatalf("empty addr = (%v, %v), want 127.0.0.1:0", ap, err)
	}
	for _, good := range []string{"127.0.0.1:0", "127.0.0.1:9431", "[::1]:9431", "[::1]:0"} {
		ap, err := CheckTestAddr(good)
		if err != nil || !ap.Addr().IsLoopback() || ap.Port() == DefaultPort {
			t.Errorf("CheckTestAddr(%q) = (%v, %v), want allowed loopback", good, ap, err)
		}
	}
	for _, bad := range []string{
		"127.0.0.1:8417",
		"[::1]:8417",
		"100.64.0.1:9431",
		"192.168.1.5:9431",
		"10.0.0.2:9431",
		"0.0.0.0:9431",
		"[::]:9431",
		"8.8.8.8:9431",
		"not-an-addr",
	} {
		if ap, err := CheckTestAddr(bad); err == nil {
			t.Errorf("CheckTestAddr(%q) = %v, want error", bad, ap)
		}
	}
}

func TestCheckTestDir(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	liveState := filepath.Join(home, ".local", "state", "dev")
	liveConfig := filepath.Join(home, ".config", "dev")
	xdgState := filepath.Join(base, "custom-state")
	xdgConfig := filepath.Join(base, "custom-config")
	for _, d := range []string{liveState, liveConfig, filepath.Join(xdgState, "dev"), filepath.Join(xdgConfig, "dev")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	linkLive := filepath.Join(base, "link-live")
	if err := os.Symlink(liveState, linkLive); err != nil {
		t.Fatal(err)
	}
	linkXDG := filepath.Join(base, "link-xdg")
	if err := os.Symlink(filepath.Join(xdgState, "dev"), linkXDG); err != nil {
		t.Fatal(err)
	}

	good := filepath.Join(base, "scratch", "dev-serve-test-123")
	if err := CheckTestDir(good, home, xdgState, xdgConfig); err != nil {
		t.Fatalf("CheckTestDir(%q) = %v, want nil", good, err)
	}

	refused := []struct {
		name string
		dir  string
	}{
		{"empty", ""},
		{"live state dev", liveState},
		{"inside live state dev", filepath.Join(liveState, "sub")},
		{"live state root", filepath.Join(home, ".local", "state")},
		{"live config dev", liveConfig},
		{"symlink to live state", linkLive},
		{"inside symlink to live state", filepath.Join(linkLive, "sub")},
		{"xdg state dev", filepath.Join(xdgState, "dev")},
		{"inside xdg state dev", filepath.Join(xdgState, "dev", "sub")},
		{"xdg state root", xdgState},
		{"symlink to xdg state dev", linkXDG},
		{"xdg config dev", filepath.Join(xdgConfig, "dev")},
		{"ancestor of live", home},
	}
	for _, tc := range refused {
		if err := CheckTestDir(tc.dir, home, xdgState, xdgConfig); err == nil {
			t.Errorf("%s: CheckTestDir(%q) = nil, want error", tc.name, tc.dir)
		}
	}
}

func TestTestGuardAndModeHandler(t *testing.T) {
	var gotAnswerDev, gotMgrAnswerDev, gotReopenDev, gotOverruleDev *openbot.Device
	now := time.Unix(1700000000, 0)
	cfg := Config{
		Version:         "v0.0.0-test",
		TestMode:        true,
		Now:             func() time.Time { return now },
		Lists:           func() (json.RawMessage, error) { return json.RawMessage(lists), nil },
		HasManagerScope: func(*http.Request) bool { return true },
		ManagerState:    func() (ManagerState, error) { return ManagerState{State: "offline"}, nil },
		Answer: func(_ string, _ int, _, _, _ string, d *openbot.Device) error {
			gotAnswerDev = d
			return nil
		},
		ManagerAnswer: func(_ string, _ int, _, _ string, _ int, _, _ string, d *openbot.Device) error {
			gotMgrAnswerDev = d
			return nil
		},
		Reopen: func(_ string, _ int, _ string, d *openbot.Device) error {
			gotReopenDev = d
			return nil
		},
		Overrule: func(_ string, _ int, _, _, _ string, d *openbot.Device) error {
			gotOverruleDev = d
			return nil
		},
		Guard:            TestGuard,
		ManagerGuard:     TestGuard,
		DialogsGuard:     TestGuard,
		ManagerSendGuard: TestGuard,
		Pair:             TestPairRefused(),
	}
	srv := Handler(cfg)

	req := func(method, path, body string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:9431"+path, strings.NewReader(body))
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Health, board, and manager state work without cookie, mark test_mode: true, and set no cookie.
	for _, p := range []string{"/v1/health", "/v1/board", "/v1/manager/state"} {
		w := req(http.MethodGet, p, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", p, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), `"test_mode": true`) {
			t.Errorf("GET %s: missing test_mode: true in %s", p, w.Body)
		}
		if len(w.Result().Cookies()) != 0 {
			t.Errorf("GET %s: set cookies %v, want none", p, w.Result().Cookies())
		}
	}

	// Cross-origin requests remain refused on test server.
	for _, h := range [][]string{
		{"Origin", "https://evil.example"},
		{"Sec-Fetch-Site", "cross-site"},
	} {
		for _, p := range []string{"/v1/board", "/v1/manager/state", "/v1/manager/dialogs"} {
			w := req(http.MethodGet, p, "", h...)
			if w.Code != http.StatusForbidden {
				t.Errorf("GET %s with %v: %d, want 403", p, h, w.Code)
			}
		}
		w := req(http.MethodPost, "/v1/pair", `{"code":"12345678","device":"x"}`, append([]string{"Content-Type", "application/json"}, h...)...)
		if w.Code != http.StatusForbidden {
			t.Errorf("POST /v1/pair with %v: %d, want 403", h, w.Code)
		}
	}

	// POST /v1/pair is always refused and sets no cookie.
	if w := req(http.MethodPost, "/v1/pair", `{"code":"12345678","device":"x"}`, "Content-Type", "application/json"); w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
		t.Errorf("POST /v1/pair: %d cookies=%v body=%s", w.Code, w.Result().Cookies(), w.Body)
	}

	// Mutations work without cookie and tag the device with Test: true.
	if w := req(http.MethodPost, "/v1/answer", `{"boss":"boss-a","id":1,"question":"Merge?","option":"Merge"}`, "X-Dev-Page", "1"); w.Code != http.StatusOK {
		t.Fatalf("POST /v1/answer: %d %s", w.Code, w.Body)
	}
	if w := req(http.MethodPost, "/v1/manager/answer", `{"boss":"boss-a","id":1,"question":"Merge?","option":"Merge"}`, "X-Dev-Page", "1"); w.Code != http.StatusOK {
		t.Fatalf("POST /v1/manager/answer: %d %s", w.Code, w.Body)
	}
	if w := req(http.MethodPost, "/v1/reopen", `{"boss":"boss-a","id":1,"text":"Read"}`, "X-Dev-Page", "1"); w.Code != http.StatusOK {
		t.Fatalf("POST /v1/reopen: %d %s", w.Code, w.Body)
	}
	if w := req(http.MethodPost, "/v1/overrule", `{"boss":"boss-a","id":1,"text":"Merge?","option":"Wait"}`, "X-Dev-Page", "1"); w.Code != http.StatusOK {
		t.Fatalf("POST /v1/overrule: %d %s", w.Code, w.Body)
	}
	for name, d := range map[string]*openbot.Device{
		"Answer":        gotAnswerDev,
		"ManagerAnswer": gotMgrAnswerDev,
		"Reopen":        gotReopenDev,
		"Overrule":      gotOverruleDev,
	} {
		if d == nil || !d.Test || d.ID != TestDeviceID || d.Label != TestDeviceLabel {
			t.Errorf("%s device = %#v, want Test=true test device", name, d)
		}
	}
}

// health() and Served() never treat a test server (test_mode: true) as a live dev serve.
func TestServedIgnoresTestServer(t *testing.T) {
	srv := httptest.NewServer(Handler(Config{
		Version:  "v1.0.0",
		TestMode: true,
		Now:      time.Now,
		Lists:    func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil },
		Guard:    TestGuard,
		Pair:     TestPairRefused(),
	}))
	defer srv.Close()

	ap := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	if _, err := RecordAddr(dir, ap, false, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := Served(dir, func(netip.Addr) bool { return true }, time.Second); err == nil || len(got) != 0 {
		t.Fatalf("Served() with test server record = (%v, %v), want ErrNotRunning", got, err)
	}
}
