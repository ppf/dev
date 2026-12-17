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

// purgeAt runs passes an hour apart from from until one purges or Passes+1 ran; it returns the purged and the
// count.
func purgeAt(t *testing.T, from time.Time) (purged string, passes int) {
	t.Helper()
	for passes < Passes+1 {
		passes++
		if p := pass(t, from.Add(time.Duration(passes-1)*time.Hour)); len(p.Purged) > 0 {
			return names(p.Purged), passes
		}
	}
	return "", passes
}

// ready moves design/old.md and counts Passes-1 passes for it, ending before Hold; it returns the time of the pass
// that would purge it.
func ready(t *testing.T, state string) time.Time {
	t.Helper()
	write(t, "x", state, "design", "old.md")
	if p := pass(t, later); names(p.Moved) != "design/old.md" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	for i := range Passes - 1 {
		pass(t, later.Add(time.Duration(i)*time.Hour))
	}
	return later.Add(Hold)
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

// Review finding 3: a list item naming a topic written while it moves brings it back in the same pass; one written
// after the pass, on the next.
func TestNamedWhileMoving(t *testing.T) {
	_, state := fixture(t)
	report := write(t, "x", state, "design", "old-report.md")
	hook(t, func(Topic) { write(t, "see design/old-report.md", state, "todo", "boss-dev.json") })
	p := pass(t, later)
	if len(p.Moved) > 0 || names(p.Restored) != "design/old-report.md" || !exists(report) {
		t.Errorf("moved %q, restored %q", names(p.Moved), names(p.Restored))
	}

	beforeRename = nil
	if err := os.Remove(filepath.Join(state, "todo", "boss-dev.json")); err != nil {
		t.Fatal(err)
	}
	if p := pass(t, later); names(p.Moved) != "design/old-report.md" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	write(t, "see design/old-report.md", state, "todo", "boss-dev.json")
	if p := pass(t, later); names(p.Restored) != "design/old-report.md" || !exists(report) {
		t.Errorf("restored %q", names(p.Restored))
	}
}

// Review finding 4: a writer that still holds a moved folder writes into the trash copy, which comes back.
func TestWrittenAfterMove(t *testing.T) {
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
	p := pass(t, later.Add(Hold+time.Hour))
	if len(p.Purged) > 0 || names(p.Restored) != "results/dev-a" || !exists(filepath.Join(state, "results", "dev-a", "fresh-proof.md")) {
		t.Errorf("purged %q, restored %q", names(p.Purged), names(p.Restored))
	}
}

// Review finding 5: a topic that fails to move stays, and so does what it names; one a stopped pass left in the
// trash without its index entry comes back.
func TestFailedMoveKeepsNamed(t *testing.T) {
	_, state := fixture(t)
	report := write(t, "see results/dev-b/RESULT.md", state, "design", "a", "report.md")
	write(t, "x", state, "results", "dev-b", "RESULT.md")
	hook(t, func(t2 Topic) {
		if t2.Name == "design/a" {
			write(t, "in the way", state, Trash, "design", "a")
		}
	})
	p, err := Prune(later)
	if err == nil || !exists(report) || !exists(filepath.Join(state, "results", "dev-b", "RESULT.md")) {
		t.Errorf("moved %q, restored %q, %v", names(p.Moved), names(p.Restored), err)
	}

	beforeRename = nil
	if err := os.Rename(filepath.Join(state, "design", "a"), filepath.Join(state, Trash, "design", "stopped")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(state, Trash, "design", "a")); err != nil {
		t.Fatal(err)
	}
	p = pass(t, time.Now())
	if names(p.Restored) != "design/stopped" || !exists(filepath.Join(state, "design", "stopped", "report.md")) {
		t.Errorf("restored %q", names(p.Restored))
	}
}

// Review finding 6: a clock 31 days ahead moves a file written now, but only Passes passes an hour apart remove it.
func TestClockAhead(t *testing.T) {
	_, state := fixture(t)
	fresh := write(t, "proof written now", state, "handoff", "boss-dev", "x-proof.md")
	ahead := time.Now().Add(31 * 24 * time.Hour)
	if p := pass(t, ahead); names(p.Moved) != "handoff/boss-dev" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	far := ahead.Add(Hold + time.Hour)
	for range 10 { // count once
		if p := pass(t, far); len(p.Purged) > 0 {
			t.Fatal("purged")
		}
	}
	if purged, n := purgeAt(t, far); purged != "handoff/boss-dev" || n != Passes {
		t.Errorf("purged %q after %d passes", purged, n)
	}
	if exists(fresh) || exists(filepath.Join(state, Trash, "handoff", "boss-dev")) {
		t.Error("still there")
	}
}

func TestPurgeAfterHold(t *testing.T) {
	_, state := fixture(t)
	at := ready(t, state)
	held, err := Held()
	if err != nil || len(held) != 1 || held[0].Name != "design/old.md" || held[0].Passes != Passes-1 {
		t.Fatalf("held %+v %v", held, err)
	}
	pass(t, later.Add(time.Duration(Passes-2)*time.Hour+10*time.Minute))
	if held, err := Held(); err != nil || held[0].Passes != Passes-1 {
		t.Fatalf("two passes counted within the hour: %+v %v", held, err)
	}
	if p := pass(t, at.Add(-time.Hour)); len(p.Purged) > 0 {
		t.Fatal("purged before Hold")
	}
	if p := pass(t, at); names(p.Purged) != "design/old.md" {
		t.Errorf("purged %q", names(p.Purged))
	}
	if held, err := Held(); err != nil || len(held) > 0 || exists(filepath.Join(state, Trash, "design", "old.md")) {
		t.Errorf("held %+v %v", held, err)
	}
}

// Ready but changed, named or with a source not read: it is not purged.
func TestPurgeDoubt(t *testing.T) {
	for _, doubt := range []string{"changed", "named", "unread"} {
		t.Run(doubt, func(t *testing.T) {
			_, state := fixture(t)
			at := ready(t, state).Add(time.Hour)
			copy := filepath.Join(state, Trash, "design", "old.md")
			switch doubt {
			case "changed":
				write(t, "y", copy)
			case "named":
				write(t, "design/old.md", state, "todo", "boss-dev.json")
			case "unread":
				if err := os.Chmod(filepath.Dir(write(t, "{}", state, "todo", "boss-dev.json")), 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(state, "todo"), 0o700) })
			}
			p, err := Prune(at)
			if len(p.Purged) > 0 {
				t.Fatal("purged")
			}
			if doubt == "unread" {
				if err == nil || !exists(copy) {
					t.Errorf("%v, held %v", err, exists(copy))
				}
				return
			}
			if err != nil || names(p.Restored) != "design/old.md" || !exists(filepath.Join(state, "design", "old.md")) {
				t.Errorf("restored %q, %v", names(p.Restored), err)
			}
		})
	}
}

