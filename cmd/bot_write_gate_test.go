package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/tmux"
)

func clearBotCallerEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"CLAUDECODE",
		"TMUX",
		"TMUX_PANE",
		agent.MarkerEnv,
		agent.CodexManagerEnv,
		agent.VersionEnv,
		agent.OpenBotMarkerEnv,
		agent.BotMarkerEnv,
	} {
		t.Setenv(k, "")
	}
}

func TestBotWriteCallerErr(t *testing.T) {
	dummyCmd := &cobra.Command{Use: "start"}
	parent := &cobra.Command{Use: "dev"}
	parent.AddCommand(dummyCmd)

	plainPane := tmux.NewFake(func(args []string) (string, error) {
		return strings.Join([]string{"%1", "shell", "", "", "", "", "", "", "zsh"}, tmux.Sep) + tmux.Sep + "\n", nil
	})
	emptyPane := tmux.NewFake(func(args []string) (string, error) {
		// Real tmux display-message -p -t %99999 exits 0 with all-empty format fields when the pane doesn't exist.
		return strings.Join([]string{"", "", "", "", "", "", "", "", ""}, tmux.Sep) + tmux.Sep + "\n", nil
	})
	noServer := tmux.NewFake(func(args []string) (string, error) {
		return "", &tmux.Error{Stderr: "no server running on /tmp/tmux-501/default", Err: errors.New("exit 1")}
	})
	noSocket := tmux.NewFake(func(args []string) (string, error) {
		return "", tmux.ErrNoSocket
	})
	missingPane := tmux.NewFake(func(args []string) (string, error) {
		return "", &tmux.Error{Stderr: "can't find pane: %99999", Err: errors.New("exit 1")}
	})
	brokenTmux := tmux.NewFake(func(args []string) (string, error) {
		return "", errors.New("permission denied")
	})

	cases := []struct {
		name string
		env  map[string]string
		c    *tmux.Client
		want string // "" means allowed
	}{
		{
			name: "no markers",
			c:    noServer,
			want: "requires a bot caller",
		},
		{
			name: "openbot marker alone",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1"},
			c:    noServer,
		},
		{
			name: "openbot marker with CLAUDECODE (Claude bot in OpenBot)",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "CLAUDECODE": "1"},
			c:    noServer,
		},
		{
			name: "dev bot marker alone",
			env:  map[string]string{agent.BotMarkerEnv: "1"},
			c:    noServer,
		},
		{
			name: "dev bot marker with CLAUDECODE refused",
			env:  map[string]string{agent.BotMarkerEnv: "1", "CLAUDECODE": "1"},
			c:    noServer,
			want: "CLAUDECODE set",
		},
		{
			name: "DEV_AGENT refused even with OPENBOT_AGENT_PROCESS",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", agent.MarkerEnv: agent.Codex},
			c:    noServer,
			want: agent.MarkerEnv + " set",
		},
		{
			name: "DEV_AGENT=claude refused even with OPENBOT_AGENT_PROCESS",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", agent.MarkerEnv: agent.Claude},
			c:    noServer,
			want: agent.MarkerEnv + " set",
		},
		{
			name: "DEV_AGENT=agy refused even with DEV_BOT_PROCESS",
			env:  map[string]string{agent.BotMarkerEnv: "1", agent.MarkerEnv: agent.Agy},
			c:    noServer,
			want: agent.MarkerEnv + " set",
		},
		{
			name: "DEV_CODEX_MANAGER refused even with OPENBOT_AGENT_PROCESS",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", agent.CodexManagerEnv: "1"},
			c:    noServer,
			want: agent.CodexManagerEnv + " set",
		},
		{
			name: "DEV_BOSS_VERSION refused even with OPENBOT_AGENT_PROCESS",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", agent.VersionEnv: "v0.142.0"},
			c:    noServer,
			want: agent.VersionEnv + " set",
		},
		{
			name: "plain user tmux shell with DEV_BOT_PROCESS allowed",
			env:  map[string]string{agent.BotMarkerEnv: "1", "TMUX": "/tmp/tmux-501/default,123,0", "TMUX_PANE": "%1"},
			c:    plainPane,
		},
		{
			name: "TMUX set without TMUX_PANE fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX": "/tmp/tmux-501/default,123,0"},
			c:    plainPane,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE nonexistent pane fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX": "/tmp/tmux-501/default,123,0", "TMUX_PANE": "%99999"},
			c:    missingPane,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE nonexistent pane (tmux exit 0 empty fields) fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX": "/tmp/tmux-501/default,123,0", "TMUX_PANE": "%99999"},
			c:    emptyPane,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE mismatched pane_id fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX": "/tmp/tmux-501/default,123,0", "TMUX_PANE": "%99"},
			c:    plainPane,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE malformed pane fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX": "/tmp/tmux-501/default,123,0", "TMUX_PANE": "%abc"},
			c:    plainPane,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE with no server fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX_PANE": "%99"},
			c:    noServer,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE with ErrNoSocket fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX_PANE": "%99"},
			c:    noSocket,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE unexpected tmux error fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX_PANE": "%1"},
			c:    brokenTmux,
			want: "cannot verify caller tmux pane",
		},
		{
			name: "TMUX_PANE with nil client fails closed",
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX_PANE": "%1"},
			c:    nil,
			want: "cannot verify caller tmux pane",
		},
	}

	// Add dev/agent tmux pane cases (even when env markers are forged/cleared).
	paneMarkers := []struct {
		name string
		row  []string
	}{
		{"manager session pane", []string{"%7", "manager", "", "", "", "", "", "", "zsh"}},
		{"herd boss pane", []string{"%7", "boss-dev", "1", "", "", "", "", "", "zsh"}},
		{"dev worker pane (@dev_started_by)", []string{"%7", "dev-feat", "", "$1", "", "", "", "", "zsh"}},
		{"boss coordinator pane (@dev_boss_pane)", []string{"%7", "boss-dev", "", "", "coordinator", "", "", "", "zsh"}},
		{"boss agent pane (@dev_boss_agent)", []string{"%7", "boss-dev", "", "", "", "codex", "", "", "zsh"}},
		{"trusted agent state pane", []string{"%7", "user-shell", "", "", "", "", "working", "node", "node"}},
		{"pane running claude", []string{"%7", "user-shell", "", "", "", "", "", "", "claude"}},
		{"pane running codex", []string{"%7", "user-shell", "", "", "", "", "", "", "codex"}},
		{"pane running agy", []string{"%7", "user-shell", "", "", "", "", "", "", "agy"}},
		{"pane running opencode", []string{"%7", "user-shell", "", "", "", "", "", "", "opencode"}},
	}
	for _, pm := range paneMarkers {
		row := strings.Join(pm.row, tmux.Sep) + tmux.Sep + "\n"
		cases = append(cases, struct {
			name string
			env  map[string]string
			c    *tmux.Client
			want string
		}{
			name: "dev/agent tmux pane refused: " + pm.name,
			env:  map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX_PANE": "%7"},
			c: tmux.NewFake(func(args []string) (string, error) {
				return row, nil
			}),
			want: "dev or agent tmux pane",
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearBotCallerEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			err := botWriteCallerErrWith(tc.c, dummyCmd)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("got error %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestBotFailureCode(t *testing.T) {
	t.Run("plain botFailure omits code", func(t *testing.T) {
		var buf bytes.Buffer
		cmd := &cobra.Command{Use: "x"}
		cmd.SetOut(&buf)
		err := botFailure(cmd, 3, errors.New("boom"))
		if exitCode(err) != 3 {
			t.Fatalf("exitCode = %d, want 3", exitCode(err))
		}
		if strings.Contains(buf.String(), `"code"`) {
			t.Fatalf("botFailure should omit code when empty, got %s", buf.String())
		}
		var out struct {
			Error     string `json:"error"`
			Committed *bool  `json:"committed"`
		}
		if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Error != "boom" || out.Committed == nil || *out.Committed {
			t.Fatalf("got %+v, want error=boom committed=false", out)
		}
	})

	t.Run("botFailureCode emits code and committed=false for exit 3", func(t *testing.T) {
		var buf bytes.Buffer
		cmd := &cobra.Command{Use: "x"}
		cmd.SetOut(&buf)
		err := botFailureCode(cmd, 3, botErrDisabled, errors.New("off"))
		if exitCode(err) != 3 {
			t.Fatalf("exitCode = %d, want 3", exitCode(err))
		}
		var out struct {
			Error     string `json:"error"`
			Code      string `json:"code"`
			Committed *bool  `json:"committed"`
		}
		if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Error != "off" || out.Code != botErrDisabled || out.Committed == nil || *out.Committed {
			t.Fatalf("got %+v", out)
		}
	})

	t.Run("botFailureCodeCommitted allows explicit false on exit 1", func(t *testing.T) {
		var buf bytes.Buffer
		cmd := &cobra.Command{Use: "x"}
		cmd.SetOut(&buf)
		f := false
		err := botFailureCodeCommitted(cmd, 1, "", &f, errors.New("rolled back"))
		if exitCode(err) != 1 {
			t.Fatalf("exitCode = %d, want 1", exitCode(err))
		}
		var out struct {
			Error     string `json:"error"`
			Committed *bool  `json:"committed"`
		}
		if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Committed == nil || *out.Committed {
			t.Fatalf("got committed=%v, want false", out.Committed)
		}
	})

	t.Run("botFailureCode exit 1 emits committed=null", func(t *testing.T) {
		var buf bytes.Buffer
		cmd := &cobra.Command{Use: "x"}
		cmd.SetOut(&buf)
		err := botFailureCode(cmd, 1, "", errors.New("uncertain"))
		if exitCode(err) != 1 {
			t.Fatalf("exitCode = %d, want 1", exitCode(err))
		}
		if !strings.Contains(buf.String(), `"committed":null`) {
			t.Fatalf("want committed:null, got %s", buf.String())
		}
	})
}
