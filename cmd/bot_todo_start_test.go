package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/notify"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

const botStartEnabledConfig = `bot_todo_start_enabled = true

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true

[[project]]
name = "other"
path = "/tmp/other"
`

type fakeTmuxSession struct {
	name       string
	id         string
	created    string
	paneID     string
	herd       string
	inboxOff   string
	startedBy  string
	agentState string
	agentCmd   string
	paneCmd    string
}

type botStartHarness struct {
	t        *testing.T
	socket   string
	stateDir string
	mu       sync.Mutex
	sessions map[string]*fakeTmuxSession
	serverUp bool
	now      time.Time
	notices  []notify.BotStartNotice
	notifyFn func(*tmux.Client, notify.BotStartNotice) (bool, error)
}

func newBotStartHarness(t *testing.T, cfg string) *botStartHarness {
	t.Helper()
	clearBotCallerEnv(t)
	t.Setenv(agent.OpenBotMarkerEnv, "1")
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	tmuxDir := t.TempDir()
	t.Setenv("TMUX_TMPDIR", tmuxDir)
	withConfig(t, cfg)

	sock, err := tmuxEnvSocket()
	if err != nil {
		t.Fatal(err)
	}
	h := &botStartHarness{
		t:        t,
		socket:   sock,
		stateDir: stateDir,
		serverUp: true,
		now:      time.Date(2026, 12, 16, 10, 0, 0, 0, time.Local),
		sessions: map[string]*fakeTmuxSession{
			"boss-dev": {
				name:       "boss-dev",
				id:         "$1",
				created:    "1700000000",
				paneID:     "%1",
				herd:       "1",
				agentState: agent.Working,
				agentCmd:   "claude",
				paneCmd:    "claude",
			},
		},
	}

	origNow := botTodoStartNow
	botTodoStartNow = func() (time.Time, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.now, nil
	}
	origNotify := botStartNotify
	botStartNotify = func(c *tmux.Client, ev notify.BotStartNotice) (bool, error) {
		h.mu.Lock()
		h.notices = append(h.notices, ev)
		fn := h.notifyFn
		h.mu.Unlock()
		if fn != nil {
			return fn(c, ev)
		}
		return true, nil
	}
	t.Cleanup(func() {
		botTodoStartNow = origNow
		botStartNotify = origNotify
	})

	withFakeTodoTmux(t, h.runTmux)
	return h
}

func (h *botStartHarness) lookupTarget(target string) *fakeTmuxSession {
	clean := strings.TrimSuffix(strings.TrimPrefix(target, "="), ":")
	for _, s := range h.sessions {
		if s.name == clean || s.paneID == clean || s.id == clean {
			return s
		}
	}
	return nil
}

func (h *botStartHarness) expandFormat(format string, s *fakeTmuxSession) string {
	vals := map[string]string{
		"socket_path":          h.socket,
		"session_name":         "",
		"session_id":           "",
		"session_created":      "",
		"pane_id":              "",
		"@dev_herd":            "",
		"@dev_boss_inbox":      "",
		"@dev_started_by":      "",
		"@dev_boss_pane":       "",
		"@dev_boss_agent":      "",
		"@agent_state":         "",
		"@agent_cmd":           "",
		"pane_current_command": "",
		"window_index":         "1",
		"pane_active":          "1",
		"pane_width":           "80",
		"pane_height":          "24",
		"window_width":         "80",
		"window_panes":         "1",
		"window_zoomed_flag":   "0",
		"@sidebar_width":       "0",
	}
	if s != nil {
		vals["session_name"] = s.name
		vals["session_id"] = s.id
		vals["session_created"] = s.created
		vals["pane_id"] = s.paneID
		vals["@dev_herd"] = s.herd
		vals["@dev_boss_inbox"] = s.inboxOff
		vals["@dev_started_by"] = s.startedBy
		vals["@agent_state"] = s.agentState
		vals["@agent_cmd"] = s.agentCmd
		vals["pane_current_command"] = s.paneCmd
	}
	out := format
	for k, v := range vals {
		out = strings.ReplaceAll(out, "#{"+k+"}", v)
	}
	// Replace any remaining #{...} placeholders with empty string.
	for {
		i := strings.Index(out, "#{")
		if i < 0 {
			break
		}
		j := strings.IndexByte(out[i:], '}')
		if j < 0 {
			break
		}
		out = out[:i] + out[i+j+1:]
	}
	return out
}

func (h *botStartHarness) runTmux(args []string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.serverUp {
		return "", &tmux.Error{Stderr: "no server running on " + h.socket, Err: errors.New("exit 1")}
	}
	if len(args) == 0 {
		return "", nil
	}
	var target, format string
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "-t":
			if i+1 < len(args) {
				target = args[i+1]
				i++
			}
		case "-F":
			if i+1 < len(args) {
				format = args[i+1]
				i++
			}
		}
	}
	switch args[0] {
	case "has-session":
		if h.lookupTarget(target) == nil {
			return "", &tmux.Error{Stderr: "can't find session: " + target, Err: errors.New("exit 1")}
		}
		return "", nil
	case "display-message", "display":
		if format == "" {
			format = args[len(args)-1]
		}
		if target == "" {
			return h.expandFormat(format, nil) + "\n", nil
		}
		s := h.lookupTarget(target)
		if s == nil {
			return "", &tmux.Error{Stderr: "can't find session: " + target, Err: errors.New("exit 1")}
		}
		return h.expandFormat(format, s) + "\n", nil
	case "list-sessions":
		var b strings.Builder
		names := make([]string, 0, len(h.sessions))
		for n := range h.sessions {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			b.WriteString(h.expandFormat(format, h.sessions[n]))
			b.WriteByte('\n')
		}
		return b.String(), nil
	case "list-panes":
		var b strings.Builder
		if target != "" {
			s := h.lookupTarget(target)
			if s == nil {
				return "", &tmux.Error{Stderr: "can't find session: " + target, Err: errors.New("exit 1")}
			}
			b.WriteString(h.expandFormat(format, s))
			b.WriteByte('\n')
			return b.String(), nil
		}
		names := make([]string, 0, len(h.sessions))
		for n := range h.sessions {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			b.WriteString(h.expandFormat(format, h.sessions[n]))
			b.WriteByte('\n')
		}
		return b.String(), nil
	case "show-option":
		return "", nil
	default:
		return "", nil
	}
}

