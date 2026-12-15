package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

func TestServeMemory(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", state)
	toml := ""
	for _, p := range []string{"own", "other", "vitay"} {
		toml += fmt.Sprintf("[[project]]\nname = %q\npath = %q\n", p, t.TempDir())
	}
	if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "dev", "projects.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		ID     int
		Result struct {
			ProtocolVersion string
			Tools           []struct{ Name string }
			Content         []struct{ Text string }
			IsError         bool
		}
		Error *struct{ Code int }
	}
	serve := func(requests ...string) []answer {
		t.Helper()
		var out strings.Builder
		if err := ServeMemory(MemoryWriter{Kind: agent.Codex, Session: "own-x", Project: "own"}, strings.NewReader(strings.Join(requests, "\n")), &out); err != nil {
			t.Fatal(err)
		}
		var all []answer
		for line := range strings.Lines(out.String()) {
			var a answer
			if err := json.Unmarshal([]byte(line), &a); err != nil {
				t.Fatalf("%q: %v", line, err)
			}
			all = append(all, a)
		}
		return all
	}

	got := serve(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`, `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`)
	if len(got) != 4 || got[0].Result.ProtocolVersion != "2025-06-18" || len(got[1].Result.Tools) != 1 || got[1].Result.Tools[0].Name != "save" ||
		got[2].ID != 2 || got[2].Error != nil || got[3].Error == nil || got[3].Error.Code != -32601 {
		t.Fatalf("handshake: %+v", got)
	}

	note := func(topic, more string) string {
		return fmt.Sprintf(`{"topic":%q,"description":"d","body":"b"%s}`, topic, more)
	}
	for _, tt := range []struct{ name, args, want, file string }{
		{"own", note("a.md", ""), "Saved to own's memory", "own/a.md"},
		{"another project", note("a", `,"project":"other","type":"reference"`), "Saved to other's memory", "other/a.md"},
		{"the shared memory", note("a", `,"project":"_global"`), "Saved to _global's memory", "_global/a.md"},
		{"vitay", note("a", `,"project":"vitay"`), "codex never saves to vitay's memory", ""},
		{"the manager", note("a", `,"project":"manager"`), "not to manager", ""},
		{"a project dev doesn't know", note("a", `,"project":"nope"`), "not to nope", ""},
		{"a path for a project", note("a", `,"project":"../own"`), "not to ../own", ""},
		{"the rules file", note("AGENTS.md", `,"project":"_global"`), "is reserved", ""},
		{"a password", `{"topic":"p","description":"d","body":"sk-0123456789` + `abcdefghij0123"}`, "API secret key", ""},
		{"a password as the topic", note("sk-0123456789"+"abcdefghij0123", ""), "API secret key", ""},
		{"a misspelt argument", note("b", `,"scope":"other"`), "unknown field", ""},
		{"an empty project", note("c", `,"project":""`), "project needs a name", ""},
		{"a null project", note("c", `,"project":null`), "project needs a name", ""},
		{"two suffixes", note("a.md.md", ""), "more than one .md", ""},
		{"no body", `{"topic":"c","description":"d"}`, "needs a description and a body", ""},
	} {
		// A refusal doesn't end the server
		got := serve(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save","arguments":`+tt.args+`}}`, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
		if len(got) != 2 || len(got[0].Result.Content) != 1 || !strings.Contains(got[0].Result.Content[0].Text, tt.want) || got[0].Result.IsError != (tt.file == "") {
			t.Errorf("%s: %+v, want %q", tt.name, got, tt.want)
		}
		if tt.file != "" {
			if data, err := os.ReadFile(filepath.Join(cfg, "dev", "memory", tt.file)); err != nil || !strings.Contains(string(data), "codex") {
				t.Errorf("%s: %s, %v", tt.name, data, err)
			}
		}
	}

	index := filepath.Join(cfg, "dev", "memory", "own", "MEMORY.md")
	if err := os.WriteFile(index, []byte(strings.Repeat("- x\n", 200)), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := serve(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save","arguments":` + note("a", "") + `}}`); !strings.Contains(got[0].Result.Content[0].Text, "auto-load limit") {
		t.Errorf("a long index: %+v", got)
	}

	files, err := filepath.Glob(filepath.Join(cfg, "dev", "memory", "*", "*.md"))
	if err != nil || len(files) != 6 {
		t.Errorf("files %q, %v; want three notes and their indexes", files, err)
	}
	record, err := os.ReadFile(filepath.Join(state, "dev", MemorySaves))
	if err != nil || strings.Count(string(record), "\n") != 4 || strings.Count(string(record), `"note":"a"}`) != 4 || strings.Count(string(record), `"agent":"codex","session":"own-x"`) != 4 ||
		!strings.Contains(string(record), `"project":"`+memory.GlobalScope+`","note":"a"`) {
		t.Errorf("records %s, %v; want a line for each of the four saves", record, err)
	}
}

