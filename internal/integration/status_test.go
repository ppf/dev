//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/todo"
)

// dev status on a real server: an ordinary day, a quiet one and one with something overdue, each total as
// dev todo --all --waiting counts it, and nothing closed or noted by reading.
func TestStatus(t *testing.T) {
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state, bin := filepath.Join(tmp, "state"), filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Never the real ones: they would ask for the account's limits
	for _, name := range []string{"codex", "agy", "gh"} {
		writeFile(t, filepath.Join(bin, name), "#!/bin/sh\nexit 1\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"XDG_STATE_HOME=" + state, "XDG_CONFIG_HOME=" + filepath.Join(tmp, "config"), "PATH=" + bin + ":" + os.Getenv("PATH")}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "config"))
	s := newServer(t, "set -g base-index 1\n", env...)
	claude := sleeper(t, "claude")
	since := time.Now().Add(-5 * time.Minute)
	start := func(name, by, agentState string, boss bool) {
		s.T("new-session", "-d", "-x", "100", "-y", "20", "-s", name, claude+" 600")
		target := "=" + name + ":"
		if boss {
			s.T("set-option", "-t", target, "@dev_herd", "1")
			s.T("set-option", "-p", "-t", target, "@dev_boss_pane", "coordinator")
		}
		if by != "" {
			s.T("set-option", "-t", target, "@dev_started_by", by)
		}
		s.T("set-option", "-t", target, "@dev_model", "opus", ";", "set-option", "-t", target, "@dev_effort", "medium")
		for k, v := range map[string]string{"@agent_state": agentState, "@agent_cmd": "claude", "@agent_since": strconv.FormatInt(since.Unix(), 10),
			"@agent_prompts": "1", "@agent_background": "0"} {
			s.T("set-option", "-p", "-t", target, k, v)
		}
	}
	dev := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(devBin, args...)
		cmd.Env = s.scriptEnv(env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("dev %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	store := func(project string) todo.Store {
		t.Helper()
		st, err := todo.BotStore(project, s.socketPath())
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	add := func(st todo.Store, it todo.Item) int {
		t.Helper()
		id, err := st.Add(it, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	has := func(name, out string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("❌ %s: no %q in\n%s", name, want, out)
			}
		}
	}

	start("manager", "", "idle", true)
	start("boss-blog", "manager", "idle", true)
	start("boss-sklep", "manager", "idle", true)
	start("blog-szablony", "boss-blog", "working", false)
	blog, sklep, kurs := store("blog"), store("sklep"), store("kurs")
	work := add(blog, todo.Item{Text: "Szablony", On: "blog-szablony", Session: &todo.Session{ID: "blog-szablony", Name: "blog-szablony"}})
	ask := add(blog, todo.Item{Text: "Czy wysłać biuletyn?", Options: []string{"Tak", "Nie"}})
	add(sklep, todo.Item{Text: "Zrób eksport", On: todo.Boss})
	add(sklep, todo.Item{Text: "Odłożone: raport", On: todo.Boss})
	add(kurs, todo.Item{Text: "Plan", On: todo.Boss})
	at := strings.TrimPrefix(since.Format("15:04"), "0")
	if since.Day() != time.Now().Day() {
		at = "wczoraj " + at
	}

	out := dev("status")
	has("ordinary day", out, "czeka na Ciebie: 1 (1 decyzja)", "  decyzja  boss-blog #"+strconv.Itoa(ask)+"  Czy wysłać biuletyn?\n",
		"boss-blog   workerzy pracują: 1\n", "blog-szablony  pracuje od "+at+"  #"+strconv.Itoa(work)+" Szablony, opus medium\n",
		"boss-sklep  bezczynny od "+at+" · otwarty, bo ", "\n              1 własna nieodłożona pozycja\n",
		"Zamknięci z otwartymi pozycjami: boss-kurs (1). Nic na dziś.\n")
	waits := func(want string) {
		t.Helper()
		if waiting := dev("todo", "--all", "--waiting"); !strings.HasPrefix(waiting, want+"\n") {
			t.Errorf("❌ want %s: %s", want, waiting)
		}
	}
	waits("Czeka na Ciebie: 1")

	if err := blog.Done([]int{work, ask}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.T("kill-session", "-t", "=blog-szablony")
	has("quiet day", dev("status"), "nic na Ciebie nie czeka\n", "Spokojnie: manager, boss-blog i boss-sklep bezczynni, nikt nie pracuje.\n", "boss-sklep: otwarty, bo ")
	waits("Nic na Ciebie nie czeka.")

	late := add(kurs, todo.Item{Text: "Zatwierdź program", Until: time.Now().Add(time.Second).Unix()})
	time.Sleep(1100 * time.Millisecond)
	has("something overdue", dev("status"), "czeka na Ciebie: 1 (1 po terminie)", "boss-kurs #"+strconv.Itoa(late)+"  Zatwierdź program (boss zamknięty)\n")
	waits("Czeka na Ciebie: 1")

	if n := strings.Count(s.T("list-sessions"), "\n") + 1; n != 3 {
		t.Errorf("❌ %d sessions left, want 3", n)
	}
	for _, name := range []string{"close-list.json", "close-list.jsonl"} {
		if _, err := os.Stat(filepath.Join(state, "dev", name)); !os.IsNotExist(err) {
			t.Errorf("❌ dev status wrote %s (%v)", name, err)
		}
	}
	if notes, _ := filepath.Glob(filepath.Join(state, "dev", "inbox", "*.json")); len(notes) > 0 {
		t.Errorf("❌ dev status left notes: %q", notes)
	}
}
