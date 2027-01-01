package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

func TestRecorderCapturesSelectorFailuresWithoutChangingBundleSchema(t *testing.T) {
	p := testHintProgram(t)
	contract, err := json.Marshal(evidence.Contract{
		SchemaVersion: 1,
		Criteria:      []evidence.Criterion{{ID: "ok", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "ev-run")
	rec, err := NewRecorder(dir, p, contract, computer.Session{ID: "s1", RunID: "run-1", Epoch: 1}, "policy-sha")
	if err != nil {
		t.Fatal(err)
	}

	// Admit actions and record hit, missing, ambiguous, and observe_failed events.
	for _, r := range []computer.Record{
		{Kind: "action_started", ActionID: "run-1:click_search", Epoch: 1},
		{Kind: "event", ActionID: "run-1:click_search", Epoch: 1, Event: &workflow.Event{
			Kind: "observed", ActionID: "run-1:click_search",
			Observation: workflow.Observation{Complete: true, Matches: 1, Target: "search", StrategyIndex: 0},
		}},
		{Kind: "event", ActionID: "run-1:click_search", Epoch: 1, Event: &workflow.Event{
			Kind: "observed", ActionID: "run-1:click_search",
			Observation: workflow.Observation{Complete: true, Matches: 0, Target: "search", StrategyIndex: 0, Reason: "not_found"},
		}},
		{Kind: "event", ActionID: "run-1:click_search", Epoch: 1, Event: &workflow.Event{
			Kind: "observed", ActionID: "run-1:click_search",
			Observation: workflow.Observation{Complete: true, Matches: 2, Target: "search", StrategyIndex: 1, Reason: "ambiguous"},
		}},
		{Kind: "event", ActionID: "run-1:read_balance", Epoch: 1, Event: &workflow.Event{
			Kind: "observe_failed", ActionID: "run-1:read_balance",
			FailureCode: "observation_inconsistent", Reason: "window_settling",
			Observation: workflow.Observation{Target: "balance_field", StrategyIndex: 0},
		}},
	} {
		if err := rec.Record(r); err != nil {
			t.Fatalf("Record(%s): %v", r.Kind, err)
		}
	}
	if err := rec.Finish(computer.RunResult{State: workflow.State{Phase: workflow.Failed}}, nil); err != nil {
		t.Fatal(err)
	}

	outcomes := rec.SelectorOutcomes()
	if len(outcomes) != 4 {
		t.Fatalf("SelectorOutcomes len = %d, want 4: %+v", len(outcomes), outcomes)
	}
	wantKinds := []SelectorOutcomeKind{
		SelectorOutcomeHit,
		SelectorOutcomeMissing,
		SelectorOutcomeAmbiguous,
		SelectorOutcomeObserveFailed,
	}
	for i, want := range wantKinds {
		if outcomes[i].Kind != want {
			t.Fatalf("outcomes[%d].Kind = %q, want %q", i, outcomes[i].Kind, want)
		}
	}

	// Verify evidence.Bundle wire format keeps only successful LocatorHits.
	rawBundle, err := os.ReadFile(filepath.Join(dir, "bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded evidence.Bundle
	if err := workflow.DecodeStrict(rawBundle, &decoded); err != nil {
		t.Fatalf("bundle.json failed strict decode: %v", err)
	}
	if len(decoded.LocatorHits) != 1 || decoded.LocatorHits[0].Target != "search" {
		t.Fatalf("bundle.LocatorHits = %+v, want 1 hit for search", decoded.LocatorHits)
	}
}

func TestIngestFinishedRunRecordsSelectorFailuresAndFiltersPrompt(t *testing.T) {
	a, _ := newBankHintApp(t)
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	p := testHintProgram(t)
	contract, err := json.Marshal(evidence.Contract{
		SchemaVersion: 1,
		Criteria:      []evidence.Criterion{{ID: "ok", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "ev-ingest")
	rec, err := NewRecorder(dir, p, contract, computer.Session{ID: "s1", RunID: "run-ingest-1", Epoch: 1}, "policy-sha")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []computer.Record{
		{Kind: "action_started", ActionID: "run-ingest-1:click_search", Epoch: 1},
		{Kind: "event", ActionID: "run-ingest-1:click_search", Epoch: 1, Event: &workflow.Event{
			Kind: "observed", ActionID: "run-ingest-1:click_search",
			Observation: workflow.Observation{Complete: true, Matches: 1, Target: "search", StrategyIndex: 0},
		}},
		{Kind: "event", ActionID: "run-ingest-1:click_search", Epoch: 1, Event: &workflow.Event{
			Kind: "observed", ActionID: "run-ingest-1:click_search",
			Observation: workflow.Observation{Complete: true, Matches: 1, Target: "search", StrategyIndex: 0},
		}},
		{Kind: "event", ActionID: "run-ingest-1:click_search", Epoch: 1, Event: &workflow.Event{
			Kind: "observe_failed", ActionID: "run-ingest-1:click_search",
			FailureCode: "observation_inconsistent",
			Observation: workflow.Observation{Target: "search", StrategyIndex: 0},
		}},
		{Kind: "event", ActionID: "run-ingest-1:read_balance", Epoch: 1, Event: &workflow.Event{
			Kind: "observed", ActionID: "run-ingest-1:read_balance",
			Observation: workflow.Observation{Complete: true, Matches: 0, Target: "balance_field", StrategyIndex: 0},
		}},
	} {
		if err := rec.Record(r); err != nil {
			t.Fatal(err)
		}
	}

	e := &runEntry{
		done:        make(chan struct{}),
		startedAt:   time.Now().UTC(),
		application: binding.Profile.Application,
		tenant:      binding.Profile.Tenant,
		view: RunView{
			RunID:      "run-ingest-1",
			Capability: p.Capability(),
			State:      workflow.State{Phase: workflow.Failed},
		},
	}
	a.ingestFinishedRun(context.Background(), false, e, binding, "replay", rec, nil)

	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	stats, err := store.ListSelectors(context.Background(), memory.SelectorFilter{
		Application: binding.Profile.Application,
		Tenant:      binding.Profile.Tenant,
	})
	if err != nil {
		t.Fatal(err)
	}
	byTarget := map[string]memory.SelectorStat{}
	for _, st := range stats {
		byTarget[st.Target] = st
	}
	if byTarget["search"].Hits != 2 || byTarget["search"].Failures != 1 {
		t.Fatalf("search stat = %+v, want hits=2 failures=1", byTarget["search"])
	}
	if byTarget["balance_field"].Hits != 0 || byTarget["balance_field"].Failures != 1 || byTarget["balance_field"].ReliabilityScore != 0 {
		t.Fatalf("balance_field stat = %+v, want hits=0 failures=1 score=0", byTarget["balance_field"])
	}

	prompt := a.memoryPromptContext(context.Background(), binding.Profile.Application, binding.Profile.Tenant, "balance", nil)
	if !strings.Contains(prompt, "target=search") || !strings.Contains(prompt, "failures=1") {
		t.Fatalf("prompt missing healthy search selector with failure count:\n%s", prompt)
	}
	if strings.Contains(prompt, "target=balance_field") {
		t.Fatalf("prompt leaked degraded balance_field selector:\n%s", prompt)
	}
}

func TestHintStoreRecordDriftDemotesMissingAndAmbiguousRungs(t *testing.T) {
	store := NewHintStore(t.TempDir())
	p := testHintProgram(t)
	policy := hintBankPolicy()
	key := hintKeyFor(p, "north")

	// Seed rung 0 with higher successes than rung 1, plus cached NativePaths for both.
	for i := 0; i < 3; i++ {
		if _, err := store.Record(key, p, policy, HintUpdate{
			Verified:    true,
			Rungs:       map[string]int{"balance_field": 0},
			NativePaths: map[string][]uint32{"balance_field": {1, 0}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Record(key, p, policy, HintUpdate{
		Verified:    true,
		Rungs:       map[string]int{"balance_field": 1},
		NativePaths: map[string][]uint32{"balance_field": {1, 2}},
	}); err != nil {
		t.Fatal(err)
	}

	// Drift check reports rung 0 ambiguous: should demote rung 0 and promote rung 1.
	report := DriftReport{
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
		Targets: []computer.TargetDrift{
			{Target: "balance_field", Found: false, Ambiguous: true, StrategyIndex: 0, Matches: 2, Reason: "ambiguous"},
		},
	}
	digest1, err := store.RecordDrift(key, report, 80, p.Capability().Limits)
	if err != nil {
		t.Fatalf("RecordDrift(ambiguous): %v", err)
	}
	entry, loadedDigest, exists, err := store.Load(key)
	if err != nil || !exists || loadedDigest != digest1 {
		t.Fatalf("Load after ambiguous drift: exists=%v digest=%q want=%q err=%v", exists, loadedDigest, digest1, err)
	}
	th := entry.Targets["balance_field"]
	if th.RungSuccesses[0] != 0 || len(th.NativePaths[0]) != 0 {
		t.Fatalf("expected rung 0 demoted and native path cleared, got %+v", th)
	}
	if th.RungSuccesses[1] != 1 {
		t.Fatalf("expected rung 1 preserved, got %+v", th)
	}
	hints := BuildHints(entry, loadedDigest, p, policy)
	if hints == nil || !slices.Equal(hints.TargetOrder["balance_field"], []int{1, 0}) {
		t.Fatalf("expected TargetOrder [1, 0] after demoting rung 0, got %+v", hints)
	}

	// Drift check reports target completely missing (StrategyIndex == -1): clears all rungs and paths.
	missingReport := DriftReport{
		Tenant:       "north",
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
		Targets: []computer.TargetDrift{
			{Target: "balance_field", Found: false, StrategyIndex: -1, Reason: "missing"},
		},
	}
	digest2, err := store.RecordDrift(key, missingReport, 0, p.Capability().Limits)
	if err != nil {
		t.Fatalf("RecordDrift(missing): %v", err)
	}
	entry2, loadedDigest2, exists, err := store.Load(key)
	if err != nil || !exists || loadedDigest2 != digest2 {
		t.Fatalf("Load after missing drift: exists=%v err=%v", exists, err)
	}
	if len(entry2.Targets["balance_field"].RungSuccesses) != 0 || len(entry2.Targets["balance_field"].NativePaths) != 0 {
		t.Fatalf("expected all rungs and paths cleared on missing target, got %+v", entry2.Targets["balance_field"])
	}
}

func TestRecordDriftTelemetryUpdatesBothStoresAndIsolatesSQLiteFailures(t *testing.T) {
	a, _ := newBankHintApp(t)
	p, binding, err := a.CompileForTenant("examples/balance.json", "north")
	if err != nil {
		t.Fatal(err)
	}
	key := hintKeyFor(p, binding.Profile.Tenant)

	// Seed a favored rung in HintStore.
	if _, err := a.hints.Record(key, p, binding.Policy, HintUpdate{
		Verified:    true,
		Rungs:       map[string]int{"search": 0},
		NativePaths: map[string][]uint32{"search": {0, 1}},
	}); err != nil {
		t.Fatal(err)
	}

	report := DriftReport{
		Tenant:       binding.Profile.Tenant,
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
		Targets: []computer.TargetDrift{
			{Target: "member", Found: true, StrategyIndex: 0, Matches: 1},
			{Target: "search", Found: false, StrategyIndex: -1, Reason: "missing"},
		},
	}
	a.recordDriftTelemetry(context.Background(), key, binding, report, 100, p.Capability().Limits, "drift-run-1")

	// HintStore updated and demoted "search".
	entry, _, exists, err := a.hints.Load(key)
	if err != nil || !exists {
		t.Fatalf("HintStore Load failed: exists=%v err=%v", exists, err)
	}
	if len(entry.Targets["search"].RungSuccesses) != 0 || len(entry.Targets["search"].NativePaths) != 0 {
		t.Fatalf("expected search demoted in HintStore, got %+v", entry.Targets["search"])
	}
	if entry.Targets["member"].RungSuccesses[0] != 1 {
		t.Fatalf("expected member hit in HintStore, got %+v", entry.Targets["member"])
	}

	// MemoryStore recorded selector_stats failure and drift quirk.
	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	stats, err := store.ListSelectors(context.Background(), memory.SelectorFilter{
		Application: binding.Profile.Application,
		Tenant:      binding.Profile.Tenant,
	})
	if err != nil {
		t.Fatal(err)
	}
	byTarget := map[string]memory.SelectorStat{}
	for _, st := range stats {
		byTarget[st.Target] = st
	}
	if byTarget["search"].Failures != 1 || byTarget["search"].ReliabilityScore != 0 {
		t.Fatalf("MemoryStore search stat = %+v, want failures=1 score=0", byTarget["search"])
	}
	if byTarget["member"].Hits != 1 || byTarget["member"].Failures != 0 {
		t.Fatalf("MemoryStore member stat = %+v, want hits=1 failures=0", byTarget["member"])
	}
	qRes, err := store.QueryContext(context.Background(), memory.QueryOptions{
		Application: binding.Profile.Application,
		Tenant:      binding.Profile.Tenant,
		Query:       "search",
	})
	if err != nil {
		t.Fatal(err)
	}
	foundQuirk := false
	for _, q := range qRes.Quirks {
		if q.Kind == "drift" && q.Cue == "drift:search" {
			foundQuirk = true
			break
		}
	}
	if !foundQuirk {
		t.Fatalf("expected drift:search quirk in MemoryStore, got %+v", qRes.Quirks)
	}

	// Guardrail: closing SQLite must never block or corrupt HintStore updates.
	if err := a.closeMemoryStore(); err != nil {
		t.Fatal(err)
	}
	report2 := DriftReport{
		Tenant:       binding.Profile.Tenant,
		CapabilityID: p.Capability().ID,
		Revision:     p.Capability().Revision,
		Targets: []computer.TargetDrift{
			{Target: "balance", Found: true, StrategyIndex: 0, Matches: 1},
		},
	}
	a.recordDriftTelemetry(context.Background(), key, binding, report2, 90, p.Capability().Limits, "drift-run-2")
	entry2, _, exists, err := a.hints.Load(key)
	if err != nil || !exists {
		t.Fatalf("HintStore corrupted or failed when SQLite closed: exists=%v err=%v", exists, err)
	}
	if entry2.Targets["balance"].RungSuccesses[0] != 1 {
		t.Fatalf("expected HintStore update to succeed when SQLite closed, got %+v", entry2.Targets["balance"])
	}
}

func TestRememberDriftCoordinatesTaskMemoryHintStoreAndMemoryStore(t *testing.T) {
	a, _ := newBankHintApp(t)
	p, binding, err := a.CompileForTenant("examples/balance.json", "north")
	if err != nil {
		t.Fatal(err)
	}
	key := hintKeyFor(p, binding.Profile.Tenant)

	// Seed HintStore with rung 0 favored for "search".
	if _, err := a.hints.Record(key, p, binding.Policy, HintUpdate{
		Verified:    true,
		Rungs:       map[string]int{"search": 0},
		NativePaths: map[string][]uint32{"search": {1, 4}},
	}); err != nil {
		t.Fatal(err)
	}

	capSpec := p.Capability()
	capSpec.Limits.ObservationAttempts = 2
	e := &runEntry{
		done:        make(chan struct{}),
		application: binding.Profile.Application,
		tenant:      binding.Profile.Tenant,
		view: RunView{
			RunID:      "run-drift-coord",
			Capability: capSpec,
			State:      workflow.State{Phase: workflow.Paused, Cause: workflow.FailureAmbiguousTarget},
			Records: []computer.Record{
				{Kind: "event", ActionID: "run-drift-coord:search", Event: &workflow.Event{
					Kind: "observed", ActionID: "run-drift-coord:search",
					Observation: workflow.Observation{Complete: true, Matches: 0, Target: "search", StrategyIndex: 0, Reason: "missing"},
				}},
				{Kind: "event", ActionID: "run-drift-coord:search", Event: &workflow.Event{
					Kind: "observed", ActionID: "run-drift-coord:search",
					Observation: workflow.Observation{Complete: true, Matches: 0, Target: "search", StrategyIndex: 0, Reason: "missing"},
				}},
			},
		},
	}
	catEntry := catalog.Entry{
		ID:       capSpec.ID,
		Revision: capSpec.Revision,
		SHA256:   p.Digest(),
		Path:     "examples/balance.json",
	}

	if !a.rememberDrift(DiscoveryRequest{Tenant: binding.Profile.Tenant}, binding.Profile, e, catEntry) {
		t.Fatal("rememberDrift returned false, want true")
	}

	// 1. TaskMemory marked drifted.
	tmEntries, err := a.taskMemory.Entries()
	if err != nil {
		t.Fatal(err)
	}
	driftedInTaskMemory := false
	for _, tm := range tmEntries {
		if tm.CapabilityID == catEntry.ID && tm.Revision == catEntry.Revision && tm.DriftedAt != "" {
			driftedInTaskMemory = true
			break
		}
	}
	if !driftedInTaskMemory {
		t.Fatalf("expected taskMemory entry marked drifted, got %+v", tmEntries)
	}

	// 2. HintStore demoted rung 0 and cleared stale native path with valid digest.
	hintEntry, _, exists, err := a.hints.Load(key)
	if err != nil || !exists {
		t.Fatalf("HintStore Load failed: exists=%v err=%v", exists, err)
	}
	if hintEntry.Targets["search"].RungSuccesses[0] != 0 || len(hintEntry.Targets["search"].NativePaths[0]) != 0 {
		t.Fatalf("expected search rung 0 demoted in HintStore, got %+v", hintEntry.Targets["search"])
	}

	// 3. MemoryStore recorded selector_stats failure and drift quirk.
	store, err := a.MemoryStore()
	if err != nil {
		t.Fatal(err)
	}
	stats, err := store.ListSelectors(context.Background(), memory.SelectorFilter{
		Application: binding.Profile.Application,
		Tenant:      binding.Profile.Tenant,
		Target:      "search",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].Failures != 1 || stats[0].ReliabilityScore != 0 {
		t.Fatalf("MemoryStore search stats = %+v, want 1 row with failures=1 score=0", stats)
	}
	qRes, err := store.QueryContext(context.Background(), memory.QueryOptions{
		Application: binding.Profile.Application,
		Tenant:      binding.Profile.Tenant,
		Query:       "search",
	})
	if err != nil {
		t.Fatal(err)
	}
	foundQuirk := false
	for _, q := range qRes.Quirks {
		if q.Kind == "drift" && q.Cue == "drift:search" {
			foundQuirk = true
			break
		}
	}
	if !foundQuirk {
		t.Fatalf("expected drift:search quirk in MemoryStore, got %+v", qRes.Quirks)
	}
}
