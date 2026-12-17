package rules

import (
	"errors"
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
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission bits")
	}

	t.Run("new file removed", func(t *testing.T) {
		root := t.TempDir()
		rb, err := writeFileInSubdirSafe(root, "alpha", "1.md", []byte("new-content"), true)
		if err != nil {
			t.Fatalf("writeFileInSubdirSafe new: %v", err)
		}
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
		root := t.TempDir()
		rbNew, err := writeFileInSubdirSafe(root, "alpha", "3.md", []byte("temp"), true)
		if err != nil {
			t.Fatalf("writeFileInSubdirSafe new: %v", err)
		}
		pOld := filepath.Join(root, "alpha", "4.md")
		if err := os.WriteFile(pOld, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		rbOld, err := writeFileInSubdirSafe(root, "alpha", "4.md", []byte("new"), false)
		if err != nil {
			t.Fatalf("writeFileInSubdirSafe overwrite: %v", err)
		}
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
		rbRestore := fileRollback{root: root, subdir: "alpha", fname: "5.md", existed: true, data: []byte("old"), mode: 0o600}
		if err := rbRestore.rollback(); err == nil {
			t.Fatal("restore rollback over symlink succeeded")
		}
		rbRemove := fileRollback{root: root, subdir: "alpha", fname: "5.md", existed: false}
		if err := rbRemove.rollback(); err == nil {
			t.Fatal("remove rollback over symlink succeeded")
		}
	})
}
