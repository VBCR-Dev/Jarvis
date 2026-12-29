//go:build !unix || !cgo

package app

import "context"

func checkFloorEngineLinked() error {
	return ErrFloorEngineNotLinked
}

func evaluateFloorEngine(_ context.Context, _ FloorRequest) (FloorVerdict, error) {
	return FloorVerdict{}, ErrFloorEngineNotLinked
}

func validateFloorRiskThreshold(_ context.Context, _ float64) error {
	return ErrFloorEngineNotLinked
}

func redactFloorAuthorization(_ context.Context, _ string) (string, error) {
	return "", ErrFloorEngineNotLinked
}

func floorSelfTestPanic(_ context.Context) error {
	return ErrFloorEngineNotLinked
}
