package app

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ReadbackVerdict summarizes the native post-action accessibility readback
// check for one discovery step. Every field is exported and value-typed so
// ownedCopy handles it with no hidden references.
type ReadbackVerdict struct {
	StepID          string `json:"step_id"`
	ActionKind      string `json:"action_kind"`
	Target          string `json:"target,omitempty"`
	Passed          bool   `json:"passed"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
	ExpectedValue   string `json:"expected_value,omitempty"`
	ObservedValue   string `json:"observed_value,omitempty"`
	ToggleBefore    string `json:"toggle_before,omitempty"`
	ToggleAfter     string `json:"toggle_after,omitempty"`
	Focused         bool   `json:"focused,omitempty"`
	Secure          bool   `json:"secure,omitempty"`
	ActiveMenuLayer bool   `json:"active_menu_layer,omitempty"`
	Changed         bool   `json:"changed,omitempty"`
	ElapsedMS       uint64 `json:"elapsed_ms,omitempty"`
}

func discoveryParameterSensitive(name string, params []workflow.Parameter) bool {
	if name == "" {
		return false
	}
	for _, p := range params {
		if p.Name == name && p.Sensitive {
			return true
		}
	}
	return false
}

func discoveryExpectedInputText(val workflow.Value) string {
	switch val.Type {
	case "integer":
		return strconv.FormatInt(val.Integer, 10)
	case "boolean":
		return strconv.FormatBool(val.Boolean)
	default:
		return val.Text
	}
}

func discoveryStepTargetLabel(step workflow.Step, args discoveryStepArgs) string {
	if strings.TrimSpace(args.Name) != "" {
		return strings.TrimSpace(args.Name)
	}
	for _, s := range args.Strategies {
		if strings.TrimSpace(s.Name) != "" {
			return strings.TrimSpace(s.Name)
		}
		if strings.TrimSpace(s.Identifier) != "" {
			return strings.TrimSpace(s.Identifier)
		}
	}
	return step.Target
}

func privacyMatchesTarget(privacy computer.PrivacyPolicy, name, role, identifier string) bool {
	for _, s := range privacy.SensitiveTargets {
		if s.Name != "" && !strings.EqualFold(s.Name, name) {
			continue
		}
		if s.Role != "" && !strings.EqualFold(s.Role, role) {
			continue
		}
		if s.Identifier != "" && !strings.EqualFold(s.Identifier, identifier) {
			continue
		}
		if s.Name != "" || s.Role != "" || s.Identifier != "" {
			return true
		}
	}
	return false
}

func discoveryStepSensitive(step workflow.Step, args discoveryStepArgs, params []workflow.Parameter, privacy computer.PrivacyPolicy, receipt *computer.Receipt) bool {
	if discoveryParameterSensitive(args.Parameter, params) {
		return true
	}
	if privacyMatchesTarget(privacy, args.Name, "", "") || privacyMatchesTarget(privacy, step.Target, "", "") {
		return true
	}
	for _, s := range args.Strategies {
		if privacyMatchesTarget(privacy, s.Name, s.Role, s.Identifier) {
			return true
		}
	}
	if receipt != nil && receipt.Readback != nil && (receipt.Readback.TargetSecure || receipt.Readback.ValueSkippedReason != "") {
		return true
	}
	return false
}

// evaluateDiscoveryReadback verifies that the native broker's post-action
// accessibility readback confirms the executed step. Raw values are never
// included for OS-secure or PrivacyPolicy-protected fields.
func evaluateDiscoveryReadback(
	step workflow.Step,
	args discoveryStepArgs,
	inputs map[string]workflow.Value,
	params []workflow.Parameter,
	privacy computer.PrivacyPolicy,
	receipt *computer.Receipt,
) ReadbackVerdict {
	targetLabel := discoveryStepTargetLabel(step, args)
	verdict := ReadbackVerdict{
		StepID:     step.ID,
		ActionKind: step.Kind,
		Target:     targetLabel,
	}
	switch step.Kind {
	case "extract", "wait", "branch", "conclude":
		verdict.Passed = true
		verdict.Status = "not_applicable"
		return verdict
	}

	sensitive := discoveryStepSensitive(step, args, params, privacy, receipt)
	if receipt == nil || receipt.Readback == nil {
		verdict.Passed = true
		verdict.Status = "unverified_legacy_broker"
		verdict.Secure = sensitive
		verdict.Reason = "broker did not report native post-action readback"
		return verdict
	}

	rb := receipt.Readback
	verdict.Focused = rb.Focused
	verdict.Secure = sensitive || rb.TargetSecure || rb.ValueSkippedReason != ""
	verdict.ActiveMenuLayer = rb.ActiveMenuLayer
	verdict.Changed = rb.Changed
	verdict.ElapsedMS = rb.WaitedMillis
	if rb.PreviousToggleState != nil {
		verdict.ToggleBefore = *rb.PreviousToggleState
	}
	if rb.ToggleState != nil {
		verdict.ToggleAfter = *rb.ToggleState
	}

	switch step.Kind {
	case "set_value":
		if verdict.Secure {
			if !rb.Observed {
				verdict.Passed = false
				verdict.Status = "mismatch"
				verdict.Reason = fmt.Sprintf("post-action readback for secure target %q did not observe target state", targetLabel)
				return verdict
			}
			verdict.Passed = true
			verdict.Status = "skipped_secure"
			verdict.Reason = "raw value readback skipped for secure or privacy-protected field"
			return verdict
		}
		expected := discoveryExpectedInputText(inputs[args.Parameter])
		verdict.ExpectedValue = expected
		if !rb.Observed || rb.TargetValue == nil {
			verdict.Passed = false
			verdict.Status = "mismatch"
			verdict.Reason = fmt.Sprintf("readback mismatch on %q: expected %q, but broker observed no target value", targetLabel, expected)
			return verdict
		}
		observed := *rb.TargetValue
		verdict.ObservedValue = observed
		if observed != expected && strings.TrimSpace(observed) != strings.TrimSpace(expected) {
			verdict.Passed = false
			verdict.Status = "mismatch"
			verdict.Reason = fmt.Sprintf("readback mismatch on %q: expected %q, observed %q", targetLabel, expected, observed)
			return verdict
		}
		verdict.Passed = true
		verdict.Status = "verified"
		return verdict

	case "press":
		if !rb.Observed {
			verdict.Passed = false
			verdict.Status = "mismatch"
			verdict.Reason = fmt.Sprintf("post-action readback for %q did not observe window or target state", targetLabel)
			return verdict
		}
		if rb.PreviousToggleState != nil && rb.ToggleState != nil && *rb.PreviousToggleState == *rb.ToggleState && !rb.Changed {
			verdict.Passed = false
			verdict.Status = "mismatch"
			verdict.Reason = fmt.Sprintf("toggle %q did not change state (remained %q)", targetLabel, *rb.ToggleState)
			return verdict
		}
		if !rb.Changed && !rb.ActiveMenuLayer && !rb.Focused {
			verdict.Passed = false
			verdict.Status = "mismatch"
			verdict.Reason = fmt.Sprintf("press on %q produced no observable UI state change within %dms", targetLabel, rb.WaitedMillis)
			return verdict
		}
		verdict.Passed = true
		verdict.Status = "verified"
		return verdict

	default:
		verdict.Passed = true
		verdict.Status = "not_applicable"
		return verdict
	}
}

// readbackDeltaResult returns a compact JSON tool result built from native
// post-action readback so desktop_step does not need an extra full screenshot
// capture when native readback already observed the post-action delta.
func readbackDeltaResult(verdict ReadbackVerdict, receipt *computer.Receipt) tools.Result {
	payload := struct {
		Mode        string          `json:"mode"`
		ActionID    string          `json:"action_id,omitempty"`
		WindowTitle string          `json:"window_title,omitempty"`
		StateDiff   string          `json:"state_diff,omitempty"`
		Readback    ReadbackVerdict `json:"readback"`
	}{
		Mode:     "native_readback",
		Readback: verdict,
	}
	if receipt != nil {
		payload.ActionID = receipt.ActionID
		if receipt.Readback != nil {
			payload.WindowTitle = receipt.Readback.WindowTitle
			payload.StateDiff = receipt.Readback.StateDiff
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return tools.Result{Text: err.Error(), IsError: true}
	}
	return tools.Result{Text: string(raw)}
}
