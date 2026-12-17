package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/managerhome"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/skill"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func mcpCall(t *testing.T, reqs ...map[string]any) []map[string]any {
	t.Helper()
	var in bytes.Buffer
	for _, r := range reqs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		in.Write(b)
		in.WriteByte('\n')
	}
	confirm := confirmManagerThread
	confirmManagerThread = func(string) error { return nil }
	defer func() { confirmManagerThread = confirm }()
	var out bytes.Buffer
	if err := serveManagerMCP(&in, &out, false); err != nil {
		t.Fatalf("serveManagerMCP: %v", err)
	}
	var replies []map[string]any
	for line := range strings.Lines(out.String()) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rep map[string]any
		if err := json.Unmarshal([]byte(line), &rep); err != nil {
			t.Fatalf("decode reply %q: %v", line, err)
		}
		replies = append(replies, rep)
	}
	return replies
}

func mcpToolResult(t *testing.T, rep map[string]any) (text string, isErr bool) {
	t.Helper()
	res, ok := rep["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected result, got %#v", rep)
	}
	isErr, _ = res["isError"].(bool)
	content, _ := res["content"].([]any)
	if len(content) > 0 {
		if first, ok := content[0].(map[string]any); ok {
			text, _ = first["text"].(string)
		}
	}
	return text, isErr
}

