package closelist

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const socket = "/tmp/close-list-test"
const rule = "────────────────────────────────────────\n"
const blank = rule + "❯ \n" + rule

var now = time.Unix(1800000000, 0)

type fields map[string]string

func sessionFields(name, id, starter string) fields {
	return fields{"socket_path": socket, "session_name": name, "session_id": "$" + id, "session_created": "1799980000", "session_attached": "0", "window_index": "1", "pane_id": "%" + id, "pane_current_command": "claude", "@agent_cmd": "claude", "@agent_state": "idle", "@agent_since": "1799989000", "@agent_prompts": "3", "@agent_prompt_at": "1799985000", "@agent_session": "c1", "@dev_started_by": starter, "@agent_background": "0", "pane_dead": "0", "capture": blank, "pane_pid": "4" + id, "layout": "0/zsh 1/4" + id + "/claude/0// "}
}

// Only read operations exist on this server. A kill, a state repair or a
// paste fails the test, even when the caller ignores its error.
func server(t *testing.T, rows ...fields) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		format := args[len(args)-1]
		if format == "#{pid}" {
			return strconv.Itoa(os.Getpid()), nil
		}
		if format == "#{socket_path}" {
			return socket + "\n", nil
		}
		target := ""
		if i := slices.Index(args, "-t"); i >= 0 {
			target = args[i+1]
		}
		switch args[0] {
		case "list-panes", "list-sessions", "display-message", "capture-pane":
		default:
			t.Errorf("unexpected tmux operation %v", args)
			return "", fmt.Errorf("read only")
		}
		var out string
		for _, row := range rows {
			if target != "" && target != row["pane_id"] {
				continue
			}
			if args[0] == "display-message" && strings.Contains(format, "@agent_background") && row["prompt later"] != "" {
				row["@agent_prompts"], row["prompt later"] = row["prompt later"], ""
				if row["seen"] == "" { // the first read still shows the old count
					row["seen"], row["prompt later"], row["@agent_prompts"] = "1", "4", "3"
				}
			}
			if args[0] == "capture-pane" {
				if row["capture"] == "fail" {
					return "", fmt.Errorf("no capture")
				}
				return row["capture"], nil
			}
			if strings.HasPrefix(format, "#{session_last_attached}/") {
				return row["layout"] + "\n", nil
			}
			if key, ok := strings.CutPrefix(format, "#{"); ok && !strings.Contains(format, tmux.Sep) && target != "" {
				return row[strings.TrimSuffix(key, "}")] + "\n", nil
			}
			var vals []string
			for _, key := range strings.Split(strings.TrimSuffix(format, tmux.Sep), tmux.Sep) {
				vals = append(vals, row[strings.TrimSuffix(strings.TrimPrefix(key, "#{"), "}")])
			}
			out += tmux.FormatRow(vals...)
		}
		return out, nil
	})
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0700); err != nil {
		t.Fatal(err)
	}
}

