package routines

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"golang.org/x/sys/unix"
)

var approvalMarkers = append([]string{"CLAUDECODE", agent.MarkerEnv, agent.CodexManagerEnv, agent.OpenBotMarkerEnv, agent.BotMarkerEnv}, agent.ToolMarkers...)

func TestApproval(t *testing.T) {
	for _, key := range approvalMarkers {
		t.Setenv(key, "")
	}
	s := Store{ConfigPath: filepath.Join(t.TempDir(), "routines.toml"), StateDir: t.TempDir()}
	data, err := os.ReadFile("testdata/thursday.toml")
	if err != nil {
		t.Fatal(err)
	}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(s.ConfigPath, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	get := func(state string) Entry {
		t.Helper()
		e, err := s.Find("thursday")
		if err != nil || e.State != state || e.Usable() != (state == "approved") {
			t.Fatalf("expected %s, got %s: %v", state, e.State, err)
		}
		return e
	}
	original := string(data)
	write(original)
	shown := get("waiting")
	write(strings.Replace(original, "500", "501", 1))
	if s.Approve(shown) == nil {
		t.Fatal("approved stale prompt")
	}
	write(original)
	if err := s.Approve(shown); err != nil {
		t.Fatal(err)
	}
	write(original + "\n# comment\n" + strings.Replace(original, "thursday", "another", 1))
	get("approved")
	write(original + "effort = \"high\"\n")
	get("changed")
	for field, changed := range map[string]string{
		"Thu": "Fri", "09:00": "09:01", "opus": "sonnet", "500": "501",
		"Report": "List", "Ask": "Tell", "claude": "agy",
	} {
		write(strings.ReplaceAll(original, field, changed))
		get("changed")
	}
	edited := strings.ReplaceAll(original, "claude", "agy")
	write(edited)
	pending := get("changed")
	write("[broken")
	if err := s.Withdraw("thursday"); err != nil {
		t.Fatal(err)
	}
	write(edited)
	if s.Approve(pending) == nil {
		t.Fatal("stale prompt undid withdrawal")
	}
	write(original)
	if err := s.Approve(get("withdrawn")); err != nil {
		t.Fatal(err)
	}
	get("approved")
	path := filepath.Join(s.StateDir, approvals)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "false", "true", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if entries, err := s.List(); err == nil || len(entries) != 0 {
		t.Fatal("trusted damaged state")
	}
}

func TestApprovalGolden(t *testing.T) {
	s := Store{ConfigPath: "testdata/thursday.toml", StateDir: "testdata"}
	if e, err := s.Find("thursday"); err != nil || e.State != "approved" {
		t.Fatalf("stored approval: %s, %v", e.State, err)
	}
}

func testStore(t *testing.T) (Store, Entry) {
	t.Helper()
	for _, key := range approvalMarkers {
		t.Setenv(key, "")
	}
	s := Store{ConfigPath: "testdata/thursday.toml", StateDir: t.TempDir()}
	e, err := s.Find("thursday")
	if err != nil {
		t.Fatal(err)
	}
	return s, e
}

func TestApprovalBindsDestination(t *testing.T) {
	_, e := testStore(t)
	for _, field := range []string{"project", "target"} {
		d := e.Definition
		if field == "project" {
			d.Project = "demo"
		} else {
			d.Target = "boss-demo"
		}
		if d.SHA256() == e.SHA256() {
			t.Errorf("hash ignores %s", field)
		}
	}
}

func TestApprovalMarkers(t *testing.T) {
	s, e := testStore(t)
	for _, key := range approvalMarkers {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "1")
			for _, err := range []error{s.Approve(e), s.Withdraw(e.ID)} {
				if err == nil || !strings.Contains(err.Error(), "agent session") {
					t.Fatalf("marker ignored: %v", err)
				}
			}
		})
	}
}

