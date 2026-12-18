package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/selector"
	"github.com/ppf/dev/internal/tmux"
)

// fakeClaudeUsage puts a claude on PATH whose /usage says Fable's week is used% used ("" for a claude that fails),
// with a state directory of its own, and returns the file that claude leaves when it is asked.
func fakeClaudeUsage(t *testing.T, used string) (asked string) {
	t.Helper()
	bin := t.TempDir()
	asked = filepath.Join(bin, "asked")
	script := "#!/bin/sh\n: > " + asked + "\nexit 1\n"
	if used != "" {
		result, err := json.Marshal(map[string]any{"is_error": false, "result": "Current week (all models): 45% used · resets Dec 24 at 7pm\n" +
			"Current week (Fable): " + used + "% used · resets Dec 24 at 7pm (Europe/Warsaw)\n"})
		if err != nil {
			t.Fatal(err)
		}
		script = "#!/bin/sh\n: > " + asked + "\n/bin/cat <<'EOF'\n" + string(result) + "\nEOF\n"
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	return asked
}

const fableProject = "[[project]]\nname = \"app\"\npath = \"/app\"\n"

func TestAgentPickClaudeOnFable(t *testing.T) {
	on := "[selector]\nclaude_on_fable = true\n"
	for _, tt := range []struct {
		name, config, used string
		args               []string
		want, fable        string
		asks               bool
	}{
		{"setting off: claude is never asked", "", "24", []string{"--kind", "feature"}, "feature (normal): claude opus medium ", "", false},
		{"setting on", on, "24", []string{"--kind", "feature"}, "feature (normal): claude fable medium ", "  fable: Claude on Fable, its week 24% used\n", true},
		{"Fable at 100%", on, "100", []string{"--kind", "feature"}, "feature (normal): claude opus medium ", "  fable: Fable week 100% used: normal table\n", true},
		{"meter unknown", on, "", []string{"--kind", "feature"}, "feature (normal): claude fable medium ", "  fable: Claude on Fable, its week unknown (claude /usage: exit status 1)\n", true},
		{"a review pick", on, "24", []string{"--review-of", "codex"}, "review-of:openai (normal): claude fable medium ", "  fable: Claude on Fable, its week 24% used\n", true},
		{"allowed models bind", on + "[selector.models]\nclaude = [\"opus\"]\n", "24", []string{"--kind", "feature"}, "feature (normal): claude opus medium ",
			"  fable: fable is not on the allowed models list: normal table\n", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := fakeClaudeUsage(t, tt.used)
			withConfig(t, tt.config+fableProject)
			out, errOut, err := execute(t, "", append([]string{"agent", "pick", "app", "--no-quota"}, tt.args...)...)
			if err != nil || !strings.HasPrefix(out, tt.want) || strings.Contains(out, "  fable: ") != (tt.fable != "") || !strings.Contains(out, tt.fable) {
				t.Errorf("pick = %q, %q, %v; want %q with %q", out, errOut, err, tt.want, tt.fable)
			}
			if _, err := os.Stat(asked); errors.Is(err, fs.ErrNotExist) == tt.asks {
				t.Errorf("claude asked: stat = %v, want asked %v", err, tt.asks)
			}
		})
	}
}

func TestLimitsFableWeek(t *testing.T) {
	asked := fakeClaudeUsage(t, "24")
	withConfig(t, fableProject)
	out, _, err := execute(t, "", "limits")
	if _, statErr := os.Stat(asked); err != nil || strings.Contains(out, "Fable") || !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("setting off: limits = %q, %v, claude asked: %v; want no Fable line and claude not asked", out, err, statErr)
	}
	withConfig(t, "[selector]\nclaude_on_fable = true\n"+fableProject)
	out, _, err = execute(t, "", "limits")
	if want := "week 76% left, resets Dec 24 at 7pm (Europe/Warsaw) (/usage just now)"; err != nil || !strings.Contains(out, "Fable (Claude)") || !strings.Contains(out, want) ||
		!strings.Contains(out, "Claude on Fable, its week 24% used") {
		t.Errorf("limits = %q, %v; want a Fable line with %q", out, err, want)
	}
	jsonOut, _, err := execute(t, "", "limits", "--json")
	var pools []selector.PoolLimits
	if err != nil || json.Unmarshal([]byte(jsonOut), &pools) != nil || len(pools) != 5 {
		t.Fatalf("limits --json = %q, %v", jsonOut, err)
	}
	if f := pools[0].Fable; pools[0].Pool != "claude" || f == nil || f.Out || f.Meter == nil || f.Meter.UsedPct != 24 || pools[1].Fable != nil {
		t.Errorf("claude pool's fable = %+v; want its week at 24%% used, and none on another pool", f)
	}

	fakeClaudeUsage(t, "")
	out, _, err = execute(t, "", "limits")
	if err != nil || !strings.Contains(out, "week unknown") || !strings.Contains(out, "Claude on Fable, its week unknown") || strings.Contains(out, "% left, resets Dec 24") {
		t.Errorf("claude silent: limits = %q, %v; want Fable's week unknown and no figure", out, err)
	}
}

