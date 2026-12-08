// Package rules reads, validates, and tracks user approvals for decision rule files.
package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/ppf/dev/internal/memory"
)

const (
	// AllScope is the scope directory for rules that apply to every project.
	AllScope = "_all"
	// PickRecommended is the only pick value currently accepted in rule frontmatter.
	PickRecommended = "recommended"
	// MaxChars is the maximum length of a rule file in Unicode characters (runes).
	MaxChars = 3000
)

// ErrSecret is matched with errors.Is when a rule fails the secret check.
var ErrSecret = errors.New("rule contains a secret")

type secretError struct{ msg string }

func (e secretError) Error() string        { return e.msg }
func (e secretError) Is(target error) bool { return target == ErrSecret }

// Types is the single list of allowed frontmatter `type` values.
// More kinds may be added later; internal/todo.Types is updated separately.
var Types = []string{"local_check", "work_order", "draft"}

// Sections is the single ordered list of required H2 headings in every rule file.
var Sections = []string{
	"Kiedy działa",
	"Kiedy nie działa",
	"Co wybieramy i dlaczego",
	"Przykład, który pasuje",
	"Podobny, który nie pasuje",
	"Co zawsze trafia do Ciebie",
	"Z jakich decyzji powstała",
	"Co zmieniono i dlaczego",
}

// Section holds one parsed H2 section of a rule file.
type Section struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// Parsed holds the validated fields and exact content of a rule file.
type Parsed struct {
	Type     string    `json:"type"`
	Pick     string    `json:"pick"`
	Name     string    `json:"name"`
	Summary  string    `json:"summary"`
	Sections []Section `json:"sections"`
	SHA256   string    `json:"sha256"`
	Text     string    `json:"text"`
}

// ValidateScope checks that scope is "_all" or a safe single project name without whitespace or control characters.
func ValidateScope(scope string) error {
	if scope == "" {
		return errors.New("empty scope")
	}
	if scope == AllScope {
		return nil
	}
	if strings.HasPrefix(scope, "_") {
		return fmt.Errorf("invalid scope %q: names starting with '_' are reserved (only %s is allowed)", scope, AllScope)
	}
	if strings.HasPrefix(scope, ".") {
		return fmt.Errorf("invalid scope %q: cannot start with '.'", scope)
	}
	if strings.Contains(scope, "..") {
		return fmt.Errorf("invalid scope %q: cannot contain '..'", scope)
	}
	if strings.ContainsAny(scope, "/\\") || !filepath.IsLocal(scope) || filepath.Base(scope) != scope {
		return fmt.Errorf("invalid scope %q: must be a single directory name", scope)
	}
	if strings.ContainsFunc(scope, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return fmt.Errorf("invalid scope %q: whitespace or control characters not allowed", scope)
	}
	return nil
}

// ParseNumber parses a rule filename ("<number>.md") into a positive integer >= 1 without leading zeros.
func ParseNumber(filename string) (int, error) {
	if !strings.HasSuffix(filename, ".md") {
		return 0, fmt.Errorf("invalid rule filename %q: must end with .md", filename)
	}
	base := strings.TrimSuffix(filename, ".md")
	return ParseNumberString(base)
}

// ParseNumberString parses a rule number string: integer >= 1 without leading zeros or sign.
func ParseNumberString(s string) (int, error) {
	if s == "" {
		return 0, errors.New("invalid rule number: empty")
	}
	if s[0] == '0' {
		if len(s) == 1 {
			return 0, fmt.Errorf("invalid rule number %q: must be 1 or more", s)
		}
		return 0, fmt.Errorf("invalid rule number %q: leading zeros are not allowed", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid rule number %q: must be a positive integer", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid rule number %q: out of range", s)
	}
	return n, nil
}

