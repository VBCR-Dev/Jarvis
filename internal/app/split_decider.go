package app

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/decide"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	decideTaskStepDone    = "jarvis.discovery.step_done"
	decideTaskRouteTarget = "jarvis.discovery.route_target"
	splitDeciderTimeout   = 2 * time.Second
)

// splitDecisionAudit records one split-decider invocation for discovery.json.
type splitDecisionAudit struct {
	Task      string `json:"task"`
	Slot      string `json:"slot"`
	Backend   string `json:"backend,omitempty"`
	Reading   string `json:"reading"`
	Value     string `json:"value,omitempty"`
	Fallback  bool   `json:"fallback"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

type stepDoneOutcome struct {
	Done    bool
	Decided bool
	Audit   splitDecisionAudit
}

// splitDecider routes bounded step_done checks and multiple-choice target
// routing to fast local or cloud vani/decide backends ahead of or concurrently
// with gemini-3.8-flash (modeled on Freefall decide/split.py).
//
// Rule 7 invariant: callers always supply the closed option set already
// filtered through PolicyDocument; nothing returned by decide.Router can
// authorize an action or widen allow/change policy.
type splitDecider struct {
	router *decide.Router
	mu     sync.Mutex
	audits []splitDecisionAudit
}

func newSplitDecider(router *decide.Router) *splitDecider {
	if router == nil {
		return nil
	}
	return &splitDecider{router: router}
}

func (s *splitDecider) record(a splitDecisionAudit) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.audits = append(s.audits, a)
	s.mu.Unlock()
}

func (s *splitDecider) snapshot() []splitDecisionAudit {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.audits) == 0 {
		return nil
	}
	out := make([]splitDecisionAudit, len(s.audits))
	copy(out, s.audits)
	return out
}

// checkStepDone asks the fast decide.Router whether the requested task is done
// given the sanitized observation. On Abstained, Refused, Failed, Unavailable,
// NotAsked, or error, it returns decided=false and Fallback=true so the caller
// escalates safely to gemini-3.8-flash.
func (s *splitDecider) checkStepDone(ctx context.Context, task string, obs computer.Observation) stepDoneOutcome {
	audit := splitDecisionAudit{
		Task:     decideTaskStepDone,
		Slot:     "step_done",
		Reading:  string(decide.NotAsked),
		Fallback: true,
	}
	if s == nil || s.router == nil {
		return stepDoneOutcome{Audit: audit}
	}
	start := time.Now()
	dctx, cancel := context.WithTimeout(ctx, splitDeciderTimeout)
	defer cancel()

	q := decide.Question{
		Task:    decideTaskStepDone,
		Prompt:  "Determine whether the user task is complete based on the sanitized observation.",
		Context: summarizeSanitizedContext(task, obs),
		Slots: []decide.Slot{
			{Name: "step_done", Options: []string{"done", "continue"}},
		},
		Facts: map[string]string{
			"window": obs.Window.Title,
		},
	}
	ra, err := s.router.Route(dctx, q)
	audit.LatencyMS = max(time.Since(start).Milliseconds(), 0)
	if err != nil {
		audit.Reading = string(decide.Unavailable)
		audit.Error = err.Error()
		s.record(audit)
		return stepDoneOutcome{Audit: audit}
	}
	rd := ra.Slots["step_done"]
	audit.Backend = ra.SlotBackend["step_done"]
	if audit.Backend == "" {
		audit.Backend = ra.Backend
	}
	audit.Reading = string(rd.Reading)
	audit.Value = rd.Value
	if rd.Reading == decide.Answered && (rd.Value == "done" || rd.Value == "continue") {
		audit.Fallback = false
		s.record(audit)
		return stepDoneOutcome{Done: rd.Value == "done", Decided: true, Audit: audit}
	}
	audit.Fallback = true
	s.record(audit)
	return stepDoneOutcome{Audit: audit}
}

// checkStepDoneAsync evaluates step_done concurrently with planning, matching
// Freefall's SplitDecider concurrent dispatch pattern.
func (s *splitDecider) checkStepDoneAsync(ctx context.Context, task string, obs computer.Observation) <-chan stepDoneOutcome {
	ch := make(chan stepDoneOutcome, 1)
	go func() {
		ch <- s.checkStepDone(ctx, task, obs)
	}()
	return ch
}

// routeTarget narrows among policy-approved enabled controls in obs using
// decide.Router. PolicyDocument retains sole authority: only targets allowed by
// policy are ever placed in the closed option set (Rule 7).
func (s *splitDecider) routeTarget(ctx context.Context, task string, obs computer.Observation, policy PolicyDocument) (string, bool, splitDecisionAudit) {
	audit := splitDecisionAudit{
		Task:     decideTaskRouteTarget,
		Slot:     "target",
		Reading:  string(decide.NotAsked),
		Fallback: true,
	}
	if s == nil || s.router == nil {
		return "", false, audit
	}
	if obs.Window.Title != "" && !policy.AllowsWindow(obs.Window.Title) {
		audit.Error = "policy_window_denied"
		s.record(audit)
		return "", false, audit
	}
	options := policyAllowedTargets(obs, policy)
	if len(options) < 2 || len(options) > decide.MaxOptions {
		audit.Error = "candidate_count_out_of_bounds"
		s.record(audit)
		return "", false, audit
	}
	start := time.Now()
	dctx, cancel := context.WithTimeout(ctx, splitDeciderTimeout)
	defer cancel()

	q := decide.Question{
		Task:    decideTaskRouteTarget,
		Prompt:  "Select the next policy-approved target control for the task.",
		Context: summarizeSanitizedContext(task, obs),
		Slots: []decide.Slot{
			{Name: "target", Options: options},
		},
		Facts: map[string]string{
			"window": obs.Window.Title,
		},
	}
	ra, err := s.router.Route(dctx, q)
	audit.LatencyMS = max(time.Since(start).Milliseconds(), 0)
	if err != nil {
		audit.Reading = string(decide.Unavailable)
		audit.Error = err.Error()
		s.record(audit)
		return "", false, audit
	}
	rd := ra.Slots["target"]
	audit.Backend = ra.SlotBackend["target"]
	if audit.Backend == "" {
		audit.Backend = ra.Backend
	}
	audit.Reading = string(rd.Reading)
	audit.Value = rd.Value
	if rd.Reading == decide.Answered && rd.Value != "" {
		// Re-verify Rule 7 membership in the policy-approved option set.
		for _, opt := range options {
			if opt == rd.Value {
				audit.Fallback = false
				s.record(audit)
				return rd.Value, true, audit
			}
		}
	}
	audit.Fallback = true
	s.record(audit)
	return "", false, audit
}

func policyAllowedTargets(obs computer.Observation, policy PolicyDocument) []string {
	seen := map[string]bool{}
	var options []string
	for _, n := range obs.Nodes {
		if !n.Enabled || n.Name == "" || seen[n.Name] {
			continue
		}
		ro := computer.Selector{Role: n.Role, Name: n.Name}
		ed := workflow.Selector{Role: n.Role, Name: n.Name}
		if policy.AllowsReadOnly(ro) || (n.Editable && policy.AllowsEditable(ed)) {
			seen[n.Name] = true
			options = append(options, n.Name)
		}
	}
	return options
}

func summarizeSanitizedContext(task string, obs computer.Observation) []byte {
	type nodeSummary struct {
		Role    string `json:"role"`
		Name    string `json:"name"`
		Value   string `json:"value,omitempty"`
		Enabled bool   `json:"enabled"`
	}
	nodes := make([]nodeSummary, 0, len(obs.Nodes))
	for _, n := range obs.Nodes {
		val := ""
		if n.Value != nil {
			val = *n.Value
		}
		nodes = append(nodes, nodeSummary{
			Role:    n.Role,
			Name:    n.Name,
			Value:   val,
			Enabled: n.Enabled,
		})
	}
	raw, _ := json.Marshal(struct {
		Task   string        `json:"task"`
		Window string        `json:"window"`
		Nodes  []nodeSummary `json:"nodes"`
	}{
		Task:   task,
		Window: obs.Window.Title,
		Nodes:  nodes,
	})
	if len(raw) > decide.MaxContextBytes {
		return raw[:decide.MaxContextBytes]
	}
	return raw
}
