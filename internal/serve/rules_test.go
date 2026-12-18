package serve

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
