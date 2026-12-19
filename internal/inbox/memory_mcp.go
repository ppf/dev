package inbox

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/memory"
	"github.com/ppf/dev/internal/tmux"
)

// CodexMemoryRule matches the save server selection in agent.CodexMemory (for Codex bosses).
func CodexMemoryRule(project string) string {
	if project == agent.CodexNoSaveProject {
		return "Do not save to any shared memory, including _global and other projects. Read with dev memory show or search."
	}
	return `Save a durable fact to shared memory with the save tool of the ` + agent.CodexMemoryServer + ` MCP server: to your own ` +
		`project's, another project's in projects.toml or ` + memory.GlobalScope + `, never ` + codexNever + `'s. Your sandbox keeps the memory folder closed ` +
		`to your shell, dev memory set included; read with dev memory show or search.`
}

// CodexWorkerMemoryRule matches agent.CodexWorkerMemory for Codex workers, whose dev_memory MCP server
// provides read-only list, show, and search for their own allowed shared project in addition to save.
func CodexWorkerMemoryRule(project string) string {
	if project == agent.CodexNoSaveProject {
		return "Do not save to any shared memory, including _global and other projects. This project's shared memory is closed to Codex."
	}
	return `Read your own project's shared memory with the list, show and search tools of the ` + agent.CodexMemoryServer + ` MCP server ` +
		`(when share_memory is enabled for your project). Save a durable fact to shared memory with the save tool of the ` + agent.CodexMemoryServer +
		` MCP server: to your own project's, another project's in projects.toml or ` + memory.GlobalScope + `, never ` + codexNever +
		`'s. Your sandbox keeps the memory folder closed to your shell, dev memory commands included.`
}

const saveToolDef = `{"name":"save","description":"Save a durable note to dev's shared project memory. An existing note of that topic is replaced. Refuses passwords, tokens and keys: name where one is kept instead.",` +
	`"inputSchema":{"type":"object","properties":{` +
	`"topic":{"type":"string","description":"The note's id: one word, like release_steps"},` +
	`"description":{"type":"string","description":"One-line summary for the index"},` +
	`"body":{"type":"string","description":"The whole note, in markdown"},` +
	`"type":{"type":"string","enum":["feedback","project","user","reference"]},` +
	`"project":{"type":"string","description":"Whose memory: a project's name, or _global for the one all share. Left out: this session's project"}},` +
	`"required":["topic","description","body"],"additionalProperties":false}}`

const readToolDefs = `,{"name":"list","description":"List shared memory topics for this worker's own project (read-only).",` +
	`"inputSchema":{"type":"object","properties":{},"additionalProperties":false}},` +
	`{"name":"show","description":"Show one shared memory topic from this worker's own project (read-only).",` +
	`"inputSchema":{"type":"object","properties":{"topic":{"type":"string","description":"The note's id, like release_steps"}},"required":["topic"],"additionalProperties":false}},` +
	`{"name":"search","description":"Search shared memory topics in this worker's own project by substring (read-only).",` +
	`"inputSchema":{"type":"object","properties":{"query":{"type":"string","description":"Case-insensitive substring to search for"}},"required":["query"],"additionalProperties":false}}`

const (
	saveTool       = `{"tools":[` + saveToolDef + `]}`
	workerReadTool = `{"tools":[` + saveToolDef + readToolDefs + `]}`
)

// ServeMemory answers w's Codex as an MCP server on in and out (JSON-RPC, a message a line) until in ends:
// save, plus read-only list/show/search for verified Codex workers on their own allowed shared project.
func ServeMemory(w MemoryWriter, in io.Reader, out io.Writer) error {
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		err := dec.Decode(&req)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("memory MCP server: %w", err)
		}
		// A notification
		if req.ID == nil {
			continue
		}
		res := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if result, err := w.answer(req.Method, req.Params); err != nil {
			res["error"] = map[string]any{"code": -32601, "message": err.Error()}
		} else {
			res["result"] = result
		}
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
}

