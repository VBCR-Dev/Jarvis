package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// ExecuteRequest drives the unified adaptive execution router (jarvis run /
// jarvis.run.execute) across off-desktop tiers, native UI replay tiers, and
// optional bounded discovery fallback.
type ExecuteRequest struct {
	CapabilityPath    string                    `json:"capability_path"`
	ContractPath      string                    `json:"contract_path"`
	Tenant            string                    `json:"tenant"`
	Inputs            map[string]workflow.Value `json:"inputs"`
	PID               uint32                    `json:"pid,omitempty"`
	Fault             string                    `json:"fault,omitempty"`
	Variant           string                    `json:"variant,omitempty"`
	Assisted          bool                      `json:"assisted,omitempty"`
	Tier              string                    `json:"tier,omitempty"`
	AllowDiscovery    bool                      `json:"allow_discovery,omitempty"`
	DiscoveryTask     string                    `json:"discovery_task,omitempty"`
	DiscoveryProvider string                    `json:"discovery_provider,omitempty"`
	DiscoveryFixture  string                    `json:"discovery_fixture,omitempty"`
	TimeoutMS         int64                     `json:"timeout_ms,omitempty"`
}

// Execute compiles the capability for req.Tenant, consults persistent telemetry
// to rank execution tiers, admits the run (acquiring the desktop lock only when
// UI steps are needed), and automatically falls back from a failing off-desktop
// tier to the capability's UI replay tier (and optionally bounded discovery).
func (a *App) Execute(req ExecuteRequest) (string, error) {
	if err := a.ctx.Err(); err != nil {
		return "", err
	}
	timeout, err := validateTimeoutMS(req.TimeoutMS, MaxRunTimeout)
	if err != nil {
		return "", err
	}
	if req.Tenant != "north" && req.Tenant != "south" {
		return "", errors.New("tenant must be north or south")
	}
	switch req.Fault {
	case "", "none", "overlay", "delay", "missing-control", "duplicate-control", "commit-noop", "false-ack", "crash-after-commit", "permission-denied", "session-expired":
	default:
		return "", errors.New("unsupported bank fault")
	}
	switch req.Variant {
	case "", "none", "renamed-controls":
	default:
		return "", errors.New("unsupported bank variant")
	}
	if req.Variant == "renamed-controls" && req.Tenant != "south" {
		return "", errors.New("renamed-controls variant requires south tenant")
	}
	p, binding, err := a.CompileForTenant(req.CapabilityPath, req.Tenant)
	if err != nil {
		return "", err
	}
	if err = p.ValidateInputs(req.Inputs); err != nil {
		return "", err
	}
	contract, err := readBounded(a.resolve(req.ContractPath), workflow.MaxArtifactBytes)
	if err != nil {
		return "", err
	}
	var contractDoc evidence.Contract
	if err = workflow.DecodeStrict(contract, &contractDoc); err != nil {
		return "", err
	}
	if contractDoc.SchemaVersion != 1 || len(contractDoc.Criteria) == 0 {
		return "", errors.New("independent acceptance contract required")
	}

	var plan []tierCandidate
	if req.Tier != "" {
		if len(p.TierNames()) == 0 {
			return "", fmt.Errorf("capability %s declares no named tiers", p.Capability().ID)
		}
		found := false
		for _, t := range p.Capability().Tiers {
			if t.Name == req.Tier {
				plan = []tierCandidate{{Name: t.Name, Kind: t.Kind}}
				found = true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("unknown execution tier %q", req.Tier)
		}
	} else {
		plan = a.rankExecutionTiers(p)
	}

	primaryProg, err := materializeTier(p, plan[0])
	if err != nil {
		return "", err
	}
	headless := !primaryProg.HasUISteps()
	ctx, entry, inputs, err := a.admitRun(runAdmission{
		phase:             "admitted",
		timeout:           timeout,
		program:           primaryProg,
		assisted:          req.Assisted,
		programGeneration: 1,
		inputs:            req.Inputs,
		headless:          headless,
		executionTier:     plan[0].Name,
	})
	if err != nil {
		return "", err
	}
	req.Inputs = inputs
	id := entry.view.RunID
	go a.executeRouted(ctx, entry, p, plan, binding, contract, req)
	return id, nil
}

func materializeTier(p *workflow.Program, cand tierCandidate) (*workflow.Program, error) {
	if len(p.TierNames()) == 0 {
		return p, nil
	}
	return p.SelectTier(cand.Name)
}

func (a *App) executeRouted(ctx context.Context, e *runEntry, base *workflow.Program, plan []tierCandidate, binding tenantBinding, contract []byte, req ExecuteRequest) {
	var failure error
	defer func() {
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(failure, context.DeadlineExceeded)
		a.finishRun(e, func(e *runEntry) {
			if timedOut {
				e.view.TimedOut = true
				failure = timeoutFailure(e.timeout, failure)
			}
			if failure != nil {
				e.view.Error = failure.Error()
			}
		})
	}()

	startReq := StartRequest{
		CapabilityPath: req.CapabilityPath,
		ContractPath:   req.ContractPath,
		Tenant:         req.Tenant,
		Inputs:         req.Inputs,
		PID:            req.PID,
		Fault:          req.Fault,
		Variant:        req.Variant,
		Assisted:       req.Assisted,
		TimeoutMS:      req.TimeoutMS,
	}

	for idx, cand := range plan {
		tierProg, err := materializeTier(base, cand)
		if err != nil {
			failure = err
			return
		}
		if idx > 0 {
			// Fallback transition: update run metadata and use a fresh
			// evidence subdirectory for the fallback tier so each tier keeps
			// its own immutable bundle.json.
			e.mu.Lock()
			e.run = nil
			e.program = tierProg
			e.view.Capability = tierProg.Capability()
			e.view.ExecutionTier = cand.Name
			e.view.Report = nil
			e.view.EvidenceDir = filepath.Join(a.cfg.Root, "evidence", "private", e.view.RunID+"-"+cand.Name)
			e.mu.Unlock()
		}
		if !tierProg.HasUISteps() {
			err = a.executeOffDesktopTier(ctx, e, tierProg, binding, contract, startReq, cand.Name)
		} else {
			if err = a.acquireDesktopLock(e.view.RunID); err == nil {
				err = a.executeUIRun(ctx, e, tierProg, binding, contract, startReq)
			}
		}
		if err == nil {
			failure = nil
			return
		}
		failure = err
		// If a human denied a change-effect step, fail closed — never bypass
		// human denial by falling back to another tier.
		e.mu.Lock()
		phase := e.view.State.Phase
		cause := e.view.State.Cause
		e.mu.Unlock()
		if phase == workflow.Cancelled && cause == workflow.FailureHumanDenied {
			return
		}
		if idx+1 < len(plan) {
			reason := fmt.Sprintf("tier %s (%s) failed: %v", cand.Name, cand.Kind, err)
			e.mu.Lock()
			e.view.FallbackReason = reason
			e.mu.Unlock()
		}
	}

	// Optional bounded discovery fallback after all compiled tiers fail.
	if failure != nil && req.AllowDiscovery && ctx.Err() == nil {
		reason := fmt.Sprintf("compiled tiers failed (%v); escalating to bounded discovery", failure)
		e.mu.Lock()
		e.view.FallbackReason = reason
		e.view.ExecutionTier = "discovery"
		e.mu.Unlock()
		// Release desktop lock if held by this run so Discover can admit its own run cleanly.
		a.mu.Lock()
		if a.active == e.view.RunID {
			a.active = ""
		}
		a.mu.Unlock()
		task := req.DiscoveryTask
		if task == "" {
			task = base.Capability().Description
		}
		discID, err := a.Discover(DiscoveryRequest{
			Tenant:    req.Tenant,
			Task:      task,
			Inputs:    req.Inputs,
			PID:       req.PID,
			Provider:  req.DiscoveryProvider,
			Fixture:   req.DiscoveryFixture,
			TimeoutMS: req.TimeoutMS,
		})
		if err != nil {
			failure = fmt.Errorf("%w (discovery fallback failed: %v)", failure, err)
			return
		}
		discView, err := a.Wait(ctx, discID)
		if err != nil {
			failure = fmt.Errorf("%w (discovery fallback wait: %v)", failure, err)
			return
		}
		if discView.Error != "" {
			failure = fmt.Errorf("%w (discovery fallback error: %s)", failure, discView.Error)
			return
		}
		e.mu.Lock()
		e.view.State = discView.State
		e.view.Report = discView.Report
		e.view.DiscoveryProgress = discView.DiscoveryProgress
		e.mu.Unlock()
		failure = nil
	}
}

func (a *App) executeOffDesktopTier(ctx context.Context, e *runEntry, p *workflow.Program, binding tenantBinding, contract []byte, req StartRequest, tierName string) error {
	tierStart := time.Now()
	session := computer.Session{
		ID:    e.view.RunID + ":headless",
		RunID: e.view.RunID,
		Epoch: 1,
	}
	e.mu.Lock()
	evidenceDir := e.view.EvidenceDir
	e.mu.Unlock()
	recorder, err := NewRecorder(evidenceDir, p, contract, session, binding.PolicySHA256)
	if err != nil {
		return err
	}
	if err = writeOperatorSidecar(evidenceDir, a.cfg.Operator); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeAtomic(filepath.Join(evidenceDir, "binding.json"), binding.BindingBytes); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeAtomic(filepath.Join(evidenceDir, "policy.json"), binding.PolicyBytes); err != nil {
		recorder.file.Close()
		return err
	}
	if err = writeAtomic(filepath.Join(evidenceDir, "policy.sha256"), []byte(binding.PolicySHA256+"\n")); err != nil {
		recorder.file.Close()
		return err
	}
	e.mu.Lock()
	e.session = session
	e.expected = evidence.Request{
		Binary:           a.cfg.Verifier,
		ContractPath:     filepath.Join(evidenceDir, "contract.json"),
		BundlePath:       filepath.Join(evidenceDir, "bundle.json"),
		ArtifactsRoot:    evidenceDir,
		ContractSHA256:   digest(contract),
		CapabilitySHA256: p.Digest(),
		RunID:            session.RunID,
		SessionID:        session.ID,
		Epoch:            session.Epoch,
	}
	e.mu.Unlock()

	onRecord := a.replaySink(recorder, e)
	privacy := bankPrivacy(binding.Policy, req.Inputs)
	e.mu.Lock()
	e.privacy = privacy
	e.mu.Unlock()

	run, err := computer.StartRun(ctx, computer.RunOptions{
		Program:    p,
		Inputs:     req.Inputs,
		Desktop:    nil,
		Session:    session,
		Privacy:    privacy,
		OffDesktop: binding.Policy.OffDesktopPolicy(),
		OnRecord:   onRecord,
		Assisted:   req.Assisted,
	})
	if err != nil {
		recorder.file.Close()
		a.recordTierFailure(e, p, req.Tenant, tierName, "off_desktop", tierStart, err)
		return err
	}
	e.mu.Lock()
	e.run = run
	e.mu.Unlock()

	result, runErr := run.Wait(context.Background())
	if err = recorder.Finish(result, run.Interventions()); err != nil {
		a.recordTierFailure(e, p, req.Tenant, tierName, "off_desktop", tierStart, err)
		return err
	}
	e.mu.Lock()
	e.view.State = result.State
	e.view.Observation = run.Observation()
	expected := e.expected
	e.mu.Unlock()

	var tierErr error
	if runErr != nil {
		tierErr = runErr
	} else if result.State.Phase != workflow.Completed && result.State.Phase != workflow.Concluded {
		reason := result.State.Reason
		if reason == "" {
			reason = string(result.State.Phase)
		}
		tierErr = errors.New(reason)
	}

	var report evidence.Report
	if tierErr == nil {
		report, err = evidence.Verify(ctx, expected)
		if err != nil {
			tierErr = err
		} else {
			if err = writeJSON(filepath.Join(evidenceDir, "verification.json"), report); err != nil {
				tierErr = err
			}
			e.mu.Lock()
			e.view.Report = &report
			e.mu.Unlock()
			if report.Verdict != "passed" {
				tierErr = fmt.Errorf("evidence verification verdict: %s", report.Verdict)
			}
		}
	}

	latency := max(time.Since(tierStart).Milliseconds(), 0)
	errMsg := ""
	if tierErr != nil {
		errMsg = tierErr.Error()
	}
	_ = a.RecordTelemetry(TelemetryRecord{
		RunID:            e.view.RunID,
		CapabilityID:     p.Capability().ID,
		CapabilitySHA256: p.Digest(),
		Revision:         p.Capability().Revision,
		Tenant:           req.Tenant,
		TierName:         tierName,
		TierKind:         "off_desktop",
		Succeeded:        tierErr == nil,
		Verified:         report.OK && report.Verdict == "passed",
		Verdict:          report.Verdict,
		LatencyMillis:    latency,
		Error:            errMsg,
	})
	return tierErr
}

func (a *App) recordTierFailure(e *runEntry, p *workflow.Program, tenant, tierName, tierKind string, started time.Time, err error) {
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	_ = a.RecordTelemetry(TelemetryRecord{
		RunID:            e.view.RunID,
		CapabilityID:     p.Capability().ID,
		CapabilitySHA256: p.Digest(),
		Revision:         p.Capability().Revision,
		Tenant:           tenant,
		TierName:         tierName,
		TierKind:         tierKind,
		Succeeded:        false,
		Verified:         false,
		LatencyMillis:    max(time.Since(started).Milliseconds(), 0),
		Error:            errMsg,
	})
}
