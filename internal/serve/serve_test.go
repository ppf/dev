package serve

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/sidebar"
)

const lists = `[{"boss":"boss-a","items":[{"id":1,"text":"Merge?","done":false,"options":["Merge","Wait"],"status":"decide"},` +
	`{"id":2,"text":"Read","done":false,"status":"yours"},{"id":3,"text":"Fix","done":false,"on":"w","status":"working","status_on":"w"},` +
	`{"id":4,"text":"Test?","done":false,"options":["A","B"],"status":"decide","quiet":true},{"id":5,"text":"Test","done":false,"status":"yours","quiet":true}],"updated":1,"stale":false}]`

func noGuard(h http.Handler) http.Handler { return h }

func handler(now *time.Time, lists *string) http.Handler {
	return Handler(Config{
		Version: "v1.2.3",
		Now:     func() time.Time { return *now },
		Lists:   func() (json.RawMessage, error) { return json.RawMessage(*lists), nil },
		Guard:   noGuard,
		Pair:    http.NotFoundHandler(),
	})
}

func get(t *testing.T, h http.Handler, path, inm string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417"+path, nil)
	if inm != "" {
		r.Header.Set("If-None-Match", inm)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The board counts decide and yours, test items left out, keeps its ETag while only the clock moves, answers 304 to it, and a new one
// when a list changes.
func TestBoardETag(t *testing.T) {
	now, l := time.Unix(1700000000, 0), lists
	h := handler(&now, &l)
	w := get(t, h, "/v1/board", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"generated": 1700000000`) || !strings.Contains(w.Body.String(), `"decide": 1,`) || !strings.Contains(w.Body.String(), `"yours": 1`) {
		t.Fatalf("board %d:\n%s", w.Code, w.Body)
	}
	etag := w.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("ETag %q, want a weak one: generated differs", etag)
	}
	now = now.Add(time.Minute)
	if w := get(t, h, "/v1/board", etag); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
		t.Errorf("unchanged board a minute on: %d %q, want 304", w.Code, w.Body)
	}
	if w := get(t, h, "/v1/board", strings.TrimPrefix(etag, "W/")); w.Code != http.StatusNotModified {
		t.Errorf("etag without W/: %d, want 304", w.Code)
	}
	if w := get(t, h, "/v1/board", `"other", `+etag); w.Code != http.StatusNotModified {
		t.Errorf("etag in a list: %d, want 304", w.Code)
	}
	l = strings.Replace(lists, "Read", "Read it", 1)
	w = get(t, h, "/v1/board", etag)
	if w.Code != 200 || w.Header().Get("ETag") == etag {
		t.Errorf("changed list: %d, ETag %s, want 200 and a new ETag", w.Code, w.Header().Get("ETag"))
	}
}

// Health and the placeholder answer, a non-IP Host gets 421, other paths 404.
func TestRoutes(t *testing.T) {
	now, l := time.Unix(0, 0), lists
	h := handler(&now, &l)
	if w := get(t, h, "/v1/health", ""); w.Code != 200 || strings.Join(strings.Fields(w.Body.String()), "") != `{"ok":true,"version":"v1.2.3"}` {
		t.Errorf("health: %d %s", w.Code, w.Body)
	}
	if w := get(t, h, "/", ""); w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("placeholder: %d %s", w.Code, w.Body)
	}
	for host, want := range map[string]int{"evil.example:8417": 421, "evil.example": 421, "localhost:8417": 200, "[::1]:8417": 200, "192.168.1.5:8417": 200} {
		r := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Host %s: %d, want %d (DNS rebinding)", host, w.Code, want)
		}
	}
	if w := get(t, h, "/x", ""); w.Code != 404 {
		t.Errorf("/x: %d, want 404", w.Code)
	}
	for _, p := range []string{"/v1/answer", "/v1/done", "/v1/start", "/v1/pair"} {
		if w := get(t, h, p, ""); w.Code != 405 || w.Header().Get("Allow") != "POST" {
			t.Errorf("GET %s: %d Allow %q, want 405 POST", p, w.Code, w.Header().Get("Allow"))
		}
	}
}

// The board says whether the manager runs: the page offers Start on a closed boss's item only then.
func TestBoardManagerRuns(t *testing.T) {
	for name, runs := range map[string]func() bool{"nil": nil, "down": func() bool { return false }, "up": func() bool { return true }} {
		h := Handler(Config{Now: time.Now, Guard: noGuard, Pair: http.NotFoundHandler(), ManagerRuns: runs,
			Lists: func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil }})
		want := `"manager_runs": ` + fmt.Sprint(name == "up")
		if w := get(t, h, "/v1/board", ""); !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %s lacks %s", name, w.Body, want)
		}
	}
}

// A board that can't be read is a 500 with a sentence, not the reason (it may name a list).
func TestBoardError(t *testing.T) {
	h := Handler(Config{Now: time.Now, Guard: noGuard, Pair: http.NotFoundHandler(), Lists: func() (json.RawMessage, error) { return nil, errors.New("boom") }})
	logged := captureLog(t)
	if w := get(t, h, "/v1/board", ""); w.Code != 500 || strings.Contains(w.Body.String(), "boom") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if !strings.Contains(logged.String(), "boom") {
		t.Errorf("log %q lacks the reason", logged)
	}
}

func TestCheck(t *testing.T) {
	for addr, want := range map[string]Kind{"127.0.0.1:1": Loopback, "[::1]:1": Loopback, "100.100.1.2:1": Tailnet,
		"10.0.0.2:1": LAN, "172.16.0.1:1": LAN, "192.168.1.5:8417": LAN, "[::ffff:192.168.1.5]:1": LAN} {
		if _, kind, err := Check(addr); err != nil || kind != want {
			t.Errorf("Check(%s) = %d, %v; want %d", addr, kind, err, want)
		}
	}
	for addr, why := range map[string]string{"0.0.0.0:1": "every interface", "[::]:1": "every interface",
		"8.8.8.8:1": "refused", "100.128.0.1:1": "refused", "[fd00::1]:1": "refused", "169.254.1.1:1": "refused",
		"localhost:1": "want ip:port", ":8417": "want ip:port", "10.0.0.2": "want ip:port"} {
		if _, _, err := Check(addr); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("Check(%s) = %v, want refused: %s", addr, err, why)
		}
	}
}

func TestDefault(t *testing.T) {
	ipnet := func(s string) net.Addr {
		p := netip.MustParsePrefix(s)
		return &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}
	}
	lan := func() (netip.Addr, error) { return netip.MustParseAddr("192.168.1.5"), nil }
	addrs := []net.Addr{ipnet("127.0.0.1/8"), ipnet("192.168.1.5/24"), ipnet("100.101.102.103/32")}
	if ap, kind, err := Default(addrs, lan); err != nil || kind != Tailnet || ap.String() != "100.101.102.103:8417" {
		t.Errorf("with a tailnet address: %s %d %v", ap, kind, err)
	}
	cgnat := append(addrs[:2:2], ipnet("100.72.1.2/10"))
	if ap, kind, err := Default(cgnat, lan); err != nil || kind != LAN || ap.String() != "192.168.1.5:8417" {
		t.Errorf("carrier-grade NAT taken for a tailnet: %s %d %v", ap, kind, err)
	}
	if ap, kind, err := Default(addrs[:2], lan); err != nil || kind != LAN || ap.String() != "192.168.1.5:8417" {
		t.Errorf("LAN: %s %d %v", ap, kind, err)
	}
	vpn := func() (netip.Addr, error) { return netip.MustParseAddr("10.8.0.2"), nil }
	if _, _, err := Default(append(addrs[:2:2], ipnet("10.8.0.2/32")), vpn); err == nil || !strings.Contains(err.Error(), "pass --addr") {
		t.Errorf("full-tunnel VPN route: %v, want refused with how to pass --addr", err)
	}
	public := func() (netip.Addr, error) { return netip.MustParseAddr("8.8.8.8"), nil }
	noRoute := func() (netip.Addr, error) { return netip.Addr{}, errors.New("network is unreachable") }
	for name, route := range map[string]func() (netip.Addr, error){"public": public, "no route": noRoute} {
		if _, _, err := Default(addrs[:1], route); err == nil || !strings.Contains(err.Error(), "pass --addr") {
			t.Errorf("%s: %v, want refused with how to pass --addr", name, err)
		}
	}
}

func captureLog(t *testing.T) *strings.Builder {
	var b strings.Builder
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

// A page answers "/" and its own files below it without a session, so Pair can show; the API's routes stay the API's.
func TestPage(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("page " + r.URL.Path)) })
	auth := &Auth{Dir: t.TempDir(), Now: time.Now}
	h := Handler(Config{Version: "v1.2.3", Now: time.Now, Guard: auth.Session, Pair: http.HandlerFunc(auth.Pair), Page: page,
		Lists: func() (json.RawMessage, error) { return json.RawMessage(lists), nil }})
	for path, want := range map[string]string{"/": "page /", "/app.js": "page /app.js", "/app.css": "page /app.css", "/v1/health": `"ok"`} {
		if w := get(t, h, path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s, want %s", path, w.Code, w.Body, want)
		}
	}
	if w := get(t, h, "/v1/board", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("/v1/board unpaired: %d, want 401", w.Code)
	}
}

// The board counts what needs the user and the user's cards, test and ticked items left out.
func TestBoardCounts(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := `[{"boss":"boss-a","items":[` +
		`{"id":1,"text":"Merge?","options":["A","B"],"status":"decide","assignee":{"kind":"you"},"needs_you":true},` +
		`{"id":2,"text":"Read","status":"yours","assignee":{"kind":"you"}},` +
		`{"id":3,"text":"Fix","on":"w","status":"blocked","assignee":{"kind":"worker","name":"w","running":true},"needs_you":true},` +
		`{"id":4,"text":"Park","on":"boss","status":"idle","assignee":{"kind":"boss","name":"boss-a","running":true}},` +
		`{"id":5,"text":"Test","status":"decide","quiet":true,"assignee":{"kind":"you"},"needs_you":true},` +
		`{"id":6,"text":"Ticked","done":true,"assignee":{"kind":"you"}}]}]`
	w := get(t, handler(&now, &l), "/v1/board", "")
	var b struct{ Counts counts }
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if want := (counts{Decide: 1, Yours: 1, NeedsYou: 2, Mine: 2}); b.Counts != want {
		t.Errorf("counts %+v, want %+v", b.Counts, want)
	}
}

// The board gives each list's project its colour, by the project's name as the page has it: a desktop app boss's is desktop.
func TestBoardProjectColours(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := `[{"boss":"boss-nocworx-core","items":[]},{"boss":"boss-vitay","items":[]},{"boss":"local_ab12","items":[]}]`
	w := get(t, handler(&now, &l), "/v1/board", "")
	var b struct {
		ProjectColours map[string]sidebar.ProjectColour `json:"project_colours"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	want := map[string]sidebar.ProjectColour{"nocworx-core": sidebar.ProjectColourOf("nocworx"), "vitay": {Light: "#9b3db5", Dark: "#c678dd"},
		"desktop": sidebar.ProjectColourOf("desktop")}
	if !reflect.DeepEqual(b.ProjectColours, want) {
		t.Errorf("project colours %v, want %v", b.ProjectColours, want)
	}
}

// A grouped project takes its group's colour, and the board names its group; groups not read leave it ungrouped, saying why.
func TestBoardProjectGroups(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := `[{"boss":"boss-shop-agent-platform","items":[]},{"boss":"boss-storefront","items":[]},{"boss":"boss-dev","items":[]}]`
	groups := map[string]string{"shop-agent-platform": "shop", "storefront": "shop", "elsewhere": "x"}
	var groupsErr error
	h := Handler(Config{Version: "v1", Now: func() time.Time { return now }, Lists: func() (json.RawMessage, error) { return json.RawMessage(l), nil },
		Groups: func() (map[string]string, error) {
			if groupsErr != nil {
				return nil, groupsErr
			}
			return groups, nil
		}, Guard: noGuard, Pair: http.NotFoundHandler()})
	w := get(t, h, "/v1/board", "")
	var b struct {
		ProjectColours map[string]sidebar.ProjectColour `json:"project_colours"`
		ProjectGroups  map[string]string                `json:"project_groups"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	shop := sidebar.ProjectColourOf("shop")
	if want := map[string]sidebar.ProjectColour{"shop-agent-platform": shop, "storefront": shop, "dev": sidebar.ProjectColourOf("dev")}; !reflect.DeepEqual(b.ProjectColours, want) {
		t.Errorf("project colours %v, want %v", b.ProjectColours, want)
	}
	if want := map[string]string{"shop-agent-platform": "shop", "storefront": "shop"}; !reflect.DeepEqual(b.ProjectGroups, want) {
		t.Errorf("project groups %v, want %v", b.ProjectGroups, want)
	}
	groupsErr = errors.New("bad toml")
	w = get(t, h, "/v1/board", "")
	var broken struct {
		ProjectGroups map[string]string `json:"project_groups"`
		GroupsError   string            `json:"groups_error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &broken); err != nil || w.Code != http.StatusOK || len(broken.ProjectGroups) != 0 || broken.GroupsError != "project groups not read: bad toml" {
		t.Errorf("groups not read: %d %+v, %v; want the board ungrouped, saying why", w.Code, broken, err)
	}
}

// SameOrigin alone (dev serve puts it in front of the paired session on loopback) refuses what a browser marks as another
// site's, reads too; the Host check still holds.
func TestSameOrigin(t *testing.T) {
	var done []string
	h := Handler(Config{Version: "v1", Now: time.Now, Lists: func() (json.RawMessage, error) { return json.RawMessage(lists), nil },
		Done:  func(_ string, _ int, text string) error { done = append(done, text); return nil },
		Guard: SameOrigin, Pair: http.NotFoundHandler()})
	req := func(method, path string, header ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:8417"+path, strings.NewReader(`{"boss":"b","id":1,"text":"Read"}`))
		r.Header.Set("X-Dev-Page", "1")
		for i := 0; i < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, hd := range [][]string{nil, {"Sec-Fetch-Site", "same-origin"}, {"Sec-Fetch-Site", "none"}, {"Origin", "http://127.0.0.1:8417"},
		{"Sec-Fetch-Site", "same-origin", "Origin", "http://127.0.0.1:8417"}} {
		if w := req(http.MethodGet, "/v1/board", hd...); w.Code != http.StatusOK {
			t.Errorf("board %v: %d %s, want 200", hd, w.Code, w.Body)
		}
		if w := req(http.MethodPost, "/v1/done", hd...); w.Code != http.StatusOK {
			t.Errorf("done %v: %d %s, want 200", hd, w.Code, w.Body)
		}
	}
	if len(done) != 5 {
		t.Errorf("ticks: %v, want 5", done)
	}
	for _, hd := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Sec-Fetch-Site", "same-site"}, {"Origin", "https://evil.example"},
		{"Origin", "http://127.0.0.1:3000"}, {"Origin", "null"}, {"Sec-Fetch-Site", "same-origin", "Origin", "https://evil.example"}} {
		for _, c := range []struct{ method, path string }{{http.MethodGet, "/v1/board"}, {http.MethodGet, "/v1/events"}, {http.MethodPost, "/v1/done"},
			{http.MethodPost, "/v1/answer"}, {http.MethodPost, "/v1/start"}, {http.MethodPost, "/v1/doing"}} {
			if w := req(c.method, c.path, hd...); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "another site's request") {
				t.Errorf("%s %s %v: %d %s, want 403", c.method, c.path, hd, w.Code, w.Body)
			}
		}
	}
	if len(done) != 5 {
		t.Errorf("ticks after refusals: %v, want 5", done)
	}
	r := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
	r.Host = "evil.example:8417"
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, r); w.Code != http.StatusMisdirectedRequest {
		t.Errorf("Host evil.example: %d, want 421", w.Code)
	}
	// A stream's own check at each ping; its first event, to a paired browser, is in the integration test, as opening one
	// here would leave its watch running into other tests
	if !(Config{Guard: SameOrigin}).paired(httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/events", nil)) {
		t.Error("events with no session: refused by the Guard")
	}
}

func TestManagerLimits(t *testing.T) {
	pct, at := 54.5, time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	var failed error
	h := Handler(Config{
		Guard: noGuard, Pair: http.NotFoundHandler(),
		ManagerLimits: func() ([]selector.PoolLimits, error) {
			return []selector.PoolLimits{{Pool: "codex", Name: "Codex", Out: true, OutUntil: &at, OutAt: at, OutSource: "codex-live",
				FiveHour: selector.Limit{State: selector.LimitNotReported},
				Week:     selector.Limit{State: selector.LimitOK, RemainingPct: &pct, ResetAt: &at, At: &at, Source: "codex-live"}, Error: "why"}}, failed
		},
	})
	get := func() (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1/v1/manager/limits", nil))
		return w.Code, w.Body.String()
	}
	// The names manager.js and scripts on dev limits --json read
	const want = `[{"pool":"codex","name":"Codex","out":true,"out_until":"2026-12-07T09:00:00Z","out_at":"2026-12-07T09:00:00Z","out_source":"codex-live",` +
		`"five_hour":{"state":"not_reported"},` +
		`"week":{"state":"ok","remaining_pct":54.5,"reset_at":"2026-12-07T09:00:00Z","at":"2026-12-07T09:00:00Z","source":"codex-live"},"error":"why"}]`
	code, body := get()
	var got bytes.Buffer
	if err := json.Compact(&got, []byte(body)); err != nil || code != http.StatusOK || strings.TrimSpace(got.String()) != want {
		t.Errorf("limits = %d %s, %v; want %s", code, got.String(), err, want)
	}
	failed = errors.New("/Users/me/projects.toml: bad")
	if code, body := get(); code != http.StatusInternalServerError || strings.Contains(body, "/Users/me") {
		t.Errorf("failed limits = %d %s; want 500 without the error itself", code, body)
	}
}

// Tailscale HTTPS reverse proxy support: ipHost allows *.ts.net ONLY over loopback with X-Forwarded-Proto: https,
// and SameOrigin accepts https://<Host> only for trusted HTTPS (direct TLS or loopback proxy), rejecting spoofing and cross-origin.
func TestTailscaleHTTPSProxyHostAndSameOrigin(t *testing.T) {
	h := Handler(Config{
		Version: "v1",
		Now:     time.Now,
		Lists:   func() (json.RawMessage, error) { return json.RawMessage(lists), nil },
		Guard:   SameOrigin,
		Pair:    http.NotFoundHandler(),
	})

	do := func(remote, host string, tlsOn bool, protoVals []string, origin, site string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/board", nil)
		r.RemoteAddr = remote
		r.Host = host
		if tlsOn {
			r.TLS = &tls.ConnectionState{}
		}
		for _, v := range protoVals {
			r.Header.Add("X-Forwarded-Proto", v)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Trusted loopback proxy + valid *.ts.net Host + matching https:// Origin passes.
	for _, tc := range []struct {
		name   string
		remote string
		host   string
		proto  []string
		origin string
		site   string
	}{
		{"ipv4 loopback ts.net", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", []string{"https"}, "https://mac-studio-1.tailff78fc.ts.net", "same-origin"},
		{"ipv6 loopback ts.net", "[::1]:54321", "mac-studio-1.tailff78fc.ts.net", []string{"https"}, "https://mac-studio-1.tailff78fc.ts.net", "same-origin"},
		{"ipv4 loopback ts.net with port", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net:8443", []string{"HTTPS"}, "https://mac-studio-1.tailff78fc.ts.net:8443", "same-origin"},
		{"ipv4 loopback ts.net no origin", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", []string{"https"}, "", ""},
	} {
		if w := do(tc.remote, tc.host, false, tc.proto, tc.origin, tc.site); w.Code != http.StatusOK {
			t.Errorf("%s: got %d %s, want 200", tc.name, w.Code, w.Body)
		}
	}

	// Direct TLS with IP Host + matching https:// Origin passes.
	if w := do("100.96.196.51:54321", "100.96.196.51:8417", true, nil, "https://100.96.196.51:8417", "same-origin"); w.Code != http.StatusOK {
		t.Errorf("direct TLS IP: got %d %s, want 200", w.Code, w.Body)
	}

	// Host validation failures (421): non-loopback proxy spoof, missing proto, foreign/malformed domains, duplicate header.
	for _, tc := range []struct {
		name   string
		remote string
		host   string
		proto  []string
	}{
		{"non-loopback spoofed xfp", "100.96.196.51:54321", "mac-studio-1.tailff78fc.ts.net", []string{"https"}},
		{"public remote spoofed xfp", "192.0.2.1:1234", "mac-studio-1.tailff78fc.ts.net", []string{"https"}},
		{"loopback missing xfp", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", nil},
		{"loopback http xfp", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", []string{"http"}},
		{"loopback duplicate xfp", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", []string{"https", "https"}},
		{"loopback foreign domain", "127.0.0.1:54321", "evil.example", []string{"https"}},
		{"loopback ts.net suffix spoof", "127.0.0.1:54321", "mac-studio-1.ts.net.evil.com", []string{"https"}},
		{"loopback bare ts.net", "127.0.0.1:54321", "ts.net", []string{"https"}},
		{"loopback leading dot ts.net", "127.0.0.1:54321", ".ts.net", []string{"https"}},
		{"loopback double dot ts.net", "127.0.0.1:54321", "bad..ts.net", []string{"https"}},
		{"loopback hyphen label ts.net", "127.0.0.1:54321", "-bad.ts.net", []string{"https"}},
		{"loopback non-numeric port ts.net", "127.0.0.1:54321", "mac.tail.ts.net:abc", []string{"https"}},
	} {
		if w := do(tc.remote, tc.host, false, tc.proto, "", ""); w.Code != http.StatusMisdirectedRequest {
			t.Errorf("%s: got %d %s, want 421", tc.name, w.Code, w.Body)
		}
	}

	// SameOrigin refusals (403): scheme mismatch, cross-origin, and non-loopback X-Forwarded-Proto spoofing.
	for _, tc := range []struct {
		name   string
		remote string
		host   string
		tlsOn  bool
		proto  []string
		origin string
		site   string
	}{
		{"trusted https rejects http origin", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", false, []string{"https"}, "http://mac-studio-1.tailff78fc.ts.net", "same-origin"},
		{"trusted https rejects other ts.net origin", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", false, []string{"https"}, "https://other.tailff78fc.ts.net", "same-origin"},
		{"trusted https rejects cross-site Sec-Fetch-Site", "127.0.0.1:54321", "mac-studio-1.tailff78fc.ts.net", false, []string{"https"}, "https://mac-studio-1.tailff78fc.ts.net", "cross-site"},
		{"non-loopback spoofed xfp rejects https origin", "100.96.196.51:54321", "100.96.196.51:8417", false, []string{"https"}, "https://100.96.196.51:8417", "same-origin"},
		{"direct TLS rejects http origin", "100.96.196.51:54321", "100.96.196.51:8417", true, nil, "http://100.96.196.51:8417", "same-origin"},
	} {
		if w := do(tc.remote, tc.host, tc.tlsOn, tc.proto, tc.origin, tc.site); w.Code != http.StatusForbidden {
			t.Errorf("%s: got %d %s, want 403", tc.name, w.Code, w.Body)
		}
	}
}
