package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/todo"
)

func TestManagerDecisionsEndpoints(t *testing.T) {
	var gotQuery ManagerDecisionsQuery
	var gotRate struct {
		project, verdict, whyNot, pick string
		seq                            uint64
		device                         *openbot.Device
	}

	rateGuardHit := false
	cfg := Config{
		Now:   func() time.Time { return time.Unix(1700000000, 0) },
		Lists: func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil },
		Guard: TestGuard,
		ManagerRateGuard: func(next http.Handler) http.Handler {
			return TestGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rateGuardHit = true
				next.ServeHTTP(w, r)
			}))
		},
		Pair: http.NotFoundHandler(),
		ManagerDecisions: func(q ManagerDecisionsQuery) (ManagerDecisionsResponse, error) {
			gotQuery = q
			return ManagerDecisionsResponse{
				Decisions: []todo.DecisionRecord{
					{
						Project:     "dev",
						Seq:         4,
						Question:    "Ship it?",
						Pick:        "Yes",
						Knew:        "tests green",
						Why:         "ready",
						Basis:       "release rule",
						Unless:      "CI red",
						Overrulable: true,
					},
				},
				Total:   1,
				Unrated: 1,
			}, nil
		},
		ManagerRateDecision: func(project string, seq uint64, verdict, whyNot, pick string, device *openbot.Device) (ManagerDecisionRateResult, error) {
			gotRate.project, gotRate.seq, gotRate.verdict, gotRate.whyNot, gotRate.pick, gotRate.device = project, seq, verdict, whyNot, pick, device
			if verdict == "bad" {
				return ManagerDecisionRateResult{}, Refused{Code: http.StatusBadRequest, Err: errors.New("verdict must be agree or disagree")}
			}
			return ManagerDecisionRateResult{
				OK:      true,
				Project: project,
				Seq:     seq,
				Rating:  &todo.DecisionRating{Seq: 5, Verdict: verdict, WhyNot: whyNot, Pick: pick, Via: "web"},
				Message: "rated",
			}, nil
		},
	}
	h := Handler(cfg)

	// GET /v1/manager/decisions parses query params cleanly.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/decisions?project=dev&days=7&unrated=1&answers=true&limit=25", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/manager/decisions status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if gotQuery.Project != "dev" || gotQuery.Days != 7 || !gotQuery.Unrated || !gotQuery.IncludeAnswers || gotQuery.Limit != 25 {
		t.Fatalf("unexpected query parsed: %+v", gotQuery)
	}
	var decResp ManagerDecisionsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &decResp); err != nil {
		t.Fatalf("decode decisions response: %v", err)
	}
	if len(decResp.Decisions) != 1 || decResp.Decisions[0].Knew != "tests green" || decResp.Unrated != 1 {
		t.Fatalf("unexpected decisions response: %+v", decResp)
	}

	// GET /v1/manager/decisions/rate returns 405 POST only.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/decisions/rate", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/manager/decisions/rate status = %d, want 405", rec.Code)
	}

	// POST without X-Dev-Page is refused (403).
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/decisions/rate", bytes.NewBufferString(`{"project":"dev","seq":4,"verdict":"agree"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST without X-Dev-Page status = %d, want 403", rec.Code)
	}

	// POST with missing fields returns 400.
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/decisions/rate", bytes.NewBufferString(`{"project":"dev","seq":0,"verdict":"agree"}`))
	req.Header.Set("X-Dev-Page", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST with seq=0 status = %d, want 400", rec.Code)
	}

	// Valid POST passes through ManagerRateGuard and forwards paired device + fields.
	rateGuardHit = false
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/decisions/rate", bytes.NewBufferString(`{"project":"dev","seq":4,"verdict":"disagree","why_not":"too risky","pick":"No"}`))
	req.Header.Set("X-Dev-Page", "1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid POST status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if !rateGuardHit {
		t.Fatalf("ManagerRateGuard was not invoked")
	}
	if gotRate.project != "dev" || gotRate.seq != 4 || gotRate.verdict != "disagree" || gotRate.whyNot != "too risky" || gotRate.pick != "No" || gotRate.device == nil || gotRate.device.ID != TestDeviceID {
		t.Fatalf("unexpected rate args: %+v", gotRate)
	}
}