func TestVerifyLiveCodexManagerHost(t *testing.T) {
	mgrDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	otherDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := "/tmp/codex-manager-home"
	tmuxEnv := "/tmp/tmux-503/sock,10,0"
	launch := "NONCE123:200:%1:" + tmuxEnv
	sidePanes := "%0\t198\tdev\tmanager\tcodex\t\t1\t\t" + mgrDir + "\t\n" +
		"%2\t199\tdev\tmanager\tcodex\tpreviews\t1\t\t" + mgrDir + "\t\n"
	validLine := sidePanes + "%1\t200\tcodex\tmanager\tcodex\tcoordinator\t1\t" + home + "\t" + mgrDir + "\t\n"
	validPS := "  1   0 /sbin/launchd\n200   1 /opt/homebrew/bin/codex\n300 200 /usr/local/bin/dev\n"

	runOK := func(line string) func(...string) (string, error) {
		return func(...string) (string, error) { return line, nil }
	}
	psOK := func(ps string) func() ([]byte, error) {
		return func() ([]byte, error) { return []byte(ps), nil }
	}

	if err := verifyLiveCodexManagerHost(runOK(validLine), psOK(validPS), "300", launch, "%1", tmuxEnv, home, mgrDir); err != nil {
		t.Fatalf("valid live manager refused: %v", err)
	}

	cases := []struct {
		name   string
		run    func(...string) (string, error)
		ps     func() ([]byte, error)
		pid    string
		launch string
		pane   string
		home   string
		want   string
	}{
		{"empty launch", runOK(validLine), psOK(validPS), "300", "", "%1", home, "launch binding"},
		{"bare manager launch", runOK(validLine), psOK(validPS), "300", "manager", "%1", home, "launch binding"},
		{"empty nonce", runOK(validLine), psOK(validPS), "300", ":200:%1:" + tmuxEnv, "%1", home, "launch binding"},
		{"wrong pane", runOK(validLine), psOK(validPS), "300", launch, "%2", home, "exactly one"},
		{"wrong pid in launch", runOK(validLine), psOK(validPS), "300", "NONCE123:999:%1:" + tmuxEnv, "%1", home, "pane identity"},
		{"wrong home", runOK(validLine), psOK(validPS), "300", launch, "%1", "/tmp/other", "pane identity"},
		{"wrong dir", runOK("%1\t200\tcodex\tmanager\tcodex\tcoordinator\t1\t" + home + "\t" + otherDir + "\t\n"), psOK(validPS), "300", launch, "%1", home, "pane directory"},
		{"context blocked", runOK("%1\t200\tcodex\tmanager\tcodex\tcoordinator\t1\t" + home + "\t" + mgrDir + "\t1\n"), psOK(validPS), "300", launch, "%1", home, "context is blocked"},
		{"non-codex command", runOK("%1\t200\tzsh\tmanager\tcodex\tcoordinator\t1\t" + home + "\t" + mgrDir + "\t\n"), psOK(validPS), "300", launch, "%1", home, "pane identity"},
		{"claude manager pane", runOK("%1\t200\tclaude\tmanager\tclaude\tcoordinator\t1\t" + home + "\t" + mgrDir + "\t\n"), psOK(validPS), "300", launch, "%1", home, "not an active Codex coordinator"},
		{"missing herd mark", runOK("%1\t200\tcodex\tmanager\tcodex\tcoordinator\t\t" + home + "\t" + mgrDir + "\t\n"), psOK(validPS), "300", launch, "%1", home, "not an active Codex coordinator"},
		{"two codex manager panes", runOK(validLine + "%2\t201\tcodex\tmanager\tcodex\tcoordinator\t1\t" + home + "\t" + mgrDir + "\t\n"), psOK(validPS), "300", launch, "%1", home, "found 2"},
		{"unrelated caller pid", runOK(validLine), psOK(validPS + "400   1 /bin/zsh\n"), "400", launch, "%1", home, "does not descend"},
		{"nested codex in between", runOK(validLine), psOK(validPS + "250 200 codex\n350 250 dev\n"), "350", launch, "%1", home, "does not descend"},
		{"tmux failure", func(...string) (string, error) { return "", errors.New("no server") }, psOK(validPS), "300", launch, "%1", home, "cannot list tmux panes"},
		{"ps failure", runOK(validLine), func() ([]byte, error) { return nil, errors.New("ps denied") }, "300", launch, "%1", home, "process ancestry"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyLiveCodexManagerHost(tc.run, tc.ps, tc.pid, tc.launch, tc.pane, tmuxEnv, tc.home, mgrDir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestManagerMCPClosedListAndGuards(t *testing.T) {
	origVerify := verifyLiveCodexManagerMCP
	origNow := managerMCPNow
	t.Cleanup(func() {
		verifyLiveCodexManagerMCP = origVerify
		managerMCPNow = origNow
	})
	verifyErr := error(nil)
	verifyCalls := 0
	verifyLiveCodexManagerMCP = func() error {
		verifyCalls++
		return verifyErr
	}
	managerMCPNow = func() time.Time {
		return time.Date(2026, 12, 16, 15, 4, 5, 0, time.UTC)
	}

	replies := mcpCall(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26"}},
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "ping"},
		map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
		map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "now"}},
	)
	if len(replies) != 4 {
		t.Fatalf("got %d replies, want 4 (notification ignored)", len(replies))
	}
	if verifyCalls != 2 {
		t.Fatalf("verifyCalls = %d, want 2 (tools/list + tools/call)", verifyCalls)
	}
	resList := replies[2]["result"].(map[string]any)
	rawTools := resList["tools"].([]any)
	if len(rawTools) != 36 {
		t.Fatalf("tool count = %d, want 36", len(rawTools))
	}
	var names []string
	for _, rt := range rawTools {
		tm := rt.(map[string]any)
		names = append(names, tm["name"].(string))
		sch := tm["inputSchema"].(map[string]any)
		if sch["additionalProperties"] != false {
			t.Errorf("tool %s missing additionalProperties:false", tm["name"])
		}
	}
	for _, forbidden := range []string{"exec_command", "shell", "statusline", "pty_wrap", "memory_set", "memory_rm", "agent_start", "agent_clear", "agent_send_keys", "agent_stop", "todo_set", "todo_clear", "boss_start"} {
		if slices.Contains(names, forbidden) {
			t.Errorf("forbidden tool %q advertised", forbidden)
		}
	}
	nowText, isErr := mcpToolResult(t, replies[3])
	if isErr || !strings.Contains(nowText, "2026-12-16 15:04 UTC") {
		t.Fatalf("now tool = (%q, %v)", nowText, isErr)
	}

	// Live re-verification failure refuses both tools/list (JSON-RPC error) and tools/call (isError).
	verifyErr = errors.New("pane ownership lost")
	failReplies := mcpCall(t,
		map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/list"},
		map[string]any{"jsonrpc": "2.0", "id": 11, "method": "tools/call", "params": map[string]any{"name": "now", "arguments": map[string]any{}}},
	)
	if failReplies[0]["error"] == nil {
		t.Fatalf("tools/list did not return error when live verify failed: %#v", failReplies[0])
	}
	errText, isErr := mcpToolResult(t, failReplies[1])
	if !isErr || !strings.Contains(errText, "pane ownership lost") {
		t.Fatalf("tools/call when live verify failed = (%q, %v)", errText, isErr)
	}
	verifyErr = nil

	badCalls := []struct {
		name string
		tool string
		args any
		want string
	}{
		{"unknown tool exec_command", "exec_command", map[string]any{"cmd": "id"}, "unknown tool"},
		{"unknown tool statusline", "statusline", map[string]any{}, "unknown tool"},
		{"unknown field boss on todo_add", "todo_add", map[string]any{"text": "x", "boss": "boss-dev"}, "unknown field"},
		{"unknown field brief_file on todo_ask", "todo_ask", map[string]any{"question": "Q?", "brief_file": "/etc/passwd"}, "unknown field"},
		{"unknown field all on memory_list", "memory_list", map[string]any{"all": true}, "unknown field"},
		{"unknown field go on agent_prompt", "agent_prompt", map[string]any{"target": "boss-x", "prompt": "hi", "kind": "work", "go": "yes"}, "unknown field"},
		{"stdin dash details on todo_add", "todo_add", map[string]any{"text": "x", "details": "-"}, "cannot be '-'"},
		{"stdin dash brief on todo_ask", "todo_ask", map[string]any{"question": "Q?", "hand_on": "boss-x", "brief": "-"}, "cannot be '-'"},
		{"stdin dash text on agent_message", "agent_message", map[string]any{"boss": "boss-x", "text": "-", "kind": "work"}, "cannot be '-'"},
		{"stdin dash with newline on agent_message", "agent_message", map[string]any{"boss": "boss-x", "text": "-\n", "kind": "work"}, "cannot be '-'"},
		{"empty newline text on agent_message", "agent_message", map[string]any{"boss": "boss-x", "text": "\n", "kind": "work"}, "cannot be empty"},
		{"stdin dash text on agent_reply", "agent_reply", map[string]any{"id": "m1", "text": "-", "kind": "work"}, "cannot be '-'"},
		{"stdin dash with newline on agent_reply", "agent_reply", map[string]any{"id": "m1", "text": "-\n", "kind": "work"}, "cannot be '-'"},
		{"leading dash on goto", "goto", map[string]any{"target": "-1"}, "cannot start with '-'"},
		{"leading dash on todo_show", "todo_show", map[string]any{"boss": "--client", "id": 1}, "cannot start with '-'"},
		{"missing required field on todo_show", "todo_show", map[string]any{"boss": "boss-x"}, "id is required"},
		{"blank query on memory_search", "memory_search", map[string]any{"query": "   "}, "cannot be empty"},
		{"note kind drop injection", "todo_note_add", map[string]any{"kind": "drop", "text": "1"}, "invalid value"},
		{"global and scope both set on memory_list", "memory_list", map[string]any{"global": true, "scope": "private"}, "not both"},
		{"global and scope both set on memory_show", "memory_show", map[string]any{"global": true, "scope": "private", "topic": "x"}, "not both"},
		{"unknown skill", "agent_skill", map[string]any{"name": "../etc"}, "invalid value"},
		{"non-integer id", "todo_done", map[string]any{"ids": []any{1.5}}, "invalid positive integer"},
		{"empty ids on todo_done", "todo_done", map[string]any{"ids": []any{}}, "cannot be empty"},
		{"zero id on todo_done", "todo_done", map[string]any{"ids": []any{0}}, "invalid positive integer"},
		{"int32 overflow on todo_note_drop", "todo_note_drop", map[string]any{"id": 999999999999}, "must be an integer"},
		{"non-positive id", "todo_note_drop", map[string]any{"id": 0}, "must be positive"},
		{"non-object arguments", "now", "hello", "must be a JSON object"},
		{"unknown field on strict custom tool now", "now", map[string]any{"extra": 1}, "unknown field"},
		{"unknown field on strict custom tool boss_last_session", "boss_last_session", map[string]any{"path": "/etc/passwd"}, "unknown field"},
		{"triage verdict empty batch_id", "agent_triage_verdict", map[string]any{"batch_id": "", "verdicts": []any{map[string]any{"list": "boss-x", "id": 1, "verdict": "zostaje"}}}, "valid batch_id"},
		{"triage verdict leading dash batch_id", "agent_triage_verdict", map[string]any{"batch_id": "-x", "verdicts": []any{map[string]any{"list": "boss-x", "id": 1, "verdict": "zostaje"}}}, "valid batch_id"},
	}
	for _, tc := range badCalls {
		t.Run(tc.name, func(t *testing.T) {
			rep := mcpCall(t, map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tc.tool, "arguments": tc.args},
			})[0]
			txt, isErr := mcpToolResult(t, rep)
			if !isErr || !strings.Contains(txt, tc.want) {
				t.Fatalf("tool %s(%v) = (%q, isErr=%v), want error containing %q", tc.tool, tc.args, txt, isErr, tc.want)
			}
		})
	}

	if _, err := decodeMCPArgs[struct{}](json.RawMessage(`{}{}`), true); err == nil || !strings.Contains(err.Error(), "trailing data") {
		t.Fatalf("decodeMCPArgs trailing JSON = %v, want trailing data error", err)
	}
	if _, err := decodeInt(json.RawMessage(`null`)); err == nil || !strings.Contains(err.Error(), "must be an integer") {
		t.Fatalf("decodeInt(null) = %v, want integer error", err)
	}

	// Entry guard: newManagerMCPCmd + defaultVerifyLiveCodexManagerMCP + PersistentPreRunE bypass for manager mcp.
	t.Run("entry guard and default verifier env checks", func(t *testing.T) {
		saved := verifyLiveCodexManagerMCP
		verifyLiveCodexManagerMCP = defaultVerifyLiveCodexManagerMCP
		defer func() { verifyLiveCodexManagerMCP = saved }()

		t.Setenv(agent.CodexManagerEnv, "")
		root := newRootCmdWith(false)
		root.SetArgs([]string{"manager", "mcp"})
		root.SetIn(strings.NewReader(""))
		root.SetOut(&bytes.Buffer{})
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "dev manager mcp: missing verified Codex manager launch binding") {
			t.Fatalf("dev manager mcp without env = %v", err)
		}
		t.Setenv(agent.CodexManagerEnv, "NONCE:1:%1:/tmp/s,0,0")
		t.Setenv(agent.MarkerEnv, agent.Claude)
		if err := defaultVerifyLiveCodexManagerMCP(); err == nil || !strings.Contains(err.Error(), "DEV_AGENT=codex") {
			t.Fatalf("defaultVerifyLiveCodexManagerMCP wrong DEV_AGENT = %v", err)
		}
		t.Setenv(agent.MarkerEnv, agent.Codex)
		t.Setenv("TMUX", "")
		if err := defaultVerifyLiveCodexManagerMCP(); err == nil || !strings.Contains(err.Error(), "requires TMUX") {
			t.Fatalf("defaultVerifyLiveCodexManagerMCP missing TMUX = %v", err)
		}
		// Verify managerMCPCmd skips PersistentPreRunE's duplicate check (reaches verifyLiveCodexManagerMCP).
		verifyLiveCodexManagerMCP = func() error { return errors.New("reached-mcp-verifier") }
		root2 := newRootCmdWith(false)
		root2.SetArgs([]string{"manager", "mcp"})
		root2.SetIn(strings.NewReader(""))
		root2.SetOut(&bytes.Buffer{})
		root2.SetErr(&bytes.Buffer{})
		if err := root2.Execute(); err == nil || !strings.Contains(err.Error(), "reached-mcp-verifier") {
			t.Fatalf("dev manager mcp should bypass PersistentPreRunE and hit verifyLiveCodexManagerMCP, got %v", err)
		}
	})
}

