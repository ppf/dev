package desktop

import (
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestProcReads(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("off macOS only whether it is alive")
	}
	start := func(script string) (pid int) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", script)
		tty, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); _ = tty.Close() })
		return cmd.Process.Pid
	}
	becomes := func(what string, pid int, want bool) {
		t.Helper()
		for range 100 {
			if _, ok := ProcReads(pid); ok == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("%s: not %v", what, want)
	}
	pid := start("exec sleep 60")
	becomes("in front", pid, true)
	if started, _ := ProcReads(pid); time.Since(started) > time.Minute {
		t.Errorf("started %v", started)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	becomes("stopped", pid, false)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil { // not waited for: a zombie
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	becomes("dead", pid, false)

	// Another job in front, as after Ctrl-Z and bg
	pid = start("set -m; sleep 60")
	becomes("the shell behind its job", pid, false)
}
