package serve

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

func TestManagerRulesEndpoint(t *testing.T) {
	var asked []string
	answer := func(string) (ManagerRulesResponse, error) { return ManagerRulesResponse{}, nil }
	guarded := 0
	cfg := Config{
		Guard: TestGuard,
		ManagerGuard: func(next http.Handler) http.Handler {
			return TestGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				guarded++
				next.ServeHTTP(w, r)
			}))
		},
		Pair: http.NotFoundHandler(),
		ManagerRules: func(project string) (ManagerRulesResponse, error) {
			asked = append(asked, project)
			return answer(project)
		},
	}
	get := func(h http.Handler, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417"+path, nil))
		return rec
	}
	h := Handler(cfg)

	rec := get(h, "/v1/manager/rules")
	if rec.Code != http.StatusOK || strings.Join(strings.Fields(rec.Body.String()), "") != `{"rules":[],"projects":[]}` {
		t.Fatalf("no rules: %d %s, want empty lists, never null", rec.Code, rec.Body)
	}
	if guarded != 1 {
		t.Fatalf("the manager guard ran %d times, want 1", guarded)
	}

	answer = func(string) (ManagerRulesResponse, error) {
		return ManagerRulesResponse{Rules: []ManagerRule{{Number: "7", Scope: "_all", State: "invalid"}}, Projects: []string{"shop"}, Damaged: true}, nil
	}
	rec = get(h, "/v1/manager/rules?project=%20shop%20")
	var got ManagerRulesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if asked[len(asked)-1] != "shop" || !got.Damaged || len(got.Rules) != 1 || got.Rules[0].Number != "7" || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("asked %q, got %+v", asked, got)
	}

	answer = func(string) (ManagerRulesResponse, error) {
		return ManagerRulesResponse{}, Refused{Code: http.StatusBadRequest, Err: errors.New("invalid project name")}
	}
	if rec = get(h, "/v1/manager/rules?project=.."); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid project name") {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body)
	}

	answer = func(string) (ManagerRulesResponse, error) {
		return ManagerRulesResponse{}, errors.New("read rules directory: open /home/someone/x: permission denied")
	}
	if rec = get(h, "/v1/manager/rules"); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "someone") {
		t.Fatalf("a failed read: %d %s, want 500 without the error's own words", rec.Code, rec.Body)
	}

	cfg.ManagerRules = nil
	if rec = get(Handler(cfg), "/v1/manager/rules"); rec.Code != http.StatusNotImplemented {
		t.Fatalf("not configured: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/rules", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST answered %d, want 405: the route only reads", rec.Code)
	}
}

