package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxTranscribeAudioBytes caps uploaded audio at 25 MB.
	MaxTranscribeAudioBytes = 25 << 20
	// transcribeMultipartOverhead allows multipart framing + small form fields alongside a 25 MB audio file.
	transcribeMultipartOverhead = 64 << 10
	// maxTranscribeOutputBytes caps whisper-cli stdout captured in memory.
	maxTranscribeOutputBytes = 1 << 20

	transcribeReadTimeout  = 90 * time.Second
	transcribeWriteTimeout = 180 * time.Second
	transcribeCmdTimeout   = 150 * time.Second

	defaultWhisperBin          = "whisper-cli"
	defaultFFmpegBin           = "ffmpeg"
	defaultWhisperLang         = "pl"
	defaultWhisperModel        = "ggml-large-v3-turbo.bin"
	defaultNodeBin             = "node"
	defaultParakeetAddon       = "/Applications/OpenBot.app/Contents/Resources/voice/runtime/sherpa-onnx.node"
	defaultParakeetModelSubdir = "parakeet-ultra-int8"

	// EngineAuto prefers Parakeet Ultra when present and falls back to whisper-cli.
	EngineAuto = "auto"
	// EngineParakeet forces the persistent Node/sherpa-onnx Parakeet Ultra worker.
	EngineParakeet = "parakeet"
	// EngineWhisper forces whisper-cli.
	EngineWhisper = "whisper"

	// EnvTranscribeEngine selects the transcription backend: auto (default), parakeet, or whisper.
	EnvTranscribeEngine = "DEV_TRANSCRIBE_ENGINE"
	// EnvWhisperBin overrides the whisper-cli executable path.
	EnvWhisperBin = "DEV_WHISPER_BIN"
	// EnvFFmpegBin overrides the ffmpeg executable path.
	EnvFFmpegBin = "DEV_FFMPEG_BIN"
	// EnvWhisperModel overrides the GGML Whisper model file path.
	EnvWhisperModel = "DEV_WHISPER_MODEL"
	// EnvNodeBin overrides the node executable path for the Parakeet worker.
	EnvNodeBin = "DEV_NODE_BIN"
	// EnvParakeetAddon overrides the sherpa-onnx.node native addon path.
	EnvParakeetAddon = "DEV_PARAKEET_ADDON"
	// EnvParakeetModelDir overrides the Parakeet Ultra model directory.
	EnvParakeetModelDir = "DEV_PARAKEET_MODEL_DIR"
)

var (
	validTranscribeLang = regexp.MustCompile(`^(auto|[a-z]{2,3}(-[a-z]{2,4})?)$`)
	parakeetModelFiles  = []string{"encoder.int8.onnx", "decoder.int8.onnx", "joiner.int8.onnx", "tokens.txt"}
)

// TranscribeConfig configures local ffmpeg + Parakeet Ultra / whisper-cli voice transcription.
// Empty fields fall back to DEV_TRANSCRIBE_ENGINE / DEV_WHISPER_* / DEV_PARAKEET_* / DEV_NODE_BIN / DEV_FFMPEG_BIN and defaults.
type TranscribeConfig struct {
	Engine              string
	WhisperBin          string
	FFmpegBin           string
	ModelPath           string
	NodeBin             string
	ParakeetAddon       string
	ParakeetModelDir    string
	ParakeetIdleTimeout time.Duration
	TempParent          string
	MaxBytes            int64
	Timeout             time.Duration
}

// Transcriber runs local audio-to-text transcription with a 1-slot non-blocking concurrency cap.
type Transcriber struct {
	cfg      TranscribeConfig
	sem      chan struct{}
	parakeet *parakeetWorker
}

// NewTranscriber constructs a Transcriber with a 1-slot concurrency semaphore and a lazy-started Parakeet worker.
func NewTranscriber(cfg TranscribeConfig) *Transcriber {
	return &Transcriber{
		cfg:      cfg,
		sem:      make(chan struct{}, 1),
		parakeet: newParakeetWorker(cfg.ParakeetIdleTimeout),
	}
}

