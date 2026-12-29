package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type Recorder struct {
	*desktopJournal
	mu           sync.Mutex
	bundle       evidence.Bundle
	sequence     uint64
	sideSequence uint64
	program      *workflow.Program
	pendingHuman []pendingHumanAction
	seenRecovery map[string]bool
}

type pendingHumanAction struct {
	ID   string
	Kind string
}

func NewRecorder(dir string, program *workflow.Program, contract []byte, session computer.Session, policySHA256 string) (*Recorder, error) {
	var expected evidence.Contract
	if err := workflow.DecodeStrict(contract, &expected); err != nil {
		return nil, err
	}
	if expected.SchemaVersion != 1 || len(expected.Criteria) == 0 {
		return nil, errors.New("acceptance contract is empty or unsupported")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, fmt.Errorf("evidence destination must be new: %w", err)
	}
	journal, err := openDesktopJournal(dir)
	if err != nil {
		return nil, err
	}
	r := &Recorder{
		desktopJournal: journal,
		program:        program,
		seenRecovery:   map[string]bool{},
		bundle: evidence.Bundle{
			SchemaVersion:    1,
			RunID:            session.RunID,
			SessionID:        session.ID,
			Epoch:            session.Epoch,
			ContractSHA256:   digest(contract),
			CapabilitySHA256: program.Digest(),
			PolicySHA256:     policySHA256,
			Degraded:         []string{},
			Actions:          []evidence.Action{},
			Observations:     []evidence.Observation{},
			Artifacts:        []evidence.Artifact{},
			Interventions:    []evidence.Intervention{},
			HumanActions:     []evidence.HumanAction{},
			Recoveries:       []evidence.RecoveryApplied{},
			LocatorHits:      []evidence.LocatorHit{},
		},
	}
	if err := writeAtomic(filepath.Join(dir, "contract.json"), contract); err != nil {
		journal.file.Close()
		return nil, err
	}
	if err := writeAtomic(filepath.Join(dir, "capability.json"), program.Bytes()); err != nil {
		journal.file.Close()
		return nil, err
	}
	return r, nil
}
func (r *Recorder) appendAction(id, disposition string) {
	r.sequence++
	r.bundle.Actions = append(r.bundle.Actions, evidence.Action{ID: id, Sequence: r.sequence, Disposition: disposition})
}
func (r *Recorder) actionIndex(id string) int {
	for i, a := range r.bundle.Actions {
		if a.ID == id {
			return i
		}
	}
	return -1
}
func (r *Recorder) lastActionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.bundle.Actions) == 0 {
		return ""
	}
	return r.bundle.Actions[len(r.bundle.Actions)-1].ID
}
func (r *Recorder) Record(record computer.Record) error {
	_, err := r.record(record)
	return err
}
func (r *Recorder) record(record computer.Record) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if record.Kind == "action_started" {
		if r.actionIndex(record.ActionID) < 0 {
			r.appendAction(record.ActionID, "unknown")
		}
		if record.RecoveryID != "" && !r.seenRecovery[record.RecoveryID] {
			r.seenRecovery[record.RecoveryID] = true
			r.sideSequence++
			r.bundle.Recoveries = append(r.bundle.Recoveries, evidence.RecoveryApplied{
				ID:       record.RecoveryID,
				Sequence: r.sideSequence,
				StepID:   stepIDFromAction(record.ActionID, r.bundle.RunID),
			})
		}
	}
	if record.Kind == "event" && record.Event != nil && record.Event.NextEpoch > record.Event.Epoch {
		r.sequence++
		r.bundle.EpochTransitions = append(r.bundle.EpochTransitions, evidence.EpochTransition{Sequence: r.sequence, FromEpoch: record.Event.Epoch, ToEpoch: record.Event.NextEpoch, Reason: record.Event.Kind})
	}
	if record.Kind == "event" && record.Event != nil && record.Event.Kind == "receipt" {
		disposition := "unknown"
		switch record.Event.Delivery {
		case "sent":
			disposition = "succeeded"
		case "not_sent":
			disposition = "not_dispatched"
		}
		i := r.actionIndex(record.ActionID)
		if i < 0 {
			return "", errors.New("receipt has no durable action admission")
		}
		r.bundle.Actions[i].Disposition = disposition
	}
	if record.Kind == "event" && record.Event != nil && record.Event.Kind == "observed" && record.Event.Observation.Complete && record.Event.Observation.Matches == 1 {
		for _, step := range r.program.Capability().Steps {
			if record.ActionID == r.bundle.RunID+":"+step.ID && (step.Kind == "extract" || step.Kind == "assert" || step.Kind == "branch" || step.Kind == "wait") {
				i := r.actionIndex(record.ActionID)
				if i < 0 {
					return "", errors.New("read result has no durable admission")
				}
				r.bundle.Actions[i].Disposition = "succeeded"
			}
		}
		if target := record.Event.Observation.Target; target != "" {
			r.sideSequence++
			r.bundle.LocatorHits = append(r.bundle.LocatorHits, evidence.LocatorHit{
				Target:        target,
				StrategyIndex: uint64(record.Event.Observation.StrategyIndex),
				Sequence:      r.sideSequence,
			})
		}
	}
	if record.Kind == "human_action" && record.Receipt != nil {
		disposition := "unknown"
		if record.Receipt.Delivery == "sent" {
			disposition = "succeeded"
		}
		i := r.actionIndex(record.ActionID)
		if i < 0 {
			return "", errors.New("human receipt has no durable action admission")
		}
		r.bundle.Actions[i].Disposition = disposition
		kind := record.StepKind
		if kind == "" {
			kind = "press"
		}
		r.pendingHuman = append(r.pendingHuman, pendingHumanAction{ID: record.ActionID, Kind: kind})
	}
	if record.Kind == "observation" && record.Observation != nil {
		r.sequence++
		if record.StrategyIndex > 0 || (record.RecoveryID == "" && record.Stage != "" && record.Stage != "outcome_reconciliation") {
			// Ladder hits are authoritative on observed events; observation
			// StrategyIndex still records drift when the runner resolves a fallback rung.
			if record.StrategyIndex > 0 {
				target := ""
				if record.ActionID != "" {
					target = stepIDFromAction(record.ActionID, r.bundle.RunID)
				}
				if target != "" {
					r.sideSequence++
					r.bundle.LocatorHits = append(r.bundle.LocatorHits, evidence.LocatorHit{
						Target:        target,
						StrategyIndex: uint64(record.StrategyIndex),
						Sequence:      r.sideSequence,
					})
				}
			}
		}
	}
	stored, artifacts, err := r.desktopJournal.append(record, r.sequence)
	if err != nil {
		return "", err
	}
	r.bundle.Artifacts = append(r.bundle.Artifacts, artifacts...)
	framePrefix := ""
	if stored.Kind == "observation" && stored.Observation != nil {
		if len(artifacts) > 0 {
			framePrefix = artifacts[0].ID
		}
		o := *stored.Observation
		isRead := record.StepKind == "extract" || record.StepKind == "assert" || record.StepKind == "branch" || record.StepKind == "wait"
		if record.Stage == "observe_after" || record.Stage == "human_after" || record.Stage == "outcome_reconciliation" || isRead {
			r.sequence++
			facts := factsFromObservation(o)
			r.bundle.Observations = append(r.bundle.Observations, evidence.Observation{Sequence: r.sequence, RunID: r.bundle.RunID, SessionID: r.bundle.SessionID, Epoch: record.Epoch, AfterActionID: record.ActionID, Facts: facts, ArtifactIDs: []string{artifacts[0].ID, artifacts[1].ID}})
		}
	}
	return framePrefix, nil
}
func stepIDFromAction(actionID, runID string) string {
	prefix := runID + ":"
	if strings.HasPrefix(actionID, prefix) {
		return strings.TrimPrefix(actionID, prefix)
	}
	if i := strings.LastIndex(actionID, ":"); i >= 0 {
		return actionID[i+1:]
	}
	return actionID
}
func factsFromObservation(o computer.Observation) map[string]json.RawMessage {
	facts := map[string]json.RawMessage{}
	counts := map[string]int{}
	for _, n := range o.Nodes {
		if n.Role == "text_field" {
			counts[n.Name]++
		}
	}
	for _, n := range o.Nodes {
		// Bank facts bind to value fields. AT-SPI also exposes their separate
		// labels with the same name; labels cannot supply financial values.
		if n.Role != "text_field" || counts[n.Name] != 1 || n.Value == nil || strings.Contains(*n.Value, "[redacted]") {
			continue
		}
		text := *n.Value
		data, err := json.Marshal(text)
		if err != nil {
			continue
		}
		facts["ui."+n.Name] = data
		if n.Name == "Balance" {
			v, err := computer.ParseValue(text, "money", "USD")
			if err == nil {
				number, err := json.Marshal(v.Integer)
				if err == nil {
					facts["balance_minor"] = number
				}
				facts["currency"] = json.RawMessage(`"USD"`)
			}
		}
	}
	return facts
}
func (r *Recorder) Finish(result computer.RunResult, interventions []computer.InterventionRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	terminalOK := result.Error == "" && (result.State.Phase == workflow.Completed || result.State.Phase == workflow.Concluded)
	r.bundle.JournalComplete = terminalOK
	if r.bundle.EpochTransitions == nil {
		r.bundle.EpochTransitions = []evidence.EpochTransition{}
	}
	if !r.bundle.JournalComplete {
		r.bundle.Degraded = append(r.bundle.Degraded, string(result.State.Phase))
	}
	if outcomeID := result.State.Outcome; outcomeID != "" {
		kind := "success"
		for _, o := range r.program.Capability().Outcomes {
			if o.ID == outcomeID {
				kind = o.Kind
				break
			}
		}
		if kind != "success" && kind != "business" {
			kind = "success"
		}
		r.bundle.Outcome = &evidence.Outcome{ID: outcomeID, Kind: kind}
	}
	returnedID := ""
	for _, iv := range interventions {
		r.sideSequence++
		status := iv.Status
		if status == "" {
			status = computer.InterventionRequested
		}
		id := iv.ID
		if id == "" {
			id = fmt.Sprintf("%s:intervention:%d", r.bundle.RunID, r.sideSequence)
		}
		r.bundle.Interventions = append(r.bundle.Interventions, evidence.Intervention{
			ID:         id,
			Sequence:   r.sideSequence,
			ReasonCode: iv.ReasonCode,
			Status:     status,
		})
		if status == computer.InterventionReturned {
			returnedID = id
		}
	}
	if returnedID != "" {
		for _, h := range r.pendingHuman {
			r.sideSequence++
			r.bundle.HumanActions = append(r.bundle.HumanActions, evidence.HumanAction{
				ID:             h.ID,
				Sequence:       r.sideSequence,
				Kind:           h.Kind,
				InterventionID: returnedID,
			})
		}
	}
	if err := r.file.Close(); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(r.dir, "trace.json"), result); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(r.dir, "bundle.json"), r.bundle); err != nil {
		return err
	}
	return writeJSON(filepath.Join(r.dir, "perfetto.json"), traceEvents(result))
}

