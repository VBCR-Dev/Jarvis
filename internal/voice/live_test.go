package voice

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type sliceAudioSource struct {
	mu     sync.Mutex
	chunks [][]byte
	rate   int
	idx    int
	block  bool
}

func (s *sliceAudioSource) NextChunk(ctx context.Context) ([]byte, int, error) {
	s.mu.Lock()
	if s.idx < len(s.chunks) {
		c := s.chunks[s.idx]
		s.idx++
		rate := s.rate
		s.mu.Unlock()
		return c, rate, nil
	}
	block := s.block
	s.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}
	return nil, 0, context.Canceled
}

type repeatingFrameSource struct {
	calls atomic.Int32
}

func (f *repeatingFrameSource) NextFrame(ctx context.Context) ([]byte, string, error) {
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	f.calls.Add(1)
	return []byte{0xFF, 0xD8, 0xFF, 0xD9}, "image/jpeg", nil
}

func makePCM16LE(samples int) []byte {
	out := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(int16((i*37)%1000)))
	}
	return out
}

func TestGeminiLiveMockWebSocketFullLifecycle(t *testing.T) {
	var (
		mu             sync.Mutex
		setupPayloads  []map[string]any
		audioFrames    int
		videoFrames    int
		apiKeyHeaders  []string
		connCount      atomic.Int32
		dropFirstReady = make(chan struct{}, 1)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apiKeyHeaders = append(apiKeyHeaders, r.Header.Get("x-goog-api-key"))
		mu.Unlock()

		ws, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer ws.Close()
		num := connCount.Add(1)

		// First client message must be setup.
		_, rawSetup, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var parsed map[string]any
		if err := json.Unmarshal(rawSetup, &parsed); err != nil {
			return
		}
		mu.Lock()
		setupPayloads = append(setupPayloads, parsed)
		mu.Unlock()

		// Send setupComplete and a sessionResumptionUpdate handle.
		_ = ws.WriteText([]byte(`{"setupComplete":{}}`))
		_ = ws.WriteText([]byte(`{"sessionResumptionUpdate":{"newHandle":"resume-handle-v1","resumable":true}}`))

		if num == 1 {
			// Read incoming realtime audio + video frames until we see both, then
			// simulate agent speaking, barge-in interruption, usage metadata, and disconnect.
			for i := 0; i < 6; i++ {
				_, raw, err := ws.ReadMessage()
				if err != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(raw, &msg) == nil {
					if ri, ok := msg["realtimeInput"].(map[string]any); ok {
						mu.Lock()
						if _, ok := ri["audio"]; ok {
							audioFrames++
						}
						if _, ok := ri["video"]; ok {
							videoFrames++
						}
						mu.Unlock()
					}
				}
				mu.Lock()
				gotBoth := audioFrames >= 1 && videoFrames >= 1
				mu.Unlock()
				if gotBoth {
					break
				}
			}

			// Emit audio output + output transcription, then echo, then barge-in.
			_ = ws.WriteText([]byte(`{"serverContent":{"outputTranscription":{"text":"Opening the balance screen now."}}}`))
			_ = ws.WriteText([]byte(`{"serverContent":{"inputTranscription":{"text":"Opening the balance screen"}}}`))
			_ = ws.WriteText([]byte(`{"serverContent":{"inputTranscription":{"text":"Wait stop that right now"}}}`))
			_ = ws.WriteText([]byte(`{"serverContent":{"interrupted":true}}`))
			_ = ws.WriteText([]byte(`{"usageMetadata":{"promptTokenCount":50,"responseTokenCount":20,"totalTokenCount":70,"promptTokensDetails":[{"modality":"AUDIO","tokenCount":30},{"modality":"VIDEO","tokenCount":20}],"responseTokensDetails":[{"modality":"AUDIO","tokenCount":20}]}}`))

			// Wait briefly for client to process before abruptly disconnecting socket.
			select {
			case <-dropFirstReady:
			case <-time.After(150 * time.Millisecond):
			}
			_ = ws.Close()
			return
		}

		// Second connection (restarted session with resumption handle): emit a
		// clarifying question turn and stay open until client closes.
		_ = ws.WriteText([]byte(`{"serverContent":{"outputTranscription":{"text":"Which member account should I inspect?"},"turnComplete":true}}`))
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Deterministic clock for 1 fps frame cap verification.
	nowMu := sync.Mutex{}
	nowVal := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}
	advanceClock := func(d time.Duration) {
		nowMu.Lock()
		nowVal = nowVal.Add(d)
		nowMu.Unlock()
	}

	session1 := NewGeminiLiveSession(GeminiLiveConfig{
		Endpoint:         wsURL,
		Model:            "gemini-2.5-flash-native-audio-preview",
		APIKey:           "test-live-key-00000000",
		FrameCapInterval: time.Second,
		Now:              nowFn,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := session1.Connect(ctx); err != nil {
		t.Fatalf("Connect session1: %v", err)
	}

	// Verify PCM16LE resampling (48 kHz -> 16 kHz) and 1 fps frame capping directly.
	if err := session1.SendAudio(ctx, makePCM16LE(480), 48000); err != nil {
		t.Fatalf("SendAudio 48kHz: %v", err)
	}
	// Send 3 frames at t=0, t=200ms, t=500ms -> only 1 should be transmitted.
	if err := session1.SendFrame(ctx, []byte("frame-1"), "image/jpeg"); err != nil {
		t.Fatalf("SendFrame 1: %v", err)
	}
	advanceClock(200 * time.Millisecond)
	if err := session1.SendFrame(ctx, []byte("frame-2"), "image/jpeg"); err != nil {
		t.Fatalf("SendFrame 2: %v", err)
	}
	advanceClock(300 * time.Millisecond)
	if err := session1.SendFrame(ctx, []byte("frame-3"), "image/jpeg"); err != nil {
		t.Fatalf("SendFrame 3: %v", err)
	}
	// Advance past 1s -> 2nd frame is allowed.
	advanceClock(600 * time.Millisecond)
	if err := session1.SendFrame(ctx, []byte("frame-4"), "image/jpeg"); err != nil {
		t.Fatalf("SendFrame 4: %v", err)
	}

	var (
		notifyMu      sync.Mutex
		notifications []RunnerNotification
		cancelCalls   atomic.Int32
		gotUsage      *LiveUsage
	)

	audioSrc := &sliceAudioSource{chunks: [][]byte{makePCM16LE(160)}, rate: 16000, block: true}
	frameSrc := &repeatingFrameSource{}

	runner1 := NewLiveRunner(LiveRunnerConfig{
		Session:       session1,
		AudioSource:   audioSrc,
		FrameSource:   frameSrc,
		FrameInterval: 50 * time.Millisecond,
		OnCancelOutput: func() {
			cancelCalls.Add(1)
		},
		OnUsage: func(_ context.Context, u LiveUsage) error {
			notifyMu.Lock()
			cp := u
			gotUsage = &cp
			notifyMu.Unlock()
			select {
			case dropFirstReady <- struct{}{}:
			default:
			}
			return nil
		},
		OnNotify: func(n RunnerNotification) {
			notifyMu.Lock()
			notifications = append(notifications, n)
			notifyMu.Unlock()
		},
	})

	// Run runner1 until the server drops the WebSocket; all pumps must tear down atomically.
	_ = runner1.Run(ctx)

	// Verify session1 resumption handle was captured.
	handle := session1.ResumptionHandle()
	if handle != "resume-handle-v1" {
		t.Fatalf("resumption handle = %q, want %q", handle, "resume-handle-v1")
	}

	// Verify echo suppression, stop/barge-in cancellation, and usage metadata.
	notifyMu.Lock()
	var sawEcho, sawStop, sawInterrupted bool
	for _, n := range notifications {
		if n.Generation != runner1.Generation() {
			t.Errorf("notification had generation %d, want %d", n.Generation, runner1.Generation())
		}
		if n.Action == TranscriptActionEcho {
			sawEcho = true
		}
		if n.Action == TranscriptActionStop {
			sawStop = true
		}
		if n.Kind == string(EventInterrupted) {
			sawInterrupted = true
		}
	}
	usageCopy := gotUsage
	notifyMu.Unlock()

	if !sawEcho {
		t.Errorf("expected HEARD_ECHO classification for agent echo")
	}
	if !sawStop {
		t.Errorf("expected HEARD_STOP classification for spoken stop command")
	}
	if !sawInterrupted {
		t.Errorf("expected EventInterrupted notification")
	}
	if cancelCalls.Load() == 0 {
		t.Errorf("expected OnCancelOutput to be called on barge-in/stop")
	}
	if usageCopy == nil || usageCopy.AudioInputTokens != 30 || usageCopy.VideoInputTokens != 20 || usageCopy.AudioOutputTokens != 20 {
		t.Fatalf("unexpected usage metadata: %+v", usageCopy)
	}

	// Verify 1 fps frame cap: 4 SendFrame calls across 1.1s + runner frames (still < 1s) => at most 2 video frames.
	mu.Lock()
	gotVideo := videoFrames
	gotAudio := audioFrames
	firstSetup := setupPayloads[0]
	gotKey := apiKeyHeaders[0]
	mu.Unlock()

	if gotKey != "test-live-key-00000000" {
		t.Errorf("x-goog-api-key = %q, want test key", gotKey)
	}
	if gotAudio < 1 {
		t.Errorf("expected >= 1 audio frame sent, got %d", gotAudio)
	}
	if gotVideo > 2 {
		t.Errorf("expected <= 2 video frames under 1 fps cap, got %d", gotVideo)
	}

	// Verify setup payload fields: transcription, slidingWindow compression, sessionResumption.
	setupObj, ok := firstSetup["setup"].(map[string]any)
	if !ok {
		t.Fatalf("missing setup object: %+v", firstSetup)
	}
	if _, ok := setupObj["inputAudioTranscription"]; !ok {
		t.Errorf("setup missing inputAudioTranscription")
	}
	if _, ok := setupObj["outputAudioTranscription"]; !ok {
		t.Errorf("setup missing outputAudioTranscription")
	}
	if comp, ok := setupObj["contextWindowCompression"].(map[string]any); !ok || comp["slidingWindow"] == nil {
		t.Errorf("setup missing contextWindowCompression.slidingWindow: %+v", setupObj["contextWindowCompression"])
	}
	if _, ok := setupObj["sessionResumption"]; !ok {
		t.Errorf("setup missing sessionResumption")
	}

	// Restart a fresh session with the captured resumption handle and verify clean restart
	// with zero stale notifications from runner1.
	session2 := NewGeminiLiveSession(GeminiLiveConfig{
		Endpoint:         wsURL,
		Model:            "gemini-2.5-flash-native-audio-preview",
		APIKey:           "test-live-key-00000000",
		ResumptionHandle: handle,
	})
	if err := session2.Connect(ctx); err != nil {
		t.Fatalf("Connect session2: %v", err)
	}

	needsInputCh := make(chan RunnerNotification, 1)
	var runner2 *LiveRunner
	runner2 = NewLiveRunner(LiveRunnerConfig{
		Session: session2,
		OnNotify: func(n RunnerNotification) {
			if n.Generation != runner2.Generation() {
				t.Errorf("stale notification generation %d leaked into runner2 (%d)", n.Generation, runner2.Generation())
			}
			if n.TurnState == TurnStateNeedsInput {
				select {
				case needsInputCh <- n:
				default:
				}
			}
		},
	})

	run2Done := make(chan error, 1)
	go func() {
		run2Done <- runner2.Run(ctx)
	}()

	select {
	case n := <-needsInputCh:
		if n.Kind != "needs_input" {
			t.Errorf("notification kind = %q, want needs_input", n.Kind)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for needs_input on restarted session")
	}

	runner2.Stop()
	<-run2Done

	// Verify second setup included the session resumption handle.
	mu.Lock()
	if len(setupPayloads) < 2 {
		mu.Unlock()
		t.Fatalf("expected 2 setup payloads, got %d", len(setupPayloads))
	}
	secondSetup := setupPayloads[1]["setup"].(map[string]any)
	sr := secondSetup["sessionResumption"].(map[string]any)
	mu.Unlock()
	if sr["handle"] != "resume-handle-v1" {
		t.Errorf("second setup sessionResumption.handle = %v, want resume-handle-v1", sr["handle"])
	}
}

func TestResamplePCM16LEAndBase64AudioRate(t *testing.T) {
	in := makePCM16LE(480) // 10ms at 48 kHz
	out, err := ResamplePCM16LE(in, 48000, TargetSampleRate)
	if err != nil {
		t.Fatalf("ResamplePCM16LE: %v", err)
	}
	// 10ms at 16 kHz = 160 samples = 320 bytes
	if len(out) != 320 {
		t.Fatalf("resampled length = %d bytes, want 320", len(out))
	}
	if _, err := base64.StdEncoding.DecodeString(base64.StdEncoding.EncodeToString(out)); err != nil {
		t.Fatalf("base64 roundtrip: %v", err)
	}
}
