package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func reviewedView() app.RunView {
	member, name, status := "[redacted]", "[redacted]", "Ready for confirmation"
	return app.RunView{RunID: "run-1", PendingActionID: "run-1:confirm", State: workflow.State{RunID: "run-1", SessionID: "session-1", Epoch: 3, Phase: workflow.AwaitingApproval, Observation: workflow.Observation{ID: "obs-1", TargetID: "confirm", Complete: true, Actionable: true, Matches: 1}}, Capability: workflow.Capability{Application: "jarvis-bank", Targets: map[string]workflow.Selector{"confirm": {Role: "button", Name: "Confirm creation"}}, Steps: []workflow.Step{{ID: "confirm", Target: "confirm", Kind: "press", Effect: "change"}}}, Observation: &computer.Observation{ID: "obs-1", Epoch: 3, Complete: true, Surface: computer.OSWindowSurface(computer.Window{PID: 123, Title: "Jarvis Bank"}), Nodes: []computer.Node{{ID: "member", Role: "text_field", Name: "Member ID", Value: &member}, {ID: "name", Role: "text_field", Name: "Subaccount name", Value: &name}, {ID: "status", Role: "text_field", Name: "Status", Value: &status}, {ID: "confirm", Role: "button", Name: "Confirm creation", Enabled: true}}}}
}

type scriptedHost struct {
	views    []app.RunView
	index    int
	controls []computer.Control
}

func (s *scriptedHost) Get(string) (app.RunView, error) {
	i := s.index
	if i < len(s.views)-1 {
		s.index++
	}
	return s.views[i], nil
}
func (s *scriptedHost) Control(_ context.Context, _ string, c computer.Control) error {
	s.controls = append(s.controls, c)
	return nil
}
func (s *scriptedHost) Wait(ctx context.Context, _ string) (app.RunView, error) {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 8*time.Second {
		return app.RunView{}, errors.New("unbounded cleanup")
	}
	return app.RunView{Finished: true, State: workflow.State{Phase: workflow.Cancelled}}, nil
}

type approveFunc func(context.Context, approvalPrompt) (bool, error)

func (f approveFunc) Decide(ctx context.Context, p approvalPrompt) (bool, error) { return f(ctx, p) }

