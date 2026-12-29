package app

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	// DefaultSemanticThreshold is the minimum bounded semantic similarity score
	// required for Stage-2 semantic routing to select a cached capability.
	DefaultSemanticThreshold = 0.55

	// Route constants reported in TaskRunResult.Route.
	RouteReplayExact       = "replay_exact"
	RouteReplaySemantic    = "replay_semantic"
	RouteDiscoveryFallback = "discovery_fallback"
	RouteDiscoveryMiss     = "discovery_miss"
	RouteBlockedApproval   = "blocked_approval"
)

// TaskRunRequest is the unified execution request for `jarvis run` and
// `jarvis.task.run`. It orchestrates cache lookup, deterministic Manvi replay,
// drift detection, and LLM discovery fallback.
type TaskRunRequest struct {
	Tenant            string                    `json:"tenant"`
	Task              string                    `json:"task"`
	Inputs            map[string]workflow.Value `json:"inputs,omitempty"`
	ContractPath      string                    `json:"contract_path,omitempty"`
	CapabilityID      string                    `json:"capability_id,omitempty"`
	PID               uint32                    `json:"pid,omitempty"`
	Fault             string                    `json:"fault,omitempty"`
	Variant           string                    `json:"variant,omitempty"`
	Assisted          bool                      `json:"assisted,omitempty"`
	Unattended        bool                      `json:"unattended,omitempty"`
	Provider          string                    `json:"provider,omitempty"`
	Fixture           string                    `json:"fixture,omitempty"`
	ApprovalTokenPath string                    `json:"approval_token,omitempty"`
	ApproversPath     string                    `json:"approvers,omitempty"`
	SemanticThreshold float64                   `json:"semantic_threshold,omitempty"`
	TimeoutMS         int64                     `json:"timeout_ms,omitempty"`
}

// TaskRunResult reports how the unified router executed the task.
type TaskRunResult struct {
	RunID        string             `json:"run_id,omitempty"`
	Route        string             `json:"route"`
	CapabilityID string             `json:"capability_id,omitempty"`
	Revision     string             `json:"revision,omitempty"`
	Similarity   float64            `json:"similarity,omitempty"`
	FallbackFrom string             `json:"fallback_from,omitempty"`
	LLMCalls     int                `json:"llm_calls"`
	Stability    *catalog.Stability `json:"stability,omitempty"`
}

// TaskMatch describes a candidate capability matched by the two-stage router.
type TaskMatch struct {
	Stage          string // "exact" or "semantic"
	CapabilityID   string
	Revision       string
	CapabilityPath string
	CapabilitySHA  string
	Similarity     float64
	StabilityScore float64
	ReadOnly       bool
	Stability      *catalog.Stability
	Entry          TaskMemoryEntry
}

func (a *App) configureTaskRouter(r *serve.Router) error {
	return r.Register("jarvis.task.run", handler(func(ctx context.Context, p TaskRunRequest) (TaskRunResult, error) {
		return a.RunTask(ctx, p)
	}))
}

