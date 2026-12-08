package inbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestApprovalLifecycle(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	store := Handoffs{path: filepath.Join(dir, "handoffs", "srv.json")}
	now := time.Unix(1700000000, 0)
	brief := "Deploy fix X\n\nManager's lines (not the user's words):\ncontract first\n"

	a, err := store.IssueApproval("boss-dev", brief, 42, 1, "page", now)
	if err != nil {
		t.Fatalf("IssueApproval: %v", err)
	}
	if a.ID == "" || a.BriefSHA256 != ExactSum(brief) {
		t.Fatalf("unexpected approval: %+v", a)
	}

	got, ok, err := store.GetApproval(a.ID)
	if err != nil || !ok || got.ID != a.ID {
		t.Fatalf("GetApproval = %+v, %v, %v", got, ok, err)
	}

	// Wrong boss or modified brief must be rejected without consuming
	if _, err := store.ClaimApproval(a.ID, "boss-other", brief, now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "approved for boss-dev") {
		t.Fatalf("wrong boss err = %v", err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-dev", brief+" ", now.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "brief changed") {
		t.Fatalf("changed brief err = %v", err)
	}

	// Claim consumes it; Release restores it; second Claim fails as already used
	claimed, err := store.ClaimApproval(a.ID, "boss-dev", brief, now.Add(time.Minute))
	if err != nil || claimed.ConsumedAt == 0 {
		t.Fatalf("ClaimApproval = %+v, %v", claimed, err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-dev", brief, now.Add(2*time.Minute)); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("second claim err = %v", err)
	}

	if err := store.ReleaseApproval(a.ID); err != nil {
		t.Fatalf("ReleaseApproval: %v", err)
	}
	if _, err := store.ClaimApproval(a.ID, "boss-dev", brief, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("reclaim after release: %v", err)
	}

	// Expired approval is refused
	exp, err := store.IssueApproval("boss-dev", brief, 43, 1, "page", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimApproval(exp.ID, "boss-dev", brief, now.Add(ApprovalTTL+time.Second)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired claim err = %v", err)
	}
}

func drained(sock, boss string) (notes []Note, err error) {
	err = DrainPending(sock, boss, func(ns []Note) error {
		notes = ns
		return nil
	})
	return notes, err
}

func TestPendingNotes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-100/default"
	n1 := Note{Kind: Answered, Key: "answer 7", Text: `#7 "Run migration?" on the phone page: Yes`}
	n2 := AnswerPage(8, "Merge PR?", "Wait")

	if err := AddPendingNote(sock, Manager, n1); err != nil {
		t.Fatal(err)
	}
	if err := AddPendingNote(sock, Manager, n2); err != nil {
		t.Fatal(err)
	}

	notes, err := drained(sock, Manager)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 2 || notes[0].Text != n1.Text || notes[1].Text != n2.Text {
		t.Fatalf("drained notes = %+v", notes)
	}
	if got, want := notes[0].String(), `you answered #7 "Run migration?" on the phone page: Yes`; got != want {
		t.Errorf("stored answer note = %q, want %q", got, want)
	}
	if other, err := drained(sock, "boss-a"); err != nil || len(other) != 0 {
		t.Fatalf("another boss's = %+v, %v; want none", other, err)
	}
	again, err := drained(sock, Manager)
	if err != nil || len(again) != 0 {
		t.Fatalf("second drain = %+v, %v; want empty", again, err)
	}

	// Failure inside deliver retains the pending file until delivery succeeds.
	if err := AddPendingNote(sock, Manager, n1); err != nil {
		t.Fatal(err)
	}
	if err := DrainPending(sock, Manager, func([]Note) error { return errors.New("boom") }); err == nil {
		t.Fatal("expected error from DrainPending")
	}
	retained, err := drained(sock, Manager)
	if err != nil || len(retained) != 1 || retained[0].Text != n1.Text {
		t.Fatalf("retained = %+v, %v", retained, err)
	}
}

func TestHookDrainsPendingManagerNotesOnStartupAndResumeWithoutAgentCmd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sock := "/tmp/tmux-101/default"
	off := "off"
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			vals := map[string]string{
				"#{@dev_boss_pane}":    "coordinator",
				"#{session_id}":        "$1",
				"#{session_created}":   "1700000000",
				"#{session_name}":      Manager,
				"#{@dev_herd}":         "1",
				"#{@dev_boss_inbox}":   off,
				"#{socket_path}":       sock,
				"#{window_index}":      "1",
				"#{@dev_boss_handoff}": "",
				"#{@dev_clear_at}":     "",
			}
			fields := strings.Split(fmtStr, tmux.Sep)
			if len(fields) > 1 && fields[len(fields)-1] == "" {
				var row []string
				for _, f := range fields[:len(fields)-1] {
					row = append(row, vals[f])
				}
				return tmux.FormatRow(row...), nil
			}
			return vals[fmtStr], nil
		case "list-panes":
			return "", nil
		}
		return "", nil
	})
	box, err := Open(sock, "$1-1700000000")
	if err != nil {
		t.Fatal(err)
	}

	// startup without @agent_cmd set still drains pending note into Box.
	n1 := AnswerPage(1, "Ship?", "Yes")
	if err := AddPendingNote(sock, Manager, n1); err != nil {
		t.Fatal(err)
	}
	noHint := func(todo.Store) string { return "" }
	start := []byte(`{"hook_event_name":"SessionStart","source":"startup","session_id":"s1"}`)
	// With its inbox off nothing would deliver it: it stays for the next start.
	if _, _, err := BossHookFor(c, "%1", "claude", start, noHint); err != nil {
		t.Fatal(err)
	}
	if bt, err := box.Take(); err != nil || len(bt.Notes) != 0 {
		t.Fatalf("with its inbox off: %+v, %v", bt.Notes, err)
	}
	off = ""
	if _, _, err := BossHookFor(c, "%1", "claude", start, noHint); err != nil {
		t.Fatalf("SessionStart startup err = %v", err)
	}
	bt1, err := box.Take()
	if err != nil || len(bt1.Notes) != 1 || bt1.Notes[0].Text != n1.Text {
		t.Fatalf("startup drained box notes = %+v, %v", bt1.Notes, err)
	}

	// resume also drains pending notes into Box.
	n2 := AnswerPage(2, "Deploy?", "No")
	if err := AddPendingNote(sock, Manager, n2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BossHookFor(c, "%1", "claude", []byte(`{"hook_event_name":"SessionStart","source":"resume","session_id":"s2"}`), noHint); err != nil {
		t.Fatalf("SessionStart resume err = %v", err)
	}
	bt2, err := box.Take()
	if err != nil || len(bt2.Notes) != 1 || bt2.Notes[0].Text != n2.Text {
		t.Fatalf("resume drained box notes = %+v, %v", bt2.Notes, err)
	}
}

