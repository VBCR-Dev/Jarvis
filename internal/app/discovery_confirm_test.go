package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestReadbackVerdictsNeedAnEffect(t *testing.T) {
	text := func(kind, value string) workflow.Step {
		return workflow.Step{ID: "s", Kind: kind, Effect: "read", Input: workflow.Ref{Source: "literal", Literal: workflow.Value{Type: "string", Text: value}}}
	}
	press := workflow.Step{ID: "s", Kind: "press", Effect: "read"}
	change := workflow.Step{ID: "s", Kind: "press", Effect: "change"}
	for name, tc := range map[string]struct {
		step   workflow.Step
		rb     computer.ActionReadback
		status string
	}{
		"focused all along":         {press, computer.ActionReadback{Observed: true, Focused: true}, readbackNoEffect},
		"a menu open all along":     {press, computer.ActionReadback{Observed: true, ActiveMenuLayer: true}, readbackNoEffect},
		"moved the focus":           {press, computer.ActionReadback{Observed: true, Changed: true, Focused: true}, readbackVerified},
		"stuck, the rest moved":     {press, computer.ActionReadback{Observed: true, Changed: true, PreviousToggleState: strPtr("off"), ToggleState: strPtr("off")}, readbackUnverified},
		"change not observed":       {change, computer.ActionReadback{}, readbackUnverified},
		"change stuck":              {change, computer.ActionReadback{Observed: true, Changed: true, PreviousToggleState: strPtr("off"), ToggleState: strPtr("off")}, readbackUnverified},
		"press not observed":        {press, computer.ActionReadback{}, readbackMismatch},
		"typed":                     {text("type_text", "42"), computer.ActionReadback{Observed: true, PreviousValue: strPtr("M-"), TargetValue: strPtr("M-42")}, readbackVerified},
		"typed over a selection":    {text("type_text", "42"), computer.ActionReadback{Observed: true, PreviousValue: strPtr("42 42"), TargetValue: strPtr("42")}, readbackVerified},
		"typed, was there before":   {text("type_text", "42"), computer.ActionReadback{Observed: true, PreviousValue: strPtr("M-42"), TargetValue: strPtr("M-42")}, readbackNoEffect},
		"typed, exactly as before":  {text("type_text", "42"), computer.ActionReadback{Observed: true, Changed: true, PreviousValue: strPtr("42"), TargetValue: strPtr("42")}, readbackUnverified},
		"typed, before not known":   {text("type_text", "42"), computer.ActionReadback{Observed: true, TargetValue: strPtr("M-42")}, readbackUnverified},
		"typed nothing":             {text("type_text", ""), computer.ActionReadback{Observed: true, TargetValue: strPtr("M-42")}, readbackUnverified},
		"typed, not in the field":   {text("type_text", "42"), computer.ActionReadback{Observed: true, TargetValue: strPtr("M-")}, readbackMismatch},
		"set to what it was":        {text("set_value", "42"), computer.ActionReadback{Observed: true, PreviousValue: strPtr("42"), TargetValue: strPtr("42")}, readbackVerified},
		"set empty, field is empty": {text("set_value", ""), computer.ActionReadback{Observed: true, TargetValue: strPtr("")}, readbackVerified},
		"set empty, field is not":   {text("set_value", ""), computer.ActionReadback{Observed: true, TargetValue: strPtr("7")}, readbackMismatch},
	} {
		v := evaluateReadback(tc.step, workflow.Selector{Role: "x", Name: "Control"}, nil, nil, computer.PrivacyPolicy{}, &computer.Receipt{Readback: &tc.rb})
		if v.Status != tc.status || v.Passed != (tc.status == readbackVerified || tc.status == readbackUnverified) {
			t.Errorf("%s: %+v, want %s", name, v, tc.status)
		}
		if tc.step.Effect == "change" && !strings.Contains(v.Reason, "do not repeat it") {
			t.Errorf("%s: %q invites a repeat", name, v.Reason)
		}
	}
}

