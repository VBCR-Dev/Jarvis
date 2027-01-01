package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestResourceURIValidationAndMatching(t *testing.T) {
	valid := []string{
		"jarvis://runs",
		"jarvis://runs/run-123",
		"jarvis://runs/run-123/interventions",
		"jarvis://interventions",
		"jarvis://interventions/run-123",
		"jarvis://sessions",
		"jarvis://sessions/sess-456",
	}
	for _, uri := range valid {
		if err := ValidateResourceURI(uri); err != nil {
			t.Errorf("ValidateResourceURI(%q) = %v, want nil", uri, err)
		}
	}
	invalid := []string{
		"",
		"http://127.0.0.1/runs",
		"jarvis://",
		"jarvis://unknown",
		"jarvis://runs/",
		"jarvis://runs/..",
		"jarvis://runs/r1/other",
		"jarvis://sessions/s1/extra",
		" jarvis://runs",
	}
	for _, uri := range invalid {
		if err := ValidateResourceURI(uri); err == nil {
			t.Errorf("ValidateResourceURI(%q) = nil, want error", uri)
		}
	}

	if !MatchResourceURI("jarvis://runs", "jarvis://runs/r1") {
		t.Error("jarvis://runs should match jarvis://runs/r1")
	}
	if !MatchResourceURI("jarvis://runs/r1", "jarvis://runs/r1/interventions") {
		t.Error("jarvis://runs/r1 should match jarvis://runs/r1/interventions")
	}
	if !MatchResourceURI("jarvis://interventions", "jarvis://runs/r1/interventions") {
		t.Error("jarvis://interventions should match jarvis://runs/r1/interventions")
	}
	if !MatchResourceURI("jarvis://interventions/r1", "jarvis://runs/r1/interventions") {
		t.Error("jarvis://interventions/r1 should match jarvis://runs/r1/interventions")
	}
	if MatchResourceURI("jarvis://runs/r1", "jarvis://runs/r2") {
		t.Error("jarvis://runs/r1 should not match jarvis://runs/r2")
	}
	if !MatchResourceURI("jarvis://sessions", "jarvis://sessions/s1") {
		t.Error("jarvis://sessions should match jarvis://sessions/s1")
	}
}

func TestEventHubFanOutAndSlowConsumerDetachment(t *testing.T) {
	a, _ := agentApp(t)
	fast := a.SubscribeEvents(32)
	defer fast.Close()
	slow := a.SubscribeEvents(2)
	defer slow.Close()

	// Publish more events than slow's buffer without reading from slow.
	start := time.Now()
	for i := 0; i < 10; i++ {
		a.PublishEvent(AppEvent{
			URI:   RunResourceURI("r1"),
			Topic: EventTopicRun,
			ID:    "r1",
			Kind:  "run_record",
		})
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("PublishEvent stalled for %v on slow subscriber", elapsed)
	}
	if !slow.Dropped() {
		t.Fatal("slow subscriber was not marked dropped")
	}
	// Slow subscriber's channel must drain its 2 buffered items and then be closed.
	drained := 0
	for range slow.Events() {
		drained++
	}
	if drained != 2 {
		t.Fatalf("slow subscriber drained %d events, want 2", drained)
	}
	// Fast subscriber received all 10 events in sequence order.
	var prevSeq uint64
	for i := 0; i < 10; i++ {
		select {
		case ev, ok := <-fast.Events():
			if !ok {
				t.Fatalf("fast subscriber closed early at %d", i)
			}
			if ev.Sequence <= prevSeq {
				t.Fatalf("non-monotonic sequence %d <= %d", ev.Sequence, prevSeq)
			}
			prevSeq = ev.Sequence
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for fast event %d", i)
		}
	}
}

type blockingWriter struct {
	unblock chan struct{}
	once    sync.Once
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.unblock
	return 0, errors.New("stalled writer closed")
}

func (b *blockingWriter) release() {
	b.once.Do(func() { close(b.unblock) })
}

func TestAttachSessionStreamSlowWriterDoesNotStallSession(t *testing.T) {
	log := filepath.Join(t.TempDir(), "ops")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", log)
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	ctx := context.Background()

	view := openTestSession(t, a, sessionRequest())
	id := view.SessionID

	stalled := &blockingWriter{unblock: make(chan struct{})}
	defer stalled.release()
	if err := a.AttachSessionStream(id, stalled); err != nil {
		t.Fatal(err)
	}

	var fastBuf bytes.Buffer
	if err := a.AttachSessionStream(id, &fastBuf); err != nil {
		t.Fatal(err)
	}

	// Emit a step and close the session: neither may stall on the blocked writer.
	stepStart := time.Now()
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: id, Kind: "plan", Epoch: 1, Step: pressSearch()}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(stepStart); elapsed > 5*time.Second {
		t.Fatalf("StepSession stalled on blocked AttachSessionStream writer (%v)", elapsed)
	}

	closeStart := time.Now()
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	settle(t, a, id)
	if elapsed := time.Since(closeStart); elapsed > 5*time.Second {
		t.Fatalf("CloseSession stalled on blocked AttachSessionStream writer (%v)", elapsed)
	}

	// Fast writer received valid EncodeFrame-encoded SessionEvents including session_closed.
	seen := map[string]bool{}
	for r := bytes.NewReader(fastBuf.Bytes()); ; {
		frame, err := DecodeFrame(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("DecodeFrame: %v", err)
		}
		if frame.Type == FrameTypeJSONControl && frame.Event != nil {
			seen[frame.Event.Type] = true
		}
	}
	if !seen["planned_action"] || !seen["session_closed"] {
		t.Fatalf("fast AttachSessionStream missed expected events: %+v", seen)
	}
}
