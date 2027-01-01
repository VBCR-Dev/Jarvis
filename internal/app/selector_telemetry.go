package app

import (
	"cmp"
	"context"
	"slices"

	"github.com/bharathvbcr/Jarvis/internal/memory"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// SelectorOutcomeKind classifies one selector resolution or failure event.
type SelectorOutcomeKind string

const (
	SelectorOutcomeHit            SelectorOutcomeKind = "hit"
	SelectorOutcomeFallbackHit    SelectorOutcomeKind = "fallback_hit"
	SelectorOutcomeObserveFailed  SelectorOutcomeKind = "observe_failed"
	SelectorOutcomeAmbiguous      SelectorOutcomeKind = "ambiguous"
	SelectorOutcomeMissing        SelectorOutcomeKind = "missing"
	SelectorOutcomeDriftHit       SelectorOutcomeKind = "drift_hit"
	SelectorOutcomeDriftMissing   SelectorOutcomeKind = "drift_missing"
	SelectorOutcomeDriftAmbiguous SelectorOutcomeKind = "drift_ambiguous"
)

// SelectorOutcome is the single internal event model for selector hits,
// fallback hits, observe_failed errors, ambiguous/missing matches, and drift
// check results fanned out to MemoryStore and HintStore.
type SelectorOutcome struct {
	Target        string
	StrategyIndex int
	Kind          SelectorOutcomeKind
	Matches       int
	NativePath    []uint32
	Reason        string
	FailureCode   string
	RunID         string
}

// IsFailure reports whether the selector outcome represents a resolution or
// observation failure.
func (o SelectorOutcome) IsFailure() bool {
	switch o.Kind {
	case SelectorOutcomeObserveFailed, SelectorOutcomeAmbiguous, SelectorOutcomeMissing,
		SelectorOutcomeDriftMissing, SelectorOutcomeDriftAmbiguous:
		return true
	default:
		return false
	}
}

// IsFallback reports whether the selector succeeded via a non-primary rung.
func (o SelectorOutcome) IsFallback() bool {
	if o.IsFailure() {
		return false
	}
	return o.Kind == SelectorOutcomeFallbackHit || o.StrategyIndex > 0
}

func (o SelectorOutcome) toMemoryOutcome(clean func(string) string) memory.SelectorOutcome {
	target := o.Target
	reason := cmp.Or(o.Reason, o.FailureCode)
	if clean != nil {
		target = clean(target)
		reason = truncateForMemory(clean(reason))
	}
	idx := uint64(max(o.StrategyIndex, 0))
	return memory.SelectorOutcome{
		Target:        target,
		StrategyIndex: idx,
		Fallback:      o.IsFallback(),
		Failed:        o.IsFailure(),
		Kind:          string(o.Kind),
		Reason:        reason,
	}
}

func selectorOutcomesFromDriftReport(report DriftReport, runID string) []SelectorOutcome {
	out := make([]SelectorOutcome, 0, len(report.Targets))
	for _, d := range report.Targets {
		if d.Target == "" {
			continue
		}
		switch {
		case d.Found && !d.Ambiguous && d.StrategyIndex >= 0:
			out = append(out, SelectorOutcome{
				Target:        d.Target,
				StrategyIndex: d.StrategyIndex,
				Kind:          SelectorOutcomeDriftHit,
				Matches:       d.Matches,
				NativePath:    slices.Clone(d.NodeNativePath),
				RunID:         runID,
			})
		case d.Ambiguous:
			out = append(out, SelectorOutcome{
				Target:        d.Target,
				StrategyIndex: d.StrategyIndex,
				Kind:          SelectorOutcomeDriftAmbiguous,
				Matches:       d.Matches,
				Reason:        cmp.Or(d.Reason, "ambiguous"),
				RunID:         runID,
			})
		default:
			out = append(out, SelectorOutcome{
				Target:        d.Target,
				StrategyIndex: d.StrategyIndex,
				Kind:          SelectorOutcomeDriftMissing,
				Matches:       d.Matches,
				Reason:        cmp.Or(d.Reason, "missing"),
				RunID:         runID,
			})
		}
	}
	return out
}

func stepTargetForAction(cap workflow.Capability, runID, actionID string) string {
	if actionID == "" || len(cap.Steps) == 0 {
		return ""
	}
	stepID := stepIDFromAction(actionID, runID)
	for _, step := range cap.Steps {
		if step.ID == stepID && step.Target != "" {
			return step.Target
		}
	}
	return ""
}

func selectorOutcomesFromRecords(records []computer.Record, cap workflow.Capability, runID string) []SelectorOutcome {
	var out []SelectorOutcome
	for _, record := range records {
		if record.Kind != "event" || record.Event == nil {
			continue
		}
		ev := record.Event
		switch ev.Kind {
		case "observed":
			if !ev.Observation.Complete || ev.Observation.Matches == 1 {
				continue
			}
			target := cmp.Or(ev.Observation.Target, record.Target, stepTargetForAction(cap, runID, cmp.Or(record.ActionID, ev.ActionID)))
			if target == "" {
				continue
			}
			kind := SelectorOutcomeMissing
			if ev.Observation.Matches > 1 {
				kind = SelectorOutcomeAmbiguous
			}
			out = append(out, SelectorOutcome{
				Target:        target,
				StrategyIndex: compiledRung(record),
				Kind:          kind,
				Matches:       ev.Observation.Matches,
				Reason:        cmp.Or(ev.Observation.Reason, ev.Reason),
				FailureCode:   ev.FailureCode,
				RunID:         runID,
			})
		case "observe_failed":
			target := cmp.Or(ev.Observation.Target, record.Target, stepTargetForAction(cap, runID, cmp.Or(record.ActionID, ev.ActionID)))
			if target == "" {
				continue
			}
			out = append(out, SelectorOutcome{
				Target:        target,
				StrategyIndex: compiledRung(record),
				Kind:          SelectorOutcomeObserveFailed,
				Matches:       ev.Observation.Matches,
				Reason:        cmp.Or(ev.Observation.Reason, ev.Reason),
				FailureCode:   ev.FailureCode,
				RunID:         runID,
			})
		}
	}
	return out
}

// driftedSelectorOutcomes extracts the trailing missed/ambiguous target
// outcomes that caused a replay to pause on drift.
func driftedSelectorOutcomes(view RunView) []SelectorOutcome {
	var out []SelectorOutcome
	seen := map[string]bool{}
	action := ""
	for i := len(view.Records) - 1; i >= 0; i-- {
		record := view.Records[i]
		ev := record.Event
		if ev == nil {
			continue
		}
		switch ev.Kind {
		case "observed":
			if !ev.Observation.Complete || ev.Observation.Matches == 1 {
				return out
			}
			if action != "" && ev.ActionID != action {
				return out
			}
			action = ev.ActionID
			target := cmp.Or(ev.Observation.Target, record.Target, stepTargetForAction(view.Capability, view.RunID, cmp.Or(record.ActionID, ev.ActionID)))
			if target == "" || seen[target] {
				continue
			}
			seen[target] = true
			kind := SelectorOutcomeMissing
			if ev.Observation.Matches > 1 {
				kind = SelectorOutcomeAmbiguous
			}
			out = append(out, SelectorOutcome{
				Target:        target,
				StrategyIndex: compiledRung(record),
				Kind:          kind,
				Matches:       ev.Observation.Matches,
				Reason:        cmp.Or(ev.Observation.Reason, ev.Reason, string(view.State.Cause)),
				FailureCode:   cmp.Or(ev.FailureCode, string(view.State.Cause)),
				RunID:         view.RunID,
			})
		case "receipt", "approve", "deny":
			return out
		}
	}
	if len(out) == 0 {
		return selectorOutcomesFromRecords(view.Records, view.Capability, view.RunID)
	}
	return out
}

// recordDriftTelemetry fans out a DriftReport to both HintStore and MemoryStore.
// HintStore updates run first and remain completely isolated from SQLite errors.
func (a *App) recordDriftTelemetry(ctx context.Context, key HintKey, binding tenantBinding, report DriftReport, settle int64, limits workflow.Limits, runID string) {
	// Advisory, like the hints a run records. SQLite failures must never block
	// or corrupt HintStore digest updates.
	_, _ = a.hints.RecordDrift(key, report, settle, limits)

	outcomes := selectorOutcomesFromDriftReport(report, runID)
	a.recordSelectorOutcomesToMemory(ctx, binding.Profile.Application, binding.Profile.Tenant, runID, outcomes, computer.PrivacyPolicy{})
}

// recordReplayDriftTelemetry fans out replay drift failures to HintStore
// (demoting broken rungs) and MemoryStore (recording selector_stats failures
// and drift quirks). HintStore updates stay isolated from SQLite errors.
func (a *App) recordReplayDriftTelemetry(ctx context.Context, key HintKey, application, tenant string, view RunView, privacy computer.PrivacyPolicy) {
	outcomes := driftedSelectorOutcomes(view)
	if len(outcomes) == 0 {
		return
	}
	_, _ = a.hints.RecordSelectorFailures(key, outcomes)
	a.recordSelectorOutcomesToMemory(ctx, application, tenant, view.RunID, outcomes, privacy)
}

func (a *App) recordSelectorOutcomesToMemory(ctx context.Context, application, tenant, runID string, outcomes []SelectorOutcome, privacy computer.PrivacyPolicy) {
	if application == "" || tenant == "" || len(outcomes) == 0 {
		return
	}
	store, err := a.MemoryStore()
	if err != nil {
		return
	}
	clean, guard := a.memoryCleaner(privacy)
	memOutcomes := make([]memory.SelectorOutcome, 0, len(outcomes))
	for _, o := range outcomes {
		mo := o.toMemoryOutcome(clean)
		if mo.Target != "" {
			memOutcomes = append(memOutcomes, mo)
		}
	}
	if len(memOutcomes) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx, cancel := context.WithTimeout(ctx, memoryOpTimeout)
	defer cancel()
	_ = store.RecordSelectorOutcomes(opCtx, clean(application), clean(tenant), runID, memOutcomes, nil, guard)
}
