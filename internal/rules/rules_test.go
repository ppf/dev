package rules

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// makeValidRule builds a valid rule using the package's single Sections list.
func makeValidRule(ruleType, pick, name, summary string, overrides map[string]string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("type: " + ruleType + "\n")
	b.WriteString("pick: " + pick + "\n")
	b.WriteString("---\n")
	b.WriteString("# " + name + "\n")
	b.WriteString(summary + "\n")
	for _, sec := range Sections {
		b.WriteString("\n## " + sec + "\n")
		if body, ok := overrides[sec]; ok {
			b.WriteString(body + "\n")
		} else {
			b.WriteString("Treść sekcji: " + sec + ".\n")
		}
	}
	return b.String()
}

func writeRuleFile(t *testing.T, root, scope, name, content string) string {
	t.Helper()
	dir := filepath.Join(root, scope)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	base := t.TempDir()
	return NewStore(filepath.Join(base, "decisions"), filepath.Join(base, "state", "rules", "approvals.jsonl"))
}

func TestParseValidAllTypes(t *testing.T) {
	for _, kind := range Types {
		t.Run(kind, func(t *testing.T) {
			raw := makeValidRule(kind, PickRecommended, "Przykładowa reguła", "Jedno zdanie o tym, co rozstrzyga reguła.", nil)
			p, err := Parse([]byte(raw))
			if err != nil {
				t.Fatalf("Parse(%s) unexpected error: %v", kind, err)
			}
			if p.Type != kind {
				t.Errorf("Type = %q, want %q", p.Type, kind)
			}
			if p.Pick != PickRecommended {
				t.Errorf("Pick = %q, want %q", p.Pick, PickRecommended)
			}
			if p.Name != "Przykładowa reguła" {
				t.Errorf("Name = %q", p.Name)
			}
			if p.Summary != "Jedno zdanie o tym, co rozstrzyga reguła." {
				t.Errorf("Summary = %q", p.Summary)
			}
			if len(p.Sections) != len(Sections) {
				t.Fatalf("len(Sections) = %d, want %d", len(p.Sections), len(Sections))
			}
			for i, want := range Sections {
				if p.Sections[i].Title != want {
					t.Errorf("section[%d] = %q, want %q", i, p.Sections[i].Title, want)
				}
			}
			if p.SHA256 != SHA256Hex([]byte(raw)) {
				t.Errorf("SHA256 mismatch")
			}
			if p.Text != raw {
				t.Errorf("Text does not preserve exact raw bytes")
			}
		})
	}
}

