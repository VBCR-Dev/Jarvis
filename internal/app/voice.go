package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/voice"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// VoiceStartRequest configures an opt-in Gemini Live voice session on the host.
type VoiceStartRequest struct {
	Endpoint          string `json:"endpoint,omitempty"`
	Model             string `json:"model,omitempty"`
	SystemInstruction string `json:"system_instruction,omitempty"`
	VoiceName         string `json:"voice_name,omitempty"`
	ResumptionHandle  string `json:"resumption_handle,omitempty"`
	FrameFPS          int    `json:"frame_fps,omitempty"`
}

// VoiceTranscribeRequest transcribes base64-encoded PCM16LE audio using either
// a keyless loopback OpenAI-compatible STT endpoint or an isolated local speech
// worker subprocess.
type VoiceTranscribeRequest struct {
	PCMBase64   string   `json:"pcm_base64"`
	SampleRate  int      `json:"sample_rate,omitempty"`
	LoopbackURL string   `json:"loopback_url,omitempty"`
	Model       string   `json:"model,omitempty"`
	Language    string   `json:"language,omitempty"`
	WorkerCmd   string   `json:"worker_cmd,omitempty"`
	WorkerArgs  []string `json:"worker_args,omitempty"`
}

// VoiceTranscribeResult is the redacted transcription returned by local STT.
type VoiceTranscribeResult struct {
	Text string `json:"text"`
}

// VoiceStatus reports the live voice session state in memory.
type VoiceStatus struct {
	Active           bool            `json:"active"`
	Generation       uint64          `json:"generation,omitempty"`
	TurnState        voice.TurnState `json:"turn_state,omitempty"`
	ResumptionHandle string          `json:"resumption_handle,omitempty"`
	LastTranscript   string          `json:"last_transcript,omitempty"`
	LastError        string          `json:"last_error,omitempty"`
	MeteredNanoUSD   int64           `json:"metered_nano_usd,omitempty"`
}

type voiceState struct {
	mu               sync.Mutex
	active           bool
	runner           *voice.LiveRunner
	session          voice.LiveSession
	cancel           context.CancelFunc
	done             chan struct{}
	resumptionHandle string
	lastTranscript   string
	lastError        string
	meteredNanoUSD   int64
}

func (a *App) configureVoice(r *serve.Router) error {
	if err := r.Register("jarvis.voice.start", handler(func(ctx context.Context, p VoiceStartRequest) (VoiceStatus, error) {
		return a.StartVoice(ctx, p)
	})); err != nil {
		return err
	}
	if err := r.Register("jarvis.voice.stop", handler(func(_ context.Context, _ empty) (VoiceStatus, error) {
		return a.StopVoice(), nil
	})); err != nil {
		return err
	}
	if err := r.Register("jarvis.voice.status", handler(func(_ context.Context, _ empty) (VoiceStatus, error) {
		return a.VoiceStatus(), nil
	})); err != nil {
		return err
	}
	return r.Register("jarvis.voice.transcribe", handler(func(ctx context.Context, p VoiceTranscribeRequest) (VoiceTranscribeResult, error) {
		text, err := a.TranscribeLocal(ctx, p)
		return VoiceTranscribeResult{Text: text}, err
	}))
}

// scrubVoiceText redacts any resolved credentials and watched sensitive values
// from voice transcripts and error strings.
func (a *App) scrubVoiceText(text string, watched []string) string {
	scrubber := credentials.NewScrubber()
	if a.credentials != nil {
		scrubber.WatchAll(a.credentials)
	}
	return redactWatched(scrubber.Clean(text), watched)
}

// AdmitVoiceOp enforces Jarvis's default-deny host-plane classification and
// OpHumanOnly boundaries for actions triggered by a voice session. Voice input
// never bypasses OpHumanOnly approval gates.
func (a *App) AdmitVoiceOp(op string, params json.RawMessage) *serve.Error {
	return a.AdmitAgent(op, params, false, AgentModeDefault)
}