// A Vitay Codex calling the save tool itself gets a tool error, and nothing is written or recorded.
func TestServeMemoryRefusesVitay(t *testing.T) {
	cfg, state := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", state)
	var out strings.Builder
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"save","arguments":{"project":"_global","topic":"fact","description":"d","body":"b"}}}`
	if err := ServeMemory(MemoryWriter{Kind: agent.Codex, Session: "vitay-x", Project: "vitay"}, strings.NewReader(call), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, "codex in vitay saves no memory") {
		t.Errorf("save = %s, want it refused", got)
	}
	for _, path := range []string{filepath.Join(cfg, "dev", "memory", "_global", "fact.md"), filepath.Join(state, "dev", MemorySaves)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v, want none", path, err)
		}
	}
}

type mcpTestAnswer struct {
	ID     int
	Result struct {
		ProtocolVersion string
		Tools           []struct {
			Name        string
			InputSchema map[string]any `json:"inputSchema"`
		}
		Content []struct{ Text string }
		IsError bool
	}
	Error *struct{ Code int }
}

func runMCPTest(t *testing.T, w MemoryWriter, requests ...string) []mcpTestAnswer {
	t.Helper()
	var out strings.Builder
	if err := ServeMemory(w, strings.NewReader(strings.Join(requests, "\n")), &out); err != nil {
		t.Fatalf("ServeMemory: %v", err)
	}
	var all []mcpTestAnswer
	for line := range strings.Lines(out.String()) {
		var a mcpTestAnswer
		if err := json.Unmarshal([]byte(line), &a); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		all = append(all, a)
	}
	return all
}

func stubLiveWorker(t *testing.T, fn func(project, session string) error) {
	t.Helper()
	orig := verifyLiveCodexWorker
	verifyLiveCodexWorker = fn
	t.Cleanup(func() { verifyLiveCodexWorker = orig })
}

func setupSyntheticReadEnv(t *testing.T) (cfg, state, memRoot string) {
	t.Helper()
	stubLiveWorker(t, func(project, session string) error {
		if project == "own" && session == "own-w1" {
			return nil
		}
		return fmt.Errorf("not a live worker: %s/%s", project, session)
	})
	cfg, state = t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("DEV_CODEX_MANAGER", "")
	t.Setenv("DEV_CODEX_MEMORY_WORKER", "1")

	var toml strings.Builder
	for _, p := range []struct {
		name  string
		share bool
	}{
		{"own", true},
		{"other", true},
		{"private", false},
		{"vitay", true},
	} {
		fmt.Fprintf(&toml, "[[project]]\nname = %q\npath = %q\nshare_memory = %t\n", p.name, t.TempDir(), p.share)
	}
	if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "dev", "projects.toml"), []byte(toml.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	memRoot = filepath.Join(cfg, "dev", "memory")
	for _, n := range []struct{ scope, id, desc, typ, body string }{
		{"own", "alpha", "own alpha summary", "project", "shared-needle in own alpha body"},
		{"own", "beta", "own beta summary", "reference", "beta details"},
		{"other", "secret", "other secret", "project", "shared-needle OTHER_LEAK"},
		{memory.GlobalScope, "global_note", "global summary", "reference", "shared-needle GLOBAL_LEAK"},
		{memory.ManagerScope, "mgr_note", "manager summary", "project", "shared-needle MANAGER_LEAK"},
		{"vitay", "client_note", "vitay summary", "project", "shared-needle VITAY_LEAK"},
		{"private", "priv_note", "private summary", "project", "shared-needle PRIVATE_LEAK"},
	} {
		if _, _, err := memory.SetTopic(memRoot, n.scope, memory.Topic{
			ID:          n.id,
			Description: n.desc,
			Type:        n.typ,
			Source:      "test",
			Body:        n.body,
		}, time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	return cfg, state, memRoot
}

func TestServeMemoryReadAllowedOwnProject(t *testing.T) {
	_, state, _ := setupSyntheticReadEnv(t)
	w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}

	got := runMCPTest(t, w,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"list","arguments":null}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"show","arguments":{"topic":"alpha"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"show","arguments":{"topic":"beta.md"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"search","arguments":{"query":"shared-needle"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"search","arguments":{"query":"no-such-match"}}}`,
	)
	if len(got) != 8 {
		t.Fatalf("got %d responses, want 8", len(got))
	}
	// tools/list advertises save, list, show, search
	var names []string
	for _, tool := range got[0].Result.Tools {
		names = append(names, tool.Name)
		if tool.Name != "save" {
			props, _ := tool.InputSchema["properties"].(map[string]any)
			for _, forbidden := range []string{"project", "scope", "root", "dir", "path", "all"} {
				if _, ok := props[forbidden]; ok {
					t.Errorf("tool %s schema exposes caller-selected %q", tool.Name, forbidden)
				}
			}
			if ap, ok := tool.InputSchema["additionalProperties"].(bool); !ok || ap {
				t.Errorf("tool %s additionalProperties = %v, want false", tool.Name, tool.InputSchema["additionalProperties"])
			}
		}
	}
	if strings.Join(names, ",") != "save,list,show,search" {
		t.Fatalf("tools/list = %v, want [save list show search]", names)
	}
	// list variants
	for _, idx := range []int{1, 2, 3} {
		text := got[idx].Result.Content[0].Text
		if got[idx].Result.IsError || !strings.Contains(text, "alpha") || !strings.Contains(text, "beta") {
			t.Errorf("list[%d] = err:%v %q", idx, got[idx].Result.IsError, text)
		}
		for _, leak := range []string{"OTHER_LEAK", "GLOBAL_LEAK", "MANAGER_LEAK", "VITAY_LEAK", "PRIVATE_LEAK", "mgr_note", "client_note"} {
			if strings.Contains(text, leak) {
				t.Errorf("list[%d] leaked %q: %q", idx, leak, text)
			}
		}
	}
	// show
	if got[4].Result.IsError || !strings.Contains(got[4].Result.Content[0].Text, "shared-needle in own alpha body") {
		t.Errorf("show alpha = %+v", got[4])
	}
	if got[5].Result.IsError || !strings.Contains(got[5].Result.Content[0].Text, "beta details") {
		t.Errorf("show beta.md = %+v", got[5])
	}
	// search matches ONLY own
	searchText := got[6].Result.Content[0].Text
	if got[6].Result.IsError || !strings.Contains(searchText, "own/alpha") {
		t.Errorf("search = %+v", got[6])
	}
	for _, leak := range []string{"OTHER_LEAK", "GLOBAL_LEAK", "MANAGER_LEAK", "VITAY_LEAK", "PRIVATE_LEAK", "other/", "_global/", "manager/", "vitay/", "private/"} {
		if strings.Contains(searchText, leak) {
			t.Errorf("search leaked %q: %q", leak, searchText)
		}
	}
	if got[7].Result.IsError || got[7].Result.Content[0].Text != "No matches." {
		t.Errorf("empty search = %+v", got[7])
	}
	// Read calls must not create memory-saves.jsonl
	if _, err := os.Stat(filepath.Join(state, "dev", MemorySaves)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("read tools touched %s: %v", MemorySaves, err)
	}
}

