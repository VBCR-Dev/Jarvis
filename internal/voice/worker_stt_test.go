package voice

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestHelperSpeechWorker acts as a mock external speech helper subprocess when
// invoked with JARVIS_TEST_SPEECH_WORKER=1.
func TestHelperSpeechWorker(t *testing.T) {
	if os.Getenv("JARVIS_TEST_SPEECH_WORKER") != "1" {
		return
	}
	mode := os.Getenv("JARVIS_TEST_SPEECH_MODE")
	reader := bufio.NewReader(os.Stdin)
	for {
		raw, err := ReadLengthPrefixedFrame(reader, maxWorkerFrameBytes)
		if err != nil {
			os.Exit(0)
		}
		if mode == "slow_load" {
			// Simulate slow ONNX model loading that blocks until parent cancels.
			time.Sleep(15 * time.Second)
		}
		var req WorkerRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			resp, _ := json.Marshal(WorkerResponse{OK: false, Error: err.Error()})
			_ = WriteLengthPrefixedFrame(os.Stdout, resp)
			continue
		}
		// Report whether any forbidden provider secret leaked into child env.
		leaked := []string{}
		for _, k := range []string{"GEMINI_API_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
			if os.Getenv(k) != "" {
				leaked = append(leaked, k)
			}
		}
		if len(leaked) > 0 {
			resp, _ := json.Marshal(WorkerResponse{OK: false, Error: "leaked secrets: " + strings.Join(leaked, ",")})
			_ = WriteLengthPrefixedFrame(os.Stdout, resp)
			continue
		}
		pcm, err := base64.StdEncoding.DecodeString(req.PCMBase64)
		if err != nil {
			resp, _ := json.Marshal(WorkerResponse{OK: false, Error: err.Error()})
			_ = WriteLengthPrefixedFrame(os.Stdout, resp)
			continue
		}
		resp, _ := json.Marshal(WorkerResponse{
			OK:   true,
			Text: fmt.Sprintf("transcribed %d bytes at %d Hz", len(pcm), req.SampleRate),
		})
		_ = WriteLengthPrefixedFrame(os.Stdout, resp)
	}
}

func TestSubprocessTranscriberFramingAndStrippedEnv(t *testing.T) {
	// Inject credentials into parent env to verify the worker never inherits them.
	t.Setenv("GEMINI_API_KEY", "test-gemini-secret-should-not-leak")
	t.Setenv("ANTHROPIC_API_KEY", "test-anthropic-secret-should-not-leak")
	t.Setenv("OPENAI_API_KEY", "test-openai-secret-should-not-leak")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	worker, err := NewSubprocessTranscriber(SubprocessSTTConfig{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperSpeechWorker$"},
		ExtraEnv: []string{
			"JARVIS_TEST_SPEECH_WORKER=1",
			"GEMINI_API_KEY=extra-secret-must-also-be-stripped",
		},
	})
	if err != nil {
		t.Fatalf("NewSubprocessTranscriber: %v", err)
	}
	defer worker.Close()

	pcm := makePCM16LE(160) // 320 bytes
	text, err := worker.Transcribe(context.Background(), pcm, 16000)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "transcribed 320 bytes at 16000 Hz" {
		t.Fatalf("text = %q, want %q", text, "transcribed 320 bytes at 16000 Hz")
	}

	// Verify second request reuses the warm worker over length-prefixed framing.
	text2, err := worker.Transcribe(context.Background(), makePCM16LE(80), 8000)
	if err != nil {
		t.Fatalf("Transcribe 2: %v", err)
	}
	if text2 != "transcribed 160 bytes at 8000 Hz" {
		t.Fatalf("text2 = %q, want %q", text2, "transcribed 160 bytes at 8000 Hz")
	}
}

func TestSubprocessTranscriberCancelsCleanlyDuringSlowLoad(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	worker, err := NewSubprocessTranscriber(SubprocessSTTConfig{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperSpeechWorker$"},
		ExtraEnv: []string{
			"JARVIS_TEST_SPEECH_WORKER=1",
			"JARVIS_TEST_SPEECH_MODE=slow_load",
		},
	})
	if err != nil {
		t.Fatalf("NewSubprocessTranscriber: %v", err)
	}
	defer worker.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = worker.Transcribe(ctx, makePCM16LE(160), 16000)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation error, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("cancellation took too long (%v); worker blocked host stop controls", elapsed)
	}
}

// Closing a worker that has left by itself is not a failure.
func TestSubprocessTranscriberClosesAnExitedWorker(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewSubprocessTranscriber(SubprocessSTTConfig{Command: exe, Args: []string{"-test.run=^$"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.ensureStarted(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-worker.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the worker did not exit")
	}
	if err := worker.Close(); err != nil {
		t.Fatalf("closing a worker that had exited: %v", err)
	}
}
