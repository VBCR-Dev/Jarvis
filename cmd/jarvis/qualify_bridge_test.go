package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Jarvis/internal/qualifybridge"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type bridgeTestHost struct {
	view      app.RunView
	controls  []computer.Control
	takeovers int
	handbacks int
	acts      []string
}

func (h *bridgeTestHost) Get(string) (app.RunView, error) { return h.view, nil }
func (h *bridgeTestHost) ListRuns() app.RunList {
	return app.RunList{DesktopOwner: h.view.RunID, TotalRuns: 1}
}
func (h *bridgeTestHost) Control(_ context.Context, _ string, c computer.Control) error {
	h.controls = append(h.controls, c)
	return nil
}
func (h *bridgeTestHost) Takeover(context.Context, string) error {
	h.takeovers++
	return nil
}
func (h *bridgeTestHost) Handback(context.Context, string) error {
	h.handbacks++
	return nil
}
func (h *bridgeTestHost) ActHuman(_ context.Context, _ string, spec string) error {
	h.acts = append(h.acts, spec)
	return nil
}

func TestStartQualifyBridgeExposesLoopbackEndpointWithBearerToken(t *testing.T) {
	pass := "BRANCH-7741"
	host := &bridgeTestHost{
		view: app.RunView{
			RunID: "run-bridge-1",
			State: workflow.State{
				RunID:     "run-bridge-1",
				SessionID: "sess-1",
				Epoch:     2,
				Phase:     workflow.Paused,
				Reason:    "session_expired",
			},
			Observation: &computer.Observation{
				ID:       "obs-1",
				Epoch:    2,
				Complete: true,
				Surface:  computer.OSWindowSurface(computer.Window{PID: 77, Title: "Jarvis Bank"}),
				Nodes: []computer.Node{
					{ID: "n-member", Role: "text_field", Name: "Member ID", Value: &pass, Enabled: true, Editable: true},
					{ID: "n-continue", Role: "button", Name: "Continue", Enabled: true},
				},
			},
		},
	}

	var stderr bytes.Buffer
	srv, cleanup, err := startQualifyBridge(host, &stderr, qualifybridge.Options{
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()

	if !strings.HasPrefix(srv.Addr(), "127.0.0.1:") {
		t.Fatalf("expected 127.0.0.1 binding, got %s", srv.Addr())
	}
	if !strings.Contains(stderr.String(), srv.Token()) {
		t.Fatalf("expected stderr to include per-session token, got %q", stderr.String())
	}

	// Submit takeover, multi-word human_act by target_id, and handback.
	for _, payload := range []qualifybridge.ControlRequest{
		{Kind: "takeover", RunID: "run-bridge-1", Epoch: 2},
		{Kind: "human_act", RunID: "run-bridge-1", Epoch: 2, TargetID: "n-member", ActionKind: "set_value", Text: "M-1001"},
		{Kind: "handback", RunID: "run-bridge-1", Epoch: 2},
	} {
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, srv.URL()+"/api/control", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+srv.Token())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("control %s failed with status %d", payload.Kind, resp.StatusCode)
		}
	}
	if host.takeovers != 1 || host.handbacks != 1 || len(host.acts) != 1 || host.acts[0] != `set_value "Member ID" "M-1001"` {
		t.Fatalf("unexpected host calls: takeovers=%d handbacks=%d acts=%v", host.takeovers, host.handbacks, host.acts)
	}
}

func TestServeRefusesToPrintTheBridgeTokenIntoALog(t *testing.T) {
	root := t.TempDir()
	logFile, err := os.Create(filepath.Join(root, "stderr.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	for name, stderr := range map[string]io.Writer{"buffer": &bytes.Buffer{}, "file": logFile} {
		opts := &serveFlags{qualifyBridge: true}
		opts.root = root
		err := runServe(t.Context(), opts, nil, strings.NewReader(""), io.Discard, stderr)
		if err == nil || !strings.Contains(err.Error(), "requires stderr to be a terminal") {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	if info, err := logFile.Stat(); err != nil || info.Size() != 0 {
		t.Fatalf("something was written to the log: %v, %v", info, err)
	}
}
