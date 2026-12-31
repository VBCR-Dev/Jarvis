package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func validTestPNG(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 100, 100))); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

type fakePlanDesktop struct {
	observeCalls atomic.Int32
	actCalls     atomic.Int32
	nodes        []computer.Node
	actErr       error
	pngBase64    string
}

func (d *fakePlanDesktop) Observe(_ context.Context, s computer.Session) (computer.Observation, error) {
	n := d.observeCalls.Add(1)
	return computer.Observation{
		ID:       "obs-" + string(rune('0'+n)),
		Epoch:    s.Epoch,
		Complete: true,
		Surface:  s.EffectiveSurface(),
		Nodes:    d.nodes,
		Screenshot: &computer.Screenshot{
			MIMEType: "image/png",
			Base64:   d.pngBase64,
			Width:    100,
			Height:   100,
		},
	}, nil
}

func (d *fakePlanDesktop) Resolve(_ context.Context, _ computer.Session, _ string, sel computer.Selector) (computer.Node, error) {
	for _, n := range d.nodes {
		if (sel.Name == "" || n.Name == sel.Name) && (sel.Role == "" || n.Role == sel.Role) {
			return n, nil
		}
	}
	return computer.Node{}, errors.New("target not found")
}

func (d *fakePlanDesktop) Act(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	d.actCalls.Add(1)
	if d.actErr != nil {
		return computer.Receipt{}, d.actErr
	}
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
}

func (d *fakePlanDesktop) Approve(_ context.Context, _ computer.Session, _ computer.Action) (string, error) {
	return "approved", nil
}

