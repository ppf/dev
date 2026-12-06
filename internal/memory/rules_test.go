package memory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

func TestDiagnose(t *testing.T) {
	base := t.TempDir()
	claudeDir := filepath.Join(base, "claude")
	codexDir := filepath.Join(base, "codex")
	geminiDir := filepath.Join(base, "gemini")
	memRoot := filepath.Join(base, "memory")
	mgrDir := filepath.Join(base, "manager")

	for _, d := range []string{claudeDir, codexDir, filepath.Join(geminiDir, "config"), filepath.Join(memRoot, GlobalScope), mgrDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	canonical := filepath.Join(memRoot, GlobalScope, GlobalRulesFile)
	if err := os.WriteFile(canonical, []byte("# Global rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "CLAUDE.md"), []byte("@"+canonical+"\n# Claude specifics\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf(`{"permissions":{"allow":[%q]}}`, SuggestedClaudeAllowRule(memRoot))
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canonical, filepath.Join(codexDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	projSynced := filepath.Join(base, "proj-synced")
	projImport := filepath.Join(base, "proj-import")
	projDrift := filepath.Join(base, "proj-drift")
	projNative := filepath.Join(base, "proj-native")
	for _, d := range []string{projSynced, projImport, projDrift, projNative} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(projNative, "AGENTS.md"), []byte("native rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink synced repo
	if err := os.WriteFile(filepath.Join(projSynced, "AGENTS.md"), []byte("rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("AGENTS.md", filepath.Join(projSynced, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	// @import synced repo
	if err := os.WriteFile(filepath.Join(projImport, "AGENTS.md"), []byte("rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projImport, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Drifted repo
	if err := os.WriteFile(filepath.Join(projDrift, "AGENTS.md"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDrift, "CLAUDE.md"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if _, _, err := SetTopic(memRoot, "synced", Topic{ID: "t1", Description: "d", Body: "b"}, now); err != nil {
		t.Fatal(err)
	}
	// Broken symlink inside synced scope + invalid project scope name must be surfaced as warnings
	if err := os.Symlink(filepath.Join(memRoot, "synced", "missing.md"), filepath.Join(memRoot, "synced", "broken.md")); err != nil {
		t.Fatal(err)
	}
	projects := []config.Project{
		{Name: "synced", Path: projSynced, ShareMemory: true},
		{Name: "imp", Path: projImport},
		{Name: "drift", Path: projDrift},
		{Name: "native", Path: projNative},
		{Name: "_badname", Path: projDrift},
	}

	rep, err := Diagnose(DoctorOptions{
		ClaudeDir:  claudeDir,
		CodexDir:   codexDir,
		GeminiDir:  geminiDir,
		MemoryRoot: memRoot,
		ManagerDir: mgrDir,
		Projects:   projects,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Global.CanonicalExists || !rep.Global.ClaudeImportsGlobal || !rep.Global.ClaudeAllowOK || rep.Global.CodexStatus != "linked" {
		t.Fatalf("unexpected Global status: %+v", rep.Global)
	}

	byName := map[string]ProjectDoctorStatus{}
	for _, p := range rep.Projects {
		byName[p.Name] = p
	}
	if byName["synced"].RulesStatus != "synced (symlink)" || !byName["synced"].ShareMemory || byName["synced"].TopicCount != 1 {
		t.Errorf("synced status = %+v", byName["synced"])
	}
	if len(byName["synced"].Warnings) == 0 || !strings.Contains(byName["synced"].Warnings[0], "dangling symlink") {
		t.Errorf("expected dangling symlink warning on synced, got %+v", byName["synced"].Warnings)
	}
	if byName["native"].RulesStatus != "synced (native AGENTS.md)" {
		t.Errorf("native status = %q, want synced (native AGENTS.md)", byName["native"].RulesStatus)
	}
	if byName["imp"].RulesStatus != "synced (@import)" {
		t.Errorf("imp status = %+v", byName["imp"])
	}
	if byName["drift"].RulesStatus != "drifted" {
		t.Errorf("drift status = %+v", byName["drift"])
	}
	if len(byName["_badname"].Warnings) == 0 || !strings.Contains(byName["_badname"].Warnings[0], "reserved") {
		t.Errorf("_badname expected warning, got %+v", byName["_badname"])
	}
}

func TestReadClaudeInstructionFilesNestedPluginConfigs(t *testing.T) {
	claudeDir := t.TempDir()
	settings := `{
  "pluginConfigs": {
    "cc-plugin-agents-md@builtin": {
      "options": {
        "instructionFiles": "claude-md-and-agents-md"
      }
    }
  }
}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readClaudeInstructionFiles(claudeDir); got != "claude-md-and-agents-md" {
		t.Fatalf("readClaudeInstructionFiles nested pluginConfigs = %q, want claude-md-and-agents-md", got)
	}
}
