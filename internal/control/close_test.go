package control

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
)

// prDelivered looks the PR/MR up by commit in origin's repository, through fake gh and glab on PATH that log
// their api calls and answer with reply; gh is signed in to github.com and ghe.example.com.
func TestPRDelivered(t *testing.T) {
	const head, other = "aaaa", "bbbb"
	pr := func(state, merged, sha, base string) string {
		r := strings.NewReplacer("STATE", state, "MERGED", merged, "SHA", sha, "BASE", base)
		return r.Replace(`{"number":7,"state":"STATE","merged_at":MERGED,"head":{"sha":"SHA","repo":{"full_name":"me/core"}},` +
			`"base":{"ref":"BASE","repo":{"full_name":"up/core"}}}`)
	}
	mr := func(state, sha string) string {
		r := strings.NewReplacer("STATE", state, "SHA", sha)
		return r.Replace(`{"iid":12,"state":"STATE","sha":"SHA","target_branch":"main"}`)
	}
	list := func(items ...string) string { return "[" + strings.Join(items, ",") + "]" }
	const (
		fork    = "git@github.com:me/core.git"
		lab     = "https://git.example.com/group/sub/proj.git"
		ghCall  = "gh api --hostname github.com repos/me/core/commits/aaaa/pulls"
		labCall = "glab api --hostname git.example.com projects/group%2Fsub%2Fproj/repository/commits/aaaa/merge_requests"
	)
	for _, tt := range []struct {
		name, origin, reply, call, want string
	}{
		{"open fork PR", fork, list(pr("open", "null", head, "main")), ghCall, ""},
		{"merged PR", fork, list(pr("closed", `"2026-11-03T00:00:00Z"`, head, "main")), ghCall, ""},
		{"merged elsewhere", fork, list(pr("closed", `"2026-11-03T00:00:00Z"`, head, "release")), ghCall, "PR #7 was merged into release"},
		{"closed PR", fork, list(pr("closed", "null", head, "main")), ghCall, "PR #7 is closed"},
		{"HEAD behind PR head", fork, list(pr("open", "null", other, "main")), ghCall, "PR #7 is at bbbb, not at its HEAD aaaa"},
		{"one of several PRs", fork, list(pr("closed", "null", other, "main"), pr("open", "null", head, "release")), ghCall, ""},
		{"several refused", fork, list(pr("open", "null", other, "main"), pr("closed", "null", head, "main")), ghCall, "PR #7 is at bbbb, not at its HEAD aaaa; PR #7 is closed"},
		{"other forks' PR", fork, list(strings.ReplaceAll(pr("closed", `"2026-11-03T00:00:00Z"`, head, "main"), "/core", "/other")), ghCall, "no PR has it"},
		{"PR into origin", fork, list(strings.NewReplacer("me/core", "you/core", "up/core", "me/core").Replace(pr("open", "null", head, "main"))), ghCall, ""},
		{"GitHub Enterprise", "git@ghe.example.com:me/core.git", list(pr("open", "null", head, "main")), "gh api --hostname ghe.example.com repos/me/core/commits/aaaa/pulls", ""},
		{"no PR", fork, `[]`, ghCall, "no PR has it"},
		{"open MR", lab, list(mr("opened", head)), labCall, ""},
		{"merged MR", lab, list(mr("merged", head)), labCall, ""},
		{"HEAD behind MR head", lab, list(mr("opened", other)), labCall, "MR #12 is at bbbb, not at its HEAD aaaa"},
		{"local origin", "/srv/origin.git", `[]`, "", "origin /srv/origin.git isn't a GitHub or GitLab repository"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := fakeForges(t, tt.reply)
			wt := t.TempDir()
			for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", tt.origin}} {
				if out, err := exec.Command("git", append([]string{"-C", wt}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}

			pr, err := prDelivered(wt, "origin/main", head)
			if got := errString(err); got != tt.want {
				t.Errorf("prDelivered = %q, want %q", got, tt.want)
			}
			kind := cmp.Or(map[string]string{lab: "MR"}[tt.origin], "PR")
			if err == nil && (pr.Kind != kind || pr.Head != head) {
				t.Errorf("prDelivered = %+v, want the %s at %s", pr, kind, head)
			}
			calls, _ := os.ReadFile(log)
			if got := strings.TrimSpace(string(calls)); got != tt.call {
				t.Errorf("calls %q, want %q", got, tt.call)
			}
		})
	}
}