func TestParseBrokenEachWay(t *testing.T) {
	valid := makeValidRule("work_order", PickRecommended, "Nazwa reguły", "Co rozstrzyga.", nil)

	// Build a rule at exact MaxChars and MaxChars+1 runes.
	padBase := makeValidRule("work_order", PickRecommended, "Nazwa", "Zdanie.", map[string]string{
		Sections[0]: "X",
	})
	needExact := MaxChars - utf8.RuneCountInString(padBase)
	exactMax := strings.Replace(padBase, "\nX\n", "\n"+strings.Repeat("ą", needExact+1)+"\n", 1)
	if utf8.RuneCountInString(exactMax) != MaxChars {
		t.Fatalf("setup exactMax = %d runes, want %d", utf8.RuneCountInString(exactMax), MaxChars)
	}
	if _, err := Parse([]byte(exactMax)); err != nil {
		t.Fatalf("exact MaxChars (%d runes) should parse, got: %v", MaxChars, err)
	}
	overMax := strings.Replace(padBase, "\nX\n", "\n"+strings.Repeat("ą", needExact+2)+"\n", 1)
	if utf8.RuneCountInString(overMax) != MaxChars+1 {
		t.Fatalf("setup overMax = %d runes, want %d", utf8.RuneCountInString(overMax), MaxChars+1)
	}

	secretRule := makeValidRule("work_order", PickRecommended, "Sekret", "Zdanie.", map[string]string{
		Sections[0]: "Użyj tokenu ghp_0123456789abcde" + "fghij0123456789abcd do testu.",
	})

	// Swap first two sections for out-of-order test.
	swapped := strings.Replace(valid, "## "+Sections[0], "## __TMP__", 1)
	swapped = strings.Replace(swapped, "## "+Sections[1], "## "+Sections[0], 1)
	swapped = strings.Replace(swapped, "## __TMP__", "## "+Sections[1], 1)

	// CRLF rule is valid and hashes exact bytes.
	crlf := strings.ReplaceAll(valid, "\n", "\r\n")
	if p, err := Parse([]byte(crlf)); err != nil {
		t.Fatalf("CRLF rule should parse, got: %v", err)
	} else if p.SHA256 != SHA256Hex([]byte(crlf)) || p.SHA256 == SHA256Hex([]byte(valid)) {
		t.Fatalf("CRLF SHA256 should match exact CRLF bytes")
	}

	// Code fence inside a valid section containing fake headings is allowed.
	withFenceInSection := makeValidRule("work_order", PickRecommended, "Z blokiem kodu", "Zdanie.", map[string]string{
		Sections[3]: "Przykład:\n```md\n# ignorowany tytuł\n## " + Sections[0] + "\n```",
	})
	if _, err := Parse([]byte(withFenceInSection)); err != nil {
		t.Fatalf("code fence inside section body should parse, got: %v", err)
	}

	// Fenced code blocks inside list items (including unclosed fences terminated by list outdent,
	// fences opened on the list marker line, and nested lists) must not swallow following H2 sections.
	listFenceCases := []struct {
		name string
		body string
	}{
		{
			name: "unclosed fence inside bullet list ended by outdent",
			body: "- przykład:\n  ```md\n  ## udawany nagłówek\n  wiersz kodu",
		},
		{
			name: "closed fence inside ordered list",
			body: "1. krok:\n   ```\n   ## udawany nagłówek\n   ```",
		},
		{
			name: "fence opened on list marker line and ended by outdent",
			body: "- ```\n  kod w punkcie",
		},
		{
			name: "nested list with 4-space indented closed fence",
			body: "- poziom 1:\n  - poziom 2:\n    ```\n    ## udawany nagłówek\n    ```",
		},
		{
			name: "sibling ordered item 2. after 1. keeps list-scoped fence",
			body: "1. pierwszy krok\n2. drugi krok:\n   ```\n   ## udawany nagłówek\n   ```",
		},
		{
			name: "ordered item 2. with fence on marker line after setext heading",
			body: "Wprowadzenie\n===\n2. ```\n   ## udawany nagłówek\n   ```",
		},
		{
			name: "ordered item 2. with fence on marker line after setext dash underline",
			body: "Wprowadzenie\n--\n2. ```\n   ## udawany nagłówek\n   ```",
		},
		{
			name: "ordered item 2. with fence on marker line after H3 heading",
			body: "Wprowadzenie.\n### Podsekcja\n2. ```\n   ## udawany nagłówek\n   ```",
		},
	}
	for _, tc := range listFenceCases {
		raw := makeValidRule("work_order", PickRecommended, "Lista z kodem", "Zdanie.", map[string]string{
			Sections[0]: tc.body,
		})
		if _, err := Parse([]byte(raw)); err != nil {
			t.Fatalf("%s should parse, got: %v", tc.name, err)
		}
	}

	// CommonMark paragraph continuation: an ordered marker != 1 (e.g. "2. ", "3) ", "0. ") or an empty
	// list marker directly after paragraph text does not start a list, so a following required H2 with
	// up to 3 leading spaces parses at top level cleanly.
	paraContCases := []struct {
		name string
		body string
	}{
		{"2. after paragraph text", "Wiersz akapitu.\n2. dalszy ciąg akapitu."},
		{"3) after paragraph text", "Wiersz akapitu.\n3) dalszy ciąg akapitu."},
		{"0. after paragraph text", "Wiersz akapitu.\n0. dalszy ciąg akapitu."},
		{"empty 1. after paragraph text", "Wiersz akapitu.\n1."},
		{"2. after bare === paragraph without preceding text", "===\n2. dalszy ciąg akapitu."},
	}
	for _, tc := range paraContCases {
		raw := makeValidRule("work_order", PickRecommended, "Ciąg akapitu", "Zdanie.", map[string]string{
			Sections[0]: tc.body,
		})
		raw = strings.Replace(raw, "\n\n## "+Sections[1]+"\n", "\n   ## "+Sections[1]+"\n", 1)
		if _, err := Parse([]byte(raw)); err != nil {
			t.Fatalf("%s should parse with 3-space indented next H2, got: %v", tc.name, err)
		}
	}

	// Contrast: "2. " after a blank line, Setext heading underline, or H3 DOES start an ordered list,
	// so a 3-space indented H2 directly under it is inside the list and rejected.
	orderedListStarts := []struct {
		name string
		body string
	}{
		{"2. after blank line", "Wiersz akapitu.\n\n2. prawdziwy punkt listy."},
		{"2. after setext === heading", "Wprowadzenie\n===\n2. Punkt listy"},
		{"2. after setext - heading", "Wprowadzenie\n-\n2. Punkt listy"},
		{"2. after H3 heading", "Wprowadzenie.\n### Podsekcja\n2. Punkt listy"},
	}
	for _, tc := range orderedListStarts {
		raw := makeValidRule("work_order", PickRecommended, "Lista od 2", "Zdanie.", map[string]string{
			Sections[0]: tc.body,
		})
		raw = strings.Replace(raw, "\n\n## "+Sections[1]+"\n", "\n   ## "+Sections[1]+"\n", 1)
		if _, err := Parse([]byte(raw)); err == nil || !strings.Contains(err.Error(), "not allowed inside a list") {
			t.Fatalf("%s + 3-space H2: err = %v, want heading inside list error", tc.name, err)
		}
	}

	// Wrap all 8 H2 sections inside backtick and tilde code fences after the summary.
	bodyStart := strings.Index(valid, "\n## "+Sections[0])
	fencedBacktick := valid[:bodyStart] + "\n```md" + valid[bodyStart:] + "\n```\n"
	fencedTilde := valid[:bodyStart] + "\n~~~md" + valid[bodyStart:] + "\n~~~\n"
	indentedDup := valid + "\n  ## " + Sections[0] + "\nDuplikat z wcięciem.\n"
	fourSpaceHeading := strings.Replace(valid, "## "+Sections[0], "    ## "+Sections[0], 1)

	tests := []struct {
		name    string
		raw     []byte
		wantErr string
	}{
		{"invalid UTF-8", []byte{0xff, 0xfe, 0xfd}, "valid UTF-8"},
		{"over 3000 chars", []byte(overMax), "maximum is 3000"},
		{"contains secret", []byte(secretRule), "rule contains a GitHub token"},
		{"bare CR in body", []byte(makeValidRule("work_order", PickRecommended, "CR", "Zdanie.", map[string]string{Sections[0]: "ukryty\rwidoczny"})), "bare carriage return"},
		{"ESC sequence in name", []byte(makeValidRule("work_order", PickRecommended, "Nazwa\x1b[2K", "Zdanie.", nil)), "disallowed control character"},
		{"ESC sequence in body", []byte(makeValidRule("work_order", PickRecommended, "Nazwa", "Zdanie.", map[string]string{Sections[0]: "tekst \x1b[31mczerwony"})), "disallowed control character"},
		{"C1 CSI control", []byte(makeValidRule("work_order", PickRecommended, "Nazwa", "Zdanie.", map[string]string{Sections[0]: "tekst \u009b2K"})), "disallowed control character"},
		{"NUL control", []byte(makeValidRule("work_order", PickRecommended, "Nazwa", "Zdanie.", map[string]string{Sections[0]: "a\x00b"})), "disallowed control character"},
		{"bidi override", []byte(makeValidRule("work_order", PickRecommended, "Nazwa", "Zdanie.", map[string]string{Sections[0]: "tekst \u202eodwrócony"})), "disallowed control character"},
		{"headings inside backtick code fence", []byte(fencedBacktick), "missing section"},
		{"headings inside tilde code fence", []byte(fencedTilde), "missing section"},
		{"indented duplicate H2", []byte(indentedDup), "duplicate section"},
		{"four-space indented H2 is code block", []byte(fourSpaceHeading), "missing section"},
		{"missing frontmatter", []byte("# Nazwa\nZdanie.\n"), "missing frontmatter"},
		{"unterminated frontmatter", []byte("---\ntype: work_order\npick: recommended\n# Nazwa\n"), "unterminated frontmatter"},
		{"malformed frontmatter line", []byte("---\ntype work_order\npick: recommended\n---\n# Nazwa\n"), "expected 'key: value'"},
		{"duplicate frontmatter key", []byte("---\ntype: work_order\ntype: draft\npick: recommended\n---\n# Nazwa\n"), "duplicate frontmatter key"},
		{"extra frontmatter key", []byte(strings.Replace(valid, "pick: recommended\n", "pick: recommended\nstate: active\n", 1)), "unknown frontmatter key"},
		{"missing type", []byte(strings.Replace(valid, "type: work_order\n", "", 1)), "missing frontmatter key \"type\""},
		{"unsupported type", []byte(strings.Replace(valid, "type: work_order", "type: money", 1)), "unsupported type"},
		{"missing pick", []byte(strings.Replace(valid, "pick: recommended\n", "", 1)), "missing frontmatter key \"pick\""},
		{"unsupported pick", []byte(strings.Replace(valid, "pick: recommended", "pick: first", 1)), "unsupported pick"},
		{"missing heading", []byte(strings.Replace(valid, "# Nazwa reguły\n", "", 1)), "expected rule heading"},
		{"empty heading", []byte(strings.Replace(valid, "# Nazwa reguły", "#   ", 1)), "cannot be empty"},
		{"multiple H1 headings", []byte(valid + "\n# Drugi tytuł\n"), "multiple '# ' headings"},
		{"missing summary", []byte(strings.Replace(valid, "Co rozstrzyga.\n", "", 1)), "missing summary sentence"},
		{"unexpected section", []byte(valid + "\n## Dodatkowa sekcja\nTekst.\n"), "unexpected section"},
		{"duplicate section", []byte(valid + "\n## " + Sections[0] + "\nJeszcze raz.\n"), "duplicate section"},
		{"out of order sections", []byte(swapped), "out of order"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(tt.raw)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %q, want substring %q", err.Error(), tt.wantErr)
			}
			if strings.Contains(err.Error(), "memory entry") {
				t.Errorf("error should be worded for rules, not memory: %q", err.Error())
			}
		})
	}

	// Missing each required section (driven by Sections).
	for _, sec := range Sections {
		t.Run("missing section "+sec, func(t *testing.T) {
			block := "\n## " + sec + "\nTreść sekcji: " + sec + ".\n"
			broken := strings.Replace(valid, block, "\n", 1)
			_, err := Parse([]byte(broken))
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("missing section %q", sec)) {
				t.Errorf("err = %v, want missing section %q", err, sec)
			}
		})
	}

	// Empty each required section (driven by Sections).
	for _, sec := range Sections {
		t.Run("empty section "+sec, func(t *testing.T) {
			broken := makeValidRule("work_order", PickRecommended, "Nazwa", "Zdanie.", map[string]string{
				sec: "   ",
			})
			_, err := Parse([]byte(broken))
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("section %q is empty", sec)) {
				t.Errorf("err = %v, want empty section %q", err, sec)
			}
		})
	}
}

