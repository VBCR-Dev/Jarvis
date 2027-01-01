package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

func setupDistillableNonBankWorkspace(t *testing.T) (string, *App) {
	t.Helper()
	root, a := setupRouterWorkspace(t)

	// Add a non-bank tenant profile and policy to test non-bank distilled capabilities.
	policyJSON := `{
  "schema_version": 1,
  "application": "acme-crm",
  "windows": ["Acme CRM"],
  "editable_fields": [
    {"role": "text_field", "name": "Customer Query"},
    {"role": "text_field", "name": "Filter"}
  ],
  "read_only_targets": [
    {"role": "text_field", "name": "Customer Query"},
    {"role": "text_field", "name": "Filter"},
    {"role": "text_field", "name": "Account Summary"},
    {"role": "button", "name": "Lookup"}
  ],
  "permitted_step_kinds": ["set_value", "type_text", "press", "extract", "conclude"],
  "permitted_effects": ["read", "change"],
  "sensitive_targets": [
    {"role": "text_field", "name": "Customer Query"}
  ],
  "unattended_change": false
}
`
	if err := os.WriteFile(filepath.Join(root, "policies", "acme-crm.json"), []byte(policyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	profileJSON := `{
  "schema_version": 1,
  "tenant": "acme",
  "application": "acme-crm",
  "policy": "acme-crm",
  "platforms": ["darwin", "windows", "linux"],
  "window_title": "Acme CRM",
  "read_only_targets": [
    {"role": "text_field", "name": "Customer Query"},
    {"role": "text_field", "name": "Filter"},
    {"role": "text_field", "name": "Account Summary"},
    {"role": "button", "name": "Lookup"}
  ],
  "parameters": [
    {"name": "customer_secret", "type": "string", "sensitive": true},
    {"name": "region", "type": "string", "sensitive": false}
  ]
}
`
	if err := os.WriteFile(filepath.Join(root, "profiles", "acme.json"), []byte(profileJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, a
}

func TestDistillNowWritesImmutableCompanionContractAndReplaysWithoutContractFlag(t *testing.T) {
	root, a := setupDistillableNonBankWorkspace(t)

	targets := map[string]workflow.Selector{
		"query":   {Strategies: []workflow.Selector{{Role: "text_field", Name: "Customer Query"}}, Rationale: "query field", Stability: "semantic"},
		"lookup":  {Strategies: []workflow.Selector{{Role: "button", Name: "Lookup"}}, Rationale: "lookup button", Stability: "semantic"},
		"summary": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Account Summary"}}, Rationale: "summary field", Stability: "semantic"},
	}
	steps := []workflow.Step{
		{ID: "s1", Kind: "set_value", Target: "query", Effect: "read", Input: workflow.Ref{Source: "input", Key: "region"}},
		{ID: "s2", Kind: "press", Target: "lookup", Effect: "read"},
		{ID: "s3", Kind: "extract", Target: "summary", Effect: "read", Output: "account_summary", OutputType: "string"},
	}

	entry, dedup, err := a.DistillNow(DistillInput{
		RunID:        "run-acme-1",
		Tenant:       "acme",
		Application:  "acme-crm",
		Task:         "look up customer account summary",
		CapabilityID: "acme-crm.account-summary",
		Parameters:   []workflow.Parameter{{Name: "region", Type: "string", Sensitive: false}},
		Targets:      targets,
		Steps:        steps,
	})
	if err != nil {
		t.Fatalf("DistillNow failed: %v", err)
	}
	if dedup {
		t.Fatal("first distillation should not deduplicate")
	}

	// Catalog listing must remain clean (no PartialListError from companion contract files).
	rows, listErr := a.Catalog().List()
	if listErr != nil {
		t.Fatalf("Catalog().List() returned error: %v", listErr)
	}
	if len(rows) != 1 || rows[0].ID != "acme-crm.account-summary" {
		t.Fatalf("unexpected catalog rows: %+v", rows)
	}

	// TaskMemoryEntry must carry a workspace-relative ContractPath.
	entries, err := a.taskMemory.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var mem *TaskMemoryEntry
	for i := range entries {
		if entries[i].CapabilityID == entry.ID && entries[i].Revision == entry.Revision {
			mem = &entries[i]
			break
		}
	}
	if mem == nil || mem.ContractPath == "" {
		t.Fatalf("expected ContractPath in TaskMemoryEntry, got %+v", mem)
	}
	if filepath.IsAbs(mem.ContractPath) {
		t.Fatalf("ContractPath must be relative, got %q", mem.ContractPath)
	}

	// Companion contract file must exist on disk and decode strictly as evidence.Contract.
	absContract := a.resolve(mem.ContractPath)
	rawContract, err := os.ReadFile(absContract)
	if err != nil {
		t.Fatalf("read companion contract %s: %v", absContract, err)
	}
	var doc evidence.Contract
	if err := workflow.DecodeStrict(rawContract, &doc); err != nil {
		t.Fatalf("companion contract failed strict decode: %v", err)
	}
	if doc.SchemaVersion != 1 || len(doc.Criteria) < 2 {
		t.Fatalf("unexpected companion contract: %+v", doc)
	}
	hasOutcome := false
	hasOutput := false
	for _, c := range doc.Criteria {
		if c.Fact == "outcome.kind" && c.Required && c.Predicate.Op == "equals" && string(c.Predicate.Value) == `"success"` {
			hasOutcome = true
		}
		if c.ID == "output-account_summary" && c.Fact == "ui.Account Summary" && c.Required && c.Predicate.Op == "exists" {
			hasOutput = true
		}
	}
	if !hasOutcome || !hasOutput {
		t.Fatalf("companion contract missing expected criteria: %+v", doc.Criteria)
	}

	// Verify companion contract immutability: calling ensureCompanionContract again does not overwrite it.
	infoBefore, err := os.Stat(absContract)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ensureCompanionContract(entry, workflow.Capability{ID: entry.ID, Revision: entry.Revision}); err != nil {
		t.Fatal(err)
	}
	rawAfter, err := os.ReadFile(absContract)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawAfter) != string(rawContract) {
		t.Fatalf("companion contract was mutated on re-ensure (mtime before=%v)", infoBefore.ModTime())
	}

	// RunTaskWatched replays the distilled non-bank capability with empty req.ContractPath
	// by falling back to match.Entry.ContractPath.
	var replayedContract string
	a.routerReplayHook = func(_ context.Context, req StartRequest) (RunView, error) {
		replayedContract = req.ContractPath
		return RunView{
			RunID:    "replay-acme-1",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}

	res, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant: "acme",
		Task:   "look up customer account summary",
		Inputs: map[string]workflow.Value{"region": {Type: "string", Text: "west"}},
	})
	if err != nil {
		t.Fatalf("RunTask cached replay failed: %v", err)
	}
	if res.Route != RouteReplayExact || res.LLMCalls != 0 {
		t.Fatalf("unexpected replay result: %+v", res)
	}
	if replayedContract != mem.ContractPath {
		t.Fatalf("replayed ContractPath = %q, want %q", replayedContract, mem.ContractPath)
	}

	// StartWithOperator remains strictly file-backed: empty ContractPath fails.
	if _, err := a.StartWithOperator(StartRequest{
		CapabilityPath: entry.Path,
		ContractPath:   "",
		Tenant:         "acme",
		Inputs:         map[string]workflow.Value{"region": {Type: "string", Text: "west"}},
	}, ""); err == nil {
		t.Fatal("StartWithOperator accepted empty ContractPath; must remain strictly file-backed")
	}
	_ = root
}

func TestBundledScenarioContractsTakePrecedenceOverCompanionContracts(t *testing.T) {
	root, a := setupRouterWorkspace(t)
	balanceEntry := registerExampleCapability(t, a, root, "examples/balance.json", true, nil)
	subEntry := registerExampleCapability(t, a, root, "examples/create-subaccount.json", true, nil)

	balanceProg, err := a.Compile(balanceEntry.Path)
	if err != nil {
		t.Fatal(err)
	}
	subProg, err := a.Compile(subEntry.Path)
	if err != nil {
		t.Fatal(err)
	}

	// Write companion contracts for both bundled bank capabilities and index them in TaskMemory.
	balCompanion, err := a.ensureCompanionContract(balanceEntry, balanceProg.Capability())
	if err != nil {
		t.Fatal(err)
	}
	subCompanion, err := a.ensureCompanionContract(subEntry, subProg.Capability())
	if err != nil {
		t.Fatal(err)
	}

	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		TaskDescriptions: []string{"get member balance"},
		CapabilityID:     balanceEntry.ID,
		Revision:         balanceEntry.Revision,
		CapabilitySHA256: balanceEntry.SHA256,
		CapabilityPath:   balanceEntry.Path,
		ContractPath:     balCompanion,
		Parameters:       balanceProg.Capability().Parameters,
		ReadOnly:         true,
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.taskMemory.UpsertEntry(TaskMemoryEntry{
		Tenant:           "north",
		Application:      BankApplication,
		TaskDescriptions: []string{"create subaccount"},
		CapabilityID:     subEntry.ID,
		Revision:         subEntry.Revision,
		CapabilitySHA256: subEntry.SHA256,
		CapabilityPath:   subEntry.Path,
		ContractPath:     subCompanion,
		Parameters:       subProg.Capability().Parameters,
		ReadOnly:         false,
	}, nil); err != nil {
		t.Fatal(err)
	}

	var gotContract string
	a.routerReplayHook = func(_ context.Context, req StartRequest) (RunView, error) {
		gotContract = req.ContractPath
		return RunView{
			RunID:    "replay-bundled",
			Finished: true,
			State:    workflow.State{Phase: workflow.Completed},
			Report:   &evidence.Report{Verdict: "passed"},
		}, nil
	}

	// Bundled bank.balance must resolve scenarios/balance-m1001.contract.json, not companion.
	if _, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant: "north",
		Task:   "get member balance",
		Inputs: balanceInputs(),
	}); err != nil {
		t.Fatalf("bank.balance replay failed: %v", err)
	}
	if gotContract != "scenarios/balance-m1001.contract.json" {
		t.Fatalf("bank.balance contract = %q, want scenarios/balance-m1001.contract.json", gotContract)
	}

	// Bundled bank.create-subaccount must resolve scenarios/subaccount.contract.json, not companion.
	if _, err := a.RunTask(context.Background(), TaskRunRequest{
		Tenant:       "north",
		Task:         "create subaccount",
		CapabilityID: "bank.create-subaccount",
		Inputs: map[string]workflow.Value{
			"member_id":       {Type: "string", Text: "M-1001"},
			"subaccount_name": {Type: "string", Text: "Travel"},
		},
	}); err != nil {
		t.Fatalf("bank.create-subaccount replay failed: %v", err)
	}
	if gotContract != "scenarios/subaccount.contract.json" {
		t.Fatalf("bank.create-subaccount contract = %q, want scenarios/subaccount.contract.json", gotContract)
	}
}

