package app

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestPlannerEscalationTriggersStickyWindowAndCap(t *testing.T) {
	t.Run("two refusals trigger sticky 3-turn hold", func(t *testing.T) {
		e := newPlannerEscalation(ProviderAnthropic, "claude-opus-5-6")
		if esc, _ := e.route(); esc {
			t.Fatal("initial route should not escalate")
		}
		e.observe(escalationTurnObservation{Refused: true})
		if esc, _ := e.route(); esc {
			t.Fatal("single refusal should not escalate")
		}
		e.observe(escalationTurnObservation{Refused: true})
		for i := 1; i <= 3; i++ {
			esc, reason := e.route()
			if !esc || reason != "refused" {
				t.Fatalf("escalated turn %d: got (%v, %q), want (true, refused)", i, esc, reason)
			}
			e.observe(escalationTurnObservation{ScreenChanged: true})
		}
		// 4th turn must return to primary after MAX_CONSECUTIVE=3.
		if esc, _ := e.route(); esc {
			t.Fatal("4th consecutive turn should return to primary")
		}
	})

	t.Run("repeat triggers immediately", func(t *testing.T) {
		e := newPlannerEscalation(ProviderAnthropic, "claude-opus-5-6")
		e.observe(escalationTurnObservation{Repeat: true})
		esc, reason := e.route()
		if !esc || reason != "repeat" {
			t.Fatalf("got (%v, %q), want (true, repeat)", esc, reason)
		}
	})

	t.Run("two ineffective turns trigger", func(t *testing.T) {
		e := newPlannerEscalation(ProviderAnthropic, "claude-opus-5-6")
		e.observe(escalationTurnObservation{Ineffective: true})
		if esc, _ := e.route(); esc {
			t.Fatal("single ineffective turn should not escalate")
		}
		e.observe(escalationTurnObservation{Ineffective: true})
		esc, reason := e.route()
		if !esc || reason != "ineffective" {
			t.Fatalf("got (%v, %q), want (true, ineffective)", esc, reason)
		}
	})

	t.Run("four stagnant turns trigger", func(t *testing.T) {
		e := newPlannerEscalation(ProviderAnthropic, "claude-opus-5-6")
		for i := 0; i < 3; i++ {
			e.observe(escalationTurnObservation{Stagnant: true})
			if esc, _ := e.route(); esc {
				t.Fatalf("stagnant turn %d should not escalate yet", i+1)
			}
		}
		e.observe(escalationTurnObservation{Stagnant: true})
		esc, reason := e.route()
		if !esc || reason != "stagnant" {
			t.Fatalf("got (%v, %q), want (true, stagnant)", esc, reason)
		}
	})

	t.Run("midpoint turn 5 triggers once", func(t *testing.T) {
		e := newPlannerEscalation(ProviderAnthropic, "claude-opus-5-6")
		for i := 1; i <= 4; i++ {
			e.observe(escalationTurnObservation{ScreenChanged: true})
			if esc, _ := e.route(); esc {
				t.Fatalf("turn %d should not trigger midpoint", i)
			}
		}
		e.observe(escalationTurnObservation{ScreenChanged: true}) // turn 5 completed
		esc, reason := e.route()
		if !esc || reason != "midpoint" {
			t.Fatalf("turn 5 midpoint: got (%v, %q), want (true, midpoint)", esc, reason)
		}
	})

	t.Run("hard cap at 5 total escalation requests", func(t *testing.T) {
		e := newPlannerEscalation(ProviderAnthropic, "claude-opus-5-6")
		total := 0
		for turn := 0; turn < 15; turn++ {
			e.observe(escalationTurnObservation{Repeat: true})
			if esc, _ := e.route(); esc {
				total++
			}
		}
		if total != escalationMaxRequests {
			t.Fatalf("total escalated requests = %d, want %d", total, escalationMaxRequests)
		}
		if got := len(e.snapshot()); got != escalationMaxRequests {
			t.Fatalf("recorded events = %d, want %d", got, escalationMaxRequests)
		}
	})
}

