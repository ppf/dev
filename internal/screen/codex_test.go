package screen

import (
	"strings"
	"testing"
	"time"
)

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
		"a menu's dim text":   {"\x1b[1;7m› 1. Switch to gpt-6-luna\x1b[0m  \x1b[2mFast and affordable\x1b[0m\n  2. Keep current model\n", false},
	} {
		if got := CodexIdle(tt.capture); got != tt.want {
			t.Errorf("%s: CodexIdle = %v, want %v", name, got, tt.want)
		}
	}
}

// Codex 0.174.0's update screen (capture-pane -e, in a 100 and a 32-column pane), from a throwaway CODEX_HOME on
// 2026-12-07; its login there marks its pick with ">".
func TestCodexBox(t *testing.T) {
	for name, tt := range map[string]struct {
		capture string
		want    bool
	}{
		"empty box":                          {golden(t, "testdata/codex-idle.txt"), true},
		"a draft":                            {golden(t, "testdata/codex-draft.txt"), true},
		"a usage limit":                      {golden(t, "testdata/codex-limit.txt"), true},
		"working":                            {"• Working (5m 59s • esc to interrupt)\n\n› Ask Codex to do anything\n\n  GPT-6.2-Sol medium · ~/x\n  ← for agents\n", true},
		"a tall footer":                      {"\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n" + strings.Repeat("\n  footer", 14), true},
		"a numbered draft":                   {"\x1b[1m›\x1b[0m 1. fix the bug\n  2. test it\n\n  GPT-6.2-Sol medium · ~/x\n", true},
		"a draft with ›":                     {"\x1b[1m›\x1b[0m › quoted\n\n  GPT-6.2-Sol medium · ~/x\n", true},
		"a numbered one with ›":              {"\x1b[1m›\x1b[0m 1. open Settings › Models\n  2. a › b\n  › 3. Skip\n\n  GPT-6.2-Sol medium · ~/x\n", true},
		"a tall draft":                       {"\x1b[1m›\x1b[0m fix" + strings.Repeat("\n  line", 14) + "\n\n  GPT-6.2-Sol medium · ~/x\n", true},
		"between rules":                      {"────\n\x1b[1m\x1b[39m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\x1b[38;2;128;128;128m────\n\x1b[39m  GPT-6.2-Sol medium · ~/x\n", true},
		"a login below an earlier prompt":    {"\x1b[1m›\x1b[0m 1. fix the bug\n\n> 1. Sign in with ChatGPT\n  2. Sign in with Device Code\n", false},
		"an update":                          {golden(t, "testdata/codex-update.txt"), false},
		"narrow":                             {golden(t, "testdata/codex-update-narrow.txt"), false},
		"its 2nd row":                        {"  Update available\n  1. Update now\n› 2. Skip\n  3. Skip until next version\n", false},
		"trust":                              {"Do you trust the contents of this directory?\n\n› 1. Yes, continue\n  2. No, quit\n", false},
		"a login":                            {"  Welcome to Codex\n\n> 1. Sign in with ChatGPT\n  2. Sign in with Device Code\n\n  Press enter to continue\n", false},
		"blank":                              {"", false},
		"a question below an earlier prompt": {"\x1b[1m›\x1b[0m pick a db\n\n  Question 1/1\n\n  \x1b[36m› 1. Postgres\x1b[39m\n    2. MySQL\n", false},
	} {
		if got := CodexBox(tt.capture); got != tt.want {
			t.Errorf("%s: CodexBox = %v, want %v", name, got, tt.want)
		}
	}
}