func (h *botStartHarness) store() todo.Store {
	h.t.Helper()
	s, err := todo.BotStore("dev", h.socket)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

func (h *botStartHarness) addCard(it todo.Item) int {
	h.t.Helper()
	s := h.store()
	id, err := s.Add(it, h.now)
	if err != nil {
		h.t.Fatal(err)
	}
	return id
}

func (h *botStartHarness) showCard(id int) botTodoShowOutput {
	h.t.Helper()
	out, _, err := execute(h.t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef")
	if err != nil {
		h.t.Fatalf("show #%d failed: %v\nstdout: %s", id, err, out)
	}
	var got botTodoShowOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		h.t.Fatalf("unmarshal show #%d: %v\n%s", id, err, out)
	}
	return got
}

func decodeBotErrCode(t *testing.T, out string, err error, wantExit int, wantCode string) string {
	t.Helper()
	if err == nil || exitCode(err) != wantExit {
		t.Fatalf("exit = %d (err=%v), want exit %d; stdout=%s", exitCode(err), err, wantExit, out)
	}
	var payload struct {
		Error     string `json:"error"`
		Code      string `json:"code"`
		Committed *bool  `json:"committed"`
	}
	if jerr := json.Unmarshal([]byte(out), &payload); jerr != nil {
		t.Fatalf("invalid JSON error: %v\n%s", jerr, out)
	}
	if payload.Code != wantCode {
		t.Errorf("code = %q, want %q (error=%q)", payload.Code, wantCode, payload.Error)
	}
	if wantExit != 1 && (payload.Committed == nil || *payload.Committed) {
		t.Errorf("committed = %v, want false", payload.Committed)
	}
	return payload.Error
}

func TestBotTodoStartKillSwitch(t *testing.T) {
	// Default off (no bot_todo_start_enabled) blocks both show and start.
	h := newBotStartHarness(t, `
[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
`)
	id := h.addCard(todo.Item{Text: "Task 1", On: todo.Boss, Details: "d"})
	fakeHash := strings.Repeat("a", 64)

	out, _, err := execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef")
	decodeBotErrCode(t, out, err, 3, botErrDisabled)

	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", fakeHash, "--quote", "Zacznij #1", "--request-id", "r1")
	decodeBotErrCode(t, out, err, 3, botErrDisabled)

	// The switch on, but not the project's: refused, named
	withConfig(t, "bot_todo_start_enabled = true\n[[project]]\nname = \"dev\"\npath = \"/tmp/dev\"\nbot_todo = true\n")
	for _, args := range [][]string{{"show", "dev", strconv.Itoa(id), "--by", "Szef"}, {"start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", fakeHash, "--quote", "go", "--request-id", "r0"}} {
		out, _, err := execute(t, "", append([]string{"bot", "todo"}, args...)...)
		if got := decodeBotErrCode(t, out, err, 3, botErrForbiddenProject); !strings.Contains(got, `bot_todo_start is off for project "dev"`) {
			t.Errorf("%s: %q", args[0], got)
		}
	}

	// Explicitly false also blocks both.
	withConfig(t, `bot_todo_start_enabled = false
[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
`)
	out, _, err = execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef")
	decodeBotErrCode(t, out, err, 3, botErrDisabled)
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", fakeHash, "--quote", "Zacznij #1", "--request-id", "r2")
	decodeBotErrCode(t, out, err, 3, botErrDisabled)
}

func TestBotTodoStartAnyBot(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Task 1", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)

	for i, by := range []string{"Planista", "Inny"} {
		n := strconv.Itoa(h.addCard(todo.Item{Text: "Task of " + by, On: todo.Boss, Details: "d"}))
		out, _, err := execute(t, "", "bot", "todo", "show", "dev", n, "--by", by)
		var shown botTodoShowOutput
		if err != nil || json.Unmarshal([]byte(out), &shown) != nil || !shown.Startable {
			t.Fatalf("show as %s: %v\n%s", by, err, out)
		}
		out, _, err = execute(t, "", "bot", "todo", "start", "dev", n, "--by", by, "--hash", shown.ContentHash, "--quote", "start", "--request-id", fmt.Sprintf("r-any-%d", i))
		var started botTodoStartOutput
		// The day's limit counts every bot's starts
		if err != nil || json.Unmarshal([]byte(out), &started) != nil || started.By != by || started.DailyUsed != i+1 {
			t.Fatalf("start as %s: %v\n%s", by, err, out)
		}
	}
	// Empty --by is exit 2.
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "", "--hash", sh.ContentHash, "--quote", "start", "--request-id", "r-empty")
	decodeBotErrCode(t, out, err, 2, "")
}

func TestBotTodoStartRefusedOtherProject(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	h.addCard(todo.Item{Text: "Task 1", On: todo.Boss, Details: "d"})
	fakeHash := strings.Repeat("a", 64)

	for _, proj := range []string{"other", "vitay", "manager", "boss-dev", "local_abc", "DEV"} {
		out, _, err := execute(t, "", "bot", "todo", "show", proj, "1", "--by", "Szef")
		decodeBotErrCode(t, out, err, 3, botErrForbiddenProject)

		out, _, err = execute(t, "", "bot", "todo", "start", proj, "1", "--by", "Szef", "--hash", fakeHash, "--quote", "start", "--request-id", "r-"+proj)
		decodeBotErrCode(t, out, err, 3, botErrForbiddenProject)
	}
}

