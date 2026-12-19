package memory

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// GlobalScope holds cross-project memory entries and shared _global/AGENTS.md.
	GlobalScope = "_global"
	// ManagerScope holds manager-only memory entries.
	ManagerScope = "manager"
	// IndexFile is the Claude-compatible directory index file per scope.
	IndexFile = "MEMORY.md"
	// GlobalRulesFile is the canonical cross-model global rules file inside _global.
	GlobalRulesFile = "AGENTS.md"
	// IndexLineWarn is Claude Code's line limit after which MEMORY.md is truncated.
	IndexLineWarn = 200
)

var validTypes = []string{"feedback", "project", "user", "reference"}

var reservedTopicBases = []string{"memory", "agents", "rules", "claude", "gemini"}

var indexLinkRe = regexp.MustCompile(`\]\(([^)]+\.md)\)`)

// Topic represents one memory entry (<id>.md) inside a scope directory.
type Topic struct {
	ID          string    `json:"id"`
	File        string    `json:"file"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Type        string    `json:"type,omitempty"`
	Updated     string    `json:"updated,omitempty"`
	Source      string    `json:"source,omitempty"`
	Body        string    `json:"body"`
	ModTime     time.Time `json:"mod_time,omitempty"`
}

// SearchHit describes one search match in a scope topic.
type SearchHit struct {
	Scope       string `json:"scope"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Type        string `json:"type,omitempty"`
	Snippet     string `json:"snippet,omitempty"`
}

// ValidateScope checks that scope is "_global", "manager", or a safe single path component.
func ValidateScope(scope string) error {
	if scope == "" {
		return errors.New("memory: empty scope")
	}
	if scope == GlobalScope || scope == ManagerScope {
		return nil
	}
	if err := validateComponent(scope, "scope"); err != nil {
		return err
	}
	if strings.HasPrefix(scope, "_") {
		return fmt.Errorf("memory: invalid scope %q: names starting with _ are reserved", scope)
	}
	return nil
}

// ValidateTopic checks that name is a safe topic id (with or without ".md") and not a reserved filename.
func ValidateTopic(name string) error {
	base := strings.TrimSuffix(name, ".md")
	if err := validateComponent(base, "topic"); err != nil {
		return err
	}
	// Each normalization would strip one more and name another note
	if strings.HasSuffix(base, ".md") {
		return fmt.Errorf("memory: invalid topic %q: more than one .md", name)
	}
	if slices.Contains(reservedTopicBases, strings.ToLower(base)) {
		return fmt.Errorf("memory: topic name %q is reserved", base)
	}
	return nil
}

func validateComponent(s, kind string) error {
	if s == "" {
		return fmt.Errorf("memory: empty %s", kind)
	}
	if strings.HasPrefix(s, ".") {
		return fmt.Errorf("memory: invalid %s %q: cannot start with '.'", kind, s)
	}
	if strings.Contains(s, "..") {
		return fmt.Errorf("memory: invalid %s %q: cannot contain '..'", kind, s)
	}
	if strings.ContainsAny(s, "/\\") {
		return fmt.Errorf("memory: invalid %s %q: path separators not allowed", kind, s)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return fmt.Errorf("memory: invalid %s %q: whitespace or control characters not allowed", kind, s)
	}
	return nil
}

// TopicID normalizes a topic name or filename to its base ID after validation.
func TopicID(name string) (string, error) {
	if err := ValidateTopic(name); err != nil {
		return "", err
	}
	return strings.TrimSuffix(name, ".md"), nil
}

// ScopeDir returns <root>/<scope> after validating scope.
func ScopeDir(root, scope string) (string, error) {
	if root == "" {
		return "", errors.New("memory: empty root directory")
	}
	if err := ValidateScope(scope); err != nil {
		return "", err
	}
	return filepath.Join(root, scope), nil
}

