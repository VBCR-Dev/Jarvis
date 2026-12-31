package app

import (
	"context"
	"encoding/json"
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
		step := workflow.Step{ID: "step_01", Kind: "set_value", Target: "target_01", Input: workflow.Ref{Source: "input", Key: "query"}}
		target := workflow.Selector{Name: "Member ID"}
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
		v := evaluateReadback(step, target, inputs, params, privacy, receipt)
		if !v.Passed || v.Status != "verified" || v.ObservedValue != "M-1001" {
			t.Fatalf("unexpected verdict: %+v", v)
		}
	})

	t.Run("set_value mismatch returns exact feedback", func(t *testing.T) {
		step := workflow.Step{ID: "step_01", Kind: "set_value", Target: "target_01", Input: workflow.Ref{Source: "input", Key: "query"}}
		target := workflow.Selector{Name: "Member ID"}
		receipt := &computer.Receipt{
			ActionID: "act-2",
			Readback: &computer.ActionReadback{
				Observed:     true,
				TargetValue:  strPtr("M-9999"),
				Changed:      true,
				WaitedMillis: 80,
			},
		}
		v := evaluateReadback(step, target, inputs, params, privacy, receipt)
		if v.Passed || v.Status != "mismatch" {
			t.Fatalf("expected mismatch, got %+v", v)
		}
		if !strings.Contains(v.Reason, "M-1001") || !strings.Contains(v.Reason, "M-9999") {
			t.Fatalf("mismatch reason missing expected/observed values: %q", v.Reason)
		}
	})

	t.Run("secure field skips raw value readback without leaking secrets", func(t *testing.T) {
		step := workflow.Step{ID: "step_02", Kind: "set_value", Target: "target_02", Input: workflow.Ref{Source: "input", Key: "password"}}
		target := workflow.Selector{Name: "Password"}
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
		v := evaluateReadback(step, target, inputs, params, privacy, receipt)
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
		target := workflow.Selector{Name: "Dark Mode"}
		flipped := evaluateReadback(step, target, inputs, params, privacy, &computer.Receipt{
			Readback: &computer.ActionReadback{
				Observed:            true,
				PreviousToggleState: strPtr("off"),
				ToggleState:         strPtr("on"),
				Changed:             true,
				WaitedMillis:        40,
			},
		})
		if !flipped.Passed || flipped.Status != "verified" {
			t.Fatalf("expected verified toggle flip, got %+v", flipped)
		}

		stuck := evaluateReadback(step, target, inputs, params, privacy, &computer.Receipt{
			Readback: &computer.ActionReadback{
				Observed:            true,
				PreviousToggleState: strPtr("off"),
				ToggleState:         strPtr("off"),
				Changed:             false,
				WaitedMillis:        800,
			},
		})
		if stuck.Passed || stuck.Status != readbackNoEffect {
			t.Fatalf("expected stuck toggle mismatch, got %+v", stuck)
		}
	})

	t.Run("legacy broker fallback", func(t *testing.T) {
		step := workflow.Step{ID: "step_04", Kind: "press", Target: "target_04"}
		target := workflow.Selector{Name: "Search"}
		v := evaluateReadback(step, target, inputs, params, privacy, &computer.Receipt{ActionID: "legacy-1"})
		if !v.Passed || v.Status != readbackUnverified {
			t.Fatalf("expected legacy fallback pass, got %+v", v)
		}
	})
}

