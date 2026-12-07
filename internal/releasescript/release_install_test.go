package releasescript

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func gitRepoWithTag(t *testing.T, tag string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"}, {"tag", tag}} {
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func run(t *testing.T, remote, proxy, version string, env ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", "../../scripts/release-install.sh", version)
	cmd.Env = append(os.Environ(), "RELEASE_REMOTE="+remote, "RELEASE_PROXY="+proxy, "RELEASE_SUMDB="+proxy+"/sum", "RELEASE_POLL_INTERVAL=1", "RELEASE_POLL_TIMEOUT=3")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func TestReleaseGoProxy(t *testing.T) {
	remote := gitRepoWithTag(t, "v1.2.3")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/github.com/ppf/dev/@v/v1.2.3.info", "/github.com/ppf/dev/@v/v1.2.3.mod", "/github.com/ppf/dev/@v/v1.2.3.zip":
			hits.Add(1)
		case "/sum@v1.2.3":
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, proxy := range []string{srv.URL + ",direct", srv.URL + "|off", " , " + srv.URL + " |off", "direct", "off"} {
		t.Run(proxy, func(t *testing.T) {
			hits.Store(0)
			out, code := run(t, remote, srv.URL, "v1.2.3", "RELEASE_PROXY=", "GOPROXY="+proxy, "HTTPS_PROXY=http://127.0.0.1:1")
			want := int32(3)
			if proxy == "direct" || proxy == "off" {
				want = 0
				if !strings.Contains(out, "skipping proxy") || !strings.Contains(out, "sumdb serves") || strings.Contains(out, "safe to export/install") {
					t.Errorf("want checksum result and proxy skip, got: %s", out)
				}
			}
			if code != 0 || hits.Load() != want {
				t.Errorf("exit %d, proxy hits %d, want %d: %s", code, hits.Load(), want, out)
			}
		})
	}
	redirect := httptest.NewServer(http.RedirectHandler(srv.URL+"/sum@v1.2.3", http.StatusFound))
	defer redirect.Close()
	if out, code := run(t, remote, srv.URL, "v1.2.3", "RELEASE_PROXY=", "GOPROXY="+redirect.URL); code != 0 {
		t.Errorf("redirecting proxy: exit %d: %s", code, out)
	}
	for _, interval := range []string{"0.5", "08"} {
		if out, code := run(t, remote, srv.URL, "v1.2.3", "RELEASE_POLL_INTERVAL="+interval); code != 2 {
			t.Errorf("interval %s: exit %d, want 2: %s", interval, code, out)
		}
	}
	dir := t.TempDir()
	mod := filepath.Join(dir, "github.com/ppf/dev/@v")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".info", ".mod", ".zip"} {
		if err := os.WriteFile(filepath.Join(mod, "v1.2.3"+suffix), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fileProxy := url.URL{Scheme: "file", Path: dir}
	if out, code := run(t, remote, srv.URL, "v1.2.3", "RELEASE_PROXY=", "GOPROXY="+fileProxy.String()); code != 0 {
		t.Errorf("file proxy: exit %d: %s", code, out)
	}
}

func TestReleasePollDeadline(t *testing.T) {
	remote := gitRepoWithTag(t, "v1.2.3")
	for _, tt := range []struct {
		name string
		http.Handler
	}{
		{"sleep", http.NotFoundHandler()},
		{"curl", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(6 * time.Second):
			}
		})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.Handler)
			defer srv.Close()
			start := time.Now()
			out, code := run(t, remote, srv.URL, "v1.2.3", "RELEASE_POLL_TIMEOUT=2", "RELEASE_POLL_INTERVAL=30")
			if elapsed := time.Since(start); elapsed > 5*time.Second || code != 1 || !strings.Contains(out, "still not serving") {
				t.Errorf("timeout took %v, exit %d: %s", elapsed, code, out)
			}
		})
	}
}

func TestReleaseProxyTimeoutOffersDirect(t *testing.T) {
	remote := gitRepoWithTag(t, "v1.2.3")
	proxy := httptest.NewServer(http.NotFoundHandler())
	defer proxy.Close()
	bin := t.TempDir()
	marker := filepath.Join(bin, "go-ran")
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\ntouch \"$GO_MARKER\"\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := run(t, remote, proxy.URL, "v1.2.3", "RELEASE_POLL_TIMEOUT=1", "PATH="+bin+":"+os.Getenv("PATH"), "GO_MARKER="+marker)
	if code != 1 || !strings.Contains(out, "GOPROXY=direct go install github.com/ppf/dev@v1.2.3") {
		t.Errorf("exit %d, want a failed poll with a direct install suggestion: %s", code, out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("direct install must only be printed, go invocation marker: %v", err)
	}
}

func TestReleaseInstall(t *testing.T) {
	remote := gitRepoWithTag(t, "v1.2.3")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sum") || hits.Add(1) > 1 {
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	if out, code := run(t, remote, srv.URL, "v1.2.3"); code != 0 {
		t.Errorf("404 then 200: exit %d\n%s", code, out)
	}
	if out, code := run(t, remote, srv.URL, "bad"); code != 2 {
		t.Errorf("bad version: exit %d\n%s", code, out)
	}
	if out, code := run(t, remote, srv.URL, "v9.9.9"); code != 1 || !strings.Contains(out, "push the tag first") {
		t.Errorf("missing tag: exit %d\n%s", code, out)
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	defer dead.Close()
	if out, code := run(t, remote, dead.URL, "v1.2.3"); code != 1 || !strings.Contains(out, "still not serving") {
		t.Errorf("cached 404: exit %d\n%s", code, out)
	}
}
