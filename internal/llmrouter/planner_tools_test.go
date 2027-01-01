package llmrouter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
)

func TestShouldEnablePlannerTools(t *testing.T) {
	cases := []struct {
		model     string
		escalated bool
		effort    string
		want      bool
	}{
		{"gemini-3.8-flash", false, "", false},
		{"claude-sonnet-5-5", false, "", false},
		{"gpt-4.1", false, "", false},
		{"gemini-3.8-flash", true, "", true},
		{"gemini-3.8-flash", false, "medium", true},
		{"claude-opus-5-6", false, "", true},
		{"anthropic/claude-opus-4-6", false, "", true},
		{"gemini-2.5-pro-thinking", false, "", true},
		{"openai/o3-mini", false, "", true},
		{"o1-preview", false, "", true},
		{"o4-mini", false, "", true},
		{"deepseek/deepseek-r1", false, "", true},
		{"qwen/qwq-32b", false, "", true},
		{"custom-reasoning-model", false, "", true},
	}
	for _, tc := range cases {
		if got := ShouldEnablePlannerTools(tc.model, tc.escalated, tc.effort); got != tc.want {
			t.Errorf("ShouldEnablePlannerTools(%q, escalated=%v, effort=%q) = %v, want %v", tc.model, tc.escalated, tc.effort, got, tc.want)
		}
	}
}

func TestDecodeActBatchAndFinishStrictValidation(t *testing.T) {
	// Valid act_batch with 1..8 steps and optional rationale.
	got, err := DecodeActBatchArgs(json.RawMessage(`{"steps":["observe","wait_for \"Balance\" 2000"],"rationale":"check screen"}`))
	if err != nil {
		t.Fatalf("valid act_batch rejected: %v", err)
	}
	if len(got.Steps) != 2 || got.Rationale != "check screen" {
		t.Fatalf("decoded = %+v", got)
	}

	// Valid finish.
	fin, err := DecodeFinishArgs(json.RawMessage(`{"answer":"Balance is $42.50"}`))
	if err != nil {
		t.Fatalf("valid finish rejected: %v", err)
	}
	if fin.Answer != "Balance is $42.50" {
		t.Fatalf("decoded finish = %+v", fin)
	}

	badBatches := map[string]string{
		"empty":              ``,
		"truncated":          `{"steps":["observe"`,
		"duplicate keys":     `{"steps":["observe"],"steps":["done"]}`,
		"unknown field":      `{"steps":["observe"],"extra":true}`,
		"empty steps":        `{"steps":[]}`,
		"too many steps":     `{"steps":["observe","observe","observe","observe","observe","observe","observe","observe","observe"]}`,
		"multiline step":     `{"steps":["observe\ndone"]}`,
		"blank step":         `{"steps":["   "]}`,
		"trailing json data": `{"steps":["observe"]}{"steps":["done"]}`,
	}
	for name, raw := range badBatches {
		if _, err := DecodeActBatchArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("DecodeActBatchArgs(%s) succeeded, want error", name)
		}
	}

	badFinishes := map[string]string{
		"empty":          ``,
		"truncated":      `{"answer":"done`,
		"duplicate keys": `{"answer":"a","answer":"b"}`,
		"unknown field":  `{"answer":"ok","extra":1}`,
		"empty answer":   `{"answer":"   "}`,
	}
	for name, raw := range badFinishes {
		if _, err := DecodeFinishArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("DecodeFinishArgs(%s) succeeded, want error", name)
		}
	}
}

