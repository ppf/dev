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

	defaultWhisperBin   = "whisper-cli"
	defaultFFmpegBin    = "ffmpeg"
	defaultWhisperLang  = "pl"
	defaultWhisperModel = "ggml-large-v3-turbo.bin"

	// EnvWhisperBin overrides the whisper-cli executable path.
	EnvWhisperBin = "DEV_WHISPER_BIN"
	// EnvFFmpegBin overrides the ffmpeg executable path.
	EnvFFmpegBin = "DEV_FFMPEG_BIN"
	// EnvWhisperModel overrides the GGML Whisper model file path.
	EnvWhisperModel = "DEV_WHISPER_MODEL"
)

var validTranscribeLang = regexp.MustCompile(`^(auto|[a-z]{2,3}(-[a-z]{2,4})?)$`)

// TranscribeConfig configures local ffmpeg + whisper-cli voice transcription.
// Empty fields fall back to DEV_WHISPER_BIN / DEV_FFMPEG_BIN / DEV_WHISPER_MODEL and defaults.
type TranscribeConfig struct {
	WhisperBin string
	FFmpegBin  string
	ModelPath  string
	TempParent string
	MaxBytes   int64
	Timeout    time.Duration
}

// Transcriber runs local audio-to-text transcription with a 1-slot non-blocking concurrency cap.
type Transcriber struct {
	cfg TranscribeConfig
	sem chan struct{}
}

// NewTranscriber constructs a Transcriber with a 1-slot concurrency semaphore.
func NewTranscriber(cfg TranscribeConfig) *Transcriber {
	return &Transcriber{
		cfg: cfg,
		sem: make(chan struct{}, 1),
	}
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

func (tr *Transcriber) resolvePaths() (ffmpegPath, whisperPath, modelPath string, errMsg string) {
	ffmpegBin := strings.TrimSpace(tr.cfg.FFmpegBin)
	if ffmpegBin == "" {
		ffmpegBin = strings.TrimSpace(os.Getenv(EnvFFmpegBin))
	}
	if ffmpegBin == "" {
		ffmpegBin = defaultFFmpegBin
	}
	ffmpegPath, err := exec.LookPath(ffmpegBin)
	if err != nil {
		return "", "", "", "ffmpeg not found on this Mac: install with `brew install ffmpeg` or set DEV_FFMPEG_BIN"
	}

	whisperBin := strings.TrimSpace(tr.cfg.WhisperBin)
	if whisperBin == "" {
		whisperBin = strings.TrimSpace(os.Getenv(EnvWhisperBin))
	}
	if whisperBin == "" {
		whisperBin = defaultWhisperBin
	}
	whisperPath, err = exec.LookPath(whisperBin)
	if err != nil {
		return "", "", "", "whisper-cli not found on this Mac: install with `brew install whisper-cpp` or set DEV_WHISPER_BIN"
	}

	modelPath = strings.TrimSpace(tr.cfg.ModelPath)
	if modelPath == "" {
		modelPath = strings.TrimSpace(os.Getenv(EnvWhisperModel))
	}
	home, _ := os.UserHomeDir()
	if modelPath == "" {
		if home == "" {
			return "", "", "", "Whisper model path could not be resolved: set DEV_WHISPER_MODEL"
		}
		modelPath = filepath.Join(home, ".local", "share", "whisper", defaultWhisperModel)
	} else if strings.HasPrefix(modelPath, "~/") && home != "" {
		modelPath = filepath.Join(home, modelPath[2:])
	}
	fi, err := os.Stat(modelPath)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		display := modelPath
		if home != "" {
			cleanHome := filepath.Clean(home)
			if strings.HasPrefix(display, cleanHome+string(filepath.Separator)) {
				display = "~" + display[len(cleanHome):]
			}
		}
		return "", "", "", fmt.Sprintf("Whisper model not found at %s — download %s into ~/.local/share/whisper/ or set DEV_WHISPER_MODEL (see README)", display, defaultWhisperModel)
	}
	return ffmpegPath, whisperPath, modelPath, ""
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

	ffmpegPath, whisperPath, modelPath, missingMsg := tr.resolvePaths()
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

	ffCmd := exec.CommandContext(ctx, ffmpegPath,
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

	wCmd := exec.CommandContext(ctx, whisperPath,
		"-m", modelPath,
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

	text := cleanTranscript(outBuf.String())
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
