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
