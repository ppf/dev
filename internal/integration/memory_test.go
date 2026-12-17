//go:build integration

package integration

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMemoryEndToEnd verifies dev memory CLI (set/list/show/search/context/migrate/doctor) and cross-model hook
// injection (Codex SessionStart + compact state preservation, agy PreInvocation one-shot injection, privacy gate).
func TestMemoryEndToEnd(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	repo := tempDir(t)
	cfg := filepath.Join(t.TempDir(), "xdg-cfg")
	claudeDir := filepath.Join(t.TempDir(), "claude")
	if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeTOML := func(share bool) {
		writeFile(t, filepath.Join(cfg, "dev", "projects.toml"),
			fmt.Sprintf("[[project]]\nname = \"app\"\npath = %q\nagents = [\"codex\", \"agy\"]\nshare_memory = %t\n", repo, share))
	}
	writeTOML(false)

	memRoot := filepath.Join(cfg, "dev", "memory")
	slugDir := filepath.Join(claudeDir, "projects", strings.Map(func(r rune) rune {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '-'
	}, filepath.Clean(repo)), "memory")
	writeFile(t, filepath.Join(slugDir, "MEMORY.md"), "- [Deploy](deploy_rule.md) — staging deploy procedure\n")
	writeFile(t, filepath.Join(slugDir, "deploy_rule.md"), "---\nname: Deploy\ndescription: staging deploy procedure\ntype: project\n---\nRun ./deploy.sh staging\n")
	writeFile(t, filepath.Join(claudeDir, "settings.json"), fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, "Edit(//"+strings.TrimPrefix(filepath.ToSlash(memRoot), "/")+"/**)"))

	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "CLAUDE_CONFIG_DIR="+claudeDir), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	// Dry-run migrate (default) copies nothing
	out, errOut, st := runDev(env, "", "memory", "migrate")
	check(t, "migrate dry-run", st+" "+errOut, "0 ")
	if !strings.Contains(out, "DRY-RUN preview") || !strings.Contains(out, "copied=2") {
		t.Fatalf("unexpected dry-run migrate output: %q", out)
	}

	// Apply + link-claude creates canonical files + symlink + backup
	out, errOut, st = runDev(env, "", "memory", "migrate", "--apply", "--link-claude")
	check(t, "migrate apply", st+" "+errOut, "0 ")
	if !strings.Contains(out, "link -> app") {
		t.Fatalf("expected link in apply output: %q", out)
	}

	docOut, errOut, st := runDev(env, "", "memory", "doctor")
	check(t, "memory doctor", st+" "+errOut, "0 ")
	if !strings.Contains(docOut, "claude=linked") {
		t.Fatalf("expected claude=linked in doctor output:\n%s", docOut)
	}

	// Secret guard on dev memory set
	_, errOut, st = runDev(env, "", "memory", "set", "app", "leak", "--desc", "leak", "--body", "sk-0123456789"+"abcdefghij0123")
	if st == "0" || !strings.Contains(errOut, "API secret key (sk-)") {
		t.Fatalf("expected secret guard error, got status=%s err=%q", st, errOut)
	}
	if _, _, st2 := runDev(env, "", "memory", "show", "app", "leak"); st2 == "0" {
		t.Fatal("secret-rejected topic should not exist")
	}

	// Add a fresh cross-model memory note
	_, errOut, st = runDev(env, "", "memory", "set", "app", "tests_rule", "--type", "feedback", "--desc", "Use isolated tmux socket", "--body", "Never touch live tmux server.")
	check(t, "memory set", st+" "+errOut, "0 ")

	// Codex worker pane (running compiled codex stub binary inside private tmux server)
	codexBin := sleeper(t, "codex")
	d.T("new-session", "-d", "-s", "app-codex", "-c", repo, codexBin, "600")
	d.T("set-option", "-t", "=app-codex:", "@project", "app")
	codexPane := d.T("display-message", "-t", "=app-codex:", "-p", "#{pane_id}")
	waitFor(t, "codex stub command active", func() bool {
		return d.T("display-message", "-p", "-t", codexPane, "#{pane_current_command}") == "codex"
	})

	// With share_memory=false, Codex SessionStart emits nothing
	codexInput := fmt.Sprintf(`{"hook_event_name":"SessionStart","source":"startup","session_id":"t-1","cwd":%q}`, repo)
	out, errOut, st = runDev(append(slices.Clone(env), "TMUX_PANE="+codexPane), codexInput, "state", "--codex", "idle")
	check(t, "codex share=false", st+" "+errOut, "0 ")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("expected no memory injection when share_memory=false, got %q", out)
	}

	// Enable share_memory=true: Codex SessionStart injects memory, and compact keeps working state!
	writeTOML(true)
	out, errOut, st = runDev(append(slices.Clone(env), "TMUX_PANE="+codexPane), codexInput, "state", "--codex", "idle")
	check(t, "codex share=true startup", st+" "+errOut, "0 ")
	if !strings.Contains(out, "Use isolated tmux socket") {
		t.Fatalf("expected shared memory in Codex SessionStart output, got %q", out)
	}

	// Mark pane working, then send SessionStart compact: must inject memory AND keep state working (B6)
	d.T("set-option", "-p", "-t", codexPane, "@agent_state", "working")
	compactInput := fmt.Sprintf(`{"hook_event_name":"SessionStart","source":"compact","session_id":"t-1","cwd":%q}`, repo)
	out, errOut, st = runDev(append(slices.Clone(env), "TMUX_PANE="+codexPane), compactInput, "state", "--codex", "idle")
	check(t, "codex compact", st+" "+errOut, "0 ")
	if !strings.Contains(out, "Use isolated tmux socket") {
		t.Fatalf("expected shared memory on Codex compact, got %q", out)
	}
	check(t, "codex compact preserves working state", d.T("show-option", "-pqv", "-t", codexPane, "@agent_state"), "working")

	// agy worker pane: PreInvocation #0 injects once, PreInvocation #1 skips duplicate
	agyBin := sleeper(t, "agy")
	d.T("new-session", "-d", "-s", "app-agy", "-c", repo, agyBin, "600")
	d.T("set-option", "-t", "=app-agy:", "@project", "app")
	agyPane := d.T("display-message", "-t", "=app-agy:", "-p", "#{pane_id}")
	waitFor(t, "agy stub command active", func() bool {
		return d.T("display-message", "-p", "-t", agyPane, "#{pane_current_command}") == "agy"
	})
	agyEnv := append(slices.Clone(env), "TMUX_PANE="+agyPane)

	pre0 := fmt.Sprintf(`{"hookEventName":"PreInvocation","invocationNum":0,"conversationId":"agy-c1","cwd":%q}`, repo)
	out, errOut, st = runDev(agyEnv, pre0, "state", "--agy", "working")
	check(t, "agy PreInvocation #0", st+" "+errOut, "0 ")
	var inj struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal([]byte(out), &inj); err != nil || len(inj.InjectSteps) != 1 || !strings.Contains(inj.InjectSteps[0].SystemMessage.SystemMessage, "Use isolated tmux socket") {
		t.Fatalf("unexpected agy PreInvocation output: %q (%v)", out, err)
	}

	pre1 := fmt.Sprintf(`{"hookEventName":"PreInvocation","invocationNum":1,"conversationId":"agy-c1","cwd":%q}`, repo)
	out, errOut, st = runDev(agyEnv, pre1, "state", "--agy", "working")
	check(t, "agy PreInvocation #1 no repeat", st+" "+errOut+" "+strings.TrimSpace(out), "0  ")

	// Unlinked Claude worker pane receives shared memory via dev state idle (SessionStart), while linked Claude does not.
	unlinkedRepo := tempDir(t)
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"),
		fmt.Sprintf("[[project]]\nname = \"app\"\npath = %q\nagents = [\"codex\", \"agy\"]\nshare_memory = true\n\n[[project]]\nname = \"unlinked\"\npath = %q\n", repo, unlinkedRepo))
	_, errOut, st = runDev(env, "", "memory", "set", "unlinked", "w_note", "--desc", "Unlinked Claude worker rule", "--body", "inject me")
	check(t, "memory set unlinked", st+" "+errOut, "0 ")

	d.T("new-session", "-d", "-s", "unlinked-w1", "-c", unlinkedRepo, "sleep", "600")
	d.T("set-option", "-t", "=unlinked-w1:", "@project", "unlinked")
	claudeWorkerPane := d.T("display-message", "-t", "=unlinked-w1:", "-p", "#{pane_id}")
	cwOut, errOut, st := runDev(append(slices.Clone(env), "TMUX_PANE="+claudeWorkerPane), `{"hook_event_name":"SessionStart","source":"startup","session_id":"cw1"}`, "state", "idle")
	check(t, "unlinked Claude worker SessionStart", st+" "+errOut, "0 ")
	if !strings.Contains(cwOut, "Unlinked Claude worker rule") {
		t.Fatalf("expected unlinked Claude worker SessionStart injection, got %q", cwOut)
	}
}

