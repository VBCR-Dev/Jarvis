package llmadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func TestParseModelSpecAndNormalizeVendor(t *testing.T) {
	tests := []struct {
		name        string
		provider    string
		model       string
		baseURL     string
		wantVendor  string
		wantModel   string
		wantKeyless bool
		wantLocal   bool
		wantBill    bool
		wantErr     bool
	}{
		{
			name:       "empty defaults to gemini",
			wantVendor: VendorGemini,
			wantModel:  DefaultGeminiModel,
			wantBill:   true,
		},
		{
			name:        "fixture",
			provider:    "fixture",
			wantVendor:  VendorFixture,
			wantModel:   DefaultGeminiModel,
			wantKeyless: true,
			wantLocal:   true,
		},
		{
			name:       "anthropic vendor:model",
			provider:   "anthropic:claude-sonnet-4-5",
			wantVendor: VendorAnthropic,
			wantModel:  "claude-sonnet-4-5",
			wantBill:   true,
		},
		{
			name:       "openrouter vendor:model with slash and suffix colon",
			provider:   "openrouter:google/gemini-3.8-flash:free",
			wantVendor: VendorOpenRouter,
			wantModel:  "google/gemini-3.8-flash:free",
			wantBill:   true,
		},
		{
			name:        "ollama with colon tag in model",
			provider:    "ollama:qwen2.5-vl:7b",
			wantVendor:  VendorOllama,
			wantModel:   "qwen2.5-vl:7b",
			wantKeyless: true,
			wantLocal:   true,
		},
		{
			name:        "lmstudio separate model override",
			provider:    "lmstudio",
			model:       "gemma-3-12b",
			wantVendor:  VendorLMStudio,
			wantModel:   "gemma-3-12b",
			wantKeyless: true,
			wantLocal:   true,
		},
		{
			name:        "vllm local",
			provider:    "vllm:meta-llama/Llama-3.2-11B-Vision",
			wantVendor:  VendorVLLM,
			wantModel:   "meta-llama/Llama-3.2-11B-Vision",
			wantKeyless: true,
			wantLocal:   true,
		},
		{
			name:        "openai-compatible remote base URL is billable",
			provider:    "openai-compatible:my-model",
			baseURL:     "https://gateway.example.com/v1",
			wantVendor:  VendorOpenAICompatible,
			wantModel:   "my-model",
			wantKeyless: true,
			wantLocal:   false,
			wantBill:    true,
		},
		{
			name:        "openai-compatible loopback base URL is local and free",
			provider:    "openai-compatible:my-model",
			baseURL:     "http://127.0.0.1:9000/v1",
			wantVendor:  VendorOpenAICompatible,
			wantModel:   "my-model",
			wantKeyless: true,
			wantLocal:   true,
			wantBill:    false,
		},
		{
			name:     "unknown vendor rejected",
			provider: "unknown-vendor:foo",
			wantErr:  true,
		},
		{
			name:     "trailing colon without model rejected",
			provider: "openai:",
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := ParseModelSpec(tc.provider, tc.model, tc.baseURL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got spec=%+v", spec)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if spec.Vendor != tc.wantVendor {
				t.Errorf("Vendor = %q, want %q", spec.Vendor, tc.wantVendor)
			}
			if spec.Model != tc.wantModel {
				t.Errorf("Model = %q, want %q", spec.Model, tc.wantModel)
			}
			if spec.IsKeyless() != tc.wantKeyless {
				t.Errorf("IsKeyless() = %v, want %v", spec.IsKeyless(), tc.wantKeyless)
			}
			if spec.IsLocal() != tc.wantLocal {
				t.Errorf("IsLocal() = %v, want %v", spec.IsLocal(), tc.wantLocal)
			}
			if spec.IsBillable() != tc.wantBill {
				t.Errorf("IsBillable() = %v, want %v", spec.IsBillable(), tc.wantBill)
			}
			norm, err := NormalizeVendor(tc.provider)
			if err != nil || norm != tc.wantVendor {
				t.Errorf("NormalizeVendor(%q) = %q, %v; want %q", tc.provider, norm, err, tc.wantVendor)
			}
		})
	}
}