// answer is the result of an MCP request; a refused tool call is one too, so the model reads why.
func (w MemoryWriter) answer(method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		return map[string]any{"protocolVersion": p.Version, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]string{"name": agent.CodexMemoryServer, "version": "1"}}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		if _, err := w.checkReadOwn(); err == nil {
			return json.RawMessage(workerReadTool), nil
		}
		return json.RawMessage(saveTool), nil
	case "tools/call":
		text, err := w.callTool(params)
		if err != nil {
			text = err.Error()
		}
		return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": err != nil}, nil
	}
	return nil, fmt.Errorf("unknown method %q", method)
}

func (w MemoryWriter) callTool(params json.RawMessage) (string, error) {
	var call struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return "", err
	}
	switch call.Name {
	case "save":
		return w.saveCall(call.Args)
	case "list":
		return w.listCall(call.Args)
	case "show":
		return w.showCall(call.Args)
	case "search":
		return w.searchCall(call.Args)
	default:
		return "", fmt.Errorf("unknown tool %q", call.Name)
	}
}

// checkReadOwn verifies that w is a verified Codex worker reading its own allowed shared project,
// failing closed on missing/mismatched identity, manager/boss/Vitay/_global roles, unshared projects,
// unreadable config, or symlinked/escaped memory roots and scope directories.
func (w MemoryWriter) checkReadOwn() (string, error) {
	if os.Getenv(agent.CodexMemoryWorkerEnv) != "1" {
		return "", errors.New("read-only memory tools are only available to verified Codex workers")
	}
	if os.Getenv("DEV_CODEX_MANAGER") != "" {
		return "", errors.New("manager may not use dev_memory read tools")
	}
	if w.Kind != agent.Codex {
		return "", errors.New("read-only memory tools are only available to Codex workers")
	}
	if w.Project == "" || w.Session == "" {
		return "", errors.New("missing worker project or session identity")
	}
	if w.Project == Manager || w.Session == Manager {
		return "", errors.New("manager memory is closed to dev_memory read tools")
	}
	if strings.HasPrefix(w.Session, "boss-") {
		return "", errors.New("boss sessions may not use worker dev_memory read tools")
	}
	if w.Project == codexNever || w.Session == codexNever || strings.HasPrefix(w.Session, codexNever+"-") {
		return "", fmt.Errorf("codex never reads %s's memory", codexNever)
	}
	if w.Project == memory.GlobalScope {
		return "", fmt.Errorf("dev_memory read tools are scoped to a project, not %s", memory.GlobalScope)
	}
	if err := memory.ValidateScope(w.Project); err != nil {
		return "", err
	}
	if !validWorkerSession(w.Project, w.Session) {
		return "", fmt.Errorf("session %q does not match worker project %q", w.Session, w.Project)
	}
	dir, shared, err := projectShare(w.Project)
	if err != nil {
		return "", err
	}
	if dir == "" || !shared {
		return "", fmt.Errorf("project %s does not allow shared memory reads for Codex workers", w.Project)
	}
	memRoot, err := config.MemoryDir()
	if err != nil {
		return "", err
	}
	if err := memory.CheckScopeContained(memRoot, w.Project); err != nil {
		return "", err
	}
	if err := verifyLiveCodexWorker(w.Project, w.Session); err != nil {
		return "", err
	}
	return memRoot, nil
}

// verifyLiveCodexWorker independently proves on the MCP host that this process descends from a live
// dev-launched Codex worker pane bound to project and session; tests replace it.
var verifyLiveCodexWorker = func(project, session string) error {
	return verifyLiveCodexWorkerHost(runTrustedTmux, psProcesses, strconv.Itoa(os.Getpid()), project, session)
}

var (
	trustedPSPaths   = []string{"/bin/ps", "/usr/bin/ps"}
	trustedTmuxPaths = []string{"/opt/homebrew/bin/tmux", "/usr/local/bin/tmux", "/usr/bin/tmux"}
)

