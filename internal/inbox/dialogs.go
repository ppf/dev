package inbox

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
)

// PermissionRelay starts a question relaying a permission prompt or dialog, as the dev-agents skill says.
const PermissionRelay = "Permission: "

// RelaysPermission reports whether a question or header relays a permission prompt (PermissionRelay).
func RelaysPermission(question, header string) bool {
	prefix := strings.ToLower(strings.TrimSpace(PermissionRelay))
	noLetter := func(r rune) bool { return !unicode.IsLetter(r) }
	return strings.HasPrefix(strings.ToLower(strings.TrimLeftFunc(question, noLetter)), prefix) ||
		slices.Index(strings.FieldsFunc(strings.ToLower(header), noLetter), strings.TrimSuffix(prefix, ":")) == 0
}

// Dialogs counts the manager's own question dialogs (AskUserQuestion) and the questions in them by kind.
type Dialogs struct {
	Dialogs int `json:"dialogs"`
	Relayed int `json:"relayed_asks"` // an item of a list
	HandOn  int `json:"hand_on"`
	Prompts int `json:"prompts"` // PermissionRelay
	Own     int `json:"own"`     // any other
}

// Questions is how many questions the dialogs held.
func (d Dialogs) Questions() int { return d.Relayed + d.HandOn + d.Prompts + d.Own }

// dialogLine is one dialog in the log.
type dialogLine struct {
	At int64 `json:"at"`
	Dialogs
}

// dialogsPath is the append-only log of the manager's dialogs.
func dialogsPath() (string, error) {
	dir, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "handoffs", "dialogs.jsonl"), nil
}

// countDialog is the dialog asking qs.
func countDialog(qs []agent.Ask) Dialogs {
	d := Dialogs{Dialogs: 1}
	for _, q := range qs {
		var labels []string
		for _, o := range q.Options {
			labels = append(labels, o.Label)
		}
		line := FirstLine(q.Question)
		switch {
		case strings.HasPrefix(line, PermissionRelay):
			d.Prompts++
		case itemQuestion.MatchString(line):
			d.Relayed++
		case IsHandOn(q.Question, labels):
			d.HandOn++
		default:
			d.Own++
		}
	}
	return d
}

// CountDialog logs the dialog q that the manager in pane opens; nothing for another pane or tool.
func CountDialog(c *tmux.Client, pane string, q agent.Question, now time.Time) error {
	if q.Tool != agent.AskUserQuestion || len(q.Questions) == 0 {
		return nil
	}
	b, ok, err := Coordinator(c, pane)
	if err != nil || !ok || b.Name != Manager {
		return err
	}
	path, err := dialogsPath()
	if err != nil {
		return err
	}
	line, err := json.Marshal(dialogLine{At: now.Unix(), Dialogs: countDialog(q.Questions)})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}

// DialogsSince sums the manager's dialogs at or after since (unix seconds); from is the log's first one, 0 for none.
func DialogsSince(since int64) (sum Dialogs, from int64, err error) {
	path, err := dialogsPath()
	if err != nil {
		return sum, 0, err
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return sum, 0, nil
	}
	if err != nil {
		return sum, 0, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		var l dialogLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return sum, from, fmt.Errorf("%s line %d: %w", path, n, err)
		}
		if from == 0 {
			from = l.At
		}
		if l.At < since {
			continue
		}
		sum.Dialogs += l.Dialogs.Dialogs
		sum.Relayed += l.Relayed
		sum.HandOn += l.HandOn
		sum.Prompts += l.Prompts
		sum.Own += l.Own
	}
	return sum, from, sc.Err()
}
