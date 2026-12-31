package voice

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoopbackSTTRejectsUnsafeEndpoints(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{"empty", ""},
		{"localhost hostname", "http://localhost:8000"},
		{"external domain", "https://api.openai.com/v1/audio/transcriptions"},
		{"non-loopback IPv4", "http://192.168.1.10:8000"},
		{"alternate loopback IPv4", "http://127.0.0.2:8000"},
		{"ipv4-mapped ipv6", "http://[::ffff:127.0.0.1]:8000"},
		{"embedded credentials", "http://user:pass@127.0.0.1:8000"},
		{"unsupported scheme", "ftp://127.0.0.1:8000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewLoopbackSTT(LoopbackSTTConfig{BaseURL: tc.url}); err == nil {
				t.Fatalf("expected NewLoopbackSTT(%q) to fail, got nil", tc.url)
			}
		})
	}
}

func TestLoopbackSTTKeylessIPv4AndIgnoresProxy(t *testing.T) {
	// Point HTTP_PROXY at an unreachable address; LoopbackSTT must ignore it.
	t.Setenv("HTTP_PROXY", "http://192.0.2.1:9999")
	t.Setenv("HTTPS_PROXY", "http://192.0.2.1:9999")

	var gotAuth, gotModel, gotFileName string
	var gotWAVHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = r.FormValue("model")
		f, hdr, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		gotFileName = hdr.Filename
		raw, _ := io.ReadAll(f)
		if len(raw) >= 4 {
			gotWAVHeader = string(raw[:4])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"text": "  check member balance  "})
	}))
	defer srv.Close()

	stt, err := NewLoopbackSTT(LoopbackSTTConfig{
		BaseURL: srv.URL,
		Model:   "whisper-large-v3-turbo",
	})
	if err != nil {
		t.Fatalf("NewLoopbackSTT(%q): %v", srv.URL, err)
	}

	text, err := stt.Transcribe(context.Background(), makePCM16LE(160), 16000)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if text != "check member balance" {
		t.Fatalf("text = %q, want %q", text, "check member balance")
	}
	if gotAuth != "" {
		t.Errorf("expected no Authorization header for keyless loopback STT, got %q", gotAuth)
	}
	if gotModel != "whisper-large-v3-turbo" {
		t.Errorf("model = %q, want whisper-large-v3-turbo", gotModel)
	}
	if gotFileName != "audio.wav" {
		t.Errorf("filename = %q, want audio.wav", gotFileName)
	}
	if gotWAVHeader != "RIFF" {
		t.Errorf("WAV header = %q, want RIFF", gotWAVHeader)
	}
}

func TestLoopbackSTTKeylessIPv6(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable in environment: %v", err)
	}
	srv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"text": "ipv6 loopback works"})
			}),
		},
	}
	srv.Start()
	defer srv.Close()

	stt, err := NewLoopbackSTT(LoopbackSTTConfig{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewLoopbackSTT(%q): %v", srv.URL, err)
	}
	text, err := stt.Transcribe(context.Background(), makePCM16LE(160), 16000)
	if err != nil {
		t.Fatalf("Transcribe IPv6: %v", err)
	}
	if text != "ipv6 loopback works" {
		t.Fatalf("text = %q, want %q", text, "ipv6 loopback works")
	}
}

func TestLoopbackSTTRejectsRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/exfiltrate", http.StatusFound)
	}))
	defer srv.Close()

	stt, err := NewLoopbackSTT(LoopbackSTTConfig{BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("NewLoopbackSTT: %v", err)
	}
	_, err = stt.Transcribe(context.Background(), makePCM16LE(160), 16000)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect refusal error, got %v", err)
	}
}
