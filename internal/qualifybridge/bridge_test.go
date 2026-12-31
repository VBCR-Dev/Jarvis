package qualifybridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type fakeBridgeHost struct {
	mu        sync.Mutex
	view      app.RunView
	controls  []computer.Control
	takeovers int
	handbacks int
	acts      []string
}

func (f *fakeBridgeHost) Get(id string) (app.RunView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.view, nil
}
func (f *fakeBridgeHost) ListRuns() app.RunList {
	f.mu.Lock()
	defer f.mu.Unlock()
	return app.RunList{DesktopOwner: f.view.RunID, TotalRuns: 1}
}
func (f *fakeBridgeHost) Control(_ context.Context, _ string, c computer.Control) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.controls = append(f.controls, c)
	return nil
}
func (f *fakeBridgeHost) Takeover(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takeovers++
	f.view.Controller = "human"
	return nil
}
func (f *fakeBridgeHost) Handback(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handbacks++
	f.view.Controller = "automation"
	return nil
}
func (f *fakeBridgeHost) ActHuman(_ context.Context, _ string, spec string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acts = append(f.acts, spec)
	return nil
}

func makeTestPNG(t *testing.T, w, h int) (string, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(30 + x*2), G: uint8(60 + y*2), B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	hsum := sha256.Sum256(raw)
	return base64.StdEncoding.EncodeToString(raw), hex.EncodeToString(hsum[:])
}

func visualClickView(t *testing.T) (app.RunView, string) {
	t.Helper()
	anchorB64, anchorSHA := makeTestPNG(t, 16, 16)
	frameB64, frameSHA := makeTestPNG(t, 200, 120)
	secretMember := "M-1001"
	secretSub := "Qualification"
	status := "Ready for confirmation"
	view := app.RunView{
		RunID:           "run-vis-1",
		PendingActionID: "run-vis-1:confirm",
		State: workflow.State{
			RunID:     "run-vis-1",
			SessionID: "sess-vis-1",
			Epoch:     4,
			Phase:     workflow.AwaitingApproval,
			Observation: workflow.Observation{
				ID:         "obs-vis-1",
				TargetID:   "vis-target-1",
				Complete:   true,
				Actionable: true,
				Matches:    1,
				Visual: &workflow.VisualMatch{
					TargetID:     "vis-target-1",
					AnchorSHA256: anchorSHA,
					FrameSHA256:  frameSHA,
					Matched:      workflow.PixelRect{X: 120, Y: 70, Width: 16, Height: 16},
					ScreenBounds: workflow.VisualBounds{X: 120, Y: 70, Width: 16, Height: 16},
				},
			},
		},
		Capability: workflow.Capability{
			Application: app.BankApplication,
			Targets: map[string]workflow.Selector{
				"confirm": {
					Visual: &workflow.VisualAnchor{
						PNGBase64:    anchorB64,
						SHA256:       anchorSHA,
						Width:        16,
						Height:       16,
						FrameWidth:   200,
						FrameHeight:  120,
						WindowWidth:  200,
						WindowHeight: 120,
						Scale:        1,
						Search:       workflow.PixelRect{X: 0, Y: 0, Width: 200, Height: 120},
						Click:        workflow.PixelPoint{X: 8, Y: 8},
					},
				},
			},
			Steps: []workflow.Step{
				{ID: "confirm", Target: "confirm", Kind: "click", Effect: "change"},
			},
		},
		Observation: &computer.Observation{
			ID:       "obs-vis-1",
			Epoch:    4,
			Complete: true,
			Surface:  computer.OSWindowSurface(computer.Window{PID: 42, ID: 9, Title: "Jarvis Bank — North", Bounds: computer.Bounds{Width: 200, Height: 120}, Scale: 1}),
			Screenshot: &computer.Screenshot{
				MIMEType: "image/png",
				Base64:   frameB64,
				Width:    200,
				Height:   120,
			},
			Nodes: []computer.Node{
				{ID: "member", Role: "text_field", Name: "Member ID", Value: &secretMember, Enabled: true, Editable: true, Bounds: &computer.Bounds{X: 10, Y: 10, Width: 40, Height: 15}},
				{ID: "sub", Role: "text_field", Name: "Subaccount name", Value: &secretSub, Enabled: true, Editable: true, Bounds: &computer.Bounds{X: 10, Y: 35, Width: 40, Height: 15}},
				{ID: "status", Role: "text_field", Name: "Status", Value: &status, Enabled: true},
			},
		},
	}
	return view, anchorSHA
}

