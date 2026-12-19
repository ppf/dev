package stateclean

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Files are written now; later is a time at which they are due.
var later = time.Now().Add(2 * Keep)

// fixture is an empty home with dev's state directory, which it returns.
func fixture(t *testing.T) (home, state string) {
	t.Helper()
	home = t.TempDir()
	for k, v := range map[string]string{"HOME": home, "XDG_STATE_HOME": filepath.Join(home, "state"), "XDG_CONFIG_HOME": filepath.Join(home, "config"), "CLAUDE_CONFIG_DIR": "", "CODEX_HOME": ""} {
		t.Setenv(k, v)
	}
	return home, filepath.Join(home, "state", "dev")
}

func write(t *testing.T, text string, path ...string) string {
	t.Helper()
	p := filepath.Join(path...)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func touch(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func names(topics []Topic) string {
	var out []string
	for _, t := range topics {
		out = append(out, t.Name)
	}
	return strings.Join(out, " ")
}

func prune(t *testing.T, now time.Time, want string) {
	t.Helper()
	removed, err := moved(now)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(removed); got != want {
		t.Errorf("removed %q, want %q", got, want)
	}
}

// moved are the topics a first pass at now moves to Trash.
func moved(now time.Time) ([]Topic, error) {
	pass, err := Prune(now)
	return pass.Moved, err
}

// moveDue moves due to Trash as a pass would, its folders checked against their inodes now; errChanged counts as none.
func moveDue(t *testing.T, state string, due []Topic) (n int, err error) {
	t.Helper()
	b, err := openBin(state, false)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	_, _, dirIno, _ := byAge(state, later)
	var errs []error
	for _, d := range due {
		dir, _, _ := strings.Cut(d.Name, "/")
		if _, err := b.move(d, dirIno[dir], later); err == nil {
			n++
		} else if !errors.Is(err, errChanged) {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestPruneAge(t *testing.T) {
	_, state := fixture(t)
	old := write(t, "12345", state, "results", "dev-a", "sub", "RESULT.md")
	changed := time.Now().Add(time.Hour).Truncate(time.Second) // after the folders' own times
	touch(t, old, changed)
	if due, err := Due(changed.Add(Keep)); err != nil || len(due) != 0 {
		t.Errorf("at 30 days: %v %v", due, err)
	}
	due, err := Due(changed.Add(Keep + time.Second))
	if err != nil || len(due) != 1 || due[0].Size != 5 || !due[0].Changed.Equal(changed) {
		t.Errorf("past 30 days: %v %v", due, err)
	}
	if !exists(old) {
		t.Error("Due removed a file")
	}
	// Moved in today with an old modification time: new here
	moved := write(t, "x", state, "design", "moved.md")
	touch(t, moved, time.Now().Add(-2*Keep))
	if due, err := Due(time.Now()); err != nil || len(due) != 0 {
		t.Errorf("moved in today: %v %v", due, err)
	}
	prune(t, changed.Add(Keep+time.Second), "design/moved.md results/dev-a")
	if exists(filepath.Join(state, "results", "dev-a")) || exists(moved) {
		t.Error("a removed topic is still there")
	}
}

func TestPruneKeepsNamed(t *testing.T) {
	for source, path := range map[string]string{
		"list":                  "state/dev/todo/boss-dev.json",
		"closed items":          "state/dev/todo/done/boss-dev.json",
		"manager note":          "state/dev/manager-notes/n.md",
		"whole note":            "state/dev/inbox/notes/w.txt",
		"inbox":                 "state/dev/inbox/boss.json",
		"contract":              "state/dev/contracts/c.md",
		"loose contract":        "state/dev/limits-contract.md",
		"clear status":          "state/dev/handoff/boss-dev/status.json",
		"memory":                "config/dev/memory/dev/m.md",
		"Claude project memory": ".claude/projects/-p/memory/MEMORY.md",
		"last session":          "config/dev/manager/bosses/dev.md",
		"Claude skill":          ".claude/skills/s/SKILL.md",
		"Codex skill":           ".codex/skills/s/SKILL.md",
		"shared skill":          ".agents/skills/s/SKILL.md",
	} {
		t.Run(source, func(t *testing.T) {
			home, state := fixture(t)
			write(t, "x", state, "results", "dev-named", "RESULT.md")
			write(t, "x", state, "results", "dev-other", "RESULT.md")
			write(t, "x", state, "design", "2026-12-01-named.md")
			write(t, `see ~/.local/state/dev/results/dev-named/RESULT.md.\n2026-12-01-named.md, dev`, home, path)
			touch(t, filepath.Join(state, "design", "2026-12-01-named.md"), time.Now())
			want := "results/dev-other"
			if source == "clear status" {
				want = "handoff/boss-dev " + want // read though its own folder is due
			}
			prune(t, later, want)

			// Not read: nothing goes
			src := write(t, "x", home, path)
			write(t, "x", state, "results", "dev-other", "RESULT.md")
			if err := os.Chmod(src, 0); err != nil {
				t.Fatal(err)
			}
			if removed, err := moved(later); err == nil || len(removed) > 0 || !exists(filepath.Join(state, "results", "dev-other")) {
				t.Errorf("unread: removed %v, %v", removed, err)
			}
		})
	}
}

// An inbox names each worker's session, which its results folder is named after: only the path keeps that.
func TestPruneSessionNameInInbox(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "results", "dev-a", "r")
	write(t, "x", state, "results", "dev-b", "r")
	write(t, `{"worker":"dev-a","text":"results/dev-b"}`, state, "inbox", "boss.json")
	prune(t, later, "results/dev-a")
}

func TestPruneUnreadFolder(t *testing.T) {
	for _, dir := range []string{"state/dev/todo", "state/dev/inbox", ".claude/projects", ".claude/skills"} {
		t.Run(dir, func(t *testing.T) {
			home, state := fixture(t)
			old := write(t, "x", state, "results", "dev-a", "r")
			unread := filepath.Dir(write(t, "{}", home, dir, "f"))
			if err := os.Chmod(unread, 0); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Chmod(unread, 0o700) }()
			if removed, err := moved(later); err == nil || len(removed) > 0 || !exists(old) {
				t.Errorf("removed %v, %v", removed, err)
			}
		})
	}
}

// A skill is often a symlink; one to nowhere is a source not read.
func TestPruneLinkedSkill(t *testing.T) {
	home, state := fixture(t)
	write(t, "x", state, "design", "a.md")
	write(t, "design/a.md", home, "skills", "s", "SKILL.md")
	link := filepath.Join(home, ".agents", "skills")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, l := range [][2]string{{filepath.Join(home, "skills"), link}, {home, filepath.Join(home, "skills", "loop")}} {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}
	prune(t, later, "")
	if err := os.RemoveAll(filepath.Join(home, "skills")); err != nil {
		t.Fatal(err)
	}
	if removed, err := moved(later); err == nil || len(removed) > 0 {
		t.Errorf("a dead link: removed %v, %v", removed, err)
	}
}

func TestPruneMentions(t *testing.T) {
	for _, text := range []string{"design/a-1.md", "a-1.md.", "in a-1, then", "(**_a-1.md_**)", `x\na-1.md.`, `x\ta-1.`, `\u003ca-1.md.\u003e`} {
		_, state := fixture(t)
		write(t, "x", state, "design", "a-1.md")
		write(t, text, state, "todo", "boss.json")
		if due, err := Due(later); err != nil || len(due) > 0 {
			t.Errorf("%s: due %v, %v", text, due, err)
		}
	}
	for _, text := range []string{"design/a-1.md.bak", "a-12.md", "ba-1.md"} {
		_, state := fixture(t)
		write(t, "x", state, "design", "a-1.md")
		write(t, text, state, "todo", "boss.json")
		prune(t, later, "design/a-1.md")
	}
}

// What a topic that stays names stays too, through a chain; topics that only name each other go.
func TestPruneKeptReports(t *testing.T) {
	_, state := fixture(t)
	touch(t, write(t, "from design/chain-1.md", state, "handoff", "boss-dev", "new.md"), later)
	write(t, "and ../results/chain-2", state, "design", "chain-1.md")
	write(t, "x", state, "results", "chain-2", "r")
	if err := os.Symlink("../../design/chain-3", filepath.Join(state, "results", "chain-2", "link")); err != nil {
		t.Fatal(err)
	}
	write(t, "itself: design/chain-3", state, "design", "chain-3", "r.md")
	write(t, "design/cycle-b.md", state, "design", "cycle-a.md")
	write(t, "design/cycle-a.md results/gone", state, "design", "cycle-b.md")
	write(t, "x", state, "results", "gone", "r")
	prune(t, later, "design/cycle-a.md design/cycle-b.md results/gone")

	gone := write(t, "x", state, "results", "gone", "r")
	if err := os.Chmod(filepath.Join(state, "handoff", "boss-dev", "new.md"), 0); err != nil {
		t.Fatal(err)
	}
	if removed, err := moved(later); err == nil || len(removed) > 0 || !exists(gone) {
		t.Errorf("a kept report not read: removed %v, %v", removed, err)
	}
}

func TestPruneSymlinks(t *testing.T) {
	home, state := fixture(t)
	outside := write(t, "x", home, "outside", "f")
	write(t, "x", state, "design", "old", "f")
	for _, link := range []string{"design/old/out", "design/top"} {
		if err := os.Symlink(filepath.Dir(outside), filepath.Join(state, link)); err != nil {
			t.Fatal(err)
		}
	}
	prune(t, later, "design/old")
	if !exists(outside) || !exists(filepath.Join(state, "design", "top")) {
		t.Error("a symlink's target or a top-level symlink went")
	}

	// The folder itself a symlink
	if err := os.Symlink(filepath.Join(home, "outside"), filepath.Join(state, "results")); err != nil {
		t.Fatal(err)
	}
	if removed, err := moved(later); err == nil || len(removed) > 0 || !exists(outside) {
		t.Errorf("removed %v, %v", removed, err)
	}
	// Made one after the check
	write(t, "x", home, "outside", "t", "f")
	due := Topic{Name: "results/t"}
	if due, _ = stat(state, due.Name); due.Changed.IsZero() {
		t.Fatal("no topic behind the symlink")
	}
	if n, err := moveDue(t, state, []Topic{due}); err == nil || n > 0 || !exists(filepath.Join(home, "outside", "t", "f")) {
		t.Errorf("moved %d, %v", n, err)
	}
}

func TestRemoveChangedMeanwhile(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "a", "f")
	gone := filepath.Dir(write(t, "x", state, "design", "b", "f"))
	due, err := Due(later)
	if err != nil || names(due) != "design/a design/b" {
		t.Fatal(names(due), err)
	}
	write(t, "x", state, "design", "a", "new")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if n, err := moveDue(t, state, due); err != nil || n > 0 || !exists(filepath.Join(state, "design", "a", "new")) {
		t.Errorf("moved %d, %v", n, err)
	}
}

func TestPruneLeavesOthers(t *testing.T) {
	_, state := fixture(t)
	var others []string
	for _, dir := range []string{"archive", "inbox", "openbot", "openbot-archive", "handoffs", "history-copies", "backups", "screenshots"} {
		others = append(others, write(t, "x", state, dir, "old", "f"))
	}
	others = append(others, write(t, "x", state, "loose.md"), write(t, "x", state, "design", "a name.md"))
	write(t, "x", state, "design", "old", "f")
	prune(t, later, "design/old")
	for _, path := range others {
		if !exists(path) {
			t.Errorf("%s went", path)
		}
	}
}
