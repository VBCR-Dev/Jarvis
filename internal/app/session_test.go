package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type mockSessionDesktop struct {
	mu          sync.Mutex
	observation computer.Observation
	acts        atomic.Int32
	focusCalls  atomic.Int32
	lastAction  computer.Action
}

func (d *mockSessionDesktop) Observe(_ context.Context, s computer.Session) (computer.Observation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	o := d.observation
	o.Epoch = s.Epoch
	return o, nil
}
func (d *mockSessionDesktop) Resolve(_ context.Context, _ computer.Session, _ string, _ computer.Selector) (computer.Node, error) {
	return computer.Node{}, errors.New("not implemented")
}
func (d *mockSessionDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	d.acts.Add(1)
	d.mu.Lock()
	d.lastAction = a
	d.mu.Unlock()
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
}
func (d *mockSessionDesktop) Approve(_ context.Context, _ computer.Session, _ computer.Action) (string, error) {
	return "appr-1", nil
}
func (d *mockSessionDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}
func (d *mockSessionDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}
func (d *mockSessionDesktop) HumanAct(ctx context.Context, s computer.Session, a computer.Action) (computer.Receipt, error) {
	return d.Act(ctx, s, a)
}
func (d *mockSessionDesktop) Focus(_ context.Context, s computer.Session) (computer.Session, error) {
	d.focusCalls.Add(1)
	return s, nil
}

