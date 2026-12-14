package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/memory"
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
