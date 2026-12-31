package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type discoveryPlanArgs struct {
	Steps []discoveryStepArgs `json:"steps"`
}

const desktopPlanExecuteSchema = `{"type":"object","properties":{"steps":{"type":"array","minItems":1,"maxItems":40,"items":` + desktopStepSchema + `}},"required":["steps"],"additionalProperties":false}`

type compiledDiscoveryPlan struct {
	Capability   workflow.Capability
	Program      *workflow.Program
	Targets      map[string]workflow.Selector
	Steps        []workflow.Step
	ConcludeOnly bool
	ActionCount  int
}

// compileDiscoveryPlan compiles one or more typed discovery steps into a single
// workflow.Program. It enforces plan-boundary checkpoints around mutating
// actions (Effect == "change") so no uncheckpointed UI mutation can follow a
// mutating action in the same pass.
func compileDiscoveryPlan(
	application string,
	params []workflow.Parameter,
	planSteps []discoveryStepArgs,
	inputs map[string]workflow.Value,
	startAction int,
) (compiledDiscoveryPlan, error) {
	if len(planSteps) == 0 {
		return compiledDiscoveryPlan{}, errors.New("desktop_plan_execute requires at least one step")
	}
	if startAction+len(planSteps) > discoveryMaxActions {
		return compiledDiscoveryPlan{}, fmt.Errorf("%d action limit reached", discoveryMaxActions)
	}

	recordedTargets := make(map[string]workflow.Selector)
	recordedSteps := make([]workflow.Step, 0, len(planSteps))
	execTargets := make(map[string]workflow.Selector)
	execSteps := make([]workflow.Step, 0, len(planSteps)+1)

	mutatingCount := 0
	seenMutating := false
	actionNum := startAction

	for i, args := range planSteps {
		if args.Kind == "conclude" && i != len(planSteps)-1 {
			return compiledDiscoveryPlan{}, errors.New("conclude must be the last step of a plan")
		}
		actionNum++
		ladder, err := discoveryTargetSelector(args)
		if err != nil {
			return compiledDiscoveryPlan{}, err
		}
		target := ""
		if args.Kind != "conclude" {
			target = fmt.Sprintf("target_%02d", actionNum)
		}
		step, err := discoveryStepFromArgs(fmt.Sprintf("step_%02d", actionNum), target, args, inputs)
		if err != nil {
			return compiledDiscoveryPlan{}, err
		}

		// Enforce plan-boundary checkpoints before and after mutating actions.
		if step.Effect == "change" {
			mutatingCount++
			if mutatingCount > 1 {
				return compiledDiscoveryPlan{}, errors.New("plan boundary violation: at most one mutating (Effect: change) action is allowed per plan")
			}
			seenMutating = true
		} else if seenMutating && step.Kind != "extract" && step.Kind != "wait" && step.Kind != "conclude" {
			return compiledDiscoveryPlan{}, errors.New("plan boundary violation: mutating (Effect: change) action must end the plan before further UI actions")
		}

		recordedSteps = append(recordedSteps, step)
		if args.Kind == "conclude" {
			continue
		}
		recordedTargets[target] = ladder
		execTargets[target] = discoveryMicroTarget(ladder)
		execSteps = append(execSteps, step)
	}

	if len(execSteps) == 0 {
		return compiledDiscoveryPlan{
			Targets:      recordedTargets,
			Steps:        recordedSteps,
			ConcludeOnly: true,
			ActionCount:  len(planSteps),
		}, nil
	}

	// Ensure the runner captures a fresh post-action observation when the final
	// executable step is an interaction (press/set_value).
	lastExec := execSteps[len(execSteps)-1]
	if lastExec.Kind != "extract" && lastExec.Kind != "wait" && lastExec.Kind != "branch" {
		execTargets["checkpoint_status"] = workflow.Selector{Role: "text_field", Name: "Status"}
		execSteps = append(execSteps, workflow.Step{
			ID:         "checkpoint",
			Kind:       "extract",
			Target:     "checkpoint_status",
			Effect:     "read",
			Output:     "checkpoint_status",
			OutputType: "string",
		})
	}

	capability := workflow.Capability{
		SchemaVersion: 1,
		ID:            "discovery_plan",
		Revision:      fmt.Sprint(actionNum),
		Application:   application,
		Description:   "Scoped discovery plan",
		Parameters:    params,
		Targets:       execTargets,
		Steps:         execSteps,
		Limits:        workflow.DefaultLimits(),
	}
	raw, err := json.Marshal(capability)
	if err != nil {
		return compiledDiscoveryPlan{}, err
	}
	program, err := workflow.Compile(raw)
	if err != nil {
		return compiledDiscoveryPlan{}, err
	}
	return compiledDiscoveryPlan{
		Capability:  capability,
		Program:     program,
		Targets:     recordedTargets,
		Steps:       recordedSteps,
		ActionCount: len(planSteps),
	}, nil
}