func TestWorkerSubagent(t *testing.T) {
	on := "[selector]\nclaude_on_fable = true\n"
	for _, tt := range []struct {
		name, config, used, agentCmd, model, want string
	}{
		{"setting on, a Fable worker", on, "24", "", "fable", "fable"},
		{"named claude", on, "24", agent.Claude, "fable", "fable"},
		{"a worker on another model", on, "24", "", "opus", ""},
		{"Fable at 100%", on, "100", "", "fable", ""},
		{"another agent's worker", on, "24", agent.Codex, "fable", ""},
		{"setting off", "", "24", "", "fable", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := fakeClaudeUsage(t, tt.used)
			path := withConfig(t, tt.config+fableProject)
			// The pick's own read, which a start then goes by
			if _, _, err := execute(t, "", "agent", "pick", "app", "--kind", "feature", "--no-quota"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(asked); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			got, err := workerSubagent(cmd, path, tt.agentCmd, agent.Start{Model: tt.model})
			if _, statErr := os.Stat(asked); err != nil || got != tt.want || !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("workerSubagent = %q, %v, claude asked: %v; want %q and claude not asked", got, err, statErr, tt.want)
			}
		})
	}
}

func TestWorkerSubagentBadConfig(t *testing.T) {
	path := withConfig(t, "[selector]\nclaude_on_fable = \"yes\"\n"+fableProject)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	if got, err := workerSubagent(cmd, path, "", agent.Start{Model: "fable"}); err == nil || got != "" {
		t.Errorf("workerSubagent = %q, %v; want the config's error", got, err)
	}
}

func TestManagerOnFable(t *testing.T) {
	fakeClaudeUsage(t, "24")
	withConfig(t, "[selector]\nclaude_on_fable = true\n"+fableProject)
	for _, tt := range []struct {
		name    string
		running bool
		want    agent.Start
	}{
		{"a manager still to be made starts on Fable", false, agent.Start{Model: "fable"}},
		{"one that runs keeps its model", true, agent.Start{}},
	} {
		c := tmux.NewFake(func(args []string) (string, error) {
			if args[0] == "has-session" && !tt.running {
				return "", errors.New("no session")
			}
			return "", nil
		})
		cmd := &cobra.Command{}
		cmd.SetErr(io.Discard)
		cmd.SetContext(t.Context())
		if got, err := managerOnFable(cmd, c, "", agent.Start{}); err != nil || got != tt.want {
			t.Errorf("%s: managerOnFable = %+v, %v; want %+v", tt.name, got, err, tt.want)
		}
	}
}

func TestBossOnFable(t *testing.T) {
	on := config.SelectorConfig{ClaudeOnFable: true}
	for _, tt := range []struct {
		name, used, kind string
		cfg              config.SelectorConfig
		models           map[string][]string
		start            agent.Start
		want             agent.Start
		note             string
	}{
		{"setting off", "24", "", config.SelectorConfig{}, nil, agent.Start{Effort: "medium"}, agent.Start{Effort: "medium"}, ""},
		{"setting on", "24", "", on, nil, agent.Start{Effort: "medium"}, agent.Start{Model: "fable", Effort: "medium"}, "Claude on Fable, its week 24% used"},
		{"meter unknown", "", agent.Claude, on, nil, agent.Start{}, agent.Start{Model: "fable"}, "Claude on Fable, its week unknown (claude /usage: exit status 1)"},
		{"Fable at 100%", "100", "", on, nil, agent.Start{}, agent.Start{}, "Fable week 100% used: normal table"},
		{"--model given", "24", "", on, nil, agent.Start{Model: "opus"}, agent.Start{Model: "opus"}, ""},
		{"another agent's boss", "24", agent.Codex, on, nil, agent.Start{}, agent.Start{}, ""},
		{"allowed models bind", "24", "", on, map[string][]string{"claude": {"opus"}}, agent.Start{}, agent.Start{},
			"fable is not on the allowed models list: the boss starts on its own model"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeClaudeUsage(t, tt.used)
			var errOut strings.Builder
			cmd := &cobra.Command{}
			cmd.SetErr(&errOut)
			cmd.SetContext(t.Context())
			got, err := bossOnFable(cmd, tt.cfg, tt.models, tt.kind, tt.start)
			want := ""
			if tt.note != "" {
				want = fmt.Sprintf("ℹ  %s\n", tt.note)
			}
			if err != nil || got != tt.want || errOut.String() != want {
				t.Errorf("bossOnFable = %+v, %q, %v; want %+v, %q", got, errOut.String(), err, tt.want, want)
			}
		})
	}
}
