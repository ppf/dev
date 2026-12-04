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
		{"unmarked", `{"hook_event_name":"Stop","last_assistant_message":"PR opened, fyi: CI runs"}`, Finished, false},
		{"marked question", `{"hook_event_name":"Stop","last_assistant_message":"fyi: the user wants Friday.\n\nSend it now?"}`, Asks, false},
	} {
		n, ok := FromHook("w", []byte(tt.input))
		if !ok || n.Kind != tt.kind || n.Quiet != tt.quiet {
			t.Errorf("%s: FromHook = %+v, %v; want kind %s, quiet %v", tt.name, n, ok, tt.kind, tt.quiet)
		}
	}
}