func TestBotTodoStartRefusedDevAgentAndTodoStartBlocked(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Task 1", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)

	envCases := []struct {
		name string
		env  map[string]string
	}{
		{"no bot marker", map[string]string{}},
		{"DEV_AGENT=claude with OPENBOT", map[string]string{agent.OpenBotMarkerEnv: "1", agent.MarkerEnv: agent.Claude}},
		{"DEV_AGENT=codex with OPENBOT", map[string]string{agent.OpenBotMarkerEnv: "1", agent.MarkerEnv: agent.Codex}},
		{"DEV_AGENT=agy with OPENBOT", map[string]string{agent.OpenBotMarkerEnv: "1", agent.MarkerEnv: agent.Agy}},
		{"DEV_BOSS_VERSION with OPENBOT", map[string]string{agent.OpenBotMarkerEnv: "1", agent.VersionEnv: "v0.142.0"}},
		{"CLAUDECODE with DEV_BOT_PROCESS", map[string]string{agent.BotMarkerEnv: "1", "CLAUDECODE": "1"}},
		{"dev tmux pane with forged OPENBOT", map[string]string{agent.OpenBotMarkerEnv: "1", "TMUX_PANE": "%1"}},
	}
	for _, tc := range envCases {
		t.Run(tc.name, func(t *testing.T) {
			clearBotCallerEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			out, _, err := execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef")
			decodeBotErrCode(t, out, err, 3, botErrForbiddenCaller)

			out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-agent")
			decodeBotErrCode(t, out, err, 3, botErrForbiddenCaller)
		})
	}

	// DEV_CODEX_MANAGER is refused at root PersistentPreRunE (before botWriteCallerErr) even with OPENBOT_AGENT_PROCESS.
	t.Run("DEV_CODEX_MANAGER with OPENBOT", func(t *testing.T) {
		clearBotCallerEnv(t)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		t.Setenv(agent.CodexManagerEnv, "1")
		if _, _, err := execute(t, "", "bot", "todo", "show", "dev", strconv.Itoa(id), "--by", "Szef"); err == nil {
			t.Fatal("expected refusal under DEV_CODEX_MANAGER for show")
		}
		if _, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "req-cm"); err == nil {
			t.Fatal("expected refusal under DEV_CODEX_MANAGER for start")
		}
	})

	// OpenBot with CLAUDECODE=1 (Claude bot in OpenBot, outside dev) IS allowed!
	t.Run("OpenBot Claude bot allowed", func(t *testing.T) {
		clearBotCallerEnv(t)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		t.Setenv("CLAUDECODE", "1")
		got := h.showCard(id)
		if got.ID != id {
			t.Fatalf("got id %d, want %d", got.ID, id)
		}
	})

	// dev todo start MUST stay blocked for bots and dev agents.
	t.Run("TestTodoStartStillBlockedForBot", func(t *testing.T) {
		clearBotCallerEnv(t)
		t.Setenv(agent.OpenBotMarkerEnv, "1")
		_, _, err := execute(t, "", "todo", "start", "boss-dev", strconv.Itoa(id), "--question", "Task 1")
		if err == nil || exitCode(err) != 3 {
			t.Fatalf("dev todo start under OPENBOT: err=%v (exit=%d), want exit 3", err, exitCode(err))
		}
		clearBotCallerEnv(t)
		t.Setenv(agent.MarkerEnv, agent.Claude)
		_, _, err = execute(t, "", "todo", "start", "boss-dev", strconv.Itoa(id), "--question", "Task 1")
		if err == nil || !strings.Contains(err.Error(), "refused in an agent's session") {
			t.Fatalf("dev todo start under DEV_AGENT: err=%v, want refused in agent's session", err)
		}
	})
}

func TestBotTodoStartBadIDAndFlags(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Task 1", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)

	badArgs := [][]string{
		{"bot", "todo", "show", "dev", "0", "--by", "Szef"},
		{"bot", "todo", "show", "dev", "-1", "--by", "Szef"},
		{"bot", "todo", "show", "dev", "abc", "--by", "Szef"},
		{"bot", "todo", "start", "dev", "0", "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "r1"},
		{"bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", "not-hex", "--quote", "go", "--request-id", "r1"},
		{"bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "   ", "--request-id", "r1"},
		{"bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", strings.Repeat("a", 1001), "--request-id", "r1"},
		{"bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "bad id/!"},
	}
	for _, argv := range badArgs {
		out, _, err := execute(t, "", argv...)
		decodeBotErrCode(t, out, err, 2, "")
	}

	// Empty --quote, missing --quote, control chars, and --quote - stdin validation.
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--request-id", "r-noquote")
	decodeBotErrCode(t, out, err, 2, "")
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "bad\x07bell", "--request-id", "r-ctrl")
	decodeBotErrCode(t, out, err, 2, "")
	out, _, err = execute(t, "   \n", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "-", "--request-id", "r-stdin-empty")
	decodeBotErrCode(t, out, err, 2, "")

	// Nonexistent card -> exit 3, not_found.
	out, _, err = execute(t, "", "bot", "todo", "show", "dev", "999", "--by", "Szef")
	decodeBotErrCode(t, out, err, 3, botErrNotFound)
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", "999", "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "r-missing")
	decodeBotErrCode(t, out, err, 3, botErrNotFound)

	// --quote - reads verbatim order from stdin and commits cleanly.
	out, _, err = execute(t, "Zacznij kartę ze stdin", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "-", "--request-id", "r-stdin-ok")
	if err != nil {
		t.Fatalf("--quote - failed: %v\n%s", err, out)
	}
	entries, err := todo.ReadBotStarts()
	if err != nil || len(entries) != 1 || entries[0].Quote != "Zacznij kartę ze stdin" {
		t.Fatalf("stdin quote history = %+v, err=%v", entries, err)
	}
}

func TestBotTodoStartRefusedAskAndHandOn(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	askID := h.addCard(todo.Item{Text: "Deploy now?", Options: []string{"Yes", "No"}, Details: "d"})
	handOnID := h.addCard(todo.Item{
		Text:    "Hand on to boss-dev?",
		Options: []string{"Hand it on", "Drop it"},
		HandOn:  &todo.HandOnSpec{TargetBoss: "boss-dev", Brief: "b", BriefSHA256: strings.Repeat("b", 64), Revision: 1},
	})
	clearID := h.addCard(todo.Item{Text: "Clear manager?", ClearOffer: true})

	for _, tc := range []struct {
		name     string
		id       int
		wantCode string
		isAsk    bool
		isHandOn bool
	}{
		{"ask", askID, botErrIsAsk, true, false},
		{"hand_on", handOnID, botErrIsHandOn, true, true},
		{"clear_offer", clearID, botErrIsAsk, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := h.showCard(tc.id)
			if sh.Startable {
				t.Errorf("%s: show.Startable = true, want false", tc.name)
			}
			if sh.IsAsk != tc.isAsk || sh.IsHandOn != tc.isHandOn {
				t.Errorf("%s: is_ask=%v is_hand_on=%v, want %v %v", tc.name, sh.IsAsk, sh.IsHandOn, tc.isAsk, tc.isHandOn)
			}
			out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(tc.id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "r-"+tc.name)
			decodeBotErrCode(t, out, err, 3, tc.wantCode)
		})
	}
}

func TestBotTodoStartContentChanged(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Cache", On: todo.Boss, Details: "original"})
	sh := h.showCard(id)

	// Edit details via Replace after show -> start with old hash must fail with content_changed.
	if err := h.store().Replace(id, todo.Item{Details: "edited scope"}, h.now); err != nil {
		t.Fatal(err)
	}
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "r-chg-1")
	decodeBotErrCode(t, out, err, 3, botErrContentChanged)

	// Re-read, then edit via SetContext (which does NOT change Added) -> must still fail with content_changed.
	sh = h.showCard(id)
	if err := h.store().SetContext(id, "Cache", []string{"new constraint"}, h.now); err != nil {
		t.Fatal(err)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "r-chg-2")
	decodeBotErrCode(t, out, err, 3, botErrContentChanged)
}

