//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestResurrectCodexBoss(t *testing.T) {
	t.Setenv("DEV_PROOF", "1")
	home := tmuxHome(t)
	save := filepath.Join(home, "plugins/tmux-resurrect/scripts/save.sh")
	restore := filepath.Join(home, "plugins/tmux-resurrect/scripts/restore.sh")
	requireFiles(t, save, restore, filepath.Join(home, "plugins/tmux-resurrect/scripts/helpers.sh"))
	resurrectDir, project, stubDir := tempDir(t), tempDir(t), tempDir(t)
	shell := filepath.Join(writeStubs(t, tempDir(t), `[ "$1" = -l ] && [ "$2" = -i ] && shift 2
exec /bin/bash --noprofile --norc "$@"`, "bash"), "bash")
	d := newDevServer(t, resurrectConf(resurrectDir)+"set -g default-shell "+shellQuote(shell)+"\nset -g @dev_notify off\n")
	codexTUIStub(t, filepath.SplitList(d.path)[0])
	codexHome := filepath.Join(stubDir, "codex home")
	hooksFile := filepath.Join(codexHome, "hooks.json")
	writeFile(t, hooksFile, codexHooks+codexStartHook+"}}")
	writeFile(t, filepath.Join(codexHome, "config.toml"), codexTrust(hooksFile))
	setEnv := func(codexHome string) {
		d.T("set-environment", "-g", "CODEX_STUB_DIR", stubDir)
		d.T("set-environment", "-g", "DEV_BIN", devBin)
		d.T("set-environment", "-g", "CODEX_HOME", codexHome)
	}
	setEnv(codexHome)
	env := d.scriptEnv(writeProjectWithAgents(t, "app", project, "codex"), "CODEX_HOME="+codexHome, "TMUX_PANE=", "DEV_AGENT=", "CLAUDECODE=")
	if _, stderr, status := runDev(env, "", "boss", "app", "--background", "--agent", "codex", "--no-serve", "--timeout", "30s"); status != "0" {
		t.Fatalf("start Codex boss: exit %s: %s", status, stderr)
	}
	const target = "=boss-app:"
	// Record model and effort without making the stub implement Codex's model catalog.
	d.T("set-option", "-t", target, "@dev_model", "gpt-a")
	d.T("set-option", "-t", target, "@dev_effort", "high")
	recordThread := func() {
		t.Helper()
		pane := d.T("list-panes", "-t", target, "-f", "#{==:#{@dev_boss_pane},coordinator}", "-F", "#{pane_id}")
		d.T("send-keys", "-t", pane, "hello", "Enter")
		waitFor(t, "Codex hook records the thread and home", func() bool {
			got, _ := d.Try("display", "-p", "-t", pane, "#{@dev_codex_thread}|#{@dev_codex_home}")
			return got == "stub-thread|"+codexHome
		})
	}
	recordThread()
	d.T("run-shell", save+" quiet")
	last, err := os.Readlink(filepath.Join(resurrectDir, "last"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(resurrectDir, last+".dev"))
	if err != nil {
		t.Fatal(err)
	}
	saved := "\tcodex\tstub-thread\t" + filepath.Join(stubDir, "rollout.jsonl") + "\t" + project + "\t" + strconv.Quote(codexHome) + "\n"
	if !strings.Contains(string(data), saved) {
		t.Errorf("Codex thread and home missing from snapshot: %s", data)
	}
	log := filepath.Join(stubDir, "env")
	if err := os.Truncate(log, 0); err != nil {
		t.Fatal(err)
	}

	d.kill()
	d.T("new-session", "-d", "-s", "boot")
	setEnv(filepath.Join(stubDir, "other home"))
	d.T("run-shell", restore+" quiet")
	check(t, "Codex boss restored", d.T("show-option", "-qv", "-t", target, "@dev_herd")+"/"+d.T("show-option", "-qv", "-t", target, "@dev_boss_agent"), "1/codex")
	// No hook reports before the first prompt
	d.T("run-shell", save+" quiet")
	if last, err = os.Readlink(filepath.Join(resurrectDir, "last")); err != nil {
		t.Fatal(err)
	}
	if data, err = os.ReadFile(filepath.Join(resurrectDir, last+".dev")); err != nil || !strings.Contains(string(data), saved) {
		t.Errorf("a save before the first prompt lost the thread: %v %s", err, data)
	}
	recordThread()
	data, err = os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(data), "\n")
	if !strings.HasPrefix(string(data), "codex\nresume\nstub-thread\n-m\ngpt-a\n-c\nmodel_reasoning_effort=high\n") ||
		!slices.Contains(args, `default_permissions="dev-boss"`) || !slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "developer_instructions=") }) {
		t.Errorf("restored Codex command: %.300q", data)
	}
	if !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "mcp_servers.dev_memory=") && strings.Contains(a, `"memory", "mcp", "app", "boss-app"`)
	}) {
		t.Errorf("restored Codex has no memory server: %.2000q", data)
	}
	check(t, "no Codex restore warnings", d.T("show", "-gqv", "@dev_resurrect_warnings"), "")
}

