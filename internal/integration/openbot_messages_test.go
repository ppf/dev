//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
)

func TestOpenBotPrivateMessages(t *testing.T) {
	tmp := t.TempDir()
	state, config := filepath.Join(tmp, "state"), filepath.Join(tmp, "config")
	var projects strings.Builder
	projects.WriteString("bot_all = true\n")
	for _, name := range []string{"trial", "other", "off"} {
		fmt.Fprintf(&projects, "[[project]]\nname = %q\npath = %q\n", name, filepath.Join(tmp, name))
		if name == "off" {
			projects.WriteString("bot = false\n")
		}
	}
	writeFile(t, filepath.Join(config, "dev", "projects.toml"), projects.String())
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\nset -g @resurrect-dir "+shellQuote(filepath.Join(tmp, "resurrect"))+"\n",
		"DEV_PROOF=1", "XDG_STATE_HOME="+state, "XDG_CONFIG_HOME="+config)
	call := func(pane, mark, input string, code int, args ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv("TMUX_PANE="+pane, "CLAUDECODE=", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS="+mark)
		cmd.Stdin = strings.NewReader(input)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Fatalf("dev %v: want exit %d, got %v\nstdout %s\nstderr %s", args, code, err, out, stderr.String())
		}
		return string(out)
	}
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	panes := map[string]string{}
	for _, name := range []string{"boss-trial", "boss-other", "boss-off", "manager"} {
		s.T("new-session", "-d", "-s", name, "bash", script, "", filepath.Join(tmp, name+".log"))
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane := s.T("display", "-p", "-t", "="+name+":", "#{pane_id}")
		s.T("set-option", "-p", "-t", pane, "@dev_boss_pane", "coordinator")
		call(pane, "", `{"hook_event_name":"SessionStart"}`, 0, "state", "idle")
		panes[name] = pane
	}
	s.T("new-session", "-d", "-s", "worker", "sleep 600")
	panes["worker"] = s.T("display", "-p", "-t", "=worker:", "#{pane_id}")
	boss := panes["boss-trial"]
	waitFor(t, "boss input", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", boss), "Try") })

	receipt := func(out string, want inbox.BotMessageReceipt) {
		t.Helper()
		var got inbox.BotMessageReceipt
		if err := json.Unmarshal([]byte(out), &got); err != nil || strings.Count(out, "\n") != 1 || got != want {
			t.Fatalf("receipt: %q, want %+v (%v)", out, want, err)
		}
	}
	refused := func(out, want string) {
		t.Helper()
		if !json.Valid([]byte(out)) || strings.Count(out, "\n") != 1 || !strings.Contains(out, `"committed":false`) || !strings.Contains(out, want) {
			t.Fatalf("refusal: %s, want %q", out, want)
		}
	}
	botPost := []string{"bot", "message", "trial", "--text", "How is the check going?", "--request-id", "chat-1"}
	first := call("", "1", "", 0, botPost...)
	receipt(first, inbox.BotMessageReceipt{ID: "m1", Thread: "m1", Seq: 1, Delivery: "queued"})
	check(t, "same bot receipt", call("", "1", "", 0, botPost...), first)
	refused(call("", "1", "", 3, "bot", "message", "trial", "--text", "Changed", "--request-id", "chat-1"), "different input")
	logFile := filepath.Join(tmp, "boss-trial.log")
	logText := func() string { data, _ := os.ReadFile(logFile); return string(data) }
	waitFor(t, "bot message pasted into the boss input", func() bool {
		return strings.Contains(logText(), "message m1 from bot:openbot-manager: How is the check going?")
	})
	call(boss, "", `{"hook_event_name":"UserPromptSubmit","prompt":"Working"}`, 0, "state", "working")

	for name, why := range map[string]string{"boss-other": "isn't in thread", "boss-off": "OpenBot is off", "manager": "only the project's boss", "worker": "not a boss session"} {
		refused(call(panes[name], "", "", 3, "agent", "reply", "m1", "Checked", "--json", "--request-id", "reply-1"), why)
	}
	refused(call("", "1", "", 3, "bot", "reply", "other", "m1", "--text", "wrong boss", "--request-id", "wrong"), "outside this project's")
	bossReply := []string{"agent", "reply", "m1", "The checks passed", "--json", "--request-id", "reply-1"}
	refused(call(boss, "", "", 2, bossReply[:4]...), "require --json and --request-id")
	refused(call(boss, "", "", 2, bossReply[:5]...), "require --json and --request-id")
	replied := call(boss, "", "", 0, bossReply...)
	receipt(replied, inbox.BotMessageReceipt{ID: "m2", Thread: "m1", Seq: 2, Delivery: "journaled"})
	check(t, "same reply after close", call(boss, "", "", 0, bossReply...), replied)
	receipt(call(boss, "", "", 0, "agent", "message", inbox.OpenBotPeer, "Which note?", "--json", "--request-id", "boss-1"),
		inbox.BotMessageReceipt{ID: "m3", Thread: "m3", Seq: 3, Delivery: "journaled"})
	receipt(call("", "1", "", 0, "bot", "reply", "trial", "m3", "--text", "The weekly note", "--more", "--request-id", "chat-reply"),
		inbox.BotMessageReceipt{ID: "m4", Thread: "m3", Seq: 4, Delivery: "queued"})
	quote := "Draft the weekly note.\nUse the two check results.\n"
	receipt(call("", "1", quote, 0, "bot", "message", "trial", "--quote", "-", "--request-id", "proposal"),
		inbox.BotMessageReceipt{ID: "m5", Thread: "m5", Seq: 5, Delivery: "queued"})

	var stop struct{ Reason string }
	out := call(boss, "", `{"hook_event_name":"Stop"}`, 0, "state", "idle")
	if err := json.Unmarshal([]byte(out), &stop); err != nil ||
		!strings.Contains(stop.Reason, "message m4 from bot:openbot-manager (thread m3, reply to m3): The weekly note") ||
		!strings.Contains(stop.Reason, `message m5 from bot:openbot-manager: proposed work for approval; user quote: "Draft the weekly note.\nUse the two check results.\n"`) ||
		!strings.Contains(stop.Reason, "Start? ask, even for easy work") || strings.Contains(stop.Reason, "message m1 from") ||
		strings.Count(logText(), "message m1 from bot:openbot-manager:") != 1 {
		t.Fatalf("unexpected boss inbox transcript: %s\nStop: %s (%v)", logText(), out, err)
	}
	var page struct {
		Events []openbot.Event `json:"events"`
		Next   uint64          `json:"next_after"`
	}
	out = call("", "1", "", 0, "bot", "events", "trial", "--after", "0")
	if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Events) != 5 || page.Next != 5 || strings.Contains(out, `"item":`) {
		t.Fatalf("events: %s (%v)", out, err)
	}
	var proposal struct {
		Quote string `json:"user_quote"`
	}
	if err := json.Unmarshal(page.Events[4].Data, &proposal); err != nil || proposal.Quote != quote ||
		page.Events[1].Actor != "boss:boss-trial" || !strings.Contains(string(page.Events[1].Data), "The checks passed") {
		t.Fatalf("reply/proposal events: %s (%v)", out, err)
	}
	t.Log("private tmux: messages and replies both ways, one receipt/row/inbox note on retry, verbatim quote rendered as a Start? proposal")

	journal := filepath.Join(state, "dev", "openbot", "trial", "events.jsonl")
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outage := []string{"agent", "message", inbox.OpenBotPeer, "Saved during journal outage", "--json", "--request-id", "outage"}
	pending := call(boss, "", "", 0, outage...)
	receipt(pending, inbox.BotMessageReceipt{ID: "m6", Thread: "m6", Delivery: "pending"})
	out = call("", "1", "", 1, "bot", "events", "trial", "--after", "5")
	if !strings.Contains(out, "OpenBot corrupt row") {
		t.Fatalf("journal outage: %s", out)
	}
	if err := os.WriteFile(journal, before, 0o600); err != nil {
		t.Fatal(err)
	}
	out = call("", "1", "", 0, "bot", "events", "trial", "--after", "5")
	if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Events) != 1 || page.Next != 6 || !strings.Contains(out, "Saved during journal outage") {
		t.Fatalf("recovered journal: %s (%v)", out, err)
	}
	check(t, "same pending receipt after journal recovery", call(boss, "", "", 0, outage...), pending)
	if oldBin := os.Getenv("DEV_TEST_OPENBOT_LEGACY_BINARY"); oldBin != "" {
		args := []string{"agent", "message", inbox.OpenBotPeer, "Saved before the old write", "--json", "--request-id", "legacy"}
		before := call(boss, "", "", 0, args...)
		old := exec.Command(oldBin, "agent", "message", "boss-off", "Written by v0.123.0", "--fyi")
		old.Env = s.scriptEnv("TMUX_PANE="+panes["boss-other"], "CLAUDECODE=1", "DEV_AGENT=", "OPENBOT_AGENT_PROCESS=")
		if out, err := old.CombinedOutput(); err != nil {
			t.Fatalf("v0.123.0 message store write: %v\n%s", err, out)
		}
		check(t, "status after old message store write", call("", "1", "", 0, "bot", "status", "trial"),
			"{\"bot\":true,\"boss\":\"boss-trial\",\"tail\":7}\n")
		check(t, "same receipt after old message store write", call(boss, "", "", 0, args...), before)
		out := call("", "1", "", 0, "bot", "events", "trial", "--after", "6")
		if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Events) != 1 || page.Next != 7 {
			t.Fatalf("events after old message store write and retry: %s (%v)", out, err)
		}
	}
}
