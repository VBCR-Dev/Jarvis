package llmadapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	anthropicAPIVersion       = "2023-06-01"
	defaultAnthropicMaxTokens = 4096
	anthropicMinOutputRoom    = 2048
)

// AnthropicOptions configures the native Anthropic Messages API adapter.
type AnthropicOptions struct {
	BaseURL    string
	Resolve    func() (credentials.Secret, error)
	HTTPClient *http.Client
	Scrub      func(string) string
}

// AnthropicAdapter is a native net/http streaming adapter for the Anthropic
// Messages API (/v1/messages).
type AnthropicAdapter struct {
	baseURL string
	client  *transport.Client
	scrub   func(string) string
}

var (
	_ llm.Provider                   = (*AnthropicAdapter)(nil)
	_ transport.AttemptGatedProvider = (*AnthropicAdapter)(nil)
	_ budget.MaxTokensReporter       = (*AnthropicAdapter)(nil)
	_ budget.UnbilledRejector        = (*AnthropicAdapter)(nil)
	_ llm.ReasoningReplayer          = (*AnthropicAdapter)(nil)
)

// NewAnthropicAdapter constructs a native direct-HTTP Anthropic Messages adapter.
func NewAnthropicAdapter(opts AnthropicOptions) *AnthropicAdapter {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = vendorRegistry[VendorAnthropic].DefaultBaseURL
	}
	headerFn := func() (http.Header, error) {
		if opts.Resolve == nil {
			return nil, fmt.Errorf("anthropic: credential resolver is required")
		}
		secret, err := opts.Resolve()
		if err != nil {
			return nil, err
		}
		key, err := secret.Reveal()
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		h.Set("Content-Type", "application/json")
		h.Set("Accept", "text/event-stream")
		h.Set("x-api-key", key)
		h.Set("anthropic-version", anthropicAPIVersion)
		return h, nil
	}
	client := NewTransportClient(VendorAnthropic, baseURL, headerFn, false, opts.HTTPClient)
	return &AnthropicAdapter{
		baseURL: baseURL,
		client:  client,
		scrub:   opts.Scrub,
	}
}

func (a *AnthropicAdapter) Name() string               { return VendorAnthropic }
func (a *AnthropicAdapter) AttemptGateSupported() bool { return true }
func (a *AnthropicAdapter) RejectionUnbilled(status int) bool {
	return rejectionUnbilled(status)
}
func (a *AnthropicAdapter) ReplayableOn(string, string) bool { return true }

func (a *AnthropicAdapter) Capability(model string) (llm.Capability, bool) {
	if strings.TrimSpace(model) == "" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          VendorAnthropic,
		Model:             model,
		ContextWindow:     200_000,
		MaxOutputTokens:   64_000,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	}, true
}

func anthropicThinkingBudget(effort string) int {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return 2048
	case "medium":
		return 8192
	case "high", "max":
		return 16384
	default:
		return 0
	}
}

func (a *AnthropicAdapter) AppliedMaxTokens(req llm.Request) int {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	if budget := anthropicThinkingBudget(req.Effort); budget > 0 {
		minRequired := budget + anthropicMinOutputRoom
		if maxTokens < minRequired {
			maxTokens = minRequired
		}
	}
	return maxTokens
}

func (a *AnthropicAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("anthropic: model is required")
	}
	payload, maxTokensApplied, err := a.buildPayload(req)
	if err != nil {
		return nil, ScrubError(err, a.scrub)
	}
	resp, err := a.client.Post(ctx, "/v1/messages", payload)
	if err != nil {
		return nil, ScrubError(err, a.scrub)
	}
	return newAnthropicStream(resp, req.Model, maxTokensApplied, a.scrub), nil
}

