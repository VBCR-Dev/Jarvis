package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/voice"
)

func voiceCommand(t *testing.T, stdin io.Reader, args ...string) (string, error) {
	t.Helper()
	spec := findCommandByName("voice")
	fs := flag.NewFlagSet("voice", flag.ContinueOnError)
	opts := spec.flags(fs)
	if err := fs.Parse(append([]string{"--root", t.TempDir()}, args...)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runVoice(context.Background(), opts, nil, stdin, &out, io.Discard)
	return out.String(), err
}

func TestVoiceTranscribesStdin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "check member balance"})
	}))
	defer srv.Close()
	out, err := voiceCommand(t, bytes.NewReader(make([]byte, 320)), "--audio-in", "-", "--stt-url", srv.URL)
	if err != nil || !strings.Contains(out, "check member balance") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestVoiceRefusesMissingOrOversizedAudio(t *testing.T) {
	for _, mode := range []string{"stt", "live"} {
		_, err := voiceCommand(t, nil, "--mode", mode)
		var exit *exitError
		if !errors.As(err, &exit) || exit.code != exitUsage {
			t.Errorf("%s without --audio-in = %v, want a usage error", mode, err)
		}
	}
	// Input over the limit is refused, not silently cut short.
	_, err := voiceCommand(t, io.LimitReader(zeros{}, voice.MaxPCMBytes+2), "--audio-in", "-", "--stt-url", "http://127.0.0.1:1")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("oversized audio = %v", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
