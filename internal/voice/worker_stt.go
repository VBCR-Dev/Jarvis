package voice

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	maxWorkerFrameBytes = 32 << 20 // 32 MiB
	workerKillDeadline  = 2 * time.Second
)

// extraStrippedWorkerEnv lists additional provider/workspace secret names
// stripped as defense-in-depth on top of childenv.Inherit().
var extraStrippedWorkerEnv = []string{
	"GEMINI_API_KEY",
	"GOOGLE_API_KEY",
	"OPENAI_API_KEY",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"XAI_API_KEY",
	"DEEPGRAM_API_KEY",
	"ELEVENLABS_API_KEY",
}

// WorkerRequest is one length-prefixed JSON frame sent to the speech worker.
type WorkerRequest struct {
	Op         string `json:"op"`
	SampleRate int    `json:"sample_rate,omitempty"`
	PCMBase64  string `json:"pcm_base64,omitempty"`
}

// WorkerResponse is one length-prefixed JSON frame returned by the speech worker.
type WorkerResponse struct {
	OK    bool   `json:"ok"`
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

// SubprocessSTTConfig configures an isolated local STT helper subprocess.
type SubprocessSTTConfig struct {
	Command      string
	Args         []string
	ExtraEnv     []string
	KillDeadline time.Duration
}

// SubprocessTranscriber implements Transcriber by communicating with an
// isolated external speech helper subprocess over 4-byte big-endian
// length-prefixed JSON framing with a credential-stripped environment.
//
// Model loading and inference happen in the worker process, and context
// cancellation immediately interrupts and terminates the worker so host-plane
// stop controls remain responsive.
type SubprocessTranscriber struct {
	cfg SubprocessSTTConfig

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	pipe   *os.File
	stdout *bufio.Reader
	done   chan struct{}
}

// NewSubprocessTranscriber constructs an isolated subprocess STT bridge.
func NewSubprocessTranscriber(cfg SubprocessSTTConfig) (*SubprocessTranscriber, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, errors.New("speech worker command is required")
	}
	if cfg.KillDeadline <= 0 {
		cfg.KillDeadline = workerKillDeadline
	}
	return &SubprocessTranscriber{cfg: cfg}, nil
}

// SanitizedWorkerEnv builds the credential-stripped environment for a speech
// worker subprocess using childenv.Inherit() plus defense-in-depth stripping
// of cloud API keys.
func SanitizedWorkerEnv(extra ...string) []string {
	base := childenv.Inherit()
	blocked := make(map[string]struct{}, len(extraStrippedWorkerEnv))
	for _, k := range extraStrippedWorkerEnv {
		blocked[strings.ToUpper(k)] = struct{}{}
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, deny := blocked[strings.ToUpper(name)]; deny {
			continue
		}
		out = append(out, entry)
	}
	for _, entry := range extra {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, deny := blocked[strings.ToUpper(name)]; deny {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func (w *SubprocessTranscriber) ensureStarted(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.cmd != nil {
		select {
		case <-w.done:
			_ = w.killLocked()
		default:
			return nil
		}
	}
	cmd := exec.Command(w.cfg.Command, w.cfg.Args...)
	ownWorkerGroup(cmd)
	cmd.Env = SanitizedWorkerEnv(w.cfg.ExtraEnv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	// Our own pipe, not StdoutPipe: Wait closes that one as soon as the worker
	// exits, which can drop a response that is still being read.
	pr, pw, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	cmd.Stdout = pw
	err = cmd.Start()
	_ = pw.Close()
	if err != nil {
		_ = stdin.Close()
		_ = pr.Close()
		return fmt.Errorf("start speech worker: %w", err)
	}
	done := make(chan struct{})
	w.cmd = cmd
	w.stdin = stdin
	w.stdout = bufio.NewReader(pr)
	w.pipe = pr
	w.done = done
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return nil
}

// Transcribe sends a length-prefixed transcribe request to the isolated worker
// subprocess and waits for a length-prefixed JSON response. If ctx is cancelled
// while the worker is loading or transcribing, the worker is terminated
// immediately so host stop controls never stall.
func (w *SubprocessTranscriber) Transcribe(ctx context.Context, pcm []byte, sampleRate int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(pcm) == 0 {
		return "", nil
	}
	if sampleRate <= 0 {
		sampleRate = TargetSampleRate
	}

	if err := ValidatePCM16LE(pcm, sampleRate); err != nil {
		return "", err
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureStarted(ctx); err != nil {
		return "", err
	}

	req := WorkerRequest{
		Op:         "transcribe",
		SampleRate: sampleRate,
		PCMBase64:  base64.StdEncoding.EncodeToString(pcm),
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return "", err
	}

	type result struct {
		text string
		err  error
	}
	resCh := make(chan result, 1)
	stdin := w.stdin
	stdout := w.stdout

	go func() {
		if err := WriteLengthPrefixedFrame(stdin, payload); err != nil {
			resCh <- result{err: err}
			return
		}
		rawResp, err := ReadLengthPrefixedFrame(stdout, maxWorkerFrameBytes)
		if err != nil {
			resCh <- result{err: err}
			return
		}
		var resp WorkerResponse
		if err := json.Unmarshal(rawResp, &resp); err != nil {
			resCh <- result{err: fmt.Errorf("decode worker response: %w", err)}
			return
		}
		if !resp.OK {
			msg := strings.TrimSpace(resp.Error)
			if msg == "" {
				msg = "speech worker returned error"
			}
			resCh <- result{err: errors.New(msg)}
			return
		}
		resCh <- result{text: strings.TrimSpace(resp.Text)}
	}()

	select {
	case res := <-resCh:
		if res.err != nil {
			_ = w.killLocked()
			return "", res.err
		}
		return res.text, nil
	case <-ctx.Done():
		_ = w.killLocked()
		return "", ctx.Err()
	}
}

// Close kills the worker subprocess and what it started, and waits for it to be
// reaped within the kill deadline.
func (w *SubprocessTranscriber) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.killLocked()
}

func (w *SubprocessTranscriber) killLocked() error {
	if w.cmd == nil {
		return nil
	}
	cmd := w.cmd
	done := w.done
	stdin := w.stdin
	pipe := w.pipe
	w.cmd = nil
	w.pipe = nil
	w.stdin = nil
	w.stdout = nil
	w.done = nil

	if stdin != nil {
		_ = stdin.Close()
	}
	err := killWorkerGroup(cmd)
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	if pipe != nil {
		_ = pipe.Close()
	}
	timer := time.NewTimer(w.cfg.KillDeadline)
	defer timer.Stop()
	select {
	case <-done:
		return err
	case <-timer.C:
		return errors.Join(err, errors.New("speech worker did not exit within cleanup deadline"))
	}
}

// WriteLengthPrefixedFrame writes a 4-byte big-endian uint32 length prefix
// followed by payload.
func WriteLengthPrefixedFrame(w io.Writer, payload []byte) error {
	if len(payload) > maxWorkerFrameBytes {
		return fmt.Errorf("worker frame too large: %d bytes", len(payload))
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// ReadLengthPrefixedFrame reads a 4-byte big-endian uint32 length prefix and
// its payload, refusing frames larger than maxBytes.
func ReadLengthPrefixedFrame(r io.Reader, maxBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = maxWorkerFrameBytes
	}
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if uint64(n) > uint64(maxBytes) {
		return nil, fmt.Errorf("worker frame length %d exceeds limit %d", n, maxBytes)
	}
	buf := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
	}
	return buf, nil
}
