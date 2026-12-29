//go:build !unix || !cgo

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/gussetcheck"
)

func TestFloorClientFailsClosedWithoutLinkedEngine(t *testing.T) {
	if err := CheckFloorEngineLinked(); !errors.Is(err, ErrFloorEngineNotLinked) || !errors.Is(err, gussetcheck.ErrNotLinked) {
		t.Fatalf("CheckFloorEngineLinked() = %v, want ErrFloorEngineNotLinked", err)
	}

	client := NewFloorClient(PolicyDocument{GateProfile: GateProfileFloor}, time.Second)
	verdict, err := client.Evaluate(context.Background(), FloorRequest{
		GateProfile:   GateProfileFloor,
		ActionKind:    "press",
		Effect:        "read",
		TargetName:    "Search",
		RiskThreshold: 0.8,
	})
	if !errors.Is(err, ErrFloorEngineNotLinked) {
		t.Fatalf("Evaluate() err = %v, want ErrFloorEngineNotLinked", err)
	}
	if verdict.Decision != FloorDecisionConfirm || verdict.Code != "FAIL_CLOSED" {
		t.Fatalf("Evaluate() without engine did not fail closed: %+v", verdict)
	}

	redacted, err := client.RedactAuthorization(context.Background(), "CustomScheme secret")
	if !errors.Is(err, ErrFloorEngineNotLinked) {
		t.Fatalf("RedactAuthorization() err = %v, want ErrFloorEngineNotLinked", err)
	}
	if redacted != "[REDACTED]" {
		t.Fatalf("RedactAuthorization() = %q, want fail-closed [REDACTED]", redacted)
	}
}
