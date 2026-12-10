package serve

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed parakeet_worker.js
var parakeetWorkerScript string

const (
	defaultParakeetIdleTimeout = 12 * time.Minute
	parakeetGracefulStopWait   = 2 * time.Second
	parakeetTermStopWait       = 1 * time.Second
)

type parakeetRequest struct {
	ID  int64  `json:"id"`
	WAV string `json:"wav"`
}

type parakeetResponse struct {
	ID    int64  `json:"id"`
	Text  string `json:"text"`
	Error string `json:"error"`
}

type workerLine struct {
	data []byte
	err  error
}

type parakeetWorkerError struct {
	msg string
}

func (e *parakeetWorkerError) Error() string {
	return "parakeet worker error: " + e.msg
}

type parakeetProc struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	lines     chan workerLine
	abort     chan struct{}
	exited    chan struct{}
	exitErr   error
	stderr    limitedBuffer
	nodePath  string
	addonPath string
	modelDir  string

	abortOnce sync.Once
	stdinOnce sync.Once
}

func startParakeetProc(nodePath, addonPath, modelDir string) (*parakeetProc, error) {
	cmd := exec.Command(nodePath, "-e", parakeetWorkerScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = replaceEnv(os.Environ(), map[string]string{
		EnvParakeetAddon:    addonPath,
		EnvParakeetModelDir: modelDir,
	})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("parakeet stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("parakeet stdout pipe: %w", err)
	}
	p := &parakeetProc{
		cmd:       cmd,
		stdin:     stdin,
		lines:     make(chan workerLine),
		abort:     make(chan struct{}),
		exited:    make(chan struct{}),
		stderr:    limitedBuffer{limit: 4 << 10},
		nodePath:  nodePath,
		addonPath: addonPath,
		modelDir:  modelDir,
	}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start parakeet worker: %w", err)
	}

	go func() {
		defer close(p.exited)
		defer close(p.lines)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64<<10), maxTranscribeOutputBytes)
		for sc.Scan() {
			line := append([]byte(nil), sc.Bytes()...)
			select {
			case p.lines <- workerLine{data: line}:
			case <-p.abort:
				_, _ = io.Copy(io.Discard, stdout)
				p.exitErr = cmd.Wait()
				return
			}
		}
		if err := sc.Err(); err != nil {
			select {
			case p.lines <- workerLine{err: err}:
			case <-p.abort:
			}
		}
		p.exitErr = cmd.Wait()
	}()

	return p, nil
}

func (p *parakeetProc) isAlive() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *parakeetProc) matches(nodePath, addonPath, modelDir string) bool {
	return p != nil && p.nodePath == nodePath && p.addonPath == addonPath && p.modelDir == modelDir
}

func (p *parakeetProc) closeStdin() {
	p.stdinOnce.Do(func() {
		_ = p.stdin.Close()
	})
}

func (p *parakeetProc) signalAbort() {
	p.abortOnce.Do(func() {
		close(p.abort)
	})
}

func (p *parakeetProc) stop(graceful bool) {
	if p == nil {
		return
	}
	p.signalAbort()
	p.closeStdin()
	if !p.isAlive() {
		return
	}
	if graceful {
		timer := time.NewTimer(parakeetGracefulStopWait)
		select {
		case <-p.exited:
			timer.Stop()
			return
		case <-timer.C:
		}
		if p.cmd.Process != nil {
			_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM)
		}
		termTimer := time.NewTimer(parakeetTermStopWait)
		select {
		case <-p.exited:
			termTimer.Stop()
			return
		case <-termTimer.C:
		}
	}
	if p.cmd.Process != nil {
		if err := syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL); err != nil {
			_ = p.cmd.Process.Kill()
		}
	}
	<-p.exited
}

// parakeetWorker manages a single lazy-started persistent Node worker process.
type parakeetWorker struct {
	reqMu       sync.Mutex
	mu          sync.Mutex
	proc        *parakeetProc
	idleTimer   *time.Timer
	inFlight    bool
	nextID      int64
	idleTimeout time.Duration
}

func newParakeetWorker(idleTimeout time.Duration) *parakeetWorker {
	if idleTimeout <= 0 {
		idleTimeout = defaultParakeetIdleTimeout
	}
	return &parakeetWorker{
		idleTimeout: idleTimeout,
	}
}