func TestTerminalApprovalRequiresExactIdentityAndRejectsPipedInput(t *testing.T) {
	prompt, err := makeApprovalPrompt(reviewedView(), "run-1", expectedForm{Tenant: "north", MemberID: "M-1001", SubaccountName: "Qualification"})
	if err != nil {
		t.Fatal(err)
	}
	lines := make(chan inputLine, 3)
	lines <- inputLine{text: "approve"}
	lines <- inputLine{text: strings.Replace(prompt.Command, "obs-1", "obs-old", 1)}
	lines <- inputLine{text: prompt.Command}
	close(lines)
	var output bytes.Buffer
	term := terminalApprover{lines, &output}
	approved, err := term.Decide(context.Background(), prompt)
	if err != nil || !approved || strings.Count(output.String(), "No approval sent") != 2 {
		t.Fatalf("identity was not enforced: %t %v %s", approved, err, output.String())
	}
	if !strings.Contains(output.String(), "Qualification") || !strings.Contains(output.String(), "[redacted]") {
		t.Fatal("independent and observed form were not displayed")
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	defer write.Close()
	if _, err = newTerminalApprover(context.Background(), read, io.Discard); err == nil {
		t.Fatal("piped automatic approval accepted")
	}
}
func TestConfirmCreationAdmissionRunsOnlyForTheBank(t *testing.T) {
	view := reviewedView()
	view.Capability.Application = "fixture-app"
	view.Capability.Steps[0].Kind = "extract"
	view.Capability.Steps[0].Effect = "read"
	if _, err := makeApprovalPrompt(view, "run-1", expectedForm{}); err != nil {
		t.Fatalf("bank confirm admission ran for %s: %v", view.Capability.Application, err)
	}
	bank := reviewedView()
	bank.Capability.Steps[0].Effect = "read"
	if _, err := makeApprovalPrompt(bank, "run-1", expectedForm{}); err == nil {
		t.Fatal("jarvis-bank admitted a step that is not Confirm creation")
	}
}

func TestMakeApprovalPromptAcceptsCompiledLadderConfirmAndRejectsOthers(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "create-subaccount.json"))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	cap := compiled.Capability()
	confirmIndex := -1
	reviewIndex := -1
	for i, step := range cap.Steps {
		if step.ID == "confirm" {
			confirmIndex = i
		}
		if step.ID == "review" {
			reviewIndex = i
		}
	}
	if confirmIndex < 0 || reviewIndex < 0 {
		t.Fatalf("expected confirm and review steps in create-subaccount.json: confirm=%d review=%d", confirmIndex, reviewIndex)
	}

	view := reviewedView()
	view.Capability = cap
	view.State.StepIndex = confirmIndex
	if _, err := makeApprovalPrompt(view, "run-1", expectedForm{Tenant: "north", MemberID: "M-1001", SubaccountName: "Qualification"}); err != nil {
		t.Fatalf("compiled ladder confirm target was rejected: %v", err)
	}

	// Non-confirm ladder target must be rejected even if step.Effect is mutated to "change".
	nonConfirm := reviewedView()
	nonConfirm.Capability = compiled.Capability()
	nonConfirm.State.StepIndex = reviewIndex
	nonConfirm.Capability.Steps[reviewIndex].Effect = "change"
	if _, err := makeApprovalPrompt(nonConfirm, "run-1", expectedForm{}); err == nil {
		t.Fatal("non-confirm ladder target was admitted for approval")
	}

	// Missing target entry must fail closed.
	missingTarget := reviewedView()
	missingTarget.Capability = compiled.Capability()
	missingTarget.State.StepIndex = confirmIndex
	delete(missingTarget.Capability.Targets, "confirm")
	if _, err := makeApprovalPrompt(missingTarget, "run-1", expectedForm{}); err == nil {
		t.Fatal("missing target entry was admitted for approval")
	}

	// Ladder target with empty primary name must fail closed.
	emptyPrimary := reviewedView()
	emptyPrimary.Capability = compiled.Capability()
	emptyPrimary.State.StepIndex = confirmIndex
	emptyPrimary.Capability.Targets["confirm"] = workflow.Selector{
		Strategies: []workflow.Selector{{Identifier: "confirm.button"}},
		Rationale:  "Identifier-only rung",
		Stability:  "identifier",
	}
	if _, err := makeApprovalPrompt(emptyPrimary, "run-1", expectedForm{}); err == nil {
		t.Fatal("ladder target with empty primary name was admitted for approval")
	}
}

func TestQualifyRefusesInputsProfile(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(app.Profile{SchemaVersion: 1, Tenant: "north", Application: app.InputsApplication, Kind: app.ProfileKindInputs})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "north.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(context.Background(), app.Config{Root: root, Bank: filepath.Join(root, "missing-bank")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err = a.RequireDesktopProfile("north"); !errors.Is(err, app.ErrDesktopRefusesInputs) {
		t.Fatalf("qualify desktop loader: %v", err)
	}
}