// MatchTask executes the two-stage matcher:
//   - Stage 1: exact (tenant, application, intent_hash) or explicit capability_id.
//   - Stage 2: bounded semantic similarity with strict confidence threshold.
//
// Every candidate is validated against the tenant's Application, Parameters,
// and PolicyDocument allowlists before being returned.
func (a *App) MatchTask(req TaskRunRequest, obs *computer.Observation) (*TaskMatch, error) {
	if req.Tenant != "north" && req.Tenant != "south" {
		return nil, errors.New("tenant must be north or south")
	}
	if strings.TrimSpace(req.Task) == "" || len(req.Task) > 8192 {
		return nil, errors.New("task must contain 1..8192 bytes")
	}
	binding, err := a.profile(req.Tenant)
	if err != nil {
		return nil, err
	}
	if _, _, err := resolveTaskInputs(binding.Profile, req.Inputs, true); err != nil {
		return nil, err
	}

	threshold := req.SemanticThreshold
	if threshold <= 0 {
		threshold = DefaultSemanticThreshold
	}
	if threshold > 1 {
		threshold = 1
	}

	clean := a.buildTaskScrubber(binding.Profile, req.Inputs)
	scrubbedTask := clean(req.Task)
	wantHash := IntentHash(req.Tenant, binding.Profile.Application, scrubbedTask)
	obsFP := FingerprintFromObservation(obs, clean)

	candidates, err := a.collectRoutingCandidates(req.Tenant, binding)
	if err != nil {
		return nil, err
	}

	var exactMatches []TaskMatch
	var semanticMatches []TaskMatch

	for _, cand := range candidates {
		// Guardrail 1: Application must match tenant profile.
		if cand.Application != binding.Profile.Application {
			continue
		}
		// Guardrail 2: Must compile cleanly for tenant (enforces PolicyDocument allowlist).
		prog, _, compErr := a.CompileForTenant(cand.CapabilityPath, req.Tenant)
		if compErr != nil {
			continue
		}
		// Guardrail 3: Capability parameters must accept the current request's inputs.
		if err := prog.ValidateInputs(req.Inputs); err != nil {
			continue
		}
		// Guardrail 4: Never route to a revoked catalog entry.
		catEntry, catErr := a.Catalog().Get(cand.CapabilityID, cand.Revision)
		if catErr == nil {
			if catEntry.Status == catalog.StatusRevoked {
				continue
			}
			if catEntry.Stability != nil {
				st := *catEntry.Stability
				cand.Stability = &st
			}
		}

		readOnly := isReadOnlyCapability(prog.Capability())
		stabScore := stabilityRankScore(cand.Stability)

		// Stage 1: Exact (tenant, application, intent_hash) or explicit capability ID.
		isExactHash := cand.Tenant == req.Tenant && cand.IntentHash != "" && cand.IntentHash == wantHash
		isExactID := req.CapabilityID != "" && cand.CapabilityID == req.CapabilityID
		if isExactHash || isExactID {
			exactMatches = append(exactMatches, TaskMatch{
				Stage:          "exact",
				CapabilityID:   cand.CapabilityID,
				Revision:       cand.Revision,
				CapabilityPath: cand.CapabilityPath,
				CapabilitySHA:  prog.Digest(),
				Similarity:     1.0,
				StabilityScore: stabScore,
				ReadOnly:       readOnly,
				Stability:      cand.Stability,
				Entry:          cand,
			})
			continue
		}

		// Stage 2: Bounded semantic similarity.
		sim := bestSemanticSimilarity(scrubbedTask, cand.TaskDescriptions, obsFP, cand.WindowFingerprint)
		if sim >= threshold {
			semanticMatches = append(semanticMatches, TaskMatch{
				Stage:          "semantic",
				CapabilityID:   cand.CapabilityID,
				Revision:       cand.Revision,
				CapabilityPath: cand.CapabilityPath,
				CapabilitySHA:  prog.Digest(),
				Similarity:     sim,
				StabilityScore: stabScore,
				ReadOnly:       readOnly,
				Stability:      cand.Stability,
				Entry:          cand,
			})
		}
	}

	sortMatches := func(list []TaskMatch) {
		slices.SortFunc(list, func(x, y TaskMatch) int {
			// Highest stability first, then highest similarity, then newest revision.
			if x.StabilityScore != y.StabilityScore {
				if x.StabilityScore > y.StabilityScore {
					return -1
				}
				return 1
			}
			if x.Similarity != y.Similarity {
				if x.Similarity > y.Similarity {
					return -1
				}
				return 1
			}
			return strings.Compare(y.Revision, x.Revision)
		})
	}

	if len(exactMatches) > 0 {
		sortMatches(exactMatches)
		m := exactMatches[0]
		return &m, nil
	}
	if len(semanticMatches) > 0 {
		sortMatches(semanticMatches)
		m := semanticMatches[0]
		return &m, nil
	}
	return nil, nil
}