func (w *parakeetWorker) Close() {
	w.mu.Lock()
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	proc := w.proc
	w.proc = nil
	w.mu.Unlock()
	if proc != nil {
		proc.stop(true)
	}
}

func (w *parakeetWorker) stopIfSame(target *parakeetProc) {
	w.mu.Lock()
	if w.inFlight || w.proc != target {
		w.mu.Unlock()
		return
	}
	w.proc = nil
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	w.mu.Unlock()
	target.stop(true)
}

func (w *parakeetWorker) detachProc(target *parakeetProc) {
	w.mu.Lock()
	if w.proc == target {
		w.proc = nil
	}
	w.mu.Unlock()
}

func (w *parakeetWorker) ensureProc(nodePath, addonPath, modelDir string) (*parakeetProc, error) {
	w.mu.Lock()
	cur := w.proc
	if cur != nil && cur.isAlive() && cur.matches(nodePath, addonPath, modelDir) {
		w.mu.Unlock()
		return cur, nil
	}
	w.proc = nil
	w.mu.Unlock()
	if cur != nil {
		cur.stop(true)
	}

	proc, err := startParakeetProc(nodePath, addonPath, modelDir)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.proc = proc
	w.mu.Unlock()
	return proc, nil
}

func (w *parakeetWorker) Transcribe(ctx context.Context, nodePath, addonPath, modelDir, wavPath string) (string, error) {
	w.reqMu.Lock()
	defer w.reqMu.Unlock()

	w.mu.Lock()
	w.inFlight = true
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	w.mu.Unlock()

	defer func() {
		w.mu.Lock()
		w.inFlight = false
		if w.proc != nil && w.proc.isAlive() && w.idleTimeout > 0 {
			target := w.proc
			w.idleTimer = time.AfterFunc(w.idleTimeout, func() {
				w.stopIfSame(target)
			})
		}
		w.mu.Unlock()
	}()

	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		proc, err := w.ensureProc(nodePath, addonPath, modelDir)
		if err != nil {
			return "", err
		}

		w.mu.Lock()
		w.nextID++
		id := w.nextID
		w.mu.Unlock()

		payload, err := json.Marshal(parakeetRequest{ID: id, WAV: wavPath})
		if err != nil {
			return "", err
		}
		payload = append(payload, '\n')

		if _, err := proc.stdin.Write(payload); err != nil {
			w.detachProc(proc)
			proc.stop(false)
			if attempt == 0 && ctx.Err() == nil {
				log.Printf("dev serve: manager transcribe: parakeet worker exited unexpectedly; restarting once")
				continue
			}
			return "", fmt.Errorf("write to parakeet worker: %w", err)
		}

		text, retry, err := w.readResponse(ctx, proc, id, attempt)
		if retry {
			continue
		}
		return text, err
	}

	return "", errors.New("parakeet worker exited unexpectedly")
}

func (w *parakeetWorker) readResponse(ctx context.Context, proc *parakeetProc, id int64, attempt int) (text string, retry bool, err error) {
	for {
		select {
		case <-ctx.Done():
			w.detachProc(proc)
			proc.stop(false)
			return "", false, ctx.Err()
		case line, ok := <-proc.lines:
			if !ok {
				w.detachProc(proc)
				proc.stop(false)
				if attempt == 0 && ctx.Err() == nil {
					log.Printf("dev serve: manager transcribe: parakeet worker exited unexpectedly; restarting once")
					return "", true, nil
				}
				return "", false, errors.New("parakeet worker exited unexpectedly")
			}
			if line.err != nil {
				w.detachProc(proc)
				proc.stop(false)
				return "", false, fmt.Errorf("read from parakeet worker: %w", line.err)
			}
			if len(bytes.TrimSpace(line.data)) == 0 {
				continue
			}
			var resp parakeetResponse
			if err := json.Unmarshal(line.data, &resp); err != nil {
				w.detachProc(proc)
				proc.stop(false)
				return "", false, errors.New("parakeet worker protocol error")
			}
			if resp.ID != id {
				continue
			}
			if resp.Error != "" {
				return "", false, &parakeetWorkerError{msg: resp.Error}
			}
			return cleanTranscript(resp.Text), false, nil
		}
	}
}

func replaceEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, replaced := overrides[k]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
