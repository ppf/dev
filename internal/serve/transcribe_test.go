package serve

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func makeAudioMultipart(t *testing.T, audio []byte, lang string, includeAudio bool) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if lang != "" {
		if err := mw.WriteField("lang", lang); err != nil {
			t.Fatal(err)
		}
	}
	if includeAudio {
		fw, err := mw.CreateFormFile("audio", "dictation.m4a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(audio); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp parent %s: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("temp dir not cleaned up; leftover entries: %v", names)
	}
}

func TestManagerTranscribeAuthAndGuards(t *testing.T) {
	now := time.Unix(1700000000, 0)
	authDir := t.TempDir()
	auth := &Auth{Dir: authDir, BindKind: Loopback, Now: func() time.Time { return now }}
	binDir := t.TempDir()
	tempParent := t.TempDir()
	modelPath := filepath.Join(binDir, "model.bin")
	if err := os.WriteFile(modelPath, []byte("fake-model"), 0o600); err != nil {
		t.Fatal(err)
	}
	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFF' > "$out"`)
	wBin := writeFakeScript(t, binDir, "whisper-cli", `printf 'Cześć świecie\n'`)

	mgrGuard := func(next http.Handler) http.Handler {
		return SameOrigin(auth.SessionWithScope(ScopeManager, false)(next))
	}
	h := Handler(Config{
		Version:           "v1",
		Now:               func() time.Time { return now },
		Guard:             SameOrigin,
		ManagerGuard:      mgrGuard,
		ManagerSendGuard:  mgrGuard,
		ManagerTranscribe: NewTranscriber(TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}),
		Pair:              http.HandlerFunc(auth.Pair),
	})

	pair := func(device string, scopes []string) *http.Cookie {
		t.Helper()
		code, err := NewScopedCode(authDir, scopes, now)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/pair", strings.NewReader(`{"code":"`+code+`","device":"`+device+`"}`))
		r.RemoteAddr = "127.0.0.1:54321"
		r.Host = "mac-studio-1.tailff78fc.ts.net"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("pair %v: %d %s", scopes, w.Code, w.Body)
		}
		return w.Result().Cookies()[0]
	}

	boardCookie := pair("board-dev", []string{ScopeBoard})
	mgrCookie := pair("mgr-dev", []string{ScopeBoard, ScopeManager})

	// GET returns 405 POST only.
	{
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8417/v1/manager/transcribe", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodPost {
			t.Errorf("GET /v1/manager/transcribe = %d Allow=%q, want 405 POST", w.Code, w.Header().Get("Allow"))
		}
	}

	post := func(cookie *http.Cookie, pageHeader bool, origin string) *httptest.ResponseRecorder {
		buf, ct := makeAudioMultipart(t, []byte("fake-m4a-bytes"), "pl", true)
		r := httptest.NewRequest(http.MethodPost, "/v1/manager/transcribe", buf)
		r.RemoteAddr = "127.0.0.1:54321"
		r.Host = "mac-studio-1.tailff78fc.ts.net"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Content-Type", ct)
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if pageHeader {
			r.Header.Set("X-Dev-Page", "1")
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	if w := post(nil, true, "https://mac-studio-1.tailff78fc.ts.net"); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated = %d %s, want 401", w.Code, w.Body)
	}
	if w := post(boardCookie, true, "https://mac-studio-1.tailff78fc.ts.net"); w.Code != http.StatusForbidden {
		t.Errorf("board-only scope = %d %s, want 403", w.Code, w.Body)
	}
	if w := post(mgrCookie, false, "https://mac-studio-1.tailff78fc.ts.net"); w.Code != http.StatusForbidden {
		t.Errorf("missing X-Dev-Page = %d %s, want 403", w.Code, w.Body)
	}
	if w := post(mgrCookie, true, "https://evil.example"); w.Code != http.StatusForbidden {
		t.Errorf("cross-origin = %d %s, want 403", w.Code, w.Body)
	}
	if w := post(mgrCookie, true, "https://mac-studio-1.tailff78fc.ts.net"); w.Code != http.StatusOK {
		t.Fatalf("authorized HTTPS proxy = %d %s, want 200", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)
}

func TestManagerTranscribePipelineAndCleanup(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	argsLog := filepath.Join(binDir, "args.log")
	permsLog := filepath.Join(binDir, "perms.log")
	modelPath := filepath.Join(binDir, "ggml-large-v3-turbo.bin")
	if err := os.WriteFile(modelPath, []byte("fake-model-weights"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake ffmpeg records its arguments and verifies permissions on tmpDir (0700) and input/wav files (0600).
	ffBin := writeFakeScript(t, binDir, "ffmpeg", `
echo "ffmpeg: $*" >> "`+argsLog+`"
in=""
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-i" ]; then in="$a"; fi
  out="$a"
  prev="$a"
done
dir=$(dirname "$in")
stat -f '%Lp' "$dir" "$in" "$out" >> "`+permsLog+`" 2>/dev/null || stat -c '%a' "$dir" "$in" "$out" >> "`+permsLog+`"
printf 'RIFFfakewav' > "$out"
`)
	// Fake whisper-cli records its arguments and outputs Polish text with surrounding whitespace/newlines.
	wBin := writeFakeScript(t, binDir, "whisper-cli", `
echo "whisper: $*" >> "`+argsLog+`"
printf '  Zażółć gęślą jaźń.\n  Sprawdź PR #816! \n'
`)

	h := Handler(Config{
		Version:           "v1",
		Now:               time.Now,
		Guard:             noGuard,
		ManagerSendGuard:  noGuard,
		ManagerTranscribe: NewTranscriber(TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}),
		Pair:              http.NotFoundHandler(),
	})

	logged := captureLog(t)
	buf, ct := makeAudioMultipart(t, []byte("fake-audio-data"), "", true)
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", buf)
	r.Header.Set("Content-Type", ct)
	r.Header.Set("X-Dev-Page", "1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("transcribe = %d %s, want 200", w.Code, w.Body)
	}
	var got struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	const wantText = "Zażółć gęślą jaźń. Sprawdź PR #816!"
	if got.Text != wantText {
		t.Errorf("text = %q, want %q", got.Text, wantText)
	}
	if strings.Contains(logged.String(), "Zażółć") || strings.Contains(logged.String(), "PR #816") {
		t.Errorf("transcription text leaked to logs: %q", logged.String())
	}

	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	argsStr := string(argsBytes)
	for _, want := range []string{"-y -i ", "-t 300 -ar 16000 -ac 1 -c:a pcm_s16le", "-m " + modelPath + " -l pl -nt -np -f "} {
		if !strings.Contains(argsStr, want) {
			t.Errorf("args log missing %q:\n%s", want, argsStr)
		}
	}

	permsBytes, err := os.ReadFile(permsLog)
	if err != nil {
		t.Fatal(err)
	}
	perms := strings.Fields(string(permsBytes))
	if len(perms) != 3 || perms[0] != "700" || perms[1] != "600" || perms[2] != "600" {
		t.Errorf("temp permissions = %v, want [700 600 600]", perms)
	}

	assertEmptyDir(t, tempParent)
}

func TestManagerTranscribeValidationLimitsAndErrors(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	modelPath := filepath.Join(binDir, "model.bin")
	if err := os.WriteFile(modelPath, []byte("fake-model"), 0o600); err != nil {
		t.Fatal(err)
	}
	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFF' > "$out"`)
	wBin := writeFakeScript(t, binDir, "whisper-cli", `printf 'ok\n'`)

	// Use a small MaxBytes (1024) for fast 413 testing while also asserting the default constant is 25 MB.
	if MaxTranscribeAudioBytes != 25<<20 {
		t.Fatalf("MaxTranscribeAudioBytes = %d, want %d", MaxTranscribeAudioBytes, 25<<20)
	}
	h := Handler(Config{
		Version:          "v1",
		Now:              time.Now,
		Guard:            noGuard,
		ManagerSendGuard: noGuard,
		ManagerTranscribe: NewTranscriber(TranscribeConfig{
			FFmpegBin:  ffBin,
			WhisperBin: wBin,
			ModelPath:  modelPath,
			TempParent: tempParent,
			MaxBytes:   1024,
		}),
		Pair: http.NotFoundHandler(),
	})

	send := func(audio []byte, lang string, includeAudio bool) *httptest.ResponseRecorder {
		buf, ct := makeAudioMultipart(t, audio, lang, includeAudio)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", buf)
		r.Header.Set("Content-Type", ct)
		r.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Non-multipart Content-Type -> 400.
	{
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", strings.NewReader(`{}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("non-multipart = %d %s, want 400", w.Code, w.Body)
		}
	}

	// Missing audio field -> 400.
	if w := send(nil, "pl", false); w.Code != http.StatusBadRequest {
		t.Errorf("missing audio = %d %s, want 400", w.Code, w.Body)
	}
	// Empty audio field -> 400.
	if w := send(nil, "pl", true); w.Code != http.StatusBadRequest {
		t.Errorf("empty audio = %d %s, want 400", w.Code, w.Body)
	}
	// Invalid lang -> 400.
	for _, badLang := range []string{"../etc", "-x", "pl;id", "polish", "en_US", "12"} {
		if w := send([]byte("abc"), badLang, true); w.Code != http.StatusBadRequest {
			t.Errorf("lang %q = %d %s, want 400", badLang, w.Code, w.Body)
		}
	}
	// Valid lang ("en", "auto") -> 200.
	for _, goodLang := range []string{"en", "auto", "PL"} {
		if w := send([]byte("abc"), goodLang, true); w.Code != http.StatusOK {
			t.Errorf("lang %q = %d %s, want 200", goodLang, w.Code, w.Body)
		}
	}
	// Exact MaxBytes (1024) -> 200.
	if w := send(bytes.Repeat([]byte("a"), 1024), "pl", true); w.Code != http.StatusOK {
		t.Errorf("exact limit = %d %s, want 200", w.Code, w.Body)
	}
	// MaxBytes + 1 -> 413.
	if w := send(bytes.Repeat([]byte("a"), 1025), "pl", true); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("over limit = %d %s, want 413", w.Code, w.Body)
	}
	// Massive body hitting MaxBytesReader -> 413.
	if w := send(bytes.Repeat([]byte("a"), 128<<10), "pl", true); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("way over limit = %d %s, want 413", w.Code, w.Body)
	}

	assertEmptyDir(t, tempParent)
}

