package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func strPtr(s string) *string { return &s }

func TestEvaluateDiscoveryReadback(t *testing.T) {
	inputs := map[string]workflow.Value{
		"query":    {Type: "string", Text: "M-1001"},
		"password": {Type: "string", Text: "super-secret-value"},
	}
	params := []workflow.Parameter{
		{Name: "query", Type: "string", Sensitive: false},
		{Name: "password", Type: "string", Sensitive: true},
	}
	privacy := computer.PrivacyPolicy{
		SensitiveTargets: []computer.Selector{{Name: "Password"}},
		Watched:          []string{"super-secret-value"},
	}

	t.Run("set_value verified", func(t *testing.T) {
		step := workflow.Step{ID: "step_01", Kind: "set_value", Target: "target_01"}
		args := discoveryStepArgs{Kind: "set_value", Name: "Member ID", Parameter: "query"}
		receipt := &computer.Receipt{
			ActionID: "act-1",
			Readback: &computer.ActionReadback{
				Observed:     true,
				TargetValue:  strPtr("M-1001"),
				Focused:      true,
				Changed:      true,
				WaitedMillis: 45,
			},
		}
		v := evaluateDiscoveryReadback(step, args, inputs, params, privacy, receipt)
		if !v.Passed || v.Status != "verified" || v.ObservedValue != "M-1001" {
			t.Fatalf("unexpected verdict: %+v", v)
		}
		delta := readbackDeltaResult(v, receipt)
		if delta.IsError || !strings.Contains(delta.Text, `"mode":"native_readback"`) || len(delta.Content) != 0 {
			t.Fatalf("unexpected delta result: %+v", delta)
		}
	})

	t.Run("set_value mismatch returns exact feedback", func(t *testing.T) {
		step := workflow.Step{ID: "step_01", Kind: "set_value", Target: "target_01"}
		args := discoveryStepArgs{Kind: "set_value", Name: "Member ID", Parameter: "query"}
		receipt := &computer.Receipt{
			ActionID: "act-2",
			Readback: &computer.ActionReadback{
				Observed:     true,
				TargetValue:  strPtr("M-9999"),
				Changed:      true,
				WaitedMillis: 80,
			},
		}
		v := evaluateDiscoveryReadback(step, args, inputs, params, privacy, receipt)
		if v.Passed || v.Status != "mismatch" {
			t.Fatalf("expected mismatch, got %+v", v)
		}
		if !strings.Contains(v.Reason, "M-1001") || !strings.Contains(v.Reason, "M-9999") {
			t.Fatalf("mismatch reason missing expected/observed values: %q", v.Reason)
		}
	})

	t.Run("secure field skips raw value readback without leaking secrets", func(t *testing.T) {
		step := workflow.Step{ID: "step_02", Kind: "set_value", Target: "target_02"}
		args := discoveryStepArgs{Kind: "set_value", Name: "Password", Parameter: "password"}
		receipt := &computer.Receipt{
			ActionID: "act-3",
			Readback: &computer.ActionReadback{
				Observed:           true,
				TargetSecure:       true,
				ValueSkippedReason: "secure_field",
				Focused:            true,
				Changed:            true,
				WaitedMillis:       30,
			},
		}
		v := evaluateDiscoveryReadback(step, args, inputs, params, privacy, receipt)
		if !v.Passed || v.Status != "skipped_secure" || !v.Secure {
			t.Fatalf("expected skipped_secure pass, got %+v", v)
		}
		raw, _ := json.Marshal(v)
		if strings.Contains(string(raw), "super-secret-value") || v.ExpectedValue != "" || v.ObservedValue != "" {
			t.Fatalf("secure verdict leaked raw secret: %s", raw)
		}
	})

	t.Run("press toggle flip and stuck toggle", func(t *testing.T) {
		step := workflow.Step{ID: "step_03", Kind: "press", Target: "target_03"}
		args := discoveryStepArgs{Kind: "press", Name: "Dark Mode"}
		flipped := evaluateDiscoveryReadback(step, args, inputs, params, privacy, &computer.Receipt{
			Readback: &computer.ActionReadback{
				Observed:            true,
				PreviousToggleState: strPtr("off"),
				ToggleState:         strPtr("on"),
				Changed:             true,
				WaitedMillis:        40,
			},
		})
		if !flipped.Passed || flipped.Status != "verified" || flipped.ToggleAfter != "on" {
			t.Fatalf("expected verified toggle flip, got %+v", flipped)
		}

		stuck := evaluateDiscoveryReadback(step, args, inputs, params, privacy, &computer.Receipt{
			Readback: &computer.ActionReadback{
				Observed:            true,
				PreviousToggleState: strPtr("off"),
				ToggleState:         strPtr("off"),
				Changed:             false,
				WaitedMillis:        800,
			},
		})
		if stuck.Passed || stuck.Status != "mismatch" {
			t.Fatalf("expected stuck toggle mismatch, got %+v", stuck)
		}
	})

	t.Run("legacy broker fallback", func(t *testing.T) {
		step := workflow.Step{ID: "step_04", Kind: "press", Target: "target_04"}
		args := discoveryStepArgs{Kind: "press", Name: "Search"}
		v := evaluateDiscoveryReadback(step, args, inputs, params, privacy, &computer.Receipt{ActionID: "legacy-1"})
		if !v.Passed || v.Status != "unverified_legacy_broker" {
			t.Fatalf("expected legacy fallback pass, got %+v", v)
		}
	})
}

