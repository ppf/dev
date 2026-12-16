package managerhome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepare(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CODEX_HOME", t.TempDir())
	want := filepath.Join(state, "dev", "codex-manager")
	if Check(want) == nil {
		t.Fatal("missing home accepted")
	}
	for i := range 2 {
		got, err := Prepare()
		if err != nil || got != want {
			t.Fatalf("run %d: %s %v", i, got, err)
		}
	}
	entries, err := os.ReadDir(want)
	if err != nil || len(entries) != 2 || entries[0].Name() != "config.toml" || entries[1].Name() != "hooks.json" {
		t.Fatal(entries, err)
	}
	if err := Check(want); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", os.Getenv("CODEX_HOME")} {
		if Check(bad) == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestRefuseChanges(t *testing.T) {
	for _, name := range []string{"permissions", "link", "linked file", "config.toml", "hooks.json", "sessions", "auth.json", "project"} {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			home := filepath.Join(state, "dev", "codex-manager")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			if name == "link" {
				must(os.Mkdir(filepath.Dir(home), 0700))
				must(os.Symlink(t.TempDir(), home))
			} else {
				_, err := Prepare()
				must(err)
				switch name {
				case "project":
					must(os.Mkdir(filepath.Join(state, ".git"), 0700))
				case "permissions":
					must(os.Chmod(home, 0755))
				case "sessions":
					must(os.Symlink(t.TempDir(), filepath.Join(home, name)))
				case "linked file":
					path := filepath.Join(home, "hooks.json")
					must(os.Rename(path, path+".old"))
					must(os.Symlink(path+".old", path))
				default:
					must(os.WriteFile(filepath.Join(home, name), []byte("changed"), 0600))
				}
			}
			if _, err := Prepare(); err == nil || !strings.Contains(err.Error(), "manager") {
				t.Fatalf("prepare: %v", err)
			}
			if Check(home) == nil {
				t.Fatal("accepted unsafe home")
			}
			if strings.HasSuffix(name, ".toml") || name == "hooks.json" {
				got, err := os.ReadFile(filepath.Join(home, name))
				must(err)
				if string(got) != "changed" {
					t.Fatal("overwritten")
				}
			}
		})
	}
}
