package stateclean

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func hook(t *testing.T, do func(Topic)) {
	t.Helper()
	beforeRename = do
	t.Cleanup(func() { beforeRename = nil })
}

func pass(t *testing.T, now time.Time) Pass {
	t.Helper()
	p, err := Prune(now)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Review finding 1: results swapped for a relative symlink to todo after the last check moves the checked file, by
// its pinned folder, and never the live list.
func TestMoveSwappedFolder(t *testing.T) {
	_, state := fixture(t)
	old := write(t, "old result", state, "results", "boss-dev.json")
	list := write(t, "live list", state, "todo", "boss-dev.json")
	hook(t, func(Topic) {
		if err := os.Rename(filepath.Join(state, "results"), filepath.Join(state, "results.real")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("todo", filepath.Join(state, "results")); err != nil {
			t.Fatal(err)
		}
	})
	_, _ = Prune(later)
	if !exists(list) {
		t.Fatal("the live list went")
	}
	if exists(filepath.Join(state, "results.real", filepath.Base(old))) || !exists(filepath.Join(state, Trash, "results", "boss-dev.json")) {
		t.Error("the checked file is not in the trash")
	}
}

// Review finding 2: a skill linked into a topic keeps it, though its text doesn't name it; a link to a file in one too.
func TestPruneKeepsLinkedTopic(t *testing.T) {
	home, state := fixture(t)
	write(t, "---\nname: helper\n---\nDo the thing.\n", state, "design", "tool", "SKILL.md")
	write(t, "Other.\n", state, "design", "other", "SKILL.md")
	write(t, "x", state, "design", "plain.md")
	for link, to := range map[string]string{
		filepath.Join(home, ".claude", "skills", "helper"):            filepath.Join(state, "design", "tool"),
		filepath.Join(home, ".agents", "skills", "other", "SKILL.md"): filepath.Join(state, "design", "other", "SKILL.md"),
	} {
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	prune(t, later, "design/plain.md")
}

// Review finding 3: a list item naming a topic written while it moves brings it back in the same pass.
func TestNamedWhileMoving(t *testing.T) {
	_, state := fixture(t)
	report := write(t, "x", state, "design", "old-report.md")
	hook(t, func(Topic) { write(t, "see design/old-report.md", state, "todo", "boss-dev.json") })
	p := pass(t, later)
	if len(p.Moved) > 0 || names(p.Restored) != "design/old-report.md" || !exists(report) {
		t.Errorf("moved %q, restored %q", names(p.Moved), names(p.Restored))
	}
}

// Codex review: a source read in the recheck names a moved topic, then one fails: every moved topic goes back.
func TestRecheckNamedThenUnread(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "a.md")
	write(t, "x", state, "design", "b.md")
	unread := filepath.Join(state, "todo", "b.json")
	t.Cleanup(func() { _ = os.Chmod(unread, 0o600) })
	hook(t, func(t2 Topic) {
		if t2.Name == "design/b.md" {
			write(t, "design/a.md", state, "todo", "a.json")
			write(t, "{}", unread)
			_ = os.Chmod(unread, 0)
		}
	})
	p, err := Prune(later)
	if err == nil || len(p.Moved) > 0 || names(p.Restored) != "design/a.md design/b.md" {
		t.Errorf("moved %q, restored %q, %v", names(p.Moved), names(p.Restored), err)
	}
}

// Codex review: a topic made during the pass that names a moved one brings it back.
func TestRecheckNewTopic(t *testing.T) {
	_, state := fixture(t)
	result := write(t, "x", state, "results", "dev-a", "RESULT.md")
	hook(t, func(Topic) { write(t, "see results/dev-a/RESULT.md", state, "design", "new.md") })
	if p := pass(t, later); len(p.Moved) > 0 || names(p.Restored) != "results/dev-a" || !exists(result) {
		t.Errorf("moved %q, restored %q", names(p.Moved), names(p.Restored))
	}
}

// Codex review: a symlink beside a results topic keeps it; a name like one move gives stays where it is.
func TestPruneSiblingLinkAndMovedName(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "results", "dev-a", "RESULT.md")
	if err := os.Symlink("dev-a", filepath.Join(state, "results", "latest")); err != nil {
		t.Fatal(err)
	}
	write(t, "x", state, "design", "report.moved-20261201-120000")
	write(t, "x", state, "design", "old.md")
	prune(t, later, "design/old.md")
}

// Nothing ever goes for good: a moved topic is still in the trash, whole, a year of passes later, even one named
// after it moved or written into after it.
func TestNeverRemoves(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "results", "dev-a", "RESULT.md")
	held, err := os.OpenRoot(filepath.Join(state, "results", "dev-a"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	if p := pass(t, later); names(p.Moved) != "results/dev-a" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	if err := held.WriteFile("fresh-proof.md", []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(t, "see results/dev-a", state, "todo", "boss-dev.json")
	for i := range 400 {
		pass(t, later.Add(time.Duration(i)*24*time.Hour))
	}
	for _, f := range []string{"RESULT.md", "fresh-proof.md"} {
		if !exists(filepath.Join(state, Trash, "results", "dev-a", f)) {
			t.Errorf("%s went", f)
		}
	}
}

// A topic that fails to move stays, and so does what it names.
func TestFailedMoveKeepsNamed(t *testing.T) {
	_, state := fixture(t)
	report := write(t, "see results/dev-b/RESULT.md", state, "design", "a", "report.md")
	write(t, "x", state, "results", "dev-b", "RESULT.md")
	hook(t, func(t2 Topic) {
		if t2.Name == "design/a" {
			if err := os.Chmod(filepath.Join(state, Trash, "design"), 0o500); err != nil {
				t.Fatal(err)
			}
		}
	})
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(state, Trash, "design"), 0o700) })
	p, err := Prune(later)
	if err == nil || len(p.Moved) > 0 || !exists(report) || !exists(filepath.Join(state, "results", "dev-b", "RESULT.md")) {
		t.Errorf("moved %q, restored %q, %v", names(p.Moved), names(p.Restored), err)
	}
}

