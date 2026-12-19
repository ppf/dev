package opencode

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gitIn runs git in dir with an identity of its own and no config of the user's.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo is a new repository with one commit, and that commit.
func repo(t *testing.T) (dir, root string) {
	t.Helper()
	dir = t.TempDir()
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	return dir, gitIn(t, dir, "rev-parse", "HEAD")
}

// writeIDFile writes text to the file opencode in the git directory of the repository dir.
func writeIDFile(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".git", "opencode"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The origin id is the one OpenCode v2.6.3 gave such a project on a scratch server; the others follow its rules.
func TestProjectID(t *testing.T) {
	const origin = "6f10b3ee5e89689156a19e2488d9d83ac056c522" // sha1 of git-remote:example.invalid/ZZ-Probe/One
	withOrigin, _ := repo(t)
	gitIn(t, withOrigin, "remote", "add", "origin", "git@Example.invalid:ZZ-Probe/One.git")
	worktree := filepath.Join(t.TempDir(), "w1")
	gitIn(t, withOrigin, "worktree", "add", "-q", worktree, "-b", "w1")
	writeIDFile(t, withOrigin, "unused\n")

	withFile, _ := repo(t)
	gitIn(t, withFile, "remote", "add", "origin", "file:///srv/one.git")
	writeIDFile(t, withFile, " from-file\n")
	fileWorktree := filepath.Join(t.TempDir(), "w2")
	gitIn(t, withFile, "worktree", "add", "-q", fileWorktree, "-b", "w2")

	plain, root := repo(t)

	empty := t.TempDir()
	gitIn(t, empty, "init", "-q")

	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	noGit := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, noGit); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ name, dir, want string }{
		{"origin", withOrigin, origin},
		{"origin, linked worktree", worktree, origin},
		{"file in the git directory", withFile, "from-file"},
		{"file in the git directory, linked worktree", fileWorktree, "from-file"},
		{"root commit", plain, root},
		{"no commit", empty, ""},
		{"no git", noGit, hash("directory:" + real)},
	} {
		if got, from, err := ProjectID(c.dir); err != nil || got != c.want || from == "" {
			t.Errorf("%s: ProjectID = %q from %q, %v, want %q", c.name, got, from, err, c.want)
		}
	}
}

func TestRemoteName(t *testing.T) {
	for remote, want := range map[string]string{
		"git@GitHub.com:Owner/Repo.git":       "github.com/Owner/Repo",
		"https://GitHub.com/Owner/Repo.git/":  "github.com/Owner/Repo",
		"https://github.com/owner/repo":       "github.com/owner/repo",
		"ssh://git@host.example:22/a/b.git":   "host.example/a/b",
		"host.example:a/b//":                  "",
		"file:///srv/repo.git":                "",
		"/srv/repo.git":                       "",
		"../repo":                             "",
		"":                                    "",
		"https://host.example/":               "",
		"git@host.example:/abs/path/repo.git": "host.example/abs/path/repo",
	} {
		if got := remoteName(remote); got != want {
			t.Errorf("remoteName(%q) = %q, want %q", remote, got, want)
		}
	}
}