type planRunEnv struct {
	Desktop  computer.Desktop
	Session  *computer.Session
	Privacy  computer.PrivacyPolicy
	Inputs   map[string]workflow.Value
	OnRecord func(computer.Record) error
	Writer   *discoveryWriter
	Entry    *runEntry
	Cancel   context.CancelFunc
	Gen      uint64
}

// executeDiscoveryProgram executes a compiled workflow.Program in a single
// computer.StartRun call, reconciles unknown outcomes, halts on unknown phases
// or step errors, and returns the runner's final sanitized observation without
// issuing a trailing capture(ctx) call.
func executeDiscoveryProgram(
	ctx context.Context,
	env planRunEnv,
	program *workflow.Program,
	capability workflow.Capability,
) (*computer.Observation, computer.RunResult, error) {
	run, err := computer.StartRun(ctx, computer.RunOptions{
		Program:  program,
		Inputs:   env.Inputs,
		Desktop:  env.Desktop,
		Session:  *env.Session,
		Privacy:  env.Privacy,
		OnRecord: env.OnRecord,
	})
	if err != nil {
		return nil, computer.RunResult{}, err
	}
	if env.Entry != nil {
		env.Entry.mu.Lock()
		env.Entry.run = run
		env.Entry.program = program
		env.Entry.view.ProgramGeneration = env.Gen
		env.Entry.view.Capability = capability
		env.Entry.mu.Unlock()
	}
	result, waitErr := run.Wait(context.Background())
	obs := run.Observation()
	if env.Entry != nil {
		env.Entry.mu.Lock()
		env.Entry.view.State = result.State
		env.Entry.session.Epoch = result.State.Epoch
		if obs != nil {
			env.Entry.view.Observation = obs
		}
		env.Entry.run = nil
		env.Entry.mu.Unlock()
	}
	env.Session.Epoch = result.State.Epoch
	if result.State.Phase == workflow.Unknown {
		var actionID string
		var persist func(Reconciliation) error
		if env.Writer != nil {
			actionID = env.Writer.lastActionID()
			persist = env.Writer.reconciliation
		}
		onRecord := env.OnRecord
		if onRecord == nil {
			onRecord = func(computer.Record) error { return nil }
		}
		if persist == nil {
			persist = func(Reconciliation) error { return nil }
		}
		entry := env.Entry
		if entry == nil {
			entry = &runEntry{}
		}
		if recErr := reconcileUnknownOutcome(ctx, reconciliationRequest{
			observer: env.Desktop,
			session:  *env.Session,
			privacy:  env.Privacy,
			state:    result.State,
			actionID: actionID,
			onRecord: onRecord,
			persist:  persist,
			entry:    entry,
			failFast: false,
		}); recErr != nil {
			waitErr = errors.Join(waitErr, recErr)
		}
	}
	if stopErr := stopDiscoveryAfterStep(env.Cancel, result, waitErr); stopErr != nil {
		return obs, result, stopErr
	}
	return obs, result, nil
}
