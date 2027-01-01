package llmrouter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	// ToolActBatch executes 1..8 ordered single-line desktop commands in one
	// structured planner tool call.
	ToolActBatch = "act_batch"
	// ToolFinish ends a planner task with a non-empty final answer.
	ToolFinish = "finish"
	// MaxActBatchSteps is the maximum number of ordered commands allowed in a
	// single act_batch tool call (matching Freefall v0.6.0 MAX_STEPS = 8).
	MaxActBatchSteps = 8
)

const (
	actBatchInputSchema = `{"type":"object","properties":{"steps":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":8},"rationale":{"type":"string"}},"required":["steps"],"additionalProperties":false}`
	finishInputSchema   = `{"type":"object","properties":{"answer":{"type":"string","minLength":1}},"required":["answer"],"additionalProperties":false}`
)

// ActBatchArgs is the strictly validated payload for the act_batch planner tool.
type ActBatchArgs struct {
	Steps     []string `json:"steps"`
	Rationale string   `json:"rationale,omitempty"`
}

// FinishArgs is the strictly validated payload for the finish planner tool.
type FinishArgs struct {
	Answer string `json:"answer"`
}

// PlannerToolCall is a validated single structured planner tool call decoded
// from an assistant response.
type PlannerToolCall struct {
	ID       llm.CallID
	Name     string
	ActBatch *ActBatchArgs
	Finish   *FinishArgs
}

// ActBatchToolSchema returns the canonical llm.ToolSchema for act_batch.
func ActBatchToolSchema() llm.ToolSchema {
	return llm.ToolSchema{
		Name:        ToolActBatch,
		Description: "Execute 1 to 8 ordered single-line desktop commands (observe, step {json}, publish {json}, click X Y, wait MS, wait_for \"text\" [MS], wait_gone \"text\" [MS], done) with an optional short rationale. Mutating actions still enforce policy and safety gates.",
		InputSchema: json.RawMessage(actBatchInputSchema),
	}
}

// FinishToolSchema returns the canonical llm.ToolSchema for finish.
func FinishToolSchema() llm.ToolSchema {
	return llm.ToolSchema{
		Name:        ToolFinish,
		Description: "Complete the task with a non-empty final answer after all required actions and publication steps have succeeded.",
		InputSchema: json.RawMessage(finishInputSchema),
	}
}

// PlannerToolSchemas returns the structured planner tools (act_batch and finish)
// for Gemini, Anthropic, OpenAI-compatible, and OpenRouter requests.
func PlannerToolSchemas() []llm.ToolSchema {
	return []llm.ToolSchema{ActBatchToolSchema(), FinishToolSchema()}
}

// IsPlannerTool reports whether name is one of the structured planner tools.
func IsPlannerTool(name string) bool {
	return name == ToolActBatch || name == ToolFinish
}

// IsReasoningOrOpusModel reports whether a model identifier names a reasoning,
// thinking, or Opus-tier model that should auto-enable structured planner tools.
func IsReasoningOrOpusModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	// Strip vendor prefix (e.g., "anthropic/claude-opus-4-6" -> "claude-opus-4-6").
	if _, after, ok := strings.Cut(m, "/"); ok {
		m = after
	}
	for _, needle := range []string{"opus", "thinking", "reason", "qwq", "deepseek-r1"} {
		if strings.Contains(m, needle) {
			return true
		}
	}
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") || strings.HasPrefix(m, prefix+".") {
			return true
		}
	}
	return false
}

// ShouldEnablePlannerTools reports whether structured act_batch and finish
// tools should be enabled for a planner turn: always enabled on escalated turns,
// when reasoning effort is requested, or on reasoning/thinking/Opus models.
func ShouldEnablePlannerTools(model string, escalated bool, effort string) bool {
	if escalated || strings.TrimSpace(effort) != "" {
		return true
	}
	return IsReasoningOrOpusModel(model)
}

// DecodeActBatchArgs strictly decodes and validates act_batch JSON arguments,
// rejecting partial JSON, duplicate JSON keys, unknown fields, empty or >8
// step lists, and multi-line steps.
func DecodeActBatchArgs(raw json.RawMessage) (ActBatchArgs, error) {
	if err := checkStrictJSONObject(raw); err != nil {
		return ActBatchArgs{}, fmt.Errorf("act_batch: %w", err)
	}
	var args ActBatchArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return ActBatchArgs{}, fmt.Errorf("act_batch: %w", err)
	}
	if err := expectEOF(dec); err != nil {
		return ActBatchArgs{}, fmt.Errorf("act_batch: %w", err)
	}
	if len(args.Steps) == 0 {
		return ActBatchArgs{}, errors.New("act_batch: steps must contain 1 to 8 commands")
	}
	if len(args.Steps) > MaxActBatchSteps {
		return ActBatchArgs{}, fmt.Errorf("act_batch: steps has %d commands, maximum is %d", len(args.Steps), MaxActBatchSteps)
	}
	for i, step := range args.Steps {
		if strings.ContainsAny(step, "\r\n") {
			return ActBatchArgs{}, fmt.Errorf("act_batch: step %d must be a single line", i+1)
		}
		if strings.TrimSpace(step) == "" {
			return ActBatchArgs{}, fmt.Errorf("act_batch: step %d must not be empty", i+1)
		}
	}
	return args, nil
}

