package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
