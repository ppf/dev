package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
)

func TestClosedPane(t *testing.T) {
	for _, tt := range []struct {
		session, project, starter, herd string
		allowed                         bool
	}{
		{"box", "box", "boss-a", "", true},
		{"box", "box", "", "", false},
		{"box", "box", "boss-a", "1", false},
		{"other", "box", "boss-a", "", false},
		{"box", "other", "boss-a", "", false},
	} {
		c := tmux.NewFake(func([]string) (string, error) {
			return tmux.FormatRow(tt.session, tt.project, tt.starter, tt.herd), nil
		})
		if err := checkClosedPane(c, "%1", "box"); (err == nil) != tt.allowed {
			t.Errorf("%+v: %v", tt, err)
		}
	}
}

func TestClosedProject(t *testing.T) {
	dir := t.TempDir()
	withConfig(t, fmt.Sprintf("[[project]]\nname='box'\npath=%q\nagents=['codex']\nclosed_codex=true\n", dir))
	t.Setenv("PATH", t.TempDir())
	for _, args := range [][]string{{"box"}, {"boss", "box"}, {"boss", "box", "--agent", "codex"}} {
		if _, _, err := execute(t, "", args...); err == nil || !strings.Contains(err.Error(), "closed project") {
			t.Errorf("%v: %v", args, err)
		}
	}
	for _, kind := range []string{agent.Claude, agent.Agy, agent.OpenCode, agent.Codex} {
		err := openProject(newRootCmd(), "box", "", true, nil, kind, "", agent.Start{})
		if err == nil || !strings.Contains(err.Error(), "closed project") {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".git"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	err := openProject(newRootCmd(), "box", "", true, func(string) error { return nil }, agent.Codex, "", agent.Start{})
	if err == nil || !strings.Contains(err.Error(), ".git") {
		t.Errorf("git: %v", err)
	}
}

func TestClosedFlags(t *testing.T) {
	dir := t.TempDir()
	withConfig(t, fmt.Sprintf("[[project]]\nname='box'\npath=%q\nagents=['codex']\nclosed_codex=true\n", dir))
	for _, flag := range []string{"override", "from", "model", "effort"} {
		cmd := newAgentStartCmd()
		if err := cmd.Flags().Set(flag, "other"); err != nil {
			t.Fatal(err)
		}
		var start agent.Start
		if flag == "model" {
			start.Model = "other"
		}
		if flag == "effort" {
			start.Effort = "high"
		}
		err := openProject(cmd, "box", "", true, func(string) error { return nil }, agent.Codex, "", start)
		if err == nil || !strings.Contains(err.Error(), "closed project") {
			t.Errorf("%s: %v", flag, err)
		}
	}
}

func TestClosedDirectory(t *testing.T) {
	dir := t.TempDir()
	p := config.Project{Path: dir, ClosedCodex: true, Agents: []string{"codex"}, ShareMemory: true}
	if _, err := closedDirectory(p); err == nil || !strings.Contains(err.Error(), "share_memory") {
		t.Fatal(err)
	}
	p.ShareMemory = false
	if _, err := closedDirectory(p); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(dir, "child")
	if err := os.MkdirAll(filepath.Join(child, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	p.Path = filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(child, p.Path); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".codex/config.toml", ".git"} {
		path := filepath.Join(child, name)
		if name == ".git" {
			path = filepath.Join(dir, name)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := closedDirectory(p); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestClosedArgs(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if _, err := closedArgs(dir); err == nil {
		t.Fatal("untrusted")
	}
	cfg := fmt.Sprintf("[projects.%q]\ntrust_level='trusted'\n", dir)
	for _, key := range []string{"one", "new.server"} {
		cfg += fmt.Sprintf("[mcp_servers.%q]\ncommand='never-run'\n", key)
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		args, err := closedArgs(dir)
		if err != nil {
			t.Fatal(err)
		}
		line := strings.Join(args, " ")
		for _, bad := range []string{"dev_memory", "developer_instructions", "sandbox_mode", "never-run", "writable_roots"} {
			if strings.Contains(line, bad) {
				t.Fatal(line)
			}
		}
		for _, want := range []string{fmt.Sprintf("%q={enabled=false}", key), `":tmpdir"="deny"`, `"/private/tmp"="deny"`, `":minimal"="read"`, `".codex"="read"`, `"AGENTS.md"="read"`, `"."="write"`, `network={enabled=false}`, `approval_policy="never"`, `features.apps=false`, `features.memories=false`, `features.plugins=false`, `features.image_generation=false`, `"AGENTS.override.md"="read"`, "set.PATH=", "set.TMPDIR=" + strconv.Quote(dir), closedModel} {
			if !strings.Contains(line, want) {
				t.Errorf("missing %s in %s", want, line)
			}
		}
	}
}

func TestProbeClosed(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "codex")
	const script = `#!/bin/sh
[ "$1" = app-server ] || exit 1
read -r init
echo '{"id":1,"result":{}}'
read -r initialized
read -r config
echo '{"id":2,"result":{"config":{"default_permissions":"dev-closed","approval_policy":"never","web_search":"disabled","features":{"apps":false,"plugins":false,"remote_plugin":false,"multi_agent":false,"remote_control":false,"image_generation":false,"memories":false},"mcp_servers":{"extra":{"enabled":false}},"permissions":{"dev-closed":{"network":{"enabled":false,"domains":null},"filesystem":{"glob_scan_max_depth":null,":minimal":"read","/opt/homebrew":"read","/private/tmp":"deny",":tmpdir":"deny",":workspace_roots":{".":"write",".codex":"read","AGENTS.md":"read","AGENTS.override.md":"read"}}}}}}}'
read -r start
case "$start" in *thread/start*ephemeral*true*) ;; *) exit 2 ;; esac
echo '{"id":3,"result":{"model":"gpt-6.3-astra","reasoningEffort":"medium","approvalPolicy":"never","cwd":"DIR","runtimeWorkspaceRoots":["DIR"],"activePermissionProfile":{"id":"dev-closed"},"sandbox":{"type":"workspaceWrite","networkAccess":false,"writableRoots":[]}}}'
`
	for _, tt := range []struct{ old, new string }{
		{"", ""}, {`"id":"dev-closed"`, `"id":":workspace"`}, {`"approvalPolicy":"never"`, `"approvalPolicy":"on-request"`}, {`"networkAccess":false`, `"networkAccess":true`}, {`"extra":{"enabled":false}`, `"extra":{"enabled":true}`}, {`"apps":false`, `"apps":true`}, {`"memories":false`, `"memories":true`}, {`"image_generation":false`, `"image_generation":true`}, {`,"AGENTS.override.md":"read"`, ``}, {`"/private/tmp":"deny",`, ``}, {`"plugins":false`, `"plugins":true`}, {`":minimal":"read"`, `"/":"read"`}, {`":tmpdir":"deny"`, `":tmpdir":"write"`}, {`"domains":null`, `"domains":["extra"]`}, {`"writableRoots":[]`, `"writableRoots":["/"]`}, {"read -r start", "exit 1"},
	} {
		body := strings.ReplaceAll(strings.Replace(script, tt.old, tt.new, 1), "DIR", dir)
		if err := os.WriteFile(bin, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		err := probeClosed(t.Context(), bin, dir, nil)
		if (err != nil) != (tt.old != "") {
			t.Errorf("change %q: %v", tt.old, err)
		}
	}
}

func TestClosedStart(t *testing.T) {
	withConfig(t, "[[project]]\nname='box'\npath='/box'\nagents=['codex']\nclosed_codex=true\n[[project]]\nname='app'\npath='/app'\n")
	for project, want := range map[string]agent.Start{"box": {Model: closedModel, Effort: "medium"}, "app": {}} {
		if got, err := closedStart(newAgentStartCmd(), project, agent.Start{}); err != nil || got != want {
			t.Errorf("%s: %+v %v", project, got, err)
		}
	}
}
