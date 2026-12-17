package cmd

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"github.com/ppf/dev/internal/herd"
)

// managerCodexTools are Codex's own tools the manager may have: they ask the user, or read what dev_manager offers.
var managerCodexTools = []string{
	"functions.list_mcp_resource_templates", "functions.list_mcp_resources", "functions.read_mcp_resource",
	"message_user.request_user_input",
}

// managerCodex is codex with args in dir, with only env and the launch's PATH.
type managerCodex func(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd

func pathCodex(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "codex", args...)
	cmd.Dir, cmd.Env = dir, append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	return cmd
}

// checkManagerTools starts Codex with the manager's switches in a throwaway home, signed in with a made-up ChatGPT account
// against a local stand-in for the model, and refuses any tool it offers outside the closed list. It returns the closed
// model catalogue those switches need.
func checkManagerTools(codex managerCodex) ([]byte, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp("", "dev-manager-tools-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	home, dir := filepath.Join(root, "codex"), filepath.Join(root, "work")
	if err := errors.Join(os.Mkdir(home, 0o700), os.Mkdir(dir, 0o700)); err != nil {
		return nil, err
	}
	stub, err := startModelStub()
	if err != nil {
		return nil, err
	}
	defer func() { _ = stub.server.Close() }()
	// Any address but the stub's goes to a closed port
	env := []string{"HOME=" + root, "CODEX_HOME=" + home, "TMPDIR=" + root, "TERM=xterm-256color", "LANG=en_US.UTF-8",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "ALL_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list := codex(ctx, dir, env, "debug", "models", "--bundled")
	var stderr bytes.Buffer
	list.Stderr = &stderr
	// A login shell's background job can hold the output open
	list.WaitDelay = time.Second
	raw, err := list.Output()
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, fmt.Errorf("codex debug models failed: %w; check codex --version: %s", cmp.Or(ctx.Err(), err), strings.TrimSpace(stderr.String()))
	}
	models, err := closedManagerModels(raw)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, "models.json")
	config := fmt.Sprintf("cli_auth_credentials_store = \"file\"\nopenai_base_url = \"%s/v1\"\nchatgpt_base_url = \"%s/backend-api/\"\ncheck_for_update_on_startup = false\n[projects.%q]\ntrust_level = \"trusted\"\n",
		stub.url, stub.url, dir)
	if err := errors.Join(os.WriteFile(path, models, 0o600), os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600),
		os.WriteFile(filepath.Join(home, "auth.json"), madeUpSignIn(), 0o600)); err != nil {
		return nil, err
	}
	args, err := herd.CodexManagerArgs(exe, path, "--tools-only")
	if err != nil {
		return nil, err
	}
	// The stub reads plain JSON
	args = append(args, "--disable", "enable_request_compression", "hello")
	if err := stub.runCodex(ctx, codex(ctx, dir, env, args...)); err != nil {
		return nil, err
	}
	return models, stub.check()
}

// closedManagerModels is Codex's own catalogue (codex debug models) cut to the manager's model, without the tools the
// catalogue gives it.
func closedManagerModels(raw []byte) ([]byte, error) {
	// A login shell may print before it
	start := bytes.Index(raw, []byte(`{"models"`))
	if start < 0 {
		return nil, errors.New("codex debug models gave no model catalogue; check codex --version")
	}
	var catalogue struct {
		Models []map[string]json.RawMessage `json:"models"`
	}
	if err := json.NewDecoder(bytes.NewReader(raw[start:])).Decode(&catalogue); err != nil {
		return nil, fmt.Errorf("codex debug models: %w", err)
	}
	slug := fmt.Sprintf("%q", herd.CodexManagerModel)
	i := slices.IndexFunc(catalogue.Models, func(m map[string]json.RawMessage) bool { return string(m["slug"]) == slug })
	if i < 0 {
		return nil, fmt.Errorf("the installed Codex has no model %s, the only one the manager runs on; run the manager on Claude until a dev release names another", herd.CodexManagerModel)
	}
	model := catalogue.Models[i]
	for key, value := range map[string]string{
		"apply_patch_tool_type": "null", "tool_mode": "null", "multi_agent_version": "null",
		"experimental_supported_tools": "[]", "supports_search_tool": "false",
	} {
		model[key] = json.RawMessage(value)
	}
	catalogue.Models = []map[string]json.RawMessage{model}
	return json.Marshal(catalogue)
}

const madeUpAccount = "dev-tool-check"

func madeUpSignIn() []byte {
	encode := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			panic(err) // maps of strings and ints always marshal
		}
		return base64.RawURLEncoding.EncodeToString(data)
	}
	now := time.Now()
	token := encode(map[string]string{"alg": "none", "typ": "JWT"}) + "." + encode(map[string]any{
		"email": "dev@example.invalid", "iat": now.Unix(), "exp": now.Add(24 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_plan_type": "pro", "chatgpt_account_id": madeUpAccount, "chatgpt_user_id": madeUpAccount, "user_id": madeUpAccount},
	}) + ".c2ln"
	data, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt", "last_refresh": now.UTC().Format(time.RFC3339),
		"tokens": map[string]string{"id_token": token, "access_token": token, "refresh_token": madeUpAccount, "account_id": madeUpAccount},
	})
	if err != nil {
		panic(err)
	}
	return data
}