func TestLoopbackProxyBypassAndLocalTimeout(t *testing.T) {
	// Point all proxy env vars at a guaranteed-unreachable address so any request
	// that honours proxy env vars fails immediately.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

	tr := NewHTTPTransport("http://127.0.0.1:11434/v1", false)
	if tr.Proxy != nil {
		t.Fatal("loopback transport must set Proxy=nil to bypass environment proxies")
	}
	if tr.ResponseHeaderTimeout != LocalReadTimeout {
		t.Fatalf("loopback ResponseHeaderTimeout = %s, want %s", tr.ResponseHeaderTimeout, LocalReadTimeout)
	}

	var gotAuth string
	var gotThink any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotThink = payload["think"]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := NewOpenAICompatAdapter(OpenAICompatOptions{
		Vendor:  VendorOllama,
		BaseURL: srv.URL,
		Keyless: true,
		Local:   true,
	})
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "qwen2.5-vl:7b",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "ping"}}}},
	})
	if err != nil {
		t.Fatalf("loopback request failed (proxy not bypassed?): %v", err)
	}
	defer stream.Close()

	var text strings.Builder
	for {
		ch, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
		if ch.Kind == llm.ChunkText {
			text.WriteString(ch.Text)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("stream.Response: %v", err)
	}
	if text.String() != "ok" || resp.Message.Text() != "ok" {
		t.Fatalf("got text=%q resp=%q, want ok", text.String(), resp.Message.Text())
	}
	if gotAuth != "" {
		t.Fatalf("keyless local request sent Authorization header %q, want empty", gotAuth)
	}
	if gotThink != false {
		t.Fatalf("ollama default think = %#v, want false", gotThink)
	}
}

