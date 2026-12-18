package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
)

var (
	verifyLiveCodexManagerMCP = defaultVerifyLiveCodexManagerMCP
	confirmManagerThread      = confirmLiveManagerThread
	managerMCPNow             = time.Now
	managerMCPTmux            = tmux.New
)

func newManagerMCPCmd() *cobra.Command {
	var toolsOnly bool
	cmd := &cobra.Command{
		Use:    "mcp",
		Short:  "MCP server on stdin and stdout with typed dev tools for the Codex manager",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !toolsOnly {
				if err := verifyLiveCodexManagerMCP(); err != nil {
					return fmt.Errorf("dev manager mcp: %w", err)
				}
			}
			return serveManagerMCP(cmd.InOrStdin(), cmd.OutOrStdout(), toolsOnly)
		},
	}
	cmd.Flags().BoolVar(&toolsOnly, "tools-only", false, "only list the tools, refuse every call (for the start check)")
	return cmd
}

// confirmLiveManagerThread refuses a call from any thread but the one whose SessionStart completed for this launch: a
// subagent or a second thread runs under the same Codex process, so the process checks can't tell it apart.
func confirmLiveManagerThread(thread string) error {
	confirmed, err := confirmedManagerThread(os.Getenv(agent.CodexManagerEnv))
	if err != nil {
		return err
	}
	if confirmed == "" {
		return errors.New("refused: the manager's start didn't complete, so no Codex thread is confirmed; reload the manager")
	}
	if thread != confirmed {
		return fmt.Errorf("refused: Codex thread %q is not the manager's own", thread)
	}
	return nil
}

func defaultVerifyLiveCodexManagerMCP() error {
	launch := os.Getenv(agent.CodexManagerEnv)
	nonce, binding, ok := strings.Cut(launch, ":")
	if !ok || nonce == "" || binding == "" {
		return errors.New("missing verified Codex manager launch binding")
	}
	if os.Getenv(agent.MarkerEnv) != agent.Codex {
		return errors.New("Codex manager MCP requires DEV_AGENT=codex")
	}
	for _, key := range []string{"TMUX", "TMUX_PANE", "HOME", "CODEX_HOME", "PATH"} {
		if os.Getenv(key) == "" {
			return fmt.Errorf("Codex manager MCP requires %s", key)
		}
	}
	dir, err := config.ManagerDir()
	if err != nil {
		return err
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("cannot verify manager directory: %w", err)
	}
	tmuxEnv := os.Getenv("TMUX")
	socket, _, _ := strings.Cut(tmuxEnv, ",")
	if err := verifyLiveCodexManagerHost(
		func(args ...string) (string, error) { return inbox.RunTrustedTmuxSocket(socket, args...) },
		inbox.PSProcesses,
		strconv.Itoa(os.Getpid()),
		launch, os.Getenv("TMUX_PANE"), tmuxEnv, os.Getenv("CODEX_HOME"), realDir,
	); err != nil {
		return err
	}
	return checkCurrentManagerProfile(false)
}

// verifyLiveCodexManagerHost proves on the host that pid descends directly from the single live
// Codex manager coordinator pane matching launch, pane, tmuxEnv, codexHome, and realManagerDir.
func verifyLiveCodexManagerHost(
	runTmux func(args ...string) (string, error),
	psFn func() ([]byte, error),
	pid, launch, pane, tmuxEnv, codexHome, realManagerDir string,
) error {
	nonce, binding, ok := strings.Cut(launch, ":")
	if !ok || nonce == "" || binding == "" {
		return errors.New("missing Codex manager launch binding")
	}
	out, err := runTmux("list-panes", "-a", "-F",
		"#{pane_id}\t#{pane_pid}\t#{pane_current_command}\t#{session_name}\t#{@dev_boss_agent}\t#{@dev_boss_pane}\t#{@dev_herd}\t#{@dev_codex_home}\t#{pane_current_path}\t#{@dev_manager_context_blocked}")
	if err != nil {
		return fmt.Errorf("cannot list tmux panes for manager check: %w", err)
	}
	var matchedPID string
	codexManagers := 0
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) != 10 || f[3] != herd.Manager {
			continue
		}
		paneID, panePID, command, kind, role, herdMark, pHome, pDir, blocked := f[0], f[1], f[2], f[4], f[5], f[6], f[7], f[8], f[9]
		if role != herd.RoleCoordinator {
			continue
		}
		if kind != agent.Codex || herdMark == "" {
			return errors.New("manager session is not an active Codex coordinator")
		}
		codexManagers++
		if paneID != pane {
			continue
		}
		if blocked != "" {
			return errors.New("Codex manager context is blocked; reload the manager session")
		}
		if panePID == "" || !agent.CodexCommand(command) || pHome != codexHome || binding != panePID+":"+pane+":"+tmuxEnv {
			return errors.New("unverified Codex manager pane identity")
		}
		if realPaneDir, err := filepath.EvalSymlinks(pDir); err != nil || realPaneDir != realManagerDir {
			return errors.New("unverified Codex manager pane directory")
		}
		matchedPID = panePID
	}
	if codexManagers != 1 || matchedPID == "" {
		return fmt.Errorf("expected exactly one active Codex manager pane matching %s (found %d)", pane, codexManagers)
	}
	psOut, err := psFn()
	if err != nil {
		return fmt.Errorf("cannot verify manager process ancestry: %w", err)
	}
	ancestor, err := inbox.OwnCodexAncestor(string(psOut), pid, matchedPID)
	if err != nil {
		return err
	}
	if !ancestor {
		return fmt.Errorf("caller process %s does not descend from active Codex manager pane %s (pid %s)", pid, pane, matchedPID)
	}
	return nil
}

type managerMCPTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	call        func(raw json.RawMessage) (string, error)
}

func serveManagerMCP(in io.Reader, out io.Writer, toolsOnly bool) error {
	tools := managerMCPTools()
	byName := make(map[string]managerMCPTool, len(tools))
	for _, t := range tools {
		byName[t.Name] = t
	}
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := dec.Decode(&req); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("manager MCP server: %w", err)
		}
		if req.ID == nil {
			continue
		}
		res := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if result, err := answerManagerMCP(req.Method, req.Params, tools, byName, toolsOnly); err != nil {
			res["error"] = map[string]any{"code": -32601, "message": err.Error()}
		} else {
			res["result"] = result
		}
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
}

func answerManagerMCP(method string, params json.RawMessage, tools []managerMCPTool, byName map[string]managerMCPTool, toolsOnly bool) (any, error) {
	switch method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		return map[string]any{
			"protocolVersion": p.Version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": herd.CodexManagerMCPServer, "version": "1"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		if !toolsOnly {
			if err := verifyLiveCodexManagerMCP(); err != nil {
				return nil, err
			}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		if toolsOnly {
			return nil, errors.New("this server only lists its tools")
		}
		text, err := callManagerMCPTool(params, byName)
		if err != nil {
			text = err.Error()
		}
		return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": err != nil}, nil
	}
	return nil, fmt.Errorf("unknown method %q", method)
}