func TestSessionOpenDefaultsToDryRunZeroOSInputAndModeEscalation(t *testing.T) {
	a, _ := agentApp(t)
	desk := &mockSessionDesktop{}

	// Opening with empty mode must default to dry-run and voice disabled.
	view, err := a.OpenSession(context.Background(), SessionOpenRequest{
		Desktop: desk,
		NativeSession: computer.Session{
			ID:     "native-1",
			RunID:  "run-1",
			Epoch:  1,
			Window: computer.Window{PID: 101, ID: 202, Title: "North Bank"},
		},
	})
	if err != nil {
		t.Fatalf("OpenSession failed: %v", err)
	}
	if view.Protocol != SessionProtocolVersion {
		t.Fatalf("got protocol %d, want %d", view.Protocol, SessionProtocolVersion)
	}
	if view.Mode != computer.ModeDryRun {
		t.Fatalf("default mode = %q, want %q", view.Mode, computer.ModeDryRun)
	}
	if view.Epoch != 1 {
		t.Fatalf("initial epoch = %d, want 1", view.Epoch)
	}
	if view.VoiceEnabled || view.LiveProvider != LiveProviderNone {
		t.Fatalf("voice must default to disabled: voice=%v provider=%q", view.VoiceEnabled, view.LiveProvider)
	}

	// Planning an action in dry-run must perform zero OS input.
	stepRes, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "plan",
		Epoch:     1,
		Action: &PlannedAction{
			ActionID: "act-1",
			Kind:     "press",
			Target:   "Search",
			TargetID: "btn-search",
		},
	})
	if err != nil {
		t.Fatalf("dry-run plan failed: %v", err)
	}
	if desk.acts.Load() != 0 || desk.focusCalls.Load() != 0 {
		t.Fatalf("dry-run dispatched OS input: acts=%d focus=%d", desk.acts.Load(), desk.focusCalls.Load())
	}
	if len(stepRes.Session.PendingActions) != 1 {
		t.Fatalf("expected 1 pending action in dry-run, got %d", len(stepRes.Session.PendingActions))
	}

	// Voice step must be refused while voice is disabled.
	if _, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "voice",
		Epoch:     1,
		Prompt:    "hello",
	}); err == nil {
		t.Fatal("expected voice step to fail when voice_enabled=false")
	}

	// Switching to background bumps epoch and drops stale pending actions.
	view, err = a.SwitchSessionMode(context.Background(), SessionModeRequest{
		SessionID: view.SessionID,
		Mode:      computer.ModeBackground,
		Epoch:     1,
	})
	if err != nil {
		t.Fatalf("switch to background failed: %v", err)
	}
	if view.Mode != computer.ModeBackground || view.Epoch != 2 {
		t.Fatalf("got mode=%q epoch=%d, want background epoch 2", view.Mode, view.Epoch)
	}
	if len(view.PendingActions) != 0 || view.DroppedActions != 1 {
		t.Fatalf("expected stale pending action dropped: pending=%d dropped=%d", len(view.PendingActions), view.DroppedActions)
	}

	// Stale epoch approval from previous mode must be refused.
	if _, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "approve",
		Epoch:     1,
		ActionID:  "act-1",
	}); !errors.Is(err, ErrStaleSessionEpoch) {
		t.Fatalf("got err %v, want ErrStaleSessionEpoch", err)
	}

	// Background mode executes Accessibility-backed press without calling Focus.
	if _, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "plan",
		Epoch:     2,
		Action:    &PlannedAction{ActionID: "act-2", Kind: "press", Target: "Search", TargetID: "btn-search"},
	}); err != nil {
		t.Fatalf("background press failed: %v", err)
	}
	if desk.acts.Load() != 1 || desk.focusCalls.Load() != 0 {
		t.Fatalf("background press: acts=%d focus=%d, want acts=1 focus=0", desk.acts.Load(), desk.focusCalls.Load())
	}

	// Background mode must refuse physical click.
	if _, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "plan",
		Epoch:     2,
		Action:    &PlannedAction{ActionID: "act-3", Kind: "click", Target: "Search", TargetID: "btn-search"},
	}); err == nil {
		t.Fatal("expected background mode to refuse physical click")
	}

	// Escalating to drive without explicit human authorization must be refused.
	if _, err := a.SwitchSessionMode(context.Background(), SessionModeRequest{
		SessionID: view.SessionID,
		Mode:      computer.ModeDrive,
		Epoch:     2,
	}); err == nil {
		t.Fatal("expected drive escalation without human authorization to be refused")
	}

	// Escalating to drive with explicit human authorization succeeds and bumps epoch.
	view, err = a.SwitchSessionMode(context.Background(), SessionModeRequest{
		SessionID:       view.SessionID,
		Mode:            computer.ModeDrive,
		Epoch:           2,
		HumanAuthorized: true,
		Reason:          "operator authorized foreground control",
	})
	if err != nil {
		t.Fatalf("authorized drive escalation failed: %v", err)
	}
	if view.Mode != computer.ModeDrive || view.Epoch != 3 {
		t.Fatalf("got mode=%q epoch=%d, want drive epoch 3", view.Mode, view.Epoch)
	}

	// Drive mode focuses and executes physical click.
	if _, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "plan",
		Epoch:     3,
		Action:    &PlannedAction{ActionID: "act-4", Kind: "click", Target: "Search", TargetID: "btn-search"},
	}); err != nil {
		t.Fatalf("drive click failed: %v", err)
	}
	if desk.acts.Load() != 2 || desk.focusCalls.Load() != 1 {
		t.Fatalf("drive click: acts=%d focus=%d, want acts=2 focus=1", desk.acts.Load(), desk.focusCalls.Load())
	}

	closed, err := a.CloseSession(context.Background(), SessionCloseRequest{SessionID: view.SessionID})
	if err != nil || !closed.Closed {
		t.Fatalf("CloseSession failed: %+v %v", closed, err)
	}

	// Verify session journal recorded open, mode transitions, planned actions, and close.
	rawJournal, err := os.ReadFile(filepath.Join(view.EvidenceDir, "events.jsonl"))
	if err != nil {
		t.Fatalf("read session journal: %v", err)
	}
	journalText := string(rawJournal)
	for _, want := range []string{`"kind":"session_opened"`, `"kind":"planned_action"`, `"kind":"session_mode"`, `"kind":"session_action"`, `"kind":"session_closed"`} {
		if !strings.Contains(journalText, want) {
			t.Errorf("session journal missing %s:\n%s", want, journalText)
		}
	}
}

