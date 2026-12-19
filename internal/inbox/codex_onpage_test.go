package inbox

import "testing"

// TestFromHookCodexOnPage checks that a Codex PermissionRequest note sets OnPage when the input has dev_on_page:"1".
func TestFromHookCodexOnPage(t *testing.T) {
	inputWith := `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls","description":"List files"},"dev_on_page":"1"}`
	n, ok := FromHook("w", []byte(inputWith))
	if !ok || n.Kind != Decision || !n.OnPage {
		t.Errorf("With dev_on_page:1 = %+v, %v; want Kind=Decision, OnPage=true", n, ok)
	}

	inputWithout := `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls","description":"List files"}}`
	n, ok = FromHook("w", []byte(inputWithout))
	if !ok || n.Kind != Decision || n.OnPage {
		t.Errorf("Without dev_on_page = %+v, %v; want Kind=Decision, OnPage=false", n, ok)
	}
}
