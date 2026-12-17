package oversight

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func rows(texts ...string) []Row {
	var out []Row
	for _, t := range texts {
		out = append(out, Row{Text: t})
	}
	return out
}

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
	text, kept, blocked, over := testFilter(t).Rows(rows("aaaa", "secretproj", "żółćżółć", "cccc"), 4, 15)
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
	sources := []Source{{"rules", "# Rules\n\nAll  workers never run go   install here, ever.\nSecond rule about the sidebar toggle."}, {"skill", "The sidebar toggle stays with the user."}}
	open := []OpenItem{{7, "Sidebar toggle loses the selected worker after reload"}, {8, "Other"}}

	choice := finding(KindChoice, "Two rules on the sidebar toggle")
	oneQuote := choice
	choice.Evidence = []Evidence{{Source: "rules", Quote: quote}, {Source: "skill", Quote: "The sidebar toggle stays with the user."}}
	oneSource := choice
	oneSource.Evidence = []Evidence{{Source: "rules", Quote: quote}, {Source: "rules", Quote: "Second rule about the sidebar toggle."}}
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
	again.Items = []int{7, 8}
	other := again
	other.Title, other.TitleEN = "Another fault of the pair", "Another fault of the pair"
	twice := gone
	twice.NeedsUser, twice.Evidence = true, []Evidence{{Source: "rules", Quote: quote}, {Source: "rules", Quote: "Second rule about the sidebar toggle."}}
	opposite := choice
	opposite.Title, opposite.TitleEN, opposite.Proposal = "Two rules on the sidebar toggle of bosses", "Two rules on the sidebar toggle of bosses", "B"

	m := Merge([]RoleAnswer{
		{Auditor, sources, Answer{Findings: []Finding{finding(KindCard, "Sidebar toggle loses the worker after a reload"), named, private, gone}}},
		{Rules, sources, Answer{Findings: []Finding{choice, opposite, oneQuote, oneSource, invented, noSource, twice, finding(KindCard, "Same quote, other fault")}}},
		{Cleaner, sources, Answer{Findings: []Finding{remark, closed, again, other, finding("other", "Unknown kind")}}},
	}, open, testFilter(t))

	if len(m.Cards) != 2 || m.Cards[0].Title != gone.Title || !slices.Equal(m.Cards[0].Roles, []string{Auditor, Rules}) || m.Cards[0].Evidence[0].Line != 3 {
		t.Fatalf("Cards = %+v, want the one from both roles with its quote on line 3 and the other fault", m.Cards)
	}
	if !m.Cards[0].NeedsUser || len(m.Cards[0].Evidence) != 2 {
		t.Errorf("the joined card = %+v, want both quotes and the user's decision", m.Cards[0])
	}
	if len(m.Choices) != 2 || len(m.Items) != 3 {
		t.Errorf("Choices = %d, Items = %d, want both of one role and all three remarks", len(m.Choices), len(m.Items))
	}
	if !slices.Equal(m.AlreadyOpen, []Dropped{{"Sidebar toggle loses the worker after a reload", 7}, {named.Title, 8}}) {
		t.Errorf("AlreadyOpen = %+v", m.AlreadyOpen)
	}
	if m.Private != 1 || m.Unproven != 6 || m.Joined != 1 {
		t.Errorf("Private, Unproven, Joined = %d, %d, %d; want 1, 6, 1", m.Private, m.Unproven, m.Joined)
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
	if left, err := os.ReadDir(os.Getenv("TMPDIR")); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
	for _, out := range []string{"", `{"is_error":true,"subtype":"x"}`, `{"is_error":false}`, `{"structured_output":{"covered":"all"}}`,
		`{"structured_output":{"covered":"all","count":0,"findings":null}}`} {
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
		[]RoleAnswer{{Role: Cleaner, Answer: Answer{Covered: "wiersze", Count: 1}}}, Merged{Items: []Finding{item}, AlreadyOpen: []Dropped{{"Tytuł", 9}}}, testFilter(t))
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

func TestAlwaysRestricted(t *testing.T) {
	f, err := NewFilter([]string{"another"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"vitay", "another"} {
		if !f.Restricted("boss-" + strings.ToUpper(p) + " asks") {
			t.Errorf("%s got through", p)
		}
	}
}

// A secret can sit behind an escaped quote or a line break of the JSON it is stored in.
func TestRestrictedJSON(t *testing.T) {
	f := testFilter(t)
	for data, want := range map[string]bool{
		`{"a":["plain"],"b":{"c":1}}`:                          false,
		`{"a":["x",{"b":"token=\"` + "abcdef123456" + `\""}]}`: true,
		`{"a":{"secretproj":1}}`:                               true,
		`{"a":"secret\u0070roj"}`:                              true,
		`no json`:                                              true,
	} {
		if got := f.RestrictedJSON([]byte(data)); got != want {
			t.Errorf("RestrictedJSON(%s) = %t, want %t", data, got, want)
		}
	}
	if r, err := f.Row(map[string]string{"shown": "a", "hidden": "secretproj"}, "a"); err != nil || !r.Blocked {
		t.Errorf("Row = %+v, %v; want it blocked for what its text leaves out", r, err)
	}
}

func TestLinesDropWholeKey(t *testing.T) {
	begin, end := "-----BEGIN RSA "+"PRIVATE KEY-----", "-----END RSA "+"PRIVATE KEY-----"
	for in, want := range map[string]string{
		"a\n" + begin + "\nbody one\nbody two\n" + end + "\nb": "a\n\n\n\n\nb",
		"a\n" + begin + "\nbody one\nbody two":                 "a\n\n\n",
		begin + " body " + end + "\nb":                         "\nb",
		end + " " + begin + "\nbody":                           "\n",
	} {
		if got, _ := testFilter(t).Lines(in); got != want {
			t.Errorf("Lines(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLabel(t *testing.T) {
	f := testFilter(t)
	if l, ok := f.Label("memory/dev", "use-recommended.md"); !ok || l != "memory/dev/use-recommended.md" {
		t.Errorf("a plain name = %q, %t", l, ok)
	}
	if l, ok := f.Label("decisions/_all", "SecretProj-rule.md"); ok {
		t.Errorf("a restricted name = %q", l)
	}
	l, ok := f.Label("memory/dev", "jan_testowy.md")
	again, _ := f.Label("memory/dev", "jan_testowy.md")
	other, _ := f.Label("memory/dev", "about-jan-testowy.md")
	if !ok || strings.Contains(l, "testowy") || l != again || l == other {
		t.Errorf("names = %q, %q, %q; want stable ones without the name", l, again, other)
	}
}

func TestWriteFiltersCovered(t *testing.T) {
	for _, covered := range []string{"rows of SecretProj", "token: abcdef123456", "asked by Jan\nTestowy"} {
		var b strings.Builder
		if err := Write(&b, RoundInfo{}, []RoleAnswer{{Role: Rules, Answer: Answer{Covered: covered}}}, Merged{}, testFilter(t)); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), oneLine(covered)) || !strings.Contains(b.String(), "zatrzymał filtr prywatności") {
			t.Errorf("covered %q is in the report:\n%s", covered, b.String())
		}
	}
}

func TestWithReportRetryAfterFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.md")
	fail := errors.New("a role timed out")
	if err := WithReport(dir, path, func(w io.Writer) error { _, _ = io.WriteString(w, "half"); return fail }); !errors.Is(err, fail) {
		t.Fatalf("err = %v, want the round's", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed round left its file: %v", err)
	}
	if err := WithReport(dir, path, func(w io.Writer) error { _, err := io.WriteString(w, "whole"); return err }); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "whole" {
		t.Errorf("report = %q, %v", data, err)
	}
}

func TestFingerprintFollowsLinks(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	file := filepath.Join(outside, "rule.md")
	for link, to := range map[string]string{"file.md": file, "folder": outside, "loop": dir, "self": filepath.Join(dir, "self")} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	var prints []string
	for _, text := range []string{"one", "two"} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		fp, err := Fingerprint(dir)
		if err != nil {
			t.Fatal(err)
		}
		prints = append(prints, fp)
	}
	if prints[0] == prints[1] {
		t.Error("a change behind a link went unseen")
	}
}

func TestSame(t *testing.T) {
	base := finding(KindChoice, "Rules on sending messages contradict")
	base.Roles, base.Proposal = []string{Auditor}, "A: keep the rule on sending messages"
	base.Evidence = []Evidence{{Source: "a", Quote: "one"}, {Source: "b", Quote: "two"}}
	for name, c := range map[string]struct {
		change func(*Finding)
		want   bool
	}{
		"another role's":  {func(f *Finding) {}, true},
		"the same role's": {func(f *Finding) { f.Roles = []string{Auditor} }, false},
		"another rule": {func(f *Finding) {
			f.Evidence = []Evidence{{Source: "a", Quote: "one"}, {Source: "c", Quote: "three"}}
		}, false},
		"other quotes": {func(f *Finding) {
			f.Evidence = []Evidence{{Source: "a", Quote: "four"}, {Source: "b", Quote: "five"}}
		}, false},
		"another proposal": {func(f *Finding) { f.Proposal = "B: delete everything" }, false},
	} {
		other := base
		other.Roles = []string{Rules}
		c.change(&other)
		if got := same(base, other); got != c.want {
			t.Errorf("%s: same = %t, want %t", name, got, c.want)
		}
	}
}

// A name is masked wherever a line of the text or an escape of its JSON breaks it or touches it.
func TestMaskAcrossLines(t *testing.T) {
	f := testFilter(t)
	if text, _ := f.Lines("rule from Jan\n  Testowy here\nnext"); text != "rule from […]\n here\nnext" {
		t.Errorf("Lines = %q", text)
	}
	got, err := f.MaskJSON(map[string]any{"details": "first\nJan Testowy asked", "n": 1797533700, "list": []string{"Jan\tTestowy"}, "Jan Testowy": uint64(1) << 60})
	if want := `{"[…]":1152921504606846976,"details":"first\n[…] asked","list":["[…]"],"n":1797533700}`; err != nil || got != want {
		t.Errorf("MaskJSON = %s, %v; want %s", got, err, want)
	}
	if !f.Blocks(`a quote: it:\nJan Testowy wants`) {
		t.Error("a name after an escaped line break isn't blocked")
	}
	g, err := NewFilter([]string{"acme", "acme-shop", "own/repo.x"}, []string{`A\ B`, `x[ -]y`, `[[:digit:] ]z`, `[] ]q`, `\Qm n\E`, `^first`, `last$`})
	if err != nil {
		t.Fatal(err)
	}
	if text, n := g.Lines("one\nthe acme-\nshop list\nown/\nrepo-x\nend"); text != "one\n\n\n\n\nend" || n != 4 {
		t.Errorf("Lines = %q, %d; want both lines of each wrapped name gone", text, n)
	}
	if _, err := NewFilter([]string{"-"}, nil); err == nil {
		t.Error("a name of separators only was accepted")
	}
	for _, s := range []string{"acme_shop.md", "the Acme shop", "acmeshop"} {
		if !g.Restricted(s) {
			t.Errorf("%q isn't restricted", s)
		}
	}
	if got := g.Mask("m\nn\nfirst\nat last\nend"); got != "[…]\n\n[…]\nat […]\nend" {
		t.Errorf("Mask by line = %q", got)
	}
	if g.Mask("a b, x y, x-y, 1z, ]q") != "[…], […], […], […], […]" {
		t.Errorf("Mask = %q", g.Mask("a b, x y, x-y, 1z, ]q"))
	}
}

func TestWriteUnknownState(t *testing.T) {
	var b strings.Builder
	if err := Write(&b, RoundInfo{Unknown: true, Changed: []string{"x"}}, nil, Merged{}, testFilter(t)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "nie wiadomo, czy coś się zmieniło") || strings.Contains(b.String(), "taki sam") {
		t.Errorf("the report hides that the state is unknown:\n%s", b.String())
	}
}

// A short pattern must not hide the longer name it is part of, in any order.
func TestMaskOverlaps(t *testing.T) {
	deny := []string{`\bJan\b`, `Jan Testowy`, `Testowy Nowak$`, `\Qm n`}
	for range 2 {
		f, err := NewFilter([]string{"acme\u00a0shop"}, deny)
		if err != nil {
			t.Fatal(err)
		}
		for in, want := range map[string]string{
			"for Jan Testowy now":         "for […] now",
			"Jan Testowy\nNowak\nand Jan": "[…]\n\nand […]",
			"m n, plain":                  "[…], plain",
		} {
			if got := f.Mask(in); got != want {
				t.Errorf("Mask(%q) = %q, want %q", in, got, want)
			}
		}
		if !f.Restricted("the acme\u00a0shop list") || !f.Restricted("acme-shop") {
			t.Error("a name with a no-break space isn't restricted")
		}
		slices.Reverse(deny)
	}
}