func TestAppNewWiresBackgroundQualificationWithoutPromotingDrafts(t *testing.T) {
	_, a := setupDistillableNonBankWorkspace(t)
	if a.onQualificationNeeded == nil {
		t.Fatal("App.New must wire onQualificationNeeded to background qualification worker")
	}

	targets := map[string]workflow.Selector{
		"query":   {Strategies: []workflow.Selector{{Role: "text_field", Name: "Customer Query"}}, Rationale: "query", Stability: "semantic"},
		"lookup":  {Strategies: []workflow.Selector{{Role: "button", Name: "Lookup"}}, Rationale: "lookup", Stability: "semantic"},
		"summary": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Account Summary"}}, Rationale: "summary", Stability: "semantic"},
	}
	steps := []workflow.Step{
		{ID: "s1", Kind: "type_text", Target: "query", Effect: "read", Input: workflow.Ref{Source: "input", Key: "region"}},
		{ID: "s2", Kind: "press", Target: "lookup", Effect: "read"},
		{ID: "s3", Kind: "extract", Target: "summary", Effect: "read", Output: "account_summary", OutputType: "string"},
	}

	a.ScheduleDistillation(DistillInput{
		RunID:        "run-bg-qualify-1",
		Tenant:       "acme",
		Application:  "acme-crm",
		Task:         "fetch account summary",
		CapabilityID: "acme-crm.fetch-summary",
		Parameters:   []workflow.Parameter{{Name: "region", Type: "string", Sensitive: false}},
		Targets:      targets,
		Steps:        steps,
	})
	if err := a.WaitDistillations(); err != nil {
		t.Fatalf("WaitDistillations failed: %v", err)
	}
	if !a.background.wait(5 * time.Second) {
		t.Fatal("background qualification worker did not finish within timeout")
	}

	// Catalog entry must remain a draft and fail RequireApprovedForUnattended.
	entry, err := a.Catalog().Get("acme-crm.fetch-summary", "1")
	if err != nil {
		t.Fatalf("catalog get failed: %v", err)
	}
	if entry.Status != catalog.StatusDraft || entry.Promoted {
		t.Fatalf("background qualification must never promote draft, got status=%s promoted=%v", entry.Status, entry.Promoted)
	}
	if err := a.RequireApprovedForUnattended(entry.Path); err == nil {
		t.Fatal("RequireApprovedForUnattended must refuse background-qualified draft")
	}

	// Stability metadata must be recorded in task memory.
	st := a.storedStability(entry.ID, entry.Revision, entry.SHA256)
	if st == nil || st.Runs < 1 || st.SuccessRate != 1.0 || st.Source != qualificationSourceOfflineDryRun {
		t.Fatalf("expected recorded qualification stability, got %+v", st)
	}

	// Also verify mutating capabilities run offline checks cleanly without promoting.
	mutTargets := map[string]workflow.Selector{
		"save":    {Strategies: []workflow.Selector{{Role: "button", Name: "Save Changes"}}, Rationale: "save", Stability: "semantic"},
		"summary": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Account Summary"}}, Rationale: "summary", Stability: "semantic"},
	}
	mutSteps := []workflow.Step{
		{ID: "s1", Kind: "press", Target: "save", Effect: "change"},
		{ID: "s2", Kind: "extract", Target: "summary", Effect: "read", Output: "status", OutputType: "string"},
	}
	a.ScheduleDistillation(DistillInput{
		RunID:        "run-bg-qualify-mut",
		Tenant:       "acme",
		Application:  "acme-crm",
		Task:         "save customer changes",
		CapabilityID: "acme-crm.save-changes",
		Targets:      mutTargets,
		Steps:        mutSteps,
	})
	if err := a.WaitDistillations(); err != nil {
		t.Fatalf("WaitDistillations (mutating) failed: %v", err)
	}
	if !a.background.wait(5 * time.Second) {
		t.Fatal("background qualification (mutating) did not finish")
	}
	mutEntry, err := a.Catalog().Get("acme-crm.save-changes", "1")
	if err != nil {
		t.Fatal(err)
	}
	if mutEntry.Status != catalog.StatusDraft || mutEntry.Promoted {
		t.Fatalf("mutating draft was promoted: %+v", mutEntry)
	}
	mutSt := a.storedStability(mutEntry.ID, mutEntry.Revision, mutEntry.SHA256)
	if mutSt == nil || mutSt.Runs < 1 || mutSt.SuccessRate != 1.0 {
		t.Fatalf("expected stability for mutating offline check, got %+v", mutSt)
	}
}

