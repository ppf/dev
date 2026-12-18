package rules

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestApproveProposalRollbackOnAppendFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission bits")
	}

	store, now := newClockStore(t)
	v1 := validRuleText("work_order", "Merge after review", "Oryginalny zakres reguły.")
	v2 := validRuleText("work_order", "Merge after review", "Zawężony zakres reguły po poprawce.")

	rulePath := writeRuleFile(t, store.Dir, "alpha", "1.md", v1)
	if err := os.Chmod(rulePath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Approve("alpha", 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
		t.Fatalf("Approve v1: %v", err)
	}

	*now = now.Add(time.Minute)
	prop, err := store.ProposeRevision(RevisionProposal{
		Scope:        "alpha",
		Number:       1,
		Direction:    DirectionNarrow,
		ProposedText: v2,
		DecisionRef:  "alpha:42",
		WhyNot:       "Za szeroki zakres",
	})
	if err != nil {
		t.Fatalf("ProposeRevision: %v", err)
	}

	// Make approvals.jsonl readable (so readApprovalsAt succeeds) but unwritable (so appendJSONLineAt fails).
	if err := os.Chmod(store.ApprovalsPath, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store.ApprovalsPath, 0o600) })

	*now = now.Add(time.Minute)
	rec, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli")
	if err == nil {
		t.Fatal("ApproveProposal with unwritable approvals log succeeded")
	}
	if rec != (Record{}) {
		t.Fatalf("ApproveProposal error returned non-zero Record: %+v", rec)
	}
	if !strings.Contains(err.Error(), "append approval record") {
		t.Fatalf("unexpected error: %v", err)
	}

	gotBytes, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatalf("ReadFile after rollback: %v", err)
	}
	if string(gotBytes) != v1 {
		t.Fatalf("rule file not restored after append failure:\ngot:  %q\nwant: %q", string(gotBytes), v1)
	}
	st, err := os.Stat(rulePath)
	if err != nil {
		t.Fatalf("Stat after rollback: %v", err)
	}
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("rule file permissions = %04o, want 0644", st.Mode().Perm())
	}

	// Rule remains active with original SHA and pending proposal intact.
	list, err := store.Load()
	if err != nil {
		t.Fatalf("Load after rollback: %v", err)
	}
	if len(list) != 1 || list[0].State != StateActive || list[0].SHA256 != SHA256Hex([]byte(v1)) || list[0].Proposal == nil {
		t.Fatalf("unexpected rule state after rollback: %+v", list)
	}

	// Once approvals.jsonl is writable again, retrying ApproveProposal succeeds cleanly.
	if err := os.Chmod(store.ApprovalsPath, 0o600); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); err != nil {
		t.Fatalf("retry ApproveProposal: %v", err)
	}
	gotBytes, err = os.ReadFile(rulePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != v2 {
		t.Fatalf("rule file after retry = %q, want %q", string(gotBytes), v2)
	}
}

func TestApproveKindRollbackOnAppendFailureNewFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission bits")
	}

	store, now := newClockStore(t)
	proposed := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
	prop, err := store.ProposeKind(kindProposal(proposed))
	if err != nil {
		t.Fatalf("ProposeKind: %v", err)
	}

	// Pre-create an empty read-only kind-approvals.jsonl so read succeeds and append fails.
	if err := os.WriteFile(store.KindApprovalsPath(), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store.KindApprovalsPath(), 0o600) })

	*now = now.Add(time.Minute)
	rec, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli")
	if err == nil {
		t.Fatal("ApproveKind with unwritable kind-approvals log succeeded")
	}
	if rec != (KindRecord{}) {
		t.Fatalf("ApproveKind error returned non-zero KindRecord: %+v", rec)
	}
	if !strings.Contains(err.Error(), "append kind approval record") {
		t.Fatalf("unexpected error: %v", err)
	}

	kindPath := filepath.Join(store.KindsDir(), "ci_retry.md")
	rulePath := filepath.Join(store.Dir, "alpha", "10.md")
	if _, err := os.Lstat(kindPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("kind file still exists after rollback: err=%v", err)
	}
	if _, err := os.Lstat(rulePath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("first rule file still exists after rollback: err=%v", err)
	}

	// Retrying once kind-approvals.jsonl is writable succeeds without file collision.
	if err := os.Chmod(store.KindApprovalsPath(), 0o600); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
		t.Fatalf("retry ApproveKind: %v", err)
	}
	if _, err := os.Stat(kindPath); err != nil {
		t.Fatalf("kind file missing after retry: %v", err)
	}
	if _, err := os.Stat(rulePath); err != nil {
		t.Fatalf("first rule file missing after retry: %v", err)
	}
}