func TestApprovalRejectsIncompleteOrAmbiguousNativeBinding(t *testing.T) {
	for _, mutate := range []func(*app.RunView){func(v *app.RunView) { v.State.Observation.Matches = 2 }, func(v *app.RunView) { v.Observation.Complete = false }, func(v *app.RunView) { v.PendingActionID = "" }, func(v *app.RunView) { v.State.Epoch++ }, func(v *app.RunView) { v.Capability.Steps[0].Effect = "read" }, func(v *app.RunView) { v.State.RunID = "other" }} {
		view := reviewedView()
		mutate(&view)
		if _, err := makeApprovalPrompt(view, "run-1", expectedForm{}); err == nil {
			t.Fatal("unsafe binding accepted")
		}
	}
}
func TestStaleApprovalIsReReadBeforeAnyInputControl(t *testing.T) {
	for _, mutate := range []func(*app.RunView){
		func(v *app.RunView) { v.PendingActionID = "run-1:confirm:attempt:2" },
		func(v *app.RunView) { v.State.Epoch++; v.Observation.Epoch++ },
		func(v *app.RunView) { v.State.Observation.ID = "obs-2"; v.Observation.ID = "obs-2" },
		func(v *app.RunView) { changed := "Changed form"; v.Observation.Nodes[2].Value = &changed },
	} {
		initial, changed := reviewedView(), reviewedView()
		mutate(&changed)
		h := &scriptedHost{views: []app.RunView{initial, changed, {Finished: true, State: workflow.State{Phase: workflow.Cancelled}}}}
		_, approvals, err := waitTrialWithApproval(context.Background(), h, "run-1", approveFunc(func(context.Context, approvalPrompt) (bool, error) { return true, nil }), expectedForm{})
		if err != nil || len(approvals.Granted) != 0 || len(h.controls) != 0 {
			t.Fatalf("stale approval sent input: %+v %v", h.controls, err)
		}
	}
}
func TestExactApprovalUsesBackendAttemptAndObservationIDs(t *testing.T) {
	view := reviewedView()
	view.PendingActionID = "run-1:confirm:attempt:2"
	h := &scriptedHost{views: []app.RunView{view, view, {Finished: true, State: workflow.State{Phase: workflow.Completed}}}}
	calls := 0
	_, approvals, err := waitTrialWithApproval(context.Background(), h, "run-1", approveFunc(func(_ context.Context, p approvalPrompt) (bool, error) {
		calls++
		if p.Form.ActionID != view.PendingActionID {
			t.Fatal("invented action ID")
		}
		return true, nil
	}), expectedForm{})
	if err != nil || calls != 1 || len(approvals.Granted) != 1 || len(h.controls) != 1 {
		t.Fatalf("approval flow: %+v %v", h.controls, err)
	}
	c := h.controls[0]
	if c.Kind != "approve" || c.ActionID != view.PendingActionID || c.ObservationID != "obs-1" || c.Epoch != 3 {
		t.Fatalf("wrong binding: %+v", c)
	}
}
func TestQualificationRefusesAnAgentOperatedRun(t *testing.T) {
	agentView := reviewedView()
	agentView.Operator = app.OperatorAgent
	h := &scriptedHost{views: []app.RunView{agentView}}
	// Bounded: were the guard missing, the loop would otherwise wait forever.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, approvals, err := waitTrialWithApproval(ctx, h, "run-1", approveFunc(func(context.Context, approvalPrompt) (bool, error) { return true, nil }), expectedForm{})
	if err == nil || len(approvals.Granted) != 0 || len(h.controls) != 1 || h.controls[0].Kind != "cancel" {
		t.Fatalf("agent-operated run was not refused: %+v %v", h.controls, err)
	}
	finished := agentView
	finished.Finished = true
	if _, _, err := waitTrialWithApproval(context.Background(), &scriptedHost{views: []app.RunView{finished}}, "run-1", nil, expectedForm{}); err == nil {
		t.Fatal("finished agent-operated run counted")
	}
}
func TestApprovalEOFAndCancellationNeverGrantAndUseBoundedCleanup(t *testing.T) {
	for _, cause := range []error{io.EOF, context.Canceled, context.DeadlineExceeded} {
		h := &scriptedHost{views: []app.RunView{reviewedView()}}
		_, approvals, err := waitTrialWithApproval(context.Background(), h, "run-1", approveFunc(func(context.Context, approvalPrompt) (bool, error) { return false, cause }), expectedForm{})
		if !errors.Is(err, cause) || len(approvals.Granted) != 0 || len(h.controls) != 1 || h.controls[0].Kind != "cancel" {
			t.Fatalf("failed approval was not cancelled: %+v %v", h.controls, err)
		}
	}
}

func testAnchorPNG(t *testing.T) (string, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(40 + x*10), G: uint8(80 + y*8), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	h := sha256.Sum256(raw)
	return base64.StdEncoding.EncodeToString(raw), hex.EncodeToString(h[:])
}

