// Package progress is a worker's or doer's self-reported progress (dev agent progress, dev todo doing),
// kept in a tmux pane option or desktop hook file and joined to its linked to do item for the boards.
// Progress updates are board-only state: they never notify or create an inbox note.
package progress

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ppf/dev/internal/tmux"
)

// Opt is the tmux pane option holding the worker's latest progress as compact JSON.
const Opt = "@dev_progress"

// StaleAfter is how long a progress update goes before boards fall back to the worker's last tool call for now.
const StaleAfter = 10 * time.Minute

// Limits on self-reported progress fields, in items and runes.
const (
	MaxItems = 3
	MaxItem  = 80
	MaxNow   = 100
	MaxCount = 60
)

// Progress is a worker's or doer's self-reported progress.
type Progress struct {
	Done  []string `json:"done,omitempty"`
	Now   string   `json:"now,omitempty"`
	Next  []string `json:"next,omitempty"`
	Count string   `json:"count,omitempty"`
	Of    *[2]int  `json:"of,omitempty"`
	At    int64    `json:"at,omitempty"`
}

// Empty reports p carrying no progress fields.
func (p Progress) Empty() bool {
	return len(p.Done) == 0 && p.Now == "" && len(p.Next) == 0 && p.Count == "" && p.Of == nil
}

// Stale reports p older than StaleAfter at now.
func (p Progress) Stale(now time.Time) bool {
	return p.At != 0 && now.Sub(time.Unix(p.At, 0)) >= StaleAfter
}

// Short is p as one line for a board row or kanban card: its n/total or count, then now (falling back to
// fallbackNow when p is stale or has no now).
func (p Progress) Short(fallbackNow string, now time.Time) string {
	prefix := ""
	if p.Of != nil {
		prefix = fmt.Sprintf("%d/%d", p.Of[0], p.Of[1])
	} else {
		prefix = p.Count
	}
	nowPart := p.Now
	if p.Stale(now) && fallbackNow != "" {
		nowPart = fallbackNow
	} else if nowPart == "" {
		nowPart = fallbackNow
	}
	switch {
	case prefix != "" && nowPart != "":
		return prefix + " · " + nowPart
	case prefix != "" && p.Of != nil && p.Count != "":
		return prefix + " · " + p.Count
	default:
		return cmp.Or(prefix, nowPart)
	}
}

// ParseOf parses "n/total" (e.g. "4/12") into [2]int{n, total}.
func ParseOf(s string) (*[2]int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	left, right, ok := strings.Cut(s, "/")
	if !ok {
		return nil, fmt.Errorf("--of %q: want <done>/<total>, e.g. 4/12", s)
	}
	n, err1 := strconv.Atoi(strings.TrimSpace(left))
	total, err2 := strconv.Atoi(strings.TrimSpace(right))
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("--of %q: want <done>/<total>, e.g. 4/12", s)
	}
	if total <= 0 {
		return nil, fmt.Errorf("--of %q: total must be positive", s)
	}
	if n < 0 || n > total {
		return nil, fmt.Errorf("--of %q: done must be between 0 and %d", s, total)
	}
	return &[2]int{n, total}, nil
}

// SplitList splits semicolon-separated entries across raw, cleaning each item and dropping empty ones.
func SplitList(raw []string) ([]string, error) {
	var out []string
	for _, r := range raw {
		for part := range strings.SplitSeq(r, ";") {
			c, err := clean(part)
			if err != nil {
				return nil, err
			}
			if c != "" {
				out = append(out, c)
			}
		}
	}
	return out, nil
}

// clean collapses whitespace to single spaces and refuses non-whitespace control characters.
func clean(s string) (string, error) {
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && !unicode.IsSpace(r) }) {
		return "", fmt.Errorf("%q: no control characters", s)
	}
	return strings.Join(strings.Fields(s), " "), nil
}

// Clean validates and normalises p in place.
func Clean(p *Progress) error {
	if p == nil {
		return nil
	}
	var err error
	if p.Now, err = clean(p.Now); err != nil {
		return fmt.Errorf("--now: %w", err)
	}
	if n := utf8.RuneCountInString(p.Now); n > MaxNow {
		return fmt.Errorf("--now is %d characters, at most %d", n, MaxNow)
	}
	if p.Count, err = clean(p.Count); err != nil {
		return fmt.Errorf("--count: %w", err)
	}
	if n := utf8.RuneCountInString(p.Count); n > MaxCount {
		return fmt.Errorf("--count is %d characters, at most %d", n, MaxCount)
	}
	if p.Done, err = cleanItems("--done", p.Done); err != nil {
		return err
	}
	if p.Next, err = cleanItems("--next", p.Next); err != nil {
		return err
	}
	if p.Of != nil {
		if p.Of[1] <= 0 || p.Of[0] < 0 || p.Of[0] > p.Of[1] {
			return fmt.Errorf("--of %d/%d: invalid fraction", p.Of[0], p.Of[1])
		}
	}
	return nil
}

func cleanItems(flag string, items []string) ([]string, error) {
	var out []string
	for _, s := range items {
		c, err := clean(s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", flag, err)
		}
		if c == "" {
			continue
		}
		if n := utf8.RuneCountInString(c); n > MaxItem {
			return nil, fmt.Errorf("%s item is %d characters, at most %d", flag, n, MaxItem)
		}
		out = append(out, c)
	}
	if len(out) > MaxItems {
		return nil, fmt.Errorf("%s has %d items, at most %d", flag, len(out), MaxItems)
	}
	return out, nil
}

// Encode serialises p as compact JSON after validating it.
func Encode(p Progress) (string, error) {
	if err := Clean(&p); err != nil {
		return "", err
	}
	if p.Empty() {
		return "", errors.New("progress is empty")
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Decode reads a stored JSON progress option; nil for empty, invalid or empty progress.
func Decode(s string) *Progress {
	if s == "" {
		return nil
	}
	var p Progress
	if json.Unmarshal([]byte(s), &p) != nil || p.Empty() {
		return nil
	}
	return &p
}

// Set writes p to pane's @dev_progress option.
func Set(c *tmux.Client, pane string, p Progress) error {
	raw, err := Encode(p)
	if err != nil {
		return err
	}
	_, err = c.Run("set-option", "-p", "-t", pane, Opt, raw)
	return err
}

// Unset clears pane's @dev_progress option.
func Unset(c *tmux.Client, pane string) error {
	_, err := c.Run("set-option", "-pu", "-t", pane, Opt)
	return err
}

// Equal reports a and b both nil or holding identical values.
func Equal(a, b *Progress) bool {
	if a == nil || b == nil {
		return a == b
	}
	ofEq := a.Of == nil && b.Of == nil || a.Of != nil && b.Of != nil && *a.Of == *b.Of
	return a.Now == b.Now && a.Count == b.Count && a.At == b.At && ofEq &&
		slices.Equal(a.Done, b.Done) && slices.Equal(a.Next, b.Next)
}
