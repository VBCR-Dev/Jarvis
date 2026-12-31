package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestDiscoveryFixtureProviderLoadsWithoutGeminiKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	root := t.TempDir()
	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openPlannerProvider(PlannerConfig{Provider: DiscoveryProviderFixture}, "", nil, ledger, nil)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Provider == nil || opened.Fixture == "" {
		t.Fatalf("missing provider or fixture path: %+v", opened)
	}
	if discoveryEvidenceClass(DiscoveryProviderFixture) != DiscoveryEvidenceNotLive {
		t.Fatalf("fixture evidence class = %q", discoveryEvidenceClass(DiscoveryProviderFixture))
	}
	if discoveryLive(DiscoveryProviderFixture) {
		t.Fatal("fixture provider labelled live")
	}
	if _, err := openPlannerProvider(PlannerConfig{Provider: "unknown"}, "", nil, ledger, nil); err == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestAssemblePublishedCapabilityDeclaresSchemaContract(t *testing.T) {
	bankApp, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer bankApp.Close()
	binding, err := bankApp.profile("north")
	if err != nil {
		t.Fatal(err)
	}

	member, err := discoveryTargetSelector(discoveryStepArgs{
		Kind: "set_value", Name: "Member ID", Parameter: "member_id",
		Rationale: "Labeled member identifier field on the lookup form", Stability: "semantic",
	})
	if err != nil {
		t.Fatal(err)
	}
	search, err := discoveryTargetSelector(discoveryStepArgs{
		Kind: "press", Name: "Search",
		Rationale: "Primary search action for member lookup", Stability: "semantic",
		Strategies: []workflow.Selector{
			{Role: "button", Name: "Search"},
			{Identifier: "search.button"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	balance, err := discoveryTargetSelector(discoveryStepArgs{
		Kind: "extract", Name: "Balance", Output: "balance", OutputType: "money",
		Rationale: "Balance field holds the verified USD amount", Stability: "semantic",
	})
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
	stepMember, err := discoveryStepFromArgs("member", "member", discoveryStepArgs{Kind: "set_value", Name: "Member ID", Parameter: "member_id", Rationale: "x", Stability: "semantic"}, member, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatal(err)
	}
	stepSearch, err := discoveryStepFromArgs("search", "search", discoveryStepArgs{Kind: "press", Name: "Search", Rationale: "x", Stability: "semantic"}, search, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatal(err)
	}
	stepBalance, err := discoveryStepFromArgs("balance", "balance", discoveryStepArgs{Kind: "extract", Name: "Balance", Output: "balance", OutputType: "money", Rationale: "x", Stability: "semantic"}, balance, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatal(err)
	}
	cap, err := assemblePublishedCapability("jarvis-bank", discoveryPublishArgs{
		ID: "bank.balance", Revision: "1", Description: "Look up a member and return an independently verified USD balance.",
		Outputs: []workflow.OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "Verified member balance in USD minor units"}},
		Outcomes: []workflow.OutcomeDef{
			{ID: "success", Kind: "success", Description: "Member found and balance extracted", Outputs: []string{"balance"}},
			{ID: "not_found", Kind: "business", Description: "Member ID does not exist", Outputs: []string{}},
		},
		Recoveries: []workflow.Recovery{{
			ID: "dismiss_notice",
			When: workflow.RecoveryWhen{
				Target:    "search",
				Predicate: workflow.Predicate{Op: "contains", Expected: workflow.Ref{Source: "literal", Literal: workflow.Value{Type: "string", Text: "Session notice"}}},
			},
			Action: workflow.RecoveryAction{Kind: "press", Target: "search"},
			Max:    1,
		}},
	}, []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}, map[string]workflow.Selector{
		"member": member, "search": search, "balance": balance,
	}, []workflow.Step{stepMember, stepSearch, stepBalance})
	if err != nil {
		t.Fatal(err)
	}
	if cap.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d", cap.SchemaVersion)
	}
	if cap.Application != "jarvis-bank" {
		t.Fatalf("application = %q, want the bank profile's application", cap.Application)
	}
	if len(cap.Outputs) != 1 || len(cap.Outcomes) != 2 || len(cap.Recoveries) != 1 {
		t.Fatalf("contract fields missing: %+v", cap)
	}
	if len(cap.Targets["search"].Strategies) != 2 || cap.Targets["search"].Rationale == "" || cap.Targets["search"].Stability != "semantic" {
		t.Fatalf("ladder missing: %+v", cap.Targets["search"])
	}
	last := cap.Steps[len(cap.Steps)-1]
	if last.Kind != "conclude" || last.Outcome != "success" {
		t.Fatalf("missing success conclude: %+v", last)
	}
	raw, err := json.Marshal(cap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workflow.Compile(raw); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveryFixtureTranscriptDrivesPublishAssembly(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	root := t.TempDir()
	ledger, err := openCampaignLedger(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openPlannerProvider(PlannerConfig{Provider: DiscoveryProviderFixture}, "", nil, ledger, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider := opened.Provider
	inner, ok := provider.(*replay.Provider)
	if !ok {
		t.Fatalf("provider type %T", provider)
	}
	if inner.Name() != "fixture" {
		t.Fatalf("provider name = %q", inner.Name())
	}

	bankApp, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer bankApp.Close()
	binding, err := bankApp.profile("north")
	if err != nil {
		t.Fatal(err)
	}

	b := bus.New()
	log := session.NewLog()
	registry := tools.NewRegistry(b)
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}
	targets := map[string]workflow.Selector{}
	steps := []workflow.Step{}
	var published workflow.Capability
	register := func(name, schema string, fn tools.Handler) {
		t.Helper()
		if err := registry.Register(tools.Tool{Schema: llm.ToolSchema{Name: name, Description: name, InputSchema: json.RawMessage(schema)}, Handler: fn, Group: tools.GroupCore}); err != nil {
			t.Fatal(err)
		}
	}
	register("desktop_observe", `{"type":"object","properties":{},"additionalProperties":false}`, func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: `{"fixture":"observe"}`}
	})
	register("desktop_step", desktopStepSchema, func(_ context.Context, call tools.Call) tools.Result {
		var args discoveryStepArgs
		if err := workflow.DecodeStrict(call.Arguments, &args); err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		id := fmt.Sprintf("step_%02d", len(steps)+1)
		target := fmt.Sprintf("target_%02d", len(steps)+1)
		step, err := discoveryStepFromArgs(id, target, args, ladder, binding.Profile, binding.Policy, inputs)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		targets[target] = ladder
		steps = append(steps, step)
		return tools.Result{Text: `{"fixture":"step"}`}
	})
	register("capability_publish", capabilityPublishSchema, func(_ context.Context, call tools.Call) tools.Result {
		var args discoveryPublishArgs
		if err := workflow.DecodeStrict(call.Arguments, &args); err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		cap, err := assemblePublishedCapability("jarvis-bank", args, params, targets, steps)
		if err != nil {
			return tools.Result{Text: err.Error(), IsError: true}
		}
		published = cap
		return tools.Result{Text: `{"published":true}`}
	})

	loop, err := agent.NewLoop(agent.Config{
		Provider: provider, Model: DiscoveryModel, SystemPrompt: discoverySystemPrompt(DiscoveryPromptRevision),
		MaxSteps: 40, MaxTokens: 8192, AssertInvariant: true,
	}, b, log, registry)
	if err != nil {
		t.Fatal(err)
	}
	out, err := loop.Run(context.Background(), llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "publish balance\nAvailable input references: member_id"}}})
	if err != nil {
		t.Fatal(err)
	}
	if published.ID != "bank.balance" || published.SchemaVersion != 1 || published.Application != "jarvis-bank" {
		t.Fatalf("published = %+v outcome=%+v", published, out)
	}
	if discoveryEvidenceClass(DiscoveryProviderFixture) != DiscoveryEvidenceNotLive {
		t.Fatal("evidence class drifted")
	}
	metaPath := filepath.Join(root, "discovery.json")
	meta := struct {
		Live          bool   `json:"live"`
		EvidenceClass string `json:"evidence_class"`
		Provider      string `json:"provider"`
	}{Live: discoveryLive(DiscoveryProviderFixture), EvidenceClass: discoveryEvidenceClass(DiscoveryProviderFixture), Provider: DiscoveryProviderFixture}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"not live"`) || strings.Contains(string(body), `"live": true`) {
		t.Fatalf("metadata not labelled not live: %s", body)
	}
}

func TestDiscoverRejectsUnknownProviderWithoutCredential(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "x", Provider: "unknown-vendor", Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}}); err == nil || !strings.Contains(err.Error(), "provider") {
		t.Fatalf("err = %v", err)
	}
	if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "x", Provider: "openai", Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}}); err == nil || !strings.Contains(err.Error(), "OpenAI credential") {
		t.Fatalf("openai without key err = %v", err)
	}
	if _, err := a.Discover(DiscoveryRequest{Tenant: "north", Task: "x", Provider: DiscoveryProviderGemini, Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}}); err == nil || !strings.Contains(err.Error(), "Gemini credential") {
		t.Fatalf("gemini without key err = %v", err)
	}
	// Fixture admission must not require GEMINI_API_KEY; it may still fail later on broker/bank.
	_, err = a.Discover(DiscoveryRequest{Tenant: "north", Task: "Look up balance", Provider: DiscoveryProviderFixture, Inputs: map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}})
	if err != nil && strings.Contains(err.Error(), "Gemini credential") {
		t.Fatalf("fixture path required Gemini: %v", err)
	}
}

func TestDiscoverySystemPromptMentionsOutcomesAndLadder(t *testing.T) {
	prompt := discoverySystemPrompt(DiscoveryPromptRevision)
	for _, needle := range []string{"outcomes", "ladder", "outputs", "stability", "schema_version stays 1", DiscoveryPromptRevision} {
		if !strings.Contains(prompt, needle) {
			t.Fatalf("prompt missing %q", needle)
		}
	}
	if !strings.Contains(desktopStepSchema, "rationale") || !strings.Contains(capabilityPublishSchema, "outcomes") {
		t.Fatal("tool schemas missing contract fields")
	}
}

// The shipped binary is built with -trimpath, so deriving the default fixture
// path from runtime.Caller named a module-relative path that does not exist on
// disk and `--provider fixture` failed outside `go test`. The transcript is
// embedded instead; this pins that the default needs no source tree and no
// particular working directory.
func TestDefaultDiscoveryFixtureNeedsNoSourceTree(t *testing.T) {
	if len(defaultDiscoveryFixture) == 0 {
		t.Fatal("default discovery fixture was not embedded")
	}
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	ledger, err := openCampaignLedger(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openPlannerProvider(PlannerConfig{Provider: DiscoveryProviderFixture}, "", nil, ledger, nil)
	if err != nil {
		t.Fatalf("embedded fixture unavailable from an unrelated directory: %v", err)
	}
	if _, ok := opened.Provider.(*replay.Provider); !ok {
		t.Fatalf("provider type %T", opened.Provider)
	}
	if opened.Fixture != defaultDiscoveryFixtureName {
		t.Fatalf("source = %q, want the embedded name", opened.Fixture)
	}

	// An explicitly supplied path must still be read from disk, and a missing
	// one must fail loudly rather than silently falling back to the embedded copy.
	if _, err := openPlannerProvider(PlannerConfig{Provider: DiscoveryProviderFixture}, filepath.Join(dir, "absent.json"), nil, ledger, nil); err == nil {
		t.Fatal("missing explicit fixture accepted")
	}
}

func TestDiscoveryStepFromArgsClassifiesStrategiesConfirmCreationAsChange(t *testing.T) {
	bankApp, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer bankApp.Close()
	binding, err := bankApp.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
	stepFor := func(id, target string, args discoveryStepArgs) (workflow.Step, error) {
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			return workflow.Step{}, err
		}
		return discoveryStepFromArgs(id, target, args, ladder, binding.Profile, binding.Policy, inputs)
	}

	primaryConfirm, err := stepFor("confirm", "confirm", discoveryStepArgs{
		Kind:      "press",
		Rationale: "Confirm subaccount creation",
		Stability: "semantic",
		Strategies: []workflow.Selector{
			{Role: "button", Name: "Confirm creation"},
			{Identifier: "confirm.button"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if primaryConfirm.Effect != "change" {
		t.Fatalf("primary strategies Confirm creation effect = %q, want %q", primaryConfirm.Effect, "change")
	}

	secondaryConfirm, err := stepFor("confirm_secondary", "confirm", discoveryStepArgs{
		Kind:      "press",
		Rationale: "Confirm subaccount creation with identifier first",
		Stability: "identifier",
		Strategies: []workflow.Selector{
			{Identifier: "confirm.button"},
			{Role: "button", Name: "Confirm creation"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if secondaryConfirm.Effect != "change" {
		t.Fatalf("secondary strategies Confirm creation effect = %q, want %q", secondaryConfirm.Effect, "change")
	}

	readStep, err := stepFor("review", "review", discoveryStepArgs{
		Kind:      "press",
		Rationale: "Review draft",
		Stability: "semantic",
		Strategies: []workflow.Selector{
			{Role: "button", Name: "Review"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if readStep.Effect != "read" {
		t.Fatalf("non-confirm strategies effect = %q, want %q", readStep.Effect, "read")
	}

	concludeStep, err := stepFor("done", "", discoveryStepArgs{
		Kind:    "conclude",
		Outcome: "success",
		Strategies: []workflow.Selector{
			{Role: "button", Name: "Confirm creation"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if concludeStep.Effect != "" {
		t.Fatalf("conclude step effect = %q, want empty", concludeStep.Effect)
	}
}

func TestDiscoveryStepFromArgsDerivesEffectFromPolicy(t *testing.T) {
	bankApp, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer bankApp.Close()
	binding, err := bankApp.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}

	// 1. Strategy-only selector (no args.Name) outside read_only_targets must derive Effect "change".
	stratOnlyArgs := discoveryStepArgs{
		Kind:       "press",
		Rationale:  "Click confirmation button by identifier",
		Stability:  "identifier",
		Strategies: []workflow.Selector{{Identifier: "confirm.creation.btn"}},
	}
	stratOnlyLadder, err := discoveryTargetSelector(stratOnlyArgs)
	if err != nil {
		t.Fatal(err)
	}
	step, err := discoveryStepFromArgs("s1", "t1", stratOnlyArgs, stratOnlyLadder, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatalf("strategy-only step failed: %v", err)
	}
	if step.Effect != "change" {
		t.Fatalf("strategy-only selector effect = %q, want %q", step.Effect, "change")
	}

	// 2. Non-read-only button with arbitrary name (not "Confirm creation") must derive Effect "change".
	wireArgs := discoveryStepArgs{
		Kind:      "press",
		Name:      "Submit Wire Transfer",
		Rationale: "Submit wire transfer",
		Stability: "semantic",
	}
	wireLadder, err := discoveryTargetSelector(wireArgs)
	if err != nil {
		t.Fatal(err)
	}
	wireStep, err := discoveryStepFromArgs("s2", "t2", wireArgs, wireLadder, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatalf("wire button step failed: %v", err)
	}
	if wireStep.Effect != "change" {
		t.Fatalf("non-allowlisted button effect = %q, want %q", wireStep.Effect, "change")
	}

	// 3. Mixed ladder where primary is read-only ("Search") but fallback rung is outside read_only_targets must derive Effect "change".
	mixedArgs := discoveryStepArgs{
		Kind:      "press",
		Rationale: "Search with fallback identifier",
		Stability: "semantic",
		Strategies: []workflow.Selector{
			{Role: "button", Name: "Search"},
			{Identifier: "unknown.fallback"},
		},
	}
	mixedLadder, err := discoveryTargetSelector(mixedArgs)
	if err != nil {
		t.Fatal(err)
	}
	mixedStep, err := discoveryStepFromArgs("s3", "t3", mixedArgs, mixedLadder, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatalf("mixed ladder step failed: %v", err)
	}
	if mixedStep.Effect != "change" {
		t.Fatalf("mixed ladder effect = %q, want %q", mixedStep.Effect, "change")
	}

	// 4. Read-only target in policy & profile stays Effect "read".
	searchArgs := discoveryStepArgs{Kind: "press", Name: "Search", Rationale: "Lookup member", Stability: "semantic"}
	searchLadder, err := discoveryTargetSelector(searchArgs)
	if err != nil {
		t.Fatal(err)
	}
	searchStep, err := discoveryStepFromArgs("s4", "t4", searchArgs, searchLadder, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatalf("read-only search step failed: %v", err)
	}
	if searchStep.Effect != "read" {
		t.Fatalf("allowlisted search effect = %q, want %q", searchStep.Effect, "read")
	}

	// 5. Extract/assert/wait/branch stay "read" and conclude stays "".
	for _, kind := range []string{"extract", "assert", "wait", "branch"} {
		args := discoveryStepArgs{Kind: kind, Name: "Balance", Rationale: "Read balance", Stability: "semantic"}
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			t.Fatal(err)
		}
		got, err := discoveryStepFromArgs("sr", "tr", args, ladder, binding.Profile, binding.Policy, inputs)
		if err != nil {
			t.Fatalf("%s failed: %v", kind, err)
		}
		if got.Effect != "read" {
			t.Fatalf("%s effect = %q, want read", kind, got.Effect)
		}
	}
	concludeStep, err := discoveryStepFromArgs("sc", "", discoveryStepArgs{Kind: "conclude", Outcome: "success"}, workflow.Selector{}, binding.Profile, binding.Policy, inputs)
	if err != nil {
		t.Fatalf("conclude failed: %v", err)
	}
	if concludeStep.Effect != "" {
		t.Fatalf("conclude effect = %q, want empty", concludeStep.Effect)
	}

	// 6. Reject derived "change" effect if policy.PermittedEffects only allows "read".
	readOnlyPolicy := binding.Policy
	readOnlyPolicy.PermittedEffects = []string{"read"}
	if _, err := discoveryStepFromArgs("s5", "t5", stratOnlyArgs, stratOnlyLadder, binding.Profile, readOnlyPolicy, inputs); err == nil || !strings.Contains(err.Error(), "outside reviewed policy") {
		t.Fatalf("read-only policy accepted change step: %v", err)
	}
}

func TestDiscoveryDesktopStepValidationRejectsDisallowedAndUnattendedSteps(t *testing.T) {
	bankApp, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer bankApp.Close()
	binding, err := bankApp.profile("north")
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}}
	params := []workflow.Parameter{{Name: "member_id", Type: "string", Sensitive: true}}

	validateDesktopStep := func(args discoveryStepArgs, unattended bool) error {
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			return err
		}
		step, err := discoveryStepFromArgs("step_01", "target_01", args, ladder, binding.Profile, binding.Policy, inputs)
		if err != nil {
			return err
		}
		if (step.Kind == "set_value" || step.Kind == "type_text") && !policyAllowsEditableLadder(binding.Policy, ladder) {
			return fmt.Errorf("binding permits value entry only in reviewed editable fields")
		}
		cap := workflow.Capability{
			SchemaVersion: 1,
			ID:            "discovery_step",
			Revision:      "1",
			Application:   binding.Profile.Application,
			Description:   "Scoped discovery activity",
			Parameters:    params,
			Targets:       map[string]workflow.Selector{"target_01": discoveryMicroTarget(ladder), "checkpoint_status": {Role: "text_field", Name: "Status"}},
			Steps: []workflow.Step{
				step,
				{ID: "checkpoint_01", Kind: "extract", Target: "checkpoint_status", Effect: "read", Output: "checkpoint_status", OutputType: "string"},
			},
			Limits: workflow.DefaultLimits(),
		}
		raw, err := json.Marshal(cap)
		if err != nil {
			return err
		}
		program, err := workflow.Compile(raw)
		if err != nil {
			return err
		}
		return validateProgram(program, binding.Profile, binding.Policy, unattended)
	}

	// Unattended agent run must reject strategy-only mutating press step.
	mutating := discoveryStepArgs{
		Kind:       "press",
		Rationale:  "Confirm action",
		Stability:  "identifier",
		Strategies: []workflow.Selector{{Identifier: "confirm.btn"}},
	}
	if err := validateDesktopStep(mutating, true); err == nil || !strings.Contains(err.Error(), "unattended_change=true") {
		t.Fatalf("unattended mutating desktop_step err = %v", err)
	}
	// Interactive human run allows the same change step so Manvi can pause in AwaitingApproval.
	if err := validateDesktopStep(mutating, false); err != nil {
		t.Fatalf("interactive mutating desktop_step unexpectedly failed: %v", err)
	}
	// Value entry into a non-editable field is rejected for both interactive and unattended runs.
	badEdit := discoveryStepArgs{
		Kind:      "set_value",
		Name:      "Balance",
		Parameter: "member_id",
		Rationale: "Attempt to overwrite balance",
		Stability: "semantic",
	}
	if err := validateDesktopStep(badEdit, false); err == nil || !strings.Contains(err.Error(), "reviewed editable fields") {
		t.Fatalf("non-editable desktop_step err = %v", err)
	}
}