func TestVerifyDoneProofChecks(t *testing.T) {
	baseInit := &computer.Observation{
		ID:      "obs-init",
		Surface: computer.Surface{Title: "Jarvis Bank - North"},
	}
	baseFinal := &computer.Observation{
		ID:      "obs-final",
		Surface: computer.Surface{Title: "Jarvis Bank - North"},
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
		final.Surface.Title = "● settings.json - Editor"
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
			ID:      "obs-json-bad",
			Surface: computer.Surface{Title: "settings.json"},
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
			ID:      "obs-json-good",
			Surface: computer.Surface{Title: "settings.json"},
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
			ID:      "obs-url-bad",
			Surface: computer.Surface{Title: "Browser"},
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
			ID:      "obs-url-good",
			Surface: computer.Surface{Title: "Browser"},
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
			ID:      "obs-sw-bad",
			Surface: computer.Surface{Title: "Preferences"},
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
			ID:      "obs-tab-bad",
			Surface: computer.Surface{Title: "Preferences"},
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

func TestFinishDiscoveryViewEnforcesDoneProof(t *testing.T) {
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

func TestReadbackOfAChangeNeverAsksForARepeat(t *testing.T) {
	step := workflow.Step{ID: "s", Kind: "press", Target: "t", Effect: "change"}
	still := &computer.Receipt{Readback: &computer.ActionReadback{Observed: true, WaitedMillis: 800}}
	v := evaluateReadback(step, workflow.Selector{Name: "Create account"}, nil, nil, computer.PrivacyPolicy{}, still)
	if !v.Passed || v.Status != readbackUnverified || !strings.Contains(v.Reason, "do not repeat") {
		t.Fatalf("%+v", v)
	}
	step.Effect = "read"
	if v = evaluateReadback(step, workflow.Selector{Name: "Search"}, nil, nil, computer.PrivacyPolicy{}, still); v.Passed || v.Status != readbackNoEffect {
		t.Fatalf("%+v", v)
	}
	// What the policy protects stays out of the verdict on any rung of the ladder.
	policy := computer.PrivacyPolicy{SensitiveTargets: []computer.Selector{{Role: "text_field", Name: "PIN"}}}
	ladder := workflow.Selector{Strategies: []workflow.Selector{{Identifier: "pin"}, {Role: "text_field", Name: "PIN"}}}
	v = evaluateReadback(workflow.Step{ID: "s", Kind: "set_value", Input: workflow.Ref{Source: "literal", Literal: workflow.Value{Type: "string", Text: "1234"}}}, ladder, nil, nil, policy,
		&computer.Receipt{Readback: &computer.ActionReadback{Observed: true, TargetValue: strPtr("99")}})
	if !v.Secure || !v.Passed || v.ExpectedValue != "" || v.ObservedValue != "" {
		t.Fatalf("%+v", v)
	}
}

func TestDoneProofDoesNotRejectOrdinaryScreens(t *testing.T) {
	on, off, postal := "on", "off", "12 North Street"
	bar := "bar"
	screen := func(nodes ...computer.Node) *computer.Observation {
		return &computer.Observation{ID: "final", Surface: computer.Surface{Title: "Bank"}, Nodes: nodes}
	}
	tabs := map[string]workflow.Selector{"a": {Role: "tab", Name: "A"}, "b": {Role: "tab", Name: "B"}, "s": {Role: "switch", Name: "Alerts"}}
	press := func(targets ...string) (steps []workflow.Step) {
		for _, target := range targets {
			steps = append(steps, workflow.Step{ID: target, Kind: "press", Target: target})
		}
		return steps
	}
	for name, tc := range map[string]struct {
		in   doneProofInput
		want bool
	}{
		"a menu bar is not an open menu": {doneProofInput{FinalObservation: screen(
			computer.Node{ID: bar, Role: "menu_bar"}, computer.Node{ID: "i", Role: "menu_item", Name: "File", Parent: &bar, Bounds: &computer.Bounds{Width: 9, Height: 9}})}, true},
		"json in the task is not json in every field": {doneProofInput{Task: "Export member as JSON", FinalObservation: screen(
			computer.Node{ID: "f", Role: "text_field", Name: "Member ID", Value: strPtr("M-1001")}, computer.Node{ID: "n", Role: "text_area", Name: "Note", Value: strPtr("[draft] call back")})}, true},
		"a postal address is no URL": {doneProofInput{Task: "See https://example.com/a", FinalObservation: &computer.Observation{ID: "final", Surface: computer.Surface{URL: "https://example.com/a?token=x"},
			Nodes: []computer.Node{{ID: "f", Role: "text_field", Name: "Address", Value: &postal}}}}, true},
		"an address bar without a scheme": {doneProofInput{Task: "Open https://example.com/a", FinalObservation: screen(
			computer.Node{ID: "f", Role: "text_field", Name: "Address and search bar", Value: strPtr("example.com/a")})}, true},
		"another host": {doneProofInput{Task: "Open https://example.com/a", FinalObservation: &computer.Observation{ID: "final", Surface: computer.Surface{URL: "https://example.com.evil.test/a"}}}, false},
		"only the last tab is selected": {doneProofInput{Steps: press("a", "b"), Targets: tabs, FinalObservation: screen(
			computer.Node{ID: "1", Role: "tab", Name: "A", ToggleState: &off}, computer.Node{ID: "2", Role: "tab", Name: "B", ToggleState: &on})}, true},
		"the last tab is not selected": {doneProofInput{Steps: press("a", "b"), Targets: tabs, FinalObservation: screen(
			computer.Node{ID: "1", Role: "tab", Name: "A", ToggleState: &on}, computer.Node{ID: "2", Role: "tab", Name: "B", ToggleState: &off})}, false},
		"uncheck is not check": {doneProofInput{Task: "Uncheck Alerts", Steps: press("s"), Targets: tabs, FinalObservation: screen(
			computer.Node{ID: "1", Role: "switch", Name: "Alerts", ToggleState: &off})}, true},
		"a field set right after a mistake": {doneProofInput{FinalObservation: screen(), Readbacks: []ReadbackVerdict{
			{StepID: "1", Target: "Query", Status: readbackMismatch}, {StepID: "2", Target: "Search", Status: readbackNoEffect}, {StepID: "3", Target: "Query", Passed: true, Status: readbackVerified}}}, true},
		"a field left wrong": {doneProofInput{FinalObservation: screen(), Readbacks: []ReadbackVerdict{{StepID: "1", Target: "Query", Status: readbackMismatch}}}, false},
	} {
		if v := verifyDoneProof(tc.in); v.Passed != tc.want || strings.Contains(strings.Join(v.Failures, ""), "token") {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

const searchStep = `{"kind":"press","name":"Search","rationale":"r","stability":"semantic"}`

// A step the broker saw do nothing is not published, and an open menu holds the
// publication back.
func TestDiscoveryPublishesOnlyWhatTheScreenConfirms(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	changed := false
	desktop.readback = func(computer.Action) *computer.ActionReadback {
		return &computer.ActionReadback{Observed: true, Changed: changed, WaitedMillis: 800}
	}
	r := newLineRun(t, desktop, lineTurns(), nil)
	ctx := context.Background()
	run := func(tool, args string) discoveryToolResult { return r.exec.execute(ctx, tool, json.RawMessage(args)) }
	res := run("desktop_step", searchStep)
	if raw, _ := json.Marshal(res.Content); !res.IsError || !strings.Contains(string(raw), "changed nothing") || !strings.Contains(string(raw), "[AX ") {
		t.Fatalf("no effect was reported as %s", raw)
	}
	if _, steps := r.exec.trace(); len(steps) != 0 {
		t.Fatalf("kept %+v", steps)
	}
	changed = true
	if res = run("desktop_plan_execute", `{"steps":[`+searchStep+`,`+readBalanceStep+`]}`); res.IsError {
		t.Fatal(res.Text)
	}
	menu := computer.Node{ID: "menu", Role: "popup_menu", Name: "Options", Enabled: true}
	desktop.mu.Lock()
	desktop.nodes = append(desktop.nodes, menu)
	desktop.mu.Unlock()
	run("desktop_observe", `{}`)
	if res = run("desktop_step", `{"kind":"conclude","outcome":"success"}`); !res.IsError || !strings.Contains(res.Text, "Options") {
		t.Fatalf("concluded over an open menu: %s", res.Text)
	}
	if res = run("capability_publish", publishBalance); !res.IsError || !strings.Contains(res.Text, "menu_open") || r.exec.isPublished() {
		t.Fatalf("published over an open menu: %s", res.Text)
	}
	if v := r.entry.view.DoneProof; v == nil || v.Passed {
		t.Fatalf("verdict %+v", v)
	}
	desktop.mu.Lock()
	desktop.nodes = desktop.nodes[:len(desktop.nodes)-1]
	desktop.mu.Unlock()
	run("desktop_observe", `{}`)
	if res = run("capability_publish", publishBalance); res.IsError {
		t.Fatal(res.Text)
	}
	proofs, artifacts := 0, 0
	for _, rec := range r.records {
		if rec.Kind == "done_proof" {
			proofs++
		}
	}
	for _, a := range r.exec.recorder.bundle.Artifacts {
		if a.Path == doneProofFile {
			artifacts++
		}
	}
	if proofs != 2 || artifacts != 1 || !r.entry.view.DoneProof.Passed {
		t.Fatalf("%d records and %d artifacts", proofs, artifacts)
	}
}
