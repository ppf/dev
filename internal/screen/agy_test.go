package screen

import (
	"strconv"
	"strings"
	"testing"
)

// agy 1.5.16's screens (tmux capture-pane -p -e), from the live runs of 2026-11-24: its trust dialog in a new
// folder and in a worktree, its input box idle (empty, a placeholder, after a question), a pasted draft, working,
// after a declined permission prompt and after Esc, and a permission prompt and question open. agy-banner-draft is
// 1.5.30's box 38 columns wide, with the news banner of 2026-12-07 put in from that day's screen.
func TestAgyScreensGolden(t *testing.T) {
	const probe = "/private/tmp/claude-503/-Users-storm-PhpstormProjects-ppf-dev--claude-worktrees-agy-probe/6e301bb9-f540-49d3-8085-e35b5c363da1/scratchpad/agyws"
	tests := []struct {
		file              string
		idle, interrupted bool
		trusts            string // the directory its trust dialog asks for; "" when none
	}{
		{"agy-trust", false, false, probe},
		{"agy-trust-worktree", false, false, "/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/agy-probe"},
		{"agy-idle", true, false, ""},
		{"agy-idle-placeholder", true, false, ""},
		{"agy-after-question", true, false, ""},
		{"agy-draft", true, false, ""},
		{"agy-banner-draft", true, false, ""},
		{"agy-working", false, false, ""},
		{"agy-esc", true, true, ""},
		{"agy-declined", true, true, ""},
		{"agy-permission", false, false, ""},
		{"agy-permission-narrow", false, false, ""}, // in a 58-column pane, its tool line far above
		{"agy-question", false, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			capture := golden(t, "testdata/"+tt.file+".txt")
			if got := AgyIdle(capture); got != tt.idle {
				t.Errorf("AgyIdle = %v, want %v", got, tt.idle)
			}
			if got, want := AgyInputEmpty(capture), tt.idle && !strings.HasSuffix(tt.file, "-draft"); got != want {
				t.Errorf("AgyInputEmpty = %v, want %v", got, want)
			}
			if got, want := AgyBox(capture), tt.idle || tt.file == "agy-working"; got != want {
				t.Errorf("AgyBox = %v, want %v", got, want)
			}
			if got := AgyInterrupted(capture); got != tt.interrupted {
				t.Errorf("AgyInterrupted = %v, want %v", got, tt.interrupted)
			}
			if dir, yes, ok := AgyTrust(capture); dir != tt.trusts || yes != (tt.trusts != "") || ok != (tt.trusts != "") {
				t.Errorf("AgyTrust = %q, %v, %v; want %q", dir, yes, ok, tt.trusts)
			}
			if got, want := AgyBoxBottom(capture), tt.idle || tt.file == "agy-working"; got != want {
				t.Errorf("AgyBoxBottom = %v, want %v", got, want)
			}
			want := ""
			if tt.file == "agy-permission" || tt.file == "agy-permission-narrow" {
				want = "Bash|echo hi|Run this command?|true"
			}
			if tool, what, title, ok := AgyPermission(capture); ok || want != "" {
				if got := strings.Join([]string{tool, what, title, strconv.FormatBool(ok)}, "|"); got != want {
					t.Errorf("AgyPermission = %s, want %s", got, want)
				}
			}
		})
	}
}