func (d *fakePlanDesktop) Control(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (d *fakePlanDesktop) Resume(_ context.Context, s computer.Session, _ string) (computer.Session, error) {
	s.Epoch++
	return s, nil
}

func (d *fakePlanDesktop) HumanAct(_ context.Context, _ computer.Session, a computer.Action) (computer.Receipt, error) {
	return computer.Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
}

func TestCompileDiscoveryPlanCompilesMultiStepIntoOneProgram(t *testing.T) {
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	planSteps := []discoveryStepArgs{
		{Kind: "set_value", Name: "Member ID", Parameter: "member_id", Rationale: "Member ID field", Stability: "semantic"},
		{Kind: "press", Name: "Search", Rationale: "Search button", Stability: "semantic"},
		{Kind: "extract", Name: "Balance", Output: "balance", OutputType: "money", Rationale: "Balance output", Stability: "semantic"},
	}

	compiled, err := compileDiscoveryPlan(testBankBinding(t), params, planSteps, inputs, 0)
	if err != nil {
		t.Fatalf("compileDiscoveryPlan: %v", err)
	}
	if compiled.Program == nil {
		t.Fatal("expected compiled workflow.Program")
	}
	if compiled.ActionCount != 3 || len(compiled.Steps) != 3 {
		t.Fatalf("action count=%d steps=%d, want 3", compiled.ActionCount, len(compiled.Steps))
	}
	if len(compiled.Capability.Steps) != 3 {
		t.Fatalf("expected 3 executable steps without redundant checkpoint after extract, got %d", len(compiled.Capability.Steps))
	}
}

func TestCompileDiscoveryPlanEnforcesMutatingBoundary(t *testing.T) {
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	// Multiple mutating actions in one plan must be refused.
	twoMutations := []discoveryStepArgs{
		{Kind: "press", Name: "Confirm creation", Rationale: "First confirm", Stability: "semantic"},
		{Kind: "press", Name: "Confirm creation", Rationale: "Second confirm", Stability: "semantic"},
	}
	if _, err := compileDiscoveryPlan(testBankBinding(t), params, twoMutations, inputs, 0); err == nil {
		t.Fatal("expected error for two mutating actions in one plan")
	}

	// A UI action following a mutating action in the same plan must be refused.
	actionAfterMutation := []discoveryStepArgs{
		{Kind: "press", Name: "Confirm creation", Rationale: "Confirm button", Stability: "semantic"},
		{Kind: "press", Name: "Search", Rationale: "Post-mutation press", Stability: "semantic"},
	}
	if _, err := compileDiscoveryPlan(testBankBinding(t), params, actionAfterMutation, inputs, 0); err == nil {
		t.Fatal("expected error for UI action after mutating action in same plan")
	}

	// A mutating action followed by an extract observation is allowed.
	validBoundary := []discoveryStepArgs{
		{Kind: "press", Name: "Confirm creation", Rationale: "Confirm button", Stability: "semantic"},
		{Kind: "extract", Name: "Status", Output: "status", OutputType: "string", Rationale: "Status check", Stability: "semantic"},
	}
	if _, err := compileDiscoveryPlan(testBankBinding(t), params, validBoundary, inputs, 0); err != nil {
		t.Fatalf("expected valid mutating boundary plan to compile: %v", err)
	}
}

func TestExecuteDiscoveryProgramRunsOnceAndReturnsRunnerObservation(t *testing.T) {
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	planSteps := []discoveryStepArgs{
		{Kind: "set_value", Name: "Member ID", Parameter: "member_id", Rationale: "Member ID field", Stability: "semantic"},
		{Kind: "press", Name: "Search", Rationale: "Search button", Stability: "semantic"},
		{Kind: "extract", Name: "Balance", Output: "balance", OutputType: "money", Rationale: "Balance output", Stability: "semantic"},
	}
	compiled, err := compileDiscoveryPlan(testBankBinding(t), params, planSteps, inputs, 0)
	if err != nil {
		t.Fatalf("compileDiscoveryPlan: %v", err)
	}

	balVal := "$42.50"
	b1 := computer.Bounds{X: 0, Y: 0, Width: 30, Height: 20}
	b2 := computer.Bounds{X: 0, Y: 30, Width: 30, Height: 20}
	b3 := computer.Bounds{X: 0, Y: 60, Width: 30, Height: 20}
	desktop := &fakePlanDesktop{
		pngBase64: validTestPNG(t),
		nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Member ID", Bounds: &b1, Enabled: true},
			{ID: "n2", Role: "button", Name: "Search", Bounds: &b2, Enabled: true},
			{ID: "n3", Role: "text_field", Name: "Balance", Value: &balVal, Bounds: &b3, Enabled: true},
		},
	}
	sess := computer.Session{
		ID:     "sess-1",
		RunID:  "run-plan-1",
		Epoch:  1,
		Window: computer.Window{ID: 1, PID: 100, Title: "Jarvis Bank", Bounds: computer.Bounds{Width: 100, Height: 100}, Scale: 1},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	obs, res, err := executeDiscoveryProgram(ctx, planRunEnv{
		Binding: testBankBinding(t),
		Desktop: desktop,
		Session: &sess,
		Privacy: computer.PrivacyPolicy{PID: 100, WindowID: 1},
		Inputs:  inputs,
		Cancel:  cancel,
		Gen:     1,
	}, compiled.Program, compiled.Capability)
	if err != nil {
		t.Fatalf("executeDiscoveryProgram: %v", err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("phase = %s, want completed", res.State.Phase)
	}
	if obs == nil || !obs.Complete {
		t.Fatalf("expected runner observation, got %+v", obs)
	}
	// Runner executed all 3 steps in a single StartRun; no trailing capture(ctx) was called.
	if got := desktop.actCalls.Load(); got != 2 {
		t.Fatalf("actCalls = %d, want 2 (set_value + press)", got)
	}
	if got := res.State.Outputs["balance"]; got.Type != "money" || got.Integer != 4250 || got.Currency != "USD" {
		t.Fatalf("unexpected balance output: %+v", got)
	}
}

func TestExecuteDiscoveryProgramHaltsOnUnknownPhase(t *testing.T) {
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	planSteps := []discoveryStepArgs{
		{Kind: "set_value", Name: "Member ID", Parameter: "member_id", Rationale: "Member ID field", Stability: "semantic"},
	}
	compiled, err := compileDiscoveryPlan(testBankBinding(t), params, planSteps, inputs, 0)
	if err != nil {
		t.Fatalf("compileDiscoveryPlan: %v", err)
	}

	b1 := computer.Bounds{X: 0, Y: 0, Width: 30, Height: 20}
	b2 := computer.Bounds{X: 0, Y: 30, Width: 30, Height: 20}
	desktop := &fakePlanDesktop{
		pngBase64: validTestPNG(t),
		actErr:    errors.New("transport timeout"),
		nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Member ID", Bounds: &b1, Enabled: true},
			{ID: "n2", Role: "text_field", Name: "Status", Bounds: &b2, Enabled: true},
		},
	}
	sess := computer.Session{
		ID:     "sess-2",
		RunID:  "run-plan-2",
		Epoch:  1,
		Window: computer.Window{ID: 1, PID: 100, Title: "Jarvis Bank", Bounds: computer.Bounds{Width: 100, Height: 100}, Scale: 1},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	_, res, err := executeDiscoveryProgram(ctx, planRunEnv{
		Binding: testBankBinding(t),
		Desktop: desktop,
		Session: &sess,
		Privacy: computer.PrivacyPolicy{PID: 100, WindowID: 1},
		Inputs:  inputs,
		Cancel:  cancel,
		Gen:     1,
	}, compiled.Program, compiled.Capability)
	if err == nil {
		t.Fatal("expected error when step fails into unknown/failed phase")
	}
	if res.State.Phase == workflow.Completed {
		t.Fatalf("expected non-completed phase, got %s", res.State.Phase)
	}
}
