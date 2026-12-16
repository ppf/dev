package serve

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ppf/dev/internal/inbox"
	"github.com/ppf/dev/internal/openbot"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 31, G: 91, B: 216, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Real dwebp-verified WebP fixtures encoded with cwebp (lossy VP8, lossless VP8L, extended VP8X+ALPH+VP8).
func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func makeRealWebPVP8(t *testing.T) []byte {
	return mustB64(t, "UklGRjoAAABXRUJQVlA4IC4AAADQAQCdASoEAAQAAUAmJaACdLoB+AADsAD+8JtD/20P60P60P+o7/8wSvyDdcgA")
}

func makeRealWebPVP8L(t *testing.T) []byte {
	return mustB64(t, "UklGRh4AAABXRUJQVlA4TBEAAAAvA8AAEAfQrX4Uu8iBiOh/AAA=")
}

func makeRealWebPVP8XAlpha(t *testing.T) []byte {
	return mustB64(t, "UklGRl4AAABXRUJQVlA4WAoAAAAQAAAAAwAAAwAAQUxQSAoAAAARB1DkiAhERP8DVlA4IC4AAADQAQCdASoEAAQAAUAmJaACdLoB+AADsAD+8JtD/20P60P60P+o7/8wSvyDdcgA")
}

func makeBareVP8XWithoutImage(w, h int) []byte {
	payload := make([]byte, 10)
	wm := uint32(w - 1)
	hm := uint32(h - 1)
	payload[4], payload[5], payload[6] = byte(wm), byte(wm>>8), byte(wm>>16)
	payload[7], payload[8], payload[9] = byte(hm), byte(hm>>8), byte(hm>>16)
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8X")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

func makeTruncatedVP8L(w, h int) []byte {
	// Valid VP8L 5-byte header + 3 truncated/corrupt compressed bytes (passes header checks, fails real VP8L decode).
	payload := make([]byte, 8)
	payload[0] = 0x2f
	bits := uint32((w-1)&0x3fff) | (uint32((h-1)&0x3fff) << 14)
	binary.LittleEndian.PutUint32(payload[1:5], bits)
	payload[5], payload[6], payload[7] = 0xff, 0xff, 0xff
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8L")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

func makeTruncatedVP8(t *testing.T) []byte {
	full := makeRealWebPVP8(t)
	// Truncate the VP8 bitstream payload down to 14 bytes (valid 10-byte frame header, truncated compressed data).
	vp8Payload := full[20:34]
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(vp8Payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8 ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(vp8Payload)))
	buf.Write(vp8Payload)
	return buf.Bytes()
}

func makeAnimatedWebPWithPayload(vp8lChunk []byte) []byte {
	var anmf bytes.Buffer
	// 16-byte ANMF header: X=0, Y=0, W-1=3, H-1=3, Duration=100, Flags=0
	anmf.Write([]byte{0, 0, 0, 0, 0, 0, 3, 0, 0, 3, 0, 0, 100, 0, 0, 0})
	anmf.Write(vp8lChunk)
	var body bytes.Buffer
	// VP8X with animation flag (0x02), canvas 4x4
	vp8x := []byte{0x02, 0, 0, 0, 3, 0, 0, 3, 0, 0}
	body.WriteString("WEBP")
	body.WriteString("VP8X")
	_ = binary.Write(&body, binary.LittleEndian, uint32(len(vp8x)))
	body.Write(vp8x)
	// ANIM chunk (6 bytes: bg color + loop count)
	body.WriteString("ANIM")
	_ = binary.Write(&body, binary.LittleEndian, uint32(6))
	body.Write([]byte{0, 0, 0, 0, 0, 0})
	// ANMF chunk
	body.WriteString("ANMF")
	_ = binary.Write(&body, binary.LittleEndian, uint32(anmf.Len()))
	body.Write(anmf.Bytes())
	if anmf.Len()%2 == 1 {
		body.WriteByte(0)
	}
	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func makeAnimatedWebP(t *testing.T) []byte {
	return makeAnimatedWebPWithPayload(makeRealWebPVP8L(t)[12:])
}

func makeTestPalettedPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestValidateManagerImage(t *testing.T) {
	cases := []struct {
		name    string
		data    []byte
		wantExt string
		wantErr string
	}{
		{"valid png", makeTestPNG(t, 4, 4), ".png", ""},
		{"valid 6000x5500 png (33MP within 64MP cap)", makeTestPalettedPNG(t, 6000, 5500), ".png", ""},
		{"valid jpeg", makeTestJPEG(t, 4, 4), ".jpg", ""},
		{"valid gif", makeTestGIF(t, 4, 4), ".gif", ""},
		{"valid webp vp8", makeRealWebPVP8(t), ".webp", ""},
		{"valid webp vp8l", makeRealWebPVP8L(t), ".webp", ""},
		{"valid webp vp8x alpha", makeRealWebPVP8XAlpha(t), ".webp", ""},
		{"valid webp animated", makeAnimatedWebP(t), ".webp", ""},
		{"bare vp8x without image payload", makeBareVP8XWithoutImage(32, 24), "", "corrupt"},
		{"truncated vp8l compressed bitstream", makeTruncatedVP8L(16, 12), "", "corrupt"},
		{"truncated vp8 compressed bitstream", makeTruncatedVP8(t), "", "corrupt"},
		{"animated webp with truncated vp8l frame", makeAnimatedWebPWithPayload(makeTruncatedVP8L(4, 4)[12:]), "", "corrupt"},
		{"oversized 6000x5500 webp exceeds 32MP webp decode budget", makeBareVP8XWithoutImage(6000, 5500), "", "corrupt"},
		{"oversized vp8x pixel bomb", makeBareVP8XWithoutImage(16000, 16000), "", "corrupt"},
		{"empty", nil, "", "empty"},
		{"heic ftyp", []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0}, "", "HEIC/HEIF"},
		{"heif mif1", []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'i', 'f', '1', 0, 0, 0, 0}, "", "HEIC/HEIF"},
		{"svg disguised as png", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "", "unsupported"},
		{"html payload", []byte(`<html><body>hi</body></html>`), "", "unsupported"},
		{"corrupt png", []byte("\x89PNG\r\n\x1a\nnot-a-real-ihdr"), "", "corrupt"},
		{"corrupt jpeg", []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x02}, "", "corrupt"},
		{"corrupt webp", []byte("RIFF\x10\x00\x00\x00WEBPBAD!12345678"), "", "corrupt"},
		{"over 5MB", append(makeTestPNG(t, 2, 2), bytes.Repeat([]byte{0}, MaxManagerImageBytes)...), "", "5 MB"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateManagerImage(tc.data)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ValidateManagerImage = (%+v, %v), want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got.Ext != tc.wantExt || len(got.SHA256) != 64 {
				t.Fatalf("ValidateManagerImage = (%+v, %v), want ext %q", got, err, tc.wantExt)
			}
		})
	}
}

