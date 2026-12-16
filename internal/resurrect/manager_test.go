package resurrect

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/tmux"
)

func TestRefuseCodexManager(t *testing.T) {
	for _, suffix := range []string{"", "\tthread\tfile\tpath\tbad", "\n:boss\tmanager\t0.0\t0.1\tagy"} {
		t.Run(suffix, func(t *testing.T) {
			restoreFixture(t, "manager\tmanager\t\n:boss\tmanager\t0.0\t0.1\tcodex"+suffix+"\n:started_with\tmanager\tmodel\thigh\n")
			f := &fakeServer{replies: map[string]any{"show-option -gv default-shell": "/bin/sh\n", "has-session -t =manager": ""}}
			err := Restore(f.client())
			calls := strings.Join(f.calls, "\n")
			if err == nil || !strings.Contains(calls, "@dev_resurrect_warnings manager:") || strings.Contains(calls, "-t =manager:") {
				t.Fatalf("restore %v, calls %s", err, calls)
			}
		})
	}
}

func TestManagerThreadHome(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	const id = "019b237a-1111-7777-8222-333333333333"
	const row = `{"type":"session_meta","payload":{"id":"` + id + `","cwd":"/manager"}}`
	name := "rollout-example-" + id + ".jsonl"
	t.Setenv("XDG_STATE_HOME", home)
	profile, err := managerhome.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(profile, "sessions")
	b := bossEntry{CodexThread: id, CodexFile: filepath.Join(root, name), CodexPath: "/manager"}
	writeFile(t, b.CodexFile, row+"\n")
	for _, bad := range []string{"", home} {
		if err := verifyManagerThread(b, bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	if err := verifyManagerThread(b, profile); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "elsewhere", name)
	writeFile(t, outside, row+"\n")
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "directory-"+id+".jsonl")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{outside, filepath.Join(root, "link", name), directory} {
		b.CodexFile = file
		if err := verifyManagerThread(b, profile); err == nil {
			t.Errorf("accepted %s", file)
		}
	}
}

func TestManagerSidebarReplacement(t *testing.T) {
	for replacement, pid := range map[string]string{"%9": "42", "%1": "77"} {
		f := &fakeServer{replies: map[string]any{
			"display-message -t =$1:0.0 -p #{pane_current_command}" + tmux.Sep + "#{pane_id}":                            "bash" + tmux.Sep + replacement,
			"display-message -t =$1: -p #{window_index}":                                                                 "0",
			"display-message -t =$1:0 -p #{pane_id}":                                                                     "%2",
			"display-message -t =$1:0.0 -p #{pane_id}" + tmux.Sep + "#{pane_pid}" + tmux.Sep + "#{pane_current_command}": replacement + tmux.Sep + pid + tmux.Sep + "bash",
		}}
		err := rebuildSidebar(f.client(), entry{Session: "$1", Pos: "0.0"}, "bash", shellIdentity{id: "%1", pid: "42"})
		if err == nil || !strings.Contains(err.Error(), "sidebar shell changed") || strings.Contains(strings.Join(f.calls, "\n"), "kill-pane") {
			t.Errorf("replacement %s: %v, %q", replacement, err, f.calls)
		}
	}
}