// TestMemoryWriters runs dev memory and the agy hook in a Codex and an agy pane: agy changes only its own project's
// memory, with share_memory; Codex saves to every project's but vitay's and to _global, and removes as agy; whatever
// DEV_AGENT and the directory say. Claude and the user keep every scope.
func TestMemoryWriters(t *testing.T) {
	d := newDevServer(t, "set -g @dev_notify off\n")
	cfg := filepath.Join(t.TempDir(), "xdg-cfg")
	if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	repos, toml := map[string]string{}, ""
	for _, p := range []string{"own", "other", "closed", "vitay"} {
		repos[p] = tempDir(t)
		toml += fmt.Sprintf("[[project]]\nname = %q\npath = %q\nshare_memory = %t\n\n", p, repos[p], p != "closed")
	}
	writeFile(t, filepath.Join(cfg, "dev", "projects.toml"), toml)
	mem := filepath.Join(cfg, "dev", "memory")
	env := slices.Clip(append(d.scriptEnv("XDG_CONFIG_HOME="+cfg, "CLAUDE_CONFIG_DIR="+t.TempDir()), "TMUX_PANE=", "CLAUDECODE=", "DEV_AGENT="))

	pane := func(session, project, command string, boss bool) string {
		bin := sleeper(t, command)
		d.T("new-session", "-d", "-s", session, "-c", repos[project], bin, "600")
		d.T("set-option", "-t", "="+session+":", "@project", project)
		id := d.T("display-message", "-t", "="+session+":", "-p", "#{pane_id}")
		if boss {
			d.T("set-option", "-p", "-t", id, "@dev_boss_pane", "coordinator")
			d.T("set-option", "-t", "="+session+":", "@dev_boss_agent", command)
		}
		waitFor(t, command+" stub in front", func() bool {
			return d.T("display-message", "-p", "-t", id, "#{pane_current_command}") == command
		})
		return id
	}
	ok := func(name string, env []string, args ...string) {
		t.Helper()
		_, errOut, st := runDev(env, "", append([]string{"memory"}, args...)...)
		check(t, name, st+" "+errOut, "0 ")
	}
	refused := func(name, want string, env []string, args ...string) {
		t.Helper()
		_, errOut, st := runDev(env, "", append([]string{"memory"}, args...)...)
		if st == "0" || !strings.Contains(errOut, want) {
			t.Errorf("%s: status %s, %q; want it refused with %q", name, st, errOut, want)
		}
	}
	scopes := []string{"own", "other", "closed", "vitay", "_global", "manager"}
	for _, scope := range scopes {
		ok("the user saves to "+scope, env, "set", scope, "kept", "--desc", "d", "--body", "b")
	}

	for _, tt := range []struct {
		kind string
		boss bool
	}{{"codex", false}, {"codex", true}, {"agy", false}, {"agy", true}} {
		session := "own-" + tt.kind
		if tt.boss {
			session = "boss-own-" + tt.kind
		}
		// DEV_AGENT lies: the pane counts
		in := append(slices.Clone(env), "TMUX_PANE="+pane(session, "own", tt.kind, tt.boss), "DEV_AGENT=claude")
		ok(session+" own", in, "set", "own", "note", "--desc", "d", "--body", "b")
		ok(session+" own by its pane", in, "set", "note", "--desc", "d2")
		refused(session+" password", "API secret key", in, "set", "own", "leak", "--desc", "d", "--body", "sk-0123456789"+"abcdefghij0123")
		for _, scope := range []string{"other", "closed", "vitay", "_global", "manager"} {
			if tt.kind == "codex" && scope != "vitay" && scope != "manager" {
				ok(session+" set "+scope, in, "set", scope, "codex", "--desc", "d", "--body", "b")
				ok("the user removes it", env, "rm", scope, "codex")
			} else {
				refused(session+" set "+scope, tt.kind, in, "set", scope, "bad", "--desc", "d", "--body", "b")
			}
			closed := "may change only its own project's memory (own)"
			if scope == "manager" {
				closed = "the manager's memory is closed"
			}
			refused(session+" rm "+scope, closed, in, "rm", scope, "kept")
		}
		reserved := "is reserved"
		if tt.kind == "agy" {
			reserved = "not _global's"
		}
		refused(session+" the rules file", reserved, in, "set", "--global", "AGENTS.md", "--replace", "--desc", "d", "--body", "b")
		refused(session+" migrate", "not from "+tt.kind, in, "migrate", "--apply")
		ok(session+" migrate preview", in, "migrate")
		ok(session+" rm own", in, "rm", "own", "note")
	}
	shut := append(slices.Clone(env), "TMUX_PANE="+pane("closed-agy", "closed", "agy", false))
	vit := append(slices.Clone(env), "TMUX_PANE="+pane("vitay-codex", "vitay", "codex", false))
	refused("Codex in vitay", "codex in vitay saves no memory", vit, "set", "_global", "bad", "--desc", "d", "--body", "b")
	// Codex's save server is no way around it
	mcp := []string{"mcp", "own", "x"}
	refused("the save server for another project by a Codex in vitay", "codex in vitay saves no memory", vit, mcp...)
	refused("the save server in an agy pane", "is for Codex, not agy", shut, mcp...)
	refused("the save server by an agy without its pane", "no TMUX_PANE", append(slices.Clone(env), "DEV_AGENT=agy"), mcp...)
	refused("share_memory off", "share_memory isn't on", shut, "set", "closed", "bad", "--desc", "d")
	refused("a pane that is gone", "no such pane", append(slices.Clone(env), "TMUX_PANE=%999"), "set", "own", "bad", "--desc", "d")
	refused("Codex whose shell lost TMUX_PANE", "no TMUX_PANE", append(slices.Clone(env), "DEV_AGENT=codex"), "set", "own", "bad", "--desc", "d")
	for _, scope := range scopes {
		files, err := filepath.Glob(filepath.Join(mem, scope, "*.md"))
		if err != nil {
			t.Fatal(err)
		}
		for i := range files {
			files[i] = filepath.Base(files[i])
		}
		check(t, "left in "+scope, strings.Join(files, " "), "MEMORY.md kept.md")
	}

	// For the review: a line for each save by them, none for the user's or a refused one
	data, err := os.ReadFile(filepath.Join(d.tmp, "state", "dev", "memory-saves.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var saves []string
	for line := range strings.Lines(string(data)) {
		var r struct{ Time, Agent, Session, Project, Note string }
		if err := json.Unmarshal([]byte(line), &r); err != nil || r.Time == "" {
			t.Fatalf("save record %q: %v", line, err)
		}
		saves = append(saves, strings.Join([]string{r.Agent, r.Session, r.Project, r.Note}, " "))
	}
	var want []string
	for _, s := range []string{"own-codex", "boss-own-codex"} {
		for _, n := range []string{"own note", "own note", "other codex", "closed codex", "_global codex"} {
			want = append(want, "codex "+s+" "+n)
		}
	}
	for _, s := range []string{"own-agy", "boss-own-agy"} {
		want = append(want, "agy "+s+" own note", "agy "+s+" own note")
	}
	check(t, "saves recorded", strings.Join(saves, "\n"), strings.Join(want, "\n"))

	// An invalid/non-regular MEMORY.md is rejected before writing the topic or recording the save
	codex := append(slices.Clone(env), "TMUX_PANE="+d.T("display-message", "-t", "=own-codex:", "-p", "#{pane_id}"))
	index, record := filepath.Join(mem, "other", "MEMORY.md"), filepath.Join(d.tmp, "state", "dev", "memory-saves.jsonl")
	if err := errors.Join(os.Remove(index), os.Mkdir(index, 0o755)); err != nil {
		t.Fatal(err)
	}
	refused("non-regular index rejected", "MEMORY.md is not a regular file", codex, "set", "other", "rejected", "--desc", "d")
	if _, err := os.Stat(filepath.Join(mem, "other", "rejected.md")); !os.IsNotExist(err) {
		t.Errorf("topic written despite non-regular MEMORY.md: %v", err)
	}
	if data, err := os.ReadFile(record); err != nil || strings.Contains(string(data), `"note":"rejected"`) {
		t.Errorf("rejected save should not be recorded: %v %s", err, data)
	}
	if err := errors.Join(os.Remove(index), os.WriteFile(index, nil, 0o644)); err != nil {
		t.Fatal(err)
	}

	// A save is recorded though its index line fails, and one that can't be recorded says so
	if os.Geteuid() != 0 {
		if err := os.Chmod(index, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(index, 0o644) })
		refused("index line fails", "other/unindexed is saved, but its line in MEMORY.md is not", codex, "set", "other", "unindexed", "--desc", "d")
		if _, err := os.Stat(filepath.Join(mem, "other", "unindexed.md")); err != nil {
			t.Errorf("unindexed topic should have been saved: %v", err)
		}
		if data, err := os.ReadFile(record); err != nil || !strings.Contains(string(data), `"note":"unindexed"`) {
			t.Errorf("a saved note whose index line failed isn't recorded: %v %s", err, data)
		}
		if err := os.Chmod(index, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Remove(record), os.Mkdir(record, 0o755)); err != nil {
		t.Fatal(err)
	}
	refused("record fails", "own/late is saved, but not recorded", codex, "set", "own", "late", "--desc", "d")

	hook := func(env []string, command string) string {
		t.Helper()
		out, errOut, st := runDev(env, fmt.Sprintf(`{"hookEventName":"PreToolUse","cwd":%q,"conversationId":"c1","toolCall":{"name":"run_command","args":{"CommandLine":%q}}}`, repos["own"], command), "state", "--agy", "working")
		check(t, "hook for "+command, st+" "+errOut, "0 ")
		return strings.TrimSpace(out)
	}
	for _, session := range []string{"own-agy", "boss-own-agy"} {
		in := append(slices.Clone(env), "TMUX_PANE="+d.T("display-message", "-t", "="+session+":", "-p", "#{pane_id}"))
		if got := hook(in, "echo x > "+mem+"/_global/a.md"); !strings.HasPrefix(got, `{"decision":"deny"`) {
			t.Errorf("%s: a shell write to the memory folder got %q, want it denied", session, got)
		}
		check(t, session+": dev's save", hook(in, "dev memory set note --desc d"), "")
	}
	// Any pane option or tmux failure leaves the refusal standing
	if got := hook(append(slices.Clone(env), "TMUX_PANE=%999"), "cat "+mem+"/own/kept.md"); !strings.HasPrefix(got, `{"decision":"deny"`) {
		t.Errorf("unreadable pane: %q, want it denied", got)
	}
}
