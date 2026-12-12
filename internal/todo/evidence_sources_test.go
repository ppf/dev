package todo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
)

func TestCheckJournalSources(t *testing.T) {
	alpha, enable := botProjectFixture(t, "alpha")
	enable(false)
	if _, err := alpha.Add(Item{Text: "Draft?", Options: []string{"Save", "Ask"}, Type: "draft"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	stateDir, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir, "openbot", "beta")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckJournalSources(); err != nil {
		t.Fatalf("a bound journal and a folder without one: %v", err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("source", "other-server-boss-beta.json")
	if err := CheckJournalSources(); err != nil {
		t.Fatalf("another tmux server's journal: %v", err)
	}
	refused := func(what string) {
		t.Helper()
		if err := CheckJournalSources(); err == nil || !strings.Contains(err.Error(), `"beta"`) {
			t.Errorf("%s = %v, want an error naming beta", what, err)
		}
	}
	for what, source := range map[string]string{
		"an empty source":          "",
		"a trailing newline":       "other-server-boss-beta.json\n",
		"a truncated source":       "other-server-boss-beta.j",
		"another project's source": "other-server-boss-gamma.json",
		"no server":                "-boss-beta.json",
	} {
		write("source", source)
		refused(what)
	}
	if err := CheckJournalSources("alpha"); err != nil {
		t.Errorf("alpha alone, beta's source broken: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "source")); err != nil {
		t.Fatal(err)
	}
	write("events.jsonl", "{}\n")
	refused("rows without a source")
	if err := CheckJournalSources("alpha", "beta"); err == nil {
		t.Error("a listed project's rows without a source passed")
	}
}
