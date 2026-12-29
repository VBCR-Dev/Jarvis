package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestPolicySandboxValidationAndManifestCompilation(t *testing.T) {
	base := PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Jarvis Bank"},
		PermittedStepKinds: []string{"click"},
		PermittedEffects:   []string{"read", "change"},
		Sandbox: &SandboxPolicy{
			ReadPaths:       []string{"/tmp/allowed-read"},
			WritePaths:      []string{"/tmp/allowed-write"},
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

	// Default-denied paths and path traversal must be rejected.
	badCases := []struct {
		name string
		edit func(*SandboxPolicy)
	}{
		{"read .local", func(s *SandboxPolicy) { s.ReadPaths = []string{"/home/user/.local/share"} }},
		{"read .devcouncil", func(s *SandboxPolicy) { s.ReadPaths = []string{"/repo/.devcouncil/state"} }},
		{"write .ssh", func(s *SandboxPolicy) { s.WritePaths = []string{"/home/user/.ssh"} }},
		{"traversal", func(s *SandboxPolicy) { s.ReadPaths = []string{"/tmp/../etc"} }},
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
