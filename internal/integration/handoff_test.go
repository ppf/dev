//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The manager's dev agent prompt and message to a boss need --kind; work passes only on the user's "Hand it on" pick
// of a question naming the boss and the brief's first line, or on their typed go (--go) or plain command (--command), once. Everything sent is listed by dev agent handoffs,
// ungated first, with dropped and corrected hand-on questions counted. A boss is not affected.
func TestManagerHandOnGate(t *testing.T) {
	tmp := t.TempDir()
	s := newServer(t, "set -g base-index 1\nset -g @dev_notify off\n", "XDG_STATE_HOME="+filepath.Join(tmp, "state"))
	script := filepath.Join(tmp, "boss.sh")
	writeFile(t, script, stubBoss)
	dev := func(env []string, stdin string, argv ...string) (string, string, error) {
		t.Helper()
		cmd := exec.Command(devBin, argv...)
		cmd.Env = s.scriptEnv(env...)
		cmd.Stdin = strings.NewReader(stdin)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		return string(out), stderr.String(), err
	}
	pane := map[string]string{}
	for _, name := range []string{"boss-a", "boss-b", "manager", "plain"} {
		s.T("new-session", "-d", "-s", name, "bash", script, "", filepath.Join(tmp, name+".log"))
		if name != "plain" {
			s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		}
		pane[name] = s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		if _, stderr, err := dev([]string{"TMUX_PANE=" + pane[name]}, `{"hook_event_name":"SessionStart"}`, "state", "idle"); err != nil {
			t.Fatalf("❌ register %s: %v %s", name, err, stderr)
		}
		waitFor(t, name+" box drawn", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", pane[name]), "Try") })
	}
	manager := []string{"TMUX_PANE=" + pane["manager"], "CLAUDECODE=1"}
	hook := func(event map[string]any, state string) {
		t.Helper()
		in, _ := json.Marshal(event)
		if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["manager"]}, string(in), "state", state); err != nil {
			t.Fatalf("❌ manager hook: %v %s", err, stderr)
		}
	}
	typed := func(text string) {
		hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": text}, "working")
	}
	ask := func(question, answer string) {
		hook(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
			"questions": []map[string]any{{"question": question, "options": []map[string]string{{"label": "Hand it on"}, {"label": "Drop it"}}}},
			"answers":   map[string]string{question: answer}}}, "working")
	}
	brief := "Cache the CI builds.\ncontract first"
	question := "Hand on to boss-a? Sound: faster CI. Cons: cache misses.\n\nCache the CI builds."
	work := func() (string, string, error) {
		return dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", brief)
	}
	refused := func(what, want string, argv ...string) {
		t.Helper()
		// Nothing on stdout: a failed send prints no list block
		if out, stderr, err := dev(manager, "", argv...); err == nil || !strings.Contains(stderr, want) || out != "" {
			t.Errorf("❌ %s: %v %q %q, want %q", what, err, stderr, out, want)
		}
	}

	refused("prompt without --kind", "need --kind work|question|pick|own", "agent", "prompt", "boss-a", brief)
	refused("message without --kind", "need --kind", "agent", "message", "boss-a", brief)
	refused("an unknown kind", "--kind idea: one of", "agent", "prompt", "boss-a", "--kind", "idea", brief)
	refused("work before any prompt", `hasn't picked "Hand it on" here yet`, "agent", "prompt", "boss-a", "--kind", "work", brief)
	typed("cache the CI builds please")
	refused("work on a typed message", "a typed message, not a pick", "agent", "prompt", "boss-a", "--kind", "work", brief)
	ask(question, "Drop it")
	refused("work on Drop it", `the user picked "Drop it": not handed on`, "agent", "prompt", "boss-a", "--kind", "work", brief)
	ask(question, "only the release builds")
	refused("work on a correction", `the user typed "only the release builds" under Other`, "agent", "prompt", "boss-a", "--kind", "work", brief)
	ask("Hand on to boss-a? Sound.\n\nRename the repo.", "Hand it on")
	refused("work on a pick for another brief", "the user's pick was for", "agent", "prompt", "boss-a", "--kind", "work", brief)
	ask(question, "Hand it on")
	refused("work on a pick for another boss", "not boss-b", "agent", "prompt", "boss-b", "--kind", "work", brief)

	// A prompt refused before it was typed gives the pick back
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-a"]}, `{"hook_event_name":"UserPromptSubmit","prompt":"x"}`, "state", "working"); err != nil {
		t.Fatal(err, stderr)
	}
	refused("work to a working boss with --wait", "wait for it first", "agent", "prompt", "boss-a", "--kind", "work", "--wait", brief)
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-a"]}, `{"hook_event_name":"Stop"}`, "state", "idle"); err != nil {
		t.Fatal(err, stderr)
	}
	// A new hand-on question drops the pick, typed messages after it or not: dismissed, it leaves none
	typed("one more thing")
	opened, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "AskUserQuestion", "tool_input": map[string]any{
		"questions": []map[string]any{{"question": question, "options": []map[string]string{{"label": "Hand it on (Recommended)"}, {"label": "Drop it"}}}}}})
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["manager"]}, string(opened), "question"); err != nil {
		t.Fatal(err, stderr)
	}
	refused("work after a new hand-on question, dismissed", `hasn't picked "Hand it on" here yet`, "agent", "prompt", "boss-a", "--kind", "work", brief)
	ask(question, "Hand it on")
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-a"]}, "", "todo", "ask", "Merge #148?", "--option", "Merge (Recommended)", "--option", "Wait"); err != nil {
		t.Fatal(err, stderr)
	}
	// dev appends boss-a's list state to a hand-on of work and prints it
	out, stderr, err := work()
	if err != nil {
		t.Fatalf("❌ work on the pick: %q %v %s", out, err, stderr)
	}
	block := "\nOpen asks: #1 Merge #148?\nIn progress: none"
	if !strings.HasPrefix(out, "appended to the brief:\n--- dev: boss-a's list at ") || !strings.Contains(out, block) {
		t.Errorf("❌ work send didn't print boss-a's list state: %q", out)
	}
	waitFor(t, "boss-a gets the brief with dev's block", func() bool {
		data, _ := os.ReadFile(filepath.Join(tmp, "boss-a.log"))
		return strings.Contains(string(data), "Cache the CI builds.") && strings.Contains(string(data), "Open asks: #1 Merge #148?")
	})
	if _, stderr, err := work(); err == nil || !strings.Contains(stderr, "pick was used already") {
		t.Errorf("❌ work twice on one pick: %v %q", err, stderr)
	}
	// The latest pick counts with typed messages and screenshots after it, once
	ask(question, "Hand it on")
	typed("also the nightly builds")
	typed("[Image #1]")
	if out, stderr, err := work(); err != nil {
		t.Fatalf("❌ work on the pick with typed messages after it: %q %v %s", out, err, stderr)
	}
	typed("and the docs build")
	refused("work twice on a pick with typed messages after it", "pick was used already", "agent", "prompt", "boss-a", "--kind", "work", brief)
	ask(question, "Hand it on")
	// A message refused after the gate gives the pick back
	refused("work as a too-long message", "too long", "agent", "message", "boss-a", "--kind", "work", brief+strings.Repeat("x", 1501))
	// One that fits alone but not with dev's block too
	refused("work as a message too long with dev's block", "too long", "agent", "message", "boss-a", "--kind", "work", brief+strings.Repeat("x", 1450))
	if out, stderr, err := dev(manager, "", "agent", "message", "boss-a", "--kind", "work", brief); err != nil || !strings.Contains(out, block) {
		t.Fatalf("❌ work as a message on the pick, with dev's block: %q %v %s", out, err, stderr)
	}
	if out, stderr, err := dev(manager, "", "agent", "message", "boss-b", "--kind", "question", "Is #150 merged?"); err != nil || strings.Contains(out, "--- dev:") {
		t.Fatalf("❌ an ungated question, without dev's block: %q %v %s", out, err, stderr)
	} else if !strings.HasSuffix(out, " received by boss-b\n") { // given to it at once
		t.Errorf("❌ the manager's message prints no receipt: %q", out)
	}
	// The same text to the same boss within 10 minutes is a duplicate, by message or prompt; another boss's is not
	refused("the same question resent", `the same text went to boss-b 0m ago (--kind question, "Is #150 merged?"): it reached its pane or inbox`, "agent", "prompt", "boss-b", "--kind", "pick", " Is #150  merged? ")
	refused("the same question resent as a message", "the same text went to boss-b 0m ago", "agent", "message", "boss-b", "--kind", "question", "Is #150 merged?")
	if out, stderr, err := dev(manager, "", "agent", "prompt", "boss-a", "--kind", "pick", "Is #150 merged?"); err != nil || out != "received by boss-a (typed in its pane, start not checked)\n" {
		t.Errorf("❌ the same text to another boss: %q %v %s", out, err, stderr)
	}
	// A typed go: the user's latest message in the manager's transcript, typed by them, holding the quoted words, once
	transcript := filepath.Join(tmp, "manager.jsonl")
	n := 0
	say := func(origin, source, text string) {
		t.Helper()
		n++
		e := map[string]any{"type": "user", "uuid": fmt.Sprintf("u%d", n), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": text}}
		switch origin {
		case "pick":
			e["toolUseResult"] = map[string]any{"questions": []any{}, "answers": map[string]string{"Start it today?": text}}
		case "hook":
			e["isMeta"], e["hookText"] = true, true
		case "ask":
			e["type"], e["message"] = "assistant", map[string]any{"content": []map[string]any{{"type": "tool_use", "name": "AskUserQuestion", "input": map[string]any{}}}}
		default:
			e["origin"], e["promptSource"] = map[string]string{"kind": origin}, source
		}
		line, _ := json.Marshal(e)
		f, err := os.OpenFile(transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "x", "session_id": "m1", "transcript_path": transcript}, "working")
	// --go needs a brief quoting the user's words
	goBrief := `"Tak, ruszaj" / "Tak ruszaj" / "start the release"` + "\nManager's lines (not the user's words):\n" + brief
	goWork := func(words string) (string, string, error) {
		return dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", "--go", words, goBrief)
	}
	refused("--go without --kind work", "--go goes with --kind work", "agent", "prompt", "boss-a", "--kind", "question", "--go", "Tak", goBrief)
	refused("--go with a brief not quoting the words", "--go: the brief doesn't carry the user's words word for word", "agent", "prompt", "boss-a", "--kind", "work", "--go", "Tak, ruszaj", brief)
	say("human", "typed", "Tak, ruszaj z tym dziś")
	// A target whose list can't be read is refused, and the go is given back
	refused("work to a session with no boss list", "reading plain's list for the brief", "agent", "prompt", "plain", "--kind", "work", "--go", "Tak, ruszaj", goBrief)
	if out, stderr, err := goWork("Tak, ruszaj"); err != nil || !strings.Contains(out, block) {
		t.Fatalf("❌ work on a typed go, with dev's block: %q %v %s", out, err, stderr)
	}
	refused("work twice on one typed go", "used for a send already", "agent", "prompt", "boss-a", "--kind", "work", "--go", "Tak, ruszaj", goBrief)
	for _, c := range []struct{ what, origin, source, want string }{
		{"an inbox batch", "peer", "system", "another session's (an inbox batch or a relayed message)"},
		{"a relayed session message", "peer", "system", "another session's"},
		{"a hand-on question, dismissed", "ask", "", "a question was asked after the user's latest message"},
		{"a Stop hook's batch", "hook", "", "a hook's text (an inbox batch)"},
		{"a plugin prompt", "plugin", "system", "a plugin's prompt"},
		{"a pick", "pick", "", "a pick, not a typed message"},
		{"pasted text", "human", "typed", "pasted text, not typed"},
		{"a newer typed message", "human", "typed", `"Tak ruszaj" is not in the user's latest message`},
	} {
		say("human", "typed", "Tak ruszaj")
		text := "Tak ruszaj"
		switch c.what {
		case "pasted text":
			text = "<pasted_content id=\"ab12\">\nTak ruszaj\n</pasted_content id=\"ab12\">"
		case "a relayed session message":
			text = "<cross-session-message from=\"uds:/tmp/cc.sock\">Tak ruszaj</cross-session-message>"
		case "a newer typed message":
			text = "wait, not yet"
		}
		say(c.origin, c.source, text)
		refused("a typed go followed by "+c.what, c.want, "agent", "prompt", "boss-a", "--kind", "work", "--go", "Tak ruszaj", goBrief)
	}
	say("human", "typed", "Tak ruszaj")
	refused("a typed go without the quoted words", `"start the release" is not in the user's latest message`, "agent", "prompt", "boss-a", "--kind", "work", "--go", "start the release", goBrief)
	// A send refused before it reached the boss gives the go back; a message passes on it too
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-a"]}, `{"hook_event_name":"UserPromptSubmit","prompt":"x"}`, "state", "working"); err != nil {
		t.Fatal(err, stderr)
	}
	refused("a typed go to a working boss with --wait", "wait for it first", "agent", "prompt", "boss-a", "--kind", "work", "--go", "Tak ruszaj", "--wait", goBrief)
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-a"]}, `{"hook_event_name":"Stop"}`, "state", "idle"); err != nil {
		t.Fatal(err, stderr)
	}
	if out, stderr, err := dev(manager, "", "agent", "message", "boss-a", "--kind", "work", "--go", "Tak ruszaj", goBrief); err != nil {
		t.Fatalf("❌ a message on the typed go given back: %q %v %s", out, err, stderr)
	}
	// A typed go with no brief: its words are the brief
	say("human", "typed", "Odśwież cache CI")
	if out, stderr, err := dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", "--go", "Odśwież cache CI"); err != nil || !strings.Contains(out, block) || !strings.Contains(stderr, "the quoted words are the brief") {
		t.Fatalf("❌ a typed go with no brief: %q %v %s", out, err, stderr)
	}
	// A plain command: passes once with no pick, listed as a command; a question, an idea asked or words not in it are refused
	refused("--command without --kind work", "--command goes with --kind work", "agent", "prompt", "boss-a", "--kind", "question", "--command", "zrób PR", brief)
	cbrief := "Zrób PR z cache CI.\ncontract first"
	refused("a command whose brief doesn't carry its words", "the brief doesn't carry the user's words word for word", "agent", "prompt", "boss-a", "--kind", "work", "--command", "zrób PR z cache CI", brief)
	say("human", "typed", "Zrób PR z cache CI")
	if out, stderr, err := dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", "--command", "zrób PR z cache CI", cbrief); err != nil || !strings.Contains(out, block) {
		t.Fatalf("❌ work on a plain command, with dev's block: %q %v %s", out, err, stderr)
	}
	refused("work twice on one command", "--command: the user's latest message was used for a send already", "agent", "prompt", "boss-a", "--kind", "work", "--command", "zrób PR z cache CI", cbrief)
	if _, stderr, err := dev(manager, brief, "agent", "prompt", "boss-a", "--kind", "work", "--command", "zrób PR z cache CI"); err == nil || !strings.Contains(stderr, "the brief doesn't carry the user's words word for word") {
		t.Errorf("❌ a piped brief without the command's words: %v %q", err, stderr)
	}
	// With no brief the command's words are it
	say("human", "typed", "Odśwież cache CI")
	if out, stderr, err := dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", "--command", "Odśwież cache CI"); err != nil || !strings.Contains(out, block) || !strings.Contains(stderr, "the quoted words are the brief") {
		t.Fatalf("❌ a plain command with no brief: %q %v %s", out, err, stderr)
	}
	waitFor(t, "the command as the brief", func() bool {
		log, _ := os.ReadFile(filepath.Join(tmp, "boss-a.log"))
		return strings.Contains(string(log), "Odśwież cache CI")
	})
	say("human", "typed", "czy to głupi pomysł? zrób PR z cache CI")
	if out, stderr, err := dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", "--command", "zrób PR z cache CI", cbrief); err != nil || !strings.Contains(out, block) || !strings.Contains(out, "[przekazano #H") {
		t.Fatalf("❌ an order beside a question (#759) should pass provenance with notice: %q %v %s", out, err, stderr)
	}
	say("human", "typed", "zrób PR z cache CI")
	refused("a command without its words", `"start the release" is not in the user's latest message`, "agent", "prompt", "boss-a", "--kind", "work", "--command", "start the release", "Start the release.")
	// The click passes after a typed go as before
	ask(question, "Hand it on")
	if out, stderr, err := work(); err != nil {
		t.Fatalf("❌ work on a pick after a typed go: %q %v %s", out, err, stderr)
	}

	// Every send from the manager's pane is labelled, a session that is no boss's too
	refused("prompt to a non-boss without --kind", "need --kind", "agent", "prompt", "plain", "status?")
	if out, stderr, err := dev(manager, "", "agent", "prompt", "plain", "--kind", "question", "status?"); err != nil {
		t.Fatalf("❌ a question to a non-boss: %q %v %s", out, err, stderr)
	}

	// A boss sends as before, and --kind is the manager's
	boss := []string{"TMUX_PANE=" + pane["boss-a"], "CLAUDECODE=1"}
	if out, stderr, err := dev(boss, "read the brief\n", "agent", "prompt", "plain", "-"); err != nil {
		t.Fatalf("❌ a prompt from stdin by -: %q %v %s", out, err, stderr)
	}
	waitFor(t, "the prompt from stdin in plain", func() bool {
		b, err := os.ReadFile(filepath.Join(tmp, "plain.log"))
		return err == nil && strings.HasSuffix(string(b), "read the brief\n")
	})
	if out, stderr, err := dev(boss, "", "agent", "message", "boss-b", "Is #150 merged?"); err != nil {
		t.Fatalf("❌ a boss's message: %q %v %s", out, err, stderr)
	}
	if _, stderr, err := dev(boss, "", "agent", "message", "boss-b", "--kind", "question", "Is #150 merged?"); err == nil || !strings.Contains(stderr, "--kind is the manager's") {
		t.Errorf("❌ --kind from a boss: %v %q", err, stderr)
	}

	// The manager's reply to a boss's message is gated the same way
	out, stderr, err = dev([]string{"TMUX_PANE=" + pane["boss-b"], "CLAUDECODE=1"}, "", "agent", "message", "manager", "Shall I rebase #150?")
	if err != nil {
		t.Fatalf("❌ boss-b's message to the manager: %q %v %s", out, err, stderr)
	}
	id := strings.Fields(out)[0]
	refused("reply without --kind", "need --kind", "agent", "reply", id, "Yes, rebase it")
	if out, stderr, err := dev(manager, "", "agent", "reply", id, "--kind", "own", "Yes, rebase it"); err != nil {
		t.Fatalf("❌ an ungated reply: %q %v %s", out, err, stderr)
	}

	out, stderr, err = dev([]string{"TMUX_PANE=", "CLAUDECODE="}, "", "agent", "handoffs")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || len(lines) != 19 || lines[0] != "gated 4 · typed go 3 · command 3 · screenshot 0 · ungated: question 2, pick 1, own 1 · dropped 1 · corrected 1 · refused 2" ||
		!strings.HasSuffix(lines[1], " own boss-b: Yes, rebase it") || !strings.HasSuffix(lines[2], " question plain: status?") ||
		!strings.HasSuffix(lines[3], " pick boss-a: Is #150 merged?") || !strings.HasSuffix(lines[4], " question boss-b: Is #150 merged?") ||
		!strings.HasSuffix(lines[5], " work boss-a: Cache the CI builds.") ||
		!strings.HasSuffix(lines[6], ` command boss-a: Zrób PR z cache CI. (command: "zrób PR z cache CI") [#H6 · via typed]`) ||
		!strings.HasSuffix(lines[7], ` command boss-a: Odśwież cache CI (command: "Odśwież cache CI") [#H5 · via typed]`) ||
		!strings.HasSuffix(lines[8], ` command boss-a: Zrób PR z cache CI. (command: "zrób PR z cache CI") [#H4 · via typed]`) ||
		!strings.HasSuffix(lines[9], ` typed go boss-a: Odśwież cache CI (go: "Odśwież cache CI") [#H3 · via typed]`) ||
		!strings.HasSuffix(lines[10], ` typed go boss-a: "Tak, ruszaj" / "Tak ruszaj" / "start the release" (go: "Tak ruszaj") [#H2 · via typed]`) ||
		!strings.HasSuffix(lines[11], ` typed go boss-a: "Tak, ruszaj" / "Tak ruszaj" / "start the release" (go: "Tak, ruszaj") [#H1 · via typed]`) ||
		!strings.HasSuffix(lines[12], " work boss-a: Cache the CI builds.") ||
		!strings.HasSuffix(lines[13], " work boss-a: Cache the CI builds.") || !strings.HasSuffix(lines[14], " work boss-a: Cache the CI builds.") ||
		!strings.HasSuffix(lines[15], " refused boss-b: Cache the CI builds.") || !strings.HasSuffix(lines[16], " refused boss-a: Cache the CI builds.") ||
		!strings.HasSuffix(lines[17], " corrected: Hand on to boss-a? Sound: faster CI. Cons: cache misses.") ||
		!strings.HasSuffix(lines[18], " dropped: Hand on to boss-a? Sound: faster CI. Cons: cache misses.") {
		t.Errorf("❌ dev agent handoffs = %q, %v %s", out, err, stderr)
	}

	// Resent after boss-b's reply, the refusal names it; restarted under its name, it never got the text
	asked, stderr, err := dev(manager, "", "agent", "message", "boss-b", "--kind", "question", "Which tag?")
	if err != nil {
		t.Fatalf("❌ question to boss-b: %v %s", err, stderr)
	}
	if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-b"], "CLAUDECODE=1"}, "", "agent", "reply", strings.Fields(asked)[0], "v1.2.0"); err != nil {
		t.Fatalf("❌ boss-b's reply: %v %s", err, stderr)
	}
	again := []string{"agent", "message", "boss-b", "--kind", "question", "Which tag?"}
	refused("resent after the reply", `(dev agent messages): "v1.2.0"`, again...)
	start := func(name string) {
		t.Helper()
		s.T("kill-session", "-t", "="+name)
		s.T("new-session", "-d", "-s", name, "bash", script, "", filepath.Join(tmp, name+"-2.log"))
		s.T("set-option", "-t", "="+name+":", "@dev_herd", "1")
		pane[name] = s.T("display", "-t", "="+name+":", "-p", "#{pane_id}")
		if _, stderr, err := dev([]string{"TMUX_PANE=" + pane[name]}, `{"hook_event_name":"SessionStart"}`, "state", "idle"); err != nil {
			t.Fatalf("❌ register %s: %v %s", name, err, stderr)
		}
		waitFor(t, name+" box drawn again", func() bool { return strings.Contains(s.T("capture-pane", "-p", "-t", pane[name]), "Try") })
	}
	start("boss-b")
	if out, stderr, err := dev(manager, "", again...); err != nil || !strings.Contains(out, " received by boss-b") {
		t.Errorf("❌ the same question to the restarted boss: %q %v %s", out, err, stderr)
	}

	// With --wait the turn was seen: the receipt adds nothing
	start("boss-a")
	type result struct {
		out, stderr string
		err         error
	}
	waited := make(chan result, 1)
	go func() {
		cmd := exec.Command(devBin, "agent", "prompt", "boss-a", "--wait", "--kind", "question", "Waiting on CI?")
		cmd.Env = s.scriptEnv(manager...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		waited <- result{string(out), stderr.String(), err}
	}()
	waitFor(t, "boss-a gets the prompt", func() bool {
		data, _ := os.ReadFile(filepath.Join(tmp, "boss-a-2.log"))
		return strings.Contains(string(data), "Waiting on CI?")
	})
	for _, st := range [][2]string{{`{"hook_event_name":"UserPromptSubmit","prompt":"Waiting on CI?"}`, "working"}, {`{"hook_event_name":"Stop"}`, "idle"}} {
		if _, stderr, err := dev([]string{"TMUX_PANE=" + pane["boss-a"]}, st[0], "state", st[1]); err != nil {
			t.Fatalf("❌ boss-a %s: %v %s", st[1], err, stderr)
		}
		time.Sleep(1100 * time.Millisecond) // a state's time is in whole seconds
	}
	if r := <-waited; r.err != nil || r.out != "received by boss-a\nidle\n" {
		t.Errorf("❌ prompt --wait: %q %v %s", r.out, r.err, r.stderr)
	}

	fixture, err := os.ReadFile(filepath.Join(checkout, "internal", "inbox", "testdata", "picture-only.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	registerScreenshot := func() {
		hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "[Image #1]", "session_id": "manager-chat", "transcript_path": transcript}, "working")
	}
	registerScreenshot()
	refused("screenshot with another kind", "--screenshot goes with --kind work", "agent", "prompt", "boss-a", "--kind", "question", "--screenshot")
	refused("screenshot with another approval", "--screenshot cannot be combined", "agent", "prompt", "boss-a", "--kind", "work", "--screenshot", "--command", "go")
	// Not sent: the picture is free again for the send below
	refused("screenshot to a session with no boss list", "reading plain's list for the brief", "agent", "prompt", "plain", "--kind", "work", "--screenshot")
	const managerContext = "The fictional sender is Jo."
	const fixedOrder = "The user sent a chat or mail screenshot without words: draft a reply. Send nothing to any person; submit the draft to the manager as dev todo ask --type draft, and once confirmed save it in the project's drafts place."
	if out, stderr, err := dev(manager, "", "agent", "prompt", "boss-a", "--kind", "work", "--screenshot", managerContext); err != nil || !strings.Contains(out, "received by boss-a") {
		t.Fatalf("screenshot prompt: %q %v %s", out, err, stderr)
	}
	saved, err := filepath.Glob(filepath.Join(tmp, "state", "dev", "screenshots", "*.png"))
	if err != nil || len(saved) != 1 {
		t.Fatalf("saved pictures %v, %v, want one", saved, err)
	}
	if data, err := os.ReadFile(saved[0]); err != nil || !bytes.HasPrefix(data, []byte("\x89PNG\r\n")) {
		t.Errorf("saved picture starts %q, %v, want a PNG", data[:min(8, len(data))], err)
	}
	waitFor(t, "boss gets dev's draft order, the path and the manager context", func() bool {
		log, _ := os.ReadFile(filepath.Join(tmp, "boss-a-2.log"))
		text := string(log)
		return strings.Contains(text, fixedOrder+"\n") && strings.Contains(text, "\n"+saved[0]+"\n") &&
			strings.Contains(text, "Manager's lines (not the user's words):\n"+managerContext)
	})
	refused("a second hand-on through message", "used for a send already", "agent", "message", "boss-b", "--kind", "work", "--screenshot", "")
	start("manager")
	manager[0] = "TMUX_PANE=" + pane["manager"]
	registerScreenshot()
	refused("screenshot after the manager restarts", "used for a send already", "agent", "prompt", "boss-b", "--kind", "work", "--screenshot")
	out, stderr, err = dev([]string{"TMUX_PANE=" + pane["boss-b"], "CLAUDECODE=1"}, "", "agent", "message", "manager", "Anything to draft?")
	if err != nil {
		t.Fatalf("boss-b's message: %v %s", err, stderr)
	}
	question = strings.Fields(out)[0]
	refused("a used picture through reply", "used for a send already", "agent", "reply", question, "--kind", "work", "--screenshot", "")
	if err := os.WriteFile(transcript, bytes.Replace(fixture, []byte(`"uuid":"picture"`), []byte(`"uuid":"next"`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := dev(manager, "", "agent", "reply", question, "--kind", "work", "--screenshot", ""); err != nil {
		t.Fatalf("screenshot reply: %v %s", err, stderr)
	}
	if out, stderr, err := dev([]string{"TMUX_PANE=", "CLAUDECODE="}, "", "agent", "messages"); err != nil || !strings.Contains(out, fixedOrder) {
		t.Errorf("screenshot reply stored: %q %v %s", out, err, stderr)
	}
	out, stderr, err = dev([]string{"TMUX_PANE=", "CLAUDECODE="}, "", "agent", "handoffs")
	if err != nil || !strings.Contains(out, " · screenshot 2 · ") || !strings.Contains(out, " screenshot boss-a: "+fixedOrder) {
		t.Fatalf("screenshot handoffs: %q %v %s", out, err, stderr)
	}
}