// The answer to an ask the user reopened goes from the pending notes, in whichever words it was relayed, others stay.
func TestWithdrawPending(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const sock, boss = "/tmp/tmux-102/default", "boss-a"
	withdraw := func(id int, text string) {
		t.Helper()
		if err := WithdrawPending(sock, boss, id, text); err != nil {
			t.Fatal(err)
		}
	}
	withdraw(4, "Tag it?")
	for _, n := range []Note{Answer(4, "Tag it?", "Tag"), AnswerPage(4, "Tag it?", "Tag"), AnswerVia(4, "Tag it?", "Tag", "picked Tag")} {
		for _, p := range []Note{Answer(5, "Tag it?", "Tag"), n, Answer(4, "Tag", "No")} {
			if err := AddPendingNote(sock, boss, p); err != nil {
				t.Fatal(err)
			}
		}
		withdraw(4, "Tag it?")
		if left, err := drained(sock, boss); err != nil || len(left) != 2 || left[0].Text != `#5 "Tag it?": Tag` || left[1].Text != `#4 "Tag": No` {
			t.Errorf("%q withdrawn: %+v, %v", n.Text, left, err)
		}
	}
	// The last one takes the file along; answered again, only the new answer waits
	for _, answer := range []string{"Tag", "Wait"} {
		withdraw(4, "Tag it?")
		if err := AddPendingNote(sock, boss, Answer(4, "Tag it?", answer)); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := drained(sock, boss); err != nil || len(left) != 1 || left[0].Text != `#4 "Tag it?": Wait` {
		t.Errorf("answered again: %+v, %v", left, err)
	}
}

// A pending file that outlived its drain (dev killed before the remove, or the remove failing) gives its notes once; one
// added since still comes, as do an older dev's, which have no mark.
func TestDrainPendingOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const sock, boss = "/tmp/tmux-103/default", "boss-a"
	box, err := Open(sock, "$1-1")
	if err != nil {
		t.Fatal(err)
	}
	path, err := pendingPath(sock, boss)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	took := func(what, want string) {
		t.Helper()
		if err := box.drainPending(sock, boss, now); err != nil {
			t.Fatal(err)
		}
		bt, err := box.Take()
		var got []string
		for _, n := range bt.Notes {
			got = append(got, n.Text)
		}
		if strings.Join(got, "|") != want || err != nil {
			t.Errorf("%s: took %q, %v; want %q", what, got, err, want)
		}
	}
	if err := AddPendingNote(sock, boss, Answer(1, "Ship?", "Yes")); err != nil {
		t.Fatal(err)
	}
	stays, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An older dev wrote the inbox since the first drain, leaving out Drained: still queued, it isn't taken again
	if err := box.drainPending(sock, boss, now); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(path, stays, 0o600), box.update(func(s *state) error {
		s.Drained = nil
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	took("first", `#1 "Ship?": Yes`)
	for range 2 {
		if err := os.WriteFile(path, stays, 0o600); err != nil {
			t.Fatal(err)
		}
		took("the file still there", "")
	}
	if err := os.WriteFile(path, stays, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := AddPendingNote(sock, boss, Answer(1, "Ship?", "Yes")); err != nil {
		t.Fatal(err)
	}
	took("the same answer given again", `#1 "Ship?": Yes`)
	for range 2 {
		if err := writeJSON(path, []Note{Answer(1, "Ship?", "Yes")}); err != nil {
			t.Fatal(err)
		}
		took("an older dev's", `#1 "Ship?": Yes`)
	}
}

// Revoked while a send holds it, an approval doesn't come back when that send fails; another brief's under the same number stays.
func TestRevokeApprovals(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := OpenHandoffs("/tmp/revoke")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a, err := s.IssueApproval("boss-a", "Cache the CI", 1, 1, "", now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.IssueApproval("boss-a", "Dark mode", 1, 1, "", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(a.ID, "boss-a", "Cache the CI", now); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.RevokeApprovals(1, "Cache the CI"), s.ReleaseApproval(a.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimApproval(a.ID, "boss-a", "Cache the CI", now); err == nil {
		t.Error("❌ a revoked approval came back with its failed send")
	}
	if _, err := s.ClaimApproval(other.ID, "boss-a", "Dark mode", now); err != nil {
		t.Errorf("❌ another brief's approval revoked: %v", err)
	}
}