// CheckScopeContained verifies that root (if present) and <root>/<scope> (if present) are real directories
// (not symlinks) with the resolved scope directory directly under the resolved root, and that its MEMORY.md
// index (if present) is a regular file (not a symlink) contained within the scope directory.
func CheckScopeContained(root, scope string) error {
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return err
	}
	root = filepath.Clean(root)
	fiRoot, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("memory: stat root: %w", err)
	}
	if fiRoot.Mode()&os.ModeSymlink != 0 {
		return errors.New("memory: memory root is a symlink")
	}
	if !fiRoot.IsDir() {
		return errors.New("memory: memory root is not a directory")
	}
	fiDir, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("memory: stat scope %s: %w", scope, err)
	}
	if fiDir.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("memory: scope %q is a symlink, refusing redirected scope directory", scope)
	}
	if !fiDir.IsDir() {
		return fmt.Errorf("memory: scope %s is not a directory", scope)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("memory: resolve root: %w", err)
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("memory: resolve scope %s: %w", scope, err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedDir)
	if err != nil || rel != scope {
		return fmt.Errorf("memory: scope %q escapes memory root", scope)
	}
	idxPath := filepath.Join(dir, IndexFile)
	ifi, err := os.Lstat(idxPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("memory: stat %s index: %w", scope, err)
	}
	if ifi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("memory: %s/%s is a symlink, refusing redirected index", scope, IndexFile)
	}
	if !ifi.Mode().IsRegular() {
		return fmt.Errorf("memory: %s/%s is not a regular file", scope, IndexFile)
	}
	if _, ok := safeSubpath(dir, idxPath); !ok {
		return fmt.Errorf("memory: %s/%s escapes scope directory", scope, IndexFile)
	}
	return nil
}

// ListScopes returns sorted scope directories under root, or nil when root does not exist.
func ListScopes(root string) ([]string, error) {
	if root == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: list scopes: %w", err)
	}
	var scopes []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			if info, serr := os.Stat(filepath.Join(root, name)); serr == nil && info.IsDir() {
				scopes = append(scopes, name)
			}
		}
	}
	slices.Sort(scopes)
	return scopes, nil
}

// ListTopics reads all valid topic markdown files in <root>/<scope>, sorted by ID.
// Dangling symlinks or unreadable topic files are skipped gracefully (use ListTopicsWithWarnings to inspect them).
func ListTopics(root, scope string) ([]Topic, error) {
	topics, _, err := ListTopicsWithWarnings(root, scope)
	return topics, err
}

// ListTopicsWithWarnings reads all valid topic markdown files in <root>/<scope>, sorted by ID,
// skipping dangling symlinks or unreadable files and returning diagnostic warnings for each skipped entry.
func ListTopicsWithWarnings(root, scope string) ([]Topic, []string, error) {
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("memory: list topics in %s: %w", scope, err)
	}
	var topics []Topic
	var warnings []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".md") {
			continue
		}
		base := strings.TrimSuffix(name, ".md")
		if slices.Contains(reservedTopicBases, strings.ToLower(base)) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if e.Type()&fs.ModeSymlink != 0 {
			resolved, ok := safeSubpath(dir, fullPath)
			if !ok {
				warnings = append(warnings, fmt.Sprintf("%s/%s: symlink resolves outside scope (skipped)", scope, name))
				continue
			}
			if _, serr := os.Stat(resolved); serr != nil {
				warnings = append(warnings, fmt.Sprintf("%s/%s: dangling symlink (skipped: %v)", scope, name, serr))
				continue
			}
		}
		t, err := readTopicFile(fullPath, base)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s/%s: unreadable (%v)", scope, name, err))
			continue
		}
		topics = append(topics, t)
	}
	slices.SortFunc(topics, func(a, b Topic) int { return cmp.Compare(a.ID, b.ID) })
	return topics, warnings, nil
}

// GetTopicRaw returns the validated raw markdown bytes of <root>/<scope>/<id>.md after safeSubpath verification.
func GetTopicRaw(root, scope, topic string) ([]byte, error) {
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return nil, err
	}
	id, err := TopicID(topic)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, id+".md")
	if _, ok := safeSubpath(dir, path); !ok {
		return nil, fmt.Errorf("memory: topic %q resolves outside %s", id, scope)
	}
	return os.ReadFile(path)
}

// GetTopic reads a single topic from <root>/<scope>/<id>.md.
func GetTopic(root, scope, topic string) (Topic, error) {
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return Topic{}, err
	}
	id, err := TopicID(topic)
	if err != nil {
		return Topic{}, err
	}
	path := filepath.Join(dir, id+".md")
	if _, ok := safeSubpath(dir, path); !ok {
		return Topic{}, fmt.Errorf("memory: topic %q resolves outside %s", id, scope)
	}
	return readTopicFile(path, id)
}