func (a *AnthropicAdapter) buildPayload(req llm.Request) (map[string]any, int, error) {
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem {
			continue
		}
		blocks := encodeAnthropicBlocks(m.Content)
		if len(blocks) == 0 {
			continue
		}
		role := "user"
		if m.Role == llm.RoleAssistant {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{
			"role":    role,
			"content": blocks,
		})
	}

	maxTokens := a.AppliedMaxTokens(req)
	body := map[string]any{
		"model":      req.Model,
		"messages":   msgs,
		"max_tokens": maxTokens,
		"stream":     true,
	}
	if strings.TrimSpace(req.System) != "" {
		body["system"] = req.System
	}
	if budget := anthropicThinkingBudget(req.Effort); budget > 0 {
		body["thinking"] = map[string]any{
			"type":          "enabled",
			"budget_tokens": budget,
		}
		// Anthropic rejects explicit temperature when extended thinking is enabled.
	} else {
		if req.Temperature != nil {
			body["temperature"] = *req.Temperature
		}
		if req.TopP != nil {
			body["top_p"] = *req.TopP
		}
	}
	if len(req.Stop) > 0 {
		body["stop_sequences"] = req.Stop
	}
	if len(req.Tools) > 0 {
		toolsWire := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := any(map[string]any{"type": "object", "properties": map[string]any{}})
			if len(bytes.TrimSpace(t.InputSchema)) > 0 {
				var parsed any
				if err := json.Unmarshal(t.InputSchema, &parsed); err != nil {
					return nil, 0, fmt.Errorf("anthropic: invalid tool schema for %q: %w", t.Name, err)
				}
				schema = parsed
			}
			toolsWire = append(toolsWire, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": schema,
			})
		}
		body["tools"] = toolsWire
		if req.NoToolCalls {
			body["tool_choice"] = map[string]any{"type": "none"}
		}
	}
	return body, maxTokens, nil
}

func encodeAnthropicBlocks(blocks []llm.ContentBlock) []map[string]any {
	out := make([]map[string]any, 0, len(blocks))
	for _, block := range blocks {
		switch b := block.(type) {
		case llm.TextBlock:
			if b.Text == "" {
				continue
			}
			out = append(out, map[string]any{
				"type": "text",
				"text": b.Text,
			})
		case llm.ImageBlock:
			mediaType := b.MediaType
			if mediaType == "" {
				mediaType = "image/png"
			}
			out = append(out, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": mediaType,
					"data":       base64.StdEncoding.EncodeToString(b.Data),
				},
			})
		case llm.ReasoningBlock:
			if b.Redacted && b.Signature != "" {
				out = append(out, map[string]any{
					"type": "redacted_thinking",
					"data": b.Signature,
				})
			} else if b.Signature != "" {
				out = append(out, map[string]any{
					"type":      "thinking",
					"thinking":  b.Text,
					"signature": b.Signature,
				})
			}
		case llm.ToolCallBlock:
			input := any(map[string]any{})
			if len(bytes.TrimSpace(b.Arguments)) > 0 {
				var parsed any
				if err := json.Unmarshal(b.Arguments, &parsed); err == nil {
					input = parsed
				}
			}
			out = append(out, map[string]any{
				"type":  "tool_use",
				"id":    string(b.ID),
				"name":  b.Name,
				"input": input,
			})
		case llm.ToolResultBlock:
			inner := encodeAnthropicBlocks(b.Content)
			item := map[string]any{
				"type":        "tool_result",
				"tool_use_id": string(b.ToolCallID),
				"content":     inner,
			}
			if b.IsError {
				item["is_error"] = true
			}
			out = append(out, item)
		}
	}
	return out
}

type anthropicBlockState struct {
	kind      string
	id        string
	name      string
	text      strings.Builder
	signature strings.Builder
	redacted  bool
}

type anthropicStream struct {
	resp             *http.Response
	scanner          *bufio.Scanner
	model            string
	maxTokensApplied int
	scrub            func(string) string

	pending    []llm.Chunk
	blocks     map[int]*anthropicBlockState
	blockOrder []int
	stopReason string
	usage      llm.Usage
	done       bool
	err        error
}