func resolveTrustedBinary(candidates []string) (string, error) {
	for _, p := range candidates {
		if !filepath.IsAbs(p) {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 || fi.Mode()&0o022 != 0 {
			continue
		}
		return p, nil
	}
	return "", fmt.Errorf("no trusted executable found in %v", candidates)
}

func runTrustedHostCommand(candidates []string, args ...string) ([]byte, error) {
	bin, err := resolveTrustedBinary(candidates)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = []string{"LC_ALL=C"}
	return cmd.Output()
}

func psProcesses() ([]byte, error) {
	return PSProcesses()
}

// PSProcesses lists all host processes ("pid ppid comm") via a trusted system ps binary.
func PSProcesses() ([]byte, error) {
	return runTrustedHostCommand(trustedPSPaths, "-A", "-o", "pid=", "-o", "ppid=", "-o", "comm=")
}

func runTrustedTmux(args ...string) (string, error) {
	if testing.Testing() {
		return "", tmux.ErrNoSocket
	}
	out, err := runTrustedHostCommand(trustedTmuxPaths, append([]string{"-u"}, args...)...)
	return string(out), err
}

// RunTrustedTmuxSocket runs a trusted host tmux binary against an explicit absolute socket path.
func RunTrustedTmuxSocket(socket string, args ...string) (string, error) {
	if testing.Testing() {
		return "", tmux.ErrNoSocket
	}
	if !filepath.IsAbs(socket) || strings.ContainsAny(socket, "\r\n") {
		return "", fmt.Errorf("invalid tmux socket path %q", socket)
	}
	full := append([]string{"-u", "-S", socket}, args...)
	out, err := runTrustedHostCommand(trustedTmuxPaths, full...)
	return string(out), err
}

// verifyLiveCodexWorkerHost queries tmux across all windows of the exact session and verifies that pid descends
// from a live non-boss, non-coordinator Codex worker pane (@dev_started_by set, @dev_herd empty, @dev_boss_pane
// empty) whose @project equals project. Fails closed on any tmux, ps, or identity mismatch.
func verifyLiveCodexWorkerHost(runTmux func(args ...string) (string, error), psFn func() ([]byte, error), pid, project, session string) error {
	out, err := runTmux("list-panes", "-s", "-t", tmux.SessionTarget(session), "-F",
		"#{pane_pid}\t#{pane_current_command}\t#{@project}\t#{@dev_started_by}\t#{@dev_herd}\t#{@dev_boss_pane}")
	if err != nil {
		return fmt.Errorf("cannot verify live worker session %s: %w", session, err)
	}
	var panePIDs []string
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) != 6 {
			continue
		}
		panePID, command, paneProject, startedBy, herd, bossPane := f[0], f[1], f[2], f[3], f[4], f[5]
		if panePID == "" || !agent.CodexCommand(command) || paneProject != project || startedBy == "" || herd != "" || bossPane != "" {
			continue
		}
		panePIDs = append(panePIDs, panePID)
	}
	if len(panePIDs) == 0 {
		return fmt.Errorf("session %s has no live Codex worker pane for project %s", session, project)
	}
	psOut, err := psFn()
	if err != nil {
		return fmt.Errorf("cannot verify worker process ancestry: %w", err)
	}
	psText := string(psOut)
	for _, panePID := range panePIDs {
		ok, err := ownCodexAncestor(psText, pid, panePID)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("caller process %s does not descend from live Codex worker %s/%s", pid, project, session)
}

// OwnCodexAncestor reports whether the nearest codex ancestor of pid in ps's "pid ppid comm" lines is
// panePID or descends from panePID with no other codex in between.
func OwnCodexAncestor(ps, pid, panePID string) (bool, error) {
	return ownCodexAncestor(ps, pid, panePID)
}

