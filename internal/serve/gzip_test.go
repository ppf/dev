package serve

import (
	"bufio"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/serve/web"
)

func gzGet(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417"+path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func unzip(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBoardGzip(t *testing.T) {
	now, l := time.Unix(1700000000, 0), lists
	h := handler(&now, &l)
	plain := gzGet(h, "/v1/board", nil)
	if plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("no Accept-Encoding got %q", plain.Header().Get("Content-Encoding"))
	}
	z := gzGet(h, "/v1/board", map[string]string{"Accept-Encoding": "gzip"})
	if z.Header().Get("Content-Encoding") != "gzip" || z.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("headers %v", z.Header())
	}
	if !strings.Contains(plain.Header().Get("Vary"), "Accept-Encoding") {
		t.Errorf("plain Vary %q", plain.Header().Get("Vary"))
	}
	if got := unzip(t, z); got != plain.Body.String() {
		t.Errorf("gzip body differs from plain:\n%s\n%s", got, plain.Body)
	}
	if z.Header().Get("ETag") != plain.Header().Get("ETag") {
		t.Errorf("ETag %q vs %q", z.Header().Get("ETag"), plain.Header().Get("ETag"))
	}
	if n := gzGet(h, "/v1/board", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": plain.Header().Get("ETag")}); n.Code != http.StatusNotModified || n.Body.Len() != 0 || n.Header().Get("Content-Encoding") != "" {
		t.Errorf("conditional: %d %q enc %q, want empty 304", n.Code, n.Body, n.Header().Get("Content-Encoding"))
	}
	for _, ae := range []string{"gzip;q=0", "gzip; Q=0.0", "identity", "br"} {
		if w := gzGet(h, "/v1/board", map[string]string{"Accept-Encoding": ae}); w.Header().Get("Content-Encoding") != "" {
			t.Errorf("Accept-Encoding %q got %q", ae, w.Header().Get("Content-Encoding"))
		}
	}
}

func TestAcceptsGzipQuality(t *testing.T) {
	for ae, want := range map[string]bool{"gzip;q=0.8": true, "gzip; q=1": true, "br, gzip": true, "GZIP": true, "gzip;Q=0": false, "gzip;q=0.0": false, "identity": false, "": false} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if ae != "" {
			r.Header.Set("Accept-Encoding", ae)
		}
		if got := acceptsGzip(r); got != want {
			t.Errorf("%q: %v, want %v", ae, got, want)
		}
	}
}

func TestGzipSkips(t *testing.T) {
	h := withGzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/png":
			w.Header().Set("Content-Type", "image/png")
		case "/206":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusPartialContent)
		case "/enc":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "br")
		}
		_, _ = w.Write([]byte("body"))
	}))
	for _, p := range []string{"/png", "/206", "/enc"} {
		w := gzGet(h, p, map[string]string{"Accept-Encoding": "gzip"})
		if got := w.Header().Get("Content-Encoding"); got == "gzip" || w.Body.String() != "body" {
			t.Errorf("%s: encoding %q body %q, want it untouched", p, got, w.Body)
		}
	}
	w := gzGet(h, "/x", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-1"})
	if w.Header().Get("Content-Encoding") != "" {
		t.Errorf("ranged request compressed")
	}
}

func TestGzipStrongETagWeakened(t *testing.T) {
	h := withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Content-Length", "4")
		_, _ = w.Write([]byte("body"))
	}))
	w := gzGet(h, "/", map[string]string{"Accept-Encoding": "gzip"})
	if w.Header().Get("ETag") != `W/"abc"` || w.Header().Get("Content-Length") != "" {
		t.Errorf("ETag %q Content-Length %q", w.Header().Get("ETag"), w.Header().Get("Content-Length"))
	}
}

// A page file is compressed and decodes to the plain one.
func TestPageGzip(t *testing.T) {
	h := Handler(Config{Guard: noGuard, Pair: http.NotFoundHandler(), Page: web.Handler()})
	plain := gzGet(h, "/app.js", nil)
	z := gzGet(h, "/app.js", map[string]string{"Accept-Encoding": "gzip"})
	zlen := z.Body.Len()
	if plain.Code != 200 || z.Header().Get("Content-Encoding") != "gzip" || unzip(t, z) != plain.Body.String() {
		t.Fatalf("app.js: plain %d, gzip %q", plain.Code, z.Header().Get("Content-Encoding"))
	}
	if zlen >= plain.Body.Len() {
		t.Errorf("gzip %d bytes, plain %d", zlen, plain.Body.Len())
	}
}

// The event stream isn't buffered: the first event arrives while the connection is open, with gzip offered.
func TestEventsNotCompressedAndFlushed(t *testing.T) {
	fast(t, time.Hour, time.Hour)
	now, l := time.Unix(1700000000, 0), lists
	srv := httptest.NewServer(handler(&now, &l))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/events?manager=0", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	tr := &http.Transport{DisableCompression: true, ResponseHeaderTimeout: 5 * time.Second}
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	if res.Header.Get("Content-Encoding") != "" || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream headers %v", res.Header)
	}
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(res.Body).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if !strings.HasPrefix(s, "event: board") {
			t.Errorf("first line %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first event not flushed")
	}
}

// A handler flushing before its first write still gets a labelled, decodable body.
func TestGzipFlushBeforeWrite(t *testing.T) {
	h := withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = http.NewResponseController(w).Flush()
		_, _ = w.Write([]byte(`{"a":1}`))
	}))
	w := gzGet(h, "/", map[string]string{"Accept-Encoding": "gzip"})
	if w.Result().Header.Get("Content-Encoding") != "gzip" || unzip(t, w) != `{"a":1}` {
		t.Errorf("encoding %q", w.Result().Header.Get("Content-Encoding"))
	}
}

// ResponseController deadlines (events, uploads) reach the real connection through the wrapper.
func TestGzipUnwrapDeadlines(t *testing.T) {
	errs := make(chan [2]error, 1)
	srv := httptest.NewServer(withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		errs <- [2]error{rc.SetReadDeadline(time.Now().Add(time.Minute)), rc.SetWriteDeadline(time.Now().Add(time.Minute))}
	})))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if e := <-errs; e[0] != nil || e[1] != nil {
		t.Errorf("deadlines through the wrapper: %v", e)
	}
}

// A flushed compressed chunk reaches the client before the handler ends.
func TestGzipFlushesChunk(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("first"))
		_ = http.NewResponseController(w).Flush()
		<-release
	})))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := (&http.Client{Transport: &http.Transport{DisableCompression: true, ResponseHeaderTimeout: 3 * time.Second}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	got := make(chan string, 1)
	go func() {
		zr, err := gzip.NewReader(res.Body)
		if err != nil {
			got <- err.Error()
			return
		}
		b := make([]byte, 5)
		_, _ = io.ReadFull(zr, b)
		got <- string(b)
	}()
	select {
	case s := <-got:
		if s != "first" {
			t.Errorf("chunk %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("flushed chunk held back")
	}
}

// HEAD and POST pass through untouched, so a HEAD's length matches the GET's and MaxBytesReader sees the real writer.
func TestGzipOnlyGet(t *testing.T) {
	h := withGzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("body"))
	}))
	for _, m := range []string{http.MethodHead, http.MethodPost} {
		r := httptest.NewRequest(m, "/", nil)
		r.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s compressed", m)
		}
	}
}
