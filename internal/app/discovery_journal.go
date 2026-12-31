package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// defaultDiscoveryContract asks for a successful outcome by kind, not by name:
// the model chooses the outcome's id when it publishes.
func defaultDiscoveryContract() ([]byte, error) {
	contract := evidence.Contract{
		SchemaVersion: 1,
		ID:            "jarvis.discovery.default",
		Criteria: []evidence.Criterion{
			{
				ID:       "outcome-success",
				Fact:     "outcome.kind",
				Required: true,
				Predicate: evidence.Predicate{
					Op:    "equals",
					Value: json.RawMessage(`"success"`),
				},
			},
		},
	}
	return json.MarshalIndent(contract, "", "  ")
}

func (a *App) loadDiscoveryContract(contractPath string) ([]byte, error) {
	if contractPath == "" {
		return defaultDiscoveryContract()
	}
	raw, err := readBounded(a.resolve(contractPath), workflow.MaxArtifactBytes)
	if err != nil {
		return nil, err
	}
	var doc evidence.Contract
	if err = workflow.DecodeStrict(raw, &doc); err != nil {
		return nil, err
	}
	if doc.SchemaVersion != 1 || len(doc.Criteria) == 0 {
		return nil, errors.New("independent acceptance contract required")
	}
	return raw, nil
}

func discoveryInitialProgram(application string) (*workflow.Program, error) {
	if application == "" {
		return nil, errors.New("discovery requires the profile application")
	}
	cap := workflow.Capability{
		SchemaVersion: 1,
		ID:            "discovery.session",
		Revision:      "0",
		Application:   application,
		Description:   "Scoped discovery session",
		Targets: map[string]workflow.Selector{
			"status": {
				Strategies: []workflow.Selector{{Role: "text_field", Name: "Status"}},
				Rationale:  "Discovery session status anchor",
				Stability:  "semantic",
			},
		},
		Outputs:  []workflow.OutputDecl{},
		Outcomes: []workflow.OutcomeDef{{ID: "success", Kind: "success", Description: "Discovery completed", Outputs: []string{}}},
		Steps: []workflow.Step{
			{ID: "conclude_success", Kind: "conclude", Outcome: "success"},
		},
		Limits: workflow.DefaultLimits(),
	}
	raw, err := json.Marshal(cap)
	if err != nil {
		return nil, err
	}
	return workflow.Compile(raw)
}

func attachDiscoveryBinding(dir string, recorder *Recorder, binding tenantBinding) error {
	recorder.SetPolicySHA256(binding.PolicySHA256)
	if err := writeAtomic(filepath.Join(dir, "binding.json"), binding.BindingBytes); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, "policy.json"), binding.PolicyBytes); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, "policy.sha256"), []byte(binding.PolicySHA256+"\n")); err != nil {
		return err
	}
	if len(binding.OverlayBytes) > 0 {
		if err := writeAtomic(filepath.Join(dir, "overlay.json"), binding.OverlayBytes); err != nil {
			return err
		}
	}
	return nil
}

func newDiscoveryRecorder(dir string, binding tenantBinding, contract []byte, session computer.Session, operator string) (*Recorder, error) {
	initial, err := discoveryInitialProgram(binding.Profile.Application)
	if err != nil {
		return nil, err
	}
	recorder, err := NewRecorder(dir, initial, contract, session, binding.PolicySHA256)
	if err != nil {
		return nil, err
	}
	if err = writeOperatorSidecar(dir, operator); err != nil {
		recorder.file.Close()
		return nil, err
	}
	if err = attachDiscoveryBinding(dir, recorder, binding); err != nil {
		recorder.file.Close()
		return nil, err
	}
	return recorder, nil
}

// discoveryPublishResult is the end state a published capability declares. The
// steps in it ran one by one, but its conclusion was never reached by a run, so
// a verifier can hold this result to the contract's outputs and not to its
// outcome. discovery.json says so with outcome_basis "declared".
func discoveryPublishResult(published *workflow.Program, session computer.Session, lastResult computer.RunResult) computer.RunResult {
	res := lastResult
	res.Error = ""
	res.State.RunID = session.RunID
	res.State.SessionID = session.ID
	res.State.Epoch = session.Epoch
	outcomeID := ""
	for _, o := range published.Capability().Outcomes {
		if o.Kind == "success" {
			outcomeID = o.ID
			break
		}
	}
	if outcomeID != "" {
		res.State.Phase = workflow.Concluded
		res.State.Outcome = outcomeID
	} else {
		res.State.Phase = workflow.Completed
	}
	return res
}

// discoveryLock is what a discovery's evidence is held to: the verifier pinned
// when the App started and the policy the run was admitted under.
type discoveryLock struct {
	Verifier, VerifierSHA256, PolicySHA256 string
}

// request binds one run to its held-out lock. Every verification of a
// discovery, at publication and later through jarvis.evidence.verify, uses it.
func (l discoveryLock) request(evidenceDir, contractSHA, capabilitySHA string, session computer.Session, epoch uint64) (evidence.Request, evidence.HeldOutLock) {
	return evidence.Request{
		Binary:           l.Verifier,
		ContractPath:     filepath.Join(evidenceDir, "contract.json"),
		BundlePath:       filepath.Join(evidenceDir, "bundle.json"),
		ArtifactsRoot:    evidenceDir,
		PolicyPath:       filepath.Join(evidenceDir, "policy.json"),
		ContractSHA256:   contractSHA,
		CapabilitySHA256: capabilitySHA,
		RunID:            session.RunID,
		SessionID:        session.ID,
		Epoch:            epoch,
	}, evidence.HeldOutLock{
		VerifierSHA256:   l.VerifierSHA256,
		ContractSHA256:   contractSHA,
		CapabilitySHA256: capabilitySHA,
		PolicySHA256:     l.PolicySHA256,
	}
}

func verifyDiscoveryBundle(ctx context.Context, pinned discoveryLock, recorder *Recorder, evidenceDir string, contract []byte, published *workflow.Program, session computer.Session, result computer.RunResult) (evidence.Report, evidence.Request, evidence.HeldOutLock, error) {
	if err := recorder.SetProgram(published, true); err != nil {
		return evidence.Report{}, evidence.Request{}, evidence.HeldOutLock{}, err
	}
	if err := recorder.Flush(result, nil); err != nil {
		return evidence.Report{}, evidence.Request{}, evidence.HeldOutLock{}, err
	}
	epoch, _ := recorder.admission()
	expected, lock := pinned.request(evidenceDir, digest(contract), published.Digest(), session, epoch)
	report, verifyErr := evidence.VerifyAgainstHeldOutLock(ctx, expected, lock)
	if verifyErr == nil || report.SchemaVersion != 0 || report.Verdict != "" || report.RunID != "" || len(report.Issues) > 0 || len(report.Criteria) > 0 || report.OK {
		if err := writeJSON(filepath.Join(evidenceDir, "verification.json"), report); err != nil {
			return report, expected, lock, err
		}
	}
	if verifyErr != nil {
		return report, expected, lock, verifyErr
	}
	if !report.OK {
		return report, expected, lock, errors.New("discovery verification report not ok")
	}
	if report.Verdict != "passed" {
		return report, expected, lock, fmt.Errorf("discovery verification %s", report.Verdict)
	}
	return report, expected, lock, nil
}