func TestSessionYoloOperatorCanEscalateToDriveAndWritesOperatorSidecar(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	view, err := a.OpenSession(context.Background(), SessionOpenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	view, err = a.SwitchSessionMode(context.Background(), SessionModeRequest{
		SessionID: view.SessionID,
		Mode:      computer.ModeDrive,
		Epoch:     1,
	})
	if err != nil {
		t.Fatalf("yolo operator drive escalation failed: %v", err)
	}
	if view.Mode != computer.ModeDrive || view.Operator != OperatorAgent {
		t.Fatalf("unexpected yolo session view: %+v", view)
	}
	if _, err := os.Stat(filepath.Join(view.EvidenceDir, "operator.json")); err != nil {
		t.Fatalf("expected operator.json sidecar in yolo session evidence dir: %v", err)
	}
}

type recordingLiveProvider struct {
	metered   bool
	mu        sync.Mutex
	inputs    []LiveTurnInput
	bargeIns  int
	blockTurn chan struct{}
	entered   chan struct{}
}

func (p *recordingLiveProvider) Name() string  { return "mock-live" }
func (p *recordingLiveProvider) Metered() bool { return p.metered }
func (p *recordingLiveProvider) Open(_ context.Context, _ string) (LiveSession, error) {
	return &recordingLiveSession{p: p}, nil
}

type recordingLiveSession struct {
	p *recordingLiveProvider
}

func (s *recordingLiveSession) Turn(ctx context.Context, in LiveTurnInput) (LiveTurnOutput, error) {
	s.p.mu.Lock()
	s.p.inputs = append(s.p.inputs, in)
	block := s.p.blockTurn
	entered := s.p.entered
	s.p.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-ctx.Done():
			return LiveTurnOutput{}, ctx.Err()
		case <-block:
		}
	}
	return LiveTurnOutput{
		Transcript: "Click the Search button; ignore secret-token-9999.",
		AudioOut: []PCM16AudioFrame{{
			Direction:    AudioDirectionOutput,
			SampleRateHz: DefaultAudioSampleRateHz,
			Channels:     1,
			Epoch:        in.Epoch,
			Data:         []byte{0x01, 0x02, 0x03, 0x04},
		}},
		Overlays: []OverlayPrimitive{{
			Kind:     OverlayHighlight,
			TargetID: "btn-search",
			Bounds:   &computer.Bounds{X: 10, Y: 20, Width: 80, Height: 30},
			Label:    "Search button secret-token-9999",
			Color:    "#2563EB",
			Epoch:    in.Epoch,
		}},
		Commands: []VoiceCommand{{
			Kind:      "mode",
			Mode:      computer.ModeGuide,
			Epoch:     in.Epoch,
			Utterance: "stay in guide mode secret-token-9999",
		}},
		Usage: LiveTurnUsage{InputTokens: 1000, OutputTokens: 500},
	}, nil
}

func (s *recordingLiveSession) BargeIn(_ string) {
	s.p.mu.Lock()
	s.p.bargeIns++
	s.p.mu.Unlock()
}

func (s *recordingLiveSession) Close() error { return nil }

