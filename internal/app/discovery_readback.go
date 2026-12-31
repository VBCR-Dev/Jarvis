package app

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	readbackVerified      = "verified"
	readbackSkippedSecure = "skipped_secure"
	// readbackUnverified is a step that ran with nothing to show that it took
	// effect. It is kept, and it is no proof.
	readbackUnverified    = "unverified"
	readbackNotApplicable = "not_applicable"
	// readbackNoEffect is a step that visibly did nothing. It is not kept.
	readbackNoEffect = "no_effect"
	// readbackMismatch is a step whose control did not end up as asked. It bars
	// publishing until the same control passes.
	readbackMismatch = "mismatch"
)

// ReadbackVerdict says whether the accessibility state the broker read back
// after one step confirms the step.
type ReadbackVerdict struct {
	StepID        string
	ActionKind    string
	Target        string
	Passed        bool
	Status        string
	Reason        string
	ExpectedValue string
	ObservedValue string
	Secure        bool

	// control tells apart controls that share a label; before is the fingerprint
	// of the screen the step was sent to.
	control, before string
	selector        workflow.Selector
	// change is a step that changes something. unseen is one the broker looked
	// at and saw no effect of, and stuckAt the toggle state it stayed in.
	change, unseen bool
	stuckAt        string
}

const nothingReadBack = "the broker read nothing back"

func discoveryParameterSensitive(name string, params []workflow.Parameter) bool {
	return slices.ContainsFunc(params, func(p workflow.Parameter) bool { return p.Name == name && p.Sensitive })
}

func discoveryInputText(v workflow.Value) string {
	switch v.Type {
	case "integer":
		return strconv.FormatInt(v.Integer, 10)
	case "boolean":
		return strconv.FormatBool(v.Boolean)
	default:
		return v.Text
	}
}

func selectorLabel(s workflow.Selector) string {
	for _, rung := range append([]workflow.Selector{s}, s.Strategies...) {
		if rung.Name != "" {
			return rung.Name
		}
		if rung.Identifier != "" {
			return rung.Identifier
		}
	}
	return ""
}

func privacyCoversSelector(privacy computer.PrivacyPolicy, s workflow.Selector) bool {
	for _, rung := range append([]workflow.Selector{s}, s.Strategies...) {
		for _, p := range privacy.SensitiveTargets {
			if (p.Name != "" || p.Role != "" || p.Identifier != "") &&
				(p.Name == "" || strings.EqualFold(p.Name, rung.Name)) &&
				(p.Role == "" || rung.Role == "" || strings.EqualFold(p.Role, rung.Role)) &&
				(p.Identifier == "" || rung.Identifier == "" || strings.EqualFold(p.Identifier, rung.Identifier)) {
				return true
			}
		}
	}
	return false
}