// Close gracefully stops any running persistent Parakeet worker process.
// It is safe to call multiple times and before server reload.
func (tr *Transcriber) Close() {
	if tr == nil || tr.parakeet == nil {
		return
	}
	tr.parakeet.Close()
}

func (tr *Transcriber) maxBytes() int64 {
	if tr.cfg.MaxBytes > 0 {
		return tr.cfg.MaxBytes
	}
	return MaxTranscribeAudioBytes
}

func (tr *Transcriber) timeout() time.Duration {
	if tr.cfg.Timeout > 0 {
		return tr.cfg.Timeout
	}
	return transcribeCmdTimeout
}

type resolvedBackend struct {
	engine      string
	ffmpegPath  string
	whisperPath string
	modelPath   string
	nodePath    string
	addonPath   string
	modelDir    string
}

func expandHomePath(p, home string) string {
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	return p
}

func scrubHomePath(p, home string) string {
	if home == "" {
		return p
	}
	cleanHome := filepath.Clean(home)
	if strings.HasPrefix(p, cleanHome+string(filepath.Separator)) {
		return "~" + p[len(cleanHome):]
	}
	return p
}

func (tr *Transcriber) resolveFFmpeg() (string, string) {
	ffmpegBin := strings.TrimSpace(tr.cfg.FFmpegBin)
	if ffmpegBin == "" {
		ffmpegBin = strings.TrimSpace(os.Getenv(EnvFFmpegBin))
	}
	if ffmpegBin == "" {
		ffmpegBin = defaultFFmpegBin
	}
	ffmpegPath, err := exec.LookPath(ffmpegBin)
	if err != nil {
		return "", "ffmpeg not found on this Mac: install with `brew install ffmpeg` or set DEV_FFMPEG_BIN"
	}
	return ffmpegPath, ""
}

func (tr *Transcriber) resolveParakeet() (nodePath, addonPath, modelDir, errMsg string) {
	nodeBin := strings.TrimSpace(tr.cfg.NodeBin)
	if nodeBin == "" {
		nodeBin = strings.TrimSpace(os.Getenv(EnvNodeBin))
	}
	if nodeBin == "" {
		nodeBin = defaultNodeBin
	}
	nodePath, err := exec.LookPath(nodeBin)
	if err != nil {
		return "", "", "", "node not found on this Mac: install Node.js or set DEV_NODE_BIN"
	}

	home, _ := os.UserHomeDir()
	addonPath = strings.TrimSpace(tr.cfg.ParakeetAddon)
	if addonPath == "" {
		addonPath = strings.TrimSpace(os.Getenv(EnvParakeetAddon))
	}
	if addonPath == "" {
		addonPath = defaultParakeetAddon
	}
	addonPath = expandHomePath(addonPath, home)
	fi, err := os.Stat(addonPath)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return "", "", "", fmt.Sprintf("Parakeet addon not found at %s — install OpenBot or set %s", scrubHomePath(addonPath, home), EnvParakeetAddon)
	}

	modelDir = strings.TrimSpace(tr.cfg.ParakeetModelDir)
	if modelDir == "" {
		modelDir = strings.TrimSpace(os.Getenv(EnvParakeetModelDir))
	}
	if modelDir == "" {
		if home == "" {
			return "", "", "", fmt.Sprintf("Parakeet model directory could not be resolved: set %s", EnvParakeetModelDir)
		}
		modelDir = filepath.Join(home, "Library", "Application Support", "OpenBot", "runtimes", defaultParakeetModelSubdir)
	} else {
		modelDir = expandHomePath(modelDir, home)
	}
	dirInfo, err := os.Stat(modelDir)
	if err != nil || !dirInfo.IsDir() {
		return "", "", "", fmt.Sprintf("Parakeet model directory not found at %s — download Parakeet Ultra in OpenBot or set %s", scrubHomePath(modelDir, home), EnvParakeetModelDir)
	}
	for _, name := range parakeetModelFiles {
		fp := filepath.Join(modelDir, name)
		mf, merr := os.Stat(fp)
		if merr != nil || mf.IsDir() || mf.Size() == 0 {
			return "", "", "", fmt.Sprintf("Parakeet model file %s not found in %s — download Parakeet Ultra in OpenBot or set %s", name, scrubHomePath(modelDir, home), EnvParakeetModelDir)
		}
	}
	return nodePath, addonPath, modelDir, ""
}

