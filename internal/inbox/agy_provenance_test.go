package inbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func agyUserLine(t *testing.T, step int, source, createdAt, body, tail string, media any) string {
	t.Helper()
	content := "<USER_REQUEST>\n" + body + "\n</USER_REQUEST>" + tail
	row := map[string]any{
		"step_index": step,
		"source":     source,
		"type":       "USER_INPUT",
		"status":     "DONE",
		"created_at": createdAt,
		"content":    content,
	}
	if media != nil {
		row["media"] = media
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func agyRawUserLine(t *testing.T, step *int, source, createdAt, content string) string {
	t.Helper()
	row := map[string]any{
		"source":     source,
		"type":       "USER_INPUT",
		"status":     "DONE",
		"created_at": createdAt,
		"content":    content,
	}
	if step != nil {
		row["step_index"] = *step
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func agySystemSDKLine(t *testing.T, step int, content string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"step_index": step,
		"source":     "SYSTEM_SDK",
		"type":       "SYSTEM_MESSAGE",
		"status":     "DONE",
		"created_at": "2026-12-09T20:00:35Z",
		"content":    content,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func agyPlannerLine(t *testing.T, step int, toolNames ...string) string {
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
		"created_at": "2026-12-09T20:00:36Z",
	}
	if len(calls) > 0 {
		row["tool_calls"] = calls
	}
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeAgyFixture(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	data := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLatestAgyGoAndCommandPositive(t *testing.T) {
	metaTail := "\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-09T21:00:35+01:00.\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nModel Selection\n</USER_SETTINGS_CHANGE>"
	line0 := agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:10Z", "cześć, jaki status?", metaTail, nil)
	line1 := agySystemSDKLine(t, 1, "[dev] Standing rules ... dokończ to")
	line2 := agyPlannerLine(t, 2, "run_command")
	body2 := "  Dokończ to proszę,\nżółć i gęślą jaźń — zrób PR!  "
	line3 := agyUserLine(t, 5, "USER_EXPLICIT", "2026-12-09T20:01:15Z", body2, metaTail, nil)
	line4 := agySystemSDKLine(t, 6, "hook injected after user input")
	line5 := agyPlannerLine(t, 7, "read_file")

	p := writeAgyFixture(t, line0, line1, line2, line3, line4, line5)
	convID := "conv-agy-123"

	g, err := LatestAgyGo(p, convID, "Dokończ to")
	if err != nil {
		t.Fatalf("LatestAgyGo: %v", err)
	}
	if g.UUID != "conv-agy-123:step:5" {
		t.Errorf("UUID = %q, want conv-agy-123:step:5", g.UUID)
	}
	// RawText preserves exact whitespace (no TrimSpace) so CanonicalUserText/TextSHA256 matches /manager UserSendRecord.
	if g.RawText != body2 {
		t.Errorf("RawText = %q, want %q", g.RawText, body2)
	}
	if g.Source != "" {
		t.Errorf("Source = %q, want empty until ClaimPageUserSend binds SourcePage", g.Source)
	}
	wantOffset := int64(len(line0) + 1 + len(line1) + 1 + len(line2) + 1)
	if g.Offset != wantOffset {
		t.Errorf("Offset = %d, want %d", g.Offset, wantOffset)
	}
	if g.PrevHumanOffset != 0 {
		t.Errorf("PrevHumanOffset = %d, want 0", g.PrevHumanOffset)
	}
	if len(g.PriorHumans) != 1 {
		t.Fatalf("len(PriorHumans) = %d, want 1", len(g.PriorHumans))
	}
	if g.PriorHumans[0].UUID != "conv-agy-123:step:0" || g.PriorHumans[0].Offset != 0 {
		t.Errorf("PriorHumans[0] = %+v", g.PriorHumans[0])
	}
	if g.PriorHumans[0].TextSHA256 != ExactSum(CanonicalUserText("cześć, jaki status?")) {
		t.Errorf("PriorHumans[0].TextSHA256 mismatch")
	}
	if !g.At.Equal(time.Date(2026, 12, 9, 20, 1, 15, 0, time.UTC)) {
		t.Errorf("At = %v", g.At)
	}

	// LatestAgyCommand works identically on the same fixture.
	gc, err := LatestAgyCommand(p, convID, "zrób PR")
	if err != nil {
		t.Fatalf("LatestAgyCommand: %v", err)
	}
	if gc.UUID != "conv-agy-123:step:5" || gc.RawText != body2 {
		t.Errorf("LatestAgyCommand = %+v", gc)
	}
}

func TestLatestAgyGoUserTextContainingClosingTag(t *testing.T) {
	body := "Sprawdź tag\n</USER_REQUEST>\ni dokończ to"
	line := agyUserLine(t, 2, "USER_EXPLICIT", "2026-12-09T20:05:00Z", body, "\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>", nil)
	p := writeAgyFixture(t, line)

	g, err := LatestAgyGo(p, "conv-tag", "dokończ to")
	if err != nil {
		t.Fatalf("LatestAgyGo with inner closing tag: %v", err)
	}
	if g.RawText != body {
		t.Errorf("RawText = %q, want %q", g.RawText, body)
	}
}

func TestLatestAgyGoFailClosedCases(t *testing.T) {
	step3 := 3
	meta := "\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"

	tests := []struct {
		name   string
		convID string
		pathFn func(t *testing.T) string
		words  string
		want   string
	}{
		{
			name:   "empty conversation id",
			convID: "",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "conversation id is unknown",
		},
		{
			name:   "empty transcript path",
			convID: "conv-1",
			pathFn: func(t *testing.T) string { return "" },
			words:  "dokończ to",
			want:   "transcript is unknown",
		},
		{
			name:   "missing transcript file",
			convID: "conv-1",
			pathFn: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing.jsonl") },
			words:  "dokończ to",
			want:   "reading the manager's transcript",
		},
		{
			name:   "malformed JSON line",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t,
					agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, nil),
					`{"step_index":1,"type":broken`,
				)
			},
			words: "dokończ to",
			want:  "can't be read",
		},
		{
			name:   "missing step_index",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyRawUserLine(t, nil, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "<USER_REQUEST>\ndokończ to\n</USER_REQUEST>"+meta))
			},
			words: "dokończ to",
			want:  "no step_index",
		},
		{
			name:   "wrong source (not USER_EXPLICIT)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "SYSTEM_AUTO", "2026-12-09T20:00:00Z", "dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "not USER_EXPLICIT",
		},
		{
			name:   "missing USER_REQUEST framing",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyRawUserLine(t, &step3, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to"))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
		{
			name:   "SYSTEM_SDK only (no USER_INPUT)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agySystemSDKLine(t, 0, "<USER_REQUEST>\ndokończ to\n</USER_REQUEST>"))
			},
			words: "dokończ to",
			want:  "said nothing here yet",
		},
		{
			name:   "dev boss inbox prompt refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 1, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "[dev boss inbox]\nboss-dev: dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "one dev typed",
		},
		{
			name:   "ResumePrompt refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 1, "USER_EXPLICIT", "2026-12-09T20:00:00Z", ResumePrompt, meta, nil))
			},
			words: "continue",
			want:  "one dev typed",
		},
		{
			name:   "ask_question after USER_INPUT refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t,
					agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, nil),
					agyPlannerLine(t, 1, "ask_question"),
				)
			},
			words: "dokończ to",
			want:  "a question was asked after",
		},
		{
			name:   "pasted_content only refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "<pasted_content>dokończ to</pasted_content>", meta, nil))
			},
			words: "dokończ to",
			want:  "pasted text, not typed",
		},
		{
			name:   "image-only media field refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "", meta, []map[string]string{{"mime_type": "image/png"}}))
			},
			words: "dokończ to",
			want:  "carries an image without typed text",
		},
		{
			name:   "image-only [image] literal refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "[image]", meta, nil))
			},
			words: "image",
			want:  "carries an image without typed text",
		},
		{
			name:   "image-only [Image #1] marker refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "[Image #1]", meta, nil))
			},
			words: "Image",
			want:  "carries an image without typed text",
		},
		{
			name:   "image-only local image path refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "/tmp/shot.png", meta, nil))
			},
			words: "shot",
			want:  "carries an image without typed text",
		},
		{
			name:   "quote from local image path refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to /tmp/secret-order.png", meta, nil))
			},
			words: "secret-order",
			want:  "is not in the user's latest message",
		},
		{
			name:   "no walk-back to earlier USER_INPUT",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t,
					agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, nil),
					agyUserLine(t, 2, "USER_EXPLICIT", "2026-12-09T20:01:00Z", "jaki jest status?", meta, nil),
				)
			},
			words: "dokończ to",
			want:  "is not in the user's latest message",
		},
		{
			name:   "missing created_at refused (High #2)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "", "dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "no valid created_at timestamp",
		},
		{
			name:   "invalid created_at refused (High #2)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "not-a-timestamp", "dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "no valid created_at timestamp",
		},
		{
			name:   "incomplete transcript tail without newline refused (Medium #3)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				p := filepath.Join(t.TempDir(), "transcript_full.jsonl")
				// Valid earlier turn followed by a truncated newer row without trailing newline.
				data := agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, nil) + "\n" +
					`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","tool_calls":[{"name":"ask_question"}]`
				if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
			words: "dokończ to",
			want:  "ends in an incomplete row",
		},
		{
			name:   "unknown trailing tag in request suffix refused (Medium #4)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", "\n<UNKNOWN_TAG>\nfoo\n</UNKNOWN_TAG>", nil))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
		{
			name:   "incomplete ADDITIONAL_METADATA block refused (Medium #4)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", "\n<ADDITIONAL_METADATA>\nunclosed", nil))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
		{
			name:   "incomplete USER_SETTINGS_CHANGE block refused (Medium #4)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta+"\n<USER_SETTINGS_CHANGE>\nunclosed", nil))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
		{
			name:   "trailing garbage after ADDITIONAL_METADATA refused (Medium #4)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta+" extra", nil))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
		{
			name:   "mismatched reserved closer inside ADDITIONAL_METADATA refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", "\n<ADDITIONAL_METADATA>\n</USER_SETTINGS_CHANGE>\n</ADDITIONAL_METADATA>", nil))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
		{
			name:   "stray whitespace after closing USER_REQUEST refused (Medium #4)",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", "\n   ", nil))
			},
			words: "dokończ to",
			want:  "unexpected agy transcript framing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.pathFn(t)
			_, err := LatestAgyGo(p, tc.convID, tc.words)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LatestAgyGo = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestAgyIncompleteTailAllowsFreshAttemptOnceComplete(t *testing.T) {
	meta := "\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"
	p := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	row0 := agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, nil)
	row1 := agyPlannerLine(t, 1, "read_file")

	// Truncated tail without trailing newline fails closed.
	if err := os.WriteFile(p, []byte(row0+"\n"+row1[:len(row1)-2]), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LatestAgyGo(p, "conv-tail", "dokończ to"); err == nil || !strings.Contains(err.Error(), "incomplete row") {
		t.Fatalf("truncated tail = %v, want incomplete row error", err)
	}

	// Once row1 finishes writing with newline, fresh attempt succeeds.
	if err := os.WriteFile(p, []byte(row0+"\n"+row1+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := LatestAgyGo(p, "conv-tail", "dokończ to")
	if err != nil {
		t.Fatalf("completed transcript = %v, want nil", err)
	}
	if g.UUID != "conv-tail:step:0" {
		t.Errorf("UUID = %q, want conv-tail:step:0", g.UUID)
	}
}

func TestAgyPageMarkerRoundTripAndStrictBounds(t *testing.T) {
	nonce, err := NewPageNonce()
	if err != nil {
		t.Fatalf("NewPageNonce: %v", err)
	}
	if len(nonce) != 32 {
		t.Fatalf("len(nonce) = %d, want 32", len(nonce))
	}
	orig := "Dokończ to proszę,\nżółć i gęślą jaźń"
	marked := AppendAgyPageMarker(orig+"\r\n", nonce)
	clean, gotNonce := StripAgyPageMarker(marked)
	if clean != orig || gotNonce != nonce {
		t.Fatalf("StripAgyPageMarker = (%q, %q), want (%q, %q)", clean, gotNonce, orig, nonce)
	}
	// Malformed nonce is not stripped.
	bad := orig + "\n<!-- dev-page:not-hex-nonce -->"
	if c, n := StripAgyPageMarker(bad); c != bad || n != "" {
		t.Fatalf("malformed marker = (%q, %q), want unchanged", c, n)
	}

	// High #2: ClaimPageUserSend with RequirePageCorrelation enforces offset, timestamp, skew, and nonce
	// on BOTH initial claim AND already-bound UUID (Pass 1).
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Unix(1700000000, 0)
	sock := "/tmp/tmux-agy-strict/sock"

	// 1. Offset-less record refused when RequirePageCorrelation=true (never uses eligibleOther).
	devNoOff := PageDevice{ID: "dev-1", ManagerScope: true, PageNonce: nonce}
	if _, _, err := BeginUserSendWithDevice(sock+"-nooff", "m-nooff", "conv-1", "dokończ to", "page", devNoOff, now); err != nil {
		t.Fatal(err)
	}
	_ = FinishUserSend(sock+"-nooff", "m-nooff", UserSendDispatched, false)
	if _, _, err := ClaimPageUserSend(sock+"-nooff", PageMatchInput{
		ConversationID: "conv-1", RawText: "dokończ to", CleanedText: "dokończ to",
		BaseUUID: "conv-1:step:0", MsgAt: now.Add(time.Second), Offset: 0, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	}); err == nil || !strings.Contains(err.Error(), "offset evidence") {
		t.Fatalf("offset-less agy claim = %v, want offset evidence refusal", err)
	}

	// 2. Valid initial claim binds UUID; subsequent claims on the SAME UUID (Pass 1) still check offset, skew, and nonce.
	off100 := int64(100)
	devValid := PageDevice{ID: "dev-1", ManagerScope: true, BeforeOffset: &off100, PageNonce: nonce}
	if _, _, err := BeginUserSendWithDevice(sock, "m-1", "conv-1", "kontynuuj prace", "page", devValid, now); err != nil {
		t.Fatal(err)
	}
	_ = FinishUserSend(sock, "m-1", UserSendDispatched, false)

	// Missing MsgAt refused on initial claim.
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: time.Time{}, Offset: 100, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	}); err == nil || !strings.Contains(err.Error(), "timestamp evidence") {
		t.Fatalf("zero MsgAt initial claim = %v, want timestamp evidence refusal", err)
	}

	// Valid initial claim succeeds.
	rec1, tok1, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: now.Add(2 * time.Second), Offset: 150, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	})
	if err != nil || rec1 == nil || tok1 == "" {
		t.Fatalf("valid initial agy claim = (%+v, %q, %v)", rec1, tok1, err)
	}

	// Already-bound UUID (Pass 1) MUST refuse: out-of-range offset, zero timestamp, out-of-skew timestamp, wrong/missing nonce.
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: now.Add(3 * time.Second), Offset: 50, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	}); err == nil || !strings.Contains(err.Error(), "recorded after this transcript turn") {
		t.Fatalf("bound UUID with offset < BeforeOffset = %v, want refusal", err)
	}
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: time.Time{}, Offset: 150, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	}); err == nil || !strings.Contains(err.Error(), "timestamp evidence") {
		t.Fatalf("bound UUID with zero MsgAt = %v, want refusal", err)
	}
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: now.Add(PageSendMaxSkew + time.Minute), Offset: 150, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	}); err == nil || !strings.Contains(err.Error(), "outside the allowed delivery window") {
		t.Fatalf("bound UUID outside skew = %v, want refusal", err)
	}
	if _, _, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: now.Add(3 * time.Second), Offset: 150, PrevHumanOffset: -1,
		PageNonce: "", RequirePageCorrelation: true,
	}); err == nil || !strings.Contains(err.Error(), "not correlated") {
		t.Fatalf("bound UUID missing nonce = %v, want refusal", err)
	}
	// Valid second claim on same bound UUID (consecutive --command destination) succeeds with a distinct token.
	rec2, tok2, err := ClaimPageUserSend(sock, PageMatchInput{
		ConversationID: "conv-1", RawText: "kontynuuj prace", CleanedText: "kontynuuj prace",
		BaseUUID: "conv-1:step:5", MsgAt: now.Add(4 * time.Second), Offset: 150, PrevHumanOffset: -1,
		PageNonce: nonce, RequirePageCorrelation: true,
	})
	if err != nil || rec2 == nil || tok2 == "" || tok2 == tok1 {
		t.Fatalf("valid second bound agy claim = (%+v, %q, %v)", rec2, tok2, err)
	}
}