func visualClickTestView(t *testing.T) app.RunView {
	t.Helper()
	b64, sum := testAnchorPNG(t)
	member, name, status := "[redacted]", "[redacted]", "Ready for confirmation"
	return app.RunView{
		RunID:           "run-vis",
		PendingActionID: "run-vis:confirm",
		State: workflow.State{
			RunID:     "run-vis",
			SessionID: "sess-vis",
			Epoch:     2,
			Phase:     workflow.AwaitingApproval,
			Observation: workflow.Observation{
				ID:         "obs-vis",
				TargetID:   "vis-confirm-1",
				Complete:   true,
				Actionable: true,
				Matches:    1,
				Visual: &workflow.VisualMatch{
					TargetID:     "vis-confirm-1",
					AnchorSHA256: sum,
					FrameSHA256:  strings.Repeat("a", 64),
					Matched:      workflow.PixelRect{X: 300, Y: 400, Width: 16, Height: 16},
					ScreenBounds: workflow.VisualBounds{X: 300, Y: 400, Width: 16, Height: 16},
				},
			},
		},
		Capability: workflow.Capability{
			Application: app.BankApplication,
			Targets: map[string]workflow.Selector{
				"confirm": {
					Visual: &workflow.VisualAnchor{
						PNGBase64:    b64,
						SHA256:       sum,
						Width:        16,
						Height:       16,
						FrameWidth:   880,
						FrameHeight:  700,
						WindowWidth:  880,
						WindowHeight: 700,
						Scale:        1,
						Search:       workflow.PixelRect{X: 0, Y: 0, Width: 880, Height: 700},
						Click:        workflow.PixelPoint{X: 8, Y: 8},
					},
				},
			},
			Steps: []workflow.Step{{ID: "confirm", Target: "confirm", Kind: "click", Effect: "change"}},
		},
		Observation: &computer.Observation{
			ID:       "obs-vis",
			Epoch:    2,
			Complete: true,
			Surface:  computer.OSWindowSurface(computer.Window{PID: 55, Title: "Jarvis Bank"}),
			Nodes: []computer.Node{
				{ID: "member", Role: "text_field", Name: "Member ID", Value: &member},
				{ID: "name", Role: "text_field", Name: "Subaccount name", Value: &name},
				{ID: "status", Role: "text_field", Name: "Status", Value: &status},
			},
		},
	}
}

func TestVisualClickApprovalDigestValidationAndMismatchRejection(t *testing.T) {
	view := visualClickTestView(t)
	prompt, err := makeApprovalPrompt(view, "run-vis", expectedForm{Tenant: "north", MemberID: "M-1001", SubaccountName: "Qualification"})
	if err != nil {
		t.Fatalf("visual click prompt failed: %v", err)
	}
	if prompt.Form.Visual == nil || prompt.Form.Visual.Matched.X != 300 || prompt.Form.Visual.Click.X != 8 {
		t.Fatalf("visual metadata not bound into approval form: %+v", prompt.Form.Visual)
	}

	// Mutating visual matched bounds must change the approval digest.
	shifted := visualClickTestView(t)
	shifted.State.Observation.Visual.Matched.X = 305
	shiftedPrompt, err := makeApprovalPrompt(shifted, "run-vis", expectedForm{Tenant: "north", MemberID: "M-1001", SubaccountName: "Qualification"})
	if err != nil {
		t.Fatal(err)
	}
	if shiftedPrompt.Digest == prompt.Digest {
		t.Fatal("visual matched bounds were not bound into approval digest")
	}

	// Missing visual match or mismatched anchor SHA256 must be rejected.
	for _, mutate := range []func(*app.RunView){
		func(v *app.RunView) { v.State.Observation.Visual = nil },
		func(v *app.RunView) { v.State.Observation.Visual.AnchorSHA256 = strings.Repeat("f", 64) },
		func(v *app.RunView) { v.State.Observation.Visual.TargetID = "other-target" },
		func(v *app.RunView) { v.Capability.Steps[0].Effect = "read" },
	} {
		bad := visualClickTestView(t)
		mutate(&bad)
		if _, err := makeApprovalPrompt(bad, "run-vis", expectedForm{}); err == nil {
			t.Fatal("unsafe visual click binding was accepted")
		}
	}
}

type sessionExpiredBridgeHost struct {
	mu       sync.Mutex
	view     app.RunView
	events   []string
	controls []computer.Control
}

