package llmrouter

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
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// openAt opens the chat-completions adapter for provider against a test server.
// A hosted vendor is pointed at loopback here, which Credential would answer
// with no key, so the key is handed over directly.
func openAt(t *testing.T, provider, model, url, key string) llm.Provider {
	t.Helper()
	target, err := Target{Provider: provider, Model: model, Endpoint: url}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return newVisionAdapter(target, func() (credentials.Secret, error) {
		if key == "" {
			return credentials.Secret{}, nil
		}
		return credentials.NewSecret(key, "test"), nil
	})
}

// drain reads a stream to its end and returns the assembled response.
func drain(p llm.Provider, req llm.Request) (llm.Response, error) {
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		return llm.Response{}, err
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			return stream.Response()
		} else if err != nil {
			return llm.Response{}, err
		}
	}
}

func sse(t *testing.T, chunks ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func userText(text string) []llm.Message {
	return []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}}
}

func TestLoopbackRequestBypassesProxyAndSendsNoKey(t *testing.T) {
	// Point all proxy env vars at a guaranteed-unreachable address so any request
	// that honours proxy env vars fails immediately.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")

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

	adapter := openAt(t, Ollama, "qwen2.5-vl:7b", srv.URL, "")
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

	adapter := openAt(t, OpenAI, "gpt-4.1", srv.URL, "sk-vendor-0123456789")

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
	if authHeader != "Bearer sk-vendor-0123456789" {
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

	adapter := openAt(t, OpenRouter, "deepseek/deepseek-r1", srv.URL, "sk-proxy-0123456789")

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
	if maxTok, _ := payloads[1]["max_tokens"].(float64); int(maxTok) < 2048+reasoningHeadroom {
		t.Fatalf("fallback max_tokens = %v, want reasoning headroom >= %d", maxTok, 2048+reasoningHeadroom)
	}
	if resp.Message.Text() != "done" {
		t.Fatalf("resp text = %q, want done", resp.Message.Text())
	}
}

// A connection that closes early is a failure: acting on the half that arrived
// would run a tool call the model had not finished.
func TestTruncatedStreamIsAFailure(t *testing.T) {
	srv := sse(t, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"safe_recovery","arguments":"{\"name\":\"Back\"}"}}]}}]}`)
	if resp, err := drain(openAt(t, VLLM, "m", srv.URL, ""), llm.Request{Model: "m", Messages: userText("hi")}); err == nil {
		t.Fatalf("truncated stream accepted: %+v", resp)
	}
}

func TestStreamErrorChunkIsAFailure(t *testing.T) {
	srv := sse(t, `{"error":{"message":"overloaded"}}`, `[DONE]`)
	if _, err := drain(openAt(t, VLLM, "m", srv.URL, ""), llm.Request{Model: "m", Messages: userText("hi")}); err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("err = %v", err)
	}
}

// Some local servers put every call at index 0, or give none at all.
func TestToolCallsWithReusedOrMissingIndex(t *testing.T) {
	for name, chunks := range map[string][]string{
		"reused": {
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"one","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"two","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}`,
		},
		"missing": {
			`{"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"name":"one","arguments":"{}"}},{"id":"b","function":{"name":"two","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := sse(t, append(chunks, "[DONE]")...)
			resp, err := drain(openAt(t, VLLM, "m", srv.URL, ""), llm.Request{Model: "m", Messages: userText("hi")})
			if err != nil {
				t.Fatal(err)
			}
			calls := resp.Message.ToolCalls()
			if len(calls) != 2 || calls[0].Name != "one" || calls[1].Name != "two" || string(calls[1].Arguments) != `{"x":1}` {
				t.Fatalf("calls = %+v", calls)
			}
		})
	}
}

// The screenshot a tool returned must reach the model, in a place this wire
// allows: after every tool message, never between them.
func TestToolResultImagesFollowAllToolMessages(t *testing.T) {
	result := func(id string) llm.ContentBlock {
		return llm.ToolResultBlock{ToolCallID: llm.CallID(id), Content: llm.Content{
			llm.TextBlock{Text: "screen " + id}, llm.ImageBlock{MediaType: "image/png", Data: []byte("png")},
		}}
	}
	msgs, err := encodeVisionMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{result("a"), result("b")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 || msgs[0].Role != "tool" || msgs[1].Role != "tool" || msgs[2].Role != "user" {
		t.Fatalf("messages = %+v", msgs)
	}
	if raw, _ := json.Marshal(msgs[2]); strings.Count(string(raw), "data:image/png;base64,") != 2 {
		t.Fatalf("images lost: %s", raw)
	}
	if _, err := encodeVisionMessage(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ImageBlock{MediaType: "image/bmp", Data: []byte("x")}}}); err == nil {
		t.Fatal("an image this wire cannot carry was accepted")
	}
}

func TestVisionAdapterEmitsPromptCacheKeyAcrossProviders(t *testing.T) {
	const wantKey = "jarvis:discovery:jarvis-desktop-v3:north:bank-demo:drive:0123456789abcdef"
	providers := []string{OpenAI, OpenRouter, XAI, VLLM, OpenAICompat}
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			var captured map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			adapter := openAt(t, provider, "test-model", srv.URL, "sk-test-0123456789")
			resp, err := drain(adapter, llm.Request{
				Model:             "test-model",
				System:            "system instructions",
				Messages:          userText("discover workflow"),
				PromptCacheKey:    wantKey,
				CachePrefixBlocks: 1,
			})
			if err != nil {
				t.Fatalf("drain: %v", err)
			}
			if resp.Message.Text() != "ok" {
				t.Fatalf("text = %q, want ok", resp.Message.Text())
			}
			if got, _ := captured["prompt_cache_key"].(string); got != wantKey {
				t.Fatalf("prompt_cache_key = %q, want %q", got, wantKey)
			}
			raw, _ := json.Marshal(captured)
			if provider == OpenRouter {
				msgs, _ := captured["messages"].([]any)
				if len(msgs) != 2 {
					t.Fatalf("messages len = %d, want 2: %s", len(msgs), raw)
				}
				for idx, role := range []string{"system", "user"} {
					m, _ := msgs[idx].(map[string]any)
					if m["role"] != role {
						t.Fatalf("messages[%d].role = %v, want %q", idx, m["role"], role)
					}
					parts, ok := m["content"].([]any)
					if !ok || len(parts) != 1 {
						t.Fatalf("messages[%d].content = %#v, want 1-element part array", idx, m["content"])
					}
					part, _ := parts[0].(map[string]any)
					cc, _ := part["cache_control"].(map[string]any)
					if cc["type"] != "ephemeral" {
						t.Fatalf("messages[%d] cache_control = %#v, want {type: ephemeral}", idx, part["cache_control"])
					}
				}
			} else if strings.Contains(string(raw), "cache_control") {
				t.Fatalf("provider %s unexpectedly emitted cache_control: %s", provider, raw)
			}
		})
	}
}

func TestVisionAdapterOneShotSuppressesCacheHints(t *testing.T) {
	for _, provider := range []string{OpenAI, OpenRouter} {
		t.Run(provider, func(t *testing.T) {
			var captured map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			adapter := openAt(t, provider, "test-model", srv.URL, "sk-test-0123456789")
			if _, err := drain(adapter, llm.Request{
				Model:             "test-model",
				System:            "system instructions",
				Messages:          userText("one-shot assist"),
				PromptCacheKey:    "jarvis:assist:should-not-send",
				CachePrefixBlocks: 1,
				OneShot:           true,
			}); err != nil {
				t.Fatalf("drain: %v", err)
			}
			if _, ok := captured["prompt_cache_key"]; ok {
				t.Fatalf("OneShot emitted prompt_cache_key: %#v", captured)
			}
			raw, _ := json.Marshal(captured)
			if strings.Contains(string(raw), "cache_control") {
				t.Fatalf("OneShot emitted cache_control: %s", raw)
			}
		})
	}
}

func TestVisionAdapterCacheHintFallback400And422Sticky(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		status   int
		errBody  string
	}{
		{
			name:     "400_prompt_cache_key",
			provider: OpenAICompat,
			status:   http.StatusBadRequest,
			errBody:  `{"error":{"message":"Unrecognized request argument supplied: prompt_cache_key"}}`,
		},
		{
			name:     "422_prompt_cache_key",
			provider: VLLM,
			status:   http.StatusUnprocessableEntity,
			errBody:  `{"detail":[{"type":"extra_forbidden","loc":["body","prompt_cache_key"],"msg":"Extra inputs are not permitted"}]}`,
		},
		{
			name:     "400_openrouter_cache_control",
			provider: OpenRouter,
			status:   http.StatusBadRequest,
			errBody:  `{"error":{"message":"Unsupported field cache_control on content part"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var payloads []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				payloads = append(payloads, string(raw))
				attempts.Add(1)
				if strings.Contains(string(raw), "prompt_cache_key") || strings.Contains(string(raw), "cache_control") {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.errBody)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			adapter := openAt(t, tc.provider, "test-model", srv.URL, "sk-test-0123456789")
			req := llm.Request{
				Model:             "test-model",
				System:            "system instructions",
				Messages:          userText("turn 1"),
				PromptCacheKey:    "jarvis:discovery:key-1",
				CachePrefixBlocks: 1,
			}

			// First turn: sends cache hints, receives 400/422, retries once without them.
			resp, err := drain(adapter, req)
			if err != nil {
				t.Fatalf("turn 1 failed: %v", err)
			}
			if resp.Message.Text() != "ok" {
				t.Fatalf("turn 1 text = %q, want ok", resp.Message.Text())
			}
			if attempts.Load() != 2 {
				t.Fatalf("turn 1 attempts = %d, want 2", attempts.Load())
			}
			if !strings.Contains(payloads[0], "prompt_cache_key") {
				t.Fatalf("attempt 1 should have included prompt_cache_key: %s", payloads[0])
			}
			if strings.Contains(payloads[1], "prompt_cache_key") || strings.Contains(payloads[1], "cache_control") {
				t.Fatalf("attempt 2 (retry) should have stripped cache hints: %s", payloads[1])
			}

			// Second turn on the same adapter: sticky disablement omits cache hints immediately without retrying.
			req.Messages = userText("turn 2")
			resp, err = drain(adapter, req)
			if err != nil {
				t.Fatalf("turn 2 failed: %v", err)
			}
			if resp.Message.Text() != "ok" {
				t.Fatalf("turn 2 text = %q, want ok", resp.Message.Text())
			}
			if attempts.Load() != 3 {
				t.Fatalf("total attempts after turn 2 = %d, want 3 (no retry on turn 2)", attempts.Load())
			}
			if strings.Contains(payloads[2], "prompt_cache_key") || strings.Contains(payloads[2], "cache_control") {
				t.Fatalf("turn 2 should omit cache hints immediately: %s", payloads[2])
			}
		})
	}
}

