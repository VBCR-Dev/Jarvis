package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// ErrStaleSessionEpoch is returned when a step or approval targets an epoch
// superseded by a mode transition or fence.
var ErrStaleSessionEpoch = errors.New("stale session epoch")

// SessionOpenRequest opens an interactive Jarvis session.
// Mode defaults to "dry-run" (Freefall protocol v1); VoiceEnabled defaults to false.
type SessionOpenRequest struct {
	Tenant          string                 `json:"tenant,omitempty"`
	PID             uint32                 `json:"pid,omitempty"`
	Mode            computer.ExecutionMode `json:"mode,omitempty"`
	HumanAuthorized bool                   `json:"human_authorized,omitempty"`
	VoiceEnabled    bool                   `json:"voice_enabled,omitempty"`
	LiveProvider    string                 `json:"live_provider,omitempty"`
	Privacy         computer.PrivacyPolicy `json:"-"`
	Desktop         computer.Desktop       `json:"-"`
	NativeSession   computer.Session       `json:"-"`
}

// SessionModeRequest transitions an interactive session between dry-run,
// background, drive, and guide modes, bumping the epoch fence.
type SessionModeRequest struct {
	SessionID       string                 `json:"session_id"`
	Mode            computer.ExecutionMode `json:"mode"`
	Epoch           uint64                 `json:"epoch,omitempty"`
	HumanAuthorized bool                   `json:"human_authorized,omitempty"`
	Reason          string                 `json:"reason,omitempty"`
}

// SessionStepRequest drives one interactive step on an open session:
//   - "plan": plan an action (dry-run records pending action; guide emits overlay; background/drive executes if approved/allowed)
//   - "approve": approve a pending planned action bound to the current epoch
//   - "deny": deny and drop a pending planned action
//   - "guide": emit a portable guide overlay primitive without OS input
//   - "voice": deliver an opt-in PCM16 audio frame / prompt to the live voice provider
//   - "barge_in": cancel any in-flight spoken model turn
type SessionStepRequest struct {
	SessionID       string            `json:"session_id"`
	Kind            string            `json:"kind"`
	Epoch           uint64            `json:"epoch"`
	ActionID        string            `json:"action_id,omitempty"`
	Action          *PlannedAction    `json:"action,omitempty"`
	Overlay         *OverlayPrimitive `json:"overlay,omitempty"`
	Prompt          string            `json:"prompt,omitempty"`
	AudioPCM16B64   string            `json:"audio_pcm16_base64,omitempty"`
	SampleRateHz    uint32            `json:"sample_rate_hz,omitempty"`
	Channels        uint8             `json:"channels,omitempty"`
	HumanAuthorized bool              `json:"human_authorized,omitempty"`
}

// SessionCloseRequest closes an open interactive session.
type SessionCloseRequest struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason,omitempty"`
}

// SessionView summarizes the current state of an interactive session.
type SessionView struct {
	Protocol        int                    `json:"protocol"`
	SessionID       string                 `json:"session_id"`
	Mode            computer.ExecutionMode `json:"mode"`
	Epoch           uint64                 `json:"epoch"`
	VoiceEnabled    bool                   `json:"voice_enabled"`
	LiveProvider    string                 `json:"live_provider"`
	VoiceTurnState  VoiceTurnState         `json:"voice_turn_state,omitempty"`
	Closed          bool                   `json:"closed"`
	EvidenceDir     string                 `json:"evidence_dir"`
	PendingActions  []PlannedAction        `json:"pending_actions"`
	DroppedActions  int                    `json:"dropped_actions,omitempty"`
	DispatchedCount int                    `json:"dispatched_count"`
	Operator        string                 `json:"operator,omitempty"`
}

// SessionStepResult returns the updated session view and all control/audio
// outputs produced by a single step.
type SessionStepResult struct {
	Session       SessionView        `json:"session"`
	Events        []SessionEvent     `json:"events"`
	Overlays      []OverlayPrimitive `json:"overlays,omitempty"`
	AudioOutB64   []string           `json:"audio_out_pcm16_base64,omitempty"`
	Transcript    string             `json:"transcript,omitempty"`
	Receipt       *computer.Receipt  `json:"receipt,omitempty"`
	BargeInActive bool               `json:"barge_in_active,omitempty"`
}