func (a *App) collectRoutingCandidates(tenant string, binding tenantBinding) ([]TaskMemoryEntry, error) {
	memEntries, err := a.taskMemory.Entries()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]TaskMemoryEntry, 0, len(memEntries))
	for _, e := range memEntries {
		if e.Tenant != "" && e.Tenant != tenant {
			continue
		}
		key := e.CapabilityID + "@" + e.Revision
		seen[key] = true
		out = append(out, e)
	}
	// Also include registered catalog entries not yet indexed in task memory.
	catEntries, listErr := a.Catalog().List()
	var partial *catalog.PartialListError
	if listErr != nil && !errors.As(listErr, &partial) {
		return out, nil
	}
	for _, ce := range catEntries {
		key := ce.ID + "@" + ce.Revision
		if seen[key] || ce.Status == catalog.StatusRevoked {
			continue
		}
		prog, compErr := a.Compile(ce.Path)
		if compErr != nil {
			continue
		}
		c := prog.Capability()
		if c.Application != binding.Profile.Application {
			continue
		}
		descs := []string{}
		if strings.TrimSpace(c.Description) != "" {
			descs = append(descs, c.Description)
		}
		out = append(out, TaskMemoryEntry{
			Tenant:            tenant,
			Application:       c.Application,
			IntentHash:        IntentHash(tenant, c.Application, c.Description),
			TaskDescriptions:  descs,
			CapabilityID:      ce.ID,
			Revision:          ce.Revision,
			CapabilitySHA256:  ce.SHA256,
			CapabilityPath:    ce.Path,
			Parameters:        c.Parameters,
			ReadOnly:          isReadOnlyCapability(c),
			WindowFingerprint: FingerprintFromCapability(binding.Profile.WindowTitle, c),
			Stability:         ce.Stability,
		})
	}
	return out, nil
}

