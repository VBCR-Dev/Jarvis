package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const DiscoveryModel = "gemini-3.8-flash"
const DiscoveryPromptRevision = "jarvis-desktop-v2"

const (
	discoveryMaxModelSteps  = 40
	discoveryMaxActions     = 40
	discoveryBudgetTimeout  = 250 * time.Millisecond
	defaultDiscoveryTimeout = 15 * time.Minute
	// MaxDiscoveryTimeout is the former fixed discovery limit; a caller may
	// shorten it but not extend it.
	MaxDiscoveryTimeout = defaultDiscoveryTimeout
)

type DiscoveryRequest struct {
	Tenant        string                    `json:"tenant"`
	Task          string                    `json:"task"`
	Inputs        map[string]workflow.Value `json:"inputs"`
	PID           uint32                    `json:"pid,omitempty"`
	ResumeSession string                    `json:"resume_session,omitempty"`
	Provider      string                    `json:"provider,omitempty"`
	Fixture       string                    `json:"fixture,omitempty"`
	TimeoutMS     int64                     `json:"timeout_ms,omitempty"`
	PlannerModel  string                    `json:"planner_model,omitempty"`
	DoneModel     string                    `json:"done_model,omitempty"`
	RiskModel     string                    `json:"risk_model,omitempty"`
}

type discoveryGetRequest struct {
	RunID              string `json:"run_id"`
	CursorRecords      int    `json:"cursor_records,omitempty"`
	KnownObservationID string `json:"known_observation_id,omitempty"`
	OmitScreenshot     bool   `json:"omit_screenshot,omitempty"`
}

