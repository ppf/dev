package screen

import (
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
)

func TestClassifyPanelGoldenAgy(t *testing.T) {
	rule := strings.Repeat("─", 50)
	tests := []struct {
		name       string
		file       string
		capture    string
		hookState  string
		waitingFor string
		want       PanelReadiness
	}{
		// Idle & empty -> ready
		{name: "agy-idle", file: "agy-idle", hookState: agent.Idle, want: PanelReady},
		{name: "agy-idle-placeholder", file: "agy-idle-placeholder", hookState: agent.Idle, want: PanelReady},
		{name: "agy-after-question", file: "agy-after-question", hookState: agent.Idle, want: PanelReady},
		{name: "agy-esc", file: "agy-esc", hookState: agent.Idle, want: PanelReady},
		{name: "agy-declined", file: "agy-declined", hookState: agent.Idle, want: PanelReady},

		// CRITICAL: Agy working MUST be classified as working, NEVER terminal_draft!
		{name: "agy-working with working hook", file: "agy-working", hookState: agent.Working, want: PanelWorking},
		{name: "agy-working even with stale idle hook", file: "agy-working", hookState: agent.Idle, want: PanelWorking},
		{name: "agy-working with empty hook", file: "agy-working", hookState: "", want: PanelWorking},
		{name: "agy-idle box while hook says working", file: "agy-idle", hookState: agent.Working, want: PanelWorking},

		// Genuine terminal drafts (text, pasted chip, image chip, tall draft) -> terminal_draft
		{name: "agy-draft", file: "agy-draft", hookState: agent.Idle, want: PanelTerminalDraft},
		{
			name:      "agy pasted text chip",
			capture:   rule + "\n> \x1b[2m[Pasted text #1 +5 lines]\x1b[0m\n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · high\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy image chip",
			capture:   rule + "\n> \x1b[2m[Image #1]\x1b[0m\n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · high\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy collapsed 1 media attached above top rule",
			capture:   "\n  ▸ 📎 1 media attached (file, 75 B, image/png)  (ctrl+o to expand)\n" + rule + "\n> \x1b[90mAuto mode: edits & safe commands auto-approved (shift+tab to cycle)\x1b[39m\n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy collapsed 4 media attached above top rule",
			capture:   "\n  ▸ 📎 4 media attached  (ctrl+o to expand)\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy narrow wrapped collapsed media bar",
			capture:   "\n  ▸ 📎 1 media attached (file, 75 B,\n    image/png) (ctrl+o to\n    expand)\n" + rule + "\n> \n" + rule + "\n? for shortcuts\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy expanded ctrl+o media tray above top rule",
			capture:   "\n  ▾ 📎 2 Media(s) attached\n    1. file · 75 B · image/png\n    2. file · 75 B · image/png\n  (ctrl+o to collapse)\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy earlier turn media summary separated by blank line is ready",
			capture:   "> earlier turn\n  ▸ 📎 4 image(s) (1.9 MB)  (ctrl+o to expand)\n\nDone.\n\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelReady,
		},
		{
			name:      "agy submitted turn media summary directly above top rule is ready (no attached)",
			capture:   "> earlier turn\n  ▸ 📎 4 image(s) (1.9 MB)  (ctrl+o to expand)\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelReady,
		},
		{
			name:      "agy submitted turn summary followed by prose saying attached directly above box is ready",
			capture:   "> earlier turn\n  ▸ 📎 4 image(s) (1.9 MB)  (ctrl+o to expand)\n  Files attached successfully.\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelReady,
		},
		{
			name:      "agy wrapped pending media header with count and label is terminal_draft",
			capture:   "\n  ▸ 📎 1 media\n    attached (file, 75 B,\n    image/png) (ctrl+o to\n    expand)\n" + rule + "\n> \n" + rule + "\n? for shortcuts\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy pending header followed by trailing prose is ready",
			capture:   "\n  ▸ 📎 1 media attached (file, 75 B, image/png)  (ctrl+o to expand)\n  Trailing prose line.\n" + rule + "\n> \n" + rule + "\n? for shortcuts\n",
			hookState: agent.Idle,
			want:      PanelReady,
		},
		{
			name:      "agy news banner directly above pending media bar is terminal_draft",
			capture:   "┃ New model available  esc to dismiss ┃\n  ▸ 📎 1 media attached (file, 75 B, image/png)  (ctrl+o to expand)\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "agy paperclip without ctrl+o hint is ready",
			capture:   "  ▸ 📎 1 media attached\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelReady,
		},
		{
			name:      "agy tall expanded ctrl+o media tray (>16 lines) is terminal_draft",
			capture:   "\n  ▾ 📎 18 Media(s) attached\n" + strings.Repeat("    1. file · 75 B · image/png\n", 18) + "  (ctrl+o to collapse)\n" + rule + "\n> \n" + rule + "\n? for shortcuts   auto · Gemini 4 Neon · medium\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},

		// Dialogs -> dialog
		{name: "agy-permission", file: "agy-permission", hookState: agent.Waiting, waitingFor: agent.PermissionPrompt, want: PanelDialog},
		{name: "agy-permission-narrow", file: "agy-permission-narrow", hookState: agent.Working, want: PanelDialog},
		{name: "agy-question", file: "agy-question", hookState: agent.Waiting, waitingFor: agent.PermissionPrompt, want: PanelDialog},
		{name: "agy-trust", file: "agy-trust", want: PanelDialog},
		{name: "agy-trust-worktree", file: "agy-trust-worktree", want: PanelDialog},
		{name: "agy deciding hook before redraw", file: "agy-idle", hookState: agent.Waiting, waitingFor: agent.PermissionPrompt, want: PanelDialog},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capStr := tt.capture
			if tt.file != "" {
				capStr = golden(t, "testdata/"+tt.file+".txt")
			}
			got := ClassifyPanel("Agy", tt.hookState, tt.waitingFor, capStr)
			if got != tt.want {
				t.Errorf("ClassifyPanel(Agy, %q, %q) = %q, want %q", tt.hookState, tt.waitingFor, got, tt.want)
			}
		})
	}
}

