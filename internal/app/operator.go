package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/capture"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// OperatorAgent marks an App whose runs an agent drives (`jarvis --yolo`).
// The empty operator is the default: a person at the workbench or terminal.
// It is never a request parameter: cmd/jarvis sets it for a whole App, and
// AgentModule for the requests of a transport the host opened in yolo mode.
const OperatorAgent = "agent"

type operatorKey struct{}

func withOperator(ctx context.Context, operator string) context.Context {
	return context.WithValue(ctx, operatorKey{}, operator)
}

type agentCallerKey struct{}

// withAgentCaller marks a request that came over an agent transport, in any mode.
func withAgentCaller(ctx context.Context) context.Context {
	return context.WithValue(ctx, agentCallerKey{}, true)
}

func (a *App) fromAgent(ctx context.Context) bool {
	marked, _ := ctx.Value(agentCallerKey{}).(bool)
	return marked || a.requestOperator(ctx) == OperatorAgent
}

// requestOperator is who a host-plane request acts for: the operator its
// transport was opened with, or else this App's.
func (a *App) requestOperator(ctx context.Context) string {
	if operator, ok := ctx.Value(operatorKey{}).(string); ok {
		return operator
	}
	return a.cfg.Operator
}

// actsForAgent reports whether nobody attends what operator starts, so a step
// that changes something needs the policy's unattended_change. An agent's App
// stays an agent's: a request can add that, never take it away.
func (a *App) actsForAgent(operator string) bool {
	return operator == OperatorAgent || a.cfg.Operator == OperatorAgent
}

func validOperator(operator string) error {
	if operator != "" && operator != OperatorAgent {
		return errors.New("operator must be empty or agent")
	}
	return nil
}

// operatorRecord is operator.json, written into an agent-operated run's
// evidence directory before the run can accept its first control. It is the
// authority on who operated the run: bundle.json still files agent acts
// under human_actions (DevCouncil's Bundle has no actor field), and the
// runner still reports controller "human" after an agent takeover.
type operatorRecord struct {
	SchemaVersion  int    `json:"schema_version"`
	Operator       string `json:"operator"`
	Mode           string `json:"mode"`
	HumanQualified bool   `json:"human_qualified"`
}

func writeOperatorSidecar(dir, operator string) error {
	if operator == "" {
		return nil
	}
	return writeJSON(filepath.Join(dir, "operator.json"), operatorRecord{SchemaVersion: 1, Operator: operator, Mode: "yolo", HumanQualified: false})
}

// writeModeSidecar writes mode.json beside a run's bundle unless the run drove
// the desktop normally. The bundle has no field for the mode, and evidence of a
// run that sent no input must not pass for evidence of one that did.
func writeModeSidecar(dir string, mode computer.SessionMode) error {
	if mode == "" || mode == computer.ModeDrive {
		return nil
	}
	return writeJSON(filepath.Join(dir, "mode.json"), struct {
		SchemaVersion int                  `json:"schema_version"`
		Mode          computer.SessionMode `json:"mode"`
		SendsInput    bool                 `json:"sends_input"`
	}{1, mode, mode.AllowsInput()})
}

// attributeRecord names the operator on records Manvi attributes to a person
// or to no one. Manvi's runner hard-codes actor "human" for human_act and its
// observations, and journals approve/deny as "automation" because a Control
// carries no actor. Under an agent operator neither may stand: an agent's
// approval is never journaled as a human's, nor as nobody's. Records are
// copied, never written through, so the caller's record is unchanged.
func attributeRecord(record computer.Record, operator string) computer.Record {
	if operator == "" {
		return record
	}
	switch {
	case record.Actor == "human":
		record.Actor = operator
	case record.Kind == "event" && record.Event != nil && (record.Event.Kind == "approve" || record.Event.Kind == "deny"):
		record.Actor = operator
	}
	return record
}

func (a *App) runOperator(e *runEntry) string {
	if e != nil && e.operator != "" {
		return e.operator
	}
	return a.cfg.Operator
}

// replaySink is the record sink of a frozen replay: attribution first, so the
// hashed journal and the run view agree.
func (a *App) replaySink(recorder *Recorder, e *runEntry) func(computer.Record) error {
	operator := a.runOperator(e)
	return func(record computer.Record) error {
		record = attributeRecord(record, operator)
		prefix, err := recorder.record(record)
		if err != nil {
			return err
		}
		if prefix != "" && record.Observation != nil {
			e.recordFrame(record.Observation.ID, prefix)
		}
		e.mu.Lock()
		e.learning.observe(record)
		runID := e.view.RunID
		run := e.run
		prevInterventions := e.lastInterventionCount
		e.mu.Unlock()
		if err := e.appendRecord(record); err != nil {
			return err
		}
		frameFree := record
		if frameFree.Observation != nil {
			withoutFrame := capture.WithoutPixels(*frameFree.Observation)
			frameFree.Observation = &withoutFrame
		}
		frameFree = ownedCopy(frameFree)
		a.PublishEvent(AppEvent{
			URI:   RunResourceURI(runID),
			Topic: EventTopicRun,
			ID:    runID,
			Kind:  "run_record",
			Payload: map[string]any{
				"run_id": runID,
				"record": frameFree,
			},
		})
		if isInterventionRecord(frameFree) {
			a.PublishEvent(AppEvent{
				URI:   RunInterventionsResourceURI(runID),
				Topic: EventTopicIntervention,
				ID:    runID,
				Kind:  "intervention",
				Payload: map[string]any{
					"run_id": runID,
					"record": frameFree,
				},
			})
		}
		if run != nil {
			ivs := run.Interventions()
			if len(ivs) > prevInterventions {
				e.mu.Lock()
				start := e.lastInterventionCount
				if len(ivs) > start {
					e.lastInterventionCount = len(ivs)
				}
				e.mu.Unlock()
				for i := start; i < len(ivs); i++ {
					a.PublishEvent(AppEvent{
						URI:   RunInterventionsResourceURI(runID),
						Topic: EventTopicIntervention,
						ID:    runID,
						Kind:  "intervention_requested",
						Payload: map[string]any{
							"run_id":       runID,
							"intervention": ownedCopy(ivs[i]),
						},
					})
				}
			}
		}
		return nil
	}
}

func isInterventionRecord(r computer.Record) bool {
	if strings.EqualFold(r.Kind, "intervention") || strings.EqualFold(r.Kind, "approval") {
		return true
	}
	if strings.EqualFold(r.Stage, "awaiting_approval") || strings.EqualFold(r.Stage, "intervention") {
		return true
	}
	if r.Event != nil && (r.Event.Kind == "approval_required" || r.Event.Kind == "intervention") {
		return true
	}
	return false
}

// discoverySink is the record sink of a discovery run.
func (a *App) discoverySink(recorder *Recorder, e *runEntry) func(computer.Record) error {
	return a.replaySink(recorder, e)
}
