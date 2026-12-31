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

func TestTenantBindingsCannotWidenBusinessPolicy(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyPolicyFixture(root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../profiles/north.json")
	if err != nil {
		t.Fatal(err)
	}
	var p Profile
	if err = json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	p.ReadOnlyTargets = append(p.ReadOnlyTargets, computer.Selector{Role: "button", Name: "Confirm creation"})
	raw, err = json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "north.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err = a.profile("north"); err == nil {
		t.Fatal("binding widened account-changing authorization")
	}
}

func TestBothProfilesBindCanonicalCapability(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	program, err := a.Compile("examples/balance.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"north", "south"} {
		binding, err := a.profile(tenant)
		if err != nil {
			t.Fatal(err)
		}
		if err = validateProgram(program, binding.Profile, binding.Policy, false); err != nil {
			t.Fatal(err)
		}
	}
}

// installBankProfile copies the reviewed bank policy and one tenant's profile.
func installBankProfile(t *testing.T, root, tenant string) {
	t.Helper()
	if err := copyPolicyFixture(root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("../../profiles", tenant+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(root, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", tenant+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func copyPolicyFixture(root string) error {
	if err := os.MkdirAll(filepath.Join(root, "policies"), 0700); err != nil {
		return err
	}
	raw, err := os.ReadFile("../../policies/jarvis-bank.json")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "policies", "jarvis-bank.json"), raw, 0600)
}

func TestChangeEffectValueEntryEnforcesEditableFieldsAllowlist(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	const wantErr = "binding permits value entry only in reviewed editable fields"

	cases := []struct {
		name       string
		stepKind   string
		strategies []map[string]string
		wantFail   bool
	}{
		{
			name:     "set_value_non_editable_change",
			stepKind: "set_value",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Balance"},
			},
			wantFail: true,
		},
		{
			name:     "type_text_non_editable_change",
			stepKind: "type_text",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Balance"},
			},
			wantFail: true,
		},
		{
			name:     "set_value_multi_rung_mixed_change",
			stepKind: "set_value",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Member ID"},
				{"role": "text_field", "name": "Balance"},
			},
			wantFail: true,
		},
		{
			name:     "set_value_editable_change",
			stepKind: "set_value",
			strategies: []map[string]string{
				{"role": "text_field", "name": "Member ID"},
			},
			wantFail: false,
		},
	}

	tmpDir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capDoc := map[string]any{
				"schema_version": 1,
				"id":             "bank.test-" + tc.name,
				"revision":       "1",
				"application":    BankApplication,
				"description":    "Test editable field enforcement on change-effect value entry.",
				"parameters": []map[string]any{
					{"name": "member_id", "type": "string", "sensitive": true},
				},
				"targets": map[string]any{
					"entry": map[string]any{
						"strategies": tc.strategies,
						"rationale":  "Target field under test",
						"stability":  "semantic",
					},
				},
				"outputs": []any{},
				"outcomes": []map[string]any{
					{"id": "success", "kind": "success", "description": "Done", "outputs": []string{}},
				},
				"steps": []map[string]any{
					{
						"id":     "s1",
						"kind":   tc.stepKind,
						"target": "entry",
						"effect": "change",
						"input":  map[string]any{"source": "input", "key": "member_id"},
						"next":   "ok",
					},
					{"id": "ok", "kind": "conclude", "outcome": "success"},
				},
				"limits": map[string]any{
					"max_actions":          10,
					"active_seconds":       60,
					"observation_attempts": 1,
					"intervention_seconds": 60,
				},
			}
			raw, err := json.Marshal(capDoc)
			if err != nil {
				t.Fatal(err)
			}
			capPath := filepath.Join(tmpDir, tc.name+".json")
			if err = os.WriteFile(capPath, raw, 0600); err != nil {
				t.Fatal(err)
			}

			for _, tenant := range []string{"north", "south"} {
				_, _, err := a.CompileForTenant(capPath, tenant)
				if tc.wantFail {
					if err == nil {
						t.Fatalf("tenant %s: expected error %q, got nil", tenant, wantErr)
					}
					if !strings.Contains(err.Error(), wantErr) {
						t.Fatalf("tenant %s: error = %q, want substring %q", tenant, err.Error(), wantErr)
					}
				} else if err != nil {
					t.Fatalf("tenant %s: unexpected error: %v", tenant, err)
				}
			}
		})
	}
}

func TestExampleCapabilitiesCompileForBothTenants(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	for _, capPath := range []string{"examples/balance.json", "examples/create-subaccount.json"} {
		for _, tenant := range []string{"north", "south"} {
			if _, _, err := a.CompileForTenant(capPath, tenant); err != nil {
				t.Fatalf("CompileForTenant(%q, %q) failed: %v", capPath, tenant, err)
			}
		}
	}
}