type interactiveSession struct {
	mu              sync.Mutex
	id              string
	mode            computer.ExecutionMode
	epoch           uint64
	voiceEnabled    bool
	liveProvider    string
	live            *meteredLiveSession
	closed          bool
	evidenceDir     string
	journal         *desktopJournal
	frameSeq        uint64
	privacy         computer.PrivacyPolicy
	desktop         computer.Desktop
	nativeSession   computer.Session
	pending         map[string]PlannedAction
	droppedCount    int
	dispatchedCount int
	operator        string
	events          []SessionEvent
	stream          io.Writer
	streamMu        sync.Mutex
	actionSeq       uint64
}

func (a *App) configureSession(r *serve.Router) error {
	ops := map[string]serve.Handler{
		"jarvis.session.open": handler(func(ctx context.Context, p SessionOpenRequest) (SessionView, error) {
			return a.OpenSession(ctx, p)
		}),
		"jarvis.session.mode": handler(func(ctx context.Context, p SessionModeRequest) (SessionView, error) {
			return a.SwitchSessionMode(ctx, p)
		}),
		"jarvis.session.step": handler(func(ctx context.Context, p SessionStepRequest) (SessionStepResult, error) {
			return a.StepSession(ctx, p)
		}),
		"jarvis.session.close": handler(func(ctx context.Context, p SessionCloseRequest) (SessionView, error) {
			return a.CloseSession(ctx, p)
		}),
	}
	for name, h := range ops {
		if err := r.Register(name, h); err != nil {
			return err
		}
	}
	return nil
}

func newSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "sess-" + hex.EncodeToString(b[:])
}

func (a *App) canEscalateToDrive(humanAuthorized bool) bool {
	return humanAuthorized || a.cfg.Operator == OperatorAgent
}

// OpenSession creates a new interactive session gateway instance.
// It defaults to dry-run mode (zero OS input) and voice disabled (headless-safe).
func (a *App) OpenSession(ctx context.Context, req SessionOpenRequest) (SessionView, error) {
	if err := a.ctx.Err(); err != nil {
		return SessionView{}, err
	}
	mode, err := computer.ParseExecutionMode(string(req.Mode))
	if err != nil {
		return SessionView{}, err
	}
	if mode == computer.ModeDrive && !a.canEscalateToDrive(req.HumanAuthorized) {
		return SessionView{}, errors.New("drive mode requires explicit human authorization or --yolo operator marking")
	}
	liveKind, err := normalizeLiveProvider(req.LiveProvider, req.VoiceEnabled)
	if err != nil {
		return SessionView{}, err
	}
	id := newSessionID()
	evidenceDir := filepath.Join(a.cfg.Root, "evidence", "private", id)
	if err := os.MkdirAll(evidenceDir, 0o700); err != nil {
		return SessionView{}, err
	}
	if err := writeOperatorSidecar(evidenceDir, a.cfg.Operator); err != nil {
		return SessionView{}, err
	}
	journal, err := openDesktopJournal(evidenceDir)
	if err != nil {
		return SessionView{}, err
	}

	var live *meteredLiveSession
	if req.VoiceEnabled {
		provider, err := a.resolveLiveProvider(liveKind)
		if err != nil {
			_ = journal.file.Close()
			return SessionView{}, err
		}
		rawLive, err := provider.Open(ctx, id)
		if err != nil {
			_ = journal.file.Close()
			return SessionView{}, err
		}
		var ledger *budget.Ledger
		if provider.Metered() {
			ledger, err = openCampaignLedger(ctx, a.cfg.Root)
			if err != nil {
				_ = rawLive.Close()
				_ = journal.file.Close()
				return SessionView{}, err
			}
		}
		live = newMeteredLiveSession(rawLive, provider.Name(), provider.Metered(), ledger)
	}

	privacy := req.Privacy
	if req.NativeSession.Window.PID != 0 && privacy.PID == 0 {
		privacy.PID = req.NativeSession.Window.PID
	}
	if req.NativeSession.Window.ID != 0 && privacy.WindowID == 0 {
		privacy.WindowID = req.NativeSession.Window.ID
	}

	s := &interactiveSession{
		id:            id,
		mode:          mode,
		epoch:         1,
		voiceEnabled:  req.VoiceEnabled,
		liveProvider:  liveKind,
		live:          live,
		evidenceDir:   evidenceDir,
		journal:       journal,
		privacy:       privacy,
		desktop:       req.Desktop,
		nativeSession: req.NativeSession,
		pending:       map[string]PlannedAction{},
		operator:      a.cfg.Operator,
	}
	if s.nativeSession.Epoch == 0 {
		s.nativeSession.Epoch = 1
	}

	if err := s.recordJournal(computer.Record{
		Kind:   "session_opened",
		Stage:  string(mode),
		Actor:  s.actorName("human"),
		Epoch:  s.epoch,
		Reason: fmt.Sprintf("interactive session opened in %s mode (voice=%v)", mode, req.VoiceEnabled),
	}); err != nil {
		_ = s.closeLocked()
		return SessionView{}, err
	}
	s.emitEvent(SessionEvent{
		Protocol:  SessionProtocolVersion,
		Type:      "session_opened",
		SessionID: s.id,
		Epoch:     s.epoch,
		Mode:      s.mode,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	})

	a.mu.Lock()
	if a.sessions == nil {
		a.sessions = map[string]*interactiveSession{}
	}
	a.sessions[id] = s
	a.mu.Unlock()

	return s.view(), nil
}

