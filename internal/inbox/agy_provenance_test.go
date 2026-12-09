package inbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
			name:   "media field present refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to", meta, []map[string]string{{"mime_type": "image/png"}}))
			},
			words: "dokończ to",
			want:  "carries an image",
		},
		{
			name:   "[image] literal refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "[image] dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "carries an image",
		},
		{
			name:   "[Image #1] marker refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "[Image #1] dokończ to", meta, nil))
			},
			words: "dokończ to",
			want:  "carries an image",
		},
		{
			name:   "local image path refused",
			convID: "conv-1",
			pathFn: func(t *testing.T) string {
				return writeAgyFixture(t, agyUserLine(t, 0, "USER_EXPLICIT", "2026-12-09T20:00:00Z", "dokończ to /tmp/shot.png", meta, nil))
			},
			words: "dokończ to",
			want:  "carries an image",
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
