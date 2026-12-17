package oversight

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func testFilter(t *testing.T) Filter {
	t.Helper()
	f, err := NewFilter([]string{"secretproj"}, "\\bJan Testowy\\b\n")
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
	if _, err := NewFilter([]string{" "}, ""); err == nil {
		t.Error("no restricted project was accepted")
	}
	if _, err := NewFilter([]string{"x"}, "ok\nJan ("); err == nil || strings.Contains(err.Error(), "Jan") {
		t.Errorf("bad pattern: err = %v, want one without the pattern's text", err)
	}
}

func TestRowsCut(t *testing.T) {
	text, kept, lost := Rows([]Row{{Text: "aaaa"}, {"secretproj", ByProject}, {Text: "żółćżółć"}, {Text: "cccc"}}, 4, 15)
	if text != "aaaa\n" || kept != 1 || lost[ByProject] != (Loss{1, 10}) || lost[byRoom].Units != 2 {
		t.Errorf("Rows = %q, %d, %v; want one kept, one blocked, two that don't fit", text, kept, lost)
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
	twice := gone // the same words from another role, with one more quote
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
	if len(m.Choices) != 2 || len(m.Items) != 2 {
		t.Errorf("Choices = %d, Items = %d, want both, and the repeated remark once", len(m.Choices), len(m.Items))
	}
	if !slices.Equal(m.AlreadyOpen, []Dropped{{"Sidebar toggle loses the worker after a reload", 7}, {named.Title, 8}}) {
		t.Errorf("AlreadyOpen = %+v", m.AlreadyOpen)
	}
	if m.Private != 1 || m.Unproven != 6 || m.Joined != 2 {
		t.Errorf("Private, Unproven, Joined = %d, %d, %d; want 1, 6, 2", m.Private, m.Unproven, m.Joined)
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
				return Answer{}, Use{CostUSD: 1}, Fault("limit")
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

func TestWriteFiltersCovered(t *testing.T) {
	for _, covered := range []string{"rows of SecretProj", "token: abcdef123456", "asked by Jan\nTestowy", "See /srv/cedar/backup_ghp_" + strings.Repeat("a", 36) + ".md"} {
		var b strings.Builder
		if err := Write(&b, RoundInfo{}, []RoleAnswer{{Role: Rules, Answer: Answer{Covered: covered}}}, Merged{}, testFilter(t)); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), oneLine(covered)) || !strings.Contains(b.String(), "zatrzymał filtr prywatności") {
			t.Errorf("covered %q is in the report:\n%s", covered, b.String())
		}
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

func TestWriteUnknownState(t *testing.T) {
	var b strings.Builder
	if err := Write(&b, RoundInfo{Unknown: true, Changed: []string{"x"}}, nil, Merged{}, testFilter(t)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "nie wiadomo, czy coś się zmieniło") || strings.Contains(b.String(), "taki sam") {
		t.Errorf("the report hides that the state is unknown:\n%s", b.String())
	}
}

func TestReportOnlyNewFilesInDir(t *testing.T) {
	base := t.TempDir()
	dir, repo := filepath.Join(base, "design"), filepath.Join(base, "design-repo")
	for _, d := range []string{filepath.Join(dir, "round"), repo} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"link": repo, "dangling.md": filepath.Join(repo, "new.md")} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	good := filepath.Join(dir, "round", "report.md")
	if err := WithReport(dir, good, func(io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{good, filepath.Join(repo, "a.md"), filepath.Join(dir, "..", "design-repo", "a.md"), filepath.Join(dir, "link", "a.md"),
		filepath.Join(dir, "dangling.md"), filepath.Join(dir, "projects.toml"), filepath.Join(dir, "missing", "a.md")} {
		err := WithReport(dir, p, func(io.Writer) error { t.Errorf("a round ran for %s", p); return nil })
		if err == nil || strings.Contains(err.Error(), base) {
			t.Errorf("WithReport(%s) = %v, want a refusal without the path", p, err)
		}
	}
	if left, _ := os.ReadDir(repo); len(left) != 0 {
		t.Errorf("files outside the folder: %v", left)
	}
}

func TestWithReport(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.md")
	files := func() (names []string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	fail := errors.New("a role timed out")
	if err := WithReport(dir, path, func(w io.Writer) error { _, _ = io.WriteString(w, "half"); return fail }); !errors.Is(err, fail) || len(files()) != 0 {
		t.Fatalf("err = %v, files %v; want the round's error and no file", err, files())
	}
	whole := func(w io.Writer) error { _, err := io.WriteString(w, "whole"); return err }
	if err := WithReport(dir, path, whole); err != nil || !slices.Equal(files(), []string{"report.md"}) {
		t.Fatalf("err = %v, files %v; want only the report", err, files())
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "whole" {
		t.Errorf("report = %q, %v", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the report's mode: %v, %v", info, err)
	}

	// A file someone else puts at the report's path during the round stays, whether the round fails or not
	for _, roundErr := range []error{fail, nil} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		err := WithReport(dir, path, func(w io.Writer) error {
			if err := os.WriteFile(path, []byte("theirs"), 0o600); err != nil {
				t.Fatal(err)
			}
			return errors.Join(whole(w), roundErr)
		})
		if data, rerr := os.ReadFile(path); err == nil || rerr != nil || string(data) != "theirs" {
			t.Errorf("round error %v: %v, the other file = %q, %v", roundErr, err, data, rerr)
		}
		if roundErr == nil {
			kept := slices.DeleteFunc(files(), func(n string) bool { return n == "report.md" })
			if len(kept) != 1 || !strings.Contains(err.Error(), kept[0]) || strings.Contains(err.Error(), dir) {
				t.Errorf("err = %v, files %v; want the finished report kept and named without its path", err, kept)
			}
		}
	}
}

func TestAlwaysRestricted(t *testing.T) {
	f, err := NewFilter([]string{"another", "acme\u00a0shop", "own/repo.x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"boss-VITAY asks", "boss-ANOTHER asks", "own repo_x", "acme-shop", "acmeshop", "own/\nrepo-x", "own\u00a0repo x"} {
		if f.Why(text) != ByProject {
			t.Errorf("%q got through", text)
		}
	}
	if _, err := NewFilter([]string{"-"}, ""); err == nil {
		t.Error("a name of separators only was accepted")
	}
}

// A deny file with Windows line ends and a byte order mark works like a plain one.
func TestDenyFileLineEnds(t *testing.T) {
	const deny = "Jan Testowy\n\n^Ala Nowa$\n"
	for _, file := range []string{deny, strings.ReplaceAll(deny, "\n", "\r\n"), "\ufeff" + strings.ReplaceAll(deny, "\n", " \r\n")} {
		f, err := NewFilter([]string{"x"}, file)
		if err != nil {
			t.Fatal(err)
		}
		for text, want := range map[string]string{"by Jan Testowy now": ByDeny, "one\r\nAla Nowa\r\ntwo": ByDeny, "plain\r\n": ""} {
			if got := f.Why(text); got != want {
				t.Errorf("deny %q: Why(%q) = %q, want %q", file, text, got, want)
			}
		}
	}
}

// A token is seen right after a filename's separator too.
func TestSecretInFilename(t *testing.T) {
	f := testFilter(t)
	for _, token := range []string{"ghp_" + strings.Repeat("a", 36), "github_pat_" + strings.Repeat("a1", 15), "xoxb-" + strings.Repeat("1a", 10),
		"sk-" + strings.Repeat("a1", 15), "AKIA" + strings.Repeat("A1", 8), "AIza" + strings.Repeat("a", 35)} {
		for _, sep := range []string{"_", "-", ".", "/"} {
			text := "See /srv/cedar/backup" + sep + token + ".md"
			if got := f.Why(text); got != BySecret {
				t.Errorf("Why(%q) = %q, want %q", text, got, BySecret)
			}
			if got, _ := f.Paragraphs("one\n\n" + text + "\n\ntwo"); got != "one\n\n\n\ntwo" {
				t.Errorf("%q stays in %q", text, got)
			}
		}
	}
	for _, text := range []string{"See /srv/cedar/notes.md", "my_skill-list and a-sky_blue.md"} {
		if why := f.Why(text); why != "" {
			t.Errorf("%q is blocked: %s", text, why)
		}
	}
}

// A pattern that names the line end's bytes matches the text as stored.
func TestDenySeesStoredLineEnds(t *testing.T) {
	f, err := NewFilter([]string{"x"}, `Cedar\r\nFinch`)
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Why("by Cedar\r\nFinch"); got != ByDeny {
		t.Errorf("Why = %q, want %q", got, ByDeny)
	}
}

func TestDenyMatches(t *testing.T) {
	f, err := NewFilter([]string{"acme"}, strings.Join([]string{`\bJan Testowy\b`, `A\ B`, `x[ -]y`, `[[:digit:] ]z`, `[] ]q`, `\Qm n\E`, `^first`, `last$`, `\Qp q`}, "\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"Jan\n  Testowy", "Jan\tTestowy", "> by Jan\n> Testowy", "**Jan** Testowy", "Jan\u00a0Testowy", `it:\nJan Testowy`, "about_jan_testowy.md", "a b", "x y", "x-y", "1z", "]q",
		"m\nn", "p\nq", "a\nfirst\nb", "a\nat last\nb"} {
		if f.Why(text) != ByDeny {
			t.Errorf("%q got through", text)
		}
	}
	for _, text := range []string{"Jan and Testowy", "at first, at last, no"} {
		if why := f.Why(text); why != "" {
			t.Errorf("%q is blocked: %s", text, why)
		}
	}
}

// No part of a paragraph with a match stays, however the pattern's alternatives overlap.
func TestParagraphs(t *testing.T) {
	f, err := NewFilter([]string{"secret-proj"}, "Jan|Jan Testowy\nJan Testowy|Testowy Nowak")
	if err != nil {
		t.Fatal(err)
	}
	begin, end := "-----BEGIN RSA "+"PRIVATE KEY-----", "-----END RSA "+"PRIVATE KEY-----"
	for in, want := range map[string]string{
		"one\n\nby Jan Testowy\nand more\n\ntwo":                       "one\n\n\n\n\ntwo",
		"Jan Testowy Nowak\n \ntwo":                                    "\n \ntwo",
		"- one\n  more\n- for secretproj\n  its rest\n2. two\n* three": "- one\n  more\n\n\n2. two\n* three",
		"by secret-\nproj\n- two":                                      "\n\n- two",
		"a\n\n" + begin + "\nbody\n\nbody\n" + end + "\n\nb":           "",
		"a\n\n" + begin + "\n\nbody":                                   "",
		"plain":                                                        "plain",
	} {
		got, lost := f.Paragraphs(in)
		if got != want || (len(lost) == 0) != (in == want) {
			t.Errorf("Paragraphs(%q) = %q, %v; want %q", in, got, lost, want)
		}
	}
}

// The stored values are checked before they are put into a row, and a secret behind JSON's escapes is seen.
func TestRowChecksStoredValues(t *testing.T) {
	f, err := NewFilter([]string{"secret-proj"}, "^Jan Testowy$")
	if err != nil {
		t.Fatal(err)
	}
	for data, want := range map[string]string{
		`{"a":["plain"],"b":{"c":1}}`:                          "",
		`{"title":"Jan Testowy"}`:                              ByDeny,
		`{"a":[{"Jan Testowy":1}]}`:                            ByDeny,
		`{"a":["x",{"b":"token=\"` + "abcdef123456" + `\""}]}`: BySecret,
		`{"token":"` + "abcdef123456" + `"}`:                   BySecret,
		`{"a":"secret\u0070roj"}`:                              ByProject,
	} {
		if r, err := f.Row(json.RawMessage(data), "17: text"); err != nil || r.Why != want {
			t.Errorf("Row(%s) = %+v, %v; want %q", data, r, err, want)
		}
	}
	if r, err := f.Row(map[string]string{"a": "secret", "b": "proj"}, "secret proj"); err != nil || r.Why != ByProject {
		t.Errorf("Row = %+v, %v; want it blocked for what its text puts together", r, err)
	}
}

// A name is judged below the root only, and a link out of it isn't followed.
func TestReadBelow(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "secretproj", "config")
	outside := filepath.Join(base, "outside.md")
	for p, text := range map[string]string{"memory/plain.md": "plain", "memory/secretproj.md": "x", "memory/jan_testowy.md": "x", "../../outside.md": "x"} {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "memory")
	for link, to := range map[string]string{"to-plain.md": "plain.md", "to-project.md": "secretproj.md", "out.md": outside,
		"secretproj-gone.md": filepath.Join(base, "none"), "gone.md": filepath.Join(base, "secretproj-none")} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	f := testFilter(t)
	for name, want := range map[string]string{"plain.md": "", "to-plain.md": "", "secretproj.md": byName + ByProject, "to-project.md": byName + ByProject,
		"jan_testowy.md": byName + ByDeny, "out.md": byLink, "secretproj-gone.md": byName + ByProject} {
		data, why, err := ReadBelow(root, filepath.Join(dir, name), f)
		if err != nil || why != want || (data == "plain") != (want == "") {
			t.Errorf("ReadBelow(%s) = %q, %q, %v; want %q", name, data, why, err, want)
		}
	}
	_, _, err := ReadBelow(root, filepath.Join(dir, "gone.md"), f)
	if got := Fail("read a file", err); got == nil || got.Error() != "read a file: no such file or directory" {
		t.Errorf("a dangling link: %v", got)
	}
}

func TestLabel(t *testing.T) {
	token := "backup_ghp_" + strings.Repeat("a1", 15) + ".md"
	l := Label("project memory", token)
	if !regexp.MustCompile(`^project memory [0-9a-f]{8}$`).MatchString(l) || l != Label("project memory", token) || l == Label("project memory", "b.md") {
		t.Errorf("Label = %q, want the kind and a stable id", l)
	}
}

// No error of a role holds its output.
func TestRunErrorsHoldNoOutput(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	for script, want := range map[string]string{
		"echo 'Jan Testowy' >&2; echo '{\"is_error\":true,\"subtype\":\"Jan\",\"result\":\"Jan Testowy\"}'; exit 1": "ask claude: exit status 1",
		"echo '{\"is_error\":true,\"subtype\":\"Jan\",\"result\":\"Jan Testowy\"}'":                                 "claude reported an error",
		"echo Jan Testowy": "claude gave no JSON answer",
	} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, _, err := Round([]Task{{Role: Rules}}, func(task Task) (Answer, Use, error) {
			return task.Run(context.Background(), bin, "dev", "sonnet", "")
		})
		if err == nil || err.Error() != "rules: "+want {
			t.Errorf("%s: err = %v, want %q", script, err, want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	if _, _, err := (Task{Role: Rules}).Run(ctx, bin, "dev", "sonnet", ""); err == nil || err.Error() != "ask claude: timed out" {
		t.Errorf("after the deadline: %v", err)
	}
}

func TestFail(t *testing.T) {
	_, missing := os.ReadFile(filepath.Join(t.TempDir(), "jan.md"))
	for want, err := range map[string]error{
		"x: no such file or directory": fmt.Errorf("at jan: %w", missing),
		"x: failed":                    errors.New("jan"),
		"x: y: interrupted":            fmt.Errorf("jan: %w", Fail("y", context.Canceled)),
		"x: y; failed":                 errors.Join(Fault("y"), errors.New("jan")),
	} {
		if got := Fail("x", err); got.Error() != want {
			t.Errorf("Fail(%v) = %q, want %q", err, got, want)
		}
	}
	if Fail("x", nil) != nil {
		t.Error("no error became one")
	}
}

// Only findings that say the same are joined.
func TestSame(t *testing.T) {
	base := finding(KindCard, "Release after approval")
	base.Items, base.Proposal = []int{1, 2}, "Enable automatic release after approval"
	for name, c := range map[string]struct {
		change func(*Finding)
		want   bool
	}{
		"other case, spaces and quotes": {func(f *Finding) {
			f.Proposal, f.Items, f.Evidence = "enable  automatic release\nafter approval", []int{2, 1}, nil
		}, true},
		"the opposite proposal": {func(f *Finding) { f.Proposal = "Disable automatic release after approval" }, false},
		"another problem":       {func(f *Finding) { f.Problem = "other" }, false},
		"another title":         {func(f *Finding) { f.Title = "Release after a review" }, false},
		"other items":           {func(f *Finding) { f.Items = []int{1} }, false},
	} {
		other := base
		c.change(&other)
		if got := same(base, other); got != c.want {
			t.Errorf("%s: same = %t, want %t", name, got, c.want)
		}
	}
}

// A name in any of a finding's fields keeps it out of the report.
func TestMergeChecksEveryField(t *testing.T) {
	sources := []Source{{"rules", quote}}
	for name, change := range map[string]func(*Finding){
		"title":    func(f *Finding) { f.Title = "secretproj" },
		"title_en": func(f *Finding) { f.TitleEN = "secretproj" },
		"problem":  func(f *Finding) { f.Problem = "secretproj" },
		"proposal": func(f *Finding) { f.Proposal = "secretproj" },
		"quote":    func(f *Finding) { f.Evidence = []Evidence{{Source: "rules", Quote: "secretproj"}} },
	} {
		fd := finding(KindCard, "Plain")
		change(&fd)
		if m := Merge([]RoleAnswer{{Rules, sources, Answer{Findings: []Finding{fd}}}}, nil, testFilter(t)); m.Private != 1 {
			t.Errorf("%s: %+v, want it stopped by the filter", name, m)
		}
	}
}