// AttachSessionStream attaches a multiplexed frame writer (carrying JSON
// control events and binary PCM16 audio frames) to an open session.
func (a *App) AttachSessionStream(sessionID string, w io.Writer) error {
	s, err := a.session(sessionID)
	if err != nil {
		return err
	}
	s.streamMu.Lock()
	s.stream = w
	s.streamMu.Unlock()
	return nil
}

// SwitchSessionMode transitions an interactive session to a new execution mode,
// increments the epoch fence, and drops stale pending actions from the previous mode.
func (a *App) SwitchSessionMode(_ context.Context, req SessionModeRequest) (SessionView, error) {
	s, err := a.session(req.SessionID)
	if err != nil {
		return SessionView{}, err
	}
	targetMode, err := computer.ParseExecutionMode(string(req.Mode))
	if err != nil {
		return SessionView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return SessionView{}, errors.New("session is closed")
	}
	if req.Epoch != 0 && req.Epoch != s.epoch {
		return SessionView{}, fmt.Errorf("%w: got %d, current %d", ErrStaleSessionEpoch, req.Epoch, s.epoch)
	}
	if targetMode == computer.ModeDrive && !a.canEscalateToDrive(req.HumanAuthorized) {
		return SessionView{}, errors.New("escalating to drive mode requires explicit human authorization or --yolo operator marking")
	}

	prevMode := s.mode
	s.epoch++
	s.nativeSession.Epoch = s.epoch
	s.mode = targetMode

	// Drop all stale pending actions bound to the previous mode/epoch.
	for id, act := range s.pending {
		delete(s.pending, id)
		s.droppedCount++
		actCopy := act
		s.emitEvent(SessionEvent{
			Protocol:  SessionProtocolVersion,
			Type:      "action_dropped",
			SessionID: s.id,
			Epoch:     s.epoch,
			Mode:      s.mode,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Action:    &actCopy,
			Reason:    fmt.Sprintf("dropped stale action from mode %s epoch %d", prevMode, act.Epoch),
		})
	}

	reason := scrubVoiceText(req.Reason, s.privacy)
	if reason == "" {
		reason = fmt.Sprintf("mode transition %s -> %s", prevMode, targetMode)
	}
	actor := "human"
	if a.cfg.Operator == OperatorAgent {
		actor = OperatorAgent
	}
	if err := s.recordJournal(computer.Record{
		Kind:   "session_mode",
		Stage:  string(targetMode),
		Actor:  actor,
		Epoch:  s.epoch,
		Reason: reason,
	}); err != nil {
		return SessionView{}, err
	}
	s.emitEvent(SessionEvent{
		Protocol:  SessionProtocolVersion,
		Type:      "mode_changed",
		SessionID: s.id,
		Epoch:     s.epoch,
		Mode:      s.mode,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Reason:    reason,
	})
	return s.viewLocked(), nil
}

