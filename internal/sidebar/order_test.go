package sidebar

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/tmux"
)

func TestSessionName(t *testing.T) {
	if got := SessionName("app", "feature/one/two"); got != "app-feature-one-two" {
		t.Errorf("SessionName = %q", got)
	}
	if got := SessionName("app", ""); got != "app" {
		t.Errorf("SessionName main checkout = %q", got)
	}
}

func TestModelGroup(t *testing.T) {
	for _, tt := range []struct{ name, project, want string }{
		{"app", "", "app"},
		{"app-2", "", "app"},
		{"app-2-3", "", "app-2"},
		{"proj-12-fix", "", "proj"},
		{"a-1b", "", "a"},
		{"app-v1.2", "", "app-v1.2"},
		{"app-feature-x", "", "app-feature-x"},
		{"app-", "", "app-"},
		{"-1", "", ""},
		{"app-2", "web", "web"},
	} {
		if got := Group(tt.name, tt.project); got != tt.want {
			t.Errorf("Group(%q, %q) = %q, want %q", tt.name, tt.project, got, tt.want)
		}
	}
}

func TestModelOrder(t *testing.T) {
	in := []Session{
		{Name: "app2", Group: "app2"},
		{Name: "zeta", Group: "app"},
		{Name: "app-2", Group: "app"},
		{Name: "app", Group: "app"},
		{Name: "App", Group: "App"},
	}
	got := Order(in)
	var names []string
	for _, s := range got {
		names = append(names, s.Name)
	}
	if want := []string{"App", "app", "app-2", "zeta", "app2"}; !slices.Equal(names, want) {
		t.Errorf("Order = %q, want %q", names, want)
	}
	if in[0].Name != "app2" {
		t.Error("Order sorted its argument in place")
	}
}

func TestModelLoadOrder(t *testing.T) {
	c, calls := recorder(func([]string) (string, error) {
		return tmux.FormatRow("web", "", "$web", "", "") + tmux.FormatRow("app-2", "", "$app-2", "", "") + tmux.FormatRow("x", "app", "$x", "", "") + tmux.FormatRow("app", "", "$app", "", ""), nil
	})
	names, err := LoadOrder(c)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app", "app-2", "x", "web"}; !slices.Equal(names, want) {
		t.Errorf("LoadOrder = %q, want %q", names, want)
	}
	if want := []string{"list-sessions", "-F", "#{session_name}\x1f#{@project}\x1f#{session_id}\x1f#{@dev_started_by}\x1f#{@dev_herd}\x1f"}; !slices.Equal((*calls)[0], want) {
		t.Errorf("args = %q, want %q", (*calls)[0], want)
	}
}

func TestOrderNestsWorkers(t *testing.T) {
	in := []Session{
		{Name: "zeta", Group: "zeta", ID: "$1"},
		{Name: "herd-app", Group: "app", ID: "$2"},
		{Name: "app", Group: "app", ID: "$3"},
		{Name: "api-fix", Group: "api", ID: "$4", StartedBy: "$2"},     // another group: moves under its herd
		{Name: "app-fix", Group: "app", ID: "$5", StartedBy: "$2"},     // same group
		{Name: "app-fix-sub", Group: "app", ID: "$6", StartedBy: "$5"}, // a worker's worker
		{Name: "orphan", Group: "orphan", ID: "$7", StartedBy: "$99"},  // starter gone: a plain row
		{Name: "loop-a", Group: "loop", ID: "$8", StartedBy: "$9"},     // a cycle: both flat
		{Name: "loop-b", Group: "loop", ID: "$9", StartedBy: "$8"},
	}
	var got []string
	for _, s := range Order(in) {
		got = append(got, fmt.Sprintf("%s/%s/%d", s.Name, s.Group, s.Depth))
	}
	want := []string{
		"app/app/0", "herd-app/app/0", "api-fix/app/1", "app-fix/app/1", "app-fix-sub/app/2",
		"orphan/orphan/0", "zeta/zeta/0", "loop-a/loop/0", "loop-b/loop/1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Order =\n%q\nwant\n%q", got, want)
	}
}

// A worker names its boss (it outlives the boss's id), or holds an older version's session id; a name
// counts only for a session marked as a boss.
func TestOrderNestsByBossName(t *testing.T) {
	in := []Session{
		{Name: "boss-app", Group: "boss-app", ID: "$10", Boss: true},
		{Name: "app", Group: "app", ID: "$3"},
		{Name: "app-fix", Group: "app", ID: "$5", StartedBy: "boss-app"},
		{Name: "app-old", Group: "app", ID: "$6", StartedBy: "$10"},
		{Name: "app-other", Group: "app", ID: "$7", StartedBy: "app"}, // app isn't a boss
		{Name: "app-gone", Group: "app", ID: "$8", StartedBy: "boss-web"},
	}
	var got []string
	for _, s := range Order(in) {
		got = append(got, fmt.Sprintf("%s/%d", s.Name, s.Depth))
	}
	want := []string{"app/0", "app-gone/0", "app-other/0", "boss-app/0", "app-fix/1", "app-old/1"}
	if !slices.Equal(got, want) {
		t.Errorf("Order =\n%q\nwant\n%q", got, want)
	}
}

func TestStarter(t *testing.T) {
	if got := Starter("$4", "boss-app", true); got != "boss-app" {
		t.Errorf("Starter of a boss = %q, want its name", got)
	}
	if got := Starter("$4", "app", false); got != "$4" {
		t.Errorf("Starter of a plain session = %q, want its id", got)
	}
	for _, tt := range []struct {
		v    string
		boss bool
		want bool
	}{{"boss-app", true, true}, {"$4", true, true}, {"$4", false, true}, {"boss-app", false, false}, {"", true, false}, {"$5", true, false}} {
		if got := Names(tt.v, "$4", "boss-app", tt.boss); got != tt.want {
			t.Errorf("Names(%q, boss=%v) = %v, want %v", tt.v, tt.boss, got, tt.want)
		}
	}
}

