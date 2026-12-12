package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadManagerFeedFiltersAndCursors(t *testing.T) {
	dir := t.TempDir()
	home := "/Users/alice"
	s1 := filepath.Join(dir, "s1.jsonl")
	s2 := filepath.Join(dir, "s2.jsonl")

	lines1 := strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-06T12:00:00Z","message":{"content":"Start check in /Users/alice/dev"}}`,
		`{"type":"user","uuid":"u-inbox","timestamp":"2026-12-06T12:00:05Z","message":{"content":"[dev boss inbox]\nboss-dev finished: PR #12 ready\nboss-vitay: waiting"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-06T12:00:10Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"cat /etc/passwd"}},{"type":"text","text":"Checking boss status in /Users/alice/dev."}]}}`,
		`{"type":"user","uuid":"tr1","timestamp":"2026-12-06T12:00:11Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"SECRET_ENV=topsecretvalue"}]}}`,
		`{"type":"user","uuid":"c1","isCompactSummary":true,"timestamp":"2026-12-06T12:00:20Z","message":{"content":"Compacted"}}`,
	}, "\n") + "\n"
	lines2 := strings.Join([]string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-06T12:00:00Z","message":{"content":"Start check in /Users/alice/dev"}}`, // duplicate UUID across resume
		`{"type":"user","uuid":"u2","timestamp":"2026-12-06T12:01:00Z","message":{"content":"Any blockers?"}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-12-06T12:01:05Z","message":{"content":[{"type":"text","text":"All clear."}]}}`,
	}, "\n") + "\n"

	if err := os.WriteFile(s1, []byte(lines1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte(lines2), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions := []ManagerSession{
		{SessionID: "s1", Agent: "claude", TranscriptPath: s1},
		{SessionID: "s2", Agent: "claude", TranscriptPath: s2, ArchivedAt: 1700000100},
	}

	feed, err := ReadManagerFeed(sessions, "s1:0", 50, home)
	if err != nil {
		t.Fatal(err)
	}
	joined, _ := jsonMarshalString(feed)
	if strings.Contains(joined, "SECRET_ENV") || strings.Contains(joined, "/Users/alice") || strings.Contains(joined, "/etc/passwd") {
		t.Fatalf("leaked tool output or home dir: %s", joined)
	}
	if len(feed.Messages) != 7 {
		// u1(chat), u-inbox(inbox_pill), a1(chat), c1(divider), divider(s2), u2(chat), a2(chat) — tr1 filtered, u1 in s2 deduped!
		t.Fatalf("got %d messages, want 7: %+v", len(feed.Messages), feed.Messages)
	}
	if feed.Messages[1].Kind != "inbox_pill" || feed.Messages[2].ToolSummary != "1 tool call" || feed.Messages[3].Kind != "divider" || feed.Messages[4].Kind != "divider" {
		t.Fatalf("unexpected normalized kinds: %+v", feed.Messages)
	}

	// Delta append after cursor emits only newly appended complete line
	f, err := os.OpenFile(s2, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"user","uuid":"u3","timestamp":"2026-12-06T12:02:00Z","message":{"content":"Thanks"}}` + "\n")
	_ = f.Close()

	delta, err := ReadManagerFeed(sessions, feed.NextCursor, 50, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Messages) != 1 || delta.Messages[0].Text != "Thanks" {
		t.Fatalf("delta = %+v", delta)
	}

	// Incremental cursor pagination with small limit must set HasMore=true and advance to the last returned message.
	p1, err := ReadManagerFeed(sessions[:1], "s1:0", 2, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(p1.Messages) != 2 || !p1.HasMore {
		t.Fatalf("page 1 = %d msgs, hasMore=%v", len(p1.Messages), p1.HasMore)
	}
	p2, err := ReadManagerFeed(sessions[:1], p1.NextCursor, 10, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(p2.Messages) != 2 || p2.HasMore {
		t.Fatalf("page 2 = %d msgs, hasMore=%v (%+v)", len(p2.Messages), p2.HasMore, p2.Messages)
	}
	if p1.Messages[0].ID != "u1" || p1.Messages[1].ID != "u-inbox" || p2.Messages[0].ID != "a1" || p2.Messages[1].ID != "c1" {
		t.Fatalf("paginated order mismatch: p1=%+v p2=%+v", p1.Messages, p2.Messages)
	}

	// Cut landing directly on cross-session divider (limit=5: u1, u-inbox, a1, c1, divider:s2) must drop divider
	// and rewind cursor so page 2 starts with divider:s2 and does not skip s2 messages.
	s2Clean := filepath.Join(dir, "s2clean.jsonl")
	if err := os.WriteFile(s2Clean, []byte(`{"type":"user","uuid":"u2b","timestamp":"2026-12-06T12:01:00Z","message":{"content":"Followup"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cutSessions := []ManagerSession{
		{SessionID: "s1", Agent: "claude", TranscriptPath: s1},
		{SessionID: "s2clean", Agent: "claude", TranscriptPath: s2Clean, ArchivedAt: 1700000100},
	}
	d1, err := ReadManagerFeed(cutSessions, "s1:0", 5, home)
	if err != nil {
		t.Fatal(err)
	}
	if !d1.HasMore || len(d1.Messages) != 4 || d1.Messages[len(d1.Messages)-1].ID != "c1" {
		t.Fatalf("divider cut d1 = %+v, want 4 msgs ending at c1 before cross-session divider", d1)
	}
	d2, err := ReadManagerFeed(cutSessions, d1.NextCursor, 10, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(d2.Messages) != 2 || d2.Messages[0].ID != "divider:s2clean" || d2.Messages[1].ID != "u2b" {
		t.Fatalf("after divider rewind d2 = %+v", d2.Messages)
	}
}

func TestReadManagerFeedAgy(t *testing.T) {
	dir := t.TempDir()
	home := "/Users/alice"
	tr := filepath.Join(dir, "agy.jsonl")
	lines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-07T08:00:00Z","content":"<USER_REQUEST>\nCheck /Users/alice/dev status\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime: now\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nmodel\n</USER_SETTINGS_CHANGE>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-07T08:00:02Z","thinking":"secret chain of thought","tool_calls":[{"name":"run_command","args":{"CommandLine":"cat /etc/passwd"}}],"content":""}`,
		`{"step_index":2,"source":"MODEL","type":"GENERIC","created_at":"2026-12-07T08:00:03Z","content":"SECRET_OUTPUT=do_not_leak"}`,
		`{"step_index":3,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-07T08:00:04Z","content":"<USER_REQUEST>\n[dev boss inbox]\nboss-dev finished: PR #12 ready\n</USER_REQUEST>"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-07T08:00:05Z","thinking":"more thinking","content":"Checking boss status in /Users/alice/dev.","tool_calls":[{"name":"run_command"},{"name":"read_file"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(tr, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	// Test auto-detection when Agent is empty, plus explicit Agent: "agy".
	for _, agentKind := range []string{"", "agy"} {
		feed, err := ReadManagerFeed([]ManagerSession{{SessionID: "conv-agy", Agent: agentKind, TranscriptPath: tr}}, "conv-agy:0", 50, home)
		if err != nil {
			t.Fatal(err)
		}
		joined, _ := jsonMarshalString(feed)
		for _, forbidden := range []string{"SECRET_OUTPUT", "secret chain of thought", "cat /etc/passwd", "/Users/alice", "ADDITIONAL_METADATA", "USER_SETTINGS_CHANGE"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("agent=%q leaked %q in %s", agentKind, forbidden, joined)
			}
		}
		if len(feed.Messages) != 4 {
			t.Fatalf("agent=%q got %d messages, want 4: %+v", agentKind, len(feed.Messages), feed.Messages)
		}
		if feed.Messages[0].Role != "user" || feed.Messages[0].Text != "Check ~/dev status" {
			t.Fatalf("msg[0] = %+v", feed.Messages[0])
		}
		if feed.Messages[1].Role != "manager" || feed.Messages[1].ToolSummary != "1 tool call" || feed.Messages[1].Text != "" {
			t.Fatalf("msg[1] = %+v", feed.Messages[1])
		}
		if feed.Messages[2].Role != "system" || feed.Messages[2].Kind != "inbox_pill" || feed.Messages[2].Text != "boss-dev finished: PR #12 ready" {
			t.Fatalf("msg[2] = %+v", feed.Messages[2])
		}
		if feed.Messages[3].Role != "manager" || feed.Messages[3].ToolSummary != "2 tool calls" || feed.Messages[3].Text != "Checking boss status in ~/dev." {
			t.Fatalf("msg[3] = %+v", feed.Messages[3])
		}
	}

	// Incremental delta append.
	feed, err := ReadManagerFeed([]ManagerSession{{SessionID: "conv-agy", Agent: "agy", TranscriptPath: tr}}, "conv-agy:0", 50, home)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":5,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-07T08:01:00Z","content":"Next?"}` + "\n")
	_ = f.Close()

	delta, err := ReadManagerFeed([]ManagerSession{{SessionID: "conv-agy", Agent: "agy", TranscriptPath: tr}}, feed.NextCursor, 50, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Messages) != 1 || delta.Messages[0].Text != "Next?" {
		t.Fatalf("delta = %+v", delta)
	}

	// Truncated row missing </USER_REQUEST> must drop <truncated ...> and trailing </ADDITIONAL_METADATA>.
	f, err = os.OpenFile(tr, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":6,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-07T08:02:00Z","content":"<USER_REQUEST>\nKeep this prefix\n<truncated 500 bytes>secret_meta\n</ADDITIONAL_METADATA>"}` + "\n")
	_ = f.Close()

	truncDelta, err := ReadManagerFeed([]ManagerSession{{SessionID: "conv-agy", Agent: "agy", TranscriptPath: tr}}, delta.NextCursor, 50, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(truncDelta.Messages) != 1 || truncDelta.Messages[0].Text != "Keep this prefix" {
		t.Fatalf("truncated delta = %+v", truncDelta)
	}
}

func jsonMarshalString(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
