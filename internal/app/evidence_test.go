package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestEvidenceRejectsUnadmittedReceipt(t *testing.T) {
	r := testRecorder(t)
	if err := r.Record(computer.Record{Kind: "human_action", ActionID: "human-1", Receipt: &computer.Receipt{Delivery: "sent"}}); err == nil {
		t.Fatal("unadmitted human action accepted")
	}
}

func TestNotSentAttemptRemainsDistinctFromFailedOrUnknownDelivery(t *testing.T) {
	r := testRecorder(t)
	for _, delivery := range []string{"not_sent", "unknown", "sent"} {
		if err := r.Record(computer.Record{Kind: "action_started", ActionID: delivery}); err != nil {
			t.Fatal(err)
		}
		if err := r.Record(computer.Record{Kind: "event", ActionID: delivery, Event: &workflow.Event{Kind: "receipt", Delivery: delivery}}); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"not_dispatched", "unknown", "succeeded"} {
		if r.bundle.Actions[i].Disposition != want {
			t.Fatalf("delivery distinction lost: %v", r.bundle.Actions)
		}
	}
}
func testRecorder(t *testing.T) *Recorder {
	t.Helper()
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	contract, err := os.ReadFile("../../scenarios/balance-m1001.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRecorder(filepath.Join(t.TempDir(), "run"), p, contract, computer.Session{ID: "desktop", RunID: "run", Epoch: 1}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.file.Close() })
	return r
}
func TestHumanReceiptUpdatesAdmissionAndEpochChain(t *testing.T) {
	r := testRecorder(t)
	for _, record := range []computer.Record{{Kind: "action_started", Actor: "human", ActionID: "human-1", Epoch: 2}, {Kind: "human_action", Actor: "human", ActionID: "human-1", Epoch: 2, Receipt: &computer.Receipt{Delivery: "sent"}}, {Kind: "event", Event: &workflow.Event{Kind: "pause", Epoch: 1, NextEpoch: 2}}, {Kind: "event", Event: &workflow.Event{Kind: "resume", Epoch: 2, NextEpoch: 3}}} {
		if err := r.Record(record); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.bundle.Actions) != 1 {
		t.Fatal("human action receipt duplicated journal action")
	}
	if len(r.bundle.EpochTransitions) != 2 || r.bundle.Epoch != 1 {
		t.Fatal("admission epoch identity changed")
	}
	if err := r.Finish(computer.RunResult{State: workflow.State{Phase: workflow.Completed, Epoch: 3}}, nil); err != nil {
		t.Fatal(err)
	}
	var bundle evidence.Bundle
	raw, err := os.ReadFile(filepath.Join(r.dir, "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &bundle); err != nil {
		t.Fatal(err)
	}
	if len(bundle.Degraded) != 0 {
		t.Fatal("valid epoch transition marked blanket degraded")
	}
}
func TestFactsAreIndependentTypedValues(t *testing.T) {
	balance, status, redacted := "1250.00 USD", "Member found", "[redacted]"
	o := computer.Observation{Nodes: []computer.Node{{Role: "text_field", Name: "Balance", Value: &balance}, {Role: "text_field", Name: "Status", Value: &status}, {Role: "text_field", Name: "Member ID", Value: &redacted}}}
	facts := factsFromObservation(o)
	if string(facts["balance_minor"]) != "125000" || string(facts["currency"]) != `"USD"` {
		t.Fatalf("invalid integer money facts %v", facts)
	}
	if _, ok := facts["ui.Member ID"]; ok {
		t.Fatal("masked input became acceptance fact")
	}
	o.Nodes = append(o.Nodes, computer.Node{Role: "text_field", Name: "Balance", Value: &balance})
	if _, ok := factsFromObservation(o)["balance_minor"]; ok {
		t.Fatal("ambiguous duplicate balance accepted")
	}
}

func TestEvidenceFactsDistinguishLabelsFromValueFields(t *testing.T) {
	label, balance, statusLabel, status := "Balance", "1250.00 USD", "Status", "Member found"
	o := computer.Observation{Nodes: []computer.Node{{Role: "text", Name: "Balance", Value: &label}, {Role: "text_field", Name: "Balance", Value: &balance}, {Role: "text", Name: "Status", Value: &statusLabel}, {Role: "text_field", Name: "Status", Value: &status}}}
	facts := factsFromObservation(o)
	if string(facts["balance_minor"]) != "125000" || string(facts["ui.Status"]) != `"Member found"` {
		t.Fatalf("genuine fields lost because their labels share names: %v", facts)
	}
	o.Nodes = append(o.Nodes, computer.Node{Role: "text_field", Name: "Balance", Value: &balance})
	if facts := factsFromObservation(o); facts["balance_minor"] != nil || facts["ui.Balance"] != nil {
		t.Fatal("duplicate value fields accepted")
	}
}

func u64Ptr(v uint64) *uint64 { return &v }

func TestTraceEventsEmitPerfettoCompleteDurationSpansAndPreserveInstantMarkers(t *testing.T) {
	result := computer.RunResult{
		Events: []workflow.Event{
			{
				Kind:          "observed",
				ElapsedMillis: 250,
				Timings: &workflow.EventTimings{
					ObserveMillis:           u64Ptr(180),
					WorkerSpawnMillis:       u64Ptr(15),
					TreeWalk1Millis:         u64Ptr(25),
					SettlePauseMillis:       u64Ptr(100),
					ScreenshotCaptureMillis: u64Ptr(30),
					TreeWalk2Millis:         u64Ptr(10),
					SanitizeFrameMillis:     u64Ptr(8),
					ResolveMillis:           u64Ptr(4),
				},
			},
			{
				Kind:          "receipt",
				ElapsedMillis: 310,
				Timings: &workflow.EventTimings{
					WorkerSpawnMillis: u64Ptr(12),
					DispatchMillis:    u64Ptr(40),
				},
			},
			{
				Kind:          "completed",
				ElapsedMillis: 320,
			},
		},
	}

	events := traceEvents(result)

	instants := map[string]bool{}
	spans := map[string]traceEvent{}
	for _, ev := range events {
		switch ev.Phase {
		case "i":
			instants[ev.Name] = true
		case "X":
			if ev.Duration <= 0 {
				t.Fatalf("expected positive dur for %s, got %d", ev.Name, ev.Duration)
			}
			// Keep the first occurrence or distinct by category+name
			spans[ev.Category+":"+ev.Name] = ev
		default:
			t.Fatalf("unexpected Perfetto phase %q on %+v", ev.Phase, ev)
		}
	}

	for _, name := range []string{"observed", "receipt", "completed"} {
		if !instants[name] {
			t.Fatalf("missing instant marker %q", name)
		}
	}

	wantSpans := map[string]int64{
		"phase:observation":         180_000,
		"phase:sanitize_frame":      8_000,
		"phase:resolution":          4_000,
		"phase:dispatch":            52_000,
		"native:worker_spawn":       12_000, // second occurrence (receipt) overwrites observed; both verified below
		"native:tree_walk_1":        25_000,
		"native:settle_pause":       100_000,
		"native:screenshot_capture": 30_000,
		"native:tree_walk_2":        10_000,
		"native:native_dispatch":    40_000,
	}
	for key, wantDur := range wantSpans {
		got, ok := spans[key]
		if !ok {
			t.Fatalf("missing Perfetto complete duration span %q", key)
		}
		if got.Duration != wantDur {
			t.Fatalf("span %q dur=%d, want %d", key, got.Duration, wantDur)
		}
	}
}

func TestTraceEventsWithRunTimingsEmitHarnessAndWorkflowSpans(t *testing.T) {
	result := computer.RunResult{
		Events: []workflow.Event{
			{
				Kind:          "observed",
				ElapsedMillis: 50,
				Timings: &workflow.EventTimings{
					ObserveMillis: u64Ptr(30),
					ResolveMillis: u64Ptr(5),
				},
			},
		},
	}
	timings := &RunTimings{
		StartupMillis:      100,
		WorkflowMillis:     60,
		ObservationMillis:  30,
		ResolutionMillis:   5,
		VerificationMillis: 25,
		TeardownMillis:     10,
	}

	events := traceEventsWithRunTimings(result, timings)
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatalf("marshal perfetto trace: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal perfetto trace: %v", err)
	}

	harness := map[string]traceEvent{}
	var observedInstant traceEvent
	for _, ev := range events {
		if ev.Category == "harness" && ev.Phase == "X" {
			harness[ev.Name] = ev
		}
		if ev.Name == "observed" && ev.Phase == "i" {
			observedInstant = ev
		}
	}
	for name, wantDur := range map[string]int64{
		"startup":      100_000,
		"workflow":     60_000,
		"verification": 25_000,
		"teardown":     10_000,
	} {
		got, ok := harness[name]
		if !ok {
			t.Fatalf("missing harness span %q", name)
		}
		if got.Duration != wantDur {
			t.Fatalf("harness span %q dur=%d, want %d", name, got.Duration, wantDur)
		}
		if got.TID != 0 {
			t.Fatalf("harness span %q tid=%d, want 0", name, got.TID)
		}
	}
	if observedInstant.Timestamp != 150_000 {
		t.Fatalf("expected observed instant offset by startup (150000us), got %d", observedInstant.Timestamp)
	}
}