func TestApproveKindRollbackOnAppendFailureOverwriteExisting(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission bits")
	}

	store, now := newClockStore(t)
	proposed := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
	kp := kindProposal(proposed)
	prop, err := store.ProposeKind(kp)
	if err != nil {
		t.Fatalf("ProposeKind: %v", err)
	}

	// Pre-create matching kind and rule files with non-default permissions (allowed by CheckNewKindFile / collision check).
	kindPath := writeKindFile(t, store.Dir, "ci_retry.md", prop.KindText)
	if err := os.Chmod(kindPath, 0o644); err != nil {
		t.Fatal(err)
	}
	rulePath := writeRuleFile(t, store.Dir, kp.RuleScope, "10.md", prop.RuleText)
	if err := os.Chmod(rulePath, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(store.KindApprovalsPath(), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store.KindApprovalsPath(), 0o600) })

	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err == nil {
		t.Fatal("ApproveKind with unwritable kind-approvals log succeeded")
	}

	for _, tc := range []struct {
		path string
		want string
	}{
		{kindPath, prop.KindText},
		{rulePath, prop.RuleText},
	} {
		got, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatalf("ReadFile(%s) after rollback: %v", tc.path, err)
		}
		if string(got) != tc.want {
			t.Fatalf("file %s content mismatch after rollback", tc.path)
		}
		st, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("Stat(%s) after rollback: %v", tc.path, err)
		}
		if st.Mode().Perm() != 0o644 {
			t.Fatalf("file %s permissions = %04o, want 0644", tc.path, st.Mode().Perm())
		}
	}
}

func TestApproveKindRollbackKindFileWhenRuleWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission bits")
	}

	store, now := newClockStore(t)
	proposed := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
	prop, err := store.ProposeKind(kindProposal(proposed))
	if err != nil {
		t.Fatalf("ProposeKind: %v", err)
	}

	// Make alpha/ read-only so writeKindFileSafeCreate succeeds and writeRuleFileSafeCreate fails.
	scopeDir := filepath.Join(store.Dir, "alpha")
	if err := os.MkdirAll(scopeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scopeDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(scopeDir, 0o700) })

	*now = now.Add(time.Minute)
	rec, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli")
	if err == nil {
		t.Fatal("ApproveKind with read-only rule scope dir succeeded")
	}
	if rec != (KindRecord{}) {
		t.Fatalf("ApproveKind error returned non-zero KindRecord: %+v", rec)
	}

	kindPath := filepath.Join(store.KindsDir(), "ci_retry.md")
	if _, err := os.Lstat(kindPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("kind file still exists after rule-write rollback: err=%v", err)
	}

	if err := os.Chmod(scopeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
		t.Fatalf("retry ApproveKind after fixing scope dir: %v", err)
	}
}

