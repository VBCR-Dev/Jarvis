package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/instant"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// runInstant gives one task to the fast path, with no model behind it.
func runInstant(t *testing.T, desktop *fakeStreamingDesktop, task string, setup func(*lineRun)) (*lineRun, fastPathOutcome, error) {
	t.Helper()
	r := newLineRun(t, desktop, lineTurns(), nil)
	r.exec.mode, r.exec.cancel = computer.ModeDrive, func() {}
	if setup != nil {
		setup(r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b := bus.New()
	unavailable := unavailableProvider{name: "none", err: errors.New("the model was asked")}
	_, fast, err := runDiscoveryTask(ctx, discoveryTask{text: task, model: "none", exec: r.exec, planner: newLinePlanner(unavailable, r.exec, r.exec.clean)}, b, r.log, tools.NewRegistry(b))
	return r, fast, err
}

func windowNode() computer.Node {
	return computer.Node{ID: "n-window", Role: "window", Name: "Jarvis Bank", Enabled: true}
}

// approveNext approves the step that the run holds for a person.
func approveNext(t *testing.T, r *lineRun, kind string) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			r.entry.mu.Lock()
			run, program := r.entry.run, r.entry.program
			r.entry.mu.Unlock()
			if run == nil {
				continue
			}
			if s := run.Snapshot(); s.Phase == workflow.AwaitingApproval {
				_ = run.Send(context.Background(), computer.Control{Kind: kind, Epoch: s.Epoch, ActionID: s.ActionID(program), ObservationID: s.Observation.ID})
				return
			}
		}
	}()
	return done
}

// Keys reach the whole application, so a person approves them; nothing on the
// fast path may approve on its own.
func TestInstantKeyChordWaitsForAPerson(t *testing.T) {
	for _, answer := range []string{"approve", "deny"} {
		desktop := newFakeStreamingDesktop(t, false)
		desktop.nodes = append(desktop.nodes, windowNode())
		var answered <-chan struct{}
		r, fast, err := runInstant(t, desktop, "press ctrl+shift+k", func(r *lineRun) { answered = approveNext(t, r, answer) })
		<-answered
		if answer == "deny" {
			if fast.completed || err == nil || len(desktop.actions) != 0 {
				t.Fatalf("a denied chord: completed=%v err=%v actions=%+v", fast.completed, err, desktop.actions)
			}
			continue
		}
		if err != nil || !fast.completed {
			t.Fatalf("completed=%v err=%v events=%+v", fast.completed, err, fast.events)
		}
		if len(desktop.actions) != 1 || desktop.actions[0].Kind != "key_chord" || desktop.actions[0].Key != "k" || !slices.Equal(desktop.actions[0].Modifiers, []string{"ctrl", "shift"}) || desktop.actions[0].Effect != "change" || desktop.actions[0].ApprovalID == "" {
			t.Fatalf("actions %+v", desktop.actions)
		}
		if !slices.ContainsFunc(r.records, func(rec computer.Record) bool { return rec.Kind == "action_started" && rec.StepKind == "key_chord" }) {
			t.Fatal("the chord was not journaled")
		}
	}
}

func TestInstantKeyChordIsRefusedUnattendedAndInADryRun(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	desktop.nodes = append(desktop.nodes, windowNode())
	if _, fast, err := runInstant(t, desktop, "undo", func(r *lineRun) { r.exec.unattended = true }); fast.completed || err == nil || len(desktop.actions) != 0 {
		t.Fatalf("unattended: %+v, %v", fast, err)
	}
	r, fast, err := runInstant(t, desktop, "undo", func(r *lineRun) { r.exec.mode = computer.ModeDryRun })
	if err != nil || !fast.completed || len(desktop.actions) != 0 {
		t.Fatalf("dry run: %+v, %v", fast, err)
	}
	if _, steps := r.exec.trace(); len(steps) != 1 || steps[0].Kind != "key_chord" || steps[0].Effect != "change" {
		t.Fatalf("planned %+v", steps)
	}
}

