package memory

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

func TestClaudeSlugAndGitRepoRoot(t *testing.T) {
	if got, want := ClaudeSlug("/Users/storm/.config/dev/manager"), "-Users-storm--config-dev-manager"; got != want {
		t.Errorf("ClaudeSlug manager = %q, want %q", got, want)
	}
	if got, want := ClaudeSlug("/Users/storm/PhpstormProjects/sii/stalgast/stalgast_b2b_docker"), "-Users-storm-PhpstormProjects-sii-stalgast-stalgast-b2b-docker"; got != want {
		t.Errorf("ClaudeSlug underscore = %q, want %q", got, want)
	}

	repo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "test"},
		{"config", "user.email", "test@example.com"},
		{"commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wt := filepath.Join(t.TempDir(), "wt-a")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", "-b", "wt-a", wt).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v\n%s", err, out)
	}

	realRepo, _ := filepath.EvalSymlinks(repo)
	if got := GitRepoRoot(wt); got != realRepo {
		t.Errorf("GitRepoRoot(worktree) = %q, want %q", got, realRepo)
	}
}

func TestHasClaudeMemoryPermission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude")
	memRoot := filepath.Join(home, ".config", "dev", "memory")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ok, suggested, err := HasClaudeMemoryPermission(claudeDir, memRoot)
	if err != nil || ok || !strings.Contains(suggested, "dev/memory/**)") {
		t.Fatalf("missing settings: ok=%v suggested=%q err=%v", ok, suggested, err)
	}

	settings := fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, suggested)
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	ok, _, err = HasClaudeMemoryPermission(claudeDir, memRoot)
	if err != nil || !ok {
		t.Fatalf("expected permission match for %s, got ok=%v err=%v", suggested, ok, err)
	}

	// Single-slash rule in Claude Code is settings-relative and must NOT be accepted for memRoot!
	claudeSingle := filepath.Join(home, ".claude-single")
	if err := os.MkdirAll(claudeSingle, 0o755); err != nil {
		t.Fatal(err)
	}
	singleRule := "Edit(" + filepath.ToSlash(memRoot) + "/**)"
	if err := os.WriteFile(filepath.Join(claudeSingle, "settings.json"), []byte(fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, singleRule)), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := HasClaudeMemoryPermission(claudeSingle, memRoot); err != nil || ok {
		t.Fatalf("single-slash Edit rule unexpectedly matched: ok=%v err=%v", ok, err)
	}
	// settings.local.json grant is honored
	localRule := "Edit(~/.config/dev/memory/**)"
	if err := os.WriteFile(filepath.Join(claudeSingle, "settings.local.json"), []byte(fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, localRule)), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := HasClaudeMemoryPermission(claudeSingle, memRoot); err != nil || !ok {
		t.Fatalf("settings.local.json Edit(~/) rule should match: ok=%v err=%v", ok, err)
	}
}

