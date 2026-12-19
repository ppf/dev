//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// dev agent start --kind starts the table's pick for the project: Codex where its agents entry allows codex, Claude
// where it has none, refusing codex there; a reused session, a --from takeover, a start without --kind and a close
// each write their line to the selector log.
func TestSelectorStart(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	if err := os.Rename(codexStubWith(t, `{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"medium"}]}]}`), filepath.Join(stubs, "codex")); err != nil {
		t.Fatal(err)
	}
	pilot, plain := newRepo(t, "", ""), newRepo(t, "", "")
	config := t.TempDir()
	writeFile(t, filepath.Join(config, "dev/projects.toml"), fmt.Sprintf(
		"[[project]]\nname = \"pilot\"\npath = %q\nagents = [\"codex\"]\n\n[[project]]\nname = \"plain\"\npath = %q\n", pilot, plain))
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	coord := d.T("display", "-t", "=coord:", "-p", "#{pane_id}")
	env := d.scriptEnv(append(gitEnv, "XDG_CONFIG_HOME="+config, "TMUX_PANE="+coord)...)
	start := func(args ...string) map[string]any {
		t.Helper()
		out, errOut, status := devAgent(env, "", append([]string{"start", "--json", "--timeout", "10s"}, args...)...)
		var a map[string]any
		if err := json.Unmarshal([]byte(out), &a); status != "0" || err != nil {
			t.Fatalf("❌ start %q: exit %s, %v: %s", args, status, err, errOut)
		}
		return a
	}

	w1 := start("pilot", "w1", "--kind", "scoped-code", "--item", "7")
	check(t, "pilot's pick", fmt.Sprint(w1["agent"], " ", w1["model"], " ", w1["effort"]), "Codex gpt-6.3-astra medium")
	if args := agentArgs(t, d, fmt.Sprint(w1["pane"])); !strings.Contains(args, "codex -m gpt-6.3-astra -c model_reasoning_effort=medium") {
		t.Errorf("❌ codex not started with the pick: %q", args)
	}
	// --item marks the worker's session with its boss's list and item, for dev bot todo done
	check(t, "--item marked", d.T("show-options", "-v", "-t", "=pilot-w1:", "@dev_item"), "coord:7")
	_, errOut, status := devAgent(env, "", "start", "plain", "w2", "--kind", "scoped-code", "--agent", "codex", "--override", "why")
	check(t, "codex refused without an agents entry", status+" "+errOut,
		"1 ❌ plain: the project doesn't allow codex (its agents entry in projects.toml allows claude): not even with --override\n")
	_, errOut, status = devAgent(env, "", "start", "plain", "w-plain-codex", "--agent", "codex")
	check(t, "codex refused even without --kind when not in agents", status+" "+errOut,
		"1 ❌ plain: the project doesn't allow codex (its agents entry in projects.toml allows claude)\n")
	w2 := start("plain", "w2", "--kind", "scoped-code", "--item", "8")
	check(t, "plain's pick", fmt.Sprint(w2["agent"], " ", w2["model"], " ", w2["effort"]), "Claude sonnet medium")
	_, errOut, status = devAgent(env, "", "start", "pilot", "w1", "--kind", "feature")
	if status != "1" || !strings.HasSuffix(errOut, "❌ session pilot-w1 already runs Codex, not claude\n") {
		t.Errorf("❌ reused session against another pick: exit %s: %s", status, errOut)
	}
	_, errOut, status = devAgent(env, "", "start", "pilot", "w1", "--kind", "feature", "--agent", "claude", "--model", "opus")
	if status != "1" || !strings.HasSuffix(errOut, "❌ session pilot-w1 was started with --model gpt-6.3-astra, not opus: --model and --effort only apply to a new session\n") {
		t.Errorf("❌ reused session against another pick's flags: exit %s: %s", status, errOut)
	}
	// Refused before openProject, which would make the missing worktree again
	gone := filepath.Join(pilot, ".claude", "worktrees", "w1")
	if err := os.Rename(gone, gone+".away"); err != nil {
		t.Fatal(err)
	}
	_, errOut, status = devAgent(env, "", "start", "pilot", "w1", "--agent", "claude")
	check(t, "another agent for a running session", status+" "+errOut, "1 ❌ session pilot-w1 already runs Codex, not claude\n")
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("❌ the refused start made the worktree: %v", err)
	}
	if err := os.Rename(gone+".away", gone); err != nil {
		t.Fatal(err)
	}
	_, errOut, status = devAgent(env, "", "start", "plain", "w6", "--kind", "scoped-code", "--effort", "ultra")
	check(t, "ultra without codex", status+" "+errOut, "1 ❌ unknown --effort \"ultra\", want low, medium, high, xhigh, max\n")
	start("pilot", "w1", "--kind", "scoped-code")
	_, errOut, status = devAgent(env, "", "start", "pilot", "w1", "--kind", "feature", "--agent", "codex", "--change", "hard", "--reason", "race")
	if status != "1" || !strings.Contains(errOut, "was started with --effort medium, not high") {
		t.Errorf("reusing medium Codex for hard work: exit %s: %s", status, errOut)
	}
	_, errOut, status = devAgent(env, "", "start", "--from", "plain-w2", "--kind", "hardest", "--effort", "medium")
	check(t, "takeover's effort alone keeps the pick's model", status+" "+errOut,
		"1 ❌ plain: claude opus medium is outside the hardest row for this project (claude opus high; claude fable medium): pick one of them, or pass --override \"<why>\"\n")
	const whyHint = "add --why limit|stuck|wrong|other"
	_, errOut, status = devAgent(env, "", "start", "--from", "plain-w2", "--kind", "hardest", "--agent", "claude", "--effort", "medium", "--why", "slow")
	check(t, "a --why off the list", status+" "+errOut, "1 ❌ --why goes with --from, and is one of limit, stuck, wrong, other\n")
	_, errOut, status = devAgent(env, "", "start", "plain", "w6", "--why", "stuck")
	check(t, "--why without --from", status+" "+errOut, "1 ❌ --why goes with --from, and is one of limit, stuck, wrong, other\n")
	out, errOut, status := devAgent(env, "", "start", "--json", "--timeout", "10s", "--from", "plain-w2", "--kind", "hardest", "--agent", "claude", "--effort", "medium", "--item", "8", "--why", "stuck")
	var took map[string]any
	if err := json.Unmarshal([]byte(out), &took); status != "0" || err != nil || !strings.Contains(errOut, "New session: claude fable medium\n") {
		t.Fatalf("❌ takeover: exit %s, %v: %s", status, err, errOut)
	}
	if strings.Contains(errOut, whyHint) {
		t.Errorf("❌ a takeover with --why reminds of it: %s", errOut)
	}
	check(t, "takeover's --agent and --effort reach another model of the row", fmt.Sprint(took["agent"], " ", took["model"], " ", took["effort"]), "Claude fable medium")
	check(t, "takeover's --item marked", d.T("show-options", "-v", "-t", "=plain-w2:", "@dev_item"), "coord:8")
	start("plain", "w3", "--model", "haiku")
	// Reused: the override was not used, so its line carries none
	start("plain", "w3", "--kind", "scoped-code", "--model", "haiku", "--override", "why")
	if _, errOut, status := devAgent(env, "", "close", "plain-w3"); status != "0" {
		t.Fatalf("❌ close plain-w3: exit %s: %s", status, errOut)
	}

	raw, err := os.ReadFile(filepath.Join(d.tmp, "state", "dev", "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e struct {
			Event, Session, Kind, Agent, Model, Effort string
			Pick                                       struct{ Agent string }
			Item                                       int
			Reused                                     bool
			Delivered                                  *bool
			Override, Why                              string
		}
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("❌ log line %q: %v", l, err)
		}
		line := fmt.Sprintf("%s %s %s %s %s %s pick=%s item=%d reused=%v", e.Event, e.Session, e.Kind, e.Agent, e.Model, e.Effort, e.Pick.Agent, e.Item, e.Reused)
		if e.Override != "" {
			line += " override=" + e.Override
		}
		if e.Delivered != nil {
			line += fmt.Sprintf(" delivered=%v", *e.Delivered)
		}
		if e.Why != "" {
			line += " why=" + e.Why
		}
		lines = append(lines, line)
	}
	check(t, "selector log", strings.Join(lines, "\n"), strings.Join([]string{
		"start pilot-w1 scoped-code codex gpt-6.3-astra medium pick=codex item=7 reused=false",
		"start plain-w2 scoped-code claude sonnet medium pick=claude item=8 reused=false",
		"start pilot-w1 scoped-code codex gpt-6.3-astra medium pick= item=0 reused=true",
		"close plain-w2     pick= item=0 reused=false delivered=false",
		"takeover plain-w2 hardest claude fable medium pick=claude item=8 reused=false why=stuck",
		"start plain-w3 none claude haiku  pick= item=0 reused=false",
		"start plain-w3 scoped-code claude haiku  pick= item=0 reused=true",
		"close plain-w3     pick= item=0 reused=false delivered=true",
	}, "\n"))

	// A running session keeps its model. A new one must choose when several are allowed.
	projects := filepath.Join(config, "dev/projects.toml")
	entries, err := os.ReadFile(projects)
	if err != nil {
		t.Fatal(err)
	}
	const capped = "[selector]\nmax_codex_workers = 1\n\n"
	writeFile(t, projects, capped+"[selector.models]\ncodex = [\"gpt-6.3-astra\", \"gpt-6.2-sol\"]\n\n"+string(entries))
	start("pilot", "w1", "--agent", "codex")
	_, errOut, status = devAgent(env, "", "start", "pilot", "w4", "--agent", "codex")
	check(t, "several models require a choice", status+" "+errOut, "1 ❌ pilot: codex requires --model from the allowed models list (gpt-6.3-astra, gpt-6.2-sol in "+projects+")\n")

	sole := "[selector.models]\ncodex = [\"gpt-6.3-astra\"]\n\n" + string(entries)
	writeFile(t, projects, capped+sole)
	_, errOut, status = devAgent(env, "", "start", "pilot", "w4", "--agent", "codex")
	check(t, "sole model still subject to the cap", status+" "+errOut, "1 ❌ pilot: codex cap 1/1 reached (pilot-w1) (wait for one to finish or pass --kind to fall back automatically)\n")

	for _, args := range [][]string{
		{"pilot", "w4", "--agent", "codex", "--effort", "high"},
		{"--from", "pilot-w1", "--agent", "codex", "--effort", "high"},
		{"pilot", "w4", "--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"},
	} {
		_, errOut, status = devAgent(env, "", append([]string{"start"}, args...)...)
		check(t, fmt.Sprint("effort validation for ", args), status+" "+errOut, "1 ❌ --model gpt-6.3-astra doesn't take --effort high, want medium\n")
	}
	_, errOut, status = devAgent(env, "", "start", "pilot", "w4", "--agent", "codex", "--boss", "nosuch")
	if status != "1" || !strings.Contains(errOut, "nosuch") {
		t.Errorf("❌ a wrong --boss: exit %s: %s", status, errOut)
	}

	// --from: a model off the list is refused with the worker still there, and the worker doesn't fill the cap against itself
	for _, flags := range [][]string{nil, {"--kind", "scoped-code", "--override", "why"}} {
		_, errOut, status = devAgent(env, "", append([]string{"start", "--from", "pilot-w1", "--agent", "codex", "--model", "gpt-6.2-astra"}, flags...)...)
		check(t, "takeover off the list", status+" "+errOut,
			"1 ❌ pilot: model \"gpt-6.2-astra\" for codex is not on the allowed models list (gpt-6.3-astra in "+projects+")\n")
	}
	// The stub runs no hooks: idle, as its start would record it
	for k, v := range map[string]string{"@agent_state": "idle", "@agent_cmd": "codex"} {
		d.T("set-option", "-p", "-t", fmt.Sprint(w1["pane"]), k, v)
	}
	check(t, "the worker still runs", d.T("display", "-t", "=pilot-w1:", "-p", "#{session_name}"), "pilot-w1")
	took = start("--from", "pilot-w1", "--kind", "scoped-code", "--agent", "codex")
	w5 := start("pilot", "w5", "--kind", "scoped-code", "--agent", "codex")
	check(t, "over the cap starts the fallback", fmt.Sprint(w5["agent"], " ", w5["model"], " ", w5["effort"]), "Claude sonnet medium")
	start("pilot", "w5", "--kind", "scoped-code", "--agent", "codex") // run again: finds the fallback it started

	// Codex out of its limit since: the start run again still finds its worker
	limit := fmt.Sprintf(`{"time":%q,"event":"rate_limit","session":"x","agent":"codex","reset_at":%q}`+"\n", time.Now().Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339))
	writeFile(t, filepath.Join(d.tmp, "state", "dev", "selector.jsonl"), limit)
	start("pilot", "w1", "--kind", "scoped-code", "--agent", "codex")

	// A start and a takeover that time out are logged, and the takeover's retry keeps --kind
	start("plain", "w8")
	// A claude that never registers
	writeFile(t, filepath.Join(stubs, "claude"), "#!/bin/sh\nsleep 600\n")
	_, errOut, status = devAgent(env, "", "start", "plain", "w7", "--kind", "scoped-code", "--timeout", "2s")
	check(t, "a timed-out start", status, "2")
	_, errOut, status = devAgent(env, "", "start", "--from", "plain-w8", "--kind", "scoped-code", "--change", "hard", "--reason", "race", "--timeout", "2s")
	if status != "2" || !strings.Contains(errOut, "dev agent start plain w8 ") || !strings.Contains(errOut, "--kind scoped-code") || !strings.Contains(errOut, "--change hard --reason race") {
		t.Errorf("❌ a timed-out takeover: exit %s: %s", status, errOut)
	}
	if !strings.Contains(errOut, whyHint) {
		t.Errorf("❌ a takeover without --why doesn't remind of it: %s", errOut)
	}
	log, err := os.ReadFile(filepath.Join(d.tmp, "state", "dev", "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event":"start","session":"plain-w7"`, `"event":"takeover","session":"plain-w8"`} {
		if !slices.ContainsFunc(strings.Split(string(log), "\n"), func(l string) bool {
			return strings.Contains(l, want) && strings.Contains(l, `"kind":"scoped-code"`) && !strings.Contains(l, `"why"`) &&
				(!strings.Contains(want, "takeover") || strings.Contains(l, `"reason":"race"`))
		}) {
			t.Errorf("❌ no line %s with its kind: %s", want, log)
		}
	}
	check(t, "takeover within the cap", fmt.Sprint(took["agent"], " ", took["model"], " ", took["effort"]), "Codex gpt-6.3-astra medium")

	writeFile(t, projects, sole)
	w4 := start("pilot", "w4", "--agent", "codex")
	check(t, "sole model in worker argv", arg(strings.Fields(agentArgs(t, d, fmt.Sprint(w4["pane"]))), "-m"), "gpt-6.3-astra")
}

// dev agent start --review-of starts the reviewer at the change's level, Codex on medium at most; high needs a reason,
// which is logged, also for a takeover.
func TestReviewStart(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	stubs := filepath.SplitList(d.path)[0]
	if err := os.Remove(filepath.Join(stubs, "claude")); err != nil {
		t.Fatal(err)
	}
	agentStub(t, stubs, "claude")
	if err := os.Rename(codexStubWith(t, `{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"}]}]}`), filepath.Join(stubs, "codex")); err != nil {
		t.Fatal(err)
	}
	config := t.TempDir()
	writeFile(t, filepath.Join(config, "dev/projects.toml"), fmt.Sprintf("[selector]\nmax_codex_high = 2\nmax_codex_workers = 5\n\n[[project]]\nname = \"pilot\"\npath = %q\nagents = [\"codex\"]\n", newRepo(t, "", "")))
	d.T("new-session", "-d", "-s", "coord", "sleep 600")
	d.T("set-option", "-t", "=coord:", "@dev_herd", "1")
	env := d.scriptEnv(append(gitEnv, "XDG_CONFIG_HOME="+config, "TMUX_PANE="+d.T("display", "-t", "=coord:", "-p", "#{pane_id}"))...)
	review := []string{"start", "--timeout", "10s", "--review-of", "claude", "--change", "hard"}
	run := func(want string, args ...string) {
		t.Helper()
		if _, errOut, status := devAgent(env, "", append(slices.Clone(review), args...)...); status != want {
			t.Fatalf("❌ start %q: exit %s, want %s: %s", args, status, want, errOut)
		}
	}
	run("0", "pilot", "r1")
	run("0", "pilot", "r3", "--change", "simple")
	run("1", "pilot", "r2", "--effort", "high")
	run("0", "pilot", "r2", "--effort", "high", "--override", "access rights")
	if _, errOut, status := devAgent(env, "", "start", "--timeout", "10s", "pilot", "c1"); status != "0" {
		t.Fatalf("❌ start c1: exit %s: %s", status, errOut)
	}
	// Run again: a session that runs is reused only on the reviewer's model and effort
	run("0", "pilot", "r1")
	for _, args := range [][]string{{"pilot", "r2"}, {"pilot", "c1", "--review-of", "codex"}} {
		if _, errOut, status := devAgent(env, "", append(slices.Clone(review), args...)...); status != "1" || !strings.Contains(errOut, "was started with") {
			t.Errorf("❌ reuse %q: exit %s: %s", args, status, errOut)
		}
	}
	if _, errOut, status := devAgent(env, "", append(slices.Clone(review), "--from", "pilot-c1", "--effort", "high")...); status != "1" || !strings.Contains(errOut, "medium at most") {
		t.Errorf("❌ takeover on high without a reason: exit %s: %s", status, errOut)
	}
	run("0", "--from", "pilot-c1", "--effort", "high", "--override", "data loss")

	raw, err := os.ReadFile(filepath.Join(d.tmp, "state", "dev", "selector.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e struct{ Event, Session, Kind, Model, Effort, Override string }
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("❌ log line %q: %v", l, err)
		}
		if e.Event != "close" {
			lines = append(lines, fmt.Sprintf("%s %s %s %s %s %s", e.Event, e.Session, e.Kind, e.Model, e.Effort, e.Override))
		}
	}
	check(t, "selector log", strings.Join(lines, "\n"), strings.Join([]string{
		"start pilot-r1 review-of:anthropic gpt-6.3-astra medium ",
		"start pilot-r3 review-of:anthropic gpt-6.3-astra low ",
		"start pilot-r2 review-of:anthropic gpt-6.3-astra high access rights",
		"start pilot-c1 none   ",
		"start pilot-r1 review-of:anthropic gpt-6.3-astra medium ",
		"takeover pilot-c1 review-of:anthropic gpt-6.3-astra high data loss",
	}, "\n"))
}

// A review start run again finds the agy reviewer it started, though the row names another agy model first.
func TestReviewStartAgainOnAgy(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\nset -g @dev_restored 1\n")
	agyStub(t, filepath.SplitList(d.path)[0])
	repo := newRepo(t, "", "")
	writeFile(t, filepath.Join(repo, ".agents/hooks.json"), `{"dev": {"PreInvocation": [{"type": "command", "command": "dev state --agy working"}], "Stop": [{"type": "command", "command": "dev state --agy idle"}]}}`)
	git(t, repo, "add", ".agents")
	git(t, repo, "commit", "-qm", "agy hooks")
	git(t, repo, "push", "-q", "origin", "main")
	env := append(d.scriptEnv(append(gitEnv, writeProjectWithAgents(t, "repo", repo, "agy"))...),
		"TMUX_PANE="+d.T("display", "-t", "=boot:", "-p", "#{pane_id}"), "DEV_STUB_MODELS=gemini-4-neon-medium\tNeon\n")
	start := []string{"start", "repo", "r1", "--review-of", "codex", "--agent", "agy", "--timeout", "30s"}
	if _, errOut, status := devAgent(env, "", append(slices.Clone(start), "--model", "gemini-4-neon-medium")...); status != "0" {
		t.Fatalf("❌ start: exit %s: %s", status, errOut)
	}
	if _, errOut, status := devAgent(env, "", start...); status != "0" {
		t.Errorf("❌ run again: exit %s: %s", status, errOut)
	}
	if _, errOut, status := devAgent(env, "", "start", "repo", "r1", "--review-of", "gemini", "--agent", "agy", "--timeout", "30s"); status != "1" {
		t.Errorf("❌ reused for its own family's code: exit %s: %s", status, errOut)
	}
}