func TestManagerSendMultipartAndGuard(t *testing.T) {
	pngBytes := makeTestPNG(t, 4, 4)
	jpgBytes := makeTestJPEG(t, 4, 4)
	webpBytes := makeRealWebPVP8L(t)
	gifBytes := makeTestGIF(t, 4, 4)

	var gotID, gotText string
	var gotImages []ManagerImage
	reset := func() { gotID, gotText, gotImages = "", "", nil }

	var allowSend = true
	cfg := Config{
		Guard: func(next http.Handler) http.Handler { return next },
		ManagerSendGuard: func(next http.Handler) http.Handler {
			return SameOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !allowSend {
					writeError(w, http.StatusForbidden, "manager scope required")
					return
				}
				next.ServeHTTP(w, r)
			}))
		},
		Pair: http.NotFoundHandler(),
		ManagerSend: func(clientMsgID, text string, images []ManagerImage, _ *openbot.Device) (ManagerSendResult, error) {
			gotID, gotText, gotImages = clientMsgID, text, images
			return ManagerSendResult{ClientMsgID: clientMsgID, State: "dispatched", Via: "page"}, nil
		},
	}
	h := Handler(cfg)

	postMultipart := func(id, text string, files []struct {
		name string
		data []byte
	}, headers map[string]string) *httptest.ResponseRecorder {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if id != "" {
			_ = mw.WriteField("client_msg_id", id)
		}
		if text != "" {
			_ = mw.WriteField("text", text)
		}
		for _, f := range files {
			fw, _ := mw.CreateFormFile("images", f.name)
			_, _ = fw.Write(f.data)
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9999/v1/manager/send", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("X-Dev-Page", "1")
		for k, v := range headers {
			if v == "" {
				req.Header.Del(k)
			} else {
				req.Header.Set(k, v)
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1 picture without text succeeds, ext derived from content not filename.
	reset()
	rec := postMultipart("m-pic-only", "", []struct {
		name string
		data []byte
	}{{"evil.svg", pngBytes}}, nil)
	if rec.Code != http.StatusOK || gotID != "m-pic-only" || gotText != "" || len(gotImages) != 1 || gotImages[0].Ext != ".png" {
		t.Fatalf("1 pic no text = %d %s (id=%q text=%q imgs=%d)", rec.Code, rec.Body.String(), gotID, gotText, len(gotImages))
	}

	// 4 pictures (PNG, JPEG, GIF, WebP) with text succeeds.
	reset()
	rec = postMultipart("m-4pics", "Check all four", []struct {
		name string
		data []byte
	}{
		{"a.png", pngBytes},
		{"b.jpg", jpgBytes},
		{"c.gif", gifBytes},
		{"d.webp", webpBytes},
	}, nil)
	if rec.Code != http.StatusOK || gotText != "Check all four" || len(gotImages) != 4 ||
		gotImages[0].Ext != ".png" || gotImages[1].Ext != ".jpg" || gotImages[2].Ext != ".gif" || gotImages[3].Ext != ".webp" {
		t.Fatalf("4 pics + text = %d %s", rec.Code, rec.Body.String())
	}

	// 5 pictures rejected with 400.
	rec = postMultipart("m-5pics", "too many", []struct {
		name string
		data []byte
	}{
		{"1.png", pngBytes}, {"2.png", pngBytes}, {"3.png", pngBytes}, {"4.png", pngBytes}, {"5.png", pngBytes},
	}, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most 4") {
		t.Fatalf("5 pics = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Spoofed wrong type rejected with 400.
	rec = postMultipart("m-bad-type", "hi", []struct {
		name string
		data []byte
	}{{"photo.png", []byte("<svg></svg>")}}, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("spoofed svg = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// HEIC rejected with clear HEIC error.
	rec = postMultipart("m-heic", "", []struct {
		name string
		data []byte
	}{{"IMG_1.HEIC", []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c', 0, 0, 0, 0}}}, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "HEIC") {
		t.Fatalf("heic = %d %s, want 400 HEIC", rec.Code, rec.Body.String())
	}

	// >5 MB image rejected with 413.
	big := append(makeTestPNG(t, 2, 2), bytes.Repeat([]byte{0x41}, MaxManagerImageBytes)...)
	rec = postMultipart("m-big", "", []struct {
		name string
		data []byte
	}{{"huge.png", big}}, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf(">5MB image = %d %s, want 413", rec.Code, rec.Body.String())
	}

	// Empty text + 0 images rejected with 400.
	rec = postMultipart("m-empty", "   ", nil, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty multipart = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Missing X-Dev-Page rejected with 403.
	rec = postMultipart("m-nohdr", "", []struct {
		name string
		data []byte
	}{{"a.png", pngBytes}}, map[string]string{"X-Dev-Page": ""})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing X-Dev-Page = %d, want 403", rec.Code)
	}

	// Cross-origin rejected with 403.
	rec = postMultipart("m-xsite", "", []struct {
		name string
		data []byte
	}{{"a.png", pngBytes}}, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site = %d, want 403", rec.Code)
	}

	// Missing manager scope rejected with 403.
	allowSend = false
	rec = postMultipart("m-noscope", "", []struct {
		name string
		data []byte
	}{{"a.png", pngBytes}}, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing manager scope = %d, want 403", rec.Code)
	}
	allowSend = true

	// Existing JSON text-only path still works.
	reset()
	jreq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9999/v1/manager/send", strings.NewReader(`{"client_msg_id":"j1","text":"hello json"}`))
	jreq.Header.Set("Content-Type", "application/json")
	jreq.Header.Set("X-Dev-Page", "1")
	jrec := httptest.NewRecorder()
	h.ServeHTTP(jrec, jreq)
	if jrec.Code != http.StatusOK || gotID != "j1" || gotText != "hello json" || len(gotImages) != 0 {
		t.Fatalf("json send = %d %s (id=%q text=%q imgs=%d)", jrec.Code, jrec.Body.String(), gotID, gotText, len(gotImages))
	}
}

func TestReadManagerFeedImageMarkers(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	home := "/Users/alice"
	tr := filepath.Join(t.TempDir(), "mgr.jsonl")
	customShot := filepath.Join(stateDir, "dev", "screenshots", "web-0123456789abcdef-1.png")

	lines := strings.Join([]string{
		// Bare inline image block with NO text block (previously dropped!).
		`{"type":"user","uuid":"u-bare-img","timestamp":"2026-12-09T10:00:00Z","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`,
		// Inline image block + Claude's [Image #1] text block (must emit single [image], not doubled).
		`{"type":"user","uuid":"u-marked-img","timestamp":"2026-12-09T10:01:00Z","message":{"content":[{"type":"text","text":"[Image #1]"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`,
		// Text + dev screenshot path under homeDir.
		`{"type":"user","uuid":"u-path-home","timestamp":"2026-12-09T10:02:00Z","message":{"content":"Check padding\n\n/Users/alice/.local/state/dev/screenshots/web-abcdef0123456789-1.png"}}`,
		// 2 screenshot paths wrapped in <pasted_content> (including custom XDG_STATE_HOME path).
		`{"type":"user","uuid":"u-pasted","timestamp":"2026-12-09T10:03:00Z","message":{"content":"Compare these\n\n<pasted_content>` + customShot + `\n/Users/alice/.local/state/dev/screenshots/web-abcdef0123456789-2.webp</pasted_content>"}}`,
		// Should-fix 4: JSON-style local picture path in caption is also redacted, while ordinary prose stays intact.
		`{"type":"user","uuid":"u-local-path","timestamp":"2026-12-09T10:04:00Z","message":{"content":"Draft reply for '/tmp/invented\\ chat.png' and ~/Desktop/chat.JPG"}}`,
		// Review-441-fixes #3: quoted screenshot path whose directory contains spaces must redact the ENTIRE path with zero prefix leak!
		`{"type":"user","uuid":"u-spaced-dir","timestamp":"2026-12-09T10:04:30Z","message":{"content":"See '/Users/alice/My Screenshots/screenshots/web-abcdef0123456789-1.png' and \"/tmp/my dir/dev/screenshots/web-abcdef0123456789-2.webp\""}}`,
		// Review-441-fixes2 #1: manager reply echoing an uploaded screenshot path in configured stateDir redacts to [image].
		`{"type":"assistant","uuid":"a-echo-shot","timestamp":"2026-12-09T10:04:45Z","message":{"content":[{"type":"text","text":"I reviewed ` + customShot + ` and found the padding issue."}]}}`,
		`{"type":"user","uuid":"u-prose","timestamp":"2026-12-09T10:05:00Z","message":{"content":"Is report.png ready? Also see https://example.com/a.png"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(tr, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	feed, err := ReadManagerFeed([]ManagerSession{{SessionID: "s1", Agent: "claude", TranscriptPath: tr}}, "s1:0", 20, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(feed.Messages) != 8 {
		t.Fatalf("got %d messages, want 8: %+v", len(feed.Messages), feed.Messages)
	}
	want := []string{
		"[image]",
		"[image]",
		"Check padding\n\n[image]",
		"Compare these\n\n[image] [image]",
		"Draft reply for [image] and [image]",
		"See [image] and [image]",
		"I reviewed [image] and found the padding issue.",
		"Is report.png ready? Also see https://example.com/a.png",
	}
	for i, w := range want {
		if feed.Messages[i].Text != w {
			t.Errorf("msg[%d] = %q, want %q", i, feed.Messages[i].Text, w)
		}
		if strings.Contains(feed.Messages[i].Text, "screenshots/web-") || strings.Contains(feed.Messages[i].Text, "<pasted_content") || strings.Contains(feed.Messages[i].Text, "/tmp/invented") || strings.Contains(feed.Messages[i].Text, "My Screenshots") {
			t.Errorf("msg[%d] leaked path or wrapper: %q", i, feed.Messages[i].Text)
		}
	}

	// Also verify agy PLANNER_RESPONSE echoing a screenshot in configured stateDir redacts to [image].
	agyTr := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	agyLine := `{"step_index":0,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-09T10:06:00Z","content":"Checked ` + customShot + ` cleanly."}` + "\n"
	if err := os.WriteFile(agyTr, []byte(agyLine), 0o600); err != nil {
		t.Fatal(err)
	}
	agyFeed, err := ReadManagerFeed([]ManagerSession{{SessionID: "a1", Agent: "agy", TranscriptPath: agyTr}}, "a1:0", 10, home)
	if err != nil || len(agyFeed.Messages) != 1 || agyFeed.Messages[0].Text != "Checked [image] cleanly." {
		t.Fatalf("agy reply screenshot redaction = %+v, %v", agyFeed.Messages, err)
	}
	_ = io.Discard
}

func makeRealLargeWebPVP8L(t *testing.T) []byte {
	// Real cwebp-encoded 400x300 lossless static WebP.
	return mustB64(t, "UklGRigAAABXRUJQVlA4TBwAAAAvj8FKAAfQrX4Uu/8BAUnS//9kRP8z/vOf/2cK")
}

func makeTestOpaquePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 31, G: 91, B: 216, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestAlphaPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 31, G: 91, B: 216, A: 128})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestManagerImageEndpointAuthAndSecurity(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	now := time.Unix(1700000000, 0)

	pngBytes := makeTestPNG(t, 64, 48)
	saved, err := inbox.SaveWebPictures("auth-img-msg", []inbox.Picture{inbox.NewPicture(".png", pngBytes)}, now)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Keep()
	imgID := filepath.Base(saved.Paths[0])

	makeHandler := func(authDir string, kind Kind) (http.Handler, *Auth) {
		a := &Auth{Dir: authDir, BindKind: kind, Now: func() time.Time { return now }}
		mgrGuard := func(next http.Handler) http.Handler {
			return SameOrigin(a.SessionWithScope(ScopeManager, false)(next))
		}
		h := Handler(Config{
			Version:      "v1",
			Now:          func() time.Time { return now },
			Lists:        func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil },
			Guard:        a.SessionWithScope(ScopeBoard, true),
			ManagerGuard: mgrGuard,
			Pair:         http.HandlerFunc(a.Pair),
		})
		return h, a
	}

	authDir := t.TempDir()
	h, _ := makeHandler(authDir, Loopback)

	pair := func(scopes []string, name string) *http.Cookie {
		t.Helper()
		code, err := NewScopedCode(authDir, scopes, now)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"`+name+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK || len(w.Result().Cookies()) == 0 {
			t.Fatalf("pair %s failed: %d %s", name, w.Code, w.Body.String())
		}
		return w.Result().Cookies()[0]
	}

	boardCookie := pair([]string{ScopeBoard}, "board-only")
	mgrCookie := pair([]string{ScopeBoard, ScopeManager}, "mgr-browser")

	// 401 without session cookie.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+imgID, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session = %d, want 401", rec.Code)
	}

	// 403 for session without ScopeManager.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+imgID, nil)
	req.AddCookie(boardCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("board-only session = %d, want 403", rec.Code)
	}

	// 403 for cross-origin Origin or Sec-Fetch-Site.
	for _, hdr := range [][2]string{{"Origin", "http://evil.example"}, {"Sec-Fetch-Site", "cross-site"}} {
		req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+imgID, nil)
		req.AddCookie(mgrCookie)
		req.Header.Set(hdr[0], hdr[1])
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s=%s = %d, want 403", hdr[0], hdr[1], rec.Code)
		}
	}

	// 403 on plain HTTP LAN bind (ScopeManager requires loopback or TLS/Tailscale).
	hLAN, _ := makeHandler(authDir, LAN)
	req = httptest.NewRequest(http.MethodGet, "http://192.168.1.50:8417/v1/manager/images/"+imgID, nil)
	req.AddCookie(mgrCookie)
	rec = httptest.NewRecorder()
	hLAN.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("plain HTTP LAN = %d, want 403", rec.Code)
	}

	// 200 with ScopeManager cookie and NO X-Dev-Page header (native <img> tag).
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+imgID, nil)
	req.AddCookie(mgrCookie)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid manager cookie without X-Dev-Page = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("body mismatch: got %d bytes, want %d", rec.Body.Len(), len(pngBytes))
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'none'" {
		t.Errorf("CSP = %q, want default-src 'none'", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("Cache-Control = %q, want private, no-cache", got)
	}

	// A browser's own copy is good only while its session is: 304 when paired, refused without one.
	etags := map[string]bool{}
	for _, path := range []string{imgID, imgID + "?thumb=1"} {
		reuse := func(etag string, cookie *http.Cookie) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+path, nil)
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
			}
			if cookie != nil {
				req.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		}
		etag := reuse("", mgrCookie).Header().Get("ETag")
		if etag == "" || etags[etag] {
			t.Fatalf("%s: ETag = %q, want one of its own", path, etag)
		}
		etags[etag] = true
		rec := reuse(etag, mgrCookie)
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "private, no-cache" {
			t.Errorf("%s: paired reuse = %d, %d bytes, Cache-Control %q, want an empty 304 with private, no-cache", path, rec.Code, rec.Body.Len(), rec.Header().Get("Cache-Control"))
		}
		if rec := reuse(`"old", W/`+etag, mgrCookie); rec.Code != http.StatusNotModified {
			t.Errorf("%s: reuse with a list of ETags = %d, want 304", path, rec.Code)
		}
		if rec := reuse(`"old"`, mgrCookie); rec.Code != http.StatusOK {
			t.Errorf("%s: reuse of another picture = %d, want 200", path, rec.Code)
		}
		if rec := reuse(etag, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: unpaired reuse = %d, want 401", path, rec.Code)
		}
	}

	// Path traversal, encoded slashes, terminal names, and invalid IDs are refused with 400/404.
	badPaths := []string{
		"/v1/manager/images/../state",
		"/v1/manager/images/..%2Fsecret.png",
		"/v1/manager/images/a%2Fb.png",
		"/v1/manager/images/0123456789abcdef-1.png",
		"/v1/manager/images/web-0123456789abcdef0123456789abcdef-5.png",
		"/v1/manager/images/web-0123456789abcdef0123456789abcdef-1.svg",
		"/v1/manager/images/",
	}
	for _, p := range badPaths {
		req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417"+p, nil)
		req.AddCookie(mgrCookie)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 400/404", p, rec.Code)
		}
		if rec.Code == http.StatusOK {
			t.Errorf("GET %s unexpectedly succeeded with 200", p)
		}
	}

	// Symlinked file inside screenshots/ is refused (404 no-store, never leaks target bytes).
	shotDir := filepath.Dir(saved.Paths[0])
	secret := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(secret, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	symID := "web-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-1.png"
	if err := os.Symlink(secret, filepath.Join(shotDir, symID)); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+symID, nil)
	req.AddCookie(mgrCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("symlink file = %d (Cache-Control=%q), want 404 no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Disguised non-image content saved under valid web ID is refused (404 no-store).
	fakeID := "web-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-1.png"
	if err := os.WriteFile(filepath.Join(shotDir, fakeID), []byte("<svg><script>alert(1)</script></svg>"), 0o600); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+fakeID, nil)
	req.AddCookie(mgrCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("disguised svg = %d (Cache-Control=%q), want 404 no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Symlinked screenshots/ directory itself is refused (404 no-store).
	symState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", symState)
	victimDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(victimDir, imgID), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(symState, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(symState, "dev", "screenshots")); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/images/"+imgID, nil)
	req.AddCookie(mgrCookie)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("symlinked dir = %d (Cache-Control=%q), want 404 no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestManagerImageThumbnailsAndExpired(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	now := time.Now()

	h := Handler(Config{
		Version:      "v1",
		Now:          time.Now,
		Lists:        func() (json.RawMessage, error) { return json.RawMessage(`[]`), nil },
		Guard:        TestGuard,
		ManagerGuard: TestGuard,
		Pair:         http.NotFoundHandler(),
	})

	saveOne := func(msgID, ext string, data []byte) (string, string) {
		t.Helper()
		saved, err := inbox.SaveWebPictures(msgID, []inbox.Picture{inbox.NewPicture(ext, data)}, now)
		if err != nil {
			t.Fatal(err)
		}
		saved.Keep()
		return filepath.Base(saved.Paths[0]), saved.Paths[0]
	}

	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417"+path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Large opaque PNG (600x400) -> ?thumb=1 resizes to 280x187 JPEG.
	opaquePNG := makeTestOpaquePNG(t, 600, 400)
	idPNG, pathPNG := saveOne("thumb-opaque-png", ".png", opaquePNG)
	rec := get("/v1/manager/images/" + idPNG + "?thumb=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("opaque PNG thumb = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") != "default-src 'none'" || rec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("unexpected thumb headers: %+v", rec.Header())
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || format != "jpeg" || cfg.Width != 280 || cfg.Height > 280 || cfg.Height < 180 {
		t.Fatalf("opaque PNG thumb decoded = (%+v, %q, %v)", cfg, format, err)
	}

	// 2. Large alpha PNG (400x600) -> ?thumb=1 preserves alpha as PNG <=280px.
	alphaPNG := makeTestAlphaPNG(t, 400, 600)
	idAlpha, _ := saveOne("thumb-alpha-png", ".png", alphaPNG)
	rec = get("/v1/manager/images/" + idAlpha + "?thumb=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("alpha PNG thumb = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	cfg, format, err = image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if err != nil || format != "png" || cfg.Height != 280 || cfg.Width > 280 {
		t.Fatalf("alpha PNG thumb decoded = (%+v, %q, %v)", cfg, format, err)
	}

	// 3. Large JPEG (560x280) -> ?thumb=1 resizes to 280x140 JPEG.
	idJPG, _ := saveOne("thumb-jpg", ".jpg", makeTestJPEG(t, 560, 280))
	rec = get("/v1/manager/images/" + idJPG + "?thumb=1")
	cfg, format, err = image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if rec.Code != http.StatusOK || err != nil || format != "jpeg" || cfg.Width != 280 || cfg.Height != 140 {
		t.Fatalf("JPEG thumb = %d (%+v, %q, %v)", rec.Code, cfg, format, err)
	}

	// 4. Large GIF (420x420) -> ?thumb=1 resizes to 280x280.
	idGIF, _ := saveOne("thumb-gif", ".gif", makeTestGIF(t, 420, 420))
	rec = get("/v1/manager/images/" + idGIF + "?thumb=1")
	cfg, _, err = image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if rec.Code != http.StatusOK || err != nil || cfg.Width != 280 || cfg.Height != 280 {
		t.Fatalf("GIF thumb = %d (%+v, %v)", rec.Code, cfg, err)
	}

	// 5. Large static WebP (400x300) -> ?thumb=1 decodes via x/image/webp and resizes to 280x210 JPEG.
	idWebP, _ := saveOne("thumb-webp", ".webp", makeRealLargeWebPVP8L(t))
	rec = get("/v1/manager/images/" + idWebP + "?thumb=1")
	cfg, format, err = image.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
	if rec.Code != http.StatusOK || err != nil || format != "jpeg" || cfg.Width != 280 || cfg.Height != 210 {
		t.Fatalf("static WebP thumb = %d (%+v, %q, %v)", rec.Code, cfg, format, err)
	}

	// 6. Small image (<=280px) is NOT upscaled and served as original bytes.
	smallPNG := makeTestPNG(t, 120, 80)
	idSmall, _ := saveOne("thumb-small", ".png", smallPNG)
	rec = get("/v1/manager/images/" + idSmall + "?thumb=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
		t.Fatalf("small PNG thumb was modified: code=%d ct=%q len=%d want=%d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len(), len(smallPNG))
	}

	// 7. Animated WebP is served as original bytes with image/webp.
	animWebP := makeAnimatedWebP(t)
	idAnim, _ := saveOne("thumb-anim-webp", ".webp", animWebP)
	rec = get("/v1/manager/images/" + idAnim + "?thumb=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/webp" || !bytes.Equal(rec.Body.Bytes(), animWebP) {
		t.Fatalf("animated WebP thumb = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// 8. Pruned/expired screenshot returns 404 with Cache-Control: no-store.
	oldTime := now.Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(pathPNG, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := inbox.PruneScreenshots(now); err != nil {
		t.Fatal(err)
	}
	rec = get("/v1/manager/images/" + idPNG + "?thumb=1")
	if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expired image = %d (Cache-Control=%q), want 404 no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestReadManagerFeedStructuredImages(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	home := "/Users/alice"

	id1 := "web-a4f8c102e9b34d7a1209f3e8c4567b12-1.png"
	id2 := "web-a4f8c102e9b34d7a1209f3e8c4567b12-2.webp"
	id3 := "web-c91e04b7d2a18f33018a556e9d231a08-1.jpg"
	id4 := "web-c91e04b7d2a18f33018a556e9d231a08-2.gif"

	shot1 := filepath.Join(home, ".local", "state", "dev", "screenshots", id1)
	shot2 := filepath.Join(stateDir, "dev", "screenshots", id2)
	shot3 := filepath.Join(home, ".local", "state", "dev", "screenshots", id3)
	shot4 := filepath.Join(home, ".local", "state", "dev", "screenshots", id4)

	claudeTr := filepath.Join(t.TempDir(), "claude.jsonl")
	claudeLines := strings.Join([]string{
		// Text + 1 web screenshot path under homeDir -> extracted into Images, stripped from Text.
		`{"type":"user","uuid":"c-u1","timestamp":"2026-12-10T10:00:00Z","message":{"content":"Check padding\n\n` + shot1 + `"}}`,
		// Text + 2 web screenshot paths inside <pasted_content> -> extracted into Images, zero duplicate [image].
		`{"type":"user","uuid":"c-u2","timestamp":"2026-12-10T10:01:00Z","message":{"content":"Compare both\n\n<pasted_content>` + shot1 + `\n` + shot2 + `</pasted_content>"}}`,
		// Image-only message with 2 web screenshot paths -> kept with empty Text and 2 Images.
		`{"type":"user","uuid":"c-u3","timestamp":"2026-12-10T10:02:00Z","message":{"content":"` + shot3 + `\n` + shot4 + `"}}`,
		// Inline image block + [Image #1] with NO web-* file -> fallback [image] chip, no Images.
		`{"type":"user","uuid":"c-u4","timestamp":"2026-12-10T10:03:00Z","message":{"content":[{"type":"text","text":"[Image #1] pasted from clipboard"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(claudeTr, []byte(claudeLines), 0o600); err != nil {
		t.Fatal(err)
	}

	cFeed, err := ReadManagerFeed([]ManagerSession{{SessionID: "c1", Agent: "claude", TranscriptPath: claudeTr}}, "c1:0", 20, home)
	if err != nil {
		t.Fatal(err)
	}
	cRaw, _ := json.Marshal(cFeed)
	for _, leak := range []string{home, stateDir, "screenshots/", "<pasted_content"} {
		if strings.Contains(string(cRaw), leak) {
			t.Fatalf("claude feed JSON leaked %q: %s", leak, cRaw)
		}
	}
	if len(cFeed.Messages) != 4 {
		t.Fatalf("claude got %d msgs, want 4: %+v", len(cFeed.Messages), cFeed.Messages)
	}
	if cFeed.Messages[0].Text != "Check padding" || len(cFeed.Messages[0].Images) != 1 || cFeed.Messages[0].Images[0].ID != id1 {
		t.Errorf("c-u1 = %+v", cFeed.Messages[0])
	}
	if cFeed.Messages[1].Text != "Compare both" || len(cFeed.Messages[1].Images) != 2 || cFeed.Messages[1].Images[0].ID != id1 || cFeed.Messages[1].Images[1].ID != id2 {
		t.Errorf("c-u2 = %+v", cFeed.Messages[1])
	}
	if cFeed.Messages[2].Text != "" || len(cFeed.Messages[2].Images) != 2 || cFeed.Messages[2].Images[0].ID != id3 || cFeed.Messages[2].Images[1].ID != id4 {
		t.Errorf("c-u3 = %+v", cFeed.Messages[2])
	}
	if cFeed.Messages[3].Text != "[image] pasted from clipboard" || len(cFeed.Messages[3].Images) != 0 {
		t.Errorf("c-u4 = %+v", cFeed.Messages[3])
	}

	// Agy transcript_full.jsonl with <USER_REQUEST> containing 3 web-* paths + image-only turn.
	agyTr := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	agyLines := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T10:05:00Z","content":"<USER_REQUEST>\nSprawdź zrzuty z /Users/alice/dev\n\n` + shot1 + `\n` + shot2 + `\n` + shot3 + `\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nCurrent time: 10:05\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-10T10:06:00Z","content":"<USER_REQUEST>\n<pasted_content>` + shot4 + `</pasted_content>\n</USER_REQUEST>"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(agyTr, []byte(agyLines), 0o600); err != nil {
		t.Fatal(err)
	}

	aFeed, err := ReadManagerFeed([]ManagerSession{{SessionID: "a1", Agent: "agy", TranscriptPath: agyTr}}, "a1:0", 20, home)
	if err != nil {
		t.Fatal(err)
	}
	aRaw, _ := json.Marshal(aFeed)
	for _, leak := range []string{home, stateDir, "screenshots/", "<USER_REQUEST>", "<pasted_content"} {
		if strings.Contains(string(aRaw), leak) {
			t.Fatalf("agy feed JSON leaked %q: %s", leak, aRaw)
		}
	}
	if len(aFeed.Messages) != 2 {
		t.Fatalf("agy got %d msgs, want 2: %+v", len(aFeed.Messages), aFeed.Messages)
	}
	if aFeed.Messages[0].Text != "Sprawdź zrzuty z ~/dev" || len(aFeed.Messages[0].Images) != 3 ||
		aFeed.Messages[0].Images[0].ID != id1 || aFeed.Messages[0].Images[1].ID != id2 || aFeed.Messages[0].Images[2].ID != id3 {
		t.Errorf("agy step 0 = %+v", aFeed.Messages[0])
	}
	if aFeed.Messages[1].Text != "" || len(aFeed.Messages[1].Images) != 1 || aFeed.Messages[1].Images[0].ID != id4 {
		t.Errorf("agy step 1 = %+v", aFeed.Messages[1])
	}
}

func TestReadManagerFeedAgyImageOnlyAndMedia(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	home := "/Users/alice"

	id1 := "web-11111111111111111111111111111111-1.png"
	id2 := "web-11111111111111111111111111111111-2.jpg"
	id3 := "web-11111111111111111111111111111111-3.webp"
	id4 := "web-11111111111111111111111111111111-4.gif"
	shot1 := filepath.Join(home, ".local", "state", "dev", "screenshots", id1)
	shot2 := filepath.Join(home, ".local", "state", "dev", "screenshots", id2)
	shot3 := filepath.Join(home, ".local", "state", "dev", "screenshots", id3)
	shot4 := filepath.Join(home, ".local", "state", "dev", "screenshots", id4)

	imgMarker := "<!-- dev-images:0123456789abcdef0123456789abcdef -->"
	agyTr := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	agyLines := strings.Join([]string{
		// 1. Image-only send with 4 web-* paths + per-send dev-images marker -> empty Text, 4 Images in exact order, marker stripped.
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T09:00:00Z","content":"<USER_REQUEST>\n` + shot1 + `\n` + shot2 + `\n` + shot3 + `\n` + shot4 + `\n` + imgMarker + `\n</USER_REQUEST>"}`,
		// 2. Media-only USER_INPUT with standalone per-send dev-images marker and .user_uploaded/ media -> NOT dropped, shows [image] markers, no path leak.
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T09:05:00Z","content":"<USER_REQUEST>\n` + imgMarker + `\n</USER_REQUEST>","media":[{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_0_abc.jpg"},{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_1_def.jpg"}]}`,
		// 3. Historical mixed turn (like 11:07): 1 web-* path in content + text + 4 .user_uploaded/ in media ->
		// emits 4 opaque images as a separate labeled bubble (:media), NOT merged into the later caption bubble!
		`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:07:20Z","content":"<USER_REQUEST>\nCaption text\n\n` + shot1 + `\n<!-- dev-page:0123456789abcdef0123456789abcdef -->\n</USER_REQUEST>","media":[{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_0_aaa.jpg"},{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_1_bbb.jpg"},{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_2_ccc.jpg"},{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_3_ddd.jpg"}]}`,
		// 4. Historical boss inbox burst that swallowed 3 stuck .user_uploaded/ images -> emits user bubble (:media) + inbox_pill.
		`{"step_index":3,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T08:09:16Z","content":"<USER_REQUEST>\n[dev boss inbox]\nboss-dev finished: task ready\n</USER_REQUEST>","media":[{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_0_111.jpg"},{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_1_222.jpg"},{"mime_type":"image/jpeg","uri":"/Users/alice/.gemini/brain/s/.user_uploaded/uploaded_media_2_333.jpg"}]}`,
		// 5. Non-array media (object) does not break unmarshaling or drop the row.
		`{"step_index":4,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:10:00Z","content":"<USER_REQUEST>\n\n</USER_REQUEST>","media":{"mime_type":"image/png","uri":"` + shot2 + `"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(agyTr, []byte(agyLines), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions := []ManagerSession{{SessionID: "a1", Agent: "agy", TranscriptPath: agyTr}}
	feed, err := ReadManagerFeed(sessions, "a1:0", 20, home)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(feed)
	for _, leak := range []string{home, "dev-images", "dev-page", ".user_uploaded", "uploaded_media"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("agy feed leaked %q: %s", leak, raw)
		}
	}
	// Expect 7 messages: step 0, step 1, step 2 (:media), step 2 (caption + 1 thumb), step 3 (:media), step 3 (inbox_pill), step 4.
	if len(feed.Messages) != 7 {
		t.Fatalf("got %d messages, want 7: %+v", len(feed.Messages), feed.Messages)
	}
	if m := feed.Messages[0]; m.Role != "user" || m.Text != "" || m.Note != "" || len(m.Images) != 4 ||
		m.Images[0].ID != id1 || m.Images[1].ID != id2 || m.Images[2].ID != id3 || m.Images[3].ID != id4 {
		t.Errorf("step 0 (4 image-only) = %+v", m)
	}
	if m := feed.Messages[1]; m.Role != "user" || m.Text != "[image] [image]" || m.Note != "" || len(m.Images) != 0 {
		t.Errorf("step 1 (media-only) = %+v", m)
	}
	if m := feed.Messages[2]; m.ID != "a1:step:2:media" || m.Role != "user" || m.Text != "[image] [image] [image] [image]" || m.Note != "zdjęcia dołączone do wiadomości poniżej" || len(m.Images) != 0 {
		t.Errorf("step 2 (:media separate from caption) = %+v", m)
	}
	if m := feed.Messages[3]; m.ID != "a1:step:2" || m.Role != "user" || m.Text != "Caption text" || m.Note != "" || len(m.Images) != 1 || m.Images[0].ID != id1 {
		t.Errorf("step 2 (caption + 1 thumb only) = %+v", m)
	}
	if m := feed.Messages[4]; m.ID != "a1:step:3:media" || m.Role != "user" || m.Kind != "chat" || m.Text != "[image] [image] [image]" || m.Note != "zdjęcia dołączone do wiadomości poniżej" {
		t.Errorf("step 3 (:media) = %+v", m)
	}
	if m := feed.Messages[5]; m.ID != "a1:step:3" || m.Role != "system" || m.Kind != "inbox_pill" {
		t.Errorf("step 3 (inbox_pill) = %+v", m)
	}
	if m := feed.Messages[6]; m.Role != "user" || m.Text != "" || len(m.Images) != 1 || m.Images[0].ID != id2 {
		t.Errorf("step 4 (object media web ID) = %+v", m)
	}

	// Cursor pagination with limit=5 lands between step 3 (:media) and step 3 (inbox_pill) ->
	// must keep the line atomic so step 3's inbox_pill is NEVER skipped!
	p1, err := ReadManagerFeed(sessions, "a1:0", 5, home)
	if err != nil {
		t.Fatal(err)
	}
	if !p1.HasMore || len(p1.Messages) != 4 {
		t.Fatalf("page 1 = %d msgs (hasMore=%v), want 4 atomic msgs before step 3", len(p1.Messages), p1.HasMore)
	}
	p2, err := ReadManagerFeed(sessions, p1.NextCursor, 10, home)
	if err != nil {
		t.Fatal(err)
	}
	if p2.HasMore || len(p2.Messages) != 3 || p2.Messages[0].ID != "a1:step:3:media" || p2.Messages[1].ID != "a1:step:3" || p2.Messages[2].ID != "a1:step:4" {
		t.Fatalf("page 2 = %+v, want [a1:step:3:media, a1:step:3, a1:step:4]", p2.Messages)
	}

	// Finding 3: literal user text / slash command / standalone dev-images marker without media stays whole!
	litTr := filepath.Join(t.TempDir(), "literal_transcript_full.jsonl")
	litRows := strings.Join([]string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:00:00Z","content":"<USER_REQUEST>\nHello terminal\n` + imgMarker + `\n</USER_REQUEST>"}`,
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:00:01Z","content":"<USER_REQUEST>\n/status\n` + imgMarker + `\n</USER_REQUEST>"}`,
		`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:00:02Z","content":"<USER_REQUEST>\n` + imgMarker + `\n</USER_REQUEST>"}`,
		`{"step_index":3,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:00:03Z","content":"<USER_REQUEST>\nFollowup text\n</USER_REQUEST>","media":[{"mime_type":"image/jpeg","uri":"/tmp/.user_uploaded/one.jpg"}]}`,
	}, "\n") + "\n"
	if err := os.WriteFile(litTr, []byte(litRows), 0o600); err != nil {
		t.Fatal(err)
	}
	litFeed, err := ReadManagerFeed([]ManagerSession{{SessionID: "lit", Agent: "agy", TranscriptPath: litTr}}, "lit:0", 10, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(litFeed.Messages) != 5 {
		t.Fatalf("literal feed got %d msgs, want 5: %+v", len(litFeed.Messages), litFeed.Messages)
	}
	if litFeed.Messages[0].Text != "Hello terminal\n"+imgMarker {
		t.Errorf("terminal text lost literal marker: %q", litFeed.Messages[0].Text)
	}
	if litFeed.Messages[1].Text != "/status\n"+imgMarker {
		t.Errorf("slash command lost literal marker: %q", litFeed.Messages[1].Text)
	}
	if litFeed.Messages[2].Text != imgMarker {
		t.Errorf("standalone literal marker dropped/altered: %q", litFeed.Messages[2].Text)
	}
	if litFeed.Messages[3].ID != "lit:step:3:media" || litFeed.Messages[3].Note != "zdjęcie dołączone do wiadomości poniżej" || litFeed.Messages[4].Text != "Followup text" {
		t.Errorf("single opaque media with later text = %+v / %+v", litFeed.Messages[3], litFeed.Messages[4])
	}

	// Finding 4: initial load (cursor=="") and stale-cursor reload keep sibling pairs together at limit=1 and limit=80!
	pairOnlyTr := filepath.Join(t.TempDir(), "pair_only_transcript_full.jsonl")
	pairLine := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:11:00Z","content":"<USER_REQUEST>\n[dev boss inbox]\nboss-dev: done\n</USER_REQUEST>","media":[{"mime_type":"image/png","uri":"/tmp/.user_uploaded/u0.png"}]}` + "\n"
	if err := os.WriteFile(pairOnlyTr, []byte(pairLine), 0o600); err != nil {
		t.Fatal(err)
	}
	pairSess := []ManagerSession{{SessionID: "pair", Agent: "agy", TranscriptPath: pairOnlyTr}}
	for _, cur := range []string{"", "pruned-session:999"} {
		f, err := ReadManagerFeed(pairSess, cur, 1, home)
		if err != nil {
			t.Fatal(err)
		}
		if f.HasMore || len(f.Messages) != 2 || f.Messages[0].ID != "pair:step:0:media" || f.Messages[1].ID != "pair:step:0" {
			t.Fatalf("reload cursor=%q limit=1 split pair: %+v", cur, f)
		}
	}
	// 80-message page boundary: pair at start followed by 79 text turns (81 messages total) must not split the pair!
	var b80 strings.Builder
	b80.WriteString(pairLine)
	for i := 1; i <= 79; i++ {
		b80.WriteString(`{"step_index":` + strconv.Itoa(i) + `,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:12:00Z","content":"<USER_REQUEST>\nmsg\n</USER_REQUEST>"}` + "\n")
	}
	tr80 := filepath.Join(t.TempDir(), "boundary80_transcript_full.jsonl")
	if err := os.WriteFile(tr80, []byte(b80.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	f80, err := ReadManagerFeed([]ManagerSession{{SessionID: "b80", Agent: "agy", TranscriptPath: tr80}}, "", 80, home)
	if err != nil {
		t.Fatal(err)
	}
	if f80.HasMore || len(f80.Messages) != 81 || f80.Messages[0].ID != "b80:step:0:media" || f80.Messages[1].ID != "b80:step:0" {
		t.Fatalf("80-msg reload boundary split pair: len=%d hasMore=%v first=%+v", len(f80.Messages), f80.HasMore, f80.Messages[:min(2, len(f80.Messages))])
	}

	// Cursor pagination with limit=1 on a 2-message line (:media + inbox_pill) keeps the line atomic and never drops inbox_pill.
	oneLineTr := filepath.Join(t.TempDir(), "one_line_transcript_full.jsonl")
	oneLineRows := `{"step_index":10,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:11:00Z","content":"<USER_REQUEST>\n[dev boss inbox]\nboss-dev: done\n</USER_REQUEST>","media":[{"mime_type":"image/png","uri":"/tmp/.user_uploaded/u0.png"}]}` + "\n" +
		`{"step_index":11,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:12:00Z","content":"<USER_REQUEST>\n<system-reminder>internal</system-reminder>\n</USER_REQUEST>","media":[{"mime_type":"image/png","uri":"/tmp/.user_uploaded/u1.png"}]}` + "\n" +
		`{"step_index":12,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:13:00Z","content":"<USER_REQUEST></USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>","media":[{"mime_type":"image/png","uri":"/tmp/.user_uploaded/u2.png"}]}` + "\n"
	if err := os.WriteFile(oneLineTr, []byte(oneLineRows), 0o600); err != nil {
		t.Fatal(err)
	}
	oneSess := []ManagerSession{{SessionID: "a2", Agent: "agy", TranscriptPath: oneLineTr}}
	lim1, err := ReadManagerFeed(oneSess, "a2:0", 1, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(lim1.Messages) != 2 || lim1.Messages[0].ID != "a2:step:10:media" || lim1.Messages[1].ID != "a2:step:10" {
		t.Fatalf("limit=1 atomic pair = %+v, want [a2:step:10:media, a2:step:10]", lim1.Messages)
	}
	lim2, err := ReadManagerFeed(oneSess, lim1.NextCursor, 10, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(lim2.Messages) != 2 || lim2.Messages[0].ID != "a2:step:11:media" || lim2.Messages[1].ID != "a2:step:12" || lim2.Messages[1].Text != "[image]" {
		t.Fatalf("after limit=1 pair = %+v, want [<system-reminder>:media, empty USER_REQUEST media]", lim2.Messages)
	}
	// Stale/unknown cursor falls back to tail slicing (newest messages, not oldest).
	staleTail, err := ReadManagerFeed(oneSess, "pruned-session:999", 2, home)
	if err != nil {
		t.Fatal(err)
	}
	if !staleTail.HasMore || len(staleTail.Messages) != 2 || staleTail.Messages[0].ID != "a2:step:11:media" || staleTail.Messages[1].ID != "a2:step:12" {
		t.Fatalf("stale cursor tail = %+v, want newest 2 msgs", staleTail.Messages)
	}

	// Multi-chunk (> maxFeedReadBytes) transcript whose final chunk starts with a sibling pair (:media + inbox_pill)
	// followed by limit-1 messages: walking start back to 0 must still keep HasMore=true because earlier bytes exist.
	chunkTr := filepath.Join(t.TempDir(), "multichunk_transcript_full.jsonl")
	var chunkBuf bytes.Buffer
	chunkBuf.WriteString(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T08:00:00Z","content":"<USER_REQUEST>\nearlier turn\n</USER_REQUEST>"}` + "\n")
	pad := strings.Repeat("x", 64*1024)
	for i := 0; i < 36; i++ { // >2 MiB of non-message tool rows so readSessionTail stops with end > 0
		chunkBuf.WriteString(`{"step_index":` + strconv.Itoa(i+1) + `,"source":"MODEL","type":"TOOL_RESULT","status":"DONE","content":"` + pad + `"}` + "\n")
	}
	chunkBuf.WriteString(`{"step_index":100,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:20:00Z","content":"<USER_REQUEST>\n[dev boss inbox]\nboss-dev: done\n</USER_REQUEST>","media":[{"mime_type":"image/png","uri":"/tmp/.user_uploaded/u0.png"}]}` + "\n")
	chunkBuf.WriteString(`{"step_index":101,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-16T10:21:00Z","content":"<USER_REQUEST>\nlatest\n</USER_REQUEST>"}` + "\n")
	if err := os.WriteFile(chunkTr, chunkBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	chunkFeed, err := ReadManagerFeed([]ManagerSession{{SessionID: "a3", Agent: "agy", TranscriptPath: chunkTr}}, "", 2, home)
	if err != nil {
		t.Fatal(err)
	}
	if !chunkFeed.HasMore || len(chunkFeed.Messages) != 3 || chunkFeed.Messages[0].ID != "a3:step:100:media" || chunkFeed.Messages[1].ID != "a3:step:100" {
		t.Fatalf("multi-chunk tail pair = (hasMore=%v, len=%d, ids=%+v), want HasMore=true and kept pair", chunkFeed.HasMore, len(chunkFeed.Messages), chunkFeed.Messages)
	}

	// Codex local_images containing allowlisted web-* screenshot paths with empty message extracts thumbnails,
	// and non-web paths/text+local_images stay deduplicated without doubling [image].
	codexTr := filepath.Join(t.TempDir(), "rollout.jsonl")
	codexLines := `{"timestamp":"2026-12-16T10:15:00Z","type":"event_msg","payload":{"type":"user_message","message":"","local_images":["` + shot1 + `","` + shot3 + `"]}}` + "\n" +
		`{"timestamp":"2026-12-16T10:16:00Z","type":"event_msg","payload":{"type":"user_message","message":"","images":["private-blob"],"local_images":["` + shot2 + `","/private/other.png"]}}` + "\n" +
		`{"timestamp":"2026-12-16T10:17:00Z","type":"event_msg","payload":{"type":"user_message","message":"/private/same.png","local_images":["/private/same.png"]}}` + "\n" +
		`{"timestamp":"2026-12-16T10:18:00Z","type":"event_msg","payload":{"type":"user_message","message":"Caption\n` + shot1 + `","local_images":["` + shot1 + `","` + shot4 + `"]}}` + "\n" +
		`{"timestamp":"2026-12-16T10:19:00Z","type":"event_msg","payload":{"type":"user_message","message":"Mixed\n` + shot1 + `","local_images":["` + shot1 + `","/private/other.png"]}}` + "\n"
	if err := os.WriteFile(codexTr, []byte(codexLines), 0o600); err != nil {
		t.Fatal(err)
	}
	cFeed, err := ReadManagerFeed([]ManagerSession{{SessionID: "cx1", Agent: "codex", TranscriptPath: codexTr}}, "cx1:0", 10, home)
	if err != nil {
		t.Fatal(err)
	}
	cRaw, _ := json.Marshal(cFeed)
	for _, leak := range []string{home, "/private/other.png", "/private/same.png", "private-blob", "screenshots/"} {
		if strings.Contains(string(cRaw), leak) {
			t.Fatalf("codex feed leaked %q: %s", leak, cRaw)
		}
	}
	if len(cFeed.Messages) != 5 {
		t.Fatalf("codex got %d msgs, want 5: %+v", len(cFeed.Messages), cFeed.Messages)
	}
	if m := cFeed.Messages[0]; m.Text != "" || len(m.Images) != 2 || m.Images[0].ID != id1 || m.Images[1].ID != id3 {
		t.Errorf("codex msg 0 = %+v", m)
	}
	if m := cFeed.Messages[1]; m.Text != "[image] [image]" || len(m.Images) != 1 || m.Images[0].ID != id2 {
		t.Errorf("codex msg 1 = %+v", m)
	}
	if m := cFeed.Messages[2]; m.Text != "[image]" || len(m.Images) != 0 {
		t.Errorf("codex msg 2 (same non-web path dedup) = %+v, want single [image]", m)
	}
	if m := cFeed.Messages[3]; m.Text != "Caption" || len(m.Images) != 2 || m.Images[0].ID != id1 || m.Images[1].ID != id4 {
		t.Errorf("codex msg 3 (caption + deduped web IDs) = %+v", m)
	}
	if m := cFeed.Messages[4]; m.Text != "[image]\n\nMixed" || len(m.Images) != 1 || m.Images[0].ID != id1 {
		t.Errorf("codex msg 4 (web path + opaque local_image) = %+v", m)
	}
}

func TestManagerThumbnailSkipsHugeOriginals(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 400, 300))); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes() // would be thumbnailed if decoded; meta claims a 20M px original
	meta := managerImageMeta{Ext: ".png", ContentType: "image/png", Width: 5000, Height: 4000}
	out, ct := makeManagerThumbnail(data, meta)
	if !bytes.Equal(out, data) || ct != "image/png" {
		t.Fatalf("huge original = %q %s, want the original bytes served as-is", out, ct)
	}
}
