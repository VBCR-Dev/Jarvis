package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	// recovery is an automatic recovery whose effect has not been captured yet,
	// and heldRead the read step it interrupted, which reads the screen anew.
	recovery         string
	heldRead         string
	selectorOutcomes []SelectorOutcome
	closed           bool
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

// RecordHints seals the learned hints a run was given as an artifact, before the
// run starts. The bundle has no field for them: the verifier refuses one it does
// not know, and the artifact's digest is in the bundle.
func (r *Recorder) RecordHints(hints *computer.RuntimeHints) error {
	raw, err := json.MarshalIndent(hints, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := writeAtomic(filepath.Join(r.dir, "run-hints.json"), raw); err != nil {
		return err
	}
	r.bundle.Artifacts = append(r.bundle.Artifacts, evidence.Artifact{ID: "run-hints", Path: "run-hints.json", SHA256: digest(raw), SizeBytes: uint64(len(raw))})
	return nil
}

// recoveryReceipt settles an automatic recovery. Manvi makes one inside another
// step, so a read step that is waiting for its capture already has its place in
// the bundle; it is held back until the recovery has a capture of its own, since
// every dispatched action needs one and a read is of the screen after it.
func (r *Recorder) recoveryReceipt(record computer.Record) error {
	i := r.actionIndex(record.ActionID)
	if i < 0 {
		return errors.New("recovery receipt has no durable action admission")
	}
	r.bundle.Actions[i].Disposition = dispositionOf(record.Receipt.Delivery)
	if r.bundle.Actions[i].Disposition == "not_dispatched" {
		return nil
	}
	r.recovery = record.ActionID
	if i > 0 {
		before := r.bundle.Actions[i-1]
		observed := slices.ContainsFunc(r.bundle.Observations, func(o evidence.Observation) bool { return o.AfterActionID == before.ID })
		if before.Disposition == "unknown" && !observed {
			r.heldRead = before.ID
			r.bundle.Actions = slices.Delete(r.bundle.Actions, i-1, i)
		}
	}
	return nil
}

// resumeHeldRead puts the read a recovery interrupted after that recovery.
func (r *Recorder) resumeHeldRead() {
	if r.heldRead != "" {
		r.appendAction(r.heldRead, "unknown")
		r.heldRead = ""
	}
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
func (r *Recorder) SetProgram(p *workflow.Program, writeCapability bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p == nil {
		return errors.New("program is required")
	}
	r.program = p
	if writeCapability {
		r.bundle.CapabilitySHA256 = p.Digest()
		return writeAtomic(filepath.Join(r.dir, "capability.json"), p.Bytes())
	}
	return nil
}

// admission returns the identity evidence is bound to: the epoch the session was
// admitted at, which stays the bundle's epoch however far the live one advances.
func (r *Recorder) admission() (epoch uint64, capabilitySHA256 string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bundle.Epoch, r.bundle.CapabilitySHA256
}
func (r *Recorder) SetSession(s computer.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.RunID != "" {
		r.bundle.RunID = s.RunID
	}
	r.bundle.SessionID = s.ID
	r.bundle.Epoch = s.Epoch
}
func (r *Recorder) SetPolicySHA256(policySHA256 string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bundle.PolicySHA256 = policySHA256
}

// SelectorOutcomes returns a snapshot of all selector hits and failures
// observed during the run without altering the evidence.Bundle wire format.
func (r *Recorder) SelectorOutcomes() []SelectorOutcome {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SelectorOutcome, len(r.selectorOutcomes))
	for i, o := range r.selectorOutcomes {
		o.NativePath = slices.Clone(o.NativePath)
		out[i] = o
	}
	return out
}

func (r *Recorder) stepTargetLocked(actionID string) string {
	if r.program == nil || actionID == "" {
		return ""
	}
	return stepTargetForAction(r.program.Capability(), r.bundle.RunID, actionID)
}
func (r *Recorder) Record(record computer.Record) error {
	_, err := r.record(record)
	return err
}
func (r *Recorder) record(record computer.Record) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if record.Kind == "action_started" {
		// Checking a script runs nothing, so it is no action. The dispatch that
		// may follow has an ID of its own.
		if r.actionIndex(record.ActionID) < 0 && record.Stage != "check_script" {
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
	if record.Kind == "receipt" && record.Stage == "runtime_recovery" && record.Receipt != nil {
		if err := r.recoveryReceipt(record); err != nil {
			return "", err
		}
	}
	if record.Kind == "event" && record.Event != nil && record.Event.NextEpoch > record.Event.Epoch {
		r.sequence++
		r.bundle.EpochTransitions = append(r.bundle.EpochTransitions, evidence.EpochTransition{Sequence: r.sequence, FromEpoch: record.Event.Epoch, ToEpoch: record.Event.NextEpoch, Reason: record.Event.Kind})
	}
	if record.Kind == "event" && record.Event != nil && record.Event.Kind == "receipt" {
		disposition := dispositionOf(record.Event.Delivery)
		i := r.actionIndex(record.ActionID)
		if i < 0 {
			return "", errors.New("receipt has no durable action admission")
		}
		r.bundle.Actions[i].Disposition = disposition
	}
	if record.Kind == "event" && record.Event != nil {
		disposition := ""
		switch record.Event.Kind {
		case "script_completed":
			disposition = "succeeded"
		case "script_denied":
			disposition = "denied"
		case "script_failed":
			disposition = dispositionOf(record.Event.Delivery)
		}
		if disposition != "" {
			i := r.actionIndex(record.ActionID)
			if i < 0 {
				return "", errors.New("script outcome has no durable action admission")
			}
			r.bundle.Actions[i].Disposition = disposition
		}
	}
	if record.Kind == "event" && record.Event != nil && record.Event.Kind == "observed" && record.Event.Observation.Complete {
		if record.Event.Observation.Matches == 1 {
			for _, step := range r.program.Capability().Steps {
				base := r.bundle.RunID + ":" + step.ID
				if (record.ActionID == base || strings.HasPrefix(record.ActionID, base+":dispatch:")) && (step.Kind == "extract" || step.Kind == "assert" || step.Kind == "branch" || step.Kind == "wait") {
					i := r.actionIndex(record.ActionID)
					if i < 0 {
						return "", errors.New("read result has no durable admission")
					}
					r.bundle.Actions[i].Disposition = "succeeded"
				}
			}
			if target := record.Event.Observation.Target; target != "" {
				rung := compiledRung(record)
				r.sideSequence++
				r.bundle.LocatorHits = append(r.bundle.LocatorHits, evidence.LocatorHit{
					Target:        target,
					StrategyIndex: uint64(rung),
					Sequence:      r.sideSequence,
				})
				kind := SelectorOutcomeHit
				if rung > 0 {
					kind = SelectorOutcomeFallbackHit
				}
				r.selectorOutcomes = append(r.selectorOutcomes, SelectorOutcome{
					Target:        target,
					StrategyIndex: rung,
					Kind:          kind,
					Matches:       1,
					RunID:         r.bundle.RunID,
				})
			}
		} else if target := cmp.Or(record.Event.Observation.Target, record.Target, r.stepTargetLocked(cmp.Or(record.ActionID, record.Event.ActionID))); target != "" {
			kind := SelectorOutcomeMissing
			if record.Event.Observation.Matches > 1 {
				kind = SelectorOutcomeAmbiguous
			}
			r.selectorOutcomes = append(r.selectorOutcomes, SelectorOutcome{
				Target:        target,
				StrategyIndex: compiledRung(record),
				Kind:          kind,
				Matches:       record.Event.Observation.Matches,
				Reason:        cmp.Or(record.Event.Observation.Reason, record.Event.Reason),
				FailureCode:   record.Event.FailureCode,
				RunID:         r.bundle.RunID,
			})
		}
	}
	if record.Kind == "event" && record.Event != nil && record.Event.Kind == "observe_failed" {
		if target := cmp.Or(record.Event.Observation.Target, record.Target, r.stepTargetLocked(cmp.Or(record.ActionID, record.Event.ActionID))); target != "" {
			r.selectorOutcomes = append(r.selectorOutcomes, SelectorOutcome{
				Target:        target,
				StrategyIndex: compiledRung(record),
				Kind:          SelectorOutcomeObserveFailed,
				Matches:       record.Event.Observation.Matches,
				Reason:        cmp.Or(record.Event.Observation.Reason, record.Event.Reason),
				FailureCode:   record.Event.FailureCode,
				RunID:         r.bundle.RunID,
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
		if compiledRung(record) > 0 || (record.RecoveryID == "" && record.Stage != "" && record.Stage != "outcome_reconciliation") {
			// Ladder hits are authoritative on observed events; observation
			// StrategyIndex still records drift when the runner resolves a fallback rung.
			if rung := compiledRung(record); rung > 0 {
				target := ""
				if record.ActionID != "" {
					target = stepIDFromAction(record.ActionID, r.bundle.RunID)
				}
				if target != "" {
					r.sideSequence++
					r.bundle.LocatorHits = append(r.bundle.LocatorHits, evidence.LocatorHit{
						Target:        target,
						StrategyIndex: uint64(rung),
						Sequence:      r.sideSequence,
					})
					r.selectorOutcomes = append(r.selectorOutcomes, SelectorOutcome{
						Target:        target,
						StrategyIndex: rung,
						Kind:          SelectorOutcomeFallbackHit,
						Matches:       1,
						NativePath:    slices.Clone(record.NativePath),
						RunID:         r.bundle.RunID,
					})
				}
			}
		}
	}
	isScript := (record.Kind == "script_decision" || record.Kind == "script_result") && record.Script != nil
	refused := isScript && record.Kind == "script_decision" && record.Script.Decision == string(computer.SafetyDeny)
	if refused && r.actionIndex(record.ActionID) < 0 {
		r.appendAction(record.ActionID, "denied")
	}
	if isScript {
		r.sequence++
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
		if r.recovery != "" {
			r.sequence++
			r.bundle.Observations = append(r.bundle.Observations, evidence.Observation{Sequence: r.sequence, RunID: r.bundle.RunID, SessionID: r.bundle.SessionID, Epoch: record.Epoch, AfterActionID: r.recovery, Facts: factsFromObservation(o), ArtifactIDs: artifactIDs(artifacts)})
			r.recovery = ""
			r.resumeHeldRead()
		}
		isRead := record.StepKind == "extract" || record.StepKind == "assert" || record.StepKind == "branch" || record.StepKind == "wait"
		if record.Stage == "observe_after" || record.Stage == "human_after" || record.Stage == "outcome_reconciliation" || (record.Stage == "discovery_capture" && record.ActionID != "") || isRead || workflow.IsOffDesktopStepKind(record.StepKind) {
			r.sequence++
			facts := factsFromObservation(o)
			if workflow.IsOffDesktopStepKind(record.StepKind) {
				offDesktopMoneyFacts(facts, o)
			}
			r.bundle.Observations = append(r.bundle.Observations, evidence.Observation{Sequence: r.sequence, RunID: r.bundle.RunID, SessionID: r.bundle.SessionID, Epoch: record.Epoch, AfterActionID: record.ActionID, Facts: facts, ArtifactIDs: artifactIDs(artifacts)})
		}
	}
	// A decision that lets a script run is an artifact only: its action has not
	// started yet, and an observation has to name one that has.
	if isScript && (refused || record.Kind == "script_result") {
		r.sequence++
		facts := factsFromScript(*stored.Script)
		r.bundle.Observations = append(r.bundle.Observations, evidence.Observation{
			Sequence:      r.sequence,
			RunID:         r.bundle.RunID,
			SessionID:     r.bundle.SessionID,
			Epoch:         record.Epoch,
			AfterActionID: record.ActionID,
			Facts:         facts,
			ArtifactIDs:   artifactIDs(artifacts),
		})
	}
	return framePrefix, nil
}

// dispositionOf maps what a runner knows of a dispatch onto the bundle's word
// for it. Anything it does not know is "unknown".
func dispositionOf(delivery string) string {
	switch delivery {
	case "sent":
		return "succeeded"
	case "not_sent", "dry_run":
		return "not_dispatched"
	case "failed":
		return "failed"
	}
	return "unknown"
}

func artifactIDs(artifacts []evidence.Artifact) []string {
	ids := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		ids = append(ids, a.ID)
	}
	return ids
}

func factsFromScript(sc computer.ScriptRecord) map[string]json.RawMessage {
	facts := map[string]json.RawMessage{}
	put := func(k string, v any) {
		if b, err := json.Marshal(v); err == nil {
			facts[k] = b
		}
	}
	if sc.Decision != "" {
		put("script.decision", sc.Decision)
	}
	if sc.Kind != "" {
		put("script.kind", sc.Kind)
	}
	if sc.ArgvSHA256 != "" {
		put("script.argv_sha256", sc.ArgvSHA256)
	}
	if sc.Executed {
		put("script.exit_code", sc.ExitCode)
		if sc.StdoutSHA256 != "" {
			put("script.stdout_sha256", sc.StdoutSHA256)
		}
		if sc.StderrSHA256 != "" {
			put("script.stderr_sha256", sc.StderrSHA256)
		}
	}
	return facts
}
func stepIDFromAction(actionID, runID string) string {
	prefix := runID + ":"
	if strings.HasPrefix(actionID, prefix) {
		rest := strings.TrimPrefix(actionID, prefix)
		if base, _, ok := strings.Cut(rest, ":dispatch:"); ok {
			return base
		}
		return rest
	}
	if i := strings.LastIndex(actionID, ":"); i >= 0 {
		return actionID[i+1:]
	}
	return actionID
}

// offDesktopMoneyFacts reads a balance a host step returned. Its name is the
// step's output, and its text is the typed value: minor units and a currency,
// which on a screen would mean something else.
func offDesktopMoneyFacts(facts map[string]json.RawMessage, o computer.Observation) {
	for _, n := range o.Nodes {
		if !strings.EqualFold(n.Name, "balance") || n.Value == nil {
			continue
		}
		minor, ok := strings.CutSuffix(*n.Value, " USD")
		if !ok {
			continue
		}
		if _, err := strconv.ParseInt(minor, 10, 64); err == nil {
			facts["balance_minor"], facts["currency"] = json.RawMessage(minor), json.RawMessage(`"USD"`)
		}
	}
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

// RecordScriptExecution records a sandboxed broker script execution: a durable
// JSON artifact, the action's disposition, typed script.* facts for dcverify, and
// sandbox_violation in bundle.Degraded. Output is kept as digest and size only;
// its text may hold secrets. Nothing calls this in production yet: the pinned
// broker has no script actions.
func (r *Recorder) RecordScriptExecution(actionID string, epoch uint64, delivery string, exec evidence.ScriptExecution) (evidence.Artifact, error) {
	if strings.TrimSpace(actionID) == "" {
		return evidence.Artifact{}, errors.New("script execution requires non-empty action_id")
	}
	disposition := "unknown"
	switch delivery {
	case "sent":
		switch {
		case exec.TimedOut || len(exec.Violations) > 0:
			disposition = "failed"
		case exec.ExitCode == nil:
		case *exec.ExitCode == 0:
			disposition = "succeeded"
		default:
			disposition = "failed"
		}
	case "not_sent":
		return evidence.Artifact{}, errors.New("a script that was not sent has no execution to record")
	}
	exec.StdoutPreview, exec.StderrPreview = "", ""
	facts, err := evidence.ScriptExecutionFacts(exec)
	if err != nil {
		return evidence.Artifact{}, err
	}
	payload, err := json.MarshalIndent(exec, "", "  ")
	if err != nil {
		return evidence.Artifact{}, err
	}
	payload = append(payload, '\n')

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return evidence.Artifact{}, errors.New("evidence recorder is closed")
	}

	// The artifact is written first, so a failed write leaves the bundle as it was.
	actionIndex := r.actionIndex(actionID)
	artifactSequence := r.sequence + 1
	if actionIndex < 0 {
		artifactSequence++
	}
	prefix := fmt.Sprintf("script-%06d", artifactSequence)
	path := prefix + ".json"
	if err := writeAtomicSync(filepath.Join(r.dir, path), payload, r.sync); err != nil {
		return evidence.Artifact{}, err
	}
	artifact := evidence.Artifact{ID: prefix, Path: path, SHA256: digest(payload), SizeBytes: uint64(len(payload))}
	if actionIndex < 0 {
		r.appendAction(actionID, disposition)
	} else {
		r.bundle.Actions[actionIndex].Disposition = disposition
	}
	r.sequence = artifactSequence
	r.bundle.Artifacts = append(r.bundle.Artifacts, artifact)

	if epoch == 0 {
		epoch = r.bundle.Epoch
	}
	r.sequence++
	r.bundle.Observations = append(r.bundle.Observations, evidence.Observation{
		Sequence:      r.sequence,
		RunID:         r.bundle.RunID,
		SessionID:     r.bundle.SessionID,
		Epoch:         epoch,
		AfterActionID: actionID,
		Facts:         facts,
		ArtifactIDs:   []string{artifact.ID},
	})
	if len(exec.Violations) > 0 && !slices.Contains(r.bundle.Degraded, "sandbox_violation") {
		r.bundle.Degraded = append(r.bundle.Degraded, "sandbox_violation")
	}
	return artifact, nil
}

// finalizeBundleLocked projects the bundle without changing the recorder, so a
// flush for verification can be followed by a later finish. slices.Clone keeps
// empty lists as [], which the verifier requires; null is a protocol error.
func (r *Recorder) finalizeBundleLocked(result computer.RunResult, interventions []computer.InterventionRequest) evidence.Bundle {
	r.resumeHeldRead()
	bundle := r.bundle
	bundle.Degraded = slices.Clone(r.bundle.Degraded)
	bundle.Actions = slices.Clone(r.bundle.Actions)
	bundle.Observations = slices.Clone(r.bundle.Observations)
	bundle.Artifacts = slices.Clone(r.bundle.Artifacts)
	bundle.EpochTransitions = slices.Clone(r.bundle.EpochTransitions)
	if bundle.EpochTransitions == nil {
		bundle.EpochTransitions = []evidence.EpochTransition{}
	}
	bundle.Interventions = slices.Clone(r.bundle.Interventions)
	bundle.HumanActions = slices.Clone(r.bundle.HumanActions)
	bundle.Recoveries = slices.Clone(r.bundle.Recoveries)
	bundle.LocatorHits = slices.Clone(r.bundle.LocatorHits)

	terminalOK := result.Error == "" && (result.State.Phase == workflow.Completed || result.State.Phase == workflow.Concluded)
	bundle.JournalComplete = terminalOK
	if !bundle.JournalComplete {
		bundle.Degraded = append(bundle.Degraded, string(result.State.Phase))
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
		bundle.Outcome = &evidence.Outcome{ID: outcomeID, Kind: kind}
	}
	sideSeq := r.sideSequence
	returnedID := ""
	for _, iv := range interventions {
		sideSeq++
		status := iv.Status
		if status == "" {
			status = computer.InterventionRequested
		}
		id := iv.ID
		if id == "" {
			id = fmt.Sprintf("%s:intervention:%d", bundle.RunID, sideSeq)
		}
		bundle.Interventions = append(bundle.Interventions, evidence.Intervention{
			ID:         id,
			Sequence:   sideSeq,
			ReasonCode: iv.ReasonCode,
			Status:     status,
		})
		if status == computer.InterventionReturned {
			returnedID = id
		}
	}
	if returnedID != "" {
		for _, h := range r.pendingHuman {
			sideSeq++
			bundle.HumanActions = append(bundle.HumanActions, evidence.HumanAction{
				ID:             h.ID,
				Sequence:       sideSeq,
				Kind:           h.Kind,
				InterventionID: returnedID,
			})
		}
	}
	return bundle
}

func (r *Recorder) Flush(result computer.RunResult, interventions []computer.InterventionRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		if err := r.sync(r.file); err != nil {
			return err
		}
	}
	bundle := r.finalizeBundleLocked(result, interventions)
	if err := writeJSON(filepath.Join(r.dir, "trace.json"), result); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(r.dir, "bundle.json"), bundle); err != nil {
		return err
	}
	return writeJSON(filepath.Join(r.dir, "perfetto.json"), traceEvents(result))
}

func (r *Recorder) Finish(result computer.RunResult, interventions []computer.InterventionRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	bundle := r.finalizeBundleLocked(result, interventions)
	r.bundle = bundle
	if !r.closed {
		r.closed = true
		if err := r.file.Close(); err != nil {
			return err
		}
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