func TestApprovalConcurrent(t *testing.T) {
	s, _ := testStore(t)
	data, err := os.ReadFile(s.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var config strings.Builder
	for i := range 12 {
		config.WriteString(strings.Replace(string(data), "thursday", fmt.Sprintf("job%d", i), 1))
	}
	s.ConfigPath = filepath.Join(t.TempDir(), "routines.toml")
	if err := os.WriteFile(s.ConfigPath, []byte(config.String()), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := s.List()
	if err != nil || len(entries) != 12 {
		t.Fatalf("list: %v, %d", err, len(entries))
	}
	results := make(chan error, len(entries))
	start := make(chan struct{})
	for _, e := range entries {
		go func() { <-start; results <- s.Approve(e) }()
	}
	close(start)
	for range entries {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	for _, e := range entries {
		if current, err := s.Find(e.ID); err != nil || current.State != "approved" {
			t.Errorf("lost %s: %v", e.ID, err)
		}
	}
}

func TestApprovalDamagedUpdate(t *testing.T) {
	s, e := testStore(t)
	path := filepath.Join(s.StateDir, approvals)
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{s.Approve(e), s.Withdraw(e.ID)} {
		if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "waiting") {
			t.Errorf("missing recovery details: %v", err)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "broken" {
		t.Fatalf("overwrote journal: %v", err)
	}
}

func TestApprovalFileType(t *testing.T) {
	for _, kind := range []string{"symlink", "nonregular"} {
		t.Run(kind, func(t *testing.T) {
			s, e := testStore(t)
			path := filepath.Join(s.StateDir, approvals)
			if kind == "symlink" {
				src, err := filepath.Abs("testdata/approvals.json")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(src, path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			if entries, err := s.List(); err == nil || len(entries) != 0 || !strings.Contains(err.Error(), path) {
				t.Fatalf("file type: %v", err)
			} else if kind == "nonregular" && !strings.Contains(err.Error(), "regular file") {
				t.Fatalf("missing regular file check: %v", err)
			}
			if s.Approve(e) == nil {
				t.Fatal("overwrote invalid file")
			}
		})
	}
}

func TestApprovalStateDirSymlink(t *testing.T) {
	s, e := testStore(t)
	if err := s.Approve(e); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(s.StateDir, link); err != nil {
		t.Fatal(err)
	}
	linked := Store{ConfigPath: s.ConfigPath, StateDir: link}
	if entries, err := linked.List(); err == nil || len(entries) != 0 {
		t.Error("read through state directory symlink")
	}
	if err := linked.Withdraw(e.ID); err == nil {
		t.Error("wrote through state directory symlink")
	}
	if current, err := s.Find(e.ID); err != nil || !current.Usable() {
		t.Fatalf("original state changed: %v", err)
	}
}

func TestApprovalSnapshotIntegrity(t *testing.T) {
	s, e := testStore(t)
	for _, field := range []string{"text", "id"} {
		t.Run(field, func(t *testing.T) {
			d := e.Definition
			r := record{ID: d.ID, SHA256: d.SHA256(), Snapshot: &d}
			if field == "text" {
				d.Task += " altered"
			} else {
				d.ID = "different"
				r.SHA256 = d.SHA256()
			}
			j := journal{Records: []record{r}}
			var err error
			j.Checksum, err = j.digest()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(j)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.StateDir, approvals), raw, 0600); err != nil {
				t.Fatal(err)
			}
			if entries, err := s.List(); err == nil || !strings.Contains(err.Error(), "snapshot") || len(entries) != 0 {
				t.Fatalf("trusted mismatched snapshot: %v", err)
			}
		})
	}
}

// Another user's state folder, or another user's file in one's own, approves, switches and logs nothing.
func TestOnlyOwnStateFilesCount(t *testing.T) {
	t.Run("folder", func(t *testing.T) {
		w := newWorld(t)
		_ = w.store.TurnOn()
		w.now = warsaw(t, "2026-12-18 09:00")
		mine := userID
		t.Cleanup(func() { userID = mine })
		userID = func() int { return mine() + 1 }
		if err, _ := w.tick(); err == nil || len(w.inbox) != 0 || len(w.starts) != 0 {
			t.Errorf("a tick: %v, %d delivered", err, len(w.inbox))
		}
		if entries, err := w.store.List(); err == nil {
			t.Errorf("approvals read: %+v", entries)
		}
		if sw, err := w.store.Switch(); err == nil || !sw.Off {
			t.Errorf("switch read: %+v, %v", sw, err)
		}
		if err := w.store.TurnOn(); err == nil {
			t.Error("switch written")
		}
		if f, err := w.store.OpenLog(); err == nil {
			_ = f.Close()
			t.Error("log opened")
		}
	})
	for _, name := range []string{approvals, switchFile, runsFile} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			_ = w.store.TurnOn()
			w.now = warsaw(t, "2026-12-18 09:00")
			w.mustTick()
			dir, err := w.store.openDir()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(dir) }()
			mine := userID
			t.Cleanup(func() { userID = mine })
			userID = func() int { return mine() + 1 }
			if f, err := openOwn(dir, name, unix.O_RDONLY); err == nil || !strings.Contains(err.Error(), "another user") {
				t.Errorf("opened: %v, %v", f, err)
			}
		})
	}
}
