package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/auto"
	"github.com/ppf/dev/internal/pageask"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
)

func setupShortAutoPermEnv(t *testing.T, projectsTOML string) (stateDir, serveDir string) {
	t.Helper()
	shortRoot, err := os.MkdirTemp("/tmp", "deva")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortRoot) })

	cfgDir := filepath.Join(shortRoot, "cfg", "dev")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "projects.toml"), []byte(projectsTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir = filepath.Join(shortRoot, "st")
	serveDir = filepath.Join(stateDir, "dev", "serve")
	if err := os.MkdirAll(serveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(shortRoot, "cfg"))
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	return stateDir, serveDir
}

func startAutoPermRPC(t *testing.T, d *dialogs, q *pageQuestions, serveDir string) *autoPermService {
	t.Helper()
	svc := newAutoPermService(d, q, serveDir)
	ready := make(chan struct{})
	svc.onReady = func() { close(ready) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var actions atomic.Int64
	go func() {
		defer close(done)
		svc.run(ctx, &actions)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("autoPermService did not become ready")
	}
	return svc
}

func enableAutoModeForTest(t *testing.T, botID string, dur time.Duration) auto.Store {
	t.Helper()
	st, err := auto.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enable(dur, botID, "terminal", time.Now()); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestAutoModeV2ClaudePermissionCLISinglePath(t *testing.T) {
	q := agent.QuestionDetail{
		Event:         "PermissionRequest",
		Tool:          "Bash",
		Nonce:         "n-bash-1",
		Command:       "mkdir -p build/out && touch build/out/x.txt",
		CommandSHA256: sha("mkdir -p build/out && touch build/out/x.txt"),
		Always:        agent.AlwaysProject,
		OpenedAt:      time.Now().Unix(),
	}
	pane := newPromptPane(t, "claude-permission-bash", q)
	_, serveDir := setupShortAutoPermEnv(t, `
[[project]]
name = "dev"
path = "/tmp/dev"
[project.auto_mode]
enabled = true
permission = true
max_consecutive = 5

[[project]]
name = "restricted"
path = "/tmp/restricted"
`)
	// Re-write question detail into our short XDG_STATE_HOME and point pane.d.log into serveDir.
	pane.ask(t, q)
	pane.log = filepath.Join(serveDir, answersLog)
	pane.d.log = pane.log

	autoStore := enableAutoModeForTest(t, "bot-1", time.Hour)
	startAutoPermRPC(t, pane.d, nil, serveDir)

	// 1. `dev bot auto pending --kind permission` returns only non-permanent options (#1 allow_once, #4 deny).
	out, _, err := runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("pending: %v (%s)", err, out)
	}
	var pend struct {
		Active      bool                       `json:"active"`
		Permissions []botAutoPendingPermission `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(out), &pend); err != nil {
		t.Fatalf("unmarshal pending: %v (%s)", err, out)
	}
	if !pend.Active || len(pend.Permissions) != 1 {
		t.Fatalf("pending = %+v, want 1 permission", pend)
	}
	dlg := pend.Permissions[0]
	if dlg.Project != "dev" || dlg.Session != "w" || dlg.Nonce != q.Nonce || dlg.CommandSHA256 != q.CommandSHA256 {
		t.Fatalf("unexpected dialog: %+v", dlg)
	}
	if len(dlg.Options) != 2 || dlg.Options[0].Num != 1 || dlg.Options[0].Decision != auto.DecisionAllowOnce ||
		dlg.Options[1].Num != 4 || dlg.Options[1].Decision != auto.DecisionDeny {
		t.Fatalf("expected permanent options stripped, got %+v", dlg.Options)
	}

	// 2. Attempting permanent options (#2 KeepsProject, #3 KeepsMode) MUST be hard-blocked; zero keys sent.
	for _, permOpt := range []string{"2", "3"} {
		errOut, _, err := runRootCLI("", "bot", "auto", "decide",
			"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
			"--command-sha256", dlg.CommandSHA256, "--option", permOpt,
			"--reason", "try permanent", "--request-id", "perm-blk-"+permOpt, "--bot", "bot-1")
		if err == nil || !strings.Contains(errOut, `"permanent_option"`) {
			t.Fatalf("permanent option %s = err:%v out:%s, want permanent_option", permOpt, err, errOut)
		}
	}
	if len(pane.keys) != 0 {
		t.Fatalf("keys sent on permanent refusal: %v", pane.keys)
	}

	// 3. TOCTOU: if Auto Mode is disabled before send-keys (using a hook right before key), nothing is sent.
	// Here we disable right before calling decide, then re-enable.
	if _, err := autoStore.Disable("terminal", time.Now()); err != nil {
		t.Fatal(err)
	}
	errOut, _, err := runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "allow_once",
		"--reason", "should block", "--request-id", "perm-off-1", "--bot", "bot-1")
	if err == nil || !strings.Contains(errOut, `"disabled"`) || len(pane.keys) != 0 {
		t.Fatalf("disabled decide = err:%v out:%s keys:%v", err, errOut, pane.keys)
	}
	enableAutoModeForTest(t, "bot-1", time.Hour)

	// 4. `dev bot auto decide --decision allow_once` executes through dev serve's single path.
	secretReason := "PRIVATE_BOT_REASON_NEVER_IN_ANSWERS_LOG"
	out, _, err = runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "allow_once",
		"--reason", secretReason, "--request-id", "perm-ok-1", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("decide allow_once: %v (%s)", err, out)
	}
	var dec autoPermDecideResp
	if err := json.Unmarshal([]byte(out), &dec); err != nil {
		t.Fatalf("unmarshal decide: %v (%s)", err, out)
	}
	if !dec.OK || dec.Idempotent || dec.Option != 1 || dec.Result != serve.ReplySent || dec.Action != auto.ActionPermissionAllowOnce {
		t.Fatalf("decide resp = %+v", dec)
	}
	if len(pane.keys) != 1 || pane.answered != q.Nonce {
		t.Fatalf("keys=%v @dev_answered=%q, want 1 key & nonce", pane.keys, pane.answered)
	}

	// 5. Verify answers.log has AUTO (bot-1) and NEVER contains free-text reason.
	logBytes, err := os.ReadFile(pane.log)
	if err != nil {
		t.Fatalf("read answers.log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, `"AUTO (bot-1)"`) || !strings.Contains(logText, `"auto:bot-1"`) {
		t.Fatalf("answers.log missing AUTO (bot-1): %s", logText)
	}
	if strings.Contains(logText, secretReason) {
		t.Fatalf("answers.log leaked free-text reason: %s", logText)
	}

	// 6. Verify auto-mode-audit.jsonl DOES have full AUTO (bot-1) trace with reason.
	entries, _, err := autoStore.ReadAudit("decided", 10)
	if err != nil || len(entries) != 1 || entries[0].BotID != "bot-1" || entries[0].Reason != secretReason || entries[0].Kind != auto.KindPermission {
		t.Fatalf("audit decided = %+v, err=%v", entries, err)
	}

	// 7. Idempotent replay with same --request-id succeeds without sending a second key.
	out, _, err = runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "allow_once",
		"--reason", secretReason, "--request-id", "perm-ok-1", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("idempotent decide: %v (%s)", err, out)
	}
	dec = autoPermDecideResp{}
	if err := json.Unmarshal([]byte(out), &dec); err != nil || !dec.Idempotent || len(pane.keys) != 1 {
		t.Fatalf("idempotent = %+v keys=%v err=%v", dec, pane.keys, err)
	}

	// 8. Reusing --request-id with different decision returns request_id_conflict.
	errOut, _, err = runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "deny",
		"--reason", secretReason, "--request-id", "perm-ok-1", "--bot", "bot-1")
	if err == nil || !strings.Contains(errOut, `"request_id_conflict"`) {
		t.Fatalf("conflict = err:%v out:%s", err, errOut)
	}
}

func TestAutoModeV2ClaudeEscalateAndDeny(t *testing.T) {
	q := agent.QuestionDetail{
		Event:         "PermissionRequest",
		Tool:          "Bash",
		Nonce:         "n-esc-1",
		Command:       "mkdir -p build/out && touch build/out/x.txt",
		CommandSHA256: sha("mkdir -p build/out && touch build/out/x.txt"),
		OpenedAt:      time.Now().Unix(),
	}
	pane := newPromptPane(t, "claude-permission-bash", q)
	_, serveDir := setupShortAutoPermEnv(t, `
[[project]]
name = "dev"
path = "/tmp/dev"
[project.auto_mode]
enabled = true
permission = true
`)
	pane.ask(t, q)
	pane.log = filepath.Join(serveDir, answersLog)
	pane.d.log = pane.log

	autoStore := enableAutoModeForTest(t, "bot-1", time.Hour)
	startAutoPermRPC(t, pane.d, nil, serveDir)

	// Fetch pending.
	out, _, err := runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("pending: %v (%s)", err, out)
	}
	var pend struct {
		Permissions []botAutoPendingPermission `json:"permissions"`
	}
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 1 {
		t.Fatalf("pending = %s", out)
	}
	dlg := pend.Permissions[0]

	// Escalate -> disappears from pending and cannot be decided.
	out, _, err = runRootCLI("", "bot", "auto", "escalate",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--reason", "risky bash", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("escalate: %v (%s)", err, out)
	}
	out, _, err = runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("pending after escalate: %v", err)
	}
	pend.Permissions = nil
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 0 {
		t.Fatalf("escalated dialog still returned: %+v", pend.Permissions)
	}

	// Simulate manual user intervention clearing escalation -> now deny succeeds!
	if err := autoStore.RecordUserDialogIntervention("w", dlg.Nonce, time.Now()); err != nil {
		t.Fatal(err)
	}
	out, _, err = runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "deny",
		"--reason", "not needed", "--request-id", "perm-deny-1", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("decide deny: %v (%s)", err, out)
	}
	var dec autoPermDecideResp
	_ = json.Unmarshal([]byte(out), &dec)
	if !dec.OK || dec.Option != 4 || dec.Action != auto.ActionPermissionDeny || len(pane.keys) != 1 || !strings.HasSuffix(pane.keys[0], " 4") {
		t.Fatalf("deny resp=%+v keys=%v", dec, pane.keys)
	}
}

func TestAutoModeV2OpenCodePermissionAndUnseenBlock(t *testing.T) {
	// 1. Clean OpenCode shell permission -> allow_once works via OpenCode API ("once").
	p := newOpenCodePane(t, shellAsk, toolMessage("shell", map[string]string{"command": "go test ./..."}))
	origServicePath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "opencode", "ses_root.json")
	svcBytes, err := os.ReadFile(origServicePath)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, serveDir := setupShortAutoPermEnv(t, `
[[project]]
name = "dev"
path = "/tmp/dev"
[project.auto_mode]
enabled = true
permission = true
`)
	newSvcPath := filepath.Join(stateDir, "dev", "opencode", "ses_root.json")
	if err := os.MkdirAll(filepath.Dir(newSvcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newSvcPath, svcBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	p.log = filepath.Join(serveDir, answersLog)
	p.d.log = p.log

	enableAutoModeForTest(t, "bot-oc", time.Hour)
	startAutoPermRPC(t, p.d, nil, serveDir)

	out, _, err := runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-oc")
	if err != nil {
		t.Fatalf("opencode pending: %v (%s)", err, out)
	}
	var pend struct {
		Permissions []botAutoPendingPermission `json:"permissions"`
	}
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 1 || pend.Permissions[0].Agent != "OpenCode" {
		t.Fatalf("opencode pending = %s", out)
	}
	dlg := pend.Permissions[0]

	out, _, err = runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "allow_once",
		"--reason", "SECRET_OC_REASON", "--request-id", "oc-1", "--bot", "bot-oc")
	if err != nil {
		t.Fatalf("opencode decide: %v (%s)", err, out)
	}
	if len(p.replies) != 1 || !strings.Contains(p.replies[0], `"decision":"once"`) || p.answered != "per_1" {
		t.Fatalf("opencode replies=%v answered=%q", p.replies, p.answered)
	}
	logText, _ := os.ReadFile(p.log)
	if !strings.Contains(string(logText), `"AUTO (bot-oc)"`) || strings.Contains(string(logText), "SECRET_OC_REASON") {
		t.Fatalf("answers.log = %s", string(logText))
	}

	// 2. OpenCode permission with invisible char (\u202e) is blocked!
	p.pending["per_2"] = strings.Replace(shellAsk, "per_1", "per_2", 1)
	p.ask = "ses_kid per_2"
	p.messages["msg_1"] = toolMessage("shell", map[string]string{"command": "ls \u202e"})
	out, _, err = runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-oc")
	if err != nil {
		t.Fatalf("opencode unseen pending: %v (%s)", err, out)
	}
	pend.Permissions = nil
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 0 {
		t.Fatalf("unseen opencode dialog must be blocked from pending: %+v", pend.Permissions)
	}
}

func TestAutoModeV2OpenCodeFormAndAgyReadOnly(t *testing.T) {
	// 1. OpenCode form (`frm_1`) answered through single replyFormChecked path!
	p := newFormPane(t, "["+styleForm+"]")
	origServicePath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "dev", "opencode", "ses_root.json")
	svcBytes, err := os.ReadFile(origServicePath)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, serveDir := setupShortAutoPermEnv(t, `
[[project]]
name = "dev"
path = "/tmp/dev"
[project.auto_mode]
enabled = true
permission = true
`)
	newSvcPath := filepath.Join(stateDir, "dev", "opencode", "ses_root.json")
	if err := os.MkdirAll(filepath.Dir(newSvcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newSvcPath, svcBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	p.log = filepath.Join(serveDir, answersLog)
	p.d.log = p.log

	enableAutoModeForTest(t, "bot-form", time.Hour)
	startAutoPermRPC(t, p.d, nil, serveDir)

	out, _, err := runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-form")
	if err != nil {
		t.Fatalf("form pending: %v (%s)", err, out)
	}
	var pend struct {
		Permissions []botAutoPendingPermission `json:"permissions"`
	}
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 1 || pend.Permissions[0].Kind != auto.KindQuestion || pend.Permissions[0].Nonce != "frm_1" {
		t.Fatalf("form pending = %s", out)
	}
	dlg := pend.Permissions[0]

	// Invisible char in pick text -> hard blocked.
	errOut, _, err := runRootCLI("", "bot", "auto", "decide", "--kind", "question",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--picks", `[{"options":[0]},{"options":[],"text":"bad\u202etext"}]`,
		"--reason", "ok", "--request-id", "frm-bad-1", "--bot", "bot-form")
	if err == nil || !strings.Contains(errOut, `"invisible_chars"`) {
		t.Fatalf("invisible pick = err:%v out:%s", err, errOut)
	}

	// Clean picks -> answered via replyFormChecked!
	out, _, err = runRootCLI("", "bot", "auto", "decide", "--kind", "question",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--picks", `[{"options":[0]},{"options":[0]}]`,
		"--reason", "SECRET_FORM_REASON", "--request-id", "frm-ok-1", "--bot", "bot-form")
	if err != nil {
		t.Fatalf("form decide: %v (%s)", err, out)
	}
	if p.formAnswered != "frm_1" {
		t.Fatalf("@dev_answered_form = %q, want frm_1", p.formAnswered)
	}
	logBytes, _ := os.ReadFile(p.log)
	if !strings.Contains(string(logBytes), `"AUTO (bot-form)"`) || strings.Contains(string(logBytes), "SECRET_FORM_REASON") {
		t.Fatalf("answers.log = %s", string(logBytes))
	}

	// 2. Antigravity dialog is ReadOnly -> hard blocked in Auto Mode.
	agyPane := newPromptPane(t, "agy-permission", agent.QuestionDetail{
		Event: "PermissionRequest", Tool: "Bash", Nonce: "n-agy", Command: "echo hi", OpenedAt: time.Now().Unix(),
	})
	agyPane.command, agyPane.stateCmd = "agy", "agy"
	dlgs, err := agyPane.d.list()
	if err != nil || len(dlgs) != 1 || dlgs[0].Agent != "Antigravity" || !dlgs[0].ReadOnly {
		t.Fatalf("agy dialog = %+v, err=%v", dlgs, err)
	}
	if err := auto.CheckPermissionDialog(toAutoPermDialog(dlgs[0])); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("agy CheckPermissionDialog = %v, want read-only refusal", err)
	}
}

func TestAutoModeV2CodexApprovalAndClaudeQuestionBroker(t *testing.T) {
	_, serveDir := setupShortAutoPermEnv(t, `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
permission = true

[[project]]
name = "secret"
path = "/tmp/secret"
`)

	// Fake tmux with pane %1 in session "asker" (project "alpha") and pane %2 in session "sec-w" (project "secret").
	fakeTmux := tmux.NewFake(func(args []string) (string, error) {
		format := args[len(args)-1]
		row := func(sess, pane, proj string) string {
			vals := map[string]string{
				"#{session_name}":         sess,
				"#{session_id}":           "$1",
				"#{pane_id}":              pane,
				"#{@project}":             proj,
				"#{@agent_question}":      "",
				"#{socket_path}":          "",
				"#{pane_current_command}": "codex",
				"#{@dev_started_by}":      "boss-" + proj,
				"#{pane_in_mode}":         "0",
				"#{pane_synchronized}":    "0",
			}
			var cols []string
			for _, f := range strings.Split(strings.TrimSuffix(format, tmux.Sep), tmux.Sep) {
				cols = append(cols, vals[f])
			}
			return tmux.FormatRow(cols...)
		}
		switch args[0] {
		case "list-panes":
			return row("asker", "%1", "alpha") + row("sec-w", "%2", "secret"), nil
		case "display-message":
			pane := args[3]
			if pane == "%2" {
				return row("sec-w", "%2", "secret"), nil
			}
			return row("asker", "%1", "alpha"), nil
		}
		return "", nil
	})

	d := newDialogs(fakeTmux, filepath.Join(serveDir, answersLog))
	allowTrue := func() (bool, error) { return true, nil }
	p := newPageQuestions(fakeTmux, serveDir, d.log, allowTrue, allowTrue)
	d.held, d.approvals = p.list, p.replyApprovalChecked
	p.broker.Known = func(_, pane string) bool { return pane == "%1" || pane == "%2" }
	running := make(chan struct{})
	p.broker.OnRun = func() { p.ours.Store(true); close(running) }

	ctx, stopBroker := context.WithCancel(context.Background())
	brokerDone := make(chan struct{})
	go func() {
		defer close(brokerDone)
		p.run(ctx)
	}()
	t.Cleanup(func() {
		stopBroker()
		<-brokerDone
	})
	<-running

	enableAutoModeForTest(t, "bot-broker", time.Hour)
	startAutoPermRPC(t, d, p, serveDir)

	// 1. Codex held approval on allowed project ("alpha") AND on restricted project ("secret").
	heldAllow, allowOut := holdApproval(t, p, "go test ./internal/auto")

	// Also hold an approval on restricted project pane %2.
	secID, secCall, ok := pageask.HookApproval([]byte(codexHookInput(t, "/w", "cat /etc/secret", "Secret op")))
	if !ok {
		t.Fatal("secret hook approval")
	}
	secHeldCh := make(chan struct{})
	secCtx, cancelSec := context.WithCancel(context.Background())
	t.Cleanup(cancelSec)
	go func() {
		_, _, _ = pageask.Hold(secCtx, pageask.Waiting{
			Dir: serveDir, Pane: "%2", ID: secID, Input: secCall, Approval: true, Cwd: "/w",
			OnHeld: func() { close(secHeldCh) }, Take: func([]byte) error { return nil },
		})
	}()
	<-secHeldCh

	// Pending returns ONLY alpha's approval (never secret's!).
	out, _, err := runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-broker")
	if err != nil {
		t.Fatalf("codex pending: %v (%s)", err, out)
	}
	var pend struct {
		Permissions []botAutoPendingPermission `json:"permissions"`
	}
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 1 || pend.Permissions[0].Project != "alpha" || pend.Permissions[0].Agent != "Codex" {
		t.Fatalf("codex pending = %s", out)
	}
	codexDlg := pend.Permissions[0]

	// Cross-project confused deputy attack: pass --project alpha targeting secret's pane %2 ("sec-w") -> BLOCKED!
	var secHeld pageask.Held
	for _, h := range p.broker.List() {
		if h.ID == secID {
			secHeld = h
		}
	}
	errOut, _, err := runRootCLI("", "bot", "auto", "decide",
		"--project", "alpha", "--session", "sec-w", "--nonce", secHeld.ID, "--key", secHeld.Digest,
		"--command-sha256", sha("cat /etc/secret"), "--decision", "allow_once",
		"--reason", "cross project attempt", "--request-id", "codex-cross-1", "--bot", "bot-broker")
	if err == nil || !strings.Contains(errOut, `"project_disabled"`) {
		t.Fatalf("cross-project decide = err:%v out:%s, want project_disabled", err, errOut)
	}

	// Decide allow_once on alpha's Codex approval -> hook receives allow!
	out, _, err = runRootCLI("", "bot", "auto", "decide",
		"--project", "alpha", "--session", "asker", "--nonce", codexDlg.Nonce, "--key", codexDlg.Key,
		"--command-sha256", codexDlg.CommandSHA256, "--decision", "allow_once",
		"--reason", "SECRET_CODEX_REASON", "--request-id", "codex-allow-1", "--bot", "bot-broker")
	if err != nil {
		t.Fatalf("codex allow: %v (%s)", err, out)
	}
	if got := <-allowOut; got+"\n" != codexAllow {
		t.Fatalf("codex hook output = %q, want %q", got, codexAllow)
	}
	_ = heldAllow

	// 2. Claude held AskUserQuestion via pageask.Broker -> answered via single path!
	qOut := holdQuestion(t, p, "toolu_auto_1")
	out, _, err = runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-broker")
	if err != nil {
		t.Fatalf("question pending: %v (%s)", err, out)
	}
	pend.Permissions = nil
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 1 || pend.Permissions[0].Kind != auto.KindQuestion || pend.Permissions[0].Nonce != "toolu_auto_1" {
		t.Fatalf("question pending = %s", out)
	}
	qDlg := pend.Permissions[0]

	out, _, err = runRootCLI("", "bot", "auto", "decide", "--kind", "question",
		"--project", "alpha", "--session", "asker", "--nonce", qDlg.Nonce, "--key", qDlg.Key,
		"--picks", `[{"options":[0]}]`,
		"--reason", "SECRET_QUESTION_REASON", "--request-id", "claude-q-1", "--bot", "bot-broker")
	if err != nil {
		t.Fatalf("question decide: %v (%s)", err, out)
	}
	if got := <-qOut; !strings.Contains(got, `"Teal"`) {
		t.Fatalf("claude question hook output = %q, want Teal", got)
	}

	// Verify answers.log contains AUTO (bot-broker) and NEVER leaks any bot reason.
	logBytes, err := os.ReadFile(d.log)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, `"AUTO (bot-broker)"`) {
		t.Fatalf("answers.log missing AUTO (bot-broker): %s", logText)
	}
	for _, secret := range []string{"SECRET_CODEX_REASON", "SECRET_QUESTION_REASON", "cat /etc/secret"} {
		if strings.Contains(logText, secret) {
			t.Fatalf("answers.log leaked %q: %s", secret, logText)
		}
	}
}

func TestAutoModeV2DecideRefusesWhenDevServeNotRunning(t *testing.T) {
	setupShortAutoPermEnv(t, `
[[project]]
name = "alpha"
path = "/tmp/alpha"
[project.auto_mode]
enabled = true
permission = true
`)
	enableAutoModeForTest(t, "bot-1", time.Hour)

	out, _, err := runRootCLI("", "bot", "auto", "decide",
		"--project", "alpha", "--session", "w", "--nonce", "n1", "--key", "k1",
		"--decision", "allow_once", "--reason", "ok", "--request-id", "no-serve-1", "--bot", "bot-1")
	if err == nil || !strings.Contains(out, "dev serve is not running") {
		t.Fatalf("decide without dev serve = err:%v out:%s, want dev serve is not running", err, out)
	}
}

func TestAutoModeV2InFlightTOCTOUBeforeSendKeys(t *testing.T) {
	q := agent.QuestionDetail{
		Event:         "PermissionRequest",
		Tool:          "Bash",
		Nonce:         "n-toctou-1",
		Command:       "mkdir -p build/out && touch build/out/x.txt",
		CommandSHA256: sha("mkdir -p build/out && touch build/out/x.txt"),
		OpenedAt:      time.Now().Unix(),
	}
	pane := newPromptPane(t, "claude-permission-bash", q)
	_, serveDir := setupShortAutoPermEnv(t, `
[[project]]
name = "dev"
path = "/tmp/dev"
[project.auto_mode]
enabled = true
permission = true
`)
	pane.ask(t, q)
	pane.log = filepath.Join(serveDir, answersLog)
	pane.d.log = pane.log

	autoStore := enableAutoModeForTest(t, "bot-1", time.Hour)
	startAutoPermRPC(t, pane.d, nil, serveDir)

	out, _, err := runRootCLI("", "bot", "auto", "pending", "--kind", "permission", "--bot", "bot-1")
	if err != nil {
		t.Fatalf("pending: %v (%s)", err, out)
	}
	var pend struct {
		Permissions []botAutoPendingPermission `json:"permissions"`
	}
	_ = json.Unmarshal([]byte(out), &pend)
	if len(pend.Permissions) != 1 {
		t.Fatalf("pending = %s", out)
	}
	dlg := pend.Permissions[0]

	// Wrap pane.d.c so that when replyChecked re-reads the pane right before send-keys, Auto Mode gets disabled mid-flight!
	origClient := pane.d.c
	var disabledOnce atomic.Bool
	pane.d.c = tmux.NewFake(func(args []string) (string, error) {
		res, runErr := origClient.Run(args...)
		for _, a := range args {
			if a == "capture-pane" && disabledOnce.CompareAndSwap(false, true) {
				_, _ = autoStore.Disable("terminal", time.Now())
			}
		}
		return res, runErr
	})

	errOut, _, err := runRootCLI("", "bot", "auto", "decide",
		"--project", "dev", "--session", "w", "--nonce", dlg.Nonce, "--key", dlg.Key,
		"--command-sha256", dlg.CommandSHA256, "--decision", "allow_once",
		"--reason", "race test", "--request-id", "toctou-live-1", "--bot", "bot-1")
	if err == nil || !strings.Contains(errOut, `"disabled"`) {
		t.Fatalf("in-flight TOCTOU decide = err:%v out:%s, want disabled", err, errOut)
	}
	if len(pane.keys) != 0 || pane.answered != "" {
		t.Fatalf("key was sent despite mid-flight disable! keys=%v answered=%q", pane.keys, pane.answered)
	}
}
