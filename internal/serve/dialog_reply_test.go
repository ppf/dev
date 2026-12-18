package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/openbot"
)

func TestDialogReplyRoute(t *testing.T) {
	const ok = `{"session":"w","nonce":"n","key":"k","command_sha256":"s","option":2,"confirmed":true}`
	paired := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), pairedDeviceKey{}, &openbot.Device{ID: "1", Label: "iPhone"})))
		})
	}
	open := func(next http.Handler) http.Handler { return next }
	for _, tt := range []struct {
		name   string
		guard  func(http.Handler) http.Handler
		body   string
		result string
		code   int
		calls  int
	}{
		{"sent", paired, ok, ReplySent, http.StatusOK, 1},
		{"stays open", paired, ok, ReplyOpen, http.StatusOK, 1},
		{"changed", paired, ok, ReplyChanged, http.StatusConflict, 1},
		{"gone", paired, ok, ReplyGone, http.StatusConflict, 1},
		{"the test server's device", TestGuard, ok, ReplySent, http.StatusForbidden, 0},
		{"no device", open, ok, ReplySent, http.StatusForbidden, 0},
		{"no guard set", nil, ok, ReplySent, http.StatusForbidden, 0},
		{"no nonce", paired, `{"session":"w","key":"k","option":1}`, ReplySent, http.StatusBadRequest, 0},
		{"no key", paired, `{"session":"w","nonce":"n","option":1}`, ReplySent, http.StatusBadRequest, 0},
		{"no option", paired, `{"session":"w","nonce":"n","key":"k"}`, ReplySent, http.StatusBadRequest, 0},
	} {
		calls := 0
		h := Handler(Config{Guard: paired, Pair: http.NotFoundHandler(), AnswersGuard: tt.guard,
			ManagerDialogReply: func(r DialogReply, d *openbot.Device, _ func() bool) (DialogReplyResult, error) {
				calls++
				if r.Option != 2 || !r.Confirmed || d.Label != "iPhone" {
					t.Errorf("%s: got %+v from %+v", tt.name, r, d)
				}
				return DialogReplyResult{Result: tt.result}, nil
			}})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1/v1/manager/dialogs/reply", strings.NewReader(tt.body))
		r.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.code || calls != tt.calls || calls > 0 && !strings.Contains(w.Body.String(), `"result": "`+tt.result+`"`) {
			t.Errorf("%s: %d, %d calls, %s", tt.name, w.Code, calls, w.Body)
		}
	}
}

// Home cut between an option's label and its wrapped rest is shortened too for a device without the right.
func TestDialogOptionScrubbedWhole(t *testing.T) {
	d := LiveDialog{Options: []LiveDialogOption{{Label: "Yes, allow rm /Users/an", Desc: "na/x\nfor good"}, {Label: "No"}}}
	d.scrub(func(s string) string { return strings.ReplaceAll(s, "/Users/an\nna", "~\n") })
	if y, n := d.Options[0], d.Options[1]; y.Label != "Yes, allow rm ~" || y.Desc != "/x\nfor good" || n.Label != "No" || n.Desc != "" {
		t.Errorf("got %+v", d.Options)
	}
}

// A list the Mac read only part of is given with a mark, one it couldn't read at all as an error.
func TestManagerDialogsUnread(t *testing.T) {
	for _, tt := range []struct {
		name    string
		dialogs []LiveDialog
		err     error
		code    int
		unread  string
	}{
		{"read", []LiveDialog{{Session: "w"}}, nil, http.StatusOK, ""},
		{"in part", []LiveDialog{{Session: "w"}}, errors.New("boom"), http.StatusOK, "1"},
		{"not at all", nil, errors.New("boom"), http.StatusInternalServerError, ""},
	} {
		w := httptest.NewRecorder()
		Config{ManagerDialogs: func() ([]LiveDialog, error) { return tt.dialogs, tt.err }}.managerDialogs(w, httptest.NewRequest(http.MethodGet, "/v1/manager/dialogs", nil))
		if w.Code != tt.code || w.Header().Get(unreadHeader) != tt.unread || strings.Contains(w.Body.String(), `"session": "w"`) != (len(tt.dialogs) > 0) {
			t.Errorf("%s: %d, unread %q, %s", tt.name, w.Code, w.Header().Get(unreadHeader), w.Body)
		}
	}
}

// Where the answer is given is said only to a device that can give it there.
func TestManagerDialogsAnswerOn(t *testing.T) {
	list := func() ([]LiveDialog, error) {
		return []LiveDialog{{Session: "manager", ReadOnly: true, AnswerOn: []string{"w"}}, {Session: "w"}}, nil
	}
	for _, may := range []bool{true, false} {
		w := httptest.NewRecorder()
		Config{ManagerDialogs: list, MayAnswerDialogs: func(*http.Request) bool { return may }}.managerDialogs(w, httptest.NewRequest(http.MethodGet, "/v1/manager/dialogs", nil))
		var got []LiveDialog
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 2 {
			t.Fatalf("may %v: %v, %s", may, err, w.Body)
		}
		if (len(got[0].AnswerOn) == 1) != may || got[1].ReadOnly == may || got[1].NoRight == may {
			t.Errorf("may %v: %+v", may, got)
		}
	}
}
