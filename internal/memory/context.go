package memory

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultMaxBytes bounds RenderContext output so large MEMORY.md files never bloat agent prompts.
	DefaultMaxBytes = 2800
	// DefaultMaxTopics bounds how many topic bullets RenderContext emits before summarizing the remainder.
	DefaultMaxTopics = 25
	// MaxDescRunes bounds each topic summary line in RenderContext and MEMORY.md entries.
	MaxDescRunes = 120
)

// ContextOptions controls RenderContext output formatting and scope isolation.
type ContextOptions struct {
	MaxBytes        int
	MaxTopics       int
	IncludeGlobal   bool
	LinkedClaude    bool
	LastSessionPath string
	Save            string // how the reader saves; "" for dev memory set
	Read            string // how the reader inspects topics; "" for dev memory show/search
	ReadMore        string // how the reader lists/searches truncated topics; "" for dev memory list/search
}

type indexItem struct {
	ID   string
	Desc string
}

// RenderContext formats a compact, byte-bounded prompt summary of shared memory for scope.
// Returns "" when nothing exists to inject (including when LinkedClaude is true and LastSessionPath is empty).
func RenderContext(root, scope string, opts ContextOptions) (string, error) {
	if err := ValidateScope(scope); err != nil {
		return "", err
	}
	// Claude Code already reads MEMORY.md natively from a linked directory; skip hook injection unless
	// explicit CLI state output was requested.
	if opts.LinkedClaude && opts.LastSessionPath == "" {
		return "", nil
	}
	dir, err := ScopeDir(root, scope)
	if err != nil {
		return "", err
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	maxTopics := opts.MaxTopics
	if maxTopics <= 0 {
		maxTopics = DefaultMaxTopics
	}

	items, err := collectContextItems(root, scope, dir)
	if err != nil {
		return "", err
	}

	var globalCount int
	var globalDir string
	if opts.IncludeGlobal && scope != GlobalScope {
		if gt, gerr := ListTopics(root, GlobalScope); gerr == nil && len(gt) > 0 {
			globalCount = len(gt)
			globalDir, _ = ScopeDir(root, GlobalScope)
		}
	}

	stateNote := ""
	if opts.LastSessionPath != "" {
		stateNote = extractBossStateNote(opts.LastSessionPath)
	}

	if len(items) == 0 && globalCount == 0 && stateNote == "" {
		return "", nil
	}

	var tail []string
	if globalCount > 0 {
		noun := "entries"
		if globalCount == 1 {
			noun = "entry"
		}
		tail = append(tail, fmt.Sprintf("Global memory (%s): %d %s (`dev memory list %s`).", globalDir, globalCount, noun, GlobalScope))
	}
	if stateNote != "" {
		tail = append(tail, "Last boss state note: "+oneLineTruncate(stateNote, 240))
	}
	tailText := strings.Join(tail, "\n")

	save := cmp.Or(opts.Save, fmt.Sprintf("save with `dev memory set %s <topic>`", scope))
	read := cmp.Or(opts.Read, fmt.Sprintf("inspect with `dev memory show %s <topic>` or `dev memory search <q>`", scope))
	readMore := cmp.Or(opts.ReadMore, fmt.Sprintf("run `dev memory list %s` or `dev memory search <q>`", scope))
	header := fmt.Sprintf("Shared project memory (%s; %s; %s):", dir, read, save)
	if len(items) == 0 {
		header = fmt.Sprintf("Shared memory (%s; %s):", dir, save)
	}

	var out strings.Builder
	out.WriteString(header)

	// Strictly enforce maxBytes across header, bullets, remainder notice, and footer.
	tailReserve := 0
	if tailText != "" {
		tailReserve = 1 + len(tailText)
	}

	shown := 0
	for i, it := range items {
		if shown >= maxTopics {
			break
		}
		line := "\n- " + it.ID
		if it.Desc != "" {
			line += ": " + oneLineTruncate(it.Desc, MaxDescRunes)
		}
		remIfStop := len(items) - (i + 1)
		remReserve := 0
		if remIfStop > 0 {
			remReserve = len(fmt.Sprintf("\n... (+%d more: %s)", remIfStop, readMore))
		}
		if out.Len()+len(line)+remReserve+tailReserve > maxBytes {
			break
		}
		out.WriteString(line)
		shown++
	}

	if rem := len(items) - shown; rem > 0 {
		remLine := fmt.Sprintf("\n... (+%d more: %s)", rem, readMore)
		if out.Len()+len(remLine)+tailReserve <= maxBytes {
			out.WriteString(remLine)
		}
	}
	if tailText != "" && out.Len()+1+len(tailText) <= maxBytes {
		out.WriteString("\n")
		out.WriteString(tailText)
	}
	res := out.String()
	if len(res) > maxBytes {
		res = truncateUTF8Bytes(res, maxBytes)
	}
	return res, nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut]
}