// StartVoice opens an opt-in Gemini Live voice session, metering audio/video
// token usage against the campaign ledger and scrubbing credentials.
func (a *App) StartVoice(ctx context.Context, req VoiceStartRequest) (VoiceStatus, error) {
	if err := a.ctx.Err(); err != nil {
		return VoiceStatus{}, err
	}
	secret, err := a.credentials.Resolve("gemini")
	if err != nil {
		return VoiceStatus{}, errors.New("Gemini credential unavailable; enter it locally in the workbench or set GEMINI_API_KEY for this process")
	}
	apiKey, err := secret.Reveal()
	if err != nil {
		return VoiceStatus{}, fmt.Errorf("resolve gemini credential: %w", err)
	}

	frameInterval := voice.DefaultFrameCapInterval
	if req.FrameFPS > 1 {
		// Enforce <= 1 fps cap per Gemini Live contract.
		frameInterval = voice.DefaultFrameCapInterval
	}

	model := req.Model
	if model == "" {
		model = voice.DefaultGeminiLiveModel
	}
	clean := func(text string) string {
		return a.scrubVoiceText(text, nil)
	}

	session := voice.NewGeminiLiveSession(voice.GeminiLiveConfig{
		Endpoint:          req.Endpoint,
		Model:             model,
		APIKey:            apiKey,
		SystemInstruction: req.SystemInstruction,
		VoiceName:         req.VoiceName,
		ResumptionHandle:  req.ResumptionHandle,
		FrameCapInterval:  frameInterval,
		Scrubber:          clean,
	})
	if err := session.Connect(ctx); err != nil {
		return VoiceStatus{}, errors.New(clean(err.Error()))
	}

	ledger, ledgerErr := openCampaignLedger(ctx, a.cfg.Root)

	a.voice.mu.Lock()
	if a.voice.active {
		a.voice.mu.Unlock()
		_ = session.Close()
		return VoiceStatus{}, errors.New("a live voice session is already active")
	}
	runCtx, cancel := context.WithCancel(a.ctx)
	done := make(chan struct{})

	runner := voice.NewLiveRunner(voice.LiveRunnerConfig{
		Session:       session,
		FrameInterval: frameInterval,
		OnUsage: func(uCtx context.Context, u voice.LiveUsage) error {
			if ledgerErr != nil || ledger == nil {
				return nil
			}
			liveUsage := LiveMediaUsage{
				TextInputTokens:   u.TextInputTokens,
				TextOutputTokens:  u.TextOutputTokens,
				AudioInputTokens:  u.AudioInputTokens,
				AudioOutputTokens: u.AudioOutputTokens,
				VideoInputTokens:  u.VideoInputTokens,
			}
			// Fallback to aggregate prompt/response counts when modality breakdown is absent.
			if liveUsage.TextInputTokens == 0 && liveUsage.AudioInputTokens == 0 && liveUsage.VideoInputTokens == 0 && u.PromptTokens > 0 {
				liveUsage.TextInputTokens = u.PromptTokens
			}
			if liveUsage.TextOutputTokens == 0 && liveUsage.AudioOutputTokens == 0 && u.ResponseTokens > 0 {
				liveUsage.TextOutputTokens = u.ResponseTokens
			}
			charge, err := RecordLiveUsage(uCtx, ledger, model, session.ResumptionHandle(), liveUsage)
			if err == nil && charge > 0 {
				a.voice.mu.Lock()
				a.voice.meteredNanoUSD += charge
				a.voice.mu.Unlock()
			}
			return err
		},
		OnToolCall: func(_ context.Context, call voice.ToolCall) (map[string]any, error) {
			if refusal := a.AdmitVoiceOp(call.Name, call.Args); refusal != nil {
				return nil, fmt.Errorf("%s: %s", refusal.Code, refusal.Message)
			}
			return nil, fmt.Errorf("voice tool %q requires host dispatch", call.Name)
		},
		OnNotify: func(n voice.RunnerNotification) {
			a.voice.mu.Lock()
			defer a.voice.mu.Unlock()
			if h := session.ResumptionHandle(); h != "" {
				a.voice.resumptionHandle = h
			}
			if n.Text != "" {
				a.voice.lastTranscript = clean(n.Text)
			}
			if n.Err != nil {
				a.voice.lastError = clean(n.Err.Error())
			}
		},
	})

	a.voice.active = true
	a.voice.runner = runner
	a.voice.session = session
	a.voice.cancel = cancel
	a.voice.done = done
	a.voice.resumptionHandle = req.ResumptionHandle
	a.voice.lastError = ""
	a.voice.mu.Unlock()

	go func() {
		defer close(done)
		err := runner.Run(runCtx)
		a.voice.mu.Lock()
		if h := session.ResumptionHandle(); h != "" {
			a.voice.resumptionHandle = h
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			a.voice.lastError = clean(err.Error())
		}
		a.voice.active = false
		a.voice.runner = nil
		a.voice.session = nil
		a.voice.cancel = nil
		a.voice.mu.Unlock()
	}()

	return a.VoiceStatus(), nil
}

