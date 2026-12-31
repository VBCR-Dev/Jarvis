package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestStartRejectsUnsupportedMode(t *testing.T) {
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer a.Close()

	_, err = a.Start(StartRequest{
		Tenant: "north",
		Mode:   computer.SessionMode("invalid_mode"),
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported session mode") {
		t.Fatalf("expected unsupported session mode error, got %v", err)
	}
}

func TestStartRequestModeJSONRoundTrip(t *testing.T) {
	for _, mode := range []computer.SessionMode{
		computer.ModeDrive,
		computer.ModeDryRun,
		computer.ModeBackground,
		computer.ModeGuide,
	} {
		req := StartRequest{Tenant: "north", Mode: mode}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal(%s): %v", mode, err)
		}
		var decoded StartRequest
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("Unmarshal(%s): %v", mode, err)
		}
		if decoded.Mode != mode {
			t.Fatalf("decoded mode=%q want=%q", decoded.Mode, mode)
		}
	}
}

func TestRecorderMapsDryRunReceiptToNotDispatched(t *testing.T) {
	rec := testRecorder(t)
	actionID := "run:search"
	if err := rec.Record(computer.Record{Kind: "action_started", ActionID: actionID, Epoch: 1}); err != nil {
		t.Fatalf("Record action_started: %v", err)
	}
	if err := rec.Record(computer.Record{
		Kind:     "event",
		ActionID: actionID,
		Epoch:    1,
		Event:    &workflow.Event{Kind: "receipt", ActionID: actionID, Delivery: "dry_run"},
	}); err != nil {
		t.Fatalf("Record receipt: %v", err)
	}
	if len(rec.bundle.Actions) != 1 || rec.bundle.Actions[0].Disposition != "not_dispatched" {
		t.Fatalf("actions=%+v want disposition=not_dispatched", rec.bundle.Actions)
	}
}

// A replay that sends no input must say so in its view and beside its bundle,
// and must not count for or against the capability.
func TestReplayInDryRunIsMarkedAndSendsNoInput(t *testing.T) {
	opLog := filepath.Join(t.TempDir(), "ops.log")
	t.Setenv("JARVIS_DIAGNOSTIC_LOG", opLog)
	a, req := diagnosticApp(t, "Diagnostic bank")
	req.Mode = "dry-run" // an accepted spelling, never an emitted one
	id, err := a.Start(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := a.Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if v.Mode != computer.ModeDryRun || v.State.Phase != workflow.Completed {
		t.Fatalf("mode=%q phase=%s error=%s", v.Mode, v.State.Phase, v.Error)
	}
	raw, err := os.ReadFile(filepath.Join(v.EvidenceDir, "mode.json"))
	if err != nil || !strings.Contains(string(raw), `"dry_run"`) || !strings.Contains(string(raw), `"sends_input": false`) {
		t.Fatalf("mode.json = %s (%v)", raw, err)
	}
	program, err := a.Compile(req.CapabilityPath)
	if err != nil {
		t.Fatal(err)
	}
	if st := a.storedStability("probe", "1", program.Digest()); st != nil {
		t.Fatalf("a dry run was counted as a replay: %+v", st)
	}
	ops, err := os.ReadFile(opLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range strings.Fields(string(ops)) {
		if op == "act" || op == "approve" || op == "focus" {
			t.Fatalf("dry run sent %q to the broker", op)
		}
	}
}