func TestPathScopeNumberAndSymlinkChecks(t *testing.T) {
	for _, bad := range []string{"", "_other", ".hidden", "..", "a/b", "a\\b", "has space", "tab\there"} {
		if err := ValidateScope(bad); err == nil {
			t.Errorf("ValidateScope(%q) = nil, want error", bad)
		}
	}
	for _, good := range []string{AllScope, "dev", "my-project", "app.v2"} {
		if err := ValidateScope(good); err != nil {
			t.Errorf("ValidateScope(%q) = %v, want nil", good, err)
		}
	}

	for _, bad := range []string{"0.md", "01.md", "001.md", "-1.md", "+1.md", "abc.md", "1.txt", ".md"} {
		if _, err := ParseNumber(bad); err == nil {
			t.Errorf("ParseNumber(%q) = nil, want error", bad)
		}
	}
	for _, good := range []struct {
		file string
		want int
	}{{"1.md", 1}, {"2.md", 2}, {"42.md", 42}, {"100.md", 100}} {
		got, err := ParseNumber(good.file)
		if err != nil || got != good.want {
			t.Errorf("ParseNumber(%q) = %d, %v; want %d, nil", good.file, got, err, good.want)
		}
	}

	t.Run("symlink file outside folder rejected", func(t *testing.T) {
		store := newTestStore(t)
		outside := filepath.Join(t.TempDir(), "outside.md")
		valid := makeValidRule("local_check", PickRecommended, "Link", "Zdanie.", nil)
		if err := os.WriteFile(outside, []byte(valid), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(store.Dir, AllScope), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(store.Dir, AllScope, "1.md")); err != nil {
			t.Fatal(err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].State != StateInvalid || !strings.Contains(list[0].Reason, "symlink") {
			t.Fatalf("got %+v, want invalid symlink", list)
		}
		if list[0].Text != "" {
			t.Errorf("symlink target bytes should not be read")
		}
	})

	t.Run("symlink scope dir outside folder rejected without enumerating target", func(t *testing.T) {
		store := newTestStore(t)
		outsideDir := t.TempDir()
		valid := makeValidRule("local_check", PickRecommended, "LinkDir", "Zdanie.", nil)
		if err := os.WriteFile(filepath.Join(outsideDir, "1.md"), []byte(valid), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideDir, "2.md"), []byte(valid), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(store.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(store.Dir, "escaped")); err != nil {
			t.Fatal(err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].State != StateInvalid || list[0].Number != 0 || list[0].Text != "" || !strings.Contains(list[0].Reason, "symlink") {
			t.Fatalf("got %+v, want single invalid symlink scope without enumerated files", list)
		}
	})

	t.Run("symlink decisions root rejected", func(t *testing.T) {
		base := t.TempDir()
		realRoot := filepath.Join(base, "real-decisions")
		valid := makeValidRule("local_check", PickRecommended, "RootLink", "Zdanie.", nil)
		writeRuleFile(t, realRoot, AllScope, "1.md", valid)

		symlinkRoot := filepath.Join(base, "decisions")
		if err := os.Symlink(realRoot, symlinkRoot); err != nil {
			t.Fatal(err)
		}
		store := NewStore(symlinkRoot, filepath.Join(base, "state", "rules", "approvals.jsonl"))
		if list, err := store.Load(); err == nil || !strings.Contains(err.Error(), "symlink") || len(list) != 0 {
			t.Fatalf("Load on symlinked root = (%+v, %v), want symlink error", list, err)
		}
		if _, err := store.Approve(AllScope, 1, SHA256Hex([]byte(valid)), "cli"); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Approve on symlinked root: err = %v, want symlink error", err)
		}
	})

	t.Run("directory named 1.md rejected as non-regular", func(t *testing.T) {
		store := newTestStore(t)
		if err := os.MkdirAll(filepath.Join(store.Dir, AllScope, "1.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].State != StateInvalid || !strings.Contains(list[0].Reason, "regular file") {
			t.Fatalf("got %+v, want invalid non-regular file", list)
		}
	})

	t.Run("bad filename and bad scope reported invalid", func(t *testing.T) {
		store := newTestStore(t)
		valid := makeValidRule("work_order", PickRecommended, "Zły", "Zdanie.", nil)
		writeRuleFile(t, store.Dir, AllScope, "01.md", valid)
		writeRuleFile(t, store.Dir, "_reserved", "2.md", valid)
		if err := os.WriteFile(filepath.Join(store.Dir, "3.md"), []byte(valid), 0o644); err != nil {
			t.Fatal(err)
		}
		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 3 {
			t.Fatalf("len(list) = %d, want 3: %+v", len(list), list)
		}
		for _, r := range list {
			if r.State != StateInvalid {
				t.Errorf("rule %+v: state = %q, want invalid", r, r.State)
			}
		}
	})
}

func TestStateLifecycleAndTransitions(t *testing.T) {
	store := newTestStore(t)
	now := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	store.Now = func() time.Time {
		now = now.Add(time.Minute)
		return now
	}

	v1 := makeValidRule("work_order", PickRecommended, "Kolejność", "Rozstrzyga kolejność.", nil)
	v2 := makeValidRule("work_order", PickRecommended, "Kolejność", "Rozstrzyga kolejność inaczej.", nil)
	rulePath := writeRuleFile(t, store.Dir, AllScope, "1.md", v1)

	mustOne := func(want State) Rule {
		t.Helper()
		list, err := store.Load()
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if len(list) != 1 {
			t.Fatalf("len(list) = %d, want 1: %+v", len(list), list)
		}
		if list[0].State != want {
			t.Fatalf("state = %q (reason %q), want %q", list[0].State, list[0].Reason, want)
		}
		if list[0].Usable() != (want == StateActive) {
			t.Fatalf("Usable() = %v for state %q", list[0].Usable(), want)
		}
		return list[0]
	}

	// 1. waiting
	r := mustOne(StateWaiting)

	// Cannot withdraw before approval.
	if _, err := store.Withdraw(AllScope, 1, "", "cli"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("withdraw waiting: err = %v, want ErrNotApproved", err)
	}

	// 2. waiting -> active
	rec, err := store.Approve(AllScope, 1, r.SHA256, "cli")
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if rec.Action != ActionApprove || rec.Via != "cli" || rec.SHA256 != r.SHA256 || rec.Text != v1 {
		t.Fatalf("unexpected record: %+v", rec)
	}
	r = mustOne(StateActive)
	if r.ApprovedAt == nil || r.ApprovedVia != "cli" {
		t.Fatalf("missing approval metadata: %+v", r)
	}

	// Verify folder 0700 (including newly created parent dev state dir) and file 0600 permissions.
	parentInfo, err := os.Stat(filepath.Dir(filepath.Dir(store.ApprovalsPath)))
	if err != nil {
		t.Fatal(err)
	}
	if perm := parentInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("shared state parent dir perm = %o, want 0700", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(store.ApprovalsPath))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("approvals dir perm = %o, want 0700", perm)
	}
	fileInfo, err := os.Stat(store.ApprovalsPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("approvals file perm = %o, want 0600", perm)
	}

	// Re-approving identical active bytes is refused.
	if _, err := store.Approve(AllScope, 1, r.SHA256, "cli"); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("re-approve active: err = %v, want ErrAlreadyApproved", err)
	}

	// 3. active -> changed
	if err := os.WriteFile(rulePath, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	r = mustOne(StateChanged)
	if r.ApprovedText != v1 || r.Text != v2 {
		t.Fatalf("changed rule missing approved/current text")
	}

	// 4. changed -> approve v2 -> active with v2 -> restore v1 -> changed -> restore v2 -> active
	if _, err := store.Approve(AllScope, 1, r.SHA256, "cli"); err != nil {
		t.Fatalf("Approve v2: %v", err)
	}
	r = mustOne(StateActive)
	if r.ApprovedSHA256 != SHA256Hex([]byte(v2)) || r.ApprovedText != v2 {
		t.Fatalf("approved v2 mismatch: sha=%s", r.ApprovedSHA256)
	}
	if err := os.WriteFile(rulePath, []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	r = mustOne(StateChanged)
	if r.ApprovedText != v2 || r.Text != v1 {
		t.Fatalf("restoring v1 after approving v2 should show changed against v2")
	}
	// Putting exact approved bytes (v2) back makes it active again.
	if err := os.WriteFile(rulePath, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	r = mustOne(StateActive)

	// 5. active -> withdrawn
	if _, err := store.Withdraw(AllScope, 1, r.ApprovedSHA256, "cli"); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	r = mustOne(StateWithdrawn)
	if r.WithdrawnAt == nil || r.WithdrawnVia != "cli" {
		t.Fatalf("missing withdrawal metadata: %+v", r)
	}

	// Withdrawn stays withdrawn even with original approved bytes, and double withdraw is refused.
	if _, err := store.Withdraw(AllScope, 1, "", "cli"); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("double withdraw: err = %v, want ErrNotApproved", err)
	}

	// 6. withdrawn -> active (requires new approval)
	if _, err := store.Approve(AllScope, 1, r.SHA256, "web"); err != nil {
		t.Fatalf("re-approve after withdraw: %v", err)
	}
	r = mustOne(StateActive)
	if r.ApprovedVia != "web" {
		t.Errorf("ApprovedVia = %q, want web", r.ApprovedVia)
	}

	// 7. active -> deleted (file removed)
	if err := os.Remove(rulePath); err != nil {
		t.Fatal(err)
	}
	r = mustOne(StateDeleted)
	if r.Name != "Kolejność" || r.Type != "work_order" || r.ApprovedText != v2 {
		t.Fatalf("deleted rule metadata wrong: %+v", r)
	}

	// 8. deleted -> withdrawn (clears deleted entry from list)
	if _, err := store.Withdraw(AllScope, 1, r.ApprovedSHA256, "cli"); err != nil {
		t.Fatalf("withdraw deleted: %v", err)
	}
	list, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Fatalf("expected 0 rules after withdrawing deleted rule, got %+v", list)
	}
}

func TestActiveEditedToInvalidIsNeverActive(t *testing.T) {
	store := newTestStore(t)
	v1 := makeValidRule("draft", PickRecommended, "Drafty", "Rozstrzyga drafty.", nil)
	p := writeRuleFile(t, store.Dir, AllScope, "3.md", v1)
	if _, err := store.Approve(AllScope, 3, SHA256Hex([]byte(v1)), "cli"); err != nil {
		t.Fatal(err)
	}

	// Break the file by removing frontmatter.
	if err := os.WriteFile(p, []byte("broken rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	list, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].State != StateInvalid || list[0].Usable() {
		t.Fatalf("got %+v, want invalid", list)
	}
	if _, err := store.Approve(AllScope, 3, list[0].SHA256, "cli"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("approve invalid: err = %v, want ErrInvalid", err)
	}
}

func TestMovedRenumberedAndDuplicateFiles(t *testing.T) {
	v1 := makeValidRule("work_order", PickRecommended, "Reguła", "Zdanie.", nil)
	sha := SHA256Hex([]byte(v1))

	t.Run("moved from project to _all loses approval", func(t *testing.T) {
		store := newTestStore(t)
		oldPath := writeRuleFile(t, store.Dir, "app", "1.md", v1)
		if _, err := store.Approve("app", 1, sha, "cli"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(oldPath); err != nil {
			t.Fatal(err)
		}
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)

		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 {
			t.Fatalf("len(list) = %d, want 2: %+v", len(list), list)
		}
		if list[0].Scope != AllScope || list[0].State != StateWaiting {
			t.Errorf("moved rule = %+v, want _all waiting", list[0])
		}
		if list[1].Scope != "app" || list[1].State != StateDeleted {
			t.Errorf("old scope rule = %+v, want app deleted", list[1])
		}
	})

	t.Run("renumbered file loses approval", func(t *testing.T) {
		store := newTestStore(t)
		oldPath := writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, sha, "cli"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(oldPath); err != nil {
			t.Fatal(err)
		}
		writeRuleFile(t, store.Dir, AllScope, "2.md", v1)

		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 {
			t.Fatalf("len(list) = %d, want 2: %+v", len(list), list)
		}
		if list[0].Number != 1 || list[0].State != StateDeleted {
			t.Errorf("rule 1 = %+v, want deleted", list[0])
		}
		if list[1].Number != 2 || list[1].State != StateWaiting {
			t.Errorf("rule 2 = %+v, want waiting", list[1])
		}
	})

	t.Run("duplicate number makes both files invalid", func(t *testing.T) {
		store := newTestStore(t)
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, sha, "cli"); err != nil {
			t.Fatal(err)
		}
		writeRuleFile(t, store.Dir, "app", "1.md", v1)

		list, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 {
			t.Fatalf("len(list) = %d, want 2: %+v", len(list), list)
		}
		for _, r := range list {
			if r.State != StateInvalid || !strings.Contains(r.Reason, "duplicate rule number 1") {
				t.Errorf("duplicate rule = %+v, want invalid duplicate", r)
			}
			if r.Usable() {
				t.Errorf("duplicate rule must never be usable")
			}
		}
		if _, err := store.Approve("app", 1, sha, "cli"); !errors.Is(err, ErrInvalid) {
			t.Errorf("approve duplicate: err = %v, want ErrInvalid", err)
		}
	})
}

func TestFailClosedOnDamagedOrUnreadableApprovals(t *testing.T) {
	v1 := makeValidRule("local_check", PickRecommended, "Sprawdzenie", "Zdanie.", nil)
	sha := SHA256Hex([]byte(v1))

	damagedCases := []struct {
		name    string
		content string
	}{
		{"invalid json", "{not json\n"},
		{"truncated no trailing newline", `{"at":"2026-12-08T18:00:00Z","action":"approve","scope":"_all","number":1,"sha256":"` + sha + `","text":"x","via":"cli"}`},
		{"empty line", "\n"},
		{"unknown field", `{"at":"2026-12-08T18:00:00Z","action":"approve","scope":"_all","number":1,"sha256":"` + sha + `","text":"x","via":"cli","extra":true}` + "\n"},
		{"bad action", `{"at":"2026-12-08T18:00:00Z","action":"force","scope":"_all","number":1,"sha256":"` + sha + `","text":"x","via":"cli"}` + "\n"},
		{"sha256 text mismatch", `{"at":"2026-12-08T18:00:00Z","action":"approve","scope":"_all","number":1,"sha256":"` + sha + `","text":"tampered","via":"cli"}` + "\n"},
		{"missing via", `{"at":"2026-12-08T18:00:00Z","action":"approve","scope":"_all","number":1,"sha256":"` + sha + `","text":"x","via":""}` + "\n"},
	}

	for _, tc := range damagedCases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t)
			writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
			if err := os.MkdirAll(filepath.Dir(store.ApprovalsPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store.ApprovalsPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			list, err := store.Load()
			if !errors.Is(err, ErrApprovals) {
				t.Fatalf("Load err = %v, want ErrApprovals", err)
			}
			for _, r := range list {
				if r.State == StateActive || r.Usable() {
					t.Errorf("rule must not be active when approvals damaged: %+v", r)
				}
			}
			if _, err := store.Approve(AllScope, 1, sha, "cli"); !errors.Is(err, ErrApprovals) {
				t.Errorf("Approve on damaged file: err = %v, want ErrApprovals", err)
			}
		})
	}

	t.Run("unreadable approvals file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0000")
		}
		store := newTestStore(t)
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, sha, "cli"); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(store.ApprovalsPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(store.ApprovalsPath, 0o600) })

		list, err := store.Load()
		if !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load err = %v, want ErrApprovals", err)
		}
		for _, r := range list {
			if r.State == StateActive || r.Usable() {
				t.Errorf("rule must not be active when approvals unreadable: %+v", r)
			}
		}
	})
}