// StopVoice atomically tears down the active live voice session and waits for
// all audio, frame, and event goroutines to exit.
func (a *App) StopVoice() VoiceStatus {
	a.voice.mu.Lock()
	cancel := a.voice.cancel
	runner := a.voice.runner
	done := a.voice.done
	a.voice.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if runner != nil {
		runner.Stop()
	}
	if done != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
	return a.VoiceStatus()
}

// VoiceStatus returns a snapshot of the current live voice session state.
func (a *App) VoiceStatus() VoiceStatus {
	a.voice.mu.Lock()
	defer a.voice.mu.Unlock()
	st := VoiceStatus{
		Active:           a.voice.active,
		ResumptionHandle: a.voice.resumptionHandle,
		LastTranscript:   a.voice.lastTranscript,
		LastError:        a.voice.lastError,
		MeteredNanoUSD:   a.voice.meteredNanoUSD,
	}
	if a.voice.runner != nil {
		st.Generation = a.voice.runner.Generation()
		st.TurnState = a.voice.runner.TurnState()
	}
	return st
}

// TranscribeLocal transcribes PCM16LE audio locally using either a keyless
// loopback OpenAI-compatible STT server or an isolated local speech worker.
func (a *App) TranscribeLocal(ctx context.Context, req VoiceTranscribeRequest) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if strings.TrimSpace(req.PCMBase64) == "" {
		return "", errors.New("pcm_base64 is required")
	}
	pcm, err := base64.StdEncoding.DecodeString(req.PCMBase64)
	if err != nil {
		return "", fmt.Errorf("invalid pcm_base64: %w", err)
	}
	rate := req.SampleRate
	if rate <= 0 {
		rate = voice.TargetSampleRate
	}

	var transcriber voice.Transcriber
	switch {
	case strings.TrimSpace(req.WorkerCmd) != "":
		w, err := voice.NewSubprocessTranscriber(voice.SubprocessSTTConfig{
			Command: req.WorkerCmd,
			Args:    req.WorkerArgs,
		})
		if err != nil {
			return "", err
		}
		defer w.Close()
		transcriber = w
	case strings.TrimSpace(req.LoopbackURL) != "":
		l, err := voice.NewLoopbackSTT(voice.LoopbackSTTConfig{
			BaseURL:  req.LoopbackURL,
			Model:    req.Model,
			Language: req.Language,
		})
		if err != nil {
			return "", err
		}
		transcriber = l
	default:
		return "", errors.New("either loopback_url or worker_cmd is required for local STT")
	}

	text, err := transcriber.Transcribe(ctx, pcm, rate)
	if err != nil {
		return "", errors.New(a.scrubVoiceText(err.Error(), nil))
	}
	return a.scrubVoiceText(text, nil), nil
}