// RunTask executes a task through the unified router:
//  1. Matches against task memory & catalog (exact -> bounded semantic).
//  2. Enforces policy, read-only semantic guardrails, and human approval /
//     PromotionToken gates for mutating (effect:"change") capabilities.
//  3. Runs deterministic Manvi replay on cache hits (zero LLM calls).
//  4. On selector-drift replay failure, records the drift failure in stability
//     metrics, falls back to LLM discovery, and distills a new revision.
func (a *App) RunTask(ctx context.Context, req TaskRunRequest) (TaskRunResult, error) {
	if err := a.ctx.Err(); err != nil {
		return TaskRunResult{}, err
	}
	if ctx == nil {
		ctx = a.ctx
	}
	if req.Tenant != "north" && req.Tenant != "south" {
		return TaskRunResult{}, errors.New("tenant must be north or south")
	}
	if strings.TrimSpace(req.Task) == "" || len(req.Task) > 8192 {
		return TaskRunResult{}, errors.New("task must contain 1..8192 bytes")
	}
	binding, err := a.profile(req.Tenant)
	if err != nil {
		return TaskRunResult{}, err
	}
	clean := a.buildTaskScrubber(binding.Profile, req.Inputs)

	match, err := a.MatchTask(req, nil)
	if err != nil {
		return TaskRunResult{}, err
	}

	if match != nil {
		// Guardrail: Semantic routing must NEVER auto-execute mutating
		// capabilities (effect:"change"). Require exact capability ID
		// confirmation AND human promotion or a valid signed PromotionToken.
		if !match.ReadOnly {
			if match.Stage == "semantic" && req.CapabilityID != match.CapabilityID {
				return TaskRunResult{
					Route:        RouteBlockedApproval,
					CapabilityID: match.CapabilityID,
					Revision:     match.Revision,
					Similarity:   match.Similarity,
					LLMCalls:     0,
				}, fmt.Errorf("mutating capability %s revision %s contains change-effect steps and requires exact capability_id confirmation and human approval", match.CapabilityID, match.Revision)
			}
			if req.ApprovalTokenPath != "" {
				if _, tokErr := a.PromoteCatalogWithToken(match.CapabilityID, match.Revision, req.ApprovalTokenPath, req.ApproversPath); tokErr != nil {
					return TaskRunResult{
						Route:        RouteBlockedApproval,
						CapabilityID: match.CapabilityID,
						Revision:     match.Revision,
						Similarity:   match.Similarity,
						LLMCalls:     0,
					}, fmt.Errorf("mutating capability %s revision %s approval token rejected: %w", match.CapabilityID, match.Revision, tokErr)
				}
			}
			if req.Unattended {
				if gateErr := a.RequireApprovedForUnattended(match.CapabilityPath); gateErr != nil {
					return TaskRunResult{
						Route:        RouteBlockedApproval,
						CapabilityID: match.CapabilityID,
						Revision:     match.Revision,
						Similarity:   match.Similarity,
						LLMCalls:     0,
					}, fmt.Errorf("mutating capability %s revision %s blocked for unattended execution: %w", match.CapabilityID, match.Revision, gateErr)
				}
			}
		} else if req.Unattended {
			if gateErr := a.RequireApprovedForUnattended(match.CapabilityPath); gateErr != nil {
				return TaskRunResult{
					Route:        RouteBlockedApproval,
					CapabilityID: match.CapabilityID,
					Revision:     match.Revision,
					Similarity:   match.Similarity,
					LLMCalls:     0,
				}, gateErr
			}
		}

		// Execute deterministic Manvi replay (zero LLM calls).
		contractPath := req.ContractPath
		if contractPath == "" {
			contractPath = defaultContractForCapability(match.CapabilityID)
		}
		startReq := StartRequest{
			CapabilityPath: match.CapabilityPath,
			ContractPath:   contractPath,
			Tenant:         req.Tenant,
			Inputs:         req.Inputs,
			PID:            req.PID,
			Fault:          req.Fault,
			Variant:        req.Variant,
			Assisted:       req.Assisted,
			TimeoutMS:      req.TimeoutMS,
		}
		view, replayErr := a.executeReplayForRouter(ctx, startReq)
		prog, _ := a.Compile(match.CapabilityPath)
		firstAttempt, recoveries := extractReplayStats(view.Records)
		succeeded := replayErr == nil && view.Error == "" && view.State.Phase == workflow.Completed && (view.Report == nil || view.Report.Verdict == "passed")

		var updatedSt *catalog.Stability
		if prog != nil {
			if st, stErr := a.RecordReplayTelemetry(prog, succeeded, firstAttempt, recoveries, nil); stErr == nil {
				updatedSt = &st
			}
		}
		nonSens := extractNonSensitiveStrings(binding.Profile, req.Inputs)
		_ = a.taskMemory.AppendTrajectory(TrajectoryRecord{
			RunID:             view.RunID,
			Tenant:            req.Tenant,
			Application:       binding.Profile.Application,
			Task:              req.Task,
			Mode:              "replay",
			Succeeded:         succeeded,
			FailureReason:     replayFailureReason(view, replayErr),
			CapabilityID:      match.CapabilityID,
			Revision:          match.Revision,
			NonSensitiveVals:  nonSens,
			WindowFingerprint: FingerprintFromObservation(view.Observation, clean),
		}, clean)

		if succeeded {
			route := RouteReplaySemantic
			if match.Stage == "exact" {
				route = RouteReplayExact
			}
			// Index the newly observed phrasing so future exact matches hit Stage 1.
			if prog != nil {
				_ = a.taskMemory.UpsertEntry(TaskMemoryEntry{
					Tenant:            req.Tenant,
					Application:       binding.Profile.Application,
					IntentHash:        IntentHash(req.Tenant, binding.Profile.Application, clean(req.Task)),
					TaskDescriptions:  []string{req.Task},
					CapabilityID:      match.CapabilityID,
					Revision:          match.Revision,
					CapabilitySHA256:  match.CapabilitySHA,
					CapabilityPath:    match.CapabilityPath,
					Parameters:        prog.Capability().Parameters,
					ReadOnly:          match.ReadOnly,
					WindowFingerprint: match.Entry.WindowFingerprint,
					Stability:         updatedSt,
				}, clean)
			}
			return TaskRunResult{
				RunID:        view.RunID,
				Route:        route,
				CapabilityID: match.CapabilityID,
				Revision:     match.Revision,
				Similarity:   match.Similarity,
				LLMCalls:     0,
				Stability:    updatedSt,
			}, nil
		}

		// Replay failed (e.g., selector drift): fall back to LLM discovery.
		discView, discErr := a.executeDiscoveryForRouter(ctx, DiscoveryRequest{
			Tenant:    req.Tenant,
			Task:      req.Task,
			Inputs:    req.Inputs,
			PID:       req.PID,
			Provider:  req.Provider,
			Fixture:   req.Fixture,
			TimeoutMS: req.TimeoutMS,
		})
		res := TaskRunResult{
			RunID:        discView.RunID,
			Route:        RouteDiscoveryFallback,
			CapabilityID: match.CapabilityID,
			Revision:     match.Revision,
			FallbackFrom: view.RunID,
			LLMCalls:     discoveryLLMCalls(discView),
			Stability:    updatedSt,
		}
		if discView.Capability.ID != "" {
			res.CapabilityID = discView.Capability.ID
			res.Revision = discView.Capability.Revision
		}
		if discErr != nil {
			return res, discErr
		}
		if len(discView.Capability.Steps) > 0 {
			distillID := match.CapabilityID
			if discView.Capability.ID != "" {
				distillID = discView.Capability.ID
			}
			a.ScheduleDistillation(DistillInput{
				RunID:             discView.RunID,
				Tenant:            req.Tenant,
				Application:       binding.Profile.Application,
				Task:              req.Task,
				CapabilityID:      distillID,
				Description:       discView.Capability.Description,
				Parameters:        discView.Capability.Parameters,
				Targets:           discView.Capability.Targets,
				Steps:             discView.Capability.Steps,
				Outputs:           discView.Capability.Outputs,
				Outcomes:          discView.Capability.Outcomes,
				Recoveries:        discView.Capability.Recoveries,
				NonSensitiveVals:  nonSens,
				WindowFingerprint: FingerprintFromObservation(discView.Observation, clean),
				Scrubber:          clean,
			})
		}
		return res, nil
	}

	// Cache miss: run discovery and trigger distillation.
	discView, discErr := a.executeDiscoveryForRouter(ctx, DiscoveryRequest{
		Tenant:    req.Tenant,
		Task:      req.Task,
		Inputs:    req.Inputs,
		PID:       req.PID,
		Provider:  req.Provider,
		Fixture:   req.Fixture,
		TimeoutMS: req.TimeoutMS,
	})
	res := TaskRunResult{
		RunID:        discView.RunID,
		Route:        RouteDiscoveryMiss,
		CapabilityID: discView.Capability.ID,
		Revision:     discView.Capability.Revision,
		LLMCalls:     discoveryLLMCalls(discView),
	}
	if discErr != nil {
		return res, discErr
	}
	if len(discView.Capability.Steps) > 0 {
		a.ScheduleDistillation(DistillInput{
			RunID:             discView.RunID,
			Tenant:            req.Tenant,
			Application:       binding.Profile.Application,
			Task:              req.Task,
			CapabilityID:      discView.Capability.ID,
			Description:       discView.Capability.Description,
			Parameters:        discView.Capability.Parameters,
			Targets:           discView.Capability.Targets,
			Steps:             discView.Capability.Steps,
			Outputs:           discView.Capability.Outputs,
			Outcomes:          discView.Capability.Outcomes,
			Recoveries:        discView.Capability.Recoveries,
			NonSensitiveVals:  extractNonSensitiveStrings(binding.Profile, req.Inputs),
			WindowFingerprint: FingerprintFromObservation(discView.Observation, clean),
			Scrubber:          clean,
		})
	}
	return res, nil
}