func TestMigrateDiscoverDryRunApplyLinkAndGuards(t *testing.T) {
	base := t.TempDir()
	claudeDir := filepath.Join(base, "claude")
	memRoot := filepath.Join(base, "memory")
	mgrDir := filepath.Join(base, "manager")
	projDir := filepath.Join(base, "proj-app")
	outsideSecret := filepath.Join(base, "outside-secret.md")

	for _, d := range []string{mgrDir, projDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outsideSecret, []byte("should not be copied"), 0o644); err != nil {
		t.Fatal(err)
	}

	projSlug := ClaudeSlug(projDir)
	srcMem := filepath.Join(claudeDir, "projects", projSlug, "memory")
	if err := os.MkdirAll(filepath.Join(srcMem, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Populate files, dotfiles, subdir, out-of-tree symlink, and temp tmp scratchpad (to skip)
	if err := os.WriteFile(filepath.Join(srcMem, "MEMORY.md"), []byte("- [One](one.md) — first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMem, "one.md"), []byte("---\nname: one\n---\nhello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMem, ".DS_Store"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcMem, ".claude", "internal.md"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(srcMem, "escape.md")); err != nil {
		t.Fatal(err)
	}

	// Scratchpad tmp slug must be ignored
	tmpSlugMem := filepath.Join(claudeDir, "projects", "-private-tmp-scratch", "memory")
	if err := os.MkdirAll(tmpSlugMem, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpSlugMem, "tmp.md"), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Home claude dir must be reported unmatched (never auto-mapped to _global)
	unmatchedSlug := ClaudeSlug(filepath.Join(base, ".claude"))
	unmatchedMem := filepath.Join(claudeDir, "projects", unmatchedSlug, "memory")
	if err := os.MkdirAll(unmatchedMem, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmatchedMem, "note.md"), []byte("unmatched"), 0o644); err != nil {
		t.Fatal(err)
	}

	projects := []config.Project{{Name: "app", Path: projDir}}
	sources, err := DiscoverClaude(claudeDir, memRoot, mgrDir, projects)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("DiscoverClaude = %+v, want 2 sources (app + unmatched, skipping /private/tmp)", sources)
	}

	// DryRun makes zero writes
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dryRep, err := Migrate(MigrateOptions{
		ClaudeDir:  claudeDir,
		MemoryRoot: memRoot,
		ManagerDir: mgrDir,
		Projects:   projects,
		DryRun:     true,
		LinkClaude: true,
		Now:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dryRep.Results) != 1 || dryRep.Results[0].Copied != 2 || !dryRep.Results[0].Linked {
		t.Fatalf("unexpected dryRep: %+v", dryRep.Results)
	}
	if _, err := os.Stat(memRoot); !os.IsNotExist(err) {
		t.Fatalf("DryRun created memRoot unexpectedly")
	}

	// --link-claude without settings.json permission fails safely
	if _, err := Migrate(MigrateOptions{
		ClaudeDir:  claudeDir,
		MemoryRoot: memRoot,
		ManagerDir: mgrDir,
		Projects:   projects,
		LinkClaude: true,
		Now:        now,
	}); err == nil || !strings.Contains(err.Error(), "permissions.allow") {
		t.Fatalf("expected permission refusal, got %v", err)
	}

	// Add Edit allow rule to settings.json
	settings := fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, SuggestedClaudeAllowRule(memRoot))
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pre-populate dest MEMORY.md with one shared entry + one new entry to verify union merge
	if err := os.MkdirAll(filepath.Join(memRoot, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memRoot, "app", "MEMORY.md"), []byte("- [Existing](existing.md) — keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Active session prevents linking
	repActive, err := Migrate(MigrateOptions{
		ClaudeDir:            claudeDir,
		MemoryRoot:           memRoot,
		ManagerDir:           mgrDir,
		Projects:             projects,
		LinkClaude:           true,
		ActiveClaudeProjects: map[string]bool{"app": true},
		Now:                  now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repActive.Results[0].Linked {
		t.Fatalf("expected active session to block symlink creation")
	}
	if _, err := os.Stat(filepath.Join(memRoot, "app", "escape.md")); !os.IsNotExist(err) {
		t.Fatalf("out-of-tree symlink was copied into memRoot")
	}
	if _, err := os.Stat(filepath.Join(memRoot, "app", ".DS_Store")); !os.IsNotExist(err) {
		t.Fatalf(".DS_Store was copied into memRoot")
	}
	idxMerged, _ := os.ReadFile(filepath.Join(memRoot, "app", "MEMORY.md"))
	if !strings.Contains(string(idxMerged), "(existing.md)") || !strings.Contains(string(idxMerged), "(one.md)") {
		t.Fatalf("MEMORY.md union merge missing entry:\n%s", idxMerged)
	}

	// Now apply with LinkClaude and no active session
	repLink, err := Migrate(MigrateOptions{
		ClaudeDir:  claudeDir,
		MemoryRoot: memRoot,
		ManagerDir: mgrDir,
		Projects:   projects,
		LinkClaude: true,
		Now:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := repLink.Results[0]
	if !r.Linked || r.BackupPath == "" {
		t.Fatalf("expected link + backup, got %+v", r)
	}
	if _, err := os.Stat(r.BackupPath); err != nil {
		t.Fatalf("backup missing at %s: %v", r.BackupPath, err)
	}
	if !IsClaudeLinked(claudeDir, projDir, memRoot, "app") {
		t.Fatalf("IsClaudeLinked returned false after migrate --link-claude")
	}

	// Test --force keeps MEMORY.md union-merged, backs up overwritten topic, and secret guard blocks leaking file
	projForce := filepath.Join(base, "proj-force")
	if err := os.MkdirAll(projForce, 0o755); err != nil {
		t.Fatal(err)
	}
	forceMem := filepath.Join(claudeDir, "projects", ClaudeSlug(projForce), "memory")
	if err := os.MkdirAll(forceMem, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forceMem, "MEMORY.md"), []byte("- [B](b.md) — from claude\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forceMem, "b.md"), []byte("new content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forceMem, "secret.md"), []byte("ghp_0123456789abcdefghij0123456789abcd\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forceMem, "rules.md"), []byte("reserved filename\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	destForce := filepath.Join(memRoot, "forceapp")
	if err := os.MkdirAll(destForce, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destForce, "MEMORY.md"), []byte("- [A](a.md) — existing in shared\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destForce, "b.md"), []byte("old dest content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// First without --force: secret.md rejected as error and not copied, b.md conflict, reserved name warns
	repNoForce, err := Migrate(MigrateOptions{
		ClaudeDir:  claudeDir,
		MemoryRoot: memRoot,
		Projects:   []config.Project{{Name: "forceapp", Path: projForce}},
		Now:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destForce, "secret.md")); !os.IsNotExist(err) {
		t.Fatal("secret.md should not be copied during migration")
	}
	if len(repNoForce.Results[0].Errors) != 1 || len(repNoForce.Results[0].Conflicts) != 1 || len(repNoForce.Results[0].Warnings) == 0 {
		t.Fatalf("expected 1 error (secret.md), 1 conflict (b.md), and reserved warning, got %+v", repNoForce.Results[0])
	}

	// With --force: secret.md is STILL rejected (never copied!), MEMORY.md merges a.md + b.md, b.md is backed up before overwrite
	repForce, err := Migrate(MigrateOptions{
		ClaudeDir:  claudeDir,
		MemoryRoot: memRoot,
		Projects:   []config.Project{{Name: "forceapp", Path: projForce}},
		Force:      true,
		Now:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(destForce, "secret.md")); !os.IsNotExist(err) {
		t.Fatal("secret.md must remain blocked even with --force")
	}
	if len(repForce.Results[0].Errors) != 1 {
		t.Fatalf("expected --force run to still report secret error, got %+v", repForce.Results[0])
	}
	mergedIdx, _ := os.ReadFile(filepath.Join(destForce, "MEMORY.md"))
	if !strings.Contains(string(mergedIdx), "(a.md)") || !strings.Contains(string(mergedIdx), "(b.md)") {
		t.Fatalf("--force clobbered MEMORY.md instead of merging:\n%s", mergedIdx)
	}
	baks, _ := filepath.Glob(filepath.Join(destForce, "b.md.pre-migrate.*"))
	if len(baks) != 1 {
		t.Fatalf("expected backup of overwritten b.md, got %v", baks)
	}

	// Exact project path match beats Git-root fallback even when subdir is listed first in projects.toml
	gitRoot := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "test"},
		{"config", "user.email", "test@example.com"},
		{"commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", gitRoot}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	subDir := filepath.Join(gitRoot, "subpkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootSlugMem := filepath.Join(claudeDir, "projects", ClaudeSlug(gitRoot), "memory")
	if err := os.MkdirAll(rootSlugMem, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootSlugMem, "note.md"), []byte("root note"), 0o644); err != nil {
		t.Fatal(err)
	}
	discovered, err := DiscoverClaude(claudeDir, memRoot, mgrDir, []config.Project{
		{Name: "subproj", Path: subDir},
		{Name: "rootproj", Path: gitRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	foundRoot := false
	for _, s := range discovered {
		if s.Slug == ClaudeSlug(gitRoot) {
			foundRoot = true
			if s.TargetScope != "rootproj" || !s.Matched {
				t.Errorf("exact repo root project claimed by %+v, want rootproj", s)
			}
		}
	}
	if !foundRoot {
		t.Errorf("did not discover rootSlug %s", ClaudeSlug(gitRoot))
	}
}