// A removal that failed part way is finished on a later pass, never restored.
func TestPurgeRetry(t *testing.T) {
	_, state := fixture(t)
	sub := filepath.Dir(write(t, "x", state, "design", "old", "sub", "f"))
	if err := os.Chmod(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(state, Trash, "design", "old", "sub")
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if p := pass(t, later); names(p.Moved) != "design/old" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	from := later.Add(Hold)
	for i := range Passes {
		p, err := Prune(from.Add(time.Duration(i) * time.Hour))
		if len(p.Purged) > 0 {
			t.Fatal("purged though a file can't be removed")
		}
		if err != nil {
			break
		}
	}
	if index, err := readIndex(state); err != nil || index["design/old"] == nil || !index["design/old"].Purging {
		t.Fatalf("index %+v %v", index, err)
	}
	if _, err := Restore("design/old", from); err == nil {
		t.Error("restored a topic being removed")
	}
	write(t, "design/old", state, "todo", "boss-dev.json")
	if err := os.Chmod(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if p := pass(t, from); names(p.Purged) != "design/old" || len(p.Restored) > 0 || exists(filepath.Join(state, Trash, "design", "old")) {
		t.Errorf("purged %q, restored %q", names(p.Purged), names(p.Restored))
	}
}

// The trash swapped for a symlink after it was opened: a purge removes nothing there.
func TestPurgeSwappedTrash(t *testing.T) {
	home, state := fixture(t)
	write(t, "x", state, "design", "x.md")
	pass(t, later)
	outside := write(t, "keep", home, "outside", "design", "x.md")
	b, err := openBin(state, false)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	if err := os.Rename(filepath.Join(state, Trash), filepath.Join(state, "trash.real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "outside"), filepath.Join(state, Trash)); err != nil {
		t.Fatal(err)
	}
	if err := b.purge("design/x.md"); err == nil || !exists(outside) || !exists(filepath.Join(state, "trash.real", "design", "x.md")) {
		t.Errorf("purge %v", err)
	}
	if b.index["design/x.md"].Purging {
		t.Error("marked as being removed, though nothing was")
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

// Marked as being removed but still whole, as when dev serve stopped before the removal: checked again, so a
// mention brings it back.
func TestPurgingNotBegun(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "old.md")
	pass(t, later)
	b, err := openBin(state, false)
	if err != nil {
		t.Fatal(err)
	}
	b.index["design/old.md"].Purging = true
	if err := b.save(); err != nil {
		t.Fatal(err)
	}
	b.close()
	write(t, "design/old.md", state, "todo", "boss-dev.json")
	if p := pass(t, later.Add(Hold+time.Hour)); len(p.Purged) > 0 || names(p.Restored) != "design/old.md" {
		t.Errorf("purged %q, restored %q", names(p.Purged), names(p.Restored))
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
	if at, err := Restore("design/a.md", later); err != nil || at != "design/a.md" || !exists(filepath.Join(state, "design", "a.md")) {
		t.Errorf("at %q, %v", at, err)
	}
	write(t, "new", state, "design", "b.md")
	want := "design/b.md.restored-" + later.Format("20060102-150405")
	if at, err := Restore("design/b.md", later); err != nil || at != want || !exists(filepath.Join(state, want)) {
		t.Errorf("at %q, %v", at, err)
	}
	if _, err := Restore("design/none.md", later); err == nil {
		t.Error("restored what is not held")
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

// A dotfile in the trash, as Finder leaves, is no topic: it stays there.
func TestTrashDotfile(t *testing.T) {
	_, state := fixture(t)
	ds := write(t, "x", state, Trash, "design", ".DS_Store")
	if p := pass(t, time.Now()); len(p.Restored) > 0 || !exists(ds) || exists(filepath.Join(state, "design", ".DS_Store")) {
		t.Errorf("restored %q", names(p.Restored))
	}
}