func TestServeMemoryReadRefusesCallerSelectedRootsAndBadArgs(t *testing.T) {
	setupSyntheticReadEnv(t)
	w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
	cases := []struct {
		name, tool, args string
	}{
		{"list with project", "list", `{"project":"other"}`},
		{"list with scope", "list", `{"scope":"manager"}`},
		{"list with root", "list", `{"root":"/tmp"}`},
		{"list with all", "list", `{"all":true}`},
		{"list with array", "list", `[]`},
		{"list with number", "list", `123`},
		{"show with project", "show", `{"topic":"alpha","project":"other"}`},
		{"show with scope", "show", `{"topic":"alpha","scope":"_global"}`},
		{"show with root", "show", `{"topic":"alpha","root":"/tmp"}`},
		{"show traversal", "show", `{"topic":"../other/secret"}`},
		{"show reserved MEMORY.md", "show", `{"topic":"MEMORY.md"}`},
		{"show reserved AGENTS.md", "show", `{"topic":"AGENTS.md"}`},
		{"show empty topic", "show", `{"topic":""}`},
		{"show missing topic", "show", `{"topic":"nonexistent"}`},
		{"show with array", "show", `[]`},
		{"search with project", "search", `{"query":"shared-needle","project":"other"}`},
		{"search with scope", "search", `{"query":"shared-needle","scope":"manager"}`},
		{"search with all", "search", `{"query":"shared-needle","all":true}`},
		{"search empty query", "search", `{"query":""}`},
		{"search whitespace query", "search", `{"query":"   "}`},
		{"search with string", "search", `"alpha"`},
	}
	for _, tc := range cases {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tc.tool, tc.args)
		got := runMCPTest(t, w, req)
		if len(got) != 1 || !got[0].Result.IsError {
			t.Errorf("%s: got %+v, want isError:true", tc.name, got)
		}
		if len(got) == 1 && len(got[0].Result.Content) > 0 {
			for _, leak := range []string{"OTHER_LEAK", "GLOBAL_LEAK", "MANAGER_LEAK", "VITAY_LEAK", "PRIVATE_LEAK"} {
				if strings.Contains(got[0].Result.Content[0].Text, leak) {
					t.Errorf("%s: leaked %q", tc.name, leak)
				}
			}
		}
	}
}

