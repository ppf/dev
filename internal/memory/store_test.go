package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestValidateScopeAndTopic(t *testing.T) {
	for _, okScope := range []string{GlobalScope, ManagerScope, "ppf-dev", "nocworx-core", "a"} {
		if err := ValidateScope(okScope); err != nil {
			t.Errorf("ValidateScope(%q) unexpected error: %v", okScope, err)
		}
	}
	for _, badScope := range []string{"", "../etc", "a/b", `a\b`, ".hidden", "_other", "has space", "ctl\nline"} {
		if err := ValidateScope(badScope); err == nil {
			t.Errorf("ValidateScope(%q) expected error, got nil", badScope)
		}
	}
	for _, okTopic := range []string{"arch", "arch.md", "feedback_no_go_install", "v1.2"} {
		if err := ValidateTopic(okTopic); err != nil {
			t.Errorf("ValidateTopic(%q) unexpected error: %v", okTopic, err)
		}
	}
	for _, badTopic := range []string{"", ".md", "MEMORY.md", "memory", "AGENTS.md", "CLAUDE.md", "GEMINI.md", "RULES.md", "../x", "a/b", ".dot", "has space"} {
		if err := ValidateTopic(badTopic); err == nil {
			t.Errorf("ValidateTopic(%q) expected error, got nil", badTopic)
		}
	}
}

