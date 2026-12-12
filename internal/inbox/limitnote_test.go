package inbox

import (
	"testing"
	"time"
)

func TestLimitNote(t *testing.T) {
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		t.Fatal(err)
	}
	written := time.Date(2026, 12, 12, 12, 40, 0, 0, warsaw)
	tests := []struct {
		name, label, note string
		limited           bool
		reset             string
	}{
		{"Codex", "Codex", "failed: rate_limit (Codex usage limit, resets 13:55); next: claude (take over with dev agent start --from w)", true, "2026-12-12 13:55"},
		{"Codex, another day", "Codex", "failed: rate_limit (Codex usage limit, resets Dec 15 09:00); next: claude", true, "2026-12-15 09:00"},
		{"Codex, next year", "Codex", "failed: rate_limit (Codex usage limit, resets Jan 2 09:00); next: claude", true, "2027-01-02 09:00"},
		{"Codex, unknown", "Codex", "failed: rate_limit (Codex usage limit, reset time unknown); next: none", true, ""},
		{"Claude", "Claude", "failed: rate_limit: You've hit your session limit · resets 7:10pm (Europe/Warsaw); resumed 3 times in a row, not resuming it again", true, "2026-12-12 19:10"},
		{"Claude, unread", "Claude", "failed: rate_limit; no reset time read, not resuming it", true, ""},
		{"agy", "Agy", "failed: RESOURCE_EXHAUSTED; next: claude", true, ""},
		{"OpenCode", "OpenCode", "failed: 429 api too many requests; next: claude", true, ""},
		{"OpenCode, not a limit", "OpenCode", "failed: context exceeds model quota", false, ""},
		{"agy, the words its own", "Agy", "failed: internal error: I added the quota check", false, ""},
		{"OpenCode, the words its own", "OpenCode", "failed: server_error: handled the rate limit", false, ""},
		{"another failure", "Claude", "failed: server_error: rate_limit in the words", false, ""},
		{"not failed", "Codex", "finished: rate_limit (resets 13:55)", false, ""},
		{"none", "Claude", "", false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reset, limited := LimitNote(tt.label, tt.note, written)
			got := ""
			if !reset.IsZero() {
				got = reset.Format("2006-01-02 15:04")
			}
			if limited != tt.limited || got != tt.reset {
				t.Errorf("LimitNote = %q %v, want %q %v", got, limited, tt.reset, tt.limited)
			}
		})
	}

	if reset, limited := LimitNote("Codex", "failed: rate_limit (Codex usage limit, resets 13:55); next: claude", time.Time{}); !limited || !reset.IsZero() {
		t.Errorf("written unknown: %v %v, want a limit with no reset", reset, limited)
	}
}