// A saved boss comes back as a boss: marked, its coordinator resumed into its conversation with the
// coordinator prompt, its previews and sidebar back, so the first `dev boss` of a server attaches it. A plain session named
// like a boss stays plain.
func TestResurrectBoss(t *testing.T) {
	home := tmuxHome(t)
	save := filepath.Join(home, "plugins/tmux-resurrect/scripts/save.sh")
	requireFiles(t, filepath.Join(home, "plugins/tmux-resurrect/scripts/restore.sh"), save, filepath.Join(home, "plugins/tmux-resurrect/scripts/helpers.sh"))
	dir, resurrectDir := tempDir(t), tempDir(t)
	d := newDevServer(t, resurrectConf(resurrectDir))
	env := d.scriptEnv(writeProjects(t, [2]string{"app", dir}))
	display := func(target, format string) string {
		out, _ := d.Try("display", "-t", target, "-p", format)
		return out
	}
	openBoss := func(desc string, flags ...string) {
		t.Helper()
		cmd := exec.Command(devBin, append([]string{"boss", "app"}, flags...)...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dev boss app (%s): %v: %s", desc, err, out)
		}
		check(t, "client on the boss ("+desc+")", d.T("list-clients", "-F", "#{client_session}"), "boss-app")
	}

	openBoss("new", "--model", "opus", "--effort", "high")
	started, err := os.ReadFile(d.bossStart("boss-app"))
	if err != nil {
		t.Fatal(err)
	}
	coordinator := display("=boss-app:1.2", "#{pane_id}")
	if start := display(coordinator, "#{pane_start_command}"); !strings.Contains(start, `'pty-wrap' '--' 'claude' '--model' 'opus' '--effort' 'high' '--settings' '{\"hooks\":`) {
		t.Errorf("coordinator not started with the model and effort: %q", start)
	}
	flagged := exec.Command(devBin, "boss", "app", "--effort", "low")
	flagged.Env = env
	out, err := flagged.CombinedOutput()
	check(t, "another effort for an existing boss", boolStr(err != nil)+" "+string(out),
		"1 ❌ session boss-app was started with --effort high, not low: --model and --effort only apply to a new session\n")
	waitFor(t, "previews running", func() bool { return display("=boss-app:1.3", "#{pane_current_command}") == "dev" })
	transcript := filepath.Join(tempDir(t), "b1.jsonl")
	writeFile(t, transcript, "{}\n")
	hook := exec.Command(devBin, "state", "idle")
	hook.Env = d.scriptEnv("TMUX_PANE=" + coordinator)
	hook.Stdin = strings.NewReader(`{"session_id":"b1","transcript_path":"` + transcript + `"}`)
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("dev state idle in the coordinator: %v\n%s", err, out)
	}
	d.T("new-session", "-d", "-s", "worker", "-c", dir)
	d.T("set-option", "-t", "=worker:", "@dev_started_by", "boss-app")
	d.T("new-session", "-d", "-s", "boss-zzz")
	d.T("run-shell", save+" quiet")
	last, _ := os.Readlink(filepath.Join(resurrectDir, "last"))
	state, _ := os.ReadFile(filepath.Join(resurrectDir, last+".dev"))
	check(t, "boss saved", string(state), "boss-app\tapp\t1.1\n:started_by\tworker\tboss-app\n:started_with\tboss-app\topus\thigh\n:boss\tboss-app\t1.2\t1.3\n"+
		":agent\tboss-app\t1.2\tclaude\tb1\t"+transcript+"\t"+dir+"\n")
	if err := os.Truncate(d.stubLog, 0); err != nil {
		t.Fatal(err)
	}

	// Cold start: the server's first dev is `dev boss app`, which restores before it opens the boss
	d.kill()
	d.T("new-session", "-d", "-s", "boot")
	d.T("set-option", "-gu", "@dev_restored")
	d.outer.T("send-keys", "-t", "out", "TMUX= tmux -L "+d.socket+" attach -t boot", "Enter")
	waitFor(t, "client attached again", func() bool {
		c, _ := d.Try("list-clients", "-F", "#{client_session}")
		return c == "boot"
	})
	// Restoring and attaching without flags keeps the saved effort (high) rather than reapplying the default (medium)
	openBoss("restored")
	// A restore counts as a start: a close before it no longer says the boss is closed
	if again, err := os.ReadFile(d.bossStart("boss-app")); err != nil || string(again) == string(started) {
		t.Errorf("start after the restore = %s, %v; want a new one", again, err)
	}
	sessions := strings.Split(d.T("ls", "-F", "#{session_name}"), "\n")
	sort.Strings(sessions)
	check(t, "sessions restored", strings.Join(sessions, " "), "boot boss-app boss-zzz worker")
	check(t, "boss marked, the look-alike not", d.T("show-option", "-qv", "-t", "=boss-app:", "@dev_herd")+"/"+
		d.T("show-option", "-qv", "-t", "=boss-zzz:", "@dev_herd"), "1/")
	coordinator, previews := display("=boss-app:1.2", "#{pane_id}"), display("=boss-app:1.3", "#{pane_id}")
	waitFor(t, "coordinator resumed", func() bool {
		log, _ := os.ReadFile(d.stubLog)
		return strings.Contains(string(log), coordinator+" claude")
	})
	log, _ := os.ReadFile(d.stubLog)
	// Its question and compaction hooks run this dev
	if line := strings.TrimSpace(string(log)); !strings.HasPrefix(line, coordinator+" claude --resume b1 --effort high --settings {\"hooks\":{\"PreToolUse\":[{\"hooks\":[{\"command\":\"'"+devBin+"' 'question' '--page'\"") ||
		!strings.Contains(line, `"SessionStart":[{"hooks":[{"command":"'`+devBin+`' 'state' 'idle'"`) ||
		!strings.Contains(line, `"matcher":"compact"}]}} --append-system-prompt-file `+d.promptFile("boss", "You are the coordinator")+" ") || !strings.HasSuffix(line, "--remote-control=boss-app") {
		t.Errorf("coordinator command: %q", line)
	}
	waitFor(t, "previews restarted", func() bool { return display(previews, "#{pane_current_command}") == "dev" })
	check(t, "previews command", boolStr(strings.Contains(display(previews, "#{pane_start_command}"), "boss --previews")), "1")
	check(t, "pane roles", d.T("show-option", "-pqv", "-t", coordinator, "@dev_boss_pane")+" "+
		d.T("show-option", "-pqv", "-t", previews, "@dev_boss_pane"), "coordinator previews")
	check(t, "coordinator in its directory", display(coordinator, "#{pane_current_path}"), dir)
	sidebar := d.T("show-option", "-qv", "-t", "=boss-app:", "@sidebar_pane")
	check(t, "sidebar rebuilt", devSidebarStart(display(sidebar, "#{pane_start_command}")), "true")
	check(t, "worker still the boss's", d.T("show-option", "-qv", "-t", "=worker:", "@dev_started_by"), "boss-app")
	check(t, "model and effort still the boss's", d.T("show-option", "-qv", "-t", "=boss-app:", "@dev_model")+" "+
		d.T("show-option", "-qv", "-t", "=boss-app:", "@dev_effort"), "opus high")
	check(t, "no restore warnings", d.T("show", "-gqv", "@dev_resurrect_warnings"), "")
	openBoss("again")
	check(t, "attached, not recreated", display("=boss-app:1.2", "#{pane_id}"), coordinator)

	d.T("send-keys", "-t", previews, "C-c")
	waitFor(t, "restored boss ends with its previews", func() bool {
		_, err := d.Try("has-session", "-t", "=boss-app:")
		return err != nil
	})
}

