package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
)

type funcDecider struct {
	fn func(ctx context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error)
}

func (f funcDecider) Decide(ctx context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
	return f.fn(ctx, qs)
}

func TestSplitDeciderRunsConcurrentlyAndPreservesOrder(t *testing.T) {
	// Use a 2-goroutine barrier: if SplitDecider ran sequentially, the first
	// decider would deadlock waiting for the second.
	var arrived sync.WaitGroup
	arrived.Add(2)
	release := make(chan struct{})

	doneDecider := funcDecider{fn: func(ctx context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
		arrived.Done()
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		out := make([]DecisionAnswer, len(qs))
		for i, q := range qs {
			out[i] = DecisionAnswer{Kind: q.Kind, Verdict: true, Reason: "done:" + q.Prompt, Model: "done-fast"}
		}
		return out, nil
	}}

	riskDecider := funcDecider{fn: func(ctx context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
		arrived.Done()
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		out := make([]DecisionAnswer, len(qs))
		for i, q := range qs {
			out[i] = DecisionAnswer{Kind: q.Kind, Verdict: q.Kind == DecisionRisk, Reason: "risk:" + q.Prompt, Model: "risk-fast"}
		}
		return out, nil
	}}

	go func() {
		arrived.Wait()
		close(release)
	}()

	split := &SplitDecider{DoneDecider: doneDecider, RiskDecider: riskDecider}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	questions := []DecisionQuestion{
		{Kind: DecisionRisk, Prompt: "q0"},
		{Kind: DecisionStepDone, Prompt: "q1"},
		{Kind: DecisionNeedsReplan, Prompt: "q2"},
		{Kind: DecisionStepDone, Prompt: "q3"},
	}

	answers, err := split.Decide(ctx, questions)
	if err != nil {
		t.Fatalf("SplitDecider.Decide: %v", err)
	}
	if len(answers) != len(questions) {
		t.Fatalf("got %d answers, want %d", len(answers), len(questions))
	}

	wantReasons := []string{"risk:q0", "done:q1", "risk:q2", "done:q3"}
	wantModels := []string{"risk-fast", "done-fast", "risk-fast", "done-fast"}
	wantVerdicts := []bool{true, true, false, true}
	for i := range questions {
		if answers[i].Kind != questions[i].Kind || answers[i].Reason != wantReasons[i] || answers[i].Model != wantModels[i] || answers[i].Verdict != wantVerdicts[i] {
			t.Fatalf("answer[%d] = %+v, want kind=%s reason=%q model=%q verdict=%t",
				i, answers[i], questions[i].Kind, wantReasons[i], wantModels[i], wantVerdicts[i])
		}
	}
}

func TestSplitDeciderHandlesPartialErrorsCleanly(t *testing.T) {
	riskBoom := errors.New("risk model 503")
	split := &SplitDecider{
		DoneDecider: funcDecider{fn: func(_ context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
			return []DecisionAnswer{{Kind: DecisionStepDone, Verdict: true, Reason: "elements updated", Model: "done-fast"}}, nil
		}},
		RiskDecider: funcDecider{fn: func(_ context.Context, qs []DecisionQuestion) ([]DecisionAnswer, error) {
			return nil, riskBoom
		}},
	}

	answers, err := split.Decide(context.Background(), []DecisionQuestion{
		{Kind: DecisionRisk, Prompt: "check risk"},
		{Kind: DecisionStepDone, Prompt: "check done"},
	})
	if !errors.Is(err, riskBoom) {
		t.Fatalf("err = %v, want %v", err, riskBoom)
	}
	if len(answers) != 2 {
		t.Fatalf("got %d answers, want 2", len(answers))
	}
	if !errors.Is(answers[0].Err, riskBoom) {
		t.Fatalf("answers[0].Err = %v, want %v", answers[0].Err, riskBoom)
	}
	if answers[1].Err != nil || !answers[1].Verdict || answers[1].Model != "done-fast" {
		t.Fatalf("successful partition answer lost: %+v", answers[1])
	}
}

func TestDiscoveryModelsAndBudgetMeteringAcrossPlannerAndDeciders(t *testing.T) {
	models := resolveDiscoveryModels(DiscoveryRequest{
		PlannerModel: "gemini-3.8-flash",
		DoneModel:    "gemini-2.5-flash",
		RiskModel:    "gemini-2.5-flash-lite",
	})
	if models.Planner != "gemini-3.8-flash" || models.Done != "gemini-2.5-flash" || models.Risk != "gemini-2.5-flash-lite" {
		t.Fatalf("unexpected resolved models: %+v", models)
	}

	// Verify all three models are meterable through budget.Provider + campaignGemini.
	ledger, err := openCampaignLedger(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	metered := &budget.Provider{Inner: &campaignGemini{Adapter: gemini.New("", nil)}, Ledger: ledger}
	for _, modelID := range []string{models.Planner, models.Done, models.Risk} {
		if n, err := metered.Estimate(llm.Request{Model: modelID}); err != nil || n <= 0 {
			t.Fatalf("model %q not meterable: reserve=%d err=%v", modelID, n, err)
		}
	}

	// Verify newDiscoverySplitDecider wires the configured separate models.
	dec := newDiscoverySplitDecider(DiscoveryProviderGemini, metered, models, nil)
	split, ok := dec.(*SplitDecider)
	if !ok || split == nil {
		t.Fatalf("expected *SplitDecider, got %T", dec)
	}
	doneLLM, ok := split.DoneDecider.(*LLMDecider)
	if !ok || doneLLM.Model != models.Done || doneLLM.Provider != metered {
		t.Fatalf("unexpected DoneDecider: %+v", split.DoneDecider)
	}
	riskLLM, ok := split.RiskDecider.(*LLMDecider)
	if !ok || riskLLM.Model != models.Risk || riskLLM.Provider != metered {
		t.Fatalf("unexpected RiskDecider: %+v", split.RiskDecider)
	}
}
