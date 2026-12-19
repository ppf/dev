//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/ppf/dev/internal/bossclear"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

// codexTUIStub builds a codex that, run bare, records its marker and argv, draws Codex's empty input box (again at each turn's end) and takes
// each line typed into it, each bracketed paste, or message queued with codex queue, as a prompt: it runs dev state --codex's hooks for it as Codex
// does (SessionStart before the first, then UserPromptSubmit and, unless that blocked it, Stop), writes it to its
// rollout and logs the UserPromptSubmit hook's output. codex queue appends the message to the queue file. Files go to
// $CODEX_STUB_DIR.
func codexTUIStub(t *testing.T, dir string) {
	t.Helper()
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "main.go"), `package main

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

func appendLine(path string, v any) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(v); err != nil {
		panic(err)
	}
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "debug" && os.Args[2] == "models" {
		fmt.Println("{\"models\":[{\"slug\":\"gpt-6.3-astra\",\"supported_reasoning_levels\":[{\"effort\":\"medium\"}]}]}")
		return
	}
	dir := os.Getenv("CODEX_STUB_DIR")
	if len(os.Args) > 1 && os.Args[1] == "queue" {
		for i, a := range os.Args {
			if a == "--message" {
				appendLine(filepath.Join(dir, "queue"), os.Args[i+1])
			}
		}
		return
	}
	_ = os.WriteFile(filepath.Join(dir, "env"), []byte(os.Getenv("DEV_AGENT")+"\n"+strings.Join(os.Args[1:], "\n")), 0o600)
	const box = "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n"
	// Asks for bracketed pastes, before the box a paste waits for
	fmt.Print("\x1b[?2004h" + box)
	prompts := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			p := sc.Text()
			if strings.HasPrefix(p, "\x1b[200~") {
				for !strings.HasSuffix(p, "\x1b[201~") && sc.Scan() {
					p += "\n" + sc.Text()
				}
				p = strings.TrimSuffix(strings.TrimPrefix(p, "\x1b[200~"), "\x1b[201~")
			}
			prompts <- p
		}
	}()
	go func() {
		done := 0
		for range time.Tick(200 * time.Millisecond) {
			data, _ := os.ReadFile(filepath.Join(dir, "queue"))
			// A read during a write may end mid-line: only whole lines count
			data = data[:bytes.LastIndexByte(data, '\n')+1]
			lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
			for ; len(data) > 0 && done < len(lines); done++ {
				var m string
				_ = json.Unmarshal(lines[done], &m)
				prompts <- m
			}
		}
	}()
	cwd, _ := os.Getwd()
	rollout := filepath.Join(dir, "rollout.jsonl")
	hook := func(event, state string, extra map[string]any) string {
		in := map[string]any{"session_id": "stub-thread", "transcript_path": rollout, "cwd": cwd, "hook_event_name": event}
		for k, v := range extra {
			in[k] = v
		}
		data, _ := json.Marshal(in)
		cmd := exec.Command(os.Getenv("DEV_BIN"), "state", "--codex", state)
		cmd.Stdin = bytes.NewReader(data)
		out, _ := cmd.Output()
		return string(out)
	}
	first := true
	for p := range prompts {
		if first {
			hook("SessionStart", "idle", map[string]any{"source": "startup"})
			first = false
		}
		out := hook("UserPromptSubmit", "working", map[string]any{"prompt": p})
		appendLine(filepath.Join(dir, "hook-out"), out)
		if strings.Contains(out, "\"block\"") {
			continue
		}
		appendLine(rollout, map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user",
			"content": []map[string]string{{"type": "input_text", "text": p}}}})
		fmt.Print(box)
		hook("Stop", "idle", map[string]any{"stop_hook_active": false})
	}
}
`)
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "codex"), "main.go")
	build.Dir = src
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build codex stub: %v\n%s", err, out)
	}
}