func TestBotTodoStartDoneCard(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id1 := h.addCard(todo.Item{Text: "Done by boss", On: todo.Boss, Details: "d"})
	sh1 := h.showCard(id1)
	if err := h.store().Done([]int{id1}, h.now); err != nil {
		t.Fatal(err)
	}
	got1 := h.showCard(id1)
	if got1.State != "done" || got1.WorkPhase != "done" || got1.Startable {
		t.Errorf("show done card: state=%q phase=%q startable=%v", got1.State, got1.WorkPhase, got1.Startable)
	}
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id1), "--by", "Szef", "--hash", sh1.ContentHash, "--quote", "go", "--request-id", "r-done-1")
	decodeBotErrCode(t, out, err, 3, botErrDone)

	// Closed by bot -> state closed_by_bot, start refused with done.
	id2 := h.addCard(todo.Item{Text: "Closed by bot", On: todo.Boss, Details: "d"})
	sh2 := h.showCard(id2)
	l2, err := h.store().Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	var raw2 todo.Shown
	for _, it := range l2.Items {
		if it.ID == id2 {
			raw2 = it
		}
	}
	if err := h.store().DoneBot(raw2, todo.BotClose{Text: "Closed by bot", By: todo.Origin{Kind: "bot", Name: "Czyściciel"}, Reason: "stale now"}, h.now); err != nil {
		t.Fatal(err)
	}
	got2 := h.showCard(id2)
	if got2.State != "closed_by_bot" || got2.WorkPhase != "done" || got2.Startable {
		t.Errorf("show closed_by_bot: state=%q phase=%q startable=%v", got2.State, got2.WorkPhase, got2.Startable)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id2), "--by", "Szef", "--hash", sh2.ContentHash, "--quote", "go", "--request-id", "r-done-2")
	decodeBotErrCode(t, out, err, 3, botErrDone)
}

func TestBotTodoStartAlreadyStartedAndNonTodoAndWorkPhase(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	h.sessions["dev-worker"] = &fakeTmuxSession{
		name:       "dev-worker",
		id:         "$2",
		created:    "1700000010",
		paneID:     "%2",
		startedBy:  "$1",
		agentState: agent.Working,
		agentCmd:   "claude",
		paneCmd:    "claude",
	}

	// Waiting on a person -> not_startable.
	waitID := h.addCard(todo.Item{Text: "Wait for Anna", On: "Anna", Details: "d"})
	wsh := h.showCard(waitID)
	if wsh.Startable {
		t.Fatalf("waiting card should not be startable")
	}
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(waitID), "--by", "Szef", "--hash", wsh.ContentHash, "--quote", "go", "--request-id", "r-wait")
	decodeBotErrCode(t, out, err, 3, botErrNotStartable)

	// Live worker -> work_phase=work_began, not_startable.
	liveID := h.addCard(todo.Item{Text: "Active work", On: "dev-worker", Session: &todo.Session{ID: "$2", Name: "dev-worker"}})
	lsh := h.showCard(liveID)
	if lsh.WorkPhase != "work_began" || lsh.Startable {
		t.Fatalf("live worker card: phase=%q startable=%v", lsh.WorkPhase, lsh.Startable)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(liveID), "--by", "Szef", "--hash", lsh.ContentHash, "--quote", "go", "--request-id", "r-live")
	decodeBotErrCode(t, out, err, 3, botErrNotStartable)

	// Full work_phase lifecycle: not_started -> passed_on -> start_late -> late retry -> work_began (doing) -> done.
	cardID := h.addCard(todo.Item{Text: "Lifecycle card", On: todo.Boss, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Planista"}})
	sh := h.showCard(cardID)
	if sh.WorkPhase != "not_started" || !sh.Startable || sh.AddedBy != "bot:Planista" {
		t.Fatalf("initial show: %+v", sh)
	}

	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(cardID), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "Zacznij #"+strconv.Itoa(cardID), "--request-id", "r-life-1")
	if err != nil {
		t.Fatalf("start failed: %v\n%s", err, out)
	}
	var startResp botTodoStartOutput
	if err := json.Unmarshal([]byte(out), &startResp); err != nil {
		t.Fatal(err)
	}
	if startResp.WorkPhase != "passed_on" || startResp.AddedBy != "bot:Planista" || startResp.DailyUsed != 1 || !startResp.Notified || !startResp.Committed || startResp.Again {
		t.Fatalf("unexpected start response: %+v", startResp)
	}

	// Second start under 10m with new request-id -> already_started.
	shAfter := h.showCard(cardID)
	if shAfter.WorkPhase != "passed_on" || shAfter.StartLate || shAfter.Startable {
		t.Fatalf("show after start: phase=%q late=%v startable=%v", shAfter.WorkPhase, shAfter.StartLate, shAfter.Startable)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(cardID), "--by", "Szef", "--hash", sh.ContentHash, "--quote", "again", "--request-id", "r-life-dup")
	decodeBotErrCode(t, out, err, 3, botErrAlreadyStarted)

	// After 10m -> start_late=true, startable=true, new request-id succeeds and counts as 2/5.
	h.mu.Lock()
	h.now = h.now.Add(todo.StartLate + time.Minute)
	h.mu.Unlock()
	shLate := h.showCard(cardID)
	if shLate.WorkPhase != "passed_on" || !shLate.StartLate || !shLate.Startable {
		t.Fatalf("show when late: phase=%q late=%v startable=%v", shLate.WorkPhase, shLate.StartLate, shLate.Startable)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(cardID), "--by", "Szef", "--hash", shLate.ContentHash, "--quote", "Ponów start", "--request-id", "r-life-2")
	if err != nil {
		t.Fatalf("late start retry failed: %v\n%s", err, out)
	}
	var lateResp botTodoStartOutput
	if err := json.Unmarshal([]byte(out), &lateResp); err != nil {
		t.Fatal(err)
	}
	if lateResp.DailyUsed != 2 {
		t.Errorf("late retry daily_used = %d, want 2", lateResp.DailyUsed)
	}

	// Boss takes it up via Doing -> work_phase=work_began and CLI bot todo start refuses as not_startable.
	if _, err := h.store().SetDoing(cardID, "", false, nil, &todo.Doing{Text: "working on it", At: h.now.Unix()}, h.now); err != nil {
		t.Fatal(err)
	}
	shDoing := h.showCard(cardID)
	if shDoing.WorkPhase != "work_began" || shDoing.Startable {
		t.Fatalf("show doing: phase=%q startable=%v", shDoing.WorkPhase, shDoing.Startable)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(cardID),
		"--by", "Szef", "--hash", shDoing.ContentHash, "--quote", "go doing", "--request-id", "r-doing-refuse")
	decodeBotErrCode(t, out, err, 3, botErrNotStartable)
}

