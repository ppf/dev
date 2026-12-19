package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/selector"
)

const noCallDetails = "Brak szczegółów rozmowy"

func callAgent(name string) bool {
	return name == agent.Claude || name == agent.Codex || name == agent.Agy
}

func callFile(root *os.Root, path, label string) (string, error) {
	openFile := os.OpenFile
	if root != nil {
		openFile = root.OpenFile
	}
	f, err := openFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("cannot open %s", label)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s: expected a readable regular file", label)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("cannot read %s", label)
	}
	text := string(b)
	// A pasted escape sequence can end bracketed paste before the rest of the file.
	if !utf8.Valid(b) || strings.TrimSpace(text) == "" || strings.ContainsFunc(strings.ReplaceAll(text, "\r\n", "\n"), func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return "", fmt.Errorf("%s: expected nonempty UTF-8 text without terminal controls", label)
	}
	return text, nil
}

func callInput(root, topic, kind, details string) (string, error) {
	project, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer func() { _ = project.Close() }()
	rules, err := callFile(project, ".dev/call/SKILL.md", ".dev/call/SKILL.md")
	if err != nil {
		return "", err
	}
	raw, err := callFile(project, ".dev/call/topics.toml", ".dev/call/topics.toml")
	if err != nil {
		return "", err
	}
	var topics map[string][]string
	if _, err := toml.Decode(raw, &topics); err != nil {
		return "", errors.New("invalid .dev/call/topics.toml: expected top-level topic lists")
	}
	for name, agents := range topics {
		if strings.TrimSpace(name) == "" || strings.ContainsFunc(name, unicode.IsControl) || len(agents) == 0 || slices.ContainsFunc(agents, func(a string) bool { return !callAgent(a) }) {
			return "", errors.New("invalid .dev/call/topics.toml: each topic needs a list of supported agents")
		}
	}
	allowed, ok := topics[topic]
	if !ok {
		return "", errors.New("unknown --topic in .dev/call/topics.toml")
	}
	if !slices.Contains(allowed, kind) {
		return "", fmt.Errorf("topic does not allow %s", kind)
	}
	text := noCallDetails
	if details != "" {
		if !filepath.IsAbs(details) {
			wd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			// Join would erase missing components or symlinks before "..".
			details = wd + string(filepath.Separator) + details
		}
		path, err := filepath.EvalSymlinks(details)
		if err != nil {
			return "", errors.New("invalid --details path")
		}
		// path has its links resolved: root needs the same, or a project behind one (macOS's /var) is not seen
		base, err := filepath.EvalSymlinks(root)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(base, path)
		if err != nil || filepath.IsLocal(rel) {
			return "", errors.New("--details must be outside the project")
		}
		text, err = callFile(nil, path, "--details")
		if err != nil {
			return "", err
		}
		if !callTopicMatches(text, topic) {
			return "", errors.New("expected one Temat header matching --topic")
		}
	}
	return rules + "\n\n" + text, nil
}

func callTopicMatches(text, topic string) bool {
	found := false
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		name, value, colon := strings.Cut(line, ":")
		if strings.Trim(strings.TrimSpace(name), "*") != "Temat" {
			continue
		}
		value = strings.TrimSpace(strings.TrimPrefix(value, "**"))
		if !colon || value == "" {
			for _, next := range lines[i+1:] {
				if value = strings.TrimSpace(next); value != "" {
					break
				}
			}
		}
		if found || value != topic {
			return false
		}
		found = true
	}
	return found
}

func callStart(cmd *cobra.Command, ctx selectorContext, kind, state string) (agent.Start, error) {
	pick, err := selector.Resolve(selector.Request{Kind: selector.Notes, Agents: ctx.project.Agents, Agent: kind, Table: ctx.table, Models: ctx.models, ModelsSource: ctx.projectsPath})
	if err != nil || pick.Start.Agent != kind {
		return agent.Start{}, fmt.Errorf("%s is not allowed in this project's notes row", kind)
	}
	pool := selector.Pool(kind, pick.Start.Model)
	q, err := selector.ReadQuota(cmd.Context(), selector.QuotaReader{StateDir: state, Allowed: []string{kind}, Windows: true})
	if err != nil || q.Pools[pool].Error != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %s quota could not be fully refreshed\n", pool)
	}
	warn, err := callQuota(q, pool, time.Now())
	if err != nil {
		return agent.Start{}, err
	}
	if warn {
		fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %s: %d%% or less quota remaining\n", pool, selector.LowPct)
	}
	return agent.Start{Model: pick.Start.Model, Effort: pick.Start.Effort}, nil
}

// callQuota reports whether pool is low, an error when it is out.
func callQuota(q *selector.QuotaSnapshot, pool string, now time.Time) (bool, error) {
	left, known := q.Remaining(pool, now)
	for _, limits := range q.Limits(now) {
		if limits.Pool != pool {
			continue
		}
		if limits.Out {
			return false, fmt.Errorf("%s quota exhausted", pool)
		}
		for _, w := range []selector.Limit{limits.Week, limits.FiveHour} {
			if w.RemainingPct != nil && *w.RemainingPct <= selector.LowPct {
				return true, nil
			}
		}
	}
	return known && left <= selector.LowPct, nil
}
