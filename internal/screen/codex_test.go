package screen

import "testing"

// Codex 0.172.0's empty input box and a typed draft that reads like its placeholder (capture-pane -e, ESC written as \x1b), from the
// live runs of 2026-11-29.
func TestCodexIdle(t *testing.T) {
	const dim = "\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m"
	for name, tt := range map[string]struct {
		capture string
		want    bool
	}{
		"empty box":           {golden(t, "testdata/codex-idle.txt"), true},
		"draft like it":       {golden(t, "testdata/codex-draft.txt"), false},
		"another placeholder": {"\x1b[1m›\x1b[0m \x1b[2mExplain this codebase\x1b[0m\n\n  footer\n", true},
		"a tall footer":       {"› reply OK\n• OK\n\n" + dim + "\n\n  a\n  b\n  c\n  d\n  e\n  f\n", true},
		"a draft":             {"\x1b[1m›\x1b[0m fix the bug\n\n  footer\n", false},
		"trust dialog":        {"Do you trust the contents of this directory?\n\n› 1. Yes, continue\n  2. No, quit\n", false},
		"blank":               {"", false},
	} {
		if got := CodexIdle(tt.capture); got != tt.want {
			t.Errorf("%s: CodexIdle = %v, want %v", name, got, tt.want)
		}
	}
}
