package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/memory"
)

func TestMemoryCLIWorkflow(t *testing.T) {
	base := t.TempDir()
	xdg := filepath.Join(base, "xdg")
	claudeDir := filepath.Join(base, "claude")
	projDir := filepath.Join(base, "proj-app")
	t.Setenv("HOME", base)
	t.Setenv("TMUX_PANE", "")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	if err := os.MkdirAll(filepath.Join(xdg, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toml := fmt.Sprintf("[[project]]\nname = \"app\"\npath = %q\nshare_memory = true\n", projDir)
	if err := os.WriteFile(filepath.Join(xdg, "dev", "projects.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}

	// Secret guard rejects real-looking secret on CLI
	if _, _, err := execute(t, "", "memory", "set", "app", "bad", "--desc", "bad", "--body", "ghp_0123456789abcde"+"fghij0123456789abcd"); err == nil {
		t.Fatal("expected secret error from dev memory set")
	}

	// Set, list, show, search, context, rm
	out, _, err := execute(t, "", "memory", "set", "app", "arch", "--type", "project", "--desc", "Architecture choices", "--body", "Shared cross-model note.")
	if err != nil || !strings.Contains(out, "Saved app/arch") {
		t.Fatalf("set = %q, %v", out, err)
	}
	if _, _, err := execute(t, "", "memory", "set", "--global", "g1", "--desc", "Global pref", "--body", "concise"); err != nil {
		t.Fatalf("set --global err = %v", err)
	}

	out, _, err = execute(t, "", "memory", "list", "--all")
	if err != nil || !strings.Contains(out, "arch [project]") || !strings.Contains(out, "_global") {
		t.Fatalf("list --all = %q, %v", out, err)
	}
	out, _, err = execute(t, "", "memory", "show", "app", "arch")
	if err != nil || !strings.Contains(out, "Shared cross-model note.") {
		t.Fatalf("show = %q, %v", out, err)
	}
	// Partial set (--desc only) preserves existing type and body!
	if _, _, err := execute(t, "", "memory", "set", "app", "arch", "--desc", "Updated desc"); err != nil {
		t.Fatalf("partial set err = %v", err)
	}
	out, _, err = execute(t, "", "memory", "show", "app", "arch")
	if err != nil || !strings.Contains(out, "Updated desc") || !strings.Contains(out, "(project)") || !strings.Contains(out, "Shared cross-model note.") {
		t.Fatalf("partial set lost fields: %q, %v", out, err)
	}
	out, _, err = execute(t, "", "memory", "search", "cross-model", "--all")
	if err != nil || !strings.Contains(out, "app/arch") {
		t.Fatalf("search = %q, %v", out, err)
	}
	out, _, err = execute(t, "", "memory", "context", "app")
	if err != nil || !strings.Contains(out, "Updated desc") || !strings.Contains(out, "Global memory") {
		t.Fatalf("context = %q, %v", out, err)
	}
	out, _, err = execute(t, "", "memory", "rm", "app", "arch")
	if err != nil || !strings.Contains(out, "Removed app/arch") {
		t.Fatalf("rm = %q, %v", out, err)
	}

	// Migrate: dry-run default vs --apply --link-claude + doctor
	slug := memory.ClaudeSlug(projDir)
	srcMem := filepath.Join(claudeDir, "projects", slug, "memory")
	if err := os.MkdirAll(srcMem, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMem, "migrated_note.md"), []byte("---\nname: migrated\ndescription: From Claude\n---\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	memRoot := filepath.Join(xdg, "dev", "memory")
	settings := fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, memory.SuggestedClaudeAllowRule(memRoot))
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	dryOut, _, err := execute(t, "", "memory", "migrate")
	if err != nil || !strings.Contains(dryOut, "DRY-RUN preview") || !strings.Contains(dryOut, "copied=1") {
		t.Fatalf("dry migrate = %q, %v", dryOut, err)
	}
	if _, err := os.Stat(filepath.Join(memRoot, "app", "migrated_note.md")); !os.IsNotExist(err) {
		t.Fatal("dry-run migrate wrote destination file")
	}

	appOut, _, err := execute(t, "", "memory", "migrate", "--apply", "--link-claude")
	if err != nil || !strings.Contains(appOut, "link -> app") {
		t.Fatalf("apply migrate = %q, %v", appOut, err)
	}

	docOut, _, err := execute(t, "", "memory", "doctor")
	if err != nil || !strings.Contains(docOut, "claude=linked") || !strings.Contains(docOut, "settings_allow=true") {
		t.Fatalf("doctor = %q, %v", docOut, err)
	}

	// Auto-detect project scope from working directory when inside projDir
	t.Chdir(projDir)
	_, _, err = execute(t, "", "memory", "set", "auto_note", "--desc", "Auto scope test", "--body", "detected")
	if err != nil {
		t.Fatalf("auto-scope set err = %v", err)
	}
	autoOut, _, err := execute(t, "", "memory", "show", "auto_note")
	if err != nil || !strings.Contains(autoOut, "app/auto_note") {
		t.Fatalf("auto-scope show = %q, %v", autoOut, err)
	}

	// migrate --apply exits non-zero when a secret conflict blocks a file
	projBad := filepath.Join(base, "proj-bad")
	if err := os.MkdirAll(projBad, 0o755); err != nil {
		t.Fatal(err)
	}
	badMem := filepath.Join(claudeDir, "projects", memory.ClaudeSlug(projBad), "memory")
	if err := os.MkdirAll(badMem, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badMem, "leak.md"), []byte("sk-ant-api03-01234"+"56789abcdefghij0123"), 0o644); err != nil {
		t.Fatal(err)
	}
	toml2 := toml + fmt.Sprintf("\n[[project]]\nname = \"badapp\"\npath = %q\n", projBad)
	if err := os.WriteFile(filepath.Join(xdg, "dev", "projects.toml"), []byte(toml2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execute(t, "", "memory", "migrate", "--apply", "--project", "badapp"); err == nil || !strings.Contains(err.Error(), "errors") {
		t.Fatalf("expected non-zero error on migrate secret rejection, got %v", err)
	}
	if jsonOut, _, err := execute(t, "", "memory", "migrate", "--apply", "--json", "--project", "badapp"); err == nil || !strings.Contains(jsonOut, "blocked secret") {
		t.Fatalf("expected non-zero error + JSON output on migrate --apply --json secret rejection, got %q, %v", jsonOut, err)
	}
}

// The context's state note is the one of the boss on the tmux server it runs in.
func TestMemoryContextStateByServer(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	last, err := inbox.LastSessionPath("/private/tmp/tmux-1/work", "boss-app")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(last), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(last, []byte("# boss-app: last session\n\n## From the boss (state note)\nn1: half-way\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not execute, which unsets TMUX
	t.Setenv("TMUX", "/private/tmp/tmux-1/work,1,0")
	var out bytes.Buffer
	root := newRootCmd()
	root.SetArgs([]string{"memory", "context", "app"})
	root.SetOut(&out)
	if err := root.Execute(); err != nil || !strings.Contains(out.String(), "n1: half-way") {
		t.Errorf("context = %q, %v", out.String(), err)
	}
}