func (tr *Transcriber) resolveWhisper() (whisperPath, modelPath, errMsg string) {
	whisperBin := strings.TrimSpace(tr.cfg.WhisperBin)
	if whisperBin == "" {
		whisperBin = strings.TrimSpace(os.Getenv(EnvWhisperBin))
	}
	if whisperBin == "" {
		whisperBin = defaultWhisperBin
	}
	whisperPath, err := exec.LookPath(whisperBin)
	if err != nil {
		return "", "", "whisper-cli not found on this Mac: install with `brew install whisper-cpp` or set DEV_WHISPER_BIN"
	}

	modelPath = strings.TrimSpace(tr.cfg.ModelPath)
	if modelPath == "" {
		modelPath = strings.TrimSpace(os.Getenv(EnvWhisperModel))
	}
	home, _ := os.UserHomeDir()
	if modelPath == "" {
		if home == "" {
			return "", "", "Whisper model path could not be resolved: set DEV_WHISPER_MODEL"
		}
		modelPath = filepath.Join(home, ".local", "share", "whisper", defaultWhisperModel)
	} else {
		modelPath = expandHomePath(modelPath, home)
	}
	fi, err := os.Stat(modelPath)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return "", "", fmt.Sprintf("Whisper model not found at %s — download %s into ~/.local/share/whisper/ or set DEV_WHISPER_MODEL (see README)", scrubHomePath(modelPath, home), defaultWhisperModel)
	}
	return whisperPath, modelPath, ""
}

func (tr *Transcriber) resolveBackend() (resolvedBackend, string) {
	ffmpegPath, errMsg := tr.resolveFFmpeg()
	if errMsg != "" {
		return resolvedBackend{}, errMsg
	}

	mode := strings.ToLower(strings.TrimSpace(tr.cfg.Engine))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(os.Getenv(EnvTranscribeEngine)))
	}
	if mode == "" {
		mode = EngineAuto
	}

	switch mode {
	case EngineAuto:
		if nodePath, addonPath, modelDir, pErr := tr.resolveParakeet(); pErr == "" {
			return resolvedBackend{
				engine:     EngineParakeet,
				ffmpegPath: ffmpegPath,
				nodePath:   nodePath,
				addonPath:  addonPath,
				modelDir:   modelDir,
			}, ""
		}
		whisperPath, modelPath, wErr := tr.resolveWhisper()
		if wErr != "" {
			return resolvedBackend{}, wErr
		}
		return resolvedBackend{
			engine:      EngineWhisper,
			ffmpegPath:  ffmpegPath,
			whisperPath: whisperPath,
			modelPath:   modelPath,
		}, ""
	case EngineParakeet:
		nodePath, addonPath, modelDir, pErr := tr.resolveParakeet()
		if pErr != "" {
			return resolvedBackend{}, pErr
		}
		return resolvedBackend{
			engine:     EngineParakeet,
			ffmpegPath: ffmpegPath,
			nodePath:   nodePath,
			addonPath:  addonPath,
			modelDir:   modelDir,
		}, ""
	case EngineWhisper:
		whisperPath, modelPath, wErr := tr.resolveWhisper()
		if wErr != "" {
			return resolvedBackend{}, wErr
		}
		return resolvedBackend{
			engine:      EngineWhisper,
			ffmpegPath:  ffmpegPath,
			whisperPath: whisperPath,
			modelPath:   modelPath,
		}, ""
	default:
		return resolvedBackend{}, fmt.Sprintf("invalid %s=%q: expected auto, parakeet, or whisper", EnvTranscribeEngine, mode)
	}
}

