package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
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

func TestCheckTestDirAndParent(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	liveState := filepath.Join(home, ".local", "state", "dev")
	liveConfig := filepath.Join(home, ".config", "dev")
	xdgState := filepath.Join(base, "custom-state")
	xdgConfig := filepath.Join(base, "custom-config")
	scratchParent := filepath.Join(base, "scratch")
	for _, d := range []string{liveState, liveConfig, filepath.Join(xdgState, "dev"), filepath.Join(xdgConfig, "dev"), scratchParent} {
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
	linkScratch := filepath.Join(base, "link-scratch")
	if err := os.Symlink(scratchParent, linkScratch); err != nil {
		t.Fatal(err)
	}

	good := filepath.Join(scratchParent, "dev-serve-test-123")
	if err := CheckTestDir(good, home, xdgState, xdgConfig); err != nil {
		t.Fatalf("CheckTestDir(%q) = %v, want nil", good, err)
	}
	resolvedScratch, err := filepath.EvalSymlinks(scratchParent)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := CheckTestParent(linkScratch, home, xdgState, xdgConfig); err != nil || got != resolvedScratch {
		t.Fatalf("CheckTestParent(%q) = (%q, %v), want (%q, nil)", linkScratch, got, err, resolvedScratch)
	}
	// A shared parent like base (containing custom-state as a child) is allowed as a temp parent
	// because MkdirTemp creates a fresh sibling directory inside it, not inside custom-state.
	if _, err := CheckTestParent(base, home, xdgState, xdgConfig); err != nil {
		t.Fatalf("CheckTestParent(%q) = %v, want nil", base, err)
	}

	refusedDir := []struct {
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
	for _, tc := range refusedDir {
		if err := CheckTestDir(tc.dir, home, xdgState, xdgConfig); err == nil {
			t.Errorf("%s: CheckTestDir(%q) = nil, want error", tc.name, tc.dir)
		}
	}

	refusedParent := []struct {
		name string
		dir  string
	}{
		{"empty", ""},
		{"live state dev", liveState},
		{"live state root", filepath.Join(home, ".local", "state")},
		{"live config dev", liveConfig},
		{"symlink to live state", linkLive},
		{"xdg state dev", filepath.Join(xdgState, "dev")},
		{"xdg state root", xdgState},
		{"symlink to xdg state dev", linkXDG},
		{"xdg config dev", filepath.Join(xdgConfig, "dev")},
	}
	for _, tc := range refusedParent {
		if got, err := CheckTestParent(tc.dir, home, xdgState, xdgConfig); err == nil {
			t.Errorf("%s: CheckTestParent(%q) = %q, want error", tc.name, tc.dir, got)
		}
	}

	// Case-alias checks on macOS / case-insensitive filesystems.
	upperLive := filepath.Join(home, ".LOCAL", "STATE", "DEV")
	upperXDG := filepath.Join(base, "CUSTOM-STATE", "DEV")
	if runtime.GOOS == "darwin" || sameFile(liveState, upperLive) {
		if err := CheckTestDir(upperLive, home, xdgState, xdgConfig); err == nil {
			t.Errorf("CheckTestDir(case alias %q) = nil, want error", upperLive)
		}
		if err := CheckTestDir(upperXDG, home, xdgState, xdgConfig); err == nil {
			t.Errorf("CheckTestDir(case alias %q) = nil, want error", upperXDG)
		}
		if sameFile(liveState, upperLive) {
			if got, err := CheckTestParent(upperLive, home, xdgState, xdgConfig); err == nil {
				t.Errorf("CheckTestParent(case alias %q) = %q, want error", upperLive, got)
			}
		}
		if sameFile(filepath.Join(xdgState, "dev"), upperXDG) {
			if got, err := CheckTestParent(upperXDG, home, xdgState, xdgConfig); err == nil {
				t.Errorf("CheckTestParent(case alias %q) = %q, want error", upperXDG, got)
			}
		}
	}
}

func sameFile(a, b string) bool {
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(fa, fb)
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

	// Health omits "ok": true (so pre-PR health readers also reject it), marks test_mode: true, and sets no cookie.
	hw := req(http.MethodGet, "/v1/health", "")
	if hw.Code != http.StatusOK || len(hw.Result().Cookies()) != 0 {
		t.Fatalf("GET /v1/health: %d cookies=%v body=%s", hw.Code, hw.Result().Cookies(), hw.Body)
	}
	var hbody struct {
		OK       bool   `json:"ok"`
		TestMode bool   `json:"test_mode"`
		Version  string `json:"version"`
	}
	if err := json.Unmarshal(hw.Body.Bytes(), &hbody); err != nil || hbody.OK || !hbody.TestMode || hbody.Version != "v0.0.0-test" {
		t.Fatalf("GET /v1/health decoded=%+v err=%v body=%s", hbody, err, hw.Body)
	}

	// Board and manager state work without cookie, mark test_mode: true, and set no cookie.
	for _, p := range []string{"/v1/board", "/v1/manager/state"} {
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

	// Mutations work without cookie, set no cookie, and tag the device with Test: true.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/answer", `{"boss":"boss-a","id":1,"question":"Merge?","option":"Merge"}`},
		{"/v1/manager/answer", `{"boss":"boss-a","id":1,"question":"Merge?","option":"Merge"}`},
		{"/v1/reopen", `{"boss":"boss-a","id":1,"text":"Read"}`},
		{"/v1/overrule", `{"boss":"boss-a","id":1,"text":"Merge?","option":"Wait"}`},
	} {
		w := req(http.MethodPost, tc.path, tc.body, "X-Dev-Page", "1")
		if w.Code != http.StatusOK || len(w.Result().Cookies()) != 0 {
			t.Fatalf("POST %s: %d cookies=%v body=%s", tc.path, w.Code, w.Result().Cookies(), w.Body)
		}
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

// health() and Served() never treat a test server as a live dev serve (even for pre-PR health readers).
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

	// Pre-PR health check (only checked ok && version != ""): must also reject test server.
	resp, err := http.Get(srv.URL + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&legacy); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if legacy.OK {
		t.Fatalf("test server /v1/health set ok=true; older dev binaries would treat it as live")
	}

	ap := netip.MustParseAddrPort(strings.TrimPrefix(srv.URL, "http://"))
	dir := t.TempDir()
	if _, err := RecordAddr(dir, ap, false, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := Served(dir, func(netip.Addr) bool { return true }, time.Second); err == nil || len(got) != 0 {
		t.Fatalf("Served() with test server record = (%v, %v), want ErrNotRunning", got, err)
	}
}