func TestValidatePlannerToolResponseRejectsMultiCallAndPartial(t *testing.T) {
	// Multi-call: two act_batch calls.
	multi := llm.Response{
		StopReason: llm.StopToolUse,
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c1", Name: ToolActBatch, Arguments: json.RawMessage(`{"steps":["observe"]}`)},
				llm.ToolCallBlock{ID: "c2", Name: ToolFinish, Arguments: json.RawMessage(`{"answer":"done"}`)},
			},
		},
	}
	if _, err := ValidatePlannerToolResponse(multi); err == nil || !strings.Contains(err.Error(), "multi-call") {
		t.Fatalf("multi-call err = %v, want multi-call rejection", err)
	}

	// Partial / truncated via StopMaxTokens.
	partial := llm.Response{
		StopReason: llm.StopMaxTokens,
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c1", Name: ToolActBatch, Arguments: json.RawMessage(`{"steps":["observe"]}`)},
			},
		},
	}
	if _, err := ValidatePlannerToolResponse(partial); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("partial err = %v, want partial rejection", err)
	}

	// Malformed partial call reported by adapter.
	malformed := llm.Response{
		StopReason: llm.StopToolUse,
		Malformed:  []llm.MalformedCall{{ID: "c1", Name: ToolActBatch, Reason: "truncated JSON"}},
	}
	if _, err := ValidatePlannerToolResponse(malformed); err == nil || !strings.Contains(err.Error(), "partial") {
		t.Fatalf("malformed err = %v, want partial rejection", err)
	}
}

func drainStream(t *testing.T, s llm.Stream) llm.Response {
	t.Helper()
	defer s.Close()
	for {
		_, err := s.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
	}
	resp, err := s.Response()
	if err != nil {
		t.Fatalf("stream.Response: %v", err)
	}
	return resp
}