func (a *App) executeReplayForRouter(ctx context.Context, req StartRequest) (RunView, error) {
	if a.routerReplayHook != nil {
		return a.routerReplayHook(ctx, req)
	}
	id, err := a.Start(req)
	if err != nil {
		return RunView{}, err
	}
	return a.Wait(ctx, id)
}

func (a *App) executeDiscoveryForRouter(ctx context.Context, req DiscoveryRequest) (RunView, error) {
	if a.routerDiscoveryHook != nil {
		return a.routerDiscoveryHook(ctx, req)
	}
	id, err := a.Discover(req)
	if err != nil {
		return RunView{}, err
	}
	return a.Wait(ctx, id)
}

func discoveryLLMCalls(view RunView) int {
	if view.DiscoveryProgress != nil && view.DiscoveryProgress.ModelSteps > 0 {
		return view.DiscoveryProgress.ModelSteps
	}
	return 1
}

func replayFailureReason(view RunView, err error) string {
	if err != nil {
		return err.Error()
	}
	if view.Error != "" {
		return view.Error
	}
	if view.State.Reason != "" {
		return view.State.Reason
	}
	if view.Report != nil && view.Report.Verdict != "passed" {
		return "verification verdict: " + view.Report.Verdict
	}
	return ""
}

func defaultContractForCapability(capID string) string {
	if strings.Contains(strings.ToLower(capID), "subaccount") {
		return "scenarios/subaccount.contract.json"
	}
	return "scenarios/balance-m1001.contract.json"
}

