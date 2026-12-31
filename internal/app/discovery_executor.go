package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

// discoverySettleWait bounds how long a step waits for a pushed accessibility
// change before it captures. Only a desktop that pushes updates waits at all.
const discoverySettleWait = 150 * time.Millisecond

// discoveryStepCapability names the one-step program each discovery step runs
// as. It is never published.
const discoveryStepCapability = "discovery_step"

// discoveryExecutor runs the three discovery tools. Tool calls, streamed line
// commands and the no-model fast path all go through it, so every desktop step
// takes the same route: a compiled one-step program under computer.StartRun,
// whose run controller holds a change step for a human.
type discoveryExecutor struct {
	desktop     computer.Desktop
	session     computer.Session
	privacy     computer.PrivacyPolicy
	application string
	task        string
	params      []workflow.Parameter
	inputs      map[string]workflow.Value
	clean       func(string) string
	entry       *runEntry
	cancel      context.CancelFunc
	record      func(computer.Record) error
	lastAction  func() string
	persist     func(Reconciliation) error
	publish     func(workflow.Capability) ([]byte, error)
	splitter    *splitDecider
	frameGate   *lumaFrameGate
	wakeup      *AXWakeup
	axPushed    bool

	// mu serializes tool execution; it is held while a step waits for a human.
	mu        sync.Mutex
	targets   map[string]workflow.Selector
	steps     []workflow.Step
	actions   int
	committed int
	published bool
	last      *computer.Observation
	stopErr   error
}

// discoveryToolResult is one executed tool plus what a caller streaming several
// commands needs to know before it runs the next one.
type discoveryToolResult struct {
	tools.Result
	// Replan is set when the split decider reports that the remaining planned
	// commands no longer fit the screen. It is advice and never an approval.
	Replan bool
}

func toolError(format string, args ...any) discoveryToolResult {
	return discoveryToolResult{Result: tools.Result{Text: fmt.Sprintf(format, args...), IsError: true}}
}

// startAXWakeup subscribes to pushed accessibility updates when the desktop
// offers them. The pinned computer.Client does not, so production captures use
// the bounded retry wait.
func (x *discoveryExecutor) startAXWakeup(ctx context.Context) {
	x.wakeup = NewAXWakeup()
	x.axPushed = AttachAXSource(ctx, x.desktop, x.privacy, x.wakeup)
}

// execute runs one named tool. Unknown names are refused.
func (x *discoveryExecutor) execute(ctx context.Context, name string, arguments json.RawMessage) discoveryToolResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch name {
	case "desktop_observe":
		o, err := x.capture(ctx)
		if err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		res, _ := formatDiscoveryObservationResult(o, x.frameGate)
		return discoveryToolResult{Result: res}
	case "desktop_step":
		var args discoveryStepArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.step(ctx, args)
	case "capability_publish":
		var args discoveryPublishArgs
		if err := workflow.DecodeStrict(arguments, &args); err != nil {
			return toolError("%s", x.clean(err.Error()))
		}
		return x.publishCapability(args)
	default:
		return toolError("unsupported discovery tool %q", name)
	}
}

func (x *discoveryExecutor) runStep(ctx context.Context, args discoveryStepArgs) discoveryToolResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.step(ctx, args)
}

// commits counts the steps started and the capability published. A model
// response that changed it must never be requested again.
func (x *discoveryExecutor) commits() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.committed
}

func (x *discoveryExecutor) isPublished() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.published
}

// stopped is the failure of an executed step that ended the discovery.
func (x *discoveryExecutor) stopped() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stopErr
}

func (x *discoveryExecutor) lastObservation() *computer.Observation {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.last
}

func (x *discoveryExecutor) observe(ctx context.Context) (computer.Observation, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.capture(ctx)
}

func (x *discoveryExecutor) capture(ctx context.Context) (computer.Observation, error) {
	o, err := observeWithAXWakeup(ctx, x.desktop, x.session, x.privacy, x.wakeup)
	if err != nil {
		return computer.Observation{}, err
	}
	x.last = &o
	x.entry.mu.Lock()
	x.entry.view.Observation = &o
	x.entry.mu.Unlock()
	if err := x.record(computer.Record{Kind: "observation", Stage: "discovery_capture", Epoch: x.session.Epoch, Actor: "discovery", Observation: &o}); err != nil {
		return computer.Observation{}, err
	}
	return o, nil
}

func (x *discoveryExecutor) progress(fn func(*DiscoveryProgress)) {
	x.entry.mu.Lock()
	if p := x.entry.view.DiscoveryProgress; p != nil {
		fn(p)
		p.ElapsedMS = max(time.Since(x.entry.startedAt).Milliseconds(), 0)
	}
	x.entry.mu.Unlock()
}

