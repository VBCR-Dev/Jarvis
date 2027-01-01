package app

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultEventBufferSize is the default per-subscriber channel capacity for
// fan-out event subscriptions. A subscriber that falls behind by more than this
// many events is detached immediately without blocking publishers.
const DefaultEventBufferSize = 64

// EventTopic classifies an AppEvent emitted by runs, interventions, or
// interactive sessions.
type EventTopic string

const (
	EventTopicRun          EventTopic = "run"
	EventTopicIntervention EventTopic = "intervention"
	EventTopicSession      EventTopic = "session"
)

// AppEvent is one structured host event broadcast through App's fan-out hub.
type AppEvent struct {
	URI       string     `json:"uri"`
	Topic     EventTopic `json:"topic"`
	ID        string     `json:"id"`
	Sequence  uint64     `json:"sequence"`
	Timestamp string     `json:"timestamp"`
	Kind      string     `json:"kind"`
	Payload   any        `json:"payload,omitempty"`
}

// ResourceURI helpers construct canonical Jarvis MCP resource URIs.
func RunResourceURI(runID string) string {
	return "jarvis://runs/" + runID
}

func RunInterventionsResourceURI(runID string) string {
	return "jarvis://runs/" + runID + "/interventions"
}

func SessionResourceURI(sessionID string) string {
	return "jarvis://sessions/" + sessionID
}

// ValidateResourceURI checks that uri names a supported Jarvis subscribable
// resource:
//   - jarvis://runs
//   - jarvis://runs/<run_id>
//   - jarvis://runs/<run_id>/interventions
//   - jarvis://interventions
//   - jarvis://interventions/<run_id>
//   - jarvis://sessions
//   - jarvis://sessions/<session_id>
func ValidateResourceURI(uri string) error {
	trimmed := strings.TrimSpace(uri)
	if trimmed == "" || trimmed != uri {
		return errors.New("resource uri must be non-empty without surrounding whitespace")
	}
	if !strings.HasPrefix(uri, "jarvis://") {
		return fmt.Errorf("unsupported resource uri %q: must start with jarvis://", uri)
	}
	rest := strings.TrimPrefix(uri, "jarvis://")
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 1:
		switch parts[0] {
		case "runs", "interventions", "sessions":
			return nil
		}
	case 2:
		switch parts[0] {
		case "runs", "interventions", "sessions":
			if validResourceID(parts[1]) {
				return nil
			}
		}
	case 3:
		if parts[0] == "runs" && validResourceID(parts[1]) && parts[2] == "interventions" {
			return nil
		}
	}
	return fmt.Errorf("unsupported resource uri %q", uri)
}

func validResourceID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > 256 {
		return false
	}
	for _, r := range id {
		if r <= ' ' || r == 0x7f || r == '\\' {
			return false
		}
	}
	return true
}

// MatchResourceURI reports whether a subscription for subURI should receive an
// event published for eventURI.
func MatchResourceURI(subURI, eventURI string) bool {
	if subURI == eventURI {
		return true
	}
	switch subURI {
	case "jarvis://runs":
		return strings.HasPrefix(eventURI, "jarvis://runs/")
	case "jarvis://sessions":
		return strings.HasPrefix(eventURI, "jarvis://sessions/")
	case "jarvis://interventions":
		return strings.HasPrefix(eventURI, "jarvis://interventions/") ||
			(strings.HasPrefix(eventURI, "jarvis://runs/") && strings.HasSuffix(eventURI, "/interventions"))
	}
	if strings.HasPrefix(subURI, "jarvis://runs/") && !strings.HasSuffix(subURI, "/interventions") {
		// Subscribing to a run also delivers its intervention events.
		return eventURI == subURI+"/interventions"
	}
	if strings.HasPrefix(subURI, "jarvis://interventions/") {
		id := strings.TrimPrefix(subURI, "jarvis://interventions/")
		return eventURI == RunInterventionsResourceURI(id)
	}
	return false
}

// EventSubscription is a bounded subscription to App's fan-out event hub.
type EventSubscription struct {
	hub       *eventHub
	id        uint64
	ch        chan AppEvent
	filter    func(AppEvent) bool
	dropped   atomic.Bool
	closeOnce sync.Once
}

// Events returns the bounded channel receiving matched events. It is closed
// when the subscription is closed, the App closes, or the subscriber falls
// behind and is detached.
func (s *EventSubscription) Events() <-chan AppEvent { return s.ch }

// Dropped reports whether this subscriber was detached because its bounded
// channel filled up.
func (s *EventSubscription) Dropped() bool { return s.dropped.Load() }

// Close unsubscribes from the hub and closes the event channel.
func (s *EventSubscription) Close() {
	s.closeOnce.Do(func() {
		if s.hub != nil {
			s.hub.unsubscribe(s.id)
		}
	})
}

type eventHub struct {
	mu     sync.Mutex
	closed bool
	nextID uint64
	seq    uint64
	subs   map[uint64]*EventSubscription
}

func (h *eventHub) subscribe(buffer int, filter func(AppEvent) bool) *EventSubscription {
	if buffer <= 0 {
		buffer = DefaultEventBufferSize
	}
	sub := &EventSubscription{
		hub:    h,
		ch:     make(chan AppEvent, buffer),
		filter: filter,
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		close(sub.ch)
		return sub
	}
	h.nextID++
	sub.id = h.nextID
	if h.subs == nil {
		h.subs = map[uint64]*EventSubscription{}
	}
	h.subs[sub.id] = sub
	h.mu.Unlock()
	return sub
}

func (h *eventHub) unsubscribe(id uint64) {
	h.mu.Lock()
	sub, ok := h.subs[id]
	if ok {
		delete(h.subs, id)
		close(sub.ch)
	}
	h.mu.Unlock()
}

func (h *eventHub) publish(ev AppEvent) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.seq++
	ev.Sequence = h.seq
	if ev.Timestamp == "" {
		ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	for id, sub := range h.subs {
		if sub.filter != nil && !sub.filter(ev) {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// Slow consumer: detach immediately without stalling publishers.
			sub.dropped.Store(true)
			delete(h.subs, id)
			close(sub.ch)
		}
	}
	h.mu.Unlock()
}

func (h *eventHub) closeAll() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	for id, sub := range h.subs {
		delete(h.subs, id)
		close(sub.ch)
	}
	h.mu.Unlock()
}

// SubscribeEvents registers a bounded fan-out subscriber for App events.
// When buffer <= 0, DefaultEventBufferSize is used.
func (a *App) SubscribeEvents(buffer int) *EventSubscription {
	return a.events.subscribe(buffer, nil)
}

// PublishEvent fans out ev to all matching bounded subscribers without blocking.
func (a *App) PublishEvent(ev AppEvent) {
	a.events.publish(ev)
}

func (a *App) publishSessionEvent(ev SessionEvent) {
	a.events.publish(AppEvent{
		URI:       SessionResourceURI(ev.SessionID),
		Topic:     EventTopicSession,
		ID:        ev.SessionID,
		Timestamp: ev.Timestamp,
		Kind:      ev.Type,
		Payload:   ev,
	})
}

func (a *App) publishSessionAudioFrame(sessionID string, audio PCM16AudioFrame) {
	a.events.publish(AppEvent{
		URI:     SessionResourceURI(sessionID),
		Topic:   EventTopicSession,
		ID:      sessionID,
		Kind:    "voice_audio_input",
		Payload: audio,
	})
}