// ownCodexAncestor reports whether the nearest codex ancestor of pid in ps's "pid ppid comm" lines is
// panePID or descends from panePID with no other codex in between.
func ownCodexAncestor(ps, pid, panePID string) (bool, error) {
	parent, codex := map[string]string{}, map[string]bool{}
	for line := range strings.Lines(ps) {
		if f := strings.Fields(line); len(f) >= 3 {
			parent[f[0]] = f[1]
			codex[f[0]] = agent.CodexCommand(filepath.Base(strings.Join(f[2:], " ")))
		}
	}
	if _, ok := parent[pid]; !ok {
		return false, fmt.Errorf("process %s not listed in process table", pid)
	}
	p := parent[pid]
	for i := 0; i < len(parent) && p != "" && !codex[p]; i++ {
		p = parent[p]
	}
	if !codex[p] {
		return false, nil
	}
	if p == panePID {
		return true, nil
	}
	for i, q := 0, parent[p]; i < len(parent) && q != "" && !codex[q]; i, q = i+1, parent[q] {
		if q == panePID {
			return true, nil
		}
	}
	return false, nil
}

func validWorkerSession(project, session string) bool {
	if session == "" || strings.ContainsAny(session, `/\`) {
		return false
	}
	if strings.ContainsFunc(session, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return false
	}
	return session == project || strings.HasPrefix(session, project+"-")
}

func decodeStrictObject(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data in arguments")
	}
	return nil
}

func (w MemoryWriter) listCall(args json.RawMessage) (string, error) {
	memRoot, err := w.checkReadOwn()
	if err != nil {
		return "", err
	}
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var empty struct{}
		if err := decodeStrictObject(trimmed, &empty); err != nil {
			return "", err
		}
	}
	topics, err := readContainedTopics(memRoot, w.Project)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d):", w.Project, len(topics))
	if len(topics) == 0 {
		b.WriteString("\n  (empty)")
		return b.String(), nil
	}
	for _, t := range topics {
		fmt.Fprintf(&b, "\n  %s [%s] — %s", t.ID, cmp.Or(t.Type, "note"), t.Description)
	}
	return b.String(), nil
}

func (w MemoryWriter) showCall(args json.RawMessage) (string, error) {
	memRoot, err := w.checkReadOwn()
	if err != nil {
		return "", err
	}
	var a struct {
		Topic string `json:"topic"`
	}
	if err := decodeStrictObject(args, &a); err != nil {
		return "", err
	}
	id, err := memory.TopicID(a.Topic)
	if err != nil {
		return "", err
	}
	dir, err := memory.ScopeDir(memRoot, w.Project)
	if err != nil {
		return "", err
	}
	if err := checkTopicFileContained(dir, id); err != nil {
		return "", err
	}
	t, err := memory.GetTopic(memRoot, w.Project, id)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s/%s (%s)", w.Project, t.ID, cmp.Or(t.Type, "note"))
	if t.Description != "" {
		fmt.Fprintf(&b, "\nDescription: %s", t.Description)
	}
	if t.Updated != "" || t.Source != "" {
		fmt.Fprintf(&b, "\nUpdated: %s  Source: %s", cmp.Or(t.Updated, "-"), cmp.Or(t.Source, "-"))
	}
	if t.Body != "" {
		fmt.Fprintf(&b, "\n\n%s", strings.TrimRight(t.Body, "\n"))
	}
	return b.String(), nil
}

// checkTopicFileContained ensures <dir>/<id>.md is a regular file (or a symlink resolving directly inside dir
// to a non-hidden, non-reserved regular .md topic file), failing closed on any escape or unexpected file type.
func checkTopicFileContained(dir, id string) error {
	path := filepath.Join(dir, id+".md")
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		resolvedDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return err
		}
		resolvedPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		if filepath.Dir(resolvedPath) != resolvedDir {
			return fmt.Errorf("memory: topic %q resolves outside scope", id)
		}
		base := filepath.Base(resolvedPath)
		if strings.HasPrefix(base, ".") || !strings.HasSuffix(base, ".md") {
			return fmt.Errorf("memory: topic %q resolves to non-topic file", id)
		}
		if err := memory.ValidateTopic(base); err != nil {
			return fmt.Errorf("memory: topic %q resolves to reserved or invalid topic: %w", id, err)
		}
		rfi, err := os.Stat(resolvedPath)
		if err != nil {
			return err
		}
		if !rfi.Mode().IsRegular() {
			return fmt.Errorf("memory: topic %q is not a regular file", id)
		}
		return nil
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("memory: topic %q is not a regular file", id)
	}
	return nil
}

func (w MemoryWriter) searchCall(args json.RawMessage) (string, error) {
	memRoot, err := w.checkReadOwn()
	if err != nil {
		return "", err
	}
	var a struct {
		Query string `json:"query"`
	}
	if err := decodeStrictObject(args, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Query) == "" {
		return "", errors.New("search needs a non-empty query")
	}
	topics, err := readContainedTopics(memRoot, w.Project)
	if err != nil {
		return "", err
	}
	q := strings.ToLower(a.Query)
	var b strings.Builder
	count := 0
	for _, t := range topics {
		snippet, ok := matchContainedTopic(t, q)
		if !ok {
			continue
		}
		if count > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s/%s [%s] — %s", w.Project, t.ID, cmp.Or(t.Type, "note"), snippet)
		count++
	}
	if count == 0 {
		return "No matches.", nil
	}
	return b.String(), nil
}

// readContainedTopics lists and reads only regular .md topic files directly contained in <memRoot>/<scope>,
// enforcing checkTopicFileContained before opening any entry so symlinks to reserved/hidden/subdir/external
// files and non-regular files are skipped consistently with show.
func readContainedTopics(memRoot, scope string) ([]memory.Topic, error) {
	dir, err := memory.ScopeDir(memRoot, scope)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: list topics in %s: %w", scope, err)
	}
	var topics []memory.Topic
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".md") {
			continue
		}
		id, err := memory.TopicID(name)
		if err != nil {
			continue
		}
		if err := checkTopicFileContained(dir, id); err != nil {
			continue
		}
		t, err := memory.GetTopic(memRoot, scope, id)
		if err != nil {
			continue
		}
		topics = append(topics, t)
	}
	slices.SortFunc(topics, func(a, b memory.Topic) int { return cmp.Compare(a.ID, b.ID) })
	return topics, nil
}

func matchContainedTopic(t memory.Topic, lowerQuery string) (string, bool) {
	if strings.Contains(strings.ToLower(t.ID), lowerQuery) ||
		strings.Contains(strings.ToLower(t.Name), lowerQuery) ||
		strings.Contains(strings.ToLower(t.Description), lowerQuery) ||
		strings.Contains(strings.ToLower(t.Type), lowerQuery) {
		return strings.Join(strings.Fields(cmp.Or(t.Description, t.Name)), " "), true
	}
	for line := range strings.Lines(t.Body) {
		if strings.Contains(strings.ToLower(line), lowerQuery) {
			return strings.Join(strings.Fields(line), " "), true
		}
	}
	return "", false
}

func (w MemoryWriter) saveCall(args json.RawMessage) (string, error) {
	var a struct {
		Topic, Description, Body, Type string
		Project                        json.RawMessage
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	// A misspelt project must not save to this session's
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return "", err
	}
	if a.Description == "" || a.Body == "" {
		return "", errors.New("a note needs a description and a body")
	}
	scope := w.Project
	if a.Project != nil {
		// Given but null or empty: not a reason to save to this session's
		scope = ""
		if err := json.Unmarshal(a.Project, &scope); err != nil || scope == "" {
			return "", errors.New("project needs a name; leave it out for this session's project")
		}
	}
	path, warnLines, err := w.Save(scope, memory.Topic{ID: a.Topic, Description: a.Description, Type: a.Type, Source: w.Kind, Body: a.Body},
		memory.SetOptions{DescSet: true, TypeSet: a.Type != "", BodySet: true}, time.Now())
	if err != nil {
		return "", err
	}
	text := "Saved to " + scope + "'s memory: " + path
	if warnLines > 0 {
		text += fmt.Sprintf("\nIts %s has %d lines (> %d, Claude's auto-load limit): tell the user", memory.IndexFile, warnLines, memory.IndexLineWarn)
	}
	return text, nil
}