func TestAgyTrust(t *testing.T) {
	dialog := func(cursor string, path ...string) string {
		return strings.Join(append(append([]string{"Accessing workspace:", ""}, path...), "",
			"Do you trust the contents of this project?", "", cursor, "  No, exit", ""), "\n")
	}
	const dir = "/Users/me/src/app/.claude/worktrees/fix-login"
	// agy's dialog on 2026-12-06, its path shortened
	const narrow = `Accessing workspace:

/Users/me/PhpstormProjects/pp
/dev/.claude/worktrees/todo-
texts

Do you trust the contents of
this project?

Antigravity CLI requires
permission to read, edit, and
execute files here.

> Yes, I trust this folder
  No, exit

  ↑/↓ Navigate · enter Confirm
     auto · Gemini 4 Neon · high
`
	tests := []struct {
		name, capture, dir string
		yes, ok            bool
	}{
		{"its folder", dialog("> Yes, I trust this folder", dir), dir, true, true},
		{"its folder wrapped", dialog("> Yes, I trust this folder", dir[:20], dir[20:]), dir, true, true},
		{"cursor on No", dialog("  Yes, I trust this folder", dir), dir, false, true},
		{"in a 32-column pane", narrow, "/Users/me/PhpstormProjects/pp/dev/.claude/worktrees/todo-texts", true, true},
		{"its answers wrapped", strings.Replace(narrow, "> Yes, I trust this folder", "> Yes, I trust\n  this folder", 1), "/Users/me/PhpstormProjects/pp/dev/.claude/worktrees/todo-texts", true, true},
		{"wrapped, cursor on No", strings.NewReplacer("> Yes", "  Yes", "  No,", "> No,").Replace(narrow), "/Users/me/PhpstormProjects/pp/dev/.claude/worktrees/todo-texts", false, true},
		{"another question", strings.Replace(narrow, "this project?", "this plugin?", 1), "", false, false},
		{"no dialog", strings.Repeat("─", 60) + "\n>\n" + strings.Repeat("─", 60) + "\n? for shortcuts\n", "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, yes, ok := AgyTrust(tt.capture); got != tt.dir || yes != tt.yes || ok != tt.ok {
				t.Errorf("AgyTrust = %q, %v, %v; want %q, %v, %v", got, yes, ok, tt.dir, tt.yes, tt.ok)
			}
		})
	}
}

func TestAgyInterrupted(t *testing.T) {
	rule := strings.Repeat("─", 60)
	screen := func(above ...string) string {
		return strings.Join(append(append([]string{"● Bash(echo hi)"}, above...), rule, ">", rule, "? for shortcuts", ""), "\n")
	}
	interrupted := "  ⎿  Interrupted · What should Antigravity CLI do instead?"
	tests := []struct {
		name, capture string
		want          bool
	}{
		{"under the box", screen(interrupted, "", ""), true},
		{"a prompt sent since", screen(interrupted, rule, "> carry on"), false},
		{"no interrupt", screen("  ok"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AgyInterrupted(tt.capture); got != tt.want {
				t.Errorf("AgyInterrupted = %v, want %v", got, tt.want)
			}
		})
	}
}

// A draft holding a rule of its own: the box is still the rules around its > row
func TestAgyBoxDraftRule(t *testing.T) {
	rule := strings.Repeat("─", 40)
	capture := strings.Join([]string{"  ok", rule, "> notes", "  " + strings.Repeat("─", 12), "  more", rule, "? for shortcuts", ""}, "\n")
	if top, bottom, ok := AgyBoxAt(plainScreen(capture)); !ok || top != 1 || bottom != 5 {
		t.Errorf("AgyBoxAt = %d, %d, %v; want 1, 5", top, bottom, ok)
	}
	if !AgyIdle(capture) {
		t.Error("AgyIdle = false")
	}
	// A draft past the box's usual height, while agy works: no dialog
	long := []string{rule, "> " + strings.Repeat("word ", 10)}
	for range 30 {
		long = append(long, "  "+strings.Repeat("word ", 10))
	}
	if !AgyBoxBottom(strings.Join(append(long, rule, "esc to cancel     auto · Gemini 3.8 Flash · low"), "\n")) {
		t.Error("AgyBoxBottom(a long draft) = false")
	}
	if AgyBoxBottom("$ \n") {
		t.Error("AgyBoxBottom(a shell) = true")
	}
}

