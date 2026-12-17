package oversight

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testFilter(t *testing.T) Filter {
	t.Helper()
	f, err := NewFilter([]string{"secretproj"}, []string{`\bJan Testowy\b`, ""})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFilter(t *testing.T) {
	f := testFilter(t)
	for text, want := range map[string]bool{
		"fix boss-SecretProj's list":         true,
		"asked by jan testowy":               true,
		"api_key = abcdef123456":             true,
		"plain row about the board":          false,
		"the token is in 1Password":          false,
		"first line\nsecond: secretproj row": true,
	} {
		if got := f.Blocks(text); got != want {
			t.Errorf("Blocks(%q) = %t, want %t", text, got, want)
		}
	}
	if _, err := NewFilter([]string{" "}, nil); err == nil {
		t.Error("no restricted project was accepted")
	}
	if _, err := NewFilter([]string{"x"}, []string{"ok", "Jan ("}); err == nil || strings.Contains(err.Error(), "Jan") {
		t.Errorf("bad pattern: err = %v, want one without the pattern's text", err)
	}
	text, n := f.Lines("one\nsecretproj two\nthree by JAN Testowy.")
	if text != "one\n\nthree by […]." || n != 1 {
		t.Errorf("Lines = %q, %d", text, n)
	}
}

func TestRowsCut(t *testing.T) {
	text, kept, blocked, over := testFilter(t).Rows([]string{"aaaa", "secretproj", "żółćżółć", "cccc"}, 4, 15)
	if text != "aaaa\n" || kept != 1 || blocked != 1 || over != 2 {
		t.Errorf("Rows = %q, %d, %d, %d; want one kept, one blocked, two that don't fit", text, kept, blocked, over)
	}
	if got := Cut("żółć", 2); got != "żó [cut]" {
		t.Errorf("Cut = %q", got)
	}
}

const quote = "workers never run go install here"

func finding(kind, title string) Finding {
	return Finding{Title: title, TitleEN: title, Problem: "p", Proposal: "q", Kind: kind,
		Evidence: []Evidence{{Source: "rules", Quote: quote}}}
}

func TestMerge(t *testing.T) {
	sources := []Source{{"rules", "# Rules\n\nAll  workers never run go   install here, ever.\nSecond rule about the sidebar toggle."}}
	open := []OpenItem{{7, "Sidebar toggle loses the selected worker after reload"}, {8, "Other"}}

	choice := finding(KindChoice, "Two rules on the sidebar toggle")
	oneQuote := choice
	choice.Evidence = []Evidence{{Source: "rules", Quote: quote}, {Source: "rules", Quote: "Second rule about the sidebar toggle."}}
	named := finding(KindCard, "Całkiem inne słowa")
	named.OpenItem = 8
	gone := finding(KindCard, "Names an item that isn't open")
	gone.OpenItem = 99
	private := finding(KindCard, "Secretproj leaks")
	invented := finding(KindCard, "Invented")
	invented.Evidence = []Evidence{{Source: "rules", Quote: "this sentence is nowhere"}}
	noSource := finding(KindCard, "Wrong source")
	noSource.Evidence[0].Source = "other"
	remark, closed := finding(KindItem, "Remark"), finding(KindItem, "On a ticked item")
	remark.Items, closed.Items = []int{8, 7}, []int{3}
	again := remark
	again.Title, again.Items = "The same pair", []int{7, 8}

	m := Merge([]RoleAnswer{
		{Auditor, sources, Answer{Findings: []Finding{finding(KindCard, "Sidebar toggle loses the worker after a reload"), named, private, gone}}},
		{Rules, sources, Answer{Findings: []Finding{choice, oneQuote, invented, noSource, finding(KindCard, "Same quote, other title")}}},
		{Cleaner, sources, Answer{Findings: []Finding{remark, closed, again, finding("other", "Unknown kind")}}},
	}, open, testFilter(t))

	if len(m.Cards) != 1 || m.Cards[0].Title != gone.Title || !slices.Equal(m.Cards[0].Roles, []string{Auditor, Rules}) || m.Cards[0].Evidence[0].Line != 3 {
		t.Errorf("Cards = %+v, want the one from both roles with its quote on line 3", m.Cards)
	}
	if len(m.Choices) != 1 || len(m.Items) != 1 {
		t.Errorf("Choices = %d, Items = %d, want 1 each", len(m.Choices), len(m.Items))
	}
	if !slices.Equal(m.AlreadyOpen, []Dropped{{"Sidebar toggle loses the worker after a reload", 7}, {named.Title, 8}}) {
		t.Errorf("AlreadyOpen = %+v", m.AlreadyOpen)
	}
	if m.Private != 1 || m.Unproven != 5 || m.Joined != 2 {
		t.Errorf("Private, Unproven, Joined = %d, %d, %d; want 1, 5, 2", m.Private, m.Unproven, m.Joined)
	}
	if invented.Evidence[0].Line != 0 || choice.Evidence[0].Line != 0 {
		t.Error("Merge wrote into its input")
	}
}

func TestAnswerCheck(t *testing.T) {
	for _, a := range []Answer{{Covered: "all", Count: 1}, {Count: 0}} {
		if a.Check() == nil {
			t.Errorf("%+v passed for a whole answer", a)
		}
	}
	if err := (Answer{Covered: "all"}).Check(); err != nil {
		t.Errorf("zero findings: %v", err)
	}
}

func TestCreateReportOnlyNewFilesInDir(t *testing.T) {
	base := t.TempDir()
	dir, repo := filepath.Join(base, "design"), filepath.Join(base, "design-repo")
	for _, d := range []string{filepath.Join(dir, "round"), repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(repo, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "new.md"), filepath.Join(dir, "dangling.md")); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(dir, "round", "report.md")
	f, err := CreateReport(dir, good)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	for _, p := range []string{good, filepath.Join(repo, "a.md"), filepath.Join(dir, "..", "design-repo", "a.md"), filepath.Join(dir, "link", "a.md"),
		filepath.Join(dir, "dangling.md"), filepath.Join(dir, "projects.toml"), filepath.Join(dir, "missing", "a.md")} {
		if f, err := CreateReport(dir, p); err == nil {
			_ = f.Close()
			t.Errorf("CreateReport(%s) was allowed", p)
		}
	}
	if left, _ := os.ReadDir(repo); len(left) != 0 {
		t.Errorf("files outside the folder: %v", left)
	}
}

func TestFingerprintChanged(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.md")
	state := func() State {
		fp, err := Fingerprint(dir, filepath.Join(dir, "none"))
		if err != nil {
			t.Fatal(err)
		}
		return State{"memory": fp, "list": "same"}
	}
	if err := os.WriteFile(file, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := state()
	if got := Changed(before, state()); len(got) != 0 {
		t.Errorf("Changed = %v without a change", got)
	}
	if err := os.WriteFile(file, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Changed(before, state()); !slices.Equal(got, []string{"memory"}) {
		t.Errorf("Changed = %v, want memory", got)
	}
}

func TestRoleArgsGiveNoTools(t *testing.T) {
	args := RoleArgs("sonnet", "medium", "s")
	if i := slices.Index(args, "--tools"); i < 0 || args[i+1] != "" {
		t.Errorf("args %q don't turn every tool off", args)
	}
	for _, want := range []string{"--restricted", "--safe-mode", "--strict-mcp-config", "--no-session-persistence"} {
		if !slices.Contains(args, want) {
			t.Errorf("args miss %s", want)
		}
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--mcp-config") || strings.HasPrefix(a, "--add-dir") || strings.HasPrefix(a, "--allow") || strings.Contains(a, "dangerously") {
			t.Errorf("args hold %s", a)
		}
	}
	env := roleEnv(func(k string) (string, bool) { return "v", true })
	for _, e := range env {
		if strings.HasPrefix(e, "TMUX") || strings.HasPrefix(e, "DEV_") || strings.HasPrefix(e, "ANTHROPIC_") || e == "CLAUDECODE=v" {
			t.Errorf("a role gets %s", e)
		}
	}
}

// The role's process: an empty folder, the input on stdin, the answer from structured_output.
func TestRunAsksClaudeOnce(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	script := `#!/bin/sh
[ -z "$(ls -A)" ] || exit 3
[ -z "$DEV_AGENT" ] || exit 4
grep -q '=== SOURCE rules' || exit 5
echo '{"is_error":false,"total_cost_usd":0.5,"usage":{"input_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3,"output_tokens":4},"structured_output":{"covered":"all","count":COUNT,"findings":[]}}'
`
	write := func(count string) {
		if err := os.WriteFile(bin, []byte(strings.Replace(script, "COUNT", count, 1)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DEV_AGENT", "x")
	task := Task{Role: Rules, Sources: []Source{{"rules", "text"}}}
	write("0")
	a, use, err := task.Run(context.Background(), bin, "dev", "sonnet", "medium")
	if err != nil || a.Covered != "all" || use != (Use{6, 4, 0.5}) {
		t.Fatalf("Run = %+v, %+v, %v", a, use, err)
	}
	write("2")
	if _, use, err = task.Run(context.Background(), bin, "dev", "sonnet", ""); err == nil || use.CostUSD != 0.5 {
		t.Errorf("a wrong count: %+v, %v; want an error with its cost", use, err)
	}
	script = strings.Replace(script, "echo ", "touch left\necho ", 1)
	write("0")
	t.Setenv("TMPDIR", t.TempDir())
	if _, _, err = task.Run(context.Background(), bin, "dev", "sonnet", ""); err == nil || !strings.Contains(err.Error(), "remove the role's folder") {
		t.Errorf("a file left in the folder: %v; want an error", err)
	}
	for _, out := range []string{"", `{"is_error":true,"subtype":"x"}`, `{"is_error":false}`} {
		if _, _, err := parseAnswer([]byte(out)); err == nil {
			t.Errorf("parseAnswer(%q) passed", out)
		}
	}
}

func TestRoundNeedsEveryRole(t *testing.T) {
	tasks := []Task{{Role: Auditor}, {Role: Rules}, {Role: Cleaner}}
	run := func(fail string) func(Task) (Answer, Use, error) {
		return func(t Task) (Answer, Use, error) {
			if t.Role == fail {
				return Answer{}, Use{CostUSD: 1}, errors.New("limit")
			}
			return Answer{Covered: t.Role}, Use{CostUSD: 1}, nil
		}
	}
	answers, uses, err := Round(tasks, run(Rules))
	if err == nil || !strings.Contains(err.Error(), "rules: limit") || answers != nil || uses[1].CostUSD != 1 {
		t.Errorf("Round = %v, %v, %v; want no answers, the role and what it took", answers, uses, err)
	}
	answers, _, err = Round(tasks, run(""))
	if err != nil || len(answers) != 3 || answers[2].Role != Cleaner || answers[2].Answer.Covered != Cleaner {
		t.Errorf("Round = %+v, %v", answers, err)
	}
}

func TestWrite(t *testing.T) {
	item := finding(KindItem, "Karta\n# zamknięta")
	item.Items, item.Roles = []int{7}, []string{Cleaner}
	var b strings.Builder
	err := Write(&b, RoundInfo{Project: "dev", At: time.Unix(0, 0), Uses: []Use{{1, 2, 0.5}, {1, 2, 0.5}}, Changed: []string{"lista"}, Compared: []string{"lista", "pamięć"}},
		[]RoleAnswer{{Role: Cleaner, Answer: Answer{Covered: "wiersze", Count: 1}}}, Merged{Items: []Finding{item}, AlreadyOpen: []Dropped{{"Tytuł", 9}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"uwagi do istniejących pozycji: 1", "### 1. Karta # zamknięta\n", "pozycja 7", "„Tytuł” (pozycja 9)", "1.00 USD", "zmieniło się: lista"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the report misses %q:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "## Propozycje kart") {
		t.Error("an empty section is printed")
	}
}