func (x *discoveryExecutor) step(ctx context.Context, args discoveryStepArgs) discoveryToolResult {
	if x.published {
		return toolError("capability already frozen")
	}
	if x.stopErr != nil {
		return toolError("%s", x.stopErr)
	}
	if x.actions >= discoveryMaxActions {
		return toolError("%d action limit reached", discoveryMaxActions)
	}
	x.actions++
	x.progress(func(p *DiscoveryProgress) { p.DesktopActions = x.actions })
	ladder, err := discoveryTargetSelector(args)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	target := ""
	if args.Kind != "conclude" {
		target = fmt.Sprintf("target_%02d", x.actions)
	}
	step, err := discoveryStepFromArgs(fmt.Sprintf("step_%02d", x.actions), target, args, x.inputs)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	if args.Kind == "conclude" {
		x.steps = append(x.steps, step)
		x.committed++
		return discoveryToolResult{Result: tools.Result{Text: "recorded conclude " + args.Outcome}}
	}
	currentTargets := map[string]workflow.Selector{target: discoveryMicroTarget(ladder), "checkpoint_status": {Role: "text_field", Name: "Status"}}
	currentSteps := []workflow.Step{step}
	if args.Kind != "extract" && args.Kind != "wait" && args.Kind != "branch" {
		currentSteps = append(currentSteps, workflow.Step{ID: "checkpoint", Kind: "extract", Target: "checkpoint_status", Effect: "read", Output: "checkpoint_status", OutputType: "string"})
	}
	capability := workflow.Capability{SchemaVersion: 1, ID: discoveryStepCapability, Revision: fmt.Sprint(x.actions), Application: x.application, Description: "Scoped discovery activity", Parameters: x.params, Targets: currentTargets, Steps: currentSteps, Limits: workflow.DefaultLimits()}
	raw, err := json.Marshal(capability)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	program, err := workflow.Compile(raw)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	if reason, risky := x.checkRisk(ctx, step, args); risky {
		return toolError("%s", reason)
	}
	before := ""
	if x.last != nil {
		before = AXElementFingerprint(x.last.Nodes)
	}
	run, err := computer.StartRun(ctx, computer.RunOptions{Program: program, Inputs: x.inputs, Desktop: x.desktop, Session: x.session, Privacy: x.privacy, OnRecord: x.record})
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	x.committed++
	x.entry.mu.Lock()
	x.entry.run = run
	x.entry.program = program
	x.entry.view.ProgramGeneration = uint64(x.actions)
	x.entry.view.Capability = capability
	x.entry.mu.Unlock()
	result, err := run.Wait(context.Background())
	x.entry.mu.Lock()
	x.entry.view.State = result.State
	x.entry.session.Epoch = result.State.Epoch
	x.entry.run = nil
	x.entry.mu.Unlock()
	x.session.Epoch = result.State.Epoch
	if result.State.Phase == workflow.Unknown {
		if recErr := x.reconcile(ctx, result.State); recErr != nil {
			err = errors.Join(err, recErr)
		}
	}
	if stopErr := stopDiscoveryAfterStep(x.cancel, result, err); stopErr != nil {
		x.stopErr = errors.New(x.clean(stopErr.Error()))
		return toolError("%s", x.stopErr)
	}
	x.targets[target] = ladder
	x.steps = append(x.steps, step)
	if x.axPushed {
		waitCtx, stop := context.WithTimeout(ctx, discoverySettleWait)
		_, _, _ = x.wakeup.WaitForChange(waitCtx, before, nil)
		stop()
	}
	o, err := x.capture(ctx)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	res, _ := formatDiscoveryObservationResult(o, x.frameGate)
	out := discoveryToolResult{Result: res}
	x.verifyStep(ctx, step, args, &o, &out)
	return out
}

func (x *discoveryExecutor) reconcile(ctx context.Context, state workflow.State) error {
	return reconcileUnknownOutcome(ctx, reconciliationRequest{
		observer: x.desktop,
		session:  x.session,
		privacy:  x.privacy,
		state:    state,
		actionID: x.lastAction(),
		onRecord: x.record,
		persist:  x.persist,
		entry:    x.entry,
		failFast: false,
	})
}