func TestVisualClickExampleCompiles(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "examples", "visual-click.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.Compile(raw); err != nil {
		t.Fatalf("examples/visual-click.json failed to compile: %v", err)
	}
}

func TestBridgeLoopbackAuthMaskingAndVisualApproval(t *testing.T) {
	view, anchorSHA := visualClickView(t)
	host := &fakeBridgeHost{view: view}
	expected := ExpectedForm{Tenant: "north", MemberID: "M-1001", SubaccountName: "Qualification"}

	// Agent environment refuses bridge startup.
	if _, err := New(host, Options{Getenv: func(k string) string {
		if k == "JARVIS_AGENT_MODE" {
			return "yolo"
		}
		return ""
	}}); err == nil {
		t.Fatal("expected bridge startup refusal when JARVIS_AGENT_MODE is set")
	}

	srv, err := New(host, Options{RunID: view.RunID, Expected: expected, Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())

	if !strings.HasPrefix(srv.Addr(), "127.0.0.1:") {
		t.Fatalf("bridge must bind strictly to 127.0.0.1, got %s", srv.Addr())
	}

	// Missing token is rejected with 401.
	resp, err := http.Get(srv.URL() + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// Non-loopback Host header is rejected with 403.
	req, _ := http.NewRequest(http.MethodGet, srv.URL()+"/api/session", nil)
	req.Host = "evil.example.com"
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host, got %d", resp.StatusCode)
	}

	// Authenticated session returns masked values and visual target bounds.
	req, _ = http.NewRequest(http.MethodGet, srv.URL()+"/api/session", nil)
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var snap SessionSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Observation == nil {
		t.Fatal("expected sanitized observation")
	}
	// Verify raw watched values were redacted from nodes.
	for _, n := range snap.Observation.Nodes {
		if n.Name == "Member ID" || n.Name == "Subaccount name" {
			if n.Value == nil || *n.Value != "[redacted]" {
				t.Fatalf("sensitive field %s was not redacted: %v", n.Name, n.Value)
			}
		}
	}
	if snap.Approval == nil || snap.Approval.Form.Visual == nil {
		t.Fatalf("expected visual approval prompt, got %+v (err=%s)", snap.Approval, snap.ApprovalError)
	}
	if snap.Approval.Form.Visual.AnchorSHA256 != anchorSHA || snap.Approval.Form.Visual.Matched.X != 120 {
		t.Fatalf("unexpected visual metadata: %+v", snap.Approval.Form.Visual)
	}

	// Mismatched digest is rejected and sends no control.
	badBody, _ := json.Marshal(ControlRequest{
		Kind:          "approve",
		RunID:         view.RunID,
		Epoch:         view.State.Epoch,
		ActionID:      view.PendingActionID,
		ObservationID: view.Observation.ID,
		Digest:        strings.Repeat("0", 64),
	})
	req, _ = http.NewRequest(http.MethodPost, srv.URL()+"/api/control", bytes.NewReader(badBody))
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for mismatched digest, got %d", resp2.StatusCode)
	}
	if len(host.controls) != 0 {
		t.Fatal("mismatched digest dispatched control")
	}

	// Valid visual approval digest dispatches bound approve control.
	goodBody, _ := json.Marshal(ControlRequest{
		Kind:          "approve",
		RunID:         snap.Approval.Form.RunID,
		Epoch:         snap.Approval.Form.Epoch,
		ActionID:      snap.Approval.Form.ActionID,
		ObservationID: snap.Approval.Form.ObservationID,
		Digest:        snap.Approval.Digest,
	})
	req, _ = http.NewRequest(http.MethodPost, srv.URL()+"/api/control", bytes.NewReader(goodBody))
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	resp3, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid visual approval, got %d", resp3.StatusCode)
	}
	if len(host.controls) != 1 || host.controls[0].Kind != "approve" || host.controls[0].ActionID != view.PendingActionID {
		t.Fatalf("unexpected control dispatched: %+v", host.controls)
	}

	// Agent-operated run is refused with 403.
	host.mu.Lock()
	host.view.Operator = app.OperatorAgent
	host.mu.Unlock()
	req, _ = http.NewRequest(http.MethodGet, srv.URL()+"/api/session", nil)
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	resp4, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for agent-operated run, got %d", resp4.StatusCode)
	}
}