func TestGeneralizeAcrossRunsHandlesTypeTextAndPreservesSensitiveParams(t *testing.T) {
	_, a := setupDistillableNonBankWorkspace(t)
	binding, err := a.profile("acme")
	if err != nil {
		t.Fatal(err)
	}

	history := []TrajectoryRecord{
		{
			RunID:            "t1",
			Tenant:           "acme",
			Application:      "acme-crm",
			CapabilityID:     "acme-crm.search",
			NonSensitiveVals: map[string]string{"region": "west", "customer_secret": "SECRET-1"},
		},
		{
			RunID:            "t2",
			Tenant:           "acme",
			Application:      "acme-crm",
			CapabilityID:     "acme-crm.search",
			NonSensitiveVals: map[string]string{"region": "east", "customer_secret": "SECRET-2"},
		},
	}

	in := DistillInput{
		Tenant:       "acme",
		Application:  "acme-crm",
		CapabilityID: "acme-crm.search",
		NonSensitiveVals: map[string]string{
			"region":          "west",
			"customer_secret": "SECRET-1",
		},
		Steps: []workflow.Step{
			{
				ID:     "s1",
				Kind:   "type_text",
				Target: "filter",
				Effect: "read",
				Input:  workflow.Ref{Source: "literal", Literal: workflow.Value{Type: "string", Text: "west"}},
			},
			{
				ID:     "s2",
				Kind:   "type_text",
				Target: "query",
				Effect: "read",
				Input:  workflow.Ref{Source: "input", Key: "customer_secret"},
			},
		},
	}

	params, steps := generalizeAcrossRuns(binding.Profile, in, history)
	if len(steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(steps))
	}
	// Literal "west" on type_text step must be generalized to input parameter "region".
	if steps[0].Input.Source != "input" || steps[0].Input.Key != "region" {
		t.Fatalf("expected type_text literal to generalize to input:region, got %+v", steps[0].Input)
	}
	// Sensitive parameter referenced by type_text must remain Sensitive:true.
	byName := map[string]workflow.Parameter{}
	for _, p := range params {
		byName[p.Name] = p
	}
	if reg, ok := byName["region"]; !ok || reg.Sensitive {
		t.Fatalf("expected non-sensitive parameter region, got %+v", byName)
	}
	if sec, ok := byName["customer_secret"]; !ok || !sec.Sensitive {
		t.Fatalf("expected customer_secret to remain Sensitive:true, got %+v", byName)
	}
}

