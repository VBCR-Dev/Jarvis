package llmadapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

const (
	defaultOpenAIMaxTokens      = 4096
	openRouterReasoningHeadroom = 4096
	maxSSELineBytes             = 4 * 1024 * 1024
)

// OpenAICompatOptions configures an OpenAI-compatible HTTP adapter (covering
// OpenAI, OpenRouter, Ollama, LM Studio, vLLM, and generic OpenAI-compatible servers).
type OpenAICompatOptions struct {
	Vendor     string
	BaseURL    string
	Resolve    func() (credentials.Secret, error)
	Keyless    bool
	Local      bool
	HTTPClient *http.Client
	Scrub      func(string) string
}

// OpenAICompatAdapter is a native net/http streaming adapter for OpenAI Chat
// Completions and compatible endpoints (OpenRouter, Ollama, LM Studio, vLLM).
type OpenAICompatAdapter struct {
	vendor  string
	baseURL string
	keyless bool
	local   bool
	client  *transport.Client
	scrub   func(string) string
}

var (
	_ llm.Provider                   = (*OpenAICompatAdapter)(nil)
	_ transport.AttemptGatedProvider = (*OpenAICompatAdapter)(nil)
	_ budget.MaxTokensReporter       = (*OpenAICompatAdapter)(nil)
	_ budget.UnbilledRejector        = (*OpenAICompatAdapter)(nil)
	_ llm.ReasoningReplayer          = (*OpenAICompatAdapter)(nil)
)

// NewOpenAICompatAdapter constructs a native direct-HTTP OpenAI-compatible adapter.
func NewOpenAICompatAdapter(opts OpenAICompatOptions) *OpenAICompatAdapter {
	vendor := strings.ToLower(strings.TrimSpace(opts.Vendor))
	if vendor == "" {
		vendor = VendorOpenAICompatible
	}
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		if info, ok := LookupVendor(vendor); ok {
			baseURL = info.DefaultBaseURL
		}
	}
	local := opts.Local || IsLoopbackURL(baseURL)

	headerFn := func() (http.Header, error) {
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		h.Set("Accept", "text/event-stream")
		if vendor == VendorOpenRouter {
			h.Set("HTTP-Referer", "https://github.com/bharathvbcr/Jarvis")
			h.Set("X-Title", "Jarvis")
		}
		if opts.Resolve != nil {
			secret, err := opts.Resolve()
			if err != nil {
				if !opts.Keyless {
					return nil, err
				}
			} else if secret.Present() {
				key, revealErr := secret.Reveal()
				if revealErr != nil {
					return nil, revealErr
				}
				if strings.TrimSpace(key) != "" {
					h.Set("Authorization", "Bearer "+key)
				}
			}
		}
		return h, nil
	}

	client := NewTransportClient(vendor, baseURL, headerFn, local, opts.HTTPClient)
	return &OpenAICompatAdapter{
		vendor:  vendor,
		baseURL: baseURL,
		keyless: opts.Keyless,
		local:   local,
		client:  client,
		scrub:   opts.Scrub,
	}
}

func (a *OpenAICompatAdapter) Name() string               { return a.vendor }
func (a *OpenAICompatAdapter) AttemptGateSupported() bool { return true }
func (a *OpenAICompatAdapter) RejectionUnbilled(status int) bool {
	return rejectionUnbilled(status)
}

// ReplayableOn returns false because OpenAI Chat Completions wires do not
// accept signed reasoning blocks back on subsequent turns.
func (a *OpenAICompatAdapter) ReplayableOn(string, string) bool { return false }

func (a *OpenAICompatAdapter) Capability(model string) (llm.Capability, bool) {
	if strings.TrimSpace(model) == "" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          a.vendor,
		Model:             model,
		ContextWindow:     128_000,
		MaxOutputTokens:   32_768,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	}, true
}

func (a *OpenAICompatAdapter) AppliedMaxTokens(req llm.Request) int {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultOpenAIMaxTokens
	}
	if a.vendor == VendorOpenRouter && req.Effort != "" {
		maxTokens += openRouterReasoningHeadroom
	}
	return maxTokens
}