// SetOptions controls partial updates vs full replacement in SetTopicWithOptions.
type SetOptions struct {
	Replace bool // true: wipe unspecified fields; false: preserve existing topic fields not explicitly set
	NameSet bool
	DescSet bool
	TypeSet bool
	BodySet bool
}

// SetTopic creates or partially updates <root>/<scope>/<id>.md (preserving unspecified non-empty existing fields).
func SetTopic(root, scope string, t Topic, now time.Time) (path string, warnLines int, err error) {
	return SetTopicWithOptions(root, scope, t, SetOptions{
		NameSet: t.Name != "",
		DescSet: t.Description != "",
		TypeSet: t.Type != "",
		BodySet: t.Body != "",
	}, now)
}

// SetTopicWithOptions atomically writes <root>/<scope>/<id>.md after running ValidateScope/ValidateTopic and CheckSecrets,
// merging with existing topic fields unless opts.Replace is true, and updates MEMORY.md under a directory flock.
// warnLines is > 0 when MEMORY.md exceeds IndexLineWarn lines. An error with a path: the topic is written, its index line not.
func SetTopicWithOptions(root, scope string, t Topic, opts SetOptions, now time.Time) (path string, warnLines int, err error) {
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return "", 0, err
	}
	id, err := TopicID(t.ID)
	if err != nil {
		return "", 0, err
	}
	t.ID = id
	t.File = id + ".md"
	if t.Type != "" && !slices.Contains(validTypes, t.Type) {
		return "", 0, fmt.Errorf("memory: invalid type %q (want one of %s)", t.Type, strings.Join(validTypes, ", "))
	}
	if err := CheckScopeContained(root, scope); err != nil {
		return "", 0, err
	}
	if err := checkRegularFile(dir, t.File, true); err != nil {
		return "", 0, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, fmt.Errorf("memory: create scope dir %s: %w", scope, err)
	}

	targetPath := filepath.Join(dir, t.File)

	err = withScopeLock(dir, func() error {
		if err := CheckScopeContained(root, scope); err != nil {
			return err
		}
		if err := checkRegularFile(dir, t.File, true); err != nil {
			return err
		}
		if !opts.Replace {
			if existing, rerr := readTopicFile(targetPath, id); rerr == nil {
				if !opts.NameSet {
					t.Name = existing.Name
				}
				if !opts.DescSet {
					t.Description = existing.Description
				}
				if !opts.TypeSet {
					t.Type = existing.Type
				}
				if !opts.BodySet {
					t.Body = existing.Body
				}
			}
		}
		if err := CheckSecrets(strings.Join([]string{t.ID, t.Name, t.Description, t.Source, t.Body}, "\n")); err != nil {
			return err
		}
		if t.Name == "" {
			t.Name = id
		}
		if t.Updated == "" {
			t.Updated = now.Format("2006-01-02")
		}
		content := formatTopic(t)
		if err := atomicWriteFile(targetPath, []byte(content), 0o644); err != nil {
			return err
		}
		path = targetPath
		var uerr error
		warnLines, uerr = upsertIndexLocked(dir, t)
		return uerr
	})
	return path, warnLines, err
}

// RemoveTopic deletes <root>/<scope>/<id>.md and its line in MEMORY.md under the scope lock.
func RemoveTopic(root, scope, topic string) error {
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return err
	}
	id, err := TopicID(topic)
	if err != nil {
		return err
	}
	file := id + ".md"
	path := filepath.Join(dir, file)
	if err := CheckScopeContained(root, scope); err != nil {
		return err
	}
	if err := checkRegularFile(dir, file, false); err != nil {
		return err
	}
	return withScopeLock(dir, func() error {
		if err := CheckScopeContained(root, scope); err != nil {
			return err
		}
		if err := checkRegularFile(dir, file, true); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return removeFromIndexLocked(dir, file)
	})
}

// Search returns topics matching query (case-insensitive substring in ID, Name, Description, Type, or Body).
// When scope is empty, every scope under root is searched.
func Search(root, scope, query string) ([]SearchHit, error) {
	if query == "" {
		return nil, errors.New("memory: empty search query")
	}
	var scopes []string
	if scope != "" {
		if err := ValidateScope(scope); err != nil {
			return nil, err
		}
		scopes = []string{scope}
	} else {
		var err error
		scopes, err = ListScopes(root)
		if err != nil {
			return nil, err
		}
	}
	q := strings.ToLower(query)
	var hits []SearchHit
	for _, s := range scopes {
		topics, err := ListTopics(root, s)
		if err != nil {
			return nil, err
		}
		for _, t := range topics {
			snippet, matched := matchTopic(t, q)
			if !matched {
				continue
			}
			hits = append(hits, SearchHit{
				Scope:       s,
				ID:          t.ID,
				Name:        t.Name,
				Description: t.Description,
				Type:        t.Type,
				Snippet:     snippet,
			})
		}
	}
	return hits, nil
}

