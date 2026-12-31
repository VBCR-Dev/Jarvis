package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

// testBankBinding is the reviewed north profile and policy of this repository.
func testBankBinding(t *testing.T) tenantBinding {
	t.Helper()
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	binding, err := a.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	return binding
}

func putTestCapability(t *testing.T, a *App, id, rev, appName, desc string, params []workflow.Parameter) catalog.Entry {
	t.Helper()
	cap := workflow.Capability{
		SchemaVersion: 1,
		ID:            id,
		Revision:      rev,
		Application:   appName,
		Description:   desc,
		Parameters:    params,
		Targets: map[string]workflow.Selector{
			"member": {
				Strategies: []workflow.Selector{{Role: "text_field", Name: "Member ID"}},
				Rationale:  "Labeled member identifier field",
				Stability:  "semantic",
			},
			"balance": {
				Strategies: []workflow.Selector{{Role: "text_field", Name: "Balance"}},
				Rationale:  "Balance display field",
				Stability:  "semantic",
			},
		},
		Outputs: []workflow.OutputDecl{
			{Name: "balance", Type: "money", Currency: "USD", Description: "Member balance"},
		},
		Outcomes: []workflow.OutcomeDef{
			{ID: "success", Kind: "success", Description: "Extracted balance", Outputs: []string{"balance"}},
		},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "set_value", Target: "member", Effect: "read", Input: workflow.Ref{Source: "input", Key: params[0].Name}},
			{ID: "s2", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
			{ID: "c1", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	}
	raw, err := json.MarshalIndent(cap, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	prog, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := a.Catalog().Put(prog)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestPreLoopCatalogRouterFiltersDraftRevokedAndAgentPromoted(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	// 1. Draft entry: must be skipped.
	_ = putTestCapability(t, a, "bank.draft", "1", "jarvis-bank", "Look up member balance", params)

	// 2. Revoked entry: must be skipped.
	revoked := putTestCapability(t, a, "bank.revoked", "1", "jarvis-bank", "Look up member balance", params)
	if err := a.Catalog().Approve(revoked.ID, revoked.Revision, revoked.SHA256); err != nil {
		t.Fatal(err)
	}
	if err := a.Catalog().Revoke(revoked.ID, revoked.Revision, revoked.SHA256); err != nil {
		t.Fatal(err)
	}

	// 3. Agent-promoted (yolo) entry: must be skipped by refuseAgentPromotion.
	yoloApp, err := New(context.Background(), Config{Root: root, Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer yoloApp.Close()
	agentEntry := putTestCapability(t, yoloApp, "bank.agent_only", "1", "jarvis-bank", "Look up member balance", params)
	if r := serveCall(t, yoloApp, "jarvis.catalog.promote", `{"id":"`+agentEntry.ID+`","revision":"`+agentEntry.Revision+`"}`); !r.OK {
		t.Fatalf("agent promote: %+v", r.Error)
	}

	// 4. Approved human-promoted entry for another app: must be skipped.
	otherApp := putTestCapability(t, a, "other.balance", "1", "other-app", "Look up member balance", params)
	if r := serveCall(t, a, "jarvis.catalog.promote", `{"id":"`+otherApp.ID+`","revision":"`+otherApp.Revision+`"}`); !r.OK {
		t.Fatalf("other promote: %+v", r.Error)
	}

	// 5. Approved human-promoted entry for jarvis-bank: must match.
	approved := putTestCapability(t, a, "bank.balance", "1", "jarvis-bank", "Look up member balance", params)
	if r := serveCall(t, a, "jarvis.catalog.promote", `{"id":"`+approved.ID+`","revision":"`+approved.Revision+`"}`); !r.OK {
		t.Fatalf("human promote: %+v", r.Error)
	}

	// Exact match when task explicitly names the approved capability ID.
	res, err := a.routeDiscoveryCatalog(testBankBinding(t), "Run bank.balance for the member", inputs, false)
	if err != nil {
		t.Fatalf("routeDiscoveryCatalog: %v", err)
	}
	if len(res.Hints) != 1 || res.Hints[0].Entry.ID != "bank.balance" {
		t.Fatalf("expected only bank.balance in hints, got %d hints", len(res.Hints))
	}
	if res.Exact == nil || res.Exact.Entry.ID != "bank.balance" {
		t.Fatalf("expected exact match for bank.balance, got %+v", res.Exact)
	}

	// Non-exact task falls back to hints (never auto-executes).
	resHintOnly, err := a.routeDiscoveryCatalog(testBankBinding(t), "Inspect account screen and find something new", inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	if resHintOnly.Exact != nil {
		t.Fatalf("expected no exact match for unrelated task, got %+v", resHintOnly.Exact)
	}
	if len(resHintOnly.Hints) != 1 {
		t.Fatalf("expected 1 hint, got %d", len(resHintOnly.Hints))
	}

	// Initial prompt seeding includes capability metadata and stable selector hints.
	prompt := discoveryInitialPrompt("Inspect account screen", []string{"member_id"}, resHintOnly.Hints)
	for _, needle := range []string{"bank.balance", "Member ID", "semantic", "capability_invoke"} {
		if !strings.Contains(prompt, needle) {
			t.Fatalf("initial prompt missing %q: %s", needle, prompt)
		}
	}

	// capability_invoke lookup enforces CheckUnattended and refuseAgentPromotion.
	if _, err := a.findApprovedCapability(testBankBinding(t), "bank.draft", "1", false); err == nil {
		t.Fatal("findApprovedCapability accepted draft entry")
	}
	if _, err := a.findApprovedCapability(testBankBinding(t), "bank.revoked", "1", false); err == nil {
		t.Fatal("findApprovedCapability accepted revoked entry")
	}
	if _, err := a.findApprovedCapability(testBankBinding(t), "bank.agent_only", "1", false); err == nil {
		t.Fatal("findApprovedCapability accepted agent-promoted entry")
	}
	if got, err := a.findApprovedCapability(testBankBinding(t), "bank.balance", "1", false); err != nil || got.Entry.ID != "bank.balance" {
		t.Fatalf("findApprovedCapability failed for approved human-promoted entry: %+v err=%v", got, err)
	}
}

func TestPreLoopCatalogRouterNeverAutoExecutesAmbiguousMatch(t *testing.T) {
	root := t.TempDir()
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	e1 := putTestCapability(t, a, "bank.balance.v1", "1", "jarvis-bank", "Look up member balance", params)
	e2 := putTestCapability(t, a, "bank.balance.v2", "1", "jarvis-bank", "Look up member balance", params)
	if r := serveCall(t, a, "jarvis.catalog.promote", `{"id":"`+e1.ID+`","revision":"`+e1.Revision+`"}`); !r.OK {
		t.Fatalf("promote e1: %+v", r.Error)
	}
	if r := serveCall(t, a, "jarvis.catalog.promote", `{"id":"`+e2.ID+`","revision":"`+e2.Revision+`"}`); !r.OK {
		t.Fatalf("promote e2: %+v", r.Error)
	}

	res, err := a.routeDiscoveryCatalog(testBankBinding(t), "Look up member balance", inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Exact != nil {
		t.Fatalf("ambiguous catalog match must not set Exact, got %+v", res.Exact)
	}
	if len(res.Hints) != 2 {
		t.Fatalf("expected 2 candidate hints, got %d", len(res.Hints))
	}
}