func newAnthropicStream(resp *http.Response, model string, maxTokensApplied int, scrub func(string) string) *anthropicStream {
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxSSELineBytes)
	return &anthropicStream{
		resp:             resp,
		scanner:          scanner,
		model:            model,
		maxTokensApplied: maxTokensApplied,
		scrub:            scrub,
		blocks:           map[int]*anthropicBlockState{},
	}
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type     string `json:"type"`
		ID       string `json:"id"`
		Name     string `json:"name"`
		Text     string `json:"text"`
		Thinking string `json:"thinking"`
		Data     string `json:"data"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (s *anthropicStream) Next() (llm.Chunk, error) {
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
				s.err = ScrubError(fmt.Errorf("anthropic: reading stream: %w", err), s.scrub)
				return llm.Chunk{}, s.err
			}
			return llm.Chunk{}, io.EOF
		}
		line := strings.TrimSpace(s.scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var ev anthropicSSEEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			s.done = true
			s.err = ScrubError(fmt.Errorf("anthropic: decoding SSE event: %w", err), s.scrub)
			return llm.Chunk{}, s.err
		}
		switch ev.Type {
		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				s.usage.InputTokens = ev.Message.Usage.InputTokens
				s.usage.OutputTokens = ev.Message.Usage.OutputTokens
				s.usage.CacheWriteTokens = ev.Message.Usage.CacheCreationInputTokens
				s.usage.CacheReadTokens = ev.Message.Usage.CacheReadInputTokens
			}
		case "content_block_start":
			if ev.ContentBlock == nil {
				continue
			}
			st := &anthropicBlockState{
				kind: ev.ContentBlock.Type,
				id:   ev.ContentBlock.ID,
				name: ev.ContentBlock.Name,
			}
			if ev.ContentBlock.Type == "redacted_thinking" {
				st.redacted = true
				st.signature.WriteString(ev.ContentBlock.Data)
			}
			s.blocks[ev.Index] = st
			s.blockOrder = append(s.blockOrder, ev.Index)
			switch ev.ContentBlock.Type {
			case "tool_use":
				s.pending = append(s.pending, llm.Chunk{
					Kind:       llm.ChunkToolCallStart,
					BlockIndex: ev.Index,
					ToolCallID: llm.CallID(ev.ContentBlock.ID),
					ToolName:   ev.ContentBlock.Name,
				})
			case "thinking", "redacted_thinking":
				s.pending = append(s.pending, llm.Chunk{
					Kind:       llm.ChunkReasoning,
					BlockIndex: ev.Index,
				})
			}
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			st := s.blocks[ev.Index]
			if st == nil {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				st.text.WriteString(ev.Delta.Text)
				s.pending = append(s.pending, llm.Chunk{
					Kind:       llm.ChunkText,
					BlockIndex: ev.Index,
					Text:       ev.Delta.Text,
				})
			case "thinking_delta":
				st.text.WriteString(ev.Delta.Thinking)
				s.pending = append(s.pending, llm.Chunk{
					Kind:       llm.ChunkReasoning,
					BlockIndex: ev.Index,
					Text:       ev.Delta.Thinking,
				})
			case "signature_delta":
				st.signature.WriteString(ev.Delta.Signature)
			case "input_json_delta":
				st.text.WriteString(ev.Delta.PartialJSON)
				s.pending = append(s.pending, llm.Chunk{
					Kind:         llm.ChunkToolCallDelta,
					BlockIndex:   ev.Index,
					ToolCallID:   llm.CallID(st.id),
					ToolName:     st.name,
					ArgumentsRaw: ev.Delta.PartialJSON,
				})
			}
		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				s.stopReason = ev.Delta.StopReason
			}
			if ev.Usage != nil && ev.Usage.OutputTokens > 0 {
				s.usage.OutputTokens = ev.Usage.OutputTokens
			}
		case "message_stop":
			s.done = true
			return llm.Chunk{}, io.EOF
		case "error":
			s.done = true
			msg := "unknown stream error"
			if ev.Error != nil && ev.Error.Message != "" {
				msg = ev.Error.Message
			}
			s.err = ScrubError(fmt.Errorf("anthropic: %s", msg), s.scrub)
			return llm.Chunk{}, s.err
		}
	}
}

func (s *anthropicStream) Response() (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	content := make([]llm.ContentBlock, 0, len(s.blockOrder))
	hasTools := false
	for _, idx := range s.blockOrder {
		st := s.blocks[idx]
		switch st.kind {
		case "text":
			content = append(content, llm.TextBlock{Text: st.text.String()})
		case "thinking":
			content = append(content, llm.ReasoningBlock{
				Text:      st.text.String(),
				Signature: st.signature.String(),
			})
		case "redacted_thinking":
			content = append(content, llm.ReasoningBlock{
				Signature: st.signature.String(),
				Redacted:  true,
			})
		case "tool_use":
			hasTools = true
			raw := strings.TrimSpace(st.text.String())
			if raw == "" {
				raw = "{}"
			}
			content = append(content, llm.ToolCallBlock{
				ID:        llm.CallID(st.id),
				Name:      st.name,
				Arguments: json.RawMessage(raw),
			})
		}
	}
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: VendorAnthropic,
				Model:    s.model,
			},
		},
		StopReason:       mapAnthropicStopReason(s.stopReason, hasTools),
		Usage:            s.usage,
		MaxTokensApplied: s.maxTokensApplied,
	}, nil
}

func (s *anthropicStream) Close() error {
	if s.resp != nil && s.resp.Body != nil {
		return s.resp.Body.Close()
	}
	return nil
}

func mapAnthropicStopReason(reason string, hasTools bool) llm.StopReason {
	switch reason {
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "refusal":
		return llm.StopRefusal
	case "pause_turn":
		return llm.StopPause
	case "end_turn", "stop_sequence", "":
		if hasTools {
			return llm.StopToolUse
		}
		return llm.StopEndTurn
	default:
		return llm.StopOther
	}
}
