package sidebar

import (
	"maps"
	"slices"
	"testing"
)

// A project's colour goes by its name's first part: presets for dev, nocworx and vitay, a fixed spare for the rest, the
// same every call, whatever other projects there are.
func TestProjectColourOf(t *testing.T) {
	for name, want := range map[string]string{
		"dev":          "#5b8be6",
		"nocworx-core": "#3aa477",
		"nocworx":      "#3aa477",
		"vitay":        "#c678dd",
		"stalgast-b2b": "#f2a6d8", // spare 6
		"stalgast-de":  "#f2a6d8",
		"terminal":     "#e070c0", // spare 3
		"kuehne":       "#e070c0",
		"docworx":      "#8a6ee0", // spare 7
		"":             "#8a6ee0",
		"desktop":      "#a8dcef",
		"local_api":    "#8a6ee0", // spare 7: a project of that name, not desktop
		"boss-vitay":   "#c9b3f5", // spare 4 (boss): a project of that name, not vitay
	} {
		if got := ProjectColourOf(name).Dark; got != want {
			t.Errorf("%q: %s, want %s", name, got, want)
		}
	}
}

func TestProjectPaletteANSI(t *testing.T) {
	want := map[string]string{
		"#5b8be6": "\033[38;2;91;139;230m",
		"#3aa477": "\033[38;2;58;164;119m",
		"#c678dd": "\033[38;2;198;120;221m",
		"#43b8a6": "\033[38;2;67;184;166m",
		"#5cc8e0": "\033[38;2;92;200;224m",
		"#9a9cf0": "\033[38;2;154;156;240m",
		"#e070c0": "\033[38;2;224;112;192m",
		"#c9b3f5": "\033[38;2;201;179;245m",
		"#a8dcef": "\033[38;2;168;220;239m",
		"#f2a6d8": "\033[38;2;242;166;216m",
		"#8a6ee0": "\033[38;2;138;110;224m",
	}
	for _, c := range append(slices.Collect(maps.Values(projectPresets)), projectSpares...) {
		if got := c.ANSI(); got != want[c.Dark] {
			t.Errorf("%s ANSI = %q, want %q", c.Dark, got, want[c.Dark])
		}
		if allocs := testing.AllocsPerRun(100, func() { _ = c.ANSI() }); allocs != 0 {
			t.Errorf("%s ANSI allocated %g times, want a precomputed code", c.Dark, allocs)
		}
		if c.Light == "" {
			t.Errorf("%v: no light colour", c)
		}
	}
}

func TestBoardProject(t *testing.T) {
	for boss, want := range map[string]string{"boss-nocworx-core": "nocworx-core", "local_ab12": "desktop", "manager": "manager"} {
		if got := BoardProject(boss); got != want {
			t.Errorf("%q: %q, want %q", boss, got, want)
		}
	}
}