func (cfg Config) managerTranscribe(w http.ResponseWriter, r *http.Request) {
	if cfg.ManagerTranscribe == nil {
		writeError(w, http.StatusNotImplemented, "manager transcribe is not configured")
		return
	}
	cfg.ManagerTranscribe.handle(w, r)
}

func (tr *Transcriber) handle(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	now := time.Now()
	_ = rc.SetReadDeadline(now.Add(transcribeReadTimeout))
	_ = rc.SetWriteDeadline(now.Add(transcribeWriteTimeout))

	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" {
		writeError(w, http.StatusBadRequest, "send audio as multipart/form-data with field 'audio'")
		return
	}

	select {
	case tr.sem <- struct{}{}:
		defer func() { <-tr.sem }()
	default:
		writeError(w, http.StatusTooManyRequests, "another transcription is already in progress; wait a moment and try again")
		return
	}

	tmpDir, err := os.MkdirTemp(tr.cfg.TempParent, "dev-transcribe-*")
	if err != nil {
		log.Printf("dev serve: manager transcribe: create temp dir: %v", err)
		writeError(w, http.StatusInternalServerError, "could not prepare transcription workspace")
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		log.Printf("dev serve: manager transcribe: chmod temp dir: %v", err)
		writeError(w, http.StatusInternalServerError, "could not prepare transcription workspace")
		return
	}

	maxBytes := tr.maxBytes()
	inPath := filepath.Join(tmpDir, "input.audio")
	lang, statusCode, errMsg := readTranscribeMultipart(w, r, inPath, maxBytes)
	if statusCode != 0 {
		writeError(w, statusCode, errMsg)
		return
	}

	backend, missingMsg := tr.resolveBackend()
	if missingMsg != "" {
		writeError(w, http.StatusServiceUnavailable, missingMsg)
		return
	}

	wavPath := filepath.Join(tmpDir, "audio.wav")
	wavFile, err := os.OpenFile(wavPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		log.Printf("dev serve: manager transcribe: create wav file: %v", err)
		writeError(w, http.StatusInternalServerError, "could not prepare audio conversion")
		return
	}
	_ = wavFile.Close()

	ctx, cancel := context.WithTimeout(r.Context(), tr.timeout())
	defer cancel()

	ffCmd := exec.CommandContext(ctx, backend.ffmpegPath,
		"-nostdin",
		"-y",
		"-i", inPath,
		"-t", "300",
		"-ar", "16000",
		"-ac", "1",
		"-c:a", "pcm_s16le",
		wavPath,
	)
	var ffErr limitedBuffer
	ffErr.limit = 4 << 10
	ffCmd.Stderr = &ffErr
	if err := ffCmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			log.Printf("dev serve: manager transcribe: ffmpeg timed out")
			writeError(w, http.StatusGatewayTimeout, "audio conversion timed out")
			return
		}
		if r.Context().Err() != nil {
			return
		}
		log.Printf("dev serve: manager transcribe: ffmpeg failed: %v", err)
		writeError(w, http.StatusBadRequest, "could not decode audio file")
		return
	}

	var text string
	if backend.engine == EngineParakeet {
		text, err = tr.parakeet.Transcribe(ctx, backend.nodePath, backend.addonPath, backend.modelDir, wavPath)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				log.Printf("dev serve: manager transcribe: parakeet timed out")
				writeError(w, http.StatusGatewayTimeout, "transcription timed out")
				return
			}
			if r.Context().Err() != nil {
				return
			}
			log.Printf("dev serve: manager transcribe: parakeet failed: %v", err)
			writeError(w, http.StatusInternalServerError, "transcription failed")
			return
		}
	} else {
		wCmd := exec.CommandContext(ctx, backend.whisperPath,
			"-m", backend.modelPath,
			"-l", lang,
			"-nt",
			"-np",
			"-f", wavPath,
		)
		var outBuf limitedBuffer
		outBuf.limit = maxTranscribeOutputBytes
		var wErr limitedBuffer
		wErr.limit = 4 << 10
		wCmd.Stdout = &outBuf
		wCmd.Stderr = &wErr
		if err := wCmd.Run(); err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				log.Printf("dev serve: manager transcribe: whisper-cli timed out")
				writeError(w, http.StatusGatewayTimeout, "transcription timed out")
				return
			}
			if r.Context().Err() != nil {
				return
			}
			log.Printf("dev serve: manager transcribe: whisper-cli failed: %v", err)
			writeError(w, http.StatusInternalServerError, "transcription failed")
			return
		}
		text = cleanTranscript(outBuf.String())
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