// One of its name in the trash already: both stay, the new one as <name>.moved-<time>, and a restore gives it its
// first name back.
func TestMoveNameTaken(t *testing.T) {
	_, state := fixture(t)
	first := write(t, "first", state, Trash, "design", "plan.md")
	write(t, "second", state, "design", "plan.md")
	if p := pass(t, later); names(p.Moved) != "design/plan.md" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	moved := "design/plan.md.moved-" + later.Format(stamp)
	if data, err := os.ReadFile(first); err != nil || string(data) != "first" {
		t.Errorf("first %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(state, Trash, moved)); err != nil || string(data) != "second" {
		t.Errorf("second %q %v", data, err)
	}
	if at, err := Restore(moved, later); err != nil || at != "design/plan.md" {
		t.Errorf("at %q, %v", at, err)
	}
}

// Review finding B5: the state directory a symlink to another folder: nothing there moves.
func TestStateSymlink(t *testing.T) {
	home, state := fixture(t)
	other := filepath.Dir(write(t, "x", home, "project", "design", "old.md"))
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(other), state); err != nil {
		t.Fatal(err)
	}
	if p, err := Prune(later); err == nil || len(p.Moved) > 0 {
		t.Errorf("moved %q, %v", names(p.Moved), err)
	}
	if due, err := Due(later); err == nil || len(due) > 0 {
		t.Errorf("due %q, %v", names(due), err)
	}
	if !exists(filepath.Join(other, "old.md")) || exists(filepath.Join(home, "project", Trash)) {
		t.Error("moved outside the state directory")
	}
}

// Review finding B6: the trash swapped for a symlink after it was opened: a move goes to the trash it opened, and
// back, as its check there by path fails; nothing lands outside.
func TestMoveSwappedTrash(t *testing.T) {
	home, state := fixture(t)
	write(t, "x", state, "design", "x.md")
	b, err := openBin(state, false)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	p, err := check(state, later)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(state, Trash), filepath.Join(state, "trash.real")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(state, Trash)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.move(p.due.live()[0], p.dirIno["design"], later); err != errChanged {
		t.Errorf("move %v", err)
	}
	if !exists(filepath.Join(state, "design", "x.md")) || exists(filepath.Join(outside, "design")) {
		t.Error("not back")
	}
}

// Content saved between the last check and the rename: back at once, not held as old.
func TestChangedWhileMoving(t *testing.T) {
	_, state := fixture(t)
	plan := write(t, "old", state, "design", "plan.md")
	hook(t, func(Topic) {
		write(t, "FRESH WORK", state, "design", "plan.md.tmp")
		if err := os.Rename(plan+".tmp", plan); err != nil {
			t.Fatal(err)
		}
	})
	p := pass(t, later)
	if data, err := os.ReadFile(plan); len(p.Moved) > 0 || err != nil || string(data) != "FRESH WORK" {
		t.Errorf("moved %q, %q %v", names(p.Moved), data, err)
	}
}