func matchTopic(t Topic, lowerQuery string) (snippet string, matched bool) {
	if strings.Contains(strings.ToLower(t.ID), lowerQuery) ||
		strings.Contains(strings.ToLower(t.Name), lowerQuery) ||
		strings.Contains(strings.ToLower(t.Description), lowerQuery) ||
		strings.Contains(strings.ToLower(t.Type), lowerQuery) {
		return oneLineTruncate(cmp.Or(t.Description, firstNonEmptyLine(t.Body)), 120), true
	}
	for line := range strings.Lines(t.Body) {
		if strings.Contains(strings.ToLower(line), lowerQuery) {
			return oneLineTruncate(line, 120), true
		}
	}
	return "", false
}

func readTopicFile(path, id string) (Topic, error) {
	info, err := os.Stat(path)
	if err != nil {
		return Topic{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Topic{}, err
	}
	t := parseTopic(id, string(data))
	t.ModTime = info.ModTime()
	return t, nil
}

func parseTopic(id, raw string) Topic {
	t := Topic{ID: id, File: id + ".md"}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	if rest, ok := strings.CutPrefix(norm, "---\n"); ok {
		if idx := strings.Index(rest, "\n---\n"); idx >= 0 {
			fm := rest[:idx]
			t.Body = strings.TrimLeft(rest[idx+len("\n---\n"):], "\n")
			parseFrontmatter(fm, &t)
		} else if trimmed, ok := strings.CutSuffix(rest, "\n---"); ok {
			parseFrontmatter(trimmed, &t)
			t.Body = ""
		} else {
			t.Body = raw
		}
	} else {
		t.Body = raw
	}
	if t.Name == "" {
		t.Name = id
	}
	if t.Description == "" {
		if line := firstNonEmptyLine(t.Body); line != "" {
			t.Description = oneLineTruncate(strings.TrimLeft(line, "# "), 140)
		}
	}
	return t
}

func parseFrontmatter(fm string, t *Topic) {
	inMetadata := false
	for _, line := range strings.Split(fm, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if inMetadata {
				if k, v, ok := splitKV(strings.TrimSpace(line)); ok && k == "type" && t.Type == "" {
					t.Type = v
				}
			}
			continue
		}
		inMetadata = false
		k, v, ok := splitKV(line)
		if !ok {
			continue
		}
		if k == "metadata" && v == "" {
			inMetadata = true
			continue
		}
		switch k {
		case "name":
			t.Name = v
		case "description":
			t.Description = v
		case "type":
			t.Type = v
		case "updated":
			t.Updated = v
		case "source":
			t.Source = v
		}
	}
}

func splitKV(line string) (key, val string, ok bool) {
	k, v, found := strings.Cut(line, ":")
	if !found {
		return "", "", false
	}
	return strings.TrimSpace(k), unquoteYAML(strings.TrimSpace(v)), true
}

func unquoteYAML(v string) string {
	if len(v) >= 2 {
		if v[0] == '"' && v[len(v)-1] == '"' {
			if unquoted, err := strconv.Unquote(v); err == nil {
				return unquoted
			}
			v = v[1 : len(v)-1]
			return strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, " ").Replace(v)
		}
		if v[0] == '\'' && v[len(v)-1] == '\'' {
			return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
		}
	}
	return v
}

