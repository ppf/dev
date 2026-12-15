package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// A manager's step without text is no message: it takes no place in a page, and a long run of them hides no earlier message.
func TestReadManagerFeedLeavesOutStepsWithoutText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	sessions := []ManagerSession{{SessionID: "s", Agent: "claude", TranscriptPath: path}}
	write := func(rows ...string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	say := func(id string) string {
		return `{"type":"assistant","uuid":"` + id + `","message":{"content":[{"type":"text","text":"` + id + `"},{"type":"tool_use","id":"t","name":"Bash","input":{}}]}}`
	}
	step := func(id string, size int) string {
		return `{"type":"assistant","uuid":"` + id + `","message":{"content":[{"type":"text","text":" \n"},{"type":"tool_use","id":"t","name":"Bash","input":{"command":"` + strings.Repeat("x", size) + `"}}]}}`
	}
	read := func(cursor string, limit int, more bool, want ...string) string {
		t.Helper()
		feed, err := ReadManagerFeed(sessions, cursor, limit, "")
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, m := range feed.Messages {
			got = append(got, m.Text)
			if m.ToolSummary != "1 tool call" {
				t.Errorf("%s has the tool summary %q", m.Text, m.ToolSummary)
			}
		}
		if strings.Join(got, " ") != strings.Join(want, " ") || feed.HasMore != more {
			t.Errorf("from %q: got %q, more %v, want %q, more %v", cursor, got, feed.HasMore, want, more)
		}
		return feed.NextCursor
	}

	rows := []string{say("one"), step("a", 1), step("b", 1), say("two"), step("c", 1), say("three"), step("d", 1)}
	write(rows...)
	read("", 2, true, "two", "three")
	read("", 3, false, "one", "two", "three")
	next := read("s:0", 2, true, "one", "two")
	end := read(next, 2, false, "three")

	// Only steps since the last look: nothing new, and the next message comes
	rows = append(rows, step("e", 1), step("f", 1))
	write(rows...)
	end = read(end, 2, false)
	write(append(rows, say("four"))...)
	read(end, 2, false, "four")

	// Steps longer than one read, as many small ones and as one line
	small := []string{say("one")}
	for i := range 50 {
		small = append(small, step("s"+strconv.Itoa(i), maxFeedReadBytes/10))
	}
	write(small...)
	end = read("", 80, false, "one")
	write(append(small, say("two"))...)
	read(end, 80, false, "two")
	write(say("one"), step("big", 3*maxFeedReadBytes))
	read("", 80, false, "one")
	write(step("big", 3*maxFeedReadBytes))
	read("", 80, false)

	// A page fills up from further back, each message once
	big := step("big", maxFeedReadBytes)
	write(say("one"), say("two"), big, say("three"), big, say("four"))
	read("", 80, false, "one", "two", "three", "four")
	read("", 3, true, "two", "three", "four")
	read("gone:999999999", 80, false, "one", "two", "three", "four")

	// A message at a chunk's edge, and an unfinished last line longer than a chunk: the cursor is after the last whole line
	two := say("two")
	for _, d := range []int{0, 1, 20, len(two) - 1, len(two), len(two) + 1} {
		write(say("one"), two, strings.Repeat("x", maxFeedReadBytes-d-1))
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if next, want := read("", 80, false, "one", "two"), "s:"+strconv.FormatInt(info.Size(), 10); next != want {
			t.Errorf("%d before the edge: next %q, want %q", d, next, want)
		}
	}
	whole := say("one") + "\n" + two + "\n"
	if err := os.WriteFile(path, []byte(whole+strings.Repeat("x", 3*maxFeedReadBytes)), 0o600); err != nil {
		t.Fatal(err)
	}
	if next, want := read("", 80, false, "one", "two"), "s:"+strconv.Itoa(len(whole)); next != want {
		t.Errorf("a long unfinished line: next %q, want %q", next, want)
	}

	// An unfinished last line comes once it is complete
	line := say("later")
	if err := os.WriteFile(path, []byte(say("one")+"\n"+line[:40]), 0o600); err != nil {
		t.Fatal(err)
	}
	end = read("", 80, false, "one")
	end = read(end, 80, false)
	write(say("one"), line)
	read(end, 80, false, "later")
}

