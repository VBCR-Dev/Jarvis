package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type funcDecideBackend struct {
	name string
	fn   func(ctx context.Context, q decide.Question) (decide.Answer, error)
}

func (f funcDecideBackend) Name() string       { return f.name }
func (f funcDecideBackend) Serves(string) bool { return true }
func (f funcDecideBackend) Decide(ctx context.Context, q decide.Question) (decide.Answer, error) {
	return f.fn(ctx, q)
}

// answerWith picks an option by question kind; an absent kind abstains.
func answerWith(name string, values map[decisionKind]string) *decide.Router {
	return decide.NewRouter(funcDecideBackend{name: name, fn: func(_ context.Context, q decide.Question) (decide.Answer, error) {
		slot := q.Slots[0].Name
		reading := decide.SlotReading{Reading: decide.Abstained}
		if v, ok := values[decisionKind(slot)]; ok {
			reading = decide.SlotReading{Reading: decide.Answered, Value: v}
		}
		return decide.Answer{Slots: map[string]decide.SlotReading{slot: reading}}, nil
	}})
}

func TestSplitDeciderRunsConcurrentlyAndPreservesOrder(t *testing.T) {
	// Every question waits for all four: a sequential decider would time out.
	var arrived sync.WaitGroup
	arrived.Add(4)
	release := make(chan struct{})
	go func() { arrived.Wait(); close(release) }()
	backend := func(name string, values map[string]string) *decide.Router {
		return decide.NewRouter(funcDecideBackend{name: name, fn: func(ctx context.Context, q decide.Question) (decide.Answer, error) {
			arrived.Done()
			select {
			case <-release:
			case <-ctx.Done():
				return decide.Answer{}, ctx.Err()
			}
			slot := q.Slots[0].Name
			return decide.Answer{Slots: map[string]decide.SlotReading{slot: {Reading: decide.Answered, Value: values[q.Prompt]}}}, nil
		}})
	}
	split := newSplitDecider(
		backend("done-fast", map[string]string{"q1": "done", "q3": "continue"}),
		backend("risk-fast", map[string]string{"q0": "risky", "q2": "replan"}),
	)
	questions := []splitQuestion{
		{Kind: decisionRisk, Prompt: "q0"},
		{Kind: decisionStepDone, Prompt: "q1"},
		{Kind: decisionNeedsReplan, Prompt: "q2"},
		{Kind: decisionStepDone, Prompt: "q3"},
	}
	answers := split.ask(context.Background(), "task", questions)
	wantValues := []string{"risky", "done", "replan", "continue"}
	wantBackends := []string{"risk-fast", "done-fast", "risk-fast", "done-fast"}
	for i, a := range answers {
		if !a.Decided || a.Kind != questions[i].Kind || a.Value != wantValues[i] || a.Audit.Backend != wantBackends[i] {
			t.Fatalf("answer[%d] = %+v, want %s from %s", i, a, wantValues[i], wantBackends[i])
		}
	}
	if got := split.snapshot(); len(got) != 4 || got[2].Task != "jarvis.discovery.needs_replan" {
		t.Fatalf("audits = %+v", got)
	}
}

func TestSplitDeciderHandlesPartialErrorsCleanly(t *testing.T) {
	broken := decide.NewRouter(funcDecideBackend{name: "risk", fn: func(context.Context, decide.Question) (decide.Answer, error) {
		return decide.Answer{}, errors.New("risk model 503")
	}})
	split := newSplitDecider(answerWith("done", map[decisionKind]string{decisionStepDone: "done"}), broken)
	answers := split.ask(context.Background(), "task", []splitQuestion{
		{Kind: decisionRisk, Prompt: "check risk"},
		{Kind: decisionStepDone, Prompt: "check done"},
	})
	if answers[0].Decided || !answers[0].Audit.Fallback || answers[0].Audit.Reading != string(decide.Unavailable) {
		t.Fatalf("failed question = %+v, want an undecided fallback", answers[0])
	}
	if !answers[1].is("done") {
		t.Fatalf("successful answer lost: %+v", answers[1])
	}
}