func TestSetGetListRemoveAndSearch(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Secret guard enforced on write
	_, _, err := SetTopic(root, "dev", Topic{
		ID:          "bad_secret",
		Description: "leak test",
		Body:        "api_key=real_secret_token_987654",
	}, now)
	if err == nil || !strings.Contains(err.Error(), "key=value credential") {
		t.Fatalf("expected secret error, got %v", err)
	}

	if _, _, err := SetTopic(root, "dev", Topic{
		ID:          "bad_url_secret",
		Description: "leak test",
		Body:        "HTTPS://user:s3cr3" + "tp4ss@db.example.com/app",
	}, now); err == nil || !strings.Contains(err.Error(), "credentials embedded in URL") {
		t.Fatalf("expected uppercase URL secret error, got %v", err)
	}

	path, warn, err := SetTopic(root, "dev", Topic{
		ID:          "feedback_test_rule",
		Name:        "Test Rule: Polish ąęćłńóśźż",
		Description: "Always run isolated tests: never touch live tmux",
		Type:        "feedback",
		Source:      "codex",
		Body:        "Use `newServer(t, ...)` for tmux tests.",
	}, now)
	if err != nil {
		t.Fatalf("SetTopic err = %v", err)
	}
	if warn != 0 {
		t.Errorf("warn = %d, want 0", warn)
	}
	if filepath.Base(path) != "feedback_test_rule.md" {
		t.Errorf("path = %q", path)
	}

	// Second call with identical metadata leaves MEMORY.md without duplicate lines
	if _, _, err := SetTopic(root, "dev", Topic{
		ID:          "feedback_test_rule",
		Name:        "Test Rule: Polish ąęćłńóśźż",
		Description: "Always run isolated tests: never touch live tmux",
		Type:        "feedback",
		Source:      "codex",
		Body:        "Use `newServer(t, ...)` for tmux tests.",
	}, now); err != nil {
		t.Fatalf("second SetTopic err = %v", err)
	}

	idxData, err := os.ReadFile(filepath.Join(root, "dev", IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(idxData), "(feedback_test_rule.md)"); got != 1 {
		t.Fatalf("MEMORY.md has %d lines for topic, want 1:\n%s", got, idxData)
	}

	got, err := GetTopic(root, "dev", "feedback_test_rule.md")
	if err != nil {
		t.Fatalf("GetTopic err = %v", err)
	}
	if got.Name != "Test Rule: Polish ąęćłńóśźż" || got.Type != "feedback" || got.Source != "codex" || !strings.Contains(got.Body, "newServer") {
		t.Fatalf("GetTopic mismatch: %+v", got)
	}

	// Nested Claude metadata frontmatter compatibility
	legacy := `---
name: legacy-note
description: From Claude metadata
metadata:
  type: project
  originSessionId: abc
---

Legacy body line with keyword ZZZMATCH.
`
	if err := os.WriteFile(filepath.Join(root, "dev", "project_legacy.md"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	topics, err := ListTopics(root, "dev")
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) != 2 || topics[1].Type != "project" {
		t.Fatalf("ListTopics = %+v, want 2 topics with legacy type=project", topics)
	}

	hits, err := Search(root, "", "zzzmatch")
	if err != nil || len(hits) != 1 || hits[0].ID != "project_legacy" || hits[0].Scope != "dev" {
		t.Fatalf("Search = %+v, %v", hits, err)
	}

	scopes, err := ListScopes(root)
	if err != nil || !slices.Equal(scopes, []string{"dev"}) {
		t.Fatalf("ListScopes = %v, %v", scopes, err)
	}

	if err := RemoveTopic(root, "dev", "feedback_test_rule"); err != nil {
		t.Fatalf("RemoveTopic err = %v", err)
	}
	idxAfter, _ := os.ReadFile(filepath.Join(root, "dev", IndexFile))
	if strings.Contains(string(idxAfter), "feedback_test_rule.md") {
		t.Errorf("MEMORY.md still contains removed topic:\n%s", idxAfter)
	}
}

func TestSetTopicConcurrentAndWarnOver200Lines(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Pre-populate MEMORY.md with 200 lines to test IndexLineWarn
	scopeDir := filepath.Join(root, "big")
	if err := os.MkdirAll(scopeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for i := range IndexLineWarn {
		lines = append(lines, fmt.Sprintf("- [item %d](item_%d.md) — note", i, i))
	}
	if err := os.WriteFile(filepath.Join(scopeDir, IndexFile), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, warn, err := SetTopic(root, "big", Topic{ID: "extra", Description: "201st entry", Body: "ok"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if warn != IndexLineWarn+1 {
		t.Errorf("warn = %d, want %d", warn, IndexLineWarn+1)
	}

	// Concurrent SetTopic writes must not lose any MEMORY.md entries
	var wg sync.WaitGroup
	const workers = 16
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := fmt.Sprintf("concurrent_%02d", n)
			_, _, err := SetTopic(root, "conc", Topic{ID: id, Description: "entry", Body: "body"}, now)
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent SetTopic err: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "conc", IndexFile))
	if err != nil {
		t.Fatal(err)
	}
	for i := range workers {
		want := fmt.Sprintf("(concurrent_%02d.md)", i)
		if !strings.Contains(string(data), want) {
			t.Errorf("MEMORY.md missing %s", want)
		}
	}
}

func TestYAMLRoundTripPartialUpdateAndDanglingSymlink(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	specialName := `say "hi": path\sub #1`
	specialDesc := `quote "x" & slash \y`
	if _, _, err := SetTopicWithOptions(root, "dev", Topic{
		ID:          "special",
		Name:        specialName,
		Description: specialDesc,
		Type:        "project",
		Body:        "Original body preserved.",
	}, SetOptions{NameSet: true, DescSet: true, TypeSet: true, BodySet: true}, now); err != nil {
		t.Fatal(err)
	}

	// Second save updating only Description must NOT wipe Body/Name/Type or double backslashes/quotes!
	if _, _, err := SetTopicWithOptions(root, "dev", Topic{
		ID:          "special",
		Description: `updated "desc"\path`,
	}, SetOptions{DescSet: true}, now); err != nil {
		t.Fatal(err)
	}
	got, err := GetTopic(root, "dev", "special")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != specialName {
		t.Errorf("Name = %q, want %q", got.Name, specialName)
	}
	if got.Description != `updated "desc"\path` {
		t.Errorf("Description = %q, want %q", got.Description, `updated "desc"\path`)
	}
	if got.Type != "project" || strings.TrimRight(got.Body, "\n") != "Original body preserved." {
		t.Errorf("partial update lost Type/Body: %+v", got)
	}

	// Replace=true wipes unspecified fields
	if _, _, err := SetTopicWithOptions(root, "dev", Topic{
		ID:          "special",
		Description: "replaced",
	}, SetOptions{Replace: true, DescSet: true}, now); err != nil {
		t.Fatal(err)
	}
	got2, err := GetTopic(root, "dev", "special")
	if err != nil {
		t.Fatal(err)
	}
	if got2.Body != "" || got2.Type != "" || got2.Name != "special" {
		t.Errorf("--replace did not reset fields: %+v", got2)
	}

	// Dangling symlink and out-of-scope symlink in scope dir: ListTopics skips gracefully + GetTopicRaw rejects escape
	scopeDir := filepath.Join(root, "dev")
	if err := os.Symlink(filepath.Join(root, "nonexistent.md"), filepath.Join(scopeDir, "dangling.md")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(scopeDir, "escape.md")); err != nil {
		t.Fatal(err)
	}

	topics, warns, err := ListTopicsWithWarnings(root, "dev")
	if err != nil {
		t.Fatalf("ListTopicsWithWarnings err = %v", err)
	}
	if len(topics) != 1 || topics[0].ID != "special" {
		t.Errorf("topics = %+v, want only [special]", topics)
	}
	if len(warns) != 2 {
		t.Errorf("warns = %v, want 2 warnings for dangling + outside symlinks", warns)
	}
	if _, err := GetTopicRaw(root, "dev", "escape"); err == nil {
		t.Error("GetTopicRaw allowed out-of-scope symlink")
	}
}

func TestCheckScopeContained(t *testing.T) {
	base := t.TempDir()
	missingRoot := filepath.Join(base, "no-root")
	if err := CheckScopeContained(missingRoot, "own"); err != nil {
		t.Fatalf("missing root: %v", err)
	}
	root := filepath.Join(base, "memory")
	if err := os.MkdirAll(filepath.Join(root, "own"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckScopeContained(root, "own"); err != nil {
		t.Fatalf("real scope dir: %v", err)
	}
	if err := CheckScopeContained(root, "missing-scope"); err != nil {
		t.Fatalf("missing scope dir: %v", err)
	}
	if err := CheckScopeContained(root, "../escape"); err == nil {
		t.Error("traversal scope accepted")
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := CheckScopeContained(root, "linked"); err == nil {
		t.Error("symlinked scope dir accepted")
	}
	if err := os.WriteFile(filepath.Join(root, "file-scope"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckScopeContained(root, "file-scope"); err == nil {
		t.Error("non-dir scope accepted")
	}
	symRoot := filepath.Join(base, "sym-root")
	if err := os.Symlink(root, symRoot); err != nil {
		t.Fatal(err)
	}
	if err := CheckScopeContained(symRoot, "own"); err == nil {
		t.Error("symlinked root accepted")
	}
	if err := CheckScopeContained(symRoot+string(filepath.Separator), "own"); err == nil {
		t.Error("symlinked root with trailing slash accepted")
	}
	otherDir := filepath.Join(root, "other")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherIdx := filepath.Join(otherDir, IndexFile)
	if err := os.WriteFile(otherIdx, []byte("- [secret](secret.md) — OTHER_SECRET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherIdx, filepath.Join(root, "own", IndexFile)); err != nil {
		t.Fatal(err)
	}
	if err := CheckScopeContained(root, "own"); err == nil {
		t.Error("symlinked MEMORY.md index accepted")
	}
}

func TestSetTopicSymlinkEscape(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	t.Run("symlinked scope dir", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, "escaped")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetTopicWithOptions(root, "escaped", Topic{ID: "note", Body: "hi"}, SetOptions{BodySet: true}, now); err == nil {
			t.Fatal("SetTopicWithOptions allowed symlinked scope dir")
		}
		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("outside dir was modified: %v", entries)
		}
	})

	t.Run("symlinked root dir", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real")
		if err := os.MkdirAll(realRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		symRoot := filepath.Join(base, "sym")
		if err := os.Symlink(realRoot, symRoot); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetTopicWithOptions(symRoot, "dev", Topic{ID: "note", Body: "hi"}, SetOptions{BodySet: true}, now); err == nil {
			t.Fatal("SetTopicWithOptions allowed symlinked root dir")
		}
	})

	t.Run("symlinked topic file", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideFile := filepath.Join(t.TempDir(), "victim.md")
		if err := os.WriteFile(outsideFile, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(scopeDir, "victim.md")
		if err := os.Symlink(outsideFile, linkPath); err != nil {
			t.Fatal(err)
		}
		for _, replace := range []bool{false, true} {
			if _, _, err := SetTopicWithOptions(root, "dev", Topic{ID: "victim", Body: "pwned"}, SetOptions{Replace: replace, BodySet: true}, now); err == nil {
				t.Fatalf("SetTopicWithOptions(replace=%v) allowed symlinked topic file", replace)
			}
		}
		got, err := os.ReadFile(outsideFile)
		if err != nil || string(got) != "original" {
			t.Fatalf("outside file modified: %q, %v", got, err)
		}
		if fi, err := os.Lstat(linkPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink was altered: %v, %v", fi, err)
		}
	})

	t.Run("dangling symlink topic file", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing.md"), filepath.Join(scopeDir, "dangling.md")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetTopicWithOptions(root, "dev", Topic{ID: "dangling", Body: "hi"}, SetOptions{BodySet: true}, now); err == nil {
			t.Fatal("SetTopicWithOptions allowed dangling symlink topic file")
		}
	})

	t.Run("non-regular topic path", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "dev", "subdir.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetTopicWithOptions(root, "dev", Topic{ID: "subdir", Body: "hi"}, SetOptions{BodySet: true}, now); err == nil {
			t.Fatal("SetTopicWithOptions allowed directory at topic path")
		}
	})

	t.Run("symlinked MEMORY.md", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideIdx := filepath.Join(t.TempDir(), "MEMORY.md")
		if err := os.WriteFile(outsideIdx, []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideIdx, filepath.Join(scopeDir, IndexFile)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetTopicWithOptions(root, "dev", Topic{ID: "note", Body: "hi"}, SetOptions{BodySet: true}, now); err == nil {
			t.Fatal("SetTopicWithOptions allowed symlinked MEMORY.md")
		}
		got, err := os.ReadFile(outsideIdx)
		if err != nil || string(got) != "keep\n" {
			t.Fatalf("outside MEMORY.md modified: %q, %v", got, err)
		}
		if _, err := os.Lstat(filepath.Join(scopeDir, "note.md")); !os.IsNotExist(err) {
			t.Fatalf("topic file should not have been created: %v", err)
		}
	})

	t.Run("symlinked .memory.lock", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideLock := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.Symlink(outsideLock, filepath.Join(scopeDir, ".memory.lock")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := SetTopicWithOptions(root, "dev", Topic{ID: "note", Body: "hi"}, SetOptions{BodySet: true}, now); err == nil {
			t.Fatal("SetTopicWithOptions allowed symlinked .memory.lock")
		}
		if _, err := os.Lstat(outsideLock); !os.IsNotExist(err) {
			t.Fatalf("outside lock target should not have been created: %v", err)
		}
	})
}

func TestRemoveTopicSymlinkEscape(t *testing.T) {
	t.Run("symlinked scope dir", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "victim.md")
		if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "escaped")); err != nil {
			t.Fatal(err)
		}
		if err := RemoveTopic(root, "escaped", "victim"); err == nil {
			t.Fatal("RemoveTopic allowed symlinked scope dir")
		}
		if _, err := os.Stat(outsideFile); err != nil {
			t.Fatalf("outside file was removed: %v", err)
		}
	})

	t.Run("symlinked root dir", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real")
		scopeDir := filepath.Join(realRoot, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		victim := filepath.Join(scopeDir, "victim.md")
		if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		symRoot := filepath.Join(base, "sym")
		if err := os.Symlink(realRoot, symRoot); err != nil {
			t.Fatal(err)
		}
		if err := RemoveTopic(symRoot, "dev", "victim"); err == nil {
			t.Fatal("RemoveTopic allowed symlinked root dir")
		}
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("victim file was removed: %v", err)
		}
	})

	t.Run("symlinked topic file", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outsideFile := filepath.Join(t.TempDir(), "victim.md")
		if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(scopeDir, "victim.md")
		if err := os.Symlink(outsideFile, linkPath); err != nil {
			t.Fatal(err)
		}
		if err := RemoveTopic(root, "dev", "victim"); err == nil {
			t.Fatal("RemoveTopic allowed symlinked topic file")
		}
		if _, err := os.Stat(outsideFile); err != nil {
			t.Fatalf("outside file was removed: %v", err)
		}
		if _, err := os.Lstat(linkPath); err != nil {
			t.Fatalf("symlink was removed: %v", err)
		}
	})

	t.Run("dangling symlink topic file", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(scopeDir, "dangling.md")
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing.md"), linkPath); err != nil {
			t.Fatal(err)
		}
		err := RemoveTopic(root, "dev", "dangling")
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("RemoveTopic on dangling symlink = %v, want symlink error", err)
		}
		if _, err := os.Lstat(linkPath); err != nil {
			t.Fatalf("dangling symlink was removed: %v", err)
		}
	})

	t.Run("symlinked MEMORY.md", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		topicPath := filepath.Join(scopeDir, "note.md")
		if err := os.WriteFile(topicPath, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		outsideIdx := filepath.Join(t.TempDir(), "MEMORY.md")
		if err := os.WriteFile(outsideIdx, []byte("- [note](note.md)\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideIdx, filepath.Join(scopeDir, IndexFile)); err != nil {
			t.Fatal(err)
		}
		if err := RemoveTopic(root, "dev", "note"); err == nil {
			t.Fatal("RemoveTopic allowed symlinked MEMORY.md")
		}
		if _, err := os.Stat(topicPath); err != nil {
			t.Fatalf("topic file was removed: %v", err)
		}
		got, err := os.ReadFile(outsideIdx)
		if err != nil || string(got) != "- [note](note.md)\n" {
			t.Fatalf("outside MEMORY.md modified: %q, %v", got, err)
		}
	})

	t.Run("non-regular topic path", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "dev", "subdir.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := RemoveTopic(root, "dev", "subdir"); err == nil {
			t.Fatal("RemoveTopic allowed directory at topic path")
		}
	})

	t.Run("missing topic returns ErrNotExist without creating scope dir", func(t *testing.T) {
		root := t.TempDir()
		err := RemoveTopic(root, "missing", "nope")
		if !os.IsNotExist(err) {
			t.Fatalf("RemoveTopic missing = %v, want ErrNotExist", err)
		}
		if _, statErr := os.Lstat(filepath.Join(root, "missing")); !os.IsNotExist(statErr) {
			t.Fatalf("scope dir should not have been created: %v", statErr)
		}
	})

	t.Run("symlinked .memory.lock", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "dev")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		topicPath := filepath.Join(scopeDir, "note.md")
		if err := os.WriteFile(topicPath, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		outsideLock := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.Symlink(outsideLock, filepath.Join(scopeDir, ".memory.lock")); err != nil {
			t.Fatal(err)
		}
		if err := RemoveTopic(root, "dev", "note"); err == nil {
			t.Fatal("RemoveTopic allowed symlinked .memory.lock")
		}
		if _, err := os.Stat(topicPath); err != nil {
			t.Fatalf("topic file was removed: %v", err)
		}
		if _, err := os.Lstat(outsideLock); !os.IsNotExist(err) {
			t.Fatalf("outside lock target should not have been created: %v", err)
		}
	})
}
