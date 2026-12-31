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
