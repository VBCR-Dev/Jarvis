package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

type scriptedCall struct{ name, arguments string }

// writeTranscript records a planner that makes these tool calls, one per turn.
func writeTranscript(t *testing.T, root string, calls ...scriptedCall) string {
	t.Helper()
	type object = map[string]any
	turn := func(chunk, block object, stop string) object {
		return object{
			"chunks":      []object{chunk},
			"message":     object{"role": "assistant", "content": []object{block}},
			"stop_reason": stop,
			"usage":       object{"input_tokens": 1, "output_tokens": 1},
			"decoding":    object{},
		}
	}
	var turns []object
	for i, call := range calls {
		id := string(rune('a' + i))
		turns = append(turns, turn(
			object{"kind": "tool_call_start", "block_index": 0, "tool_call_id": id, "tool_name": call.name},
			object{"kind": "tool_call", "id": id, "name": call.name, "arguments": json.RawMessage(call.arguments)},
			"tool_use"))
	}
	turns = append(turns, turn(object{"kind": "text", "block_index": 0, "text": "Finished."}, object{"kind": "text", "text": "Finished."}, "end_turn"))
	raw, err := json.Marshal(object{
		"provider": "fixture",
		"capabilities": []object{{
			"provider": "fixture", "model": DiscoveryModel, "context_window": 200000, "max_output_tokens": 8192,
			"supports_tools": true, "supports_streaming": true, "supports_images": false, "supports_reasoning": false,
		}},
		"turns": turns,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "transcript.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// approvedBalance registers and approves a read-only capability of the
// diagnostic application that ends in a declared success.
func approvedBalance(t *testing.T, a *App) catalog.Entry {
	t.Helper()
	raw, err := json.Marshal(workflow.Capability{
		SchemaVersion: 1, ID: "browser.known", Revision: "1", Application: "acme-browser", Description: "Read the known balance",
		Targets:  map[string]workflow.Selector{"balance": {Strategies: []workflow.Selector{{Role: "text_field", Name: "Balance"}}, Rationale: "labeled balance", Stability: "semantic"}},
		Outputs:  []workflow.OutputDecl{{Name: "balance", Type: "money", Currency: "USD", Description: "Balance"}},
		Outcomes: []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Read", Outputs: []string{"balance"}}},
		Steps: []workflow.Step{
			{ID: "balance", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD", Next: "done"},
			{ID: "done", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := a.Catalog().Put(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.PromoteCatalogInteractive(entry.ID, entry.Revision); err != nil {
		t.Fatal(err)
	}
	return entry
}

const readBalanceStep = `{"kind":"extract","name":"Balance","output":"balance","output_type":"money","rationale":"Balance field","stability":"semantic"}`

const publishBalance = `{"id":"browser.found","revision":"1","description":"Found balance","outputs":[{"name":"balance","type":"money","currency":"USD","description":"Balance"}],"outcomes":[{"id":"success","kind":"success","description":"Read","outputs":["balance"]}]}`

// Every way a discovery can act has to leave the same evidence: the tenant
// binding, a hash-chained journal of the actions and a bundle bound to the
// program the verifier was asked about.
func TestEveryDiscoveryPathIsRecordedAndVerified(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	for name, tc := range map[string]struct {
		task   string
		calls  []scriptedCall
		id     string
		routed bool
	}{
		"plan":              {"Find the balance", []scriptedCall{{"desktop_plan_execute", `{"steps":[` + readBalanceStep + `]}`}, {"capability_publish", publishBalance}}, "browser.found", false},
		"reused capability": {"Find the balance", []scriptedCall{{"capability_invoke", `{"id":"browser.known"}`}, {"capability_publish", publishBalance}}, "browser.found", false},
		"catalog route":     {"run browser.known", nil, "browser.known", true},
	} {
		t.Run(name, func(t *testing.T) {
			a, policySHA, root := setupBrowserDesktopFixture(t, "Diagnostic")
			useVerifier(t, a, passingVerifier(t))
			approvedBalance(t, a)
			req := DiscoveryRequest{Tenant: "browser-portal", Task: tc.task, PID: 1, Mode: computer.ModeDrive}
			if !tc.routed {
				req.Provider, req.Fixture = DiscoveryProviderFixture, writeTranscript(t, root, tc.calls...)
			}
			id, err := a.Discover(req)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			view, err := a.Wait(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if view.Error != "" || view.Capability.ID != tc.id || view.Report == nil || !view.Report.OK {
				t.Fatalf("error=%q capability=%q report=%+v", view.Error, view.Capability.ID, view.Report)
			}
			read := func(name string, out any) {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(view.EvidenceDir, name))
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, out); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			var bundle evidence.Bundle
			read("bundle.json", &bundle)
			published, err := a.Compile(filepath.Join(view.EvidenceDir, "discovered-capability.json"))
			if err != nil {
				t.Fatal(err)
			}
			if bundle.PolicySHA256 != policySHA || bundle.CapabilitySHA256 != published.Digest() || !bundle.JournalComplete || len(bundle.Actions) == 0 || len(bundle.Observations) == 0 {
				t.Fatalf("bundle = %+v", bundle)
			}
			if view.DoneProof == nil || !view.DoneProof.Passed || !slices.ContainsFunc(bundle.Artifacts, func(a evidence.Artifact) bool { return a.Path == doneProofFile }) {
				t.Fatalf("the last screen was not checked: %+v", view.DoneProof)
			}
			var binding map[string]any
			read("binding.json", &binding)
			var meta struct {
				Provider      string `json:"provider"`
				Live          bool   `json:"live"`
				CatalogRouted bool   `json:"catalog_routed"`
				Steps         int    `json:"model_steps"`
			}
			read("discovery.json", &meta)
			if meta.Live || meta.CatalogRouted != tc.routed || (meta.Steps == 0) != tc.routed {
				t.Fatalf("discovery.json = %+v", meta)
			}
		})
	}
}

// The task router has already tried the catalog, so its discovery must not be
// handed the capability that just drifted, and neither must a later one.
func TestDriftedCapabilityIsNotRoutedAgain(t *testing.T) {
	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	entry := approvedBalance(t, a)
	binding, err := a.profile("browser-portal")
	if err != nil {
		t.Fatal(err)
	}
	route := func(req DiscoveryRequest) bool {
		t.Helper()
		req.Tenant, req.Task = "browser-portal", "run browser.known"
		planner, err := a.planner(req)
		if err != nil {
			t.Fatal(err)
		}
		r, err := a.routeDiscovery(binding, planner, req, false)
		if err != nil {
			t.Fatal(err)
		}
		return r.Exact != nil
	}
	if !route(DiscoveryRequest{}) {
		t.Fatal("the approved capability was not routed")
	}
	if route((TaskRunRequest{}).discovery()) {
		t.Fatal("a task router's discovery was routed by the catalog again")
	}
	for _, provider := range []string{DiscoveryProviderFixture, DiscoveryProviderStreamFixture} {
		if route(DiscoveryRequest{Provider: provider}) {
			t.Fatalf("%s was routed", provider)
		}
	}
	memory := TaskMemoryEntry{Tenant: "browser-portal", Application: "acme-browser", CapabilityID: entry.ID, Revision: entry.Revision, CapabilitySHA256: entry.SHA256}
	if err := a.taskMemory.SetDrifted(memory, true); err != nil {
		t.Fatal(err)
	}
	if route(DiscoveryRequest{}) {
		t.Fatal("a drifted capability was routed")
	}
}

// One sentence that fits two capabilities is the caller's to tell apart.
func TestTaskThatNamesTwoCapabilitiesIsRefused(t *testing.T) {
	a, _, _ := setupBrowserDesktopFixture(t, "Diagnostic")
	known := approvedBalance(t, a)
	raw, err := os.ReadFile(known.Path)
	if err != nil {
		t.Fatal(err)
	}
	twin, err := workflow.Compile([]byte(strings.Replace(string(raw), "browser.known", "browser.twin", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Catalog().Put(twin); err != nil {
		t.Fatal(err)
	}
	req := TaskRunRequest{Tenant: "browser-portal", Task: "Read the known balance"}
	if m, err := a.MatchTask(req, nil); err == nil || !strings.Contains(err.Error(), "capability_id") {
		t.Fatalf("match = %+v, err = %v", m, err)
	}
	req.CapabilityID = "browser.twin"
	if m, err := a.MatchTask(req, nil); err != nil || m == nil || m.CapabilityID != "browser.twin" {
		t.Fatalf("match = %+v, err = %v", m, err)
	}
	// Naming the capability in an order is as exact as its description.
	if m, err := a.MatchTask(TaskRunRequest{Tenant: "browser-portal", Task: "run browser.known"}, nil); err != nil || m == nil || m.Stage != "exact" || m.CapabilityID != "browser.known" {
		t.Fatalf("match = %+v, err = %v", m, err)
	}
}

// With nobody there to approve it, a change is refused on every path before
// anything is dispatched.
func TestUnattendedDiscoveryRefusesAChange(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	r := newLineRun(t, desktop, lineTurns(), nil)
	r.exec.unattended = true
	r.exec.cancel = func() { t.Error("a refused step ended the discovery") }
	const confirm = `{"kind":"press","name":"Confirm creation","rationale":"button","stability":"semantic"}`
	for name, call := range map[string]scriptedCall{
		"step": {"desktop_step", confirm},
		"plan": {"desktop_plan_execute", `{"steps":[` + confirm + `]}`},
	} {
		if res := r.exec.execute(context.Background(), call.name, json.RawMessage(call.arguments)); !res.IsError || !strings.Contains(res.Text, "unattended") {
			t.Errorf("%s: %+v", name, res)
		}
	}
	if len(desktop.acted()) != 0 || r.exec.commits() != 0 || r.exec.stopped() != nil {
		t.Fatalf("acted=%v commits=%d stopped=%v", desktop.acted(), r.exec.commits(), r.exec.stopped())
	}
}

// A plan is checked for risk step by step, like a single step.
func TestRiskCheckCoversEveryStepOfAPlan(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	split := newSplitDecider(nil, answerWith("risk", map[decisionKind]string{decisionRisk: "risky"}))
	r := newLineRun(t, desktop, lineTurns(), split)
	const plan = `{"steps":[{"kind":"extract","name":"Balance","output":"b","output_type":"money","rationale":"r","stability":"semantic"},{"kind":"press","name":"Search","rationale":"r","stability":"semantic"}]}`
	if res := r.exec.execute(context.Background(), "desktop_plan_execute", json.RawMessage(plan)); !res.IsError || !strings.Contains(res.Text, "risk check") {
		t.Fatalf("result = %+v", res)
	}
	if len(desktop.acted()) != 0 {
		t.Fatalf("acted = %v", desktop.acted())
	}
}

// The Gemini key belongs to Google's host. A live endpoint anywhere else needs a
// key set for that host.
func TestVoiceKeyIsBoundToItsHost(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	a, err := New(context.Background(), Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	const google, loopback = "wss://generativelanguage.googleapis.com/ws/x", "ws://127.0.0.1:9/live"
	if _, err := a.voiceCredential(google); err == nil {
		t.Fatal("a missing key was accepted")
	}
	a.credentials.Set("gemini", credentials.NewSecret("synthetic-key-for-google", "test"))
	if s, err := a.voiceCredential(google); err != nil || !s.Present() {
		t.Fatalf("google: %v", err)
	}
	if _, err := a.voiceCredential(loopback); err == nil {
		t.Fatal("Google's key would have been sent to another host")
	}
}
