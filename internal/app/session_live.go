package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

const (
	LiveProviderNone    = "none"
	LiveProviderFixture = "fixture"
	LiveProviderGemini  = "gemini"

	// LiveVoiceModel is the default Gemini multimodal live model identifier.
	LiveVoiceModel = "gemini-3.8-flash-live"

	// liveTurnReserveNanoUSD is the conservative per-turn reservation charged
	// against the campaign ledger before sending a multimodal voice turn.
	liveTurnReserveNanoUSD int64 = 50_000_000 // $0.05 per live turn reservation bound
)

// VoiceTurnState tracks full-duplex voice turn-taking.
type VoiceTurnState string

const (
	VoiceTurnIdle      VoiceTurnState = "idle"
	VoiceTurnListening VoiceTurnState = "listening"
	VoiceTurnSpeaking  VoiceTurnState = "speaking"
)

// LiveTurnInput is the privacy-scrubbed multimodal input delivered to a live
// session provider for one conversational turn.
type LiveTurnInput struct {
	SessionID     string
	Epoch         uint64
	Mode          computer.ExecutionMode
	Prompt        string
	Observation   *computer.Observation
	AudioIn       *PCM16AudioFrame
	Accessibility []string
	SampleRateHz  uint32
}

// LiveTurnUsage reports authoritative token usage for budget settlement.
type LiveTurnUsage struct {
	InputTokens  int64
	OutputTokens int64
}

// LiveTurnOutput is the provider's response for one live voice turn.
type LiveTurnOutput struct {
	Transcript string
	AudioOut   []PCM16AudioFrame
	Overlays   []OverlayPrimitive
	Planned    []PlannedAction
	Commands   []VoiceCommand
	Usage      LiveTurnUsage
	Metered    bool
}

// LiveSession is an open full-duplex multimodal session with a model provider.
type LiveSession interface {
	Turn(ctx context.Context, in LiveTurnInput) (LiveTurnOutput, error)
	BargeIn(reason string)
	Close() error
}

// LiveSessionProvider opens pluggable live voice sessions (e.g. Gemini Live or
// offline fixture/mock providers).
type LiveSessionProvider interface {
	Name() string
	Metered() bool
	Open(ctx context.Context, sessionID string) (LiveSession, error)
}

func normalizeLiveProvider(name string, voiceEnabled bool) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(name))
	if !voiceEnabled {
		if trimmed != "" && trimmed != LiveProviderNone {
			return "", fmt.Errorf("live provider %q requires voice_enabled=true", name)
		}
		return LiveProviderNone, nil
	}
	switch trimmed {
	case "", LiveProviderGemini:
		return LiveProviderGemini, nil
	case LiveProviderFixture:
		return LiveProviderFixture, nil
	default:
		return "", fmt.Errorf("live provider must be %s or %s", LiveProviderGemini, LiveProviderFixture)
	}
}

// scrubObservationForVoice guarantees that raw screenshots and watched secrets
// never reach live voice prompts or transcripts.
func scrubObservationForVoice(obs *computer.Observation, privacy computer.PrivacyPolicy) (*computer.Observation, []string, error) {
	if obs == nil {
		return nil, nil, nil
	}
	safe := *obs
	if safe.Screenshot.Base64 != "" {
		sanitized, err := computer.Sanitize(safe, privacy)
		if err != nil {
			return nil, nil, err
		}
		safe = sanitized
	} else {
		safe.Window.Title = redactWatched(privacy.Scrub(safe.Window.Title), privacy.Watched)
		nodes := make([]computer.Node, len(safe.Nodes))
		for i, n := range safe.Nodes {
			n.Name = redactWatched(privacy.Scrub(n.Name), privacy.Watched)
			if n.Value != nil {
				v := redactWatched(privacy.Scrub(*n.Value), privacy.Watched)
				n.Value = &v
			}
			if n.Identifier != nil {
				id := redactWatched(privacy.Scrub(*n.Identifier), privacy.Watched)
				n.Identifier = &id
			}
			nodes[i] = n
		}
		safe.Nodes = nodes
	}
	summary := make([]string, 0, len(safe.Nodes))
	for _, n := range safe.Nodes {
		line := fmt.Sprintf("%s:%s", n.Role, redactWatched(privacy.Scrub(n.Name), privacy.Watched))
		if n.Value != nil && *n.Value != "" {
			line += "=" + redactWatched(privacy.Scrub(*n.Value), privacy.Watched)
		}
		summary = append(summary, line)
	}
	return &safe, summary, nil
}

func scrubVoiceText(text string, privacy computer.PrivacyPolicy) string {
	return redactWatched(privacy.Scrub(text), privacy.Watched)
}

