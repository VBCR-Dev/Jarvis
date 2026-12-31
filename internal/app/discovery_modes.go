package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const guideOverlaySchema = `{"type":"object","properties":{"verb":{"type":"string","enum":["highlight","pointer","callout","clear"]},"bounds":{"type":"object","properties":{"x":{"type":"number"},"y":{"type":"number"},"width":{"type":"number"},"height":{"type":"number"}},"required":["x","y","width","height"],"additionalProperties":false},"x":{"type":"number"},"y":{"type":"number"},"label":{"type":"string"},"color":{"type":"string"},"duration_ms":{"type":"integer","minimum":0}},"required":["verb"],"additionalProperties":false}`

type discoveryOverlayArgs struct {
	Verb       string           `json:"verb"`
	Bounds     *computer.Bounds `json:"bounds,omitempty"`
	X          *float64         `json:"x,omitempty"`
	Y          *float64         `json:"y,omitempty"`
	Label      string           `json:"label,omitempty"`
	Color      string           `json:"color,omitempty"`
	DurationMS uint64           `json:"duration_ms,omitempty"`
}

const guideOverlayTool = "desktop_guide_overlay"

// maxGuideOverlays bounds what one discovery may draw.
const maxGuideOverlays = 200

// discoveryModePrompt tells the planner what its steps do in this mode.
func discoveryModePrompt(mode computer.SessionMode) string {
	switch mode {
	case computer.ModeDryRun:
		return "\nThis is a dry run. Steps are checked and recorded as a plan, and none is carried out, so the screen does not change and an extract returns no value. Plan every step of the task, then publish the plan once."
	case computer.ModeGuide:
		return "\nThis is guide mode. A person operates the application. Observe, then point at the next control with desktop_guide_overlay. Steps that act are refused and nothing can be published."
	case computer.ModeBackground:
		return "\nThis is background mode. The window is never focused, so only actions that the accessibility interface carries out are available."
	}
	return ""
}

// holdForMode answers a compiled part of the discovery that this mode does not
// carry out. A dry run records it as a plan and a guide refuses it. ok is false
// when the program should run.
func (x *discoveryExecutor) holdForMode(compiled compiledDiscoveryPlan) (discoveryToolResult, bool) {
	switch x.mode {
	case computer.ModeDryRun:
		// What a live run would refuse is refused here too.
		if err := validateProgram(compiled.Program, x.binding.Profile, x.binding.Policy, x.unattended); err != nil {
			return toolError("%s", x.clean(err.Error())), true
		}
		ids := make([]string, 0, len(compiled.Steps))
		for _, step := range compiled.Steps {
			if err := x.recordStep("dry_run_step", "dry_run", step, compiled, time.Time{}, time.Time{}, ""); err != nil {
				return toolError("%s", x.clean(err.Error())), true
			}
			ids = append(ids, step.ID)
		}
		x.keep(compiled)
		x.committed++
		raw, err := json.Marshal(struct {
			Mode       computer.SessionMode `json:"mode"`
			Steps      []string             `json:"step_ids"`
			Dispatched bool                 `json:"dispatched"`
		}{x.mode, ids, false})
		if err != nil {
			return toolError("%s", x.clean(err.Error())), true
		}
		return discoveryToolResult{Result: tools.Result{Text: string(raw)}}, true
	case computer.ModeGuide:
		for _, step := range compiled.Steps {
			if computer.IsGuideVerb(step.Kind) || observingStep(step.Kind) {
				continue
			}
			reason := fmt.Sprintf("guide mode blocks mutating verb %q; point the person at the control with desktop_guide_overlay", step.Kind)
			if err := x.recordStep("guide_verb_blocked", "guide_guard", step, compiled, time.Time{}, time.Time{}, reason); err != nil {
				return toolError("%s", x.clean(err.Error())), true
			}
			return toolError("%s", reason), true
		}
	}
	return discoveryToolResult{}, false
}

// keep adds steps to what the discovery may publish or plan.
func (x *discoveryExecutor) keep(compiled compiledDiscoveryPlan) {
	for _, step := range compiled.Steps {
		if selector, ok := compiled.Targets[step.Target]; ok {
			x.targets[step.Target] = selector
		}
	}
	x.steps = append(x.steps, compiled.Steps...)
}

// recordStep journals the six clocks of one planned step.
func (x *discoveryExecutor) recordStep(kind, stage string, step workflow.Step, compiled compiledDiscoveryPlan, dispatchStart, dispatchEnd time.Time, reason string) error {
	timing := x.noteClock(x.clocks.finalize(x.mode, step.ID, compiled.Targets[step.Target].Primary().Name, dispatchStart, dispatchEnd))
	return x.record(computer.Record{SchemaVersion: computer.RecordSchemaV2, Kind: kind, Stage: stage, StepKind: step.Kind, ActionID: x.session.RunID + ":" + step.ID, Actor: "discovery", Epoch: x.session.Epoch, Timing: &timing, Reason: x.clean(reason)})
}