func (a *OpenAICompatAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("%s: model is required", a.vendor)
	}
	payload, maxTokensApplied, err := a.buildPayload(req, false)
	if err != nil {
		return nil, ScrubError(err, a.scrub)
	}

	resp, err := a.client.Post(ctx, "/chat/completions", payload)
	if err != nil {
		// OpenRouter mandatory-reasoning fallback: if a model rejects
		// reasoning.exclude or explicit reasoning params with HTTP 400, retry
		// with reasoning enabled and headroom preserved.
		if a.vendor == VendorOpenRouter && shouldRetryOpenRouterReasoning(err) {
			fallbackPayload, fallbackMax, buildErr := a.buildPayload(req, true)
			if buildErr == nil {
				resp2, err2 := a.client.Post(ctx, "/chat/completions", fallbackPayload)
				if err2 == nil {
					return newOpenAIStream(resp2, a.vendor, req.Model, fallbackMax, a.scrub), nil
				}
				return nil, ScrubError(err2, a.scrub)
			}
		}
		return nil, ScrubError(err, a.scrub)
	}
	return newOpenAIStream(resp, a.vendor, req.Model, maxTokensApplied, a.scrub), nil
}

func shouldRetryOpenRouterReasoning(err error) bool {
	var tErr *transport.Error
	if !errors.As(err, &tErr) || tErr.Status != http.StatusBadRequest {
		return false
	}
	body := strings.ToLower(tErr.Body)
	return strings.Contains(body, "reasoning") || strings.Contains(body, "mandatory")
}

func (a *OpenAICompatAdapter) buildPayload(req llm.Request, forceOpenRouterReasoning bool) (map[string]any, int, error) {
	msgs := make([]map[string]any, 0, len(req.Messages)+1)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, map[string]any{
			"role":    "system",
			"content": req.System,
		})
	}
	for _, m := range req.Messages {
		encoded, err := encodeOpenAIMessage(m)
		if err != nil {
			return nil, 0, err
		}
		msgs = append(msgs, encoded...)
	}

	maxTokens := a.AppliedMaxTokens(req)
	if forceOpenRouterReasoning && maxTokens < defaultOpenAIMaxTokens+openRouterReasoningHeadroom {
		maxTokens += openRouterReasoningHeadroom
	}

	body := map[string]any{
		"model":      req.Model,
		"messages":   msgs,
		"stream":     true,
		"max_tokens": maxTokens,
	}
	if !a.local {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		body["stop"] = req.Stop
	}
	if len(req.Tools) > 0 {
		toolsWire := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := any(map[string]any{"type": "object", "properties": map[string]any{}})
			if len(bytes.TrimSpace(t.InputSchema)) > 0 {
				var parsed any
				if err := json.Unmarshal(t.InputSchema, &parsed); err != nil {
					return nil, 0, fmt.Errorf("%s: invalid tool schema for %q: %w", a.vendor, t.Name, err)
				}
				params = parsed
			}
			toolsWire = append(toolsWire, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  params,
				},
			})
		}
		body["tools"] = toolsWire
		if req.NoToolCalls {
			body["tool_choice"] = "none"
		}
	}

	switch a.vendor {
	case VendorOllama:
		// Mirror freefall openai_compatible.py: disable Ollama thinking by
		// default unless reasoning effort was explicitly requested.
		if req.Effort == "" {
			body["think"] = false
		} else {
			body["think"] = true
		}
	case VendorOpenRouter:
		if forceOpenRouterReasoning {
			effort := req.Effort
			if effort == "" {
				effort = "low"
			}
			body["reasoning"] = map[string]any{
				"effort": effort,
			}
		} else if req.Effort != "" {
			body["reasoning"] = map[string]any{
				"effort": req.Effort,
			}
		} else {
			body["reasoning"] = map[string]any{
				"exclude": true,
			}
		}
	case VendorOpenAI:
		if req.Effort != "" {
			body["reasoning_effort"] = req.Effort
		}
	}

	return body, maxTokens, nil
}