func TestInstantScrollRepeats(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	var repeat instant.RepeatState
	remember := func(r *lineRun) { r.exec.repeat = &repeat }
	for i, tc := range []struct {
		task string
		want int32
	}{{"scroll down in Search", 5}, {"again", 5}, {"a little more", 2}, {"another page", 12}, {"scroll up 3 in Search", -3}, {"again", -3}} {
		if _, fast, err := runInstant(t, desktop, tc.task, remember); err != nil || !fast.completed {
			t.Fatalf("%q: %+v, %v", tc.task, fast, err)
		}
		if got := desktop.actions[i]; got.Kind != "scroll" || got.TargetID != "n-search" || got.ScrollY == nil || *got.ScrollY != tc.want {
			t.Fatalf("%q did %+v", tc.task, got)
		}
	}
	// Nothing was scrolled in this window, so the phrase means nothing.
	if _, fast, err := runInstant(t, desktop, "again", nil); fast.completed || err == nil {
		t.Fatalf("%+v, %v", fast, err)
	}
}

func TestInstantCommandsThatStayWithThePlanner(t *testing.T) {
	bank := &computer.Observation{Complete: true, Surface: computer.OSWindowSurface(computer.Window{Title: "Jarvis Bank — North Cooperative", ProcessIdentity: "jarvis-bank"}), Nodes: []computer.Node{
		windowNode(),
		{ID: "a", Role: "tab", Name: "Search", Enabled: true},
		{ID: "b", Role: "button", Name: "Search", Enabled: true},
		{ID: "c", Role: "text_field", Name: "Member ID", Enabled: true, Editable: true},
	}}
	policy, profile := testBankPolicy(), testBankBinding(t).Profile
	policy.PermittedStepKinds = append(policy.PermittedStepKinds, "key_chord")
	for task, reason := range map[string]string{
		"find":                 "browser_only_shortcut",
		"forward":              "browser_only_shortcut",
		"reload":               "browser_only_shortcut",
		"new tab":              "browser_only_shortcut",
		"open Safari":          "open_needs_planner",
		`type "hello"`:         "literal_text_needs_input",
		"again":                "nothing_to_repeat",
		"click 4000 4000":      "no_control_at_point",
		"page down":            "scroll_requires_target",
		"press the Search tab": "policy_unattended_change_denied",
		"scroll left":          "grammar_no_match",
	} {
		if _, audit, ok := matchInstantCommand(task, bank, profile, policy, nil); ok || audit.DeclineReason != reason {
			t.Errorf("%q: ok=%v reason=%q, want %q", task, ok, audit.DeclineReason, reason)
		}
	}
	if match, audit, ok := matchInstantCommand("press the Search button", bank, profile, policy, nil); !ok || match.Role != "button" || match.Effect != "read" {
		t.Errorf("%+v %+v", match, audit)
	}
	browser := *bank
	browser.Surface.ProcessIdentity = "/usr/bin/firefox"
	if match, audit, ok := matchInstantCommand("reload", &browser, profile, policy, nil); !ok || match.StepArgs.Key != "r" || match.Effect != "change" {
		t.Errorf("%+v %+v", match, audit)
	}
	// A policy that does not permit chords refuses every one.
	if _, audit, ok := matchInstantCommand("zoom in", bank, profile, testBankPolicy(), nil); ok || audit.DeclineReason != "policy_step_kind_denied" {
		t.Errorf("%+v", audit)
	}
}

// A reviewed control that is not on the screen yet is waited for.
func TestInstantPressWaitsForItsControl(t *testing.T) {
	desktop := newFakeStreamingDesktop(t, false)
	desktop.nodes[1].Enabled = false
	timer := time.AfterFunc(400*time.Millisecond, func() {
		desktop.mu.Lock()
		desktop.nodes[1].Enabled = true
		desktop.mu.Unlock()
	})
	defer timer.Stop()
	if _, fast, err := runInstant(t, desktop, "press Search", nil); err != nil || !fast.completed || len(desktop.actions) != 1 {
		t.Fatalf("%+v, %v", fast, err)
	}
}