func (a *App) configureDiscovery(r *serve.Router) error {
	if err := r.Register("jarvis.discovery.start", handler(func(_ context.Context, p DiscoveryRequest) (runID, error) {
		id, err := a.Discover(p)
		return runID{id}, err
	})); err != nil {
		return err
	}
	return r.Register("jarvis.discovery.get", handler(func(_ context.Context, p discoveryGetRequest) (RunView, error) {
		return a.runView(p.RunID, p.CursorRecords, nil, viewOptions{
			KnownObservationID: p.KnownObservationID,
			OmitScreenshot:     p.OmitScreenshot,
		})
	}))
}
func (a *App) Discover(req DiscoveryRequest) (string, error) {
	if err := a.ctx.Err(); err != nil {
		return "", err
	}
	timeout, err := validateTimeoutMS(req.TimeoutMS, MaxDiscoveryTimeout)
	if err != nil {
		return "", err
	}
	if timeout == 0 {
		timeout = defaultDiscoveryTimeout
	}
	if req.Tenant != "north" && req.Tenant != "south" {
		return "", errors.New("tenant must be north or south")
	}
	if req.Task == "" || len(req.Task) > 8192 {
		return "", errors.New("task must contain 1..8192 bytes")
	}
	providerKind, err := normalizeDiscoveryProvider(req.Provider)
	if err != nil {
		return "", err
	}
	req.Provider = providerKind
	if providerKind == DiscoveryProviderGemini {
		if _, err := a.credentials.Resolve("gemini"); err != nil {
			return "", errors.New("Gemini credential unavailable; enter it locally in the workbench or set GEMINI_API_KEY for this process")
		}
	} else if req.Fixture != "" {
		// An empty fixture path means the embedded transcript, which needs no
		// admission check. Only an explicitly supplied file is validated here.
		if _, err := resolveDiscoveryFixture(req.Fixture); err != nil {
			return "", err
		}
	}
	binding, err := a.profile(req.Tenant)
	if err != nil {
		return "", err
	}
	if _, err = sensitiveInputs(binding.Profile, req.Inputs); err != nil {
		return "", err
	}
	ctx, e, inputs, err := a.admitRun(runAdmission{
		phase:   "discovering",
		timeout: timeout,
		inputs:  req.Inputs,
	})
	if err != nil {
		return "", err
	}
	req.Inputs = inputs
	id := e.view.RunID
	e.mu.Lock()
	e.view.DiscoveryProgress = &DiscoveryProgress{
		MaxModelSteps: discoveryMaxModelSteps,
		MaxActions:    discoveryMaxActions,
		Budget:        discoveryBudgetSummary(budget.Snapshot{}),
	}
	e.mu.Unlock()
	go a.discover(ctx, e, req)
	return id, nil
}
func (a *App) discover(ctx context.Context, e *runEntry, req DiscoveryRequest) {
	var failure error
	defer func() {
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(failure, context.DeadlineExceeded)
		a.finishRun(e, func(e *runEntry) {
			e.run = nil
			if timedOut {
				e.view.TimedOut = true
				failure = timeoutFailure(e.timeout, failure)
			}
			finishDiscoveryView(&e.view, failure)
		})
	}()
	if err := os.MkdirAll(e.view.EvidenceDir, 0700); err != nil {
		failure = err
		return
	}
	if err := writeOperatorSidecar(e.view.EvidenceDir, a.cfg.Operator); err != nil {
		failure = err
		return
	}
	journal, err := openDesktopJournal(e.view.EvidenceDir)
	if err != nil {
		failure = err
		return
	}
	writer := &discoveryWriter{journal: journal}
	defer func() {
		if err := writer.finish(e.view.RunID); err != nil {
			failure = errors.Join(failure, err)
		}
	}()
	record := a.discoverySink(writer, e)
	ledger, err := openCampaignLedger(ctx, a.cfg.Root)
	if err != nil {
		failure = err
		return
	}
	if summary, ok := refreshDiscoveryBudget(ctx, ledger); ok {
		e.mu.Lock()
		if e.view.DiscoveryProgress != nil {
			e.view.DiscoveryProgress.Budget = summary
			e.view.DiscoveryProgress.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
		}
		e.mu.Unlock()
	}
	binding, err := a.profile(req.Tenant)
	if err != nil {
		failure = err
		return
	}
	bs, err := a.openBankSession(ctx, bankSessionOptions{
		RunID:           e.view.RunID,
		Tenant:          req.Tenant,
		PID:             req.PID,
		BankDirName:     e.view.RunID,
		ReadOnlyTargets: binding.Profile.ReadOnlyTargets,
		ExpectedTitle:   binding.Profile.WindowTitle,
		OnAdmission: func(admission computer.AttachmentReadiness) {
			e.mu.Lock()
			e.view.Admission = admission
			e.mu.Unlock()
		},
		MismatchError: func(string) error {
			return errors.New("discovery attachment does not match the trusted tenant profile")
		},
	})
	if err != nil {
		failure = err
		return
	}
	defer bs.close(&failure, nil)
	client, s := bs.client, bs.session
	e.mu.Lock()
	e.session = s
	e.mu.Unlock()
	scrubber := credentials.NewScrubber()
	scrubber.WatchAll(a.credentials)
	privacy := bankPrivacy(binding.Policy, req.Inputs)
	privacy.PID = s.Window.PID
	privacy.WindowID = s.Window.ID
	e.mu.Lock()
	e.privacy = privacy
	e.mu.Unlock()
	params, err := sensitiveInputs(binding.Profile, req.Inputs)
	if err != nil {
		failure = err
		return
	}
	clean := func(text string) string {
		return redactWatched(scrubber.Clean(text), privacy.Watched)
	}
	log := session.NewLog()
	if req.ResumeSession != "" {
		raw, err := readBounded(a.resolve(req.ResumeSession), 32<<20)
		if err != nil {
			failure = err
			return
		}
		var events []session.Event
		if err = json.Unmarshal(raw, &events); err != nil {
			failure = err
			return
		}
		log, err = session.RestoreSensitiveLog(events, clean)
		if err != nil {
			failure = err
			return
		}
	}
	log.SetSensitiveScrubber(clean)
	provider, fixtureUsed, err := newDiscoveryLLMProvider(req.Provider, req.Fixture, func() (credentials.Secret, error) { return a.credentials.Resolve("gemini") }, ledger)
	if err != nil {
		failure = err
		return
	}
	models := resolveDiscoveryModels(req)
	system := discoverySystemPrompt(DiscoveryPromptRevision)
	wakeup := NewAXWakeup()
	decider := newDiscoverySplitDecider(req.Provider, provider, models, clean)

	names := []string{}
	for _, p := range params {
		names = append(names, p.Name)
	}
	initialTask := clean(req.Task) + "\nAvailable input references: " + strings.Join(names, ", ")
	outcome, err := runStreamingDiscovery(ctx, streamingPlannerConfig{
		Provider:      provider,
		Models:        models,
		SystemPrompt:  system,
		MaxSteps:      discoveryMaxModelSteps,
		MaxActions:    discoveryMaxActions,
		MaxTokens:     8192,
		CoordMode:     CoordModePixels,
		Desktop:       client,
		Session:       &s,
		Privacy:       privacy,
		Application:   binding.Profile.Application,
		Params:        params,
		Inputs:        req.Inputs,
		Scrubber:      clean,
		Record:        record,
		PersistReconc: writer.reconciliation,
		LastActionID:  writer.lastActionID,
		Publish: func(cap workflow.Capability) ([]byte, error) {
			return writePublishedCapability(a, e, cap)
		},
		Ledger:  ledger,
		Log:     log,
		Entry:   e,
		Wakeup:  wakeup,
		Decider: decider,
	}, initialTask)
	if err != nil {
		failure = err
	}
	published := outcome.Published
	if !published && failure == nil {
		failure = errors.New("discovery ended without a compiled capability")
	}
	// A cancelled run must still record what it spent, so the evidence read
	// keeps the caller's values but not its cancellation; Snapshot bounds the
	// wait itself.
	snapshot, err := ledger.Snapshot(context.WithoutCancel(ctx))
	if err != nil && failure == nil {
		failure = err
	}
	e.mu.Lock()
	if p := e.view.DiscoveryProgress; p != nil {
		if outcome.Steps > p.ModelSteps {
			p.ModelSteps = outcome.Steps
		}
		p.ActiveTool = ""
		p.Usage = discoveryUsageFromLLM(outcome.Usage)
		p.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
		if err == nil {
			p.Budget = discoveryBudgetSummary(snapshot)
		}
	}
	e.mu.Unlock()
	metadata := struct {
		Model          string          `json:"model"`
		PlannerModel   string          `json:"planner_model"`
		DoneModel      string          `json:"done_model"`
		RiskModel      string          `json:"risk_model"`
		PromptRevision string          `json:"prompt_revision"`
		Provider       string          `json:"provider"`
		Fixture        string          `json:"fixture,omitempty"`
		Live           bool            `json:"live"`
		EvidenceClass  string          `json:"evidence_class"`
		Published      bool            `json:"published"`
		Steps          int             `json:"model_steps"`
		ToolCalls      int             `json:"tool_calls"`
		StreamRetries  int             `json:"stream_retries,omitempty"`
		Usage          llm.Usage       `json:"usage"`
		Budget         budget.Snapshot `json:"budget"`
		PriceRevision  string          `json:"price_revision"`
	}{models.Planner, models.Planner, models.Done, models.Risk, DiscoveryPromptRevision, req.Provider, fixtureUsed, discoveryLive(req.Provider), discoveryEvidenceClass(req.Provider), published, outcome.Steps, outcome.ToolCalls, outcome.StreamRetries, outcome.Usage, snapshot, campaignPriceRevision}
	if err := writeJSON(filepath.Join(e.view.EvidenceDir, "discovery.json"), metadata); err != nil && failure == nil {
		failure = err
	}
	public, publicErr := log.PublicEvents()
	if publicErr != nil && failure == nil {
		failure = publicErr
	}
	if publicErr == nil {
		if err := writeJSON(filepath.Join(e.view.EvidenceDir, "model-session.json"), public); err != nil && failure == nil {
			failure = err
		}
	}
	if err := writeJSON(filepath.Join(a.cfg.Root, ".local", "discovery", e.view.RunID, "session.json"), log.Events()); err != nil && failure == nil {
		failure = err
	}
	// Validate that the saved representation can actually be restored. Live
	// save/restore provider continuation is a separate qualification scenario.
	if _, err := session.RestoreLog(log.Events()); err != nil && failure == nil {
		failure = err
	}
}