func TestProfileRejectsTraversalAndRefusesPureVaniInputs(t *testing.T) {
	a, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	for _, bad := range []string{"", "../north", "sub/north", `sub\north`, "a..b", ".hidden", "1numeric"} {
		if _, err := a.profile(bad); err == nil {
			t.Fatalf("profile(%q) unexpectedly succeeded", bad)
		}
	}
	if _, err := a.profile(InputsApplication); !errors.Is(err, ErrDesktopRefusesInputs) {
		t.Fatalf("profile(%q) = %v, want ErrDesktopRefusesInputs", InputsApplication, err)
	}
}

func TestMultiAppDesktopProfileWithInputsApplicationAndDynamicWindowMatcher(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_BROKER", "1")
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Install reviewed vani inputs catalog (profiles/vani.json + policies/vani.json).
	installVaniInputs(t, root)

	// Install a reviewed non-bank desktop application policy with prefix/process window matching.
	browserPolicy := PolicyDocument{
		SchemaVersion: 1,
		Application:   "vani-browser",
		WindowMatchers: []WindowMatcher{
			{TitlePrefix: "Diagnostic ", ProcessName: "fixture"},
		},
		ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Balance"}},
		PermittedStepKinds: []string{"extract"},
		PermittedEffects:   []string{"read"},
		SensitiveTargets:   []PolicySelector{{Role: "text_field", Name: "Member ID"}},
	}
	policyRaw, err := json.Marshal(browserPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "vani-browser.json"), policyRaw, 0600); err != nil {
		t.Fatal(err)
	}

	// Desktop profile references vani inputs catalog and narrows window via prefix + process.
	browserProfile := Profile{
		SchemaVersion:     1,
		Tenant:            "vani-web",
		Application:       "vani-browser",
		Policy:            "vani-browser",
		Platforms:         []string{runtime.GOOS},
		WindowMatcher:     &WindowMatcher{TitlePrefix: "Diagnostic ", ProcessName: "fixture"},
		ReadOnlyTargets:   []computer.Selector{{Role: "text_field", Name: "Balance"}},
		InputsApplication: InputsApplication,
	}
	profileRaw, err := json.Marshal(browserProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "vani-web.json"), profileRaw, 0600); err != nil {
		t.Fatal(err)
	}

	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            "vani.balance-check",
		Revision:      "1",
		Application:   "vani-browser",
		Parameters:    []workflow.Parameter{{Name: "email", Type: "string", Sensitive: true}},
		Targets:       map[string]workflow.Selector{"balance": {Name: "Balance", Role: "text_field"}},
		Limits:        workflow.DefaultLimits(),
		Steps:         []workflow.Step{{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"}},
	}
	capRaw, err := json.Marshal(capDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "capability.json"), capRaw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "contract.json"), []byte(`{"schema_version":1,"id":"test","criteria":[{"id":"balance","fact":"balance_minor","required":true,"predicate":{"op":"exists"}}]}`), 0600); err != nil {
		t.Fatal(err)
	}

	a, err := New(context.Background(), Config{Root: root, Broker: os.Args[0], Verifier: filepath.Join(root, "absent-verifier"), Bank: filepath.Join(root, "missing-bank")})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// 1. App.profile loads the non-bank tenant, merges vani sensitive parameters, and preserves exact on-disk BindingBytes.
	binding, err := a.profile("vani-web")
	if err != nil {
		t.Fatalf("profile(vani-web) failed: %v", err)
	}
	if string(binding.BindingBytes) != string(profileRaw) {
		t.Fatal("BindingBytes did not preserve exact on-disk profile bytes")
	}
	if binding.PolicySHA256 != PolicySHA256(policyRaw) {
		t.Fatal("PolicySHA256 did not hash exact on-disk policy bytes")
	}
	params, err := sensitiveInputs(binding.Profile, map[string]workflow.Value{
		"email": {Type: "string", Text: "ada@example.com"},
	})
	if err != nil || len(params) != 1 || !params[0].Sensitive {
		t.Fatalf("sensitiveInputs from inputs_application failed: params=%+v err=%v", params, err)
	}

	// 2. Pure kind: inputs profile vani is still refused by desktop loader.
	if _, err := a.profile(InputsApplication); !errors.Is(err, ErrDesktopRefusesInputs) {
		t.Fatalf("profile(vani) = %v, want ErrDesktopRefusesInputs", err)
	}

	// 3. App.Start rejects Fault and Variant on non-bank profiles, and rejects PID == 0.
	baseReq := StartRequest{
		CapabilityPath: "capability.json",
		ContractPath:   "contract.json",
		Tenant:         "vani-web",
		Inputs:         map[string]workflow.Value{"email": {Type: "string", Text: "ada@example.com"}},
		PID:            1,
	}
	faultReq := baseReq
	faultReq.Fault = "delay"
	if _, err := a.Start(faultReq); err == nil || !strings.Contains(err.Error(), "jarvis-bank") {
		t.Fatalf("Start with fault on non-bank = %v, want jarvis-bank error", err)
	}
	variantReq := baseReq
	variantReq.Variant = "renamed-controls"
	if _, err := a.Start(variantReq); err == nil || !strings.Contains(err.Error(), "jarvis-bank") {
		t.Fatalf("Start with variant on non-bank = %v, want jarvis-bank error", err)
	}
	noPIDReq := baseReq
	noPIDReq.PID = 0
	if _, err := a.Start(noPIDReq); err == nil || !strings.Contains(err.Error(), "target PID is required") {
		t.Fatalf("Start without PID on non-bank = %v, want target PID required error", err)
	}

	// 4. App.Start with PID > 0 and Fault/Variant == "none" attaches via dynamic WindowMatcher.
	okReq := baseReq
	okReq.Fault = "none"
	okReq.Variant = "none"
	runID, err := a.Start(okReq)
	if err != nil {
		t.Fatalf("Start on non-bank profile failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	view, err := a.Wait(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if view.State.Phase != workflow.Completed {
		t.Fatalf("non-bank Start did not complete: phase=%q error=%q", view.State.Phase, view.Error)
	}
	if view.Admission.Attempts < 1 {
		t.Fatalf("non-bank Start did not attach: %+v", view.Admission)
	}
	evBinding, err := os.ReadFile(filepath.Join(view.EvidenceDir, "binding.json"))
	if err != nil || string(evBinding) != string(profileRaw) {
		t.Fatalf("evidence binding.json mismatch: err=%v", err)
	}
	evPolicySHA, err := os.ReadFile(filepath.Join(view.EvidenceDir, "policy.sha256"))
	if err != nil || strings.TrimSpace(string(evPolicySHA)) != PolicySHA256(policyRaw) {
		t.Fatalf("evidence policy.sha256 mismatch: got=%q err=%v", string(evPolicySHA), err)
	}

	// 5. App.Drift succeeds for non-bank profile with PID > 0 and reports observed window title.
	report, err := a.Drift(ctx, "capability.json", "vani-web", 1234)
	if err != nil {
		t.Fatalf("Drift on non-bank profile failed: %v", err)
	}
	if report.WindowTitle != "Diagnostic bank" {
		t.Fatalf("Drift WindowTitle = %q, want %q", report.WindowTitle, "Diagnostic bank")
	}

	// 6. App.Discover rejects PID == 0 for non-bank profile, and admits PID > 0 with fixture provider.
	if _, err := a.Discover(DiscoveryRequest{Tenant: "vani-web", Task: "inspect", Provider: DiscoveryProviderFixture}); err == nil || !strings.Contains(err.Error(), "target PID is required") {
		t.Fatalf("Discover without PID on non-bank = %v, want target PID required error", err)
	}
	discID, err := a.Discover(DiscoveryRequest{
		Tenant:   "vani-web",
		Task:     "inspect balance",
		PID:      1234,
		Provider: DiscoveryProviderFixture,
		Inputs:   map[string]workflow.Value{"email": {Type: "string", Text: "ada@example.com"}},
	})
	if err != nil {
		t.Fatalf("Discover on non-bank profile failed: %v", err)
	}
	discView, err := a.Wait(ctx, discID)
	if err != nil {
		t.Fatal(err)
	}
	if discView.Admission.Attempts < 1 {
		t.Fatalf("Discover did not attempt attachment: %+v", discView.Admission)
	}
}

func TestDesktopProfileCannotWeakenInputsApplicationSensitivity(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	installVaniInputs(t, root)
	policyRaw, err := json.Marshal(PolicyDocument{
		SchemaVersion:      1,
		Application:        "vani-browser",
		Windows:            []string{"Vani"},
		PermittedStepKinds: []string{"extract"},
		PermittedEffects:   []string{"read"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "policies", "vani-browser.json"), policyRaw, 0600); err != nil {
		t.Fatal(err)
	}
	badProfile := Profile{
		SchemaVersion:     1,
		Tenant:            "vani-web",
		Application:       "vani-browser",
		Policy:            "vani-browser",
		Platforms:         []string{runtime.GOOS},
		WindowTitle:       "Vani",
		InputsApplication: InputsApplication,
		Parameters:        []workflow.Parameter{{Name: "email", Type: "string", Sensitive: false}},
	}
	raw, err := json.Marshal(badProfile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "vani-web.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.profile("vani-web"); err == nil || !strings.Contains(err.Error(), "conflicts with inputs catalog") {
		t.Fatalf("expected conflict error when weakening sensitivity, got %v", err)
	}
}
