package channels

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
)

func clearAgentEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDECODE", "")
	t.Setenv(agent.MarkerEnv, "")
	t.Setenv("OPENBOT_AGENT_PROCESS", "")
	t.Setenv("DEV_BOT_PROCESS", "")
	for _, k := range agent.ToolMarkers {
		t.Setenv(k, "")
	}
}

func writeProjectsTOML(t *testing.T, dir, content string) string {
	t.Helper()
	p := filepath.Join(dir, "projects.toml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestApprovalLifecycleAndCheckMinutesStability(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()

	v1 := `
[[project]]
name = "vitay"
path = "/vitay"
drafts = "własna skrzynka"
check_minutes = 30

[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sources = ["INBOX"]
sender_domains = ["orlen.pl"]
never_accounts = ["ORLEN"]
check = "maile z domeny orlen.pl"
never = "skrzynka ORLEN"
`
	cfgPath := writeProjectsTOML(t, tmp, v1)
	approvalsPath := filepath.Join(tmp, "state", "channels", "approvals.jsonl")
	now := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	store := NewStore(cfgPath, approvalsPath, nil)
	store.Now = func() time.Time { return now }

	// 1. Starts OFF (waiting).
	e, err := store.Find("vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("Find initial: %v", err)
	}
	if e.State != StateWaiting || e.Usable() || e.CheckMinutes != 30 {
		t.Fatalf("initial entry = %+v", e)
	}

	// 2. Approve -> active, permissions 0700 dir / 0600 file.
	rec, err := store.Approve("vitay", "orlen-mail", e.SHA256, "cli")
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if rec.Action != ActionApprove || rec.SHA256 != e.SHA256 {
		t.Fatalf("Approve record = %+v", rec)
	}
	if info, err := os.Stat(filepath.Dir(approvalsPath)); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, %v; want 0700", info.Mode().Perm(), err)
	}
	if info, err := os.Stat(approvalsPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}

	e, err = store.Find("vitay", "orlen-mail")
	if err != nil || e.State != StateActive || !e.Usable() {
		t.Fatalf("after approve: %+v, %v", e, err)
	}
	// Duplicate approve is rejected.
	if _, err := store.Approve("vitay", "orlen-mail", e.SHA256, "cli"); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("duplicate approve err = %v, want ErrAlreadyApproved", err)
	}

	// 3. Changing check_minutes and drafts does NOT invalidate approval.
	v1Tuned := strings.Replace(v1, "check_minutes = 30", "check_minutes = 15", 1)
	v1Tuned = strings.Replace(v1Tuned, `drafts = "własna skrzynka"`, `drafts = "inne miejsce"`, 1)
	writeProjectsTOML(t, tmp, v1Tuned)
	e, err = store.Find("vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("Find after check_minutes change: %v", err)
	}
	if e.State != StateActive || !e.Usable() || e.CheckMinutes != 15 {
		t.Fatalf("check_minutes change invalidated channel: state=%s check_minutes=%d", e.State, e.CheckMinutes)
	}

	// 4. Changing any channel scope/filter field MUST invalidate approval -> changed.
	v2 := strings.Replace(v1Tuned, `sender_domains = ["orlen.pl"]`, `sender_domains = ["orlen.pl", "extra.pl"]`, 1)
	writeProjectsTOML(t, tmp, v2)
	e, err = store.Find("vitay", "orlen-mail")
	if err != nil {
		t.Fatalf("Find after scope change: %v", err)
	}
	if e.State != StateChanged || e.Usable() {
		t.Fatalf("after scope change: state=%s usable=%v, want changed/false", e.State, e.Usable())
	}
	diff := DiffSnapshots(e.ApprovedSnapshot, e.Snapshot)
	if !strings.Contains(diff, `"extra.pl"`) {
		t.Errorf("DiffSnapshots missing change:\n%s", diff)
	}

	// Approving with stale hash fails with ErrChanged.
	if _, err := store.Approve("vitay", "orlen-mail", e.ApprovedSHA256, "cli"); !errors.Is(err, ErrChanged) {
		t.Fatalf("approve with stale hash err = %v, want ErrChanged", err)
	}

	// Re-approving with new hash restores active.
	now = now.Add(time.Minute)
	if _, err := store.Approve("vitay", "orlen-mail", e.SHA256, "cli"); err != nil {
		t.Fatalf("re-approve: %v", err)
	}
	e, err = store.Find("vitay", "orlen-mail")
	if err != nil || e.State != StateActive || !e.Usable() {
		t.Fatalf("after re-approve: %+v, %v", e, err)
	}

	// 5. Withdraw -> withdrawn (not usable).
	now = now.Add(time.Minute)
	if _, err := store.Withdraw("vitay", "orlen-mail", e.ApprovedSHA256, "cli"); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	e, err = store.Find("vitay", "orlen-mail")
	if err != nil || e.State != StateWithdrawn || e.Usable() {
		t.Fatalf("after withdraw: %+v, %v", e, err)
	}
	// Second withdraw fails with ErrNotApproved.
	if _, err := store.Withdraw("vitay", "orlen-mail", "", "cli"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("second withdraw err = %v, want ErrNotApproved", err)
	}
}

