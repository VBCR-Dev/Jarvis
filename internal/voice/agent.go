package voice

import (
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// TranscriptAction classifies an incoming user speech transcript relative to
// ongoing agent speech output.
type TranscriptAction string

const (
	TranscriptActionNormal  TranscriptAction = "NORMAL"
	TranscriptActionEcho    TranscriptAction = "HEARD_ECHO"
	TranscriptActionStop    TranscriptAction = "HEARD_STOP"
	TranscriptActionBargeIn TranscriptAction = "BARGED_IN"
)

// TurnState represents the lifecycle state of a voice-driven turn.
type TurnState string

const (
	TurnStateRunning      TurnState = "running"
	TurnStateCompleted    TurnState = "completed"
	TurnStateNeedsInput   TurnState = "needs_input"
	TurnStateInterrupted  TurnState = "interrupted"
	TurnStateDisconnected TurnState = "disconnected"
)

// ErrRunnerStarted is returned by Run on a runner that already ran or was
// stopped; a runner drives one session once.
var ErrRunnerStarted = errors.New("live runner already ran or was stopped")

// maxTurnText bounds the agent speech remembered for echo suppression and turn
// handoff, so a peer that never completes a turn cannot grow it without limit.
const maxTurnText = 16 << 10

// appendTail joins text to s and keeps the last maxTurnText bytes.
func appendTail(s, text string) string {
	if s != "" {
		s += " "
	}
	s += text
	if len(s) > maxTurnText {
		s = strings.ToValidUTF8(s[len(s)-maxTurnText:], "")
	}
	return s
}

// DefaultStopWords are spoken commands that immediately halt the agent's local
// audio output. They do not cancel a desktop run: that stays with the run's own
// controls.
var DefaultStopWords = []string{
	"stop",
	"cancel",
	"abort",
	"halt",
	"be quiet",
	"shut up",
	"never mind",
	"nevermind",
}

// BargeInGuard tracks recent agent speech output and classifies incoming user
// transcripts to suppress speaker echo while allowing immediate stop words and
// barge-in interruptions.
type BargeInGuard struct {
	mu           sync.Mutex
	speaking     bool
	recentOutput string
	stopWords    []string
}

// NewBargeInGuard creates a BargeInGuard with DefaultStopWords.
func NewBargeInGuard(stopWords ...string) *BargeInGuard {
	words := DefaultStopWords
	if len(stopWords) > 0 {
		words = stopWords
	}
	return &BargeInGuard{stopWords: words}
}

// RecordAgentOutput records text spoken by the agent during the current turn.
func (g *BargeInGuard) RecordAgentOutput(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.speaking = true
	g.recentOutput = appendTail(g.recentOutput, text)
}

// SetSpeaking updates whether audio playback is currently active.
func (g *BargeInGuard) SetSpeaking(speaking bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.speaking = speaking
	if !speaking {
		g.recentOutput = ""
	}
}

// IsSpeaking reports whether the agent is currently speaking.
func (g *BargeInGuard) IsSpeaking() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.speaking
}

// Classify evaluates an incoming user transcript and decides whether it is
// a spoken stop word (HEARD_STOP), speaker echo (HEARD_ECHO), a user barge-in
// (BARGED_IN), or normal input (NORMAL).
func (g *BargeInGuard) Classify(transcript string) TranscriptAction {
	norm := normalizeSpeech(transcript)
	if norm == "" {
		return TranscriptActionEcho
	}
	g.mu.Lock()
	speaking := g.speaking
	spoken := normalizeSpeech(g.recentOutput)
	stopWords := g.stopWords
	g.mu.Unlock()

	if matchesStopWord(norm, stopWords) {
		return TranscriptActionStop
	}
	if !speaking {
		return TranscriptActionNormal
	}
	if isEcho(norm, spoken) {
		return TranscriptActionEcho
	}
	return TranscriptActionBargeIn
}