func TestPlannerConfigEscalationNormalizationAndValidation(t *testing.T) {
	prof := ModelProfile{
		Planner: PlannerConfig{
			Provider: ProviderGemini,
			Model:    DiscoveryModel,
			Escalation: &PlannerConfig{
				Provider:    "anthropic:claude-opus-5-6",
				KeyEnv:      "ANTHROPIC_API_KEY",
				DailyCapUSD: 5,
			},
		},
	}
	norm, err := prof.NormalizeAndValidate()
	if err != nil {
		t.Fatalf("NormalizeAndValidate: %v", err)
	}
	if norm.Planner.Escalation == nil || norm.Planner.Escalation.Provider != ProviderAnthropic || norm.Planner.Escalation.Model != "claude-opus-5-6" {
		t.Fatalf("normalized escalation = %+v", norm.Planner.Escalation)
	}
	if sum := norm.Summary(); sum.EscalationPlanner != "anthropic:claude-opus-5-6" {
		t.Fatalf("Summary.EscalationPlanner = %q", sum.EscalationPlanner)
	}
	refs := strings.Join(norm.ReferencedProviders(), ",")
	if !strings.Contains(refs, ProviderAnthropic) || !strings.Contains(refs, ProviderGemini) {
		t.Fatalf("ReferencedProviders = %s", refs)
	}

	// Nested escalation must be rejected.
	nested := ModelProfile{
		Planner: PlannerConfig{
			Provider: ProviderGemini,
			Escalation: &PlannerConfig{
				Provider: ProviderAnthropic,
				Escalation: &PlannerConfig{
					Provider: ProviderGemini,
				},
			},
		},
	}
	if _, err := nested.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "nested") {
		t.Fatalf("nested escalation err = %v, want nested rejection", err)
	}
}

// structuredReplayProvider replays scripted llm.Response turns for testing
// escalation switching, isolated cache keys, and structured act_batch/finish calls.
type structuredReplayProvider struct {
	mu        sync.Mutex
	name      string
	model     string
	responses []llm.Response
	requests  []llm.Request
}

func (p *structuredReplayProvider) Name() string { return p.name }

func (p *structuredReplayProvider) Capability(model string) (llm.Capability, bool) {
	if model != p.model && p.model != "" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          p.name,
		Model:             model,
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
	}, true
}

func (p *structuredReplayProvider) ReplayableOn(from, to string) bool { return from == to }

func (p *structuredReplayProvider) Requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]llm.Request, len(p.requests))
	copy(out, p.requests)
	return out
}

func (p *structuredReplayProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if len(p.responses) == 0 {
		return &settledStream{message: llm.Message{
			Role:       llm.RoleAssistant,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: "done"}},
			Provenance: &llm.AssistantProvenance{Provider: p.name, Model: req.Model},
		}}, nil
	}
	resp := p.responses[0]
	p.responses = p.responses[1:]
	if resp.Message.Provenance == nil {
		resp.Message.Provenance = &llm.AssistantProvenance{Provider: p.name, Model: req.Model}
	}
	return &scriptedResponseStream{resp: resp}, nil
}

type scriptedResponseStream struct {
	resp llm.Response
	sent bool
}

func (s *scriptedResponseStream) Next() (llm.Chunk, error) {
	if s.sent {
		return llm.Chunk{}, io.EOF
	}
	s.sent = true
	for _, b := range s.resp.Message.Content {
		if tb, ok := b.(llm.TextBlock); ok && tb.Text != "" {
			return llm.Chunk{Kind: llm.ChunkText, Text: tb.Text}, nil
		}
	}
	return llm.Chunk{}, io.EOF
}

func (s *scriptedResponseStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *scriptedResponseStream) Close() error                    { return nil }