func TestApprovalProjectBindingInvalidatesMovedChannel(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	tomlA := `
[[project]]
name = "alpha"
path = "/a"
[[project.channel]]
name = "ch1"
type = "fake"
sender_domains = ["example.com"]
`
	cfgPath := writeProjectsTOML(t, tmp, tomlA)
	store := NewStore(cfgPath, filepath.Join(tmp, "channels", "approvals.jsonl"), nil)

	eA, err := store.Find("alpha", "ch1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Approve("alpha", "ch1", eA.SHA256, "cli"); err != nil {
		t.Fatal(err)
	}

	// Identical channel block under a different project must NOT inherit approval and must have a different hash.
	tomlB := strings.Replace(tomlA, `name = "alpha"`, `name = "beta"`, 1)
	writeProjectsTOML(t, tmp, tomlB)
	eB, err := store.Find("beta", "ch1")
	if err != nil {
		t.Fatal(err)
	}
	if eB.State != StateWaiting || eB.Usable() {
		t.Fatalf("moved channel state = %s, want waiting", eB.State)
	}
	if eB.SHA256 == eA.SHA256 {
		t.Fatalf("canonical hash did not bind project name: %s", eB.SHA256)
	}
}

func TestApprovalRefusedInAgent(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	cfgPath := writeProjectsTOML(t, tmp, `
[[project]]
name = "alpha"
path = "/a"
[[project.channel]]
name = "ch1"
type = "fake"
`)
	store := NewStore(cfgPath, filepath.Join(tmp, "channels", "approvals.jsonl"), nil)
	e, err := store.Find("alpha", "ch1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Approve("alpha", "ch1", e.SHA256, "cli"); err != nil {
		t.Fatal(err)
	}

	for _, env := range []struct{ k, v string }{
		{"CLAUDECODE", "1"},
		{agent.MarkerEnv, agent.Codex},
		{agent.MarkerEnv, agent.Agy},
		{"OPENBOT_AGENT_PROCESS", "1"},
		{"DEV_BOT_PROCESS", "1"},
		{"CODEX_THREAD_ID", "01a2880b"},
		{"CODEX_SANDBOX", "seatbelt"},
		{"ANTIGRAVITY_AGENT", "1"},
	} {
		t.Run(env.k+"="+env.v, func(t *testing.T) {
			clearAgentEnv(t)
			t.Setenv(env.k, env.v)
			if _, err := store.Approve("alpha", "ch1", e.SHA256, "cli"); !errors.Is(err, ErrAgentRefused) {
				t.Errorf("Approve in agent err = %v, want ErrAgentRefused", err)
			}
			if _, err := store.Withdraw("alpha", "ch1", e.SHA256, "cli"); !errors.Is(err, ErrAgentRefused) {
				t.Errorf("Withdraw in agent err = %v, want ErrAgentRefused", err)
			}
		})
	}
}

