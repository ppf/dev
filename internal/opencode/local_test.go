package opencode

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalWorker(t *testing.T) {
	if l, err := LoadLocal("gemini"); err != nil || l != nil {
		t.Fatal(l, err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"data":[{"id":"test"}]}`)
	}))
	defer s.Close()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := configPathForTest(t)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("[opencode_local]\nbase_url=%q\nmodel='test'\ncontext=100\noutput=20\n", s.URL+"/v1")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLocal("local/other"); err == nil {
		t.Fatal("model mismatch accepted")
	}
	l, err := LoadLocal("local/test")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	env, err := l.environment()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", `"small_model":"local/test"`, `"share":"disabled"`, `"autoupdate":false`, `"context":100`, `"output":20`, s.URL + "/v1"} {
		if !strings.Contains(strings.Join(env, "\n"), want) {
			t.Errorf("missing %s", want)
		}
	}
	l.Model = "missing"
	if err := l.Probe(t.Context()); err == nil {
		t.Fatal("missing model accepted")
	}
	s.Close()
	if err := l.Probe(t.Context()); err == nil {
		t.Fatal("offline server accepted")
	}
}

func TestLocalBaseURL(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := configPathForTest(t)
	if err != nil {
		t.Fatal(err)
	}
	for base, ok := range map[string]bool{
		"http://127.0.0.1:8000/v1": true, "http://[::1]:8000/v1": true,
		"http://192.168.1.20:8000/v1": false, "http://10.0.0.5:8000/v1": false, "http://0.0.0.0:8000/v1": false,
		"http://localhost:8000/v1": false, "http://model.example:8000/v1": false,
		"https://127.0.0.1:8000/v1": false, "http://user:pass@127.0.0.1:8000/v1": false, "http://user@127.0.0.1:8000/v1": false,
		"http://127.0.0.1:8000/v1?key=x": false, "http://127.0.0.1:8000/v1#x": false, "127.0.0.1:8000/v1": false, "": false,
	} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf("[opencode_local]\nbase_url=%q\nmodel='test'\ncontext=100\noutput=20\n", base)), 0600); err != nil {
			t.Fatal(err)
		}
		l, err := LoadLocal("local/test")
		if ok && (err != nil || l.BaseURL != base) {
			t.Errorf("%q refused: %v", base, err)
		}
		if !ok && err == nil {
			t.Errorf("%q accepted", base)
		}
	}
}

func configPathForTest(t *testing.T) (string, error) {
	t.Helper()
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "dev")
	return filepath.Join(dir, "projects.toml"), os.MkdirAll(dir, 0700)
}