func normalizeSpeech(s string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func matchesStopWord(norm string, stopWords []string) bool {
	padded := " " + norm + " "
	for _, w := range stopWords {
		nw := normalizeSpeech(w)
		if nw == "" {
			continue
		}
		if norm == nw || strings.Contains(padded, " "+nw+" ") {
			return true
		}
	}
	return false
}

func isEcho(heard, spoken string) bool {
	if spoken == "" {
		return false
	}
	if strings.Contains(spoken, heard) {
		return true
	}
	heardTokens := strings.Fields(heard)
	if len(heardTokens) == 0 {
		return true
	}
	spokenSet := make(map[string]struct{})
	for _, tok := range strings.Fields(spoken) {
		spokenSet[tok] = struct{}{}
	}
	matched := 0
	for _, tok := range heardTokens {
		if _, ok := spokenSet[tok]; ok {
			matched++
		}
	}
	// If >= 75% of heard words appear in what the agent just spoke, treat as echo.
	return float64(matched)/float64(len(heardTokens)) >= 0.75
}

// IsClarifyingQuestionOnly reports whether a completed turn asked a clarifying
// question without executing any actions, indicating the turn should hand off
// cleanly to the operator in the `needs_input` state instead of looping.
func IsClarifyingQuestionOnly(responseText string, executedActions int) bool {
	if executedActions > 0 {
		return false
	}
	trimmed := strings.TrimSpace(responseText)
	if trimmed == "" {
		return false
	}
	if strings.HasSuffix(trimmed, "?") {
		return true
	}
	// Also catch questions followed by closing punctuation/quotes or short trailing clause.
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		line = strings.TrimRight(line, `"'”’.)]`)
		return strings.HasSuffix(line, "?")
	}
	return false
}

// AudioSource supplies raw PCM16LE audio chunks to a LiveRunner.
type AudioSource interface {
	// NextChunk blocks until the next PCM16LE chunk is available or ctx is done.
	// Returning io.EOF stops the audio pump cleanly without error.
	NextChunk(ctx context.Context) (pcm []byte, sampleRate int, err error)
}

// FrameSource supplies screen frames to a LiveRunner. Returning io.EOF stops
// the frame pump cleanly.
type FrameSource interface {
	NextFrame(ctx context.Context) (data []byte, mimeType string, err error)
}

// RunnerNotification is emitted by LiveRunner to its consumer. Every
// notification is tagged with its monotonic session generation so stale events
// from a disconnected session are suppressed.
type RunnerNotification struct {
	Generation uint64
	Kind       string
	TurnState  TurnState
	Action     TranscriptAction
	Text       string
	Audio      []byte
	Usage      *LiveUsage
	Err        error
}

// LiveRunnerConfig configures a LiveRunner that coordinates audio capture,
// frame pumping, event dispatch, barge-in handling, tool execution, and atomic
// disconnect teardown.
type LiveRunnerConfig struct {
	Session       LiveSession
	AudioSource   AudioSource
	FrameSource   FrameSource
	FrameInterval time.Duration
	BargeIn       *BargeInGuard
	// OnToolCall executes a live tool call (enforcing Jarvis OpHumanOnly gates).
	OnToolCall func(ctx context.Context, call ToolCall) (map[string]any, error)
	// OnUsage records live audio/video token usage against the campaign ledger.
	// An error ends the session: spend that cannot be recorded must not go on.
	OnUsage func(ctx context.Context, usage LiveUsage) error
	// OnCancelOutput stops local audio playback immediately on barge-in or stop.
	OnCancelOutput func()
	// OnNotify receives lifecycle, transcript, audio, and handoff notifications.
	OnNotify func(RunnerNotification)
}

// LiveRunner owns the audio capture pump, frame pump, and event loop for a
// LiveSession and guarantees atomic teardown of all three goroutines on
// disconnect or cancellation.
type LiveRunner struct {
	cfg        LiveRunnerConfig
	generation uint64
	turnState  atomic.Value // TurnState

	mu       sync.Mutex
	cancel   context.CancelFunc
	started  bool // Run was called, or Stop came first
	wg       sync.WaitGroup
	stopped  atomic.Bool
	teardown chan struct{}
}

var runnerGeneration atomic.Uint64

// NewLiveRunner constructs a LiveRunner for a LiveSession.
func NewLiveRunner(cfg LiveRunnerConfig) *LiveRunner {
	if cfg.FrameInterval <= 0 {
		cfg.FrameInterval = DefaultFrameCapInterval
	}
	if cfg.BargeIn == nil {
		cfg.BargeIn = NewBargeInGuard()
	}
	r := &LiveRunner{
		cfg:        cfg,
		generation: runnerGeneration.Add(1),
		teardown:   make(chan struct{}),
	}
	r.turnState.Store(TurnStateRunning)
	return r
}

// Generation returns the monotonic session generation of this runner.
func (r *LiveRunner) Generation() uint64 { return r.generation }

// TurnState returns the current turn state.
func (r *LiveRunner) TurnState() TurnState {
	if v := r.turnState.Load(); v != nil {
		return v.(TurnState)
	}
	return TurnStateRunning
}

func (r *LiveRunner) notify(n RunnerNotification) {
	if r.stopped.Load() || r.cfg.OnNotify == nil {
		return
	}
	n.Generation = r.generation
	r.cfg.OnNotify(n)
}