func TestRememberDiscoverySchedulesOnceForDirectDiscoverAndDeduplicatesUnderRunTask(t *testing.T) {
	_, a := setupDistillableNonBankWorkspace(t)
	binding, err := a.profile("acme")
	if err != nil {
		t.Fatal(err)
	}

	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            "acme-crm.direct-pub",
		Revision:      "1",
		Application:   "acme-crm",
		Description:   "Direct published capability",
		Parameters:    []workflow.Parameter{{Name: "region", Type: "string", Sensitive: false}},
		Targets: map[string]workflow.Selector{
			"query":   {Strategies: []workflow.Selector{{Role: "text_field", Name: "Customer Query"}}, Rationale: "query", Stability: "semantic"},
			"summary": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Account Summary"}}, Rationale: "summary", Stability: "semantic"},
		},
		Outputs:  []workflow.OutputDecl{{Name: "account_summary", Type: "string", Description: "Summary"}},
		Outcomes: []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "ok", Outputs: []string{"account_summary"}}},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "type_text", Target: "query", Effect: "read", Input: workflow.Ref{Source: "input", Key: "region"}},
			{ID: "s2", Kind: "extract", Target: "summary", Effect: "read", Output: "account_summary", OutputType: "string"},
			{ID: "s3", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	}

	var qualifyCount atomic.Int32
	a.onQualificationNeeded = func(e catalog.Entry) {
		qualifyCount.Add(1)
	}

	exec := &discoveryExecutor{
		published: true,
		targets:   capDoc.Targets,
		steps:     capDoc.Steps[:2],
	}
	entry := &runEntry{
		view: RunView{
			RunID:      "direct-discover-1",
			Capability: capDoc,
		},
	}

	// 1. Under RunTaskWatched (TaskRunRequest.discovery() sets skipAutoDistill: true),
	// rememberDiscovery must NOT schedule distillation (discoverTask handles it).
	routerReq := (TaskRunRequest{
		Tenant: "acme",
		Task:   "direct published capability",
		Inputs: map[string]workflow.Value{"region": {Type: "string", Text: "west"}},
	}).discovery()
	if !routerReq.skipAutoDistill {
		t.Fatal("TaskRunRequest.discovery() must set skipAutoDistill=true")
	}
	a.rememberDiscovery(routerReq, binding.Profile, entry, exec, capDoc.Parameters, nil, nil)
	if err := a.WaitDistillations(); err != nil {
		t.Fatal(err)
	}
	if qualifyCount.Load() != 0 {
		t.Fatalf("expected 0 distillations when skipAutoDistill=true, got %d", qualifyCount.Load())
	}

	// 2. Direct App.Discover (skipAutoDistill: false) MUST schedule distillation once.
	directReq := DiscoveryRequest{
		Tenant: "acme",
		Task:   "direct published capability",
		Inputs: map[string]workflow.Value{"region": {Type: "string", Text: "west"}},
	}
	a.rememberDiscovery(directReq, binding.Profile, entry, exec, capDoc.Parameters, nil, nil)
	if err := a.WaitDistillations(); err != nil {
		t.Fatalf("direct discovery distillation failed: %v", err)
	}
	if qualifyCount.Load() != 1 {
		t.Fatalf("expected 1 distillation for direct published discovery, got %d", qualifyCount.Load())
	}

	// Verify companion contract and task memory entry were created.
	memEntries, err := a.taskMemory.Entries()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range memEntries {
		if m.CapabilityID == "acme-crm.direct-pub" && strings.HasSuffix(m.ContractPath, ".contract.json") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected distilled TaskMemoryEntry with companion ContractPath, got %+v", memEntries)
	}
}

