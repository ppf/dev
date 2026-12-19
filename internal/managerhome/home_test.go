package managerhome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stateDir(t *testing.T) string {
	t.Helper()
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	return state
}

func TestPath(t *testing.T) {
	for _, bad := range []string{" /tmp/profile", "   ", "/tmp/ta\tb", "/tmp/new\nline", "/tmp/cr\r"} {
		t.Setenv("XDG_STATE_HOME", bad)
		if _, err := Path(); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPrepare(t *testing.T) {
	state := stateDir(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	want := filepath.Join(state, "dev", "codex-manager")
	if err := Check(want); err == nil || !strings.Contains(err.Error(), "prepare-profile") {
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
	for _, name := range []string{"permissions", "link", "linked file", "config.toml", "hooks.json", "sessions", "auth.json", ".env", ".ENV", "project"} {
		t.Run(name, func(t *testing.T) {
			state := stateDir(t)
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
			} else if name == "link" && !strings.Contains(err.Error(), home+" must be a directory") {
				t.Fatal(err)
			}
			if err := Check(home); err == nil || strings.Contains(err.Error(), "prepare-profile") || name == "link" && !strings.Contains(err.Error(), home+" must be a directory") {
				t.Fatalf("unsafe home or wrong repair hint: %v", err)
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

func TestPrepareInterrupted(t *testing.T) {
	for _, name := range []string{"hooks.json", "config.toml"} {
		t.Run(name, func(t *testing.T) {
			home := filepath.Join(stateDir(t), "dev", "codex-manager")
			if err := os.MkdirAll(home, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".prepare-"+name+"-12345"), []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
			// The other file was linked, but the process died before removing its staging name.
			other, data := "config.toml", settings
			if name == other {
				other, data = "hooks.json", hooks
			}
			path := filepath.Join(home, other)
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(path, filepath.Join(home, ".prepare-"+other+"-45678")); err != nil {
				t.Fatal(err)
			}
			if _, err := Prepare(); err != nil {
				t.Fatal(err)
			}
			if err := Check(home); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHistoryMissingUnderLink(t *testing.T) {
	stateDir(t)
	home, err := Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "sessions", "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{filepath.Join(link, "gone"), filepath.Join(home, "elsewhere", "gone")} {
		if _, err := History(home, bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPrepareConcurrent(t *testing.T) {
	stateDir(t)
	start := make(chan struct{})
	errs := make(chan error, 16)
	for range cap(errs) {
		go func() { <-start; _, err := Prepare(); errs <- err }()
	}
	close(start)
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	home, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(home); err != nil {
		t.Fatal(err)
	}
}

func TestRejectRulesAndCheckNoGit(t *testing.T) {
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	home, err := Prepare()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "evil.rules"), []byte(`prefix_rule(pattern=["sh"], decision="allow")`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(home); err == nil || !strings.Contains(err.Error(), "rules") {
		t.Fatalf("Check allowed evil.rules: %v", err)
	}
	_ = os.Remove(filepath.Join(home, "evil.rules"))
	if err := os.Mkdir(filepath.Join(home, "rules"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Check(home); err == nil || !strings.Contains(err.Error(), "rules") {
		t.Fatalf("Check allowed rules/ dir: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(home, "rules"))
	if err := Check(home); err != nil {
		t.Fatalf("Check failed after cleanup: %v", err)
	}

	plain := t.TempDir()
	if err := CheckNoGit(plain); err != nil {
		t.Fatalf("CheckNoGit refused plain dir: %v", err)
	}
	nested := filepath.Join(plain, "sub", "mgr")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(plain, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckNoGit("relative/path"); err == nil || !strings.Contains(err.Error(), "must be absolute") {
		t.Fatalf("CheckNoGit allowed relative path: %v", err)
	}
	if err := CheckNoGit(nested); err == nil || !strings.Contains(err.Error(), "git repository") {
		t.Fatalf("CheckNoGit allowed directory inside git repository: %v", err)
	}
	// Symlink pointing to a subdirectory inside a git repo must also be refused.
	linkBase := t.TempDir()
	linkToRepoSub := filepath.Join(linkBase, "mgr-link")
	if err := os.Symlink(nested, linkToRepoSub); err != nil {
		t.Fatal(err)
	}
	if err := CheckNoGit(linkToRepoSub); err == nil || !strings.Contains(err.Error(), "git repository") {
		t.Fatalf("CheckNoGit allowed symlink into git repository subdir: %v", err)
	}
	// Broken symlink must fail closed.
	brokenLink := filepath.Join(linkBase, "broken-link")
	if err := os.Symlink(filepath.Join(linkBase, "missing-target"), brokenLink); err != nil {
		t.Fatal(err)
	}
	if err := CheckNoGit(brokenLink); err == nil {
		t.Fatal("CheckNoGit allowed broken symlink")
	}
}