func TestApprovalFailClosedOnDamagedLogAndSymlinks(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	cfgPath := writeProjectsTOML(t, tmp, `
[[project]]
name = "alpha"
path = "/a"
[[project.channel]]
name = "ch1"
type = "fake"
`)

	cases := []struct {
		name  string
		setup func(t *testing.T, approvalsPath string)
	}{
		{
			name: "invalid json",
			setup: func(t *testing.T, p string) {
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("not-json\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "incomplete trailing line",
			setup: func(t *testing.T, p string) {
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(`{"at":"2026-12-08T18:00:00Z"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "orphan withdrawal",
			setup: func(t *testing.T, p string) {
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				snap := `{"project":"alpha","name":"ch1","type":"fake"}`
				sha := SHA256Hex([]byte(snap))
				line := `{"at":"2026-12-08T18:00:00Z","action":"withdraw","project":"alpha","channel":"ch1","sha256":"` + sha + `","snapshot":` + `"` + strings.ReplaceAll(snap, `"`, `\"`) + `","via":"cli"}` + "\n"
				if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink approvals file",
			setup: func(t *testing.T, p string) {
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(filepath.Dir(p), "real.jsonl")
				if err := os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, p); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink channels dir",
			setup: func(t *testing.T, p string) {
				realDir := filepath.Join(t.TempDir(), "real")
				if err := os.MkdirAll(realDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Dir(p)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(realDir, filepath.Dir(p)); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			approvalsPath := filepath.Join(t.TempDir(), "channels", "approvals.jsonl")
			tc.setup(t, approvalsPath)
			store := NewStore(cfgPath, approvalsPath, nil)
			entries, err := store.Load()
			if !errors.Is(err, ErrApprovals) {
				t.Fatalf("Load err = %v, want ErrApprovals", err)
			}
			for _, e := range entries {
				if e.State != StateInvalid || e.Usable() {
					t.Fatalf("fail-closed violated: entry = %+v", e)
				}
			}
		})
	}
}

func TestApprovalConcurrentWrites(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	cfgPath := writeProjectsTOML(t, tmp, `
[[project]]
name = "alpha"
path = "/a"
[[project.channel]]
name = "ch1"
type = "fake"
[[project.channel]]
name = "ch2"
type = "fake"
[[project.channel]]
name = "ch3"
type = "fake"
`)
	store := NewStore(cfgPath, filepath.Join(tmp, "channels", "approvals.jsonl"), nil)
	entries, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, len(entries))
	for _, e := range entries {
		wg.Add(1)
		go func(ent Entry) {
			defer wg.Done()
			_, err := store.Approve(ent.Project, ent.Channel.Name, ent.SHA256, "cli")
			errs <- err
		}(e)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent approve failed: %v", err)
		}
	}

	after, err := store.Load()
	if err != nil {
		t.Fatalf("Load after concurrent writes: %v", err)
	}
	for _, e := range after {
		if e.State != StateActive {
			t.Errorf("channel %s state = %s, want active", e.Channel.Name, e.State)
		}
	}
}

func TestApprovalFailClosedOnCompleteTrailingWithdrawalTruncation(t *testing.T) {
	clearAgentEnv(t)
	tmp := t.TempDir()
	cfgPath := writeProjectsTOML(t, tmp, `
[[project]]
name = "vitay"
path = "/vitay"
[[project.channel]]
name = "orlen-mail"
type = "mail"
account = "Sii"
sender_domains = ["orlen.pl"]
`)
	approvalsPath := filepath.Join(tmp, "channels", "approvals.jsonl")
	headPath := approvalsPath + ".head"
	store := NewStore(cfgPath, approvalsPath, nil)

	e, err := store.Find("vitay", "orlen-mail")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Approve("vitay", "orlen-mail", e.SHA256, "cli"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(headPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("head perm = %v, %v; want 0600", info.Mode().Perm(), err)
	}
	if _, err := store.Withdraw("vitay", "orlen-mail", e.SHA256, "cli"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(approvalsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (approve + withdraw), got %d", len(lines))
	}

	// Remove the complete trailing withdrawal record so the remaining file is syntactically valid
	// and ends with the earlier approval record. Must fail closed instead of reactivating!
	if err := os.WriteFile(approvalsPath, []byte(lines[0]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Load()
	if !errors.Is(err, ErrApprovals) {
		t.Fatalf("Load after trailing withdrawal truncation err = %v, want ErrApprovals", err)
	}
	for _, ent := range entries {
		if ent.State != StateInvalid || ent.Usable() {
			t.Fatalf("truncated withdrawal reactivated channel: %+v", ent)
		}
	}

	// Missing head marker while log exists must also fail closed.
	if err := os.WriteFile(approvalsPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(headPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
		t.Fatalf("Load with missing head err = %v, want ErrApprovals", err)
	}

	// Missing log while head exists must also fail closed.
	if err := os.WriteFile(headPath, []byte(`{"count":2,"size":10,"sha256":"`+SHA256Hex(raw)+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(approvalsPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
		t.Fatalf("Load with missing log + existing head err = %v, want ErrApprovals", err)
	}
}

func TestApprovalInterruptedWriteAndRecovery(t *testing.T) {
	clearAgentEnv(t)
	cfgBody := `
[[project]]
name = "vitay"
path = "/vitay"
[[project.channel]]
name = "ch-a"
type = "fake"
[[project.channel]]
name = "ch-b"
type = "fake"
`

	t.Run("interrupted withdrawal fails closed on read, recovers on Withdraw or Recover without losing withdrawal", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeProjectsTOML(t, tmp, cfgBody)
		approvalsPath := filepath.Join(tmp, "channels", "approvals.jsonl")
		headPath := approvalsPath + ".head"
		store := NewStore(cfgPath, approvalsPath, nil)

		eA, err := store.Find("vitay", "ch-a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		headBeforeWithdraw, err := os.ReadFile(headPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Withdraw("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		// Simulate crash right after syncing the withdraw record, before updating approvals.jsonl.head.
		if err := os.WriteFile(headPath, headBeforeWithdraw, 0o600); err != nil {
			t.Fatal(err)
		}

		// Read and Approve remain strictly fail-closed.
		entries, err := store.Load()
		if !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load after interrupted withdraw err = %v, want ErrApprovals", err)
		}
		for _, e := range entries {
			if e.Usable() || e.State != StateInvalid {
				t.Fatalf("expected invalid/unusable entry during mismatch, got %+v", e)
			}
		}
		if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Approve during interrupted withdraw err = %v, want ErrApprovals", err)
		}

		// Re-running Withdraw seals .head forward and preserves the withdrawal.
		if _, err := store.Withdraw("vitay", "ch-a", "", "cli"); err != nil {
			t.Fatalf("Withdraw after interrupted withdraw: %v", err)
		}
		after, err := store.Find("vitay", "ch-a")
		if err != nil || after.State != StateWithdrawn || after.Usable() {
			t.Fatalf("after Withdraw recovery: %+v, %v; want withdrawn", after, err)
		}
		// Journal is now unlocked for future approvals.
		if _, err := store.Approve("vitay", "ch-a", after.SHA256, "cli"); err != nil {
			t.Fatalf("future Approve after recovery failed: %v", err)
		}
	})

	t.Run("interrupted approval fails closed on read and Recover withdraws uncommitted approval while preserving committed state", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeProjectsTOML(t, tmp, cfgBody)
		approvalsPath := filepath.Join(tmp, "channels", "approvals.jsonl")
		headPath := approvalsPath + ".head"
		store := NewStore(cfgPath, approvalsPath, nil)

		eA, _ := store.Find("vitay", "ch-a")
		eB, _ := store.Find("vitay", "ch-b")
		if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		headAfterA, err := os.ReadFile(headPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Approve("vitay", "ch-b", eB.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		// Simulate crash right after appending ch-b approval, before updating .head.
		if err := os.WriteFile(headPath, headAfterA, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load after interrupted approve err = %v, want ErrApprovals", err)
		}
		res, err := store.Recover("cli-recover")
		if err != nil {
			t.Fatalf("Recover: %v", err)
		}
		if res.Action != RecoverWithdrewPending || res.Withdrawn != 1 {
			t.Fatalf("Recover result = %+v, want withdrew_pending(1)", res)
		}
		afterA, err := store.Find("vitay", "ch-a")
		if err != nil || afterA.State != StateActive {
			t.Fatalf("committed ch-a state = %+v, %v; want active", afterA, err)
		}
		afterB, err := store.Find("vitay", "ch-b")
		if err != nil || afterB.State != StateWithdrawn || afterB.Usable() {
			t.Fatalf("uncommitted ch-b state = %+v, %v; want withdrawn", afterB, err)
		}
	})

	t.Run("pre-fix journal without head fails closed on read and Recover withdraws unverified approvals", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeProjectsTOML(t, tmp, cfgBody)
		approvalsPath := filepath.Join(tmp, "channels", "approvals.jsonl")
		headPath := approvalsPath + ".head"
		store := NewStore(cfgPath, approvalsPath, nil)

		eA, _ := store.Find("vitay", "ch-a")
		eB, _ := store.Find("vitay", "ch-b")
		if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Approve("vitay", "ch-b", eB.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Withdraw("vitay", "ch-b", eB.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		// Remove .head to simulate a pre-fix journal.
		if err := os.Remove(headPath); err != nil {
			t.Fatal(err)
		}

		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("pre-fix log without head must fail closed: %v", err)
		}
		res, err := store.Recover("cli-recover")
		if err != nil {
			t.Fatalf("Recover pre-fix journal: %v", err)
		}
		if res.Action != RecoverWithdrewPending || res.Withdrawn != 1 {
			t.Fatalf("Recover pre-fix result = %+v, want withdrew_pending(1)", res)
		}
		afterA, err := store.Find("vitay", "ch-a")
		if err != nil || afterA.State != StateWithdrawn || afterA.Usable() {
			t.Fatalf("pre-fix ch-a should be withdrawn after recover: %+v, %v", afterA, err)
		}
		afterB, err := store.Find("vitay", "ch-b")
		if err != nil || afterB.State != StateWithdrawn || afterB.Usable() {
			t.Fatalf("pre-fix ch-b withdrawal must be preserved: %+v, %v", afterB, err)
		}
	})

	t.Run("truncated withdrawal archived by Recover without reactivating channel", func(t *testing.T) {
		tmp := t.TempDir()
		cfgPath := writeProjectsTOML(t, tmp, cfgBody)
		approvalsPath := filepath.Join(tmp, "channels", "approvals.jsonl")
		store := NewStore(cfgPath, approvalsPath, nil)

		eA, _ := store.Find("vitay", "ch-a")
		if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Withdraw("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(approvalsPath)
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if err := os.WriteFile(approvalsPath, []byte(lines[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Agent cannot call Recover.
		t.Setenv("CLAUDECODE", "1")
		if _, err := store.Recover("cli-recover"); !errors.Is(err, ErrAgentRefused) {
			t.Fatalf("agent Recover err = %v, want ErrAgentRefused", err)
		}
		t.Setenv("CLAUDECODE", "")

		res, err := store.Recover("cli-recover")
		if err != nil {
			t.Fatalf("Recover truncated log: %v", err)
		}
		if res.Action != RecoverArchivedDamaged || len(res.Archived) != 2 {
			t.Fatalf("Recover truncated result = %+v, want archived_damaged(2)", res)
		}
		afterA, err := store.Find("vitay", "ch-a")
		if err != nil || afterA.State != StateWaiting || afterA.Usable() {
			t.Fatalf("truncated withdrawal must leave ch-a waiting (never active): %+v, %v", afterA, err)
		}
	})

	t.Run("head count disagreeing with verified prefix is rejected by Withdraw and archived by Recover", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			setupTail func(t *testing.T, store *Store, eA, eB Entry, headPath string)
		}{
			{
				// Prefix has 1 record (approve ch-a); tail adds approve ch-b + withdraw ch-a;
				// head.Count is inflated to 2 so naive indexing would skip uncommitted approve ch-b.
				name: "inflated head count hides uncommitted approval",
				setupTail: func(t *testing.T, store *Store, eA, eB Entry, headPath string) {
					if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
						t.Fatal(err)
					}
					prefixRaw, err := os.ReadFile(store.ApprovalsPath)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := store.Approve("vitay", "ch-b", eB.SHA256, "cli"); err != nil {
						t.Fatal(err)
					}
					if _, err := store.Withdraw("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
						t.Fatal(err)
					}
					badHead := `{"count":2,"size":` + strconv.Itoa(len(prefixRaw)) + `,"sha256":"` + SHA256Hex(prefixRaw) + `"}` + "\n"
					if err := os.WriteFile(headPath, []byte(badHead), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				// Prefix has 2 records (approve ch-a + approve ch-b); tail adds withdraw ch-b;
				// head.Count is deflated to 1 so naive indexing would treat committed ch-b as uncommitted.
				name: "deflated head count disagrees with prefix",
				setupTail: func(t *testing.T, store *Store, eA, eB Entry, headPath string) {
					if _, err := store.Approve("vitay", "ch-a", eA.SHA256, "cli"); err != nil {
						t.Fatal(err)
					}
					if _, err := store.Approve("vitay", "ch-b", eB.SHA256, "cli"); err != nil {
						t.Fatal(err)
					}
					prefixRaw, err := os.ReadFile(store.ApprovalsPath)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := store.Withdraw("vitay", "ch-b", eB.SHA256, "cli"); err != nil {
						t.Fatal(err)
					}
					badHead := `{"count":1,"size":` + strconv.Itoa(len(prefixRaw)) + `,"sha256":"` + SHA256Hex(prefixRaw) + `"}` + "\n"
					if err := os.WriteFile(headPath, []byte(badHead), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				cfgPath := writeProjectsTOML(t, tmp, cfgBody)
				approvalsPath := filepath.Join(tmp, "channels", "approvals.jsonl")
				headPath := approvalsPath + ".head"
				store := NewStore(cfgPath, approvalsPath, nil)

				eA, _ := store.Find("vitay", "ch-a")
				eB, _ := store.Find("vitay", "ch-b")
				tc.setupTail(t, store, eA, eB, headPath)

				// Withdraw must NOT auto-seal a head whose count disagrees with its prefix.
				if _, err := store.Withdraw("vitay", "ch-a", "", "cli"); !errors.Is(err, ErrApprovals) {
					t.Fatalf("Withdraw with inconsistent head count err = %v, want ErrApprovals", err)
				}
				// Recover must archive the damaged pair instead of sealing an uncommitted approval.
				res, err := store.Recover("cli-recover")
				if err != nil {
					t.Fatalf("Recover: %v", err)
				}
				if res.Action != RecoverArchivedDamaged || len(res.Archived) != 2 {
					t.Fatalf("Recover result = %+v, want archived_damaged(2)", res)
				}
				for _, ch := range []string{"ch-a", "ch-b"} {
					ent, err := store.Find("vitay", ch)
					if err != nil || ent.State != StateWaiting || ent.Usable() {
						t.Fatalf("after damaged-count recovery %s = %+v, %v; want waiting", ch, ent, err)
					}
				}
			})
		}
	})
}
