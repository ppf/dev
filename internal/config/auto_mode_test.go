package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadAutoModeValidAndDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "projects.toml")
	src := `
[[project]]
name = "alpha"
path = "/tmp/alpha"

[project.auto_mode]
enabled = true
todo = true
permission = false
allow_actions = ["work_order", "merge_green_pr", "release", "mail_self_only", "mail_analysis", "diagram_update", "draft_prepare"]
self_emails = ["me@example.com", "alt@example.org"]

[[project]]
name = "beta"
path = "/tmp/beta"

[project.auto_mode]
enabled = true
todo = true
max_consecutive = 3
allow_actions = ["work_order"]

[[project]]
name = "gamma"
path = "/tmp/gamma"
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	projects, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(projects) != 3 {
		t.Fatalf("len(projects) = %d, want 3", len(projects))
	}

	a := projects[0]
	if !a.AutoModeEnabled() || a.AutoMode == nil {
		t.Fatalf("alpha.AutoModeEnabled() = false, want true")
	}
	if !a.AutoMode.Todo || a.AutoMode.Permission {
		t.Errorf("alpha flags = todo:%v permission:%v, want true/false", a.AutoMode.Todo, a.AutoMode.Permission)
	}
	if !slices.Equal(a.AutoMode.AllowActions, []string{"work_order", "merge_green_pr", "release", "mail_self_only", "mail_analysis", "diagram_update", "draft_prepare"}) {
		t.Errorf("alpha allow_actions = %v", a.AutoMode.AllowActions)
	}
	if !slices.Equal(a.AutoMode.SelfEmails, []string{"me@example.com", "alt@example.org"}) {
		t.Errorf("alpha self_emails = %v", a.AutoMode.SelfEmails)
	}
	if got := a.AutoMode.EffectiveMaxConsecutive(); got != DefaultAutoModeMaxConsecutive {
		t.Errorf("alpha EffectiveMaxConsecutive() = %d, want %d", got, DefaultAutoModeMaxConsecutive)
	}

	b := projects[1]
	if got := b.AutoMode.EffectiveMaxConsecutive(); got != 3 {
		t.Errorf("beta EffectiveMaxConsecutive() = %d, want 3", got)
	}

	g := projects[2]
	if g.AutoModeEnabled() || g.AutoMode != nil {
		t.Errorf("gamma should have auto_mode disabled by default, got %+v", g.AutoMode)
	}
}

func TestLoadAutoModeValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name: "unknown key in project.auto_mode",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
todos = true
`,
			wantErr: "unknown [project.auto_mode] key",
		},
		{
			name: "the old catch-all action",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
allow_actions = ["todo_answer"]
`,
			wantErr: "todo_answer is gone, name each action: work_order, merge_green_pr, release",
		},
		{
			name: "a card type only the user decides is no action",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
allow_actions = ["money"]
`,
			wantErr: "unknown action",
		},
		{
			name: "negative max_consecutive",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
max_consecutive = -1
`,
			wantErr: "max_consecutive",
		},
		{
			name: "empty allow_actions entry",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
allow_actions = [" "]
`,
			wantErr: "allow_actions",
		},
		{
			name: "whitespace in allow_actions entry",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
allow_actions = ["todo answer"]
`,
			wantErr: "allow_actions",
		},
		{
			name: "unknown allow_actions entry",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
allow_actions = ["delete_prod"]
`,
			wantErr: "unknown action",
		},
		{
			name: "invalid self_email without at sign",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
self_emails = ["not-an-email"]
`,
			wantErr: "self_emails",
		},
		{
			name: "whitespace in self_email",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
self_emails = ["me @example.com"]
`,
			wantErr: "self_emails",
		},
		{
			name: "control char in self_email",
			toml: `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
self_emails = ["me\u202e@example.com"]
`,
			wantErr: "control character",
		},
		{
			name: "invalid project name with auto_mode enabled",
			toml: `
[[project]]
name = "a/b"
path = "/tmp/ab"
[project.auto_mode]
enabled = true
`,
			wantErr: "OpenBot can't take this name",
		},
		{
			name: "case collision with auto_mode enabled",
			toml: `
[[project]]
name = "Alpha"
path = "/tmp/a1"
[project.auto_mode]
enabled = true

[[project]]
name = "alpha"
path = "/tmp/a2"
`,
			wantErr: "differ only by case",
		},
		{
			name:    "unicode journal dir collision with auto_mode enabled",
			toml:    "[[project]]\nname = \"caf\u00e9\"\npath = \"/tmp/c1\"\n[project.auto_mode]\nenabled = true\n\n[[project]]\nname = \"cafe\u0301\"\npath = \"/tmp/c2\"\n",
			wantErr: "share the same journal directory",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "projects.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
