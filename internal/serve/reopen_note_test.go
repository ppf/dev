package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/openbot"
)

func TestReview1136_Finding3_WebReopenReturnsAlreadySentNote(t *testing.T) {
	cfg := Config{
		ReopenNote: func(boss string, id int, text string, _ *openbot.Device) (string, error) {
			if boss != "manager" || id != 7 || text != "Hand on to boss-synth: ship" {
				t.Fatalf("unexpected args: %q %d %q", boss, id, text)
			}
			return "already sent to boss-synth; stop note queued", nil
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/reopen", strings.NewReader(`{"boss":"manager","id":7,"text":"Hand on to boss-synth: ship"}`))
	w := httptest.NewRecorder()
	cfg.reopen(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("json: %v", err)
	}
	if ok, _ := resp["ok"].(bool); !ok {
		t.Fatalf("ok = %v, want true", resp["ok"])
	}
	if note, _ := resp["note"].(string); !strings.Contains(note, "already sent to boss-synth") {
		t.Fatalf("note = %q, want 'already sent to boss-synth'", note)
	}
}
