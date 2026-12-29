package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmrouter"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestAssistGatewayProviderPassesLiveBudgetMetering(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.credentials.Set("gemini", credentials.NewSecret("test-gemini-secret-key-123456", "test"))

	gw, err := a.llmGateway()
	if err != nil {
		t.Fatalf("llmGateway: %v", err)
	}
	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatalf("openCampaignLedger: %v", err)
	}
	provider, resolved, _, err := gw.OpenProvider(llmrouter.RoleAssist, "", "", "", ledger)
	if err != nil {
		t.Fatalf("OpenProvider(assist): %v", err)
	}
	bp, ok := provider.(*budget.Provider)
	if !ok {
		t.Fatalf("expected *budget.Provider, got %T", provider)
	}
	est, err := bp.Estimate(llm.Request{Model: resolved.Model, MaxTokens: 2048})
	if err != nil || est <= 0 {
		t.Fatalf("assist provider failed budget metering (must not fail closed): est=%d err=%v", est, err)
	}
}

func TestAssistanceArtifactRecordsProviderModelAndPriceRevision(t *testing.T) {
	nodes := []computer.Node{{ID: "btn-back", Role: "button", Name: "Back", Enabled: true}}
	a, e, _, _ := newAssistTestApp(t, true, nodes)

	a.assistProvider = func() llm.Provider {
		return &fakeAssistProvider{
			streamFn: func(_ context.Context, _ llm.Request) (llm.Stream, error) {
				return &staticStream{resp: toolCallResponse("safe_recovery", map[string]string{"name": "Back"})}, nil
			},
		}
	}

	if err := a.Assist("run-1"); err != nil {
		t.Fatalf("Assist: %v", err)
	}
	waitForCondition(t, 2*time.Second, "assist to finish", func() bool {
		v, err := a.GetSince("run-1", 0)
		return err == nil && !v.AssistanceReadiness.Running
	})

	raw, err := os.ReadFile(filepath.Join(e.view.EvidenceDir, "assistance.json"))
	if err != nil {
		t.Fatalf("read assistance.json: %v", err)
	}
	var artifact struct {
		Provider      string `json:"provider"`
		Model         string `json:"model"`
		PriceRevision string `json:"price_revision"`
	}
	if err := json.Unmarshal(raw, &artifact); err != nil {
		t.Fatalf("decode assistance.json: %v", err)
	}
	if artifact.Provider != "gemini" || artifact.Model != DiscoveryModel || artifact.PriceRevision != campaignPriceRevision {
		t.Fatalf("unexpected assistance.json metadata: %+v", artifact)
	}
}

func TestMultiProviderKeySetAndDoctorReporting(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GROK_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAICOMPAT_API_KEY", "")

	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	if r := serveCall(t, a, "jarvis.key.set", `{"provider":"anthropic","key":"sk-ant-test-key-0123456789abcdef"}`); !r.OK {
		t.Fatalf("jarvis.key.set(anthropic) failed: %+v", r.Error)
	}
	if r := serveCall(t, a, "jarvis.key.set", `{"provider":"openaicompat","key":"sk-oai-test-key-0123456789abcdef"}`); !r.OK {
		t.Fatalf("jarvis.key.set(openaicompat) failed: %+v", r.Error)
	}
	diag := a.Doctor(t.Context())
	if diag.GeminiConfigured {
		t.Fatal("expected GeminiConfigured=false when only Anthropic and OpenAICompat are set")
	}
	if !diag.ProvidersConfigured["anthropic"] || !diag.ProvidersConfigured["openaicompat"] {
		t.Fatalf("expected ProvidersConfigured[anthropic,openaicompat]=true, got %+v", diag.ProvidersConfigured)
	}
	if diag.ProvidersConfigured["gemini"] {
		t.Fatalf("expected ProvidersConfigured[gemini]=false, got %+v", diag.ProvidersConfigured)
	}
}
