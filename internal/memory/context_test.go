package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRenderContextEmptyAndLinkedClaude(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Empty store returns empty string
	got, err := RenderContext(root, "dev", ContextOptions{IncludeGlobal: true})
	if err != nil || got != "" {
		t.Fatalf("empty RenderContext = %q, %v; want empty", got, err)
	}

	if _, _, err := SetTopic(root, "dev", Topic{ID: "note_one", Description: "First note", Body: "body"}, now); err != nil {
		t.Fatal(err)
	}

	// Linked Claude with no LastSessionPath skips duplicate injection
	got, err = RenderContext(root, "dev", ContextOptions{IncludeGlobal: true, LinkedClaude: true})
	if err != nil || got != "" {
		t.Fatalf("LinkedClaude RenderContext = %q, %v; want empty", got, err)
	}

	// Non-linked renders compact summary
	got, err = RenderContext(root, "dev", ContextOptions{IncludeGlobal: true})
	if err != nil || !strings.Contains(got, "- note_one: First note") {
		t.Fatalf("RenderContext = %q, %v", got, err)
	}
}

// A project with no notes of its own, only shared ones, is told how to save too.
func TestRenderContextSaveWithoutNotes(t *testing.T) {
	root := t.TempDir()
	if _, _, err := SetTopic(root, GlobalScope, Topic{ID: "g", Body: "b"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for save, want := range map[string]string{"": "; save with `dev memory set dev <topic>`):", "X": "; X):"} {
		if got, err := RenderContext(root, "dev", ContextOptions{IncludeGlobal: true, Save: save}); err != nil || !strings.Contains(got, want) {
			t.Errorf("RenderContext(Save %q) = %q, %v; want %q", save, got, err, want)
		}
	}
}

func TestRenderContextBoundsAndRuneTruncation(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Huge single line with Polish diacritics and emoji in MEMORY.md must be rune-truncated cleanly
	longDesc := strings.Repeat("Zażółć gęślą jaźń 🚀 ", 50)
	dir := filepath.Join(root, "huge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	idx := fmt.Sprintf("- [State](project_state.md) — %s\n", longDesc)
	if err := os.WriteFile(filepath.Join(dir, IndexFile), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project_state.md"), []byte("---\nname: State\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for i := range 30 {
		id := fmt.Sprintf("topic_%02d", i)
		if _, _, err := SetTopic(root, "huge", Topic{ID: id, Description: fmt.Sprintf("Description %02d with detail", i), Body: "x"}, now); err != nil {
			t.Fatal(err)
		}
	}

	got, err := RenderContext(root, "huge", ContextOptions{MaxBytes: 900, MaxTopics: 25})
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(got) {
		t.Fatal("RenderContext returned invalid UTF-8")
	}
	if len(got) > 900 {
		t.Errorf("len(got) = %d exceeded strict MaxBytes=900", len(got))
	}
	if !strings.Contains(got, "…") {
		t.Errorf("expected rune ellipsis in truncated summary:\n%s", got)
	}
	if !strings.Contains(got, "more: run `dev memory list huge`") {
		t.Errorf("expected remainder pointer:\n%s", got)
	}
	// Very tight byte budget still respects MaxBytes
	tight, err := RenderContext(root, "huge", ContextOptions{MaxBytes: 120})
	if err != nil {
		t.Fatal(err)
	}
	if len(tight) > 120 || !utf8.ValidString(tight) {
		t.Errorf("tight budget failed: len=%d valid=%v", len(tight), utf8.ValidString(tight))
	}
}

func TestRenderContextManagerIsolationAndState(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	if _, _, err := SetTopic(root, "secretproj", Topic{ID: "secret_topic", Description: "Secret employer note", Body: "secret"}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetTopic(root, ManagerScope, Topic{ID: "mgr_note", Description: "Manager routing rule", Body: "route"}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SetTopic(root, GlobalScope, Topic{ID: "global_rule", Description: "Global coding pref", Body: "pref"}, now); err != nil {
		t.Fatal(err)
	}

	lastPath := filepath.Join(t.TempDir(), "boss-dev.md")
	lastContent := "# boss-dev: last session\n\n## From the boss (state note)\nn4, 06.12 10:00: Phase A tested; next: run Phase B\nWhy: keep going\n\n## Done\nNone.\n"
	if err := os.WriteFile(lastPath, []byte(lastContent), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := RenderContext(root, ManagerScope, ContextOptions{IncludeGlobal: true, LastSessionPath: lastPath})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "secret_topic") || strings.Contains(got, "Secret employer") {
		t.Fatalf("manager context leaked project memory:\n%s", got)
	}
	if !strings.Contains(got, "mgr_note") || !strings.Contains(got, "Global memory") || !strings.Contains(got, "Last boss state note:") {
		t.Fatalf("missing expected manager/global/state sections:\n%s", got)
	}
}

func TestRenderContextCustomRead(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"a", "b", "c"} {
		if _, _, err := SetTopic(root, "app", Topic{ID: id, Description: "desc " + id, Body: "body"}, now); err != nil {
			t.Fatal(err)
		}
	}
	got, err := RenderContext(root, "app", ContextOptions{
		MaxTopics: 1,
		MaxBytes:  500,
		Read:      "inspect with the list, show and search tools of the dev_memory MCP server",
		ReadMore:  "use the list or search tool of the dev_memory MCP server",
		Save:      "save with the save tool of the dev_memory MCP server",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "list, show and search tools of the dev_memory MCP server") {
		t.Errorf("missing custom Read in %q", got)
	}
	if !strings.Contains(got, "use the list or search tool of the dev_memory MCP server") {
		t.Errorf("missing custom ReadMore in %q", got)
	}
	if strings.Contains(got, "dev memory show") || strings.Contains(got, "dev memory list") {
		t.Errorf("leaked CLI read instruction in %q", got)
	}
	if len(got) > 500 {
		t.Errorf("exceeded MaxBytes: len=%d", len(got))
	}
}