func TestBotTodoStartBotAddedCardsAndNotificationAndHistory(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)

	// Cards added by Planista, by Szef, and by user/boss (nil Origin) all start cleanly (decision #1194).
	idPlanista := h.addCard(todo.Item{Text: "Planista task", On: todo.Boss, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Planista"}})
	idSzef := h.addCard(todo.Item{Text: "Szef task", On: todo.Boss, Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Szef"}})
	idUser := h.addCard(todo.Item{Text: "User task", On: todo.Boss, Details: "d"})

	for i, tc := range []struct {
		id      int
		addedBy string
		quote   string
	}{
		{idPlanista, "bot:Planista", "Zacznij kartę Planisty"},
		{idSzef, "bot:Szef", "Zacznij kartę Szefa"},
		{idUser, "user/boss", "Zacznij kartę użytkownika"},
	} {
		sh := h.showCard(tc.id)
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(tc.id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", tc.quote, "--request-id", fmt.Sprintf("r-orig-%d", i+1))
		if err != nil {
			t.Fatalf("start #%d: %v\n%s", tc.id, err, out)
		}
		var resp botTodoStartOutput
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.AddedBy != tc.addedBy || !resp.Notified {
			t.Errorf("#%d: added_by=%q notified=%v, want %q true", tc.id, resp.AddedBy, resp.Notified, tc.addedBy)
		}
	}

	// Verify notifications recorded.
	if len(h.notices) != 3 {
		t.Fatalf("notices = %d, want 3", len(h.notices))
	}
	if h.notices[0].AddedBy != "bot:Planista" || h.notices[1].AddedBy != "bot:Szef" || h.notices[2].AddedBy != "user/boss" {
		t.Errorf("notice AddedBy values = %q, %q, %q", h.notices[0].AddedBy, h.notices[1].AddedBy, h.notices[2].AddedBy)
	}

	// Verify bot-starts.jsonl audit history and tally.jsonl.
	entries, err := todo.ReadBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("history entries = %d, want 3", len(entries))
	}
	if entries[0].Label != "start przez bota Szef, niepotwierdzony przez dev" ||
		entries[0].Quote != "Zacznij kartę Planisty" ||
		entries[0].AddedBy != "bot:Planista" ||
		entries[0].VerifiedByDev {
		t.Errorf("unexpected history entry[0]: %+v", entries[0])
	}
	evs, err := todo.ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	botStarted := 0
	for _, ev := range evs {
		if ev.Kind == todo.TallyBotStarted {
			botStarted++
		}
	}
	if botStarted != 3 {
		t.Errorf("tally bot-started count = %d, want 3", botStarted)
	}

	// Notifier error must NOT roll back the committed start.
	h.notifyFn = func(*tmux.Client, notify.BotStartNotice) (bool, error) {
		return false, errors.New("terminal-notifier missing")
	}
	idFailNotify := h.addCard(todo.Item{Text: "Notify fail task", On: todo.Boss, Details: "d"})
	sh := h.showCard(idFailNotify)
	out, stderr, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(idFailNotify),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", "r-notify-err")
	if err != nil {
		t.Fatalf("start should commit even when notifier fails: %v\n%s", err, out)
	}
	var resp botTodoStartOutput
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Committed || resp.Notified || !strings.Contains(stderr, "notification failed") {
		t.Errorf("notify fail response: committed=%v notified=%v stderr=%q", resp.Committed, resp.Notified, stderr)
	}
}

func TestBotTodoStartDailyLimitAndMidnightReset(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)

	for i := 1; i <= todo.BotStartDailyLimit; i++ {
		id := h.addCard(todo.Item{Text: fmt.Sprintf("Task %d", i), On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", fmt.Sprintf("r-cap-%d", i))
		if err != nil {
			t.Fatalf("start #%d failed: %v\n%s", i, err, out)
		}
		var resp botTodoStartOutput
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.DailyUsed != i || resp.DailyLimit != 5 {
			t.Errorf("start #%d: daily=%d/%d, want %d/5", i, resp.DailyUsed, resp.DailyLimit, i)
		}
	}

	// 6th start today is refused with daily_limit and zero side effects.
	id6 := h.addCard(todo.Item{Text: "Task 6", On: todo.Boss, Details: "d"})
	sh6 := h.showCard(id6)
	if sh6.Startable || sh6.DailyLimit.Remaining != 0 {
		t.Fatalf("show at cap: startable=%v remaining=%d", sh6.Startable, sh6.DailyLimit.Remaining)
	}
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id6),
		"--by", "Szef", "--hash", sh6.ContentHash, "--quote", "go 6", "--request-id", "r-cap-6")
	decodeBotErrCode(t, out, err, 3, botErrDailyLimit)

	// Advance past local midnight -> limit resets to 0/5 and #6 starts cleanly!
	h.mu.Lock()
	_, nextDay := todo.BotStartDayWindow(h.now)
	h.now = nextDay.Add(time.Minute)
	h.mu.Unlock()

	sh6Next := h.showCard(id6)
	if !sh6Next.Startable || sh6Next.DailyLimit.Used != 0 || sh6Next.DailyLimit.Remaining != 5 {
		t.Fatalf("show after midnight: startable=%v limit=%+v", sh6Next.Startable, sh6Next.DailyLimit)
	}
	out, _, err = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id6),
		"--by", "Szef", "--hash", sh6Next.ContentHash, "--quote", "go 6 next day", "--request-id", "r-cap-6-next")
	if err != nil {
		t.Fatalf("start after midnight failed: %v\n%s", err, out)
	}
	var resp botTodoStartOutput
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.DailyUsed != 1 {
		t.Errorf("after midnight daily_used = %d, want 1", resp.DailyUsed)
	}
}

