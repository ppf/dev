package serve

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/openbot"
)

func TestManagerQueueRoutesAuthAndBehavior(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)
	auth := &Auth{Dir: dir, BindKind: Loopback, Now: func() time.Time { return now }}
	mgrGuard := func(next http.Handler) http.Handler {
		return SameOrigin(auth.SessionWithScope(ScopeManager, false)(next))
	}

	var removedID string
	var cleared bool
	h := Handler(Config{
		Version:          "v1",
		Now:              func() time.Time { return now },
		Lists:            func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil },
		Guard:            auth.SessionWithScope(ScopeBoard, true),
		ManagerGuard:     mgrGuard,
		ManagerSendGuard: mgrGuard,
		Pair:             http.HandlerFunc(auth.Pair),
		ManagerState: func() (ManagerState, error) {
			return ManagerState{
				Running: true,
				State:   "working",
				Queue: []ManagerQueueItem{
					{ID: "q-1", ClientMsgID: "m-1", TextPreview: "hello [image]", ImageCount: 1, EnqueuedAt: 1700000000, Position: 1},
				},
				QueueWaitReason: "working",
				StreamVersion:   "v-q1",
			}, nil
		},
		ManagerQueueRemove: func(id string, _ *openbot.Device) (ManagerQueueDeleteResult, error) {
			if id == "q-missing" {
				return ManagerQueueDeleteResult{}, Refused{Code: http.StatusNotFound, Err: errors.New("queued message not found")}
			}
			removedID = id
			return ManagerQueueDeleteResult{OK: true, ID: id, Removed: 1}, nil
		},
		ManagerQueueClear: func(_ *openbot.Device) (ManagerQueueDeleteResult, error) {
			cleared = true
			return ManagerQueueDeleteResult{OK: true, Removed: 2}, nil
		},
	})

	pairWith := func(scopes []string, name string) *http.Cookie {
		t.Helper()
		code, err := NewScopedCode(dir, scopes, now)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"`+name+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("pair %s: %d %s", name, w.Code, w.Body)
		}
		cookies := w.Result().Cookies()
		if len(cookies) == 0 {
			t.Fatalf("pair %s: no cookie", name)
		}
		return cookies[0]
	}

	boardCookie := pairWith([]string{ScopeBoard}, "board-only")
	mgrCookie := pairWith([]string{ScopeBoard, ScopeManager}, "mgr-phone")

	doReq := func(method, path string, cookie *http.Cookie, page bool, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8417"+path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if page {
			req.Header.Set("X-Dev-Page", "1")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Unauthenticated -> 401
	for _, p := range []string{"/v1/manager/queue/q-1", "/v1/manager/queue"} {
		if w := doReq(http.MethodDelete, p, nil, true, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("DELETE %s unauth = %d, want 401", p, w.Code)
		}
	}
	// Board-only scope -> 403
	for _, p := range []string{"/v1/manager/queue/q-1", "/v1/manager/queue"} {
		if w := doReq(http.MethodDelete, p, boardCookie, true, ""); w.Code != http.StatusForbidden {
			t.Errorf("DELETE %s board-only = %d, want 403", p, w.Code)
		}
	}
	// Missing X-Dev-Page: 1 -> 403
	for _, p := range []string{"/v1/manager/queue/q-1", "/v1/manager/queue"} {
		if w := doReq(http.MethodDelete, p, mgrCookie, false, ""); w.Code != http.StatusForbidden {
			t.Errorf("DELETE %s no X-Dev-Page = %d, want 403", p, w.Code)
		}
	}
	// Cross-origin -> 403
	for _, p := range []string{"/v1/manager/queue/q-1", "/v1/manager/queue"} {
		if w := doReq(http.MethodDelete, p, mgrCookie, true, "http://evil.example"); w.Code != http.StatusForbidden {
			t.Errorf("DELETE %s cross-origin = %d, want 403", p, w.Code)
		}
	}
	// GET -> 405 Allow: DELETE
	for _, p := range []string{"/v1/manager/queue", "/v1/manager/queue/q-1"} {
		if w := doReq(http.MethodGet, p, mgrCookie, false, ""); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodDelete {
			t.Errorf("GET %s = %d Allow=%q, want 405 DELETE", p, w.Code, w.Header().Get("Allow"))
		}
	}

	// Authorized DELETE /v1/manager/queue/{id} -> 200
	if w := doReq(http.MethodDelete, "/v1/manager/queue/q-1", mgrCookie, true, ""); w.Code != http.StatusOK || removedID != "q-1" {
		t.Fatalf("DELETE /v1/manager/queue/q-1 = %d %s (removedID=%q)", w.Code, w.Body, removedID)
	}
	// Missing ID -> 404
	if w := doReq(http.MethodDelete, "/v1/manager/queue/q-missing", mgrCookie, true, ""); w.Code != http.StatusNotFound {
		t.Fatalf("DELETE missing = %d %s, want 404", w.Code, w.Body)
	}
	// Authorized DELETE /v1/manager/queue -> 200
	if w := doReq(http.MethodDelete, "/v1/manager/queue", mgrCookie, true, ""); w.Code != http.StatusOK || !cleared {
		t.Fatalf("DELETE /v1/manager/queue = %d %s (cleared=%v)", w.Code, w.Body, cleared)
	}

	// GET /v1/manager/state exposes queue & queue_wait_reason without local image paths.
	w := doReq(http.MethodGet, "/v1/manager/state", mgrCookie, false, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/manager/state = %d %s", w.Code, w.Body)
	}
	var st ManagerState
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Queue) != 1 || st.Queue[0].ID != "q-1" || st.Queue[0].ImageCount != 1 || st.QueueWaitReason != "working" {
		t.Fatalf("manager state queue = %+v, wait_reason=%q", st.Queue, st.QueueWaitReason)
	}
}

func TestStreamVersionWithQueue(t *testing.T) {
	base := "base-v1"
	if got := StreamVersionWithQueue(base, nil, ""); got != base {
		t.Fatalf("empty queue changed base version: got %q, want %q", got, base)
	}

	q1 := []ManagerQueueItem{{ID: "q-1", ClientMsgID: "m-1", TextPreview: "one", ImageCount: 0, EnqueuedAt: 100, Position: 1}}
	q2 := []ManagerQueueItem{
		{ID: "q-1", ClientMsgID: "m-1", TextPreview: "one", ImageCount: 0, EnqueuedAt: 100, Position: 1},
		{ID: "q-2", ClientMsgID: "m-2", TextPreview: "two", ImageCount: 2, EnqueuedAt: 101, Position: 2},
	}

	vWorking := StreamVersionWithQueue(base, q1, "working")
	vDraft := StreamVersionWithQueue(base, q1, "terminal_draft")
	vDialog := StreamVersionWithQueue(base, q1, "dialog")
	vTwo := StreamVersionWithQueue(base, q2, "working")
	vEmpty := StreamVersionWithQueue(base, nil, "")

	seen := map[string]string{}
	for label, v := range map[string]string{
		"empty":   vEmpty,
		"working": vWorking,
		"draft":   vDraft,
		"dialog":  vDialog,
		"two":     vTwo,
	} {
		if prev, ok := seen[v]; ok {
			t.Errorf("StreamVersionWithQueue collision between %s and %s (%q)", prev, label, v)
		}
		seen[v] = label
	}
}
