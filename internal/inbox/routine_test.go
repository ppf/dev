package inbox

import "testing"

// A turn-end message marked fyi: makes a quiet finished note; a question still wakes the boss, an unmarked one too.
func TestFromHookRoutine(t *testing.T) {
	for _, tt := range []struct {
		name, input, kind string
		quiet             bool
	}{
		{"marked", `{"hook_event_name":"Stop","last_assistant_message":"fyi: sent the user the new times"}`, Finished, true},
		{"marked in capitals after a blank line", `{"hook_event_name":"Stop","last_assistant_message":"\n  FYI: told the user"}`, Finished, true},
		{"marked in bold", `{"hook_event_name":"Stop","last_assistant_message":"**FYI:** told the user"}`, Finished, true},
		{"bold closed before the colon", `{"hook_event_name":"Stop","last_assistant_message":"**FYI**: told the user"}`, Finished, true},
		{"after a no-break space", `{"hook_event_name":"Stop","last_assistant_message":"\u00a0fyi: told the user"}`, Finished, true},
		{"list item", `{"hook_event_name":"Stop","last_assistant_message":"* FYI: CI is green.\n* Result: PR opened."}`, Finished, false},
		{"quote", `{"hook_event_name":"Stop","last_assistant_message":"> fyi: the user said Friday\n\nPR opened, CI red on lint"}`, Finished, false},
		{"after a BOM", `{"hook_event_name":"Stop","last_assistant_message":"\ufefffyi: told the user"}`, Finished, true},
		{"after a zero-width space", `{"hook_event_name":"Stop","last_assistant_message":"\u200b fyi: told the user"}`, Finished, true},
		{"heading", `{"hook_event_name":"Stop","last_assistant_message":"# FYI: told the user"}`, Finished, true},
		{"space before the colon", `{"hook_event_name":"Stop","last_assistant_message":"FYI : told the user"}`, Finished, true},
		{"long dash", `{"hook_event_name":"Stop","last_assistant_message":"FYI — told the user"}`, Finished, true},
		{"in italics whole", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: told the **user***"}`, Finished, true},
		{"list item with a dash", `{"hook_event_name":"Stop","last_assistant_message":"- fyi: CI is green.\n- Result: PR opened."}`, Finished, false},
		{"list without spaces", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: CI is green.\n*Result: PR opened."}`, Finished, false},
		{"list without spaces, italics in it", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: CI is *green*.\n*Result: PR opened."}`, Finished, false},
		{"italic closed at once, an underscore after it", `{"hook_event_name":"Stop","last_assistant_message":"_FYI_: renamed foo_bar"}`, Finished, true},
		{"italics whole, an underscore in it", `{"hook_event_name":"Stop","last_assistant_message":"_FYI: renamed foo_bar_"}`, Finished, true},
		{"list without spaces, a glob in it", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: updated *.go\n*Result: PR opened."}`, Finished, false},
		{"list without spaces, a star in a word", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: 2*3 is six\n*Result: PR opened."}`, Finished, false},
		{"bold whole, a leading underscore in it", `{"hook_event_name":"Stop","last_assistant_message":"**FYI: renamed _foo to bar**"}`, Finished, true},
		{"bold whole, a glob in it", `{"hook_event_name":"Stop","last_assistant_message":"**FYI: changed *.go files, all green**"}`, Finished, true},
		{"list without spaces, a trailing underscore in it", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: bumped foo_ and bar\n*Result: PR opened."}`, Finished, false},
		{"bold closed at once, no space after it", `{"hook_event_name":"Stop","last_assistant_message":"**FYI:**done"}`, Finished, true},
		{"list without spaces, a deep glob", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: **/*.go tests fail\n*Result: PR not opened."}`, Finished, false},
		{"list without spaces, two deep globs", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: **/*.test.ts fails, **/*.go passes\n*Result: PR not opened."}`, Finished, false},
		{"list without spaces, bold left open and a glob", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: **Build failed: src/*.go broken\n*Result: PR not opened."}`, Finished, false},
		{"list without spaces, a path's glob", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: src/*.go broken\n*Result: PR not opened."}`, Finished, false},
		{"list without spaces, a path's star at its end", `{"hook_event_name":"Stop","last_assistant_message":"*FYI: broken: src/*\n*Result: PR not opened."}`, Finished, false},
		{"list without spaces, a quoted glob", "{\"hook_event_name\":\"Stop\",\"last_assistant_message\":\"*FYI: `*.go` fails\\n*Result: PR not opened.\"}", Finished, false},
		{"no mark after it", `{"hook_event_name":"Stop","last_assistant_message":"FYI the build broke"}`, Finished, false},
		{"unmarked", `{"hook_event_name":"Stop","last_assistant_message":"PR opened, fyi: CI runs"}`, Finished, false},
		{"marked question", `{"hook_event_name":"Stop","last_assistant_message":"fyi: the user wants Friday.\n\nSend it now?"}`, Asks, false},
	} {
		n, ok := FromHook("w", []byte(tt.input))
		if !ok || n.Kind != tt.kind || n.Quiet != tt.quiet {
			t.Errorf("%s: FromHook = %+v, %v; want kind %s, quiet %v", tt.name, n, ok, tt.kind, tt.quiet)
		}
	}
}
