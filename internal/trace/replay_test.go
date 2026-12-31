package trace

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestOfflineTraceRejectsForeignAndTamperedState(t *testing.T) {
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := workflow.NewState(p, "run", "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	event := workflow.Event{Sequence: 1, RunID: "run", SessionID: "session", Epoch: 1, Kind: "cancel"}
	state, _, err := workflow.Reduce(p, initial, event, nil)
	if err != nil {
		t.Fatal(err)
	}
	j := Journal{Initial: initial, State: state, Events: []workflow.Event{event}}
	encoded, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Replay(raw, encoded, nil); err != nil {
		t.Fatal(err)
	}
	forged := Journal{Initial: initial, State: initial, Events: []workflow.Event{}}
	forged.Initial.Phase = workflow.Completed
	forged.State.Phase = workflow.Completed
	encoded, _ = json.Marshal(forged)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("forged completed initial state accepted without events")
	}
	encoded, _ = json.Marshal(j)
	encoded = append(encoded[:len(encoded)-1], []byte(`,"passed":true}`)...)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("unrecognized runner verdict accepted")
	}
	j.State.Phase = workflow.Completed
	encoded, _ = json.Marshal(j)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("forged terminal completion accepted")
	}
	j.State = state
	j.Events[0].RunID = "foreign"
	encoded, _ = json.Marshal(j)
	if _, err = Replay(raw, encoded, nil); err == nil {
		t.Fatal("foreign event accepted")
	}
}

func TestReplayStepsReturnsPerEventStateSnapshots(t *testing.T) {
	raw, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := workflow.NewState(p, "run-step", "session-step", 1)
	if err != nil {
		t.Fatal(err)
	}
	ev1 := workflow.Event{Sequence: 1, RunID: "run-step", SessionID: "session-step", Epoch: 1, NextEpoch: 2, Kind: "pause", Reason: "operator pause"}
	s1, _, err := workflow.Reduce(p, initial, ev1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev2 := workflow.Event{Sequence: 2, RunID: "run-step", SessionID: "session-step", Epoch: 2, Kind: "cancel", Reason: "operator cancel"}
	s2, _, err := workflow.Reduce(p, s1, ev2, nil)
	if err != nil {
		t.Fatal(err)
	}
	j := Journal{Initial: initial, State: s2, Events: []workflow.Event{ev1, ev2}}
	encoded, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ReplaySteps(raw, encoded, nil)
	if err != nil {
		t.Fatalf("ReplaySteps failed: %v", err)
	}
	if !reflect.DeepEqual(res.Initial, initial) {
		t.Fatalf("Initial = %+v, want %+v", res.Initial, initial)
	}
	if !reflect.DeepEqual(res.State, s2) {
		t.Fatalf("State = %+v, want %+v", res.State, s2)
	}
	if len(res.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(res.Steps))
	}
	if res.Steps[0].Index != 0 || !reflect.DeepEqual(res.Steps[0].After, s1) || res.Steps[0].Event.Kind != "pause" {
		t.Fatalf("step 0 mismatch: %+v", res.Steps[0])
	}
	if res.Steps[1].Index != 1 || !reflect.DeepEqual(res.Steps[0].After, s1) || !reflect.DeepEqual(res.Steps[1].After, s2) || res.Steps[1].Event.Kind != "cancel" {
		t.Fatalf("step 1 mismatch: %+v", res.Steps[1])
	}

	// Enforce 4096-event bound on stepped replay.
	tooMany := Journal{Initial: initial, State: initial, Events: make([]workflow.Event, 4097)}
	overEncoded, err := json.Marshal(tooMany)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplaySteps(raw, overEncoded, nil); err == nil {
		t.Fatal("expected error when trace exceeds 4096 events")
	}
}

func TestBoundStepsOmitsStepsOverLimit(t *testing.T) {
	steps := []ReplayStep{{Index: 0}, {Index: 1}, {Index: 2}}
	kept, truncated, err := BoundSteps(steps, 1<<20)
	if err != nil || truncated || len(kept) != len(steps) {
		t.Fatalf("under limit: kept=%d truncated=%v err=%v, want all steps kept", len(kept), truncated, err)
	}
	kept, truncated, err = BoundSteps(steps, 16)
	if err != nil || !truncated || kept != nil {
		t.Fatalf("over limit: kept=%v truncated=%v err=%v, want no steps and truncated", kept, truncated, err)
	}
}

