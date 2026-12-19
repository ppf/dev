// Package routines describes timed tasks and their user approvals.
package routines

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/textcheck"
)

// Approval hashes pin this JSON layout. Never rename or reorder fields, and append new ones with omitempty.
type Definition struct {
	ID              string `toml:"id" json:"ID"`
	Schedule        string `toml:"schedule" json:"Schedule"`
	Project         string `toml:"project" json:"Project"`
	Target          string `toml:"target" json:"Target"`
	Agent           string `toml:"agent" json:"Agent"`
	Model           string `toml:"model" json:"Model"`
	Task            string `toml:"task" json:"Task"`
	Done            string `toml:"done" json:"Done"`
	CostCapUSDCents int64  `toml:"cost_cap_usd_cents" json:"CostCapUSDCents"`
	Effort          string `toml:"effort" json:"Effort,omitempty"`
}

// maxText and maxID keep a delivered task under the 10 KB past which agents show a hook's text only in part.
const (
	maxText = 6000
	maxID   = 64
)

var (
	keyPattern      = regexp.MustCompile(`^[a-z_]+$`)
	namePattern     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
	schedulePattern = regexp.MustCompile(`^(daily|Mon|Tue|Wed|Thu|Fri|Sat|Sun) ([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

func (d Definition) validate() error {
	switch {
	case !namePattern.MatchString(d.ID):
		return fmt.Errorf("invalid id")
	case len(d.ID) > maxID:
		return fmt.Errorf("id takes more than %d characters", maxID)
	case !schedulePattern.MatchString(d.Schedule):
		return fmt.Errorf("expected schedule like Thu 09:00 or daily 08:15")
	case d.Target == "manager" && d.Project != "":
		return fmt.Errorf("manager takes no project")
	case d.Target != "manager" && (!namePattern.MatchString(d.Project) || d.Target != "boss-"+d.Project):
		return fmt.Errorf("expected manager or boss-<project> matching project")
	case d.Agent != agent.Claude && d.Agent != agent.Codex && d.Agent != agent.Agy:
		return fmt.Errorf("expected agent claude, codex or agy")
	case !namePattern.MatchString(d.Model):
		return fmt.Errorf("invalid model")
	case d.CostCapUSDCents <= 0:
		return fmt.Errorf("cost_cap_usd_cents must be positive")
	}
	if d.Effort != "" {
		levels := agent.Efforts
		if d.Agent == agent.Codex {
			levels = agent.CodexEfforts
		}
		if d.Agent == agent.Agy || !slices.Contains(levels, d.Effort) {
			return fmt.Errorf("unsupported effort %q for %s", d.Effort, d.Agent)
		}
	}
	if len(d.Task)+len(d.Done) > maxText {
		return fmt.Errorf("task and done take more than %d bytes together: an agent's hook would cut them, so name a file with the details", maxText)
	}
	for _, s := range []string{d.Task, d.Done} {
		if strings.ContainsFunc(s, conjoiningJamo) {
			return fmt.Errorf("task and done can't hold conjoining Hangul letters, which terminals draw wider than they count: use whole syllables")
		}
		if strings.TrimSpace(s) == "" || strings.IndexFunc(s, func(r rune) bool {
			return r != '\n' && r != '\t' && (!unicode.IsPrint(r) || textcheck.Invisible(r) || r == '\U0001d159')
		}) >= 0 {
			return fmt.Errorf("task and done must contain visible text, with only newlines and tabs as controls")
		}
		blanks := 0
		for line := range strings.SplitSeq(s, "\n") {
			if strings.TrimSpace(line) != "" {
				blanks = 0
				continue
			}
			blanks++
			if blanks > 2 {
				return fmt.Errorf("task and done allow at most two consecutive blank lines")
			}
		}
	}
	return nil
}

func conjoiningJamo(r rune) bool {
	return r >= 0x1100 && r <= 0x11ff || r >= 0xa960 && r <= 0xa97f || r >= 0xd7b0 && r <= 0xd7ff
}

func (d Definition) Snapshot() string {
	data, _ := json.Marshal(d) // Only strings and an integer.
	return string(data)
}

func (d Definition) SHA256() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(d.Snapshot())))
}

func readDefinitions(path string) ([]Definition, error) {
	var file struct {
		Routines []Definition `toml:"routine"`
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
			return nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	meta, err := toml.Decode(string(data), &file)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if keys := meta.Undecoded(); len(keys) > 0 {
		return nil, fmt.Errorf("%s: unknown key %q", path, keys[0].String())
	}
	// TOML struct matching folds case, so task and Task could overwrite each other.
	for _, key := range meta.Keys() {
		for _, part := range key {
			if !keyPattern.MatchString(part) {
				return nil, fmt.Errorf("%s: invalid key %q, use lowercase ASCII", path, key.String())
			}
		}
	}
	seen := make(map[string]bool)
	for _, d := range file.Routines {
		if err := d.validate(); err != nil {
			return nil, fmt.Errorf("routine %q: %w", d.ID, err)
		}
		id := strings.ToLower(d.ID)
		if seen[id] {
			return nil, fmt.Errorf("duplicate routine %q", d.ID)
		}
		seen[id] = true
	}
	return file.Routines, nil
}
