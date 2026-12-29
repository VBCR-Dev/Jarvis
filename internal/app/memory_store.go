package app

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	MemorySchemaVersion    = 1
	maxSettleSamples       = 64
	maxRecommendedSettleMS = 3000
)

// ErrMemoryCorrupted is returned when a persisted memory file fails JSON
// decoding, identity validation, or SHA-256 integrity verification.
var ErrMemoryCorrupted = errors.New("runtime memory store file is corrupted or tampered")

// MemoryKey uniquely identifies a tenant's runtime memory entry for a specific
// application and capability revision.
type MemoryKey struct {
	Application  string `json:"application"`
	Tenant       string `json:"tenant"`
	CapabilityID string `json:"capability_id"`
	Revision     string `json:"revision"`
}

func (k MemoryKey) Validate() error {
	for _, part := range []struct {
		name, val string
	}{
		{"application", k.Application},
		{"tenant", k.Tenant},
		{"capability_id", k.CapabilityID},
		{"revision", k.Revision},
	} {
		if part.val == "" || len(part.val) > 128 || strings.ContainsAny(part.val, `/\..`) && strings.Contains(part.val, "..") || strings.ContainsAny(part.val, `/\`) {
			return fmt.Errorf("invalid memory key %s %q", part.name, part.val)
		}
	}
	return nil
}

func (k MemoryKey) filename() string {
	raw := k.Application + "\x00" + k.Tenant + "\x00" + k.CapabilityID + "\x00" + k.Revision
	h := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%s_%s_%s_%s_%s.json",
		sanitizeKeySegment(k.Application),
		sanitizeKeySegment(k.Tenant),
		sanitizeKeySegment(k.CapabilityID),
		sanitizeKeySegment(k.Revision),
		hex.EncodeToString(h[:6]),
	)
}

func sanitizeKeySegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

// TargetMemory tracks per-target selector rung success history, observed
// structural native_path hints, and persisted VisualAnchor templates.
type TargetMemory struct {
	RungSuccesses map[int]int            `json:"rung_successes,omitempty"`
	RungFailures  map[int]int            `json:"rung_failures,omitempty"`
	NativePaths   map[int][]uint32       `json:"native_paths,omitempty"`
	VisualAnchor  *workflow.VisualAnchor `json:"visual_anchor,omitempty"`
	UpdatedAt     string                 `json:"updated_at,omitempty"`
}

// SettleStats records per-app/tenant startup settle latency observations and
// derived percentiles.
type SettleStats struct {
	SamplesMillis []int64 `json:"samples_millis,omitempty"`
	P50Millis     int64   `json:"p50_millis,omitempty"`
	P90Millis     int64   `json:"p90_millis,omitempty"`
	RecommendedMS int64   `json:"recommended_ms,omitempty"`
}

// GraduatedRecovery is a policy-verified read-only recovery rule graduated from
// a clean run's ActHuman or Assist intervention.
type GraduatedRecovery struct {
	ID           string         `json:"id"`
	Source       string         `json:"source"`
	BlockingName string         `json:"blocking_name,omitempty"`
	BlockingRole string         `json:"blocking_role,omitempty"`
	ActionKind   string         `json:"action_kind"`
	Target       PolicySelector `json:"target"`
	Effect       string         `json:"effect"`
	SuccessCount int            `json:"success_count"`
	Max          int            `json:"max,omitempty"`
	GraduatedAt  string         `json:"graduated_at,omitempty"`
}

// MemoryEntry is the versioned runtime memory record persisted per MemoryKey.
type MemoryEntry struct {
	SchemaVersion int                     `json:"schema_version"`
	Key           MemoryKey               `json:"key"`
	Targets       map[string]TargetMemory `json:"targets,omitempty"`
	Settle        SettleStats             `json:"settle,omitempty"`
	Recoveries    []GraduatedRecovery     `json:"recoveries,omitempty"`
	UpdatedAt     string                  `json:"updated_at,omitempty"`
}

type memoryEnvelope struct {
	SchemaVersion int         `json:"schema_version"`
	Entry         MemoryEntry `json:"entry"`
	Digest        string      `json:"digest"`
}

// MemoryStore manages persistent, integrity-verified runtime memory files under
// <root>/.local/memory.
type MemoryStore struct {
	Root string
	mu   sync.Mutex
}

func NewMemoryStore(root string) *MemoryStore {
	return &MemoryStore{Root: filepath.Join(root, ".local", "memory")}
}

func (a *App) Memory() *MemoryStore {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.memory == nil {
		a.memory = NewMemoryStore(a.cfg.Root)
	}
	return a.memory
}

func (s *MemoryStore) pathFor(key MemoryKey) string {
	return filepath.Join(s.Root, key.filename())
}

func canonicalEntryDigest(entry MemoryEntry) (string, error) {
	raw, err := json.Marshal(entry)
	if err != nil {
		return "", err
	}
	return digest(raw), nil
}

// Load reads and integrity-verifies the memory entry for key.
// If no file exists yet, it returns an empty initialized entry, empty digest,
// exists=false, and nil error. If the file exists but is corrupted or tampered,
// it returns ErrMemoryCorrupted.
func (s *MemoryStore) Load(key MemoryKey) (MemoryEntry, string, bool, error) {
	if err := key.Validate(); err != nil {
		return MemoryEntry{}, "", false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(key)
}

func (s *MemoryStore) loadLocked(key MemoryKey) (MemoryEntry, string, bool, error) {
	path := s.pathFor(key)
	raw, err := readBounded(path, workflow.MaxArtifactBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MemoryEntry{
				SchemaVersion: MemorySchemaVersion,
				Key:           key,
				Targets:       map[string]TargetMemory{},
			}, "", false, nil
		}
		return MemoryEntry{}, "", false, fmt.Errorf("%w: %v", ErrMemoryCorrupted, err)
	}
	var env memoryEnvelope
	if err := workflow.DecodeStrict(raw, &env); err != nil {
		return MemoryEntry{}, "", false, fmt.Errorf("%w: %v", ErrMemoryCorrupted, err)
	}
	if env.SchemaVersion != MemorySchemaVersion || env.Entry.SchemaVersion != MemorySchemaVersion {
		return MemoryEntry{}, "", false, fmt.Errorf("%w: unsupported schema version", ErrMemoryCorrupted)
	}
	if env.Entry.Key != key {
		return MemoryEntry{}, "", false, fmt.Errorf("%w: key mismatch", ErrMemoryCorrupted)
	}
	expectedDigest, err := canonicalEntryDigest(env.Entry)
	if err != nil || env.Digest == "" || env.Digest != expectedDigest {
		return MemoryEntry{}, "", false, fmt.Errorf("%w: digest mismatch", ErrMemoryCorrupted)
	}
	if env.Entry.Targets == nil {
		env.Entry.Targets = map[string]TargetMemory{}
	}
	return env.Entry, env.Digest, true, nil
}

// Save writes entry atomically with an embedded SHA-256 integrity digest and
// returns that digest.
func (s *MemoryStore) Save(entry MemoryEntry) (string, error) {
	if err := entry.Key.Validate(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(entry)
}

func (s *MemoryStore) saveLocked(entry MemoryEntry) (string, error) {
	entry.SchemaVersion = MemorySchemaVersion
	if entry.Targets == nil {
		entry.Targets = map[string]TargetMemory{}
	}
	entry.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	entryDigest, err := canonicalEntryDigest(entry)
	if err != nil {
		return "", err
	}
	env := memoryEnvelope{
		SchemaVersion: MemorySchemaVersion,
		Entry:         entry,
		Digest:        entryDigest,
	}
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	if err := writeAtomic(s.pathFor(entry.Key), raw); err != nil {
		return "", err
	}
	return entryDigest, nil
}

// BuildHints converts a persisted MemoryEntry into bounded computer.RuntimeHints
// for program, strictly respecting PolicyDocument allowlists and capability limits.
func BuildHints(entry MemoryEntry, digest string, p *workflow.Program, policy PolicyDocument) *computer.RuntimeHints {
	if p == nil {
		return nil
	}
	capSpec := p.Capability()
	hints := &computer.RuntimeHints{
		MemoryDigest:        digest,
		StartupSettleMillis: boundedRecommendedSettle(entry.Settle.RecommendedMS, capSpec.Limits),
		TargetOrder:         map[string][]int{},
		FallbackSelectors:   map[string][]workflow.Selector{},
	}
	for targetName, selector := range capSpec.Targets {
		tm, ok := entry.Targets[targetName]
		if !ok {
			continue
		}
		compiled := selector.Ladder()
		if len(compiled) > 1 && len(tm.RungSuccesses) > 0 {
			order := make([]int, len(compiled))
			for i := range compiled {
				order[i] = i
			}
			slices.SortStableFunc(order, func(a, b int) int {
				return cmp.Compare(tm.RungSuccesses[b], tm.RungSuccesses[a])
			})
			hints.TargetOrder[targetName] = order
		}
		// Add policy-allowed native_path or visual fallbacks bound to the same target key.
		var fallbacks []workflow.Selector
		if len(tm.NativePaths) > 0 {
			// Pick the native_path from the highest-scoring rung.
			bestRung := -1
			bestScore := -1
			for rungIdx, path := range tm.NativePaths {
				if len(path) == 0 {
					continue
				}
				score := tm.RungSuccesses[rungIdx]
				if score > bestScore || (score == bestScore && (bestRung < 0 || rungIdx < bestRung)) {
					bestScore = score
					bestRung = rungIdx
				}
			}
			if bestRung >= 0 {
				path := tm.NativePaths[bestRung]
				if !ladderContainsNativePath(compiled, path) {
					role := ""
					if bestRung < len(compiled) {
						role = compiled[bestRung].Role
					}
					fallbacks = append(fallbacks, workflow.Selector{
						Role:       role,
						NativePath: append([]uint32(nil), path...),
					})
				}
			}
		}
		if tm.VisualAnchor != nil && tm.VisualAnchor.Validate() == nil {
			v := *tm.VisualAnchor
			if !ladderContainsVisual(compiled, v.SHA256) {
				fallbacks = append(fallbacks, workflow.Selector{Visual: &v})
			}
		}
		if len(fallbacks) > 0 {
			hints.FallbackSelectors[targetName] = fallbacks
		}
	}
	for _, rec := range entry.Recoveries {
		if rec.Effect != "read" || (rec.ActionKind != "press" && rec.ActionKind != "click") {
			continue
		}
		compSel := rec.Target.toComputer()
		if !policy.AllowsReadOnly(compSel) {
			continue
		}
		maxUses := rec.Max
		if maxUses <= 0 {
			maxUses = 2
		}
		hints.AutoRecoveries = append(hints.AutoRecoveries, computer.RuntimeRecoveryRule{
			ID:           rec.ID,
			BlockingName: rec.BlockingName,
			BlockingRole: rec.BlockingRole,
			ActionKind:   rec.ActionKind,
			Target:       compSel,
			Max:          maxUses,
		})
	}
	if len(hints.TargetOrder) == 0 {
		hints.TargetOrder = nil
	}
	if len(hints.FallbackSelectors) == 0 {
		hints.FallbackSelectors = nil
	}
	if hints.MemoryDigest == "" && hints.StartupSettleMillis == 0 && len(hints.TargetOrder) == 0 && len(hints.FallbackSelectors) == 0 && len(hints.AutoRecoveries) == 0 {
		return nil
	}
	return hints
}

func ladderContainsNativePath(ladder []workflow.Selector, path []uint32) bool {
	for _, rung := range ladder {
		if slices.Equal(rung.NativePath, path) {
			return true
		}
	}
	return false
}

func ladderContainsVisual(ladder []workflow.Selector, sha string) bool {
	for _, rung := range ladder {
		if rung.Visual != nil && rung.Visual.SHA256 == sha {
			return true
		}
	}
	return false
}

func boundedRecommendedSettle(ms int64, limits workflow.Limits) int64 {
	if ms <= 0 {
		return 0
	}
	capMS := int64(maxRecommendedSettleMS)
	if limits.ActiveSeconds > 0 {
		quarter := int64(limits.ActiveSeconds) * 1000 / 4
		if quarter < capMS {
			capMS = quarter
		}
	}
	if ms > capMS {
		return capMS
	}
	return ms
}

// RecoveryCandidate captures a human or assisted action executed during a run
// for post-run graduation evaluation.
type RecoveryCandidate struct {
	Source       string
	BlockingName string
	BlockingRole string
	ActionKind   string
	Target       PolicySelector
	Effect       string
}

// RunMemoryUpdate summarizes the signals collected during a completed run.
type RunMemoryUpdate struct {
	Completed           bool
	SettleLatencyMillis int64
	ObservationRetries  int
	LocatorHits         []evidence.LocatorHit
	LadderOrders        map[string][]int
	ObservedNativePaths map[string]map[int][]uint32
	RecoveryCandidates  []RecoveryCandidate
}

// RecordRunOutcome updates the persistent memory entry for key with signals
// from a completed run and returns the new snapshot digest.
func (s *MemoryStore) RecordRunOutcome(key MemoryKey, p *workflow.Program, policy PolicyDocument, upd RunMemoryUpdate) (string, error) {
	if err := key.Validate(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, _, _, err := s.loadLocked(key)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var capSpec workflow.Capability
	if p != nil {
		capSpec = p.Capability()
	}

	// 1. Update per-target rung success counts & observed native_path hints.
	for _, hit := range upd.LocatorHits {
		if hit.Target == "" {
			continue
		}
		if p != nil {
			if _, ok := capSpec.Targets[hit.Target]; !ok {
				continue
			}
		}
		compiledIdx := int(hit.StrategyIndex)
		if order := upd.LadderOrders[hit.Target]; compiledIdx >= 0 && compiledIdx < len(order) {
			compiledIdx = order[compiledIdx]
		}
		if p != nil {
			compiledLen := len(capSpec.Targets[hit.Target].Ladder())
			if compiledIdx < 0 || compiledIdx >= compiledLen {
				continue
			}
		}
		tm := entry.Targets[hit.Target]
		if tm.RungSuccesses == nil {
			tm.RungSuccesses = map[int]int{}
		}
		tm.RungSuccesses[compiledIdx]++
		if paths := upd.ObservedNativePaths[hit.Target]; paths != nil {
			if path := paths[compiledIdx]; len(path) > 0 {
				if tm.NativePaths == nil {
					tm.NativePaths = map[int][]uint32{}
				}
				tm.NativePaths[compiledIdx] = append([]uint32(nil), path...)
			}
		}
		tm.UpdatedAt = now
		entry.Targets[hit.Target] = tm
	}

	// 2. Update startup settle latency percentiles.
	sample := upd.SettleLatencyMillis
	if upd.ObservationRetries > 0 && sample < int64(upd.ObservationRetries)*250 {
		sample = int64(upd.ObservationRetries) * 250
	}
	if sample > 0 {
		recordSettleSample(&entry.Settle, sample, capSpec.Limits)
	}

	// 3. Graduate verified read-only ActHuman/Assist recoveries only on clean completion.
	if upd.Completed {
		for _, cand := range upd.RecoveryCandidates {
			if cand.Effect != "read" {
				continue
			}
			if cand.ActionKind != "press" && cand.ActionKind != "click" {
				continue
			}
			if !policy.AllowsReadOnly(cand.Target.toComputer()) {
				continue
			}
			graduateRecovery(&entry, cand, now)
		}
	}

	return s.saveLocked(entry)
}

func recordSettleSample(stats *SettleStats, sampleMS int64, limits workflow.Limits) {
	if sampleMS <= 0 {
		return
	}
	stats.SamplesMillis = append(stats.SamplesMillis, sampleMS)
	if len(stats.SamplesMillis) > maxSettleSamples {
		stats.SamplesMillis = stats.SamplesMillis[len(stats.SamplesMillis)-maxSettleSamples:]
	}
	sorted := append([]int64(nil), stats.SamplesMillis...)
	slices.Sort(sorted)
	stats.P50Millis = percentile(sorted, 0.50)
	stats.P90Millis = percentile(sorted, 0.90)
	stats.RecommendedMS = boundedRecommendedSettle(stats.P90Millis, limits)
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func graduateRecovery(entry *MemoryEntry, cand RecoveryCandidate, now string) {
	for i := range entry.Recoveries {
		r := &entry.Recoveries[i]
		if r.ActionKind == cand.ActionKind && r.Target.equal(cand.Target) && r.BlockingName == cand.BlockingName && r.BlockingRole == cand.BlockingRole {
			r.SuccessCount++
			r.GraduatedAt = now
			return
		}
	}
	id := fmt.Sprintf("mem_%s_%s", sanitizeKeySegment(cand.Source), sanitizeKeySegment(cand.Target.label()))
	entry.Recoveries = append(entry.Recoveries, GraduatedRecovery{
		ID:           id,
		Source:       cand.Source,
		BlockingName: cand.BlockingName,
		BlockingRole: cand.BlockingRole,
		ActionKind:   cand.ActionKind,
		Target:       cand.Target,
		Effect:       "read",
		SuccessCount: 1,
		Max:          2,
		GraduatedAt:  now,
	})
}

// RecordDriftReport feeds a read-only DriftReport into the memory store.
func (s *MemoryStore) RecordDriftReport(key MemoryKey, report DriftReport, settleMS int64, limits workflow.Limits) (string, error) {
	if err := key.Validate(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, _, _, err := s.loadLocked(key)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for _, t := range report.Targets {
		if !t.Found || t.Ambiguous || t.StrategyIndex < 0 {
			continue
		}
		tm := entry.Targets[t.Target]
		if tm.RungSuccesses == nil {
			tm.RungSuccesses = map[int]int{}
		}
		tm.RungSuccesses[t.StrategyIndex]++
		if len(t.NodeNativePath) > 0 {
			if tm.NativePaths == nil {
				tm.NativePaths = map[int][]uint32{}
			}
			tm.NativePaths[t.StrategyIndex] = append([]uint32(nil), t.NodeNativePath...)
		}
		tm.UpdatedAt = now
		entry.Targets[t.Target] = tm
	}
	if settleMS > 0 {
		recordSettleSample(&entry.Settle, settleMS, limits)
	}
	return s.saveLocked(entry)
}

// RecordVisualAnchor persists a validated CreateAnchor VisualAnchor into the
// tenant memory store for the given target key.
func (s *MemoryStore) RecordVisualAnchor(key MemoryKey, target string, anchor workflow.VisualAnchor) (string, error) {
	if err := key.Validate(); err != nil {
		return "", err
	}
	if target == "" {
		return "", errors.New("target key required to persist visual anchor")
	}
	if err := anchor.Validate(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, _, _, err := s.loadLocked(key)
	if err != nil {
		return "", err
	}
	tm := entry.Targets[target]
	v := anchor
	tm.VisualAnchor = &v
	tm.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	entry.Targets[target] = tm
	return s.saveLocked(entry)
}

// ExportMemoryOverlay materializes a tenant's learned runtime memory into a
// version-controlled workflow.Overlay JSON document and validates it with
// workflow.CompileWithOverlay and PolicyDocument rules.
func (a *App) ExportMemoryOverlay(capabilityPath, tenant string) (workflow.Overlay, []byte, error) {
	binding, err := a.profile(tenant)
	if err != nil {
		return workflow.Overlay{}, nil, err
	}
	baseRaw, err := readBounded(a.resolve(capabilityPath), workflow.MaxArtifactBytes)
	if err != nil {
		return workflow.Overlay{}, nil, err
	}
	baseProg, err := workflow.Compile(baseRaw)
	if err != nil {
		return workflow.Overlay{}, nil, err
	}
	capSpec := baseProg.Capability()
	key := MemoryKey{
		Application:  capSpec.Application,
		Tenant:       tenant,
		CapabilityID: capSpec.ID,
		Revision:     capSpec.Revision,
	}
	entry, _, exists, err := a.Memory().Load(key)
	if err != nil {
		return workflow.Overlay{}, nil, err
	}
	if !exists {
		return workflow.Overlay{}, nil, fmt.Errorf("no runtime memory found for tenant %q capability %s@%s", tenant, capSpec.ID, capSpec.Revision)
	}
	overlay := workflow.Overlay{
		SchemaVersion: workflow.SchemaVersion,
		CapabilityID:  capSpec.ID,
		Revision:      capSpec.Revision,
		Tenant:        tenant,
		Targets:       map[string]workflow.Selector{},
	}
	for targetName, baseSel := range capSpec.Targets {
		tm, ok := entry.Targets[targetName]
		if !ok {
			continue
		}
		compiled := baseSel.Ladder()
		if len(compiled) == 0 {
			continue
		}
		order := make([]int, len(compiled))
		for i := range compiled {
			order[i] = i
		}
		if len(tm.RungSuccesses) > 0 {
			slices.SortStableFunc(order, func(a, b int) int {
				return cmp.Compare(tm.RungSuccesses[b], tm.RungSuccesses[a])
			})
		}
		reordered := make([]workflow.Selector, 0, len(compiled)+1)
		for _, idx := range order {
			reordered = append(reordered, compiled[idx].Clone())
		}
		// If a native_path was observed for the winning semantic rung and isn't already in the ladder,
		// append it as a structural fallback rung (for non-visual ladders).
		hasVisual := false
		for _, r := range reordered {
			if r.Visual != nil {
				hasVisual = true
				break
			}
		}
		if !hasVisual && len(tm.NativePaths) > 0 {
			winIdx := order[0]
			if path := tm.NativePaths[winIdx]; len(path) > 0 && !ladderContainsNativePath(reordered, path) {
				candidate := workflow.Selector{
					Role:       compiled[winIdx].Role,
					NativePath: append([]uint32(nil), path...),
				}
				if targetAllowsStructuralRung(capSpec, targetName, binding, candidate) {
					reordered = append(reordered, candidate)
				}
			}
		}
		if len(reordered) == 1 {
			overlay.Targets[targetName] = reordered[0]
		} else {
			rationale := baseSel.Rationale
			if rationale == "" {
				rationale = fmt.Sprintf("exported from tenant %s runtime memory", tenant)
			}
			stability := baseSel.Stability
			if stability == "" {
				stability = "semantic"
			}
			overlay.Targets[targetName] = workflow.Selector{
				Strategies: reordered,
				Rationale:  rationale,
				Stability:  stability,
			}
		}
	}
	if len(overlay.Targets) == 0 {
		return workflow.Overlay{}, nil, errors.New("runtime memory has no stabilized target adaptations to export")
	}
	overlayRaw, err := json.MarshalIndent(overlay, "", "  ")
	if err != nil {
		return workflow.Overlay{}, nil, err
	}
	overlayRaw = append(overlayRaw, '\n')
	compiled, err := workflow.CompileWithOverlay(baseRaw, overlayRaw)
	if err != nil {
		return workflow.Overlay{}, nil, fmt.Errorf("exported overlay failed CompileWithOverlay: %w", err)
	}
	if binding.Profile.Application == BankApplication {
		if err := validateBankProgram(compiled, binding.Profile, binding.Policy); err != nil {
			return workflow.Overlay{}, nil, fmt.Errorf("exported overlay failed policy validation: %w", err)
		}
	}
	return overlay, overlayRaw, nil
}

func readOnlyComputerSelectors(policy PolicyDocument) []computer.Selector {
	if len(policy.ReadOnlyTargets) == 0 {
		return nil
	}
	out := make([]computer.Selector, 0, len(policy.ReadOnlyTargets))
	for _, s := range policy.ReadOnlyTargets {
		out = append(out, s.toComputer())
	}
	return out
}

func (e *runEntry) observeRecordForMemory(record computer.Record) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if record.Kind == "observation" && record.Observation != nil && record.Observation.Complete {
		if e.firstCompleteObsAt.IsZero() {
			e.firstCompleteObsAt = time.Now()
		}
		if record.Target != "" && len(record.NativePath) > 0 {
			compiledIdx := record.StrategyIndex
			if compiledIdx >= 0 && compiledIdx < len(record.LadderOrder) {
				compiledIdx = record.LadderOrder[compiledIdx]
			}
			if compiledIdx >= 0 {
				if e.observedNativePaths == nil {
					e.observedNativePaths = map[string]map[int][]uint32{}
				}
				if e.observedNativePaths[record.Target] == nil {
					e.observedNativePaths[record.Target] = map[int][]uint32{}
				}
				e.observedNativePaths[record.Target][compiledIdx] = append([]uint32(nil), record.NativePath...)
			}
		}
	}
	if record.Kind == "observation_retry" || (record.Stage == "observe" && record.Reason != "") {
		e.obsRetries++
	}
}

func cloneObservedNativePaths(src map[string]map[int][]uint32) map[string]map[int][]uint32 {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]map[int][]uint32, len(src))
	for target, rungs := range src {
		inner := make(map[int][]uint32, len(rungs))
		for idx, path := range rungs {
			inner[idx] = append([]uint32(nil), path...)
		}
		out[target] = inner
	}
	return out
}

func blockingContextFromObservation(obs *computer.Observation, actionTargetName string) (name, role string) {
	if obs == nil {
		return "", ""
	}
	// Prefer explicit notice/dialog/alert nodes when present so graduated
	// recoveries bind tightly to the observed blocking UI context.
	for _, n := range obs.Nodes {
		if n.Name == "" || n.Name == actionTargetName {
			continue
		}
		lower := strings.ToLower(n.Name)
		if strings.Contains(lower, "notice") || strings.Contains(lower, "alert") || strings.Contains(lower, "dialog") || strings.Contains(lower, "modal") || strings.Contains(lower, "banner") {
			return n.Name, n.Role
		}
	}
	return "", ""
}

func targetAllowsStructuralRung(capSpec workflow.Capability, targetName string, binding tenantBinding, rung workflow.Selector) bool {
	if binding.Profile.Application != BankApplication {
		return true
	}
	for _, step := range capSpec.Steps {
		if step.Target != targetName {
			continue
		}
		switch step.Kind {
		case "extract", "assert", "branch", "wait":
			continue
		case "set_value", "type_text":
			if !binding.Policy.AllowsEditable(rung) {
				return false
			}
		default:
			if step.Effect != "change" && !profileAllowsReadLadder(binding.Profile, rung) {
				return false
			}
		}
	}
	return true
}
