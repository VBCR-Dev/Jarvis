package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const maxTelemetryHistory = 256

// TelemetryRecord captures one completed tier execution for persistent
// cross-run routing and latency tracking under .local/telemetry/.
type TelemetryRecord struct {
	RunID            string `json:"run_id"`
	CapabilityID     string `json:"capability_id"`
	CapabilitySHA256 string `json:"capability_sha256"`
	Revision         string `json:"revision"`
	Tenant           string `json:"tenant,omitempty"`
	TierName         string `json:"tier_name"`
	TierKind         string `json:"tier_kind"`
	Succeeded        bool   `json:"succeeded"`
	Verified         bool   `json:"verified"`
	Verdict          string `json:"verdict,omitempty"`
	LatencyMillis    int64  `json:"latency_millis"`
	FallbackReason   string `json:"fallback_reason,omitempty"`
	Error            string `json:"error,omitempty"`
	RecordedAt       string `json:"recorded_at"`
}

// TierStats summarizes cross-run latency and health for one execution tier.
type TierStats struct {
	TierName            string `json:"tier_name"`
	TierKind            string `json:"tier_kind"`
	Attempts            int    `json:"attempts"`
	Successes           int    `json:"successes"`
	Failures            int    `json:"failures"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	LastLatencyMillis   int64  `json:"last_latency_millis"`
	P50LatencyMillis    int64  `json:"p50_latency_millis"`
	LastError           string `json:"last_error,omitempty"`
	LastRunAt           string `json:"last_run_at,omitempty"`
}

// CapabilityTelemetry is the durable JSON document persisted at
// .local/telemetry/<capability_id>.json.
type CapabilityTelemetry struct {
	SchemaVersion int                  `json:"schema_version"`
	CapabilityID  string               `json:"capability_id"`
	Tiers         map[string]TierStats `json:"tiers"`
	History       []TelemetryRecord    `json:"history"`
}

func (a *App) telemetryPath(capabilityID string) (string, error) {
	if capabilityID == "" || strings.ContainsAny(capabilityID, `/\`) || capabilityID == ".." || strings.Contains(capabilityID, "..") {
		return "", errors.New("invalid capability id for telemetry")
	}
	return filepath.Join(a.cfg.Root, ".local", "telemetry", capabilityID+".json"), nil
}

// LoadTelemetry loads the persisted telemetry for capabilityID, returning an
// empty initialized struct when no file exists yet.
func (a *App) LoadTelemetry(capabilityID string) (CapabilityTelemetry, error) {
	a.telemetryMu.Lock()
	defer a.telemetryMu.Unlock()
	return a.loadTelemetryLocked(capabilityID)
}

func (a *App) loadTelemetryLocked(capabilityID string) (CapabilityTelemetry, error) {
	path, err := a.telemetryPath(capabilityID)
	if err != nil {
		return CapabilityTelemetry{}, err
	}
	out := CapabilityTelemetry{
		SchemaVersion: 1,
		CapabilityID:  capabilityID,
		Tiers:         map[string]TierStats{},
		History:       []TelemetryRecord{},
	}
	raw, err := readBounded(path, 4<<20)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if out.Tiers == nil {
		out.Tiers = map[string]TierStats{}
	}
	return out, nil
}

// RecordTelemetry appends rec to .local/telemetry/<capability_id>.json and
// recomputes per-tier summary statistics atomically.
func (a *App) RecordTelemetry(rec TelemetryRecord) error {
	if rec.CapabilityID == "" {
		return nil
	}
	if rec.RecordedAt == "" {
		rec.RecordedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	a.telemetryMu.Lock()
	defer a.telemetryMu.Unlock()
	path, err := a.telemetryPath(rec.CapabilityID)
	if err != nil {
		return err
	}
	doc, err := a.loadTelemetryLocked(rec.CapabilityID)
	if err != nil {
		return err
	}
	doc.History = append(doc.History, rec)
	if len(doc.History) > maxTelemetryHistory {
		doc.History = doc.History[len(doc.History)-maxTelemetryHistory:]
	}
	stats := doc.Tiers[rec.TierName]
	stats.TierName = rec.TierName
	stats.TierKind = rec.TierKind
	stats.Attempts++
	stats.LastLatencyMillis = rec.LatencyMillis
	stats.LastRunAt = rec.RecordedAt
	if rec.Succeeded {
		stats.Successes++
		stats.ConsecutiveFailures = 0
		stats.LastError = ""
	} else {
		stats.Failures++
		stats.ConsecutiveFailures++
		stats.LastError = rec.Error
	}
	stats.P50LatencyMillis = computeTierP50(doc.History, rec.TierName)
	doc.Tiers[rec.TierName] = stats
	return writeJSON(path, doc)
}

func computeTierP50(history []TelemetryRecord, tierName string) int64 {
	var latencies []int64
	for _, h := range history {
		if h.TierName == tierName && h.Succeeded {
			latencies = append(latencies, h.LatencyMillis)
		}
	}
	if len(latencies) == 0 {
		return 0
	}
	slices.Sort(latencies)
	mid := len(latencies) / 2
	if len(latencies)%2 == 1 {
		return latencies[mid]
	}
	return (latencies[mid-1] + latencies[mid]) / 2
}

func (a *App) recordRunTelemetry(e *runEntry, p *workflow.Program, tenant, tierKind string, failure error, report evidence.Report) {
	if p == nil {
		return
	}
	e.mu.Lock()
	runID := e.view.RunID
	tierName := e.view.ExecutionTier
	fallback := e.view.FallbackReason
	phase := e.view.State.Phase
	latency := e.view.LatencyMillis
	if latency == 0 && !e.startedAt.IsZero() {
		latency = max(time.Since(e.startedAt).Milliseconds(), 0)
	}
	e.mu.Unlock()
	if tierName == "" {
		tierName = tierKind
	}
	cap := p.Capability()
	succeeded := failure == nil && (phase == workflow.Completed || phase == workflow.Concluded) && (report.Verdict == "" || report.Verdict == "passed")
	errMsg := ""
	if failure != nil {
		errMsg = failure.Error()
	}
	_ = a.RecordTelemetry(TelemetryRecord{
		RunID:            runID,
		CapabilityID:     cap.ID,
		CapabilitySHA256: p.Digest(),
		Revision:         cap.Revision,
		Tenant:           tenant,
		TierName:         tierName,
		TierKind:         tierKind,
		Succeeded:        succeeded,
		Verified:         report.OK && report.Verdict == "passed",
		Verdict:          report.Verdict,
		LatencyMillis:    latency,
		FallbackReason:   fallback,
		Error:            errMsg,
	})
}

type tierCandidate struct {
	Name string
	Kind string
}

// rankExecutionTiers orders a capability's declared execution tiers using
// persistent telemetry: healthy off_desktop tiers first (sorted by lowest p50
// latency), followed by hybrid, then ui, with unhealthy tiers (consecutive
// failures > 0) deprioritized behind healthy fallbacks.
func (a *App) rankExecutionTiers(p *workflow.Program) []tierCandidate {
	cap := p.Capability()
	if len(cap.Tiers) == 0 {
		kind := "ui"
		if !p.HasUISteps() {
			kind = "off_desktop"
		}
		return []tierCandidate{{Name: kind, Kind: kind}}
	}
	telemetry, _ := a.LoadTelemetry(cap.ID)
	out := make([]tierCandidate, len(cap.Tiers))
	for i, t := range cap.Tiers {
		out[i] = tierCandidate{Name: t.Name, Kind: t.Kind}
	}
	kindRank := func(k string) int {
		switch k {
		case "off_desktop":
			return 0
		case "hybrid":
			return 1
		default:
			return 2
		}
	}
	slices.SortStableFunc(out, func(x, y tierCandidate) int {
		sx := telemetry.Tiers[x.Name]
		sy := telemetry.Tiers[y.Name]
		xHealthy := sx.ConsecutiveFailures == 0
		yHealthy := sy.ConsecutiveFailures == 0
		if xHealthy != yHealthy {
			if xHealthy {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(kindRank(x.Kind), kindRank(y.Kind)); c != 0 {
			return c
		}
		if sx.P50LatencyMillis > 0 && sy.P50LatencyMillis > 0 {
			if c := cmp.Compare(sx.P50LatencyMillis, sy.P50LatencyMillis); c != 0 {
				return c
			}
		}
		return cmp.Compare(x.Name, y.Name)
	})
	return out
}
