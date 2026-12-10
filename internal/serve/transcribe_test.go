package serve

import (
	"bytes"
	"context"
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
		ManagerTranscribe: NewTranscriber(TranscribeConfig{Engine: EngineWhisper, FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}),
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
stat -c '%a' "$dir" "$in" "$out" >> "`+permsLog+`" 2>/dev/null || stat -f '%Lp' "$dir" "$in" "$out" >> "`+permsLog+`"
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
		ManagerTranscribe: NewTranscriber(TranscribeConfig{Engine: EngineWhisper, FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}),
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
			Engine:     EngineWhisper,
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
		ManagerTranscribe: NewTranscriber(TranscribeConfig{Engine: EngineWhisper, FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: modelPath, TempParent: tempParent}),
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
	noParakeet := filepath.Join(binDir, "no-addon.node")
	for _, tc := range []struct {
		name string
		cfg  TranscribeConfig
		want string
	}{
		{"missing ffmpeg", TranscribeConfig{FFmpegBin: filepath.Join(binDir, "no-ffmpeg"), WhisperBin: wBin, ModelPath: modelPath, ParakeetAddon: noParakeet, TempParent: tempParent}, "ffmpeg"},
		{"missing whisper", TranscribeConfig{FFmpegBin: ffBin, WhisperBin: filepath.Join(binDir, "no-whisper"), ModelPath: modelPath, ParakeetAddon: noParakeet, TempParent: tempParent}, "whisper-cli"},
		{"missing model", TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: filepath.Join(binDir, "no-model.bin"), ParakeetAddon: noParakeet, TempParent: tempParent}, "Whisper model not found"},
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

	noParakeet := filepath.Join(binDir, "no-addon.node")
	_ = captureLog(t)
	if w := runCase(TranscribeConfig{FFmpegBin: failFF, WhisperBin: okW, ModelPath: modelPath, ParakeetAddon: noParakeet, TempParent: tempParent}); w.Code != http.StatusBadRequest {
		t.Errorf("ffmpeg failure = %d %s, want 400", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)

	if w := runCase(TranscribeConfig{FFmpegBin: okFF, WhisperBin: failW, ModelPath: modelPath, ParakeetAddon: noParakeet, TempParent: tempParent}); w.Code != http.StatusInternalServerError {
		t.Errorf("whisper failure = %d %s, want 500", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)

	// Env variable fallback when TranscribeConfig paths are empty (with Parakeet absent -> whisper-cli fallback).
	t.Setenv(EnvFFmpegBin, okFF)
	t.Setenv(EnvWhisperBin, okW)
	t.Setenv(EnvWhisperModel, modelPath)
	t.Setenv(EnvParakeetAddon, noParakeet)
	if w := runCase(TranscribeConfig{TempParent: tempParent}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"env ok"`) {
		t.Errorf("env config = %d %s, want 200 env ok", w.Code, w.Body)
	}
	assertEmptyDir(t, tempParent)
}

func makeFakeParakeetFixtures(t *testing.T, root string) (addonPath, modelDir string) {
	t.Helper()
	addonPath = filepath.Join(root, "sherpa-onnx.node")
	if err := os.WriteFile(addonPath, []byte("fake-addon"), 0o600); err != nil {
		t.Fatal(err)
	}
	modelDir = filepath.Join(root, "parakeet-ultra-int8")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range parakeetModelFiles {
		if err := os.WriteFile(filepath.Join(modelDir, name), []byte("fake-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return addonPath, modelDir
}

func countFileLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func postTranscribe(t *testing.T, h http.Handler, ctx context.Context, audio []byte, lang string) *httptest.ResponseRecorder {
	t.Helper()
	buf, ct := makeAudioMultipart(t, audio, lang, true)
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8417/v1/manager/transcribe", buf)
	if ctx != nil {
		r = r.WithContext(ctx)
	}
	r.Header.Set("Content-Type", ct)
	r.Header.Set("X-Dev-Page", "1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestManagerTranscribeParakeetAutoReuseAndClose(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	addonPath, modelDir := makeFakeParakeetFixtures(t, binDir)
	whisperModel := filepath.Join(binDir, "whisper.bin")
	if err := os.WriteFile(whisperModel, []byte("fake-whisper"), 0o600); err != nil {
		t.Fatal(err)
	}
	startsFile := filepath.Join(binDir, "starts.log")
	exitsFile := filepath.Join(binDir, "exits.log")
	envLog := filepath.Join(binDir, "env.log")

	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFFfakewav' > "$out"`)
	wBin := writeFakeScript(t, binDir, "whisper-cli", `printf 'should-not-run-whisper\n'`)
	nodeBin := writeFakeScript(t, binDir, "node", `
echo "$$" >> "`+startsFile+`"
printf '%s|%s\n' "$DEV_PARAKEET_ADDON" "$DEV_PARAKEET_MODEL_DIR" >> "`+envLog+`"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '{"id":%s,"text":"  Cześć request %s! Hello world.  "}\n' "$id" "$id"
done
echo "$$" >> "`+exitsFile+`"
`)

	tr := NewTranscriber(TranscribeConfig{
		FFmpegBin:        ffBin,
		WhisperBin:       wBin,
		ModelPath:        whisperModel,
		NodeBin:          nodeBin,
		ParakeetAddon:    addonPath,
		ParakeetModelDir: modelDir,
		TempParent:       tempParent,
	})
	defer tr.Close()

	h := Handler(Config{
		Version:           "v1",
		Now:               time.Now,
		Guard:             noGuard,
		ManagerSendGuard:  noGuard,
		ManagerTranscribe: tr,
		Pair:              http.NotFoundHandler(),
	})

	// Worker must be lazy-started: zero starts before first request.
	if got := countFileLines(t, startsFile); got != 0 {
		t.Fatalf("starts before first request = %d, want 0", got)
	}

	logged := captureLog(t)

	// Request 1: auto mode selects Parakeet over whisper-cli.
	w1 := postTranscribe(t, h, nil, []byte("audio-1"), "pl")
	if w1.Code != http.StatusOK {
		t.Fatalf("req 1 = %d %s, want 200", w1.Code, w1.Body)
	}
	var res1 struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(w1.Body.Bytes(), &res1); err != nil {
		t.Fatal(err)
	}
	if res1.Text != "Cześć request 1! Hello world." {
		t.Errorf("req 1 text = %q, want %q", res1.Text, "Cześć request 1! Hello world.")
	}
	assertEmptyDir(t, tempParent)

	// Request 2: must reuse the exact same warm persistent worker (still 1 start).
	w2 := postTranscribe(t, h, nil, []byte("audio-2"), "en")
	if w2.Code != http.StatusOK {
		t.Fatalf("req 2 = %d %s, want 200", w2.Code, w2.Body)
	}
	var res2 struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &res2); err != nil {
		t.Fatal(err)
	}
	if res2.Text != "Cześć request 2! Hello world." {
		t.Errorf("req 2 text = %q, want %q", res2.Text, "Cześć request 2! Hello world.")
	}
	assertEmptyDir(t, tempParent)

	if got := countFileLines(t, startsFile); got != 1 {
		t.Errorf("worker starts across 2 requests = %d, want 1 (persistent reuse)", got)
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.TrimSpace(string(envBytes)), addonPath+"|"+modelDir; got != want {
		t.Errorf("worker env = %q, want %q", got, want)
	}
	if strings.Contains(logged.String(), "Cześć") || strings.Contains(logged.String(), "Hello world") {
		t.Errorf("transcription text leaked to logs: %q", logged.String())
	}

	// Close stops the persistent worker cleanly.
	tr.Close()
	if got := countFileLines(t, exitsFile); got != 1 {
		t.Errorf("worker clean exits after Close = %d, want 1", got)
	}
}

func TestManagerTranscribeParakeetCrashRecovery(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	addonPath, modelDir := makeFakeParakeetFixtures(t, binDir)
	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFFfakewav' > "$out"`)

	// Subtest 1: first worker crashes on first request; automatic restart once succeeds and is reused.
	t.Run("recovers on single crash", func(t *testing.T) {
		startsFile := filepath.Join(binDir, "crash-once-starts.log")
		crashedMarker := filepath.Join(binDir, "crashed-once")
		nodeBin := writeFakeScript(t, binDir, "node-crash-once", `
echo "$$" >> "`+startsFile+`"
if [ ! -f "`+crashedMarker+`" ]; then
  touch "`+crashedMarker+`"
  IFS= read -r _ || true
  exit 1
fi
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '{"id":%s,"text":"recovered %s"}\n' "$id" "$id"
done
`)
		tr := NewTranscriber(TranscribeConfig{
			Engine:           EngineParakeet,
			FFmpegBin:        ffBin,
			NodeBin:          nodeBin,
			ParakeetAddon:    addonPath,
			ParakeetModelDir: modelDir,
			TempParent:       tempParent,
		})
		defer tr.Close()

		h := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: tr,
			Pair:              http.NotFoundHandler(),
		})
		_ = captureLog(t)

		w1 := postTranscribe(t, h, nil, []byte("audio-1"), "pl")
		if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), `"recovered 2"`) {
			t.Fatalf("req 1 after crash recovery = %d %s, want 200 recovered 2", w1.Code, w1.Body)
		}
		if got := countFileLines(t, startsFile); got != 2 {
			t.Errorf("starts after single crash recovery = %d, want 2", got)
		}

		// Subsequent request reuses the recovered worker without another restart.
		w2 := postTranscribe(t, h, nil, []byte("audio-2"), "pl")
		if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"recovered 3"`) {
			t.Fatalf("req 2 = %d %s, want 200 recovered 3", w2.Code, w2.Body)
		}
		if got := countFileLines(t, startsFile); got != 2 {
			t.Errorf("starts after follow-up request = %d, want 2", got)
		}
		assertEmptyDir(t, tempParent)
	})

	// Subtest 2: worker always crashes -> restarts at most once (2 starts total), then returns 500.
	t.Run("stops after one restart", func(t *testing.T) {
		startsFile := filepath.Join(binDir, "crash-always-starts.log")
		nodeBin := writeFakeScript(t, binDir, "node-crash-always", `
echo "$$" >> "`+startsFile+`"
IFS= read -r _ || true
exit 2
`)
		tr := NewTranscriber(TranscribeConfig{
			Engine:           EngineParakeet,
			FFmpegBin:        ffBin,
			NodeBin:          nodeBin,
			ParakeetAddon:    addonPath,
			ParakeetModelDir: modelDir,
			TempParent:       tempParent,
		})
		defer tr.Close()

		h := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: tr,
			Pair:              http.NotFoundHandler(),
		})
		_ = captureLog(t)

		w := postTranscribe(t, h, nil, []byte("audio-1"), "pl")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("always-crashing worker = %d %s, want 500", w.Code, w.Body)
		}
		if got := countFileLines(t, startsFile); got != 2 {
			t.Errorf("starts on persistent crash = %d, want 2 (1 initial + 1 restart)", got)
		}
		assertEmptyDir(t, tempParent)
	})
}

func TestManagerTranscribeParakeetIdleShutdown(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	addonPath, modelDir := makeFakeParakeetFixtures(t, binDir)
	startsFile := filepath.Join(binDir, "idle-starts.log")
	exitsFile := filepath.Join(binDir, "idle-exits.log")

	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFFfakewav' > "$out"`)
	nodeBin := writeFakeScript(t, binDir, "node-idle", `
echo "$$" >> "`+startsFile+`"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '{"id":%s,"text":"idle ok %s"}\n' "$id" "$id"
done
echo "$$" >> "`+exitsFile+`"
`)

	tr := NewTranscriber(TranscribeConfig{
		Engine:              EngineParakeet,
		FFmpegBin:           ffBin,
		NodeBin:             nodeBin,
		ParakeetAddon:       addonPath,
		ParakeetModelDir:    modelDir,
		ParakeetIdleTimeout: 120 * time.Millisecond,
		TempParent:          tempParent,
	})
	defer tr.Close()

	h := Handler(Config{
		Version:           "v1",
		Now:               time.Now,
		Guard:             noGuard,
		ManagerSendGuard:  noGuard,
		ManagerTranscribe: tr,
		Pair:              http.NotFoundHandler(),
	})

	if w := postTranscribe(t, h, nil, []byte("audio-1"), "pl"); w.Code != http.StatusOK {
		t.Fatalf("req 1 = %d %s, want 200", w.Code, w.Body)
	}
	if got := countFileLines(t, startsFile); got != 1 {
		t.Fatalf("starts after req 1 = %d, want 1", got)
	}

	// Wait for idle shutdown to gracefully exit the worker.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if countFileLines(t, exitsFile) >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := countFileLines(t, exitsFile); got != 1 {
		t.Fatalf("exits after idle timeout = %d, want 1", got)
	}

	// Next request after idle shutdown must lazy-start a fresh worker.
	if w := postTranscribe(t, h, nil, []byte("audio-2"), "pl"); w.Code != http.StatusOK {
		t.Fatalf("req 2 after idle shutdown = %d %s, want 200", w.Code, w.Body)
	}
	if got := countFileLines(t, startsFile); got != 2 {
		t.Errorf("starts after post-idle request = %d, want 2", got)
	}
	assertEmptyDir(t, tempParent)
}

