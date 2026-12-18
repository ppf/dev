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

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

func agyTestUserRow(t *testing.T, step int, createdAt time.Time, body string, media any) string {
	t.Helper()
	row := map[string]any{
		"step_index": step,
		"source":     "USER_EXPLICIT",
		"type":       "USER_INPUT",
		"status":     "DONE",
		"created_at": createdAt.UTC().Format(time.RFC3339),
		"content":    "<USER_REQUEST>\n" + body + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-09T21:00:35+01:00.\n</ADDITIONAL_METADATA>",
	}
	if media != nil {
		row["media"] = media
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func agyTestSystemSDKRow(t *testing.T, step int, content string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"step_index": step,
		"source":     "SYSTEM_SDK",
		"type":       "SYSTEM_MESSAGE",
		"status":     "DONE",
		"created_at": time.Now().UTC().Format(time.RFC3339),
		"content":    content,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func agyTestPlannerRow(t *testing.T, step int, toolNames ...string) string {
	t.Helper()
	var calls []map[string]any
	for _, n := range toolNames {
		calls = append(calls, map[string]any{"name": n})
	}
	row := map[string]any{
		"step_index": step,
		"source":     "MODEL",
		"type":       "PLANNER_RESPONSE",
		"status":     "DONE",
		"created_at": time.Now().UTC().Format(time.RFC3339),
	}
	if len(calls) > 0 {
		row["tool_calls"] = calls
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func newAgyManagerFakeTmux(sock, transcript, convID, agentCmd, bossAgent string) *tmux.Client {
	return tmux.NewFake(func(args []string) (string, error) {
		switch args[0] {
		case "display-message":
			fmtStr := args[len(args)-1]
			switch {
			case fmtStr == tmux.Format[managerAgentRow]():
				return tmux.FormatRow("manager", bossAgent, agentCmd), nil
			case fmtStr == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
				return "manager\t" + bossAgent + "\t" + agentCmd + "\n", nil
			case strings.Contains(fmtStr, "@agent_transcript"):
				return strings.Join([]string{transcript, convID, agentCmd, agentCmd, "/tmp/manager-agy.md", convID}, "\x1f") + "\n", nil
			case strings.Contains(fmtStr, "@dev_boss_inbox"):
				return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
			case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
				return "$2-1700000001\n", nil
			default:
				return sock + "\n", nil
			}
		case "list-panes":
			set := map[string]string{
				"#{pane_id}":              "%1",
				"#{session_name}":         "manager",
				"#{session_id}":           "$1",
				"#{window_index}":         "1",
				"#{pane_current_command}": agentCmd,
				"#{@agent_cmd}":           agentCmd,
				"#{@agent_state}":         "idle",
				"#{@dev_herd}":            "1",
			}
			var row []string
			for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
				row = append(row, set[f])
			}
			return tmux.FormatRow(row[:len(row)-1]...), nil
		}
		return "", nil
	})
}

func recordAgyPageSend(t *testing.T, sock, clientMsgID, convID, text string, beforeOffset int64, at time.Time) string {
	t.Helper()
	nonce, err := inbox.NewPageNonce()
	if err != nil {
		t.Fatalf("NewPageNonce: %v", err)
	}
	dev := inbox.PageDevice{
		ID:           "dev-phone-1",
		Label:        "iPhone",
		ManagerScope: true,
		BeforeOffset: &beforeOffset,
		PageNonce:    nonce,
	}
	delivered := inbox.AppendAgyPageMarker(text, nonce)
	if _, _, err := inbox.BeginUserSendFull(sock, clientMsgID, convID, text, delivered, nil, todo.ViaPage, dev, at); err != nil {
		t.Fatalf("BeginUserSendFull(%s): %v", clientMsgID, err)
	}
	if err := inbox.FinishUserSend(sock, clientMsgID, inbox.UserSendDispatched, false); err != nil {
		t.Fatalf("FinishUserSend(%s): %v", clientMsgID, err)
	}
	return nonce
}

func TestAgyManagerPageProvenanceGoCommandAndPriorHumans(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("DEV_AGENT", "")
	sock := filepath.Join(tmp, "tmux.sock")
	transcript := filepath.Join(tmp, "transcript_full.jsonl")
	const convID = "conv-agy-page-1"
	now := time.Now().Truncate(time.Second)

	// 1. Earlier conversational /manager message (PriorHumans FIFO accounting).
	msg1 := "Cześć, jaki jest status?"
	nonce1 := recordAgyPageSend(t, sock, "web-agy-1", convID, msg1, 0, now.Add(-2*time.Minute))
	row0 := agyTestUserRow(t, 0, now.Add(-2*time.Minute+2*time.Second), inbox.AppendAgyPageMarker(msg1, nonce1), nil)
	row1 := agyTestSystemSDKRow(t, 1, "[dev] Standing rules")
	row2 := agyTestPlannerRow(t, 2, "run_command")

	// 2. Polish multiline /manager order with CRLF in UserSendRecord and LF in transcript.
	off2 := int64(len(row0) + len(row1) + len(row2))
	msg2CRLF := "Dokończ to proszę,\r\nżółć i gęślą jaźń — kontynuuj pracę na boss-dev!\r\n"
	msg2LF := "Dokończ to proszę,\nżółć i gęślą jaźń — kontynuuj pracę na boss-dev!"
	nonce2 := recordAgyPageSend(t, sock, "web-agy-2", convID, msg2CRLF, off2, now.Add(-10*time.Second))
	row3 := agyTestUserRow(t, 5, now.Add(-8*time.Second), inbox.AppendAgyPageMarker(msg2LF, nonce2), nil)
	row4 := agyTestSystemSDKRow(t, 6, "hook after user input")

	if err := os.WriteFile(transcript, []byte(row0+row1+row2+row3+row4), 0o600); err != nil {
		t.Fatal(err)
	}

	c := newAgyManagerFakeTmux(sock, transcript, convID, "agy", "agy")

	// --go succeeds with SourcePage, deterministic <conv>:step:<n> UUID, PageMsgID, and #H<n> + /stop notice.
	g, err := gateHandOnFull(c, inbox.KindWork, "Dokończ to", "", "", "explicit /manager continuation", "boss-dev", "Dokończ to: pracę nad PR 1.", false)
	if err != nil {
		t.Fatalf("agy --go from /manager = %v, want nil", err)
	}
	if g.h.Source != inbox.SourcePage {
		t.Errorf("Source = %q, want %q", g.h.Source, inbox.SourcePage)
	}
	if g.h.MsgUUID != convID+":step:5" {
		t.Errorf("MsgUUID = %q, want %q", g.h.MsgUUID, convID+":step:5")
	}
	if g.h.PageMsgID != "web-agy-2" {
		t.Errorf("PageMsgID = %q, want web-agy-2", g.h.PageMsgID)
	}
	if g.h.ID == "" || !strings.HasPrefix(g.h.ID, "H") {
		t.Errorf("handoff ID = %q, want H<n>", g.h.ID)
	}
	if err := g.done(true, now); err != nil {
		t.Fatalf("g.done(true): %v", err)
	}
	var notice bytes.Buffer
	g.printNotice(&notice)
	if !strings.Contains(notice.String(), "#"+g.h.ID) || !strings.Contains(notice.String(), "/stop "+g.h.ID) {
		t.Errorf("printNotice = %q, want #%s and /stop %s", notice.String(), g.h.ID, g.h.ID)
	}

	// Replay of the same message is strictly refused.
	if _, err := gateHandOnFull(c, inbox.KindWork, "Dokończ to", "", "", "", "boss-dev", "Dokończ to: ponów pracę.", false); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Fatalf("replay of spent agy /manager --go = %v, want refused as used", err)
	}

	// 3. Batch --command from /manager: allowed once per boss, refused on second send to same boss.
	curBytes, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	off3 := int64(len(curBytes))
	msg3 := "Kontynuuj prace na obu bossach"
	nonce3 := recordAgyPageSend(t, sock, "web-agy-3", convID, msg3, off3, now)
	row5 := agyTestUserRow(t, 9, now.Add(time.Second), inbox.AppendAgyPageMarker(msg3, nonce3), nil)
	if err := os.WriteFile(transcript, append(curBytes, []byte(row5)...), 0o600); err != nil {
		t.Fatal(err)
	}

	gCmd1, err := gateHandOnFull(c, inbox.KindWork, "", "Kontynuuj prace", "", "batch order", "boss-dev", "Kontynuuj prace na boss-dev.", false)
	if err != nil {
		t.Fatalf("agy --command boss-dev = %v", err)
	}
	if gCmd1.h.Source != inbox.SourcePage || gCmd1.h.MsgUUID != convID+":step:9" || gCmd1.h.PageMsgID != "web-agy-3" {
		t.Fatalf("gCmd1 = %+v", gCmd1.h)
	}
	if err := gCmd1.done(true, now); err != nil {
		t.Fatal(err)
	}

	// Second boss on same --command succeeds.
	gCmd2, err := gateHandOnFull(c, inbox.KindWork, "", "Kontynuuj prace", "", "batch order", "boss-other", "Kontynuuj prace na boss-other.", false)
	if err != nil {
		t.Fatalf("agy --command boss-other = %v", err)
	}
	if gCmd2.h.Source != inbox.SourcePage || gCmd2.h.PageMsgID != "web-agy-3" {
		t.Fatalf("gCmd2 = %+v", gCmd2.h)
	}
	if err := gCmd2.done(true, now); err != nil {
		t.Fatal(err)
	}

	// Same boss again on same --command is refused.
	if _, err := gateHandOnFull(c, inbox.KindWork, "", "Kontynuuj prace", "", "", "boss-dev", "Kontynuuj prace jeszcze raz.", false); err == nil {
		t.Fatal("duplicate agy --command for boss-dev succeeded, want refusal")
	}
}

func TestAgyManagerPageProvenanceFailClosedMatrix(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	t.Run("terminal message without UserSendRecord refused", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-term", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil || !strings.Contains(err.Error(), "only authenticated /manager page messages") {
			t.Fatalf("terminal --go on agy = %v, want page-only refusal", err)
		}
	})

	t.Run("wrong conversation ID refused", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-wrong-conv", "conv-OTHER", "dokończ to", 0, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-actual", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil {
			t.Fatal("wrong conversation ID succeeded, want refusal")
		}
	})

	t.Run("BeforeOffset greater than row offset refused", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-bad-off", "conv-off", "dokończ to", 9999, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-off", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil {
			t.Fatal("BeforeOffset > row.Offset succeeded, want refusal")
		}
	})

	t.Run("tampered text hash mismatch refused", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-hash", "conv-hash", "dokończ to bezpiecznie", 0, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to i wyślij maila", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-hash", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil {
			t.Fatal("tampered text hash mismatch succeeded, want refusal")
		}
	})

	t.Run("outside PageSendMaxSkew window refused", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-old", "conv-skew", "dokończ to", 0, now.Add(-2*time.Hour))
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-skew", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil {
			t.Fatal("out-of-window page send succeeded, want refusal")
		}
	})

	t.Run("ask_question after user turn refused even with valid page send", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-ask", "conv-ask", "dokończ to", 0, now)
		data := agyTestUserRow(t, 0, now, "dokończ to", nil) + agyTestPlannerRow(t, 1, "ask_question")
		if err := os.WriteFile(transcript, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-ask", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil || !strings.Contains(err.Error(), "a question was asked") {
			t.Fatalf("ask_question after turn = %v, want refusal", err)
		}
	})

	t.Run("RequireCards policy refuses authenticated /manager agy send", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-req", "conv-req", "dokończ to", 0, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		store, err := inbox.OpenHandoffs(sock)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetRequireCards(true, "manual (page)", "page", now); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-req", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil || !strings.Contains(err.Error(), "selective card-skipping is disabled") {
			t.Fatalf("RequireCards on agy = %v, want disabled refusal", err)
		}
	})

	t.Run("web picture record without nonce refused on agy", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		zero := int64(0)
		dev := inbox.PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &zero}
		if _, _, err := inbox.BeginUserSendFull(sock, "web-pic", "conv-pic", "dokończ to", "dokończ to\n\n/tmp/pic.png", []string{"deadbeef"}, todo.ViaPage, dev, now); err != nil {
			t.Fatal(err)
		}
		if err := inbox.FinishUserSend(sock, "web-pic", inbox.UserSendDispatched, false); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-pic", "agy", "agy")
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil || !strings.Contains(err.Error(), "not correlated") {
			t.Fatalf("web picture without nonce on agy = %v, want not correlated refusal", err)
		}
	})

	t.Run("codex manager stays refused even with valid page send", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		recordAgyPageSend(t, sock, "web-codex", "conv-codex", "dokończ to", 0, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "dokończ to", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch {
				case fmtStr == tmux.Format[managerAgentRow]():
					return tmux.FormatRow("manager", "codex", "codex"), nil
				case fmtStr == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
					return "manager\tcodex\tcodex\n", nil
				case strings.Contains(fmtStr, "@agent_transcript"):
					return strings.Join([]string{transcript, "conv-codex", "codex", "codex", "", ""}, "\x1f") + "\n", nil
				case strings.Contains(fmtStr, "@dev_boss_inbox"):
					return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
				case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
					return "$2-1700000001\n", nil
				default:
					return sock + "\n", nil
				}
			case "list-panes":
				set := map[string]string{
					"#{pane_id}":              "%1",
					"#{session_name}":         "manager",
					"#{session_id}":           "$1",
					"#{window_index}":         "1",
					"#{pane_current_command}": "codex",
					"#{@agent_cmd}":           "codex",
					"#{@agent_state}":         "idle",
					"#{@dev_herd}":            "1",
				}
				var row []string
				for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
					row = append(row, set[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...), nil
			}
			return "", nil
		})
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil || !strings.Contains(err.Error(), "unavailable on codex") {
			t.Fatalf("codex --go = %v, want unavailable on codex", err)
		}
	})

	t.Run("rollback on failed delivery releases claim cleanly", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		const convID = "conv-rollback"
		nonce := recordAgyPageSend(t, sock, "web-rb-1", convID, "dokończ to", 0, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, inbox.AppendAgyPageMarker("dokończ to", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, convID, "agy", "agy")

		g1, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "Dokończ to.", false)
		if err != nil {
			t.Fatalf("first agy --go = %v", err)
		}
		// Delivery fails -> rollback releases page claim, durable claim, session claim, and reserved handoff.
		if err := g1.done(false, now); err != nil {
			t.Fatalf("g1.done(false) = %v", err)
		}
		// Clean retry succeeds and commits.
		g2, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "Dokończ to.", false)
		if err != nil {
			t.Fatalf("retry after rollback = %v", err)
		}
		if g2.h.Source != inbox.SourcePage || g2.h.PageMsgID != "web-rb-1" {
			t.Fatalf("g2 = %+v", g2.h)
		}
		if err := g2.done(true, now); err != nil {
			t.Fatalf("g2.done(true) = %v", err)
		}
		// After committed send, another attempt is refused and does not reopen the spent claim.
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "Dokończ to.", false); err == nil {
			t.Fatal("third attempt after committed send succeeded, want replay refusal")
		}
	})

	t.Run("identical terminal submission in same delivery window cannot steal SourcePage (High #1)", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		const convID = "conv-term-race"

		// /manager records an authenticated send at BeforeOffset=0 with a per-delivery nonce.
		nonce := recordAgyPageSend(t, sock, "web-race-1", convID, "dokończ to", 0, now)

		// Before the page row is written, an identical terminal submission arrives at offset 0 (no nonce).
		termRow := agyTestUserRow(t, 0, now.Add(time.Second), "dokończ to", nil)
		if err := os.WriteFile(transcript, []byte(termRow), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, convID, "agy", "agy")

		// Terminal row MUST be refused (never receives SourcePage) and MUST NOT claim web-race-1.
		if _, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false); err == nil || !strings.Contains(err.Error(), "not correlated") {
			t.Fatalf("identical terminal row during page delivery = %v, want correlation refusal", err)
		}

		// Now the actual /manager page row arrives with the matching per-delivery nonce; it succeeds.
		pageRow := agyTestUserRow(t, 2, now.Add(2*time.Second), inbox.AppendAgyPageMarker("dokończ to", nonce), nil)
		if err := os.WriteFile(transcript, []byte(termRow+pageRow), 0o600); err != nil {
			t.Fatal(err)
		}
		g, err := gateHandOnWithApproval(c, inbox.KindWork, "dokończ to", "", "", "boss-dev", "dokończ to", false)
		if err != nil {
			t.Fatalf("actual /manager row after terminal race = %v, want nil", err)
		}
		if g.h.Source != inbox.SourcePage || g.h.MsgUUID != convID+":step:2" || g.h.PageMsgID != "web-race-1" {
			t.Fatalf("g.h = %+v", g.h)
		}
	})

	t.Run("pageManagerSendWith embeds correlation nonce on Agy and skips slash commands (High #1)", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		const convID = "conv-serve-agy"
		if err := os.WriteFile(transcript, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		var working bool
		c := tmux.NewFake(func(args []string) (string, error) {
			switch args[0] {
			case "display-message":
				fmtStr := args[len(args)-1]
				switch {
				case fmtStr == tmux.Format[managerAgentRow]():
					return tmux.FormatRow("manager", "agy", "agy"), nil
				case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
					return convID + "\x1f" + transcript + "\n", nil
				case fmtStr == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
					return "manager\tagy\tagy\n", nil
				case strings.Contains(fmtStr, "@agent_transcript"):
					return strings.Join([]string{transcript, convID, "agy", "agy", "/tmp/manager-agy.md", convID}, "\x1f") + "\n", nil
				case strings.Contains(fmtStr, "@dev_boss_inbox"):
					return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
				case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
					return "$2-1700000001\n", nil
				default:
					return sock + "\n", nil
				}
			case "capture-pane":
				if working {
					return "────────────────────────────────────────\n>\n────────────────────────────────────────\nesc to cancel\n", nil
				}
				return "────────────────────────────────────────\n>\n────────────────────────────────────────\n? for shortcuts\n", nil
			case "list-panes":
				set := map[string]string{
					"#{pane_id}":              "%1",
					"#{session_name}":         "manager",
					"#{session_id}":           "$1",
					"#{window_index}":         "1",
					"#{pane_current_command}": "agy",
					"#{@agent_cmd}":           "agy",
					"#{@agent_state}":         "idle",
					"#{@dev_herd}":            "1",
				}
				var row []string
				for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
					row = append(row, set[f])
				}
				return tmux.FormatRow(row[:len(row)-1]...), nil
			}
			return "", nil
		})
		resolve := func(*tmux.Client, string) (control.Agent, error) {
			return control.Agent{Pane: "%1", Label: "Agy"}, nil
		}
		var delivered []string
		prompt := func(_ *tmux.Client, _ control.Clock, _, text string) (bool, error) {
			delivered = append(delivered, text)
			if !strings.HasPrefix(strings.TrimSpace(text), "/") {
				working = true
				f, ferr := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
				if ferr != nil {
					return false, ferr
				}
				_, _ = f.WriteString(agyTestUserRow(t, len(delivered)-1, time.Now(), text, nil))
				_ = f.Close()
			}
			return false, nil
		}
		dev := &openbot.Device{ID: "dev-phone-1", Label: "iPhone"}

		// 1. Normal order gets per-delivery correlation marker and passes gateHandOnFull.
		if _, err := pageManagerSendWith(c, control.RealClock, resolve, prompt, "web-e2e-1", "Dokończ to proszę", nil, dev); err != nil {
			t.Fatalf("pageManagerSendWith: %v", err)
		}
		working = false
		if len(delivered) != 1 {
			t.Fatalf("delivered = %v", delivered)
		}
		clean, nonce := inbox.StripAgyPageMarker(delivered[0])
		if clean != "Dokończ to proszę" || len(nonce) != 32 {
			t.Fatalf("delivered[0] = %q -> (%q, %q), want clean text + 32-hex nonce", delivered[0], clean, nonce)
		}
		// Write the exact delivered text into transcript_full.jsonl as agy would.
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, time.Now(), delivered[0], nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		g, err := gateHandOnFull(c, inbox.KindWork, "Dokończ to", "", "", "e2e", "boss-dev", "Dokończ to.", false)
		if err != nil {
			t.Fatalf("e2e gateHandOnFull = %v, want nil", err)
		}
		if g.h.Source != inbox.SourcePage || g.h.PageMsgID != "web-e2e-1" {
			t.Fatalf("g.h = %+v", g.h)
		}

		// 2. Slash command (/clear) does NOT get a correlation marker.
		if _, err := pageManagerSendWith(c, control.RealClock, resolve, prompt, "web-e2e-slash", "/clear", nil, dev); err != nil {
			t.Fatalf("pageManagerSendWith(/clear): %v", err)
		}
		if len(delivered) != 2 || delivered[1] != "/clear" {
			t.Fatalf("slash command delivered = %q, want exact /clear", delivered[1])
		}
	})

	t.Run("concurrent --go and --command on same turn allow strictly one delivery (Medium #5)", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		const convID = "conv-concurrent"
		nonce := recordAgyPageSend(t, sock, "web-conc-1", convID, "Dokończ pracę na bossach", 0, now)
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, inbox.AppendAgyPageMarker("Dokończ pracę na bossach", nonce), nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, convID, "agy", "agy")

		start := make(chan struct{})
		var wg sync.WaitGroup
		var gGo, gCmd *handOn
		var errGo, errCmd error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			gGo, errGo = gateHandOnFull(c, inbox.KindWork, "Dokończ pracę", "", "", "go", "boss-a", "Dokończ pracę: brief a", false)
		}()
		go func() {
			defer wg.Done()
			<-start
			gCmd, errCmd = gateHandOnFull(c, inbox.KindWork, "", "Dokończ pracę", "", "cmd", "boss-b", "brief b", false)
		}()
		close(start)
		wg.Wait()

		wins := 0
		if errGo == nil && gGo != nil {
			wins++
			if err := gGo.done(true, now); err != nil {
				t.Fatalf("gGo.done: %v", err)
			}
		}
		if errCmd == nil && gCmd != nil {
			wins++
			if err := gCmd.done(true, now); err != nil {
				t.Fatalf("gCmd.done: %v", err)
			}
		}
		if wins != 1 {
			t.Fatalf("concurrent --go and --command wins = %d (errGo=%v, errCmd=%v), want strictly 1", wins, errGo, errCmd)
		}
		// Winner's handoff is persisted; another attempt on the same turn is refused.
		if _, err := gateHandOnFull(c, inbox.KindWork, "Dokończ pracę", "", "", "", "boss-c", "Dokończ pracę: brief c", false); err == nil {
			t.Fatal("subsequent --go after concurrent race succeeded, want replay refusal")
		}
	})
}