// Rewritten in place, same inode and size, between the last check and the rename: back too.
func TestRewrittenWhileMoving(t *testing.T) {
	_, state := fixture(t)
	plan := write(t, "old", state, "design", "plan.md")
	touch(t, plan, time.Now().Add(-Keep-24*time.Hour))
	hook(t, func(Topic) { write(t, "new", plan) })
	p := pass(t, later)
	if data, err := os.ReadFile(plan); len(p.Moved) > 0 || err != nil || string(data) != "new" {
		t.Errorf("moved %q, %q %v", names(p.Moved), data, err)
	}
}

// The sources not read again after the move: all that moved goes back.
func TestRecheckUnread(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "a.md")
	write(t, "x", state, "design", "b.md")
	list := write(t, "{}", state, "todo", "boss-dev.json")
	t.Cleanup(func() { _ = os.Chmod(list, 0o600) })
	hook(t, func(t2 Topic) {
		if t2.Name == "design/b.md" {
			_ = os.Chmod(list, 0)
		}
	})
	p, err := Prune(later)
	if err == nil || len(p.Moved) > 0 || names(p.Restored) != "design/a.md design/b.md" || !exists(filepath.Join(state, "design", "a.md")) {
		t.Errorf("moved %q, restored %q, %v", names(p.Moved), names(p.Restored), err)
	}
	if held, err := Held(); err != nil || len(held) > 0 {
		t.Errorf("held %+v %v", held, err)
	}
}

func TestRestore(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "a.md")
	write(t, "x", state, "design", "b.md")
	pass(t, later)
	if held, err := Held(); err != nil || len(held) != 2 || held[0].Name != "design/a.md" || held[0].Size != 1 {
		t.Fatalf("held %+v %v", held, err)
	}
	if at, err := Restore("design/a.md", later); err != nil || at != "design/a.md" || !exists(filepath.Join(state, "design", "a.md")) {
		t.Errorf("at %q, %v", at, err)
	}
	write(t, "new", state, "design", "b.md")
	want := "design/b.md.restored-" + later.Format(stamp)
	if at, err := Restore("design/b.md", later); err != nil || at != want || !exists(filepath.Join(state, want)) {
		t.Errorf("at %q, %v", at, err)
	}
	for _, name := range []string{"design/none.md", "design/../todo", "todo/x", "design"} {
		if _, err := Restore(name, later); err == nil {
			t.Errorf("restored %s", name)
		}
	}
	if held, err := Held(); err != nil || len(held) > 0 {
		t.Errorf("held %+v %v", held, err)
	}
}

// Another pass holding the trash: this one does nothing.
func TestPruneBusy(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "old.md")
	b, err := openBin(state, false)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if p := pass(t, later); len(p.Moved) > 0 || !exists(filepath.Join(state, "design", "old.md")) {
		t.Errorf("moved %q", names(p.Moved))
	}
}

// A dotfile in the trash, as Finder leaves, is no topic.
func TestTrashDotfile(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, Trash, "design", ".DS_Store")
	if held, err := Held(); err != nil || len(held) > 0 {
		t.Errorf("held %+v %v", held, err)
	}
}

// Review finding 6 / B4: a clock set ahead or back by over Drift against the time since boot holds passes until it
// is back; a sleep, which both count, does not.
func TestGuard(t *testing.T) {
	var g Guard
	wall, boot := time.Now(), 5*time.Hour
	for _, step := range []struct {
		wall, boot time.Duration
		off        bool
	}{
		{0, 0, false},
		{time.Hour, time.Hour, false},
		{10 * time.Hour, 10 * time.Hour, false},                // asleep
		{31*24*time.Hour + 11*time.Hour, 11 * time.Hour, true}, // set ahead
		{31*24*time.Hour + 12*time.Hour, 12 * time.Hour, true}, // still
		{13 * time.Hour, 13 * time.Hour, false},                // set right
		{14*time.Hour - 2*time.Hour, 14 * time.Hour, true},     // set back
		{15*time.Hour + 30*time.Minute, 15 * time.Hour, false}, // within Drift
	} {
		if off := g.Off(wall.Add(step.wall), boot+step.boot); (off != 0) != step.off {
			t.Errorf("%+v: off %v", step, off)
		}
	}
	if _, err := SinceBoot(); err != nil {
		t.Error(err)
	}
}