func TestTheBankPolicyPermitsChordsOnlyAsChanges(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "policies", "jarvis-bank.json"))
	if err != nil {
		t.Fatal(err)
	}
	var policy PolicyDocument
	if err := errors.Join(workflow.DecodeStrict(raw, &policy), policy.validate()); err != nil {
		t.Fatal(err)
	}
	if !policy.AllowsStepKind("key_chord") {
		t.Fatal("the bank policy does not permit key_chord")
	}
	binding := testBankBinding(t)
	binding.Policy.PermittedStepKinds = append(slices.Clone(binding.Policy.PermittedStepKinds), "key_chord")
	args := discoveryStepArgs{Kind: "key_chord", Name: "Search", Rationale: "r", Key: "enter"}
	compiled, err := compileDiscoveryPlan(binding, nil, []discoveryStepArgs{args}, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if compiled.Steps[0].Effect != "change" || validateProgram(compiled.Program, binding.Profile, binding.Policy, false) != nil {
		t.Fatalf("%+v", compiled.Steps[0])
	}
	raw = []byte(strings.Replace(string(compiled.Program.Bytes()), `"effect":"change"`, `"effect":"read"`, 1))
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = validateProgram(p, binding.Profile, binding.Policy, false); err == nil || !strings.Contains(err.Error(), "key chord") {
		t.Fatalf("a chord passed as a read: %v", err)
	}
	// A planner has no step for one.
	var sent discoveryStepArgs
	if err := workflow.DecodeStrict([]byte(`{"kind":"key_chord","name":"Search","key":"enter"}`), &sent); err == nil {
		t.Fatal("a planner can send a key")
	}
}

func TestHumanActFindsOneControl(t *testing.T) {
	press := []string{"press"}
	nodes := []computer.Node{
		{ID: "tab", Role: "tab", Name: "Approve", Enabled: true, Actions: press},
		{ID: "btn", Role: "button", Name: "Approve", Enabled: true, Actions: press},
		{ID: "esc", Role: "button", Name: "Escape", Enabled: true, Actions: press},
		{ID: "off", Role: "button", Name: "Submit", Actions: press},
		{ID: "label", Role: "static_text", Name: "Passcode", Enabled: true},
		{ID: "pass", Role: "text_field", Name: "Passcode", Enabled: true, Editable: true, Actions: []string{"set_value"}},
		{ID: "odd", Role: "button", Name: "Save tab", Enabled: true, Actions: press},
	}
	for spec, want := range map[string]string{
		"press Approve button":        "btn",
		"press the Approve tab":       "tab",
		"press Escape":                "esc",
		"press save tab":              "odd",
		"set_value Passcode BRANCH-7": "pass",
		"press Approve":               "!2 controls",
		"press Submit":                "!disabled",
		"press Nothing":               "!no control",
		"press ctrl+z":                "!no control",
		"next tab":                    "!keyboard",
		"scroll down":                 "!keyboard",
		"again":                       "!keyboard",
		"open Safari":                 "!unsupported",
	} {
		act, err := parseHumanAct(spec)
		var node computer.Node
		if err == nil {
			node, err = act.target(nodes)
		}
		if refusal, refused := strings.CutPrefix(want, "!"); refused {
			if err == nil || !strings.Contains(err.Error(), refusal) {
				t.Errorf("%q: %v, want %q", spec, err, refusal)
			}
		} else if err != nil || node.ID != want {
			t.Errorf("%q: %q, %v", spec, node.ID, err)
		}
	}
}

func TestAPlainCommandNeedsNoModelKey(t *testing.T) {
	a := &App{}
	policy := testBankPolicy()
	for task, want := range map[string]bool{"press Search": true, "again": true, "undo": true, "Find the balance": false, "open Safari": false} {
		if got := a.mayRunInstantly(DiscoveryRequest{Task: task}, policy); got != want {
			t.Errorf("%q: %v", task, got)
		}
	}
	if a.mayRunInstantly(DiscoveryRequest{Task: "press Search", ContractPath: "c.json"}, policy) {
		t.Error("a contract needs the planner")
	}
	if _, err := (unavailableProvider{err: errors.New("no key")}).Stream(context.Background(), llm.Request{}); err == nil {
		t.Error("an unavailable model answered")
	}
}
