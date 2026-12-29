package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Jarvis/internal/app"
	"github.com/bharathvbcr/Manvi/manvi/computer"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestExactReliabilityBound(t *testing.T) {
	if got := lowerBound(20, 20); math.Abs(got-.8608916593) > 1e-9 {
		t.Fatalf("wrong20/20bound %.12f", got)
	}
	if lowerBound(0, 20) != 0 || lowerBound(19, 20) >= lowerBound(20, 20) {
		t.Fatal("incorrect mixed-case bound")
	}
}

func completeReport() report {
	r := report{Mode: "fresh_process", Scenario: "balance", RequestedPerTenant: 20, Tenants: []string{"north", "south"}}
	for _, tenant := range r.Tenants {
		for index := 1; index <= 20; index++ {
			r.Results = append(r.Results, result{RunID: fmt.Sprintf("%s-%d", tenant, index), Tenant: tenant, Index: index, Attempted: true, Outcome: "passed", Phase: workflow.Completed, Verdict: "passed", OracleVerified: true})
		}
	}
	return r
}
func TestQualificationRequiresBothTenantsUniqueRunsAndCompleteEvidence(t *testing.T) {
	r := completeReport()
	summarize(&r)
	if !r.Qualified || !r.MatrixComplete || r.ByTenant["north"].Passed != 20 {
		t.Fatalf("complete report rejected: %+v", r)
	}
	cases := []struct {
		name   string
		change func(*report)
	}{
		{"single tenant", func(r *report) { r.Tenants = r.Tenants[:1]; r.Results = r.Results[:20] }},
		{"same process", func(r *report) { r.Mode = "same_process" }},
		{"missing attempt", func(r *report) { r.Results = r.Results[:39] }},
		{"duplicate index", func(r *report) { r.Results[39].Index = 1 }},
		{"duplicate run", func(r *report) { r.Results[39].RunID = r.Results[0].RunID }},
		{"unexpected tenant", func(r *report) { r.Results[39].Tenant = "other" }},
		{"unexamined oracle", func(r *report) { r.Results[39].OracleVerified = false }},
		{"reported success without execution", func(r *report) { r.Results[39].Attempted = false }},
		{"fault campaign", func(r *report) { r.Scenario = "commit-noop" }},
		{"blocked attempt", func(r *report) { r.Results[39].Outcome = "blocked" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := completeReport()
			tc.change(&r)
			summarize(&r)
			if r.Qualified {
				t.Fatal("incomplete/malformed campaign promoted")
			}
		})
	}
}
func TestValidateOptionsRejectsAmbiguousAttachmentAndDuplicateTenants(t *testing.T) {
	for _, tc := range []struct {
		tenants, scenario, oracle string
		pid                       uint
	}{
		{"north,north", "balance", "", 0}, {"north,south", "balance", "state.json", 1},
		{"north", "balance", "", 1}, {"north", "commit-noop", "state.json", 1}, {"north", "unknown", "", 0},
	} {
		if _, err := validateOptions(20, tc.tenants, tc.scenario, tc.pid, tc.oracle, time.Minute); err == nil {
			t.Fatalf("invalid options accepted: %+v", tc)
		}
	}
	if _, err := validateOptions(20, "north", "balance", 123, "state.json", time.Minute); err != nil {
		t.Fatal(err)
	}
}
func TestUnexaminedOracleAndStatusCannotPass(t *testing.T) {
	v := app.RunView{Finished: true, State: workflow.State{Phase: workflow.Completed}}
	if got := classify(v, "passed", "", os.ErrNotExist); got != "blocked" {
		t.Fatal(got)
	}
	if got := classify(v, "passed", "transport failed", nil); got != "blocked" {
		t.Fatal(got)
	}
	if got := classify(v, "passed", "", oracleMismatch{"changed state"}); got != "failed" {
		t.Fatal(got)
	}
	if got := classify(v, "passed", "", nil); got != "passed" {
		t.Fatal(got)
	}
}
func TestReportPreservesFailureAndRefusesExistingPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "report.json")
	r := completeReport()
	r.Results[0].Outcome = "blocked"
	r.Results[0].Error = "cancelled"
	summarize(&r)
	if err := reserveReport(p, r); err != nil {
		t.Fatal(err)
	}
	if err := reserveReport(p, report{}); err == nil {
		t.Fatal("existing report overwritten")
	}
	if err := save(p, r); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var got report
	if err = json.Unmarshal(raw, &got); err != nil || got.Qualified || got.Results[0].Error != "cancelled" {
		t.Fatalf("failed record lost: %v", err)
	}
	info, err := os.Stat(p)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("report mode: %v %v", info, err)
	}
}

