//go:build integration

package integration

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// openCodeStub is an opencode whose serve answers the calls dev makes (creating a session fails with $STUB_FAIL set)
// and whose TUI writes its arguments and password to $STUB_TUI, then sleeps; serve writes its process to $STUB_PID.
func openCodeStub(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	if os.Args[1] != "serve" {
		_ = os.WriteFile(os.Getenv("STUB_TUI"), []byte(strings.Join(os.Args[1:], " ")+"\n"+os.Getenv("OPENCODE_PASSWORD")), 0o600)
		time.Sleep(time.Hour)
	}
	_ = os.WriteFile(os.Getenv("STUB_PID"), []byte(fmt.Sprint(os.Getpid())), 0o600)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	fmt.Printf("server listening on http://%s\n", l.Addr())
	_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != os.Getenv("OPENCODE_PASSWORD") {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/info":
			fmt.Fprintf(w, "{\"pid\":%d}", os.Getpid())
		case "GET /api/integration":
			fmt.Fprint(w, "{\"data\":[{\"id\":\"google-ai-plan\",\"connections\":[{}]}]}")
		case "POST /api/session":
			if os.Getenv("STUB_FAIL") != "" {
				http.Error(w, "database is locked", http.StatusInternalServerError)
				return
			}
			fmt.Fprint(w, "{\"data\":{\"id\":\"ses_stub\"}}")
		case "GET /api/event":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "GET /api/session/active":
			fmt.Fprint(w, "{\"data\":{}}")
		case "GET /api/session", "GET /api/session/ses_stub/permission":
			fmt.Fprint(w, "{\"data\":[]}")
		default:
			fmt.Fprint(w, "{\"data\":{}}")
		}
	}))
}
`)
	build := exec.Command("go", "build", "-o", "opencode", "main.go")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build opencode stub: %v\n%s", err, out)
	}
	return dir
}

// dev opencode-run gives the worker a server of its own, the TUI runs on that server, and the server ends with the
// TUI, with a failed start, and is missed when it ends first.
func TestOpenCodeServer(t *testing.T) {
	stub := openCodeStub(t)
	start := func(t *testing.T, after string, env ...string) (s *server, pane, state, tui string, pid func() int) {
		t.Helper()
		tmp := t.TempDir()
		state, tui = filepath.Join(tmp, "state"), filepath.Join(tmp, "tui")
		pidFile := filepath.Join(tmp, "pid")
		s = newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", append(env,
			"XDG_STATE_HOME="+state, "STUB_TUI="+tui, "STUB_PID="+pidFile, "PATH="+stub+":"+os.Getenv("PATH"))...)
		s.T("new-session", "-d", "-s", "oc", shellQuote(devBin)+" opencode-run "+shellQuote(tmp)+after)
		pane = s.T("display", "-t", "=oc:", "-p", "#{pane_id}")
		return s, pane, state, tui, func() int {
			data, err := os.ReadFile(pidFile)
			if err != nil {
				return 0
			}
			n, _ := strconv.Atoi(string(data))
			return n
		}
	}
	ended := func(t *testing.T, pid int) {
		t.Helper()
		if pid <= 0 {
			t.Fatal("the server recorded no process")
		}
		waitFor(t, "the server to end", func() bool {
			if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				return true
			}
			// A zombie while its parent, the TUI, runs on
			stat, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			return err == nil && strings.HasPrefix(string(stat), "Z")
		})
	}
	idle := func(s *server, pane string) func() bool {
		return func() bool { return s.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" }
	}

	t.Run("ends with the TUI", func(t *testing.T) {
		s, pane, state, tui, pid := start(t, "")
		waitFor(t, "the worker idle", idle(s, pane))
		record := filepath.Join(state, "dev", "opencode", "ses_stub.json")
		var service struct {
			URL, Password string
			PID           int
		}
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &service); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(tui)
		if err != nil {
			t.Fatal(err)
		}
		args, password, _ := strings.Cut(string(got), "\n")
		if !strings.HasPrefix(args, "--server "+service.URL+" -s ses_stub /") || password != service.Password || password == "" || service.PID != pid() {
			t.Errorf("TUI run with %q, server %+v, process %d", got, service, pid())
		}
		s.T("send-keys", "-t", pane, "C-c")
		ended(t, pid())
		waitFor(t, "its record gone", func() bool { _, err := os.Stat(record); return os.IsNotExist(err) })
	})

	t.Run("ends with its bridge", func(t *testing.T) {
		s, pane, _, _, pid := start(t, "")
		waitFor(t, "the worker idle", idle(s, pane))
		out, err := exec.Command("pgrep", "-P", s.T("display", "-t", pane, "-p", "#{pane_pid}"), "-f", "opencode-bridge").Output()
		if err != nil {
			t.Fatal(err)
		}
		bridge, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(bridge, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		ended(t, pid())
	})

	t.Run("ends when the start fails", func(t *testing.T) {
		s, pane, _, _, pid := start(t, "; sleep 600", "STUB_FAIL=1")
		waitFor(t, "the error", func() bool { return strings.Contains(s.T("capture-pane", "-pJ", "-t", pane), "database is locked") })
		ended(t, pid())
	})

	t.Run("gone first", func(t *testing.T) {
		s, pane, state, _, pid := start(t, "")
		waitFor(t, "the worker idle", idle(s, pane))
		s.T("set-option", "-p", "-t", pane, "@agent_state", "working")
		if err := syscall.Kill(pid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the turn to end", idle(s, pane))
		waitFor(t, "its record gone", func() bool {
			_, err := os.Stat(filepath.Join(state, "dev", "opencode", "ses_stub.json"))
			return os.IsNotExist(err)
		})
	})
}