// StepSession processes one interactive session step under the active mode and epoch fence.
func (a *App) StepSession(ctx context.Context, req SessionStepRequest) (SessionStepResult, error) {
	s, err := a.session(req.SessionID)
	if err != nil {
		return SessionStepResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return SessionStepResult{}, errors.New("session is closed")
	}
	if req.Epoch != 0 && req.Epoch != s.epoch {
		return SessionStepResult{}, fmt.Errorf("%w: got %d, current %d", ErrStaleSessionEpoch, req.Epoch, s.epoch)
	}

	var stepEvents []SessionEvent
	recordEv := func(ev SessionEvent) {
		s.emitEvent(ev)
		stepEvents = append(stepEvents, ev)
	}

	switch strings.ToLower(strings.TrimSpace(req.Kind)) {
	case "plan":
		if req.Action == nil {
			return SessionStepResult{}, errors.New("plan step requires action")
		}
		act := *req.Action
		if act.ActionID == "" {
			s.actionSeq++
			act.ActionID = fmt.Sprintf("%s:act:%d", s.id, s.actionSeq)
		}
		act.Epoch = s.epoch
		act.Text = scrubVoiceText(act.Text, s.privacy)
		act.Reason = scrubVoiceText(act.Reason, s.privacy)

		switch s.mode {
		case computer.ModeDryRun:
			s.pending[act.ActionID] = act
			if err := s.recordJournal(computer.Record{
				Kind:     "planned_action",
				Stage:    string(s.mode),
				StepKind: act.Kind,
				ActionID: act.ActionID,
				Actor:    "planner",
				Epoch:    s.epoch,
				Reason:   fmt.Sprintf("dry-run planned %s on %s", act.Kind, act.Target),
			}); err != nil {
				return SessionStepResult{}, err
			}
			recordEv(SessionEvent{
				Protocol:  SessionProtocolVersion,
				Type:      "planned_action",
				SessionID: s.id,
				Epoch:     s.epoch,
				Mode:      s.mode,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Action:    &act,
				Reason:    "dry-run preview (zero OS input)",
			})
			return SessionStepResult{Session: s.viewLocked(), Events: stepEvents}, nil

		case computer.ModeGuide:
			ov := OverlayPrimitive{
				Kind:     OverlayHighlight,
				TargetID: act.TargetID,
				Bounds:   act.Bounds,
				Label:    scrubVoiceText(act.Target, s.privacy),
				Color:    "#2563EB",
				Epoch:    s.epoch,
			}
			if err := s.recordJournal(computer.Record{
				Kind:     "guide_overlay",
				Stage:    string(s.mode),
				StepKind: act.Kind,
				ActionID: act.ActionID,
				Actor:    "guide",
				Epoch:    s.epoch,
				Reason:   fmt.Sprintf("guide overlay for %s on %s", act.Kind, act.Target),
			}); err != nil {
				return SessionStepResult{}, err
			}
			recordEv(SessionEvent{
				Protocol:  SessionProtocolVersion,
				Type:      "guide_overlay",
				SessionID: s.id,
				Epoch:     s.epoch,
				Mode:      s.mode,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Action:    &act,
				Overlay:   &ov,
				Reason:    "guide annotation (zero OS input)",
			})
			return SessionStepResult{
				Session:  s.viewLocked(),
				Events:   stepEvents,
				Overlays: []OverlayPrimitive{ov},
			}, nil

		case computer.ModeBackground, computer.ModeDrive:
			receipt, err := s.dispatchActionLocked(ctx, act)
			if err != nil {
				return SessionStepResult{}, err
			}
			recordEv(SessionEvent{
				Protocol:  SessionProtocolVersion,
				Type:      "action_executed",
				SessionID: s.id,
				Epoch:     s.epoch,
				Mode:      s.mode,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Action:    &act,
				Receipt:   &receipt,
			})
			return SessionStepResult{
				Session: s.viewLocked(),
				Events:  stepEvents,
				Receipt: &receipt,
			}, nil
		default:
			return SessionStepResult{}, fmt.Errorf("unsupported execution mode %q", s.mode)
		}

	case "approve":
		if req.ActionID == "" {
			return SessionStepResult{}, errors.New("approve step requires action_id")
		}
		act, ok := s.pending[req.ActionID]
		if !ok {
			return SessionStepResult{}, fmt.Errorf("%w: pending action %q not found in epoch %d", ErrStaleSessionEpoch, req.ActionID, s.epoch)
		}
		if act.Epoch != s.epoch {
			delete(s.pending, req.ActionID)
			s.droppedCount++
			return SessionStepResult{}, fmt.Errorf("%w: pending action %q belongs to epoch %d", ErrStaleSessionEpoch, req.ActionID, act.Epoch)
		}
		delete(s.pending, req.ActionID)
		actor := s.actorName("human")
		if err := s.recordJournal(computer.Record{
			Kind:     "session_approval",
			Stage:    string(s.mode),
			StepKind: act.Kind,
			ActionID: act.ActionID,
			Actor:    actor,
			Epoch:    s.epoch,
			Reason:   "action approved",
		}); err != nil {
			return SessionStepResult{}, err
		}
		recordEv(SessionEvent{
			Protocol:  SessionProtocolVersion,
			Type:      "action_approved",
			SessionID: s.id,
			Epoch:     s.epoch,
			Mode:      s.mode,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Action:    &act,
		})
		if !s.mode.AllowsInput() {
			return SessionStepResult{Session: s.viewLocked(), Events: stepEvents}, nil
		}
		receipt, err := s.dispatchActionLocked(ctx, act)
		if err != nil {
			return SessionStepResult{}, err
		}
		recordEv(SessionEvent{
			Protocol:  SessionProtocolVersion,
			Type:      "action_executed",
			SessionID: s.id,
			Epoch:     s.epoch,
			Mode:      s.mode,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Action:    &act,
			Receipt:   &receipt,
		})
		return SessionStepResult{
			Session: s.viewLocked(),
			Events:  stepEvents,
			Receipt: &receipt,
		}, nil

	case "deny":
		if req.ActionID == "" {
			return SessionStepResult{}, errors.New("deny step requires action_id")
		}
		act, ok := s.pending[req.ActionID]
		if !ok {
			return SessionStepResult{}, fmt.Errorf("pending action %q not found", req.ActionID)
		}
		delete(s.pending, req.ActionID)
		s.droppedCount++
		if err := s.recordJournal(computer.Record{
			Kind:     "session_approval",
			Stage:    "denied",
			StepKind: act.Kind,
			ActionID: act.ActionID,
			Actor:    s.actorName("human"),
			Epoch:    s.epoch,
			Reason:   "action denied",
		}); err != nil {
			return SessionStepResult{}, err
		}
		recordEv(SessionEvent{
			Protocol:  SessionProtocolVersion,
			Type:      "action_dropped",
			SessionID: s.id,
			Epoch:     s.epoch,
			Mode:      s.mode,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Action:    &act,
			Reason:    "denied by operator",
		})
		return SessionStepResult{Session: s.viewLocked(), Events: stepEvents}, nil

	case "guide":
		if req.Overlay == nil {
			return SessionStepResult{}, errors.New("guide step requires overlay")
		}
		ov := *req.Overlay
		ov.Epoch = s.epoch
		ov.Label = scrubVoiceText(ov.Label, s.privacy)
		if err := s.recordJournal(computer.Record{
			Kind:   "guide_overlay",
			Stage:  string(s.mode),
			Actor:  "guide",
			Epoch:  s.epoch,
			Reason: fmt.Sprintf("guide %s on %s", ov.Kind, ov.TargetID),
		}); err != nil {
			return SessionStepResult{}, err
		}
		recordEv(SessionEvent{
			Protocol:  SessionProtocolVersion,
			Type:      "guide_overlay",
			SessionID: s.id,
			Epoch:     s.epoch,
			Mode:      s.mode,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Overlay:   &ov,
		})
		return SessionStepResult{
			Session:  s.viewLocked(),
			Events:   stepEvents,
			Overlays: []OverlayPrimitive{ov},
		}, nil

	case "barge_in":
		if !s.voiceEnabled || s.live == nil {
			return SessionStepResult{}, errors.New("live voice is disabled for this session")
		}
		active := s.live.BargeIn("operator_barge_in")
		if err := s.recordJournal(computer.Record{
			Kind:   "voice_command",
			Stage:  "barge_in",
			Actor:  s.actorName("human"),
			Epoch:  s.epoch,
			Reason: "operator barge-in cancelled active voice turn",
		}); err != nil {
			return SessionStepResult{}, err
		}
		recordEv(SessionEvent{
			Protocol:  SessionProtocolVersion,
			Type:      "voice_barge_in",
			SessionID: s.id,
			Epoch:     s.epoch,
			Mode:      s.mode,
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Reason:    "operator barge-in",
		})
		return SessionStepResult{
			Session:       s.viewLocked(),
			Events:        stepEvents,
			BargeInActive: active,
		}, nil

	case "voice":
		if !s.voiceEnabled || s.live == nil {
			return SessionStepResult{}, errors.New("live voice is disabled for this session")
		}
		var audioIn *PCM16AudioFrame
		if req.AudioPCM16B64 != "" {
			pcm, err := base64.StdEncoding.DecodeString(req.AudioPCM16B64)
			if err != nil {
				return SessionStepResult{}, fmt.Errorf("invalid pcm16 base64: %w", err)
			}
			if len(pcm)%2 != 0 {
				return SessionStepResult{}, errors.New("pcm16 audio payload must have an even byte length")
			}
			sr := req.SampleRateHz
			if sr == 0 {
				sr = DefaultAudioSampleRateHz
			}
			ch := req.Channels
			if ch == 0 {
				ch = 1
			}
			audioIn = &PCM16AudioFrame{
				Direction:    AudioDirectionInput,
				SampleRateHz: sr,
				Channels:     ch,
				Epoch:        s.epoch,
				Data:         pcm,
			}
			s.emitAudio(*audioIn)
		}
		var obs *computer.Observation
		if s.desktop != nil {
			raw, err := s.desktop.Observe(ctx, s.nativeSession)
			if err != nil {
				return SessionStepResult{}, err
			}
			obs = &raw
		}
		turnIn := LiveTurnInput{
			SessionID:    s.id,
			Epoch:        s.epoch,
			Mode:         s.mode,
			Prompt:       req.Prompt,
			Observation:  obs,
			AudioIn:      audioIn,
			SampleRateHz: req.SampleRateHz,
		}
		// Release s.mu during the potentially blocking live model turn so barge-in can run concurrently.
		live := s.live
		privacy := s.privacy
		s.mu.Unlock()
		turnOut, turnErr := live.Turn(ctx, turnIn, privacy)
		s.mu.Lock()
		if turnErr != nil {
			return SessionStepResult{}, turnErr
		}
		if s.closed {
			return SessionStepResult{}, errors.New("session closed during voice turn")
		}
		if turnOut.Transcript != "" {
			recordEv(SessionEvent{
				Protocol:   SessionProtocolVersion,
				Type:       "voice_transcript",
				SessionID:  s.id,
				Epoch:      s.epoch,
				Mode:       s.mode,
				Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
				Transcript: turnOut.Transcript,
			})
		}
		for i := range turnOut.Overlays {
			ov := turnOut.Overlays[i]
			ov.Epoch = s.epoch
			if err := s.recordJournal(computer.Record{
				Kind:   "guide_overlay",
				Stage:  string(s.mode),
				Actor:  "guide",
				Epoch:  s.epoch,
				Reason: fmt.Sprintf("voice guide %s on %s", ov.Kind, ov.TargetID),
			}); err != nil {
				return SessionStepResult{}, err
			}
			recordEv(SessionEvent{
				Protocol:  SessionProtocolVersion,
				Type:      "guide_overlay",
				SessionID: s.id,
				Epoch:     s.epoch,
				Mode:      s.mode,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Overlay:   &ov,
			})
		}
		for i := range turnOut.Commands {
			cmd := turnOut.Commands[i]
			if err := s.recordJournal(computer.Record{
				Kind:     "voice_command",
				Stage:    cmd.Kind,
				ActionID: cmd.ActionID,
				Actor:    s.actorName("human"),
				Epoch:    s.epoch,
				Reason:   scrubVoiceText(cmd.Utterance, s.privacy),
			}); err != nil {
				return SessionStepResult{}, err
			}
			cmdCopy := cmd
			recordEv(SessionEvent{
				Protocol:  SessionProtocolVersion,
				Type:      "voice_command",
				SessionID: s.id,
				Epoch:     s.epoch,
				Mode:      s.mode,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
				Command:   &cmdCopy,
			})
		}
		audioOutB64 := make([]string, 0, len(turnOut.AudioOut))
		for _, frame := range turnOut.AudioOut {
			s.emitAudio(frame)
			audioOutB64 = append(audioOutB64, base64.StdEncoding.EncodeToString(frame.Data))
		}
		return SessionStepResult{
			Session:     s.viewLocked(),
			Events:      stepEvents,
			Overlays:    turnOut.Overlays,
			AudioOutB64: audioOutB64,
			Transcript:  turnOut.Transcript,
		}, nil

	default:
		return SessionStepResult{}, fmt.Errorf("unsupported session step kind %q", req.Kind)
	}
}