func TestAgyPermission(t *testing.T) {
	rule := strings.Repeat("─", 40)
	prompt := func(asked ...string) []string {
		return append(append([]string{"● Bash(go test ./...) (ctrl+o to expand)", "", "Command", rule, "", "Requesting permission for:"}, asked...),
			"", "Run this command?", "> 1. Yes, run command", "  4. No, cancel", "", "  ↑/↓ Navigate", "esc to cancel     auto · Gemini 3.8 Flash · low")
	}
	tests := []struct {
		name  string
		lines []string
		want  string
	}{
		{"a command", prompt("   go test ./..."), "Bash|go test ./...|Run this command?|true"},
		{"a wrapped command", prompt("   go test ./internal/screen/ ./internal/control/", "   ./internal/agent/"),
			"Bash|go test ./internal/screen/ ./internal/control/ ./internal/agent/|Run this command?|true"},
		{"no tool line", prompt("   ls")[2:], "|ls|Run this command?|true"},
		// Its text in a reply (a worker reading these fixtures), above an input box
		{"quoted in a reply", append(prompt("   ls")[:10], rule, ">", rule, "? for shortcuts"), "|||false"},
		{"no options under it", append(prompt("   ls")[:8], "esc to cancel"), "|||false"},
		{"another footer", append(prompt("   ls")[:11], "? for shortcuts"), "|||false"},
		{"file access exact", []string{
			"File access",
			"──────────────────────────────────────",
			"",
			"Read:",
			"/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "Read|/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git|Allow access to this file?|true"},
		{"file access wrapped path", []string{
			"File access",
			"──────────────────────────────────────",
			"",
			"Read:",
			"/Users/storm/PhpstormProjects/ppf/dev/",
			".claude/worktrees/serve-test-mode/.git",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel     auto · Gemini 4 Neon · high",
		}, "Read|/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git|Allow access to this file?|true"},
		{"file access cursor on 2 with navigate footer", []string{
			"● Write(/tmp/out.txt)",
			"",
			"File access",
			rule,
			"",
			"Write:",
			"/tmp/out.txt",
			"",
			"Allow access to this file?",
			"  1. Yes, allow access",
			"> 2. No, deny access",
			"",
			"  ↑/↓ Navigate · enter Confirm",
			"     auto · Gemini 4 Neon · high",
		}, "Write|/tmp/out.txt|Allow access to this file?|true"},
		{"general numbered menu", []string{
			"Approve this action?",
			"> 1. Yes, continue",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "||Approve this action?|true"},
		{"clipped command dialog without header or rule", []string{
			"Requesting permission for:",
			"   echo hi",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel     accept-edits · Gemini 3.8 Flash · low",
		}, "|echo hi|Run this command?|true"},
		{"clipped file access dialog without header or rule", []string{
			"Read:",
			"/Users/storm/PhpstormProjects/ppf/dev/",
			".claude/worktrees/serve-test-mode/.git",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "Read|/Users/storm/PhpstormProjects/ppf/dev/.claude/worktrees/serve-test-mode/.git|Allow access to this file?|true"},
		{"clipped command containing navigate footer text", []string{
			"Requesting permission for:",
			"   echo '↑/↓ Navigate'",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "|echo '↑/↓ Navigate'|Run this command?|true"},
		{"clipped command containing esc to cancel text", []string{
			"Requesting permission for:",
			"   echo 'esc to cancel'",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "|echo 'esc to cancel'|Run this command?|true"},
		{"clipped command with standalone footer lines inside body", []string{
			"Requesting permission for:",
			"   cat <<'EOF'",
			"   ↑/↓ Navigate",
			"   esc to cancel",
			"   EOF",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "|cat <<'EOF' ↑/↓ Navigate esc to cancel EOF|Run this command?|true"},
		{"clipped styled file path continuation ending in colon", []string{
			"\x1b[1mRead:\x1b[0m",
			"\x1b[37m/tmp/example/\x1b[39m",
			"\x1b[37mreport:\x1b[39m",
			"",
			"\x1b[1mAllow access to this file?\x1b[0m",
			"\x1b[94m> 1. Yes, allow access\x1b[39m",
			"  2. No, deny access",
			"",
			"  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m",
			"\x1b[90mesc to cancel\x1b[39m",
		}, "Read|/tmp/example/report:|Allow access to this file?|true"},
		{"clipped styled file path continuation ending in capitalized colon", []string{
			"\x1b[1mRead:\x1b[0m",
			"\x1b[37m/tmp/example/\x1b[39m",
			"\x1b[37mReport:\x1b[39m",
			"",
			"\x1b[1mAllow access to this file?\x1b[0m",
			"\x1b[94m> 1. Yes, allow access\x1b[39m",
			"  2. No, deny access",
			"",
			"  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m",
			"\x1b[90mesc to cancel\x1b[39m",
		}, "Read|/tmp/example/Report:|Allow access to this file?|true"},
		{"clipped plain file path continuation ending in capitalized colon", []string{
			"Read:",
			"/tmp/example/",
			"Report:",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "Read|/tmp/example/Report:|Allow access to this file?|true"},
		{"clipped active file label without path does not inherit stale path", []string{
			"Read:",
			"/tmp/old.txt",
			"Write:",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "||Allow access to this file?|true"},
		{"clipped styled active bold label without path does not inherit stale path", []string{
			"\x1b[1mRead:\x1b[0m",
			"\x1b[37m/tmp/old.txt\x1b[39m",
			"\x1b[1mWrite:\x1b[0m",
			"",
			"\x1b[1mAllow access to this file?\x1b[0m",
			"\x1b[94m> 1. Yes, allow access\x1b[39m",
			"  2. No, deny access",
			"",
			"  \x1b[94m↑/↓\x1b[0m\x1b[90m Navigate\x1b[39m",
			"\x1b[90mesc to cancel\x1b[39m",
		}, "||Allow access to this file?|true"},
		{"clipped wrapped file path with colon mid-path", []string{
			"Read:",
			"/tmp/example:",
			"/report.txt",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "Read|/tmp/example:/report.txt|Allow access to this file?|true"},
		{"wrapped option continuation ending in question mark", []string{
			"Overwrite existing file?",
			"  1. Yes, overwrite",
			"     Replace it on a later run?",
			"> 2. No, keep it",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "||Overwrite existing file?|true"},
		{"clipped command dialog with internal blank line", []string{
			"Requesting permission for:",
			"   echo one",
			"",
			"   echo two",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "|echo one echo two|Run this command?|true"},
		{"adjacent clipped command blocks keep only bottom active command", []string{
			"Requesting permission for:",
			"   echo hi",
			"Requesting permission for:",
			"   echo bye",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "|echo bye|Run this command?|true"},
		{"adjacent clipped command blocks with internal blank line keep only active command", []string{
			"Requesting permission for:",
			"   echo hi",
			"Requesting permission for:",
			"   echo one",
			"",
			"   echo two",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "|echo one echo two|Run this command?|true"},
		{"adjacent clipped file access blocks keep only bottom active path", []string{
			"Read:",
			"/tmp/old.txt",
			"Read:",
			"/tmp/new.txt",
			"",
			"Allow access to this file?",
			"> 1. Yes, allow access",
			"  2. No, deny access",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "Read|/tmp/new.txt|Allow access to this file?|true"},
		{"earlier permission marker does not attach to unrelated profile menu", []string{
			"Requesting permission for:",
			"   echo hi",
			"",
			"Choose a profile:",
			"> 1. Staging",
			"  2. Production",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "||Choose a profile:|true"},
		{"earlier permission marker does not attach to unrelated question menu", []string{
			"Requesting permission for:",
			"   echo hi",
			"",
			"Which profile should I use?",
			"> 1. Staging",
			"  2. Production",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "||Which profile should I use?|true"},
		{"earlier file access marker does not attach to unrelated question menu", []string{
			"Read:",
			"/tmp/secret.txt",
			"",
			"Which profile should I use?",
			"> 1. Staging",
			"  2. Production",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "||Which profile should I use?|true"},
		{"general numbered menu non-question title", []string{
			"Tool permission",
			rule,
			"",
			"Fetch:",
			"https://example.com/api",
			"",
			"Choose an action:",
			"> 1. Allow once",
			"  2. Deny",
			"",
			"  ↑/↓ Navigate",
			"esc to cancel",
		}, "Fetch|https://example.com/api|Choose an action:|true"},
		{"working spinner with input box", []string{
			"⣷  Generating...",
			rule,
			">",
			rule,
			"esc to cancel     auto · Gemini 4 Neon · high",
		}, "|||false"},
		{"idle input box", []string{
			"  Done.",
			rule,
			">",
			rule,
			"? for shortcuts     auto · Gemini 4 Neon · high",
		}, "|||false"},
		{"numbered list without cursor", []string{
			"Steps:",
			"1. First step",
			"2. Second step",
			"esc to cancel",
		}, "|||false"},
		{"ask_question dialog excluded", []string{
			"Question",
			rule,
			"",
			"Question 1/1: Which color?",
			"",
			"> 1. Red",
			"  2. Blue",
			"",
			"  ↑/↓ Navigate · enter Select · esc Skip",
			"esc to cancel",
		}, "|||false"},
		{"bash auto-run safety check dialog with lowercase navigate footer", []string{
			"● Bash(go test ./...) (ctrl+o to expand)",
			"",
			"Command",
			rule,
			"",
			"Requesting permission for:",
			"   go test ./...",
			"",
			"Reason: the auto-run safety check did not complete",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. Yes, and always allow in this conversation for commands that start with 'go'",
			"  3. Yes, and always allow for commands that start with 'go' (Persist to settings.json)",
			"  4. No, cancel",
			"",
			"  ↑/↓ navigate · 1-4 select · enter confirm · esc deny",
			"     auto · Gemini 4 Neon · high",
		}, "Bash|go test ./... Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"clipped bash auto-run safety check without blank line before title", []string{
			"Requesting permission for:",
			"   git push origin fix-p6-1258",
			"Reason: the auto-run safety check did not complete",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ navigate · 1-2 select · enter confirm · esc deny",
			"     auto · Gemini 4 Neon · medium",
		}, "|git push origin fix-p6-1258 Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"clipped bash wrapped Reason without blank line before title", []string{
			"Requesting permission for:",
			"   git push origin fix-p6-1258",
			"Reason: the auto-run safety check did",
			"not complete",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ navigate · 1-2 select · enter confirm · esc deny",
			"     auto · Gemini 4 Neon · medium",
		}, "|git push origin fix-p6-1258 Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"bash auto-run safety check with wrapped confirm/cancel footer", []string{
			"● Bash(rm -rf build)",
			"",
			"Command",
			rule,
			"",
			"Requesting permission for:",
			"   rm -rf build",
			"",
			"Reason: the auto-run safety check did not complete",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  y/enter confirm ·",
			"  n/esc cancel",
			"     auto · Gemini 4 Neon · high",
		}, "Bash|rm -rf build Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"bash auto-run safety check with split esc cancel footer", []string{
			"● Bash(rm -rf build)",
			"",
			"Command",
			rule,
			"",
			"Requesting permission for:",
			"   rm -rf build",
			"",
			"Reason: the auto-run safety check did not complete",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  y/enter confirm · n/esc",
			"  cancel",
			"  auto · Gemini 4 Neon high",
		}, "Bash|rm -rf build Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"narrow bash auto-run safety check with wrapped option and footer", []string{
			"● Bash(git push origin fix-p6-1258)",
			"",
			"Command",
			rule,
			"",
			"Requesting permission for:",
			"   git push origin fix-p6-1258",
			"",
			"Reason: the auto-run safety check did",
			"not complete",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. Yes, and always allow for commands",
			"     that start with 'git' (Persist to",
			"     settings.json)",
			"",
			"  ↑/↓ navigate · 1-2 select ·",
			"  enter confirm · esc deny",
			"     auto · Gemini 4 Neon · high",
		}, "Bash|git push origin fix-p6-1258 Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"bash auto-run safety check with confirm/cancel footer", []string{
			"● Bash(rm -rf build)",
			"",
			"Command",
			rule,
			"",
			"Requesting permission for:",
			"   rm -rf build",
			"",
			"Reason: the auto-run safety check did not complete",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  y/enter confirm · n/esc cancel",
			"     auto · Gemini 4 Neon · high",
		}, "Bash|rm -rf build Reason: the auto-run safety check did not complete|Run this command?|true"},
		{"clipped bash auto-run safety check without command still detected", []string{
			"Reason: the auto-run safety check did not complete",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. No, cancel",
			"",
			"  ↑/↓ navigate · 1-2 select · enter confirm · esc deny",
			"     auto · Gemini 4 Neon · high",
		}, "||Run this command?|true"},
		{"prose mentioning allow Bash and auto-run safety check above idle box", []string{
			"  The worker hit allow Bash: auto-run safety check did not complete.",
			"  Reason: the auto-run safety check did not complete",
			"  Run this command?",
			"  > 1. Yes, run command",
			"  ↑/↓ navigate · 1-4 select · enter confirm · esc deny",
			rule,
			">",
			rule,
			"? for shortcuts     auto · Gemini 4 Neon · high",
		}, "|||false"},
		{"prose mentioning allow Bash and auto-run safety check while working", []string{
			"  Handling allow Bash: auto-run safety check did not complete in tests.",
			"⣷  Generating...",
			rule,
			">",
			rule,
			"esc to cancel     auto · Gemini 4 Neon · high",
		}, "|||false"},
		{"prose numbered list mentioning auto-run safety check without cursor", []string{
			"Notes on allow Bash: auto-run safety check did not complete:",
			"1. Inspect internal/screen/agy.go",
			"2. Add tests for ↑/↓ navigate",
			"  ↑/↓ navigate · 1-2 select · enter confirm · esc deny",
		}, "|||false"},
		{"multi-line shell command with blank lines inside options 2 and 3", []string{
			"● Bash(printf 'first\\n') (ctrl+o to expand)",
			"",
			"Command",
			rule,
			"",
			"Requesting permission for:",
			"   printf 'first\\n'",
			"   printf 'second\\n'",
			"",
			"   printf 'third\\n' > lines.txt",
			"   ⋯ (1 lines hidden)",
			"",
			"Run this command?",
			"> 1. Yes, run command",
			"  2. Yes, and always allow in this conversation for commands that start with 'printf 'first\\n'",
			"printf 'second\\n'",
			"",
			"printf 'third\\n' > lines.txt",
			"echo done'",
			"  3. Yes, and always allow for commands that start with 'printf 'first\\n'",
			"printf 'second\\n'",
			"",
			"printf 'third\\n' > lines.txt",
			"echo done' (Persist to settings.json)",
			"  4. No, cancel",
			"",
			"  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command",
			"esc to cancel   accept-edits · Gemini Neon · low",
		}, "Bash|printf 'first\\n' printf 'second\\n' printf 'third\\n' > lines.txt ⋯ (1 lines hidden)|Run this command?|true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool, what, title, ok := AgyPermission(strings.Join(tt.lines, "\n") + "\n\n")
			if got := strings.Join([]string{tool, what, title, strconv.FormatBool(ok)}, "|"); got != tt.want {
				t.Errorf("AgyPermission = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestAgyModel(t *testing.T) {
	fixtures := map[string]string{
		"agy-after-question":    "Gemini 3.8 Flash · low",
		"agy-declined":          "Gemini 3.8 Flash · low",
		"agy-draft":             "Gemini 3.8 Flash · low",
		"agy-esc":               "Gemini 3.8 Flash · low",
		"agy-idle-placeholder":  "Gemini 3.8 Flash · low",
		"agy-idle":              "Gemini 3.8 Flash · low",
		"agy-permission-narrow": "Gemini 3.8 Flash · low",
		"agy-permission":        "Gemini 3.8 Flash · low",
		"agy-question":          "Gemini 3.8 Flash · low",
		"agy-working":           "Gemini 3.8 Flash · low",
		"agy-trust":             "Gemini 3.8 Flash · low",
		"agy-trust-worktree":    "Gemini 3.8 Flash · low",
	}
	for name, want := range fixtures {
		if got := AgyModel(golden(t, "testdata/"+name+".txt")); got != want {
			t.Errorf("AgyModel(%s) = %q, want %q", name, got, want)
		}
	}
	rule := strings.Repeat("─", 40)
	for _, tt := range []struct {
		name, capture, want string
	}{
		{"model without effort", rule + "\n> \n" + rule + "\n? for shortcuts   plan · Claude Opus 4.6\n", "Claude Opus 4.6"},
		{"navigate dialog footer", "  ↑/↓ Navigate · enter Confirm\n     auto · Gemini 4 Neon · high\n", "Gemini 4 Neon · high"},
		{"in-session switched model", rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · high\n", "Gemini 4 Neon · high"},
		{"plain prose with middot", "plain text · not a footer\n", ""},
		{"empty screen", "", ""},
	} {
		if got := AgyModel(tt.capture); got != tt.want {
			t.Errorf("%s: AgyModel = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestAgyOnce(t *testing.T) {
	tests := []struct {
		name  string
		label string
		want  bool
	}{
		// The six "once" labels (true)
		{"Yes, run command", "Yes, run command", true},
		{"No, cancel", "No, cancel", true},
		{"Yes, allow access", "Yes, allow access", true},
		{"No, deny access", "No, deny access", true},
		{"Allow once", "Allow once", true},
		{"Deny", "Deny", true},
		// With spaces around it (true)
		{"Yes, run command with spaces", "  Yes, run command  ", true},
		// Options that count as lasting (false)
		{"option 2 from agy-permission.txt", "Yes, and always allow in this conversation for commands that start with 'echo'", false},
		{"option 3 from agy-permission.txt", "Yes, and always allow for commands that start with 'echo' (Persist to settings.json)", false},
		// Lower case (false)
		{"lower case yes, run command", "yes, run command", false},
		// Extended text (false)
		{"Yes, run command and always allow", "Yes, run command and always allow", false},
		// Just "Yes" (false)
		{"Yes", "Yes", false},
		// Empty string (false)
		{"empty string", "", false},
		// With zero-width space at end (false)
		{"zero-width space", "Yes, run command\u200b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AgyOnce(tt.label); got != tt.want {
				t.Errorf("AgyOnce(%q) = %v, want %v", tt.label, got, tt.want)
			}
		})
	}
}