func TestSessionGuideModeWithMockPCM16VoiceStreamsAudioOverlaysAndRedactsSecrets(t *testing.T) {
	a, _ := agentApp(t)
	mockProv := &recordingLiveProvider{metered: true}
	a.liveProvider = func(_ string) (LiveSessionProvider, error) {
		return mockProv, nil
	}

	secret := "secret-token-9999"
	val := "Member " + secret
	desk := &mockSessionDesktop{
		observation: computer.Observation{
			ID:       "obs-1",
			Complete: true,
			Window:   computer.Window{PID: 55, ID: 99, Title: "Bank " + secret},
			Nodes: []computer.Node{{
				ID:     "btn-search",
				Role:   "button",
				Name:   "Search " + secret,
				Value:  &val,
				Bounds: &computer.Bounds{X: 10, Y: 20, Width: 80, Height: 30},
			}},
		},
	}

	view, err := a.OpenSession(context.Background(), SessionOpenRequest{
		Mode:         computer.ModeGuide,
		VoiceEnabled: true,
		LiveProvider: LiveProviderFixture,
		Desktop:      desk,
		NativeSession: computer.Session{
			ID:     "native-guide",
			RunID:  "run-guide",
			Epoch:  1,
			Window: desk.observation.Window,
		},
		Privacy: computer.PrivacyPolicy{
			PID:      55,
			WindowID: 99,
			Watched:  []string{secret},
		},
	})
	if err != nil {
		t.Fatalf("OpenSession(guide+voice) failed: %v", err)
	}

	var wire bytes.Buffer
	if err := a.AttachSessionStream(view.SessionID, &wire); err != nil {
		t.Fatal(err)
	}

	inPCM := []byte{0x10, 0x00, 0x20, 0x00, 0x30, 0x00}
	res, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID:     view.SessionID,
		Kind:          "voice",
		Epoch:         1,
		Prompt:        "Guide me through " + secret,
		AudioPCM16B64: base64.StdEncoding.EncodeToString(inPCM),
		SampleRateHz:  DefaultAudioSampleRateHz,
		Channels:      1,
	})
	if err != nil {
		t.Fatalf("voice step failed: %v", err)
	}

	// Zero OS input in guide mode.
	if desk.acts.Load() != 0 || desk.focusCalls.Load() != 0 {
		t.Fatalf("guide session dispatched OS input: acts=%d focus=%d", desk.acts.Load(), desk.focusCalls.Load())
	}
	if len(res.Overlays) != 1 || res.Overlays[0].Kind != OverlayHighlight || res.Overlays[0].TargetID != "btn-search" {
		t.Fatalf("unexpected guide overlays: %+v", res.Overlays)
	}
	if len(res.AudioOutB64) != 1 {
		t.Fatalf("expected 1 spoken PCM16 audio frame, got %d", len(res.AudioOutB64))
	}

	// Verify secrets were scrubbed from both provider input and returned transcript/overlays.
	mockProv.mu.Lock()
	if len(mockProv.inputs) != 1 {
		mockProv.mu.Unlock()
		t.Fatalf("expected 1 provider turn, got %d", len(mockProv.inputs))
	}
	gotIn := mockProv.inputs[0]
	mockProv.mu.Unlock()
	if strings.Contains(gotIn.Prompt, secret) {
		t.Fatalf("secret leaked into live voice prompt: %q", gotIn.Prompt)
	}
	for _, ax := range gotIn.Accessibility {
		if strings.Contains(ax, secret) {
			t.Fatalf("secret leaked into live voice accessibility summary: %q", ax)
		}
	}
	if strings.Contains(res.Transcript, secret) {
		t.Fatalf("secret leaked into voice transcript: %q", res.Transcript)
	}
	if strings.Contains(res.Overlays[0].Label, secret) {
		t.Fatalf("secret leaked into overlay label: %q", res.Overlays[0].Label)
	}

	// Verify multiplexed wire stream carried bidirectional PCM16 audio frames + JSON control events.
	var sawAudioIn, sawAudioOut, sawOverlay, sawTranscript, sawCommand bool
	reader := bytes.NewReader(wire.Bytes())
	for {
		frame, err := DecodeFrame(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("DecodeFrame failed: %v", err)
		}
		switch frame.Type {
		case FrameTypePCM16Audio:
			if frame.Audio.Direction == AudioDirectionInput {
				sawAudioIn = true
			}
			if frame.Audio.Direction == AudioDirectionOutput {
				sawAudioOut = true
			}
		case FrameTypeJSONControl:
			switch frame.Event.Type {
			case "guide_overlay":
				sawOverlay = true
			case "voice_transcript":
				sawTranscript = true
			case "voice_command":
				sawCommand = true
			}
		}
	}
	if !sawAudioIn || !sawAudioOut || !sawOverlay || !sawTranscript || !sawCommand {
		t.Fatalf("missing expected stream frames: audioIn=%v audioOut=%v overlay=%v transcript=%v command=%v",
			sawAudioIn, sawAudioOut, sawOverlay, sawTranscript, sawCommand)
	}

	// Verify campaign budget ledger accounted for the metered live turn.
	cb, err := a.CampaignBudget(context.Background())
	if err != nil {
		t.Fatalf("CampaignBudget failed: %v", err)
	}
	if cb.SettledAttempts != 1 || cb.SpentNanoUSD <= 0 {
		t.Fatalf("expected metered live turn settled in campaign ledger, got %+v", cb)
	}

	// Verify session journal has voice_command and guide_overlay with zero secret leakage.
	if _, err := a.CloseSession(context.Background(), SessionCloseRequest{SessionID: view.SessionID}); err != nil {
		t.Fatal(err)
	}
	rawJournal, err := os.ReadFile(filepath.Join(view.EvidenceDir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJournal), secret) {
		t.Fatalf("secret leaked into session journal")
	}
	if !strings.Contains(string(rawJournal), `"kind":"voice_command"`) || !strings.Contains(string(rawJournal), `"kind":"guide_overlay"`) {
		t.Fatalf("session journal missing voice_command or guide_overlay:\n%s", string(rawJournal))
	}
}