// CloseSession closes an interactive session, stopping any live voice stream
// and flushing the session journal.
func (a *App) CloseSession(_ context.Context, req SessionCloseRequest) (SessionView, error) {
	s, err := a.session(req.SessionID)
	if err != nil {
		return SessionView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.viewLocked(), nil
	}
	reason := scrubVoiceText(req.Reason, s.privacy)
	if reason == "" {
		reason = "session closed"
	}
	_ = s.recordJournal(computer.Record{
		Kind:   "session_closed",
		Stage:  string(s.mode),
		Actor:  s.actorName("human"),
		Epoch:  s.epoch,
		Reason: reason,
	})
	s.emitEvent(SessionEvent{
		Protocol:  SessionProtocolVersion,
		Type:      "session_closed",
		SessionID: s.id,
		Epoch:     s.epoch,
		Mode:      s.mode,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Reason:    reason,
	})
	if err := s.closeLocked(); err != nil {
		return s.viewLocked(), err
	}
	return s.viewLocked(), nil
}

func (a *App) closeAllSessions() {
	a.mu.Lock()
	sessions := make([]*interactiveSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		sessions = append(sessions, s)
	}
	a.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		_ = s.closeLocked()
		s.mu.Unlock()
	}
}

func (a *App) session(id string) (*interactiveSession, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("session_id is required")
	}
	a.mu.Lock()
	s := a.sessions[id]
	a.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	return s, nil
}

