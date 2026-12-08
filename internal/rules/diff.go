package rules

import (
	"fmt"
	"strings"
)

// Diff returns a unified diff between approved and current rule texts.
// Whenever approved != current, Diff returns a non-empty description of the difference.
func Diff(approved, current string) string {
	if approved == current {
		return ""
	}
	oldLines, oldTrailingNL := splitDiffLines(approved)
	newLines, newTrailingNL := splitDiffLines(current)

	ops := diffOps(oldLines, newLines)

	var b strings.Builder
	b.WriteString("--- approved\n")
	b.WriteString("+++ current\n")

	// Collect indices of changed ops for context windowing.
	const ctxLines = 3
	type hunkRange struct{ start, end int }
	var hunks []hunkRange
	for i, op := range ops {
		if op.kind == '=' {
			continue
		}
		s := max(0, i-ctxLines)
		e := min(len(ops), i+ctxLines+1)
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end {
			hunks[len(hunks)-1].end = e
		} else {
			hunks = append(hunks, hunkRange{s, e})
		}
	}

	// Only trailing newline differed while all line contents matched.
	if len(hunks) == 0 && oldTrailingNL != newTrailingNL {
		s := max(0, len(ops)-ctxLines)
		hunks = []hunkRange{{s, len(ops)}}
	}

	for _, h := range hunks {
		oldStart, oldCount, newStart, newCount := hunkHeader(ops, h.start, h.end)
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for i := h.start; i < h.end; i++ {
			op := ops[i]
			line := formatDiffLine(op.line)
			switch op.kind {
			case '=':
				b.WriteString(" " + line + "\n")
			case '-':
				b.WriteString("-" + line + "\n")
			case '+':
				b.WriteString("+" + line + "\n")
			}
			if op.kind != '+' && op.oldIdx == len(oldLines)-1 && !oldTrailingNL {
				b.WriteString("\\ No newline at end of approved file\n")
			}
			if op.kind != '-' && op.newIdx == len(newLines)-1 && !newTrailingNL {
				b.WriteString("\\ No newline at end of current file\n")
			}
		}
	}

	return b.String()
}

type diffOp struct {
	kind   byte // '=', '-', '+'
	line   string
	oldIdx int
	newIdx int
}

func splitDiffLines(s string) ([]string, bool) {
	if s == "" {
		return nil, false
	}
	trailingNL := strings.HasSuffix(s, "\n")
	trimmed := strings.TrimSuffix(s, "\n")
	return strings.Split(trimmed, "\n"), trailingNL
}

func formatDiffLine(line string) string {
	// Make CR visible so CRLF vs LF changes are unmistakable.
	if strings.Contains(line, "\r") {
		return strings.ReplaceAll(line, "\r", "\\r")
	}
	return line
}

// diffOps computes an LCS-based edit script between a and b.
// Rule files are capped at MaxChars (3000 runes), so O(len(a)*len(b)) is tiny.
func diffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var ops []diffOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: '=', line: a[i], oldIdx: i, newIdx: j})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, diffOp{kind: '-', line: a[i], oldIdx: i, newIdx: -1})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', line: b[j], oldIdx: -1, newIdx: j})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: '-', line: a[i], oldIdx: i, newIdx: -1})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: '+', line: b[j], oldIdx: -1, newIdx: j})
	}
	return ops
}

func hunkHeader(ops []diffOp, start, end int) (oldStart, oldCount, newStart, newCount int) {
	oldPos, newPos := 1, 1
	for i := 0; i < start; i++ {
		if ops[i].kind != '+' {
			oldPos++
		}
		if ops[i].kind != '-' {
			newPos++
		}
	}
	oldStart, newStart = oldPos, newPos
	for i := start; i < end; i++ {
		if ops[i].kind != '+' {
			oldCount++
		}
		if ops[i].kind != '-' {
			newCount++
		}
	}
	if oldCount == 0 {
		oldStart--
	}
	if newCount == 0 {
		newStart--
	}
	return oldStart, oldCount, newStart, newCount
}
