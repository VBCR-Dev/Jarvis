package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestPolicyHashStable(t *testing.T) {
	raw, err := os.ReadFile("../../policies/jarvis-bank.json")
	if err != nil {
		t.Fatal(err)
	}
	first := PolicySHA256(raw)
	second := PolicySHA256(append([]byte(nil), raw...))
	if first == "" || first != second {
		t.Fatalf("PolicySHA256 unstable: %q vs %q", first, second)
	}
	if PolicySHA256(append(append([]byte(nil), raw...), '\n')) == first {
		t.Fatal("PolicySHA256 ignored byte changes")
	}
}

func TestProfileCannotWidenReadOnlyTargets(t *testing.T) {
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
		t.Fatal("profile widened read_only_targets beyond reviewed policy")
	}
}

func TestPolicySelectorEqualityCoversVisualGeometry(t *testing.T) {
	base := workflow.VisualAnchor{
		SHA256:       "abc123",
		PNGBase64:    "cG5n",
		Width:        8,
		Height:       8,
		FrameWidth:   32,
		FrameHeight:  32,
		WindowWidth:  32,
		WindowHeight: 32,
		Scale:        1,
		Search:       workflow.PixelRect{Width: 8, Height: 8},
		Click:        workflow.PixelPoint{X: 1, Y: 1},
	}
	left := PolicySelector{Visual: &base}
	same := base
	if !left.equal(PolicySelector{Visual: &same}) {
		t.Fatal("identical visual anchors did not compare equal")
	}
	mutations := []struct {
		name string
		edit func(*workflow.VisualAnchor)
	}{
		{"search width", func(v *workflow.VisualAnchor) { v.Search.Width++ }},
		{"search height", func(v *workflow.VisualAnchor) { v.Search.Height++ }},
		{"click x", func(v *workflow.VisualAnchor) { v.Click.X++ }},
		{"click y", func(v *workflow.VisualAnchor) { v.Click.Y++ }},
		{"scale", func(v *workflow.VisualAnchor) { v.Scale++ }},
		{"frame width", func(v *workflow.VisualAnchor) { v.FrameWidth++ }},
		{"window width", func(v *workflow.VisualAnchor) { v.WindowWidth++ }},
		{"png bytes", func(v *workflow.VisualAnchor) { v.PNGBase64 = "eA==" }},
	}
	doc := PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Jarvis Bank"},
		PermittedStepKinds: []string{"click"},
		PermittedEffects:   []string{"change"},
		EditableFields:     []PolicySelector{left},
	}
	if !doc.AllowsEditable(workflow.Selector{Visual: &same}) {
		t.Fatal("policy rejected an identical visual anchor")
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			edited := base
			tc.edit(&edited)
			if left.equal(PolicySelector{Visual: &edited}) {
				t.Fatal("visual anchor compared equal after a geometry or template change")
			}
			if doc.AllowsEditable(workflow.Selector{Visual: &edited}) {
				t.Fatal("policy accepted a different visual anchor with the same digest")
			}
		})
	}
}

func TestOverlayWidenErrorNamesVisualAnchor(t *testing.T) {
	policy := PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Jarvis Bank"},
		PermittedStepKinds: []string{"click"},
		PermittedEffects:   []string{"read"},
		ReadOnlyTargets:    []PolicySelector{{Role: "button", Name: "Search"}},
	}
	err := assertOverlayWithinPolicy(workflow.Overlay{
		Targets: map[string]workflow.Selector{
			"icon": {Visual: &workflow.VisualAnchor{SHA256: "abc123"}},
		},
	}, policy)
	if err == nil || !strings.Contains(err.Error(), "visual:abc123") {
		t.Fatalf("overlay widen error = %v", err)
	}
}

func TestPolicySelectorLabel(t *testing.T) {
	cases := []struct {
		selector PolicySelector
		want     string
	}{
		{PolicySelector{Name: "Submit"}, "Submit"},
		{PolicySelector{Identifier: "btn-submit"}, "btn-submit"},
		{PolicySelector{Role: "button"}, "button"},
		{PolicySelector{Visual: &workflow.VisualAnchor{SHA256: "abc123"}}, "visual:abc123"},
	}
	for _, tc := range cases {
		if got := tc.selector.label(); got != tc.want {
			t.Errorf("label() = %q; want %q", got, tc.want)
		}
	}
}