func (s *interactiveSession) dispatchActionLocked(ctx context.Context, act PlannedAction) (computer.Receipt, error) {
	if !s.mode.AllowsInput() {
		return computer.Receipt{ActionID: act.ActionID, Delivery: "not_sent"}, fmt.Errorf("mode %s does not permit OS input", s.mode)
	}
	if !s.mode.AllowsActionKind(act.Kind) {
		return computer.Receipt{ActionID: act.ActionID, Delivery: "not_sent"}, fmt.Errorf("mode %s does not permit action kind %q", s.mode, act.Kind)
	}
	if s.desktop == nil {
		return computer.Receipt{ActionID: act.ActionID, Delivery: "not_sent"}, errors.New("no desktop attached to interactive session")
	}
	if s.mode.RequiresForeground() {
		if f, ok := s.desktop.(computer.Focuser); ok {
			if _, err := f.Focus(ctx, s.nativeSession); err != nil {
				return computer.Receipt{}, err
			}
		}
	}
	nativeAct := computer.Action{
		ActionID: act.ActionID,
		TargetID: act.TargetID,
		Kind:     act.Kind,
		Effect:   act.Effect,
	}
	if nativeAct.Effect == "" {
		nativeAct.Effect = "read"
	}
	if act.Text != "" {
		txt := act.Text
		nativeAct.Text = &txt
	}
	receipt, err := s.desktop.Act(ctx, s.nativeSession, nativeAct)
	if err != nil {
		return receipt, err
	}
	s.dispatchedCount++
	if err := s.recordJournal(computer.Record{
		Kind:     "session_action",
		Stage:    string(s.mode),
		StepKind: act.Kind,
		ActionID: act.ActionID,
		Actor:    s.actorName("automation"),
		Epoch:    s.epoch,
		Receipt:  &receipt,
	}); err != nil {
		return receipt, err
	}
	return receipt, nil
}

