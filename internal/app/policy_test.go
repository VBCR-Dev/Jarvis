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

func TestPolicyRejectsDisablingPreEncodePasswordMasking(t *testing.T) {
	disabled := false
	doc := PolicyDocument{
		SchemaVersion:                   1,
		Application:                     "jarvis-bank",
		Windows:                         []string{"Jarvis Bank"},
		PermittedStepKinds:              []string{"extract"},
		PermittedEffects:                []string{"read"},
		RequirePreEncodePasswordMasking: &disabled,
	}
	if err := doc.validate(); err == nil || !strings.Contains(err.Error(), "pre-encode password-manager masking") {
		t.Fatalf("expected policy validation error when pre-encode masking is disabled, got %v", err)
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

func TestWindowMatcherMatchesAndPolicySubsumption(t *testing.T) {
	win := computer.Window{Title: "Vani — Inbox (3)", ProcessIdentity: "/usr/bin/chromium"}

	matchCases := []struct {
		name    string
		matcher WindowMatcher
		want    bool
	}{
		{"empty never matches", WindowMatcher{}, false},
		{"exact title match", WindowMatcher{Title: "Vani — Inbox (3)"}, true},
		{"exact title mismatch", WindowMatcher{Title: "Vani — Inbox"}, false},
		{"prefix match", WindowMatcher{TitlePrefix: "Vani — "}, true},
		{"prefix mismatch", WindowMatcher{TitlePrefix: "Other — "}, false},
		{"process basename match", WindowMatcher{ProcessName: "chromium"}, true},
		{"process full path match", WindowMatcher{ProcessName: "/usr/bin/chromium"}, true},
		{"process mismatch", WindowMatcher{ProcessName: "firefox"}, false},
		{"process + prefix match", WindowMatcher{TitlePrefix: "Vani — ", ProcessName: "chromium"}, true},
		{"process + prefix mismatch", WindowMatcher{TitlePrefix: "Vani — ", ProcessName: "firefox"}, false},
	}
	for _, tc := range matchCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.matcher.Matches(win); got != tc.want {
				t.Fatalf("Matches(%+v) = %v, want %v", tc.matcher, got, tc.want)
			}
		})
	}
	if (WindowMatcher{ProcessName: "."}).Matches(computer.Window{Title: "X", ProcessIdentity: ""}) {
		t.Fatal("empty ProcessIdentity matched process_name")
	}

	policy := PolicyDocument{
		SchemaVersion: 1,
		Application:   "vani-browser",
		Windows:       []string{"Static Title"},
		WindowMatchers: []WindowMatcher{
			{TitlePrefix: "Vani — ", ProcessName: "chromium"},
			{ProcessName: "vani-desktop"},
		},
		PermittedStepKinds: []string{"extract"},
		PermittedEffects:   []string{"read"},
	}
	if err := policy.validate(); err != nil {
		t.Fatalf("policy.validate() failed: %v", err)
	}

	allowCases := []struct {
		name string
		want WindowMatcher
		ok   bool
	}{
		{"exact static window", WindowMatcher{Title: "Static Title"}, true},
		{"narrowed static window with process", WindowMatcher{Title: "Static Title", ProcessName: "chromium"}, true},
		{"widened static window to prefix", WindowMatcher{TitlePrefix: "Static"}, false},
		{"exact match of policy matcher", WindowMatcher{TitlePrefix: "Vani — ", ProcessName: "chromium"}, true},
		{"narrower prefix + same process", WindowMatcher{TitlePrefix: "Vani — Inbox", ProcessName: "chromium"}, true},
		{"exact title within prefix + same process", WindowMatcher{Title: "Vani — Contacts", ProcessName: "chromium"}, true},
		{"wider prefix rejected", WindowMatcher{TitlePrefix: "Vani", ProcessName: "chromium"}, false},
		{"dropping process constraint rejected", WindowMatcher{TitlePrefix: "Vani — "}, false},
		{"dropping prefix constraint rejected", WindowMatcher{ProcessName: "chromium"}, false},
		{"process-only policy allows process-only", WindowMatcher{ProcessName: "vani-desktop"}, true},
		{"process-only policy allows narrowed prefix", WindowMatcher{ProcessName: "vani-desktop", TitlePrefix: "Vani"}, true},
		{"conflicting title and title_prefix rejected", WindowMatcher{Title: "Vani — ", TitlePrefix: "Vani — ", ProcessName: "chromium"}, false},
	}
	for _, tc := range allowCases {
		t.Run("subsumption_"+tc.name, func(t *testing.T) {
			if got := policy.AllowsWindowMatcher(tc.want); got != tc.ok {
				t.Fatalf("AllowsWindowMatcher(%+v) = %v, want %v", tc.want, got, tc.ok)
			}
		})
	}
}

