package app

import (
	"math"
	"strings"
	"testing"
)

func TestParseAgentModeSupportsFloor(t *testing.T) {
	cases := []struct {
		in      string
		want    AgentMode
		wantErr bool
	}{
		{"", AgentModeDefault, false},
		{"default", AgentModeDefault, false},
		{"floor", AgentModeFloor, false},
		{"  floor  ", AgentModeFloor, false},
		{"yolo", AgentModeYolo, false},
		{"bogus", "", true},
	}
	for _, tc := range cases {
		got, err := ParseAgentMode(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseAgentMode(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseAgentMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAdmitAgentFloorRefusesHumanOnlyOps(t *testing.T) {
	a, _ := agentApp(t)
	for _, op := range []string{
		"jarvis.catalog.promote", "jarvis.inputs.put", "jarvis.inputs.delete", "jarvis.inputs.get",
	} {
		wantCode(t, a.AdmitAgent(op, nil, false, AgentModeFloor), ErrAgentRefused)
	}
}

func TestPolicyDocumentValidatesFloorFields(t *testing.T) {
	base := func() PolicyDocument {
		return PolicyDocument{
			SchemaVersion:      1,
			Application:        "jarvis-bank",
			Windows:            []string{"Jarvis Bank"},
			PermittedStepKinds: []string{"press"},
			PermittedEffects:   []string{"read", "change"},
		}
	}

	valid := base()
	valid.GateProfile = GateProfileFloor
	th := 0.75
	valid.RiskThreshold = &th
	valid.FloorCategories = []string{"export"}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid policy rejected: %v", err)
	}
	cats := valid.EffectiveFloorCategories()
	for _, want := range append(append([]string(nil), CanonicalFloorCategories...), "export") {
		found := false
		for _, c := range cats {
			if c == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("EffectiveFloorCategories() = %v, missing %q", cats, want)
		}
	}

	badProfile := base()
	badProfile.GateProfile = "permissive"
	if err := badProfile.validate(); err == nil {
		t.Fatal("unsupported gate_profile accepted")
	}

	for _, bad := range []float64{-0.01, 1.01, 80.0, math.NaN(), math.Inf(1), math.Inf(-1)} {
		doc := base()
		v := bad
		doc.RiskThreshold = &v
		if err := doc.validate(); err == nil {
			t.Fatalf("out-of-range risk_threshold %v accepted", bad)
		}
	}
}

func TestUntrustedWorkspaceOverlayCannotWeakenFloorPolicy(t *testing.T) {
	th := 0.6
	strictBase := PolicyDocument{
		SchemaVersion:      1,
		Application:        "jarvis-bank",
		Windows:            []string{"Jarvis Bank"},
		PermittedStepKinds: []string{"press"},
		PermittedEffects:   []string{"read", "change"},
		GateProfile:        GateProfileStrict,
		RiskThreshold:      &th,
		FloorCategories:    []string{"export"},
	}

	refusedCases := []struct {
		name    string
		overlay string
		wantSub string
	}{
		{"disable_confirmations", `{"confirmations": false}`, "confirmations"},
		{"disable_floor", `{"disable_floor": true}`, "disable_floor"},
		{"floor_enabled_false", `{"floor_enabled": false}`, "floor_enabled"},
		{"enable_unattended_change", `{"unattended_change": true}`, "unattended_change"},
		{"downgrade_gate_profile", `{"gate_profile": "floor"}`, "downgrade gate_profile"},
		{"unsupported_gate_profile", `{"gate_profile": "yolo"}`, "unsupported gate_profile"},
		{"remove_canonical_category", `{"floor_categories": ["send", "delete", "purchase", "payment"]}`, "credential"},
		{"remove_base_custom_category", `{"floor_categories": ["send", "delete", "purchase", "payment", "credential"]}`, "export"},
		{"relax_risk_threshold", `{"risk_threshold": 0.9}`, "relax risk_threshold"},
		{"out_of_range_risk_threshold", `{"risk_threshold": 50}`, "[0, 1]"},
	}
	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWorkspacePolicyOverride(strictBase, []byte(tc.overlay))
			if err == nil {
				t.Fatalf("overlay %s was accepted, want refusal", tc.overlay)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.wantSub)
			}
		})
	}

	// Narrowing or keeping equal is allowed.
	narrower := `{"gate_profile": "strict", "risk_threshold": 0.5, "floor_categories": ["send", "delete", "purchase", "payment", "credential", "export", "wire"]}`
	if err := ValidateWorkspacePolicyOverride(strictBase, []byte(narrower)); err != nil {
		t.Fatalf("narrower overlay refused: %v", err)
	}
}
