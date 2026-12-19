package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/openbot"
)

func TestSetAutoModeAndBrowserGuard(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	authTailnet := &Auth{Dir: dir, BindKind: Tailnet, Now: func() time.Time { return now }}
	authLoopback := &Auth{Dir: dir, BindKind: Loopback, Now: func() time.Time { return now }}

	pair := func(a *Auth, device string, scopes []string, bearer bool) (*http.Cookie, string) {
		t.Helper()
		code, err := NewScopedCode(dir, scopes, now)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"code": code, "device": device, "bearer": bearer})
		req := httptest.NewRequest(http.MethodPost, "/v1/pair", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Host = "100.64.0.1:8417"
		rec := httptest.NewRecorder()
		a.Pair(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pair %s: %d %s", device, rec.Code, rec.Body.String())
		}
		var tok string
		if bearer {
			var resp struct{ Token string }
			_ = json.Unmarshal(rec.Body.Bytes(), &resp)
			tok = resp.Token
		}
		return rec.Result().Cookies()[0], tok
	}

	phoneCookie, phoneBearer := pair(authTailnet, "iPhone", AllScopes, true)
	macCookie, _ := pair(authLoopback, "Chrome on Mac", AllScopes, false)
	boardOnlyCookie, _ := pair(authTailnet, "iPad", []string{ScopeBoard}, false)
	_ = boardOnlyCookie

	// SetAutoMode refuses Mac browsers and devices without manager scope.
	if err := SetAutoMode(dir, "Chrome on Mac (100.64.0.1:8417)", true); err == nil || !strings.Contains(err.Error(), "on a Mac") {
		t.Fatalf("SetAutoMode on Mac = %v, want on a Mac refusal", err)
	}
	if err := SetAutoMode(dir, "iPad", true); err == nil || !strings.Contains(err.Error(), "/manager") {
		t.Fatalf("SetAutoMode on board-only = %v, want /manager refusal", err)
	}
	if err := SetAutoMode(dir, "iPhone", true); err != nil {
		t.Fatalf("SetAutoMode iPhone on: %v", err)
	}
	devs, err := Devices(dir)
	if err != nil {
		t.Fatal(err)
	}
	var phoneHas bool
	for _, d := range devs {
		if d.Device == "iPhone" && d.AutoMode {
			phoneHas = true
		}
	}
	if !phoneHas {
		t.Fatalf("expected iPhone to have AutoMode=true in %+v", devs)
	}

	st := auto.OpenDir(t.TempDir())
	makeHandler := func(a *Auth) http.Handler {
		return Handler(Config{
			Version:              "test",
			Now:                  func() time.Time { return now },
			Guard:                a.SessionWithScope(ScopeBoard, true),
			ManagerGuard:         a.SessionWithScope(ScopeManager, false),
			ManagerSendGuard:     a.SessionWithScope(ScopeManager, false),
			AutoModeEnableGuard:  a.AutoModeEnableGuard(),
			AutoModeDisableGuard: a.BrowserSessionWithScope(ScopeManager, false),
			MayEnableAutoMode:    a.MayEnableAutoMode,
			ManagerAutoMode: func() (auto.Status, error) {
				return st.Status(now)
			},
			ManagerAutoModeAudit: func(filter string, limit int) (AutoModeAuditResponse, error) {
				entries, total, err := st.ReadAudit(filter, limit)
				return AutoModeAuditResponse{Entries: entries, Total: total, Filter: filter}, err
			},
			ManagerAutoModeEnable: func(dur time.Duration, botID string, dev *openbot.Device) (auto.Status, error) {
				if _, err := st.Enable(dur, botID, "ui:"+dev.Label, now); err != nil {
					return auto.Status{}, err
				}
				return st.Status(now)
			},
			ManagerAutoModeDisable: func(dev *openbot.Device) (auto.Status, error) {
				if _, err := st.Disable("ui:"+dev.Label, now); err != nil {
					return auto.Status{}, err
				}
				return st.Status(now)
			},
			Pair: http.HandlerFunc(a.Pair),
		})
	}

	tailnetH := makeHandler(authTailnet)
	loopbackH := makeHandler(authLoopback)

	doReq := func(h http.Handler, method, path, body string, cookie *http.Cookie, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "100.64.0.1:8417"
		req.Header.Set("X-Dev-Page", "1")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Bearer token MUST be rejected for enable.
	if rec := doReq(tailnetH, http.MethodPost, "/v1/manager/auto-mode/on", `{"duration":"30m","bot_id":"bot-1"}`, nil, phoneBearer); rec.Code != http.StatusForbidden {
		t.Fatalf("enable with bearer = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Bearer + cookie together MUST also be rejected.
	if rec := doReq(tailnetH, http.MethodPost, "/v1/manager/auto-mode/on", `{"duration":"30m","bot_id":"bot-1"}`, phoneCookie, phoneBearer); rec.Code != http.StatusForbidden {
		t.Fatalf("enable with cookie+bearer = %d %s, want 403", rec.Code, rec.Body.String())
	}
	// Loopback (Mac) MUST be rejected for enable even with phone cookie.
	if rec := doReq(loopbackH, http.MethodPost, "/v1/manager/auto-mode/on", `{"duration":"30m","bot_id":"bot-1"}`, phoneCookie, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("enable on loopback = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// Non-Mac phone cookie on Tailnet enables Auto Mode!
	if rec := doReq(tailnetH, http.MethodPost, "/v1/manager/auto-mode/on", `{"duration":"30m","bot_id":"bot-1"}`, phoneCookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("enable on tailnet phone = %d %s, want 200", rec.Code, rec.Body.String())
	}

	// Mac browser on loopback CAN read status and CAN disable Auto Mode!
	rec := doReq(loopbackH, http.MethodGet, "/v1/manager/auto-mode", "", macCookie, "")
	var getResp struct {
		auto.Status
		MayEnable bool `json:"may_enable"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &getResp) != nil || !getResp.Active || getResp.MayEnable {
		t.Fatalf("GET auto-mode from Mac = %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(loopbackH, http.MethodPost, "/v1/manager/auto-mode/off", `{}`, macCookie, "")
	var offResp auto.Status
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &offResp) != nil || offResp.Active {
		t.Fatalf("POST auto-mode/off from Mac = %d %s, want 200 active=false", rec.Code, rec.Body.String())
	}

	// Audit endpoint works and returns JSON list.
	rec = doReq(loopbackH, http.MethodGet, "/v1/manager/auto-mode/audit?filter=stopped", "", macCookie, "")
	var audResp AutoModeAuditResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &audResp) != nil || audResp.Total != 0 {
		t.Fatalf("GET audit = %d %s", rec.Code, rec.Body.String())
	}
}
