package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeOpenCode is an opencode binary running script, in a state directory of the test's own.
func fakeOpenCode(t *testing.T, script string) (path, state string) {
	t.Helper()
	state = t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path = filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, state
}

// The server, not the TUI, reads Env's variables: they must win over the user's own values.
func TestStartServerEnv(t *testing.T) {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "OPENCODE_") {
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	dump := filepath.Join(t.TempDir(), "env")
	t.Setenv("DUMP", dump)
	t.Setenv("OPENCODE_DISABLE_CLAUDE_CODE", "0")
	t.Setenv("OPENCODE_CONFIG", "/home/me/opencode.json")
	t.Setenv("OPENCODE_CONFIG_DIR", "/home/me/opencode")
	t.Setenv("OPENCODE_DB", "/home/me/opencode.db")
	path, state := fakeOpenCode(t, `env > "$DUMP"; echo "args=$*" >> "$DUMP"; printf "server listening on http://127.0.0.1:42"; sleep 0.3; echo 42; exec sleep 60`)
	s, err := StartServer(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(s.PID, syscall.SIGKILL) })
	if s.URL != "http://127.0.0.1:4242" || s.Password == "" || s.PID == 0 {
		t.Errorf("StartServer = %+v", s)
	}
	data, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "OPENCODE_") || strings.HasPrefix(line, "args=") {
			got = append(got, strings.TrimSpace(line))
		}
	}
	slices.Sort(got)
	want := []string{
		"OPENCODE_CONFIG=",
		"OPENCODE_CONFIG_CONTENT=" + `{"instructions":["CLAUDE.md"]}`,
		"OPENCODE_CONFIG_DIR=" + filepath.Join(state, "dev", "opencode", "config"),
		"OPENCODE_DB=" + filepath.Join(state, "dev", "opencode", "opencode.db"),
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_DISABLE_CLAUDE_CODE_PROMPT=1",
		"OPENCODE_PASSWORD=" + s.Password,
		"args=serve --hostname 127.0.0.1 --port 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("server started with\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestStartServerFails(t *testing.T) {
	path, _ := fakeOpenCode(t, "echo no database >&2; exit 3")
	if _, err := StartServer(t.Context(), path); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Errorf("StartServer of a server that ended = %v, want its output", err)
	}
}

func TestStartServerCancelled(t *testing.T) {
	pid := filepath.Join(t.TempDir(), "pid")
	t.Setenv("PIDFILE", pid)
	path, _ := fakeOpenCode(t, `echo $$ > "$PIDFILE"; exec sleep 60`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := StartServer(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("StartServer = %v, want the context's error", err)
	}
	data, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); syscall.Kill(n, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the server still runs")
		}
	}
}

func TestSignedIn(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	reply, cold := `{"data":[{"id":"google","connections":[{}]},{"id":"google-ai-plan","connections":[]}]}`, true
	c := fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.URL.Path != "/api/integration" || r.URL.Query().Get("location[directory]") != "/a b" {
			t.Errorf("asked %s", r.URL)
		}
		if cold {
			cold = false
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(reply))
	})
	err := c.SignedIn("/a b")
	if err == nil || !strings.Contains(err.Error(), "OPENCODE_DB='"+filepath.Join(state, "dev", "opencode", "opencode.db")+"' opencode --standalone auth login google-ai-plan") {
		t.Errorf("not signed in: %v, want the sign-in command", err)
	}
	reply = `{"data":[{"id":"google-ai-plan","connections":[{}]}]}`
	cold = true
	if err := c.SignedIn("/a b"); err != nil {
		t.Errorf("signed in: %v", err)
	}
}

func TestService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if _, err := ReadService("ses_1"); err == nil || !strings.Contains(err.Error(), "start it again") {
		t.Errorf("no server recorded: %v", err)
	}
	old, newer := Service{URL: "http://127.0.0.1:1", Password: "p", PID: 1}, Service{URL: "http://127.0.0.1:2", Password: "q", PID: 2}
	for _, s := range []Service{old, newer} {
		if err := s.Save("ses_1"); err != nil {
			t.Fatal(err)
		}
	}
	path, err := serviceFile("ses_1")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("service file: %v, %v, want mode 0600", info, err)
	}
	// The bridge of the TUI before must leave the server of the one after
	if err := old.Forget("ses_1"); err != nil {
		t.Error(err)
	}
	if s, err := ReadService("ses_1"); err != nil || s != newer {
		t.Errorf("ReadService = %+v, %v, want %+v", s, err, newer)
	}
	if err := newer.Forget("ses_1"); err != nil {
		t.Error(err)
	}
	if _, err := ReadService("ses_1"); err == nil {
		t.Error("ReadService after Forget: no error")
	}
}

func TestStop(t *testing.T) {
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); r.URL.Path != "/api/info" || password != "pw" {
			http.Error(w, "{}", http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"pid":%d}`, child.Process.Pid)
	}))
	defer srv.Close()
	if err := (Service{URL: srv.URL, Password: "pw", PID: child.Process.Pid + 1}).Stop(); err == nil {
		t.Error("Stop of a server whose port another process took: no error")
	}
	if err := (Service{URL: srv.URL, Password: "pw", PID: child.Process.Pid}).Stop(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil || !strings.Contains(err.Error(), "terminated") {
		t.Errorf("server after Stop: %v, want it terminated", err)
	}
	srv.Close()
	if err := (Service{URL: srv.URL, Password: "pw", PID: child.Process.Pid}).Stop(); err != nil {
		t.Errorf("Stop of a server gone: %v", err)
	}
}

// A skill not denied is named to the model, ~/.agents/skills too, which no switch turns off.
func TestRulesDenySkills(t *testing.T) {
	rules := Rules()
	if last := rules[len(rules)-1]; last != (Rule{Action: "skill", Resource: "*", Effect: "deny"}) {
		t.Errorf("last rule = %+v, want every skill denied", last)
	}
}