func TestManagerTranscribeConcurrencyAndMissingSetup(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	modelPath := filepath.Join(binDir, "model.bin")
	if err := os.WriteFile(modelPath, []byte("fake-model"), 0o600); err != nil {
		t.Fatal(err)
	}
	startedFile := filepath.Join(binDir, "started")
	releaseFile := filepath.Join(binDir, "release")

	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFF' > "$out"`)
	wBin := writeFakeScript(t, binDir, "whisper-cli", `
touch "`+startedFile+`"
while [ ! -f "`+releaseFile+`" ]; do sleep 0.02; done
printf 'gotowe\n'
`)

	h := Handler(Config{
		Version:           "v1",
		Now:               time.Now,
		Guard:             noGuard,
		ManagerSendGuard:  noGuard,
		ManagerTranscribe: NewTranscriber(TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}),
		Pair:              http.NotFoundHandler(),
	})

	sendReq := func() *httptest.ResponseRecorder {
		buf, ct := makeAudioMultipart(t, []byte("audio-bytes"), "pl", true)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", buf)
		r.Header.Set("Content-Type", ct)
		r.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	var (
		wg     sync.WaitGroup
		firstW *httptest.ResponseRecorder
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstW = sendReq()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(startedFile); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(startedFile); err != nil {
		t.Fatal("first transcription never started")
	}

	// Second concurrent request must be rejected immediately with 429.
	secondW := sendReq()
	if secondW.Code != http.StatusTooManyRequests {
		t.Errorf("concurrent request = %d %s, want 429", secondW.Code, secondW.Body)
	}

	// Release first request; it should finish 200, and a third request should then succeed.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if firstW.Code != http.StatusOK || !strings.Contains(firstW.Body.String(), `"gotowe"`) {
		t.Errorf("first request = %d %s, want 200 gotowe", firstW.Code, firstW.Body)
	}
	if thirdW := sendReq(); thirdW.Code != http.StatusOK {
		t.Errorf("request after completion = %d %s, want 200", thirdW.Code, thirdW.Body)
	}
	assertEmptyDir(t, tempParent)

	// Missing ffmpeg, whisper-cli, or model -> 503 with setup instructions.
	for _, tc := range []struct {
		name string
		cfg  TranscribeConfig
		want string
	}{
		{"missing ffmpeg", TranscribeConfig{FFmpegBin: filepath.Join(binDir, "no-ffmpeg"), WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}, "ffmpeg"},
		{"missing whisper", TranscribeConfig{FFmpegBin: ffBin, WhisperBin: filepath.Join(binDir, "no-whisper"), ModelPath: modelPath, TempParent: tempParent}, "whisper-cli"},
		{"missing model", TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: filepath.Join(binDir, "no-model.bin"), TempParent: tempParent}, "Whisper model not found"},
	} {
		mh := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: NewTranscriber(tc.cfg),
			Pair:              http.NotFoundHandler(),
		})
		buf, ct := makeAudioMultipart(t, []byte("audio-bytes"), "pl", true)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", buf)
		r.Header.Set("Content-Type", ct)
		r.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		mh.ServeHTTP(w, r)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: got %d %s, want 503 containing %q", tc.name, w.Code, w.Body, tc.want)
		}
	}
	assertEmptyDir(t, tempParent)
}