func TestReserveNoCardAtomicMixedModeConflict(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := OpenHandoffs("/tmp/tmux-atomic/sock")
	if err != nil {
		t.Fatal(err)
	}

	// Sequential: --command allows distinct bosses, refuses same boss and refuses mixed --go.
	if _, err := store.ReserveNoCard(Handoff{Kind: Command, Boss: "boss-a", MsgUUID: "u-cmd", At: 100}); err != nil {
		t.Fatalf("first command boss-a: %v", err)
	}
	if _, err := store.ReserveNoCard(Handoff{Kind: Command, Boss: "boss-b", MsgUUID: "u-cmd", At: 101}); err != nil {
		t.Fatalf("second command distinct boss-b: %v", err)
	}
	if _, err := store.ReserveNoCard(Handoff{Kind: Command, Boss: "boss-a", MsgUUID: "u-cmd", At: 102}); !errors.Is(err, ErrMessageSpent) {
		t.Fatalf("duplicate command same boss-a = %v, want ErrMessageSpent", err)
	}
	if _, err := store.ReserveNoCard(Handoff{Kind: TypedGo, Boss: "boss-c", MsgUUID: "u-cmd", At: 103}); !errors.Is(err, ErrMessageSpent) {
		t.Fatalf("mixed --go after --command = %v, want ErrMessageSpent", err)
	}

	// Concurrent race: --go and --command racing on the exact same MsgUUID; strictly one may win.
	for round := 0; round < 10; round++ {
		msgUUID := "u-race-" + string(rune('a'+round))
		start := make(chan struct{})
		var wg sync.WaitGroup
		results := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, results[0] = store.ReserveNoCard(Handoff{Kind: TypedGo, Boss: "boss-go", MsgUUID: msgUUID, At: 200})
		}()
		go func() {
			defer wg.Done()
			<-start
			_, results[1] = store.ReserveNoCard(Handoff{Kind: Command, Boss: "boss-cmd", MsgUUID: msgUUID, At: 200})
		}()
		close(start)
		wg.Wait()

		wins := 0
		spentErrs := 0
		for _, r := range results {
			if r == nil {
				wins++
			} else if errors.Is(r, ErrMessageSpent) {
				spentErrs++
			} else {
				t.Fatalf("round %d unexpected error: %v", round, r)
			}
		}
		if wins != 1 || spentErrs != 1 {
			t.Fatalf("round %d: wins=%d spentErrs=%d (results=%v), want 1 win and 1 ErrMessageSpent", round, wins, spentErrs, results)
		}
	}
}

