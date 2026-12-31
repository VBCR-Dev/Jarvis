package voice

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestValidateLiveEndpoint(t *testing.T) {
	for raw, ok := range map[string]bool{
		DefaultGeminiLiveEndpoint:                              true,
		"wss://generativelanguage.googleapis.com:443/x":        true,
		"ws://127.0.0.1:9000/live":                             true,
		"ws://[::1]:9000":                                      true,
		"ws://generativelanguage.googleapis.com/x":             false,
		"wss://generativelanguage.googleapis.com.evil.test/x":  false,
		"wss://generativelanguage.googleapis.com:8443/x":       false,
		"wss://user:pw@generativelanguage.googleapis.com/x":    false,
		"wss://generativelanguage.googleapis.com/x?key=secret": false,
		"wss://evil.test/x":                                    false,
		"ws://localhost:9000":                                  false,
		"ws://127.0.0.2:9000":                                  false,
		"https://generativelanguage.googleapis.com/x":          false,
		"": false,
	} {
		if err := ValidateLiveEndpoint(raw); (err == nil) != ok {
			t.Errorf("ValidateLiveEndpoint(%q) = %v, want ok=%v", raw, err, ok)
		}
	}
}

func TestReadFrameRefusesHostileFrames(t *testing.T) {
	huge := append([]byte{0x81, 127}, binary.BigEndian.AppendUint64(nil, 1<<63+5)...)
	for name, raw := range map[string][]byte{
		"length above 2^63":     huge,
		"reserved bits":         {0xC1, 0},
		"masked server frame":   {0x81, 0x80, 0, 0, 0, 0},
		"fragmented ping":       {0x09, 0},
		"oversized control":     {0x89, 126, 0, 200},
		"over the message size": append([]byte{0x81, 127}, binary.BigEndian.AppendUint64(nil, defaultMaxWSMessageBytes+1)...),
	} {
		c := &wsConn{br: bufio.NewReader(bytes.NewReader(raw)), isClient: true, maxMessage: defaultMaxWSMessageBytes, closed: make(chan struct{})}
		if _, _, _, err := c.readFrame(); err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: err = %v, want a protocol refusal", name, err)
		}
	}
}

// liveServer upgrades one connection, reads the setup message, and hands over.
func liveServer(t *testing.T, serve func(*wsConn)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer ws.Close()
		if _, _, err := ws.ReadMessage(); err == nil {
			serve(ws)
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestConnectReportsARefusedSetupWithoutTheKey(t *testing.T) {
	const key = "test-live-key-00000000"
	s := NewGeminiLiveSession(GeminiLiveConfig{APIKey: key, Endpoint: liveServer(t, func(ws *wsConn) {
		_ = ws.WriteClose(1007, "API key "+key+" not valid")
		_, _, _ = ws.ReadMessage()
	})})
	err := s.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "1007") || strings.Contains(err.Error(), key) {
		t.Fatalf("Connect = %v, want the close reason without the key", err)
	}
	if err := s.Connect(context.Background()); err == nil {
		t.Fatal("a failed session connected again")
	}
}

func TestConnectWaitsForSetupAndHonoursCancel(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	s := NewGeminiLiveSession(GeminiLiveConfig{Endpoint: liveServer(t, func(*wsConn) { <-release })})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	within(t, "Connect", func() {
		if err := s.Connect(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Connect = %v, want the deadline", err)
		}
	})
}

func TestDialCancelInterruptsASilentHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if c, err := ln.Accept(); err == nil {
			defer c.Close()
			_, _ = c.Read(make([]byte, 1))
			cancel()
			_, _ = io.Copy(io.Discard, c)
		}
	}()
	within(t, "dial", func() {
		if _, _, err := dialWebSocket(ctx, "ws://"+ln.Addr().String(), nil, nil, nil); err == nil {
			t.Error("handshake succeeded")
		}
	})
}

func TestCloseReturnsWithNobodyReadingEvents(t *testing.T) {
	flooded := make(chan struct{})
	s := NewGeminiLiveSession(GeminiLiveConfig{Endpoint: liveServer(t, func(ws *wsConn) {
		_ = ws.WriteText([]byte(`{"setupComplete":{}}`))
		for i := 0; i < 500; i++ {
			_ = ws.WriteText([]byte(`{"serverContent":{"turnComplete":true}}`))
		}
		close(flooded)
		_, _, _ = ws.ReadMessage()
	})})
	if err := s.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-flooded
	within(t, "Close", func() { _ = s.Close() })
}

func TestLostConnectionIsAnErrorAndACloseFrameIsNot(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(*wsConn)
		lost bool
	}{
		"dropped": {func(ws *wsConn) { _ = ws.Close() }, true},
		"closed":  {func(ws *wsConn) { _ = ws.WriteClose(1000, ""); _, _, _ = ws.ReadMessage() }, false},
	} {
		s := NewGeminiLiveSession(GeminiLiveConfig{Endpoint: liveServer(t, func(ws *wsConn) {
			_ = ws.WriteText([]byte(`{"setupComplete":{}}`))
			tc.end(ws)
		})})
		if err := s.Connect(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err := NewLiveRunner(LiveRunnerConfig{Session: s}).Run(context.Background())
		if (err != nil) != tc.lost {
			t.Errorf("%s: Run = %v, want error %v", name, err, tc.lost)
		}
	}
}

