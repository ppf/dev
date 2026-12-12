package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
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
	Err          json.RawMessage `json:"error"`
	Termination  string          `json:"terminationReason"`
	Tool         struct {
		Name string `json:"name"`
	} `json:"toolCall"`
}

// AgyBossHook drives a dev boss coordinator running on agy through PreInvocation, PostToolUse, and Stop hooks:
//   - On the first PreInvocation for a conversationId, injects the coordinator rules file (@dev_agy_prompt)
//     and startList via injectSteps.systemMessage (including handoff after /clear when OptEndedSession matches).
//   - On any PreInvocation (including subsequent tool invocations mid-turn), atomically drains arrived/pending inbox
//     notes (and appends openList when notes were drained or invocation 0 received a pasted inbox header).
//   - On PostToolUse of ask_question in the manager, clears stale "asked in manager now" marks.
//   - On Stop, unless aborted by an error or USER_CANCELED, atomically drains awake inbox notes (TakeAwake, never
//     relying on agy's buggy continuationActive flag) and returns {"decision":"continue","reason":...} with busy=true.
//   - Non-coordinator panes, other PostToolUse events, other PreToolUse events, and malformed inputs return "", false, nil (or err).
func AgyBossHook(c *tmux.Client, pane string, input []byte, hint Hint) (out string, busy bool, err error) {
	var e agyBossEvent
	if json.Unmarshal(input, &e) != nil {
		return "", false, nil
	}
	postAsk := e.Event == "PostToolUse" && e.Tool.Name == agent.AgyQuestionTool
	if e.Event != "PreInvocation" && e.Event != "Stop" && !postAsk {
		return "", false, nil
	}
	if hint == nil {
		hint = func(todo.Store) string { return "" }
	}
	b, ok, err := Coordinator(c, pane)
	if !ok || err != nil {
		return "", false, err
	}
	if postAsk {
		if b.Name == Manager {
			return "", false, b.Box.ClearAsking()
		}
		return "", false, nil
	}
	if e.Event == "Stop" {
		return agyBossStop(c, pane, e)
	}
	return agyBossPreInvocation(c, pane, b, e, hint)
}

func agyBossPreInvocation(c *tmux.Client, pane string, b Boss, e agyBossEvent, hint Hint) (string, bool, error) {
	var parts []string
	var errs []error
	firstInv := e.Invocation != nil && *e.Invocation == 0

	if e.Conversation != "" {
		meta, merr := c.Run("display-message", "-p", "-t", pane, "#{"+OptAgyInit+"}\t#{"+OptAgyPrompt+"}\t#{@agent_transcript}")
		if merr != nil {
			errs = append(errs, merr)
		} else {
			metaParts := strings.SplitN(strings.TrimSuffix(meta, "\n"), "\t", 3)
			initID, promptPath := metaParts[0], ""
			if len(metaParts) > 1 {
				promptPath = metaParts[1]
			}
			oldTranscript := ""
			if len(metaParts) > 2 {
				oldTranscript = metaParts[2]
			}
			if initID != e.Conversation {
				resumedInit := initID == agyResumedPrefix+e.Conversation
				var rulesText string
				var promptErr error
				if !resumedInit && promptPath != "" {
					if rules, rerr := os.ReadFile(promptPath); rerr != nil {
						promptErr = rerr
					} else {
						rulesText = strings.TrimSpace(string(rules))
					}
				}
				if promptErr != nil {
					// Defer reset/startList until the rules file can be read so retries mid-turn do not drop arrived prompts.
					errs = append(errs, promptErr)
				} else {
					if rulesText != "" {
						parts = append(parts, rulesText)
					}
					var source string
					switch {
					case resumedInit:
						source = "resume"
						if cerr := b.Box.ClearAsking(); cerr != nil {
							errs = append(errs, cerr)
						}
					case initID != "":
						source = "clear"
						prevID := strings.TrimPrefix(initID, agyResumedPrefix)
						if _, eerr := c.Run("set-option", "-p", "-t", pane, agent.OptEndedSession, prevID); eerr != nil {
							errs = append(errs, eerr)
						}
						if oldTranscript != "" {
							if _, terr := c.Run("set-option", "-p", "-t", pane, agent.OptEndedTranscript, oldTranscript); terr != nil {
								errs = append(errs, terr)
							}
						}
						if ferr := b.Box.ForgetPrompt(); ferr != nil {
							errs = append(errs, ferr)
						}
					default:
						source = "startup"
						if ferr := b.Box.ForgetPrompt(); ferr != nil {
							errs = append(errs, ferr)
						}
					}
					if rawStart, serr := startListFor(c, pane, source, e.Conversation, agent.Agy, !resumedInit, hint); serr != nil {
						errs = append(errs, serr)
						if ctxText := extractStartContext(rawStart); ctxText != "" {
							parts = append(parts, ctxText)
						}
					} else if ctxText := extractStartContext(rawStart); ctxText != "" {
						parts = append(parts, ctxText)
					}
					if _, uerr := c.Run("set-option", "-p", "-t", pane, OptAgyInit, e.Conversation); uerr != nil {
						// Mark initialized even on soft startListFor errors so subsequent invocations do not repeat startup.
						errs = append(errs, uerr)
					}
				}
			}
		}
	}

	if firstInv {
		if aerr := b.Box.Arrived(e.Prompt, time.Now()); aerr != nil {
			errs = append(errs, aerr)
		}
	}
	if derr := drainPending(c, pane); derr != nil {
		errs = append(errs, derr)
	}

	var bt Batch
	if sb, okSelf, serr := Self(c, pane); serr != nil {
		errs = append(errs, serr)
	} else if okSelf {
		werr := sb.Box.WithdrawTicked(listItem(c, time.Now()))
		if werr != nil {
			errs = append(errs, werr)
		}
		if _, _, held, cerr := clearing(c, pane); cerr != nil {
			errs = append(errs, cerr)
		} else if !held {
			var terr error
			bt, terr = sb.Box.Take()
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
	werr := b.Box.WithdrawTicked(listItem(c, time.Now()))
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

func agyAborted(rawErr json.RawMessage, termination string) bool {
	s := strings.TrimSpace(string(rawErr))
	if s != "" && s != "null" && s != `""` && s != "false" {
		return true
	}
	reason := strings.TrimPrefix(strings.TrimPrefix(termination, "EXECUTOR_TERMINATION_REASON_"), "TERMINATION_REASON_")
	return reason == "ERROR" || reason == "USER_CANCELED"
}