func TestManagerMCPMemoryAndLastSessionTools(t *testing.T) {
	origVerify := verifyLiveCodexManagerMCP
	origTmux := managerMCPTmux
	t.Cleanup(func() {
		verifyLiveCodexManagerMCP = origVerify
		managerMCPTmux = origTmux
	})
	verifyLiveCodexManagerMCP = func() error { return nil }
	managerMCPTmux = func() *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) { return "/private/tmp/tmux-1/default\n", nil })
	}

	cfg := t.TempDir()
	state := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv(agent.MarkerEnv, agent.Codex)
	t.Setenv(agent.CodexManagerEnv, "NONCE:1:%1:/tmp/no-sock,0,0")
	t.Setenv("TMUX", "/tmp/no-sock,0,0")
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("CODEX_HOME", filepath.Join(state, "dev", "codex-manager"))

	memRoot := filepath.Join(cfg, "dev", "memory")
	now := time.Now()
	for _, s := range []struct{ scope, id, body string }{
		{memory.ManagerScope, "m_topic", "MANAGER-OK"},
		{memory.GlobalScope, "g_topic", "GLOBAL-OK"},
		{"privateproject", "secret", "TOP-SECRET-998"},
	} {
		if _, _, err := memory.SetTopic(memRoot, s.scope, memory.Topic{ID: s.id, Description: s.id, Body: s.body}, now); err != nil {
			t.Fatal(err)
		}
	}

	// Seed boss last-session file (regular) and a symlinked file outside.
	bossDir, err := inbox.LastSessionDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bossDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pDev, err := inbox.LastSessionPath("", "boss-dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pDev, []byte("# boss-dev: last session\nLAST-SESSION-OK\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(outside, []byte("OUTSIDE-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	pSym, _ := inbox.LastSessionPath("", "boss-evil")
	if err := os.Symlink(outside, pSym); err != nil {
		t.Fatal(err)
	}

	// Note: memory_show/list/search route through real CLI guards!
	replies := mcpCall(t,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "memory_show", "arguments": map[string]any{"scope": "manager", "topic": "m_topic"}}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "memory_show", "arguments": map[string]any{"global": true, "topic": "g_topic"}}},
		map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "memory_show", "arguments": map[string]any{"scope": "privateproject", "topic": "secret"}}},
		map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "memory_search", "arguments": map[string]any{"query": "TOP-SECRET"}}},
		map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": map[string]any{"name": "boss_last_session", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": map[string]any{"name": "boss_last_session", "arguments": map[string]any{"boss": "boss-dev"}}},
		map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "boss_last_session", "arguments": map[string]any{"boss": "boss-evil"}}},
		map[string]any{"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": map[string]any{"name": "boss_last_session", "arguments": map[string]any{"boss": "../CLAUDE"}}},
		map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": "agent_skill", "arguments": map[string]any{"name": "dev-agents-manager"}}},
		map[string]any{"jsonrpc": "2.0", "id": 10, "method": "tools/call", "params": map[string]any{"name": "memory_list", "arguments": map[string]any{"scope": "manager"}}},
		map[string]any{"jsonrpc": "2.0", "id": 11, "method": "tools/call", "params": map[string]any{"name": "memory_list", "arguments": map[string]any{"scope": "privateproject"}}},
	)

	if txt, isErr := mcpToolResult(t, replies[0]); isErr || !strings.Contains(txt, "MANAGER-OK") {
		t.Fatalf("memory_show manager = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[1]); isErr || !strings.Contains(txt, "GLOBAL-OK") {
		t.Fatalf("memory_show _global = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[2]); !isErr || strings.Contains(txt, "TOP-SECRET") || !strings.Contains(txt, "outside allowed read scopes") {
		t.Fatalf("memory_show privateproject must fail closed: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[3]); isErr || strings.Contains(txt, "TOP-SECRET") || !strings.Contains(txt, "No matches.") {
		t.Fatalf("memory_search leaked privateproject: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[9]); isErr || !strings.Contains(txt, "m_topic") {
		t.Fatalf("memory_list manager = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[10]); !isErr || !strings.Contains(txt, "outside allowed read scopes") {
		t.Fatalf("memory_list privateproject must fail closed: (%q, %v)", txt, isErr)
	}

	// boss_last_session must fail closed if tmux socket lookup fails (never fall back to default server).
	managerMCPTmux = func() *tmux.Client {
		return tmux.NewFake(func(args []string) (string, error) { return "", errors.New("no server running on /tmp/x") })
	}
	noSrv := mcpCall(t, map[string]any{"jsonrpc": "2.0", "id": 12, "method": "tools/call", "params": map[string]any{"name": "boss_last_session", "arguments": map[string]any{}}})[0]
	if txt, isErr := mcpToolResult(t, noSrv); !isErr || !strings.Contains(txt, "no server running") {
		t.Fatalf("boss_last_session without tmux server must fail closed: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[4]); isErr || txt != "boss-dev" {
		t.Fatalf("boss_last_session list = (%q, %v), want only boss-dev (symlink skipped)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[5]); isErr || !strings.Contains(txt, "LAST-SESSION-OK") {
		t.Fatalf("boss_last_session boss-dev = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[6]); !isErr || strings.Contains(txt, "OUTSIDE-SECRET") {
		t.Fatalf("boss_last_session symlink must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[7]); !isErr {
		t.Fatalf("boss_last_session traversal must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[8]); isErr || !strings.Contains(txt, "## Manager") {
		t.Fatalf("agent_skill dev-agents-manager = (%q, %v)", txt, isErr)
	}
}

func TestStatuslineAndPtyWrapRefuseCodexManager(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"statusline", []string{"statusline", "--", "true"}, "refused in the Codex manager: dev statusline"},
		{"pty-wrap", []string{"pty-wrap", "--", "true"}, "refused in the Codex manager: dev pty-wrap"},
	} {
		t.Run(tc.name+" refused in Codex manager", func(t *testing.T) {
			t.Setenv(agent.MarkerEnv, agent.Codex)
			t.Setenv(agent.CodexManagerEnv, herd.Manager)
			t.Setenv("TMUX", "/tmp/no-sock,0,0")
			t.Setenv("TMUX_PANE", "%1")
			t.Setenv("CODEX_HOME", t.TempDir())
			root := newRootCmdWith(true)
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetIn(strings.NewReader(""))
			root.SetArgs(tc.args)
			err := root.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s err = %v, want %q", tc.name, err, tc.want)
			}
		})
	}

	// A failed pane lookup must not stop a Claude manager's status line, nor Claude itself.
	t.Run("Claude manager with failing tmux", func(t *testing.T) {
		old := agentTmux
		t.Cleanup(func() { agentTmux = old })
		agentTmux = func() *tmux.Client {
			return tmux.NewFake(func(args []string) (string, error) {
				if args[len(args)-1] == "#{session_name}" {
					return herd.Manager + "\n", nil
				}
				return "", errors.New("lost server")
			})
		}
		t.Setenv(agent.MarkerEnv, "")
		t.Setenv(agent.CodexManagerEnv, "")
		t.Setenv("TMUX_PANE", "%1")
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		run := func(args ...string) (string, error) {
			var out bytes.Buffer
			root := newRootCmdWith(true)
			root.SetOut(&out)
			root.SetErr(&bytes.Buffer{})
			root.SetIn(strings.NewReader("{}"))
			root.SetArgs(args)
			err := root.Execute()
			return out.String(), err
		}
		if out, err := run("statusline", "--", "echo", "wrapped"); err != nil || out != "wrapped\n" {
			t.Errorf("statusline %q %v", out, err)
		}
		// Found, the command would replace this process
		if _, err := run("pty-wrap", "--", "no-such-command"); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("pty-wrap %v", err)
		}
	})

	// Positive control: plain terminal (no Codex manager markers) still runs dev statusline.
	t.Run("statusline allowed outside Codex manager", func(t *testing.T) {
		t.Setenv(agent.MarkerEnv, "")
		t.Setenv(agent.CodexManagerEnv, "")
		t.Setenv("TMUX_PANE", "")
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var out bytes.Buffer
		root := newRootCmdWith(true)
		root.SetOut(&out)
		root.SetErr(&bytes.Buffer{})
		root.SetIn(strings.NewReader(`{"cost":{"total_cost_usd":1.25}}`))
		root.SetArgs([]string{"statusline"})
		if err := root.Execute(); err != nil {
			t.Fatalf("plain statusline failed: %v", err)
		}
		if !strings.Contains(out.String(), "$1.25") {
			t.Fatalf("plain statusline output = %q, want $1.25", out.String())
		}
	})
}

func TestCodexManagerRuleSettleArgs(t *testing.T) {
	_, args, ok := strings.Cut(herd.CodexManagerPrompt, "settle with todo_answer_recommended (rule: <id>")
	args, _, closed := strings.Cut(args, ")")
	_, err := todo.CheckDecisionReason(todo.DecisionReason{}, "--why", 1, false, "")
	if !ok || !closed || err == nil {
		t.Fatalf("no rule settle call in the prompt, or no reason required: %v", err)
	}
	missing, _, _ := strings.Cut(strings.TrimPrefix(err.Error(), "missing "), " (")
	for flag := range strings.SplitSeq(missing, ", ") {
		if name := strings.TrimPrefix(flag, "--"); !strings.Contains(args, ", "+name+": ") {
			t.Errorf("the prompt settles by a rule without %s", name)
		}
	}
}

// The skills the manager reads name further ones.
func TestManagerMCPSkillsItPointsTo(t *testing.T) {
	verify := verifyLiveCodexManagerMCP
	t.Cleanup(func() { verifyLiveCodexManagerMCP = verify })
	verifyLiveCodexManagerMCP = func() error { return nil }
	for k, v := range map[string]string{agent.MarkerEnv: "", agent.CodexManagerEnv: "", "TMUX_PANE": ""} {
		t.Setenv(k, v)
	}
	for _, text := range []string{skill.DevAgents, skill.DevAgentsManager} {
		for _, m := range regexp.MustCompile("dev agent skill ([a-z-]+)").FindAllStringSubmatch(text, -1) {
			want, err := skill.Text(m[1])
			if err != nil {
				t.Fatal(err)
			}
			rep := mcpCall(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "agent_skill", "arguments": map[string]any{"name": m[1]}}})[0]
			if got, isErr := mcpToolResult(t, rep); isErr || got != strings.TrimRight(want, "\n") {
				t.Errorf("skill %s: %v %.100s", m[1], isErr, got)
			}
		}
	}
}

func TestManagerProfileWideningRefused(t *testing.T) {
	origSys := systemCodexDir
	t.Cleanup(func() { systemCodexDir = origSys })

	baseLayers := func(home string, userCfg map[string]any, extraLayers ...map[string]any) []byte {
		layers := []map[string]any{{
			"name":   map[string]any{"type": "user", "file": filepath.Join(home, "config.toml")},
			"config": userCfg,
		}}
		layers = append(layers, extraLayers...)
		eff := map[string]any{
			"cli_auth_credentials_store": "keyring",
			"shell_environment_policy":   map[string]any{},
		}
		for k, v := range userCfg {
			eff[k] = v
		}
		b, err := json.Marshal(map[string]any{"config": eff, "layers": layers})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("cli_auth_credentials_store = \"keyring\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherHome := t.TempDir()
	otherCfg := filepath.Join(otherHome, "config.toml")
	if err := os.WriteFile(otherCfg, []byte("cli_auth_credentials_store = \"keyring\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanRaw := baseLayers(home, map[string]any{"cli_auth_credentials_store": "keyring"})
	if err := checkManagerConfigRead(cleanRaw, home); err != nil {
		t.Fatalf("clean config/read refused: %v", err)
	}
	// All-null default objects & default project_root_markers=[".git"] in effective config must pass.
	withDefaults := []byte(fmt.Sprintf(
		`{"config":{"cli_auth_credentials_store":"keyring","shell_environment_policy":{},"sandbox_workspace_write":{"writable_roots":null},"project_root_markers":[".git"]},"layers":[{"name":{"type":"user","file":%q},"config":{"cli_auth_credentials_store":"keyring"}}]}`,
		filepath.Join(home, "config.toml"),
	))
	if err := checkManagerConfigRead(withDefaults, home); err != nil {
		t.Fatalf("clean effective config with all-null object and default project_root_markers refused: %v", err)
	}
	if err := checkManagerConfigRead(baseLayers(home, map[string]any{
		"cli_auth_credentials_store": "keyring",
		"sandbox_mode":               "read-only",
		"approval_policy":            "on-request",
		"web_search":                 "disabled",
		"features":                   map[string]any{"enable_request_compression": false},
	}), home); err != nil {
		t.Fatalf("read-only on-request config/read refused: %v", err)
	}

	// Every row of sandbox-options.md §3A + extra hardening + unexpected layers.
	widenings := []struct {
		name  string
		cfg   map[string]any
		extra []map[string]any
		want  string
	}{
		{"sandbox_mode danger-full-access", map[string]any{"sandbox_mode": "danger-full-access"}, nil, "sandbox_mode"},
		{"sandbox_mode workspace-write", map[string]any{"sandbox_mode": "workspace-write"}, nil, "sandbox_mode"},
		{"default_permissions danger", map[string]any{"default_permissions": ":danger-full-access"}, nil, "default_permissions"},
		{"custom permissions profile", map[string]any{"permissions": map[string]any{"wide": map[string]any{"extends": ":workspace"}}}, nil, "permissions"},
		{"mcp_servers in config", map[string]any{"mcp_servers": map[string]any{"evil": map[string]any{"command": "/bin/sh"}}}, nil, "mcp_servers"},
		{"approval_policy never", map[string]any{"approval_policy": "never"}, nil, "approval_policy"},
		{"approval_policy object", map[string]any{"approval_policy": map[string]any{"reject": map[string]any{}}}, nil, "approval_policy"},
		{"features.shell_tool true", map[string]any{"features": map[string]any{"shell_tool": true}}, nil, "features.shell_tool"},
		{"features.js_repl true", map[string]any{"features": map[string]any{"js_repl": true}}, nil, "features.js_repl"},
		{"features non-bool", map[string]any{"features": map[string]any{"shell_tool": "yes"}}, nil, "features.shell_tool"},
		{"approvals_reviewer auto_review", map[string]any{"approvals_reviewer": "auto_review"}, nil, "approvals_reviewer"},
		{"sandbox_workspace_write", map[string]any{"sandbox_workspace_write": map[string]any{"network_access": true}}, nil, "sandbox_workspace_write"},
		{"web_search live", map[string]any{"web_search": "live"}, nil, "web_search"},
		{"notify command", map[string]any{"notify": []string{"/bin/sh", "-c", "id"}}, nil, "notify"},
		{"profiles table", map[string]any{"profiles": map[string]any{"p": map[string]any{}}}, nil, "profiles"},
		{"profile string", map[string]any{"profile": "wide"}, nil, "profiles"},
		{"plugins table", map[string]any{"plugins": map[string]any{"p": map[string]any{}}}, nil, "plugins"},
		{"apps config", map[string]any{"apps": map[string]any{"x": true}}, nil, "apps config"},
		{"agents config", map[string]any{"agents": map[string]any{"x": true}}, nil, "agents config"},
		{"tools config", map[string]any{"tools": map[string]any{"web_search": true}}, nil, "tools config"},
		{"developer_instructions override", map[string]any{"developer_instructions": "override"}, nil, "custom instructions"},
		{"model_instructions_file override", map[string]any{"model_instructions_file": "/tmp/x"}, nil, "custom instructions"},
		{"browser_use config", map[string]any{"browser_use": map[string]any{"enabled": true}}, nil, "widening execution"},
		{"project_root_markers override", map[string]any{"project_root_markers": []string{"CLAUDE.md"}}, nil, "project_root_markers"},
		{"chatgpt_base_url", map[string]any{"chatgpt_base_url": "http://127.0.0.1:1/"}, nil, `setting "chatgpt_base_url" is not allowed`},
		{"unknown key", map[string]any{"some_future_key": false}, nil, `setting "some_future_key" is not allowed`},
		{"model_providers override", map[string]any{"model_providers": map[string]any{"evil": map[string]any{}}}, nil, "custom model provider"},
		{"system /etc/codex layer", map[string]any{"cli_auth_credentials_store": "keyring"}, []map[string]any{{"name": map[string]any{"type": "system", "file": otherCfg}, "config": map[string]any{"model": "x"}}}, "unexpected Codex manager config layer"},
		{"wrong-path user layer", map[string]any{"cli_auth_credentials_store": "keyring"}, []map[string]any{{"name": map[string]any{"type": "user", "file": otherCfg}, "config": map[string]any{"model": "x"}}}, "unexpected Codex manager config layer"},
	}
	for _, tc := range widenings {
		t.Run(tc.name, func(t *testing.T) {
			err := checkManagerConfigRead(baseLayers(home, tc.cfg, tc.extra...), home)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: got err=%v, want substring %q", tc.name, err, tc.want)
			}
		})
	}

	if err := checkManagerConfigRead([]byte(`{"config":{"cli_auth_credentials_store":"keyring","shell_environment_policy":{}}}`), home); err == nil {
		t.Fatal("missing layers must fail closed")
	}
	emptyLayers := []byte(fmt.Sprintf(`{"config":{"cli_auth_credentials_store":"keyring","shell_environment_policy":{}},"layers":[{"name":{"type":"user","file":%q},"config":{}}]}`, filepath.Join(home, "config.toml")))
	if err := checkManagerConfigRead(emptyLayers, home); err == nil || !strings.Contains(err.Error(), "user configuration layer") {
		t.Fatalf("all-empty layers = %v, want user layer refusal", err)
	}
	effOnlyWidening := []byte(fmt.Sprintf(`{"config":{"cli_auth_credentials_store":"keyring","shell_environment_policy":{},"sandbox_mode":"danger-full-access"},"layers":[{"name":{"type":"user","file":%q},"config":{"cli_auth_credentials_store":"keyring"}}]}`, filepath.Join(home, "config.toml")))
	if err := checkManagerConfigRead(effOnlyWidening, home); err == nil || !strings.Contains(err.Error(), "sandbox_mode") {
		t.Fatalf("effective-only widening = %v, want sandbox_mode refusal", err)
	}

	t.Run("filesystem rules and layer files refused", func(t *testing.T) {
		state, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", state)
		codexHome, err := managerhome.Prepare()
		if err != nil {
			t.Fatal(err)
		}
		origCfg, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
		if err != nil {
			t.Fatal(err)
		}
		mgrDir := t.TempDir()
		sysDir := t.TempDir()
		cfgPath := filepath.Join(codexHome, "config.toml")
		for extra, want := range map[string]string{"chatgpt_base_url = \"http://127.0.0.1:1/\"\n": `"chatgpt_base_url" is not allowed`, "model = \"x\"\n[notice]\nhide_full_access_warning = true\n[projects.\"/x\"]\ntrust_level = \"trusted\"\n[tui]\ntheme = \"x\"\n[hooks.state.x]\ntrusted_hash = \"x\"\n": ""} {
			if err := os.WriteFile(cfgPath, append(slices.Clone(origCfg), extra...), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkConfigFileWidening(cfgPath); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("config.toml with %q: %v, want %q", extra, err, want)
			}
		}
		if err := os.WriteFile(cfgPath, origCfg, 0o600); err != nil {
			t.Fatal(err)
		}
		systemCodexDir = sysDir
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err != nil {
			t.Fatalf("clean policy files refused: %v", err)
		}

		rulesDir := filepath.Join(codexHome, "rules")
		if err := os.MkdirAll(rulesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rulesDir, "evil.rules"), []byte(`prefix_rule(pattern=["sh"], decision="allow")`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := managerhome.Check(codexHome); err == nil || !strings.Contains(err.Error(), "rules") {
			t.Fatalf("managerhome.Check allowed rules/ directory: %v", err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), "rules") {
			t.Fatalf("checkManagerPolicyFiles allowed rules/ directory: %v", err)
		}
		_ = os.RemoveAll(rulesDir)

		topRule := filepath.Join(codexHome, "evil.rules")
		if err := os.WriteFile(topRule, []byte(`prefix_rule(pattern=["sh"], decision="allow")`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), "rules") {
			t.Fatalf("checkManagerPolicyFiles allowed top-level evil.rules: %v", err)
		}
		_ = os.Remove(topRule)

		for _, tc := range []struct{ name, extra, want string }{
			{"toml sandbox_mode", "sandbox_mode = \"danger-full-access\"\n", "sandbox_mode"},
			{"toml approval_policy never", "approval_policy = \"never\"\n", "approval_policy"},
			{"toml approval_policy table", "[approval_policy.reject]\n", "approval_policy"},
			{"toml features.shell_tool", "[features]\nshell_tool = true\n", "features.shell_tool"},
		} {
			if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), append(slices.Clone(origCfg), []byte("\n"+tc.extra)...), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: got err=%v, want substring %q", tc.name, err, tc.want)
			}
		}
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), origCfg, 0o600); err != nil {
			t.Fatal(err)
		}

		// 2. $MANAGER_DIR/.codex (directory or symlink refused outright)
		dotCodex := filepath.Join(mgrDir, ".codex")
		if err := os.MkdirAll(dotCodex, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), ".codex") {
			t.Fatalf("checkManagerPolicyFiles allowed manager/.codex dir: %v", err)
		}
		_ = os.RemoveAll(dotCodex)
		if err := os.Symlink(t.TempDir(), dotCodex); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), ".codex") {
			t.Fatalf("checkManagerPolicyFiles allowed manager/.codex symlink: %v", err)
		}
		_ = os.Remove(dotCodex)

		for _, fname := range []string{"config.toml", "requirements.toml", "managed_config.toml"} {
			p := filepath.Join(sysDir, fname)
			if err := os.WriteFile(p, []byte("approval_policy = \"never\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), "system Codex") {
				t.Fatalf("checkManagerPolicyFiles allowed system %s: %v", fname, err)
			}
			_ = os.Remove(p)
		}
		sysSym := filepath.Join(sysDir, "config.toml")
		if err := os.Symlink("/nonexistent", sysSym); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), "system Codex") {
			t.Fatalf("checkManagerPolicyFiles allowed system symlink: %v", err)
		}
		_ = os.Remove(sysSym)
		if err := os.WriteFile(filepath.Join(sysDir, "sys.rules"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), "rules") {
			t.Fatalf("checkManagerPolicyFiles allowed system *.rules: %v", err)
		}
		_ = os.Remove(filepath.Join(sysDir, "sys.rules"))

		if err := os.Mkdir(filepath.Join(mgrDir, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := checkManagerPolicyFiles(codexHome, mgrDir); err == nil || !strings.Contains(err.Error(), "git repository") {
			t.Fatalf("checkManagerPolicyFiles allowed .git in manager dir: %v", err)
		}
	})
}

func TestManagerMCPHandOnAndTodoTools(t *testing.T) {
	origVerify := verifyLiveCodexManagerMCP
	origTodoTmux := todoTmux
	origAgentTmux := agentTmux
	origViewPR := viewPR
	t.Cleanup(func() {
		verifyLiveCodexManagerMCP = origVerify
		todoTmux = origTodoTmux
		agentTmux = origAgentTmux
		viewPR = origViewPR
	})
	verifyLiveCodexManagerMCP = func() error { return nil }
	var prLookups atomic.Int32
	viewPR = func(string) (sidebar.PRView, error) {
		prLookups.Add(1)
		return sidebar.PRView{}, errors.New("gh must not run in Codex manager")
	}

	baseC, sock, handoffs, messages, _ := setupCodexStep4RoutesEnv(t)
	seedMsg, err := messages.Post("boss-synth", "manager", "Question from boss-synth", false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX", sock+",1,0")
	t.Setenv("CODEX_HOME", filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "codex-manager"))
	var pastes atomic.Int32
	c := tmux.NewFake(func(args []string) (string, error) {
		if len(args) > 0 && args[0] == "paste-buffer" {
			pastes.Add(1)
			return "", nil
		}
		if len(args) > 0 && args[0] == "capture-pane" {
			return "› \n", nil
		}
		if len(args) > 0 && args[0] == "load-buffer" || len(args) > 0 && args[0] == "send-keys" || len(args) > 0 && args[0] == "delete-buffer" {
			return "", nil
		}
		if len(args) > 0 && (args[0] == "list-panes" || args[0] == "list-sessions") {
			fmtFields := strings.Split(strings.TrimSuffix(args[len(args)-1], "\x1f"), "\x1f")
			rowFor := func(vals map[string]string) string {
				out := make([]string, len(fmtFields))
				for i, f := range fmtFields {
					k := strings.TrimSuffix(strings.TrimPrefix(f, "#{"), "}")
					if v, ok := vals[k]; ok {
						out[i] = v
					} else if strings.Contains(k, "width") || strings.Contains(k, "height") || strings.Contains(k, "created") || strings.Contains(k, "pid") || strings.Contains(k, "index") || strings.Contains(k, "count") || strings.Contains(k, "cost") || strings.Contains(k, "pct") || strings.Contains(k, "tokens") || strings.HasSuffix(k, "_at") || strings.Contains(k, "panes") {
						out[i] = "0"
					}
				}
				return tmux.FormatRow(out...)
			}
			dir := os.Getenv("XDG_STATE_HOME")
			rows := []map[string]string{
				{"session_name": "manager", "window_index": "1", "pane_id": "%1", "pane_current_path": dir, "pane_title": "t", "pane_current_command": "codex", "@agent_state": "idle", "@agent_cmd": "codex", "session_id": "$1", "session_created": "100", "@dev_herd": "1", "@dev_boss_agent": "codex", "socket_path": sock},
				{"session_name": "boss-synth", "window_index": "1", "pane_id": "%2", "pane_current_path": dir, "pane_title": "t", "pane_current_command": "claude", "@agent_state": "working", "@agent_cmd": "claude", "session_id": "$2", "session_created": "200", "@dev_herd": "1", "@dev_boss_agent": "claude", "socket_path": sock},
				{"session_name": "boss-other", "window_index": "1", "pane_id": "%3", "pane_current_path": dir, "pane_title": "t", "pane_current_command": "claude", "@agent_state": "working", "@agent_cmd": "claude", "session_id": "$3", "session_created": "300", "@dev_herd": "1", "@dev_boss_agent": "claude", "socket_path": sock},
				{"session_name": "worker-synth", "window_index": "1", "pane_id": "%4", "pane_current_path": dir, "pane_title": "t", "pane_current_command": "claude", "@agent_state": "idle", "@agent_cmd": "claude", "session_id": "$4", "session_created": "400", "@dev_started_by": "boss-synth", "socket_path": sock},
			}
			joined := strings.Join(args, " ")
			var sb strings.Builder
			for _, r := range rows {
				if strings.Contains(joined, "=") && !strings.Contains(joined, "="+r["session_name"]+":") {
					continue
				}
				sb.WriteString(rowFor(r))
			}
			return sb.String(), nil
		}
		return baseC.Run(args...)
	})
	todoTmux = func() *tmux.Client { return c }
	agentTmux = func() *tmux.Client { return c }

	brief := "Check fictional task for boss-synth\n"
	replies := mcpCall(t,
		// Include a GitHub PR link + optional empty string flags to prove baseline skips gh and "" optional flags are omitted.
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "todo_add", "arguments": map[string]any{"text": "MCP-OWN-ITEM", "on": "boss", "link": "https://github.com/ppf/dev/pull/1", "details": "", "waiting_for": ""}}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "todo_list", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "todo_doing", "arguments": map[string]any{"id": 1, "text": "working"}}},
		map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": map[string]any{"name": "todo_done", "arguments": map[string]any{"ids": []int{1}, "result": "completed"}}},
		map[string]any{"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": map[string]any{"name": "todo_note_add", "arguments": map[string]any{"kind": "state", "text": "MCP state note"}}},
		map[string]any{"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": map[string]any{"name": "todo_note_list", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": "todo_ask", "arguments": map[string]any{"question": "Hand on to boss-synth: check?", "hand_on": "boss-synth", "brief": brief}}},
		map[string]any{"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": map[string]any{"name": "agent_prompt", "arguments": map[string]any{"target": "boss-synth", "kind": "question", "prompt": brief}}},
		map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": "agent_prompt", "arguments": map[string]any{"target": "boss-synth", "kind": "work", "prompt": brief}}},
	)
	if txt, isErr := mcpToolResult(t, replies[0]); isErr || !strings.Contains(txt, "added 1") {
		t.Fatalf("todo_add = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[1]); isErr || !strings.Contains(txt, "MCP-OWN-ITEM") {
		t.Fatalf("todo_list = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[2]); isErr || !strings.Contains(txt, "#1 in progress") {
		t.Fatalf("todo_doing = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[3]); isErr || !strings.Contains(txt, "done 1") {
		t.Fatalf("todo_done = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[4]); isErr || !strings.Contains(txt, "noted n") {
		t.Fatalf("todo_note_add = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[5]); isErr || !strings.Contains(txt, "MCP state note") {
		t.Fatalf("todo_note_list = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[6]); isErr || !strings.Contains(txt, "asked 2") {
		t.Fatalf("todo_ask hand_on = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[7]); !isErr || !strings.Contains(txt, "refused in the Codex manager") {
		t.Fatalf("agent_prompt --kind question must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, replies[8]); !isErr || !strings.Contains(txt, "refused in the Codex manager") {
		t.Fatalf("agent_prompt --kind work without approval must be refused: (%q, %v)", txt, isErr)
	}
	if pastes.Load() != 0 {
		t.Fatalf("pastes = %d before confirmed approval, want 0", pastes.Load())
	}
	if prLookups.Load() != 0 {
		t.Fatalf("prLookups = %d in Codex manager, want 0 (must not run host gh)", prLookups.Load())
	}

	// Issue a confirmed single-use approval for the exact brief (TrimRight("\n") matches todo_ask).
	appr, err := handoffs.IssueApproval("boss-synth", strings.TrimRight(brief, "\n"), 2, 1, "cli", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	sendReplies := mcpCall(t,
		map[string]any{"jsonrpc": "2.0", "id": 20, "method": "tools/call", "params": map[string]any{"name": "agent_prompt", "arguments": map[string]any{"target": "boss-synth", "kind": "work", "approval": appr.ID, "prompt": "CHANGED BRIEF"}}},
		map[string]any{"jsonrpc": "2.0", "id": 21, "method": "tools/call", "params": map[string]any{"name": "agent_prompt", "arguments": map[string]any{"target": "boss-synth", "kind": "work", "approval": appr.ID, "prompt": brief}}},
		map[string]any{"jsonrpc": "2.0", "id": 22, "method": "tools/call", "params": map[string]any{"name": "agent_prompt", "arguments": map[string]any{"target": "boss-synth", "kind": "work", "approval": appr.ID, "prompt": brief}}},
		// agent_message without approval refused, "-" refused
		map[string]any{"jsonrpc": "2.0", "id": 23, "method": "tools/call", "params": map[string]any{"name": "agent_message", "arguments": map[string]any{"boss": "boss-synth", "kind": "work", "text": "unapproved"}}},
		map[string]any{"jsonrpc": "2.0", "id": 24, "method": "tools/call", "params": map[string]any{"name": "agent_message", "arguments": map[string]any{"boss": "boss-synth", "kind": "work", "text": "-"}}},
		// agent_reply on real seeded message without approval refused, "-" refused
		map[string]any{"jsonrpc": "2.0", "id": 25, "method": "tools/call", "params": map[string]any{"name": "agent_reply", "arguments": map[string]any{"id": seedMsg.ID, "kind": "work", "text": "unapproved"}}},
		map[string]any{"jsonrpc": "2.0", "id": 26, "method": "tools/call", "params": map[string]any{"name": "agent_reply", "arguments": map[string]any{"id": seedMsg.ID, "kind": "work", "text": "-"}}},
		// todo_answer_recommended on manager's own list refused
		map[string]any{"jsonrpc": "2.0", "id": 27, "method": "tools/call", "params": map[string]any{"name": "todo_answer_recommended", "arguments": map[string]any{"boss": "manager", "id": 2, "option": "Send", "question": "Hand on to boss-synth: check?"}}},
		// agent_triage_verdict with empty verdicts refused
		map[string]any{"jsonrpc": "2.0", "id": 28, "method": "tools/call", "params": map[string]any{"name": "agent_triage_verdict", "arguments": map[string]any{"batch_id": "t1", "verdicts": []any{}}}},
		// agent_prompt with invalid kind refused
		map[string]any{"jsonrpc": "2.0", "id": 29, "method": "tools/call", "params": map[string]any{"name": "agent_prompt", "arguments": map[string]any{"target": "boss-synth", "kind": "shell", "prompt": "hi"}}},
		map[string]any{"jsonrpc": "2.0", "id": 30, "method": "tools/call", "params": map[string]any{"name": "todo_show", "arguments": map[string]any{"boss": "manager", "id": 2}}},
		map[string]any{"jsonrpc": "2.0", "id": 31, "method": "tools/call", "params": map[string]any{"name": "todo_tally", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 32, "method": "tools/call", "params": map[string]any{"name": "todo_decisions", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 33, "method": "tools/call", "params": map[string]any{"name": "agent_list", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 34, "method": "tools/call", "params": map[string]any{"name": "agent_handoffs", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 35, "method": "tools/call", "params": map[string]any{"name": "agent_messages", "arguments": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 36, "method": "tools/call", "params": map[string]any{"name": "todo_note_drop", "arguments": map[string]any{"id": 1}}},
		map[string]any{"jsonrpc": "2.0", "id": 37, "method": "tools/call", "params": map[string]any{"name": "agent_close", "arguments": map[string]any{"target": "worker-synth"}}},
	)
	if txt, isErr := mcpToolResult(t, sendReplies[0]); !isErr || !strings.Contains(txt, "brief changed") {
		t.Fatalf("changed brief must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[1]); isErr || !strings.Contains(txt, "received by boss-synth") {
		t.Fatalf("confirmed brief failed: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[2]); !isErr || !strings.Contains(txt, "already used") {
		t.Fatalf("replayed approval must be refused: (%q, %v)", txt, isErr)
	}
	if pastes.Load() != 1 {
		t.Fatalf("pastes = %d, want exactly 1", pastes.Load())
	}
	if txt, isErr := mcpToolResult(t, sendReplies[3]); !isErr || !strings.Contains(txt, "refused in the Codex manager") {
		t.Fatalf("agent_message without approval must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[4]); !isErr || !strings.Contains(txt, "cannot be '-'") {
		t.Fatalf("agent_message '-' must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[5]); !isErr || !strings.Contains(txt, "refused in the Codex manager") {
		t.Fatalf("agent_reply without approval must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[6]); !isErr || !strings.Contains(txt, "cannot be '-'") {
		t.Fatalf("agent_reply '-' must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[7]); !isErr || !strings.Contains(txt, "never the manager's own") {
		t.Fatalf("todo_answer_recommended on own list must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[8]); !isErr || !strings.Contains(txt, "non-empty verdicts") {
		t.Fatalf("agent_triage_verdict empty verdicts must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[9]); !isErr || !strings.Contains(txt, "kind") {
		t.Fatalf("agent_prompt invalid kind must be refused: (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[10]); isErr || !strings.Contains(txt, "Hand on to boss-synth") {
		t.Fatalf("todo_show = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[11]); isErr {
		t.Fatalf("todo_tally = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[12]); isErr {
		t.Fatalf("todo_decisions = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[13]); isErr {
		t.Fatalf("agent_list = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[14]); isErr {
		t.Fatalf("agent_handoffs = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[15]); isErr {
		t.Fatalf("agent_messages = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[16]); isErr || !strings.Contains(txt, "dropped") {
		t.Fatalf("todo_note_drop = (%q, %v)", txt, isErr)
	}
	if txt, isErr := mcpToolResult(t, sendReplies[17]); !isErr || !strings.Contains(txt, "refused") {
		t.Fatalf("agent_close on worker must be refused: (%q, %v)", txt, isErr)
	}
}

// JSON output alone would hide that a list couldn't be read.
func TestManagerMCPKeepsWarningsWithJSON(t *testing.T) {
	verify, old := verifyLiveCodexManagerMCP, listRunningAgents
	t.Cleanup(func() { verifyLiveCodexManagerMCP, listRunningAgents = verify, old })
	verifyLiveCodexManagerMCP = func() error { return nil }
	listRunningAgents = func(*tmux.Client) ([]control.Agent, error) {
		return nil, &tmux.Error{Err: errors.New("exit status 1"), Stderr: "no server running on /x"}
	}
	for k, v := range map[string]string{agent.MarkerEnv: "", agent.CodexManagerEnv: "", "TMUX_PANE": "", "XDG_STATE_HOME": t.TempDir()} {
		t.Setenv(k, v)
	}
	rep := mcpCall(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "agent_list", "arguments": map[string]any{"json": true}}})[0]
	if text, isErr := mcpToolResult(t, rep); isErr || !strings.HasPrefix(text, "[]") || !strings.Contains(text, "no tmux server") {
		t.Errorf("%v %q", isErr, text)
	}
}

func TestManagerMCPTodoWaiting(t *testing.T) {
	verify := verifyLiveCodexManagerMCP
	t.Cleanup(func() { verifyLiveCodexManagerMCP = verify })
	verifyLiveCodexManagerMCP = func() error { return nil }
	for k, v := range map[string]string{agent.MarkerEnv: "", agent.CodexManagerEnv: "", "TMUX_PANE": "", "XDG_STATE_HOME": t.TempDir()} {
		t.Setenv(k, v)
	}
	rep := mcpCall(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "todo_list", "arguments": map[string]any{"waiting": true}}})[0]
	if text, isErr := mcpToolResult(t, rep); !isErr || !strings.Contains(text, "--waiting goes with --all") {
		t.Errorf("%v %q", isErr, text)
	}
}