func TestOpenAICompatVisionToolCallsAndStreaming(t *testing.T) {
	var captured map[string]any
	var authHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_abc\",\"type\":\"function\",\"function\":{\"name\":\"safe_recovery\",\"arguments\":\"{\\\"name\\\":\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Back\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := NewOpenAICompatAdapter(OpenAICompatOptions{
		Vendor:  VendorOpenAI,
		BaseURL: srv.URL,
		Resolve: func() (credentials.Secret, error) {
			return credentials.NewSecret("sk-test-openai-secret-123456", "test"), nil
		},
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:  "gpt-4.1",
		System: "system prompt",
		Messages: []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "inspect screen"},
				llm.ImageBlock{MediaType: "image/png", Data: []byte("fakepng")},
			},
		}},
		Tools: []llm.ToolSchema{{
			Name:        "safe_recovery",
			Description: "press Back",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`),
		}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close()

	var sawStart, sawDelta bool
	for {
		ch, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ch.Kind == llm.ChunkToolCallStart && ch.ToolName == "safe_recovery" {
			sawStart = true
		}
		if ch.Kind == llm.ChunkToolCallDelta {
			sawDelta = true
		}
	}
	if !sawStart || !sawDelta {
		t.Fatalf("expected tool call start and delta chunks, sawStart=%v sawDelta=%v", sawStart, sawDelta)
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("StopReason = %q, want tool_use", resp.StopReason)
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.OutputTokens != 30 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "safe_recovery" || string(calls[0].Arguments) != `{"name":"Back"}` {
		t.Fatalf("unexpected tool calls: %+v", calls)
	}
	if authHeader != "Bearer sk-test-openai-secret-123456" {
		t.Fatalf("unexpected Authorization header: %q", authHeader)
	}
	rawCaptured, _ := json.Marshal(captured)
	if !strings.Contains(string(rawCaptured), "data:image/png;base64,") {
		t.Fatalf("expected vision image data URL in payload: %s", rawCaptured)
	}
}

func TestOpenRouterReasoningHeadroomAndMandatoryFallback(t *testing.T) {
	var attempts atomic.Int32
	var payloads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloads = append(payloads, body)
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"Reasoning is mandatory for this model and cannot be excluded"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning\":\"thinking...\"}},{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := NewOpenAICompatAdapter(OpenAICompatOptions{
		Vendor:  VendorOpenRouter,
		BaseURL: srv.URL,
		Resolve: func() (credentials.Secret, error) {
			return credentials.NewSecret("sk-or-test-1234567890", "test"), nil
		},
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:     "deepseek/deepseek-r1",
		MaxTokens: 2048,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("OpenRouter fallback failed: %v", err)
	}
	defer stream.Close()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2 (mandatory-reasoning fallback)", attempts.Load())
	}
	if maxTok, _ := payloads[1]["max_tokens"].(float64); int(maxTok) < 2048+openRouterReasoningHeadroom {
		t.Fatalf("fallback max_tokens = %v, want reasoning headroom >= %d", maxTok, 2048+openRouterReasoningHeadroom)
	}
	if resp.Message.Text() != "done" {
		t.Fatalf("resp text = %q, want done", resp.Message.Text())
	}
}

func TestAnthropicMessagesVisionToolCallsAndThinkingHeadroom(t *testing.T) {
	var captured map[string]any
	var apiKeyHeader, versionHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		apiKeyHeader = r.Header.Get("x-api-key")
		versionHeader = r.Header.Get("anthropic-version")
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":250,\"output_tokens\":1}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"checking button\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"sig-123\"}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"safe_recovery\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"name\\\":\\\"Dismiss\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":45}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	temp := 0.2
	adapter := NewAnthropicAdapter(AnthropicOptions{
		BaseURL: srv.URL,
		Resolve: func() (credentials.Secret, error) {
			return credentials.NewSecret("sk-ant-test-key-0123456789", "test"), nil
		},
	})
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:       "claude-sonnet-4-5",
		System:      "be safe",
		Effort:      "medium",
		MaxTokens:   1024, // deliberately smaller than thinking budget to verify headroom boost
		Temperature: &temp,
		Messages: []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "recover"},
				llm.ImageBlock{MediaType: "image/png", Data: []byte("pngbytes")},
			},
		}},
		Tools: []llm.ToolSchema{{
			Name:        "safe_recovery",
			Description: "press Back or Dismiss",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
	})
	if err != nil {
		t.Fatalf("Anthropic Stream: %v", err)
	}
	defer stream.Close()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if apiKeyHeader != "sk-ant-test-key-0123456789" || versionHeader != anthropicAPIVersion {
		t.Fatalf("unexpected headers: key=%q version=%q", apiKeyHeader, versionHeader)
	}
	thinking, ok := captured["thinking"].(map[string]any)
	if !ok || thinking["type"] != "enabled" {
		t.Fatalf("expected thinking enabled in payload: %+v", captured)
	}
	budgetTokens := int(thinking["budget_tokens"].(float64))
	maxTokens := int(captured["max_tokens"].(float64))
	if maxTokens < budgetTokens+anthropicMinOutputRoom {
		t.Fatalf("max_tokens=%d must exceed thinking budget=%d by at least %d", maxTokens, budgetTokens, anthropicMinOutputRoom)
	}
	if _, hasTemp := captured["temperature"]; hasTemp {
		t.Fatal("temperature must be omitted when Anthropic extended thinking is enabled")
	}
	rawCaptured, _ := json.Marshal(captured)
	if !strings.Contains(string(rawCaptured), `"type":"image"`) {
		t.Fatalf("expected Anthropic image block in payload: %s", rawCaptured)
	}
	if resp.StopReason != llm.StopToolUse || resp.Usage.InputTokens != 250 || resp.Usage.OutputTokens != 45 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "safe_recovery" || string(calls[0].Arguments) != `{"name":"Dismiss"}` {
		t.Fatalf("unexpected tool calls: %+v", calls)
	}
	var sawReasoning bool
	for _, blk := range resp.Message.Content {
		if r, ok := blk.(llm.ReasoningBlock); ok && r.Text == "checking button" && r.Signature == "sig-123" {
			sawReasoning = true
		}
	}
	if !sawReasoning {
		t.Fatalf("expected signed ReasoningBlock in response: %+v", resp.Message.Content)
	}
}

func TestAdapterErrorScrubsAPIKey(t *testing.T) {
	const secretKey = "sk-super-secret-vendor-key-987654321"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"message":"invalid api key %s"}}`, secretKey)
	}))
	defer srv.Close()

	resolver := credentials.NewResolver()
	RegisterCredentialRequirements(resolver)
	resolver.Set(VendorOpenAI, credentials.NewSecret(secretKey, "test"))
	scrubber := credentials.NewScrubber()
	scrubber.WatchAll(resolver)

	adapter := NewOpenAICompatAdapter(OpenAICompatOptions{
		Vendor:  VendorOpenAI,
		BaseURL: srv.URL,
		Resolve: func() (credentials.Secret, error) { return resolver.Resolve(VendorOpenAI) },
		Scrub:   scrubber.Clean,
	})
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "gpt-4.1",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil {
		t.Fatal("expected HTTP 401 error")
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("error leaked secret key: %s", err.Error())
	}
}

func TestRegistryBuildsAllLiveProviders(t *testing.T) {
	reg := NewRegistry()
	for _, vendor := range SupportedVendors() {
		if vendor == VendorFixture {
			continue
		}
		spec, err := ParseModelSpec(vendor, "", "")
		if err != nil {
			t.Fatalf("ParseModelSpec(%q): %v", vendor, err)
		}
		p, err := reg.Build(spec, BuildOptions{})
		if err != nil {
			t.Fatalf("Registry.Build(%q): %v", vendor, err)
		}
		if p.Name() != vendor {
			t.Errorf("provider.Name() = %q, want %q", p.Name(), vendor)
		}
		if gated, ok := p.(transport.AttemptGatedProvider); !ok || !gated.AttemptGateSupported() {
			t.Errorf("provider %q does not implement AttemptGatedProvider", vendor)
		}
	}
}
