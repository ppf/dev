package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/opencode"
)

// A local worker's start sends the local model's rules, not the plan's alone, and writes to the log why the
// worker can't read its own command output when OpenCode names another project.
func TestNewOpenCodeSessionLocal(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	var sent []opencode.Rule
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/session" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		var got struct {
			Permissions []opencode.Rule `json:"permissions"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		sent = got.Permissions
		fmt.Fprint(w, `{"data":{"id":"ses_new","projectID":"other"}}`)
	}))
	defer srv.Close()
	api := opencode.NewFor(opencode.Service{URL: srv.URL, Password: "pw"})

	id, logErr, err := newOpenCodeSession(api, "%7", "dev-x", dir, "local/test")
	if id != "ses_new" || logErr != nil || err != nil {
		t.Fatalf("newOpenCodeSession = %q, %v, %v", id, logErr, err)
	}
	if want := opencode.RulesFor("local/test", dir, ""); len(sent) != len(want) || len(sent) <= len(opencode.Rules()) {
		t.Errorf("%d rules sent, want the local model's %d (the plan's alone are %d)", len(sent), len(want), len(opencode.Rules()))
	}
	log, err := os.ReadFile(filepath.Join(state, "dev", openCodeLog))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"%7 ses_new: ", "asks before it reads its own command output", `OpenCode "other"`} {
		if !strings.Contains(string(log), want) {
			t.Errorf("log %q lacks %q", log, want)
		}
	}
}