func TestCompileForTenantValidatesNonBankProfiles(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"profiles", "policies"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	policy := PolicyDocument{
		SchemaVersion:      1,
		Application:        "erp-desk",
		Windows:            []string{"ERP Desk"},
		EditableFields:     []PolicySelector{{Role: "text_field", Name: "Invoice ID"}},
		ReadOnlyTargets:    []PolicySelector{{Role: "text_field", Name: "Invoice ID"}, {Role: "button", Name: "Lookup"}},
		PermittedStepKinds: []string{"set_value", "press", "extract", "conclude"},
		PermittedEffects:   []string{"read"},
		UnattendedChange:   false,
	}
	policyRaw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "policies", "erp-desk.json"), policyRaw, 0600); err != nil {
		t.Fatal(err)
	}
	profile := Profile{
		SchemaVersion:   1,
		Tenant:          "north",
		Application:     "erp-desk",
		Policy:          "erp-desk",
		Platforms:       []string{runtime.GOOS},
		WindowTitle:     "ERP Desk",
		ReadOnlyTargets: []computer.Selector{{Role: "text_field", Name: "Invoice ID"}, {Role: "button", Name: "Lookup"}},
		Parameters:      []workflow.Parameter{{Name: "invoice_id", Type: "string", Sensitive: true}},
	}
	profileRaw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "profiles", "north.json"), profileRaw, 0600); err != nil {
		t.Fatal(err)
	}

	writeCap := func(name string, cap workflow.Capability) string {
		t.Helper()
		raw, err := json.Marshal(cap)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, name+".json")
		if err = os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	a, err := New(context.Background(), Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Disallowed read-only target on a non-bank app must be rejected.
	badTarget := writeCap("bad-target", workflow.Capability{
		SchemaVersion: 1,
		ID:            "erp.delete",
		Revision:      "1",
		Application:   "erp-desk",
		Description:   "Disallowed target",
		Targets:       map[string]workflow.Selector{"del": {Role: "button", Name: "Delete Invoice"}},
		Outputs:       []workflow.OutputDecl{},
		Outcomes:      []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Done", Outputs: []string{}}},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "press", Target: "del", Effect: "read", Next: "ok"},
			{ID: "ok", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})
	if _, _, err = a.CompileForTenant(badTarget, "north"); err == nil || !strings.Contains(err.Error(), "lacks a trusted profile binding") {
		t.Fatalf("non-bank disallowed target err = %v", err)
	}

	// Disallowed effect on a non-bank app must be rejected.
	badEffect := writeCap("bad-effect", workflow.Capability{
		SchemaVersion: 1,
		ID:            "erp.mutate",
		Revision:      "1",
		Application:   "erp-desk",
		Description:   "Disallowed effect",
		Targets:       map[string]workflow.Selector{"del": {Role: "button", Name: "Delete Invoice"}},
		Outputs:       []workflow.OutputDecl{},
		Outcomes:      []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Done", Outputs: []string{}}},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "press", Target: "del", Effect: "change", Next: "ok"},
			{ID: "ok", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})
	if _, _, err = a.CompileForTenant(badEffect, "north"); err == nil || !strings.Contains(err.Error(), "outside reviewed policy") {
		t.Fatalf("non-bank disallowed effect err = %v", err)
	}

	// Disallowed editable field on a non-bank app must be rejected.
	badEditable := writeCap("bad-editable", workflow.Capability{
		SchemaVersion: 1,
		ID:            "erp.edit",
		Revision:      "1",
		Application:   "erp-desk",
		Description:   "Disallowed editable field",
		Parameters:    []workflow.Parameter{{Name: "invoice_id", Type: "string", Sensitive: true}},
		Targets:       map[string]workflow.Selector{"amount": {Role: "text_field", Name: "Total Amount"}},
		Outputs:       []workflow.OutputDecl{},
		Outcomes:      []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Done", Outputs: []string{}}},
		Steps: []workflow.Step{
			{ID: "s1", Kind: "set_value", Target: "amount", Effect: "read", Input: workflow.Ref{Source: "input", Key: "invoice_id"}, Next: "ok"},
			{ID: "ok", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})
	if _, _, err = a.CompileForTenant(badEditable, "north"); err == nil || !strings.Contains(err.Error(), "reviewed editable fields") {
		t.Fatalf("non-bank disallowed editable field err = %v", err)
	}
}

func TestValidateProgramEnforcesUnattendedChangePolicy(t *testing.T) {
	aInteractive, err := New(context.Background(), Config{Root: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	defer aInteractive.Close()

	// Interactive (human) operator may compile change-effect capabilities when unattended_change=false
	// so Manvi can pause in AwaitingApproval for human confirmation.
	p, binding, err := aInteractive.CompileForTenant("examples/create-subaccount.json", "north")
	if err != nil {
		t.Fatalf("interactive compile of create-subaccount failed: %v", err)
	}
	if binding.Policy.UnattendedChange {
		t.Fatal("expected jarvis-bank policy to set unattended_change=false")
	}

	// Unattended validation must reject change-effect steps when unattended_change=false.
	if err = validateProgram(p, binding.Profile, binding.Policy, true); err == nil || !strings.Contains(err.Error(), "unattended_change=true") {
		t.Fatalf("unattended validateProgram err = %v, want unattended_change=true error", err)
	}

	// An App operated by OperatorAgent must fail closed in CompileForTenant.
	aAgent, err := New(context.Background(), Config{Root: "../..", Operator: OperatorAgent})
	if err != nil {
		t.Fatal(err)
	}
	defer aAgent.Close()
	if _, _, err = aAgent.CompileForTenant("examples/create-subaccount.json", "north"); err == nil || !strings.Contains(err.Error(), "unattended_change=true") {
		t.Fatalf("agent CompileForTenant(create-subaccount) err = %v, want unattended_change=true error", err)
	}
	// Read-only capabilities remain compilable for OperatorAgent.
	if _, _, err = aAgent.CompileForTenant("examples/balance.json", "north"); err != nil {
		t.Fatalf("agent CompileForTenant(balance) failed: %v", err)
	}

	// When unattended_change=true, unattended validation accepts change-effect steps.
	allowedPolicy := binding.Policy
	allowedPolicy.UnattendedChange = true
	if err = validateProgram(p, binding.Profile, allowedPolicy, true); err != nil {
		t.Fatalf("validateProgram with unattended_change=true failed: %v", err)
	}
}