// A manager keeps each boss it started in the boss's own group, at its own depth, workers one deeper;
// what it didn't start stays outside, and the rows keep the manager, bosses, workers sequence.
func TestOrderManagerGroups(t *testing.T) {
	var got []string
	for _, s := range Order(managerSessions()) {
		got = append(got, fmt.Sprintf("%s/%s/%d/%s", s.Name, s.Group, s.Depth, s.Root))
	}
	want := []string{
		"manager/manager/0/manager", "m-helper/manager/1/manager",
		"boss-dev/dev/0/manager", "dev-w1/dev/1/manager",
		"boss-noc/noc/0/manager", "noc-w1/noc/1/manager", "noc-w1-sub/noc/2/manager",
		"vitay/vitay/0/",
	}
	if !slices.Equal(got, want) {
		t.Errorf("Order =\n%q\nwant\n%q", got, want)
	}
}

// A boss that started only workers isn't a manager.
func TestOrderNoManager(t *testing.T) {
	for _, s := range Order([]Session{
		{Name: "boss", Group: "g", ID: "$1", Boss: true},
		{Name: "w", Group: "g", ID: "$2", StartedBy: "$1"},
	}) {
		if s.Root != "" {
			t.Errorf("%s: Root = %q", s.Name, s.Root)
		}
	}
}

func managerSessions() []Session {
	return []Session{
		{Name: "vitay", Group: "vitay", ID: "$9"},
		{Name: "noc-w1-sub", Group: "noc", ID: "$8", StartedBy: "$7"},
		{Name: "noc-w1", Group: "noc", ID: "$7", StartedBy: "boss-noc"},
		{Name: "boss-noc", Group: "noc", ID: "$3", Boss: true, StartedBy: "manager"},
		{Name: "dev-w1", Group: "dev", ID: "$5", StartedBy: "boss-dev"},
		{Name: "boss-dev", Group: "dev", ID: "$2", Boss: true, StartedBy: "manager"},
		{Name: "m-helper", Group: "manager", ID: "$4", StartedBy: "manager"},
		{Name: "manager", Group: "manager", ID: "$1", Boss: true},
	}
}

// A group of projects sorts as one under its name, after a project of that very name.
func TestOrderProjectGroup(t *testing.T) {
	ss := append(groupSessions(), Session{Name: "shop-agent", Group: "shop-agent", ID: "$8"}, Session{Name: "shop", Group: "shop", ID: "$9"})
	var names []string
	for _, s := range Order(ss) {
		names = append(names, s.Name)
	}
	want := []string{"boss-dev", "shop", "shop-agent", "boss-shop-agent-business", "shop-agent-business-prices", "boss-shop-agent-platform", "shop-agent-platform-cart", "zeta"}
	if !slices.Equal(names, want) {
		t.Errorf("Order = %q, want %q", names, want)
	}
	if got := Order(ss)[4]; got.Parent != "shop-agent" || got.Depth != 1 {
		t.Errorf("worker = %+v, want in its boss's group of projects", got)
	}
}

// LoadOrder groups by projects.toml, as the sidebar does, so dev goto's numbers stay its rows; ungrouped when it can't
// read it.
func TestLoadOrderProjectGroups(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[[project]]\nname = \"z-two\"\npath = \"/z\"\ngroup = \"a\"\n\n[[project]]\nname = \"m\"\npath = \"/m\"\n"
	if err := os.WriteFile(filepath.Join(dir, "dev", "projects.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := recorder(func([]string) (string, error) {
		return tmux.FormatRow("m", "m", "$1", "", "") + tmux.FormatRow("z-two", "z-two", "$2", "", ""), nil
	})
	names, err := LoadOrder(c)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"z-two", "m"}; !slices.Equal(names, want) {
		t.Errorf("LoadOrder = %q, want %q", names, want)
	}
	if err := os.WriteFile(filepath.Join(dir, "dev", "projects.toml"), []byte("[[project]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ungrouped, as the sidebar shows it then: a kill or goto still works
	if names, err := LoadOrder(c); err != nil || !slices.Equal(names, []string{"m", "z-two"}) {
		t.Errorf("LoadOrder with a broken projects.toml = %q, %v; want ungrouped", names, err)
	}
}

func TestProjectGroupsReloadReplacedFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	dir = filepath.Join(dir, "dev")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path, next := filepath.Join(dir, "projects.toml"), filepath.Join(dir, "replacement.toml")
	stamp := time.Unix(1_700_000_000, 0)
	for file, group := range map[string]string{path: "old", next: "new"} {
		content := fmt.Sprintf("[[project]]\nname = \"app\"\npath = \"/app\"\ngroup = %q\n", group)
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if groups, err := ProjectGroups(); err != nil || groups["app"] != "old" {
		t.Fatalf("initial groups = %v, %v", groups, err)
	}
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
	if groups, err := ProjectGroups(); err != nil || groups["app"] != "new" {
		t.Errorf("replacement groups = %v, %v, want app in new", groups, err)
	}
	// Written in place at the same size: its time tells
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(content), `"new"`, `"two"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if groups, err := ProjectGroups(); err != nil || groups["app"] != "two" {
		t.Errorf("groups after an edit in place = %v, %v, want app in two", groups, err)
	}
}