func TestBotTodoStartIdempotentRetryAndCrashRecovery(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	id := h.addCard(todo.Item{Text: "Idempotent card", On: todo.Boss, Details: "d"})
	sh := h.showCard(id)

	// 1. First call commits once.
	out1, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "Zacznij", "--request-id", "req-idem-1")
	if err != nil {
		t.Fatalf("first start: %v\n%s", err, out1)
	}
	if len(h.notices) != 1 {
		t.Fatalf("notices after 1st = %d, want 1", len(h.notices))
	}

	// 2. Identical retry returns exit 0, again=true, zero extra notifications, zero extra daily count, zero extra notes.
	out2, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "Zacznij", "--request-id", "req-idem-1")
	if err != nil {
		t.Fatalf("retry start: %v\n%s", err, out2)
	}
	var resp2 botTodoStartOutput
	if err := json.Unmarshal([]byte(out2), &resp2); err != nil {
		t.Fatal(err)
	}
	if !resp2.Again || !resp2.Committed || resp2.Notified || resp2.DailyUsed != 1 {
		t.Fatalf("unexpected retry resp: %+v", resp2)
	}
	if len(h.notices) != 1 {
		t.Errorf("retry sent duplicate notification: %d", len(h.notices))
	}

	// 3. Same request-id with different quote -> exit 3, request_id_conflict.
	out3, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "Inny cytat", "--request-id", "req-idem-1")
	decodeBotErrCode(t, out3, err, 3, botErrRequestIDConflict)

	// 4. Crash recovery: simulate crash AFTER StartWith wrote card & pending_commit, BEFORE note delivery.
	crashID := h.addCard(todo.Item{Text: "Crash card", On: todo.Boss, Details: "d"})
	shCrash := h.showCard(crashID)
	reqCrash := "req-crash-1"
	s := h.store()
	l, err := s.Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	l.SetStatus(todo.Owner{Name: "boss-dev"})
	var placedCrash todo.Shown
	for _, it := range l.Items {
		if it.ID == crashID {
			placedCrash = it
		}
	}
	crashGen := todo.NewCardGen()
	if _, _, err := s.StartWith(placedCrash, todo.StartCheck{
		ContentHash: shCrash.ContentHash,
		Bot:         &todo.BotStartMeta{By: "Szef", Quote: "crash test", RequestID: reqCrash},
		AssignGen:   crashGen,
	}, "boss-dev", h.now); err != nil {
		t.Fatal(err)
	}
	bs, err := todo.OpenBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.WithLock(func(st *todo.BotStartState) error {
		return st.Put(todo.BotStartRecord{
			RequestID:   reqCrash,
			Fingerprint: todo.BotStartFingerprint("Szef", "dev", crashID, shCrash.ContentHash, "crash test"),
			Socket:      h.socket,
			Project:     "dev",
			Boss:        "boss-dev",
			ID:          crashID,
			CardGen:     crashGen,
			CardAdded:   placedCrash.Added,
			Title:       "Crash card",
			ContentHash: shCrash.ContentHash,
			By:          "Szef",
			Quote:       "crash test",
			StartedAt:   h.now.Unix(),
			Receiver:    "boss-dev",
			DeliveryID:  "bot-start:" + reqCrash,
			Delivery:    todo.BotStartDeliveryPendingCommit,
			Committed:   false,
			NoticeState: todo.BotStartNoticePending,
		})
	}); err != nil {
		t.Fatal(err)
	}
	// Retry with same --request-id must recover cleanly, deliver note once, and record history once.
	outRec, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(crashID),
		"--by", "Szef", "--hash", shCrash.ContentHash, "--quote", "crash test", "--request-id", reqCrash)
	if err != nil {
		t.Fatalf("crash recovery failed: %v\n%s", err, outRec)
	}
	var recResp botTodoStartOutput
	if err := json.Unmarshal([]byte(outRec), &recResp); err != nil {
		t.Fatal(err)
	}
	if !recResp.Again || !recResp.Committed || recResp.Delivery != todo.BotStartDeliveryQueued {
		t.Fatalf("unexpected recovery resp: %+v", recResp)
	}
	taken, err := inbox.Taken(h.socket, "boss-dev", "bot-start:"+reqCrash)
	if err != nil || !taken {
		t.Fatalf("expected delivery taken after crash recovery: taken=%v err=%v", taken, err)
	}
	// Repeating again must NOT duplicate history or delivery.
	outRec2, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(crashID),
		"--by", "Szef", "--hash", shCrash.ContentHash, "--quote", "crash test", "--request-id", reqCrash)
	if err != nil {
		t.Fatalf("post-recovery retry failed: %v\n%s", err, outRec2)
	}
	entries, err := todo.ReadBotStarts()
	if err != nil {
		t.Fatal(err)
	}
	crashCount := 0
	for _, e := range entries {
		if e.RequestID == reqCrash {
			crashCount++
		}
	}
	if crashCount != 1 {
		t.Errorf("crash recovery history count = %d, want 1", crashCount)
	}
}

func TestBotTodoStartRacesPageStart(t *testing.T) {
	// Run multiple rounds racing pageStartWith vs runBotTodoStart on the real list file lock.
	for round := 0; round < 5; round++ {
		t.Run(fmt.Sprintf("round_%d", round), func(t *testing.T) {
			h := newBotStartHarness(t, botStartEnabledConfig)
			h.now = time.Now() // the page's Start reads the real clock
			id := h.addCard(todo.Item{Text: "Race card", On: todo.Boss, Details: "d"})
			sh := h.showCard(id)

			startGate := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)

			var pageErr error
			var botOut string
			var botErr error

			go func() {
				defer wg.Done()
				<-startGate
				_, pageErr = pageStartWith(todoTmux(), nil, "boss-dev", id, "Race card")
			}()
			go func() {
				defer wg.Done()
				<-startGate
				botOut, _, botErr = execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
					"--by", "Szef", "--hash", sh.ContentHash, "--quote", "race", "--request-id", fmt.Sprintf("r-race-%d", round))
			}()

			close(startGate)
			wg.Wait()

			pageWon := pageErr == nil
			botWon := botErr == nil
			if pageWon == botWon {
				t.Fatalf("exactly one must win: pageErr=%v, botErr=%v (botOut=%s)", pageErr, botErr, botOut)
			}
			if pageWon {
				decodeBotErrCode(t, botOut, botErr, 3, botErrAlreadyStarted)
				entries, err := todo.ReadBotStarts()
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Errorf("page won but bot-starts.jsonl has %d entries", len(entries))
				}
				evs, err := todo.ReadEvents()
				if err != nil {
					t.Fatal(err)
				}
				for _, ev := range evs {
					if ev.Kind == todo.TallyBotStarted {
						t.Errorf("page won but tally.jsonl has bot-started event: %+v", ev)
					}
				}
				if len(h.notices) != 0 {
					t.Errorf("page won but bot sent %d notifications", len(h.notices))
				}
			} else {
				var sr serve.Refused
				if !errors.As(pageErr, &sr) || sr.Code != http.StatusConflict {
					t.Errorf("bot won but pageErr = %v, want serve.Refused(409)", pageErr)
				}
			}
			// Exactly one start note must have been queued in boss-dev's inbox.
			box, err := inbox.Open(h.socket, "$1-1700000000")
			if err != nil {
				t.Fatal(err)
			}
			bt, err := box.TakeForPaste(h.now, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(bt.Notes) != 1 {
				t.Errorf("boss-dev inbox notes = %d, want exactly 1", len(bt.Notes))
			}
		})
	}
}