func TestManagerTranscribeParakeetTimeoutAndCancel(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	addonPath, modelDir := makeFakeParakeetFixtures(t, binDir)
	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFFfakewav' > "$out"`)

	t.Run("timeout kills hung worker and next request succeeds", func(t *testing.T) {
		hangMarker := filepath.Join(binDir, "hang-once")
		startsFile := filepath.Join(binDir, "timeout-starts.log")
		nodeBin := writeFakeScript(t, binDir, "node-timeout", `
echo "$$" >> "`+startsFile+`"
while IFS= read -r line; do
  if [ ! -f "`+hangMarker+`" ]; then
    touch "`+hangMarker+`"
    sleep 30
  fi
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '{"id":%s,"text":"after timeout %s"}\n' "$id" "$id"
done
`)
		tr := NewTranscriber(TranscribeConfig{
			Engine:           EngineParakeet,
			FFmpegBin:        ffBin,
			NodeBin:          nodeBin,
			ParakeetAddon:    addonPath,
			ParakeetModelDir: modelDir,
			Timeout:          600 * time.Millisecond,
			TempParent:       tempParent,
		})
		defer tr.Close()

		h := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: tr,
			Pair:              http.NotFoundHandler(),
		})
		_ = captureLog(t)

		start := time.Now()
		w1 := postTranscribe(t, h, nil, []byte("audio-1"), "pl")
		if w1.Code != http.StatusGatewayTimeout {
			t.Fatalf("hung request = %d %s, want 504", w1.Code, w1.Body)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("timeout took %v, expected prompt cancellation", elapsed)
		}
		assertEmptyDir(t, tempParent)

		// Subsequent request spawns a clean worker and succeeds.
		w2 := postTranscribe(t, h, nil, []byte("audio-2"), "pl")
		if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"after timeout`) {
			t.Fatalf("follow-up request = %d %s, want 200", w2.Code, w2.Body)
		}
		if got := countFileLines(t, startsFile); got != 2 {
			t.Errorf("starts = %d, want 2", got)
		}
		assertEmptyDir(t, tempParent)
	})

	t.Run("client context cancel aborts worker and cleans up", func(t *testing.T) {
		startedFile := filepath.Join(binDir, "cancel-started")
		nodeBin := writeFakeScript(t, binDir, "node-cancel", `
while IFS= read -r _line; do
  touch "`+startedFile+`"
  sleep 30
done
`)
		tr := NewTranscriber(TranscribeConfig{
			Engine:           EngineParakeet,
			FFmpegBin:        ffBin,
			NodeBin:          nodeBin,
			ParakeetAddon:    addonPath,
			ParakeetModelDir: modelDir,
			Timeout:          10 * time.Second,
			TempParent:       tempParent,
		})
		defer tr.Close()

		h := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: tr,
			Pair:              http.NotFoundHandler(),
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = postTranscribe(t, h, ctx, []byte("audio-cancel"), "pl")
		}()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(startedFile); err == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if _, err := os.Stat(startedFile); err != nil {
			cancel()
			t.Fatal("worker never received cancel request")
		}
		cancel()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("handler did not return promptly after context cancel")
		}
		assertEmptyDir(t, tempParent)
	})
}