func isolate(t *testing.T) string {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, "dev")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false", "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func checkout(t *testing.T) string {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	write(t, filepath.Join(dir, "file"), "first")
	git(t, dir, "add", "file")
	git(t, dir, "commit", "-m", "base")
	git(t, dir, "remote", "add", "origin", "https://github.com/example/project.git")
	// Its own repository: a fetch from the checkout itself would list the remote refs it just made
	origin := filepath.Join(t.TempDir(), "origin.git")
	git(t, dir, "clone", "-q", "--bare", dir, origin)
	git(t, dir, "config", "url."+origin+".insteadOf", "https://github.com/example/project.git")
	wt := filepath.Join(dir, ".claude/worktrees/test")
	git(t, dir, "worktree", "add", "-b", "test", wt)
	write(t, filepath.Join(dir, "gh"), `#!/bin/sh
case "$1 $2" in
 "pr list") echo "$*" >> "${GH_LOG:-/dev/null}"; echo "${BRANCH_PRS:-[]}" ;;
 "pr view") echo '{"state":"OPEN"}' ;;
 api*) echo "${HEAD_PRS:-[]}" ;;
 *) exit 2 ;;
esac
[ -z "$GH_ERR" ] || { [ "$1" != api ] || { echo "$GH_ERR" >&2; exit 1; }; }
exit "${GH_EXIT:-0}"
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return git(t, wt, "rev-parse", "--show-toplevel")
}

func link(t *testing.T, c *tmux.Client, pane, name string, done bool, link string) {
	t.Helper()
	addItem(t, c, pane, name, done, link, now.Add(-time.Minute))
}

func addItem(t *testing.T, c *tmux.Client, pane, name string, done bool, link string, at time.Time) {
	t.Helper()
	store, err := todo.ForPane(c, pane)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.Add(todo.Item{Text: "test " + name, On: name, Session: &todo.Session{ID: name, Name: name}, Link: link}, at)
	if err != nil {
		t.Fatal(err)
	}
	if done {
		if err := store.Done([]int{id}, at); err != nil {
			t.Fatal(err)
		}
	}
}

// seen is the round before now, in which session $2 was seen in the rest sessionFields gives it.
func seen(session string) history {
	return history{At: now.Add(-Interval), Sessions: map[string]observation{session: {Identity: socket + "/$2/1799980000", Prompts: "3", Result: Result{Session: session, IdleSince: time.Unix(1799989000, 0)}}}}
}

func check(t *testing.T, c *tmux.Client, session, verdict, why string) observation {
	t.Helper()
	prev := seen(session)
	rows, err := inspect(c, now, prev, func(Result) {})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Session == session {
			if r.Verdict != verdict || !strings.Contains(r.Reason, why) {
				t.Errorf("got %+v, want %s / %s", r, verdict, why)
			}
			// A close runs it right before the kill: whatever keeps a session off the list stops its close too
			if _, err := recheck(c, now, prev, r); (err == nil) != (verdict == would) {
				t.Errorf("recheck of a %s session: %v", verdict, err)
			}
			return r
		}
	}
	t.Fatalf("no %s in %v", session, rows)
	return observation{}
}

func TestWorkerSafety(t *testing.T) {
	wt := checkout(t)
	for _, tt := range []struct{ name, key, value, verdict, why string }{
		{"finished", "", "", would, "finished"},
		{"working", "@agent_state", "working", refused, "working"},
		{"question", "@agent_state", "waiting", refused, "open prompt"},
		{"hookless", "@agent_state", "", refused, "hook state"},
		{"hand", "@dev_started_by", "", report, "by hand"},
		{"exited", "pane_dead", "1", report, "exited"},
		{"outside", "@dev_started_outside", "1", refused, "outside"},
		{"owner missing", "@dev_started_by", "boss-missing", refused, "supervising"},
		{"no tree", "pane_current_path", t.TempDir(), report, "no worktree"},
		{"attached", "session_attached", "1", refused, "attached"},
		{"monitor", "@agent_background", "1", refused, "background"},
		{"unknown", "@agent_background", "", refused, "count unknown"},
		{"asked", "@dev_boss_note", "asks: continue?", refused, "unanswered question"},
		{"failed turn", "@dev_boss_note", "failed: API error", refused, "last turn failed"},
		{"quiet note", "", "", would, "finished"},
		{"no item, attached", "session_attached", "1", refused, "attached"},
		{"typed", "capture", rule + "❯ draft\n" + rule, refused, "typed text"},
		{"menu", "capture", "?", refused, "menu"},
		{"wait", "@dev_wait_until", "1800009999", refused, "planned wait"},
		{"limit", "@dev_limit_stopped", "3", refused, "usage limit"},
		{"resume", "@dev_resume_at", "1800009999", refused, "resume scheduled"},
		{"prompt since", "@agent_prompts", "4", later, "second check"},
		{"short", "@agent_since", "1799998201", later, "less than"},
		{"no item", "", "", report, "no linked item"},
		{"open item", "", "", refused, "item #2"},
		{"named item", "", "", refused, "still open"},
		{"prompted", "prompt later", "4", refused, "changed during check"},
		{"linked PR failure", "", "", failed, "linked PR"},
		{"no capture", "capture", "fail", failed, "input box"},
		{"boss off", "", "", refused, "no live supervising boss"},
		{"starter no boss", "", "", refused, "no live supervising boss"},
		{"queued", "", "", refused, "undelivered note"},
		{"held", "", "", refused, "undelivered note"},
		{"asked off", "", "", refused, "unanswered question"},
		{"future idle", "@agent_since", "1800000001", failed, "idle time"},
		{"no idle time", "@agent_since", "0", failed, "idle time"},
		{"codex", "pane_current_command", "codex", would, "finished"},
		{"codex shell", "pane_current_command", "codex", refused, "background task"},
		{"two hours", "@agent_since", "1799992800", refused, "item #2"},
		{"new session", "session_created", "1800000000", report, "no linked item"},
		{"supervisor exited", "", "", refused, "supervising boss exited"},
		{"linked PR", "", "", refused, "open PR"},
		{"other worker", "", "", refused, "has workers"},
		{"shared", "", "", refused, "shared worktree"},
		{"unanswered", "", "", refused, "unanswered question"},
		{"in flight", "", "", refused, "undelivered note"},
		{"pending", "", "", refused, "undelivered note"},
		{"corrupt inbox", "", "", failed, "supervising inbox"},
		{"branch PR", "", "", refused, "open PR"},
		{"HEAD PR", "", "", refused, "open PR"},
		{"gh failure", "", "", failed, "open PRs"},
		{"damaged history", "", "", failed, "linked items"},
		{"damaged list", "", "", failed, "linked items"},
		{"new work", "@agent_prompt_at", "1800000000", report, "prompted after"},
		{"prompt time unknown", "@agent_prompt_at", "", refused, "prompt time unknown"},
		{"prompt time damaged", "@agent_prompt_at", "x", failed, "prompt time"},
		{"no conversation", "@agent_session", "", refused, "conversation id unknown"},
		{"self", "@dev_started_by", "$2", refused, "by itself"},
		{"no agent", "pane_current_command", "zsh", report, NoAgent},
		{"bad created", "session_created", "x", failed, "creation time"},
		{"foreign PR", "", "", failed, "verify linked PR"},
		{"prompt in the tick's second", "@agent_prompt_at", "1799999940", report, "prompted after"},
		{"prompt before the tick", "@agent_prompt_at", "1799999939", would, "finished"},
		{"sent, not taken", control.OptSent, "1799998201000000000", refused, "not taken yet"},
		{"sent half an hour ago, no turn", control.OptSent, "1799998200000000000", later, "second check"},
		{"sent, taken", control.OptSent, "1799988999000000000", later, "second check"},
		{"damaged send", control.OptSent, "x", failed, "send time"},
		{"dev's layout", "layout", "0/zsh 1/50/dev/1// 1/42/claude/0// 1/51/lazygit/0/lazygit/ 1/52/zsh/0/shell/ 2/53/nvim/0/nvim/ ", would, "finished"},
		{"dev's layout, opened before", "layout", "1799981000/zsh 1/42/claude/0// 2/53/nvim/0/nvim/ ", refused, "opened before"},
		{"a job in a shell", "layout", "0/zsh 1/42/claude/0// 1/52/node/0/shell/ ", refused, "a job"},
		{"another window", "layout", "0/zsh 1/42/claude/0// 2/53/zsh/0// ", refused, "isn't dev's own"},
		{"another pane", "layout", "0/zsh 1/42/claude/0// 1/53/less file/0/shell/ ", refused, "isn't dev's own"},
		{"a worker's previews", "layout", "0/zsh 1/42/claude/0// 1/53/dev/0//previews ", refused, "isn't dev's own"},
		{"no panes", "layout", "", failed, "its panes"},
		{"item added during the GitHub calls", "", "", refused, "items changed"},
		{"note during the GitHub calls", "", "", refused, "undelivered note"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := isolate(t)
			ghLog := filepath.Join(dir, "gh.log")
			write(t, filepath.Join(dir, "x"), "")
			t.Setenv("GH_LOG", ghLog)
			boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
			boss["@dev_herd"] = "1"
			w["pane_current_path"], w["@dev_wait_reason"], w["@dev_resume_prompts"], w["@dev_resume_session"] = wt, "later", "3", "c1"
			w[tt.key] = tt.value
			rows := []fields{boss, w}
			if tt.name == "other worker" {
				rows = append(rows, sessionFields("child", "3", "$2"))
			}
			if tt.name == "shared" {
				boss["pane_current_path"] = wt
			}
			if tt.name == "supervisor exited" {
				boss["pane_dead"] = "1"
			}
			switch tt.name {
			case "boss off":
				boss["@dev_boss_inbox"] = "off"
			case "starter no boss":
				boss["@dev_herd"] = ""
			case "codex", "codex shell":
				w["@agent_cmd"], w["@agent_background"] = "codex", ""
				w["capture"] = "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n"
				if tt.name == "codex shell" {
					w["capture"] = "  1 background terminal running · /ps to view\n" + w["capture"]
				}
			}
			c := server(t, rows...)
			if tt.name == "starter no boss" {
				check(t, c, "w", tt.verdict, tt.why)
				return
			}
			if !strings.HasPrefix(tt.name, "no item") {
				link(t, c, "%1", "w", true, "")
			}
			b, err := inbox.Open(socket, "$1-1799980000")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "inbox", b.Base())
			switch tt.name {
			case "open item", "two hours":
				link(t, c, "%1", "w", false, "")
			case "linked PR":
				link(t, c, "%1", "w", true, "https://github.com/example/project/pull/1")
			case "linked PR failure":
				link(t, c, "%1", "w", true, "https://github.com/example/project/pull/1")
				t.Setenv("GH_EXIT", "1")
			case "foreign PR":
				link(t, c, "%1", "w", true, "https://git.example.invalid/example/project/pull/1")
			case "damaged history":
				write(t, filepath.Join(dir, "todo", "done", config.ServerKey(socket)+"-boss-test.json"), "{")
			case "damaged list":
				write(t, filepath.Join(dir, "todo", config.ServerKey(socket)+"-boss-test.json"), "{")
			case "named item":
				store, err := todo.ForPane(c, "%1")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Add(todo.Item{Text: "more work", On: "w"}, now); err != nil {
					t.Fatal(err)
				}
			case "queued":
				write(t, path, `{"notes":[{"worker":"w","kind":"finished"}]}`)
			case "held":
				write(t, path, `{"held":{"notes":[{"worker":"w","kind":"finished"}]}}`)
			case "asked off":
				write(t, path, `{"workers":{"w":{"asked_off":true}}}`)
			case "unanswered":
				write(t, path, `{"workers":{"w":{"question":"continue?"}}}`)
			case "in flight":
				write(t, path, `{"in_flight":{"notes":[{"worker":"w"}]}}`)
			case "pending":
				if err := inbox.AddPendingNote(socket, "boss-test", inbox.Note{Worker: "w", Kind: inbox.Finished}); err != nil {
					t.Fatal(err)
				}
			case "quiet note":
				if err := inbox.AddPendingNote(socket, "boss-test", inbox.Note{Worker: "w", Kind: inbox.Context}); err != nil {
					t.Fatal(err)
				}
			case "corrupt inbox":
				write(t, path, "{")
			case "branch PR":
				t.Setenv("BRANCH_PRS", `[{"number":4}]`)
			case "HEAD PR":
				t.Setenv("HEAD_PRS", `[{"number":2,"state":"open","base":{"repo":{"full_name":"example/project"}}}]`)
			case "gh failure":
				t.Setenv("GH_EXIT", "1")
			case "item added during the GitHub calls", "note during the GitHub calls":
				// The check's look at the server's folder comes with them, after the first look at the lists
				reads, arrived := c, false
				c = tmux.NewFake(func(args []string) (string, error) {
					if args[len(args)-1] == "#{pid}" && !arrived {
						arrived = true
						if strings.HasPrefix(tt.name, "item") {
							link(t, reads, "%1", "w", false, "")
						} else if err := inbox.AddPendingNote(socket, "boss-test", inbox.Note{Worker: "w", Kind: inbox.Finished}); err != nil {
							t.Error(err)
						}
					}
					return reads.Run(args...)
				})
			}
			r := check(t, c, "w", tt.verdict, tt.why)
			if _, err := os.Stat(ghLog); tt.name == "two hours" && err == nil {
				t.Error("GitHub asked about a worker its open item holds anyway")
			}
			switch tt.name {
			case "branch PR", "HEAD PR", "linked PR", "wait", "limit", "resume", "two hours", "unknown", "asked", "failed turn", "unanswered", "in flight", "pending", "attached", "no item, attached", "other worker":
				if r.notice(now) != "" {
					t.Error("normal wait or PR would notify boss")
				}
			case "open item":
				if _, err := os.Stat(ghLog); err != nil {
					t.Error("a forgotten item's open PR wasn't looked up")
				}
				if !strings.Contains(r.notice(now), "tick it or prompt") {
					t.Error("forgotten item not reported")
				}
			}
		})
	}
	t.Run("git", func(t *testing.T) {
		isolate(t)
		boss, w := sessionFields("boss-test", "1", ""), sessionFields("w", "2", "boss-test")
		boss["@dev_herd"], w["pane_current_path"] = "1", wt
		c := server(t, boss, w)
		link(t, c, "%1", "w", true, "")
		write(t, filepath.Join(wt, "new.go"), "uncommitted")
		check(t, c, "w", refused, "uncommitted files")
		git(t, wt, "add", "new.go")
		write(t, filepath.Join(wt, "file"), "second")
		check(t, c, "w", refused, "uncommitted")
		git(t, wt, "commit", "-am", "local")
		check(t, c, "w", refused, "commits outside")
		t.Setenv("GH_ERR", "gh: No commit found for SHA: 1 (HTTP 422)")
		check(t, c, "w", refused, "commits outside")
		t.Setenv("GH_ERR", "gh: API rate limit exceeded (HTTP 403)")
		check(t, c, "w", failed, "PRs for HEAD")
		t.Setenv("GH_ERR", "")
		sha := git(t, wt, "rev-parse", "HEAD")
		for _, state := range []string{"closed", "merged"} {
			t.Setenv("HEAD_PRS", fmt.Sprintf(`[{"number":1,"state":%q,"head":{"sha":%q},"base":{"ref":"other","repo":{"full_name":"example/project"}}}]`, state, sha))
			check(t, c, "w", refused, "commits outside")
		}
		write(t, filepath.Join(wt, "RESULT.md"), "result")
		write(t, filepath.Join(wt, ".git-exclude"), "RESULT.md\n")
		git(t, wt, "config", "core.excludesFile", filepath.Join(wt, ".git-exclude"))
		check(t, c, "w", refused, "unsaved ignored RESULT.md")
		git(t, wt, "config", "--unset", "core.excludesFile")
		for _, name := range []string{"RESULT.md", ".git-exclude"} {
			if err := os.Remove(filepath.Join(wt, name)); err != nil {
				t.Fatal(err)
			}
		}
		git(t, wt, "checkout", "-q", "--detach")
		check(t, c, "w", refused, "detached HEAD")
		git(t, wt, "checkout", "-q", "test")
		t.Setenv("HEAD_PRS", fmt.Sprintf(`[{"number":1,"state":"closed","merged_at":"x","head":{"sha":%q},"base":{"ref":"main","repo":{"full_name":"example/project"}}}]`, sha))
		check(t, c, "w", would, "finished")
		if err := os.Symlink("elsewhere", filepath.Join(wt, "RESULT.md")); err != nil {
			t.Fatal(err)
		}
		check(t, c, "w", refused, "uncommitted files")
		if err := os.Remove(filepath.Join(wt, "RESULT.md")); err != nil {
			t.Fatal(err)
		}
		modules := git(t, wt, "rev-parse", "--path-format=absolute", "--git-path", "modules")
		write(t, filepath.Join(modules, "sub", "HEAD"), "x")
		check(t, c, "w", refused, "submodules")
		if err := os.RemoveAll(modules); err != nil {
			t.Fatal(err)
		}
		git(t, wt, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing"))
		check(t, c, "w", failed, "origin")
		git(t, wt, "remote", "remove", "origin")
		check(t, c, "w", refused, "no origin")
		if git(t, wt, "rev-parse", "HEAD") != sha {
			t.Fatal("worker HEAD changed")
		}
	})
}

func TestBossSafety(t *testing.T) {
	for _, tt := range []struct{ name, key, value, verdict, why string }{
		{"free", "", "", would, "finished"},
		{"unknown", "@agent_background", "", refused, "unknown"},
		{"shells", "@agent_background", "2", refused, "background"},
		{"opt out", "@dev_boss_inbox", "off", refused, "supervision"},
		{"missing manager", "@dev_started_by", "gone", refused, "manager"},
		{"attached", "session_attached", "1", refused, "attached"},
		{"worker", "", "", refused, "has workers"},
		{"item", "", "", refused, "item #1"},
		{"linked PR", "", "", refused, "open PR"},
		{"ask", "", "", refused, "open ask"},
		{"thread", "", "", refused, "open thread"},
		{"inbox", "", "", refused, "undelivered note"},
		{"corrupt inbox", "", "", failed, "cannot read inbox"},
		{"corrupt list", "", "", failed, "own list"},
		{"corrupt threads", "", "", failed, "open threads"},
		{"damaged history", "", "", failed, "linked items"},
		{"codex", "pane_current_command", "codex", would, "finished"},
		{"codex shell", "pane_current_command", "codex", refused, "background task"},
		{"its previews, opened before", "layout", "1799981000/zsh 1/42/claude/0//coordinator 1/53/dev/0//previews 1/54/dev/1// ", would, "finished"},
		{"another window", "layout", "0/zsh 1/42/claude/0//coordinator 2/53/zsh/0// ", refused, "isn't dev's own"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := isolate(t)
			m, b := sessionFields("manager", "1", ""), sessionFields("boss-test", "2", "manager")
			m["@dev_herd"], b["@dev_herd"] = "1", "1"
			b[tt.key] = tt.value
			rows := []fields{m, b}
			if tt.name == "worker" {
				rows = append(rows, sessionFields("child", "3", "boss-test"))
			}
			if tt.key == "pane_current_command" {
				b["@agent_cmd"], b["@agent_background"] = "codex", ""
				b["capture"] = "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n"
				if tt.name == "codex shell" {
					b["capture"] = "  1 background terminal running · /ps to view\n" + b["capture"]
				}
			}
			c := server(t, rows...)
			switch tt.name {
			case "damaged history":
				write(t, filepath.Join(dir, "todo", "done", config.ServerKey(socket)+"-manager.json"), "{")
			case "item":
				link(t, c, "%1", "boss-test", false, "")
			case "linked PR":
				// For its gh, which says the PR is open
				checkout(t)
				link(t, c, "%1", "boss-test", true, "https://github.com/example/project/pull/1")
			case "ask":
				store, err := todo.ForPane(c, "%2")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Add(todo.Item{Text: "Which?", Options: []string{"A", "B"}}, now); err != nil {
					t.Fatal(err)
				}
			case "thread":
				msgs, err := inbox.OpenMessages(socket)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := msgs.Post("boss-test", "manager", "please reply", false, now); err != nil {
					t.Fatal(err)
				}
			case "corrupt inbox":
				b, err := inbox.Open(socket, "$2-1799980000")
				if err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(dir, "inbox", b.Base()), "{")
			case "corrupt list":
				write(t, filepath.Join(dir, "todo", config.ServerKey(socket)+"-boss-test.json"), "{")
			case "corrupt threads":
				write(t, openbot.MessagePath(dir, config.ServerKey(socket)), "{")
			case "inbox":
				if err := inbox.AddPendingNote(socket, "boss-test", inbox.Note{Kind: inbox.Message}); err != nil {
					t.Fatal(err)
				}
			}
			r := check(t, c, "boss-test", tt.verdict, tt.why)
			if tt.name == "thread" && (r.Detail == "" || r.With != "manager" || !r.Awaits) {
				t.Errorf("thread %+v", r.Result)
			}
		})
	}
}

// Each gives a session before it checks the next: what it gave stays when a later one hangs.
func TestEachGivesRowsAsRead(t *testing.T) {
	isolate(t)
	m, b := sessionFields("manager", "1", ""), sessionFields("boss-test", "2", "manager")
	m["@dev_herd"], b["@dev_herd"] = "1", "1"
	var got []string
	err := Each(server(t, m, b), now, func(r Result) {
		got = append(got, r.Session+": "+r.Reason)
		b["pane_dead"] = "1"
	})
	if want := []string{"manager: manager has its own rules", "boss-test: agent exited"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v", got, err)
	}
}
