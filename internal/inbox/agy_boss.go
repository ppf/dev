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
}

// AgyBossHook drives a dev boss coordinator running on agy through PreInvocation and Stop hooks:
//   - On the first PreInvocation for a conversationId, injects the coordinator rules file (@dev_agy_prompt)
//     and startList via injectSteps.systemMessage.
//   - On any PreInvocation (including subsequent tool invocations mid-turn), atomically drains arrived/pending inbox
//     notes (and appends openList when notes were drained or invocation 0 received a pasted inbox header).
//   - On Stop, unless aborted by an error or USER_CANCELED, atomically drains awake inbox notes (TakeAwake, never
//     relying on agy's buggy continuationActive flag) and returns {"decision":"continue","reason":...} with busy=true.
//   - Non-coordinator panes, PreToolUse, PostToolUse, and malformed inputs return "", false, nil (or err).
func AgyBossHook(c *tmux.Client, pane string, input []byte, hint Hint) (out string, busy bool, err error) {
	var e agyBossEvent
	if json.Unmarshal(input, &e) != nil {
		return "", false, nil
	}
	if e.Event != "PreInvocation" && e.Event != "Stop" {
		return "", false, nil
	}
	if hint == nil {
		hint = func(todo.Store) string { return "" }
	}
	b, ok, err := Coordinator(c, pane)
	if !ok || err != nil {
		return "", false, err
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
		meta, merr := c.Run("display-message", "-p", "-t", pane, "#{"+OptAgyInit+"}\t#{"+OptAgyPrompt+"}")
		if merr != nil {
			errs = append(errs, merr)
		} else {
			initID, promptPath, _ := strings.Cut(strings.TrimSuffix(meta, "\n"), "\t")
			if initID != e.Conversation {
				resumedInit := initID == agyResumedPrefix+e.Conversation
				var promptErr error
				if !resumedInit && promptPath != "" {
					if rules, rerr := os.ReadFile(promptPath); rerr != nil {
						promptErr = rerr
					} else if s := strings.TrimSpace(string(rules)); s != "" {
						parts = append(parts, s)
					}
				}
				source := "startup"
				if initID != "" {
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
				} else if _, uerr := c.Run("set-option", "-p", "-t", pane, OptAgyInit, e.Conversation); uerr != nil {
					// Mark initialized even on soft startListFor errors so subsequent invocations do not repeat startup.
					errs = append(errs, uerr)
				}
			}
		}
	}

	if firstInv {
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
	if sb, okSelf, serr := Self(c, pane); serr != nil {
		errs = append(errs, serr)
	} else if okSelf {
		werr := sb.withdrawStale(c, time.Now())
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
	werr := b.withdrawStale(c, time.Now())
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
