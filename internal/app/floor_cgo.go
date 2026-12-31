//go:build unix && cgo

package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gussetfn"
	"github.com/bharathvbcr/gusset"
)

func checkFloorEngineLinked() error {
	return nil
}

func evaluateFloorEngine(ctx context.Context, req FloorRequest) (FloorVerdict, error) {
	v, err := gussetfn.EvaluateFloor(ctx, req)
	if err != nil {
		return FloorVerdict{}, classifyFloorErr(err)
	}
	return v, nil
}

func validateFloorRiskThreshold(ctx context.Context, threshold float64) error {
	return classifyFloorErr(gussetfn.ValidateRiskThreshold(ctx, threshold))
}

func redactFloorAuthorization(ctx context.Context, headerValue string) (string, error) {
	out, err := gussetfn.RedactAuthorization(ctx, headerValue)
	if err != nil {
		return "", classifyFloorErr(err)
	}
	return out, nil
}

func floorSelfTestPanic(ctx context.Context) error {
	return classifyFloorErr(gussetfn.FloorSelfTestPanic(ctx))
}

func classifyFloorErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gusset.ErrPanic) || errors.Is(err, gusset.ErrPoisoned) {
		return fmt.Errorf("jarvis floor evaluator handle poisoned: %w", err)
	}
	return wrapFloorEngineErr(err)
}
