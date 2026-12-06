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
	_, errOut, st = runDev(env, "", "memory", "set", "app", "leak", "--desc", "leak", "--body", "sk-0123456789abcdefghij0123")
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
	codexBin := codexStub(t)
	d.T("new-session", "-d", "-s", "app-codex", "-c", repo, codexBin)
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
	agyDir := t.TempDir()
	agyStub(t, agyDir)
	agyBin := filepath.Join(agyDir, "agy")
	d.T("new-session", "-d", "-s", "app-agy", "-c", repo, agyBin)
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