func TestRunnerRunsOnceAndStopsBeforeRunning(t *testing.T) {
	sess := &fakeLiveSession{events: make(chan LiveEvent, 1)}
	sess.events <- LiveEvent{Kind: EventClosed}
	r := NewLiveRunner(LiveRunnerConfig{Session: sess})
	if err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); !errors.Is(err, ErrRunnerStarted) {
		t.Fatalf("second Run = %v", err)
	}
	r = NewLiveRunner(LiveRunnerConfig{Session: &fakeLiveSession{events: make(chan LiveEvent)}})
	r.Stop()
	if err := r.Run(context.Background()); !errors.Is(err, ErrRunnerStarted) {
		t.Fatalf("Run after Stop = %v", err)
	}
}

func TestRunnerMetersUsageQueuedAtTeardownAndStopsWhenItCannot(t *testing.T) {
	usage := LiveEvent{Kind: EventUsageMetadata, Usage: &LiveUsage{TotalTokens: 1}}
	sess := &fakeLiveSession{events: make(chan LiveEvent, 4)}
	sess.events <- LiveEvent{Kind: EventClosed}
	sess.events <- usage
	n := 0
	r := NewLiveRunner(LiveRunnerConfig{Session: sess, OnUsage: func(context.Context, LiveUsage) error { n++; return nil }})
	if err := r.Run(context.Background()); err != nil || n != 1 {
		t.Fatalf("Run = %v with %d reports metered, want 1", err, n)
	}

	refused := errors.New("no budget")
	sess = &fakeLiveSession{events: make(chan LiveEvent, 4)}
	sess.events <- usage
	r = NewLiveRunner(LiveRunnerConfig{Session: sess, OnUsage: func(context.Context, LiveUsage) error { return refused }})
	within(t, "Run", func() {
		if err := r.Run(context.Background()); !errors.Is(err, refused) {
			t.Errorf("Run = %v, want the metering error", err)
		}
	})
}

type brokenSource struct{}

func (brokenSource) NextChunk(context.Context) ([]byte, int, error) {
	return nil, 0, errors.New("device lost")
}

func TestRunnerReportsAFailedAudioSource(t *testing.T) {
	r := NewLiveRunner(LiveRunnerConfig{Session: &fakeLiveSession{events: make(chan LiveEvent)}, AudioSource: brokenSource{}})
	within(t, "Run", func() {
		if err := r.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "device lost") {
			t.Errorf("Run = %v, want the source's error", err)
		}
	})
}

func TestPCMReaderSource(t *testing.T) {
	s, err := NewPCMReaderSource(bytes.NewReader(make([]byte, 3000)), 8000) // 1600 bytes per chunk
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for {
		s.next = time.Time{} // no pacing in the test
		pcm, _, err := s.NextChunk(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(pcm))
	}
	if len(sizes) != 12 || sizes[0] != 1600 || sizes[1] != 1400 || sizes[11] != 1600 {
		t.Fatalf("chunks = %v, want the input and then ten silent chunks", sizes)
	}

	s, _ = NewPCMReaderSource(strings.NewReader("abc"), 8000)
	if _, _, err := s.NextChunk(context.Background()); err == nil {
		t.Fatal("odd-length audio accepted")
	}

	pr, pw := io.Pipe() // a silent terminal
	defer pw.Close()
	s, _ = NewPCMReaderSource(pr, 8000)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	within(t, "NextChunk", func() {
		if _, _, err := s.NextChunk(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestLoopbackSTTRefusesAnUnexpectedBody(t *testing.T) {
	for _, body := range []string{"<html>hi</html>", `{"error":"x"}`, `{"text":"` + strings.Repeat("a", 5<<20) + `"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, body)
		}))
		stt, err := NewLoopbackSTT(LoopbackSTTConfig{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		if text, err := stt.Transcribe(context.Background(), makePCM16LE(160), 16000); err == nil {
			t.Errorf("accepted %.20q as %.20q", body, text)
		}
		srv.Close()
	}
}

// TestSubprocessTranscriberReadsAReplyFromAWorkerThatExits covers a worker that
// answers once and quits: its reply must survive its exit.
func TestSubprocessTranscriberReadsAReplyFromAWorkerThatExits(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	reply := `{"ok":true,"text":"done"}`
	req, err := json.Marshal(WorkerRequest{Op: "transcribe", SampleRate: 16000, PCMBase64: base64.StdEncoding.EncodeToString(makePCM16LE(16))})
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`head -c %d >/dev/null; printf '\000\000\000\%03o%%s' '%s'`, 4+len(req), len(reply), reply)
	for i := 0; i < 20; i++ {
		w, err := NewSubprocessTranscriber(SubprocessSTTConfig{Command: "/bin/sh", Args: []string{"-c", script}})
		if err != nil {
			t.Fatal(err)
		}
		text, err := w.Transcribe(context.Background(), makePCM16LE(16), 16000)
		_ = w.Close()
		if err != nil || text != "done" {
			t.Fatalf("Transcribe = %q, %v", text, err)
		}
	}
}