func TestReadManagerFeedNewSessions(t *testing.T) {
	dir := t.TempDir()
	var sessions []ManagerSession
	add := func(id, rows string) {
		t.Helper()
		path := filepath.Join(dir, id)
		if rows != "" {
			if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		sessions = append(sessions, ManagerSession{SessionID: id, TranscriptPath: path})
	}
	user := func(id string) string {
		return `{"type":"user","uuid":"` + id + `","message":{"content":"` + id + `"}}` + "\n"
	}
	step := func(size int) string {
		return `{"type":"assistant","message":{"content":[{"type":"tool_use","input":"` + strings.Repeat("x", size) + `"}]}}` + "\n"
	}
	read := func(cursor string, limit int) (ids []string, next string) {
		t.Helper()
		feed, err := ReadManagerFeed(sessions, cursor, limit, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range feed.Messages {
			ids = append(ids, m.ID)
		}
		return ids, feed.NextCursor
	}

	add("a", "") // not written yet
	if ids, next := read("", 80); len(ids) != 0 || next != "a:0" {
		t.Errorf("no transcript yet: %q, next %q", ids, next)
	}
	add("b", step(1))
	add("c", user("c1")+step(3*maxFeedReadBytes)+user("c2"))

	want := []string{"divider:b", "divider:c", "c1", "c2"}
	if ids, _ := read("a:0", 80); !slices.Equal(ids, want) {
		t.Errorf("got %q, want %q", ids, want)
	}
	// A page that ends between the dividers loses nothing
	first, next := read("a:0", 2)
	rest, _ := read(next, 80)
	if got := append(first, rest...); !slices.Equal(got, want) {
		t.Errorf("in two pages %q, want %q", got, want)
	}
}

func TestReadManagerFeedAgyAndMixedSessions(t *testing.T) {
	dir := t.TempDir()
	home := "/Users/alice"
	claudeFile := filepath.Join(dir, "claude-1.jsonl")
	agyFile := filepath.Join(dir, "transcript_full.jsonl")

	claudeLines := strings.Join([]string{
		`{"type":"user","uuid":"cu1","timestamp":"2026-12-08T10:00:00Z","message":{"content":"Status on Claude?"}}`,
		`{"type":"assistant","uuid":"ca1","timestamp":"2026-12-08T10:00:05Z","message":{"content":[{"type":"text","text":"All clear on Claude."}]}}`,
	}, "\n") + "\n"
	agyLines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T11:00:00Z","content":"<USER_REQUEST>\nCheck /Users/alice/dev now\n<!-- dev-page:0123456789abcdef0123456789abcdef -->\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nCurrent time: 11:00\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-08T11:00:00Z","content":"SECRET_SYSTEM_PROMPT_RULES"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T11:00:02Z","thinking":"internal thought","tool_calls":[{"name":"run_command"}]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-08T11:00:03Z","content":"RAW_TOOL_STDOUT_SECRET"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T11:00:05Z","content":"Checked /Users/alice/dev — green.","tool_calls":[{"name":"read_file"},{"name":"run_command"}]}`,
		`{"step_index":5,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-08T11:01:00Z","content":"[dev boss inbox]\nboss-dev finished: PR #99 ready"}`,
		`{"step_index":6,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-12-08T11:02:00Z","content":"# Compacted"}`,
	}, "\n") + "\n"

	if err := os.WriteFile(claudeFile, []byte(claudeLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyFile, []byte(agyLines), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions := []ManagerSession{
		{SessionID: "c1", Agent: "claude", TranscriptPath: claudeFile, ArchivedAt: 1700000000},
		{SessionID: "a1", Agent: "agy", TranscriptPath: agyFile},
	}

	feed, err := ReadManagerFeed(sessions, "c1:0", 50, home)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := jsonMarshalString(feed)
	for _, leaked := range []string{"SECRET_SYSTEM_PROMPT_RULES", "RAW_TOOL_STDOUT_SECRET", "internal thought", "/Users/alice", "<USER_REQUEST>", "<ADDITIONAL_METADATA>", "dev-page:", "0123456789abcdef"} {
		if strings.Contains(raw, leaked) {
			t.Fatalf("agy feed leaked %q: %s", leaked, raw)
		}
	}
	// Expect: cu1, ca1, divider:a1, a1:step:0 (user), a1:step:4 (manager, 2 tool calls), a1:step:5 (inbox_pill), a1:step:6 (compacted divider)
	if len(feed.Messages) != 7 {
		t.Fatalf("got %d messages, want 7: %+v", len(feed.Messages), feed.Messages)
	}
	if feed.Messages[3].Role != "user" || feed.Messages[3].Text != "Check ~/dev now" {
		t.Errorf("agy user msg = %+v", feed.Messages[3])
	}
	if feed.Messages[4].Role != "manager" || feed.Messages[4].Text != "Checked ~/dev — green." || feed.Messages[4].ToolSummary != "2 tool calls" {
		t.Errorf("agy manager msg = %+v", feed.Messages[4])
	}
	if feed.Messages[5].Kind != "inbox_pill" || !strings.Contains(feed.Messages[5].Text, "boss-dev finished") {
		t.Errorf("agy inbox pill = %+v", feed.Messages[5])
	}
	if feed.Messages[6].Kind != "divider" || feed.Messages[6].Text != "— Context compacted —" {
		t.Errorf("agy checkpoint divider = %+v", feed.Messages[6])
	}

	// Delta append on agy transcript emits only the new reply.
	f, err := os.OpenFile(agyFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"step_index":7,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-08T11:03:00Z","content":"Delta reply."}` + "\n")
	_ = f.Close()

	delta, err := ReadManagerFeed(sessions, feed.NextCursor, 50, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Messages) != 1 || delta.Messages[0].Role != "manager" || delta.Messages[0].Text != "Delta reply." {
		t.Fatalf("agy delta = %+v", delta)
	}
}

func jsonMarshalString(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func TestReadManagerFeedCodex(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	path := filepath.Join(dir, "transcript.jsonl")
	event := func(kind, text string) string {
		return `{"timestamp":"2026-12-15T10:00:00Z","type":"event_msg","payload":{"type":"` + kind + `","message":"` + text + `"}}` + "\n"
	}
	shot := dir + "/dev/screenshots/web-0123456789abcdef0123456789abcdef-1.png"
	rows := event("user_message", "Hello") + event("agent_message", "Hi "+dir+"/file") +
		event("exec_command_end", strings.Repeat("x", maxFeedReadBytes)) +
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hi"}]}}` + "\n" +
		event("agent_reasoning", "private") + event("exec_command_end", "private") + event("hook_completed", "private") +
		event("user_message", "[dev boss inbox] batch bm1, private") + event("user_message", "<system-reminder>private") +
		event("user_message", "check\\n"+shot) + event("user_message", shot) + event("agent_message", "again") + event("agent_message", "again")
	if err := os.WriteFile(path, []byte(rows+`{"type":"event_msg"`), 0600); err != nil {
		t.Fatal(err)
	}
	sessions := []ManagerSession{{SessionID: "old"}, {Agent: "codex", SessionID: "live", TranscriptPath: path}}
	read := func(cursor string, limit int) ManagerFeed {
		t.Helper()
		f, err := ReadManagerFeed(sessions, cursor, limit, dir)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := read("", 20)
	m := f.Messages
	if len(m) != 6 || m[0].Role != "user" || m[0].Text != "Hello" || m[1].Role != "manager" || m[1].Text != "Hi ~/file" || m[1].Timestamp == 0 || m[2].Text != "check" || m[3].Text != "" || m[4].ID == m[5].ID {
		t.Fatalf("feed %+v", f)
	}
	for _, msg := range m[2:4] {
		if len(msg.Images) != 1 || msg.Images[0].ID != filepath.Base(shot) {
			t.Fatalf("images %+v", msg)
		}
	}
	if f.NextCursor != "live:"+strconv.Itoa(len(rows)) || len(read(f.NextCursor, 20).Messages) != 0 {
		t.Fatal("partial line advanced or replayed")
	}
	cursor := "old:0"
	var ids []string
	for range 8 {
		page := read(cursor, 2)
		for _, msg := range page.Messages {
			ids = append(ids, msg.ID)
		}
		cursor = page.NextCursor
		if !page.HasMore {
			break
		}
	}
	want := []string{"divider:live"}
	for _, msg := range m {
		want = append(want, msg.ID)
	}
	if !slices.Equal(ids, want) {
		t.Errorf("reconnect %v, want %v", ids, want)
	}
}

func TestCodexFeedImagePrivacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout")
	rows := `{"type":"event_msg","payload":{"type":"user_message","images":["private-data"],"local_images":["/private/file.png"]}}
{"type":"event_msg","payload":{"type":"agent_message","message":"Read \"/private/a b.png\" here. report.png is ready"}}
`
	if err := os.WriteFile(path, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := ReadManagerFeed([]ManagerSession{{SessionID: "thread", Agent: "codex", TranscriptPath: path}}, "", 5, "")
	if err != nil || len(f.Messages) != 2 || f.Messages[0].Text != "[image] [image]" || f.Messages[1].Text != "Read [image] here. report.png is ready" {
		t.Errorf("images %+v %v", f, err)
	}
}

func TestCodexFeedStopsAtFullPage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout")
	row := `{"type":"event_msg","payload":{"type":"agent_message","message":"test"}}` + "\n"
	if err := os.WriteFile(path, []byte(row), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := ReadManagerFeed([]ManagerSession{{SessionID: "thread", Agent: "codex", TranscriptPath: path}, {SessionID: "later", Agent: "codex", TranscriptPath: path + "/invalid"}}, "thread:0", 1, "")
	if err != nil || !f.HasMore || len(f.Messages) != 1 {
		t.Errorf("page %+v %v", f, err)
	}
}