// Run drives an already connected LiveSession: the audio pump, frame pump, and
// event loop, until disconnect, cancellation, or an error. All pumps are torn
// down before Run returns. A runner runs once.
func (r *LiveRunner) Run(ctx context.Context) error {
	if r.cfg.Session == nil {
		return errors.New("live runner requires a LiveSession")
	}
	sessionCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		cancel()
		return ErrRunnerStarted
	}
	r.started = true
	r.cancel = cancel
	r.mu.Unlock()

	defer func() {
		// Atomic teardown: mark stopped so no stale notifications leak, cancel
		// sessionCtx, close the LiveSession, and wait for every pump goroutine.
		r.stopped.Store(true)
		cancel()
		_ = r.cfg.Session.Close()
		r.wg.Wait()
		close(r.teardown)
	}()

	errCh := make(chan error, 3)

	if r.cfg.AudioSource != nil {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			if err := r.runAudioPump(sessionCtx); err != nil && sessionCtx.Err() == nil {
				select {
				case errCh <- err:
				default:
				}
				cancel()
			}
		}()
	}

	if r.cfg.FrameSource != nil {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			if err := r.runFramePump(sessionCtx); err != nil && sessionCtx.Err() == nil {
				select {
				case errCh <- err:
				default:
				}
				cancel()
			}
		}()
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		err := r.runEventLoop(sessionCtx, cancel)
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
		}
		// Event loop exit (e.g. WebSocket disconnect) immediately cancels pumps.
		cancel()
	}()

	<-sessionCtx.Done()
	// Close session to unblock any readLoop waiting on socket I/O.
	_ = r.cfg.Session.Close()
	r.wg.Wait()
	usageErr := r.drainUsage(ctx)

	select {
	case err := <-errCh:
		return err
	default:
		return cmp.Or(usageErr, ctx.Err())
	}
}

// drainUsage records usage reports that arrived but were still queued when the
// session ended: they were billed, so they must be metered.
func (r *LiveRunner) drainUsage(ctx context.Context) error {
	var first error
	for {
		select {
		case ev, ok := <-r.cfg.Session.Events():
			if !ok {
				return first
			}
			if ev.Kind == EventUsageMetadata && ev.Usage != nil && r.cfg.OnUsage != nil {
				first = cmp.Or(first, r.cfg.OnUsage(context.WithoutCancel(ctx), *ev.Usage))
			}
		default:
			return first
		}
	}
}

// Stop cancels the running session and waits for atomic teardown to complete.
func (r *LiveRunner) Stop() {
	r.stopped.Store(true)
	r.mu.Lock()
	cancel := r.cancel
	r.started = true
	r.mu.Unlock()
	if cancel == nil { // never ran, so there is only the session to release
		if r.cfg.Session != nil {
			_ = r.cfg.Session.Close()
		}
		return
	}
	cancel()
	<-r.teardown
}

func (r *LiveRunner) runAudioPump(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pcm, rate, err := r.cfg.AudioSource.NextChunk(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(pcm) == 0 {
			continue
		}
		if err := r.cfg.Session.SendAudio(ctx, pcm, rate); err != nil {
			return err
		}
	}
}