func extractNonSensitiveStrings(profile Profile, inputs map[string]workflow.Value) map[string]string {
	sensitiveKeys := map[string]bool{}
	for _, p := range profile.Parameters {
		if p.Sensitive {
			sensitiveKeys[p.Name] = true
		}
	}
	out := map[string]string{}
	for k, v := range inputs {
		if sensitiveKeys[k] {
			continue
		}
		if v.Type == "string" && strings.TrimSpace(v.Text) != "" {
			out[k] = v.Text
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// --- Bounded deterministic semantic similarity ---

var semanticStopwords = map[string]bool{
	"a": true, "an": true, "the": true, "for": true, "of": true, "to": true,
	"in": true, "on": true, "and": true, "or": true, "with": true, "please": true,
	"return": true, "as": true, "is": true, "it": true, "from": true, "by": true,
}

var semanticSynonyms = map[string]string{
	"check":       "get",
	"lookup":      "get",
	"look":        "get",
	"fetch":       "get",
	"retrieve":    "get",
	"read":        "get",
	"show":        "get",
	"view":        "get",
	"find":        "get",
	"query":       "get",
	"inspect":     "get",
	"checking":    "account",
	"savings":     "account",
	"member":      "account",
	"customer":    "account",
	"user":        "account",
	"funds":       "balance",
	"amount":      "balance",
	"money":       "balance",
	"usd":         "balance",
	"balances":    "balance",
	"create":      "new",
	"open":        "new",
	"add":         "new",
	"make":        "new",
	"subaccounts": "subaccount",
}

func tokenizeSemantic(text string) []string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, text)
	raw := strings.Fields(cleaned)
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		if len(tok) <= 1 || semanticStopwords[tok] {
			continue
		}
		if canon, ok := semanticSynonyms[tok]; ok {
			tok = canon
		}
		out = append(out, tok)
	}
	return out
}

func tokenCosineSimilarity(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	freqA := map[string]float64{}
	freqB := map[string]float64{}
	for _, t := range a {
		freqA[t]++
	}
	for _, t := range b {
		freqB[t]++
	}
	var dot, normA, normB float64
	for t, va := range freqA {
		normA += va * va
		if vb, ok := freqB[t]; ok {
			dot += va * vb
		}
	}
	for _, vb := range freqB {
		normB += vb * vb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func trigramSimilarity(a, b string) float64 {
	grams := func(s string) map[string]struct{} {
		norm := strings.Join(tokenizeSemantic(s), " ")
		res := map[string]struct{}{}
		if len(norm) < 3 {
			if norm != "" {
				res[norm] = struct{}{}
			}
			return res
		}
		for i := 0; i <= len(norm)-3; i++ {
			res[norm[i:i+3]] = struct{}{}
		}
		return res
	}
	ga, gb := grams(a), grams(b)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	inter := 0
	for g := range ga {
		if _, ok := gb[g]; ok {
			inter++
		}
	}
	union := len(ga) + len(gb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func fingerprintSimilarity(a, b UIFingerprint) float64 {
	if a.Digest == "" || b.Digest == "" {
		return 0
	}
	if a.Digest == b.Digest {
		return 1.0
	}
	var score float64
	if a.WindowTitle != "" && strings.EqualFold(a.WindowTitle, b.WindowTitle) {
		score += 0.4
	}
	if len(a.ControlLabels) > 0 && len(b.ControlLabels) > 0 {
		setB := make(map[string]struct{}, len(b.ControlLabels))
		for _, l := range b.ControlLabels {
			setB[strings.ToLower(l)] = struct{}{}
		}
		inter := 0
		for _, l := range a.ControlLabels {
			if _, ok := setB[strings.ToLower(l)]; ok {
				inter++
			}
		}
		union := len(a.ControlLabels) + len(b.ControlLabels) - inter
		if union > 0 {
			score += 0.6 * (float64(inter) / float64(union))
		}
	}
	return clamp01(score)
}

func bestSemanticSimilarity(query string, descriptions []string, obsFP, candFP UIFingerprint) float64 {
	qTokens := tokenizeSemantic(query)
	if len(qTokens) == 0 || len(descriptions) == 0 {
		return 0
	}
	bestText := 0.0
	for _, desc := range descriptions {
		dTokens := tokenizeSemantic(desc)
		tokSim := tokenCosineSimilarity(qTokens, dTokens)
		triSim := trigramSimilarity(query, desc)
		combined := 0.75*tokSim + 0.25*triSim
		if combined > bestText {
			bestText = combined
		}
	}
	if bestText == 0 {
		return 0
	}
	fpSim := fingerprintSimilarity(obsFP, candFP)
	if fpSim > 0 {
		// Bounded UI fingerprint bonus (up to +0.10, never exceeding 1.0).
		return clamp01(bestText + 0.10*fpSim)
	}
	return clamp01(bestText)
}