// The hooks.json a Codex boss needs, to be closed with "}}"; the stub runs its hooks itself, so it only passes dev's check.
const (
	codexHooks     = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"dev state --codex working"}]}],"Stop":[{"hooks":[{"command":"dev state --codex idle"}]}]`
	codexStartHook = `,"SessionStart":[{"hooks":[{"command":"dev state --codex idle"}]}]`
)

// codexTrust is the config.toml trusting the hooks in hooksFile, its path resolved as Codex keys them.
func codexTrust(hooksFile string) string {
	trust := ""
	for _, event := range []string{"user_prompt_submit", "stop", "session_start"} {
		trust += "[hooks.state.\"" + hooksFile + ":" + event + ":0:0\"]\ntrusted_hash = \"sha256:stub\"\n"
	}
	return trust
}

// dev boss <project> --agent codex starts the project's boss on Codex once its agents entry allows it: its rules as
// developer_instructions, the marker set, idle once its input box shows. Its hooks record its thread; a board answer
// reaches it through codex queue with a batch id, and the same batch delivered again is blocked by dev's hook. A
// command only the user runs refuses its pane.
func TestCodexBoss(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	codexTUIStub(t, stubs)
	stubDir, codexHome := filepath.Join(d.tmp, "codexstub"), filepath.Join(d.tmp, "codexhome")
	if err := os.MkdirAll(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Resolved, as Codex keys its trust by the resolved CODEX_HOME
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	codexHome, err := filepath.EvalSymlinks(codexHome)
	if err != nil {
		t.Fatal(err)
	}
	hooksFile := filepath.Join(codexHome, "hooks.json")
	writeFile(t, filepath.Join(codexHome, "config.toml"), codexTrust(hooksFile))
	writeFile(t, hooksFile, codexHooks+"}}")
	for k, v := range map[string]string{"CODEX_STUB_DIR": stubDir, "DEV_BIN": devBin, "CODEX_HOME": codexHome} {
		d.T("set-environment", "-g", k, v)
	}
	repo, plain := tempDir(t), tempDir(t)
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	cfg := t.TempDir()
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), "[[project]]\nname = \"p\"\npath = \""+repo+"\"\nagents = [\"codex\"]\n\n[[project]]\nname = \"q\"\npath = \""+plain+"\"\n")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "CODEX_STUB_DIR="+stubDir, "CODEX_HOME="+codexHome), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(stubDir, name))
		return string(data)
	}

	_, errOut, status := runDev(env, "", "boss", "q", "--background", "--agent", "codex", "--no-serve")
	check(t, "a project that doesn't allow codex", status+" "+errOut, "1 ❌ project q doesn't allow codex (its agents entry in projects.toml allows claude)\n")
	_, errOut, status = runDev(env, "", "boss", "--agent", "codex")
	check(t, "the manager", status+" "+errOut, "1 ❌ the manager runs on Claude or agy: --agent codex needs a project\n")
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "codex", "--effort", "high", "--no-serve")
	check(t, "an effort without a model", status+" "+errOut, "1 ❌ --effort for --agent codex needs --model: each model takes its own efforts\n")

	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "codex", "--no-serve")
	check(t, "no SessionStart hook", status+" "+errOut, "1 ❌ codex runs no dev state --codex hooks (see the README's Codex state) on SessionStart (checked "+hooksFile+"): a Codex boss gets no inbox or start list without them\n")
	writeFile(t, hooksFile, codexHooks+codexStartHook+"}}")

	projects := filepath.Join(cfg, "dev", "projects.toml")
	open, err := os.ReadFile(projects)
	if err != nil {
		t.Fatal(err)
	}
	listed := "[selector.models]\ncodex = [\"gpt-6.2-sol\", \"gpt-6.3-astra\"]\n\n" + string(open)
	writeFile(t, projects, listed)
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "codex", "--no-serve")
	check(t, "several allowed models need a choice", status+" "+errOut, "1 ❌ p: codex requires --model from the allowed models list (gpt-6.2-sol, gpt-6.3-astra in "+projects+")\n")
	writeFile(t, projects, "[selector.models]\ncodex = [\"gpt-6.3-astra\"]\n\n"+string(open))

	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "codex", "--no-serve", "--timeout", "30s")
	check(t, "codex boss", status+" "+errOut, "0 ")
	check(t, "agent recorded", d.T("show-option", "-qv", "-t", "=boss-p:", "@dev_boss_agent"), "codex")
	pane := ""
	for _, l := range strings.Split(d.T("list-panes", "-t", "=boss-p:1", "-F", "#{pane_id} #{@dev_boss_pane} #{@agent_state}"), "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[1] == "coordinator" {
			pane = f[0]
			check(t, "idle once its box shows", f[2], "idle")
		}
	}
	if pane == "" {
		t.Fatal("no coordinator pane")
	}
	started := strings.Split(read("env"), "\n")
	check(t, "marker", started[0], "codex")
	check(t, "sole allowed model in argv", arg(started, "-m"), "gpt-6.3-astra")
	if !slices.Contains(started, `default_permissions="dev-boss"`) || !slices.ContainsFunc(started, func(a string) bool { return strings.HasPrefix(a, "developer_instructions=") }) {
		t.Errorf("❌ codex argv %q lacks its sandbox or rules", started)
	}
	// Its memory server, run with no more of the environment than Codex gives one, saves to the memory of dev's config
	var server struct {
		V struct {
			Command string
			Args    []string
			Env     map[string]string
		}
	}
	for _, a := range started {
		if value, ok := strings.CutPrefix(a, "mcp_servers.dev_memory="); ok {
			if _, err := toml.Decode("v = "+value, &server); err != nil {
				t.Fatalf("%s: %v", value, err)
			}
		}
	}
	if server.V.Command == "" {
		t.Fatalf("no memory server in codex argv %q", started)
	}
	save := exec.Command(server.V.Command, server.V.Args...)
	// A home of its own: a server that missed dev's directories must not reach the real ones
	save.Env = []string{"HOME=" + t.TempDir()}
	for k, v := range server.V.Env {
		save.Env = append(save.Env, k+"="+v)
	}
	save.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save","arguments":{"topic":"fact","description":"d","body":"b"}}}`)
	if out, err := save.CombinedOutput(); err != nil || !strings.Contains(string(out), `"isError":false`) {
		t.Errorf("save: %s, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(cfg, "dev", "memory", "p", "fact.md")); err != nil {
		t.Error(err)
	}
	if data, err := os.ReadFile(filepath.Join(d.tmp, "state", "dev", "memory-saves.jsonl")); err != nil || !strings.Contains(string(data), `"agent":"codex","session":"boss-p","project":"p","note":"fact"`) {
		t.Errorf("save record: %s, %v", data, err)
	}
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "claude", "--no-serve")
	check(t, "another agent for it", status+" "+errOut, "1 ❌ boss boss-p runs codex, not claude: --agent only applies to a new boss\n")

	boss := append(slices.Clone(env), "TMUX_PANE="+pane, "DEV_AGENT=codex")
	askAnswered := func(q string) {
		t.Helper()
		out, errOut, status := runDev(boss, "", "todo", "ask", q, "--option", "Yes", "--option", "No", "--details", "why")
		check(t, "ask "+q, status+" "+errOut, "0 ")
		// "asked <n> · …"; the numbers start again once the whole list is finished
		n, _, _ := strings.Cut(strings.TrimPrefix(out, "asked "), " ")
		_, errOut, status = runDev(env, "", "todo", "answer", "boss-p", n, "Yes")
		check(t, "the user answers "+q, status+" "+errOut, "0 ")
	}

	// No prompt yet, so no thread: the first batch is pasted into its empty box, and its prompt makes the thread known
	askAnswered("Merge?")
	waitFor(t, "first batch pasted, thread recorded", func() bool {
		return strings.Contains(read("rollout.jsonl"), `you answered #1`) && d.T("show-option", "-pqv", "-t", pane, "@dev_codex_thread") == "stub-thread"
	})
	check(t, "codex found by its hooks", d.T("show-option", "-pqv", "-t", pane, "@dev_codex_bin"), filepath.Join(stubs, "codex"))
	check(t, "first batch not queued", read("queue"), "")

	_, errOut, status = runDev(boss, "", "todo", "answer", "boss-p", "1", "Yes")
	check(t, "its pane can't answer as the user", fmt.Sprint(status, " ", strings.Contains(errOut, "refused in an agent's session")), "1 true")

	// Its first turn over: its Stop hook would hand it the next answer, with nothing left to queue
	waitFor(t, "idle after the first batch", func() bool { return d.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" })
	askAnswered("Tag?")
	waitFor(t, "next batch queued to the thread and shown", func() bool {
		return strings.Contains(read("queue"), `[dev boss inbox] batch b1,`) && strings.Contains(read("rollout.jsonl"), `batch b1,`)
	})
	queued := strings.SplitN(read("queue"), "\n", 2)[0]
	if !strings.Contains(queued, "Tag?") || !strings.Contains(queued, "if you acted on b1 already") {
		t.Errorf("❌ queued batch %s", queued)
	}
	waitFor(t, "idle after b1", func() bool { return d.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" })

	// The same batch delivered again (a resend whose first copy arrived): dev's hook blocks it, and the pane stays idle
	writeFile(t, filepath.Join(stubDir, "queue"), read("queue")+queued+"\n")
	waitFor(t, "repeat blocked", func() bool { return strings.Contains(read("hook-out"), `\"decision\":\"block\"`) })
	if lines := strings.Split(strings.TrimSpace(read("hook-out")), "\n"); !strings.Contains(lines[len(lines)-1], "batch b1 arrived before") {
		t.Errorf("❌ last hook output %s, want b1's repeat blocked", lines[len(lines)-1])
	}
	check(t, "idle after the blocked copy", d.T("show-option", "-pqv", "-t", pane, "@agent_state"), "idle")
	if strings.Count(read("rollout.jsonl"), "batch b1,") != 1 {
		t.Error("❌ the blocked copy ran")
	}
	askAnswered("Release?")
	waitFor(t, "the next batch still goes", func() bool { return strings.Contains(read("rollout.jsonl"), `batch b2,`) })

	writeFile(t, projects, "[selector.models]\ncodex = [\"gpt-6.2-sol\"]\n\n"+string(open))
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "codex", "--no-serve", "--timeout", "30s")
	check(t, "a running boss keeps its model", status+" "+errOut, "0 ")

	// Idle past the limit with no workers: its manager is offered its close, and can close it
	waitFor(t, "idle after b2", func() bool { return d.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" })
	t.Setenv("XDG_STATE_HOME", filepath.Join(d.tmp, "state"))
	t.Setenv("CODEX_STUB_DIR", stubDir) // Deliver runs the stub's codex queue from this process
	// A batch gone unseen is queued again without the note on an item ticked since
	pb, ok, err := inbox.Here(d.tmux, pane)
	if !ok || err != nil {
		t.Fatalf("❌ no boss-p inbox: %v", err)
	}
	// Off meanwhile, so no round of its previews takes them first. boss-x's list can't be read: its note stays, reported
	d.T("set-option", "-t", "=boss-p:", "@dev_boss_inbox", "off")
	unread := filepath.Join(d.tmp, "state", "dev", "todo", config.ServerKey(d.T("display", "-p", "#{socket_path}"))+"-boss-x.json")
	writeFile(t, unread, "{")
	for _, n := range []inbox.Note{inbox.UserDoing("boss-p", 99, "gone", "", false, false), inbox.UserDoing("boss-x", 1, "unread", "", false, true), {Worker: "w", Kind: inbox.Finished, Text: "still news", Key: "1"}} {
		if _, err := pb.Box.Add(n, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if q, _, err := pb.Box.TakeForCodex(time.Now(), false); err != nil || !strings.Contains(q.Text, "the user is on #99") {
		t.Fatalf("❌ first send %q, %v", q.Text, err)
	}
	unseen := control.Clock{Now: func() time.Time { return time.Now().Add(6 * time.Minute) }, Sleep: time.Sleep}
	if err := inbox.Deliver(d.tmux, unseen, pb); err == nil || !strings.Contains(err.Error(), "boss-x.json") {
		t.Errorf("❌ resend: %v, want the list not read", err)
	}
	if err := os.Remove(unread); err != nil {
		t.Fatal(err)
	}
	d.T("set-option", "-u", "-t", "=boss-p:", "@dev_boss_inbox")
	waitFor(t, "b3 queued again and shown", func() bool { return strings.Contains(read("rollout.jsonl"), "batch b3,") })
	if q := read("queue"); !strings.Contains(q, "still news") || !strings.Contains(q, "boss-x #1") || strings.Contains(q, "the user is on #99") {
		t.Errorf("❌ queued again: %s", q)
	}
	waitFor(t, "idle after b3", func() bool { return d.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" })
	// A paste dev stopped in comes after a rest; taken past the 10 s between pastes
	d.T("set-option", "-t", "=boss-p:", "@dev_boss_inbox", "off")
	if _, err := pb.Box.Add(inbox.Note{Kind: inbox.Answered, Text: "stopped paste", Key: "answer 9\x00pending 1"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if bt, err := pb.Box.TakeForPaste(time.Now().Add(15*time.Second), false); err != nil || len(bt.Notes) != 1 {
		t.Fatalf("❌ paste %+v, %v", bt, err)
	}
	if err := inbox.Deliver(d.tmux, unseen, pb); err == nil || !strings.Contains(err.Error(), "the pasted batch went unshown") {
		t.Errorf("❌ stopped paste: %v", err)
	}
	waitFor(t, "the stopped paste shown", func() bool { return strings.Contains(read("rollout.jsonl"), "stopped paste") })
	d.T("set-option", "-u", "-t", "=boss-p:", "@dev_boss_inbox")
	waitFor(t, "idle after the paste", func() bool { return d.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" })
	d.T("new-session", "-d", "-s", "manager", "sleep 600")
	d.T("set-option", "-t", "=manager:", "@dev_herd", "1", ";", "set-option", "-t", "=boss-p:", "@dev_started_by", "manager")
	manager := d.T("display", "-t", "=manager:", "-p", "#{pane_id}")
	asManager := append(slices.Clone(env), "TMUX_PANE="+manager)
	for _, st := range [][2]string{{"idle", "SessionStart"}, {"working", "UserPromptSubmit"}} {
		_, errOut, status = runDev(asManager, `{"hook_event_name":"`+st[1]+`"}`, "state", st[0])
		check(t, "manager "+st[0], status+" "+errOut, "0 ")
	}
	late := control.Clock{Now: func() time.Time { return time.Now().Add(bossclear.IdleLimit + time.Minute) }, Sleep: time.Sleep}
	if err := bossclear.Offer(d.tmux, late, pane); err != nil {
		t.Fatal(err)
	}
	mb, ok, err := inbox.Here(d.tmux, manager)
	if !ok || err != nil {
		t.Fatalf("❌ no manager inbox: %v", err)
	}
	bt, err := mb.Box.Take()
	if err != nil {
		t.Fatal(err)
	}
	_, command, offered := strings.Cut(bt.String(), "close it? (dev agent close boss-p --if-free ")
	if !offered || !strings.Contains(bt.String(), "boss-p may be closed: idle ") {
		t.Fatalf("❌ no close note for a Codex boss: %s", bt.String())
	}
	out, errOut, status := runDev(asManager, "", "agent", "close", "boss-p", "--if-free", strings.TrimSuffix(strings.TrimSpace(command), ")"))
	check(t, "the manager closes it", status+" "+out+errOut, "0 Closed boss-p; its to do list stays\n")

	// Opened by the user in the foreground, where no start waits for its input box: its previews record it idle, and a
	// waiting note reaches it without a prompt
	writeFile(t, projects, string(open))
	// A new stub would run the old one's queue again
	writeFile(t, filepath.Join(stubDir, "queue"), "")
	d.T("switch-client", "-t", "=boot:")
	d.T("send-keys", "-t", "=boot:", "env "+tmux.ShellJoin("XDG_CONFIG_HOME="+cfg, "CODEX_HOME="+codexHome, "CLAUDECODE=", "DEV_AGENT=", "DEV_NO_SERVE=1", devBin, "boss", "p", "--agent", "codex"), "Enter")
	waitFor(t, "attached boss", func() bool {
		panes, _ := d.Try("list-panes", "-t", "=boss-p:1", "-F", "#{@dev_boss_pane} #{pane_id}")
		_, id, ok := strings.Cut("\n"+panes, "\ncoordinator ")
		pane, _, _ = strings.Cut(id, "\n")
		return ok && strings.Contains(d.T("capture-pane", "-p", "-t", pane), "› Ask Codex")
	})
	boss = append(slices.Clone(env), "TMUX_PANE="+pane, "DEV_AGENT=codex")
	waitFor(t, "idle by its previews", func() bool { return d.T("show-option", "-pqv", "-t", pane, "@agent_state") == "idle" })
	askAnswered("Deploy?")
	waitFor(t, "its first note came with no prompt", func() bool { return strings.Contains(read("rollout.jsonl"), `\"Deploy?\": Yes`) })

	d.T("kill-pane", "-t", pane)
	_, errOut, status = runDev(env, "", "boss", "p", "--background", "--agent", "codex", "--no-serve", "--timeout", "10s")
	check(t, "its codex gone", status+" "+errOut, "1 ❌ boss-p has no running codex: unless it is still starting, close the session, then run dev boss p --agent codex\n")
}