func TestBotTodoStartAdditionalSafetyAndRecovery(t *testing.T) {
	t.Run("reused aged-out request_id refused via unified bot-starts store", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		oldAt := h.now.Add(-40 * 24 * time.Hour).Unix()
		oldHash := strings.Repeat("b", 64)
		oldRec := todo.BotStartRecord{
			RequestID:   "aged-req-1",
			Fingerprint: todo.BotStartFingerprint("Szef", "dev", 1, oldHash, "old quote"),
			Socket:      h.socket,
			Project:     "dev",
			Boss:        "boss-dev",
			ID:          1,
			Title:       "Old card",
			ContentHash: oldHash,
			By:          "Szef",
			Quote:       "old quote",
			StartedAt:   oldAt,
			Receiver:    "boss-dev",
			DeliveryID:  "bot-start:aged-req-1",
			Delivery:    todo.BotStartDeliveryQueued,
			Committed:   true,
			NoticeState: todo.BotStartNoticeSent,
		}
		bs, err := todo.OpenBotStarts()
		if err != nil {
			t.Fatal(err)
		}
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			if err := st.AppendHistory(newBotStartHistoryEntry(oldRec)); err != nil {
				return err
			}
			return st.Put(oldRec)
		}); err != nil {
			t.Fatal(err)
		}
		id := h.addCard(todo.Item{Text: "New card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "reuse old id", "--request-id", "aged-req-1")
		decodeBotErrCode(t, out, err, 3, botErrRequestIDConflict)
	})

	t.Run("closed boss done card reports done, not no_receiver", func(t *testing.T) {
		h := newBotStartHarness(t, `bot_todo_start_enabled = true
manager_auto_start = false

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
`)
		id := h.addCard(todo.Item{Text: "Done closed card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		if err := h.store().Done([]int{id}, h.now); err != nil {
			t.Fatal(err)
		}
		delete(h.sessions, "boss-dev")
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "start done", "--request-id", "req-closed-done")
		msg := decodeBotErrCode(t, out, err, 3, botErrDone)
		if !strings.Contains(msg, "already done") {
			t.Errorf("error = %q, want clear already done message", msg)
		}
	})

	t.Run("closed boss with no tmux server running and manager_auto_start commits pending", func(t *testing.T) {
		h := newBotStartHarness(t, `bot_todo_start_enabled = true
manager_auto_start = true

[[project]]
name = "dev"
path = "/tmp/dev"
bot_todo_start = true
`)
		t.Setenv("DEV_MANAGER_AUTO_START", "1")
		id := h.addCard(todo.Item{Text: "No tmux server card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		h.mu.Lock()
		h.serverUp = false
		h.mu.Unlock()
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "start offline", "--request-id", "req-noserver-1")
		if err != nil {
			t.Fatalf("no-server start failed: %v\n%s", err, out)
		}
		var resp botTodoStartOutput
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Delivery != todo.BotStartDeliveryPending || !resp.BossClosed || !resp.Committed {
			t.Fatalf("unexpected no-server resp: %+v", resp)
		}
		hasPending, err := inbox.HasPendingDelivery(h.socket, inbox.Manager, "bot-start:req-noserver-1")
		if err != nil || !hasPending {
			t.Fatalf("expected pending note in manager queue: hasPending=%v err=%v", hasPending, err)
		}
	})

	t.Run("delivery failure rolls back via Unstart with zero history, tally, or limit consumed", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Delivery fail card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		// Break inbox delivery ledger by creating a directory where the deliveries JSON file lives.
		delivDir := filepath.Join(h.stateDir, "dev", "inbox")
		// Trigger delivery failure by corrupting deliveries file for boss-dev.
		// First find the exact deliveries path by writing invalid JSON to every possible deliveries file via a pre-seeded box.
		// Even simpler: point boss-dev's session_id to an invalid path segment containing "/" so inbox.Open fails during DeliverOnce!
		h.mu.Lock()
		h.sessions["boss-dev"].id = "$1"
		h.mu.Unlock()
		// Corrupt the boss deliveries ledger so DeliverOnce fails closed before queueing.
		// Call inbox.DeliverOnce once with an unrelated ID to discover the exact file path, then corrupt it.
		_, _, _ = inbox.DeliverOnce(h.socket, "boss-dev", "$1-1700000000", "probe-id", func() (inbox.Fate, error) {
			return inbox.Fate{Queued: true}, nil
		})
		matches, err := filepath.Glob(filepath.Join(h.stateDir, "dev", "inbox", "*deliveries*.json"))
		if err != nil || len(matches) == 0 {
			matches, _ = filepath.Glob(filepath.Join(h.stateDir, "dev", "*", "*deliver*.json"))
		}
		if len(matches) == 0 {
			t.Fatalf("could not locate deliveries ledger under %s", delivDir)
		}
		if err := os.WriteFile(matches[0], []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}

		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "fail delivery", "--request-id", "req-fail-deliv")
		if err == nil || exitCode(err) != 1 {
			t.Fatalf("expected exit 1 on delivery failure, got err=%v out=%s", err, out)
		}
		if !strings.Contains(out, `"committed":false`) {
			t.Fatalf("expected committed:false after clean Unstart rollback, got %s", out)
		}
		// Card must be unstarted, zero history, zero tally, zero notifications!
		l, err := h.store().Read(h.now)
		if err != nil {
			t.Fatal(err)
		}
		if l.Items[0].Started != nil {
			t.Errorf("card still marked Started after rollback: %+v", l.Items[0].Started)
		}
		entries, err := todo.ReadBotStarts()
		if err != nil || len(entries) != 0 {
			t.Errorf("history after rollback = %d (err=%v), want 0", len(entries), err)
		}
		evs, err := todo.ReadEvents()
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if ev.Kind == todo.TallyBotStarted {
				t.Errorf("tally has bot-started after rollback: %+v", ev)
			}
		}
		if len(h.notices) != 0 {
			t.Errorf("notices after rollback = %d, want 0", len(h.notices))
		}
	})

	t.Run("failed record whose card was ticked done never fabricates ghost start note", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		added, err := h.store().AddBot(todo.Item{Text: "Done before recovery", Details: "d", Origin: &todo.Origin{Kind: "bot", Name: "Planista"}}, h.now)
		if err != nil {
			t.Fatal(err)
		}
		id, uid := added.ID, added.UID
		sh := h.showCard(id)
		if err := h.store().Done([]int{id}, h.now); err != nil {
			t.Fatal(err)
		}
		bs, err := todo.OpenBotStarts()
		if err != nil {
			t.Fatal(err)
		}
		reqID := "req-ghost-1"
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			return st.Put(todo.BotStartRecord{
				RequestID:   reqID,
				Fingerprint: todo.BotStartFingerprint("Szef", "dev", id, sh.ContentHash, "go"),
				Socket:      h.socket,
				Project:     "dev",
				Boss:        "boss-dev",
				ID:          id,
				UID:         uid,
				Title:       "Done before recovery",
				ContentHash: sh.ContentHash,
				By:          "Szef",
				Quote:       "go",
				StartedAt:   h.now.Unix(),
				Receiver:    "boss-dev",
				DeliveryID:  "bot-start:" + reqID,
				Delivery:    todo.BotStartDeliveryFailed,
				Committed:   true,
				NoticeState: todo.BotStartNoticePending,
			})
		}); err != nil {
			t.Fatal(err)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go", "--request-id", reqID)
		decodeBotErrCode(t, out, err, 3, botErrDone)
		if len(h.notices) != 0 {
			t.Errorf("ghost recovery sent notification")
		}
		entries, err := todo.ReadBotStarts()
		if err != nil || len(entries) != 0 {
			t.Errorf("ghost recovery wrote history: %+v", entries)
		}
	})

	t.Run("crash after DeliverOnce recovers without duplicate delivery", func(t *testing.T) {
		h := newBotStartHarness(t, botStartEnabledConfig)
		id := h.addCard(todo.Item{Text: "Taken card", On: todo.Boss, Details: "d"})
		sh := h.showCard(id)
		reqID := "req-taken-1"
		deliveryID := "bot-start:" + reqID
		// Simulate DeliverOnce already succeeded to boss-dev before crash.
		_, _, err := inbox.DeliverOnce(h.socket, "boss-dev", "$1-1700000000", deliveryID, func() (inbox.Fate, error) {
			return inbox.Fate{Queued: true}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		bs, err := todo.OpenBotStarts()
		if err != nil {
			t.Fatal(err)
		}
		if err := bs.WithLock(func(st *todo.BotStartState) error {
			return st.Put(todo.BotStartRecord{
				RequestID:   reqID,
				Fingerprint: todo.BotStartFingerprint("Szef", "dev", id, sh.ContentHash, "go taken"),
				Socket:      h.socket,
				Project:     "dev",
				Boss:        "boss-dev",
				ID:          id,
				Title:       "Taken card",
				ContentHash: sh.ContentHash,
				By:          "Szef",
				Quote:       "go taken",
				StartedAt:   h.now.Unix(),
				Receiver:    "manager", // stale receiver on disk; cross-receiver Taken check finds it on boss-dev!
				DeliveryID:  deliveryID,
				Delivery:    todo.BotStartDeliveryPendingCommit,
				Committed:   false,
				NoticeState: todo.BotStartNoticePending,
			})
		}); err != nil {
			t.Fatal(err)
		}
		out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
			"--by", "Szef", "--hash", sh.ContentHash, "--quote", "go taken", "--request-id", reqID)
		if err != nil {
			t.Fatalf("taken recovery failed: %v\n%s", err, out)
		}
		var resp botTodoStartOutput
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatal(err)
		}
		if !resp.Again || !resp.Committed || resp.Receiver != "boss-dev" {
			t.Fatalf("unexpected taken recovery resp: %+v", resp)
		}
	})
}

