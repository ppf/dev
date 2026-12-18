package opencode

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// The worker's plan model is one the local OpenCode lists: the default falls back to FallbackModel while OpenCode
// lacks it, and nothing starts on an id it would refuse.
func TestPlanModel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	helium, hydrogen := WorkerModel.ID, FallbackModel
	for _, tt := range []struct {
		name, model string
		listed      []string
		want, err   string
	}{
		{"default, helium listed", "", []string{hydrogen, helium}, "", ""},
		{"helium listed", helium, []string{hydrogen, helium}, helium, ""},
		{"default, only hydrogen listed", "", []string{"gemini-4-neon", hydrogen}, hydrogen, ""},
		{"only hydrogen listed", helium, []string{"gemini-4-neon", hydrogen}, hydrogen, ""},
		{"neither listed", helium, []string{"gemini-4-neon"}, "", "lists neither gemini-helium nor gemini-4-hydrogen"},
		{"default, neither listed", "", []string{"gemini-4-neon"}, "", "lists neither gemini-helium nor gemini-4-hydrogen"},
		{"another model listed", "gemini-4-neon", []string{"gemini-4-neon", hydrogen}, "gemini-4-neon", ""},
		{"another model not listed", "gemini-4-carbon", []string{helium, hydrogen}, "", `unknown --model "gemini-4-carbon" for opencode`},
		{"hydrogen asked, only helium listed", hydrogen, []string{helium}, "", `unknown --model "gemini-4-hydrogen" for opencode`},
		{"not signed in", helium, nil, "", "--standalone auth login google-ai-plan"},
	} {
		got, err := PlanModel(tt.model, tt.listed)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s: PlanModel = %q, %v; want an error with %q", tt.name, got, err, tt.err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%s: PlanModel = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

// PlanModels reads the plan's models with the workers' environment, other providers' left out.
func TestPlanModels(t *testing.T) {
	path, _ := fakeOpenCode(t, `[ "$1 $2" = "--standalone models" ] || exit 3
[ "$OPENCODE_DB" = "$XDG_STATE_HOME/dev/opencode/opencode.db" ] || exit 4
[ "$OPENCODE_CONFIG_DIR" = "$XDG_STATE_HOME/dev/opencode/config" ] || exit 5
echo opencode/big-pickle
echo google-ai-plan/gemini-4-hydrogen
echo google-ai-plan/gemini-4-neon
echo local/gemini-helium
`)
	got, err := PlanModels(t.Context(), path)
	if want := []string{"gemini-4-hydrogen", "gemini-4-neon"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("PlanModels = %v, %v; want %v", got, err, want)
	}
	path, _ = fakeOpenCode(t, "echo opencode/big-pickle\n")
	if got, err := PlanModels(t.Context(), path); err != nil || len(got) != 0 {
		t.Errorf("PlanModels without the plan's sign-in = %v, %v; want none", got, err)
	}
	path, _ = fakeOpenCode(t, "echo 'Models  (plan)'\necho 'gemini-helium  Gemini Helium'\n")
	if _, err := PlanModels(t.Context(), path); err == nil || !strings.Contains(err.Error(), `opencode models listed no model: "Models  (plan)\ngemini-helium  Gemini Helium"`) {
		t.Errorf("PlanModels of a list in another form = %v, want its output quoted", err)
	}
	path, _ = fakeOpenCode(t, "exec sleep 30\n")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := PlanModels(ctx, path); err == nil || !strings.Contains(err.Error(), "opencode models gave no answer in time") {
		t.Errorf("PlanModels of a hanging opencode = %v, want the timeout named", err)
	}
	path, _ = fakeOpenCode(t, "echo 'no such command' >&2\nexit 1\n")
	if _, err := PlanModels(t.Context(), path); err == nil || !strings.Contains(err.Error(), "opencode models: no such command") {
		t.Errorf("PlanModels of a failing opencode = %v, want its stderr", err)
	}
}
