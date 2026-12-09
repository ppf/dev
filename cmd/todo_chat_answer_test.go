package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestAnswerFromChatEndToEnd(t *testing.T) {
	stateDir := t.TempDir()
	cfgDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("DEV_AGENT", "")
	sock := "/tmp/test-chat-sock"
	transcript := filepath.Join(t.TempDir(), "manager.jsonl")
	managerAgentCmd := "claude"
	managerBossAgent := ""

	// Fake tmux serving manager (%1), boss-vitay (%2), and boss-dev (%3).
	type fakeSess struct {
		pane, id, name string
	}
	sessions := []fakeSess{
		{"%1", "$1", "manager"},
		{"%2", "$2", "boss-vitay"},
		{"%3", "$3", "boss-dev"},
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
	c := tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "has-session":
			return "", nil
		case "list-sessions":
			fmtStr := args[len(args)-1]
			var rows []string
			for _, s := range sessions {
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
			for _, s := range sessions {
				if target != "" && !strings.Contains(target, s.name) && target != s.pane {
					continue
				}
				cmdName := "claude"
				if s.name == "manager" {
					cmdName = managerAgentCmd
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
					"#{@dev_boss_agent}":      managerBossAgent,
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
			sel := sessions[0]
			for _, s := range sessions {
				if strings.Contains(target, s.name) || target == s.pane || target == s.id {
					sel = s
					break
				}
			}
			cmdName := "claude"
			bossAg := ""
			if sel.name == "manager" {
				cmdName = managerAgentCmd
				bossAg = managerBossAgent
			}
			switch {
			case fmtStr == "#{socket_path}":
				return sock + "\n", nil
			case fmtStr == "#{pane_id}\t#{@dev_herd}":
				return sel.pane + "\t1\n", nil
			case strings.Contains(fmtStr, "@dev_boss_agent"):
				return sel.name + "\t" + bossAg + "\t" + cmdName + "\n", nil
			case strings.Contains(fmtStr, "@agent_transcript"):
				return transcript + "\x1fsess-1\x1f" + cmdName + "\x1f" + cmdName + "\x1f\x1f\n", nil
			case strings.Contains(fmtStr, tmux.Sep):
				return formatFields(fmtStr, map[string]string{
					"#{session_id}":           sel.id,
					"#{session_created}":      "1700000000",
					"#{session_name}":         sel.name,
					"#{@dev_herd}":            "1",
					"#{@dev_boss_inbox}":      "",
					"#{socket_path}":          sock,
					"#{pane_id}":              sel.pane,
					"#{pane_current_command}": cmdName,
					"#{@agent_cmd}":           cmdName,
					"#{@agent_state}":         "working",
				}), nil
			default:
				return sock + "\n", nil
			}
		default:
			return "", nil
		}
	})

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

	// Open card #1 on boss-vitay and #1 on boss-dev (number collision!).
	qVitay := "Wysłać ten tekst?"
	idVitay, err := vitayStore.Add(todo.Item{Text: qVitay, Options: []string{"Ten tekst (Recommended)", "Popraw"}, Type: "people"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	qDev := "Merge PR #42?"
	idDev, err := devStore.Add(todo.Item{Text: qDev, Options: []string{"Merge (Recommended)", "Wait"}}, t0)
	if err != nil {
		t.Fatal(err)
	}
	// Manager's own card #1 (no collision once we use card #2 on manager).
	_, _ = mgrStore.Add(todo.Item{Text: "Dummy", Options: []string{"A", "B"}}, t0)
	qMgr := "Wpisać wyjątek dla linków?"
	idMgr, err := mgrStore.Add(todo.Item{Text: qMgr, Options: []string{"Wpisz wyjątek w dev (Recommended)", "Zostaw"}}, t0)
	if err != nil {
		t.Fatal(err)
	}

	writeTranscript := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	msgTS := t0.Add(time.Minute).UTC().Format(time.RFC3339Nano)
	userRow := func(uuid, source, text string) string {
		b, _ := json.Marshal(map[string]any{
			"type": "user", "uuid": uuid, "timestamp": msgTS,
			"origin": map[string]string{"kind": "human"}, "promptSource": source,
			"message": map[string]any{"content": text},
		})
		return string(b)
	}
	asstRow := `{"type":"assistant","uuid":"a1","timestamp":"` + t0.Add(30*time.Second).UTC().Format(time.RFC3339Nano) + `","message":{"content":[{"type":"text","text":"Zamknąć kartę?"}]}}`

	// 1. Fail closed on agy manager.
	managerBossAgent = "agy"
	writeTranscript(asstRow, userRow("u-agy", "typed", "vitay #1 ten tekst, wyślij"))
	var out, errBuf bytes.Buffer
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay, qVitay, "Ten tekst", "ten tekst"); err == nil || !strings.Contains(err.Error(), "unavailable on agy") {
		t.Fatalf("agy manager err = %v, want unavailable on agy", err)
	}
	managerBossAgent = ""

	// 2. Number collision without project name is refused (and does NOT spend the message).
	writeTranscript(asstRow, userRow("u-col", "typed", "#1 ten tekst, wyślij"))
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay, qVitay, "Ten tekst", "ten tekst"); err == nil || !strings.Contains(err.Error(), "collides across lists") {
		t.Fatalf("collision err = %v, want collides across lists", err)
	}

	// 3. Authenticated /manager page message with project name + card number + option + wyślij closes boss-vitay #1!
	pageText := "vitay #1 ten tekst, wyślij na skrzynkę ORLEN"
	writeTranscript(asstRow, userRow("u-page-1", "typed", pageText))
	dev := inbox.PageDevice{ID: "phone-1", Label: "iPhone", ManagerScope: true}
	if _, _, err := inbox.BeginUserSendWithDevice(sock, "pmsg-1", "sess-1", pageText, todo.ViaPage, dev, t0.Add(55*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "pmsg-1", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay, qVitay, "Ten tekst", "ten tekst"); err != nil {
		t.Fatalf("authenticated page chat answer failed: %v (stderr: %s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "#1 answered (via page)") {
		t.Fatalf("stdout = %q, want #1 answered (via page)", out.String())
	}

	// 4. Replay of the same message on another card is refused (one-shot consumption!).
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", idDev, qDev, "Merge", "ten tekst"); err == nil {
		t.Fatal("expected refusal on replay/mismatch")
	}

	// 5. Replay of the same page text on a brand-new transcript UUID is refused by ClaimPageUserSend.
	idVitay2, err := vitayStore.Add(todo.Item{Text: qVitay, Options: []string{"Ten tekst (Recommended)", "Popraw"}, Type: "people"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	pageText2 := "vitay #2 ten tekst, wyślij"
	writeTranscript(asstRow, userRow("u-page-2", "typed", pageText2))
	if _, _, err := inbox.BeginUserSendWithDevice(sock, "pmsg-2", "sess-1", pageText2, todo.ViaPage, dev, t0.Add(55*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := inbox.FinishUserSend(sock, "pmsg-2", inbox.UserSendDispatched, false); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay2, qVitay, "Ten tekst", "ten tekst"); err != nil {
		t.Fatalf("second page answer failed: %v", err)
	}
	idVitay3, err := vitayStore.Add(todo.Item{Text: qVitay, Options: []string{"Ten tekst (Recommended)", "Popraw"}, Type: "people"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	// Replay on new UUID with same pageText2 (even if targeting #2 again, or #3 via same page record):
	writeTranscript(asstRow, userRow("u-page-2-replay", "typed", pageText2))
	// Re-open idVitay2 so the replay reaches page claim check.
	if _, err := vitayStore.Reopen(idVitay2, qVitay, t0.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	_ = idVitay3
	if err := answerFromChat(c, &out, &errBuf, "boss-vitay", idVitay2, qVitay, "Ten tekst", "ten tekst"); err == nil || !strings.Contains(err.Error(), "replay refused") {
		t.Fatalf("page replay err = %v, want replay refused", err)
	}

	// 6. Accepted suggestion closes boss-dev #1 (with project name due to collision, or manager #2).
	writeTranscript(asstRow, userRow("u-sugg-1", "suggestion_accepted", "dev #1 Merge"))
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", idDev, qDev, "Merge", "Merge"); err != nil {
		t.Fatalf("suggestion chat answer failed: %v", err)
	}
	if !strings.Contains(out.String(), "#1 answered (via suggestion)") {
		t.Fatalf("stdout = %q, want #1 answered (via suggestion)", out.String())
	}

	// 7. Manager's own card #2 collides with reopened boss-vitay #2: bare "2 ..." refused, "manager #2 ..." closes it.
	writeTranscript(asstRow, userRow("u-mgr-col", "typed", "2 Wpisać wyjątek dla linków w dev - ale czy będzie duplikat?"))
	if err := answerFromChat(c, &out, &errBuf, "manager", idMgr, qMgr, "Wpisać wyjątek dla linków w dev", "Wpisać wyjątek dla linków w dev"); err == nil || !strings.Contains(err.Error(), "collides across lists") {
		t.Fatalf("manager #2 collision err = %v, want collides across lists", err)
	}
	customText := "manager #2 Wpisać wyjątek dla linków w dev - ale czy będzie duplikat?"
	writeTranscript(asstRow, userRow("u-mgr-1", "typed", customText))
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "manager", idMgr, qMgr, "Wpisać wyjątek dla linków w dev", "Wpisać wyjątek dla linków w dev"); err != nil {
		t.Fatalf("manager own card chat answer failed: %v", err)
	}
	if !strings.Contains(out.String(), "#2 answered (via typed), closed on manager's list") {
		t.Fatalf("stdout = %q, want closed on manager's list", out.String())
	}

	// 8. Verify dev agent handoffs recorded all three provenance channels (page, suggestion, typed)!
	hstore, err := inbox.OpenHandoffs(sock)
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
