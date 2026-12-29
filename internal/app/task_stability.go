package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"github.com/bharathvbcr/Manvi/manvi/workflow/catalog"
)

const (
	// MinUnattendedStabilityRuns is the minimum number of recorded runs before
	// a read-only capability qualifies for stability-gated unattended replay.
	MinUnattendedStabilityRuns = 3
	// MinUnattendedSuccessRate is the minimum pass rate for unattended read-only replay.
	MinUnattendedSuccessRate = 0.95
	// MinUnattendedFirstAttemptRate is the minimum first-attempt pass rate for unattended read-only replay.
	MinUnattendedFirstAttemptRate = 0.80
)

// qualifiesForUnattendedReadOnly reports whether a stability summary meets the
// threshold for unattended execution of a strictly read-only capability.
func qualifiesForUnattendedReadOnly(st catalog.Stability) bool {
	return st.Runs >= MinUnattendedStabilityRuns &&
		st.SuccessRate >= MinUnattendedSuccessRate &&
		st.FirstAttemptRate >= MinUnattendedFirstAttemptRate
}

// stabilityRankScore computes a [0, 1] ranking score from catalog.Stability
// for ordering eligible router candidates.
func stabilityRankScore(st *catalog.Stability) float64 {
	if st == nil || st.Runs <= 0 {
		return 0.0
	}
	// Confidence factor ramps smoothly toward 1.0 as runs increase.
	confidence := float64(st.Runs) / float64(st.Runs+2)
	base := 0.70*st.SuccessRate + 0.30*st.FirstAttemptRate
	penalty := math.Min(0.25, 0.05*st.RecoveriesPerRun+0.03*st.MeanRungIndex)
	score := (base - penalty) * confidence
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// ApplyQualifyStability applies a qualify campaign report JSON to the registered
// catalog entry matching capabilityPath (calling catalog.Store.ApplyQualifyReport)
// and syncs the resulting Stability into task memory.
func (a *App) ApplyQualifyStability(capabilityPath string, reportJSON []byte) (catalog.Stability, error) {
	p, err := a.Compile(capabilityPath)
	if err != nil {
		return catalog.Stability{}, err
	}
	entry, err := findByDigest(a.Catalog(), p.Digest())
	if err != nil {
		return catalog.Stability{}, err
	}
	st, err := a.Catalog().ApplyQualifyReport(entry.ID, entry.Revision, entry.SHA256, reportJSON)
	if err != nil && !errors.Is(err, catalog.ErrPublishedUnsynced) {
		return catalog.Stability{}, err
	}
	_ = a.taskMemory.UpdateStability(entry.ID, entry.Revision, entry.SHA256, st)
	return st, err
}

// RecordReplayTelemetry folds a single live replay run outcome into the
// capability's Stability metrics in both catalog.Store (via SetStability when a
// current pointer exists) and the local task-memory store.
func (a *App) RecordReplayTelemetry(p *workflow.Program, succeeded bool, firstAttempt bool, recoveries int, rungIndexes []int) (catalog.Stability, error) {
	if p == nil {
		return catalog.Stability{}, errors.New("compiled program required")
	}
	c := p.Capability()
	sha := p.Digest()

	var prior *catalog.Stability
	if entry, err := a.Catalog().Get(c.ID, c.Revision); err == nil && entry.SHA256 == sha && entry.Stability != nil {
		cp := *entry.Stability
		prior = &cp
	} else if entries, err := a.taskMemory.Entries(); err == nil {
		for _, e := range entries {
			if e.CapabilityID == c.ID && e.Revision == c.Revision && e.CapabilitySHA256 == sha && e.Stability != nil {
				cp := *e.Stability
				prior = &cp
				break
			}
		}
	}

	next := foldStability(prior, succeeded, firstAttempt, recoveries, rungIndexes)
	// Update catalog current pointer if it points to this revision/digest.
	// SetStability returns an error when no current.json exists yet (draft);
	// task memory still records live telemetry in all cases.
	_ = a.Catalog().SetStability(c.ID, c.Revision, sha, next)
	_ = a.taskMemory.UpdateStability(c.ID, c.Revision, sha, next)
	return next, nil
}

func foldStability(prior *catalog.Stability, succeeded bool, firstAttempt bool, recoveries int, rungIndexes []int) catalog.Stability {
	var prevRuns int
	var prevSuccesses, prevFirst, prevRecoveries, prevMeanRung float64
	if prior != nil && prior.Runs > 0 {
		prevRuns = prior.Runs
		prevSuccesses = prior.SuccessRate * float64(prevRuns)
		prevFirst = prior.FirstAttemptRate * float64(prevRuns)
		prevRecoveries = prior.RecoveriesPerRun * float64(prevRuns)
		prevMeanRung = prior.MeanRungIndex
	}
	runs := prevRuns + 1
	succ := prevSuccesses
	if succeeded {
		succ += 1
	}
	first := prevFirst
	if succeeded && firstAttempt {
		first += 1
	}
	rec := prevRecoveries + float64(max(0, recoveries))
	meanRung := prevMeanRung
	if len(rungIndexes) > 0 {
		var sum float64
		for _, idx := range rungIndexes {
			if idx > 0 {
				sum += float64(idx)
			}
		}
		runMean := sum / float64(len(rungIndexes))
		meanRung = (prevMeanRung*float64(prevRuns) + runMean) / float64(runs)
	}
	return catalog.Stability{
		SuccessRate:      clamp01(succ / float64(runs)),
		FirstAttemptRate: clamp01(first / float64(runs)),
		MeanRungIndex:    math.Max(0, meanRung),
		RecoveriesPerRun: math.Max(0, rec/float64(runs)),
		Runs:             runs,
		Source:           "live_replay",
	}
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// extractReplayStats summarizes retry/recovery counters from a replay's records.
func extractReplayStats(records []computer.Record) (firstAttempt bool, recoveries int) {
	retries := 0
	for _, rec := range records {
		switch rec.Kind {
		case "observation_retry", "input_retry":
			retries++
		case "recovery":
			recoveries++
		}
	}
	return retries == 0 && recoveries == 0, recoveries
}

type autoVersionCatalogStore interface {
	PutAutoVersion(p *workflow.Program) (catalog.Entry, bool, error)
}

// putCatalogAutoVersion publishes a compiled capability with content-digest
// deduplication and automatic numeric revision incrementing. When linked
// against a Manvi catalog.Store implementing PutAutoVersion it delegates
// directly; otherwise it performs equivalent deduplication and revision
// allocation via Store.List + Store.Put.
func (a *App) putCatalogAutoVersion(p *workflow.Program) (catalog.Entry, bool, error) {
	if p == nil {
		return catalog.Entry{}, false, errors.New("compiled capability required")
	}
	store := a.Catalog()
	if av, ok := any(store).(autoVersionCatalogStore); ok {
		return av.PutAutoVersion(p)
	}
	return putCatalogAutoVersionFallback(store, p)
}

func capabilityContentDigest(c workflow.Capability) (string, error) {
	c.Revision = ""
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func putCatalogAutoVersionFallback(store catalog.Store, p *workflow.Program) (catalog.Entry, bool, error) {
	c := p.Capability()
	wantDigest, err := capabilityContentDigest(c)
	if err != nil {
		return catalog.Entry{}, false, err
	}
	entries, listErr := store.List()
	var partial *catalog.PartialListError
	if listErr != nil && !errors.As(listErr, &partial) {
		return catalog.Entry{}, false, listErr
	}
	existingNames := map[string]bool{}
	maxNumericRev := 0
	for _, e := range entries {
		if e.ID != c.ID {
			continue
		}
		existingNames[strings.ToLower(e.Revision)] = true
		if n, convErr := strconv.Atoi(e.Revision); convErr == nil && n > maxNumericRev {
			maxNumericRev = n
		}
		raw, readErr := readBounded(e.Path, workflow.MaxArtifactBytes)
		if readErr != nil {
			continue
		}
		existingProg, compErr := workflow.Compile(raw)
		if compErr != nil {
			continue
		}
		gotDigest, digErr := capabilityContentDigest(existingProg.Capability())
		if digErr == nil && gotDigest == wantDigest {
			return e, true, nil
		}
	}
	targetRev := c.Revision
	if targetRev == "" || strings.EqualFold(targetRev, "current") || existingNames[strings.ToLower(targetRev)] {
		next := maxNumericRev + 1
		for existingNames[strings.ToLower(strconv.Itoa(next))] {
			next++
		}
		targetRev = strconv.Itoa(next)
	}
	publishProg := p
	if targetRev != c.Revision {
		updated := c
		updated.Revision = targetRev
		raw, marshalErr := json.MarshalIndent(updated, "", "  ")
		if marshalErr != nil {
			return catalog.Entry{}, false, marshalErr
		}
		publishProg, err = workflow.Compile(raw)
		if err != nil {
			return catalog.Entry{}, false, err
		}
	}
	entry, err := store.Put(publishProg)
	return entry, false, err
}