func TestManagerTranscribeEngineSelectionAndFallback(t *testing.T) {
	binDir := t.TempDir()
	tempParent := t.TempDir()
	addonPath, modelDir := makeFakeParakeetFixtures(t, binDir)
	whisperModel := filepath.Join(binDir, "whisper.bin")
	if err := os.WriteFile(whisperModel, []byte("fake-whisper"), 0o600); err != nil {
		t.Fatal(err)
	}
	parakeetStarts := filepath.Join(binDir, "sel-parakeet.log")
	ffBin := writeFakeScript(t, binDir, "ffmpeg", `out=""; for a in "$@"; do out="$a"; done; printf 'RIFFfakewav' > "$out"`)
	wBin := writeFakeScript(t, binDir, "whisper-cli", `printf 'from-whisper\n'`)
	nodeBin := writeFakeScript(t, binDir, "node", `
echo "$$" >> "`+parakeetStarts+`"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  printf '{"id":%s,"text":"from-parakeet"}\n' "$id"
done
`)

	run := func(cfg TranscribeConfig) *httptest.ResponseRecorder {
		tr := NewTranscriber(cfg)
		defer tr.Close()
		h := Handler(Config{
			Version:           "v1",
			Now:               time.Now,
			Guard:             noGuard,
			ManagerSendGuard:  noGuard,
			ManagerTranscribe: tr,
			Pair:              http.NotFoundHandler(),
		})
		return postTranscribe(t, h, nil, []byte("audio-bytes"), "pl")
	}

	// 1. Auto fallback to whisper-cli when Parakeet addon is missing.
	w := run(TranscribeConfig{
		FFmpegBin:        ffBin,
		WhisperBin:       wBin,
		ModelPath:        whisperModel,
		NodeBin:          nodeBin,
		ParakeetAddon:    filepath.Join(binDir, "missing.node"),
		ParakeetModelDir: modelDir,
		TempParent:       tempParent,
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"from-whisper"`) {
		t.Errorf("auto fallback missing addon = %d %s, want 200 from-whisper", w.Code, w.Body)
	}

	// 2. Auto fallback to whisper-cli when one of the 4 Parakeet model files is missing.
	incompleteDir := filepath.Join(binDir, "incomplete-model")
	if err := os.MkdirAll(incompleteDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"encoder.int8.onnx", "decoder.int8.onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(incompleteDir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w = run(TranscribeConfig{
		FFmpegBin:        ffBin,
		WhisperBin:       wBin,
		ModelPath:        whisperModel,
		NodeBin:          nodeBin,
		ParakeetAddon:    addonPath,
		ParakeetModelDir: incompleteDir,
		TempParent:       tempParent,
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"from-whisper"`) {
		t.Errorf("auto fallback incomplete model dir = %d %s, want 200 from-whisper", w.Code, w.Body)
	}

	// 3. Explicit DEV_TRANSCRIBE_ENGINE=whisper ignores present Parakeet.
	t.Setenv(EnvTranscribeEngine, "whisper")
	w = run(TranscribeConfig{
		FFmpegBin:        ffBin,
		WhisperBin:       wBin,
		ModelPath:        whisperModel,
		NodeBin:          nodeBin,
		ParakeetAddon:    addonPath,
		ParakeetModelDir: modelDir,
		TempParent:       tempParent,
	})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"from-whisper"`) {
		t.Errorf("DEV_TRANSCRIBE_ENGINE=whisper = %d %s, want 200 from-whisper", w.Code, w.Body)
	}
	if got := countFileLines(t, parakeetStarts); got != 0 {
		t.Errorf("parakeet started under DEV_TRANSCRIBE_ENGINE=whisper: %d", got)
	}

	// 4. Explicit DEV_TRANSCRIBE_ENGINE=parakeet returns 503 when addon/model/node is missing (no whisper fallback).
	t.Setenv(EnvTranscribeEngine, "parakeet")
	for _, tc := range []struct {
		name string
		cfg  TranscribeConfig
		want string
	}{
		{
			"missing addon",
			TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: whisperModel, NodeBin: nodeBin, ParakeetAddon: filepath.Join(binDir, "missing.node"), ParakeetModelDir: modelDir, TempParent: tempParent},
			"Parakeet addon not found",
		},
		{
			"missing model file",
			TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: whisperModel, NodeBin: nodeBin, ParakeetAddon: addonPath, ParakeetModelDir: incompleteDir, TempParent: tempParent},
			"joiner.int8.onnx",
		},
		{
			"missing node",
			TranscribeConfig{FFmpegBin: ffBin, WhisperBin: wBin, ModelPath: whisperModel, NodeBin: filepath.Join(binDir, "no-node"), ParakeetAddon: addonPath, ParakeetModelDir: modelDir, TempParent: tempParent},
			"node not found",
		},
	} {
		resp := run(tc.cfg)
		if resp.Code != http.StatusServiceUnavailable || !strings.Contains(resp.Body.String(), tc.want) {
			t.Errorf("explicit parakeet %s = %d %s, want 503 containing %q", tc.name, resp.Code, resp.Body, tc.want)
		}
	}

	// 5. Explicit DEV_TRANSCRIBE_ENGINE=parakeet succeeds when present (via env overrides too).
	t.Setenv(EnvNodeBin, nodeBin)
	t.Setenv(EnvParakeetAddon, addonPath)
	t.Setenv(EnvParakeetModelDir, modelDir)
	w = run(TranscribeConfig{FFmpegBin: ffBin, TempParent: tempParent})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"from-parakeet"`) {
		t.Errorf("DEV_TRANSCRIBE_ENGINE=parakeet env = %d %s, want 200 from-parakeet", w.Code, w.Body)
	}

	// 6. Invalid DEV_TRANSCRIBE_ENGINE returns 503.
	t.Setenv(EnvTranscribeEngine, "bogus")
	w = run(TranscribeConfig{FFmpegBin: ffBin, TempParent: tempParent})
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "DEV_TRANSCRIBE_ENGINE") {
		t.Errorf("invalid engine = %d %s, want 503", w.Code, w.Body)
	}

	assertEmptyDir(t, tempParent)
}