func TestManagerTranscribeCleanupOnSubprocessFailureAndEnvConfig(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	modelPath := filepath.Join(binDir, "env-model.bin")
	if err := os.WriteFile(modelPath, []byte("fake-model"), 0o600); err != nil {
		t.Fatal(err)
	}
	okFF := writeFakeScript(t, binDir, "ffmpeg-ok", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFF' > "$out"`)
	failFF := writeFakeScript(t, binDir, "ffmpeg-fail", `echo "bad audio" >&2; exit 1`)
	okW := writeFakeScript(t, binDir, "whisper-ok", `printf 'env ok\n'`)
	failW := writeFakeScript(t, binDir, "whisper-fail", `echo "whisper crash" >&2; exit 2`)

	runCase := func(cfg TranscribeConfig) *httptest.ResponseRecorder {
		h := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: NewTranscriber(cfg),
			Pair:              http.NotFoundHandler(),
		})
		buf, ct := makeAudioMultipart(t, []byte("audio-bytes"), "pl", true)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", buf)
		r.Header.Set("Content-Type", ct)
		r.Header.Set("X-Dev-Page", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	_ = captureLog(t)
	if w := runCase(TranscribeConfig{FFmpegBin: failFF, WhisperBin: okW, ModelPath: modelPath, TempParent: tempParent}); w.Code != http.StatusBadRequest {
		t.Errorf("ffmpeg failure = %d %s, want 400", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)

	if w := runCase(TranscribeConfig{FFmpegBin: okFF, WhisperBin: failW, ModelPath: modelPath, TempParent: tempParent}); w.Code != http.StatusInternalServerError {
		t.Errorf("whisper failure = %d %s, want 500", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)

	// Env variable fallback when TranscribeConfig paths are empty.
	t.Setenv(EnvFFmpegBin, okFF)
	t.Setenv(EnvWhisperBin, okW)
	t.Setenv(EnvWhisperModel, modelPath)
	if w := runCase(TranscribeConfig{TempParent: tempParent}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"env ok"`) {
		t.Errorf("env config = %d %s, want 200 env ok", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)
}
