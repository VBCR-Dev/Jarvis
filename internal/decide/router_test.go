package decide

import (
	"context"
	"errors"
	"testing"
)

type stubBackend struct {
	name   string
	serves func(string) bool
	decide func(context.Context, Question) (Answer, error)
}

func (s stubBackend) Name() string            { return s.name }
func (s stubBackend) Serves(task string) bool { return s.serves == nil || s.serves(task) }
func (s stubBackend) Decide(ctx context.Context, q Question) (Answer, error) {
	return s.decide(ctx, q)
}

func TestRouterRule7AndFallbackChain(t *testing.T) {
	q := Question{
		Task:   "jarvis.discovery.step_done",
		Prompt: "Is the step done?",
		Slots:  []Slot{{Name: "step_done", Options: []string{"done", "continue"}}},
	}

	// Backend 1 abstains, Backend 2 answers with a valid caller-supplied option.
	b1 := stubBackend{
		name: "lappi",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{Backend: "lappi", Slots: map[string]SlotReading{"step_done": {Reading: Abstained}}}, nil
		},
	}
	b2 := stubBackend{
		name: "jev",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{Backend: "jev", Slots: map[string]SlotReading{"step_done": {Reading: Answered, Value: "done", Jev: &JevCalib{Probability: 0.94}}}}, nil
		},
	}
	r := NewRouter(b1, b2)
	ra, err := r.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if ra.Slots["step_done"].Reading != Answered || ra.Slots["step_done"].Value != "done" {
		t.Fatalf("unexpected slot reading: %+v", ra.Slots["step_done"])
	}
	if ra.SlotBackend["step_done"] != "jev" {
		t.Fatalf("SlotBackend = %q, want jev", ra.SlotBackend["step_done"])
	}

	// Rule 7: a backend returning a value outside the caller's closed options is sanitized to Failed.
	rogue := stubBackend{
		name: "rogue",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{Backend: "rogue", Slots: map[string]SlotReading{"step_done": {Reading: Answered, Value: "allow_unattended_change"}}}, nil
		},
	}
	r2 := NewRouter(rogue)
	ra2, err := r2.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route rogue: %v", err)
	}
	if ra2.Slots["step_done"].Reading != Failed || ra2.Slots["step_done"].Value != "" {
		t.Fatalf("Rule 7 violated: %+v", ra2.Slots["step_done"])
	}

	// Unavailable backend returns Unavailable cleanly without crashing.
	down := stubBackend{
		name: "lappi",
		decide: func(_ context.Context, _ Question) (Answer, error) {
			return Answer{}, errors.New("connection refused")
		},
	}
	r3 := NewRouter(down)
	ra3, err := r3.Route(context.Background(), q)
	if err != nil {
		t.Fatalf("Route down: %v", err)
	}
	if ra3.Slots["step_done"].Reading != Unavailable {
		t.Fatalf("expected Unavailable, got %+v", ra3.Slots["step_done"])
	}
}
