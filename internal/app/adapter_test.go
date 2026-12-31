package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestBankAdapterValidationAndLayouts(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	adapter := a.adapterFor(BankApplication)
	if adapter.Application() != BankApplication {
		t.Fatalf("bank adapter application = %q, want %q", adapter.Application(), BankApplication)
	}

	bindingNorth, err := a.profile("north")
	if err != nil {
		t.Fatalf("north profile failed: %v", err)
	}
	bindingSouth, err := a.profile("south")
	if err != nil {
		t.Fatalf("south profile failed: %v", err)
	}

	// Unsupported fault is rejected by BankAdapter.
	if err := adapter.ValidateStartOptions(StartRequest{Tenant: "north", Fault: "bogus"}, bindingNorth); err == nil || !strings.Contains(err.Error(), "unsupported bank fault") {
		t.Fatalf("expected unsupported bank fault error, got %v", err)
	}
	// Unsupported variant is rejected by BankAdapter.
	if err := adapter.ValidateStartOptions(StartRequest{Tenant: "north", Variant: "bogus"}, bindingNorth); err == nil || !strings.Contains(err.Error(), "unsupported bank variant") {
		t.Fatalf("expected unsupported bank variant error, got %v", err)
	}
	// renamed-controls requires south tenant.
	if err := adapter.ValidateStartOptions(StartRequest{Tenant: "north", Variant: "renamed-controls"}, bindingNorth); err == nil || !strings.Contains(err.Error(), "requires south tenant") {
		t.Fatalf("expected renamed-controls south-only error, got %v", err)
	}
	// Valid south renamed-controls + fault passes.
	if err := adapter.ValidateStartOptions(StartRequest{Tenant: "south", Fault: "delay", Variant: "renamed-controls"}, bindingSouth); err != nil {
		t.Fatalf("valid south renamed-controls rejected: %v", err)
	}

	// A bank profile with a non-north/south tenant name is refused by BankAdapter.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyPolicyFixture(root); err != nil {
		t.Fatal(err)
	}
	eastProfile := Profile{
		SchemaVersion: 1,
		Tenant:        "east",
		Application:   BankApplication,
		Policy:        BankApplication,
		Platforms:     []string{runtime.GOOS},
		WindowTitle:   "Jarvis Bank — North Cooperative",
	}
	raw, err := json.Marshal(eastProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "east.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	tmpApp, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer tmpApp.Close()
	if _, err := tmpApp.profile("east"); err == nil || !strings.Contains(err.Error(), "unknown tenant binding") {
		t.Fatalf("bank adapter admitted non-north/south tenant east: %v", err)
	}
}