func TestServeMemoryReadRefusesNonWorkersAndDisallowedScopes(t *testing.T) {
	setupSyntheticReadEnv(t)
	cases := []struct {
		name      string
		workerEnv string
		mgrEnv    string
		w         MemoryWriter
	}{
		{"no worker env", "", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}},
		{"wrong worker env", "0", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}},
		{"manager env set", "1", "1", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}},
		{"empty kind", "1", "", MemoryWriter{Kind: "", Project: "own", Session: "own-w1"}},
		{"claude kind", "1", "", MemoryWriter{Kind: agent.Claude, Project: "own", Session: "own-w1"}},
		{"agy kind", "1", "", MemoryWriter{Kind: agent.Agy, Project: "own", Session: "own-w1"}},
		{"opencode kind", "1", "", MemoryWriter{Kind: agent.OpenCode, Project: "own", Session: "own-w1"}},
		{"codex boss", "1", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "boss-own"}},
		{"manager project and session", "1", "", MemoryWriter{Kind: agent.Codex, Project: Manager, Session: Manager}},
		{"manager session", "1", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: Manager}},
		{"vitay worker", "1", "", MemoryWriter{Kind: agent.Codex, Project: "vitay", Session: "vitay-w1"}},
		{"vitay plain", "1", "", MemoryWriter{Kind: agent.Codex, Project: "vitay", Session: "vitay"}},
		{"vitay boss", "1", "", MemoryWriter{Kind: agent.Codex, Project: "vitay", Session: "boss-vitay"}},
		{"global scope", "1", "", MemoryWriter{Kind: agent.Codex, Project: memory.GlobalScope, Session: memory.GlobalScope + "-w1"}},
		{"unshared project", "1", "", MemoryWriter{Kind: agent.Codex, Project: "private", Session: "private-w1"}},
		{"unknown project", "1", "", MemoryWriter{Kind: agent.Codex, Project: "unknown", Session: "unknown-w1"}},
		{"mismatched session", "1", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "other-w1"}},
		{"prefix collision session", "1", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own2"}},
		{"empty project", "1", "", MemoryWriter{Kind: agent.Codex, Project: "", Session: "own-w1"}},
		{"empty session", "1", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: ""}},
		{"traversal project", "1", "", MemoryWriter{Kind: agent.Codex, Project: "../other", Session: "../other-w1"}},
		{"session with path sep", "1", "", MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-a/b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEV_CODEX_MEMORY_WORKER", tc.workerEnv)
			t.Setenv("DEV_CODEX_MANAGER", tc.mgrEnv)
			got := runMCPTest(t, tc.w,
				`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
				`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
				`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"show","arguments":{"topic":"alpha"}}}`,
				`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search","arguments":{"query":"shared-needle"}}}`,
			)
			if len(got) != 4 {
				t.Fatalf("got %d answers, want 4", len(got))
			}
			if len(got[0].Result.Tools) != 1 || got[0].Result.Tools[0].Name != "save" {
				t.Errorf("tools/list = %+v, want only save", got[0].Result.Tools)
			}
			for _, idx := range []int{1, 2, 3} {
				if !got[idx].Result.IsError {
					t.Errorf("call[%d] succeeded unexpectedly: %+v", idx, got[idx])
				}
				if len(got[idx].Result.Content) > 0 {
					for _, leak := range []string{"shared-needle", "OTHER_LEAK", "GLOBAL_LEAK", "MANAGER_LEAK", "VITAY_LEAK", "PRIVATE_LEAK"} {
						if strings.Contains(got[idx].Result.Content[0].Text, leak) {
							t.Errorf("call[%d] leaked %q", idx, leak)
						}
					}
				}
			}
		})
	}
}