// sessionServer answers a session's creation with project as its project's id, and records the rules it was sent.
func sessionServer(t *testing.T, project string, patch int) (c *Client, sent map[string][]Rule) {
	t.Helper()
	sent = map[string][]Rule{}
	c = fakeServer(t, "pw", func(w http.ResponseWriter, r *http.Request, body []byte) {
		var got struct {
			Permissions []Rule `json:"permissions"`
			Model       Model  `json:"model"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/session":
			sent["POST"] = got.Permissions
			sent["model "+got.Model.ProviderID+"/"+got.Model.ID] = nil
			fmt.Fprintf(w, `{"data":{"id":"ses_new","projectID":%q}}`, project)
		case "PATCH /api/session/ses_new":
			sent["PATCH"] = got.Permissions
			w.WriteHeader(patch)
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
	})
	return c, sent
}

// allowedFolders are the folders outside the worktree that rules let the file tools into unasked.
func allowedFolders(rules []Rule) []string {
	var folders []string
	for _, r := range rules {
		if r.Action == "external_directory" && r.Effect == "allow" {
			folders = append(folders, r.Resource)
		}
	}
	return folders
}

// A local worker starts with the local rules, never the plan's alone, and reads its project's output folder only.
func TestNewWorkerSessionLocal(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	dir, root := repo(t)
	c, sent := sessionServer(t, root, http.StatusOK)
	id, unread, err := c.NewWorkerSession("dev-x", dir, "local/test")
	if id != "ses_new" || unread != nil || err != nil {
		t.Fatalf("NewWorkerSession = %q, %v, %v", id, unread, err)
	}
	if _, ok := sent["model local/test"]; !ok {
		t.Errorf("model sent: %v", sent)
	}
	if want := RulesFor("local/test", dir, ""); !slices.Equal(sent["POST"], want) || len(want) <= len(Rules()) {
		t.Errorf("%d rules at creation, want the local model's %d (the plan's alone are %d)", len(sent["POST"]), len(want), len(Rules()))
	}
	shell := filepath.Join(data, "opencode", "shell")
	own := filepath.Join(shell, root)
	rules := sent["PATCH"]
	if got := allowedFolders(rules); !slices.Equal(got, []string{own + "/*"}) {
		t.Fatalf("folders allowed: %q, want only %q", got, own+"/*")
	}
	for _, r := range sent["POST"] {
		if !slices.Contains(rules, r) {
			t.Fatalf("rule %+v is gone with the output folder's", r)
		}
	}
	other := filepath.Join(shell, strings.Repeat("0", 40))
	for _, c := range []struct{ action, resource, want string }{
		{"external_directory", own + "/*", "allow"},
		{"external_directory", own + "/sub/*", "allow"},
		{"external_directory", other + "/*", "ask"},
		{"external_directory", shell + "/*", "ask"},
		{"external_directory", own + "x/*", "ask"},
		{"external_directory", filepath.Dir(shell) + "/*", "ask"},
		{"external_directory", "/home/me/.ssh/*", "deny"},
		{"external_directory", own + "/.ssh/*", "deny"},
		{"external_directory", own + "/sub/.aws/*", "deny"},
		{"external_directory", own + "/.config/gh/*", "deny"},
		{"read", own + "/sh_1.out", "allow"},
		{"read", own + "/.env", "deny"},
		{"read", own + "/id_rsa", "deny"},
		{"edit", own + "/sh_1.out", "deny"},
		{"edit", own + "/new/x.out", "deny"},
		{"edit", "main.go", "allow"},
		{"shell", "cat " + own + "/sh_1.out", "ask"},
		{"shell", "rm -f " + own + "/sh_1.out", "ask"},
		{"shell", "echo x > " + own + "/sh_1.out", "ask"},
	} {
		if got := decide(rules, c.action, c.resource); got != c.want {
			t.Errorf("%s %s: %s, want %s", c.action, c.resource, got, c.want)
		}
	}
	// The denials still come last
	deny := slices.IndexFunc(rules, func(r Rule) bool { return r.Action == "edit" && r.Resource == own+"/*" })
	if last := RulesFor("local/test", dir, ""); !slices.Equal(rules[deny+1:], last[len(last)-(len(rules)-deny-1):]) || rules[deny+1].Effect != "deny" {
		t.Error("the output folder's rules aren't right before the local denials")
	}
}

// Without the id dev makes for the project, or with another than the server's, no folder is allowed.
func TestNewWorkerSessionNoOutputFolder(t *testing.T) {
	data := t.TempDir()
	dir, root := repo(t)
	odd, _ := repo(t)
	writeIDFile(t, odd, "..\n")
	deep, _ := repo(t)
	writeIDFile(t, deep, "a/b\n")
	star, _ := repo(t)
	writeIDFile(t, star, "*\n")
	empty := t.TempDir()
	gitIn(t, empty, "init", "-q")
	for _, c := range []struct {
		name, dir, project, data string
		patch                    int
	}{
		{"another project's id", dir, strings.Repeat("0", 40), data, http.StatusOK},
		{"no id from the server", dir, "", data, http.StatusOK},
		{"no id from dev", empty, "", data, http.StatusOK},
		{"an id that names the parent folder", odd, "..", data, http.StatusOK},
		{"an id that names a deeper folder", deep, "a/b", data, http.StatusOK},
		{"an id that matches every folder", star, "*", data, http.StatusOK},
		{"a data folder that matches more", dir, root, filepath.Join(data, "a*"), http.StatusOK},
		{"a relative data folder", dir, root, "rel", http.StatusOK},
		{"the server refuses the rules", dir, root, data, http.StatusInternalServerError},
	} {
		t.Setenv("XDG_DATA_HOME", c.data)
		api, sent := sessionServer(t, c.project, c.patch)
		id, unread, err := api.NewWorkerSession("dev-x", c.dir, "local/test")
		if id != "ses_new" || unread == nil || err != nil {
			t.Errorf("%s: NewWorkerSession = %q, %v, %v, want the session and why it can't read its output", c.name, id, unread, err)
		}
		if _, patched := sent["PATCH"]; patched != (c.patch != http.StatusOK) {
			t.Errorf("%s: rules sent again: %v", c.name, patched)
		}
		if got := allowedFolders(sent["POST"]); len(got) > 0 {
			t.Errorf("%s: folders allowed: %q", c.name, got)
		}
		if want := RulesFor("local/test", c.dir, ""); !slices.Equal(sent["POST"], want) {
			t.Errorf("%s: %d rules at creation, want the local model's %d", c.name, len(sent["POST"]), len(want))
		}
	}
}

// The Google plan's worker keeps its rules: no local ones, no folder.
func TestNewWorkerSessionPlan(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir, root := repo(t)
	for model, want := range map[string]string{"": WorkerModel.ID, "gemini-4-neon": "gemini-4-neon"} {
		c, sent := sessionServer(t, root, http.StatusOK)
		id, unread, err := c.NewWorkerSession("dev-x", dir, model)
		if id != "ses_new" || unread != nil || err != nil {
			t.Fatalf("NewWorkerSession = %q, %v, %v", id, unread, err)
		}
		if _, ok := sent["model google-ai-plan/"+want]; !ok {
			t.Errorf("model sent: %v", sent)
		}
		if _, patched := sent["PATCH"]; patched || !slices.Equal(sent["POST"], Rules()) {
			t.Errorf("%q: rules %d (sent again: %v), want the plan's %d once", model, len(sent["POST"]), patched, len(Rules()))
		}
	}
}

func TestOutputRulesNone(t *testing.T) {
	if got := outputRules(""); got != nil {
		t.Errorf("rules for no folder: %+v", got)
	}
}

// A worker's question tool runs unasked, a local one's too: dev shows the form it opens, and the permission prompt
// before it says nothing of the question.
func TestRulesAllowQuestion(t *testing.T) {
	for name, rules := range map[string][]Rule{"local": RulesFor("local/test", "/wt/dev", ""), "plan": Rules()} {
		if got := decide(rules, "question", "*"); got != "allow" {
			t.Errorf("%s question: %s, want allow", name, got)
		}
	}
}

// Without XDG_DATA_HOME the folder is under ~/.local/share, where OpenCode keeps it; a mismatch says what dev used.
func TestOutputFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	dir, root := repo(t)
	if got, err := outputFolder(dir, root); err != nil || got != filepath.Join(home, ".local", "share", "opencode", "shell", root) {
		t.Errorf("outputFolder = %q, %v", got, err)
	}
	_, err := outputFolder(dir, "other")
	if err == nil || !strings.Contains(err.Error(), "from a root commit") || !strings.Contains(err.Error(), `OpenCode "other"`) {
		t.Errorf("mismatch: %v, want both ids and what dev made its from", err)
	}
}
