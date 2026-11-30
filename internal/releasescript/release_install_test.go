package releasescript

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func gitRepoWithTag(t *testing.T, tag string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"}, {"tag", tag}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func run(t *testing.T, remote, proxy, version string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", "../../scripts/release-install.sh", version)
	cmd.Env = append(os.Environ(), "RELEASE_REMOTE="+remote, "RELEASE_PROXY="+proxy, "RELEASE_SUMDB="+proxy+"/sum", "RELEASE_POLL_INTERVAL=1", "RELEASE_POLL_TIMEOUT=3")
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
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