func TestReplayStepOmitsBefore(t *testing.T) {
	encoded, err := json.Marshal(ReplayStep{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["before"]; ok {
		t.Fatal("ReplayStep still encodes a before state")
	}
}

func TestReplayEventsJSONLDecodesV1AndV2WithAlignedSixClockTable(t *testing.T) {
	capBytes, err := os.ReadFile("../../examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(capBytes)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := workflow.NewState(p, "run-ev", "sess-ev", 1)
	if err != nil {
		t.Fatal(err)
	}
	ev1 := workflow.Event{Sequence: 1, RunID: "run-ev", SessionID: "sess-ev", Epoch: 1, NextEpoch: 2, Kind: "pause", Reason: "pause"}
	s1, _, err := workflow.Reduce(p, initial, ev1, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev2 := workflow.Event{Sequence: 2, RunID: "run-ev", SessionID: "sess-ev", Epoch: 2, Kind: "cancel", Reason: "cancel"}
	s2, _, err := workflow.Reduce(p, s1, ev2, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Legacy v1 events.jsonl (no schema_version, no timing).
	v1Rec1, _ := json.Marshal(computer.Record{Kind: "event", ActionID: "run-ev:1", Actor: "automation", Epoch: 1, Event: &ev1})
	v1Rec2, _ := json.Marshal(computer.Record{Kind: "event", ActionID: "run-ev:2", Actor: "automation", Epoch: 2, Event: &ev2})
	v1Raw := append(append(v1Rec1, '\n'), append(v1Rec2, '\n')...)
	resV1, err := ReplayEventsJSONL(capBytes, v1Raw, nil)
	if err != nil {
		t.Fatalf("ReplayEventsJSONL v1 failed: %v", err)
	}
	if resV1.SchemaVersion != computer.RecordSchemaV1 || !reflect.DeepEqual(resV1.State, s2) {
		t.Fatalf("v1 replay mismatch: version=%d state=%+v want=%+v", resV1.SchemaVersion, resV1.State, s2)
	}
	if len(resV1.Timings) != 0 || resV1.TimingTable != "" {
		t.Fatalf("expected empty timings for v1 journal, got %+v", resV1.Timings)
	}

	// Versioned v2 events.jsonl with embedded six-clock timings.
	timing1 := &computer.ActionTiming{
		ObservationMS: 12, TransportMS: 2, InferenceMS: 45, DispatchMS: 6,
		AppResponseMS: 18, FeedbackMS: 3, LineMS: 86, TotalMS: 88,
		Action: "step_01", Mode: "live", Label: "Search",
	}
	timing2 := &computer.ActionTiming{
		ObservationMS: 10, TransportMS: 1, InferenceMS: 30, DispatchMS: 0,
		AppResponseMS: 0, FeedbackMS: 2, LineMS: 43, TotalMS: 43,
		Action: "overlay_highlight", Mode: "guide", Label: "Target",
	}
	v2Rec1, _ := json.Marshal(computer.Record{SchemaVersion: computer.RecordSchemaV2, Kind: "event", Stage: "desktop_step", ActionID: "run-ev:1", Actor: "automation", Epoch: 1, Event: &ev1, Timing: timing1})
	v2Rec2, _ := json.Marshal(computer.Record{SchemaVersion: computer.RecordSchemaV2, Kind: "event", Stage: "guide_overlay", ActionID: "run-ev:2", Actor: "discovery", Epoch: 2, Event: &ev2, Timing: timing2})
	v2Raw := append(append(v2Rec1, '\n'), append(v2Rec2, '\n')...)
	resV2, err := ReplayEventsJSONL(capBytes, v2Raw, nil)
	if err != nil {
		t.Fatalf("ReplayEventsJSONL v2 failed: %v", err)
	}
	if resV2.SchemaVersion != computer.RecordSchemaV2 || !reflect.DeepEqual(resV2.State, s2) {
		t.Fatalf("v2 replay mismatch: version=%d state=%+v want=%+v", resV2.SchemaVersion, resV2.State, s2)
	}
	if len(resV2.Timings) != 2 {
		t.Fatalf("len(Timings) = %d, want 2", len(resV2.Timings))
	}
	for _, wantCol := range []string{"ACTION", "MODE", "OBS(ms)", "XPORT(ms)", "INFER(ms)", "DISP(ms)", "APP(ms)", "FDBK(ms)", "LINE(ms)", "TOTAL(ms)", "step_01", "live", "overlay_highlight", "guide"} {
		if !strings.Contains(resV2.TimingTable, wantCol) {
			t.Errorf("TimingTable missing %q:\n%s", wantCol, resV2.TimingTable)
		}
	}
}

// Timing repeats computer.ActionTiming, so the two must read and write alike.
func TestTimingMatchesTheRunnersOwn(t *testing.T) {
	sent := computer.ActionTiming{ObservationMS: 1, TransportMS: 2, InferenceMS: 3, DispatchMS: 4, AppResponseMS: 5, FeedbackMS: 6, LineMS: 7, TotalMS: 8, Action: "a", Mode: "drive", Label: "l"}
	raw, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var got Timing
	if err := workflow.DecodeStrict(raw, &got); err != nil {
		t.Fatal(err)
	}
	if computer.ActionTiming(got) != sent {
		t.Fatalf("%+v", got)
	}
	if recordSchemaV1 != computer.RecordSchemaV1 || recordSchemaV2 != computer.RecordSchemaV2 {
		t.Fatal("the record schema versions differ")
	}
}
