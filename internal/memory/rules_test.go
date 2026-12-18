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

func TestGlobalRules(t *testing.T) {
	const limit = 32 << 10
	for _, tc := range []struct{ name, text, failure string }{
		{"missing scope", "", ""}, {"missing file", "", ""}, {"blank", " \n\t", ""},
		{"exact", "  keep spacing\n", ""}, {"limit", strings.Repeat("x", limit), ""},
		{"oversize", strings.Repeat("x", limit+1), "32768"},
		{"secret", "password = " + strings.Repeat("b", 24), "blocked"},
		{"directory", "", "regular"}, {"file link", "", "symlink"},
		{"scope link", "", "symlink"}, {"root link", "", "symlink"}, {"unreadable", "", "permission"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", cfg)
			root := filepath.Join(cfg, "dev/memory")
			scope := filepath.Join(root, GlobalScope)
			path := filepath.Join(scope, GlobalRulesFile)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "root link" || tc.name == "scope link" {
				link := root
				if tc.name == "scope link" {
					link = scope
				}
				check(os.MkdirAll(filepath.Dir(link), 0700))
				check(os.Symlink(t.TempDir(), link))
			}
			if tc.name != "missing scope" {
				check(os.MkdirAll(scope, 0700))
			}
			switch tc.name {
			case "missing scope", "missing file":
			case "directory":
				check(os.Mkdir(path, 0700))
			case "file link":
				check(os.Symlink(scope, path))
			case "unreadable":
				if os.Geteuid() == 0 {
					t.Skip("root can read mode 000")
				}
				check(os.WriteFile(path, nil, 0))
			default:
				check(os.WriteFile(path, []byte(tc.text), 0600))
			}
			got, err := GlobalRules()
			if tc.failure != "" {
				if err == nil || got != "" || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.failure) || strings.Contains(err.Error(), "bbbbbbbb") {
					t.Fatalf("want safe %q error with path, got %d bytes, %v", tc.failure, len(got), err)
				}
			} else if err != nil || got != tc.text && !(got == "" && strings.TrimSpace(tc.text) == "") {
				t.Fatalf("got %d bytes, %v", len(got), err)
			}
		})
	}
}

func TestCodexGlobalDelivery(t *testing.T) {
	opts := DoctorOptions{MemoryRoot: t.TempDir(), CodexDir: t.TempDir()}
	scope := filepath.Join(opts.MemoryRoot, GlobalScope)
	if err := os.Mkdir(scope, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(dir, file, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(status, delivery string) {
		t.Helper()
		got := diagnoseGlobal(opts)
		if got.CodexStatus != status || got.CodexDelivery != delivery {
			t.Fatalf("got %s/%s, want %s/%s", got.CodexStatus, got.CodexDelivery, status, delivery)
		}
	}
	check("missing", "none")
	write(scope, GlobalRulesFile, "canonical")
	check("missing", "dev")
	write(opts.CodexDir, "AGENTS.md", "personal")
	check("independent", "dev")
	write(opts.CodexDir, "AGENTS.md", "canonical")
	check("copy-identical", "native")
	write(opts.CodexDir, "AGENTS.override.md", "personal override")
	check("copy-identical", "dev")
	write(opts.CodexDir, "AGENTS.override.md", "  ")
	check("copy-identical", "native")
	write(scope, GlobalRulesFile, strings.Repeat("x", maxGlobalRules+1))
	check("independent", "blocked")
}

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
	if !rep.Global.CanonicalExists || !rep.Global.ClaudeImportsGlobal || !rep.Global.ClaudeAllowOK || rep.Global.CodexStatus != "linked" || rep.Global.CodexDelivery != "native" {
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