// hostAbs is path as an absolute path of this platform. On Windows a path
// without a drive is relative to whichever drive the process is on, so a policy
// that names one is refused.
func hostAbs(path string) string {
	if runtime.GOOS == "windows" {
		return "C:" + path
	}
	return path
}

func TestPolicySandboxValidationAndManifestCompilation(t *testing.T) {
	base := PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Jarvis Bank"},
		PermittedStepKinds: []string{"click"},
		PermittedEffects:   []string{"read", "change"},
		Sandbox: &SandboxPolicy{
			ReadPaths:       []string{hostAbs("/tmp/allowed-read")},
			WritePaths:      []string{hostAbs("/tmp/allowed-write")},
			AllowedBinaries: []string{"/bin/sh", "cat"},
			NetworkMode:     "deny_all",
			MaxTimeoutMS:    5000,
			MaxOutputBytes:  4096,
		},
	}
	if err := base.validate(); err != nil {
		t.Fatalf("valid sandbox policy rejected: %v", err)
	}
	manifest := base.CompileSandboxManifest()
	if manifest == nil {
		t.Fatal("CompileSandboxManifest returned nil")
	}
	if manifest.NetworkMode != "deny_all" || manifest.MaxTimeoutMS != 5000 || manifest.MaxOutputBytes != 4096 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}

	if runtime.GOOS == "windows" {
		doc, sp := base, *base.Sandbox
		sp.ReadPaths, doc.Sandbox = []string{"/tmp/allowed-read"}, &sp
		if err := doc.validate(); err == nil {
			t.Fatal("a path without a drive was taken for an absolute one")
		}
	}

	// Default-denied paths and path traversal must be rejected.
	badCases := []struct {
		name string
		edit func(*SandboxPolicy)
	}{
		{"read .local", func(s *SandboxPolicy) { s.ReadPaths = []string{hostAbs("/home/user/.local/share")} }},
		{"read .devcouncil", func(s *SandboxPolicy) { s.ReadPaths = []string{hostAbs("/repo/.devcouncil/state")} }},
		{"write .ssh", func(s *SandboxPolicy) { s.WritePaths = []string{hostAbs("/home/user/.ssh")} }},
		{"traversal", func(s *SandboxPolicy) { s.ReadPaths = []string{hostAbs("/tmp/../etc")} }},
		{"relative path", func(s *SandboxPolicy) { s.ReadPaths = []string{"relative/path"} }},
		{"invalid egress mode", func(s *SandboxPolicy) { s.NetworkMode = "open" }},
		{"allowlist without rules", func(s *SandboxPolicy) { s.NetworkMode = "allowlist" }},
		{"timeout exceeds cap", func(s *SandboxPolicy) { s.MaxTimeoutMS = 999999 }},
		{"output exceeds cap", func(s *SandboxPolicy) { s.MaxOutputBytes = 999999 }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			doc := base
			sp := *base.Sandbox
			tc.edit(&sp)
			doc.Sandbox = &sp
			if err := doc.validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