func finishDiscoveryView(view *RunView, failure error) {
	view.Finished = true
	if failure != nil {
		view.Error = failure.Error()
		if view.State.Phase != workflow.Unknown && view.State.Phase != workflow.Cancelled {
			view.State.Phase = workflow.Failed
		}
	} else {
		if view.State.Phase != workflow.Unknown && view.State.Phase != workflow.Cancelled {
			view.State.Phase = workflow.Completed
		}
	}
}

func discoveryUsageFromLLM(u llm.Usage) DiscoveryUsage {
	return DiscoveryUsage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		ReasoningTokens:  u.ReasoningTokens,
	}
}

func refreshDiscoveryBudget(ctx context.Context, ledger *budget.Ledger) (DiscoveryBudgetSummary, bool) {
	if ledger == nil {
		return DiscoveryBudgetSummary{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	bctx, cancel := context.WithTimeout(ctx, discoveryBudgetTimeout)
	defer cancel()
	snap, err := ledger.Snapshot(bctx)
	if err != nil {
		return DiscoveryBudgetSummary{}, false
	}
	return discoveryBudgetSummary(snap), true
}

func attachDiscoveryTelemetry(b *bus.Bus, log *session.Log, ledger *budget.Ledger, e *runEntry) error {
	if _, err := bus.OnWaterfall(b, func(ev agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
		summary, hasBudget := refreshDiscoveryBudget(ev.Ctx, ledger)
		e.mu.Lock()
		if p := e.view.DiscoveryProgress; p != nil {
			p.ModelSteps = ev.Step
			p.ActiveTool = ""
			p.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
			if hasBudget {
				p.Budget = summary
			}
		}
		e.mu.Unlock()
		return next(ev)
	}); err != nil {
		return err
	}
	if _, err := bus.OnWaterfall(b, func(ev tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
		summary, hasBudget := refreshDiscoveryBudget(ev.Ctx, ledger)
		e.mu.Lock()
		if p := e.view.DiscoveryProgress; p != nil {
			p.ActiveTool = ev.Call.Name
			p.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
			if hasBudget {
				p.Budget = summary
			}
		}
		e.mu.Unlock()
		return next(ev)
	}); err != nil {
		return err
	}
	if _, err := bus.OnWaterfall(b, func(ev tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
		ev = next(ev)
		status := "ok"
		if ev.Result.IsError {
			status = "error"
		}
		e.mu.Lock()
		if p := e.view.DiscoveryProgress; p != nil {
			p.ActiveTool = ""
			p.LastTool = ev.Call.Name
			p.LastToolStatus = status
			p.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
		}
		e.mu.Unlock()
		return ev
	}); err != nil {
		return err
	}
	if log != nil {
		log.Observe(func(ev session.Event) {
			if ev.Type != session.StepEnd || len(ev.Data) == 0 {
				return
			}
			var data session.StepEndData
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				return
			}
			e.mu.Lock()
			if p := e.view.DiscoveryProgress; p != nil {
				p.Usage.InputTokens += data.Usage.InputTokens
				p.Usage.OutputTokens += data.Usage.OutputTokens
				p.Usage.CacheReadTokens += data.Usage.CacheReadTokens
				p.Usage.CacheWriteTokens += data.Usage.CacheWriteTokens
				p.Usage.ReasoningTokens += data.Usage.ReasoningTokens
				p.ElapsedMS = max(time.Since(e.startedAt).Milliseconds(), 0)
			}
			e.mu.Unlock()
		})
	}
	return nil
}
func stopDiscoveryAfterStep(cancel context.CancelFunc, result computer.RunResult, runErr error) error {
	if runErr == nil && result.State.Phase == workflow.Completed {
		return nil
	}
	cancel()
	return errors.Join(runErr, fmt.Errorf("discovery stopped after executed step ended %s: %s", result.State.Phase, result.State.Reason))
}
func encodeImage(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
