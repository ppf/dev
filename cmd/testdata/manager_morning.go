package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	d := os.Getenv("HOME")
	claude := strings.HasSuffix(os.Args[0], "claude")
	prefix := ">"
	if claude {
		prefix = "❯"
		if err := os.Setenv("CLAUDECODE", "1"); err != nil {
			panic(err)
		}
	}
	mode := os.Getenv("SCENE")
	log, e := os.OpenFile(d+"/events", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		panic(e)
	}
	fmt.Fprintln(log, "MORNING", os.Getenv("DEV_MANAGER_MORNING"))
	st := exec.Command("stty", "raw", "-echo")
	st.Stdin = os.Stdin
	if e := st.Run(); e != nil {
		panic(e)
	}
	for i := 0; i < 100; i++ {
		v, _ := exec.Command("tmux", "show", "-pqv", "-t", os.Getenv("TMUX_PANE"), "@dev_boss_pane").Output()
		if strings.TrimSpace(string(v)) == "coordinator" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	todo := func(args ...string) string {
		out, err := exec.Command(d+"/bin/dev", append([]string{"todo"}, args...)...).CombinedOutput()
		if err != nil {
			fmt.Fprintln(log, "ERROR todo", args, err, string(out))
			os.Exit(1)
		}
		return string(out)
	}
	title := "Rano " + time.Now().Format(time.DateOnly)
	if mode == "plan" {
		todo("note", "risk", "KEEP")
		todo("add", title, "--on", "boss", "--details", "First A then B")
		todo("note", "state", "A first")
		todo("add", "--replaces", "1", "--details", "B at 09:00 then A by 12:00. Question #3?")
		todo("note", "state", "B first")
		notes := todo("note")
		if !strings.Contains(notes, "KEEP") || !strings.Contains(notes, "B first") || strings.Contains(notes, "A first") || strings.Count(todo("--json"), title) != 1 {
			fmt.Fprintln(log, "ERROR evening readback", notes)
			os.Exit(1)
		}
	}
	session, source := "fake1034", "startup"
	hook := func(event, state, input string) {
		raw, _ := json.Marshal(map[string]any{"hookEventName": event, "conversationId": session, "cwd": os.Getenv("PWD"), "transcriptPath": d + "/fake.jsonl", "invocationNum": 0, "lastUserInput": input, "fullyIdle": true, "terminationReason": "NO_TOOL_CALL"})
		c := exec.Command(d+"/bin/dev", "state", "--agy", state)
		if claude {
			if event == "PreInvocation" {
				event = "UserPromptSubmit"
			}
			raw, _ = json.Marshal(map[string]any{"hook_event_name": event, "session_id": session, "source": source, "permission_mode": "default", "prompt": input, "transcript_path": d + "/fake.jsonl", "cwd": os.Getenv("PWD")})
			c = exec.Command(d+"/bin/dev", "state", state)
		}
		c.Stdin = bytes.NewReader(raw)
		var errbuf bytes.Buffer
		c.Stderr = &errbuf
		out, err := c.Output()
		if err != nil || errbuf.Len() > 0 {
			fmt.Fprintln(log, "ERROR", event, err, errbuf.String())
			os.Exit(1)
		}
		if bytes.Contains(out, []byte("Morning review ")) {
			fmt.Fprintln(log, "REVIEW")
			if mode == "plan" {
				if !bytes.Contains(out, []byte("B at 09:00")) || !strings.Contains(todo("show", "--print", "manager", "1", "--question", title), "B at 09:00 then A by 12:00. Question #3?") {
					fmt.Fprintln(log, "ERROR plan", string(out))
					os.Exit(1)
				}
			}
		}
		fmt.Fprintln(log, event, "rules", bytes.Contains(out, []byte("FIXTURE1034")))
	}
	rule := strings.Repeat("─", 40)
	draft := ""
	switch mode {
	case "draft", "attached":
		draft = " KEEP"
	case "suggestion":
		draft = " \033[2mTry this\033[0m"
	case "dialog":
		draft = " 1. Yes\r\n 2. No"
	}
	header := ""
	if mode == "no-id" {
		header = "KEEP\r\n"
	}
	fmt.Print("\033[?2004h\033[H\033[2J" + header + rule + "\r\n" + prefix + draft + "\r\n" + rule + "\r\n? for shortcuts\r\n")
	switch mode {
	case "no-id":
	case "no-start":
		hook("Stop", "idle", "")
	default:
		hook("SessionStart", "idle", "")
	}
	r := bufio.NewReader(os.Stdin)
	var s string
	for {
		b, err := r.ReadByte()
		if err != nil {
			return
		}
		fmt.Fprintln(log, "INPUT", b)
		if b == 27 {
			seq, err := r.ReadString('~')
			if err != nil {
				return
			}
			if seq == "[200~" {
				for {
					part, err := r.ReadString('~')
					if err != nil {
						return
					}
					s += part
					if strings.HasSuffix(s, "\033[201~") {
						s = strings.TrimSuffix(s, "\033[201~")
						fmt.Print("\033[H\033[2J" + rule + "\r\n" + prefix + " " + s + "\r\n" + rule + "\r\n? for shortcuts\r\n")
						break
					}
				}
			}
			continue
		}
		if b != 13 && b != 10 {
			s += string(b)
			continue
		}
		if s == "/clear" {
			session, source = "fresh1034", "clear"
			hook("SessionStart", "idle", "")
			fmt.Fprintln(log, "CLEARED")
			s = ""
			continue
		}
		if strings.TrimSpace(s) != "" {
			fmt.Fprintln(log, "PASTED", strings.HasPrefix(s, "[dev boss inbox] manager morning "))
			time.Sleep(200 * time.Millisecond)
			attached, err := exec.Command("tmux", "display-message", "-p", "-t", os.Getenv("TMUX_PANE"), "#{session_attached}:#{session_last_attached}:#{window_linked}").Output()
			if err != nil {
				panic(err)
			}
			fmt.Fprintln(log, "before-hook", strings.TrimSpace(string(attached)))
			if mode == "exited" {
				return
			}
			if mode == "missing" {
				continue
			}
			if mode == "crash" {
				hold := fmt.Sprintf("%d %d %s fixture", os.Getpid(), time.Now().Add(time.Minute).Unix(), session)
				if err := exec.Command("tmux", "set-option", "-p", "-t", os.Getenv("TMUX_PANE"), "@dev_handoff", hold).Run(); err != nil {
					panic(err)
				}
				hook("PreInvocation", "working", s)
				fmt.Fprintln(log, "CRASH")
				os.Exit(1)
			}
			hook("PreInvocation", "working", s)
			hook("Stop", "idle", "")
			fmt.Print("\033[H\033[2J" + rule + "\r\n" + prefix + "\r\n" + rule + "\r\n? for shortcuts\r\n")
			s = ""
		}
	}
}
