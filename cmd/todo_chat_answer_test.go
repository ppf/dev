package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ppf/dev/internal/config"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func TestTodoAnswerChatHelpAndFlags(t *testing.T) {
	boss := ""
	c := newTodoAnswerCmd(&boss)
	if c.Flags().Lookup("chat") == nil {
		t.Fatal("dev todo answer missing --chat flag")
	}
	for _, want := range []string{
		"--chat '<their words>' --via manager",
		"typed/page/suggestion",
		"refused on agy/codex",
		"affirmative --type",
		"hand-on cards",
		"permission prompts",
		"dev agent handoffs",
	} {
		if !strings.Contains(c.Long, want) {
			t.Errorf("todo answer help missing %q", want)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"without --via", []string{"todo", "answer", "boss-a", "1", "Merge", "--question", "Merge?", "--chat", "Merge"}, "needs --via manager"},
		{"with --recommended", []string{"todo", "answer", "boss-a", "1", "Merge", "--via", "manager", "--recommended", "--question", "Merge?", "--chat", "Merge"}, "cannot be combined"},
		{"without --question", []string{"todo", "answer", "boss-a", "1", "Merge", "--via", "manager", "--chat", "Merge"}, "--chat needs --question"},
		{"numeric option", []string{"todo", "answer", "boss-a", "1", "1", "--via", "manager", "--question", "Merge?", "--chat", "Merge"}, "not an option number"},
		{"with --hand-on-rev", []string{"todo", "answer", "boss-a", "1", "Merge", "--via", "manager", "--question", "Merge?", "--chat", "Merge", "--hand-on-rev", "1"}, "cannot answer a hand-on card"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := execute(t, "", tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("args %v: got %v, want %q", tc.args, err, tc.want)
			}
		})
	}
}

type chatTestEnv struct {
	t                *testing.T
	sock             string
	transcript       string
	convID           string
	managerAgentCmd  string
	managerBossAgent string
	managerSessID    string
	managerCreated   string
	onListSessions   func()
	client           *tmux.Client
}

