package voice

import (
	"context"
	"sync"
	"testing"
)

func TestBargeInGuardClassifications(t *testing.T) {
	g := NewBargeInGuard()

	// Not speaking -> normal input.
	if got := g.Classify("check account balance"); got != TranscriptActionNormal {
		t.Fatalf("not speaking: got %s, want %s", got, TranscriptActionNormal)
	}

	// Agent starts speaking -> speaker echo is suppressed.
	g.RecordAgentOutput("I am opening the balance screen for member M1001 now.")
	if got := g.Classify("opening the balance screen for member"); got != TranscriptActionEcho {
		t.Fatalf("echo: got %s, want %s", got, TranscriptActionEcho)
	}

	// Spoken stop word triggers immediate HEARD_STOP.
	if got := g.Classify("stop right there"); got != TranscriptActionStop {
		t.Fatalf("stop word: got %s, want %s", got, TranscriptActionStop)
	}

	// Distinct user speech while agent speaks triggers BARGED_IN.
	if got := g.Classify("actually switch to tenant south instead"); got != TranscriptActionBargeIn {
		t.Fatalf("barge-in: got %s, want %s", got, TranscriptActionBargeIn)
	}

	// Clearing speaking state returns to NORMAL.
	g.SetSpeaking(false)
	if got := g.Classify("opening the balance screen"); got != TranscriptActionNormal {
		t.Fatalf("after speaking ended: got %s, want %s", got, TranscriptActionNormal)
	}
}

func TestIsClarifyingQuestionOnly(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		actions int
		want    bool
	}{
		{"question only", "Which tenant should I use: north or south?", 0, true},
		{"question with quote", `Did you mean "M-1002"?`, 0, true},
		{"question after action executed", "I opened the screen. Should I continue?", 1, false},
		{"statement only", "The member balance is $1,250.00.", 0, false},
		{"empty text", "   ", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsClarifyingQuestionOnly(tc.text, tc.actions); got != tc.want {
				t.Fatalf("IsClarifyingQuestionOnly(%q, %d) = %v, want %v", tc.text, tc.actions, got, tc.want)
			}
		})
	}
}

type fakeLiveSession struct {
	events chan LiveEvent
	once   sync.Once
}

func (f *fakeLiveSession) Connect(context.Context) error                          { return nil }
func (f *fakeLiveSession) SendAudio(context.Context, []byte, int) error           { return nil }
func (f *fakeLiveSession) SendFrame(context.Context, []byte, string) error        { return nil }
func (f *fakeLiveSession) SendText(context.Context, string, bool) error           { return nil }
func (f *fakeLiveSession) SendToolResponse(context.Context, []ToolResponse) error { return nil }
func (f *fakeLiveSession) Events() <-chan LiveEvent                               { return f.events }
func (f *fakeLiveSession) ResumptionHandle() string                               { return "" }
func (f *fakeLiveSession) Close() error {
	f.once.Do(func() { close(f.events) })
	return nil
}

func TestTurnHandoffEndsInNeedsInputForQuestionOnlyResponse(t *testing.T) {
	sess := &fakeLiveSession{events: make(chan LiveEvent, 8)}
	var states []TurnState
	var mu sync.Mutex

	runner := NewLiveRunner(LiveRunnerConfig{
		Session: sess,
		OnNotify: func(n RunnerNotification) {
			if n.Kind == "needs_input" || n.Kind == string(EventTurnComplete) {
				mu.Lock()
				states = append(states, n.TurnState)
				mu.Unlock()
			}
		},
	})

	// Turn 1: question only -> must transition to needs_input.
	sess.events <- LiveEvent{Kind: EventOutputTranscript, Text: "Do you want north or south tenant?"}
	sess.events <- LiveEvent{Kind: EventTurnComplete}

	// Turn 2: tool call + response -> must transition to completed.
	sess.events <- LiveEvent{Kind: EventToolCall, ToolCalls: []ToolCall{{ID: "c1", Name: "jarvis.budget.get"}}}
	sess.events <- LiveEvent{Kind: EventOutputTranscript, Text: "Budget checked. Need anything else?"}
	sess.events <- LiveEvent{Kind: EventTurnComplete}
	sess.events <- LiveEvent{Kind: EventClosed}

	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("runner.Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(states) != 2 {
		t.Fatalf("got %d terminal turn notifications (%v), want 2", len(states), states)
	}
	if states[0] != TurnStateNeedsInput {
		t.Errorf("turn 1 state = %s, want %s", states[0], TurnStateNeedsInput)
	}
	if states[1] != TurnStateCompleted {
		t.Errorf("turn 2 state = %s, want %s", states[1], TurnStateCompleted)
	}
}