type waitingHost struct {
	controls []string
	waited   bool
	view     app.RunView
	getError error
}

func (h *waitingHost) Get(string) (app.RunView, error) { return h.view, h.getError }
func (h *waitingHost) Control(_ context.Context, _ string, c computer.Control) error {
	h.controls = append(h.controls, c.Kind)
	return nil
}
func (h *waitingHost) Wait(ctx context.Context, _ string) (app.RunView, error) {
	h.waited = true
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 8*time.Second {
		return h.view, errors.New("missing bounded cleanup deadline")
	}
	return h.view, context.DeadlineExceeded
}
func TestCancelledTrialHasOneBoundedCleanupWithoutRetry(t *testing.T) {
	h := &waitingHost{view: app.RunView{State: workflow.State{Phase: workflow.Observing}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, _, err := waitTrialWithApproval(ctx, h, "run", nil, expectedForm{})
	if !errors.Is(err, context.Canceled) || !h.waited || len(h.controls) != 1 || h.controls[0] != "cancel" || time.Since(start) > time.Second {
		t.Fatalf("unbounded/repeated cancellation: %+v %v", h, err)
	}
}
func TestDeniedPostCommitFaultIsNotMarkedReached(t *testing.T) {
	status := "Creation did not complete"
	records := []computer.Record{{Observation: &computer.Observation{Complete: true, Nodes: []computer.Node{{Name: "Status", Role: "text_field", Value: &status}}}}}
	if faultReached("commit-noop", records, true) || faultReached("crash-after-commit", nil, true) {
		t.Fatal("denial was reported as post-commit execution")
	}
	if !faultReached("denial", nil, true) {
		t.Fatal("actual denial was lost")
	}
}
func TestOracleDetectsSuccessfulUIWithChangedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	raw := `{"schema_version":1,"tenant":"north","revision":0,"members":[{"id":"M-1001","name":"Alex Morgan","currency":"USD","balance_cents":125000,"subaccounts":[]},{"id":"M-1002","name":"Jordan Lee","currency":"USD","balance_cents":84050,"subaccounts":[]}]}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if faultErr, _ := scenarioOracles(path, "north", "balance", false); faultErr != nil {
		t.Fatal(faultErr)
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"tenant":"north","revision":1,"members":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if faultErr, _ := scenarioOracles(path, "north", "balance", false); faultErr == nil {
		t.Fatal("changed backing state accepted independently of UI acknowledgment")
	}
}

func TestSummarizeLatencyPercentilesDeterministic(t *testing.T) {
	// Empty / unattempted report has nil LatencyPercentiles.
	empty := report{Mode: "fresh_process", Scenario: "balance", RequestedPerTenant: 1, Tenants: []string{"north"}}
	summarize(&empty)
	if empty.LatencyPercentiles != nil {
		t.Fatalf("expected nil percentiles for empty report, got %+v", empty.LatencyPercentiles)
	}

	// Single-trial report has identical p50/p95/p99 and >=95% phase attribution.
	single := report{
		Mode:               "fresh_process",
		Scenario:           "balance",
		RequestedPerTenant: 1,
		Tenants:            []string{"north"},
		Results: []result{
			{
				RunID:          "north-1",
				Tenant:         "north",
				Index:          1,
				Attempted:      true,
				Outcome:        "passed",
				Phase:          workflow.Completed,
				Verdict:        "passed",
				OracleVerified: true,
				LatencyMillis:  1000,
				Timings: &trialTimings{
					StartupMillis:                200,
					WorkflowMillis:               620,
					ObservationMillis:            500,
					ResolutionMillis:             20,
					DispatchMillis:               100,
					DevCouncilVerificationMillis: 120,
					OracleMillis:                 20,
					VerificationMillis:           140,
					TeardownMillis:               30,
				},
			},
		},
	}
	summarize(&single)
	if single.LatencyPercentiles == nil {
		t.Fatal("expected percentiles for single-trial report")
	}
	wantSingle := latencyPercentiles{P50Millis: 1000, P95Millis: 1000, P99Millis: 1000}
	if single.LatencyPercentiles.Total != wantSingle {
		t.Fatalf("single total=%+v, want %+v", single.LatencyPercentiles.Total, wantSingle)
	}
	tm := single.Results[0].Timings
	attributed := tm.StartupMillis + tm.ObservationMillis + tm.ResolutionMillis + tm.DispatchMillis + tm.VerificationMillis + tm.TeardownMillis
	if float64(attributed)/float64(single.Results[0].LatencyMillis) < 0.95 {
		t.Fatalf("phase attribution %d/%d < 95%%", attributed, single.Results[0].LatencyMillis)
	}

	// 40-trial report: nearest-rank indices for N=40 are p50=20th (idx 19), p95=38th (idx 37), p99=40th (idx 39).
	r := completeReport()
	for i := range r.Results {
		v := int64(40 - i) // reverse order to verify sorting
		r.Results[i].LatencyMillis = v * 100
		r.Results[i].Timings = &trialTimings{
			StartupMillis:      v * 10,
			WorkflowMillis:     v * 65,
			ObservationMillis:  v * 50,
			ResolutionMillis:   v * 5,
			DispatchMillis:     v * 10,
			VerificationMillis: v * 15,
			TeardownMillis:     v * 8,
		}
	}
	summarize(&r)
	lp := r.LatencyPercentiles
	if lp == nil {
		t.Fatal("expected percentiles for 40-trial report")
	}
	check := func(name string, got latencyPercentiles, mult int64) {
		t.Helper()
		want := latencyPercentiles{P50Millis: 20 * mult, P95Millis: 38 * mult, P99Millis: 40 * mult}
		if got != want {
			t.Fatalf("%s=%+v, want %+v", name, got, want)
		}
	}
	check("total", lp.Total, 100)
	check("startup", lp.Startup, 10)
	check("observation", lp.Observation, 50)
	check("resolution", lp.Resolution, 5)
	check("dispatch", lp.Dispatch, 10)
	check("verification", lp.Verification, 15)
	check("teardown", lp.Teardown, 8)
}

func TestQualificationReportBackwardCompatibleWithSchemaV3(t *testing.T) {
	raw, err := os.ReadFile("../../evidence/macos-guard-partition-40.json")
	if err != nil {
		t.Fatalf("read v3 fixture: %v", err)
	}
	var got report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal v3 report: %v", err)
	}
	if got.SchemaVersion != 3 {
		t.Fatalf("expected v3 fixture schema_version=3, got %d", got.SchemaVersion)
	}
	if len(got.Results) != 40 {
		t.Fatalf("expected 40 results in v3 fixture, got %d", len(got.Results))
	}
	if got.Results[0].Timings != nil {
		t.Fatalf("expected nil timings on v3 fixture result, got %+v", got.Results[0].Timings)
	}
	summarize(&got)
	if got.LatencyPercentiles == nil || got.LatencyPercentiles.Total.P50Millis <= 0 {
		t.Fatalf("expected total latency percentiles from v3 fixture, got %+v", got.LatencyPercentiles)
	}
}