func TestFileRollbackNewOverwriteAndFailure(t *testing.T) {
	t.Run("new file removed", func(t *testing.T) {
		root := t.TempDir()
		rb, err := writeFileInSubdirSafe(root, "alpha", "1.md", []byte("new-content"), true)
		if err != nil {
			t.Fatalf("writeFileInSubdirSafe new: %v", err)
		}
		defer rb.close()
		p := filepath.Join(root, "alpha", "1.md")
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("new file missing before rollback: %v", err)
		}
		if err := rb.rollback(); err != nil {
			t.Fatalf("rollback new file: %v", err)
		}
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("new file still exists after rollback: err=%v", err)
		}
		// Idempotent when already removed.
		if err := rb.rollback(); err != nil {
			t.Fatalf("second rollback on absent file: %v", err)
		}
	})

	t.Run("overwrite restores bytes and permissions", func(t *testing.T) {
		for _, mode := range []fs.FileMode{0o644, 0o400} {
			root := t.TempDir()
			scopeDir := filepath.Join(root, "alpha")
			if err := os.MkdirAll(scopeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(scopeDir, "2.md")
			if err := os.WriteFile(p, []byte("prior-bytes"), mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
			rb, err := writeFileInSubdirSafe(root, "alpha", "2.md", []byte("updated-bytes"), false)
			if err != nil {
				t.Fatalf("writeFileInSubdirSafe overwrite (mode %04o): %v", mode, err)
			}
			defer rb.close()
			if err := rb.rollback(); err != nil {
				t.Fatalf("rollback overwrite (mode %04o): %v", mode, err)
			}
			got, err := os.ReadFile(p)
			if err != nil || string(got) != "prior-bytes" {
				t.Fatalf("restored content = %q, %v; want prior-bytes", string(got), err)
			}
			st, err := os.Stat(p)
			if err != nil || st.Mode().Perm() != mode {
				t.Fatalf("restored mode = %04o, %v; want %04o", st.Mode().Perm(), err, mode)
			}
		}
	})

	t.Run("rollback error surfaced on new and overwrite", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permission bits")
		}
		root := t.TempDir()
		rbNew, err := writeFileInSubdirSafe(root, "alpha", "3.md", []byte("temp"), true)
		if err != nil {
			t.Fatalf("writeFileInSubdirSafe new: %v", err)
		}
		defer rbNew.close()
		pOld := filepath.Join(root, "alpha", "4.md")
		if err := os.WriteFile(pOld, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		rbOld, err := writeFileInSubdirSafe(root, "alpha", "4.md", []byte("new"), false)
		if err != nil {
			t.Fatalf("writeFileInSubdirSafe overwrite: %v", err)
		}
		defer rbOld.close()
		scopeDir := filepath.Join(root, "alpha")
		if err := os.Chmod(scopeDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(scopeDir, 0o700) })
		if err := rbNew.rollback(); err == nil {
			t.Fatal("remove rollback on read-only directory succeeded, want error")
		}
		if err := rbOld.rollback(); err == nil {
			t.Fatal("restore rollback on read-only directory succeeded, want error")
		}
	})

	t.Run("symlink targets refused", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "alpha")
		if err := os.MkdirAll(scopeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "outside.md")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(scopeDir, "5.md")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if _, err := writeFileInSubdirSafe(root, "alpha", "5.md", []byte("x"), false); err == nil {
			t.Fatal("writeFileInSubdirSafe over symlink succeeded")
		}

		// Replace an installed file with a symlink before rollback (overwrite case).
		p6 := filepath.Join(scopeDir, "6.md")
		if err := os.WriteFile(p6, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		rbRestore, err := writeFileInSubdirSafe(root, "alpha", "6.md", []byte("new"), false)
		if err != nil {
			t.Fatal(err)
		}
		defer rbRestore.close()
		if err := os.Remove(p6); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, p6); err != nil {
			t.Fatal(err)
		}
		if err := rbRestore.rollback(); !errors.Is(err, errRollbackConflict) {
			t.Fatalf("restore rollback over symlink err = %v, want errRollbackConflict", err)
		}

		// Replace an installed new file with a symlink before rollback (remove case).
		rbRemove, err := writeFileInSubdirSafe(root, "alpha", "7.md", []byte("fresh"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer rbRemove.close()
		p7 := filepath.Join(scopeDir, "7.md")
		if err := os.Remove(p7); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, p7); err != nil {
			t.Fatal(err)
		}
		if err := rbRemove.rollback(); !errors.Is(err, errRollbackConflict) {
			t.Fatalf("remove rollback over symlink err = %v, want errRollbackConflict", err)
		}

		gotOutside, err := os.ReadFile(outside)
		if err != nil || string(gotOutside) != "secret" {
			t.Fatalf("outside target modified: %q, %v", string(gotOutside), err)
		}
	})

	t.Run("external replacement before rollback surfaces conflict", func(t *testing.T) {
		root := t.TempDir()
		scopeDir := filepath.Join(root, "alpha")
		if err := os.MkdirAll(scopeDir, 0o700); err != nil {
			t.Fatal(err)
		}

		// Case 1: overwrite replaced by atomic rename (different inode).
		p1 := filepath.Join(scopeDir, "1.md")
		if err := os.WriteFile(p1, []byte("v1"), 0o600); err != nil {
			t.Fatal(err)
		}
		rb1, err := writeFileInSubdirSafe(root, "alpha", "1.md", []byte("v2"), false)
		if err != nil {
			t.Fatal(err)
		}
		defer rb1.close()
		tmp := filepath.Join(scopeDir, "ext.tmp")
		if err := os.WriteFile(tmp, []byte("external-edit"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, p1); err != nil {
			t.Fatal(err)
		}
		if err := rb1.rollback(); !errors.Is(err, errRollbackConflict) {
			t.Fatalf("rollback after atomic replace err = %v, want errRollbackConflict", err)
		}
		if got, _ := os.ReadFile(p1); string(got) != "external-edit" {
			t.Fatalf("external edit overwritten: got %q", string(got))
		}

		// Case 2: new file modified in-place (same inode, same length, different bytes).
		rb2, err := writeFileInSubdirSafe(root, "alpha", "2.md", []byte("aaaa"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer rb2.close()
		p2 := filepath.Join(scopeDir, "2.md")
		if err := os.WriteFile(p2, []byte("bbbb"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := rb2.rollback(); !errors.Is(err, errRollbackConflict) {
			t.Fatalf("rollback after in-place edit err = %v, want errRollbackConflict", err)
		}
		if got, _ := os.ReadFile(p2); string(got) != "bbbb" {
			t.Fatalf("external in-place edit removed: got %q", string(got))
		}

		// Case 3: overwritten file deleted externally before rollback.
		p3 := filepath.Join(scopeDir, "3.md")
		if err := os.WriteFile(p3, []byte("v1"), 0o600); err != nil {
			t.Fatal(err)
		}
		rb3, err := writeFileInSubdirSafe(root, "alpha", "3.md", []byte("v2"), false)
		if err != nil {
			t.Fatal(err)
		}
		defer rb3.close()
		if err := os.Remove(p3); err != nil {
			t.Fatal(err)
		}
		if err := rb3.rollback(); !errors.Is(err, errRollbackConflict) {
			t.Fatalf("rollback after external remove err = %v, want errRollbackConflict", err)
		}
		if _, err := os.Lstat(p3); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("externally removed file was resurrected: err=%v", err)
		}

		// Case 4: directory swapped at path before rollback; rollback operates on original dir FD only.
		rb4, err := writeFileInSubdirSafe(root, "beta", "1.md", []byte("installed"), true)
		if err != nil {
			t.Fatal(err)
		}
		defer rb4.close()
		betaOrig := filepath.Join(root, "beta")
		betaMoved := filepath.Join(root, "beta-moved")
		if err := os.Rename(betaOrig, betaMoved); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(betaOrig, 0o700); err != nil {
			t.Fatal(err)
		}
		replacementFile := filepath.Join(betaOrig, "1.md")
		if err := os.WriteFile(replacementFile, []byte("unrelated-new-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := rb4.rollback(); err != nil {
			t.Fatalf("rollback on moved original dir FD failed: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(betaMoved, "1.md")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("file in original dir was not removed: err=%v", err)
		}
		if got, err := os.ReadFile(replacementFile); err != nil || string(got) != "unrelated-new-dir" {
			t.Fatalf("replacement directory file was touched: %q, %v", string(got), err)
		}
	})
}

func TestApproveProposalLateAppendFailures(t *testing.T) {
	setup := func(t *testing.T) (*Store, *time.Time, string, string, string, RevisionProposal) {
		t.Helper()
		store, now := newClockStore(t)
		v1 := validRuleText("work_order", "Merge after review", "Oryginalny zakres reguły.")
		v2 := validRuleText("work_order", "Merge after review", "Zawężony zakres reguły po poprawce.")
		rulePath := writeRuleFile(t, store.Dir, "alpha", "1.md", v1)
		if _, err := store.Approve("alpha", 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatalf("Approve v1: %v", err)
		}
		*now = now.Add(time.Minute)
		prop, err := store.ProposeRevision(RevisionProposal{
			Scope:        "alpha",
			Number:       1,
			Direction:    DirectionNarrow,
			ProposedText: v2,
			DecisionRef:  "alpha:42",
			WhyNot:       "Za szeroki zakres",
		})
		if err != nil {
			t.Fatalf("ProposeRevision: %v", err)
		}
		return store, now, rulePath, v1, v2, prop
	}

	t.Run("partial write truncates log and rolls back rule", func(t *testing.T) {
		store, now, rulePath, v1, v2, prop := setup(t)
		origWrite := appendWriteFn
		t.Cleanup(func() { appendWriteFn = origWrite })
		appendWriteFn = func(f *os.File, b []byte) (int, error) {
			n, _ := f.Write(b[:len(b)/2])
			return n, io.ErrShortWrite
		}

		*now = now.Add(time.Minute)
		if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); err == nil {
			t.Fatal("ApproveProposal succeeded on partial write")
		}
		got, err := os.ReadFile(rulePath)
		if err != nil || string(got) != v1 {
			t.Fatalf("rule file after partial write rollback = %q, %v; want v1", string(got), err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatalf("Load after partial write rollback: %v", err)
		}
		if len(list) != 1 || list[0].State != StateActive || list[0].SHA256 != SHA256Hex([]byte(v1)) {
			t.Fatalf("unexpected state after partial write rollback: %+v", list)
		}

		appendWriteFn = origWrite
		*now = now.Add(time.Minute)
		if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); err != nil {
			t.Fatalf("retry ApproveProposal: %v", err)
		}
		if got, _ := os.ReadFile(rulePath); string(got) != v2 {
			t.Fatalf("rule file after retry = %q, want v2", string(got))
		}
	})

	t.Run("dir fsync failure truncates log and rolls back rule", func(t *testing.T) {
		store, now, rulePath, v1, v2, prop := setup(t)
		origDirSync := appendDirSyncFn
		t.Cleanup(func() { appendDirSyncFn = origDirSync })
		injected := errors.New("injected dir fsync error")
		var calls int
		appendDirSyncFn = func(fd int) error {
			calls++
			if calls == 1 {
				return injected
			}
			return origDirSync(fd)
		}

		*now = now.Add(time.Minute)
		if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); !errors.Is(err, injected) {
			t.Fatalf("ApproveProposal err = %v, want %v", err, injected)
		}
		got, err := os.ReadFile(rulePath)
		if err != nil || string(got) != v1 {
			t.Fatalf("rule file after dir fsync rollback = %q, %v; want v1", string(got), err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatalf("Load after dir fsync rollback: %v", err)
		}
		if len(list) != 1 || list[0].State != StateActive || list[0].SHA256 != SHA256Hex([]byte(v1)) || list[0].Proposal == nil {
			t.Fatalf("unexpected state after dir fsync rollback: %+v", list)
		}

		appendDirSyncFn = origDirSync
		*now = now.Add(time.Minute)
		if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); err != nil {
			t.Fatalf("retry ApproveProposal: %v", err)
		}
		if got, _ := os.ReadFile(rulePath); string(got) != v2 {
			t.Fatalf("rule file after retry = %q, want v2", string(got))
		}
	})

	t.Run("dir fsync plus truncate failure keeps rule consistent with committed log", func(t *testing.T) {
		store, now, rulePath, _, v2, prop := setup(t)
		origDirSync, origTrunc := appendDirSyncFn, appendTruncateFn
		t.Cleanup(func() {
			appendDirSyncFn = origDirSync
			appendTruncateFn = origTrunc
		})
		injectedSync := errors.New("injected dir fsync error")
		injectedTrunc := errors.New("injected truncate error")
		appendDirSyncFn = func(int) error { return injectedSync }
		appendTruncateFn = func(*os.File, int64) error { return injectedTrunc }

		*now = now.Add(time.Minute)
		_, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli")
		if !errors.Is(err, injectedSync) || !errors.Is(err, injectedTrunc) {
			t.Fatalf("ApproveProposal err = %v, want both sync and truncate errors", err)
		}
		// Because the record could not be truncated out of the log, the rule file must stay at v2 (no StateChanged).
		got, err := os.ReadFile(rulePath)
		if err != nil || string(got) != v2 {
			t.Fatalf("rule file = %q, %v; want v2 kept to match log", string(got), err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(list) != 1 || list[0].State != StateActive || list[0].SHA256 != SHA256Hex([]byte(v2)) {
			t.Fatalf("rule drifted from log (expected StateActive v2): %+v", list)
		}
	})

	t.Run("file sync failure truncates log and rolls back rule", func(t *testing.T) {
		store, now, rulePath, v1, _, prop := setup(t)
		origFileSync := appendFileSyncFn
		t.Cleanup(func() { appendFileSyncFn = origFileSync })
		injected := errors.New("injected file sync error")
		var calls int
		appendFileSyncFn = func(f *os.File) error {
			calls++
			if calls == 1 {
				return injected
			}
			return origFileSync(f)
		}

		*now = now.Add(time.Minute)
		if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); !errors.Is(err, injected) {
			t.Fatalf("ApproveProposal err = %v, want %v", err, injected)
		}
		if got, err := os.ReadFile(rulePath); err != nil || string(got) != v1 {
			t.Fatalf("rule file = %q, %v; want v1", string(got), err)
		}
	})

	t.Run("post-sync close failure keeps rule consistent with committed log", func(t *testing.T) {
		store, now, rulePath, _, v2, prop := setup(t)
		origClose := appendCloseFn
		t.Cleanup(func() { appendCloseFn = origClose })
		injected := errors.New("injected close error")
		appendCloseFn = func(f *os.File) error {
			_ = f.Close()
			return injected
		}

		*now = now.Add(time.Minute)
		if _, err := store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli"); !errors.Is(err, injected) {
			t.Fatalf("ApproveProposal err = %v, want %v", err, injected)
		}
		if got, err := os.ReadFile(rulePath); err != nil || string(got) != v2 {
			t.Fatalf("rule file = %q, %v; want v2 kept to match committed log", string(got), err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(list) != 1 || list[0].State != StateActive || list[0].SHA256 != SHA256Hex([]byte(v2)) {
			t.Fatalf("rule drifted from log (expected StateActive v2): %+v", list)
		}
	})
}

func TestApproveKindLateAppendFailures(t *testing.T) {
	setup := func(t *testing.T) (*Store, *time.Time, KindProposal) {
		t.Helper()
		store, now := newClockStore(t)
		proposed := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
		prop, err := store.ProposeKind(kindProposal(proposed))
		if err != nil {
			t.Fatalf("ProposeKind: %v", err)
		}
		return store, now, prop
	}

	t.Run("dir fsync failure truncates log and removes kind and rule files", func(t *testing.T) {
		store, now, prop := setup(t)
		origDirSync := appendDirSyncFn
		t.Cleanup(func() { appendDirSyncFn = origDirSync })
		injected := errors.New("injected dir fsync error")
		var calls int
		appendDirSyncFn = func(fd int) error {
			calls++
			if calls == 1 {
				return injected
			}
			return origDirSync(fd)
		}

		*now = now.Add(time.Minute)
		if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); !errors.Is(err, injected) {
			t.Fatalf("ApproveKind err = %v, want %v", err, injected)
		}
		kindPath := filepath.Join(store.KindsDir(), "ci_retry.md")
		rulePath := filepath.Join(store.Dir, "alpha", "10.md")
		if _, err := os.Lstat(kindPath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("kind file still exists after rollback: err=%v", err)
		}
		if _, err := os.Lstat(rulePath); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("rule file still exists after rollback: err=%v", err)
		}

		appendDirSyncFn = origDirSync
		*now = now.Add(time.Minute)
		if _, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli"); err != nil {
			t.Fatalf("retry ApproveKind: %v", err)
		}
		kinds, err := store.LoadKinds()
		if err != nil {
			t.Fatalf("LoadKinds after retry: %v", err)
		}
		if len(kinds) != 1 || kinds[0].State != StateActive {
			t.Fatalf("unexpected kind state after retry: %+v", kinds)
		}
	})

	t.Run("dir fsync plus truncate failure keeps kind and rule files consistent with log", func(t *testing.T) {
		store, now, prop := setup(t)
		origDirSync, origTrunc := appendDirSyncFn, appendTruncateFn
		t.Cleanup(func() {
			appendDirSyncFn = origDirSync
			appendTruncateFn = origTrunc
		})
		injectedSync := errors.New("injected dir fsync error")
		injectedTrunc := errors.New("injected truncate error")
		appendDirSyncFn = func(int) error { return injectedSync }
		appendTruncateFn = func(*os.File, int64) error { return injectedTrunc }

		*now = now.Add(time.Minute)
		_, err := store.ApproveKind("ci_retry", prop.KindSHA256, "cli")
		if !errors.Is(err, injectedSync) || !errors.Is(err, injectedTrunc) {
			t.Fatalf("ApproveKind err = %v, want both sync and truncate errors", err)
		}
		// Because the kind approval record remains in the log, kind and rule files must stay on disk (no ErrKindNotFound).
		kinds, err := store.LoadKinds()
		if err != nil {
			t.Fatalf("LoadKinds: %v", err)
		}
		if len(kinds) != 1 || kinds[0].State != StateActive || kinds[0].SHA256 != prop.KindSHA256 {
			t.Fatalf("kind drifted from log (expected StateActive): %+v", kinds)
		}
		rulePath := filepath.Join(store.Dir, "alpha", "10.md")
		if _, err := os.Stat(rulePath); err != nil {
			t.Fatalf("first rule file missing: %v", err)
		}
	})
}

func TestPostTruncateSyncFailurePreservesFiles(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, initialErr, postSyncErr error)
	}{
		{
			name: "post-truncate file sync failure",
			setup: func(t *testing.T, initialErr, postSyncErr error) {
				origDirSync := appendDirSyncFn
				origFileSync := appendFileSyncFn
				t.Cleanup(func() {
					appendDirSyncFn = origDirSync
					appendFileSyncFn = origFileSync
				})
				var dirCalls, fileCalls int
				appendDirSyncFn = func(fd int) error {
					dirCalls++
					if dirCalls == 1 {
						return initialErr
					}
					return origDirSync(fd)
				}
				appendFileSyncFn = func(f *os.File) error {
					fileCalls++
					if fileCalls == 2 {
						return postSyncErr
					}
					return origFileSync(f)
				}
			},
		},
		{
			name: "post-truncate dir sync failure",
			setup: func(t *testing.T, initialErr, postSyncErr error) {
				origDirSync := appendDirSyncFn
				t.Cleanup(func() { appendDirSyncFn = origDirSync })
				var dirCalls int
				appendDirSyncFn = func(fd int) error {
					dirCalls++
					switch dirCalls {
					case 1:
						return initialErr
					case 2:
						return postSyncErr
					default:
						return origDirSync(fd)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/tracked append returns logClean=false", func(t *testing.T) {
			store, _ := newClockStore(t)
			injectedInitial := errors.New("injected initial dir sync error")
			injectedPost := errors.New("injected post-truncate sync error")
			tc.setup(t, injectedInitial, injectedPost)

			var (
				logClean  bool
				appendErr error
			)
			err := store.withWriteLock(func(dirFD int, base string) error {
				logClean, appendErr = appendJSONLineTrackedAt(dirFD, base, map[string]string{"k": "v"})
				return nil
			})
			if err != nil {
				t.Fatalf("withWriteLock: %v", err)
			}
			if logClean {
				t.Fatal("appendJSONLineTrackedAt returned logClean=true on post-truncate sync failure, want false")
			}
			if !errors.Is(appendErr, injectedInitial) || !errors.Is(appendErr, injectedPost) {
				t.Fatalf("appendJSONLineTrackedAt err = %v, want both %v and %v", appendErr, injectedInitial, injectedPost)
			}
		})

		t.Run(tc.name+"/ApproveProposal preserves rule file", func(t *testing.T) {
			store, now := newClockStore(t)
			v1 := validRuleText("work_order", "Merge after review", "Oryginalny zakres reguły.")
			v2 := validRuleText("work_order", "Merge after review", "Zawężony zakres reguły po poprawce.")
			rulePath := writeRuleFile(t, store.Dir, "alpha", "1.md", v1)
			if _, err := store.Approve("alpha", 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
				t.Fatalf("Approve v1: %v", err)
			}
			*now = now.Add(time.Minute)
			prop, err := store.ProposeRevision(RevisionProposal{
				Scope:        "alpha",
				Number:       1,
				Direction:    DirectionNarrow,
				ProposedText: v2,
				DecisionRef:  "alpha:42",
				WhyNot:       "Za szeroki zakres",
			})
			if err != nil {
				t.Fatalf("ProposeRevision: %v", err)
			}

			injectedInitial := errors.New("injected initial dir sync error")
			injectedPost := errors.New("injected post-truncate sync error")
			tc.setup(t, injectedInitial, injectedPost)

			*now = now.Add(time.Minute)
			_, err = store.ApproveProposal("alpha", 1, prop.ProposedSHA256, "cli")
			if !errors.Is(err, injectedInitial) || !errors.Is(err, injectedPost) {
				t.Fatalf("ApproveProposal err = %v, want both %v and %v", err, injectedInitial, injectedPost)
			}
			got, err := os.ReadFile(rulePath)
			if err != nil || string(got) != v2 {
				t.Fatalf("rule file = %q, %v; want v2 preserved when truncate durability is uncertain", string(got), err)
			}
		})

		t.Run(tc.name+"/ApproveKind preserves kind and rule files", func(t *testing.T) {
			store, now := newClockStore(t)
			proposed := validKindText("ci_retry", "alpha", "Ponowienie CI", "Tylko timeouty CI.")
			prop, err := store.ProposeKind(kindProposal(proposed))
			if err != nil {
				t.Fatalf("ProposeKind: %v", err)
			}

			injectedInitial := errors.New("injected initial dir sync error")
			injectedPost := errors.New("injected post-truncate sync error")
			tc.setup(t, injectedInitial, injectedPost)

			*now = now.Add(time.Minute)
			_, err = store.ApproveKind("ci_retry", prop.KindSHA256, "cli")
			if !errors.Is(err, injectedInitial) || !errors.Is(err, injectedPost) {
				t.Fatalf("ApproveKind err = %v, want both %v and %v", err, injectedInitial, injectedPost)
			}
			kindPath := filepath.Join(store.KindsDir(), "ci_retry.md")
			rulePath := filepath.Join(store.Dir, "alpha", "10.md")
			if got, err := os.ReadFile(kindPath); err != nil || string(got) != prop.KindText {
				t.Fatalf("kind file = %q, %v; want preserved on disk", string(got), err)
			}
			if got, err := os.ReadFile(rulePath); err != nil || string(got) != prop.RuleText {
				t.Fatalf("rule file = %q, %v; want preserved on disk", string(got), err)
			}
		})
	}
}
