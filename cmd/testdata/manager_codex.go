package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	if err := os.WriteFile(os.Getenv("HOME")+"/argv", []byte(strings.Join(os.Args[1:], "\n")), 0o600); err != nil {
		panic(err)
	}
	fmt.Println("fixture waiting")
	var line string
	fmt.Scanln(&line)
	fmt.Println("\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m")
	fmt.Scanln(&line)
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	data, err := json.Marshal(map[string]string{"hook_event_name": "SessionStart", "source": "startup", "session_id": "fixture-thread", "cwd": cwd})
	if err != nil {
		panic(err)
	}
	hook := exec.Command("dev", "state", "--codex", "idle")
	hook.Env = append(os.Environ(), fmt.Sprintf("STUB_PID=%d", os.Getpid()))
	hook.Stdin = strings.NewReader(string(data))
	out, err := hook.CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	path := os.Getenv("HOME") + "/context"
	if err := os.WriteFile(path+".tmp", out, 0o600); err != nil {
		panic(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		panic(err)
	}
	time.Sleep(2 * time.Minute)
}