func (s *interactiveSession) actorName(defaultActor string) string {
	if s.operator != "" {
		return s.operator
	}
	return defaultActor
}

func (s *interactiveSession) recordJournal(rec computer.Record) error {
	if s.journal == nil {
		return nil
	}
	rec.Reason = scrubVoiceText(rec.Reason, s.privacy)
	s.frameSeq++
	_, _, err := s.journal.append(rec, s.frameSeq)
	return err
}

func (s *interactiveSession) emitEvent(ev SessionEvent) {
	s.events = append(s.events, ev)
	s.streamMu.Lock()
	w := s.stream
	s.streamMu.Unlock()
	if w != nil {
		_ = EncodeFrame(w, SessionStreamFrame{Type: FrameTypeJSONControl, Event: &ev})
	}
}

func (s *interactiveSession) emitAudio(frame PCM16AudioFrame) {
	s.streamMu.Lock()
	w := s.stream
	s.streamMu.Unlock()
	if w != nil {
		_ = EncodeFrame(w, SessionStreamFrame{Type: FrameTypePCM16Audio, Audio: &frame})
	}
}

func (s *interactiveSession) closeLocked() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	if s.live != nil {
		if err := s.live.Close(); err != nil {
			errs = append(errs, err)
		}
		s.live = nil
	}
	if s.journal != nil && s.journal.file != nil {
		if err := s.journal.file.Close(); err != nil {
			errs = append(errs, err)
		}
		s.journal = nil
	}
	return errors.Join(errs...)
}