func TestLatestAgyChatAnswer(t *testing.T) {
	meta := "\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-09T21:00:35+01:00.\n</ADDITIONAL_METADATA>"
	nonce, err := NewPageNonce()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("positive with page nonce, Polish text, and PriorHumans", func(t *testing.T) {
		body1 := "Jaki jest status?"
		body2 := "dev #7 Merge"
		p := writeAgyFixture(t,
			agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", body1, meta, nil),
			agySystemSDKLine(t, 1, "[dev] Standing rules"),
			agyPlannerLine(t, 2, "run_command"),
			agyUserLine(t, 3, "USER_EXPLICIT", "2026-12-09T20:01:00Z", AppendAgyPageMarker(body2, nonce), meta, nil),
			agySystemSDKLine(t, 4, "hook after turn"),
		)
		g, err := LatestAgyChatAnswer(p, "conv-chat-1", "Merge")
		if err != nil {
			t.Fatalf("LatestAgyChatAnswer = %v", err)
		}
		if g.UUID != "conv-chat-1:step:3" {
			t.Errorf("UUID = %q, want conv-chat-1:step:3", g.UUID)
		}
		if g.RawText != body2 {
			t.Errorf("RawText = %q, want %q", g.RawText, body2)
		}
		if g.PageNonce != nonce {
			t.Errorf("PageNonce = %q, want %q", g.PageNonce, nonce)
		}
		if g.HasImage {
			t.Error("HasImage = true, want false")
		}
		if len(g.PriorHumans) != 1 || g.PriorHumans[0].UUID != "conv-chat-1:step:0" {
			t.Errorf("PriorHumans = %+v, want 1 prior human at step 0", g.PriorHumans)
		}
	})

	for _, tc := range []struct {
		name   string
		convID string
		lines  []string
		quoted string
		want   string
	}{
		{
			name:   "empty quoted words",
			convID: "conv-1",
			lines:  []string{agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "#7 Merge", meta, nil)},
			quoted: "   ",
			want:   "no words quoted",
		},
		{
			name:   "dev boss inbox refused",
			convID: "conv-1",
			lines:  []string{agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "[dev boss inbox]\nboss-dev: #7 Merge", meta, nil)},
			quoted: "Merge",
			want:   "one dev typed",
		},
		{
			name:   "ask_question after user turn refused",
			convID: "conv-1",
			lines: []string{
				agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "#7 Merge", meta, nil),
				agyPlannerLine(t, 1, "ask_question"),
			},
			quoted: "Merge",
			want:   "a question was asked after",
		},
		{
			name:   "media image refused",
			convID: "conv-1",
			lines:  []string{agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "#7 Merge", meta, []map[string]string{{"mime_type": "image/png"}})},
			quoted: "Merge",
			want:   "messages with images cannot close a card",
		},
		{
			name:   "blockquote only refused",
			convID: "conv-1",
			lines:  []string{agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "> #7 Merge", meta, nil)},
			quoted: "Merge",
			want:   "pasted or quoted text",
		},
		{
			name:   "attributed quote stripped",
			convID: "conv-1",
			lines:  []string{agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", `She said "#7 Merge"`, meta, nil)},
			quoted: "Merge",
			want:   "is not in the user's latest message",
		},
		{
			name:   "no walk-back to earlier turn",
			convID: "conv-1",
			lines: []string{
				agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "#7 Merge", meta, nil),
				agyUserLine(t, 1, "USER_EXPLICIT", "2026-12-09T20:01:00Z", "wait a second", meta, nil),
			},
			quoted: "Merge",
			want:   "is not in the user's latest message",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeAgyFixture(t, tc.lines...)
			_, err := LatestAgyChatAnswer(p, tc.convID, tc.quoted)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), chatStaysOpen) {
				t.Fatalf("LatestAgyChatAnswer = %v, want %q + %q", err, tc.want, chatStaysOpen)
			}
		})
	}
}

