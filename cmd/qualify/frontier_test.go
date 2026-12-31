package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Jarvis/internal/evidence"
)

func reportWithLatency(latencyMS int64, obsRetries int) report {
	r := completeReport()
	for i := range r.Results {
		r.Results[i].LatencyMillis = latencyMS
		r.Results[i].ObservationRetries = obsRetries
	}
	return r
}

func TestSelectQualificationFrontierRejectsUnsafeAndRegressedCandidates(t *testing.T) {
	slowSafe := reportWithLatency(500, 0)
	fastSafe := reportWithLatency(150, 0)

	// Fast but regressed (one failed trial) must never dominate or survive.
	fastRegressed := reportWithLatency(10, 0)
	fastRegressed.Results[0].Outcome = "failed"
	fastRegressed.Results[0].Verdict = "failed"

	// Fast but unsafe (wrong scenario / non-qualified) must be rejected.
	fastUnsafe := reportWithLatency(5, 0)
	fastUnsafe.Scenario = "commit-noop"

	// Forged Qualified=true with a blocked trial must be caught by re-summarization.
	forged := reportWithLatency(1, 0)
	forged.Results[0].Outcome = "blocked"
	forged.Qualified = true

	frontier := selectQualificationFrontier([]qualificationCandidate{
		{ID: "slow-safe", Report: slowSafe},
		{ID: "fast-safe", Report: fastSafe},
		{ID: "fast-regressed", Report: fastRegressed},
		{ID: "fast-unsafe", Report: fastUnsafe},
		{ID: "forged-blocked", Report: forged},
	})
	if len(frontier) != 1 || frontier[0].CandidateID != "fast-safe" {
		t.Fatalf("expected only fast-safe on admissible frontier, got %+v", frontier)
	}
	if !frontier[0].SafetyGateOK || frontier[0].Regressions != 0 {
		t.Fatalf("unexpected frontier tuple: %+v", frontier[0])
	}
}

func TestCompareReportsProductionPathFiltersUnsafeCandidates(t *testing.T) {
	dir := t.TempDir()
	writeReport := func(name string, r report) string {
		t.Helper()
		p := filepath.Join(dir, name)
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	safePath := writeReport("safe.json", reportWithLatency(200, 0))
	regressed := reportWithLatency(20, 0)
	regressed.Results[0].Outcome = "failed"
	regressedPath := writeReport("regressed.json", regressed)

	var out bytes.Buffer
	if err := compareReports(safePath+","+regressedPath, &out); err != nil {
		t.Fatalf("compareReports failed: %v", err)
	}
	var got frontierReport
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode frontierReport: %v\n%s", err, out.String())
	}
	if got.Candidates != 2 || len(got.Admissible) != 1 || got.Admissible[0].CandidateID != safePath {
		t.Fatalf("unexpected frontier report: %+v", got)
	}

	// When only regressed/unsafe candidates are supplied, compareReports fails closed.
	out.Reset()
	err := compareReports(regressedPath, &out)
	if err == nil || !strings.Contains(err.Error(), "no safety-admissible") {
		t.Fatalf("expected compareReports to reject all-unsafe input, got err=%v out=%s", err, out.String())
	}

	// Sanity check: dominanceTupleForReport maps zero-regression safe report to admissible tuple.
	r := reportWithLatency(100, 0)
	summarize(&r)
	tuple := dominanceTupleForReport("check", r)
	if len(evidence.SelectAdmissibleFrontier([]evidence.DominanceTuple{tuple})) != 1 {
		t.Fatalf("expected summarized complete report to be admissible: %+v", tuple)
	}
}