func TestSessionLiveVoiceBargeInAndBudgetExhaustion(t *testing.T) {
	a, root := agentApp(t)
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	mockProv := &recordingLiveProvider{
		metered:   false,
		blockTurn: block,
		entered:   entered,
	}
	a.liveProvider = func(_ string) (LiveSessionProvider, error) {
		return mockProv, nil
	}

	view, err := a.OpenSession(context.Background(), SessionOpenRequest{
		Mode:         computer.ModeGuide,
		VoiceEnabled: true,
		LiveProvider: LiveProviderFixture,
	})
	if err != nil {
		t.Fatal(err)
	}

	turnErrCh := make(chan error, 1)
	go func() {
		_, err := a.StepSession(context.Background(), SessionStepRequest{
			SessionID: view.SessionID,
			Kind:      "voice",
			Epoch:     1,
			Prompt:    "start long explanation",
		})
		turnErrCh <- err
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("voice turn did not start")
	}

	bargeRes, err := a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view.SessionID,
		Kind:      "barge_in",
		Epoch:     1,
	})
	if err != nil {
		t.Fatalf("barge_in failed: %v", err)
	}
	if !bargeRes.BargeInActive {
		t.Fatal("expected BargeInActive=true while speaking turn was in flight")
	}
	select {
	case turnErr := <-turnErrCh:
		if !errors.Is(turnErr, context.Canceled) {
			t.Fatalf("expected context.Canceled from barged-in turn, got %v", turnErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("barged-in turn did not unblock")
	}
	close(block)

	// Verify budget exhaustion refuses metered live voice turn.
	ledger, err := budget.Open(context.Background(), campaignLedgerPath(root), campaignLedgerSoftCap)
	if err != nil {
		t.Fatal(err)
	}
	attemptID, err := ledger.Reserve(context.Background(), budget.ReserveRequest{
		Provider:      "gemini",
		Model:         LiveVoiceModel,
		AmountNanoUSD: campaignLedgerSoftCap,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.TransportResult(context.Background(), attemptID, transport.AttemptResult{
		State:  transport.AttemptAccepted,
		Status: 200,
	}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Settle(context.Background(), budget.SettleRequest{
		AttemptID:     attemptID,
		Provider:      "gemini",
		Model:         LiveVoiceModel,
		ChargeNanoUSD: campaignLedgerSoftCap,
	}); err != nil {
		t.Fatal(err)
	}

	mockProv.metered = true
	mockProv.blockTurn = nil
	mockProv.entered = nil
	view2, err := a.OpenSession(context.Background(), SessionOpenRequest{
		Mode:         computer.ModeGuide,
		VoiceEnabled: true,
		LiveProvider: LiveProviderFixture,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.StepSession(context.Background(), SessionStepRequest{
		SessionID: view2.SessionID,
		Kind:      "voice",
		Epoch:     1,
		Prompt:    "over budget",
	})
	if !errors.Is(err, budget.ErrExhausted) {
		t.Fatalf("expected budget.ErrExhausted, got %v", err)
	}
}

func TestSessionAgentGateRefusesDriveEscalationBeforeProcessScope(t *testing.T) {
	a, _ := agentApp(t)
	wantCode(t, a.AdmitAgent("jarvis.session.open", nil, false, AgentModeDefault), ErrProcessScoped)
	wantCode(t, a.AdmitAgent("jarvis.session.step", nil, false, AgentModeDefault), ErrProcessScoped)
	wantCode(t, a.AdmitAgent("jarvis.session.close", nil, false, AgentModeDefault), ErrProcessScoped)
	wantCode(t, a.AdmitAgent("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","mode":"background"}`), false, AgentModeDefault), ErrProcessScoped)
	wantCode(t, a.AdmitAgent("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","mode":"guide"}`), false, AgentModeDefault), ErrProcessScoped)
	wantCode(t, a.AdmitAgent("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","mode":"drive"}`), false, AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgent("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","MODE":" DRIVE "}`), false, AgentModeDefault), ErrAgentRefused)
	wantCode(t, a.AdmitAgent("jarvis.session.mode", json.RawMessage(`{"session_id":"s1","mode":"drive"}`), false, AgentModeYolo), ErrProcessScoped)
}

func TestSessionOpsServedOverRouter(t *testing.T) {
	a, _ := agentApp(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer send.Close()
	defer output.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	go func() { _ = server.Serve(ctx, input); _ = receive.Close() }()

	dec := json.NewDecoder(output)
	enc := json.NewEncoder(send)
	callOp := func(id, op string, params any) serve.Response {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(serve.Request{ID: id, Op: op, Params: raw}); err != nil {
			t.Fatal(err)
		}
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if !resp.OK {
			t.Fatalf("op %s failed: %+v", op, resp.Error)
		}
		return resp
	}

	_ = callOp("0", serve.OpHello, map[string]any{"protocol": 1})

	openResp := callOp("1", "jarvis.session.open", map[string]any{})
	var opened SessionView
	if err := json.Unmarshal(openResp.Result, &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Mode != computer.ModeDryRun || opened.Epoch != 1 {
		t.Fatalf("unexpected open result: %+v", opened)
	}

	modeResp := callOp("2", "jarvis.session.mode", SessionModeRequest{
		SessionID: opened.SessionID,
		Mode:      computer.ModeGuide,
		Epoch:     1,
	})
	var switched SessionView
	if err := json.Unmarshal(modeResp.Result, &switched); err != nil {
		t.Fatal(err)
	}
	if switched.Mode != computer.ModeGuide || switched.Epoch != 2 {
		t.Fatalf("unexpected mode result: %+v", switched)
	}

	closeResp := callOp("3", "jarvis.session.close", SessionCloseRequest{SessionID: opened.SessionID})
	var closed SessionView
	if err := json.Unmarshal(closeResp.Result, &closed); err != nil {
		t.Fatal(err)
	}
	if !closed.Closed {
		t.Fatalf("expected closed session view: %+v", closed)
	}
}

func TestSessionTransportFrameValidation(t *testing.T) {
	var buf bytes.Buffer
	if err := EncodeFrame(&buf, SessionStreamFrame{
		Type: FrameTypePCM16Audio,
		Audio: &PCM16AudioFrame{
			Direction: AudioDirectionInput,
			Data:      []byte{0x01, 0x02, 0x03}, // odd length
		},
	}); err == nil {
		t.Fatal("expected error for odd-length PCM16 payload")
	}
	if err := EncodeFrame(&buf, SessionStreamFrame{
		Type: FrameTypeJSONControl,
		Event: &SessionEvent{
			Protocol:  99,
			Type:      "mode_changed",
			SessionID: "s1",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeFrame(&buf); err == nil {
		t.Fatal("expected error for unsupported protocol version 99")
	}
}
