// A synthetic call agent. Install under each CLI name so dev state can verify the pane process.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "debug":
			fmt.Println(`{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"medium"}]}]}`)
			return
		case "models":
			fmt.Println("gemini-4-neon-medium\tGemini")
			return
		case "usage", "app-server":
			os.Exit(1)
		}
	}
	agent := filepath.Base(os.Args[0])
	base := filepath.Join(os.Getenv("CALL_DIR"), agent)
	mode := os.Getenv("CALL_MODE")
	cwd, err := os.Getwd()
	must(err)
	must(os.WriteFile(base+".args", []byte(strings.Join(os.Args, "\n")), 0600))
	if os.Getenv("CALL_RECORD_FLAGS") == "1" {
		must(os.WriteFile(base+".flags", []byte(os.Getenv("GOFLAGS")), 0600))
	}
	if mode == "replace" || mode == "gone" || mode == "dead" {
		for {
			if _, err := os.Stat(base + ".continue"); err == nil {
				break
			} else if !os.IsNotExist(err) {
				panic(err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	stty := exec.Command("stty", "-echo")
	stty.Stdin = os.Stdin
	must(stty.Run())
	rule := strings.Repeat("─", 22)
	box := rule + "\n❯\u00a0\x1b[2mTry \"fix it\"\x1b[0m\n" + rule + "\n"
	switch agent {
	case "agy":
		box = rule + "\n>\n" + rule + "\n? for shortcuts\n"
	case "codex":
		box = "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n"
	}
	if mode == "startup" {
		box = "Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel\n"
	}
	fmt.Print("\x1b[?2004h" + box)
	reply := "Gotowe, wklejaj"
	if mode == "wrong" {
		reply = "Nie teraz private-demo-marker"
	}
	var prompt string
	hook := func(event, state string) {
		args := []string{"state"}
		in := map[string]any{"hook_event_name": event, "cwd": cwd, "session_id": agent + "-test"}
		switch event {
		case "UserPromptSubmit":
			in["prompt"] = prompt
		case "Stop":
			in["last_assistant_message"] = reply
		case "Notification":
			in["notification_type"] = "permission_prompt"
		}
		switch agent {
		case "codex":
			args = append(args, "--codex")
		case "agy":
			args = append(args, "--agy")
			if event == "UserPromptSubmit" {
				event = "PreInvocation"
			}
			in = map[string]any{"hookEventName": event, "cwd": cwd, "conversationId": "agy-test", "invocationNum": 0, "lastUserInput": prompt, "transcriptPath": base + ".jsonl"}
		}
		data, err := json.Marshal(in)
		must(err)
		cmd := exec.Command(os.Getenv("CALL_DEV"), append(args, state)...)
		cmd.Stdin = bytes.NewReader(data)
		cmd.Stderr = os.Stderr
		must(cmd.Run())
	}
	if agent == "claude" {
		hook("SessionStart", "idle")
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		prompt = sc.Text()
		if strings.HasPrefix(prompt, "\x1b[200~") {
			for !strings.HasSuffix(prompt, "\x1b[201~") && sc.Scan() {
				prompt += "\n" + sc.Text()
			}
			prompt = strings.TrimSuffix(strings.TrimPrefix(prompt, "\x1b[200~"), "\x1b[201~")
		}
		f, err := os.OpenFile(base+".prompt", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		must(err)
		must(json.NewEncoder(f).Encode(prompt))
		must(f.Close())
		if mode == "echo" {
			fmt.Println(prompt)
			continue
		}
		if agent == "codex" {
			hook("SessionStart", "idle")
		}
		hook("UserPromptSubmit", "working")
		switch mode {
		case "timeout":
			continue
		case "dialog":
			question := exec.Command(os.Getenv("CALL_DEV"), "question")
			question.Stdin = strings.NewReader(`{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"private-demo-marker"}}`)
			must(question.Run())
			fmt.Print("\x1b[2J\x1b[HDo you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel\n")
			hook("Notification", "waiting")
			continue
		}
		if mode == "" {
			_, rest, found := strings.Cut(prompt, "\nNotatka sesji: ")
			note, _, _ := strings.Cut(rest, "\n")
			rel, err := filepath.Rel(filepath.Join(os.Getenv("CALL_DIR"), "state/dev/calls"), note)
			if !found || err != nil || !filepath.IsLocal(rel) {
				panic("missing or unsafe scratch note path")
			}
			text := "Note by " + agent
			must(os.WriteFile(note, []byte(text), 0600))
			got, err := os.ReadFile(note)
			must(err)
			if string(got) != text {
				panic("note collision")
			}
		}
		if agent == "agy" {
			must(os.WriteFile(base+".jsonl", []byte(fmt.Sprintf(`{"source":"MODEL","type":"PLANNER_RESPONSE","content":%q}`+"\n", reply)), 0600))
		}
		fmt.Println(reply)
		fmt.Print(box)
		hook("Stop", "idle")
	}
	must(sc.Err())
}
