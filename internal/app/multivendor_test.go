package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/llmadapter"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestNormalizeAndConstructAllSupportedDiscoveryProviders(t *testing.T) {
	ledger, err := openCampaignLedger(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	vendors := []string{
		DiscoveryProviderGemini,
		DiscoveryProviderOpenAI,
		DiscoveryProviderAnthropic,
		DiscoveryProviderOpenRouter,
		DiscoveryProviderOllama,
		DiscoveryProviderLMStudio,
		DiscoveryProviderVLLM,
		DiscoveryProviderOpenAICompatible,
		DiscoveryProviderFixture,
	}
	for _, v := range vendors {
		got, err := normalizeDiscoveryProvider(v)
		if err != nil || got != v {
			t.Fatalf("normalizeDiscoveryProvider(%q) = %q, %v", v, got, err)
		}
		spec, err := llmadapter.ParseModelSpec(v, "", "")
		if err != nil {
			t.Fatalf("ParseModelSpec(%q): %v", v, err)
		}
		p, _, err := newDiscoveryLLMProviderForSpec(spec, "", nil, nil, ledger)
		if err != nil || p == nil {
			t.Fatalf("newDiscoveryLLMProviderForSpec(%q) = %v, %v", v, p, err)
		}
		wantLive := v != DiscoveryProviderFixture
		if discoveryLive(v) != wantLive {
			t.Fatalf("discoveryLive(%q) = %v, want %v", v, discoveryLive(v), wantLive)
		}
	}
}

