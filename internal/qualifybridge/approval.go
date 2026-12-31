package qualifybridge

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ExpectedForm holds the independently requested synthetic bank parameters
// displayed to the human operator alongside the captured observation.
type ExpectedForm struct {
	Tenant         string `json:"Tenant"`
	MemberID       string `json:"MemberID"`
	SubaccountName string `json:"SubaccountName"`
}

// FormField represents one observed text_field captured on the native form.
type FormField struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	Value    string `json:"Value"`
	Enabled  bool   `json:"Enabled"`
	Editable bool   `json:"Editable"`
}

// VisualApproval binds visual-anchor match metadata into the approval digest.
type VisualApproval struct {
	TargetID     string                `json:"target_id"`
	AnchorSHA256 string                `json:"anchor_sha256"`
	FrameSHA256  string                `json:"frame_sha256,omitempty"`
	Matched      workflow.PixelRect    `json:"matched"`
	ScreenBounds workflow.VisualBounds `json:"screen_bounds"`
	Click        workflow.PixelPoint   `json:"click"`
}

// ApprovalForm is the canonical payload hashed to produce the approval digest.
type ApprovalForm struct {
	RunID         string          `json:"RunID"`
	SessionID     string          `json:"SessionID"`
	ActionID      string          `json:"ActionID"`
	ObservationID string          `json:"ObservationID"`
	TargetID      string          `json:"TargetID"`
	Epoch         uint64          `json:"Epoch"`
	Window        computer.Window `json:"Window"`
	Expected      ExpectedForm    `json:"Expected"`
	Captured      []FormField     `json:"Captured"`
	Visual        *VisualApproval `json:"Visual,omitempty"`
}

// ApprovalPrompt pairs the canonical form with its SHA-256 digest and CLI command.
type ApprovalPrompt struct {
	Form    ApprovalForm `json:"form"`
	Digest  string       `json:"digest"`
	Command string       `json:"command"`
}

func selectorVisualAnchor(sel workflow.Selector) *workflow.VisualAnchor {
	if sel.Visual != nil {
		return sel.Visual
	}
	for _, rung := range sel.Ladder() {
		if rung.Visual != nil {
			return rung.Visual
		}
	}
	return nil
}

func selectorSemanticName(sel workflow.Selector) string {
	if sel.Name != "" {
		return sel.Name
	}
	return sel.Primary().Name
}

// MakeApprovalPrompt builds and hashes an approval prompt for the current
// AwaitingApproval checkpoint, admitting both semantic Confirm creation press
// steps and visual-anchor click steps on the synthetic bank.
func MakeApprovalPrompt(view app.RunView, id string, expected ExpectedForm) (ApprovalPrompt, error) {
	s, o := view.State, view.Observation
	var window computer.Window
	if o != nil {
		window, _ = o.Surface.OSWindow()
	}
	if view.Finished || view.RunID != id || s.RunID != id || s.SessionID == "" || s.Epoch == 0 || s.Phase != workflow.AwaitingApproval || view.PendingActionID == "" || s.Observation.ID == "" || s.Observation.TargetID == "" || !s.Observation.Complete || !s.Observation.Actionable || s.Observation.Matches != 1 || o == nil || !o.Complete || window.PID == 0 || o.ID != s.Observation.ID || o.Epoch != s.Epoch || o.TruncatedReason != "" || len(o.Nodes) > 2000 {
		return ApprovalPrompt{}, errors.New("approval requires a complete, current, uniquely bound native observation")
	}
	if s.StepIndex < 0 || s.StepIndex >= len(view.Capability.Steps) {
		return ApprovalPrompt{}, errors.New("approval step is unavailable")
	}
	step := view.Capability.Steps[s.StepIndex]
	sel := view.Capability.Targets[step.Target]
	anchor := selectorVisualAnchor(sel)
	isVisualClick := step.Kind == "click" && anchor != nil

	// Confirm creation (semantic press) and visual-anchor click are the bank's
	// admitted change controls. Other applications are not refused here for
	// failing that bank rule.
	if view.Capability.Application == app.BankApplication {
		if step.Effect != "change" {
			return ApprovalPrompt{}, errors.New("qualification only admits explicit approval of the synthetic bank's Confirm creation action or visual click target")
		}
		switch step.Kind {
		case "press":
			if selectorSemanticName(sel) != "Confirm creation" {
				return ApprovalPrompt{}, errors.New("qualification only admits explicit approval of the synthetic bank's Confirm creation action")
			}
		case "click":
			if anchor == nil {
				return ApprovalPrompt{}, errors.New("qualification visual click approval requires a visual anchor selector")
			}
		default:
			return ApprovalPrompt{}, errors.New("qualification only admits explicit approval of the synthetic bank's Confirm creation action or visual click target")
		}
	}

	form := ApprovalForm{
		RunID:         id,
		SessionID:     s.SessionID,
		ActionID:      view.PendingActionID,
		ObservationID: o.ID,
		TargetID:      s.Observation.TargetID,
		Epoch:         s.Epoch,
		Window:        window,
		Expected:      expected,
		Captured:      []FormField{},
	}

	if isVisualClick {
		vm := s.Observation.Visual
		if vm == nil || vm.TargetID == "" || vm.TargetID != form.TargetID || vm.AnchorSHA256 == "" || vm.AnchorSHA256 != anchor.SHA256 || vm.Matched.Width == 0 || vm.Matched.Height == 0 || vm.ScreenBounds.Width <= 0 || vm.ScreenBounds.Height <= 0 {
			return ApprovalPrompt{}, errors.New("visual click approval requires a current visual match bound to the capability anchor")
		}
		form.Visual = &VisualApproval{
			TargetID:     vm.TargetID,
			AnchorSHA256: vm.AnchorSHA256,
			FrameSHA256:  vm.FrameSHA256,
			Matched:      vm.Matched,
			ScreenBounds: vm.ScreenBounds,
			Click:        anchor.Click,
		}
	}

	targets := 0
	for _, n := range o.Nodes {
		if !isVisualClick && n.ID == form.TargetID && n.Role == "button" && n.Name == "Confirm creation" && n.Enabled {
			targets++
		}
		if n.Role == "text_field" && n.Value != nil {
			if len(n.ID)+len(n.Name)+len(*n.Value) > 8192 {
				return ApprovalPrompt{}, errors.New("approval form field exceeds display bound")
			}
			form.Captured = append(form.Captured, FormField{
				ID:       n.ID,
				Name:     n.Name,
				Value:    *n.Value,
				Enabled:  n.Enabled,
				Editable: n.Editable,
			})
		}
	}
	if (!isVisualClick && targets != 1) || len(form.Captured) > 64 {
		return ApprovalPrompt{}, errors.New("approval target or form is ambiguous")
	}
	slices.SortFunc(form.Captured, func(a, b FormField) int { return cmp.Compare(a.ID, b.ID) })
	raw, err := json.Marshal(form)
	if err != nil {
		return ApprovalPrompt{}, err
	}
	if len(raw) > 65536 {
		return ApprovalPrompt{}, errors.New("approval form exceeds 64 KiB")
	}
	digest := sha256.Sum256(raw)
	bound := hex.EncodeToString(digest[:])
	return ApprovalPrompt{
		Form:    form,
		Digest:  bound,
		Command: fmt.Sprintf("approve %s %s %d %s %s", id, form.ActionID, form.Epoch, form.ObservationID, bound),
	}, nil
}
