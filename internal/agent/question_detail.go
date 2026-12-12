package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// QuestionDetailPruneGrace is the minimum age before an inactive detail file is pruned,
// preventing a poll between cmd/question.go writing the detail file and the dialog rendering
// from deleting the full command.
const QuestionDetailPruneGrace = 30 * time.Second

// QuestionDetail holds the full, untruncated permission/question payload for a single pane's active dialog.
// It is stored in a 0600 file and deleted when the dialog closes so full commands do not linger on disk or bloat
// tmux's @agent_question option.
type QuestionDetail struct {
	Tool           string  `json:"tool"`
	Nonce          string  `json:"nonce"`
	Event          string  `json:"event,omitempty"`
	PermissionMode string  `json:"permission_mode,omitempty"`
	Command        string  `json:"command,omitempty"`
	CommandSHA256  string  `json:"command_sha256,omitempty"`
	File           string  `json:"file,omitempty"`
	URL            string  `json:"url,omitempty"`
	Description    string  `json:"description,omitempty"`
	OpenedAt       int64   `json:"opened_at,omitempty"`
	Always         *Always `json:"always,omitempty"`
}

// Where Claude Code keeps the rules of an option that allows more than the one call (Always.Destination); it names others.
const (
	// AlwaysProject is the project's .claude/settings.local.json, the main checkout's for a git worktree: for good.
	AlwaysProject = "localSettings"
	// AlwaysSession is the running session only, also when the option says "from this project".
	AlwaysSession = "session"
)

// Always is what a permission prompt's "don't ask again" option would store, as Claude Code's hook suggests it.
type Always struct {
	Destination string   `json:"destination"`
	Rules       []string `json:"rules"` // as settings write them: Bash(git push), Read(//tmp/**)
}

// suggestion is one of a PermissionRequest hook's permission_suggestions.
type suggestion struct {
	Type        string `json:"type"`
	Behavior    string `json:"behavior"`
	Destination string `json:"destination"`
	Rules       []struct {
		Tool    string `json:"toolName"`
		Content string `json:"ruleContent"`
	} `json:"rules"`
}

// always is the rules suggested when they are all the hook suggests and go to one place, else nil: dev then can't tell.
func always(suggested []suggestion) *Always {
	var a Always
	for i, s := range suggested {
		if s.Type != "addRules" || s.Behavior != "allow" || i > 0 && s.Destination != a.Destination {
			return nil
		}
		a.Destination = s.Destination
		for _, r := range s.Rules {
			rule := r.Tool
			if r.Content != "" {
				rule += "(" + r.Content + ")"
			}
			a.Rules = append(a.Rules, rule)
		}
	}
	if a.Destination == "" || len(a.Rules) == 0 {
		return nil
	}
	return &a
}

// HookQuestionDetail reads the full untruncated detail from a PermissionRequest or AskUserQuestion PreToolUse
// hook payload, preserving spaces, quotes, and newlines in Command and computing its SHA-256 hex digest.
func HookQuestionDetail(input []byte, now time.Time) (QuestionDetail, bool) {
	var e struct {
		Event          string `json:"hook_event_name"`
		Tool           string `json:"tool_name"`
		ToolUseID      string `json:"tool_use_id"`
		PermissionMode string `json:"permission_mode"`
		Input          struct {
			Command     string `json:"command"`
			File        string `json:"file_path"`
			URL         string `json:"url"`
			Description string `json:"description"`
		} `json:"tool_input"`
		Suggestions []suggestion `json:"permission_suggestions"`
	}
	if json.Unmarshal(input, &e) != nil || (e.Event != "PermissionRequest" && e.Event != "PreToolUse") || e.Tool == "" {
		return QuestionDetail{}, false
	}
	if e.Event == "PreToolUse" && e.Tool != AskUserQuestion {
		return QuestionDetail{}, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	d := QuestionDetail{
		Tool:           e.Tool,
		Nonce:          strings.TrimSpace(e.ToolUseID),
		Event:          e.Event,
		PermissionMode: strings.TrimSpace(e.PermissionMode),
		Command:        e.Input.Command,
		File:           e.Input.File,
		URL:            e.Input.URL,
		Description:    e.Input.Description,
		OpenedAt:       now.Unix(),
		Always:         always(e.Suggestions),
	}
	if d.Command != "" {
		sum := sha256.Sum256([]byte(d.Command))
		d.CommandSHA256 = hex.EncodeToString(sum[:])
	}
	return d, true
}

// QuestionDetailDir returns the directory where 0600 question detail files live ($XDG_STATE_HOME/dev/question-details,
// else ~/.local/state/dev/question-details).
func QuestionDetailDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "dev", "question-details"), nil
}

