package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

func TestSetRatesAndBrowserGuard(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	auth := &Auth{Dir: dir, BindKind: Tailnet, Now: func() time.Time { return now }}

	pair := func(device string, scopes []string) *http.Cookie {
		t.Helper()
		code, err := NewScopedCode(dir, scopes, now)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"`+device+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		auth.Pair(w, req)
		if w.Code != http.StatusOK || len(w.Result().Cookies()) != 1 {
			t.Fatalf("pair %s: %d %s", device, w.Code, w.Body.String())
		}
		return w.Result().Cookies()[0]
	}

	// Pairing never grants ScopeRates, even if pair.json includes it.
	macCookie := pair("Chrome on Mac", []string{ScopeBoard, ScopeManager, ScopeDialogs, ScopeRates})
	botCookie := pair("Chrome on Mac (bot)", []string{ScopeBoard, ScopeManager, ScopeDialogs})

	devices, err := Devices(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 2 {
		t.Fatalf("devices len = %d, want 2", len(devices))
	}
	for _, d := range devices {
		if d.Rates {
			t.Errorf("device %q unexpectedly has Rates=true after pairing", d.Device)
		}
	}

	// SetRates allows onMac browsers, rejects unknown devices, and is idempotent.
	if err := SetRates(dir, "Chrome on Mac", true); err != nil {
		t.Fatalf("SetRates on Chrome on Mac: %v", err)
	}
	if err := SetRates(dir, "Chrome on Mac", true); err != nil {
		t.Fatalf("SetRates idempotent on: %v", err)
	}
	if err := SetRates(dir, "No Such Device", true); err == nil {
		t.Fatal("SetRates unknown device: got nil, want error")
	}

	h := Handler(Config{
		Now:          func() time.Time { return now },
		Lists:        func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil },
		Guard:        auth.SessionWithScope(ScopeBoard, true),
		ManagerGuard: auth.SessionWithScope(ScopeManager, false),
		ManagerRateGuard: func(next http.Handler) http.Handler {
			return SameOrigin(auth.BrowserSessionWithScope(ScopeRates, false)(next))
		},
		MayRate:      auth.MayRate,
		Pair:         http.HandlerFunc(auth.Pair),
		ManagerState: func() (ManagerState, error) { return ManagerState{}, nil },
		ManagerRateDecision: func(project string, seq uint64, verdict, whyNot, pick string, device *openbot.Device) (ManagerDecisionRateResult, error) {
			return ManagerDecisionRateResult{OK: true, Project: project, Seq: seq}, nil
		},
		ManagerRateHandoff: func(id, verdict, whyNot string, device *openbot.Device) (ManagerRateResult, error) {
			return ManagerRateResult{OK: true, ID: id}, nil
		},
		Overrule: func(boss string, id int, text, option, reason string, device *openbot.Device) error {
			return nil
		},
		ManagerWithdrawRule: func(scope, number, sha string, device *openbot.Device) (time.Time, error) { return time.Time{}, nil },
	})

	post := func(path, body string, c *http.Cookie, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8417"+path, bytes.NewBufferString(body))
		req.Header.Set("X-Dev-Page", "1")
		if c != nil {
			req.AddCookie(c)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	get := func(path string, c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:8417"+path, nil)
		if c != nil {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	endpoints := []struct {
		path string
		body string
	}{
		{"/v1/manager/decisions/rate", `{"project":"dev","seq":1,"verdict":"agree"}`},
		{"/v1/manager/handoffs/rate", `{"id":"H1","verdict":"agree"}`},
		{"/v1/overrule", `{"boss":"boss-dev","id":1,"text":"Ship?","option":"Hold"}`},
		{"/v1/manager/rules/withdraw", `{"scope":"dev","number":"1","approved_sha256":"abc"}`},
	}

	// Bot browser (board,manager,dialogs, rates=no) gets 403 on every endpoint.
	for _, ep := range endpoints {
		if w := post(ep.path, ep.body, botCookie, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "dev serve rates") {
			t.Errorf("bot %s: %d %s, want 403 with dev serve rates hint", ep.path, w.Code, w.Body.String())
		}
	}
	// Chrome on Mac (rates=yes) gets 200 on every endpoint; Bearer, cookie+Bearer, and cross-origin are refused (403).
	for _, ep := range endpoints {
		if w := post(ep.path, ep.body, macCookie, ""); w.Code != http.StatusOK {
			t.Errorf("mac %s: %d %s, want 200", ep.path, w.Code, w.Body.String())
		}
		if w := post(ep.path, ep.body, nil, macCookie.Value); w.Code != http.StatusForbidden {
			t.Errorf("bearer %s: %d %s, want 403", ep.path, w.Code, w.Body.String())
		}
		if w := post(ep.path, ep.body, macCookie, macCookie.Value); w.Code != http.StatusForbidden {
			t.Errorf("cookie+bearer %s: %d %s, want 403", ep.path, w.Code, w.Body.String())
		}
		req := httptest.NewRequest(http.MethodPost, "http://100.64.0.1:8417"+ep.path, bytes.NewBufferString(ep.body))
		req.Header.Set("X-Dev-Page", "1")
		req.Header.Set("Origin", "http://evil.example")
		req.AddCookie(macCookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("cross-origin %s: %d %s, want 403", ep.path, w.Code, w.Body.String())
		}
	}

	// /v1/manager/state and /v1/board report may_rate according to the requesting session (never for Bearer).
	if w := get("/v1/manager/state", botCookie); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"may_rate": true`) {
		t.Errorf("bot /v1/manager/state: %d %s", w.Code, w.Body.String())
	}
	if w := get("/v1/manager/state", macCookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"may_rate": true`) {
		t.Errorf("mac /v1/manager/state: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/v1/manager/state", "/v1/board"} {
		req := httptest.NewRequest(http.MethodGet, "http://100.64.0.1:8417"+path, nil)
		req.AddCookie(macCookie)
		req.Header.Set("Authorization", "Bearer "+macCookie.Value)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"may_rate": true`) {
			t.Errorf("cookie+bearer %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	botBoard := get("/v1/board", botCookie)
	macBoard := get("/v1/board", macCookie)
	if botBoard.Code != http.StatusOK || strings.Contains(botBoard.Body.String(), `"may_rate": true`) {
		t.Errorf("bot /v1/board: %d %s", botBoard.Code, botBoard.Body.String())
	}
	if macBoard.Code != http.StatusOK || !strings.Contains(macBoard.Body.String(), `"may_rate": true`) {
		t.Errorf("mac /v1/board: %d %s", macBoard.Code, macBoard.Body.String())
	}
	if botBoard.Header().Get("ETag") == macBoard.Header().Get("ETag") {
		t.Errorf("/v1/board ETag did not differ between may_rate=false and may_rate=true: %s", botBoard.Header().Get("ETag"))
	}

	// Turning rates off immediately revokes access.
	if err := SetRates(dir, "Chrome on Mac", false); err != nil {
		t.Fatalf("SetRates off: %v", err)
	}
	for _, ep := range endpoints {
		if w := post(ep.path, ep.body, macCookie, ""); w.Code != http.StatusForbidden {
			t.Errorf("mac after off %s: %d %s, want 403", ep.path, w.Code, w.Body.String())
		}
	}
}

func TestSetRatesPreservesLegacyBoardScope(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if err := writeFile(dir, sessionFile, []session{{Device: "Legacy", Hash: hash("tok"), Paired: now.Unix()}}); err != nil {
		t.Fatal(err)
	}
	if err := SetRates(dir, "Legacy", true); err != nil {
		t.Fatal(err)
	}
	sessions, err := readSessions(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || !sessionHasScope(sessions[0], ScopeBoard) || !sessionHasScope(sessions[0], ScopeRates) {
		t.Fatalf("legacy session scopes after SetRates: %+v", sessions)
	}
}