func TestMultiVendorBudgetMeteringCloudVsLocalZeroCost(t *testing.T) {
	// 1. Billable cloud providers (OpenAI, Anthropic, OpenRouter) meter spend against the ledger.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cloudRoot := t.TempDir()
	cloudLedger, err := openCampaignLedger(t.Context(), cloudRoot)
	if err != nil {
		t.Fatal(err)
	}
	cloudSpec := llmadapter.ModelSpec{
		Vendor:  llmadapter.VendorOpenAI,
		Model:   "gpt-4.1",
		BaseURL: "https://api.openai.com/v1",
	}
	// Verify Estimate succeeds and returns a positive reservation for cloud models.
	cloudInner := llmadapter.NewOpenAICompatAdapter(llmadapter.OpenAICompatOptions{
		Vendor:  llmadapter.VendorOpenAI,
		BaseURL: srv.URL,
		Resolve: func() (credentials.Secret, error) {
			return credentials.NewSecret("sk-test-openai-budget-123456", "test"), nil
		},
	})
	metered := wrapProviderWithBudget(cloudSpec, cloudInner, cloudLedger)
	bp, ok := metered.(*budget.Provider)
	if !ok {
		t.Fatalf("expected cloud provider to be wrapped in *budget.Provider, got %T", metered)
	}
	est, err := bp.Estimate(llm.Request{Model: "gpt-4.1", MaxTokens: 2048})
	if err != nil || est <= 0 {
		t.Fatalf("cloud Estimate = %d, %v; want positive nano-USD", est, err)
	}
	stream, err := bp.Stream(t.Context(), llm.Request{
		Model:     "gpt-4.1",
		MaxTokens: 2048,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatalf("cloud Stream: %v", err)
	}
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stream.Response(); err != nil {
		t.Fatal(err)
	}
	_ = stream.Close()

	cloudSnap, err := cloudLedger.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if cloudSnap.SpentNanoUSD <= 0 {
		t.Fatalf("expected positive cloud spend, got %+v", cloudSnap)
	}

	// 2. Local loopback Ollama server records zero cloud spend.
	localRoot := t.TempDir()
	localLedger, err := openCampaignLedger(t.Context(), localRoot)
	if err != nil {
		t.Fatal(err)
	}
	localSpec, err := llmadapter.ParseModelSpec("ollama:qwen2.5-vl:7b", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	localProvider, _, err := newDiscoveryLLMProviderForSpec(localSpec, "", nil, nil, localLedger)
	if err != nil {
		t.Fatal(err)
	}
	if _, isBudgeted := localProvider.(*budget.Provider); isBudgeted {
		t.Fatal("local Ollama provider must not charge cloud budget")
	}
	localStream, err := localProvider.Stream(t.Context(), llm.Request{
		Model:    localSpec.Model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatalf("local Stream: %v", err)
	}
	for {
		if _, err := localStream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := localStream.Response(); err != nil {
		t.Fatal(err)
	}
	_ = localStream.Close()

	localSnap, err := localLedger.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if localSnap.CommittedNanoUSD() != 0 {
		t.Fatalf("local provider recorded non-zero cloud spend: %+v", localSnap)
	}
}

func TestKeySetStoresCredentialsByVendor(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input, send := io.Pipe()
	output, receive := io.Pipe()
	defer input.Close()
	defer send.Close()
	defer output.Close()
	defer receive.Close()
	server := serve.New(receive, serve.Options{HardRules: true, Modules: []serve.Module{a}})
	go func() { _ = server.Serve(ctx, input) }()
	dec := json.NewDecoder(output)
	enc := json.NewEncoder(send)

	sendRPC := func(id, op string, params any) serve.Response {
		t.Helper()
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(serve.Request{ID: id, Op: op, Params: raw}); err != nil {
			t.Fatal(err)
		}
		var resp serve.Response
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	if resp := sendRPC("h", "hello", map[string]any{"protocol": 1, "host": "multi-vendor-test"}); !resp.OK {
		t.Fatalf("hello failed: %+v", resp)
	}

	for _, vendor := range []string{"anthropic", "openai", "openrouter", "openai-compatible"} {
		resp := sendRPC("k-"+vendor, "jarvis.key.set", map[string]string{
			"provider": vendor,
			"key":      "test-" + vendor + "-secret-0123456789",
		})
		if !resp.OK || string(resp.Result) != `{"configured":true}` {
			t.Fatalf("jarvis.key.set(%s) = %+v", vendor, resp)
		}
		sec, err := a.credentials.Resolve(vendor)
		if err != nil || sec.Source() != "workbench-memory" {
			t.Fatalf("Resolve(%s) = source %q, err=%v", vendor, sec.Source(), err)
		}
	}

	if resp := sendRPC("k-bad", "jarvis.key.set", map[string]string{
		"provider": "bogus-vendor",
		"key":      "test-bogus-secret-0123456789",
	}); resp.OK {
		t.Fatalf("expected error for bogus vendor, got %+v", resp)
	}
}

func TestAssistWithKeylessLocalOllamaProvider(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"safe_recovery\",\"arguments\":\"{\\\"name\\\":\\\"Back\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	a, e, fake, _ := newAssistTestApp(t, false, []computer.Node{
		{ID: "btn-back", Role: "button", Name: "Back", Enabled: true},
	})
	fake.obs.Screenshot.Base64 = base64.StdEncoding.EncodeToString([]byte("fakepng"))

	if err := a.AssistWithOptions("run-1", AssistOptions{
		Provider: "ollama:qwen2.5-vl:7b",
		BaseURL:  srv.URL,
	}); err != nil {
		t.Fatalf("AssistWithOptions(ollama) failed without GEMINI_API_KEY: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.mu.Lock()
		running := e.assistanceRunning
		status := e.view.Assistance
		e.mu.Unlock()
		if !running && status != "running" {
			if !strings.Contains(status, "safe recovery admitted") {
				t.Fatalf("unexpected assistance status: %q", status)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if gotAuth != "" {
		t.Fatalf("local Ollama assist sent Authorization header %q, want empty", gotAuth)
	}
	if gotModel != "qwen2.5-vl:7b" {
		t.Fatalf("local Ollama assist used model %q, want qwen2.5-vl:7b", gotModel)
	}
	controls := fake.sentControls()
	if len(controls) != 1 || controls[0].Action.TargetID != "btn-back" {
		t.Fatalf("unexpected sent controls: %+v", controls)
	}
}

func TestDoctorReportsActiveVendorPassAndWarnWithoutGeminiKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")

	// 1. Keyless local provider (ollama) passes without any API key.
	ollamaDiag := finalizeDiagnostic(Diagnostic{
		Platform:           "linux",
		Architecture:       "amd64",
		Binaries:           map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:             "not_linked",
		GeminiConfigured:   false,
		ActiveProvider:     llmadapter.VendorOllama,
		ProviderConfigured: true,
		Broker:             json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`),
	})
	if !ollamaDiag.Ready {
		t.Fatalf("expected ollama diagnostic Ready=true, checks=%+v", ollamaDiag.Checks)
	}
	ollamaCheck := checkByID(t, ollamaDiag.Checks, "model_credential")
	if ollamaCheck.Status != DiagnosticStatusPass {
		t.Fatalf("ollama credential check = %+v, want pass", ollamaCheck)
	}

	// 2. Unconfigured Anthropic warns with ANTHROPIC_API_KEY remediation.
	unconfiguredAnthropic := finalizeDiagnostic(Diagnostic{
		Platform:           "linux",
		Architecture:       "amd64",
		Binaries:           map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:             "not_linked",
		GeminiConfigured:   false,
		ActiveProvider:     llmadapter.VendorAnthropic,
		ProviderConfigured: false,
		Broker:             json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`),
	})
	anthWarn := checkByID(t, unconfiguredAnthropic.Checks, "model_credential")
	if anthWarn.Status != DiagnosticStatusWarn || !strings.Contains(anthWarn.Remediation, "ANTHROPIC_API_KEY") {
		t.Fatalf("unconfigured anthropic check = %+v, want warn with ANTHROPIC_API_KEY", anthWarn)
	}

	// 3. Configured Anthropic passes even when GEMINI_API_KEY is absent.
	configuredAnthropic := finalizeDiagnostic(Diagnostic{
		Platform:           "linux",
		Architecture:       "amd64",
		Binaries:           map[string]bool{"broker": true, "bank": true, "verifier": true},
		Gusset:             "not_linked",
		GeminiConfigured:   false,
		ActiveProvider:     llmadapter.VendorAnthropic,
		ProviderConfigured: true,
		Broker:             json.RawMessage(`{"protocol_version":1,"platform":"linux","session":"x11","accessibility":{"backend":"atspi","state":"enabled"},"screen_capture":{"backend":"x11_get_image","state":"available"}}`),
	})
	anthPass := checkByID(t, configuredAnthropic.Checks, "model_credential")
	if anthPass.Status != DiagnosticStatusPass {
		t.Fatalf("configured anthropic check = %+v, want pass", anthPass)
	}
}