func TestVerifyDoneProofChecks(t *testing.T) {
	baseInit := &computer.Observation{
		ID:     "obs-init",
		Window: computer.Window{Title: "Jarvis Bank - North"},
	}
	baseFinal := &computer.Observation{
		ID:     "obs-final",
		Window: computer.Window{Title: "Jarvis Bank - North"},
		Nodes: []computer.Node{
			{ID: "n1", Role: "text_field", Name: "Balance", Value: strPtr("$125.00")},
		},
	}

	t.Run("clean bank run passes", func(t *testing.T) {
		v := verifyDoneProof(doneProofInput{
			Task:               "Look up member balance",
			InitialObservation: baseInit,
			FinalObservation:   baseFinal,
			Steps:              []workflow.Step{{ID: "s1", Kind: "press", Target: "t1"}},
			Readbacks:          []ReadbackVerdict{{StepID: "s1", Passed: true, Status: "verified"}},
		})
		if !v.Passed || v.Status != "verified" || len(v.Failures) != 0 {
			t.Fatalf("expected passing verdict, got %+v", v)
		}
	})

	t.Run("stale observation rejected", func(t *testing.T) {
		v := verifyDoneProof(doneProofInput{
			Task:               "Look up member balance",
			InitialObservation: baseInit,
			FinalObservation:   baseInit,
			Steps:              []workflow.Step{{ID: "s1", Kind: "press", Target: "t1"}},
		})
		if v.Passed || !strings.Contains(strings.Join(v.Failures, "; "), "fresh_observation") {
			t.Fatalf("expected fresh_observation failure, got %+v", v)
		}
	})

	t.Run("open menu layer rejected", func(t *testing.T) {
		final := ownedCopy(*baseFinal)
		final.Nodes = append(final.Nodes, computer.Node{
			ID:     "m1",
			Role:   "popup_menu",
			Name:   "File Menu",
			Bounds: &computer.Bounds{X: 10, Y: 10, Width: 120, Height: 80},
		})
		v := verifyDoneProof(doneProofInput{
			Task:               "Save document",
			InitialObservation: baseInit,
			FinalObservation:   &final,
		})
		if v.Passed || !strings.Contains(strings.Join(v.Failures, "; "), "menu_open") {
			t.Fatalf("expected menu_open failure, got %+v", v)
		}
	})

	t.Run("dirty editor marker rejected", func(t *testing.T) {
		final := ownedCopy(*baseFinal)
		final.Window.Title = "● settings.json - Editor"
		v := verifyDoneProof(doneProofInput{
			Task:               "Edit and save settings.json",
			InitialObservation: baseInit,
			FinalObservation:   &final,
		})
		if v.Passed || !strings.Contains(strings.Join(v.Failures, "; "), "editor_save") {
			t.Fatalf("expected editor_save failure, got %+v", v)
		}
	})

	t.Run("invalid JSON readback rejected and valid JSON passes", func(t *testing.T) {
		badFinal := &computer.Observation{
			ID:     "obs-json-bad",
			Window: computer.Window{Title: "settings.json"},
			Nodes: []computer.Node{
				{ID: "doc1", Role: "document", Name: "settings.json", Value: strPtr(`{"enabled": tru`)},
			},
		}
		bad := verifyDoneProof(doneProofInput{
			Task:               "Update settings.json",
			InitialObservation: baseInit,
			FinalObservation:   badFinal,
		})
		if bad.Passed || !strings.Contains(strings.Join(bad.Failures, "; "), "json_readback") {
			t.Fatalf("expected json_readback failure, got %+v", bad)
		}

		goodFinal := &computer.Observation{
			ID:     "obs-json-good",
			Window: computer.Window{Title: "settings.json"},
			Nodes: []computer.Node{
				{ID: "doc1", Role: "document", Name: "settings.json", Value: strPtr(`{"enabled": true}`)},
			},
		}
		good := verifyDoneProof(doneProofInput{
			Task:               "Update settings.json",
			InitialObservation: baseInit,
			FinalObservation:   goodFinal,
		})
		if !good.Passed {
			t.Fatalf("expected valid JSON to pass, got %+v", good)
		}
	})

	t.Run("browser URL mismatch rejected and matching URL passes", func(t *testing.T) {
		wrongURL := &computer.Observation{
			ID:     "obs-url-bad",
			Window: computer.Window{Title: "Browser"},
			Nodes: []computer.Node{
				{ID: "url1", Role: "text_field", Name: "Address and search bar", Value: strPtr("https://other.example.com/home")},
			},
		}
		bad := verifyDoneProof(doneProofInput{
			Task:               "Navigate to https://docs.example.com/settings",
			InitialObservation: baseInit,
			FinalObservation:   wrongURL,
		})
		if bad.Passed || !strings.Contains(strings.Join(bad.Failures, "; "), "browser_url") {
			t.Fatalf("expected browser_url failure, got %+v", bad)
		}

		rightURL := &computer.Observation{
			ID:     "obs-url-good",
			Window: computer.Window{Title: "Browser"},
			Nodes: []computer.Node{
				{ID: "url1", Role: "text_field", Name: "Address and search bar", Value: strPtr("https://docs.example.com/settings/profile")},
			},
		}
		good := verifyDoneProof(doneProofInput{
			Task:               "Navigate to https://docs.example.com/settings",
			InitialObservation: baseInit,
			FinalObservation:   rightURL,
		})
		if !good.Passed {
			t.Fatalf("expected matching URL to pass, got %+v", good)
		}
	})

	t.Run("switch and tab state checks", func(t *testing.T) {
		switchFail := &computer.Observation{
			ID:     "obs-sw-bad",
			Window: computer.Window{Title: "Preferences"},
			Nodes: []computer.Node{
				{ID: "sw1", Role: "switch", Name: "Dark Mode", ToggleState: strPtr("off")},
			},
		}
		v := verifyDoneProof(doneProofInput{
			Task:               "Enable Dark Mode in Preferences",
			InitialObservation: baseInit,
			FinalObservation:   switchFail,
			Steps:              []workflow.Step{{ID: "s1", Kind: "press", Target: "t1"}},
			Targets:            map[string]workflow.Selector{"t1": {Strategies: []workflow.Selector{{Role: "switch", Name: "Dark Mode"}}}},
		})
		if v.Passed || !strings.Contains(strings.Join(v.Failures, "; "), "tab_and_switch_state") {
			t.Fatalf("expected switch state failure, got %+v", v)
		}

		tabFail := &computer.Observation{
			ID:     "obs-tab-bad",
			Window: computer.Window{Title: "Preferences"},
			Nodes: []computer.Node{
				{ID: "tab1", Role: "tab", Name: "Security", Focused: false, ToggleState: strPtr("off")},
			},
		}
		v2 := verifyDoneProof(doneProofInput{
			Task:               "Open Security tab",
			InitialObservation: baseInit,
			FinalObservation:   tabFail,
			Steps:              []workflow.Step{{ID: "s1", Kind: "press", Target: "t1"}},
			Targets:            map[string]workflow.Selector{"t1": {Strategies: []workflow.Selector{{Role: "tab", Name: "Security"}}}},
		})
		if v2.Passed || !strings.Contains(strings.Join(v2.Failures, "; "), "tab_and_switch_state") {
			t.Fatalf("expected tab state failure, got %+v", v2)
		}
	})
}

