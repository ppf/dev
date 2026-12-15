package inbox

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// OptAgyPrompt and OptAgyInit are pane options on an agy coordinator: the path to its coordinator rules file
// and the last conversationId that received its startup rules and list (prefixed "resumed:" when restoreBoss resumed it).
const (
	OptAgyPrompt     = "@dev_agy_prompt"
	OptAgyInit       = "@dev_agy_init"
	agyResumedPrefix = "resumed:"
)

type agyBossEvent struct {
	Event        string          `json:"hookEventName"`
	Invocation   *int            `json:"invocationNum"`
	Prompt       string          `json:"lastUserInput"`
	Conversation string          `json:"conversationId"`
	Transcript   string          `json:"transcriptPath"`
	Err          json.RawMessage `json:"error"`
	Termination  string          `json:"terminationReason"`
}

// AgyBossHook drives a dev boss coordinator running on agy through SessionStart, PreInvocation and Stop hooks:
//   - On SessionStart (or the first PreInvocation for a conversationId when SessionStart is absent), injects the
//     coordinator rules file (@dev_agy_prompt), manager CLAUDE.md, and startList via injectSteps.systemMessage
//     and records @dev_agy_init (and @dev_version on startup) so PreInvocation does not duplicate startup injection.
//   - On any PreInvocation (including subsequent tool invocations mid-turn), atomically drains arrived/pending inbox
//     notes (and appends openList when notes were drained or invocation 0 received a pasted inbox header).
//   - On Stop, unless aborted by an error, limit stop reason, or USER_CANCELED, atomically drains awake inbox notes
//     (TakeAwake, never relying on agy's buggy continuationActive flag) and returns {"decision":"continue","reason":...}
//     with busy=true.
//   - Non-coordinator panes, PreToolUse, PostToolUse, and malformed inputs return "", false, nil (or err).
func AgyBossHook(c *tmux.Client, pane string, input []byte, hint Hint) (out string, busy bool, err error) {
	var e agyBossEvent
	if json.Unmarshal(input, &e) != nil {
		return "", false, nil
	}
	if e.Event != "SessionStart" && e.Event != "PreInvocation" && e.Event != "Stop" {
		return "", false, nil
	}
	if hint == nil {
		hint = func(todo.Store) string { return "" }
	}
	b, ok, err := Coordinator(c, pane)
	if !ok || err != nil {
		return "", false, err
	}
	switch e.Event {
	case "Stop":
		return agyBossStop(c, pane, e)
	case "SessionStart":
		return agyBossSessionStart(c, pane, b, e, hint)
	default:
		return agyBossPreInvocation(c, pane, b, e, hint)
	}
}

func agyBossInit(c *tmux.Client, pane string, b Boss, e agyBossEvent, hint Hint, rulesOnly bool) (parts []string, errs []error) {
	if e.Conversation == "" && !rulesOnly {
		return nil, nil
	}
	compactions, cerr := agyCompactions(e.Transcript)
	if cerr != nil {
		errs = append(errs, cerr)
	}
	meta, merr := c.Run("display-message", "-p", "-t", pane, "#{"+OptAgyInit+"}\t#{"+OptAgyPrompt+"}")
	if merr != nil && !rulesOnly {
		return nil, append(errs, merr)
	}
	if merr != nil {
		errs = append(errs, merr)
	}
	initID, promptPath, _ := strings.Cut(strings.TrimSuffix(meta, "\n"), "\t")
	prevConv, seenCompactions, resumedPrefix := parseAgyInit(initID)
	resumedInit := !rulesOnly && resumedPrefix && prevConv == e.Conversation
	compacted := !resumedPrefix && prevConv == e.Conversation && compactions > seenCompactions
	if rulesOnly || prevConv != e.Conversation || resumedInit || compacted {
		var promptErr error
		if !resumedInit && promptPath != "" {
			if rules, rerr := os.ReadFile(promptPath); rerr != nil {
				promptErr = rerr
			} else if s := strings.TrimSpace(string(rules)); s != "" {
				parts = append(parts, s)
			}
		}
		if b.Name == Manager && !resumedInit {
			if extra, merr := readManagerClaudeMD(compacted || rulesOnly); merr != nil {
				promptErr = errors.Join(promptErr, merr)
			} else if extra != "" {
				parts = append(parts, extra)
			}
		}
		// A rejected receipt may belong to a prior conversation. Leave its successor's markers and list alone.
		if rulesOnly {
			return parts, append(errs, promptErr)
		}
		source := "startup"
		switch {
		case compacted:
			source = "compact"
		case initID != "":
			source = "resume"
		}
		if rawStart, serr := startListFor(c, pane, source, e.Conversation, agent.Agy, !resumedInit, hint); serr != nil {
			errs = append(errs, serr)
			if ctxText := extractStartContext(rawStart); ctxText != "" {
				parts = append(parts, ctxText)
			}
		} else if ctxText := extractStartContext(rawStart); ctxText != "" {
			parts = append(parts, ctxText)
		}
		if promptErr != nil {
			errs = append(errs, promptErr)
		} else if _, uerr := c.Run("set-option", "-p", "-t", pane, OptAgyInit, formatAgyInit(e.Conversation, compactions)); uerr != nil {
			// Mark initialized even on soft startListFor errors so subsequent invocations do not repeat startup.
			errs = append(errs, uerr)
		}
	}
	return parts, errs
}

