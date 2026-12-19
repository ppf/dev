package cmd

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
)

// fixtureToolRequest is Codex's model request offering dev's tools and extra, with more input items.
func fixtureToolRequest(extra, items string) string {
	var dev []string
	for _, tool := range managerMCPTools() {
		dev = append(dev, `{"type":"function","name":"`+tool.Name+`"}`)
	}
	server := `{"type":"namespace","name":"mcp__dev_manager","tools":[` + strings.Join(dev, ",") + `]}`
	return fixtureRequest(server+extra, items)
}

func fixtureRequest(tools, items string) string {
	return `{"model":"` + herd.CodexManagerModel + `","input":[{"type":"additional_tools","tools":[` + tools + `]}` + items + `]}`
}

func TestManagerToolsClosed(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"same name without its namespace", fixtureToolRequest(`,{"type":"function","name":"request_user_input","namespace":"x"}`, ""), "request_user_input"},
		{"all allowed", fixtureToolRequest(`,{"type":"namespace","name":"functions","tools":[{"name":"list_mcp_resource_templates"},{"name":"list_mcp_resources"},{"name":"read_mcp_resource"}]},{"type":"namespace","name":"message_user","tools":[{"name":"request_user_input"}]}`, ""), ""},
		{"only dev's", fixtureToolRequest("", `,{"type":"message"}`), ""},
		{"imagegen", fixtureToolRequest(`,{"type":"namespace","name":"image_gen","tools":[{"name":"imagegen"}]}`, ""), "image_gen.imagegen"},
		{"subagent", fixtureToolRequest(`,{"type":"namespace","name":"collaboration","tools":[{"name":"spawn_agent"}]}`, ""), "collaboration.spawn_agent"},
		{"patch", fixtureToolRequest(`,{"type":"custom","name":"apply_patch"}`, ""), "apply_patch"},
		{"nameless", fixtureToolRequest(`,{"type":"web_search"}`, ""), "web_search"},
		{"new kind of item", fixtureToolRequest("", `,{"type":"tool_bundle"}`), "input item tool_bundle"},
		{"no dev tools", fixtureRequest(`{"type":"namespace","name":"functions","tools":[{"name":"read_mcp_resource"}]}`, ""), "doesn't offer"},
		{"unreadable", "{", "cannot read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &modelStub{asked: make(chan struct{}), offered: map[string]bool{}}
			s.record(strings.NewReader(tc.body))
			if err := s.check(); tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestClosedManagerModels(t *testing.T) {
	other := `{"slug":"gpt-9","tool_mode":"code"}`
	got, err := closedManagerModels([]byte("login noise\n" + `{"models":[` + other + `,{"slug":"` + herd.CodexManagerModel + `","tool_mode":"code","apply_patch_tool_type":"freeform","multi_agent_version":"v2","experimental_supported_tools":["x"],"supports_search_tool":true,"context_window":5}]}`))
	want := `{"models":[{"apply_patch_tool_type":null,"context_window":5,"experimental_supported_tools":[],"multi_agent_version":null,"slug":"` + herd.CodexManagerModel + `","supports_search_tool":false,"tool_mode":null}]}`
	if err != nil || string(got) != want {
		t.Errorf("got %s %v", got, err)
	}
	if _, err := closedManagerModels([]byte(`{"models":[` + other + `]}`)); err == nil || !strings.Contains(err.Error(), "has no model "+herd.CodexManagerModel) {
		t.Errorf("without the pinned model: %v", err)
	}
}

func TestManagerToolsShellJobAndCause(t *testing.T) {
	began := time.Now()
	_, err := checkManagerTools(func(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
		script := "echo no such switch; exit 2"
		if args[0] == "debug" {
			script = `sleep 10 & echo '{"models":[{"slug":"` + herd.CodexManagerModel + `"}]}'`
		}
		return exec.CommandContext(ctx, "/bin/sh", "-c", script)
	})
	if err == nil || !strings.Contains(err.Error(), "no such switch") || time.Since(began) > 8*time.Second {
		t.Errorf("after %s: %v", time.Since(began), err)
	}
}

// The installed Codex, signed in with a made-up account in a throwaway home, against the local stub.
func TestManagerToolsInstalledCodex(t *testing.T) {
	path := ""
	for _, dir := range strings.Split(os.Getenv("PATH"), ":") {
		if dir != cmdTestTrapBin && path == "" {
			path, _ = exec.LookPath(dir + "/codex")
		}
	}
	if path == "" {
		t.Skip("no Codex installed")
	}
	codex := func(extra ...string) managerCodex {
		return func(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
			if args[0] != "debug" {
				args = slices.Concat(extra, args)
			}
			cmd := exec.CommandContext(ctx, path, args...)
			cmd.Dir, cmd.Env = dir, append([]string{"PATH=/usr/bin:/bin"}, env...)
			return cmd
		}
	}
	if _, err := checkManagerTools(codex()); err != nil {
		t.Fatal(err)
	}
	if _, err := checkManagerTools(codex("--enable", "current_time_reminder")); err == nil || !strings.Contains(err.Error(), "doesn't allow") {
		t.Errorf("a new tool passed: %v", err)
	}
}

func TestManagerThread(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(agent.CodexManagerEnv, "launch")
	if err := os.Mkdir(state+"/dev", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := confirmLiveManagerThread(""); err == nil {
		t.Error("no thread passed before any start")
	}
	start := func(thread, source string) error {
		g, err := managerGate("launch", "SessionStart", []byte(`{"hook_event_name":"SessionStart","source":"`+source+`","session_id":"`+thread+`"}`))
		if err == nil {
			_, err = g.ready.WriteString(thread + "\n")
			_ = g.ready.Close()
		}
		return err
	}
	if err := start("main", "startup"); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"startup", "compact"} {
		if err := start("second", source); err == nil {
			t.Errorf("a second thread took the manager over by %s", source)
		}
	}
	if err := start("main", "compact"); err != nil {
		t.Errorf("the manager's own compact: %v", err)
	}
	verify := verifyLiveCodexManagerMCP
	t.Cleanup(func() { verifyLiveCodexManagerMCP = verify })
	verifyLiveCodexManagerMCP = func() error { return nil }
	for thread, ok := range map[string]bool{"main": true, "second": false, "child": false, "": false} {
		var out strings.Builder
		call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"now","arguments":{},"_meta":{"threadId":"` + thread + `"}}}`
		if err := serveManagerMCP(strings.NewReader(call), &out, false); err != nil || strings.Contains(out.String(), "not the manager's own") == ok || strings.Contains(out.String(), `"isError":false`) != ok {
			t.Errorf("thread %q: %v %s", thread, err, out.String())
		}
	}
	if err := start("cleared", "clear"); err != nil || confirmLiveManagerThread("cleared") != nil || confirmLiveManagerThread("main") == nil {
		t.Errorf("/clear: %v", err)
	}
}