// DecodeFinishArgs strictly decodes and validates finish JSON arguments,
// rejecting partial JSON, duplicate JSON keys, unknown fields, and empty answers.
func DecodeFinishArgs(raw json.RawMessage) (FinishArgs, error) {
	if err := checkStrictJSONObject(raw); err != nil {
		return FinishArgs{}, fmt.Errorf("finish: %w", err)
	}
	var args FinishArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return FinishArgs{}, fmt.Errorf("finish: %w", err)
	}
	if err := expectEOF(dec); err != nil {
		return FinishArgs{}, fmt.Errorf("finish: %w", err)
	}
	if strings.TrimSpace(args.Answer) == "" {
		return FinishArgs{}, errors.New("finish: answer must be non-empty")
	}
	return args, nil
}

// ValidatePlannerToolResponse enforces the strict single-call contract for
// structured act_batch and finish responses before any step executes.
//
// It returns (nil, nil) if the response contains no act_batch/finish tool calls
// and no malformed planner calls. If any act_batch or finish call is present
// (or malformed), it rejects partial/truncated responses, duplicate JSON keys,
// invalid arguments, and multi-call responses.
func ValidatePlannerToolResponse(resp llm.Response) (*PlannerToolCall, error) {
	for _, bad := range resp.Malformed {
		if IsPlannerTool(bad.Name) || bad.Name == "" {
			return nil, fmt.Errorf("rejected partial or malformed %q tool call: %s", bad.Name, bad.Reason)
		}
	}
	var allCalls []llm.ToolCallBlock
	var plannerCalls []llm.ToolCallBlock
	for _, block := range resp.Message.Content {
		call, ok := block.(llm.ToolCallBlock)
		if !ok {
			continue
		}
		allCalls = append(allCalls, call)
		if IsPlannerTool(call.Name) {
			plannerCalls = append(plannerCalls, call)
		}
	}
	if len(plannerCalls) == 0 {
		return nil, nil
	}
	if len(allCalls) > 1 {
		return nil, fmt.Errorf("multi-call response rejected: structured planner tools require a single tool call per turn (got %d calls)", len(allCalls))
	}
	if resp.StopReason == llm.StopMaxTokens || llm.HitOutputCap(resp.StopReason, resp.Usage.OutputTokens, resp.MaxTokensApplied) {
		return nil, fmt.Errorf("partial %s call rejected: response hit output token limit", plannerCalls[0].Name)
	}
	call := plannerCalls[0]
	switch call.Name {
	case ToolActBatch:
		args, err := DecodeActBatchArgs(call.Arguments)
		if err != nil {
			return nil, err
		}
		return &PlannerToolCall{ID: call.ID, Name: call.Name, ActBatch: &args}, nil
	case ToolFinish:
		args, err := DecodeFinishArgs(call.Arguments)
		if err != nil {
			return nil, err
		}
		return &PlannerToolCall{ID: call.ID, Name: call.Name, Finish: &args}, nil
	default:
		return nil, fmt.Errorf("unsupported planner tool %q", call.Name)
	}
}

func checkStrictJSONObject(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return errors.New("empty JSON arguments")
	}
	if trimmed[0] != '{' {
		return errors.New("arguments must be a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("malformed JSON: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return errors.New("arguments must be a JSON object")
	}
	if err := checkNoDuplicateKeysObject(dec); err != nil {
		return err
	}
	return expectEOF(dec)
}

func checkNoDuplicateKeysObject(dec *json.Decoder) error {
	seen := map[string]struct{}{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("malformed JSON object: %w", err)
		}
		key, ok := tok.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate JSON key %q", key)
		}
		seen[key] = struct{}{}
		if err := checkNoDuplicateKeysValue(dec); err != nil {
			return err
		}
	}
	end, err := dec.Token()
	if err != nil {
		return fmt.Errorf("truncated JSON object: %w", err)
	}
	if d, ok := end.(json.Delim); !ok || d != '}' {
		return errors.New("unterminated JSON object")
	}
	return nil
}

func checkNoDuplicateKeysValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("malformed JSON value: %w", err)
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		return checkNoDuplicateKeysObject(dec)
	case '[':
		for dec.More() {
			if err := checkNoDuplicateKeysValue(dec); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return fmt.Errorf("truncated JSON array: %w", err)
		}
		if ed, ok := end.(json.Delim); !ok || ed != ']' {
			return errors.New("unterminated JSON array")
		}
	}
	return nil
}

func expectEOF(dec *json.Decoder) error {
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON data")
		}
		return fmt.Errorf("malformed trailing JSON: %w", err)
	}
	return nil
}