// evaluateReadback checks one step against its receipt. The values of a secure
// control, a sensitive parameter or one the privacy policy covers are neither
// compared nor named.
func evaluateReadback(step workflow.Step, target workflow.Selector, inputs map[string]workflow.Value, params []workflow.Parameter, privacy computer.PrivacyPolicy, receipt *computer.Receipt) ReadbackVerdict {
	label := selectorLabel(target)
	if label == "" {
		label = step.Target
	}
	v := ReadbackVerdict{StepID: step.ID, ActionKind: step.Kind, Target: label, control: selectorIdentity(target), selector: target, change: step.Effect == "change"}
	fail := func(status, format string, args ...any) ReadbackVerdict {
		v.Status, v.Reason = status, fmt.Sprintf(format, args...)
		return v
	}
	pass := func(status, reason string) ReadbackVerdict {
		v.Passed, v.Status, v.Reason = true, status, reason
		return v
	}
	// A change that shows no effect may still be on its way. Saying that it did
	// nothing would invite doing it twice.
	unseen := func(reason string) ReadbackVerdict {
		v.unseen = true
		return pass(readbackUnverified, reason+"; do not repeat it before the result is known")
	}
	setsText := step.Kind == "set_value" || step.Kind == "type_text"
	presses := step.Kind == "press" || step.Kind == "click"
	if !setsText && !presses {
		return pass(readbackNotApplicable, "")
	}
	v.Secure = privacyCoversSelector(privacy, target) || (step.Input.Source == "input" && discoveryParameterSensitive(step.Input.Key, params))
	if receipt == nil || receipt.Readback == nil {
		return pass(readbackUnverified, nothingReadBack)
	}
	rb := receipt.Readback
	v.Secure = v.Secure || rb.TargetSecure || rb.ValueSkippedReason != ""
	if !rb.Observed {
		if v.change {
			return unseen(fmt.Sprintf("the state of %q was not observed after the %s", label, step.Kind))
		}
		return fail(readbackMismatch, "the state of %q was not observed after the %s", label, step.Kind)
	}
	if setsText {
		if v.Secure {
			return pass(readbackSkippedSecure, "the value of a protected control is not read back")
		}
		value := step.Input.Literal
		if step.Input.Source == "input" {
			value = inputs[step.Input.Key]
		}
		v.ExpectedValue = discoveryInputText(value)
		if rb.TargetValue == nil {
			return fail(readbackMismatch, "%q should read %q, but no value was observed", label, v.ExpectedValue)
		}
		v.ObservedValue = *rb.TargetValue
		want, got := strings.TrimSpace(v.ExpectedValue), strings.TrimSpace(v.ObservedValue)
		if step.Kind == "type_text" {
			return typedReadback(want, got, rb, pass, fail, label)
		}
		if got != want {
			return fail(readbackMismatch, "%q should read %q, but reads %q", label, v.ExpectedValue, v.ObservedValue)
		}
		return pass(readbackVerified, "")
	}
	stuck := rb.PreviousToggleState != nil && rb.ToggleState != nil && *rb.PreviousToggleState == *rb.ToggleState
	// The broker counts a moved focus and an opened menu as changes. A control
	// that merely has the focus, and a menu that is merely open, may have been so
	// before the press.
	if rb.Changed && !stuck {
		return pass(readbackVerified, "")
	}
	reason := fmt.Sprintf("the %s of %q changed nothing on the screen within %d ms", step.Kind, label, rb.WaitedMillis)
	if stuck {
		reason = fmt.Sprintf("%q stayed %q after the %s", label, *rb.ToggleState, step.Kind)
		v.stuckAt = *rb.ToggleState
	}
	switch {
	case v.change:
		return unseen(reason)
	case rb.Changed:
		return pass(readbackUnverified, reason+", though something else on the screen changed")
	}
	return fail(readbackNoEffect, "%s", reason)
}

// typedReadback judges typed text. Typing adds to what a field holds, so that the
// field contains the text proves nothing if it did before.
func typedReadback(want, got string, rb *computer.ActionReadback, pass func(string, string) ReadbackVerdict, fail func(string, string, ...any) ReadbackVerdict, label string) ReadbackVerdict {
	switch {
	case want == "":
		return pass(readbackUnverified, fmt.Sprintf("no text was given to type into %q", label))
	case !strings.Contains(got, want):
		return fail(readbackMismatch, "%q should contain %q, but reads %q", label, want, got)
	case rb.PreviousValue == nil:
		if rb.Changed {
			return pass(readbackVerified, "")
		}
	case strings.Count(got, want) > strings.Count(*rb.PreviousValue, want), got == want && strings.TrimSpace(*rb.PreviousValue) != want:
		return pass(readbackVerified, "")
	case got == strings.TrimSpace(*rb.PreviousValue) && got != want:
		return fail(readbackNoEffect, "%q reads what it did before the text was typed", label)
	}
	return pass(readbackUnverified, fmt.Sprintf("%q contained the text already, so nothing shows that it was typed", label))
}

// evaluateReadbacks checks the steps of one program that ran against the
// receipts it returned.
func evaluateReadbacks(runID string, steps []workflow.Step, targets map[string]workflow.Selector, inputs map[string]workflow.Value, params []workflow.Parameter, privacy computer.PrivacyPolicy, receipts []computer.Receipt, watch *actionWatch) []ReadbackVerdict {
	byStep := map[string]*computer.Receipt{}
	for i := range receipts {
		byStep[actedStep(receipts[i].ActionID, runID)] = &receipts[i]
	}
	var verdicts []ReadbackVerdict
	for _, step := range steps {
		if v := evaluateReadback(step, targets[step.Target], inputs, params, privacy, byStep[step.ID]); v.Status != readbackNotApplicable {
			if sent, ok := watch.wasSent(step.ID); ok {
				if v.before = sent.screen; sent.control != "" {
					v.control = sent.control
				}
			}
			verdicts = append(verdicts, v)
		}
	}
	return verdicts
}
