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

func pass(t *testing.T, now time.Time, counted bool) Pass {
	t.Helper()
	p, err := Prune(now, counted)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// purgeAt runs counted passes at now until one purges or Passes ran; it returns the purged and the count.
func purgeAt(t *testing.T, now time.Time) (purged string, passes int) {
	t.Helper()
	for passes < Passes+1 {
		passes++
		if p := pass(t, now, true); len(p.Purged) > 0 {
			return names(p.Purged), passes
		}
	}
	return "", passes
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
	_, _ = Prune(later, false)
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
	p := pass(t, later, false)
	if len(p.Moved) > 0 || names(p.Restored) != "design/old-report.md" || !exists(report) {
		t.Errorf("moved %q, restored %q", names(p.Moved), names(p.Restored))
	}

	beforeRename = nil
	if err := os.Remove(filepath.Join(state, "todo", "boss-dev.json")); err != nil {
		t.Fatal(err)
	}
	if p := pass(t, later, false); names(p.Moved) != "design/old-report.md" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	write(t, "see design/old-report.md", state, "todo", "boss-dev.json")
	if p := pass(t, later, true); names(p.Restored) != "design/old-report.md" || !exists(report) {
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
	if p := pass(t, later, false); names(p.Moved) != "results/dev-a" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	if err := held.WriteFile("fresh-proof.md", []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := pass(t, later.Add(Hold+time.Hour), true)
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
	p, err := Prune(later, false)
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
	p = pass(t, time.Now(), false)
	if names(p.Restored) != "design/stopped" || !exists(filepath.Join(state, "design", "stopped", "report.md")) {
		t.Errorf("restored %q", names(p.Restored))
	}
}

// Review finding 6: a clock 31 days ahead moves a file written now, but only Passes counted passes past Hold remove it.
func TestClockAhead(t *testing.T) {
	_, state := fixture(t)
	fresh := write(t, "proof written now", state, "handoff", "boss-dev", "x-proof.md")
	ahead := time.Now().Add(31 * 24 * time.Hour)
	if p := pass(t, ahead, false); names(p.Moved) != "handoff/boss-dev" {
		t.Fatalf("moved %q", names(p.Moved))
	}
	far := ahead.Add(Hold + time.Hour)
	for range 10 {
		if p := pass(t, far, false); len(p.Purged) > 0 {
			t.Fatal("purged by uncounted passes")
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
	write(t, "x", state, "design", "old.md")
	pass(t, later, false)
	if purged, _ := purgeAt(t, later.Add(Hold-time.Hour)); purged != "" {
		t.Fatal("purged before Hold")
	}
	held, err := Held()
	if err != nil || len(held) != 1 || held[0].Name != "design/old.md" || held[0].Passes != Passes+1 {
		t.Fatalf("held %+v %v", held, err)
	}
	if p := pass(t, later.Add(Hold), true); names(p.Purged) != "design/old.md" {
		t.Errorf("purged %q", names(p.Purged))
	}
	if held, err := Held(); err != nil || len(held) > 0 || exists(filepath.Join(state, Trash, "design", "old.md")) {
		t.Errorf("held %+v %v", held, err)
	}
}

func TestRestore(t *testing.T) {
	_, state := fixture(t)
	write(t, "x", state, "design", "a.md")
	write(t, "x", state, "design", "b.md")
	pass(t, later, false)
	if at, err := Restore("design/a.md", later); err != nil || at != "design/a.md" || !exists(filepath.Join(state, "design", "a.md")) {
		t.Errorf("at %q, %v", at, err)
	}
	write(t, "new", state, "design", "b.md")
	want := "design/b.md.restored-" + later.Format("20060102")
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
	if p := pass(t, later, false); len(p.Moved) > 0 || !exists(filepath.Join(state, "design", "old.md")) {
		t.Errorf("moved %q", names(p.Moved))
	}
}