func TestManagerWithdrawRuleEndpoint(t *testing.T) {
	type call struct {
		scope  string
		number string
		sha    string
		device *openbot.Device
	}
	var calls []call
	var answer error
	at := time.Date(2026, 12, 18, 19, 40, 5, 0, time.UTC)
	rated, read := 0, 0
	count := func(n *int) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return TestGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				*n++
				next.ServeHTTP(w, r)
			}))
		}
	}
	cfg := Config{
		Guard:            TestGuard,
		ManagerGuard:     count(&read),
		ManagerRateGuard: count(&rated),
		Pair:             http.NotFoundHandler(),
		ManagerRules:     func(string) (ManagerRulesResponse, error) { return ManagerRulesResponse{}, nil },
		ManagerWithdrawRule: func(scope, number, sha string, device *openbot.Device) (time.Time, error) {
			calls = append(calls, call{scope, number, sha, device})
			return at, answer
		},
	}
	h := Handler(cfg)
	send := func(h http.Handler, method, path, body string, header ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8417"+path, strings.NewReader(body))
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const path, body = "/v1/manager/rules/withdraw", `{"scope":"shop","number":"12","approved_sha256":"abc"}`

	rec := send(h, http.MethodPost, path, body, "X-Dev-Page", "1")
	if rec.Code != http.StatusOK || len(calls) != 1 || calls[0].scope != "shop" || calls[0].number != "12" || calls[0].sha != "abc" || calls[0].device == nil {
		t.Fatalf("a withdrawal: %d %s, calls %+v", rec.Code, rec.Body, calls)
	}
	if !strings.Contains(rec.Body.String(), `"withdrawn_at": "2026-12-18T19:40:05Z"`) {
		t.Fatalf("a withdrawal answers %s, want the record's own time", rec.Body)
	}
	if rated != 1 || read != 0 {
		t.Fatalf("the rates guard ran %d times and the reading guard %d, want 1 and 0", rated, read)
	}

	// Nothing reaches the store from another site, without the page's header, or without the whole rule the page showed
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"another site":   send(h, http.MethodPost, path, body, "X-Dev-Page", "1", "Origin", "http://evil.example"),
		"no page header": send(h, http.MethodPost, path, body),
		"no digest":      send(h, http.MethodPost, path, `{"scope":"shop","number":"12"}`, "X-Dev-Page", "1"),
		"no scope":       send(h, http.MethodPost, path, `{"number":"12","approved_sha256":"abc"}`, "X-Dev-Page", "1"),
		"no number":      send(h, http.MethodPost, path, `{"scope":"shop","approved_sha256":"abc"}`, "X-Dev-Page", "1"),
		"a JSON number":  send(h, http.MethodPost, path, `{"scope":"shop","number":12,"approved_sha256":"abc"}`, "X-Dev-Page", "1"),
		"no JSON":        send(h, http.MethodPost, path, `scope=shop`, "X-Dev-Page", "1"),
		"a GET":          send(h, http.MethodGet, path, "", "X-Dev-Page", "1"),
	} {
		if rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%s: %d %s, want a refusal", name, rec.Code, rec.Body)
		}
	}
	if len(calls) != 1 {
		t.Fatalf("refused requests reached the store: %+v", calls)
	}

	answer = Refused{Code: http.StatusConflict, Err: errors.New("the rule is no longer active")}
	if rec = send(h, http.MethodPost, path, body, "X-Dev-Page", "1"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "no longer active") {
		t.Fatalf("a rule changed meanwhile: %d %s", rec.Code, rec.Body)
	}
	answer = errors.New("open /home/someone/x: permission denied")
	if rec = send(h, http.MethodPost, path, body, "X-Dev-Page", "1"); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "someone") {
		t.Fatalf("a failed write: %d %s, want 500 without the error's own words", rec.Code, rec.Body)
	}

	cfg.ManagerWithdrawRule = nil
	if rec = send(Handler(cfg), http.MethodPost, path, body, "X-Dev-Page", "1"); rec.Code != http.StatusNotImplemented {
		t.Fatalf("not configured: %d", rec.Code)
	}
}

// The page reads rules and withdraws an approval. Approving stays in the terminal: no route does it.
func TestNoRouteApprovesARule(t *testing.T) {
	var fields []string
	for f := range reflect.TypeFor[Config]().Fields() {
		if f.Name == "ApprovalsOff" {
			continue
		}
		if strings.Contains(f.Name, "Rule") || strings.Contains(f.Name, "Approv") {
			fields = append(fields, f.Name)
		}
	}
	if got := strings.Join(fields, ","); got != "ManagerRules,ManagerWithdrawRule" {
		t.Fatalf("the server's calls on rules are %s: want one that reads and one that withdraws, and none that approves", got)
	}
	// Every route that writes under the rules, as the server registers them
	src, err := os.ReadFile("serve.go")
	if err != nil {
		t.Fatal(err)
	}
	var writes []string
	for _, m := range regexp.MustCompile(`mux\.Handle\("([A-Z]+ [^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		if strings.Contains(m[1], "/rules") && !strings.HasPrefix(m[1], "GET ") {
			writes = append(writes, m[1])
		}
	}
	if got := strings.Join(writes, ","); got != "POST /v1/manager/rules/withdraw" {
		t.Fatalf("the routes that write a rule are %q: want only the withdrawal", got)
	}
	h := Handler(Config{
		Guard: TestGuard, ManagerGuard: TestGuard, ManagerRateGuard: TestGuard, Pair: http.NotFoundHandler(),
		ManagerRules:        func(string) (ManagerRulesResponse, error) { return ManagerRulesResponse{}, nil },
		ManagerWithdrawRule: func(string, string, string, *openbot.Device) (time.Time, error) { return time.Time{}, nil },
	})
	for _, path := range []string{"/v1/manager/rules", "/v1/manager/rules/approve", "/v1/manager/rules/12/approve", "/v1/manager/rules/propose", "/v1/rules/approve"} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417"+path, strings.NewReader(`{"scope":"shop","number":"12","approved_sha256":"abc","sha256":"abc"}`))
		req.Header.Set("X-Dev-Page", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d %s, want no such route", path, rec.Code, rec.Body)
		}
	}
}