type traceEvent struct {
	Name      string `json:"name"`
	Category  string `json:"cat"`
	Phase     string `json:"ph"`
	Timestamp int64  `json:"ts"`
	Duration  int64  `json:"dur,omitempty"`
	PID       int    `json:"pid"`
	TID       int    `json:"tid"`
	Scope     string `json:"s,omitempty"`
}

func traceEvents(result computer.RunResult) []traceEvent {
	return traceEventsWithOffset(result, 0)
}

func traceEventsWithRunTimings(result computer.RunResult, timings *RunTimings) []traceEvent {
	if timings == nil {
		return traceEvents(result)
	}
	out := make([]traceEvent, 0, len(result.Events)*4+4)
	var cursor int64
	appendHarness := func(name string, ms int64) {
		if ms <= 0 {
			return
		}
		dur := ms * 1000
		out = append(out, traceEvent{
			Name:      name,
			Category:  "harness",
			Phase:     "X",
			Timestamp: cursor,
			Duration:  dur,
			PID:       1,
			TID:       0,
		})
		cursor += dur
	}
	appendHarness("startup", timings.StartupMillis)
	workflowOffset := cursor
	appendHarness("workflow", timings.WorkflowMillis)
	appendHarness("verification", timings.VerificationMillis)
	appendHarness("teardown", timings.TeardownMillis)
	out = append(out, traceEventsWithOffset(result, workflowOffset)...)
	return out
}