func formatTopic(t Topic) string {
	var b strings.Builder
	b.WriteString("---\n")
	writeYAMLField(&b, "name", oneLine(t.Name))
	if t.Description != "" {
		writeYAMLField(&b, "description", oneLine(t.Description))
	}
	if t.Type != "" {
		writeYAMLField(&b, "type", t.Type)
	}
	if t.Updated != "" {
		writeYAMLField(&b, "updated", t.Updated)
	}
	if t.Source != "" {
		writeYAMLField(&b, "source", t.Source)
	}
	b.WriteString("---\n")
	if t.Body != "" {
		b.WriteString("\n")
		b.WriteString(strings.TrimRight(t.Body, "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

func writeYAMLField(b *strings.Builder, key, val string) {
	if strings.ContainsAny(val, ":#\"'{}[]|>&*!?%@`\\") || strings.HasPrefix(val, "-") || strings.TrimSpace(val) != val {
		fmt.Fprintf(b, "%s: %s\n", key, strconv.Quote(val))
		return
	}
	fmt.Fprintf(b, "%s: %s\n", key, val)
}

func upsertIndexLocked(dir string, t Topic) (int, error) {
	if err := checkRegularFile(dir, IndexFile, true); err != nil {
		return 0, err
	}
	indexPath := filepath.Join(dir, IndexFile)
	existing, err := os.ReadFile(indexPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	entry := formatIndexLine(t)
	needle := "(" + t.File + ")"
	var lines []string
	if len(existing) > 0 {
		lines = strings.Split(strings.TrimRight(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n"), "\n")
	}
	replaced := false
	for i, line := range lines {
		if strings.Contains(line, needle) {
			if line == entry && !replaced {
				// Already exact; avoid rewriting MEMORY.md unnecessarily.
				if len(lines) > IndexLineWarn {
					return len(lines), nil
				}
				return 0, nil
			}
			lines[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines, entry)
	}
	out := strings.Join(lines, "\n") + "\n"
	if err := atomicWriteFile(indexPath, []byte(out), 0o644); err != nil {
		return 0, err
	}
	if len(lines) > IndexLineWarn {
		return len(lines), nil
	}
	return 0, nil
}

func removeFromIndexLocked(dir, file string) error {
	if err := checkRegularFile(dir, IndexFile, true); err != nil {
		return err
	}
	indexPath := filepath.Join(dir, IndexFile)
	data, err := os.ReadFile(indexPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	needle := "(" + file + ")"
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), "\n")
	kept := make([]string, 0, len(lines))
	changed := false
	for _, line := range lines {
		if strings.Contains(line, needle) {
			changed = true
			continue
		}
		kept = append(kept, line)
	}
	if !changed {
		return nil
	}
	out := ""
	if len(kept) > 0 {
		out = strings.Join(kept, "\n") + "\n"
	}
	return atomicWriteFile(indexPath, []byte(out), 0o644)
}

func formatIndexLine(t Topic) string {
	title := oneLine(cmp.Or(t.Name, t.ID))
	desc := oneLineTruncate(cmp.Or(t.Description, firstNonEmptyLine(t.Body)), MaxDescRunes)
	if desc == "" || desc == title {
		return fmt.Sprintf("- [%s](%s)", title, t.File)
	}
	return fmt.Sprintf("- [%s](%s) — %s", title, t.File, desc)
}

func withScopeLock(dir string, fn func() error) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := checkRegularFile(dir, ".memory.lock", true); err != nil {
		return err
	}
	lockPath := filepath.Join(dir, ".memory.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func atomicWriteFile(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		if chmodErr := os.Chmod(tmpName, mode); chmodErr != nil {
			werr = chmodErr
		} else if rerr := os.Rename(tmpName, path); rerr != nil {
			werr = rerr
		}
	}
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		return errors.Join(werr, cerr)
	}
	return nil
}

func checkRegularFile(dir, file string, allowMissing bool) error {
	path := filepath.Join(dir, file)
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if allowMissing {
			return nil
		}
		return err
	}
	if err != nil {
		return fmt.Errorf("memory: stat %s: %w", file, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("memory: %s is a symlink, refusing redirected file", file)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("memory: %s is not a regular file", file)
	}
	if _, ok := safeSubpath(dir, path); !ok {
		return fmt.Errorf("memory: %s escapes scope directory", file)
	}
	return nil
}

func safeSubpath(root, target string) (string, bool) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		resolvedRoot = filepath.Clean(root)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		// Dangling symlink or missing file: resolve parent directory so macOS /var -> /private/var aligns.
		parent, perr := filepath.EvalSymlinks(filepath.Dir(target))
		if perr != nil {
			resolvedTarget = filepath.Clean(target)
		} else {
			resolvedTarget = filepath.Join(parent, filepath.Base(target))
		}
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return resolvedTarget, true
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func firstNonEmptyLine(s string) string {
	for line := range strings.Lines(s) {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func oneLineTruncate(s string, maxRunes int) string {
	s = oneLine(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	if maxRunes <= 1 {
		return string(r[:maxRunes])
	}
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}