// A change that showed no effect is no proof, until the last screen shows one.
func TestDoneProofOfAnUnseenChange(t *testing.T) {
	screen := func(id string, nodes ...computer.Node) *computer.Observation {
		return &computer.Observation{ID: id, Surface: computer.Surface{Title: "Bank"}, Nodes: nodes}
	}
	toggle := func(state string) computer.Node {
		return computer.Node{ID: "a", Role: "switch", Name: "Alerts", ToggleState: &state}
	}
	clock := func(at string) computer.Node { return computer.Node{ID: "c", Role: "text", Name: at} }
	change := workflow.Step{ID: "s", Kind: "press", Effect: "change"}
	target := workflow.Selector{Role: "switch", Name: "Alerts"}
	before := screen("before", toggle("off"), clock("9:00"))
	judge := func(rb *computer.ActionReadback, final *computer.Observation) DoneProofVerdict {
		v := evaluateReadback(change, target, nil, nil, computer.PrivacyPolicy{}, &computer.Receipt{Readback: rb})
		v.before = AXElementFingerprint(before.Nodes)
		return verifyDoneProof(doneProofInput{FinalObservation: final, Readbacks: []ReadbackVerdict{v}})
	}
	still := &computer.ActionReadback{Observed: true, WaitedMillis: 800}
	stuck := &computer.ActionReadback{Observed: true, PreviousToggleState: strPtr("off"), ToggleState: strPtr("off")}
	for name, tc := range map[string]struct {
		rb     *computer.ActionReadback
		final  *computer.Observation
		status string
	}{
		"still nothing":                  {still, screen("final", toggle("off"), clock("9:00")), "rejected"},
		"seen later":                     {still, screen("final", toggle("on"), clock("9:00")), "verified"},
		"stuck, though the clock moved":  {stuck, screen("final", toggle("off"), clock("9:01")), "rejected"},
		"stuck at first":                 {stuck, screen("final", toggle("on"), clock("9:00")), "verified"},
		"a broker that reads nothing":    {nil, screen("final", toggle("on"), clock("9:00")), "unverified"},
		"not observed and nothing moved": {&computer.ActionReadback{}, screen("final", toggle("off"), clock("9:00")), "rejected"},
	} {
		if v := judge(tc.rb, tc.final); v.Status != tc.status || v.Passed != (tc.status != "rejected") {
			t.Errorf("%s: %+v, want %s", name, v, tc.status)
		}
	}
}

// Two controls can share a label. Setting one right says nothing of the other.
func TestDoneProofKeepsControlsWithOneLabelApart(t *testing.T) {
	left, right := "left", "right"
	nodes := []computer.Node{
		{ID: "l", Role: "group", Name: "Payer"}, {ID: "r", Role: "group", Name: "Payee"},
		{ID: "1", Role: "text_field", Name: "Amount", Parent: strPtr("l")}, {ID: "2", Role: "text_field", Name: "Amount", Parent: strPtr("r")},
	}
	wrong := ReadbackVerdict{StepID: left, Target: "Amount", Status: readbackMismatch, control: controlIdentity(nodes, "1")}
	fixed := ReadbackVerdict{StepID: right, Target: "Amount", Status: readbackVerified, Passed: true, control: controlIdentity(nodes, "2")}
	final := &computer.Observation{ID: "final"}
	if v := verifyDoneProof(doneProofInput{FinalObservation: final, Readbacks: []ReadbackVerdict{wrong, fixed}}); v.Passed {
		t.Fatalf("another control's verdict covered a wrong one: %+v", v)
	}
	fixed.control = wrong.control
	if v := verifyDoneProof(doneProofInput{FinalObservation: final, Readbacks: []ReadbackVerdict{wrong, fixed}}); !v.Passed {
		t.Fatalf("a control set right is right: %+v", v)
	}
}