func TestVisionAdapterCacheHintFallbackGuardrails(t *testing.T) {
	t.Run("persistent_400_retries_at_most_once", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"invalid prompt_cache_key"}}`)
		}))
		defer srv.Close()

		adapter := openAt(t, OpenAI, "gpt-4.1", srv.URL, "sk-test-0123456789")
		_, err := drain(adapter, llm.Request{
			Model:          "gpt-4.1",
			Messages:       userText("hi"),
			PromptCacheKey: "k1",
		})
		if err == nil {
			t.Fatal("expected error from persistent 400")
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2 (initial + at most one retry)", attempts.Load())
		}
	})

	t.Run("unrelated_400_does_not_disable_cache_hints", func(t *testing.T) {
		var attempts atomic.Int32
		var payloads []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			payloads = append(payloads, string(raw))
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":{"message":"context_length_exceeded"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		adapter := openAt(t, OpenAI, "gpt-4.1", srv.URL, "sk-test-0123456789")
		req := llm.Request{
			Model:          "gpt-4.1",
			Messages:       userText("hi"),
			PromptCacheKey: "k1",
		}
		if _, err := drain(adapter, req); err == nil {
			t.Fatal("expected unrelated 400 to fail without retry")
		}
		if attempts.Load() != 1 {
			t.Fatalf("unrelated 400 attempts = %d, want 1", attempts.Load())
		}
		if _, err := drain(adapter, req); err != nil {
			t.Fatalf("second request failed: %v", err)
		}
		if !strings.Contains(payloads[1], `"prompt_cache_key":"k1"`) {
			t.Fatalf("unrelated 400 should not have disabled prompt_cache_key: %s", payloads[1])
		}
	})
}

type recordingAuthorizer struct {
	nextID   atomic.Uint64
	reserved []uint64
	refunded []uint64
	settled  []uint64
	retained []uint64
}

func (a *recordingAuthorizer) Reserve(_ context.Context, _ budget.ReserveRequest) (uint64, error) {
	id := a.nextID.Add(1)
	a.reserved = append(a.reserved, id)
	return id, nil
}

func (a *recordingAuthorizer) TransportResult(_ context.Context, id uint64, _ transport.AttemptResult, refund bool) error {
	if refund {
		a.refunded = append(a.refunded, id)
	}
	return nil
}

func (a *recordingAuthorizer) Settle(_ context.Context, req budget.SettleRequest) (int64, error) {
	a.settled = append(a.settled, req.AttemptID)
	return 100, nil
}

func (a *recordingAuthorizer) Retain(_ context.Context, req budget.RetainRequest) error {
	a.retained = append(a.retained, req.AttemptID)
	return nil
}

func TestVisionAdapterCacheHint400FallbackBudgetSettlement(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		attempts.Add(1)
		if strings.Contains(string(raw), "prompt_cache_key") {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":{"message":"Unknown parameter: prompt_cache_key"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	auth := &recordingAuthorizer{}
	inner := openAt(t, OpenAI, "gpt-4.1", srv.URL, "sk-test-0123456789")
	metered := &budget.Provider{
		Inner:       inner,
		Authorizer:  auth,
		PricePolicy: budget.FixedPricePolicy(budget.Prices{Rates: budget.Rates{Input: 100, Output: 200, CacheWrite: 100, CacheRead: 25}}),
	}

	resp, err := drain(metered, llm.Request{
		Model:          "gpt-4.1",
		Messages:       userText("hello"),
		PromptCacheKey: "jarvis:discovery:test",
	})
	if err != nil {
		t.Fatalf("metered drain: %v", err)
	}
	if resp.Message.Text() != "ok" {
		t.Fatalf("text = %q, want ok", resp.Message.Text())
	}
	if len(auth.reserved) != 2 {
		t.Fatalf("reserved = %v, want 2 attempts", auth.reserved)
	}
	if len(auth.refunded) != 1 || auth.refunded[0] != auth.reserved[0] {
		t.Fatalf("refunded = %v, want [%d] (first rejected attempt refunded)", auth.refunded, auth.reserved[0])
	}
	if len(auth.settled) != 1 || auth.settled[0] != auth.reserved[1] {
		t.Fatalf("settled = %v, want [%d] (second attempt settled)", auth.settled, auth.reserved[1])
	}
}