func newChatTestEnv(t *testing.T) *chatTestEnv {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("DEV_AGENT", "")
	env := &chatTestEnv{
		t:               t,
		sock:            filepath.Join(t.TempDir(), "tmux.sock"),
		transcript:      filepath.Join(t.TempDir(), "manager.jsonl"),
		convID:          "sess-1",
		managerAgentCmd: "claude",
		managerSessID:   "$1",
		managerCreated:  "1700000000",
	}
	type fakeSess struct {
		pane, id, name string
	}
	formatFields := func(fmtStr string, m map[string]string) string {
		parts := strings.Split(fmtStr, tmux.Sep)
		if len(parts) > 1 && parts[len(parts)-1] == "" {
			parts = parts[:len(parts)-1]
		}
		vals := make([]string, len(parts))
		for i, p := range parts {
			vals[i] = m[p]
		}
		return tmux.FormatRow(vals...)
	}
	sessions := func() []fakeSess {
		return []fakeSess{
			{"%1", env.managerSessID, "manager"},
			{"%2", "$2", "boss-vitay"},
			{"%3", "$3", "boss-dev"},
		}
	}
	env.client = tmux.NewFake(func(args []string) (string, error) {
		all := sessions()
		switch args[0] {
		case "has-session":
			return "", nil
		case "list-sessions":
			if env.onListSessions != nil {
				env.onListSessions()
			}
			fmtStr := args[len(args)-1]
			var rows []string
			for _, s := range all {
				rows = append(rows, formatFields(fmtStr, map[string]string{
					"#{session_name}": s.name,
					"#{session_id}":   s.id,
					"#{@dev_herd}":    "1",
				}))
			}
			return strings.Join(rows, ""), nil
		case "list-panes":
			fmtStr := args[len(args)-1]
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			var rows []string
			for _, s := range all {
				if target != "" && !strings.Contains(target, s.name) && target != s.pane {
					continue
				}
				cmdName := "claude"
				if s.name == "manager" {
					cmdName = env.managerAgentCmd
				}
				rows = append(rows, formatFields(fmtStr, map[string]string{
					"#{pane_id}":              s.pane,
					"#{session_name}":         s.name,
					"#{session_id}":           s.id,
					"#{window_index}":         "1",
					"#{pane_current_command}": cmdName,
					"#{@agent_cmd}":           cmdName,
					"#{@agent_state}":         "working",
					"#{@dev_herd}":            "1",
					"#{@dev_boss_agent}":      env.managerBossAgent,
				}))
			}
			return strings.Join(rows, ""), nil
		case "display-message":
			fmtStr := args[len(args)-1]
			target := ""
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-t" {
					target = args[i+1]
				}
			}
			sel := all[0]
			for _, s := range all {
				if strings.Contains(target, s.name) || target == s.pane || target == s.id {
					sel = s
					break
				}
			}
			cmdName := "claude"
			bossAg := ""
			created := "1700000000"
			if sel.name == "manager" {
				cmdName = env.managerAgentCmd
				bossAg = env.managerBossAgent
				created = env.managerCreated
			}
			switch {
			case fmtStr == "#{socket_path}":
				return env.sock + "\n", nil
			case fmtStr == "#{pane_id}\t#{@dev_herd}":
				return sel.pane + "\t1\n", nil
			case strings.Contains(fmtStr, "@dev_boss_agent"):
				return sel.name + "\t" + bossAg + "\t" + cmdName + "\n", nil
			case strings.Contains(fmtStr, "@agent_transcript"):
				return env.transcript + "\x1f" + env.convID + "\x1f" + cmdName + "\x1f" + cmdName + "\x1f\x1f\n", nil
			case strings.Contains(fmtStr, tmux.Sep):
				return formatFields(fmtStr, map[string]string{
					"#{session_id}":           sel.id,
					"#{session_created}":      created,
					"#{session_name}":         sel.name,
					"#{@dev_herd}":            "1",
					"#{@dev_boss_inbox}":      "",
					"#{socket_path}":          env.sock,
					"#{pane_id}":              sel.pane,
					"#{pane_current_command}": cmdName,
					"#{@agent_cmd}":           cmdName,
					"#{@agent_state}":         "working",
				}), nil
			default:
				return env.sock + "\n", nil
			}
		default:
			return "", nil
		}
	})
	return env
}

func (e *chatTestEnv) writeTranscript(lines ...string) {
	e.t.Helper()
	if err := os.WriteFile(e.transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *chatTestEnv) appendTranscript(line string) {
	e.t.Helper()
	f, err := os.OpenFile(e.transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		_ = f.Close()
		e.t.Fatal(err)
	}
	_ = f.Close()
}

func chatUserRow(uuid string, at time.Time, source, text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "user", "uuid": uuid, "timestamp": at.UTC().Format(time.RFC3339Nano),
		"origin": map[string]string{"kind": "human"}, "promptSource": source,
		"message": map[string]any{"content": text},
	})
	return string(b)
}

func chatAsstRow(at time.Time, text string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant", "uuid": "a1", "timestamp": at.UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"content": []map[string]string{{"type": "text", "text": text}}},
	})
	return string(b)
}