func callManagerMCPTool(params json.RawMessage, byName map[string]managerMCPTool) (string, error) {
	if err := verifyLiveCodexManagerMCP(); err != nil {
		return "", err
	}
	var call struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
		Meta struct {
			Thread string `json:"threadId"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return "", err
	}
	if err := confirmManagerThread(call.Meta.Thread); err != nil {
		return "", err
	}
	t, ok := byName[call.Name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", call.Name)
	}
	return t.call(call.Args)
}

func decodeMCPArgs[T any](raw json.RawMessage, strict bool) (T, error) {
	var v T
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return v, errors.New("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(&v); err != nil {
		return v, err
	}
	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return v, errors.New("unexpected trailing data in arguments")
	}
	return v, nil
}

func decodeInt(raw json.RawMessage) (int, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, errors.New("must be an integer")
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || math.Trunc(f) != f || math.IsInf(f, 0) || math.IsNaN(f) || f < math.MinInt32 || f > math.MaxInt32 {
		return 0, errors.New("must be an integer")
	}
	return int(f), nil
}

// runManagerCLI executes a dev CLI subcommand in-process through the exact same Cobra handlers and guards,
// skipping only PersistentPreRunE's duplicate checkCurrentManagerProfile because verifyLiveCodexManagerMCP ran it.
func runManagerCLI(stdin io.Reader, argv ...string) (string, error) {
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	var outBuf, errBuf bytes.Buffer
	root := newRootCmdWith(true)
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	root.SetIn(stdin)
	root.SetArgs(argv)
	err := root.Execute()
	stdout, stderr := strings.TrimRight(outBuf.String(), "\n"), strings.TrimRight(errBuf.String(), "\n")
	if err != nil {
		parts := []string{err.Error()}
		if stderr != "" && !strings.Contains(err.Error(), stderr) {
			parts = append(parts, stderr)
		}
		if stdout != "" {
			parts = append(parts, stdout)
		}
		return "", errors.New(strings.Join(parts, "\n"))
	}
	if stderr != "" {
		if stdout == "" {
			return stderr, nil
		}
		return stdout + "\n" + stderr, nil
	}
	return stdout, nil
}

// mcpField declaratively binds one typed JSON property to a CLI flag, positional arg, subcommand, or stdin.
// Target prefixes: "--flag" (flag), "pos" (positional after --), "sub" (inserted before flags), "stdin" (stdin text).
type mcpField struct {
	name, kind, target, desc  string
	enum                      []string
	req, posInt, noDash       bool
	noStdin, trimNL, nonBlank bool
}

func (f mcpField) schema() map[string]any {
	var p map[string]any
	switch f.kind {
	case "s":
		p = map[string]any{"type": "string"}
		if len(f.enum) > 0 {
			p["enum"] = f.enum
		}
	case "i":
		p = map[string]any{"type": "integer"}
	case "b":
		p = map[string]any{"type": "boolean"}
	case "S":
		p = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	case "I":
		p = map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}
	default:
		panic("unknown mcpField kind: " + f.kind)
	}
	p["description"] = f.desc
	return p
}

func cliTool(name, desc string, base []string, fields []mcpField, extraCheck func(map[string]json.RawMessage) error) managerMCPTool {
	props := make(map[string]any, len(fields))
	var req []string
	allowed := make(map[string]mcpField, len(fields))
	for _, f := range fields {
		props[f.name] = f.schema()
		allowed[f.name] = f
		if f.req {
			req = append(req, f.name)
		}
	}
	sch := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(req) > 0 {
		sch["required"] = req
	}
	return managerMCPTool{
		Name: name, Description: desc, InputSchema: sch,
		call: func(raw json.RawMessage) (string, error) {
			vals, err := decodeMCPArgs[map[string]json.RawMessage](raw, false)
			if err != nil {
				return "", err
			}
			for k := range vals {
				if _, ok := allowed[k]; !ok {
					return "", fmt.Errorf("unknown field %q", k)
				}
			}
			if extraCheck != nil {
				if err := extraCheck(vals); err != nil {
					return "", err
				}
			}
			var subArgs, flagArgs, posArgs []string
			var stdin io.Reader
			for _, f := range fields {
				rv, present := vals[f.name]
				if !present || bytes.Equal(bytes.TrimSpace(rv), []byte("null")) {
					if f.req {
						return "", fmt.Errorf("%s is required", f.name)
					}
					continue
				}
				switch f.kind {
				case "s":
					var s string
					if err := json.Unmarshal(rv, &s); err != nil {
						return "", fmt.Errorf("%s: must be a string", f.name)
					}
					if f.trimNL {
						s = strings.TrimRight(s, "\n")
					}
					if f.req && s == "" || f.nonBlank && strings.TrimSpace(s) == "" {
						return "", fmt.Errorf("%s cannot be empty", f.name)
					}
					if len(f.enum) > 0 && s != "" && !slices.Contains(f.enum, s) {
						return "", fmt.Errorf("%s: invalid value %q", f.name, s)
					}
					if f.noDash && strings.HasPrefix(s, "-") {
						return "", fmt.Errorf("%s cannot start with '-'", f.name)
					}
					if f.noStdin && s == "-" {
						return "", fmt.Errorf("%s cannot be '-' (pass text inline)", f.name)
					}
					switch f.target {
					case "sub":
						subArgs = append(subArgs, s)
					case "pos":
						if s != "" || f.req {
							posArgs = append(posArgs, s)
						}
					case "stdin":
						stdin = strings.NewReader(s)
					default:
						if s != "" || f.req {
							flagArgs = append(flagArgs, f.target+"="+s)
						}
					}
				case "i":
					n, err := decodeInt(rv)
					if err != nil {
						return "", fmt.Errorf("%s: %w", f.name, err)
					}
					if f.posInt && n <= 0 {
						return "", fmt.Errorf("%s must be positive", f.name)
					}
					if f.target == "pos" {
						posArgs = append(posArgs, strconv.Itoa(n))
					} else {
						flagArgs = append(flagArgs, f.target+"="+strconv.Itoa(n))
					}
				case "b":
					var b bool
					if err := json.Unmarshal(rv, &b); err != nil {
						return "", fmt.Errorf("%s: must be a boolean", f.name)
					}
					if b {
						flagArgs = append(flagArgs, f.target)
					}
				case "S":
					var xs []string
					if err := json.Unmarshal(rv, &xs); err != nil {
						return "", fmt.Errorf("%s: must be an array of strings", f.name)
					}
					for _, x := range xs {
						flagArgs = append(flagArgs, f.target+"="+x)
					}
				case "I":
					var rawNums []json.RawMessage
					if err := json.Unmarshal(rv, &rawNums); err != nil {
						return "", fmt.Errorf("%s: must be an array of integers", f.name)
					}
					if f.req && len(rawNums) == 0 {
						return "", fmt.Errorf("%s cannot be empty", f.name)
					}
					for _, rn := range rawNums {
						n, err := decodeInt(rn)
						if err != nil || (f.posInt && n <= 0) {
							return "", fmt.Errorf("%s: invalid positive integer", f.name)
						}
						posArgs = append(posArgs, strconv.Itoa(n))
					}
				default:
					return "", fmt.Errorf("unknown field kind %q", f.kind)
				}
			}
			argv := slices.Concat(base, subArgs, flagArgs)
			if len(posArgs) > 0 {
				argv = append(append(argv, "--"), posArgs...)
			}
			return runManagerCLI(stdin, argv...)
		},
	}
}

func mutuallyExclusiveGlobalScope(vals map[string]json.RawMessage) error {
	var g bool
	var s string
	if rv, ok := vals["global"]; ok && !bytes.Equal(bytes.TrimSpace(rv), []byte("null")) {
		if err := json.Unmarshal(rv, &g); err != nil {
			return errors.New("global: must be a boolean")
		}
	}
	if rv, ok := vals["scope"]; ok && !bytes.Equal(bytes.TrimSpace(rv), []byte("null")) {
		if err := json.Unmarshal(rv, &s); err != nil {
			return errors.New("scope: must be a string")
		}
	}
	if g && s != "" {
		return errors.New("pass either global or scope, not both")
	}
	return nil
}

var allowedSkills = []string{"dev-agents", "dev-agents-manager", "list-cleaner", "panes-and-memory", "desktop-boss", "second-reader", "draft-reply", "worker-rules", "worker-rules-claude"}

func managerMCPTools() []managerMCPTool {
	fJSON := mcpField{name: "json", kind: "b", target: "--json", desc: "JSON output"}
	return []managerMCPTool{
		cliTool("todo_list", "List to-do items for manager, a named boss, or all bosses.", []string{"todo"}, []mcpField{
			{name: "all", kind: "b", target: "--all", desc: "Every boss"},
			{name: "boss", kind: "s", target: "--boss", desc: "Target boss"},
			fJSON,
			{name: "disk", kind: "b", target: "--disk", desc: "Read saved disk files"},
			{name: "waiting", kind: "b", target: "--waiting", desc: "With all: only the open items that wait on the user"},
		}, nil),
		cliTool("todo_show", "Print one to-do item (context, details, hand-on brief) on any boss's list.", []string{"todo", "show", "--print"}, []mcpField{
			{name: "boss", kind: "s", target: "pos", req: true, noDash: true, desc: "Boss session"},
			{name: "id", kind: "i", target: "pos", req: true, posInt: true, desc: "Item number"},
			{name: "question", kind: "s", target: "--question", desc: "Expected text"},
		}, nil),
		cliTool("todo_add", "Add or replace an item on the manager's own to-do list.", []string{"todo", "add"}, []mcpField{
			{name: "text", kind: "s", target: "pos", desc: "Item text"},
			{name: "on", kind: "s", target: "--on", desc: "Assignee (boss, me, or session)"},
			{name: "waiting_for", kind: "s", target: "--waiting-for", desc: "Person waited on"},
			{name: "link", kind: "s", target: "--link", desc: "URL"},
			{name: "until", kind: "s", target: "--until", desc: "Deadline/expiry"},
			{name: "priority", kind: "s", target: "--priority", desc: "high, normal, or low"},
			{name: "start", kind: "s", target: "--start", desc: "Defer until date/time or '-' to clear"},
			{name: "due", kind: "s", target: "--due", desc: "Deadline or '-' to clear"},
			{name: "done_on", kind: "s", target: "--done-on", desc: "PR auto-tick state"},
			{name: "ends", kind: "s", target: "--ends", desc: "Auto-tick rule"},
			{name: "context", kind: "S", target: "--context", desc: "Context lines"},
			{name: "details", kind: "s", target: "--details", noStdin: true, desc: "Inline details"},
			{name: "no_details", kind: "b", target: "--no-details", desc: "Mark no details needed"},
			{name: "replaces", kind: "i", target: "--replaces", desc: "Replace open item id"},
			{name: "quiet", kind: "b", target: "--quiet", desc: "Test item"},
			{name: "part_of", kind: "i", target: "--part-of", desc: "Paired item id"},
			{name: "from", kind: "i", target: "--from", desc: "Batch item id"},
		}, nil),
		cliTool("todo_ask", "Put a question, hand-on card (brief inline), or --decided record on the manager's list.", []string{"todo", "ask"}, []mcpField{
			{name: "question", kind: "s", target: "pos", desc: "Question ending in '?'"},
			{name: "options", kind: "S", target: "--option", desc: "Options '<label> | <detail>'"},
			{name: "context", kind: "S", target: "--context", desc: "Context lines"},
			{name: "details", kind: "s", target: "--details", noStdin: true, desc: "Inline details"},
			{name: "link", kind: "s", target: "--link", desc: "URL"},
			{name: "for_item", kind: "i", target: "--for", desc: "Linked item id (0 to unlink)"},
			{name: "replaces", kind: "i", target: "--replaces", desc: "Replace open ask id"},
			{name: "type", kind: "s", target: "--type", desc: "Decision type"},
			{name: "obvious", kind: "s", target: "--obvious", desc: "Why obvious or '-' to clear"},
			{name: "decided", kind: "s", target: "--decided", desc: "Settle own ask with why"},
			{name: "knew", kind: "s", target: "--knew", desc: "Facts known"},
			{name: "basis", kind: "s", target: "--basis", desc: "Plan/rule basis"},
			{name: "unless", kind: "s", target: "--unless", desc: "What would change it"},
			{name: "basis_ref", kind: "s", target: "--basis-ref", desc: "project:seq reference"},
			{name: "hand_on", kind: "s", target: "--hand-on", desc: "Target boss for hand-on card"},
			{name: "brief", kind: "s", target: "--brief", noStdin: true, desc: "Full hand-on brief inline"},
			{name: "priority", kind: "s", target: "--priority", desc: "Priority"},
			{name: "start", kind: "s", target: "--start", desc: "Defer until"},
			{name: "due", kind: "s", target: "--due", desc: "Deadline"},
			{name: "quiet", kind: "b", target: "--quiet", desc: "Test item"},
		}, nil),
		cliTool("todo_done", "Tick item(s) on the manager's own to-do list.", []string{"todo", "done"}, []mcpField{
			{name: "ids", kind: "I", target: "pos", req: true, posInt: true, desc: "Item numbers"},
			{name: "result", kind: "s", target: "--result", desc: "One-line result (single item)"},
		}, nil),
		cliTool("todo_doing", "Mark a manager own (--on boss) item in progress or stop it.", []string{"todo", "doing"}, []mcpField{
			{name: "id", kind: "i", target: "pos", req: true, posInt: true, desc: "Item number"},
			{name: "text", kind: "s", target: "pos", desc: "What is done now"},
			{name: "stop", kind: "b", target: "--stop", desc: "End in-progress"},
			{name: "done", kind: "S", target: "--done", desc: "Completed stages"},
			{name: "now", kind: "s", target: "--now", desc: "Current step"},
			{name: "next", kind: "S", target: "--next", desc: "Next stages"},
			{name: "count", kind: "s", target: "--count", desc: "Count summary"},
			{name: "of", kind: "s", target: "--of", desc: "Fraction done/total"},
		}, nil),
		cliTool("todo_note_list", "Read notes on the manager's or a named boss's list.", []string{"todo", "note"}, []mcpField{
			{name: "boss", kind: "s", target: "--boss", desc: "Optional boss session"},
		}, nil),
		cliTool("todo_note_add", "Add a decided, said, risk, or state note to the manager's own list.", []string{"todo", "note"}, []mcpField{
			{name: "kind", kind: "s", target: "sub", req: true, enum: []string{"decided", "said", "risk", "state"}, desc: "Note kind"},
			{name: "text", kind: "s", target: "pos", req: true, desc: "Note text"},
			{name: "why", kind: "s", target: "--why", desc: "Reason"},
			{name: "until", kind: "s", target: "--until", desc: "Expiry"},
			{name: "item", kind: "i", target: "--item", desc: "Item id"},
		}, nil),
		cliTool("todo_note_drop", "Remove a note by number from the manager's own list.", []string{"todo", "note", "drop"}, []mcpField{
			{name: "id", kind: "i", target: "pos", req: true, posInt: true, desc: "Note number"},
		}, nil),
		cliTool("todo_answer_recommended", "Settle a boss's easy, obvious, or rule-matched ask with its single recommended option (--recommended --via manager).",
			[]string{"todo", "answer", "--recommended", "--via=manager"}, []mcpField{
				{name: "boss", kind: "s", target: "pos", req: true, noDash: true, desc: "Target boss"},
				{name: "id", kind: "i", target: "pos", req: true, posInt: true, desc: "Ask number"},
				{name: "option", kind: "s", target: "pos", req: true, desc: "Recommended option label"},
				{name: "question", kind: "s", target: "--question", req: true, desc: "Exact item text"},
				{name: "knew", kind: "s", target: "--knew", desc: "Facts known"},
				{name: "why", kind: "s", target: "--why", desc: "Reason"},
				{name: "basis", kind: "s", target: "--basis", desc: "Agreed plan/rule"},
				{name: "unless", kind: "s", target: "--unless", desc: "What would change it"},
				{name: "basis_ref", kind: "s", target: "--basis-ref", desc: "project:seq"},
				{name: "rule", kind: "i", target: "--rule", posInt: true, desc: "Active approved rule number"},
			}, nil),
		cliTool("todo_tally", "Count asks answered, settled, overruled, and open per list.", []string{"todo", "tally"}, []mcpField{
			{name: "days", kind: "i", target: "--days", desc: "Days back"}, fJSON,
		}, nil),
		cliTool("todo_decisions", "Read recorded decision history across projects.", []string{"todo", "decisions"}, []mcpField{
			{name: "project", kind: "s", target: "pos", noDash: true, desc: "Project name"},
			{name: "all", kind: "b", target: "--all", desc: "All projects"},
			{name: "days", kind: "i", target: "--days", desc: "Days back"},
			{name: "unrated", kind: "b", target: "--unrated", desc: "Only unrated"},
			{name: "answers", kind: "b", target: "--answers", desc: "Include user/bot answers"},
			fJSON,
		}, nil),
		cliTool("agent_list", "List running agent sessions on this tmux server.", []string{"agent", "list"}, []mcpField{
			{name: "mine", kind: "b", target: "--mine", desc: "Only manager's child sessions"}, fJSON,
		}, nil),
		cliTool("agent_get", "Show one agent's live state, input box, and queued items.", []string{"agent", "get"}, []mcpField{
			{name: "target", kind: "s", target: "pos", req: true, noDash: true, desc: "Session or pane"}, fJSON,
		}, nil),
		cliTool("agent_read", "Read the last lines of an agent's pane.", []string{"agent", "read"}, []mcpField{
			{name: "target", kind: "s", target: "pos", req: true, noDash: true, desc: "Session or pane"},
			{name: "lines", kind: "i", target: "--lines", desc: "Number of lines"},
		}, nil),
		cliTool("agent_prompt", "Send a user-confirmed hand-on brief to a boss (requires kind='work' and approval id).", []string{"agent", "prompt"}, []mcpField{
			{name: "target", kind: "s", target: "pos", req: true, noDash: true, desc: "Target boss"},
			{name: "prompt", kind: "s", target: "stdin", req: true, desc: "Exact approved brief text"},
			{name: "kind", kind: "s", target: "--kind", req: true, desc: "Handoff kind (must be 'work' on Codex)"},
			{name: "approval", kind: "s", target: "--approval", desc: "Confirmed hand-on approval id"},
			{name: "wait", kind: "b", target: "--wait", desc: "Wait for turn end"},
			{name: "stall", kind: "s", target: "--stall", desc: "Stall duration"},
			{name: "timeout", kind: "s", target: "--timeout", desc: "Wait timeout"},
		}, nil),
		cliTool("agent_message", "Send a confirmed message to a boss (requires kind='work' and approval id).", []string{"agent", "message"}, []mcpField{
			{name: "boss", kind: "s", target: "pos", req: true, noDash: true, desc: "Target boss"},
			{name: "text", kind: "s", target: "pos", req: true, noStdin: true, trimNL: true, desc: "Exact approved text"},
			{name: "kind", kind: "s", target: "--kind", req: true, desc: "Handoff kind (must be 'work' on Codex)"},
			{name: "approval", kind: "s", target: "--approval", desc: "Confirmed hand-on approval id"},
			{name: "fyi", kind: "b", target: "--fyi", desc: "FYI only"},
		}, nil),
		cliTool("agent_reply", "Reply in a message thread (requires kind='work' and approval id on Codex).", []string{"agent", "reply"}, []mcpField{
			{name: "id", kind: "s", target: "pos", req: true, noDash: true, desc: "Message id"},
			{name: "text", kind: "s", target: "pos", req: true, noStdin: true, trimNL: true, desc: "Exact approved reply"},
			{name: "kind", kind: "s", target: "--kind", req: true, desc: "Handoff kind (must be 'work' on Codex)"},
			{name: "approval", kind: "s", target: "--approval", desc: "Confirmed hand-on approval id"},
			{name: "more", kind: "b", target: "--more", desc: "Keep thread open"},
		}, nil),
		cliTool("agent_messages", "List all message threads on this tmux server.", []string{"agent", "messages"}, []mcpField{fJSON}, nil),
		cliTool("agent_close", "Close an idle boss with no workers left (workers are refused).", []string{"agent", "close"}, []mcpField{
			{name: "target", kind: "s", target: "pos", req: true, noDash: true, desc: "Boss session"},
			{name: "if_free", kind: "s", target: "--if-free", desc: "Idle stretch from close offer"},
			fJSON,
		}, nil),
		cliTool("agent_handoffs", "List recorded manager handoffs (read-only).", []string{"agent", "handoffs"}, []mcpField{fJSON}, nil),
		cliTool("agent_skill", "Read a built-in dev coordinator skill document.", []string{"agent", "skill"}, []mcpField{
			{name: "name", kind: "s", target: "pos", enum: allowedSkills, desc: "Skill name"},
		}, nil),
		cliTool("agent_triage_list", "List bot triage batches waiting for verdicts.", []string{"agent", "triage", "list"}, []mcpField{
			{name: "all", kind: "b", target: "--all", desc: "Include answered batches"},
		}, nil),
		cliTool("agent_triage_show", "Show the cards of a triage batch.", []string{"agent", "triage", "show"}, []mcpField{
			{name: "batch_id", kind: "s", target: "pos", req: true, noDash: true, desc: "Batch id"}, fJSON,
		}, nil),
		agentTriageVerdictTool(),
		cliTool("memory_list", "List topics in allowed shared memory scopes (manager or _global only).", []string{"memory", "list"}, []mcpField{
			{name: "scope", kind: "s", target: "pos", noDash: true, desc: "Scope (manager or _global)"},
			{name: "global", kind: "b", target: "--global", desc: "Read _global"}, fJSON,
		}, mutuallyExclusiveGlobalScope),
		cliTool("memory_show", "Show one topic from allowed shared memory scopes (manager or _global only).", []string{"memory", "show"}, []mcpField{
			{name: "scope", kind: "s", target: "pos", noDash: true, desc: "Scope (manager or _global)"},
			{name: "topic", kind: "s", target: "pos", req: true, noDash: true, desc: "Topic id"},
			{name: "global", kind: "b", target: "--global", desc: "Read _global"},
			{name: "raw", kind: "b", target: "--raw", desc: "Raw markdown"}, fJSON,
		}, mutuallyExclusiveGlobalScope),
		cliTool("memory_search", "Search allowed shared memory scopes (manager and _global only).", []string{"memory", "search"}, []mcpField{
			{name: "query", kind: "s", target: "pos", req: true, nonBlank: true, desc: "Substring query"},
			{name: "scope", kind: "s", target: "--project", desc: "Optional scope (manager or _global)"}, fJSON,
		}, nil),
		bossLastSessionTool(),
		cliTool("projects_list", "List configured projects from projects.toml.", []string{"list"}, nil, nil),
		cliTool("limits", "Show usage limits and known reset times.", []string{"limits"}, []mcpField{fJSON}, nil),
		cliTool("status", "Show what waits on the user, every boss and worker with why an idle one is open, and the limits.", []string{"status"}, []mcpField{fJSON}, nil),
		cliTool("rules_list", "List decision rules (read-only).", []string{"rules"}, []mcpField{
			{name: "project", kind: "s", target: "--project", desc: "Project name"}, fJSON,
		}, nil),
		cliTool("rules_show", "Show one decision rule by number (read-only).", []string{"rules", "show"}, []mcpField{
			{name: "number", kind: "i", target: "pos", req: true, posInt: true, desc: "Rule number"}, fJSON,
		}, nil),
		cliTool("goto", "Switch the user's tmux client to a session by name or sidebar number.", []string{"goto"}, []mcpField{
			{name: "target", kind: "s", target: "pos", req: true, noDash: true, desc: "Session name or sidebar number"},
		}, nil),
		cliTool("serve_pair_popup", "Open the device pairing popup on the user's manager client.", []string{"serve", "pair", "--popup"}, nil, nil),
		nowTool(),
	}
}

func agentTriageVerdictTool() managerMCPTool {
	return managerMCPTool{
		Name: "agent_triage_verdict", Description: "Record verdicts (nieaktualne or zostaje) for every card of a triage batch.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"batch_id", "verdicts"},
			"properties": map[string]any{
				"batch_id": map[string]any{"type": "string", "description": "Batch id"},
				"verdicts": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object", "additionalProperties": false, "required": []string{"list", "id", "verdict"},
						"properties": map[string]any{
							"list":    map[string]any{"type": "string", "description": "Boss list name"},
							"id":      map[string]any{"type": "integer", "description": "Item number"},
							"verdict": map[string]any{"type": "string", "enum": []string{"nieaktualne", "zostaje"}, "description": "Verdict"},
							"note":    map[string]any{"type": "string", "description": "Optional note"},
						},
					},
				},
			},
		},
		call: func(raw json.RawMessage) (string, error) {
			type item struct {
				List    string `json:"list"`
				ID      int    `json:"id"`
				Verdict string `json:"verdict"`
				Note    string `json:"note,omitempty"`
			}
			a, err := decodeMCPArgs[struct {
				BatchID  string `json:"batch_id"`
				Verdicts []item `json:"verdicts"`
			}](raw, true)
			if err != nil {
				return "", err
			}
			if a.BatchID == "" || len(a.Verdicts) == 0 || strings.HasPrefix(a.BatchID, "-") {
				return "", errors.New("valid batch_id and non-empty verdicts are required")
			}
			payload, err := json.Marshal(a.Verdicts)
			if err != nil {
				return "", err
			}
			return runManagerCLI(bytes.NewReader(payload), "agent", "triage", "verdict", "--input=-", "--", a.BatchID)
		},
	}
}

func bossLastSessionTool() managerMCPTool {
	return managerMCPTool{
		Name: "boss_last_session", Description: "List bosses with a last-session summary file, or read one boss's last-session file.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{"boss": map[string]any{"type": "string", "description": "Boss session (e.g. boss-dev); omit to list"}},
		},
		call: func(raw json.RawMessage) (string, error) {
			a, err := decodeMCPArgs[struct {
				Boss *string `json:"boss"`
			}](raw, true)
			if err != nil {
				return "", err
			}
			socket, err := inbox.Socket(managerMCPTmux())
			if err != nil {
				return "", err
			}
			if a.Boss == nil || *a.Boss == "" {
				bosses, err := inbox.ListLastSessions(socket)
				if err != nil {
					return "", err
				}
				if len(bosses) == 0 {
					return "no boss last-session files", nil
				}
				return strings.Join(bosses, "\n"), nil
			}
			return inbox.ReadLastSession(socket, *a.Boss)
		},
	}
}

func nowTool() managerMCPTool {
	return managerMCPTool{
		Name: "now", Description: "Return the current local date and clock time (replaces shell date).",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		call: func(raw json.RawMessage) (string, error) {
			if _, err := decodeMCPArgs[struct{}](raw, true); err != nil {
				return "", err
			}
			t := managerMCPNow()
			return fmt.Sprintf("%s (%s)", t.Format("2006-01-02 15:04 MST"), t.Format(time.RFC3339)), nil
		},
	}
}
