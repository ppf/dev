package screen

import (
	"strings"

	"github.com/ppf/dev/internal/agent"
)

// PanelReadiness classifies whether a manager agent pane is ready to receive a prompt
// or why delivery must wait in the FIFO queue.
type PanelReadiness string

const (
	PanelReady         PanelReadiness = "ready"
	PanelWorking       PanelReadiness = "working"
	PanelTerminalDraft PanelReadiness = "terminal_draft"
	PanelDialog        PanelReadiness = "dialog"
	PanelClearing      PanelReadiness = "clearing"
	PanelOffline       PanelReadiness = "offline"
)

// WaitReason returns the public queue_wait_reason value for r ("" when ready).
func (r PanelReadiness) WaitReason() string {
	if r == PanelReady {
		return ""
	}
	return string(r)
}

// ClassifyPanel unambiguously classifies a live agent pane's screen capture (capture-pane -p -e)
// combined with its trusted hook state (hookState, waitingFor) into ready, working, terminal_draft,
// or dialog. Callers check clearing and offline before calling ClassifyPanel.
func ClassifyPanel(agentLabel, hookState, waitingFor, capture string) PanelReadiness {
	switch strings.ToLower(strings.TrimSpace(agentLabel)) {
	case "agy":
		return classifyAgyPanel(hookState, waitingFor, capture)
	case "codex":
		return classifyCodexPanel(hookState, waitingFor, capture)
	default:
		return classifyClaudePanel(hookState, waitingFor, capture)
	}
}

func classifyAgyPanel(hookState, waitingFor, capture string) PanelReadiness {
	if agent.Deciding(hookState, waitingFor) {
		return PanelDialog
	}
	if _, _, _, ok := AgyPermission(capture); ok {
		return PanelDialog
	}
	if _, _, ok := AgyTrust(capture); ok {
		return PanelDialog
	}
	if AgyWorking(capture) {
		return PanelWorking
	}
	if !AgyBox(capture) {
		if AgyBoxBottom(capture) {
			if hookState == agent.Working {
				return PanelWorking
			}
			return PanelTerminalDraft
		}
		return PanelDialog
	}
	if hookState == agent.Working {
		return PanelWorking
	}
	if AgyInputEmpty(capture) {
		return PanelReady
	}
	return PanelTerminalDraft
}

func classifyCodexPanel(hookState, waitingFor, capture string) PanelReadiness {
	if agent.Deciding(hookState, waitingFor) {
		return PanelDialog
	}
	if CodexRateLimitDialog(capture) || !CodexBox(capture) {
		return PanelDialog
	}
	if hookState == agent.Working || CodexWorking(capture) {
		return PanelWorking
	}
	if CodexInputEmpty(capture) {
		return PanelReady
	}
	return PanelTerminalDraft
}

func classifyClaudePanel(hookState, waitingFor, capture string) PanelReadiness {
	if agent.Deciding(hookState, waitingFor) {
		return PanelDialog
	}
	cs := ClaudeState(capture)
	if cs == "" {
		return PanelDialog
	}
	if cs == agent.Working || hookState == agent.Working || ClaudeQueued(capture) {
		return PanelWorking
	}
	in, ok := InputBox(capture)
	if !ok {
		return PanelDialog
	}
	if in.Text == "" || in.Suggestion {
		return PanelReady
	}
	return PanelTerminalDraft
}