func TestServeMemoryReadSymlinkContainment(t *testing.T) {
	t.Run("symlinked scope dir refused", func(t *testing.T) {
		_, _, memRoot := setupSyntheticReadEnv(t)
		ownDir := filepath.Join(memRoot, "own")
		if err := os.RemoveAll(ownDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(memRoot, memory.ManagerScope), ownDir); err != nil {
			t.Fatal(err)
		}
		w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
		got := runMCPTest(t, w,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"show","arguments":{"topic":"mgr_note"}}}`,
			`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search","arguments":{"query":"MANAGER_LEAK"}}}`,
		)
		if len(got[0].Result.Tools) != 1 {
			t.Errorf("symlinked scope advertised read tools: %+v", got[0].Result.Tools)
		}
		for _, idx := range []int{1, 2, 3} {
			if !got[idx].Result.IsError || strings.Contains(got[idx].Result.Content[0].Text, "MANAGER_LEAK") {
				t.Errorf("call[%d] = %+v, want error without leak", idx, got[idx])
			}
		}
	})

	t.Run("symlinked memory root refused", func(t *testing.T) {
		cfg, _, memRoot := setupSyntheticReadEnv(t)
		realRoot := filepath.Join(cfg, "real-memory")
		if err := os.Rename(memRoot, realRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realRoot, memRoot); err != nil {
			t.Fatal(err)
		}
		w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
		got := runMCPTest(t, w,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"show","arguments":{"topic":"alpha"}}}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"alpha"}}}`,
		)
		for _, idx := range []int{0, 1, 2} {
			if !got[idx].Result.IsError {
				t.Errorf("call[%d] succeeded on symlinked memory root: %+v", idx, got[idx])
			}
		}
	})

	t.Run("topic symlink escapes and reserved targets blocked", func(t *testing.T) {
		_, _, memRoot := setupSyntheticReadEnv(t)
		ownDir := filepath.Join(memRoot, "own")
		outside := filepath.Join(t.TempDir(), "outside.md")
		if err := os.WriteFile(outside, []byte("OUTSIDE_LEAK"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(memRoot, memory.ManagerScope, "mgr_note.md"), filepath.Join(ownDir, "escape_mgr.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(ownDir, "escape_ext.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ownDir, memory.IndexFile), filepath.Join(ownDir, "alias_index.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ownDir, ".hidden.md"), []byte("HIDDEN_LEAK"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ownDir, ".hidden.md"), filepath.Join(ownDir, "alias_hidden.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(ownDir, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ownDir, "nested", "sub.md"), []byte("SUBDIR_LEAK"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(ownDir, "nested", "sub.md"), filepath.Join(ownDir, "alias_sub.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(memRoot, memory.ManagerScope, "missing.md"), filepath.Join(ownDir, "dangling.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(ownDir, "subdir.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
		for _, topic := range []string{"escape_mgr", "escape_ext", "alias_index", "alias_hidden", "alias_sub", "dangling", "subdir"} {
			got := runMCPTest(t, w, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"show","arguments":{"topic":%q}}}`, topic))
			if !got[0].Result.IsError {
				t.Errorf("show %s succeeded: %+v", topic, got[0])
			}
			for _, leak := range []string{"MANAGER_LEAK", "OUTSIDE_LEAK", "HIDDEN_LEAK", "SUBDIR_LEAK"} {
				if strings.Contains(got[0].Result.Content[0].Text, leak) {
					t.Errorf("show %s leaked %q", topic, leak)
				}
			}
		}
		got := runMCPTest(t, w,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"query":"LEAK"}}}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"alias_index"}}}`,
		)
		if got[0].Result.IsError {
			t.Errorf("list failed: %+v", got[0])
		}
		for _, bad := range []string{"escape_", "alias_index", "alias_hidden", "alias_sub", "dangling", "subdir"} {
			if strings.Contains(got[0].Result.Content[0].Text, bad) {
				t.Errorf("list exposed %q: %q", bad, got[0].Result.Content[0].Text)
			}
		}
		if got[1].Result.IsError || got[1].Result.Content[0].Text != "No matches." {
			t.Errorf("search leaked through symlinks: %+v", got[1])
		}
		if got[2].Result.IsError || got[2].Result.Content[0].Text != "No matches." {
			t.Errorf("search matched alias_index: %+v", got[2])
		}
	})
}

func TestServeMemoryReadFailClosedConfigAndEmptyScope(t *testing.T) {
	t.Run("missing projects.toml fails closed", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("DEV_CODEX_MEMORY_WORKER", "1")
		t.Setenv("DEV_CODEX_MANAGER", "")
		w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
		got := runMCPTest(t, w,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
		)
		if len(got[0].Result.Tools) != 1 || !got[1].Result.IsError {
			t.Errorf("missing projects.toml did not fail closed: %+v", got)
		}
	})

	t.Run("malformed projects.toml fails closed", func(t *testing.T) {
		cfg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfg)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("DEV_CODEX_MEMORY_WORKER", "1")
		t.Setenv("DEV_CODEX_MANAGER", "")
		if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg, "dev", "projects.toml"), []byte("not = [valid toml"), 0o644); err != nil {
			t.Fatal(err)
		}
		w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
		got := runMCPTest(t, w, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list","arguments":{}}}`)
		if !got[0].Result.IsError {
			t.Errorf("malformed projects.toml did not fail closed: %+v", got)
		}
	})

	t.Run("empty allowed scope lists empty", func(t *testing.T) {
		stubLiveWorker(t, func(project, session string) error {
			if project == "fresh" && session == "fresh-w1" {
				return nil
			}
			return errors.New("not live")
		})
		cfg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfg)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("DEV_CODEX_MEMORY_WORKER", "1")
		t.Setenv("DEV_CODEX_MANAGER", "")
		if err := os.MkdirAll(filepath.Join(cfg, "dev"), 0o755); err != nil {
			t.Fatal(err)
		}
		toml := fmt.Sprintf("[[project]]\nname = \"fresh\"\npath = %q\nshare_memory = true\n", t.TempDir())
		if err := os.WriteFile(filepath.Join(cfg, "dev", "projects.toml"), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		w := MemoryWriter{Kind: agent.Codex, Project: "fresh", Session: "fresh-w1"}
		got := runMCPTest(t, w, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list","arguments":{}}}`)
		if got[0].Result.IsError || !strings.Contains(got[0].Result.Content[0].Text, "(empty)") {
			t.Errorf("empty scope list = %+v, want (empty)", got[0])
		}
	})

	t.Run("decodeStrictObject rejects trailing JSON", func(t *testing.T) {
		var dst struct{}
		if err := decodeStrictObject(json.RawMessage(`{} {}`), &dst); err == nil {
			t.Error("decodeStrictObject accepted trailing JSON")
		}
	})
}