func (h *sessionExpiredBridgeHost) Get(string) (app.RunView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.view, nil
}
func (h *sessionExpiredBridgeHost) ListRuns() app.RunList {
	h.mu.Lock()
	defer h.mu.Unlock()
	return app.RunList{DesktopOwner: h.view.RunID, TotalRuns: 1}
}
func (h *sessionExpiredBridgeHost) Control(_ context.Context, _ string, c computer.Control) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.controls = append(h.controls, c)
	h.events = append(h.events, c.Kind)
	if c.Kind == "approve" {
		h.view.Finished = true
		h.view.State.Phase = workflow.Completed
	}
	if c.Kind == "cancel" {
		h.view.Finished = true
		h.view.State.Phase = workflow.Cancelled
	}
	return nil
}
func (h *sessionExpiredBridgeHost) Wait(context.Context, string) (app.RunView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.view, nil
}
func (h *sessionExpiredBridgeHost) Takeover(context.Context, string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, "takeover")
	h.view.Controller = "human"
	return nil
}
func (h *sessionExpiredBridgeHost) ActHuman(_ context.Context, _ string, spec string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, "human_act:"+spec)
	return nil
}
func (h *sessionExpiredBridgeHost) Handback(context.Context, string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, "handback")
	h.view.Controller = "automation"
	// Transition from Paused -> AwaitingApproval after human resolves session expiry.
	approvedView := reviewedView()
	approvedView.RunID = h.view.RunID
	approvedView.State.RunID = h.view.RunID
	h.view = approvedView
	return nil
}