func (x *discoveryExecutor) noteClock(t computer.ActionTiming) computer.ActionTiming {
	t = t.Scrub(x.clean)
	x.progress(func(p *DiscoveryProgress) { p.Clocks.add(t) })
	return t
}

// overlay draws one click-through guide overlay. The broker draws it only on a
// session it attached in guide mode.
func (x *discoveryExecutor) overlay(ctx context.Context, args discoveryOverlayArgs) discoveryToolResult {
	if x.mode != computer.ModeGuide {
		return toolError("desktop_guide_overlay is available in guide mode only")
	}
	drawer, ok := x.desktop.(computer.Overlayer)
	if !ok {
		return toolError("this desktop cannot draw guide overlays")
	}
	if x.overlays >= maxGuideOverlays {
		return toolError("%d overlay limit reached", maxGuideOverlays)
	}
	x.overlays++
	cmd := computer.OverlayCommand{
		ActionID: fmt.Sprintf("%s:overlay_%02d", x.session.RunID, x.overlays),
		Verb:     args.Verb, Bounds: args.Bounds, X: args.X, Y: args.Y,
		Label: args.Label, Color: args.Color, DurationMS: args.DurationMS,
	}.Scrub(x.clean)
	if x.last != nil {
		cmd.ObservationID = x.last.ID
	}
	if err := cmd.Validate(); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	start := time.Now()
	receipt, err := drawer.ShowOverlay(ctx, x.session, cmd)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	timing := x.noteClock(x.clocks.finalize(x.mode, "overlay_"+args.Verb, cmd.Label, start, time.Now()))
	if err = x.record(computer.Record{SchemaVersion: computer.RecordSchemaV2, Kind: "guide_overlay", Stage: "guide_overlay", StepKind: args.Verb, ActionID: cmd.ActionID, Actor: "discovery", Epoch: x.session.Epoch, Timing: &timing}); err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	return discoveryToolResult{Result: tools.Result{Text: string(raw)}}
}

// planOnly writes the capability a dry run planned. Nothing of it ran, so it is
// kept beside the evidence and never enters the catalog.
func (x *discoveryExecutor) planOnly(capability workflow.Capability) error {
	raw, err := json.MarshalIndent(capability, "", "  ")
	if err != nil {
		return err
	}
	program, err := workflow.Compile(raw)
	if err != nil {
		return err
	}
	if err = validateProgram(program, x.binding.Profile, x.binding.Policy, x.unattended); err != nil {
		return err
	}
	if x.recorder == nil {
		return errors.New("a dry run needs an evidence directory for its plan")
	}
	return writeAtomic(filepath.Join(x.recorder.dir, plannedCapabilityFile), program.Bytes())
}

const plannedCapabilityFile = "planned-capability.json"

// discoveryClocks remembers when the last capture and the last model answer
// happened, so an action's timing covers the whole path from pixels to input.
type discoveryClocks struct {
	mu                       sync.Mutex
	captureStart, captureEnd time.Time
	requestSent, inferenceAt time.Time
}

func (c *discoveryClocks) noteCapture(start, end time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.captureStart, c.captureEnd = start, end
	c.mu.Unlock()
}

func (c *discoveryClocks) noteRequest(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.requestSent, c.inferenceAt = at, time.Time{}
	c.mu.Unlock()
}

// noteAnswer marks the first command the model gave for the latest request.
func (c *discoveryClocks) noteAnswer(at time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.inferenceAt.IsZero() {
		c.inferenceAt = at
	}
	c.mu.Unlock()
}

func (c *discoveryClocks) finalize(mode computer.SessionMode, action, label string, dispatchStart, dispatchEnd time.Time) computer.ActionTiming {
	now := time.Now()
	responded := time.Time{}
	if !dispatchEnd.IsZero() {
		responded = now // the caller has seen the application's answer
	}
	clock := computer.NewActionClock(action, string(mode))
	clock.SetLabel(label)
	if c == nil {
		clock.SetStageTimes(now, now, now, now, dispatchStart, dispatchEnd, responded, now)
		return clock.Build()
	}
	c.mu.Lock()
	capStart, capEnd, sent, answered := c.captureStart, c.captureEnd, c.requestSent, c.inferenceAt
	c.mu.Unlock()
	if capStart.IsZero() {
		capStart, capEnd = sent, sent
		if capStart.IsZero() {
			capStart, capEnd = now, now
		}
	}
	if sent.IsZero() || sent.Before(capEnd) {
		sent = capEnd // this capture was not sent to a model
	}
	if answered.Before(sent) {
		answered = sent
	}
	clock.SetStageTimes(capStart, capEnd, sent, answered, dispatchStart, dispatchEnd, responded, now)
	return clock.Build()
}