// SHA256Hex returns the lowercase hex SHA-256 digest of raw.
func SHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Parse validates raw rule bytes against the R1 format, length, control-character, and secret rules.
// The SHA256 digest is computed on the exact raw bytes before any line-ending normalization.
func Parse(raw []byte) (Parsed, error) {
	if !utf8.Valid(raw) {
		return Parsed{}, errors.New("rule file is not valid UTF-8")
	}
	if count := utf8.RuneCount(raw); count > MaxChars {
		return Parsed{}, fmt.Errorf("rule file has %d characters, maximum is %d", count, MaxChars)
	}
	text := string(raw)
	if err := checkRuleSecrets(text); err != nil {
		return Parsed{}, err
	}
	if err := checkControlChars(text); err != nil {
		return Parsed{}, err
	}

	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	ruleType, pick, bodyStart, err := parseFrontmatter(lines)
	if err != nil {
		return Parsed{}, err
	}
	name, summary, sections, err := parseBody(lines[bodyStart:])
	if err != nil {
		return Parsed{}, err
	}
	return Parsed{
		Type:     ruleType,
		Pick:     pick,
		Name:     name,
		Summary:  summary,
		Sections: sections,
		SHA256:   SHA256Hex(raw),
		Text:     text,
	}, nil
}

func checkRuleSecrets(text string) error {
	err := memory.CheckSecrets(text)
	if err == nil {
		return nil
	}
	msg := strings.Replace(err.Error(), "memory entry would contain", "rule contains", 1)
	msg = strings.Replace(msg, "memory entry", "rule", 1)
	return secretError{msg: msg}
}

// IsUnsafeControl reports whether r is a terminal/bidi control character that can conceal or alter display.
func IsUnsafeControl(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	if unicode.IsControl(r) {
		return true
	}
	switch r {
	case '\u061C', '\u200E', '\u200F':
		return true
	}
	return (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069')
}

func checkControlChars(text string) error {
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '\r' {
			if i+size < len(text) && text[i+size] == '\n' {
				i += size
				continue
			}
			return errors.New("rule file contains bare carriage return (\\r)")
		}
		if IsUnsafeControl(r) {
			return fmt.Errorf("rule file contains disallowed control character U+%04X", r)
		}
		i += size
	}
	return nil
}

func parseFrontmatter(lines []string) (ruleType, pick string, bodyStart int, err error) {
	if len(lines) == 0 || lines[0] != "---" {
		return "", "", 0, errors.New("missing frontmatter (file must start with '---')")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return "", "", 0, errors.New("unterminated frontmatter (missing closing '---')")
	}

	seen := map[string]bool{}
	for i := 1; i < end; i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return "", "", 0, fmt.Errorf("frontmatter line %d: expected 'key: value'", i+1)
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if key == "" {
			return "", "", 0, fmt.Errorf("frontmatter line %d: empty key", i+1)
		}
		if seen[key] {
			return "", "", 0, fmt.Errorf("duplicate frontmatter key %q", key)
		}
		seen[key] = true
		switch key {
		case "type":
			ruleType = val
		case "pick":
			pick = val
		default:
			return "", "", 0, fmt.Errorf("unknown frontmatter key %q (only type and pick are allowed)", key)
		}
	}

	if ruleType == "" {
		return "", "", 0, errors.New("missing frontmatter key \"type\"")
	}
	if !slices.Contains(Types, ruleType) {
		return "", "", 0, fmt.Errorf("unsupported type %q (allowed: %s)", ruleType, strings.Join(Types, ", "))
	}
	if pick == "" {
		return "", "", 0, errors.New("missing frontmatter key \"pick\"")
	}
	if pick != PickRecommended {
		return "", "", 0, fmt.Errorf("unsupported pick %q (allowed: %s)", pick, PickRecommended)
	}
	return ruleType, pick, end + 1, nil
}