func TestClassifyPanelGoldenClaude(t *testing.T) {
	rule := strings.Repeat("─", 50)
	tests := []struct {
		name       string
		file       string
		capture    string
		hookState  string
		waitingFor string
		want       PanelReadiness
	}{
		{name: "claude-input-placeholder", file: "claude-input-placeholder", hookState: agent.Idle, want: PanelReady},
		{name: "claude-input-suggestion", file: "claude-input-suggestion", hookState: agent.Idle, want: PanelReady},
		{name: "claude-after-esc", file: "claude-after-esc", hookState: agent.Idle, want: PanelReady},
		{name: "claude-after-no", file: "claude-after-no", hookState: agent.Idle, want: PanelReady},
		{name: "claude-interrupted", file: "claude-interrupted", hookState: agent.Idle, want: PanelReady},
		{name: "claude-notice", file: "claude-notice", hookState: agent.Idle, want: PanelReady},
		{name: "claude-session-named", file: "claude-session-named", hookState: agent.Idle, want: PanelReady},
		{name: "claude-teammates", file: "claude-teammates", hookState: agent.Idle, want: PanelReady},
		{name: "claude idle_prompt waiting is ready", file: "claude-input-placeholder", hookState: agent.Waiting, waitingFor: agent.IdlePrompt, want: PanelReady},

		{name: "claude-working", file: "claude-working", hookState: agent.Working, want: PanelWorking},
		{name: "claude-working even stale idle hook", file: "claude-working", hookState: agent.Idle, want: PanelWorking},
		{name: "claude-working-bash", file: "claude-working-bash", hookState: agent.Working, want: PanelWorking},
		{name: "claude-queued", file: "claude-queued", hookState: agent.Working, want: PanelWorking},
		{name: "claude idle screen with working hook", file: "claude-input-placeholder", hookState: agent.Working, want: PanelWorking},

		{name: "claude-input-typed", file: "claude-input-typed", hookState: agent.Idle, want: PanelTerminalDraft},
		{
			name:      "claude pasted text chip",
			capture:   rule + "\n❯ \x1b[2m[Pasted text #1 +12 lines]\x1b[0m\n" + rule + "\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},
		{
			name:      "claude image chip",
			capture:   rule + "\n❯ \x1b[2m[Image #1]\x1b[0m\n" + rule + "\n",
			hookState: agent.Idle,
			want:      PanelTerminalDraft,
		},

		{name: "claude-permission-open", file: "claude-permission-open", hookState: agent.Waiting, waitingFor: agent.PermissionPrompt, want: PanelDialog},
		{name: "claude-ask-open", file: "claude-ask-open", hookState: agent.Waiting, waitingFor: agent.PermissionPrompt, want: PanelDialog},
		{name: "claude-plan-open", file: "claude-plan-open", hookState: agent.Waiting, waitingFor: agent.PermissionPrompt, want: PanelDialog},
		{name: "claude-effort-confirm", file: "claude-effort-confirm", want: PanelDialog},
		{name: "claude-model-confirm", file: "claude-model-confirm", want: PanelDialog},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capStr := tt.capture
			if tt.file != "" {
				capStr = golden(t, "testdata/"+tt.file+".txt")
			}
			got := ClassifyPanel("Claude", tt.hookState, tt.waitingFor, capStr)
			if got != tt.want {
				t.Errorf("ClassifyPanel(Claude, %q, %q) = %q, want %q", tt.hookState, tt.waitingFor, got, tt.want)
			}
		})
	}
}