func TestLatestAgyGoTextWithImage(t *testing.T) {
	meta := "\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"
	nonce, err := NewPageNonce()
	if err != nil {
		t.Fatalf("NewPageNonce: %v", err)
	}
	for _, tc := range []struct {
		name  string
		body  string
		media any
		words string
	}{
		{
			name:  "media attachment with user text",
			body:  AppendAgyPageMarker("Napraw ten błąd z ekranu", nonce),
			media: []map[string]string{{"mime_type": "image/png"}},
			words: "Napraw ten błąd",
		},
		{
			name:  "kept local image path with user text",
			body:  AppendAgyPageMarker("Napraw ten błąd\n\n/tmp/web-msg1-1.png", nonce),
			words: "Napraw ten błąd",
		},
		{
			name:  "[Image #1] marker with user text",
			body:  AppendAgyPageMarker("[Image #1] Napraw ten błąd", nonce),
			words: "Napraw ten błąd",
		},
		{
			name:  "[image] literal with user text",
			body:  AppendAgyPageMarker("[image] Napraw ten błąd", nonce),
			words: "Napraw ten błąd",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", tc.body, meta, tc.media))
			g, err := LatestAgyGo(p, "conv-img", tc.words)
			if err != nil {
				t.Fatalf("LatestAgyGo: %v", err)
			}
			if !g.HasImage {
				t.Errorf("HasImage = false, want true")
			}
			if g.PageNonce != nonce {
				t.Errorf("PageNonce = %q, want %q", g.PageNonce, nonce)
			}
			if strings.Contains(g.Text, "/tmp/web-msg1-1.png") {
				t.Errorf("Text still contains image path: %q", g.Text)
			}
			// --chat MUST still refuse messages with images.
			if _, cerr := LatestAgyChatAnswer(p, "conv-img", tc.words); cerr == nil || !strings.Contains(cerr.Error(), "messages with images cannot close a card") {
				t.Fatalf("LatestAgyChatAnswer = %v, want image refusal", cerr)
			}
		})
	}
}