// collectContextItems merges MEMORY.md order with any unindexed *.md topic files in dir.
func collectContextItems(root, scope, dir string) ([]indexItem, error) {
	topics, err := ListTopics(root, scope)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Topic, len(topics))
	for _, t := range topics {
		byID[t.ID] = t
	}

	var items []indexItem
	seen := make(map[string]bool, len(topics))

	idxPath := filepath.Join(dir, IndexFile)
	if _, ok := safeSubpath(dir, idxPath); !ok {
		return nil, fmt.Errorf("memory: %s index escapes scope directory", scope)
	}
	if data, err := os.ReadFile(idxPath); err == nil {
		for line := range strings.Lines(strings.ReplaceAll(string(data), "\r\n", "\n")) {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			m := indexLinkRe.FindStringSubmatch(trimmed)
			if m == nil {
				continue
			}
			file := filepath.Base(m[1])
			id := strings.TrimSuffix(file, ".md")
			if seen[id] {
				continue
			}
			t, ok := byID[id]
			if !ok {
				// Index points at missing or subdir file: still surface id + summary cleanly if valid topic id.
				if ValidateTopic(id) != nil {
					continue
				}
			}
			seen[id] = true
			desc := extractIndexSummary(trimmed)
			if desc == "" && ok {
				desc = t.Description
			}
			if desc == "" && ok {
				desc = firstNonEmptyLine(t.Body)
			}
			items = append(items, indexItem{ID: id, Desc: oneLineTruncate(desc, MaxDescRunes)})
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("memory: read %s index: %w", scope, err)
	}

	for _, t := range topics {
		if seen[t.ID] {
			continue
		}
		desc := t.Description
		if desc == "" {
			desc = firstNonEmptyLine(t.Body)
		}
		items = append(items, indexItem{ID: t.ID, Desc: oneLineTruncate(desc, MaxDescRunes)})
	}
	return items, nil
}

func extractIndexSummary(line string) string {
	// Parse "- [Title](file.md) — summary" or "- [Title](file.md): summary"
	idx := strings.Index(line, "](")
	if idx < 0 {
		return ""
	}
	closeParen := strings.Index(line[idx+2:], ")")
	if closeParen < 0 {
		return ""
	}
	rest := strings.TrimSpace(line[idx+2+closeParen+1:])
	rest = strings.TrimLeft(rest, "—–-:| \t")
	if rest != "" {
		return rest
	}
	title := strings.TrimPrefix(line[:idx], "- ")
	return strings.TrimPrefix(title, "[")
}

func extractBossStateNote(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	const heading = "## From the boss (state note)"
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	_, after, ok := strings.Cut(text, heading+"\n")
	if !ok {
		return ""
	}
	if next := strings.Index(after, "\n## "); next >= 0 {
		after = after[:next]
	}
	after = strings.TrimSpace(after)
	if after == "" || strings.HasPrefix(after, "None:") {
		return ""
	}
	return after
}
