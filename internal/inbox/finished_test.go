package inbox

import (
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/tmux"
)

func TestCheckFinished(t *testing.T) {
	now := time.Unix(1000, 0)
	const none, waits, limited = "", "planned wait until", "stopped at a usage limit"
	for _, tt := range []struct {
		name               string
		until, waitPrompts string
		prompts, at, codex string
		exited, stopped    bool
		want               string
	}{
		{name: "finished", prompts: "2", want: none},
		{name: "no prompt yet", want: none},
		{name: "waits", until: "2000", waitPrompts: "2", prompts: "2", want: waits},
		{name: "wait due, not woken yet", until: "900", waitPrompts: "2", prompts: "2", want: waits},
		{name: "wait restored", until: "2000", prompts: "2", want: waits},
		{name: "prompted since its wait", until: "2000", waitPrompts: "1", prompts: "2", want: none},
		{name: "waits, stopped", until: "2000", waitPrompts: "2", prompts: "2", stopped: true, want: waits},
		{name: "wait of an exited agent", until: "2000", waitPrompts: "2", prompts: "2", exited: true, want: none},
		{name: "limited", prompts: "2", at: "2", want: limited},
		{name: "limited before any prompt", at: "0", want: limited},
		{name: "limited, exited", prompts: "2", at: "2", exited: true, want: limited},
		{name: "limited, stopped", prompts: "2", at: "2", stopped: true, want: none},
		{name: "continued since", prompts: "3", at: "2", want: none},
		{name: "codex limited", prompts: "2", codex: "2:You'vehit", want: limited},
		{name: "codex continued since", prompts: "22", codex: "2:You'vehit", want: none},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := tmux.NewFake(func(args []string) (string, error) {
				if strings.Contains(args[len(args)-1], "@dev_resume_at") {
					return tmux.FormatRow(make([]string, 10)...), nil
				}
				reason := ""
				if tt.until != "" {
					reason = "CI"
				}
				return tmux.FormatRow(tt.until, reason, tt.waitPrompts, tt.prompts, tt.at, tt.codex), nil
			})
			err := CheckFinished(c, control.Agent{Session: "w", Pane: "%1", Label: "Claude", Exited: tt.exited}, tt.stopped, now)
			if tt.want == none && err != nil || tt.want != none && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("CheckFinished = %v, want %q", err, tt.want)
			}
		})
	}
}