func traceEventsWithOffset(result computer.RunResult, offsetUS int64) []traceEvent {
	out := make([]traceEvent, 0, len(result.Events)*4)
	for _, e := range result.Events {
		endUS := offsetUS + e.ElapsedMillis*1000
		out = append(out, traceEvent{
			Name:      e.Kind,
			Category:  "workflow",
			Phase:     "i",
			Timestamp: endUS,
			PID:       1,
			TID:       1,
			Scope:     "t",
		})
		if e.Timings == nil {
			continue
		}
		t := e.Timings
		appendSpan := func(name, category string, tid int, startUS, durUS int64) {
			if durUS <= 0 {
				return
			}
			if startUS < 0 {
				startUS = 0
			}
			out = append(out, traceEvent{
				Name:      name,
				Category:  category,
				Phase:     "X",
				Timestamp: startUS,
				Duration:  durUS,
				PID:       1,
				TID:       tid,
			})
		}
		switch e.Kind {
		case "observed", "observe_failed":
			var resolveUS, sanitizeUS, observeUS int64
			if t.ResolveMillis != nil {
				resolveUS = int64(*t.ResolveMillis) * 1000
			}
			if t.SanitizeFrameMillis != nil {
				sanitizeUS = int64(*t.SanitizeFrameMillis) * 1000
			}
			if t.ObserveMillis != nil {
				observeUS = int64(*t.ObserveMillis) * 1000
			} else {
				for _, sub := range []*uint64{t.WorkerSpawnMillis, t.TreeWalk1Millis, t.SettlePauseMillis, t.ScreenshotCaptureMillis, t.TreeWalk2Millis} {
					if sub != nil {
						observeUS += int64(*sub) * 1000
					}
				}
			}
			cursor := endUS - resolveUS - sanitizeUS - observeUS
			if cursor < 0 {
				cursor = 0
			}
			obsStart := cursor
			appendSpan("observation", "phase", 1, obsStart, observeUS)
			cursor += observeUS
			appendSpan("sanitize_frame", "phase", 1, cursor, sanitizeUS)
			cursor += sanitizeUS
			appendSpan("resolution", "phase", 1, cursor, resolveUS)

			subCursor := obsStart
			for _, sub := range []struct {
				name string
				ms   *uint64
			}{
				{"worker_spawn", t.WorkerSpawnMillis},
				{"tree_walk_1", t.TreeWalk1Millis},
				{"settle_pause", t.SettlePauseMillis},
				{"screenshot_capture", t.ScreenshotCaptureMillis},
				{"tree_walk_2", t.TreeWalk2Millis},
			} {
				if sub.ms == nil || *sub.ms == 0 {
					continue
				}
				dur := int64(*sub.ms) * 1000
				appendSpan(sub.name, "native", 2, subCursor, dur)
				subCursor += dur
			}
		case "receipt":
			var spawnUS, dispatchUS int64
			if t.WorkerSpawnMillis != nil {
				spawnUS = int64(*t.WorkerSpawnMillis) * 1000
			}
			if t.DispatchMillis != nil {
				dispatchUS = int64(*t.DispatchMillis) * 1000
			}
			totalUS := spawnUS + dispatchUS
			startUS := endUS - totalUS
			if startUS < 0 {
				startUS = 0
			}
			appendSpan("dispatch", "phase", 1, startUS, totalUS)
			subCursor := startUS
			if spawnUS > 0 {
				appendSpan("worker_spawn", "native", 2, subCursor, spawnUS)
				subCursor += spawnUS
			}
			if dispatchUS > 0 {
				appendSpan("native_dispatch", "native", 2, subCursor, dispatchUS)
			}
		}
	}
	return out
}
