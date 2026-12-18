package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A device answers on a listener only for AnswerSeenFor after it showed its cookie there, while it has the right and
// its cookie lives: a right alone, or a visit to another listener, proves no way to this one.
func TestAnswering(t *testing.T) {
	now := time.Unix(1700000000, 0)
	clock := func() time.Time { return now }
	dir := filepath.Join(t.TempDir(), "serve")
	listen := func(kind Kind, scope string, allowLAN bool) (*Auth, *httptest.Server) {
		a := &Auth{Dir: dir, BindKind: kind, Now: clock}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /v1/pair", a.Pair)
		mux.Handle("GET /guarded", a.SessionWithScope(scope, allowLAN)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return a, srv
	}
	_, tailnet := listen(Tailnet, ScopeDialogs, false)
	_, other := listen(Tailnet, ScopeDialogs, false)
	_, lan := listen(LAN, ScopeBoard, true)
	pair := func(device string, bearer bool) (*http.Cookie, string) {
		t.Helper()
		code, err := NewScopedCode(dir, AllScopes, now)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"code": code, "device": device, "bearer": bearer})
		resp, err := http.Post(tailnet.URL+"/v1/pair", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out struct{ Token string }
		if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 || json.NewDecoder(resp.Body).Decode(&out) != nil {
			t.Fatalf("pair %s: %d", device, resp.StatusCode)
		}
		if err := SetAnswers(dir, device, true); err != nil {
			t.Fatal(err)
		}
		return resp.Cookies()[0], out.Token
	}
	visit := func(srv *httptest.Server, cookie *http.Cookie, bearer string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/guarded", nil)
		if err != nil {
			t.Fatal(err)
		}
		if cookie != nil {
			// Its name is per port: the browser's cookie for the host goes to each port under that port's name
			_, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
			req.AddCookie(&http.Cookie{Name: cookiePrefix + "_" + port, Value: cookie.Value})
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("visit %s: %d", srv.URL, resp.StatusCode)
		}
	}
	addr := func(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "http://") }
	want := func(what string, addrs ...string) {
		t.Helper()
		got, err := Answering(dir, now)
		slices.Sort(got)
		slices.Sort(addrs)
		if err != nil || !slices.Equal(got, addrs) {
			t.Errorf("%s: answering on %q, %v; want %q", what, got, err, addrs)
		}
	}

	phone, _ := pair("iPhone", false)
	want("a device with the right that no listener saw")
	visit(tailnet, phone, "")
	want("seen on one listener: not on the other", addr(tailnet))

	_, token := pair("script", true)
	visit(tailnet, nil, token)
	want("a bearer token is no browser to press a button", addr(tailnet))
	visit(lan, phone, "")
	want("a LAN listener takes no answers", addr(tailnet))

	now = now.Add(AnswerSeenFor - time.Second)
	want("within the time", addr(tailnet))
	now = now.Add(time.Second)
	want("past the time")
	visit(other, phone, "")
	want("seen again, on the other listener", addr(other))

	if err := SetAnswers(dir, "iPhone", false); err != nil {
		t.Fatal(err)
	}
	want("the right taken away")
	if err := SetAnswers(dir, "iPhone", true); err != nil {
		t.Fatal(err)
	}
	want("and given back", addr(other))

	// The Mac takes an old cookie for good; the browser dropped it at cookieAge
	now = time.Unix(1700000000, 0).Add(cookieAge)
	visit(other, phone, "")
	want("a pairing as old as its cookie lives")
}

// A sighting is written once a seenEvery, not on every request.
func TestSeenWrittenRarely(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := &Auth{Dir: filepath.Join(t.TempDir(), "serve"), BindKind: Loopback, Now: func() time.Time { return now }}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/pair", a.Pair)
	mux.Handle("GET /guarded", a.SessionWithScope(ScopeDialogs, false)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	code, err := NewScopedCode(a.Dir, AllScopes, now)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(srv.URL+"/v1/pair", "application/json", strings.NewReader(`{"code":"`+code+`","device":"iPhone"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := SetAnswers(a.Dir, "iPhone ("+strings.TrimPrefix(srv.URL, "http://")+")", true); err != nil {
		t.Fatal(err)
	}
	seenAt := func() int64 {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/guarded", nil)
		req.AddCookie(resp.Cookies()[0])
		got, err := http.DefaultClient.Do(req)
		if err != nil || got.StatusCode != http.StatusOK {
			t.Fatalf("visit: %v, %v", got, err)
		}
		_ = got.Body.Close()
		var seen []sighting
		if err := readFile(a.Dir, seenFile, &seen); err != nil || len(seen) != 1 {
			t.Fatalf("sightings %+v, %v", seen, err)
		}
		return seen[0].At
	}
	first := seenAt()
	now = now.Add(seenEvery - time.Second)
	if got := seenAt(); got != first {
		t.Errorf("written again after %v", seenEvery-time.Second)
	}
	now = now.Add(time.Second)
	if got := seenAt(); got != now.Unix() {
		t.Errorf("not written again after %v: %d", seenEvery, got)
	}
	// A file no dev serve wrote whole is replaced, not kept as a reason to see nobody
	if err := os.WriteFile(filepath.Join(a.Dir, seenFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Answering(a.Dir, now); len(got) != 0 || err != nil {
		t.Errorf("a damaged file: %q, %v", got, err)
	}
	if got := seenAt(); got != now.Unix() {
		t.Errorf("a damaged file isn't replaced: %d", got)
	}
}
