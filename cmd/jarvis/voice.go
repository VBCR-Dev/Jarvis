package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/voice"
)

func runVoice(ctx context.Context, rawOpts any, _ []string, stdin io.Reader, stdout, _ io.Writer) error {
	opts := rawOpts.(*voiceFlags)
	if opts.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.timeout)
		defer cancel()
	}
	absRoot, resolve, err := resolveRoot(opts.root)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, app.Config{Root: absRoot})
	if err != nil {
		return err
	}
	defer a.Close()

	mode := strings.ToLower(strings.TrimSpace(opts.mode))
	switch mode {
	case "", "stt":
		pcm, err := readAudioInput(opts.audioIn, resolve, stdin)
		if err != nil {
			return err
		}
		text, err := a.TranscribeLocal(ctx, app.VoiceTranscribeRequest{
			PCMBase64:   base64.StdEncoding.EncodeToString(pcm),
			SampleRate:  opts.sampleRate,
			LoopbackURL: opts.sttURL,
			Model:       opts.sttModel,
			WorkerCmd:   opts.sttWorker,
		})
		if err != nil {
			return err
		}
		return writeJSON(stdout, app.VoiceTranscribeResult{Text: text})

	case "live":
		status, err := a.StartVoice(ctx, app.VoiceStartRequest{
			Endpoint:         opts.liveEndpoint,
			Model:            opts.liveModel,
			ResumptionHandle: opts.resumeHandle,
			FrameFPS:         opts.frameFPS,
		})
		if err != nil {
			return err
		}
		if err := writeJSON(stdout, status); err != nil {
			return err
		}
		<-ctx.Done()
		_ = a.StopVoice()
		return nil

	default:
		return &exitError{code: exitUsage, err: fmt.Errorf("voice --mode must be stt or live, got %q", opts.mode)}
	}
}

func readAudioInput(path string, resolve func(string) string, stdin io.Reader) ([]byte, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, &exitError{code: exitUsage, err: errors.New("voice --audio-in is required in stt mode (path to PCM16LE file or - for stdin)")}
	}
	const maxAudioBytes = 16 << 20 // 16 MiB
	if trimmed == "-" {
		return io.ReadAll(io.LimitReader(stdin, maxAudioBytes))
	}
	f, err := os.Open(resolve(trimmed))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxAudioBytes))
}

var _ = voice.TargetSampleRate
var _ = time.Second