// A saved manager comes back as the manager: its coordinator with the manager's prompt, model and effort.
func TestResurrectManager(t *testing.T) {
	home := tmuxHome(t)
	save := filepath.Join(home, "plugins/tmux-resurrect/scripts/save.sh")
	requireFiles(t, filepath.Join(home, "plugins/tmux-resurrect/scripts/restore.sh"), save, filepath.Join(home, "plugins/tmux-resurrect/scripts/helpers.sh"))
	resurrectDir := tempDir(t)
	d := newDevServer(t, resurrectConf(resurrectDir))
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	env := d.scriptEnv(writeProjects(t, [2]string{"app", tempDir(t)}))
	bare := exec.Command(devBin, "boss", "--timeout", "30s")
	bare.Env = env
	if out, err := bare.CombinedOutput(); err != nil {
		t.Fatalf("dev boss: %v: %s", err, out)
	}
	d.T("run-shell", save+" quiet")
	last, _ := os.Readlink(filepath.Join(resurrectDir, "last"))
	state, _ := os.ReadFile(filepath.Join(resurrectDir, last+".dev"))
	for _, line := range []string{":started_with\tmanager\topus\tmedium\n", ":boss\tmanager\t1.1\t1.2\n"} {
		if !strings.Contains(string(state), line) {
			t.Errorf("saved state lacks %q:\n%s", line, state)
		}
	}

	d.kill()
	d.T("new-session", "-d", "-s", "boot")
	d.T("set-option", "-gu", "@dev_restored")
	d.outer.T("send-keys", "-t", "out", "TMUX= tmux -L "+d.socket+" attach -t boot", "Enter")
	waitFor(t, "client attached again", func() bool {
		c, _ := d.Try("list-clients", "-F", "#{client_session}")
		return c == "boot"
	})
	// The server's first dev boss <project> restores; bare dev boss without a terminal doesn't, as --background
	first := exec.Command(devBin, "boss", "app")
	first.Env = env
	if out, err := first.CombinedOutput(); err != nil {
		t.Fatalf("dev boss app: %v: %s", err, out)
	}
	waitFor(t, "manager restored as a boss", func() bool {
		herd, _ := d.Try("show-option", "-qv", "-t", "=manager:", "@dev_herd")
		return herd == "1"
	})
	again := exec.Command(devBin, "boss")
	again.Env = env
	out, err := again.Output()
	check(t, "restored manager only printed", errStatus(err)+" "+string(out), "0 manager running: dev goto manager\n")
	start, _ := d.Try("display", "-t", "=manager:1.1", "-p", "#{pane_start_command}")
	if !strings.Contains(start, `'claude' '--model' 'opus' '--effort' 'medium' '--settings' '{\"disableClaudeAiConnectors\":true,\"hooks\":`) ||
		!strings.Contains(start, `\"matcher\":\"compact\"}]}}' '--autocompact' '300000' '--append-system-prompt-file' '`+d.promptFile("manager", "You are the manager")+"'") ||
		!strings.Contains(start, `'--remote-control=manager'`) {
		t.Errorf("restored manager's coordinator: %q", start)
	}
}