func (s *interactiveSession) view() SessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked()
}

func (s *interactiveSession) viewLocked() SessionView {
	pending := make([]PlannedAction, 0, len(s.pending))
	for _, act := range s.pending {
		pending = append(pending, act)
	}
	var turnState VoiceTurnState
	if s.live != nil {
		turnState = s.live.TurnState()
	}
	return SessionView{
		Protocol:        SessionProtocolVersion,
		SessionID:       s.id,
		Mode:            s.mode,
		Epoch:           s.epoch,
		VoiceEnabled:    s.voiceEnabled,
		LiveProvider:    s.liveProvider,
		VoiceTurnState:  turnState,
		Closed:          s.closed,
		EvidenceDir:     s.evidenceDir,
		PendingActions:  pending,
		DroppedActions:  s.droppedCount,
		DispatchedCount: s.dispatchedCount,
		Operator:        s.operator,
	}
}

// sessionModeNeedsHuman reports whether a jarvis.session.mode request attempts
// to escalate into drive mode (or has unreadable/missing mode), which requires
// explicit human authorization or --yolo mode.
func sessionModeNeedsHuman(params json.RawMessage) (string, bool) {
	fields, err := objectFields(params)
	if err != nil {
		return "unreadable", true
	}
	for key, value := range fields {
		if !strings.EqualFold(key, "mode") {
			continue
		}
		var mode string
		if err := json.Unmarshal(value, &mode); err != nil {
			return "unreadable", true
		}
		if strings.EqualFold(strings.TrimSpace(mode), string(computer.ModeDrive)) {
			return string(computer.ModeDrive), true
		}
		return strings.TrimSpace(mode), false
	}
	return "", false
}
