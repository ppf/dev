package routines

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefinitions(t *testing.T) {
	data, err := os.ReadFile("testdata/thursday.toml")
	if err != nil {
		t.Fatal(err)
	}
	example := string(data)
	path := filepath.Join(t.TempDir(), "routines.toml")
	parse := func(input string) ([]Definition, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		return readDefinitions(path)
	}
	boss := strings.NewReplacer(`"thursday"`, `"morning"`, `"manager"`, "\"boss-demo\"\nproject = \"demo\"", "Thu 09:00", "daily 08:00", "Ask boss-dev", "  Ask\nboss-dev").Replace(example)
	ds, err := parse(example + boss)
	if err != nil || len(ds) != 2 || ds[0].CostCapUSDCents != 500 || ds[1].Project != "demo" || !strings.HasPrefix(ds[1].Task, "  Ask\nboss-dev") {
		t.Fatalf("%+v %v", ds, err)
	}
	for _, bad := range []string{
		example + example, example + strings.Replace(example, "thursday", "Thursday", 1),
		example + "oops = 3", example + `Task = "second"`, strings.Replace(boss, "boss-demo", "boss-other", 1),
	} {
		if _, err := parse(bad); err == nil {
			t.Fatal("accepted invalid file", bad)
		}
	}
	for from, to := range map[string]string{"Thu 09:00": "Thu 24:00", "500": "0", "claude": "other", "opus": "", "thursday": "../x", "manager": "boss-dev", "Report": "\\u001b", "Ask": "\\u202e"} {
		if _, err := parse(strings.Replace(example, from, to, 1)); err == nil {
			t.Errorf("accepted %q", to)
		}
	}
	for length, ok := range map[int]bool{64: true, 65: false, 11000: false} {
		if _, err := parse(strings.Replace(example, "thursday", strings.Repeat("a", length), 1)); (err == nil) != ok {
			t.Errorf("an id of %d characters: %v", length, err)
		}
	}
}

func TestRoutineVisibleText(t *testing.T) {
	defs, err := readDefinitions("testdata/thursday.toml")
	if err != nil {
		t.Fatal(err)
	}
	for group, bad := range map[string]string{
		"headless note": "\U0001d159",
		"jamo":          "\u1100", "extended jamo": "\ua960", "final jamo": "\ud7b0",
		"selectors": "\ufe00\ufe0f\U000e0100", "ignorable": "\u034f", "filler": "\u3164", "braille": "\u2800", "blank lines": "\n \n\n  \n",
	} {
		t.Run(group, func(t *testing.T) {
			for _, task := range []bool{false, true} {
				d := defs[0]
				if task {
					d.Task += "first" + bad + "last"
				} else {
					d.Done += "first" + bad + "last"
				}
				if d.validate() == nil {
					t.Fatal("accepted hidden content")
				}
			}
		})
	}
}