// Reproduces #1173 Finding 1: an unverified caller (e.g. Codex manager clearing markers and setting
// DEV_CODEX_MEMORY_WORKER=1 + own/own-w1 argv) must NOT get read tools without live host worker proof.
func TestServeMemoryReadRequiresLiveWorkerProof(t *testing.T) {
	orig := verifyLiveCodexWorker
	setupSyntheticReadEnv(t)
	// Restore the real host verifier (no stub): unverified caller has no live worker proof.
	verifyLiveCodexWorker = orig
	w := MemoryWriter{Kind: agent.Codex, Project: "own", Session: "own-w1"}
	got := runMCPTest(t, w,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"show","arguments":{"topic":"alpha"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search","arguments":{"query":"shared-needle"}}}`,
	)
	if len(got) != 4 {
		t.Fatalf("got %d answers, want 4", len(got))
	}
	if len(got[0].Result.Tools) != 1 || got[0].Result.Tools[0].Name != "save" {
		t.Errorf("unverified caller got read tools in tools/list: %+v", got[0].Result.Tools)
	}
	for _, idx := range []int{1, 2, 3} {
		if !got[idx].Result.IsError {
			t.Errorf("unverified caller call[%d] succeeded: %+v", idx, got[idx])
		}
	}
}

func TestVerifyLiveCodexWorkerHost(t *testing.T) {
	const (
		workerPS = "" +
			"1 0 /sbin/launchd\n" +
			"100 1 /bin/zsh\n" +
			"200 100 /usr/local/bin/codex\n" +
			"300 200 /usr/local/bin/dev\n" +
			"900 1 /bin/zsh\n" +
			"901 900 /usr/local/bin/codex\n" +
			"902 901 /bin/zsh\n" +
			"903 902 /usr/local/bin/dev\n" +
			"250 200 /usr/local/bin/codex\n" +
			"251 250 /usr/local/bin/dev\n"
	)
	psOK := func() ([]byte, error) { return []byte(workerPS), nil }
	psErr := func() ([]byte, error) { return nil, errors.New("ps failed") }

	cases := []struct {
		name    string
		row     string
		tmuxErr error
		psFn    func() ([]byte, error)
		pid     string
		project string
		session string
		wantOK  bool
	}{
		{"live worker under shell pane", "100\tcodex\town\tboss-own\t\t\n", nil, psOK, "300", "own", "own-w1", true},
		{"live worker direct codex pane", "200\tcodex-1.0\town\tboss-own\t\t\n", nil, psOK, "300", "own", "own-w1", true},
		{"manager impersonating live worker", "100\tcodex\town\tboss-own\t\t\n", nil, psOK, "903", "own", "own-w1", false},
		{"plain user session no started_by", "100\tcodex\town\t\t\t\n", nil, psOK, "300", "own", "own-w1", false},
		{"boss pane with herd mark", "100\tcodex\town\tmanager\t1\t\n", nil, psOK, "300", "own", "own-w1", false},
		{"coordinator pane", "100\tcodex\town\tboss-own\t\tcoordinator\n", nil, psOK, "300", "own", "own-w1", false},
		{"mismatched @project", "100\tcodex\tother\tboss-other\t\t\n", nil, psOK, "300", "own", "own-w1", false},
		{"non-codex command", "100\tzsh\town\tboss-own\t\t\n", nil, psOK, "300", "own", "own-w1", false},
		{"nested codex rejected", "100\tcodex\town\tboss-own\t\t\n", nil, psOK, "251", "own", "own-w1", false},
		{"tmux failure fails closed", "", errors.New("no server"), psOK, "300", "own", "own-w1", false},
		{"ps failure fails closed", "100\tcodex\town\tboss-own\t\t\n", nil, psErr, "300", "own", "own-w1", false},
		{"unknown pid fails closed", "100\tcodex\town\tboss-own\t\t\n", nil, psOK, "99999", "own", "own-w1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotArgs []string
			runTmux := func(args ...string) (string, error) {
				gotArgs = append([]string(nil), args...)
				if tc.tmuxErr != nil {
					return "", tc.tmuxErr
				}
				return tc.row, nil
			}
			err := verifyLiveCodexWorkerHost(runTmux, tc.psFn, tc.pid, tc.project, tc.session)
			if (err == nil) != tc.wantOK {
				t.Errorf("verifyLiveCodexWorkerHost = %v, wantOK=%v", err, tc.wantOK)
			}
			if len(gotArgs) < 4 || gotArgs[0] != "list-panes" || gotArgs[1] != "-s" || gotArgs[2] != "-t" || gotArgs[3] != "="+tc.session+":" {
				t.Errorf("tmux args = %q, want list-panes -s -t =%s: ...", gotArgs, tc.session)
			}
		})
	}

	t.Run("inactive worker window found via list-panes -s", func(t *testing.T) {
		// Window 2 (active Files window) has zsh; window 1 (inactive) has the live Codex worker pane.
		runTmux := func(args ...string) (string, error) {
			if len(args) < 4 || args[0] != "list-panes" || args[1] != "-s" || args[2] != "-t" || args[3] != "=own-w1:" {
				return "", fmt.Errorf("unexpected tmux args: %q", args)
			}
			return "800\tzsh\town\tboss-own\t\t\n100\tcodex\town\tboss-own\t\t\n", nil
		}
		if err := verifyLiveCodexWorkerHost(runTmux, psOK, "300", "own", "own-w1"); err != nil {
			t.Errorf("inactive worker window rejected: %v", err)
		}
	})
}