func TestDiscoveryJournalPersistsReadbackAndDoneProof(t *testing.T) {
	dir := t.TempDir()
	journal, err := openDesktopJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	w := discoveryWriter{journal: journal}
	e := &runEntry{view: RunView{RunID: "run-dp", EvidenceDir: dir}}

	rbVerdict := ReadbackVerdict{
		StepID:     "step_01",
		ActionKind: "set_value",
		Target:     "Member ID",
		Passed:     true,
		Status:     "verified",
	}
	if err := w.recordReadback(e, rbVerdict, &computer.Receipt{ActionID: "act-1"}, 2); err != nil {
		t.Fatal(err)
	}
	dpVerdict := DoneProofVerdict{
		Passed:        true,
		Status:        "verified",
		ObservationID: "obs-final",
		Checks:        []DoneProofCheck{{Name: "fresh_observation", Passed: true}},
	}
	if err := w.recordDoneProof(e, dpVerdict, 2); err != nil {
		t.Fatal(err)
	}
	if err := w.finish("run-dp"); err != nil {
		t.Fatal(err)
	}

	eventsRaw, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(eventsRaw), `"kind":"readback"`) || !strings.Contains(string(eventsRaw), `"kind":"done_proof"`) {
		t.Fatalf("events.jsonl missing readback or done_proof records: %s", eventsRaw)
	}

	dpRaw, err := os.ReadFile(filepath.Join(dir, "done-proof.json"))
	if err != nil {
		t.Fatal(err)
	}
	var decoded DoneProofVerdict
	if err := json.Unmarshal(dpRaw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Passed || decoded.ObservationID != "obs-final" {
		t.Fatalf("bad done-proof.json: %+v", decoded)
	}

	manifestRaw, err := os.ReadFile(filepath.Join(dir, "desktop-artifacts.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Acceptance string `json:"acceptance"`
		Artifacts  []struct {
			ID     string `json:"id"`
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Acceptance != "verified" {
		t.Fatalf("manifest acceptance = %q, want verified", manifest.Acceptance)
	}
	foundDP := false
	for _, a := range manifest.Artifacts {
		if a.ID == "done-proof" && a.Path == "done-proof.json" && a.SHA256 == digest(dpRaw) {
			foundDP = true
		}
	}
	if !foundDP {
		t.Fatalf("done-proof artifact missing or hash mismatch in %s", manifestRaw)
	}
}

func TestFinishDiscoveryViewEnforcesDoneProof(t *testing.T) {
	t.Run("missing done proof prevents completion", func(t *testing.T) {
		v := RunView{State: workflow.State{Phase: "discovering"}}
		finishDiscoveryView(&v, nil)
		if v.State.Phase != workflow.Failed || !v.Finished || v.Error == "" {
			t.Fatalf("expected Failed without done proof, got %+v", v)
		}
	})

	t.Run("rejected done proof prevents completion", func(t *testing.T) {
		v := RunView{
			State: workflow.State{Phase: "discovering"},
			DoneProof: &DoneProofVerdict{
				Passed:   false,
				Status:   "rejected",
				Failures: []string{"menu_open: File Menu is still open"},
			},
		}
		finishDiscoveryView(&v, nil)
		if v.State.Phase != workflow.Failed || !strings.Contains(v.Error, "menu_open") {
			t.Fatalf("expected Failed on rejected done proof, got %+v", v)
		}
	})

	t.Run("verified done proof completes discovery", func(t *testing.T) {
		v := RunView{
			State: workflow.State{Phase: "discovering"},
			DoneProof: &DoneProofVerdict{
				Passed: true,
				Status: "verified",
			},
		}
		finishDiscoveryView(&v, nil)
		if v.State.Phase != workflow.Completed || !v.Finished || v.Error != "" {
			t.Fatalf("expected Completed on verified done proof, got %+v", v)
		}
	})

	t.Run("ownedCopy isolates DoneProof slices", func(t *testing.T) {
		orig := RunView{
			DoneProof: &DoneProofVerdict{
				Passed:   true,
				Status:   "verified",
				Checks:   []DoneProofCheck{{Name: "fresh_observation", Passed: true}},
				Failures: []string{"none"},
			},
		}
		cp := ownedCopy(orig)
		cp.DoneProof.Checks[0].Passed = false
		cp.DoneProof.Failures[0] = "mutated"
		if !orig.DoneProof.Checks[0].Passed || orig.DoneProof.Failures[0] != "none" {
			t.Fatal("ownedCopy did not isolate DoneProof fields")
		}
	})
}