func TestCodexRateLimit(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 6, 21, 50, 0, 0, loc)
	wantReset := time.Date(2026, 12, 7, 2, 29, 0, 0, loc)

	withoutDialog := `• Ran go test ./...
  └ ok github.com/ppf/dev/internal/selector

■ You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage
to purchase more credits or try again at Dec 7th, 2026 2:29 AM.

› Ask Codex to do anything

  GPT-6.2-Sol medium · ~/x · 5h 0% left · weekly 84% left
`

	withDialog := `• Worked for 1m 20s

■ You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage
to purchase more credits or try again at Dec 7th, 2026 2:29 AM.

  Approaching rate limits
  Switch to gpt-6-luna for lower credit usage?
› 1. Switch to gpt-6-luna                   Fast and affordable model for easier tasks.
  2. Keep current model
  3. Keep current model (never show again)  Hide future rate limit reminders about switching models
  enter select · esc back
`

	narrowWithoutDialog := `■ You’ve hit your usage limit.
Upgrade to Pro
(https://chatgpt.com/explore
/pro), visit
https://chatgpt.com/settings
/usage to purchase more
credits or try again at Dec
7th, 2026 2:29 AM.

› Ask Codex to do anything

  GPT-6.2-Sol medium · ~/x
  5h 0% left · weekly 84% left
`

	narrowWithDialog := `■ You’ve hit your usage limit.
Upgrade to Pro
(https://chatgpt.com/explore
/pro), visit
https://chatgpt.com/settings
/usage to purchase more
credits or try again at Dec
7th, 2026 2:29 AM.

  Approaching rate limits
  Switch to gpt-6-luna for
  lower credit usage?
› 1. Switch to gpt-6-luna
     Fast and affordable
     model for easier tasks.
  2. Keep current model
  3. Keep current model
     (never show again)
     Hide future rate limit
     reminders
  enter select · esc back
`

	asciiNotice := `■ You've hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.

› Ask Codex to do anything

  5h 0% left · weekly 84% left
`

	// False positives: words inside worker's own output, brief, test, or while actively working.
	quotedInReply := `• I added tests for:
  ■ You’ve hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.
• All tests pass now.

› Ask Codex to do anything

  GPT-6.2-Sol medium · ~/x · 5h 80% left · weekly 84% left
`

	quotedInToolOutput := `• Ran cat brief.md
  │ ■ You’ve hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.

› Ask Codex to do anything

  GPT-6.2-Sol medium · ~/x · 5h 80% left · weekly 84% left
`

	workingBelowQuoted := `■ You’ve hit your usage limit. Upgrade to Pro or try again at Dec 7th, 2026 2:29 AM.
• Working (12s • esc to interrupt)

› Ask Codex to do anything

  GPT-6.2-Sol medium · ~/x · 5h 80% left · weekly 84% left
`

	trustDialog := `Do you trust the contents of this directory?

› 1. Yes, continue
  2. No, quit
  enter select · esc back
`

	tests := []struct {
		name       string
		capture    string
		wantOK     bool
		wantDialog bool
		wantReset  bool
	}{
		{"live, 0.174.0", golden(t, "testdata/codex-limit.txt"), true, false, true},
		{"live, model changed below it", golden(t, "testdata/codex-limit-model-changed.txt"), true, false, true},
		{"live, prompted since", strings.Replace(golden(t, "testdata/codex-limit.txt"), "\n\n───", "\n\n› continue\n\n───", 1), false, false, false},
		{"live, working since", strings.Replace(golden(t, "testdata/codex-limit.txt"), "\n\n───", "\n\n• Working (2s • esc to interrupt)\n\n───", 1), false, false, false},
		{"without dialog", withoutDialog, true, false, true},
		{"with dialog", withDialog, true, true, true},
		{"30-col narrow without dialog", narrowWithoutDialog, true, false, true},
		{"30-col narrow with dialog", narrowWithDialog, true, true, true},
		{"ascii apostrophe", asciiNotice, true, false, true},
		{"quoted in reply before finish", quotedInReply, false, false, false},
		{"indented in tool output", quotedInToolOutput, false, false, false},
		{"actively working below notice", workingBelowQuoted, false, false, false},
		{"trust dialog is not rate limit dialog", trustDialog, false, false, false},
		{"empty screen", "", false, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, hasDialog, ok := CodexRateLimit(tt.capture)
			if ok != tt.wantOK || hasDialog != tt.wantDialog {
				t.Fatalf("CodexRateLimit = (msg=%q, dialog=%v, ok=%v), want (dialog=%v, ok=%v)", msg, hasDialog, ok, tt.wantDialog, tt.wantOK)
			}
			if gotDialog := CodexRateLimitDialog(tt.capture); gotDialog != tt.wantDialog {
				t.Errorf("CodexRateLimitDialog = %v, want %v", gotDialog, tt.wantDialog)
			}
			if tt.wantReset {
				got, rok := CodexResetTime(msg, now)
				if !rok || !got.Equal(wantReset) {
					t.Errorf("CodexResetTime(%q) = %v, %v; want %v, true", msg, got, rok, wantReset)
				}
			}
		})
	}
}

func TestCodexResetTime(t *testing.T) {
	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 6, 21, 50, 0, 0, loc)
	tests := []struct {
		msg  string
		want time.Time
		ok   bool
	}{
		{"or try again at Dec 7th, 2026 2:29 AM.", time.Date(2026, 12, 7, 2, 29, 0, 0, loc), true},
		{"try again at Dec 7, 2026 12:05 AM.", time.Date(2026, 12, 7, 0, 5, 0, 0, loc), true},
		{"try again at Dec 7th, 2026 12:30 PM.", time.Date(2026, 12, 7, 12, 30, 0, 0, loc), true},
		{"try again at Dec 7th 2:29 AM", time.Date(2026, 12, 7, 2, 29, 0, 0, loc), true},
		{"try again at 2:29 AM", time.Date(2026, 12, 7, 2, 29, 0, 0, loc), true},
		{"try again at 23:15", time.Date(2026, 12, 6, 23, 15, 0, 0, loc), true},
		{"try again later", time.Time{}, false},
	}
	for _, tt := range tests {
		got, ok := CodexResetTime(tt.msg, now)
		if ok != tt.ok || (ok && !got.Equal(tt.want)) {
			t.Errorf("CodexResetTime(%q) = %v, %v; want %v, %v", tt.msg, got, ok, tt.want, tt.ok)
		}
	}
}