func agyBossSessionStart(c *tmux.Client, pane string, b Boss, e agyBossEvent, hint Hint) (string, bool, error) {
	parts, errs := agyBossInit(c, pane, b, e, hint, false)
	return agyInitOutput(parts, errs)
}

func agyInitOutput(parts []string, errs []error) (string, bool, error) {
	text := strings.Join(parts, "\n\n")
	if text == "" {
		return "", false, errors.Join(errs...)
	}
	payload := map[string]any{
		"injectSteps": []any{
			map[string]any{
				"systemMessage": map[string]string{
					"systemMessage": text,
				},
			},
		},
	}
	data, merr := json.Marshal(payload)
	if merr != nil {
		return "", false, errors.Join(append(errs, merr)...)
	}
	return string(data), false, errors.Join(errs...)
}

func agyBossPreInvocation(c *tmux.Client, pane string, b Boss, e agyBossEvent, hint Hint) (string, bool, error) {
	firstInv := e.Invocation != nil && *e.Invocation == 0
	day := firstInv && b.Name == Manager && strings.HasPrefix(e.Prompt, dayPrefix)
	target := dayTarget{b, pane, e.Conversation}
	var receiptErr error
	if day {
		receiptErr = target.accept(c, e.Prompt)
	}
	parts, errs := agyBossInit(c, pane, b, e, hint, receiptErr != nil)
	if receiptErr != nil {
		return agyInitOutput(append(parts, dayRejected), append(errs, receiptErr))
	}

	if firstInv && !day {
		if aerr := b.Box.Arrived(e.Prompt, time.Now()); aerr != nil {
			errs = append(errs, aerr)
		}
		// Explicit manager commands only: /stop or /stop <id> (never plain "stop"/"anuluj"/"cofnij" in sentences, m1910),
		// and exact "wracamy do kart" to switch back to mandatory hand-on cards.
		if b.Name == Manager {
			if stopID, isStop := ParseStopCommand(e.Prompt); isStop {
				if sock, serr := serverSocket(c); serr == nil {
					if res, err := StopHandoff(c, sock, stopID, "/stop", time.Now()); err != nil {
						parts = append(parts, "[dev stop] "+err.Error())
					} else {
						parts = append(parts, "[dev stop] "+res.Message)
					}
				}
			} else if strings.EqualFold(strings.TrimSpace(e.Prompt), "wracamy do kart") {
				if sock, serr := serverSocket(c); serr == nil {
					if store, oerr := OpenHandoffs(sock); oerr == nil {
						if _, perr := store.SetRequireCards(true, "manual (chat)", "chat", time.Now()); perr == nil {
							parts = append(parts, "[dev] Przywrócono obowiązkowe karty hand-on dla wszystkich zleceń.")
						}
					}
				}
			}
		}
	}
	if derr := drainPending(c, pane); derr != nil {
		errs = append(errs, derr)
	}

	var bt Batch
	sb, okSelf, serr := Self(c, pane)
	if day && (serr != nil || !okSelf) {
		return agyInitOutput(append(parts, dayReplay), append(errs, serr))
	}
	if serr != nil {
		errs = append(errs, serr)
	} else if okSelf {
		werr := sb.backAndCheck(c, time.Now())
		if werr != nil {
			errs = append(errs, werr)
		}
		_, _, held, cerr := clearing(c, pane)
		if day && (held || cerr != nil) {
			return agyInitOutput(append(parts, dayReplay), append(errs, cerr))
		}
		if cerr != nil {
			errs = append(errs, cerr)
		} else if !held {
			var terr error
			if day {
				review, err := target.prepareMorning(c, e.Prompt, time.Now())
				if err != nil || review == dayReplay {
					return agyInitOutput(append(parts, dayReplay), append(errs, err))
				}
				bt, terr = target.takeWithDay(c, sb.Box)
				if terr != nil {
					return agyInitOutput(append(parts, dayReplay), append(errs, terr))
				}
				parts = append(parts, review)
			} else {
				bt, terr = sb.Box.Take()
			}
			if terr != nil {
				errs = append(errs, terr)
			}
		}
		if len(bt.Notes) > 0 {
			parts = append(parts, bt.String())
		}
		if len(bt.Notes) > 0 || (firstInv && strings.Contains(e.Prompt, Header)) {
			list, lerr := openList(c, pane, e.Conversation)
			if lerr != nil {
				errs = append(errs, lerr)
			}
			if list != "" {
				parts = append(parts, list)
			}
		}
	}

	text := strings.Join(parts, "\n\n")
	if text == "" {
		return "", false, errors.Join(errs...)
	}
	payload := map[string]any{
		"injectSteps": []any{
			map[string]any{
				"systemMessage": map[string]string{
					"systemMessage": text,
				},
			},
		},
	}
	data, merr := json.Marshal(payload)
	if merr != nil {
		if len(bt.Notes) > 0 {
			errs = append(errs, b.Box.Restore(bt))
		}
		errs = append(errs, merr)
		return "", false, errors.Join(errs...)
	}
	return string(data), false, errors.Join(errs...)
}