func (r *LiveRunner) runFramePump(ctx context.Context) error {
	ticker := time.NewTicker(r.cfg.FrameInterval)
	defer ticker.Stop()

	// Send an initial frame immediately if available, then tick at FrameInterval.
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		data, mimeType, err := r.cfg.FrameSource.NextFrame(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(data) > 0 {
			if err := r.cfg.Session.SendFrame(ctx, data, mimeType); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *LiveRunner) runEventLoop(ctx context.Context, cancel context.CancelFunc) error {
	events := r.cfg.Session.Events()
	turnText := ""
	turnActions := 0

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				r.turnState.Store(TurnStateDisconnected)
				return nil
			}
			switch ev.Kind {
			case EventSetupComplete:
				r.notify(RunnerNotification{Kind: string(EventSetupComplete), TurnState: TurnStateRunning})

			case EventAudioChunk:
				r.cfg.BargeIn.SetSpeaking(true)
				r.notify(RunnerNotification{Kind: string(EventAudioChunk), Audio: ev.Audio, TurnState: TurnStateRunning})

			case EventOutputTranscript:
				r.cfg.BargeIn.RecordAgentOutput(ev.Text)
				turnText = appendTail(turnText, ev.Text)
				r.notify(RunnerNotification{Kind: string(EventOutputTranscript), Text: ev.Text, TurnState: TurnStateRunning})

			case EventText:
				turnText = appendTail(turnText, ev.Text)
				r.notify(RunnerNotification{Kind: string(EventText), Text: ev.Text, TurnState: TurnStateRunning})

			case EventInputTranscript:
				action := r.cfg.BargeIn.Classify(ev.Text)
				switch action {
				case TranscriptActionEcho:
					r.notify(RunnerNotification{Kind: "transcript_guard", Action: TranscriptActionEcho, Text: ev.Text, TurnState: r.TurnState()})
				case TranscriptActionStop:
					r.cfg.BargeIn.SetSpeaking(false)
					if r.cfg.OnCancelOutput != nil {
						r.cfg.OnCancelOutput()
					}
					r.turnState.Store(TurnStateInterrupted)
					r.notify(RunnerNotification{Kind: "transcript_guard", Action: TranscriptActionStop, Text: ev.Text, TurnState: TurnStateInterrupted})
					turnText = ""
					turnActions = 0
				case TranscriptActionBargeIn:
					r.cfg.BargeIn.SetSpeaking(false)
					if r.cfg.OnCancelOutput != nil {
						r.cfg.OnCancelOutput()
					}
					r.turnState.Store(TurnStateInterrupted)
					r.notify(RunnerNotification{Kind: "transcript_guard", Action: TranscriptActionBargeIn, Text: ev.Text, TurnState: TurnStateInterrupted})
					turnText = ""
					turnActions = 0
				default:
					r.turnState.Store(TurnStateRunning)
					r.notify(RunnerNotification{Kind: string(EventInputTranscript), Action: TranscriptActionNormal, Text: ev.Text, TurnState: TurnStateRunning})
				}

			case EventInterrupted:
				r.cfg.BargeIn.SetSpeaking(false)
				if r.cfg.OnCancelOutput != nil {
					r.cfg.OnCancelOutput()
				}
				r.turnState.Store(TurnStateInterrupted)
				r.notify(RunnerNotification{Kind: string(EventInterrupted), Action: TranscriptActionBargeIn, TurnState: TurnStateInterrupted})
				turnText = ""
				turnActions = 0

			case EventToolCall:
				responses := make([]ToolResponse, 0, len(ev.ToolCalls))
				for _, tc := range ev.ToolCalls {
					turnActions++
					var resp map[string]any
					if r.cfg.OnToolCall == nil {
						resp = map[string]any{"error": "tool execution is disabled"}
					} else {
						out, err := r.cfg.OnToolCall(ctx, tc)
						if err != nil {
							resp = map[string]any{"error": err.Error()}
						} else if out == nil {
							resp = map[string]any{"ok": true}
						} else {
							resp = out
						}
					}
					responses = append(responses, ToolResponse{
						ID:       tc.ID,
						Name:     tc.Name,
						Response: resp,
					})
				}
				if err := r.cfg.Session.SendToolResponse(ctx, responses); err != nil {
					return err
				}

			case EventUsageMetadata:
				if ev.Usage != nil {
					if r.cfg.OnUsage != nil {
						if err := r.cfg.OnUsage(ctx, *ev.Usage); err != nil {
							// Usage that cannot be metered ends the session.
							r.notify(RunnerNotification{Kind: string(EventError), Err: err, TurnState: r.TurnState()})
							return err
						}
					}
					r.notify(RunnerNotification{Kind: string(EventUsageMetadata), Usage: ev.Usage, TurnState: r.TurnState()})
				}

			case EventTurnComplete:
				r.cfg.BargeIn.SetSpeaking(false)
				response := strings.TrimSpace(turnText)
				if IsClarifyingQuestionOnly(response, turnActions) {
					r.turnState.Store(TurnStateNeedsInput)
					r.notify(RunnerNotification{
						Kind:      "needs_input",
						TurnState: TurnStateNeedsInput,
						Text:      response,
					})
				} else {
					r.turnState.Store(TurnStateCompleted)
					r.notify(RunnerNotification{
						Kind:      string(EventTurnComplete),
						TurnState: TurnStateCompleted,
						Text:      response,
					})
				}
				turnText = ""
				turnActions = 0

			case EventError:
				r.turnState.Store(TurnStateDisconnected)
				r.notify(RunnerNotification{Kind: string(EventError), Err: ev.Err, Text: ev.ErrorText, TurnState: TurnStateDisconnected})
				cancel()
				return ev.Err

			case EventClosed:
				r.turnState.Store(TurnStateDisconnected)
				r.notify(RunnerNotification{Kind: string(EventClosed), TurnState: TurnStateDisconnected})
				cancel()
				return nil
			}
		}
	}
}