func TestApproveRefusesChangedFileBetweenShowAndApprove(t *testing.T) {
	store := newTestStore(t)
	v1 := makeValidRule("work_order", PickRecommended, "Pierwotna", "Zdanie.", nil)
	v2 := makeValidRule("work_order", PickRecommended, "Zmieniona", "Zdanie.", nil)
	p := writeRuleFile(t, store.Dir, AllScope, "1.md", v1)

	shownSHA := SHA256Hex([]byte(v1))
	// File changes after showing, before approving.
	if err := os.WriteFile(p, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Approve(AllScope, 1, shownSHA, "cli"); !errors.Is(err, ErrChanged) {
		t.Fatalf("Approve after file edit: err = %v, want ErrChanged", err)
	}
	list, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].State != StateWaiting {
		t.Fatalf("rule should remain waiting, got %+v", list)
	}
}

func TestConcurrentApprovals(t *testing.T) {
	store := newTestStore(t)
	const n = 10
	hashes := make([]string, n)
	for i := 1; i <= n; i++ {
		body := makeValidRule("work_order", PickRecommended, fmt.Sprintf("Reguła %d", i), "Zdanie.", nil)
		writeRuleFile(t, store.Dir, AllScope, fmt.Sprintf("%d.md", i), body)
		hashes[i-1] = SHA256Hex([]byte(body))
	}

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(num int, sha string) {
			defer wg.Done()
			_, errs[num-1] = store.Approve(AllScope, num, sha, "cli")
		}(i, hashes[i-1])
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent approve #%d failed: %v", i+1, err)
		}
	}

	list, err := store.Load()
	if err != nil {
		t.Fatalf("Load after concurrent approvals: %v", err)
	}
	if len(list) != n {
		t.Fatalf("len(list) = %d, want %d", len(list), n)
	}
	for _, r := range list {
		if r.State != StateActive {
			t.Errorf("rule #%d state = %q, want active", r.Number, r.State)
		}
	}

	// Two concurrent approvals of the exact same rule: exactly one succeeds, one gets ErrAlreadyApproved, log intact.
	sameBody := makeValidRule("local_check", PickRecommended, "Wspólna", "Zdanie.", nil)
	writeRuleFile(t, store.Dir, "app", "99.md", sameBody)
	sameSHA := SHA256Hex([]byte(sameBody))
	sameErrs := make([]error, 2)
	var wg2 sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg2.Add(1)
		go func(idx int) {
			defer wg2.Done()
			_, sameErrs[idx] = store.Approve("app", 99, sameSHA, "cli")
		}(i)
	}
	wg2.Wait()
	var okCount, alreadyCount int
	for _, e := range sameErrs {
		switch {
		case e == nil:
			okCount++
		case errors.Is(e, ErrAlreadyApproved):
			alreadyCount++
		default:
			t.Errorf("unexpected concurrent same-rule error: %v", e)
		}
	}
	if okCount != 1 || alreadyCount != 1 {
		t.Errorf("same-rule concurrent results: ok=%d already=%d, want 1 and 1", okCount, alreadyCount)
	}
}