func TestLinePlannerEscalatesWithIsolatedCacheKeyAndAutoEnablesPlannerTools(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	// Primary provider repeats "observe" twice to trigger escalation on repeat.
	primary := &structuredReplayProvider{
		name:  ProviderGemini,
		model: DiscoveryModel,
		responses: []llm.Response{
			{
				StopReason: llm.StopEndTurn,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ReasoningBlock{Text: "gemini-private-thought", Signature: "sig-gemini"},
						llm.TextBlock{Text: "observe\n"},
					},
				},
			},
			{
				StopReason: llm.StopEndTurn,
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "observe\n"}},
				},
			},
		},
	}
	// Escalation provider uses structured act_batch and finish tools.
	escalation := &structuredReplayProvider{
		name:  ProviderAnthropic,
		model: "claude-opus-5-6",
		responses: []llm.Response{
			{
				StopReason: llm.StopToolUse,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{
							ID:        "esc-call-1",
							Name:      llmrouter.ToolActBatch,
							Arguments: json.RawMessage(`{"steps":["observe","step {\"kind\":\"press\",\"name\":\"Search\",\"rationale\":\"Search button\",\"stability\":\"semantic\"}"],"rationale":"recover via escalation"}`),
						},
					},
				},
			},
			{
				StopReason: llm.StopToolUse,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{
							ID:        "esc-call-2",
							Name:      llmrouter.ToolFinish,
							Arguments: json.RawMessage(`{"answer":"Search completed via escalation"}`),
						},
					},
				},
			},
			{
				StopReason: llm.StopEndTurn,
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}},
				},
			},
		},
	}

	r := newLineRun(t, desktop, primary, nil)
	ctx := context.Background()
	r.exec.startAXWakeup(ctx)
	b := bus.New()
	if err := attachDiscoveryCacheHints(b, r.exec.session.RunID); err != nil {
		t.Fatal(err)
	}
	registry := tools.NewRegistry(b)
	registry.SetScrubber(r.exec.clean)
	planner := newLinePlanner(primary, r.exec, r.exec.clean)
	escCacheKey := discoveryEscalationPromptCacheKey(r.exec.session.RunID, ProviderAnthropic, "claude-opus-5-6")
	planner.configureEscalation(escalation, ProviderAnthropic, "claude-opus-5-6", escCacheKey)
	if err := registerDiscoveryTools(registry, r.exec, planner); err != nil {
		t.Fatal(err)
	}

	if _, _, err := runDiscoveryTask(ctx, discoveryTask{
		text:    "Search for member balance",
		model:   DiscoveryModel,
		exec:    r.exec,
		planner: planner,
	}, b, r.log, registry); err != nil {
		t.Fatalf("runDiscoveryTask: %v", err)
	}

	// Primary requests should NOT have act_batch or finish offered.
	primReqs := primary.Requests()
	if len(primReqs) != 2 {
		t.Fatalf("primary requests = %d, want 2", len(primReqs))
	}
	for _, tool := range primReqs[0].Tools {
		if llmrouter.IsPlannerTool(tool.Name) {
			t.Fatalf("primary flash turn unexpectedly offered planner tool %q", tool.Name)
		}
	}

	// Escalation requests MUST have isolated cache key, act_batch+finish tools,
	// and zero non-portable Gemini reasoning blocks in replayed history.
	escReqs := escalation.Requests()
	if len(escReqs) < 2 {
		t.Fatalf("escalation requests = %d, want >= 2", len(escReqs))
	}
	if escReqs[0].PromptCacheKey != escCacheKey {
		t.Fatalf("escalation PromptCacheKey = %q, want %q", escReqs[0].PromptCacheKey, escCacheKey)
	}
	if escReqs[0].PromptCacheKey == primReqs[0].PromptCacheKey {
		t.Fatal("escalation PromptCacheKey must be isolated from primary PromptCacheKey")
	}
	hasBatch, hasFinish := false, false
	for _, tool := range escReqs[0].Tools {
		if tool.Name == llmrouter.ToolActBatch {
			hasBatch = true
		}
		if tool.Name == llmrouter.ToolFinish {
			hasFinish = true
		}
	}
	if !hasBatch || !hasFinish {
		t.Fatalf("escalated turn missing planner tools: act_batch=%v finish=%v", hasBatch, hasFinish)
	}
	for _, m := range escReqs[0].Messages {
		for _, block := range m.Content {
			if block.Kind() == llm.KindReasoning {
				t.Fatal("cross-provider escalation leaked non-portable primary ReasoningBlock into history")
			}
		}
	}

	// Verify Search action executed via act_batch through discoveryExecutor.
	acted := desktop.acted()
	if len(acted) != 1 || acted[0].TargetID != "n-search" {
		t.Fatalf("acted = %+v, want 1 Search press", acted)
	}

	// Verify escalation audit events were recorded.
	events := planner.escalationEvents()
	if len(events) < 2 || events[0].Reason != "repeat" || events[0].Provider != ProviderAnthropic {
		t.Fatalf("escalation events = %+v", events)
	}
}