func TestBackgroundQualificationRespectsCloseCancellation(t *testing.T) {
	_, a := setupDistillableNonBankWorkspace(t)
	// Saturate the semaphore to verify Close() unblocks waiting qualification jobs cleanly.
	for range defaultMaxQualificationWorkers {
		a.qualifySem <- struct{}{}
	}
	a.scheduleQualification(catalog.Entry{ID: "acme-crm.blocked", Revision: "1", SHA256: strings.Repeat("a", 64)})

	done := make(chan error, 1)
	go func() {
		done <- a.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("App.Close returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("App.Close blocked on saturated qualification semaphore")
	}
	// Drain semaphore.
	for range defaultMaxQualificationWorkers {
		<-a.qualifySem
	}
}

func TestDistilledContractJSONRoundTrip(t *testing.T) {
	c := distilledContract(workflow.Capability{
		ID:       "app.sample",
		Revision: "3",
		Targets: map[string]workflow.Selector{
			"out": {Role: "text_field", Name: "Total"},
		},
		Outputs: []workflow.OutputDecl{
			{Name: "total", Type: "string"},
			{Name: "extra", Type: "string"},
		},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "extract", Target: "out", Output: "total", OutputType: "string"},
		},
	})
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var decoded evidence.Contract
	if err := workflow.DecodeStrict(raw, &decoded); err != nil {
		t.Fatalf("DecodeStrict failed: %v", err)
	}
	if decoded.ID != "app.sample.r3.distilled" || len(decoded.Criteria) != 3 {
		t.Fatalf("unexpected decoded contract: %+v", decoded)
	}
}