func setupBrowserDesktopFixture(t *testing.T, titlePrefix string) (*App, string, string) {
	t.Helper()
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	policy := PolicyDocument{
		SchemaVersion:  1,
		Application:    "acme-browser",
		WindowMatchers: []WindowMatcher{{TitlePrefix: titlePrefix}},
		ReadOnlyTargets: []PolicySelector{
			{Role: "text_field", Name: "Balance"},
		},
		SensitiveTargets: []PolicySelector{
			{Role: "text_field", Name: "Member ID"},
		},
		PermittedStepKinds: []string{"extract", "conclude"},
		PermittedEffects:   []string{"read"},
	}
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "acme-browser.json"), policyRaw, 0600); err != nil {
		t.Fatal(err)
	}
	profile := Profile{
		SchemaVersion: 1,
		Tenant:        "browser-portal",
		Application:   "acme-browser",
		Policy:        "acme-browser",
		Platforms:     []string{runtime.GOOS},
		WindowMatcher: &WindowMatcher{TitlePrefix: titlePrefix},
		ReadOnlyTargets: []computer.Selector{
			{Role: "text_field", Name: "Balance"},
		},
		Parameters: []workflow.Parameter{
			{Name: "member_id", Type: "string", Sensitive: true},
		},
	}
	profileRaw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "browser-portal.json"), profileRaw, 0600); err != nil {
		t.Fatal(err)
	}
	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            "browser.balance",
		Revision:      "1",
		Application:   "acme-browser",
		Description:   "Read balance from browser window",
		Targets: map[string]workflow.Selector{
			"balance": {Role: "text_field", Name: "Balance"},
		},
		Steps: []workflow.Step{
			{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
		},
		Limits: workflow.DefaultLimits(),
	}
	capRaw, err := json.Marshal(capDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "capability.json"), capRaw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "contract.json"), []byte(`{"schema_version":1,"id":"browser-test","criteria":[{"id":"balance","fact":"balance_minor","required":true,"predicate":{"op":"exists"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{
		Root:     root,
		Broker:   os.Args[0],
		Verifier: filepath.Join(root, "absent-verifier"),
		Bank:     filepath.Join(root, "missing-bank"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	return a, PolicySHA256(policyRaw), root
}

func TestDesktopAdapterStartDriftDiscoverAndEvidence(t *testing.T) {
	// Diagnostic broker reports window title "Diagnostic bank". Using "Diagnostic"
	// verifies matching by a reviewed title prefix.
	a, wantPolicySHA, root := setupBrowserDesktopFixture(t, "Diagnostic")

	// 1. DesktopAdapter requires an existing PID for Start, Discover, and Drift.
	if _, err := a.Start(StartRequest{
		CapabilityPath: "capability.json",
		ContractPath:   "contract.json",
		Tenant:         "browser-portal",
	}); err == nil || !strings.Contains(err.Error(), "existing pid") {
		t.Fatalf("Start without PID = %v, want existing pid error", err)
	}
	if _, err := a.Discover(DiscoveryRequest{
		Tenant:   "browser-portal",
		Task:     "Read balance",
		Provider: DiscoveryProviderFixture,
	}); err == nil || !strings.Contains(err.Error(), "existing pid") {
		t.Fatalf("Discover without PID = %v, want existing pid error", err)
	}
	if _, err := a.Drift(context.Background(), "capability.json", "browser-portal", 0); err == nil || !strings.Contains(err.Error(), "existing pid") {
		t.Fatalf("Drift without PID = %v, want existing pid error", err)
	}
	// Reject bank-only fault/variant flags on DesktopAdapter.
	if _, err := a.Start(StartRequest{
		CapabilityPath: "capability.json",
		ContractPath:   "contract.json",
		Tenant:         "browser-portal",
		PID:            1,
		Fault:          "delay",
	}); err == nil || !strings.Contains(err.Error(), "fault injection") {
		t.Fatalf("Start with fault on DesktopAdapter = %v, want fault rejection", err)
	}

	// 2. Drift succeeds against a non-bank PID with a title prefix.
	driftCtx, driftCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer driftCancel()
	report, err := a.Drift(driftCtx, "capability.json", "browser-portal", 1)
	if err != nil {
		t.Fatalf("DesktopAdapter Drift failed: %v", err)
	}
	if report.Tenant != "browser-portal" || report.WindowTitle != "Diagnostic bank" || len(report.Targets) != 1 || !report.Targets[0].Found {
		t.Fatalf("unexpected drift report: %+v", report)
	}

	// 3. Start succeeds against a non-bank PID and records PolicySHA256 + binding metadata.
	id, err := a.Start(StartRequest{
		CapabilityPath: "capability.json",
		ContractPath:   "contract.json",
		Tenant:         "browser-portal",
		PID:            1,
	})
	if err != nil {
		t.Fatalf("DesktopAdapter Start failed: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	view, err := a.Wait(waitCtx, id)
	if err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if view.Observation == nil {
		t.Fatalf("DesktopAdapter Start did not capture observation: error=%q", view.Error)
	}
	// Verify PolicySHA256 and binding metadata in evidence dir.
	gotSHA, err := os.ReadFile(filepath.Join(view.EvidenceDir, "policy.sha256"))
	if err != nil {
		t.Fatalf("policy.sha256 missing: %v", err)
	}
	if strings.TrimSpace(string(gotSHA)) != wantPolicySHA {
		t.Fatalf("policy.sha256 = %q, want %q", strings.TrimSpace(string(gotSHA)), wantPolicySHA)
	}
	if _, err := os.Stat(filepath.Join(view.EvidenceDir, "binding.json")); err != nil {
		t.Fatalf("binding.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(view.EvidenceDir, "policy.json")); err != nil {
		t.Fatalf("policy.json missing: %v", err)
	}
	bundleRaw, err := os.ReadFile(filepath.Join(view.EvidenceDir, "bundle.json"))
	if err != nil {
		t.Fatalf("bundle.json missing: %v", err)
	}
	if !strings.Contains(string(bundleRaw), wantPolicySHA) {
		t.Fatalf("bundle.json does not record PolicySHA256 %q", wantPolicySHA)
	}

	// 4. Discover attaches to non-bank PID, records binding/policy metadata, and publishes a capability.
	fixturePath := filepath.Join(root, "browser-discovery-fixture.json")
	fixtureTranscript := `{
  "provider": "fixture",
  "capabilities": [{
    "provider": "fixture",
    "model": "gemini-3.8-flash",
    "context_window": 200000,
    "max_output_tokens": 8192,
    "supports_tools": true,
    "supports_streaming": true,
    "supports_images": false,
    "supports_reasoning": false
  }],
  "turns": [
    {
      "chunks": [{"kind": "tool_call_start", "block_index": 0, "tool_call_id": "c1", "tool_name": "desktop_observe"}],
      "message": {"role": "assistant", "content": [{"kind": "tool_call", "id": "c1", "name": "desktop_observe", "arguments": {}}]},
      "stop_reason": "tool_use",
      "usage": {"input_tokens": 10, "output_tokens": 5},
      "decoding": {}
    },
    {
      "chunks": [{"kind": "tool_call_start", "block_index": 0, "tool_call_id": "c2", "tool_name": "desktop_step"}],
      "message": {"role": "assistant", "content": [{"kind": "tool_call", "id": "c2", "name": "desktop_step", "arguments": {"kind": "extract", "name": "Balance", "output": "balance", "output_type": "money", "rationale": "Read balance field", "stability": "semantic"}}]},
      "stop_reason": "tool_use",
      "usage": {"input_tokens": 10, "output_tokens": 5},
      "decoding": {}
    },
    {
      "chunks": [{"kind": "tool_call_start", "block_index": 0, "tool_call_id": "c3", "tool_name": "capability_publish"}],
      "message": {"role": "assistant", "content": [{"kind": "tool_call", "id": "c3", "name": "capability_publish", "arguments": {"id": "browser.balance", "revision": "1", "description": "Read balance from browser", "outputs": [{"name": "balance", "type": "money", "currency": "USD", "description": "Balance"}], "outcomes": [{"id": "success", "kind": "success", "description": "Extracted", "outputs": ["balance"]}]}}]},
      "stop_reason": "tool_use",
      "usage": {"input_tokens": 10, "output_tokens": 5},
      "decoding": {}
    },
    {
      "chunks": [{"kind": "text", "block_index": 0, "text": "Published browser.balance."}],
      "message": {"role": "assistant", "content": [{"kind": "text", "text": "Published browser.balance."}]},
      "stop_reason": "end_turn",
      "usage": {"input_tokens": 10, "output_tokens": 5},
      "decoding": {}
    }
  ]
}`
	if err := os.WriteFile(fixturePath, []byte(fixtureTranscript), 0600); err != nil {
		t.Fatal(err)
	}
	// Publication is gated on evidence verification, so this half needs a verifier.
	useVerifier(t, a, passingVerifier(t))
	discID, err := a.Discover(DiscoveryRequest{
		Mode:     computer.ModeDrive,
		Tenant:   "browser-portal",
		Task:     "Read balance",
		Provider: DiscoveryProviderFixture,
		Fixture:  fixturePath,
		PID:      1,
		Inputs:   map[string]workflow.Value{"member_id": {Type: "string", Text: "M-1001"}},
	})
	if err != nil {
		t.Fatalf("DesktopAdapter Discover failed: %v", err)
	}
	discCtx, discCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer discCancel()
	discView, err := a.Wait(discCtx, discID)
	if err != nil {
		t.Fatalf("Discover Wait failed: %v", err)
	}
	if !discView.Finished || discView.Error != "" {
		t.Fatalf("Discover did not finish cleanly: finished=%v error=%q", discView.Finished, discView.Error)
	}
	if discView.Capability.Application != "acme-browser" {
		t.Fatalf("discovered capability application = %q, want acme-browser", discView.Capability.Application)
	}
	gotDiscSHA, err := os.ReadFile(filepath.Join(discView.EvidenceDir, "policy.sha256"))
	if err != nil {
		t.Fatalf("discovery policy.sha256 missing: %v", err)
	}
	if strings.TrimSpace(string(gotDiscSHA)) != wantPolicySHA {
		t.Fatalf("discovery policy.sha256 = %q, want %q", strings.TrimSpace(string(gotDiscSHA)), wantPolicySHA)
	}
}

func TestDesktopAdapterRejectsMismatchedWindowAndPolicyWidening(t *testing.T) {
	a, _, root := setupBrowserDesktopFixture(t, "Unrelated Browser")

	// Window title "Diagnostic bank" does not start with "Unrelated Browser".
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := a.Drift(ctx, "capability.json", "browser-portal", 1); err == nil || !strings.Contains(err.Error(), "does not match profile") {
		t.Fatalf("expected window mismatch error, got %v", err)
	}

	// Profile widening read_only_targets fails closed.
	wideProfile := Profile{
		SchemaVersion: 1,
		Tenant:        "browser-portal",
		Application:   "acme-browser",
		Policy:        "acme-browser",
		Platforms:     []string{runtime.GOOS},
		WindowMatcher: &WindowMatcher{TitlePrefix: "Unrelated Browser"},
		ReadOnlyTargets: []computer.Selector{
			{Role: "button", Name: "Delete Account"},
		},
	}
	raw, err := json.Marshal(wideProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "browser-portal.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.profile("browser-portal"); err == nil || !strings.Contains(err.Error(), "widen") {
		t.Fatalf("DesktopAdapter allowed profile to widen read_only_targets: %v", err)
	}
}

func TestVaniDesktopAdapterBindsCatalogAndPreservesInputsRefusal(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	root := t.TempDir()
	installVaniInputs(t, root)

	// Install a Vani desktop policy and profile alongside profiles/vani.json.
	vaniDesktopPolicy := PolicyDocument{
		SchemaVersion: 1,
		Application:   VaniDesktopApplication,
		Windows:       []string{"Diagnostic"},
		ReadOnlyTargets: []PolicySelector{
			{Role: "text_field", Name: "Balance"},
		},
		PermittedStepKinds: []string{"extract", "conclude"},
		PermittedEffects:   []string{"read"},
	}
	policyRaw, err := json.Marshal(vaniDesktopPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", VaniDesktopApplication+".json"), policyRaw, 0600); err != nil {
		t.Fatal(err)
	}
	vaniDesktopProfile := Profile{
		SchemaVersion: 1,
		Tenant:        "vani-desktop",
		Application:   VaniDesktopApplication,
		Policy:        VaniDesktopApplication,
		Platforms:     []string{runtime.GOOS},
		WindowTitle:   "Diagnostic",
		ReadOnlyTargets: []computer.Selector{
			{Role: "text_field", Name: "Balance"},
		},
	}
	profileRaw, err := json.Marshal(vaniDesktopProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "vani-desktop.json"), profileRaw, 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{
		Root:   root,
		Broker: os.Args[0],
		Bank:   filepath.Join(root, "missing-bank"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Pure kind:"inputs" profile (profiles/vani.json) MUST still return ErrDesktopRefusesInputs.
	if _, err := a.profile("vani"); !errors.Is(err, ErrDesktopRefusesInputs) {
		t.Fatalf("App.profile(vani) = %v, want ErrDesktopRefusesInputs", err)
	}

	// VaniDesktopAdapter binds every reviewed sensitive parameters from profiles/vani.json.
	binding, err := a.profile("vani-desktop")
	if err != nil {
		t.Fatalf("vani-desktop profile failed: %v", err)
	}
	if binding.PolicySHA256 != PolicySHA256(policyRaw) {
		t.Fatalf("PolicySHA256 = %q, want %q", binding.PolicySHA256, PolicySHA256(policyRaw))
	}
	if len(binding.Profile.Parameters) != 11 {
		t.Fatalf("bound %d parameters, want 11 from profiles/vani.json", len(binding.Profile.Parameters))
	}
	if _, err := sensitiveInputs(binding.Profile, map[string]workflow.Value{
		"email": {Type: "string", Text: "ada@example.com"},
	}); err != nil {
		t.Fatalf("vani-desktop rejected reviewed email parameter: %v", err)
	}
	if _, err := sensitiveInputs(binding.Profile, map[string]workflow.Value{
		"member_id": {Type: "string", Text: "M-1001"},
	}); err == nil {
		t.Fatal("vani-desktop admitted unreviewed bank parameter member_id")
	}

	// A Vani desktop profile that tries to widen the reviewed parameter catalog fails closed.
	vaniDesktopProfile.Parameters = []workflow.Parameter{
		{Name: "ssn", Type: "string", Sensitive: true},
	}
	wideRaw, err := json.Marshal(vaniDesktopProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "vani-desktop.json"), wideRaw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.profile("vani-desktop"); err == nil || !strings.Contains(err.Error(), "widens") {
		t.Fatalf("VaniDesktopAdapter allowed widened parameter catalog: %v", err)
	}
}

type customRecordingAdapter struct {
	DesktopAdapter
	resolved bool
	started  bool
}

func (c *customRecordingAdapter) NarrowBinding(a *App, binding tenantBinding) (tenantBinding, error) {
	c.resolved = true
	return c.DesktopAdapter.NarrowBinding(a, binding)
}

func (c *customRecordingAdapter) ValidateStartOptions(req StartRequest, binding tenantBinding) error {
	c.started = true
	return c.DesktopAdapter.ValidateStartOptions(req, binding)
}

func TestRegisterCustomTargetAdapter(t *testing.T) {
	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	custom := &customRecordingAdapter{DesktopAdapter: DesktopAdapter{AppName: "acme-browser"}}
	if err := a.RegisterAdapter("acme-browser", custom); err != nil {
		t.Fatal(err)
	}
	id, err := a.Start(StartRequest{
		CapabilityPath: "capability.json",
		ContractPath:   "contract.json",
		Tenant:         "browser-portal",
		PID:            1,
	})
	if err != nil {
		t.Fatalf("Start with custom adapter failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.Wait(ctx, id); err != nil {
		t.Fatalf("Wait failed: %v", err)
	}
	if !custom.resolved || !custom.started {
		t.Fatalf("custom adapter was not invoked: resolved=%v started=%v", custom.resolved, custom.started)
	}
}
