package cmd

import (
	"strings"
	"testing"
)

const fixtureStartHook = `{"eventName":"sessionStart","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex idle","matcher":"^(startup|resume|clear|compact)$","additionalContextLimit":16000}`
const fixtureTurnHooks = `,{"eventName":"stop","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex idle"},{"eventName":"userPromptSubmit","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex working"}`

func TestManagerHookCoverage(t *testing.T) {
	dir := t.TempDir()
	const start, rest = fixtureStartHook, fixtureTurnHooks
	stop, submit, _ := strings.Cut(rest, "},")
	stop += "}"
	submit = "," + submit
	extra := func(event, state string) string {
		return start + rest + `,{"eventName":"` + event + `","handlerType":"command","enabled":true,"trustStatus":"trusted","async":false,"command":"dev state --codex ` + state + `"}`
	}
	for _, tc := range []struct {
		name, hooks string
		ok          bool
	}{
		{"complete", start + rest, true},
		{"post tool", extra("postToolUse", "working"), false},
		{"permission", extra("permissionRequest", "waiting"), false},
		{"interrupt", extra("interrupt", "idle"), false},
		{"session end", extra("sessionEnd", "clear"), false},
		{"unknown status", start + rest + `,{"eventName":"interrupt"}`, false},
		{"disabled extra", start + rest + `,{"eventName":"interrupt","enabled":false}`, true},
		{"no compact", strings.Replace(start, "|compact", "", 1) + rest, false},
		{"duplicate", start + "," + start + rest, false},
		{"overlap", start + "," + strings.Replace(start, "^(startup|resume|clear|compact)$", "compact", 1) + rest, false},
		{"split", strings.Replace(start, "|compact", "", 1) + "," + strings.Replace(start, "^(startup|resume|clear|compact)$", "compact", 1) + rest, true},
		{"async", strings.Replace(start, "false", "true", 1) + rest, false},
		{"stale", strings.Replace(start, "trusted", "modified", 1) + rest, false},
		{"disabled", strings.Replace(start, "true", "false", 1) + rest, false},
		{"wrong command", strings.Replace(start, "dev state", "echo dev state", 1) + rest, false},
		{"limited", strings.Replace(start, "16000", "2500", 1) + rest, false},
		{"unbounded", strings.Replace(start, "16000", "0", 1) + rest, false},
		{"missing stop", start + submit, false},
		{"missing submit", start + stop, false},
		{"duplicate stop", start + rest + stop, false},
		{"duplicate submit", start + rest + submit, false},
		{"wrong prompt", start + strings.Replace(rest, "working", "idle", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkManagerHookList([]byte(`{"data":[{"cwd":"`+dir+`","hooks":[`+tc.hooks+`]}]}`), dir); (err == nil) != tc.ok {
				t.Fatalf("got %v", err)
			}
		})
	}
}