func TestDoneProofComparesQueryAndFragment(t *testing.T) {
	for name, tc := range map[string]struct {
		task, shown string
		want        bool
	}{
		"same":              {"Open https://example.com/a?id=7#top", "https://example.com/a?id=7#top", true},
		"more parameters":   {"Open https://example.com/a?id=7", "https://example.com/a?utm=x&id=7", true},
		"another parameter": {"Open https://example.com/a?id=7", "https://example.com/a?id=sekrit", false},
		"no query":          {"Open https://example.com/a?id=7", "https://example.com/a", false},
		"another fragment":  {"Open https://example.com/a#top", "https://example.com/a#sekrit", false},
	} {
		v := verifyDoneProof(doneProofInput{Task: tc.task, FinalObservation: &computer.Observation{ID: "final", Surface: computer.Surface{URL: tc.shown}}})
		if said := strings.Join(v.Failures, ""); v.Passed != tc.want || strings.Contains(said, "sekrit") || (!tc.want && !strings.Contains(said, "query or fragment")) {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// The screen may move on after the last step, so the proof takes its own look.
func TestDoneProofLooksAgain(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	r := newLineRun(t, desktop, lineTurns(), nil)
	ctx := context.Background()
	if res := r.exec.execute(ctx, "desktop_step", json.RawMessage(readBalanceStep)); res.IsError {
		t.Fatal(res.message())
	}
	desktop.mu.Lock()
	desktop.nodes = append(desktop.nodes, computer.Node{ID: "menu", Role: "popup_menu", Name: "Late", Enabled: true})
	desktop.mu.Unlock()
	if res := r.exec.execute(ctx, "capability_publish", json.RawMessage(publishBalance)); !res.IsError || !strings.Contains(res.Text, "Late") {
		t.Fatalf("published on an old screen: %s", res.Text)
	}
}

// The model is told about a step that nothing shows. In its timing a person's
// wait is no dispatch time, and one answer is one inference.
func TestUnprovenStepReachesTheModelAndClocksCountOnce(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	desktop.readback = func(computer.Action) *computer.ActionReadback {
		return &computer.ActionReadback{Observed: true, Changed: false, WaitedMillis: 1}
	}
	r := newLineRun(t, desktop, lineTurns(), nil)
	r.exec.clocks = &discoveryClocks{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.exec.cancel = cancel
	asked := time.Now()
	r.exec.clocks.noteRequest(asked.Add(-300 * time.Millisecond))
	const wait = 250 * time.Millisecond
	go func() {
		for ctx.Err() == nil {
			r.entry.mu.Lock()
			run := r.entry.run
			r.entry.mu.Unlock()
			if run != nil {
				if s := run.Snapshot(); s.Phase == workflow.AwaitingApproval {
					time.Sleep(wait)
					_ = run.Send(ctx, computer.Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.RunID + ":" + "step_01", ObservationID: s.Observation.ID})
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	res := r.exec.execute(ctx, "desktop_step", json.RawMessage(`{"kind":"press","name":"Confirm creation","rationale":"r","stability":"semantic"}`))
	if raw, _ := json.Marshal(res.Content); res.IsError || !strings.Contains(string(raw), "nothing shows that it took effect") || !strings.Contains(string(raw), "do not repeat it") {
		t.Fatalf("the model was not told: %v %s", res.IsError, res.message())
	}
	first := r.entry.view.DiscoveryProgress.Clocks
	if first.InferenceMS < 300 || first.Last.DispatchMS >= wait.Milliseconds() || first.Last.TotalMS < wait.Milliseconds() {
		t.Fatalf("clocks after one step: %+v", first)
	}
	// Two more steps of the same answer. They take as long as the machine needs,
	// so the last one is held to the time that passed, which leaves out the wait.
	began := time.Now()
	for _, output := range []string{`"output":"balance"`, `"output":"again"`} {
		if res := r.exec.execute(ctx, "desktop_step", json.RawMessage(strings.Replace(readBalanceStep, `"output":"balance"`, output, 1))); res.IsError {
			t.Fatal(res.message())
		}
	}
	last := r.entry.view.DiscoveryProgress.Clocks
	if passed := time.Since(began).Milliseconds(); last.InferenceMS != first.InferenceMS || last.Last.TotalMS > passed || last.Last.TransportMS > passed {
		t.Fatalf("one answer was counted again: %+v then %+v in %d ms", first, last, passed)
	}
	// Nothing on the screen changed, so it is no proof.
	if res := r.exec.execute(ctx, "capability_publish", json.RawMessage(publishBalance)); !res.IsError || !strings.Contains(res.Text, "do not repeat it") {
		t.Fatalf("an unseen change was published: %s", res.message())
	}
	// The same change, once the screen shows something for it.
	done := "Created"
	desktop.mu.Lock()
	desktop.nodes[4].Value = &done
	desktop.mu.Unlock()
	if res := r.exec.execute(ctx, "capability_publish", json.RawMessage(publishBalance)); res.IsError {
		t.Fatalf("a change the screen shows was refused: %s", res.message())
	}
}

func TestDryRunPlansOneInstantCommandAndNeedsAPlan(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	r, fast, err := runInstant(t, desktop, "click Search", func(r *lineRun) { r.exec.mode = computer.ModeDryRun })
	if err != nil || !fast.completed || fast.hits != 0 || len(fast.events) != 1 || fast.events[0].Executed || !fast.events[0].Planned || len(desktop.acted()) != 0 {
		t.Fatalf("%+v, %v", fast, err)
	}
	raw, err := os.ReadFile(filepath.Join(r.entry.view.EvidenceDir, plannedCapabilityFile))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := workflow.Compile(raw); err != nil || len(p.Capability().Steps) != 2 || p.Capability().Steps[0].Kind != "click" {
		t.Fatalf("plan %s: %v", raw, err)
	}
	if !r.exec.isSettled() {
		t.Fatal("the plan was not noted")
	}

	a, _, root := setupBrowserDesktopFixture(t, "Diagnostic")
	id, err := a.Discover(DiscoveryRequest{Tenant: "browser-portal", Task: "Find the balance", PID: 1, Provider: DiscoveryProviderFixture,
		Fixture: writeTranscript(t, root, scriptedCall{"desktop_step", readBalanceStep})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if view, err := a.Wait(ctx, id); err != nil || view.State.Phase == workflow.Completed || !strings.Contains(view.Error, "without a plan") {
		t.Fatalf("a dry run with no plan: phase=%s error=%q (%v)", view.State.Phase, view.Error, err)
	}
}

// A step that reached the application counts as sent although it is not kept,
// and its refusal says why.
func TestSessionCountsAStepThatDidNothing(t *testing.T) {
	t.Setenv("JARVIS_DIAGNOSTIC_ACT_NO_EFFECT", "1")
	a := diagnosticDiscoveryApp(t, "Diagnostic bank")
	ctx := context.Background()
	req := sessionRequest()
	req.Mode = computer.ModeBackground
	view := openTestSession(t, a, req)
	if _, err := a.StepSession(ctx, SessionStepRequest{SessionID: view.SessionID, Kind: "plan", Epoch: view.Epoch, Step: pressSearch()}); err != nil {
		t.Fatal(err)
	}
	res := settle(t, a, view.SessionID)
	if !strings.Contains(res.Session.LastError, "changed nothing") || res.Session.DispatchedCount != 1 {
		t.Fatalf("%+v", res.Session)
	}
	if _, err := a.CloseSession(ctx, SessionCloseRequest{SessionID: view.SessionID}); err != nil {
		t.Fatal(err)
	}
	settle(t, a, view.SessionID)
	if _, err := os.Stat(filepath.Join(res.Session.EvidenceDir, "mode.json")); !os.IsNotExist(err) {
		t.Fatalf("a session that sent input is marked as one that did not: %v", err)
	}
}