// modelStub answers Codex in place of OpenAI and keeps the names of the tools each request offers.
type modelStub struct {
	url    string
	server *http.Server
	asked  chan struct{}

	mu      sync.Mutex
	offered map[string]bool
	err     error
}

func startModelStub() (*modelStub, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &modelStub{url: "http://" + l.Addr().String(), asked: make(chan struct{}), offered: map[string]bool{}}
	s.server = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.server.Serve(l) }()
	return s, nil
}

const stubReply = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}`

func (s *modelStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/accounts/check"):
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"accounts":[{"id":%q,"structure":"personal","name":null,"workspace_backend_origin":"https://backend.invalid","account_routing_override":"NO_CONSTRAINT"}],"default_account_id":%q}`, madeUpAccount, madeUpAccount)
	case r.Header.Get("Upgrade") != "":
		// Codex falls back to plain HTTP at once
		w.WriteHeader(http.StatusUpgradeRequired)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/responses"):
		s.record(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{
			`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}`,
			`{"type":"response.output_item.added","output_index":0,"item":` + stubReply + `}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + stubReply + `}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + stubReply + `],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	default:
		http.NotFound(w, r)
	}
}

func (s *modelStub) record(body io.Reader) {
	model, names, err := offeredTools(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = errors.Join(s.err, err)
	for _, name := range names {
		s.offered[name] = true
	}
	if err != nil || model == herd.CodexManagerModel && len(names) > 0 {
		select {
		case <-s.asked:
		default:
			close(s.asked)
		}
	}
}

// offeredTools are the model and the tools of one request, as namespace.name. A tool without a name counts under its type,
// and an input item of a kind dev doesn't know as a tool, as it may carry some.
func offeredTools(body io.Reader) (model string, names []string, err error) {
	type tool struct {
		Type, Name string
		Tools      []tool
	}
	var req struct {
		Model string
		Tools []tool
		Input []struct {
			Type  string
			Tools []tool
		}
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return "", nil, fmt.Errorf("cannot read Codex's model request: %w", err)
	}
	tools := req.Tools
	for _, item := range req.Input {
		if !slices.Contains([]string{"additional_tools", "configuration_update", "message"}, item.Type) {
			names = append(names, "input item "+item.Type)
		}
		tools = append(tools, item.Tools...)
	}
	for _, t := range tools {
		name := t.Name
		if name == "" {
			name = t.Type
		}
		if len(t.Tools) == 0 {
			names = append(names, name)
		}
		for _, sub := range t.Tools {
			names = append(names, name+"."+sub.Name)
		}
	}
	return req.Model, names, nil
}

// runCodex runs cmd, Codex's terminal UI, until it has asked the model once.
func (s *modelStub) runCodex(ctx context.Context, cmd *exec.Cmd) error {
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 180})
	if err != nil {
		return err
	}
	ended := make(chan string, 1)
	go func() { ended <- answerTerminal(tty) }()
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		_ = tty.Close()
	}()
	select {
	case <-s.asked:
		// Side requests of the same turn
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ended:
		}
		return nil
	case screen := <-ended:
		return fmt.Errorf("cannot read Codex's tool list: Codex ended before asking its model; check codex --version: %s", screen)
	case <-ctx.Done():
		return errors.New("cannot read Codex's tool list: Codex didn't ask its model in time; check codex --version")
	}
}

var terminalCodes = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// answerTerminal reads tty until it closes, answering the queries Codex waits on, and returns the last text on it.
func answerTerminal(tty io.ReadWriter) string {
	buf, last := make([]byte, 64<<10), []byte(nil)
	for {
		n, err := tty.Read(buf)
		last = append(last, buf[:n]...)
		last = last[max(0, len(last)-1000):]
		for query, answer := range map[string]string{"\x1b[6n": "\x1b[1;1R", "\x1b[c": "\x1b[?62;c"} {
			if bytes.Contains(buf[:n], []byte(query)) {
				_, _ = io.WriteString(tty, answer)
			}
		}
		if err != nil {
			return strings.Join(strings.Fields(terminalCodes.ReplaceAllString(string(last), "")), " ")
		}
	}
}

func (s *modelStub) check() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	allowed, missing := slices.Clone(managerCodexTools), []string(nil)
	for _, t := range managerMCPTools() {
		name := "mcp__" + herd.CodexManagerMCPServer + "." + t.Name
		allowed = append(allowed, name)
		if !s.offered[name] {
			missing = append(missing, name)
		}
	}
	extra := slices.DeleteFunc(slices.Sorted(maps.Keys(s.offered)), func(name string) bool { return slices.Contains(allowed, name) })
	if len(extra) > 0 {
		return fmt.Errorf("the installed Codex gives the manager tools dev doesn't allow: %s; run the manager on Claude until dev knows this Codex version", strings.Join(extra, ", "))
	}
	if len(missing) > 0 {
		return fmt.Errorf("the installed Codex doesn't offer the manager dev's tools: %s; check codex --version", strings.Join(missing, ", "))
	}
	return nil
}
