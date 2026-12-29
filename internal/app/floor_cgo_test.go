//go:build unix && cgo

package app

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type floorParityFixture struct {
	SchemaVersion int `json:"schema_version"`
	VerdictCases  []struct {
		Name         string       `json:"name"`
		Request      FloorRequest `json:"request"`
		WantDecision string       `json:"want_decision"`
		WantCode     string       `json:"want_code"`
		WantCategory string       `json:"want_category"`
		ExpectError  bool         `json:"expect_error"`
	} `json:"verdict_cases"`
	RiskThresholdCases []struct {
		Name  string  `json:"name"`
		Value float64 `json:"value"`
		Valid bool    `json:"valid"`
	} `json:"risk_threshold_cases"`
	RedactAuthorizationCases []struct {
		Name  string `json:"name"`
		Input string `json:"input"`
		Want  string `json:"want"`
	} `json:"redact_authorization_cases"`
}

func TestFloorClientParityFixtureWithRustEvaluator(t *testing.T) {
	if err := CheckFloorEngineLinked(); err != nil {
		t.Fatalf("CheckFloorEngineLinked() = %v, want nil in cgo build", err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "floor-safety-parity.json"))
	if err != nil {
		t.Fatalf("read parity fixture: %v", err)
	}
	var fix floorParityFixture
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatalf("parse parity fixture: %v", err)
	}

	client := NewFloorClient(PolicyDocument{GateProfile: GateProfileFloor}, 5*time.Second)
	ctx := context.Background()

	for _, tc := range fix.VerdictCases {
		t.Run("verdict/"+tc.Name, func(t *testing.T) {
			got, err := client.Evaluate(ctx, tc.Request)
			if tc.ExpectError {
				if err == nil {
					t.Fatalf("expected error, got verdict %+v", got)
				}
				if got.Decision != FloorDecisionConfirm || got.Code != "FAIL_CLOSED" {
					t.Fatalf("error case did not fail closed: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if string(got.Decision) != tc.WantDecision || got.Code != tc.WantCode || got.Category != tc.WantCategory {
				t.Fatalf("got (%s, %q, %q), want (%s, %q, %q)",
					got.Decision, got.Code, got.Category,
					tc.WantDecision, tc.WantCode, tc.WantCategory)
			}
		})
	}

	for _, tc := range fix.RiskThresholdCases {
		t.Run("risk/"+tc.Name, func(t *testing.T) {
			err := client.ValidateRiskThreshold(ctx, tc.Value)
			if (err == nil) != tc.Valid {
				t.Fatalf("ValidateRiskThreshold(%v) err=%v, want valid=%v", tc.Value, err, tc.Valid)
			}
		})
	}
	if err := client.ValidateRiskThreshold(ctx, math.NaN()); err == nil {
		t.Fatal("ValidateRiskThreshold(NaN) succeeded, want error")
	}

	for _, tc := range fix.RedactAuthorizationCases {
		t.Run("redact/"+tc.Name, func(t *testing.T) {
			got, err := client.RedactAuthorization(ctx, tc.Input)
			if err != nil {
				t.Fatalf("RedactAuthorization error: %v", err)
			}
			if got != tc.Want {
				t.Fatalf("RedactAuthorization(%q) = %q, want %q", tc.Input, got, tc.Want)
			}
		})
	}
}

func TestFloorClientPanicFirewallFailsClosedWithoutCrashing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := FloorSelfTestPanic(ctx); err != nil {
		t.Fatalf("FloorSelfTestPanic failed: %v", err)
	}
	// Shared handle remains healthy for subsequent floor evaluations.
	client := NewFloorClient(PolicyDocument{GateProfile: GateProfileFloor}, 5*time.Second)
	got, err := client.Evaluate(ctx, FloorRequest{
		GateProfile:   GateProfileFloor,
		ActionKind:    "press",
		Effect:        "change",
		TargetName:    "Delete account",
		TargetRole:    "button",
		RiskThreshold: 0.8,
	})
	if err != nil {
		t.Fatalf("Evaluate after panic failed: %v", err)
	}
	if got.Decision != FloorDecisionConfirm || got.Category != "delete" {
		t.Fatalf("got %+v, want confirm/delete", got)
	}
}

func TestFloorClientCanceledContextFailsClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := NewFloorClient(PolicyDocument{GateProfile: GateProfileFloor}, 5*time.Second)
	got, err := client.Evaluate(ctx, FloorRequest{
		GateProfile:   GateProfileFloor,
		ActionKind:    "press",
		Effect:        "read",
		TargetName:    "Search",
		RiskThreshold: 0.8,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Evaluate(canceled) err = %v, want context.Canceled", err)
	}
	if got.Decision != FloorDecisionConfirm || got.Code != "FAIL_CLOSED" {
		t.Fatalf("canceled context did not fail closed: %+v", got)
	}
}