func TestSessionExpiredBridgeTakeoverMultiWordHumanActHandbackAndApproval(t *testing.T) {
	pass := ""
	member := ""
	host := &sessionExpiredBridgeHost{
		view: app.RunView{
			RunID: "run-se-1",
			State: workflow.State{
				RunID:     "run-se-1",
				SessionID: "sess-se-1",
				Epoch:     1,
				Phase:     workflow.Paused,
				Reason:    "session_expired",
			},
			Observation: &computer.Observation{
				ID:       "obs-paused-1",
				Epoch:    1,
				Complete: true,
				Surface:  computer.OSWindowSurface(computer.Window{PID: 99, Title: "Jarvis Bank"}),
				Nodes: []computer.Node{
					{ID: "ctrl-member", Role: "text_field", Name: "Member ID", Value: &member, Enabled: true, Editable: true},
					{ID: "ctrl-passcode", Role: "text_field", Name: "Passcode", Value: &pass, Enabled: true, Editable: true},
					{ID: "ctrl-continue", Role: "button", Name: "Continue", Enabled: true},
				},
			},
		},
	}

	expected := expectedForm{Tenant: "north", MemberID: "M-1001", SubaccountName: "Qualification"}
	bridge, err := qualifybridge.New(host, qualifybridge.Options{
		RunID:    "run-se-1",
		Expected: expected,
		Getenv:   func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type waitResult struct {
		view      app.RunView
		approvals trialApprovals
		err       error
	}
	done := make(chan waitResult, 1)
	go func() {
		v, a, e := waitTrialWithBridge(ctx, host, "run-se-1", nil, bridge, expected)
		done <- waitResult{v, a, e}
	}()

	postControl := func(req qualifybridge.ControlRequest) {
		t.Helper()
		raw, _ := json.Marshal(req)
		httpReq, _ := http.NewRequest(http.MethodPost, bridge.URL()+"/api/control", bytes.NewReader(raw))
		httpReq.Header.Set("Authorization", "Bearer "+bridge.Token())
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("control %s failed (%d): %s", req.Kind, resp.StatusCode, string(body))
		}
	}

	// Give waitTrialWithBridge a moment to observe workflow.Paused without canceling.
	time.Sleep(150 * time.Millisecond)

	postControl(qualifybridge.ControlRequest{Kind: "takeover", RunID: "run-se-1", Epoch: 1})
	postControl(qualifybridge.ControlRequest{Kind: "human_act", RunID: "run-se-1", Epoch: 1, TargetID: "ctrl-member", ActionKind: "set_value", Text: "M-1001"})
	postControl(qualifybridge.ControlRequest{Kind: "human_act", RunID: "run-se-1", Epoch: 1, TargetID: "ctrl-passcode", ActionKind: "set_value", Text: "BRANCH-7741"})
	postControl(qualifybridge.ControlRequest{Kind: "human_act", RunID: "run-se-1", Epoch: 1, TargetID: "ctrl-continue", ActionKind: "press"})
	postControl(qualifybridge.ControlRequest{Kind: "handback", RunID: "run-se-1", Epoch: 1})

	// Fetch AwaitingApproval session and submit bound approval digest.
	httpReq, _ := http.NewRequest(http.MethodGet, bridge.URL()+"/api/session", nil)
	httpReq.Header.Set("Authorization", "Bearer "+bridge.Token())
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	var snap qualifybridge.SessionSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if snap.Approval == nil {
		t.Fatalf("expected approval prompt after handback, got phase=%s err=%s", snap.Phase, snap.ApprovalError)
	}
	postControl(qualifybridge.ControlRequest{
		Kind:          "approve",
		RunID:         snap.Approval.Form.RunID,
		Epoch:         snap.Approval.Form.Epoch,
		ActionID:      snap.Approval.Form.ActionID,
		ObservationID: snap.Approval.Form.ObservationID,
		Digest:        snap.Approval.Digest,
	})

	res := <-done
	if res.err != nil {
		t.Fatalf("waitTrialWithBridge failed: %v", res.err)
	}
	if !res.view.Finished || res.view.State.Phase != workflow.Completed {
		t.Fatalf("expected Completed run, got finished=%t phase=%s", res.view.Finished, res.view.State.Phase)
	}
	if res.approvals.Denied || len(res.approvals.Granted) != 1 || res.approvals.Granted[0] != "run-1:confirm" {
		t.Fatalf("unexpected approvals: %+v", res.approvals)
	}
	wantEvents := []string{
		"takeover",
		`human_act:set_value "Member ID" "M-1001"`,
		`human_act:set_value "Passcode" "BRANCH-7741"`,
		`human_act:press "Continue"`,
		"handback",
		"approve",
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if strings.Join(host.events, "|") != strings.Join(wantEvents, "|") {
		t.Fatalf("events mismatch:\ngot:  %v\nwant: %v", host.events, wantEvents)
	}
}

func TestChooseBridgeStartsItOnlyOnEnable(t *testing.T) {
	for _, tc := range []struct {
		typed  []string
		bridge bool
		err    error
	}{
		{typed: []string{"enable"}, bridge: true},
		{typed: []string{"yes", "", " Terminal "}},
		{typed: []string{"cancel"}, err: context.Canceled},
		{typed: []string{"yes"}, err: io.EOF},
	} {
		lines := make(chan inputLine, len(tc.typed))
		for _, text := range tc.typed {
			lines <- inputLine{text: text}
		}
		close(lines)
		human := &terminalApprover{lines: lines, output: io.Discard}
		bridge, err := human.chooseBridge(t.Context())
		if bridge != tc.bridge || !errors.Is(err, tc.err) {
			t.Errorf("%q: chooseBridge = %v, %v; want %v, %v", tc.typed, bridge, err, tc.bridge, tc.err)
		}
	}
}

func TestVisualClickCampaignRefusesThePlaceholderAnchor(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "examples", "visual-click.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := requireCapturedAnchor(filepath.Join("..", "..")); err == nil || !strings.Contains(err.Error(), "placeholder anchor") {
		t.Fatalf("checked-in capability: err = %v, want a placeholder refusal", err)
	}

	var capability workflow.Capability
	if err := json.Unmarshal(source, &capability); err != nil {
		t.Fatal(err)
	}
	visual := capability.Targets["confirm"].Strategies[0].Visual
	visual.PNGBase64, visual.SHA256 = testAnchorPNG(t)
	if visual.SHA256 == placeholderAnchorSHA256 {
		t.Fatal("the test anchor is the placeholder")
	}
	raw, err := json.Marshal(capability)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "examples"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "examples", "visual-click.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := requireCapturedAnchor(root); err != nil {
		t.Fatalf("captured anchor was refused: %v", err)
	}
}