func TestListProjectFilter(t *testing.T) {
	store := newTestStore(t)
	v := makeValidRule("work_order", PickRecommended, "Test", "Zdanie.", nil)
	writeRuleFile(t, store.Dir, AllScope, "1.md", v)
	writeRuleFile(t, store.Dir, "alpha", "2.md", v)
	writeRuleFile(t, store.Dir, "beta", "3.md", v)

	filtered, err := store.List("alpha")
	if err != nil {
		t.Fatal(err)
	}
	gotNums := make([]int, len(filtered))
	for i, r := range filtered {
		gotNums[i] = r.Number
	}
	if !slices.Equal(gotNums, []int{1, 2}) {
		t.Errorf("List(alpha) numbers = %v, want [1 2]", gotNums)
	}
}

func TestDiff(t *testing.T) {
	if got := Diff("a\nb\n", "a\nb\n"); got != "" {
		t.Errorf("identical diff = %q, want empty", got)
	}
	d := Diff("a\nb\nc\n", "a\nB\nc\n")
	if !strings.Contains(d, "-b\n") || !strings.Contains(d, "+B\n") {
		t.Errorf("diff missing change:\n%s", d)
	}
	// Trailing newline difference must produce non-empty diff.
	dNL := Diff("a\nb\n", "a\nb")
	if dNL == "" || !strings.Contains(dNL, "No newline") {
		t.Errorf("trailing newline diff = %q, want non-empty note", dNL)
	}
	// CRLF vs LF difference must produce non-empty diff.
	dCR := Diff("a\nb\n", "a\r\nb\n")
	if dCR == "" || !strings.Contains(dCR, "\\r") {
		t.Errorf("CRLF diff = %q, want visible \\r", dCR)
	}
}