func TestPlannerToolsProviderContracts(t *testing.T) {
	secret := func() (credentials.Secret, error) {
		return credentials.NewSecret("test-secret-0123456789", "test"), nil
	}
	reqFor := func(model string) llm.Request {
		return llm.Request{
			Model:     model,
			MaxTokens: 512,
			Tools:     PlannerToolSchemas(),
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "check balance"}}}},
		}
	}

	t.Run("gemini", func(t *testing.T) {
		var sawTools []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode gemini request: %v", err)
			}
			for _, tool := range body.Tools {
				sawTools = append(sawTools, tool.Name)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Join([]string{
				`event: interaction.created`,
				`data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}`,
				``,
				`event: step.start`,
				`data: {"event_type":"step.start","step":{"type":"function_call","id":"fc_batch_1","name":"act_batch"}}`,
				``,
				`event: step.delta`,
				`data: {"event_type":"step.delta","step":{"type":"function_call","id":"fc_batch_1","name":"act_batch","arguments":{"steps":["observe","wait_for \"Balance\" 1000"],"rationale":"inspect"}}}`,
				``,
				`event: interaction.completed`,
				`data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","usage":{"total_input_tokens":10,"total_output_tokens":5}}}`,
				``,
				`event: done`,
				`data: [DONE]`,
				``,
			}, "\n"))
		}))
		defer srv.Close()

		p := gemini.New(srv.URL, secret)
		stream, err := p.Stream(context.Background(), reqFor("gemini-3.8-flash"))
		if err != nil {
			t.Fatalf("gemini.Stream: %v", err)
		}
		resp := drainStream(t, stream)
		if strings.Join(sawTools, ",") != "act_batch,finish" {
			t.Fatalf("gemini encoded tools = %v, want [act_batch finish]", sawTools)
		}
		parsed, err := ValidatePlannerToolResponse(resp)
		if err != nil || parsed == nil || parsed.ActBatch == nil || len(parsed.ActBatch.Steps) != 2 {
			t.Fatalf("gemini parsed = %+v, err = %v", parsed, err)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		var sawTools []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode anthropic request: %v", err)
			}
			for _, tool := range body.Tools {
				sawTools = append(sawTools, tool.Name)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","usage":{"input_tokens":10,"output_tokens":0}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"finish","input":{}}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"answer\":\"Balance is $42.50\"}"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":8}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n"))
		}))
		defer srv.Close()

		p := anthropic.New(srv.URL, secret)
		stream, err := p.Stream(context.Background(), reqFor("claude-opus-5-6"))
		if err != nil {
			t.Fatalf("anthropic.Stream: %v", err)
		}
		resp := drainStream(t, stream)
		if strings.Join(sawTools, ",") != "act_batch,finish" {
			t.Fatalf("anthropic encoded tools = %v, want [act_batch finish]", sawTools)
		}
		parsed, err := ValidatePlannerToolResponse(resp)
		if err != nil || parsed == nil || parsed.Finish == nil || parsed.Finish.Answer != "Balance is $42.50" {
			t.Fatalf("anthropic parsed = %+v, err = %v", parsed, err)
		}
	})

	for _, tc := range []struct {
		name     string
		provider string
		model    string
	}{
		{"openaicompat", OpenAICompat, "gpt-4.1"},
		{"openrouter", OpenRouter, "anthropic/claude-opus-4-6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sawTools []string
			mode := "valid"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Tools []struct {
						Function struct {
							Name string `json:"name"`
						} `json:"function"`
					} `json:"tools"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode %s request: %v", tc.name, err)
				}
				sawTools = nil
				for _, tool := range body.Tools {
					sawTools = append(sawTools, tool.Function.Name)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				switch mode {
				case "valid":
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"act_batch\",\"arguments\":\"{\\\"steps\\\":[\\\"observe\\\"],\\\"rationale\\\":\\\"look\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				case "dup_keys":
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"act_batch\",\"arguments\":\"{\\\"steps\\\":[\\\"observe\\\"],\\\"steps\\\":[\\\"done\\\"]}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				case "multi_call":
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_3\",\"type\":\"function\",\"function\":{\"name\":\"act_batch\",\"arguments\":\"{\\\"steps\\\":[\\\"observe\\\"]}\"}},{\"index\":1,\"id\":\"call_4\",\"type\":\"function\",\"function\":{\"name\":\"finish\",\"arguments\":\"{\\\"answer\\\":\\\"done\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				}
			}))
			defer srv.Close()

			adapter := newVisionAdapter(Target{Provider: tc.provider, Model: tc.model, Endpoint: srv.URL}, secret)

			// 1. Valid single call.
			stream, err := adapter.Stream(context.Background(), reqFor(tc.model))
			if err != nil {
				t.Fatalf("%s valid Stream: %v", tc.name, err)
			}
			resp := drainStream(t, stream)
			if strings.Join(sawTools, ",") != "act_batch,finish" {
				t.Fatalf("%s encoded tools = %v, want [act_batch finish]", tc.name, sawTools)
			}
			parsed, err := ValidatePlannerToolResponse(resp)
			if err != nil || parsed == nil || parsed.ActBatch == nil || len(parsed.ActBatch.Steps) != 1 {
				t.Fatalf("%s parsed = %+v, err = %v", tc.name, parsed, err)
			}

			// 2. Duplicate JSON keys rejected.
			mode = "dup_keys"
			stream, err = adapter.Stream(context.Background(), reqFor(tc.model))
			if err != nil {
				t.Fatalf("%s dup_keys Stream: %v", tc.name, err)
			}
			resp = drainStream(t, stream)
			if _, err := ValidatePlannerToolResponse(resp); err == nil || !strings.Contains(err.Error(), "duplicate JSON key") {
				t.Fatalf("%s dup_keys err = %v, want duplicate JSON key error", tc.name, err)
			}

			// 3. Multi-call response rejected.
			mode = "multi_call"
			stream, err = adapter.Stream(context.Background(), reqFor(tc.model))
			if err != nil {
				t.Fatalf("%s multi_call Stream: %v", tc.name, err)
			}
			resp = drainStream(t, stream)
			if _, err := ValidatePlannerToolResponse(resp); err == nil || !strings.Contains(err.Error(), "multi-call") {
				t.Fatalf("%s multi_call err = %v, want multi-call error", tc.name, err)
			}
		})
	}
}