// fakeForges puts fake gh and glab first on PATH that log their api calls to the returned file and answer with
// reply; `gh auth status` succeeds for github.com and ghe.example.com.
func fakeForges(t *testing.T, reply string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	for _, tool := range []string{"gh", "glab"} {
		script := "#!/bin/sh\n" +
			`[ "$1" = auth ] && { [ "$4" = github.com ] || [ "$4" = ghe.example.com ]; exit; }` + "\n" +
			"echo \"" + tool + " $*\" >> " + log + "\ncat <<'EOF'\n" + reply + "\nEOF\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}

// origin is a local bare repository, later behind a github.com URL (insteadOf) whose PRs a fake gh lists.
func TestDelivered(t *testing.T) {
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"} {
		t.Setenv(k, v)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, origin := filepath.Join(dir, "repo"), filepath.Join(dir, "origin.git")
	git(dir, "init", "-q", "--bare", "-b", "main", origin)
	git(dir, "init", "-q", "-b", "main", root)
	git(root, "commit", "-q", "--allow-empty", "-m", "init")
	git(root, "remote", "add", "origin", origin)
	git(root, "push", "-q", "origin", "main")
	worker := func(name string) string {
		wt := filepath.Join(root, ".claude", "worktrees", name)
		git(root, "worktree", "add", "-q", "-b", name, wt, "origin/main")
		return wt
	}
	inBase, dirty, ahead := worker("in-base"), worker("dirty"), worker("ahead")
	if err := os.WriteFile(filepath.Join(dirty, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	git(dirty, "add", "f")
	git(ahead, "commit", "-q", "--allow-empty", "-m", "work")
	head := git(ahead, "rev-parse", "HEAD")

	check := func(name, path string, want Delivery) {
		t.Helper()
		got, err := Delivered(path)
		if got.Delivered != (err == nil) || err != nil && got.Reason != err.Error() {
			t.Errorf("%s: Delivered = %+v, %v: delivered and reason disagree with the error", name, got, err)
		}
		if got.Delivered != want.Delivered || !strings.Contains(got.Reason, want.Reason) || got.PR != want.PR || got.Head != want.Head {
			t.Errorf("%s: Delivered = %+v, want %+v", name, got, want)
		}
	}
	check("in base", inBase, Delivery{Delivered: true, Head: git(inBase, "rev-parse", "HEAD"), Reason: "in origin/main"})
	check("main checkout", root, Delivery{Reason: root + " isn't in a .claude/worktrees worktree"})
	check("dirty", dirty, Delivery{Head: git(dirty, "rev-parse", "HEAD"), Reason: dirty + " has uncommitted changes to tracked files"})
	check("ahead, local origin", ahead, Delivery{Head: head, Reason: "and no PR/MR open or merged at its HEAD: origin " + origin + " isn't a GitHub or GitLab repository"})

	const github = "git@github.com:me/core.git"
	git(root, "remote", "set-url", "origin", github)
	git(root, "config", "url."+origin+".insteadOf", github)
	fakeForges(t, `[{"number":7,"state":"open","merged_at":null,"head":{"sha":"`+head+`","repo":{"full_name":"me/core"}},`+
		`"base":{"ref":"main","repo":{"full_name":"me/core"}}}]`)
	check("open PR", ahead, Delivery{Delivered: true, Head: head, Reason: "PR #7 open", PR: 7})
	if err := os.WriteFile(filepath.Join(ahead, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	git(ahead, "add", "f")
	check("dirty at an open PR", ahead, Delivery{Head: head, Reason: ahead + " has uncommitted changes to tracked files"})
	git(ahead, "commit", "-q", "--allow-empty", "-m", "unpushed")
	check("commit after the PR", ahead, Delivery{Head: git(ahead, "rev-parse", "HEAD"), Reason: "PR #7 is at " + head})
}

func TestRemoteRepo(t *testing.T) {
	for _, tt := range []struct{ remote, host, repo string }{
		{"git@github.com:ppf/core.git", "github.com", "ppf/core"},
		{"https://github.com/ppf/core", "github.com", "ppf/core"},
		{"ssh://git@git.example.com:2222/group/sub/proj.git", "git.example.com", "group/sub/proj"},
		{"git.example.com:group/proj.git", "git.example.com", "group/proj"},
		{"https://git.example.com:8443/group/proj", "git.example.com:8443", "group/proj"},
	} {
		if host, repo, err := remoteRepo(tt.remote); err != nil || host != tt.host || repo != tt.repo {
			t.Errorf("remoteRepo(%q) = %q, %q, %v; want %q, %q", tt.remote, host, repo, err, tt.host, tt.repo)
		}
	}
	for _, remote := range []string{"/srv/origin.git", "../origin", "file:///srv/origin.git", "https://github.com/"} {
		if _, _, err := remoteRepo(remote); err == nil {
			t.Errorf("remoteRepo(%q): want an error", remote)
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Without an origin remote, delivered means in the main checkout's branch, which dev agent start branched from.
func TestDeliveredNoOrigin(t *testing.T) {
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"} {
		t.Setenv(k, v)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "repo")
	git(dir, "init", "-q", "-b", "master", root)
	git(root, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(root, ".claude", "worktrees", "w")
	git(root, "worktree", "add", "-q", "-b", "w", wt)
	git(wt, "commit", "-q", "--allow-empty", "-m", "work")
	head := git(wt, "rev-parse", "HEAD")

	if d, err := Delivered(wt); err == nil || !strings.Contains(d.Reason, "aren't in master, and no PR/MR open or merged at its HEAD: no origin remote") {
		t.Errorf("not merged: Delivered = %+v, %v; want refused, not in master", d, err)
	}
	git(root, "merge", "-q", "--ff-only", "w")
	if d, err := Delivered(wt); err != nil || d.Reason != "in master" || d.Head != head {
		t.Errorf("merged: Delivered = %+v, %v; want delivered in master at %s", d, err, head)
	}
	git(root, "checkout", "-q", "--detach")
	if _, err := Delivered(wt); err == nil || !strings.Contains(err.Error(), "no branch checked out") {
		t.Errorf("detached main checkout: Delivered err = %v; want no branch checked out", err)
	}
}

// markStart records that dev starts boss now on the server at socket.
func markStart(t *testing.T, socket, boss string) {
	t.Helper()
	if err := sidebar.MarkBossStart(tmux.NewFake(func([]string) (string, error) { return socket, nil }), boss); err != nil {
		t.Fatal(err)
	}
}

// A worker whose starter tag names no live boss closes only when that starter is surely closed.
func TestStarterClosed(t *testing.T) {
	const socket = "/tmp/tmux-1/default"
	type live struct{ name, id, project, herd string }
	other := live{"boss-b", "$3", "b", "1"}
	after, before := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	closed := sidebar.Ended{Session: "boss-a", Boss: true, Socket: socket, At: after}
	for _, tt := range []struct {
		name, starter string
		outside       bool
		sessions      []live
		record        *sidebar.Ended
		unmarked      bool   // no start of the starter recorded, else now
		want          string // "" for closable
	}{
		{name: "nobody started it"},
		{name: "session id gone", starter: "$9", sessions: []live{other}},
		{name: "session id runs, renamed", starter: "$3", sessions: []live{other}, want: "started by boss-b, which runs"},
		{name: "boss closed", starter: "boss-a", sessions: []live{other, {"manager", "$4", "manager", "1"}}, record: &closed},
		{name: "manager closed", starter: "manager", sessions: []live{other}, record: &sidebar.Ended{Session: "manager", Boss: true, Socket: socket, At: after}},
		{name: "boss running again", starter: "boss-a", sessions: []live{{"boss-a", "$5", "a", "1"}}, record: &closed, want: "which runs"},
		{name: "boss restored, not marked yet", starter: "boss-a", sessions: []live{{"boss-a", "$5", "", ""}}, record: &closed, want: "which runs"},
		{name: "boss renamed", starter: "boss-a", sessions: []live{{"mine", "$5", "a", "1"}}, record: &closed, want: "may be the renamed boss mine"},
		{name: "boss gone without a close", starter: "boss-a", want: "no record of its close"},
		{name: "boss closed, reopened, then gone", starter: "boss-a", record: &sidebar.Ended{Session: "boss-a", Boss: true, Socket: socket, At: before}, want: "no record of its close"},
		{name: "boss's last start unknown", starter: "boss-a", record: &closed, unmarked: true, want: "no record of when it last started"},
		{name: "a plain session of its name closed", starter: "boss-a", record: &sidebar.Ended{Session: "boss-a", Socket: socket, At: after}, want: "no record of its close"},
		{name: "closed on another server", starter: "boss-a", record: &sidebar.Ended{Session: "boss-a", Boss: true, Socket: "/tmp/other", At: after}, want: "no record of its close"},
		{name: "outside tmux, its boss runs unmarked", starter: "boss-a", outside: true, sessions: []live{{"boss-a", "$5", "", ""}}, want: "which runs"},
		{name: "started outside tmux", starter: "boss-a", outside: true, record: &closed, want: "by a coordinator outside tmux"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("XDG_STATE_HOME", state)
			if tt.record != nil {
				dir := filepath.Join(state, "dev", "archive", "boss-a")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				data, _ := json.Marshal(tt.record)
				if err := os.WriteFile(filepath.Join(dir, "session.json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if !tt.unmarked {
				markStart(t, socket, tt.starter)
			}
			c := tmux.NewFake(func([]string) (string, error) {
				rows := tmux.FormatRow("w", "$1", "a", "", socket)
				for _, s := range tt.sessions {
					rows += tmux.FormatRow(s.name, s.id, s.project, s.herd, socket)
				}
				return rows, nil
			})
			err := starterClosed(c, Agent{Session: "w", starter: tt.starter, Outside: tt.outside})
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// An archive record that can't be read is named in the refusal: it may be the close looked for.
func TestStarterClosedUnread(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	record := filepath.Join(state, "dev", "archive", "boss-a", "session.json")
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	markStart(t, "/tmp/tmux-1/default", "boss-a")
	c := tmux.NewFake(func([]string) (string, error) { return tmux.FormatRow("w", "$1", "a", "", "/tmp/tmux-1/default"), nil })
	if err := starterClosed(c, Agent{Session: "w", starter: "boss-a"}); err == nil || !strings.Contains(err.Error(), record) {
		t.Errorf("err = %v, want it to name %s", err, record)
	}
}

// The kill's error says whether the session is gone, told by has-session's exit status whatever tmux's words.
func TestKillWorker(t *testing.T) {
	exit1 := exec.Command("false").Run()
	for _, tt := range []struct {
		name   string
		has    error // has-session's after the kill
		killed bool
		want   string
		cause  string
	}{
		{"gone, in other words", &tmux.Error{Stderr: "server went away", Err: exit1}, true, "killed w, but its worktree remains: ", "update failed"},
		{"still there", nil, false, "killing w: ", "update failed"},
		{"tmux didn't run", errors.New("no tmux"), false, "killing w: ", "update failed"},
		{"tmux hung", &tmux.Error{Err: errors.Join(context.DeadlineExceeded, exit1)}, false, "killing w: ", "deadline"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			killed := false
			c := tmux.NewFake(func(args []string) (string, error) {
				switch {
				case args[0] == "list-sessions":
					// Two sessions, then none to select: the update after the kill
					if killed {
						return "", errors.New("update failed")
					}
					return tmuxRows(args, "w", "boss"), nil
				case args[0] == "kill-session":
					killed = true
				case args[0] == "has-session" && args[2] == "=w:" && killed:
					return "", tt.has
				case args[0] == "has-session":
					return "", exit1
				}
				return "", nil
			})
			_, got, err := killWorker(c, "w", "boss", sidebar.Ended{})
			if got != tt.killed || err == nil || !strings.HasPrefix(err.Error(), tt.want) || !strings.Contains(err.Error(), tt.cause) {
				t.Errorf("killWorker = %v, %v; want %v, %q with %q", got, err, tt.killed, tt.want, tt.cause)
			}
		})
	}
}

// A guarded kill that tmux doesn't confirm in its own words is no kill, whatever exit status the look after it has:
// the worker's worktree must stay.
func TestKillWorkerGuarded(t *testing.T) {
	exit1 := exec.Command("false").Run()
	for _, tt := range []struct {
		name   string
		has    error // has-session's, for the guard's session id and for the name
		killed bool
	}{
		{"gone", &tmux.Error{Stderr: "can't find session", Err: exit1}, true},
		{"refused", nil, false},
		{"another failure", &tmux.Error{Stderr: "server went away", Err: exit1}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var asked []string
			c := tmux.NewFake(func(args []string) (string, error) {
				switch args[0] {
				case "list-sessions":
					return tmuxRows(args, "w", "boss"), nil
				case "list-clients", "switch-client", "detach-client", "kill-session":
					t.Errorf("a guarded kill ran %v", args)
				case "has-session":
					asked = append(asked, args[2])
					return "", tt.has
				}
				return "", nil
			})
			_, got, err := killWorker(c, "w", "boss", sidebar.Ended{Guard: &sidebar.Guard{Pane: "%2", If: "1", Session: "$7"}})
			if got != tt.killed || (err == nil) != tt.killed || !slices.Contains(asked, "$7") {
				t.Errorf("killWorker = %v, %v after asking for %v; want %v", got, err, asked, tt.killed)
			}
		})
	}
}

// Guard.Last refusing without running the kill leaves the worker unkilled without calling Gone, even if the session
// disappears concurrently.
func TestKillWorkerGuardLastRefused(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	refused := errors.New("last refused")
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "list-sessions":
			return tmuxRows(args, "w", "boss"), nil
		case "has-session":
			t.Errorf("has-session called after Guard.Last refused: %v", args)
			return "", &tmux.Error{Stderr: "can't find session", Err: exec.Command("false").Run()}
		case "list-clients", "switch-client", "detach-client", "kill-session":
			t.Errorf("a guarded kill ran %v", args)
		}
		return "", nil
	})
	dir, killed, err := killWorker(c, "w", "boss", sidebar.Ended{Guard: &sidebar.Guard{
		Pane: "%2", If: "1", Session: "$7",
		Last: func(func() error) error { return refused },
	}})
	if dir != "" || killed || !errors.Is(err, refused) {
		t.Errorf("killWorker = %q, %v, %v; want \"\", false, %v", dir, killed, err, refused)
	}
}

// A rest that is no number makes no kill condition: its text would go into a tmux format as it is.
func TestRestGuard(t *testing.T) {
	a := Agent{Session: "w", Pane: "%2"}
	const panes = "0/zsh 1/42/claude/0// "
	rest := Rest{ID: "$2", Created: "1799980000", Since: "1799989000", Prompts: "3", Layout: panes}
	g, err := rest.guard(a)
	if err != nil || g.Pane != "%2" || g.Session != "$2" {
		t.Fatalf("guard %+v, %v", g, err)
	}
	for _, want := range []string{"$2-1799980000}", "#{==:#{session_attached},0}", "#{==:#{@agent_prompts},3}", "#{==:#{@agent_since},1799989000}", "#{==:#{@dev_sent},}", "} }}," + panes + "}"} {
		if !strings.Contains(g.If, want) {
			t.Errorf("condition %q lacks %q", g.If, want)
		}
	}
	// No prompt yet: the count is unset, and is compared as that
	rest.Prompts, rest.Sent = "", "1799999999000000000"
	if g, err := rest.guard(a); err != nil || !strings.Contains(g.If, "#{==:#{@agent_prompts},}") || !strings.Contains(g.If, "#{==:#{@dev_sent},1799999999000000000}") {
		t.Errorf("no prompt yet: %+v, %v", g, err)
	}
	for _, bad := range []Rest{
		{ID: "$2", Created: "1799980000", Since: "1799989000", Prompts: "3,1}", Layout: panes},
		{ID: "$2", Created: "1799980000", Since: "", Prompts: "3", Layout: panes},
		{ID: "$2", Created: "#{pane_id}", Since: "1799989000", Prompts: "3", Layout: panes},
		{ID: "$2", Created: "1799980000", Since: "1799989000", Prompts: "3", Sent: "x", Layout: panes},
		{ID: "w", Created: "1799980000", Since: "1799989000", Prompts: "3", Layout: panes},
		{ID: "2", Created: "1799980000", Since: "1799989000", Prompts: "3", Layout: panes},
		{ID: "$2", Created: "1799980000", Since: "1799989000", Prompts: "3"},
		{ID: "$2", Created: "1799980000", Since: "1799989000", Prompts: "3", Layout: "0/zsh 1/42/a,b}/0// "},
	} {
		if g, err := bad.guard(a); err == nil || g != nil || !strings.Contains(err.Error(), "not closed") {
			t.Errorf("%+v: guard %+v, %v", bad, g, err)
		}
	}
}

// After the kill of a close nobody asked for, a worktree goes only as the close last saw it.
func TestUntouched(t *testing.T) {
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@t", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@t"} {
		t.Setenv(k, v)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name   string
		change func(wt string)
		want   string
	}{
		{"as it was", func(string) {}, ""},
		{"tracked change", func(wt string) { write(filepath.Join(wt, "file"), "edited") }, "uncommitted changes"},
		{"commit", func(wt string) { git(wt, "commit", "-qm", "late", "--allow-empty") }, "a commit"},
		{"new file", func(wt string) { write(filepath.Join(wt, "late.txt"), "late") }, "untracked files"},
		{"another branch", func(wt string) { git(wt, "checkout", "-q", "-b", "late") }, "left its branch"},
		{"no branch", func(wt string) { git(wt, "checkout", "-q", "--detach") }, "left its branch"},
		{"ignored result", func(wt string) {
			write(filepath.Join(wt, ".git", "info", "exclude"), "RESULT.md\n")
			write(filepath.Join(wt, "RESULT.md"), "late")
		}, "RESULT.md that git ignores"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			wt := t.TempDir()
			git(wt, "init", "-q", "-b", "main")
			write(filepath.Join(wt, "file"), "first")
			git(wt, "add", "file")
			git(wt, "commit", "-qm", "base")
			write(filepath.Join(wt, "notes.txt"), "kept in the results")
			head := git(wt, "rev-parse", "HEAD")
			tt.change(wt)
			err := untouched(wt, "main", head, "w", []string{"notes.txt"})
			if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("untouched = %v, want %q", err, tt.want)
			}
		})
	}
}

// tmuxRows answers a Query with one row per session name, its other fields empty.
func tmuxRows(args []string, names ...string) string {
	fields := strings.Split(strings.TrimSuffix(args[slices.Index(args, "-F")+1], tmux.Sep), tmux.Sep)
	var rows string
	for _, n := range names {
		values := make([]string, len(fields))
		values[slices.Index(fields, "#{session_name}")] = n
		rows += tmux.FormatRow(values...)
	}
	return rows
}

// A boss closes only with its input box on its screen and empty, whatever agent it runs.
func TestBoxEmpty(t *testing.T) {
	shot := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "screen", "testdata", name+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		// The goldens write ESC as \x1b
		return strings.ReplaceAll(string(data), `\x1b`, "\x1b")
	}
	rule := strings.Repeat("─", 40)
	claude := func(text string) string { return rule + "\n❯ " + text + "\n" + rule + "\n" }
	const draft, unread = "maybe the user's draft: leave it to them", "shows no empty input box"
	for _, tt := range []struct{ name, label, capture, want string }{
		{"claude empty", "Claude", claude(""), ""},
		{"claude suggestion", "Claude", claude("\x1b[2mtry this\x1b[0m"), ""},
		{"claude draft", "Claude", claude("half a sentence"), draft},
		{"claude menu", "Claude", "Select model\n  1. Opus\n  2. Haiku\n", unread},
		{"codex empty", "Codex", shot("codex-idle"), ""},
		{"codex draft", "Codex", shot("codex-draft"), unread},
		{"codex limit", "Codex", strings.Replace(shot("codex-limit"), "› Ask Codex to do anything", "› \x1b[2mAsk Codex to do anything\x1b[0m", 1), ""},
		{"codex no box", "Codex", "Select model\n", unread},
		{"agy empty", "Agy", shot("agy-idle"), ""},
		{"agy draft", "Agy", shot("agy-draft"), draft},
		{"agy no box", "Agy", shot("agy-trust"), unread},
	} {
		c := tmux.NewFake(func([]string) (string, error) { return tt.capture, nil })
		err := boxEmpty(c, Agent{Session: "boss-a", Pane: "%1", Label: tt.label})
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
		// A worker's close refuses only text it reads
		refused := strings.HasSuffix(tt.name, " draft")
		if err := noDraft(c, Agent{Session: "w", Pane: "%1", Label: tt.label}); (err != nil) != refused {
			t.Errorf("%s: noDraft = %v, want an error %v", tt.name, err, refused)
		}
	}
}