func encodeOpenAIMessage(m llm.Message) ([]map[string]any, error) {
	switch m.Role {
	case llm.RoleSystem:
		return []map[string]any{{"role": "system", "content": m.Text()}}, nil
	case llm.RoleAssistant:
		var textBuf strings.Builder
		var toolCalls []map[string]any
		for _, block := range m.Content {
			switch b := block.(type) {
			case llm.TextBlock:
				textBuf.WriteString(b.Text)
			case llm.ToolCallBlock:
				args := strings.TrimSpace(string(b.Arguments))
				if args == "" {
					args = "{}"
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   string(b.ID),
					"type": "function",
					"function": map[string]any{
						"name":      b.Name,
						"arguments": args,
					},
				})
			}
		}
		msg := map[string]any{"role": "assistant"}
		if textBuf.Len() > 0 {
			msg["content"] = textBuf.String()
		} else if len(toolCalls) > 0 {
			msg["content"] = nil
		} else {
			msg["content"] = ""
		}
		if len(toolCalls) > 0 {
			msg["tool_calls"] = toolCalls
		}
		return []map[string]any{msg}, nil
	case llm.RoleUser:
		var out []map[string]any
		var parts []map[string]any
		hasNonText := false
		for _, block := range m.Content {
			switch b := block.(type) {
			case llm.TextBlock:
				parts = append(parts, map[string]any{
					"type": "text",
					"text": b.Text,
				})
			case llm.ImageBlock:
				hasNonText = true
				mediaType := b.MediaType
				if mediaType == "" {
					mediaType = "image/png"
				}
				dataURL := "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(b.Data)
				parts = append(parts, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": dataURL,
					},
				})
			case llm.ToolResultBlock:
				var resultText strings.Builder
				var extraImages []llm.ImageBlock
				for _, inner := range b.Content {
					switch ib := inner.(type) {
					case llm.TextBlock:
						resultText.WriteString(ib.Text)
					case llm.ImageBlock:
						extraImages = append(extraImages, ib)
					}
				}
				content := resultText.String()
				if b.IsError && content != "" && !strings.HasPrefix(content, "ERROR:") {
					content = "ERROR: " + content
				}
				out = append(out, map[string]any{
					"role":         "tool",
					"tool_call_id": string(b.ToolCallID),
					"content":      content,
				})
				for _, img := range extraImages {
					hasNonText = true
					mediaType := img.MediaType
					if mediaType == "" {
						mediaType = "image/png"
					}
					dataURL := "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
					parts = append(parts, map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": dataURL,
						},
					})
				}
			}
		}
		if len(parts) > 0 {
			if !hasNonText && len(parts) == 1 {
				out = append(out, map[string]any{
					"role":    "user",
					"content": parts[0]["text"],
				})
			} else {
				out = append(out, map[string]any{
					"role":    "user",
					"content": parts,
				})
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported role %q", m.Role)
	}
}

type openAIStream struct {
	resp             *http.Response
	scanner          *bufio.Scanner
	vendor           string
	model            string
	maxTokensApplied int
	scrub            func(string) string

	pending      []llm.Chunk
	textBuf      strings.Builder
	reasoningBuf strings.Builder
	toolCalls    map[int]*openAIToolCallAccum
	toolOrder    []int
	finishReason string
	usage        llm.Usage
	done         bool
	err          error
}

type openAIToolCallAccum struct {
	id         string
	name       string
	args       strings.Builder
	blockIndex int
	started    bool
}

func newOpenAIStream(resp *http.Response, vendor, model string, maxTokensApplied int, scrub func(string) string) *openAIStream {
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxSSELineBytes)
	return &openAIStream{
		resp:             resp,
		scanner:          scanner,
		vendor:           vendor,
		model:            model,
		maxTokensApplied: maxTokensApplied,
		scrub:            scrub,
		toolCalls:        map[int]*openAIToolCallAccum{},
	}
}

type openAISSEChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (s *openAIStream) Next() (llm.Chunk, error) {
	for {
		if len(s.pending) > 0 {
			ch := s.pending[0]
			s.pending = s.pending[1:]
			return ch, nil
		}
		if s.done {
			if s.err != nil {
				return llm.Chunk{}, s.err
			}
			return llm.Chunk{}, io.EOF
		}
		if !s.scanner.Scan() {
			s.done = true
			if err := s.scanner.Err(); err != nil {
				s.err = ScrubError(fmt.Errorf("%s: reading stream: %w", s.vendor, err), s.scrub)
				return llm.Chunk{}, s.err
			}
			return llm.Chunk{}, io.EOF
		}
		line := strings.TrimSpace(s.scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			s.done = true
			return llm.Chunk{}, io.EOF
		}
		var ev openAISSEChunk
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			s.done = true
			s.err = ScrubError(fmt.Errorf("%s: decoding SSE chunk: %w", s.vendor, err), s.scrub)
			return llm.Chunk{}, s.err
		}
		if ev.Error != nil && ev.Error.Message != "" {
			s.done = true
			s.err = ScrubError(fmt.Errorf("%s: stream error: %s", s.vendor, ev.Error.Message), s.scrub)
			return llm.Chunk{}, s.err
		}
		if ev.Usage != nil {
			s.usage.InputTokens = ev.Usage.PromptTokens
			s.usage.OutputTokens = ev.Usage.CompletionTokens
			if ev.Usage.PromptTokensDetails != nil {
				s.usage.CacheReadTokens = ev.Usage.PromptTokensDetails.CachedTokens
			}
			if ev.Usage.CompletionTokensDetails != nil {
				s.usage.ReasoningTokens = ev.Usage.CompletionTokensDetails.ReasoningTokens
			}
		}
		for _, choice := range ev.Choices {
			if choice.FinishReason != "" {
				s.finishReason = choice.FinishReason
			}
			reasoning := choice.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = choice.Delta.Reasoning
			}
			if reasoning != "" {
				s.reasoningBuf.WriteString(reasoning)
				s.pending = append(s.pending, llm.Chunk{
					Kind:       llm.ChunkReasoning,
					BlockIndex: 0,
					Text:       reasoning,
				})
			}
			if choice.Delta.Content != "" {
				s.textBuf.WriteString(choice.Delta.Content)
				s.pending = append(s.pending, llm.Chunk{
					Kind:       llm.ChunkText,
					BlockIndex: 1,
					Text:       choice.Delta.Content,
				})
			}
			for _, tc := range choice.Delta.ToolCalls {
				acc, exists := s.toolCalls[tc.Index]
				if !exists {
					acc = &openAIToolCallAccum{
						blockIndex: 2 + tc.Index,
					}
					s.toolCalls[tc.Index] = acc
					s.toolOrder = append(s.toolOrder, tc.Index)
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name += tc.Function.Name
				}
				if !acc.started && (acc.id != "" || acc.name != "") {
					acc.started = true
					if acc.id == "" {
						acc.id = fmt.Sprintf("call_%d", tc.Index)
					}
					s.pending = append(s.pending, llm.Chunk{
						Kind:       llm.ChunkToolCallStart,
						BlockIndex: acc.blockIndex,
						ToolCallID: llm.CallID(acc.id),
						ToolName:   acc.name,
					})
				}
				if tc.Function.Arguments != "" {
					acc.args.WriteString(tc.Function.Arguments)
					s.pending = append(s.pending, llm.Chunk{
						Kind:         llm.ChunkToolCallDelta,
						BlockIndex:   acc.blockIndex,
						ToolCallID:   llm.CallID(acc.id),
						ToolName:     acc.name,
						ArgumentsRaw: tc.Function.Arguments,
					})
				}
			}
		}
	}
}

func (s *openAIStream) Response() (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	var content []llm.ContentBlock
	if s.reasoningBuf.Len() > 0 {
		content = append(content, llm.ReasoningBlock{Text: s.reasoningBuf.String()})
	}
	if s.textBuf.Len() > 0 {
		content = append(content, llm.TextBlock{Text: s.textBuf.String()})
	}
	for _, idx := range s.toolOrder {
		acc := s.toolCalls[idx]
		rawArgs := strings.TrimSpace(acc.args.String())
		if rawArgs == "" {
			rawArgs = "{}"
		}
		id := acc.id
		if id == "" {
			id = fmt.Sprintf("call_%d", idx)
		}
		content = append(content, llm.ToolCallBlock{
			ID:        llm.CallID(id),
			Name:      acc.name,
			Arguments: json.RawMessage(rawArgs),
		})
	}
	stop := mapOpenAIFinishReason(s.finishReason, len(s.toolOrder) > 0)
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: s.vendor,
				Model:    s.model,
			},
		},
		StopReason:       stop,
		Usage:            s.usage,
		MaxTokensApplied: s.maxTokensApplied,
	}, nil
}

func (s *openAIStream) Close() error {
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

func mapOpenAIFinishReason(reason string, hasTools bool) llm.StopReason {
	switch reason {
	case "tool_calls", "function_call":
		return llm.StopToolUse
	case "length":
		return llm.StopMaxTokens
	case "content_filter":
		return llm.StopRefusal
	case "stop", "":
		if hasTools {
			return llm.StopToolUse
		}
		return llm.StopEndTurn
	default:
		if hasTools {
			return llm.StopToolUse
		}
		return llm.StopOther
	}
}