func TestAnswerFromChatEndToEnd(t *testing.T) {
	env := newChatTestEnv(t)
	c := env.client
	t0 := time.Now().Add(-2 * time.Minute)
	vitayStore, err := todo.ForPane(c, "%2")
	if err != nil {
		t.Fatal(err)
	}
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	mgrStore, err := todo.ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}

	qVitay := "Wysłać ten tekst?"
	idVitay, err := vitayStore.Add(todo.Item{Text: qVitay, Options: []string{"Ten tekst (Recommended)", "Popraw"}, Type: "people"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	qDev := "Merge PR #42?"
	idDev, err := devStore.Add(todo.Item{Text: qDev, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = mgrStore.Add(todo.Item{Text: "Dummy", Options: []string{"A", "B"}, Type: "local_check"}, t0)
	qMgr := "Wpisać wyjątek dla linków?"
	idMgr, err := mgrStore.Add(todo.Item{Text: qMgr, Options: []string{"Wpisz wyjątek w dev (Recommended)", "Zostaw"}, Type: "new_scope"}, t0)
	if err != nil {
		t.Fatal(err)
	}

	asstRow := chatAsstRow(t0.Add(30*time.Second), "Zamknąć kartę?")
	msgAt := t0.Add(time.Minute)

	// 1. Fail closed on agy manager.
	env.managerBossAgent = "agy"
	env.writeTranscript(asstRow, chatUserRow("u-agy", msgAt, "typed", "vitay #1 ten tekst, wyślij"))
	var out, errBuf bytes.Buffer
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay, qVitay, "Ten tekst", "ten tekst, wyślij"); err == nil || !strings.Contains(err.Error(), "unavailable on agy") {
		t.Fatalf("agy manager err = %v, want unavailable on agy", err)
	}
	env.managerBossAgent = ""

	// 2. Number collision without project name is refused (and does NOT spend the message).
	env.writeTranscript(asstRow, chatUserRow("u-col", msgAt, "typed", "#1 ten tekst, wyślij"))
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay, qVitay, "Ten tekst", "ten tekst, wyślij"); err == nil || !strings.Contains(err.Error(), "collides across lists") {
		t.Fatalf("collision err = %v, want collides across lists", err)
	}

	// 3. Authenticated /manager page message closes boss-vitay #1 and forwards ONLY the minimal verified quote (no same-clause or follow-up leak).
	pageText := "vitay #1 ten tekst, wyślij na skrzynkę ORLEN, private same-clause context. Unrelated secret-ops budget details."
	env.writeTranscript(asstRow, chatUserRow("u-page-1", msgAt, "typed", pageText))
	dev := inbox.PageDevice{ID: "phone-1", Label: "iPhone", ManagerScope: true}
	if _, _, err := inbox.BeginUserSendWithDevice(env.sock, "pmsg-1", env.convID, pageText, todo.ViaPage, dev, t0.Add(55*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(env.sock, "pmsg-1", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay, qVitay, "Ten tekst", "ten tekst, wyślij"); err != nil {
		t.Fatalf("authenticated page chat answer failed: %v (stderr: %s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "#1 answered (via page)") {
		t.Fatalf("stdout = %q, want #1 answered (via page)", out.String())
	}
	// Verify boss-vitay inbox note contains ONLY "ten tekst, wyślij", NOT private same-clause or follow-up text.
	vitayBox, err := inbox.Open(env.sock, "$2-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	bt, err := vitayBox.Take()
	if err != nil {
		t.Fatal(err)
	}
	if len(bt.Notes) != 1 || !strings.Contains(bt.Notes[0].Text, `via manager (page, "ten tekst, wyślij"): Ten tekst`) || strings.Contains(bt.Notes[0].Text, "private same-clause") || strings.Contains(bt.Notes[0].Text, "secret-ops") {
		t.Fatalf("boss-vitay note leaked unrelated chat text or missed minimal quote: %+v", bt.Notes)
	}

	// 4. Replay of the same page text on a brand-new transcript UUID is refused by ClaimPageUserSend.
	idVitay2, err := vitayStore.Add(todo.Item{Text: qVitay, Options: []string{"Ten tekst (Recommended)", "Popraw"}, Type: "people"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	pageText2 := "vitay #2 ten tekst, wyślij"
	env.writeTranscript(asstRow, chatUserRow("u-page-2", msgAt, "typed", pageText2))
	if _, _, err := inbox.BeginUserSendWithDevice(env.sock, "pmsg-2", env.convID, pageText2, todo.ViaPage, dev, t0.Add(55*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(env.sock, "pmsg-2", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay2, qVitay, "Ten tekst", "ten tekst, wyślij"); err != nil {
		t.Fatalf("second page answer failed: %v", err)
	}
	env.writeTranscript(asstRow, chatUserRow("u-page-2-replay", msgAt, "typed", pageText2))
	if _, err := vitayStore.Reopen(idVitay2, qVitay, t0.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay2, qVitay, "Ten tekst", "ten tekst, wyślij"); err == nil || !strings.Contains(err.Error(), "replay refused") {
		t.Fatalf("page replay err = %v, want replay refused", err)
	}

	// 5. Accepted suggestion closes boss-dev #1.
	env.writeTranscript(asstRow, chatUserRow("u-sugg-1", msgAt, "suggestion_accepted", "dev #1 Merge"))
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", idDev, qDev, "Merge", "Merge"); err != nil {
		t.Fatalf("suggestion chat answer failed: %v", err)
	}
	if !strings.Contains(out.String(), "#1 answered (via suggestion)") {
		t.Fatalf("stdout = %q, want #1 answered (via suggestion)", out.String())
	}

	// 6. Manager's own card #2 collides with reopened boss-vitay #2: bare "2 ..." refused, "manager #2 ..." closes it.
	env.writeTranscript(asstRow, chatUserRow("u-mgr-col", msgAt, "typed", "2 Wpisać wyjątek dla linków w dev - ale czy będzie duplikat?"))
	if err := answerFromChat(c, &out, &errBuf, "manager", idMgr, qMgr, "Wpisać wyjątek dla linków w dev", "Wpisać wyjątek dla linków w dev"); err == nil || !strings.Contains(err.Error(), "collides across lists") {
		t.Fatalf("manager #2 collision err = %v, want collides across lists", err)
	}
	customText := "manager #2 Wpisać wyjątek dla linków w dev - ale czy będzie duplikat?"
	env.writeTranscript(asstRow, chatUserRow("u-mgr-1", msgAt, "typed", customText))
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "manager", idMgr, qMgr, "Wpisać wyjątek dla linków w dev", "Wpisać wyjątek dla linków w dev"); err != nil {
		t.Fatalf("manager own card chat answer failed: %v", err)
	}
	if !strings.Contains(out.String(), "#2 answered (via typed), closed on manager's list") {
		t.Fatalf("stdout = %q, want closed on manager's list", out.String())
	}

	// 7. Verify dev agent handoffs recorded all three provenance channels (page, suggestion, typed).
	hstore, err := inbox.OpenHandoffs(env.sock)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := hstore.List()
	if err != nil {
		t.Fatal(err)
	}
	gotSources := map[string]bool{}
	for _, h := range hs {
		if h.Kind == inbox.ChatAnswer {
			gotSources[h.Source] = true
		}
	}
	for _, want := range []string{inbox.SourcePage, inbox.SourceSuggestion, inbox.SourceTyped} {
		if !gotSources[want] {
			t.Errorf("handoffs missing ChatAnswer source %q; got %+v", want, hs)
		}
	}
	var printed bytes.Buffer
	printHandoffsWithPolicy(&printed, hs, inbox.HandOnPolicy{})
	if !strings.Contains(printed.String(), "chat answer") || !strings.Contains(printed.String(), "[via page]") || !strings.Contains(printed.String(), "[via suggestion]") || !strings.Contains(printed.String(), "[via typed]") {
		t.Errorf("printed handoffs missing chat answer channels:\n%s", printed.String())
	}
}

// Blocker 4 regression: a page answer submitted at +10s MUST NOT close a card replaced at +40s even if the transcript
// row was written at +60s.
func TestAnswerFromChatPageSubmissionBeforeCardEditRefused(t *testing.T) {
	env := newChatTestEnv(t)
	c := env.client
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-3 * time.Minute)
	q := "Merge PR #99?"
	id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}

	// Page message submitted at t0+10s.
	pageText := "#1 Merge"
	dev := inbox.PageDevice{ID: "phone-1", Label: "iPhone", ManagerScope: true}
	if _, _, err := inbox.BeginUserSendWithDevice(env.sock, "p-old", env.convID, pageText, todo.ViaPage, dev, t0.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(env.sock, "p-old", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}

	// Card edited at t0+40s (same question, updated options).
	if _, err := devStore.ReplaceAsk(id, todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait", "Close"}, Type: "work_order"}, t0.Add(40*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Transcript row appears at t0+60s (after the edit, but submission was at t0+10s!).
	env.writeTranscript(chatAsstRow(t0.Add(5*time.Second), "Ready?"), chatUserRow("u-queued-page", t0.Add(60*time.Second), "typed", pageText))
	var out, errBuf bytes.Buffer
	err = answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
	if err == nil || !strings.Contains(err.Error(), "opened or edited at or after the user's submission") {
		t.Fatalf("queued page before edit err = %v, want submission age refusal", err)
	}
	if still, ok, err := devStore.OpenItem(id, time.Now()); err != nil || !ok || still.Done != 0 {
		t.Fatalf("revised card must remain open: ok=%v err=%v", ok, err)
	}
}

// Blocker 5 regression: a newer withdrawal ("Scratch that") appended during verification before the commit boundary
// MUST abort the close and leave the card open.
func TestAnswerFromChatConcurrentWithdrawalBeforeCommit(t *testing.T) {
	env := newChatTestEnv(t)
	c := env.client
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-2 * time.Minute)
	q := "Merge PR #101?"
	id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-race", t0.Add(30*time.Second), "typed", "#1 Merge"))

	appended := false
	env.onListSessions = func() {
		if !appended {
			appended = true
			env.appendTranscript(chatUserRow("u-withdraw", t0.Add(35*time.Second), "typed", "Scratch that"))
		}
	}
	var out, errBuf bytes.Buffer
	err = answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
	if err == nil || !strings.Contains(err.Error(), "latest message changed before closing the card") {
		t.Fatalf("concurrent withdrawal err = %v, want latest message changed refusal", err)
	}
	if still, ok, err := devStore.OpenItem(id, time.Now()); err != nil || !ok || still.Done != 0 {
		t.Fatalf("card must remain open after concurrent withdrawal: ok=%v err=%v", ok, err)
	}
}

// Blocker 6 regression: an expired uncertain web message MUST NOT fall through to terminal provenance after a newer
// draft is begun (triggering pruning) and removed.
func TestAnswerFromChatExpiredUncertainWebSendDoesNotFallThrough(t *testing.T) {
	env := newChatTestEnv(t)
	c := env.client
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-9 * 24 * time.Hour)
	q := "Merge PR #77?"
	id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	pageText := "#1 Merge"
	dev := inbox.PageDevice{ID: "phone-1", Label: "iPhone", ManagerScope: true}
	if _, _, err := inbox.BeginUserSendWithDevice(env.sock, "unc-exp", env.convID, pageText, todo.ViaPage, dev, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(env.sock, "unc-exp", inbox.UserSendUncertain, false); err != nil {
		t.Fatal(err)
	}
	// 8+ days later, a new web send starts in another conversation and is rolled back/removed.
	if _, _, err := inbox.BeginUserSendWithDevice(env.sock, "unsent-draft", "other-conv", "draft", todo.ViaPage, dev, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(env.sock, "unsent-draft", "", true); err != nil {
		t.Fatal(err)
	}
	env.writeTranscript(chatAsstRow(t0.Add(30*time.Second), "Ready?"), chatUserRow("u-unc-exp", t0.Add(65*time.Second), "typed", pageText))

	var out, errBuf bytes.Buffer
	err = answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
	if err == nil || !strings.Contains(err.Error(), "pruned") {
		t.Fatalf("expired uncertain web send err = %v, want pruned floor refusal", err)
	}
}

// Review-2 regression: concurrent /manager page submission or terminal UserPromptSubmit arriving between snapshot and
// commit is serialized by WithCommitOrder and aborts closure cleanly.
func TestAnswerFromChatConcurrentPageAndPromptSerialized(t *testing.T) {
	t.Run("concurrent page submission", func(t *testing.T) {
		env := newChatTestEnv(t)
		c := env.client
		devStore, err := todo.ForPane(c, "%3")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now().Add(-2 * time.Minute)
		q := "Merge PR #102?"
		id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
		if err != nil {
			t.Fatal(err)
		}
		env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-page-race", t0.Add(30*time.Second), "typed", "#1 Merge"))
		injected := false
		env.onListSessions = func() {
			if !injected {
				injected = true
				dev := inbox.PageDevice{ID: "phone-1", Label: "Phone", ManagerScope: true}
				_, _, _ = inbox.BeginUserSendWithDevice(env.sock, "p-new-cancel", env.convID, "Scratch that", todo.ViaPage, dev, time.Now())
			}
		}
		var out, errBuf bytes.Buffer
		err = answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
		if err == nil || !strings.Contains(err.Error(), "newer /manager page message arrived") {
			t.Fatalf("concurrent page submission err = %v, want newer page message refusal", err)
		}
		if still, ok, err := devStore.OpenItem(id, time.Now()); err != nil || !ok || still.Done != 0 {
			t.Fatalf("card must remain open: ok=%v err=%v", ok, err)
		}
	})

	t.Run("concurrent terminal UserPromptSubmit", func(t *testing.T) {
		env := newChatTestEnv(t)
		c := env.client
		devStore, err := todo.ForPane(c, "%3")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now().Add(-2 * time.Minute)
		q := "Merge PR #103?"
		id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
		if err != nil {
			t.Fatal(err)
		}
		env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-prompt-race", t0.Add(30*time.Second), "typed", "#1 Merge"))
		injected := false
		env.onListSessions = func() {
			if !injected {
				injected = true
				mgrBox, _ := inbox.Open(env.sock, "$1-1700000000")
				_ = mgrBox.Arrived("Scratch that", time.Now())
			}
		}
		var out, errBuf bytes.Buffer
		err = answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
		if err == nil || !strings.Contains(err.Error(), "newer user prompt arrived") {
			t.Fatalf("concurrent UserPromptSubmit err = %v, want newer user prompt refusal", err)
		}
		if still, ok, err := devStore.OpenItem(id, time.Now()); err != nil || !ok || still.Done != 0 {
			t.Fatalf("card must remain open: ok=%v err=%v", ok, err)
		}
	})
}

// Review-2 regression: pre-upgrade claims (existing handoffs with MsgUUID, or GoSpent in prior manager session inbox
// migrated across session recreation) MUST block replay on both --chat and --go.
func TestAnswerFromChatPreUpgradeReplayBlocked(t *testing.T) {
	t.Run("existing handoff record blocks replay after session recreation", func(t *testing.T) {
		env := newChatTestEnv(t)
		c := env.client
		devStore, err := todo.ForPane(c, "%3")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now().Add(-2 * time.Minute)
		q := "Merge PR #55?"
		id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate pre-upgrade handoff recorded with MsgUUID="u-pre" (nothing in message-claims.json!).
		hstore, err := inbox.OpenHandoffs(env.sock)
		if err != nil {
			t.Fatal(err)
		}
		if err := hstore.Add(inbox.Handoff{Kind: inbox.TypedGo, At: t0.Add(30 * time.Second).Unix(), Boss: "boss-dev", Line: "Merge", Go: "Merge", Source: inbox.SourceTyped, MsgUUID: "u-pre"}); err != nil {
			t.Fatal(err)
		}
		env.managerSessID = "$9"
		env.managerCreated = "1700099999"
		env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-pre", t0.Add(30*time.Second), "typed", "#1 Merge"))

		var out, errBuf bytes.Buffer
		if err := answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "already used") {
			t.Fatalf("pre-upgrade handoff --chat replay err = %v, want already used", err)
		}
		if _, err := gateHandOn(c, inbox.KindWork, "Merge", "", "boss-dev", "Merge"); err == nil || !strings.Contains(err.Error(), "used for a send already") {
			t.Fatalf("pre-upgrade handoff --go replay err = %v, want used for a send already", err)
		}
	})

	t.Run("prior session GoSpent migrated on manager recreation blocks replay", func(t *testing.T) {
		env := newChatTestEnv(t)
		c := env.client
		devStore, err := todo.ForPane(c, "%3")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Now().Add(-2 * time.Minute)
		q := "Merge PR #56?"
		id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
		if err != nil {
			t.Fatal(err)
		}
		// Establish manager session $1-1700000000 and record legacy GoSpent only in that session's inbox.
		if _, _, err := inbox.Coordinator(c, "%1"); err != nil {
			t.Fatal(err)
		}
		oldBox, err := inbox.Open(env.sock, "$1-1700000000")
		if err != nil {
			t.Fatal(err)
		}
		if err := oldBox.ClaimGo(inbox.Go{UUID: "u-legacy-spent"}); err != nil {
			t.Fatal(err)
		}
		// Recreate manager session ($9-1700099999): carryPriorManager migrates oldBox.GoSpent into OpenMessageClaims.
		env.managerSessID = "$9"
		env.managerCreated = "1700099999"
		env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-legacy-spent", t0.Add(30*time.Second), "typed", "#1 Merge"))

		var out, errBuf bytes.Buffer
		if err := answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "already used") {
			t.Fatalf("migrated GoSpent --chat replay err = %v, want already used", err)
		}
		if _, err := gateHandOn(c, inbox.KindWork, "Merge", "", "boss-dev", "Merge"); err == nil || !strings.Contains(err.Error(), "used for a send already") {
			t.Fatalf("migrated GoSpent --go replay err = %v, want used for a send already", err)
		}
	})
}

// Blocker 7 regression: a spent chat message MUST remain refused when the same conversation resumes in a recreated
// manager tmux session (different session_id / session_created), for both --chat and --go.
func TestAnswerFromChatDurableClaimAcrossSessionRecreation(t *testing.T) {
	env := newChatTestEnv(t)
	c := env.client
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-2 * time.Minute)
	q1 := "Merge PR #1?"
	id1, err := devStore.Add(todo.Item{Text: q1, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	q2 := "Merge PR #2?"
	id2, err := devStore.Add(todo.Item{Text: q2, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}

	env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-durable", t0.Add(30*time.Second), "typed", "#1 Merge. #2 Merge."))
	var out, errBuf bytes.Buffer
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", id1, q1, "Merge", "Merge"); err != nil {
		t.Fatalf("first close failed: %v", err)
	}
	// Simulate manager tmux session recreation (e.g. dev resurrect resuming the same Claude conversation).
	env.managerSessID = "$9"
	env.managerCreated = "1700099999"

	if err := answerFromChat(c, &out, &errBuf, "boss-dev", id2, q2, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "already used") {
		t.Fatalf("replay after session recreation err = %v, want already used", err)
	}
	// Shared --go exclusion also holds across session recreation.
	if _, err := gateHandOn(c, inbox.KindWork, "Merge", "", "boss-dev", "Merge"); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Fatalf("--go replay after --chat and session recreation err = %v, want used for a send already", err)
	}
}

// Should-Fix 2 regression: when a running boss's inbox write fails after the card closes, the chat-answer handoff
// record is still persisted (Pending: true) and retrying the same --chat call delivers the note and marks it sent.
func TestAnswerFromChatDeliveryFailureAuditAndRetry(t *testing.T) {
	env := newChatTestEnv(t)
	c := env.client
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-2 * time.Minute)
	q := "Merge PR #88?"
	id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-retry", t0.Add(30*time.Second), "typed", "#1 Merge"))

	// Corrupt boss-dev's inbox file so Boss.Place fails (!fate.Queued).
	stateDir, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	inboxPath := filepath.Join(stateDir, "inbox", strings.Trim(config.ServerKey(env.sock)+"-_3-1700000000", "_")+".json")
	if err := os.MkdirAll(filepath.Dir(inboxPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inboxPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "not sent to boss-dev") {
		t.Fatalf("corrupt inbox err = %v, want not sent to boss-dev", err)
	}
	// Audit record MUST exist in dev agent handoffs with Pending=true despite delivery failure.
	hstore, err := inbox.OpenHandoffs(env.sock)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := hstore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].Kind != inbox.ChatAnswer || !hs[0].Pending || hs[0].Source != inbox.SourceTyped {
		t.Fatalf("handoffs after failed delivery = %+v, want 1 Pending ChatAnswer", hs)
	}

	// Fix boss-dev's inbox and run TWO CONCURRENT retries: must produce EXACTLY ONE inbox note and ONE handoff record!
	if err := os.Remove(inboxPath); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var rOut, rErr bytes.Buffer
			errs[idx] = answerFromChat(c, &rOut, &rErr, "boss-dev", id, q, "Merge", "Merge")
		}(i)
	}
	wg.Wait()
	succeeded := 0
	for _, e := range errs {
		if e == nil {
			succeeded++
		}
	}
	if succeeded == 0 {
		t.Fatalf("both concurrent retries failed: %v", errs)
	}
	hs, err = hstore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].Pending {
		t.Fatalf("handoffs after concurrent retry = %+v, want exactly 1 entry with Pending=false", hs)
	}
	devBox, err := inbox.Open(env.sock, "$3-1700000000")
	if err != nil {
		t.Fatal(err)
	}
	bt, err := devBox.Take()
	if err != nil {
		t.Fatal(err)
	}
	if len(bt.Notes) != 1 || !strings.Contains(bt.Notes[0].Text, `#1 "Merge PR #88?" via manager (typed, "Merge"): Merge`) {
		t.Fatalf("boss-dev retried notes = %+v, want exactly 1 deduplicated note", bt.Notes)
	}

	// Verify recovery even when handoff write failed on initial close (Item.ChatDelivery persisted atomically with closure).
	q2 := "Merge PR #89?"
	id2, err := devStore.Add(todo.Item{Text: q2, Options: []string{"Merge (Recommended)", "Wait"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	orig2, _, _ := devStore.OpenItem(id2, time.Now())
	if _, err := devStore.AnswerChat(id2, todo.ChatAnswer{
		Question: q2, Answer: "Merge", Quote: "Merge", Channel: inbox.SourceTyped, MsgUUID: "u-no-handoff",
		Before: t0.Add(30 * time.Second).Unix(), ExpectAdded: orig2.Added, ExpectOpts: orig2.Options,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	env.writeTranscript(chatAsstRow(t0.Add(10*time.Second), "Ready?"), chatUserRow("u-no-handoff", t0.Add(30*time.Second), "typed", "#2 Merge"))
	out.Reset()
	errBuf.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", id2, q2, "Merge", "Merge"); err != nil {
		t.Fatalf("recovery from Item.ChatDelivery without handoff record failed: %v", err)
	}
	if !strings.Contains(out.String(), "#2 answered (via typed), received by boss-dev") {
		t.Fatalf("recovery stdout = %q", out.String())
	}
	hs, err = hstore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 2 {
		t.Fatalf("handoffs after ChatDelivery recovery = %+v, want 2 entries", hs)
	}
}