func TestAgyManagerPageTextWithImageE2E(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	img := serve.ManagerImage{Ext: ".png", SHA256: "deadbeef", Data: pngBytes}

	t.Run("pageManagerSendWith embeds nonce on text+image, skips nonce on image-only, and passes --go/--command for kept-path and media forms", func(t *testing.T) {
		for _, mode := range []string{"kept-path", "media-stripped"} {
			t.Run(mode, func(t *testing.T) {
				tmp := t.TempDir()
				t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
				t.Setenv("TMUX_PANE", "%1")
				sock := filepath.Join(tmp, "tmux.sock")
				transcript := filepath.Join(tmp, "transcript_full.jsonl")
				const convID = "conv-agy-img-" + "e2e"
				if err := os.WriteFile(transcript, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				var working bool
				c := tmux.NewFake(func(args []string) (string, error) {
					switch args[0] {
					case "display-message":
						fmtStr := args[len(args)-1]
						switch {
						case fmtStr == tmux.Format[managerAgentRow]():
							return tmux.FormatRow("manager", "agy", "agy"), nil
						case fmtStr == "#{@agent_session}\x1f#{@agent_transcript}":
							return convID + "\x1f" + transcript + "\n", nil
						case fmtStr == "#{session_name}\t#{@dev_boss_agent}\t#{pane_current_command}":
							return "manager\tagy\tagy\n", nil
						case strings.Contains(fmtStr, "@agent_transcript"):
							return strings.Join([]string{transcript, convID, "agy", "agy", "/tmp/manager-agy.md", convID}, "\x1f") + "\n", nil
						case strings.Contains(fmtStr, "@dev_boss_inbox"):
							return tmux.FormatRow("$1", "1700000000", "manager", "1", "", sock), nil
						case strings.Contains(fmtStr, "#{session_id}-#{session_created}"):
							return "$2-1700000001\n", nil
						default:
							return sock + "\n", nil
						}
					case "capture-pane":
						if working {
							return "────────────────────────────────────────\n>\n────────────────────────────────────────\nesc to cancel\n", nil
						}
						return "────────────────────────────────────────\n>\n────────────────────────────────────────\n? for shortcuts\n", nil
					case "list-panes":
						set := map[string]string{
							"#{pane_id}":              "%1",
							"#{session_name}":         "manager",
							"#{session_id}":           "$1",
							"#{window_index}":         "1",
							"#{pane_current_command}": "agy",
							"#{@agent_cmd}":           "agy",
							"#{@agent_state}":         "idle",
							"#{@dev_herd}":            "1",
						}
						var row []string
						for _, f := range strings.Split(args[len(args)-1], tmux.Sep) {
							row = append(row, set[f])
						}
						return tmux.FormatRow(row[:len(row)-1]...), nil
					case "show-options":
						return "", nil
					}
					return "", nil
				})
				resolve := func(_ *tmux.Client, _ string) (control.Agent, error) {
					return control.Agent{Pane: "%1", Label: "Agy"}, nil
				}
				var delivered []string
				prompt := func(_ *tmux.Client, _ control.Clock, _ string, text string) (bool, error) {
					delivered = append(delivered, text)
					working = true
					f, ferr := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
					if ferr != nil {
						return false, ferr
					}
					_, _ = f.WriteString(agyTestUserRow(t, 100+len(delivered), time.Now(), text, nil))
					_ = f.Close()
					return false, nil
				}
				dev := &openbot.Device{ID: "dev-phone-1", Label: "iPhone"}

				// 1. Text + image on Agy embeds correlation nonce.
				const userText = "Napraw ten przycisk z ekranu"
				if _, err := pageManagerSendWith(c, control.RealClock, resolve, prompt, "web-img-go", userText, []serve.ManagerImage{img}, dev); err != nil {
					t.Fatalf("pageManagerSendWith(text+image): %v", err)
				}
				working = false
				if len(delivered) != 1 {
					t.Fatalf("delivered = %v", delivered)
				}
				cleanDelivered, nonce := inbox.StripAgyPageMarker(delivered[0])
				if len(nonce) != 32 || !strings.HasPrefix(cleanDelivered, userText+"\n\n") {
					t.Fatalf("delivered[0] = %q -> clean=%q nonce=%q", delivered[0], cleanDelivered, nonce)
				}

				var row string
				if mode == "kept-path" {
					row = agyTestUserRow(t, 0, time.Now(), delivered[0], nil)
				} else {
					// agy moved the image path into media, leaving user text + marker in content.
					row = agyTestUserRow(t, 0, time.Now(), inbox.AppendAgyPageMarker(userText, nonce), []map[string]string{{"mime_type": "image/png"}})
				}
				if err := os.WriteFile(transcript, []byte(row), 0o600); err != nil {
					t.Fatal(err)
				}

				// --go passes with SourcePage, PageMsgID, and #H<n> + /stop notice.
				g, err := gateHandOnFull(c, inbox.KindWork, "Napraw ten przycisk", "", "", "e2e img", "boss-dev", "Napraw ten przycisk.", false)
				if err != nil {
					t.Fatalf("gateHandOnFull(--go text+image): %v", err)
				}
				if g.h.Source != inbox.SourcePage || g.h.PageMsgID != "web-img-go" || !strings.HasPrefix(g.h.ID, "H") {
					t.Fatalf("g.h = %+v, want Source=page PageMsgID=web-img-go ID=H*", g.h)
				}
				var out bytes.Buffer
				g.printNotice(&out)
				if !strings.Contains(out.String(), "/stop "+g.h.ID) {
					t.Fatalf("notice = %q, want /stop %s", out.String(), g.h.ID)
				}
				if err := g.done(true, time.Now()); err != nil {
					t.Fatalf("g.done: %v", err)
				}

				// Replay on a new step with same nonce/text is refused.
				rowReplay := agyTestUserRow(t, 2, time.Now().Add(time.Second), delivered[0], nil)
				if err := os.WriteFile(transcript, []byte(row+rowReplay), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := gateHandOnFull(c, inbox.KindWork, "Napraw ten przycisk", "", "", "", "boss-other", "Napraw ten przycisk: brief", false); err == nil || !strings.Contains(err.Error(), "replay refused") {
					t.Fatalf("replay err = %v, want replay refused", err)
				}

				// 2. --command on a fresh text+image send passes for two bosses.
				const batchText = "Sprawdź i popraw oba serwisy"
				if _, err := pageManagerSendWith(c, control.RealClock, resolve, prompt, "web-img-cmd", batchText, []serve.ManagerImage{img}, dev); err != nil {
					t.Fatalf("pageManagerSendWith(batch text+image): %v", err)
				}
				working = false
				rowCmd := agyTestUserRow(t, 4, time.Now().Add(2*time.Second), delivered[1], nil)
				if err := os.WriteFile(transcript, []byte(row+rowReplay+rowCmd), 0o600); err != nil {
					t.Fatal(err)
				}
				gA, err := gateHandOnFull(c, inbox.KindWork, "", "Sprawdź i popraw", "", "", "boss-a", "Sprawdź i popraw serwis A", false)
				if err != nil {
					t.Fatalf("gateHandOnFull(--command boss-a): %v", err)
				}
				if err := gA.done(true, time.Now()); err != nil {
					t.Fatal(err)
				}
				gB, err := gateHandOnFull(c, inbox.KindWork, "", "Sprawdź i popraw", "", "", "boss-b", "Sprawdź i popraw serwis B", false)
				if err != nil {
					t.Fatalf("gateHandOnFull(--command boss-b): %v", err)
				}
				if gB.h.Source != inbox.SourcePage || gB.h.PageMsgID != "web-img-cmd" {
					t.Fatalf("gB.h = %+v", gB.h)
				}
				if err := gB.done(true, time.Now()); err != nil {
					t.Fatal(err)
				}

				// 3. Image-only send on Agy does NOT get a correlation nonce.
				if _, err := pageManagerSendWith(c, control.RealClock, resolve, prompt, "web-img-only", "", []serve.ManagerImage{img}, dev); err != nil {
					t.Fatalf("pageManagerSendWith(image-only): %v", err)
				}
				if _, onlyNonce := inbox.StripAgyPageMarker(delivered[2]); onlyNonce != "" {
					t.Fatalf("image-only got unexpected nonce %q in %q", onlyNonce, delivered[2])
				}
			})
		}
	})

	t.Run("tmux terminal text+image and wrong nonce refused on agy", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
		t.Setenv("TMUX_PANE", "%1")
		sock := filepath.Join(tmp, "tmux.sock")
		transcript := filepath.Join(tmp, "transcript_full.jsonl")
		if err := os.WriteFile(transcript, []byte(agyTestUserRow(t, 0, now, "Napraw to\n\n/tmp/terminal.png", nil)), 0o600); err != nil {
			t.Fatal(err)
		}
		c := newAgyManagerFakeTmux(sock, transcript, "conv-term-img", "agy", "agy")
		if _, err := gateHandOnFull(c, inbox.KindWork, "Napraw to", "", "", "", "boss-dev", "Napraw to", false); err == nil || !strings.Contains(err.Error(), "only authenticated /manager page messages") {
			t.Fatalf("tmux terminal text+image on agy = %v, want page-only refusal", err)
		}
	})
}