func postControl(t *testing.T, srv *Server, req ControlRequest) int {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	httpReq, err := http.NewRequest(http.MethodPost, srv.URL()+"/api/control", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+srv.Token())
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func pausedView() app.RunView {
	return app.RunView{
		RunID: "run-1",
		State: workflow.State{RunID: "run-1", SessionID: "s", Epoch: 3, Phase: workflow.Paused},
		Observation: &computer.Observation{
			ID: "obs-1", Epoch: 3, Complete: true,
			Nodes: []computer.Node{
				{ID: "a", Role: "button", Name: "Confirm", Enabled: true},
				{ID: "b", Role: "button", Name: "Confirm", Enabled: true},
				{ID: "c", Role: "text_field", Name: `Note "x"`, Enabled: true, Editable: true},
			},
		},
	}
}

func newTestBridge(t *testing.T, host Host, runID string) *Server {
	t.Helper()
	srv, err := New(host, Options{RunID: runID, Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	return srv
}

func TestControlsMustNameTheCurrentRunEpochAndObservation(t *testing.T) {
	host := &fakeBridgeHost{view: pausedView()}
	srv := newTestBridge(t, host, "")
	for name, req := range map[string]ControlRequest{
		"no epoch":          {Kind: "takeover", RunID: "run-1"},
		"no run":            {Kind: "cancel", Epoch: 3},
		"old epoch":         {Kind: "handback", RunID: "run-1", Epoch: 2},
		"stale observation": {Kind: "human_act", RunID: "run-1", Epoch: 3, ObservationID: "obs-0", TargetID: "c", ActionKind: "set_value", Text: "x"},
	} {
		if status := postControl(t, srv, req); status != http.StatusConflict {
			t.Errorf("%s: status %d, want 409", name, status)
		}
	}
	if host.takeovers+host.handbacks+len(host.controls)+len(host.acts) != 0 {
		t.Fatalf("a refused control reached the host: %+v", host)
	}
}

func TestHumanActRefusesASharedNameAndKeepsTextExact(t *testing.T) {
	host := &fakeBridgeHost{view: pausedView()}
	srv := newTestBridge(t, host, "run-1")
	// ActHuman resolves by name, so picking "b" would press "a".
	if status := postControl(t, srv, ControlRequest{Kind: "human_act", RunID: "run-1", Epoch: 3, TargetID: "b", ActionKind: "press"}); status != http.StatusBadRequest {
		t.Fatalf("ambiguous control: status %d, want 400", status)
	}
	text := "a\\b \"c\"\nd\u00a0é"
	if status := postControl(t, srv, ControlRequest{Kind: "human_act", RunID: "run-1", Epoch: 3, ObservationID: "obs-1", TargetID: "c", ActionKind: "set_value", Text: text}); status != http.StatusOK {
		t.Fatalf("status %d, want 200", status)
	}
	want := `set_value "Note \"x\"" "a\\b \"c\"` + "\nd\u00a0é" + `"`
	if len(host.acts) != 1 || host.acts[0] != want {
		t.Fatalf("acts = %q, want %q", host.acts, want)
	}
}

func TestARepeatedApprovalIsRecordedOnce(t *testing.T) {
	view, _ := visualClickView(t)
	host := &fakeBridgeHost{view: view}
	srv := newTestBridge(t, host, view.RunID)
	policy := srv.privacyPolicy(view.Observation, ExpectedForm{})
	masked := view
	masked.Observation = sanitizeObservationForBridge(view.Observation, policy)
	prompt, err := MakeApprovalPrompt(masked, view.RunID, ExpectedForm{})
	if err != nil {
		t.Fatal(err)
	}
	req := ControlRequest{Kind: "approve", RunID: view.RunID, Epoch: prompt.Form.Epoch, ActionID: prompt.Form.ActionID, ObservationID: prompt.Form.ObservationID, Digest: prompt.Digest}
	for range 2 {
		if status := postControl(t, srv, req); status != http.StatusOK {
			t.Fatalf("status %d, want 200", status)
		}
	}
	if granted, denied := srv.TrialDecisions(view.RunID); len(granted) != 1 || denied {
		t.Fatalf("decisions = %v, %v; want one grant", granted, denied)
	}
}

// A raw act spec names a control without the check for controls sharing a name.
func TestHumanActRefusesARawSpec(t *testing.T) {
	host := &fakeBridgeHost{view: app.RunView{RunID: "run-1", State: workflow.State{Epoch: 3, Phase: workflow.Paused}}}
	srv, err := New(host, Options{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())
	req, err := http.NewRequest(http.MethodPost, srv.URL()+"/api/control", strings.NewReader(`{"kind":"human_act","run_id":"run-1","epoch":3,"spec":"press \"OK\""}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || len(host.acts) != 0 {
		t.Fatalf("status %d, acts %v", resp.StatusCode, host.acts)
	}
}

// The page keeps showing the run while a decision is being delivered, and a
// reader of the decisions waits for that delivery.
func TestADecisionInFlightDoesNotBlockTheSession(t *testing.T) {
	srv, err := New(&fakeBridgeHost{}, Options{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close(context.Background())
	sending, deliver := make(chan struct{}), make(chan struct{})
	go func() {
		_ = srv.decide("run-1", func() error { close(sending); <-deliver; return nil }, func(d *trialDecision) { d.denied = true })
	}()
	<-sending
	resolved := make(chan struct{})
	go func() { _, _, _ = srv.resolveRunID("run-1"); close(resolved) }()
	select {
	case <-resolved:
	case <-time.After(5 * time.Second):
		t.Error("a decision in flight blocks the session")
	}
	close(deliver)
	if _, denied := srv.TrialDecisions("run-1"); !denied {
		t.Error("the decision in flight was missed")
	}
}

func TestAnObservationWithoutAScreenshotIsStillRedacted(t *testing.T) {
	view, _ := visualClickView(t)
	o := view.Observation
	o.Screenshot = nil
	secret := *o.Nodes[0].Value
	o.Nodes[2].Secure = true
	safe := sanitizeObservationForBridge(o, (&Server{}).privacyPolicy(o, ExpectedForm{}))
	if safe.Screenshot != nil || *safe.Nodes[0].Value != "[redacted]" || safe.Nodes[2].Value != nil {
		t.Fatalf("bridge observation = %+v", safe)
	}
	if *o.Nodes[0].Value != secret || o.Nodes[2].Value == nil {
		t.Fatal("redaction changed the run's own observation")
	}
}

func TestApprovalNeedsAnObservedWindow(t *testing.T) {
	view, _ := visualClickView(t)
	if _, err := MakeApprovalPrompt(view, view.RunID, ExpectedForm{}); err != nil {
		t.Fatal(err)
	}
	view.Observation.Surface = computer.DOMFrameSurface("https://bank.example", "main", "Jarvis Bank")
	if _, err := MakeApprovalPrompt(view, view.RunID, ExpectedForm{}); err == nil {
		t.Fatal("a page was approved as the bank's window")
	}
}