func parseBody(lines []string) (name, summary string, sections []Section, err error) {
	idx := 0
	for idx < len(lines) && strings.TrimSpace(lines[idx]) == "" {
		idx++
	}
	if idx >= len(lines) {
		return "", "", nil, errors.New("missing rule heading '# <name>'")
	}
	level, headingTitle, isHeading := parseATXHeading(lines[idx])
	if !isHeading || level != 1 {
		return "", "", nil, errors.New("expected rule heading '# <name>' immediately after frontmatter")
	}
	name = headingTitle
	if name == "" {
		return "", "", nil, errors.New("rule name in '# <name>' cannot be empty")
	}
	idx++

	var summaryLines []string
	var rawSections []Section
	inSection := false
	var fenceChar byte
	var fenceCount int

	appendLine := func(line string) {
		if !inSection {
			summaryLines = append(summaryLines, line)
			return
		}
		cur := &rawSections[len(rawSections)-1]
		if cur.Body == "" {
			cur.Body = line
		} else {
			cur.Body += "\n" + line
		}
	}

	for ; idx < len(lines); idx++ {
		line := lines[idx]
		if fenceChar != 0 {
			appendLine(line)
			if isFenceClose(line, fenceChar, fenceCount) {
				fenceChar, fenceCount = 0, 0
			}
			continue
		}
		if ch, n, ok := parseFenceOpen(line); ok {
			fenceChar, fenceCount = ch, n
			appendLine(line)
			continue
		}
		if lvl, title, ok := parseATXHeading(line); ok {
			if lvl == 1 {
				return "", "", nil, errors.New("multiple '# ' headings are not allowed")
			}
			rawSections = append(rawSections, Section{Title: title})
			inSection = true
			continue
		}
		appendLine(line)
	}

	summary = strings.TrimSpace(strings.Join(summaryLines, "\n"))
	if summary == "" {
		return "", "", nil, errors.New("missing summary sentence after '# <name>'")
	}

	seen := make(map[string]bool, len(rawSections))
	for _, s := range rawSections {
		if !slices.Contains(Sections, s.Title) {
			return "", "", nil, fmt.Errorf("unexpected section %q", s.Title)
		}
		if seen[s.Title] {
			return "", "", nil, fmt.Errorf("duplicate section %q", s.Title)
		}
		seen[s.Title] = true
	}
	for _, want := range Sections {
		if !seen[want] {
			return "", "", nil, fmt.Errorf("missing section %q", want)
		}
	}
	for i, want := range Sections {
		if rawSections[i].Title != want {
			return "", "", nil, fmt.Errorf("section %q out of order (expected %q)", rawSections[i].Title, want)
		}
	}
	for i := range rawSections {
		rawSections[i].Body = strings.TrimSpace(rawSections[i].Body)
		if rawSections[i].Body == "" {
			return "", "", nil, fmt.Errorf("section %q is empty", rawSections[i].Title)
		}
	}
	return name, summary, rawSections, nil
}

func trimLeadingSpaces(s string, max int) (string, int) {
	i := 0
	for i < len(s) && s[i] == ' ' && i <= max {
		i++
	}
	return s[i:], i
}

// parseFenceOpen detects a CommonMark fenced code block opener (0-3 spaces, 3+ backticks or tildes).
func parseFenceOpen(line string) (char byte, count int, ok bool) {
	trimmed, indent := trimLeadingSpaces(line, 3)
	if indent > 3 || len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

// isFenceClose detects a CommonMark fenced code block closer matching (char, minCount).
func isFenceClose(line string, char byte, minCount int) bool {
	trimmed, indent := trimLeadingSpaces(line, 3)
	if indent > 3 || len(trimmed) < minCount {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == char {
		n++
	}
	if n < minCount {
		return false
	}
	return strings.Trim(trimmed[n:], " \t") == ""
}

// parseATXHeading detects CommonMark ATX H1 or H2 headings (0-3 leading spaces).
func parseATXHeading(line string) (level int, title string, ok bool) {
	trimmed, indent := trimLeadingSpaces(line, 3)
	if indent > 3 || !strings.HasPrefix(trimmed, "#") {
		return 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == '#' {
		n++
	}
	if n != 1 && n != 2 {
		return 0, "", false
	}
	rest := trimmed[n:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return 0, "", false
	}
	return n, strings.TrimSpace(rest), true
}

// readRegularFileAt opens filename directly through a verified scope directory handle,
// refusing symlinks, non-regular files, and oversized files without TOCTOU races.
func readRegularFileAt(scopeFD int, filename string) ([]byte, error) {
	fd, err := unix.Openat(scopeFD, filename, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, errors.New("rule file must be a regular file, not a symlink")
		}
		return nil, err
	}
	f := os.NewFile(uintptr(fd), filename)
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("rule file must be a regular file")
	}

	// Cap read at worst-case UTF-8 byte length of MaxChars runes + 1 sentinel byte.
	const maxBytes = MaxChars*utf8.UTFMax + 1
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, err
	}
	if len(data) >= maxBytes {
		return nil, fmt.Errorf("rule file exceeds maximum length of %d characters", MaxChars)
	}
	return data, nil
}