func agyBossStop(c *tmux.Client, pane string, e agyBossEvent) (string, bool, error) {
	if agyAborted(e.Err, e.Termination) {
		return "", false, nil
	}
	b, ok, err := Self(c, pane)
	if !ok || err != nil {
		return "", false, err
	}
	werr := errors.Join(drainPending(c, pane), b.backAndCheck(c, time.Now()))
	if _, _, held, cerr := clearing(c, pane); held || cerr != nil {
		return "", false, errors.Join(werr, cerr)
	}
	bt, err := b.Box.TakeAwake()
	if err != nil {
		return "", false, errors.Join(werr, err)
	}
	if len(bt.Notes) == 0 {
		return "", false, werr
	}
	text := bt.String()
	list, listErr := openList(c, pane, e.Conversation)
	if list != "" {
		text += "\n\n" + list
	}
	data, merr := json.Marshal(map[string]any{
		"decision": "continue",
		"reason":   text,
	})
	if merr != nil {
		if rerr := b.Box.Restore(bt); rerr != nil {
			return "", false, errors.Join(werr, listErr, merr, rerr)
		}
		return "", false, errors.Join(werr, listErr, merr)
	}
	return string(data), true, errors.Join(werr, listErr)
}

func extractStartContext(raw string) string {
	if raw == "" {
		return ""
	}
	var out struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if json.Unmarshal([]byte(raw), &out) != nil {
		return raw
	}
	return out.HookSpecificOutput.AdditionalContext
}

func parseAgyInit(raw string) (conv string, compactions int, resumed bool) {
	raw = strings.TrimSpace(raw)
	if rest, ok := strings.CutPrefix(raw, agyResumedPrefix); ok {
		resumed = true
		raw = rest
	}
	id, count, _ := strings.Cut(raw, " ")
	n, _ := strconv.Atoi(count)
	return id, n, resumed
}

func formatAgyInit(conv string, compactions int) string {
	if compactions <= 0 {
		return conv
	}
	return conv + " " + strconv.Itoa(compactions)
}

// readManagerClaudeMD reads ~/.config/dev/manager/CLAUDE.md verbatim from the single source on disk.
// On initial startup (compacted == false), if AGENTS.md in ManagerDir already resolves to the exact same file,
// it skips duplication because agy natively loads workspace AGENTS.md.
func readManagerClaudeMD(compacted bool) (string, error) {
	dir, err := config.ManagerDir()
	if err != nil {
		return "", err
	}
	claudePath := filepath.Join(dir, "CLAUDE.md")
	data, err := os.ReadFile(claudePath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	raw := string(data)
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if !compacted {
		agentsPath := filepath.Join(dir, "AGENTS.md")
		if ra, ea := filepath.EvalSymlinks(agentsPath); ea == nil {
			if rc, ec := filepath.EvalSymlinks(claudePath); ec == nil && ra == rc {
				return "", nil
			}
		}
	}
	return "[dev] Manager rules from " + claudePath + ":\n" + raw, nil
}

// IsAgyManagerPane reports whether pane belongs to an agy-backed manager session.
func IsAgyManagerPane(c *tmux.Client, pane string) bool {
	if pane == "" {
		return false
	}
	out, err := c.Run("display-message", "-p", "-t", pane, "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}")
	if err != nil {
		return false
	}
	parts := strings.Split(strings.TrimSuffix(out, "\n"), "\t")
	if len(parts) < 3 || strings.TrimSpace(parts[0]) != Manager {
		return false
	}
	bossAgent := strings.TrimSpace(parts[1])
	cmd := strings.TrimSpace(parts[2])
	return bossAgent == agent.Agy || agent.AgyCommand(cmd) || os.Getenv(agent.MarkerEnv) == agent.Agy
}

func agyAborted(rawErr json.RawMessage, termination string) bool {
	s := strings.TrimSpace(string(rawErr))
	if s != "" && s != "null" && s != `""` && s != "false" {
		return true
	}
	if _, failed := agent.AgyFailureReason(termination); failed {
		return true
	}
	reason := strings.TrimPrefix(strings.TrimPrefix(termination, "EXECUTOR_TERMINATION_REASON_"), "TERMINATION_REASON_")
	return reason == "USER_CANCELED"
}
