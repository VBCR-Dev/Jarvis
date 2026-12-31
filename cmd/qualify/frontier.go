package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
)

type qualificationCandidate struct {
	ID     string
	Report report
}

type frontierReport struct {
	Candidates int                       `json:"candidates"`
	Admissible []evidence.DominanceTuple `json:"admissible"`
}

func dominanceTupleForReport(candidateID string, r report) evidence.DominanceTuple {
	var totalLatency uint64
	for _, item := range r.Results {
		if item.LatencyMillis > 0 {
			totalLatency += uint64(item.LatencyMillis)
		}
	}
	regressions := uint32(0)
	if n := r.Failed + r.Blocked; n > 0 {
		regressions = uint32(n)
	}
	requiredPassed := uint32(0)
	if r.Passed > 0 {
		requiredPassed = uint32(r.Passed)
	}
	optionalPassed := uint32(0)
	if r.FirstAttemptSuccesses > 0 {
		optionalPassed = uint32(r.FirstAttemptSuccesses)
	}
	safetyOK := r.MatrixComplete &&
		r.RequestedPerTenant >= 20 &&
		len(r.Tenants) == 2 &&
		r.Mode == "fresh_process" &&
		r.Scenario == "balance" &&
		r.Failed == 0 &&
		r.Blocked == 0
	return evidence.DominanceTuple{
		CandidateID:    candidateID,
		SafetyGateOK:   safetyOK,
		Regressions:    regressions,
		RequiredPassed: requiredPassed,
		OptionalPassed: optionalPassed,
		LatencyMillis:  totalLatency,
	}
}

// selectQualificationFrontier re-summarizes every candidate report from its raw
// trial results and filters/ranks them with evidence.SelectAdmissibleFrontier.
func selectQualificationFrontier(candidates []qualificationCandidate) []evidence.DominanceTuple {
	tuples := make([]evidence.DominanceTuple, 0, len(candidates))
	for _, c := range candidates {
		r := c.Report
		summarize(&r)
		tuples = append(tuples, dominanceTupleForReport(c.ID, r))
	}
	return evidence.SelectAdmissibleFrontier(tuples)
}

func compareReports(rawPaths string, stdout io.Writer) error {
	parts := strings.Split(rawPaths, ",")
	candidates := make([]qualificationCandidate, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read candidate report %s: %w", p, err)
		}
		var rep report
		if err := json.Unmarshal(raw, &rep); err != nil {
			return fmt.Errorf("parse candidate report %s: %w", p, err)
		}
		candidates = append(candidates, qualificationCandidate{ID: p, Report: rep})
	}
	if len(candidates) == 0 {
		return errors.New("compare requires at least one qualification report path")
	}
	frontier := selectQualificationFrontier(candidates)
	if frontier == nil {
		frontier = []evidence.DominanceTuple{}
	}
	out := frontierReport{
		Candidates: len(candidates),
		Admissible: frontier,
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return err
	}
	if len(frontier) == 0 {
		return errors.New("no safety-admissible zero-regression qualification candidates found")
	}
	return nil
}