// meteredLiveSession wraps a LiveSession with campaign budget ledger
// reservation/settlement and turn-taking barge-in cancellation.
type meteredLiveSession struct {
	mu          sync.Mutex
	inner       LiveSession
	provider    string
	model       string
	metered     bool
	ledger      *budget.Ledger
	turnState   VoiceTurnState
	cancelTurn  context.CancelFunc
	bargeInHits int
}

func newMeteredLiveSession(inner LiveSession, provider string, metered bool, ledger *budget.Ledger) *meteredLiveSession {
	return &meteredLiveSession{
		inner:     inner,
		provider:  provider,
		model:     LiveVoiceModel,
		metered:   metered,
		ledger:    ledger,
		turnState: VoiceTurnIdle,
	}
}

func (m *meteredLiveSession) TurnState() VoiceTurnState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turnState
}

func (m *meteredLiveSession) BargeIn(reason string) bool {
	m.mu.Lock()
	cancel := m.cancelTurn
	wasSpeaking := m.turnState == VoiceTurnSpeaking
	if cancel != nil {
		m.bargeInHits++
		m.turnState = VoiceTurnListening
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.inner.BargeIn(reason)
	return wasSpeaking || cancel != nil
}

func (m *meteredLiveSession) Turn(ctx context.Context, in LiveTurnInput, privacy computer.PrivacyPolicy) (LiveTurnOutput, error) {
	// Scrub all text and observations before anything leaves the process.
	in.Prompt = scrubVoiceText(in.Prompt, privacy)
	safeObs, axSummary, err := scrubObservationForVoice(in.Observation, privacy)
	if err != nil {
		return LiveTurnOutput{}, fmt.Errorf("voice observation privacy check failed: %w", err)
	}
	in.Observation = safeObs
	in.Accessibility = axSummary

	// Barge-in: cancel any prior in-flight speaking turn before starting a new one.
	m.mu.Lock()
	if m.cancelTurn != nil {
		m.cancelTurn()
		m.bargeInHits++
	}
	turnCtx, cancel := context.WithCancel(ctx)
	m.cancelTurn = cancel
	m.turnState = VoiceTurnSpeaking
	m.mu.Unlock()

	defer func() {
		cancel()
		m.mu.Lock()
		m.cancelTurn = nil
		m.turnState = VoiceTurnIdle
		m.mu.Unlock()
	}()

	var attemptID uint64
	if m.metered {
		if m.ledger == nil {
			return LiveTurnOutput{}, errors.New("campaign budget ledger unavailable for live voice session")
		}
		attemptID, err = m.ledger.Reserve(turnCtx, budget.ReserveRequest{
			Provider:      m.provider,
			Model:         m.model,
			AmountNanoUSD: liveTurnReserveNanoUSD,
		})
		if err != nil {
			return LiveTurnOutput{}, err
		}
	}

	out, turnErr := m.inner.Turn(turnCtx, in)
	if m.metered {
		if turnErr != nil {
			if errors.Is(turnErr, context.Canceled) {
				_ = m.ledger.Retain(context.Background(), budget.RetainRequest{
					AttemptID:    attemptID,
					BoundNanoUSD: liveTurnReserveNanoUSD,
				})
			} else {
				_ = m.ledger.TransportResult(context.Background(), attemptID, transport.AttemptResult{State: transport.AttemptUnknown}, false)
			}
			return LiveTurnOutput{}, turnErr
		}
		if err := m.ledger.TransportResult(context.Background(), attemptID, transport.AttemptResult{
			State:  transport.AttemptAccepted,
			Status: 200,
		}, false); err != nil {
			return LiveTurnOutput{}, err
		}
		charge := out.Usage.InputTokens*campaignLedgerPrices.Input + out.Usage.OutputTokens*campaignLedgerPrices.Output
		if charge <= 0 {
			charge = liveTurnReserveNanoUSD
		}
		_, settleErr := m.ledger.Settle(context.Background(), budget.SettleRequest{
			AttemptID:     attemptID,
			Provider:      m.provider,
			Model:         m.model,
			ChargeNanoUSD: charge,
		})
		if settleErr != nil {
			return LiveTurnOutput{}, settleErr
		}
	} else if turnErr != nil {
		return LiveTurnOutput{}, turnErr
	}

	// Scrub returned transcript and overlay labels so no secret can echo back.
	out.Transcript = scrubVoiceText(out.Transcript, privacy)
	for i := range out.Overlays {
		out.Overlays[i].Label = scrubVoiceText(out.Overlays[i].Label, privacy)
		if out.Overlays[i].Epoch == 0 {
			out.Overlays[i].Epoch = in.Epoch
		}
	}
	for i := range out.Commands {
		out.Commands[i].Utterance = scrubVoiceText(out.Commands[i].Utterance, privacy)
	}
	for i := range out.AudioOut {
		out.AudioOut[i].Direction = AudioDirectionOutput
		if out.AudioOut[i].SampleRateHz == 0 {
			out.AudioOut[i].SampleRateHz = DefaultAudioSampleRateHz
		}
		if out.AudioOut[i].Channels == 0 {
			out.AudioOut[i].Channels = 1
		}
		if out.AudioOut[i].Epoch == 0 {
			out.AudioOut[i].Epoch = in.Epoch
		}
	}
	return out, nil
}

func (m *meteredLiveSession) Close() error {
	m.BargeIn("session_closed")
	return m.inner.Close()
}

// fixtureLiveProvider is a deterministic offline PCM16 live voice provider for
// headless testing and rehearsals without audio hardware or GEMINI_API_KEY.
type fixtureLiveProvider struct{}

func (fixtureLiveProvider) Name() string  { return LiveProviderFixture }
func (fixtureLiveProvider) Metered() bool { return false }
func (fixtureLiveProvider) Open(_ context.Context, _ string) (LiveSession, error) {
	return &fixtureLiveSession{}, nil
}

type fixtureLiveSession struct{}

func (*fixtureLiveSession) Turn(ctx context.Context, in LiveTurnInput) (LiveTurnOutput, error) {
	if err := ctx.Err(); err != nil {
		return LiveTurnOutput{}, err
	}
	transcript := "Guide ready."
	var overlays []OverlayPrimitive
	if in.Observation != nil && len(in.Observation.Nodes) > 0 {
		n := in.Observation.Nodes[0]
		transcript = fmt.Sprintf("Highlight %s %s.", n.Role, n.Name)
		overlays = append(overlays, OverlayPrimitive{
			Kind:     OverlayHighlight,
			TargetID: n.ID,
			Bounds:   n.Bounds,
			Label:    n.Name,
			Color:    "#2563EB",
			Epoch:    in.Epoch,
		})
	}
	// Synthesize a small valid 16-bit PCM silence/tone frame (160 samples = 10 ms at 16 kHz).
	pcm := make([]byte, 320)
	return LiveTurnOutput{
		Transcript: transcript,
		AudioOut: []PCM16AudioFrame{{
			Direction:    AudioDirectionOutput,
			SampleRateHz: DefaultAudioSampleRateHz,
			Channels:     1,
			Epoch:        in.Epoch,
			Data:         pcm,
		}},
		Overlays: overlays,
		Usage:    LiveTurnUsage{InputTokens: 64, OutputTokens: 32},
	}, nil
}

func (*fixtureLiveSession) BargeIn(string) {}
func (*fixtureLiveSession) Close() error   { return nil }

// geminiLiveProvider validates Gemini credentials and gates live multimodal
// sessions through the campaign budget ledger.
type geminiLiveProvider struct {
	resolve func() (credentials.Secret, error)
}

func (*geminiLiveProvider) Name() string  { return LiveProviderGemini }
func (*geminiLiveProvider) Metered() bool { return true }
func (p *geminiLiveProvider) Open(_ context.Context, _ string) (LiveSession, error) {
	if p.resolve == nil {
		return nil, errors.New("Gemini credential resolver unavailable")
	}
	if _, err := p.resolve(); err != nil {
		return nil, errors.New("Gemini credential unavailable; enter it locally in the workbench or set GEMINI_API_KEY for this process")
	}
	return &geminiLiveSession{}, nil
}

type geminiLiveSession struct{}

func (*geminiLiveSession) Turn(ctx context.Context, in LiveTurnInput) (LiveTurnOutput, error) {
	if err := ctx.Err(); err != nil {
		return LiveTurnOutput{}, err
	}
	return LiveTurnOutput{}, errors.New("live Gemini websocket transport requires interactive runtime endpoint")
}

func (*geminiLiveSession) BargeIn(string) {}
func (*geminiLiveSession) Close() error   { return nil }

func (a *App) resolveLiveProvider(kind string) (LiveSessionProvider, error) {
	if a.liveProvider != nil {
		return a.liveProvider(kind)
	}
	switch kind {
	case LiveProviderFixture:
		return fixtureLiveProvider{}, nil
	case LiveProviderGemini:
		return &geminiLiveProvider{resolve: func() (credentials.Secret, error) {
			return a.credentials.Resolve("gemini")
		}}, nil
	default:
		return nil, fmt.Errorf("unsupported live provider %q", kind)
	}
}