func readTranscribeMultipart(w http.ResponseWriter, r *http.Request, inPath string, maxBytes int64) (lang string, statusCode int, errMsg string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+transcribeMultipartOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		return "", http.StatusBadRequest, "invalid multipart/form-data request"
	}
	isMaxBytesErr := func(err error) bool {
		var mbe *http.MaxBytesError
		return errors.As(err, &mbe)
	}
	tooLargeMsg := fmt.Sprintf("audio exceeds %d MB limit", maxBytes>>20)
	if maxBytes < (1 << 20) {
		tooLargeMsg = fmt.Sprintf("audio exceeds %d byte limit", maxBytes)
	}

	var (
		hasAudio   bool
		audioBytes int64
	)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isMaxBytesErr(err) {
				return "", http.StatusRequestEntityTooLarge, tooLargeMsg
			}
			return "", http.StatusBadRequest, "could not read multipart upload"
		}
		switch part.FormName() {
		case "lang":
			b, rerr := io.ReadAll(io.LimitReader(part, 33))
			_ = part.Close()
			if rerr != nil {
				if isMaxBytesErr(rerr) {
					return "", http.StatusRequestEntityTooLarge, tooLargeMsg
				}
				return "", http.StatusBadRequest, "could not read lang field"
			}
			if len(b) > 32 {
				return "", http.StatusBadRequest, "invalid language code"
			}
			lang = strings.ToLower(strings.TrimSpace(string(b)))
		case "audio":
			if hasAudio {
				_ = part.Close()
				return "", http.StatusBadRequest, "only one audio file may be uploaded per request"
			}
			hasAudio = true
			f, oerr := os.OpenFile(inPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
			if oerr != nil {
				_ = part.Close()
				return "", http.StatusInternalServerError, "could not buffer uploaded audio"
			}
			n, cerr := io.Copy(f, io.LimitReader(part, maxBytes+1))
			closeErr := f.Close()
			_ = part.Close()
			if cerr != nil {
				if isMaxBytesErr(cerr) {
					return "", http.StatusRequestEntityTooLarge, tooLargeMsg
				}
				return "", http.StatusBadRequest, "could not read uploaded audio"
			}
			if closeErr != nil {
				return "", http.StatusInternalServerError, "could not save uploaded audio"
			}
			if n > maxBytes {
				return "", http.StatusRequestEntityTooLarge, tooLargeMsg
			}
			audioBytes = n
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64<<10))
			_ = part.Close()
		}
	}
	if !hasAudio || audioBytes == 0 {
		return "", http.StatusBadRequest, "audio file is required and cannot be empty"
	}
	if lang == "" {
		lang = defaultWhisperLang
	}
	if !validTranscribeLang.MatchString(lang) {
		return "", http.StatusBadRequest, "invalid language code"
	}
	return lang, 0, ""
}

// cleanTranscript trims whisper-cli output lines and joins multi-segment text cleanly.
func cleanTranscript(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	var parts []string
	for _, line := range strings.Split(raw, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, " ")
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		return len(p), nil
	}
	rem := l.limit - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}