// checkRisk asks the split decider about a step that would act without a human.
// It can only refuse: a safe, missing or failed answer leaves the step to the
// compiled policy, the broker and, for a change, the run controller.
func (x *discoveryExecutor) checkRisk(ctx context.Context, step workflow.Step, args discoveryStepArgs) (string, bool) {
	if x.splitter == nil || step.Effect == "change" {
		return "", false
	}
	switch step.Kind {
	case "press", "click", "set_value":
	default:
		return "", false
	}
	verdicts := x.splitter.ask(ctx, x.clean(x.task), []splitQuestion{{
		Kind:        decisionRisk,
		Prompt:      fmt.Sprintf("Is this planned %s of %.128q risky or destructive for the task?", step.Kind, x.clean(args.Name)),
		Observation: x.last,
	}})
	if verdicts[0].is("risky") {
		return "a risk check flagged this step, so it was not dispatched; observe again and choose another control", true
	}
	return "", false
}

// verifyStep attaches the split decider's readings of the screen after a step.
func (x *discoveryExecutor) verifyStep(ctx context.Context, step workflow.Step, args discoveryStepArgs, o *computer.Observation, out *discoveryToolResult) {
	if x.splitter == nil || out.IsError {
		return
	}
	name := x.clean(args.Name)
	verdicts := x.splitter.ask(ctx, x.clean(x.task), []splitQuestion{
		{Kind: decisionStepDone, Prompt: fmt.Sprintf("Did the %s of %.128q take effect on the screen?", step.Kind, name), Observation: o},
		{Kind: decisionNeedsReplan, Prompt: fmt.Sprintf("After the %s of %.128q, does an unexpected dialog or error require a new plan?", step.Kind, name), Observation: o},
	})
	var advice []string
	if verdicts[0].Decided {
		advice = append(advice, "step_done="+verdicts[0].Value)
	}
	if verdicts[1].Decided {
		advice = append(advice, "needs_replan="+verdicts[1].Value)
	}
	out.Replan = verdicts[1].is("replan")
	if len(advice) > 0 {
		out.appendText("Advisory check, not evidence: " + strings.Join(advice, ", "))
	}
}

func (x *discoveryExecutor) publishCapability(args discoveryPublishArgs) discoveryToolResult {
	if x.published {
		return toolError("capability already frozen")
	}
	capability, err := assemblePublishedCapability(x.application, args, x.params, x.targets, x.steps)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	data, err := x.publish(capability)
	if err != nil {
		return toolError("%s", x.clean(err.Error()))
	}
	x.published = true
	x.committed++
	x.entry.mu.Lock()
	x.entry.view.Capability = capability
	x.entry.mu.Unlock()
	return discoveryToolResult{Result: tools.Result{Text: string(data)}}
}

// dropAfterCommit ends a discovery whose model stream failed after one of its
// commands had run. The rest of that response is lost and asking again could
// repeat the commands, so the outcome is unknown and only observed.
func (x *discoveryExecutor) dropAfterCommit(ctx context.Context, reason string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	observationID := ""
	if x.last != nil {
		observationID = x.last.ID
	}
	state := workflow.State{
		RunID:       x.session.RunID,
		SessionID:   x.session.ID,
		Epoch:       x.session.Epoch,
		Phase:       workflow.Unknown,
		Reason:      reason,
		Observation: workflow.Observation{ID: observationID},
	}
	x.entry.mu.Lock()
	x.entry.view.State = state
	x.entry.mu.Unlock()
	x.stopErr = errors.New(reason)
	recErr := x.record(computer.Record{Kind: "warning", Stage: "stream_drop_post_ack", ActionID: x.lastAction(), Actor: "discovery", Epoch: x.session.Epoch, Reason: reason})
	return errors.Join(recErr, x.reconcile(ctx, state))
}

// writePublishedCapability freezes a capability in the catalog and in the run's
// evidence.
func writePublishedCapability(a *App, evidenceDir string, capability workflow.Capability) (catalog.Entry, error) {
	raw, err := json.MarshalIndent(capability, "", "  ")
	if err != nil {
		return catalog.Entry{}, err
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		return catalog.Entry{}, err
	}
	entry, err := a.Catalog().Put(p)
	if err != nil {
		return catalog.Entry{}, err
	}
	if err = writeAtomic(filepath.Join(evidenceDir, "discovered-capability.json"), p.Bytes()); err != nil {
		return catalog.Entry{}, err
	}
	return entry, nil
}

// trace is a private copy of the steps that ran and the controls they used.
func (x *discoveryExecutor) trace() (map[string]workflow.Selector, []workflow.Step) {
	x.mu.Lock()
	defer x.mu.Unlock()
	targets := make(map[string]workflow.Selector, len(x.targets))
	for name, selector := range x.targets {
		targets[name] = selector.Clone()
	}
	return targets, append([]workflow.Step(nil), x.steps...)
}

func (r *discoveryToolResult) appendText(text string) {
	if len(r.Content) > 0 {
		r.Content = append(r.Content, llm.TextBlock{Text: text})
		return
	}
	r.Text += "\n" + text
}