// TmuxSocketFromEnv returns the tmux socket path from $TMUX (its first comma-separated field), or "" if unset.
func TmuxSocketFromEnv() string {
	v := os.Getenv("TMUX")
	if v == "" {
		return ""
	}
	sock, _, _ := strings.Cut(v, ",")
	return strings.TrimSpace(sock)
}

func detailFilePrefix(socket string) string {
	key := "default"
	if s := strings.TrimSpace(socket); s != "" {
		key = filepath.Clean(s)
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:6]) + "-"
}

// SanitizePaneID normalizes a tmux pane ID (e.g. "%12") into a safe filename component ("12").
func SanitizePaneID(pane string) string {
	s := strings.TrimPrefix(strings.TrimSpace(pane), "%")
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func detailFilePath(dir, socket, pane string) string {
	id := SanitizePaneID(pane)
	if dir == "" || id == "" {
		return ""
	}
	return filepath.Join(dir, detailFilePrefix(socket)+id+".json")
}

// WriteQuestionDetail atomically writes d to a 0600 file in dir keyed by socket and pane.
func WriteQuestionDetail(dir, socket, pane string, d QuestionDetail) error {
	target := detailFilePath(dir, socket, pane)
	if target == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".qd-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ReadQuestionDetail reads the full detail file for socket and pane; ok=false when missing or malformed.
func ReadQuestionDetail(dir, socket, pane string) (QuestionDetail, bool) {
	target := detailFilePath(dir, socket, pane)
	if target == "" {
		return QuestionDetail{}, false
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return QuestionDetail{}, false
	}
	var d QuestionDetail
	if err := json.Unmarshal(data, &d); err != nil || d.Tool == "" {
		return QuestionDetail{}, false
	}
	return d, true
}

// RemoveQuestionDetail deletes the detail file for socket and pane, ignoring missing files.
func RemoveQuestionDetail(dir, socket, pane string) error {
	target := detailFilePath(dir, socket, pane)
	if target == "" {
		return nil
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// PruneQuestionDetails removes every detail file in dir for socket whose pane is not in active (map[paneID]nonce)
// (once older than QuestionDetailPruneGrace) or whose stored nonce does not match the active dialog's nonce.
func PruneQuestionDetails(dir, socket string, active map[string]string) error {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	prefix := detailFilePrefix(socket)
	normalized := make(map[string]string, len(active))
	for pane, nonce := range active {
		if id := SanitizePaneID(pane); id != "" {
			normalized[id] = nonce
		}
	}
	now := time.Now()
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		paneKey := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
		fullPath := filepath.Join(dir, name)
		wantNonce, ok := normalized[paneKey]
		if !ok {
			if data, rerr := os.ReadFile(fullPath); rerr == nil {
				var d QuestionDetail
				if json.Unmarshal(data, &d) == nil && d.OpenedAt > 0 && now.Sub(time.Unix(d.OpenedAt, 0)) < QuestionDetailPruneGrace {
					continue
				}
			}
			if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		if wantNonce != "" {
			data, rerr := os.ReadFile(fullPath)
			var d QuestionDetail
			if rerr != nil || json.Unmarshal(data, &d) != nil || d.Nonce != wantNonce {
				if err := os.Remove(fullPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}