func TestPausedIsNotUsable(t *testing.T) {
	r := Rule{State: StatePaused}
	if r.Usable() {
		t.Fatal("paused rule must not be usable")
	}
}

func TestDamagedWithdrawalFailsClosed(t *testing.T) {
	v1 := makeValidRule("local_check", PickRecommended, "Reguła 1", "Zdanie.", nil)
	v2 := makeValidRule("local_check", PickRecommended, "Reguła 1 zmiana", "Zdanie.", nil)

	t.Run("withdrawal damaged to unused number does not leave rule active", func(t *testing.T) {
		store := newTestStore(t)
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Withdraw(AllScope, 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(store.ApprovalsPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 lines, got %d", len(lines))
		}
		// Corrupt the withdrawal row's number from 1 to unused 2.
		lines[1] = strings.Replace(lines[1], `"number":1`, `"number":2`, 1)
		if err := os.WriteFile(store.ApprovalsPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		list, err := store.Load()
		if !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load err = %v, want ErrApprovals", err)
		}
		for _, r := range list {
			if r.State == StateActive || r.Usable() {
				t.Fatalf("rule must not be active after damaged withdrawal: %+v", r)
			}
		}
	})

	t.Run("double withdrawal fails closed", func(t *testing.T) {
		store := newTestStore(t)
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Withdraw(AllScope, 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(store.ApprovalsPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		lines = append(lines, lines[1])
		if err := os.WriteFile(store.ApprovalsPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("double withdrawal err = %v, want ErrApprovals", err)
		}
	})

	t.Run("withdrawal hash mismatch against outstanding approval fails closed", func(t *testing.T) {
		store := newTestStore(t)
		p := writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v2), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Approve(AllScope, 1, SHA256Hex([]byte(v2)), "cli"); err != nil {
			t.Fatal(err)
		}
		// Append a withdrawal referencing v1 instead of the currently outstanding v2.
		raw, err := os.ReadFile(store.ApprovalsPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		badWithdraw := strings.Replace(lines[0], `"action":"approve"`, `"action":"withdraw"`, 1)
		if err := os.WriteFile(store.ApprovalsPath, []byte(string(raw)+badWithdraw+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("mismatched withdrawal err = %v, want ErrApprovals", err)
		}
	})

	t.Run("withdrawal missing text or sha256 fails closed", func(t *testing.T) {
		store := newTestStore(t)
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		if _, err := store.Approve(AllScope, 1, SHA256Hex([]byte(v1)), "cli"); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(store.ApprovalsPath)
		if err != nil {
			t.Fatal(err)
		}
		emptyWithdraw := `{"at":"2026-12-08T18:10:00Z","action":"withdraw","scope":"_all","number":1,"sha256":"","text":"","via":"cli"}` + "\n"
		if err := os.WriteFile(store.ApprovalsPath, append(raw, []byte(emptyWithdraw)...), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("empty withdrawal err = %v, want ErrApprovals", err)
		}
	})
}

func TestSymlinkedApprovalsDirLockAndJournalRefused(t *testing.T) {
	v1 := makeValidRule("local_check", PickRecommended, "Reguła", "Zdanie.", nil)
	sha := SHA256Hex([]byte(v1))

	t.Run("symlinked approvals directory is neither read, written, nor chmodded", func(t *testing.T) {
		base := t.TempDir()
		backupDir := filepath.Join(base, "backup-rules")
		rulesDir := filepath.Join(base, "decisions")
		writeRuleFile(t, rulesDir, AllScope, "1.md", v1)

		// Seed a real approval in backupDir, then set backupDir to 0755 to verify Approve does not chmod it.
		backupStore := NewStore(rulesDir, filepath.Join(backupDir, "approvals.jsonl"))
		if _, err := backupStore.Approve(AllScope, 1, sha, "cli"); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(backupDir, 0o755); err != nil {
			t.Fatal(err)
		}
		origLog, err := os.ReadFile(filepath.Join(backupDir, "approvals.jsonl"))
		if err != nil {
			t.Fatal(err)
		}

		// Point <state>/rules symlink to backupDir.
		stateParent := filepath.Join(base, "state")
		if err := os.MkdirAll(stateParent, 0o755); err != nil {
			t.Fatal(err)
		}
		linkRulesDir := filepath.Join(stateParent, "rules")
		if err := os.Symlink(backupDir, linkRulesDir); err != nil {
			t.Fatal(err)
		}

		store := NewStore(rulesDir, filepath.Join(linkRulesDir, "approvals.jsonl"))
		list, err := store.Load()
		if !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load on symlinked approvals dir: err = %v, want ErrApprovals", err)
		}
		for _, r := range list {
			if r.State == StateActive || r.Usable() {
				t.Fatalf("rule must not be active through symlinked approvals dir: %+v", r)
			}
		}
		if _, err := store.Approve(AllScope, 1, sha, "cli"); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Approve on symlinked approvals dir: err = %v, want ErrApprovals", err)
		}

		// Verify backupDir permissions and log contents were untouched.
		info, err := os.Stat(backupDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o755 {
			t.Errorf("backupDir perm changed to %o, want 0755 untouched", perm)
		}
		afterLog, err := os.ReadFile(filepath.Join(backupDir, "approvals.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if string(afterLog) != string(origLog) {
			t.Errorf("backup approvals.jsonl was modified")
		}
	})

	t.Run("symlinked approvals.lock and approvals.jsonl refused", func(t *testing.T) {
		store := newTestStore(t)
		writeRuleFile(t, store.Dir, AllScope, "1.md", v1)
		stateDir := filepath.Dir(store.ApprovalsPath)
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "other")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(stateDir, approvalsLockName)
		if err := os.Symlink(target, lockPath); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load with symlink lock: err = %v, want ErrApprovals", err)
		}
		if _, err := store.Approve(AllScope, 1, sha, "cli"); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Approve with symlink lock: err = %v, want ErrApprovals", err)
		}
		if err := os.Remove(lockPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, store.ApprovalsPath); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Load with symlink jsonl: err = %v, want ErrApprovals", err)
		}
		if _, err := store.Approve(AllScope, 1, sha, "cli"); !errors.Is(err, ErrApprovals) {
			t.Fatalf("Approve with symlink jsonl: err = %v, want ErrApprovals", err)
		}
	})
}

func TestSecretRuleWithholdsTextOnLoad(t *testing.T) {
	store := newTestStore(t)
	token := "ghp_0123456789abcde" + "fghij0123456789abcd"
	bad := makeValidRule("work_order", PickRecommended, "Sekret", "Zdanie.", map[string]string{
		Sections[0]: "token " + token,
	})
	writeRuleFile(t, store.Dir, AllScope, "1.md", bad)

	list, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("len = %d, want 1", len(list))
	}
	r := list[0]
	if r.State != StateInvalid || !strings.Contains(r.Reason, "rule contains a GitHub token") {
		t.Fatalf("got state=%q reason=%q", r.State, r.Reason)
	}
	if r.Text != "" || strings.Contains(r.Reason, token) {
		t.Fatalf("secret leaked in Rule fields: text=%q reason=%q", r.Text, r.Reason)
	}
}
