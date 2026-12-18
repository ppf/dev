package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

// A plain dev serve pair (no flags) gives a device whose /manager text+image send passes --go with manager scope.
func TestPlainPairPageSendClaimedWithManagerScope(t *testing.T) {
	const text = "Możemy usunąć linie jak ma no data?"
	img := serve.ManagerImage{Ext: ".png", SHA256: "feedbeef", Data: []byte("\x89PNG\r\n\x1a\nfake")}

	// pair returns the device the manager-scope guard attaches for a session paired by a plain dev serve pair's code.
	pair := func(t *testing.T) *openbot.Device {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "serve")
		scopes, err := parseServeScopes("manager") // the --scope default
		if err != nil {
			t.Fatal(err)
		}
		code, err := serve.NewScopedCode(dir, scopes, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		auth := &serve.Auth{Dir: dir, BindKind: serve.Tailnet, Now: time.Now}
		req := httptest.NewRequest(http.MethodPost, "/v1/pair", strings.NewReader(fmt.Sprintf(`{"code":%q,"device":"iPhone"}`, code)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		if auth.Pair(w, req); w.Code != http.StatusOK {
			t.Fatalf("pair: %d %s", w.Code, w.Body)
		}
		var device *openbot.Device
		send := httptest.NewRequest(http.MethodPost, "/v1/manager/send", nil)
		send.AddCookie(w.Result().Cookies()[0])
		guarded := auth.SessionWithScope(serve.ScopeManager, false)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			device = serve.PairedDevice(r)
		}))
		guarded.ServeHTTP(httptest.NewRecorder(), send)
		if device == nil || device.ID == "" || device.Label != "iPhone" {
			t.Fatalf("guard device = %+v, want iPhone with a pair_id", device)
		}
		return device
	}

	for _, tc := range []struct {
		name    string
		device  func(t *testing.T) *openbot.Device
		wantErr string
	}{
		{"plain pair", pair, ""},
		{"session with no pair_id", func(*testing.T) *openbot.Device { return &openbot.Device{Label: "iPhone"} }, "no paired device with manager scope ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
			t.Setenv("TMUX_PANE", "%1")
			sock := filepath.Join(tmp, "tmux.sock")
			transcript := filepath.Join(tmp, "t.jsonl")
			if err := os.WriteFile(transcript, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			c := claudeManagerFake(sock, transcript, "conv-pair")
			resolve := func(*tmux.Client, string) (control.Agent, error) {
				return control.Agent{Pane: "%1", Label: "Claude"}, nil
			}
			var delivered string
			prompt := func(_ *tmux.Client, _ control.Clock, _, s string) (bool, error) { delivered = s; return true, nil }
			if _, err := pageManagerSendWith(c, control.RealClock, resolve, prompt, "web-pair-1", text, []serve.ManagerImage{img}, tc.device(t)); err != nil {
				t.Fatalf("pageManagerSendWith: %v", err)
			}
			if !strings.HasPrefix(delivered, text+"\n\n") {
				t.Fatalf("delivered %q, want the text and the picture's path", delivered)
			}
			row, err := json.Marshal(map[string]any{"type": "user", "uuid": "u-pair-1", "timestamp": time.Now().UTC().Format(time.RFC3339),
				"promptSource": "typed", "origin": map[string]string{"kind": "human"}, "message": map[string]string{"content": delivered}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(transcript, append(row, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			g, err := gateHandOnFull(c, inbox.KindWork, text, "", "", "", "boss-dev", text+"\nUsuń linie bez danych.", false)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("gate err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("gate: %v", err)
			}
			if g.h.Source != inbox.SourcePage || g.h.PageMsgID != "web-pair-1" {
				t.Fatalf("handoff %+v, want page source from web-pair-1", g.h)
			}
			rec, ok, err := inbox.LookupUserSend(sock, "web-pair-1", text, []string{img.SHA256})
			if err != nil || !ok || !rec.ManagerScope || rec.DeviceID == "" || rec.DeviceLabel != "iPhone" || rec.ClaimedUUID != "u-pair-1" {
				t.Fatalf("record %+v %v %v, want claimed by u-pair-1 with manager scope from iPhone", rec, ok, err)
			}
		})
	}
}

// claudeManagerFake is a tmux server with an idle Claude manager pane whose transcript is transcript.
func claudeManagerFake(sock, transcript, convID string) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == tmux.Format[managerAgentRow]():
				return tmux.FormatRow("manager", "claude", "claude"), nil
			case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
				return convID + "\x1f" + transcript + "\n", nil
			case fmtStr == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
				return "manager\tclaude\tclaude\n", nil
			case strings.Contains(fmtStr, "@agent_transcript"):
				return transcript + "\x1f" + convID + "\x1fclaude\x1fclaude\x1f\x1f\n", nil
			case strings.Contains(fmtStr, "@dev_boss_inbox"):
				return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
			case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
				return "$2-200\n", nil
			default:
				return sock + "\n", nil
			}
		case "capture-pane":
			return "────────────────────────────────────────\n❯\u00a0\n────────────────────────────────────────\n? for shortcuts\n", nil
		case "list-panes":
			set := map[string]string{
				"#{pane_id}":              "%1",
				"#{session_name}":         "manager",
				"#{session_id}":           "$1",
				"#{window_index}":         "1",
				"#{pane_current_command}": "claude",
				"#{@agent_cmd}":           "claude",
				"#{@agent_state}":         "idle",
				"#{@dev_herd}":            "1",
			}
			var row []string
			for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
				row = append(row, set[f])
			}
			return tmux.FormatRow(row[:len(row)-1]...), nil
		}
		return "", nil
	})
}