func TestAskStartsPreservesBotStartMetaOnBossReopen(t *testing.T) {
	h := newBotStartHarness(t, botStartEnabledConfig)
	// Start with boss-dev closed and manager open.
	delete(h.sessions, "boss-dev")
	h.sessions["manager"] = &fakeTmuxSession{
		name:       "manager",
		id:         "$10",
		created:    "1700000100",
		paneID:     "%10",
		herd:       "1",
		agentState: agent.Working,
		agentCmd:   "claude",
		paneCmd:    "claude",
	}
	id := h.addCard(todo.Item{
		Text:    "Reopen me",
		On:      todo.Boss,
		Details: "Stan: Zaparkowane.",
		Origin:  &todo.Origin{Kind: "bot", Name: "Planista"},
	})
	sh := h.showCard(id)
	out, _, err := execute(t, "", "bot", "todo", "start", "dev", strconv.Itoa(id),
		"--by", "Szef", "--hash", sh.ContentHash, "--quote", "Otwórz bossa i zacznij #1", "--request-id", "req-reopen-1")
	if err != nil {
		t.Fatalf("closed boss start failed: %v\n%s", err, out)
	}

	// Now boss-dev reopens and askStarts runs!
	h.mu.Lock()
	h.sessions["boss-dev"] = &fakeTmuxSession{
		name:       "boss-dev",
		id:         "$11",
		created:    "1700000200",
		paneID:     "%11",
		herd:       "1",
		agentState: agent.Working,
		agentCmd:   "claude",
		paneCmd:    "claude",
	}
	h.mu.Unlock()

	if err := askStarts(todoTmux(), "boss-dev", nil); err != nil {
		t.Fatalf("askStarts failed: %v", err)
	}

	// Verify item Started moved to boss-dev while preserving By, Via, Quote, RequestID.
	l, err := h.store().Read(h.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Items) != 1 || l.Items[0].Started == nil {
		t.Fatalf("expected started item after askStarts: %+v", l.Items)
	}
	st := l.Items[0].Started
	if st.To != "boss-dev" || st.By != "Szef" || st.Via != todo.ViaBot || st.Quote != "Otwórz bossa i zacznij #1" || st.RequestID != "req-reopen-1" {
		t.Fatalf("askStarts lost bot start metadata: %+v", st)
	}

	// Verify boss-dev's inbox received the bot-start note with scope warning and quote!
	box, err := inbox.Open(h.socket, "$11-1700000200")
	if err != nil {
		t.Fatal(err)
	}
	bt, err := box.TakeForPaste(h.now, false)
	if err != nil {
		t.Fatal(err)
	}
	got := bt.String()
	for _, want := range []string{
		`via bot "Szef" (unverified by dev; card added by "bot:Planista"; user quote: "Otwórz bossa i zacznij #1")`,
		"start for this card's scope only — cost, new scope, merges, sends, permissions and a contract before a large feature stay separate user decisions",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("boss-dev inbox after askStarts missing %q:\n%s", want, got)
		}
	}
}