// Reproduces #1173 recheck Finding 1: caller-controlled PATH must never substitute ps or tmux,
// and resolveTrustedBinary rejects relative or group/world-writable binaries.
func TestTrustedHostProofIgnoresCallerPATH(t *testing.T) {
	fakeBin := t.TempDir()
	fakePS := filepath.Join(fakeBin, "ps")
	fakeTmux := filepath.Join(fakeBin, "tmux")
	if err := os.WriteFile(fakePS, []byte("#!/bin/sh\necho '1 0 FAKE_PS_FROM_PATH'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeTmux, []byte("#!/bin/sh\necho '100\tcodex\town\tboss-own\t\t'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin)
	t.Setenv("TMUX", "/tmp/fake-tmux-sock,1,0")
	if out, err := psProcesses(); err == nil && strings.Contains(string(out), "FAKE_PS_FROM_PATH") {
		t.Fatalf("psProcesses executed caller-controlled PATH binary: %q", out)
	}
	if out, err := runTrustedTmux("list-panes", "-s", "-t", "=own-w1:"); !errors.Is(err, tmux.ErrNoSocket) || strings.Contains(out, "boss-own") {
		t.Fatalf("runTrustedTmux under test = %q, %v; want ErrNoSocket", out, err)
	}
	writable := filepath.Join(fakeBin, "writable-bin")
	if err := os.WriteFile(writable, []byte("#!/bin/sh\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writable, 0o777); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveTrustedBinary([]string{"relative/ps", writable}); err == nil {
		t.Fatalf("resolveTrustedBinary accepted untrusted binary: %q", got)
	}
	if got, err := resolveTrustedBinary([]string{fakePS}); err != nil || got != fakePS {
		t.Fatalf("resolveTrustedBinary(0755) = %q, %v; want %q", got, err, fakePS)
	}
}
