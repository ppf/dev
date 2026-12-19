package web

import (
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"strings"
	"testing"
)

// embedded is each of the page's files by its served path, / for index.html.
func embedded(t *testing.T) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := fs.WalkDir(static, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(static, p)
		served := strings.TrimPrefix(p, "static")
		if served == "/index.html" {
			served = "/"
		}
		files[served] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 3 {
		t.Fatalf("%d embedded files, want index.html, app.css and app.js at least", len(files))
	}
	return files
}

func TestHandlerServesEachFile(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	for p, want := range embedded(t) {
		res, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		if err == nil {
			err = res.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		typ, ok := types[path.Ext(p)]
		if !ok {
			typ = "text/html; charset=utf-8"
		}
		if res.Header.Get("Content-Security-Policy") != csp {
			t.Errorf("%s: no Content-Security-Policy", p)
		}
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != typ || string(body) != string(want) {
			t.Errorf("%s: %d %q (%d bytes), want 200 %q (%d bytes)", p, res.StatusCode, res.Header.Get("Content-Type"), len(body), typ, len(want))
		}
	}
}

// comment is an HTML or block comment, or a line that is a // comment.
var comment = regexp.MustCompile(`(?s)<!--.*?-->|/\*.*?\*/|(?m)^\s*//[^\n]*`)

// external is a URL to another host: a scheme, or // where a URL starts.
var external = regexp.MustCompile("(?i)\\b(?:https?|wss?):|[\"'`(=]//|@import")

func TestNoExternalURL(t *testing.T) {
	for p, b := range embedded(t) {
		// The fonts, their licence and the icon are no code: the URLs in them (the OFL's) request nothing
		if ext := path.Ext(p); ext == ".woff2" || ext == ".txt" || ext == ".ico" {
			continue
		}
		// nor does an SVG's namespace
		code := strings.ReplaceAll(string(b), `xmlns="http://www.w3.org/2000/svg"`, "")
		if bad := external.FindString(comment.ReplaceAllString(code, "")); bad != "" {
			t.Errorf("%s has %q: the page makes no request outside the Mac it came from", p, bad)
		}
	}
	for _, s := range []string{`<script src="https://x">`, "fetch(`//x`)", `<img src=//x>`, `new WebSocket('wss://x')`} {
		if !external.MatchString(s) {
			t.Errorf("external misses %s", s)
		}
	}
}

func TestNoDirectoryListing(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	res, err := http.Get(srv.URL + "/fonts/")
	if err != nil {
		t.Fatal(err)
	}
	if err := res.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("/fonts/: %d, want 404", res.StatusCode)
	}
}

func TestManagerRouteAndAssets(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()

	res, err := http.Get(srv.URL + "/manager")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(res.Body)
	if closeErr := res.Body.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /manager status = %d, want 200", res.StatusCode)
	}
	if res.Header.Get("Content-Security-Policy") != csp {
		t.Fatalf("GET /manager CSP = %q, want %q", res.Header.Get("Content-Security-Policy"), csp)
	}
	if !strings.Contains(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET /manager Content-Type = %q", res.Header.Get("Content-Type"))
	}
	html := string(body)
	if md, page := strings.Index(html, `<script src="markdown.js">`), strings.Index(html, `<script src="manager.js">`); md < 0 || page < md {
		t.Errorf("GET /manager loads markdown.js at %d, manager.js at %d, want markdown.js first", md, page)
	}
	for _, wantID := range []string{`id="state-pill"`, `id="dialogs-list"`, `id="questions-list"`, `id="feed"`, `id="composer"`, `id="queue-bar"`, `id="queue-count"`, `id="queue-reason"`, `id="queue-clear-all"`, `id="queue-list"`, `id="attach-btn"`, `id="attach-strip"`, `id="attach-count"`, `id="mic-btn"`, `id="mic-label"`, `id="file-input"`, `id="banner-close"`, `id="img-marker-svg"`, `id="img-zoom-svg"`, `id="img-expired-svg"`, `id="lightbox"`, `id="lb-close"`, `id="lb-img"`, `id="lb-prev"`, `id="lb-next"`, `id="lb-counter"`, `id="pair-card"`, `id="board-toggle"`, `id="board-pane"`, `id="board-frame"`, `id="limits"`, `id="limits-line"`, `id="limits-rows"`, `id="test-banner"`, `id="test-badge"`, `id="decisions-inbox"`, `id="decisions-inbox-list"`, `id="decisions-filter-unrated"`, `id="decisions-filter-all"`, `id="decisions-show-all"`, `id="decisions-policy"`, `id="decisions-inbox-chip"`} {
		if !strings.Contains(html, wantID) {
			t.Errorf("GET /manager missing %s", wantID)
		}
	}
	if strings.Contains(html, `id="handoffs-bar"`) {
		t.Errorf("GET /manager still contains removed main-chat id=\"handoffs-bar\"")
	}
	for _, asset := range []struct {
		path string
		typ  string
	}{
		{"/manager.css", "text/css; charset=utf-8"},
		{"/markdown.js", "text/javascript; charset=utf-8"},
		{"/manager.js", "text/javascript; charset=utf-8"},
	} {
		ar, err := http.Get(srv.URL + asset.path)
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, _ := io.ReadAll(ar.Body)
		_ = ar.Body.Close()
		if ar.StatusCode != http.StatusOK || ar.Header.Get("Content-Type") != asset.typ {
			t.Errorf("%s: status=%d typ=%q", asset.path, ar.StatusCode, ar.Header.Get("Content-Type"))
		}
		if asset.path == "/manager.css" {
			css := string(bodyBytes)
			for _, wantRule := range []string{`.btn.danger`, `.btn.good`, `.decision-actions .btn`, `.queue-bar`, `.queue-head`, `.queue-item`, `.queue-cancel`, `.queue-clear-all`, `.msg-img-grid`, `.msg-thumb`, `.msg-img-expired`, `.queue-thumbs`, `.queue-thumb`, `.lightbox`, `.lb-close`, `white-space: nowrap;`, `flex-shrink: 0;`, `.mic-btn`, `.mic-btn.is-recording`, `.mic-btn.is-transcribing`} {
				if !strings.Contains(css, wantRule) {
					t.Errorf("/manager.css missing %q", wantRule)
				}
			}
		}
	}
}

func TestManifest(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	res, err := http.Get(srv.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	err = json.NewDecoder(res.Body).Decode(&m)
	if cerr := res.Body.Close(); err == nil {
		err = cerr
	}
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("%d %q, want 200 application/manifest+json", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"display": "standalone", "start_url": "/manager", "scope": "/"} {
		if m[k] != want {
			t.Errorf("%s: %q, want %q", k, m[k], want)
		}
	}
	page, err := fs.ReadFile(static, "static/manager.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), `<link rel="manifest" href="manifest.webmanifest">`) {
		t.Error("manager.html doesn't link the manifest")
	}
}
