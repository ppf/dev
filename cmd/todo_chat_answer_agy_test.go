package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/todo"
)

func TestTodoAnswerChatAgyPageProvenance(t *testing.T) {
	env := newChatTestEnv(t)
	env.managerAgentCmd = "agy"
	env.managerBossAgent = "agy"
	env.convID = "conv-agy-chat-1"
	c := env.client

	t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Second)

	// Open an eligible card on boss-dev and one on manager itself.
	devStore, err := todo.ForPane(c, "%3")
	if err != nil {
		t.Fatal(err)
	}
	qDev := "Scalić PR #454?"
	idDev, err := devStore.Add(todo.Item{Text: qDev, Options: []string{"Merge | scal PR (Recommended)", "Zostaw | nie scalaj"}, Type: "work_order"}, t0)
	if err != nil {
		t.Fatal(err)
	}

	mgrStore, err := todo.ForPane(c, "%1")
	if err != nil {
		t.Fatal(err)
	}
	qMgr := "Czy włączyć tryb nocny?"
	idMgr, err := mgrStore.Add(todo.Item{Text: qMgr, Options: []string{"Włącz | aktywuj (Recommended)", "Zostaw | bez zmian"}, Type: "taste"}, t0)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Earlier conversational /manager page send (exercises PriorHumans FIFO accounting).
	msg1 := "Cześć, jaki jest status?"
	nonce1 := recordAgyPageSend(t, env.sock, "web-chat-1", env.convID, msg1, 0, t0.Add(time.Minute))
	row0 := agyTestUserRow(t, 0, t0.Add(time.Minute+2*time.Second), inbox.AppendAgyPageMarker(msg1, nonce1), nil)
	row1 := agyTestSystemSDKRow(t, 1, "[dev] Standing rules")
	row2 := agyTestPlannerRow(t, 2, "run_command")

	// 2. Authenticated /manager page answer for boss-dev #1 with Polish text & CRLF/LF canonicalization.
	off2 := int64(len(row0) + len(row1) + len(row2))
	msg2CRLF := "dev #1 Merge proszę!\r\n"
	msg2LF := "dev #1 Merge proszę!"
	nonce2 := recordAgyPageSend(t, env.sock, "web-chat-2", env.convID, msg2CRLF, off2, t0.Add(2*time.Minute))
	row3 := agyTestUserRow(t, 4, t0.Add(2*time.Minute+2*time.Second), inbox.AppendAgyPageMarker(msg2LF, nonce2), nil)
	row4 := agyTestSystemSDKRow(t, 5, "hook after turn")
	if err := os.WriteFile(env.transcript, []byte(row0+row1+row2+row3+row4), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if err := answerFromChat(c, &out, &errBuf, "boss-dev", idDev, qDev, "Merge", "Merge"); err != nil {
		t.Fatalf("agy --chat from /manager = %v, want nil", err)
	}
	if !strings.Contains(out.String(), "#1 answered (via page)") {
		t.Errorf("out = %q, want #1 answered (via page)", out.String())
	}

	// Verify durable card metadata and handoffs record.
	gotDev, found, err := devStore.AnsweredItem(idDev, qDev, time.Now())
	if err != nil || !found {
		t.Fatalf("AnsweredItem = (%+v, %v, %v)", gotDev, found, err)
	}
	if gotDev.Via != todo.ViaManager || gotDev.ViaChannel != inbox.SourcePage {
		t.Errorf("Via=%q ViaChannel=%q, want manager / page", gotDev.Via, gotDev.ViaChannel)
	}
	hstore, err := inbox.OpenHandoffs(env.sock)
	if err != nil {
		t.Fatal(err)
	}
	hs, err := hstore.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(hs) != 1 || hs[0].Kind != inbox.ChatAnswer || hs[0].Source != inbox.SourcePage ||
		hs[0].MsgUUID != env.convID+":step:4" || hs[0].PageMsgID != "web-chat-2" {
		t.Fatalf("handoffs = %+v, want 1 ChatAnswer via page with step:4 & web-chat-2", hs)
	}

	// 3. Replay of the same spent /manager message is strictly refused (even for another open card).
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "manager", idMgr, qMgr, "Włącz", "Merge"); err == nil {
		t.Fatal("replay of spent agy --chat message succeeded, want refusal")
	}

	// 4. Manager's own card closed cleanly from a fresh /manager page message.
	curBytes, err := os.ReadFile(env.transcript)
	if err != nil {
		t.Fatal(err)
	}
	off3 := int64(len(curBytes))
	msg3 := "manager #1 Włącz"
	nonce3 := recordAgyPageSend(t, env.sock, "web-chat-3", env.convID, msg3, off3, t0.Add(3*time.Minute))
	row5 := agyTestUserRow(t, 7, t0.Add(3*time.Minute+2*time.Second), inbox.AppendAgyPageMarker(msg3, nonce3), nil)
	if err := os.WriteFile(env.transcript, append(curBytes, []byte(row5)...), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := answerFromChat(c, &out, &errBuf, "manager", idMgr, qMgr, "Włącz", "Włącz"); err != nil {
		t.Fatalf("agy --chat manager own card = %v, want nil", err)
	}
	if !strings.Contains(out.String(), "#1 answered (via page), closed on manager's list") {
		t.Errorf("out = %q, want closed on manager's list", out.String())
	}
}