func TestClassifyPanelGoldenCodex(t *testing.T) {
	tests := []struct {
		name       string
		file       string
		capture    string
		hookState  string
		waitingFor string
		want       PanelReadiness
	}{
		{name: "codex-idle", file: "codex-idle", want: PanelReady},
		{name: "codex-idle with idle hook", file: "codex-idle", hookState: agent.Idle, want: PanelReady},

		// CRITICAL: Codex working MUST be working, NEVER terminal_draft or ready!
		{
			name:    "codex working screen without hook",
			capture: "• Working (5m 59s • esc to interrupt)\n\n\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  GPT-6.2-Sol medium · ~/x\n",
			want:    PanelWorking,
		},
		{
			name:    "codex working plain placeholder",
			capture: "• Working (12s • esc to interrupt)\n\n› Ask Codex to do anything\n\n  GPT-6.2-Sol medium · ~/x\n",
			want:    PanelWorking,
		},
		{
			name:      "codex idle screen with working hook",
			file:      "codex-idle",
			hookState: agent.Working,
			want:      PanelWorking,
		},

		// Genuine drafts
		{name: "codex-draft", file: "codex-draft", want: PanelTerminalDraft},
		{
			name:    "codex typed prefix with dim suggestion",
			capture: "\x1b[1m›\x1b[0m fix\x1b[2m the bug\x1b[0m\n\n  GPT-6.2-Sol medium · ~/x\n",
			want:    PanelTerminalDraft,
		},
		{
			name:    "codex pasted text chip",
			capture: "\x1b[1m›\x1b[0m \x1b[2m[Pasted text #1 +4 lines]\x1b[0m\n\n  GPT-6.2-Sol medium · ~/x\n",
			want:    PanelTerminalDraft,
		},
		{
			name:    "codex image chip",
			capture: "\x1b[1m›\x1b[0m \x1b[2m[Image #1]\x1b[0m\n\n  GPT-6.2-Sol medium · ~/x\n",
			want:    PanelTerminalDraft,
		},

		// Dialogs
		{name: "codex-update", file: "codex-update", want: PanelDialog},
		{name: "codex-update-narrow", file: "codex-update-narrow", want: PanelDialog},
		{
			name:    "codex trust dialog",
			capture: "Do you trust the contents of this directory?\n\n› 1. Yes, continue\n  2. No, quit\n",
			want:    PanelDialog,
		},
		{
			name:    "codex rate limit switch dialog",
			capture: "  Approaching rate limits\n  Switch to gpt-6-luna for lower credit usage?\n› 1. Switch to gpt-6-luna\n  2. Keep current model\n  enter select · esc back\n",
			want:    PanelDialog,
		},
		{
			name:       "codex deciding hook",
			file:       "codex-idle",
			hookState:  agent.Waiting,
			waitingFor: agent.PermissionPrompt,
			want:       PanelDialog,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capStr := tt.capture
			if tt.file != "" {
				capStr = golden(t, "testdata/"+tt.file+".txt")
			}
			got := ClassifyPanel("Codex", tt.hookState, tt.waitingFor, capStr)
			if got != tt.want {
				t.Errorf("ClassifyPanel(Codex, %q, %q) = %q, want %q", tt.hookState, tt.waitingFor, got, tt.want)
			}
		})
	}
}
