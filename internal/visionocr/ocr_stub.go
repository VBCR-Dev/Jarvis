//go:build !darwin || !cgo

package visionocr

import "context"

// Available reports whether the in-process macOS Apple Vision OCR engine is
// compiled into this build.
func Available() bool { return false }

// recognizePlatform is a fail-closed stub on non-macOS platforms and
// CGO_ENABLED=0 builds: it degrades safely by disabling OCR fallback without
// failing planner runs.
func recognizePlatform(_ context.Context, _ Request) ([]Match, error) {
	return nil, nil
}