func TestTodoAnswerChatAgyFailClosedMatrix(t *testing.T) {
	setup := func(t *testing.T) (*chatTestEnv, todo.Store, int, string, time.Time) {
		t.Helper()
		env := newChatTestEnv(t)
		env.managerAgentCmd = "agy"
		env.managerBossAgent = "agy"
		env.convID = "conv-agy-fc"
		t0 := time.Now().Add(-5 * time.Minute).Truncate(time.Second)
		devStore, err := todo.ForPane(env.client, "%3")
		if err != nil {
			t.Fatal(err)
		}
		q := "Scalić PR?"
		id, err := devStore.Add(todo.Item{Text: q, Options: []string{"Merge | scal (Recommended)", "Zostaw | nie"}, Type: "work_order"}, t0)
		if err != nil {
			t.Fatal(err)
		}
		return env, devStore, id, q, t0
	}

	assertStillOpen := func(t *testing.T, st todo.Store, id int) {
		t.Helper()
		_, open, err := st.OpenItem(id, time.Now())
		if err != nil || !open {
			t.Fatalf("card #%d open=(%v, %v), want still open", id, open, err)
		}
	}

	t.Run("tmux terminal input without UserSendRecord or PageNonce refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute), "dev #1 Merge", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
		if err == nil || !strings.Contains(err.Error(), "only authenticated /manager page messages") {
			t.Fatalf("terminal agy --chat = %v, want page-only refusal", err)
		}
		assertStillOpen(t, st, id)
	})

	t.Run("identical terminal submission during page delivery window cannot steal SourcePage", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-race-chat", env.convID, "dev #1 Merge", 0, t0.Add(time.Minute))
		// Terminal submission arrives first without nonce.
		termRow := agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), "dev #1 Merge", nil)
		if err := os.WriteFile(env.transcript, []byte(termRow), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "not correlated") {
			t.Fatalf("terminal race --chat = %v, want correlation refusal", err)
		}
		assertStillOpen(t, st, id)

		// Now the actual /manager page row with matching nonce arrives and succeeds.
		pageRow := agyTestUserRow(t, 2, t0.Add(time.Minute+2*time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)
		if err := os.WriteFile(env.transcript, []byte(termRow+pageRow), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err != nil {
			t.Fatalf("actual /manager row after terminal race = %v, want nil", err)
		}
	})

	t.Run("wrong ConversationID refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-bad-conv", "conv-OTHER", "dev #1 Merge", 0, t0.Add(time.Minute))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil {
			t.Fatal("wrong ConversationID succeeded, want refusal")
		}
		assertStillOpen(t, st, id)
	})

	t.Run("BeforeOffset greater than row offset refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-bad-off", env.convID, "dev #1 Merge", 9999, t0.Add(time.Minute))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil {
			t.Fatal("BeforeOffset > row.Offset succeeded, want refusal")
		}
		assertStillOpen(t, st, id)
	})

	t.Run("tampered text hash mismatch refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-hash", env.convID, "dev #1 Zostaw", 0, t0.Add(time.Minute))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil {
			t.Fatal("tampered text hash succeeded, want refusal")
		}
		assertStillOpen(t, st, id)
	})

	t.Run("outside PageSendMaxSkew window refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-skew", env.convID, "dev #1 Merge", 0, t0.Add(-2*time.Hour))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil {
			t.Fatal("out-of-window page send succeeded, want refusal")
		}
		assertStillOpen(t, st, id)
	})

	t.Run("dev boss inbox prompt refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-inbox", env.convID, "[dev boss inbox]\ndev #1 Merge", 0, t0.Add(time.Minute))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("[dev boss inbox]\ndev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "one dev typed") {
			t.Fatalf("[dev boss inbox] = %v, want devPrompt refusal", err)
		}
		assertStillOpen(t, st, id)
	})

	t.Run("ask_question after user turn refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-ask", env.convID, "dev #1 Merge", 0, t0.Add(time.Minute))
		data := agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil) +
			agyTestPlannerRow(t, 1, "ask_question")
		if err := os.WriteFile(env.transcript, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "a question was asked") {
			t.Fatalf("ask_question after turn = %v, want refusal", err)
		}
		assertStillOpen(t, st, id)
	})

	t.Run("image media and web picture record refused", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		zero := int64(0)
		nonce, err := inbox.NewPageNonce()
		if err != nil {
			t.Fatal(err)
		}
		dev := inbox.PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &zero, PageNonce: nonce}
		if _, _, err := inbox.BeginUserSendFull(env.sock, "web-pic-chat", env.convID, "dev #1 Merge", "dev #1 Merge\n\n/tmp/a.png", []string{"deadbeef"}, todo.ViaPage, dev, t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := inbox.FinishUserSend(env.sock, "web-pic-chat", inbox.UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "image/picture") {
			t.Fatalf("web picture on agy --chat = %v, want image/picture refusal", err)
		}
		assertStillOpen(t, st, id)
	})

	t.Run("RequireCards policy refuses authenticated /manager agy --chat", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-req-chat", env.convID, "dev #1 Merge", 0, t0.Add(time.Minute))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		hstore, err := inbox.OpenHandoffs(env.sock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hstore.SetRequireCards(true, "manual (page)", "page", time.Now()); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "selective card-skipping is disabled") {
			t.Fatalf("RequireCards on agy --chat = %v, want disabled refusal", err)
		}
		assertStillOpen(t, st, id)
	})

	t.Run("codex manager stays refused even with valid page send", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		env.managerAgentCmd = "codex"
		env.managerBossAgent = "codex"
		nonce := recordAgyPageSend(t, env.sock, "web-codex-chat", env.convID, "dev #1 Merge", 0, t0.Add(time.Minute))
		if err := os.WriteFile(env.transcript, []byte(agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err == nil || !strings.Contains(err.Error(), "unavailable on codex") {
			t.Fatalf("codex --chat = %v, want unavailable on codex", err)
		}
		assertStillOpen(t, st, id)
	})

	t.Run("commit-boundary rollback releases page and durable claims cleanly", func(t *testing.T) {
		env, st, id, q, t0 := setup(t)
		nonce := recordAgyPageSend(t, env.sock, "web-rb-chat", env.convID, "dev #1 Merge", 0, t0.Add(time.Minute))
		pageRow := agyTestUserRow(t, 0, t0.Add(time.Minute+time.Second), inbox.AppendAgyPageMarker("dev #1 Merge", nonce), nil)
		if err := os.WriteFile(env.transcript, []byte(pageRow), 0o600); err != nil {
			t.Fatal(err)
		}

		// Simulate a newer agy user message arriving right after Ready() before commit completes.
		origHook := chatAfterReadyHook
		t.Cleanup(func() { chatAfterReadyHook = origHook })
		appended := false
		chatAfterReadyHook = func() {
			if appended {
				return
			}
			appended = true
			extra := agyTestUserRow(t, 1, t0.Add(time.Minute+3*time.Second), "czekaj jednak nie", nil)
			_ = os.WriteFile(env.transcript, []byte(pageRow+extra), 0o600)
		}

		var out, errBuf bytes.Buffer
		err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge")
		if err == nil || !strings.Contains(err.Error(), "latest message changed") {
			t.Fatalf("concurrent append during agy --chat = %v, want latest message changed refusal", err)
		}
		assertStillOpen(t, st, id)

		// Verify rollback released the claims: restoring the original transcript and clearing the hook allows a clean retry.
		chatAfterReadyHook = nil
		if err := os.WriteFile(env.transcript, []byte(pageRow), 0o600); err != nil {
			t.Fatal(err)
		}
		// Ensure state directory is clean of stale lock/claim for web-rb-chat by succeeding on retry.
		if err := answerFromChat(env.client, &out, &errBuf, "boss-dev", id, q, "Merge", "Merge"); err != nil {
			t.Fatalf("clean retry after rollback = %v, want nil (state dir %s)", err, filepath.Dir(env.sock))
		}
	})
}