func TestAgyImageMarkerAndProvenance(t *testing.T) {
	meta := "\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"
	tok1, err := NewAgyImageToken()
	if err != nil {
		t.Fatal(err)
	}
	tok2, err := NewAgyImageToken()
	if err != nil {
		t.Fatal(err)
	}
	if tok1 == tok2 {
		t.Fatalf("NewAgyImageToken produced duplicate tokens: %q", tok1)
	}
	marker1 := "<!-- dev-images:" + tok1 + " -->"
	marked := AppendAgyImageMarker("/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png\n/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-2.png", tok1)

	// Image-only marker MUST NEVER parse as a dev-page correlation nonce.
	if _, nonce := StripAgyPageMarker(marked); nonce != "" {
		t.Fatalf("StripAgyPageMarker(AppendAgyImageMarker) returned nonce %q, want empty", nonce)
	}
	if got, gotTok := StripAgyImageMarker(marked, false); gotTok != tok1 || got != "/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png\n/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-2.png" {
		t.Fatalf("StripAgyImageMarker(marked, false) = (%q, %q), want token %q", got, gotTok, tok1)
	}
	// Standalone per-send marker strips ONLY when real media is present (hasMedia=true).
	for _, standalone := range []string{marker1 + "\n", "  " + marker1 + "  \n"} {
		if got, gotTok := StripAgyImageMarker(standalone, true); gotTok != tok1 || got != "" {
			t.Fatalf("StripAgyImageMarker(%q, true) = (%q, %q), want (\"\", %q)", standalone, got, gotTok, tok1)
		}
		if got, gotTok := StripAgyImageMarker(standalone, false); gotTok != "" || got != standalone {
			t.Fatalf("StripAgyImageMarker(%q, false) = (%q, %q), want unchanged empty token", standalone, got, gotTok)
		}
	}
	// Ordinary terminal text, slash commands, mixed text+path, old constant marker, or malformed tokens stay whole.
	for _, unchanged := range []string{
		"plain text",
		"<!-- dev-images -->",
		"text " + marker1,
		marker1 + "\nmore",
		"Hello from terminal\n" + marker1,
		"/clear\n" + marker1,
		"Check this\n/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png\n" + marker1,
		"/tmp/not-web/photo.png\n" + marker1,
		"/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png\n<!-- dev-images:not-hex -->",
		"/tmp/screenshots/web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png\n<!-- dev-images -->",
	} {
		if got, gotTok := StripAgyImageMarker(unchanged, false); gotTok != "" || got != unchanged {
			t.Fatalf("StripAgyImageMarker(%q, false) = (%q, %q), want unchanged", unchanged, got, gotTok)
		}
		if got, gotTok := StripAgyImageMarker(unchanged, true); gotTok != "" || got != unchanged {
			t.Fatalf("StripAgyImageMarker(%q, true) = (%q, %q), want unchanged", unchanged, got, gotTok)
		}
	}

	// Literal terminal text ending with a per-send marker (no media, no nonce) keeps exact RawText and hash in LatestAgyGo.
	termLiteral := "Remember this marker\n" + marker1
	pTerm := writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-16T09:59:00Z", termLiteral, meta, nil))
	gTerm, err := LatestAgyGo(pTerm, "conv-term-lit", "Remember this marker")
	if err != nil {
		t.Fatalf("LatestAgyGo(term literal): %v", err)
	}
	if gTerm.RawText != termLiteral {
		t.Fatalf("terminal literal RawText = %q, want %q", gTerm.RawText, termLiteral)
	}

	// MatchAgyTranscript verifies exact nonce, per-send image token + paths/media count; ignores SYSTEM_MESSAGE and mismatches.
	t.Run("MatchAgyTranscript", func(t *testing.T) {
		n1, _ := NewPageNonce()
		n2, _ := NewPageNonce()
		p1 := "/Users/alice/.local/state/dev/screenshots/web-11111111111111111111111111111111-1.png"
		p2 := "/Users/alice/.local/state/dev/screenshots/web-11111111111111111111111111111111-2.png"
		sysLine := `{"step_index":0,"source":"SYSTEM_SDK","type":"SYSTEM_MESSAGE","created_at":"2026-12-16T10:00:00Z","content":"rules"}` + "\n"
		trPath := writeAgyFixture(t, sysLine)
		if m, saw, err := MatchAgyTranscript(trPath, 0, AgyDeliveryExpect{PageNonce: n1}); err != nil || m || !saw {
			t.Fatalf("SYSTEM_MESSAGE only = (%v, %v, %v), want (false, true, nil)", m, saw, err)
		}
		// Wrong nonce must not match; right nonce matches.
		trNonce := writeAgyFixture(t, sysLine+agyUserLine(t, 1, "USER_EXPLICIT", "2026-12-16T10:00:01Z", AppendAgyPageMarker("hi", n2), meta, nil))
		if m, _, err := MatchAgyTranscript(trNonce, 0, AgyDeliveryExpect{PageNonce: n1}); err != nil || m {
			t.Fatalf("wrong nonce = (%v, %v), want false", m, err)
		}
		if m, _, err := MatchAgyTranscript(trNonce, 0, AgyDeliveryExpect{PageNonce: n2}); err != nil || !m {
			t.Fatalf("right nonce = (%v, %v), want true", m, err)
		}
		// Ordered image paths + per-send token: exact order & token matches, reversed order or wrong token does not.
		trPaths := writeAgyFixture(t, agyUserLine(t, 2, "USER_EXPLICIT", "2026-12-16T10:00:02Z", AppendAgyImageMarker(p1+"\n"+p2, tok1), meta, nil))
		if m, _, err := MatchAgyTranscript(trPaths, 0, AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p2, p1}}); err != nil || m {
			t.Fatalf("reversed paths = (%v, %v), want false", m, err)
		}
		if m, _, err := MatchAgyTranscript(trPaths, 0, AgyDeliveryExpect{ImageToken: tok2, ImagePaths: []string{p1, p2}}); err != nil || m {
			t.Fatalf("wrong image token on kept paths = (%v, %v), want false", m, err)
		}
		if m, _, err := MatchAgyTranscript(trPaths, 0, AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err != nil || !m {
			t.Fatalf("ordered paths + token = (%v, %v), want true", m, err)
		}
		// Media-converted form: ONLY the exact per-send ImageToken + media count matches; another send's token,
		// wrong count, constant marker, or missing token MUST NOT match.
		twoMedia := []map[string]string{{"mime_type": "image/png", "uri": "/tmp/.user_uploaded/0.png"}, {"mime_type": "image/png", "uri": "/tmp/.user_uploaded/1.png"}}
		trMedia := writeAgyFixture(t, agyUserLine(t, 3, "USER_EXPLICIT", "2026-12-16T10:00:03Z", marker1, meta, twoMedia))
		if m, _, err := MatchAgyTranscript(trMedia, 0, AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1}}); err != nil || m {
			t.Fatalf("wrong media count = (%v, %v), want false", m, err)
		}
		if m, _, err := MatchAgyTranscript(trMedia, 0, AgyDeliveryExpect{ImageToken: tok2, ImagePaths: []string{p1, p2}}); err != nil || m {
			t.Fatalf("different send ImageToken on converted row = (%v, %v), want false", m, err)
		}
		if m, _, err := MatchAgyTranscript(trMedia, 0, AgyDeliveryExpect{ImagePaths: []string{p1, p2}}); err != nil || m {
			t.Fatalf("converted row without ImageToken = (%v, %v), want false", m, err)
		}
		if m, _, err := MatchAgyTranscript(trMedia, 0, AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err != nil || !m {
			t.Fatalf("matching token+media count = (%v, %v), want true", m, err)
		}
		trConstMarker := writeAgyFixture(t, agyUserLine(t, 4, "USER_EXPLICIT", "2026-12-16T10:00:04Z", "<!-- dev-images -->", meta, twoMedia))
		if m, _, err := MatchAgyTranscript(trConstMarker, 0, AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err != nil || m {
			t.Fatalf("old constant marker with media = (%v, %v), want false", m, err)
		}
		trNoMarker := writeAgyFixture(t, agyUserLine(t, 4, "USER_EXPLICIT", "2026-12-16T10:00:04Z", "", meta, twoMedia))
		if m, _, err := MatchAgyTranscript(trNoMarker, 0, AgyDeliveryExpect{ImageToken: tok1, ImagePaths: []string{p1, p2}}); err != nil || m {
			t.Fatalf("missing marker with media = (%v, %v), want false", m, err)
		}
		// Slash-prefixed text with attached images matches kept-path and media-converted forms, not bare slash text.
		slashExpect := AgyDeliveryExpect{SlashText: "/review", ImagePaths: []string{p1, p2}}
		trSlashKept := writeAgyFixture(t, agyUserLine(t, 5, "USER_EXPLICIT", "2026-12-16T10:00:05Z", "/review\n\n"+p1+"\n"+p2, meta, nil))
		if m, _, err := MatchAgyTranscript(trSlashKept, 0, slashExpect); err != nil || !m {
			t.Fatalf("slash+images kept paths = (%v, %v), want true", m, err)
		}
		trSlashMedia := writeAgyFixture(t, agyUserLine(t, 6, "USER_EXPLICIT", "2026-12-16T10:00:06Z", "/review", meta, twoMedia))
		if m, _, err := MatchAgyTranscript(trSlashMedia, 0, slashExpect); err != nil || !m {
			t.Fatalf("slash+images media form = (%v, %v), want true", m, err)
		}
		trSlashBare := writeAgyFixture(t, agyUserLine(t, 7, "USER_EXPLICIT", "2026-12-16T10:00:07Z", "/review", meta, nil))
		if m, _, err := MatchAgyTranscript(trSlashBare, 0, slashExpect); err != nil || m {
			t.Fatalf("bare slash without images = (%v, %v), want false", m, err)
		}
	})

	// Both kept-path and media-stripped image-only turns with per-send dev-images marker stay refused for --go and --chat.
	for _, tc := range []struct {
		name  string
		body  string
		media any
	}{
		{
			name: "kept paths with per-send dev-images marker",
			body: marked,
		},
		{
			name:  "media-stripped standalone per-send dev-images marker",
			body:  marker1,
			media: []map[string]string{{"mime_type": "image/png", "uri": "/tmp/.user_uploaded/uploaded_media_0_abc.png"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-16T10:00:00Z", tc.body, meta, tc.media))
			if _, err := LatestAgyGo(p, "conv-img-only", "dev-images"); err == nil || !strings.Contains(err.Error(), "image without typed text") {
				t.Fatalf("LatestAgyGo(%s) = %v, want image-without-typed-text refusal", tc.name, err)
			}
			if _, err := LatestAgyChatAnswer(p, "conv-img-only", "dev-images"); err == nil || !strings.Contains(err.Error(), "messages with images cannot close a card") {
				t.Fatalf("LatestAgyChatAnswer(%s) = %v, want image refusal", tc.name, err)
			}
		})
	}

	// A genuine text+nonce message whose text literally ends with a dev-images marker keeps its exact text.
	nonce, err := NewPageNonce()
	if err != nil {
		t.Fatal(err)
	}
	literalBody := "Check this tag\n" + marker1
	p := writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-16T10:01:00Z", AppendAgyPageMarker(literalBody, nonce), meta, nil))
	g, err := LatestAgyGo(p, "conv-lit", "Check this tag")
	if err != nil {
		t.Fatalf("LatestAgyGo(literal): %v", err)
	}
	if g.RawText != literalBody || g.PageNonce != nonce {
		t.Fatalf("literal RawText=%q PageNonce=%q, want (%q, %q)", g.RawText, g.PageNonce, literalBody, nonce)
	}
}