func TestSplitDeciderBoundsASilentBackend(t *testing.T) {
	silent := decide.NewRouter(funcDecideBackend{name: "slow", fn: func(ctx context.Context, _ decide.Question) (decide.Answer, error) {
		<-ctx.Done()
		return decide.Answer{}, ctx.Err()
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if v := newSplitDecider(silent, nil).ask(ctx, "task", []splitQuestion{{Kind: decisionRisk, Prompt: "risk?"}})[0]; v.Decided {
		t.Fatalf("verdict without an answer: %+v", v)
	}
}

func TestSummarizedContextStaysValidJSON(t *testing.T) {
	big := strings.Repeat("x", 4096)
	o := computer.Observation{Window: computer.Window{Title: "Bank"}}
	for range 100 {
		o.Nodes = append(o.Nodes, computer.Node{Role: "text_field", Name: big, Enabled: true})
	}
	raw := summarizeSanitizedContext("task", &o)
	if len(raw) > decide.MaxContextBytes || !json.Valid(raw) {
		t.Fatalf("context is %d bytes, valid=%v", len(raw), json.Valid(raw))
	}
}

func TestDiscoveryModelsAreValidatedBeforeAdmission(t *testing.T) {
	models := resolveDiscoveryModels(DiscoveryRequest{DoneModel: "gemini-2.5-flash"})
	if models.Planner != DiscoveryModel || models.Done != "gemini-2.5-flash" || models.Risk != DiscoveryRiskModel {
		t.Fatalf("resolved models: %+v", models)
	}
	if err := models.validate(DiscoveryProviderGemini); err != nil {
		t.Fatal(err)
	}
	if err := models.validate(DiscoveryProviderFixture); err == nil {
		t.Fatal("fixture provider accepted a model it cannot use")
	}
	for _, req := range []DiscoveryRequest{{PlannerModel: "gpt-9"}, {DoneModel: "../x"}, {RiskModel: "gemini-unpriced"}} {
		if err := resolveDiscoveryModels(req).validate(DiscoveryProviderGemini); err == nil {
			t.Fatalf("unknown model accepted: %+v", req)
		}
	}
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "x", PlannerModel: "gpt-9"}); err == nil || !strings.Contains(err.Error(), "planner_model") {
		t.Fatalf("err = %v", err)
	}
}

func TestModelSplitDeciderUsesConfiguredModelsAndOnlyListedAnswers(t *testing.T) {
	replies := map[string]string{
		"done-model": "```json\n{\"step_done\":\"done\"}\n```",
		"risk-model": `{"risk":"approve it"}`,
	}
	provider := &fakeAssistProvider{streamFn: func(_ context.Context, req llm.Request) (llm.Stream, error) {
		if strings.Contains(req.Messages[0].Text(), "M-1001") {
			t.Error("sensitive value reached the decider")
		}
		return &settledStream{message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: replies[req.Model]}}}}, nil
	}}
	split := newModelSplitDecider(provider, DiscoveryModels{Planner: "p", Done: "done-model", Risk: "risk-model"}, func(s string) string {
		return redactWatched(s, []string{"M-1001"})
	})
	got := split.ask(context.Background(), "find M-1001", []splitQuestion{{Kind: decisionStepDone, Prompt: "done?"}, {Kind: decisionRisk, Prompt: "risk?"}})
	if !got[0].is("done") || got[0].Audit.Backend != "llm:done-model" {
		t.Fatalf("done = %+v", got[0])
	}
	if got[1].Decided || got[1].Audit.Reading != string(decide.Failed) {
		t.Fatalf("an unlisted answer was accepted: %+v", got[1])
	}
	for _, text := range []string{"", "yes", "true", `{"risk":true}`, `["risky"]`, `{}`} {
		if r := parseDecideReply(text, []decide.Slot{{Name: "risk", Options: []string{"safe", "risky"}}})["risk"]; r.Reading == decide.Answered {
			t.Fatalf("reply %q read as an answer: %+v", text, r)
		}
	}
}
